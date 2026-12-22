package store_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/store"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

func tombstoneUser(t *testing.T, s *store.Store, id int64) {
	t.Helper()
	if err := store.StoreExecDialectSQLForTest(t.Context(), s,
		"UPDATE users SET deleted_at = now() WHERE id = $1",
		"UPDATE users SET deleted_at = 1700000000000000 WHERE id = ?1", id); err != nil {
		t.Fatal(err)
	}
}

func TestDeletedUserChatMembership(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	a := mustUser(t, s, "+15551509101")
	b := mustUser(t, s, "+15551509102")
	c := mustUser(t, s, "+15551509103")
	tombstoneUser(t, s, b.ID)
	if _, err := s.CreateChat(ctx, b.ID, "refused", []int64{a.ID}); !errors.Is(err, store.ErrNotMember) {
		t.Errorf("deleted creator: %v", err)
	}
	chat, err := s.CreateChat(ctx, a.ID, "mixed", []int64{c.ID, b.ID, c.ID})
	if err != nil {
		t.Fatal(err)
	}
	if got := participantIDs(t, s, chat.ID); !slices.Equal(got, []int64{a.ID, c.ID}) {
		t.Errorf("participants = %v", got)
	}
	if _, _, _, err := s.AddChatUser(ctx, chat.ID, b.ID, a.ID); !errors.Is(err, store.ErrNotMember) {
		t.Errorf("add deleted user: %v", err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, a.ID, b.ID, "refused", 17, 0, 0); !errors.Is(err, store.ErrUserDeleted) {
		t.Errorf("send to deleted user: %v", err)
	}
	if pts := statePts(t, s, b.ID); pts != 0 {
		t.Errorf("deleted pts = %d", pts)
	}
}

func TestSetUserHistoryTTLRejectsDeletedUser(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	live := mustUser(t, s, "+15551509117")
	deleted := mustUser(t, s, "+15551509118")
	tombstoneUser(t, s, deleted.ID)

	owners := map[int64]int64{live.ID: deleted.ID, deleted.ID: live.ID}
	for caller, peer := range owners {
		_, callerPts, peerPts, changed, err := s.SetUserHistoryTTL(ctx, caller, peer, 86400, store.RateLimitConfig{})
		if !errors.Is(err, store.ErrHistoryTTLPeerInvalid) || changed || callerPts != 0 || peerPts != 0 {
			t.Errorf("set TTL as %d: changed = %v, pts = (%d, %d), err = %v", caller, changed, callerPts, peerPts, err)
		}
	}
	for owner, peer := range owners {
		if period, err := s.UserHistoryTTL(ctx, owner, peer); err != nil || period != 0 {
			t.Errorf("TTL for %d = %d, %v", owner, period, err)
		}
		if messages, err := s.History(ctx, owner, store.PeerTypeUser, peer, 0, 10); err != nil || len(messages) != 0 {
			t.Errorf("history for %d = %v, %v", owner, messages, err)
		}
		if events, err := s.EventsSince(ctx, owner, 0); err != nil || len(events) != 0 {
			t.Errorf("events for %d = %v, %v", owner, events, err)
		}
		if pts := statePts(t, s, owner); pts != 0 {
			t.Errorf("pts for %d = %d", owner, pts)
		}
	}
}

func TestDeletedChannelCreatorCannotReadAdminPostsThroughHistoryOrSearch(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	creator := mustUser(t, s, "+15551509131")
	admin := mustUser(t, s, "+15551509132")
	channel, _, err := store.SeedChannelWithMember(ctx, s, creator.ID, admin.ID)
	if err != nil {
		t.Fatalf("seed channel: %v", err)
	}
	if err := s.SetChannelRole(ctx, channel.ID, creator.ID, admin.ID, 1); err != nil {
		t.Fatalf("promote admin: %v", err)
	}
	if _, found, err := s.ChannelMemberOf(ctx, channel.ID, creator.ID); err != nil || !found {
		t.Fatalf("creator membership before deletion: found=%v err=%v", found, err)
	}
	tombstoneUser(t, s, creator.ID)

	post, _, _, err := s.PostChannelMessage(ctx, channel.ID, admin.ID, "new admin post", 915132, nil, 0)
	if err != nil {
		t.Fatalf("post as admin after creator deletion: %v", err)
	}
	messageID := int32(post.LocalID) //nolint:gosec // local_id fits Telegram's message id
	if _, _, err := s.SetChannelPinnedMessage(ctx, channel.ID, admin.ID, &messageID); err != nil {
		t.Fatalf("pin admin post: %v", err)
	}
	if messages, _, err := s.ChannelHistoryWithOffset(ctx, channel.ID, creator.ID, 0, 0, 0, 0, 0, 10); !errors.Is(err, store.ErrNotMember) || len(messages) != 0 {
		t.Errorf("deleted creator history = %v, err %v; want ErrNotMember and no posts", messages, err)
	}
	if messages, err := s.SearchChannelPosts(ctx, creator.ID, channel.ID, "new admin post", 0, 10); err != nil || len(messages) != 0 {
		t.Errorf("deleted creator search = %v, err %v; want no posts", messages, err)
	}
	if messages, err := s.SearchPinnedChannelPost(ctx, creator.ID, channel.ID, "", 0, 10); err != nil || len(messages) != 0 {
		t.Errorf("deleted creator pinned search = %v, err %v; want no posts", messages, err)
	}
}

func TestDeletedUserMessageEdits(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	author := mustUser(t, s, "+15551509119")
	peer := mustUser(t, s, "+15551509120")
	other := mustUser(t, s, "+15551509121")
	direct := send(t, s, author, peer, "direct", 1)
	chat := chatWith(t, s, author, peer, other)
	group, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: author.ID, Text: "group", RandomID: 2})
	peerPts := ptsOf(t, s, peer.ID)
	tombstoneUser(t, s, peer.ID)

	if _, _, err := s.EditMessage(ctx, author.ID, direct.LocalID, "new direct"); !errors.Is(err, store.ErrMessageInvalid) {
		t.Errorf("edit to deleted peer: %v", err)
	}
	if _, _, err := s.EditMessage(ctx, author.ID, group.LocalID, "new group"); err != nil {
		t.Fatal(err)
	}
	for localID, want := range map[int64]string{direct.PeerLocalID: "direct", 2: "group"} {
		if got := msgAt(t, s, peer.ID, localID); got.Text != want || got.EditDate != nil {
			t.Errorf("deleted peer copy %d changed: %+v", localID, got)
		}
	}
	if got := ptsOf(t, s, peer.ID); got != peerPts {
		t.Errorf("deleted peer pts = %d, want %d", got, peerPts)
	}
	if events := eventsOf(t, s, peer.ID, peerPts); len(events) != 0 {
		t.Errorf("deleted peer events = %v", events)
	}
	if got := msgAt(t, s, other.ID, 1); got.Text != "new group" || got.EditDate == nil {
		t.Errorf("live member copy = %+v", got)
	}
	tombstoneUser(t, s, author.ID)
	if _, _, err := s.EditMessage(ctx, author.ID, group.LocalID, "deleted author"); !errors.Is(err, store.ErrMessageInvalid) {
		t.Errorf("deleted author edit: %v", err)
	}
}

func TestBotMessageEventsRedactDeletedSender(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	bot, _, err := s.CreateBot(ctx, "pending_updates_bot", "Updates")
	if err != nil {
		t.Fatal(err)
	}
	sender, err := s.CreateUsernameUser(ctx, "formeruser", "Alice", "Smith")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimUsername(ctx, sender.ID, "formeruser"); err != nil {
		t.Fatal(err)
	}
	msg, _, pts, _, err := s.SendMessage(ctx, sender.ID, bot.ID, "/start", 1, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.BotMessageEvents(ctx, bot.ID, 0, 10)
	if err != nil || len(before.Events) != 1 {
		t.Fatalf("live updates = %+v, %v", before, err)
	}
	if user := before.Events[0].Sender; user.FirstName != "Alice" || user.LastName != "Smith" || user.Username == nil || *user.Username != "formeruser" {
		t.Fatalf("live sender = %+v", user)
	}
	tombstoneUser(t, s, sender.ID)
	page, err := s.BotMessageEvents(ctx, bot.ID, 0, 10)
	if err != nil || len(page.Events) != 1 || page.NextOffset != int64(pts+1) {
		t.Fatalf("pending updates = %+v, %v", page, err)
	}
	event := page.Events[0]
	if event.Pts != int64(pts) || event.Message.LocalID != msg.PeerLocalID || event.Message.Text != "/start" {
		t.Errorf("pending message = %+v", event)
	}
	user, ok, err := s.UserByID(ctx, sender.ID)
	if err != nil || !ok || !user.IsDeleted() || event.Sender != user || user != store.NewDeletedUser(sender.ID) {
		t.Errorf("pending sender = %+v, want tombstone %+v, %v", event.Sender, user, err)
	}
}

func TestDeletedUserChannelBanSearch(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	creator := mustUser(t, s, "+15551509122")
	member, err := s.CreateUsernameUser(ctx, "oldhandle", "Former", "Member")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimUsername(ctx, member.ID, "oldhandle"); err != nil {
		t.Fatal(err)
	}
	ch := mustChannel(t, s, creator.ID, "group")
	if _, err := s.AddChannelMembers(ctx, ch.ID, creator.ID, []int64{member.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetChannelBan(ctx, ch.ID, creator.ID, member.ID, nil, true); err != nil {
		t.Fatal(err)
	}
	check := func(query string, want int) {
		t.Helper()
		for _, filter := range []int32{store.ChannelParticipantFilterBanned, store.ChannelParticipantFilterKicked} {
			page, found, err := s.ChannelParticipantsPageForViewer(ctx, ch.ID, creator.ID, filter, query, 0, 10)
			if err != nil || !found || page.Count != int64(want) || len(page.Participants) != want {
				t.Errorf("filter %d query %q: found=%v count=%d rows=%d err=%v, want %d", filter, query, found, page.Count, len(page.Participants), err, want)
			}
		}
	}
	check("former", 1)
	check("oldhandle", 1)
	tombstoneUser(t, s, member.ID)
	check("former", 0)
	check("oldhandle", 0)
	check("", 1)
}

func TestCreateUserRejectsDeletedPhone(t *testing.T) {
	t.Parallel()
	s := open(t)
	const phone = "+15551509138"
	user := mustUser(t, s, phone)
	tombstoneUser(t, s, user.ID)
	if got, err := s.CreateUser(t.Context(), phone); !errors.Is(err, store.ErrUserDeleted) || got.ID != 0 {
		t.Errorf("recreate deleted phone = %+v, %v", got, err)
	}
	if _, found, err := s.UserByPhone(t.Context(), phone); err != nil || found {
		t.Errorf("deleted phone lookup = %v, %v", found, err)
	}
}

func TestDeletedUserPhoneSignInFailureCharge(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	const deleted, unknown = "+15551509139", "+15551509140"
	user := mustUser(t, s, deleted)
	tombstoneUser(t, s, user.ID)
	addr := netip.MustParseAddr("192.0.2.1")
	budget := store.RateLimitConfig{Limit: 5, Window: time.Hour}
	for i, phone := range []string{unknown, deleted} {
		// SQLite has no sequence default for the legacy phone-code ID.
		hash, code := "fixture-"+phone, "12345"
		if err := store.StoreExecDialectSQLForTest(ctx, s,
			"INSERT INTO phone_codes (id, phone, code_hash, code, expires_at) VALUES ($1, $2, $3, $4, now() + interval '5 minutes')",
			"INSERT INTO phone_codes (id, phone, code_hash, code, expires_at) VALUES (?1, ?2, ?3, ?4, sqlite_now_unix_micros() + 300000000)",
			i+1, store.NormalizePhone(phone), hash, code); err != nil {
			t.Fatal(err)
		}
		if wait, err := s.AttemptSignIn(ctx, addr, phone, hash, code, budget); !errors.Is(err, store.ErrCodeInvalid) || wait != nil {
			t.Fatalf("sign-in %d = %v, %v", i, wait, err)
		}
		var count int
		if err := store.StoreDBTXForTest(s).QueryRow(ctx, "SELECT token_count FROM sign_in_fail_calls").Scan(&count); err != nil || count != i+1 {
			t.Errorf("failure count = %d, %v, want %d", count, err, i+1)
		}
		if err := store.StoreDBTXForTest(s).QueryRow(ctx, "SELECT count(*) FROM phone_codes WHERE consumed_at IS NOT NULL").Scan(&count); err != nil || count != i+1 {
			t.Errorf("consumed codes = %d, %v, want %d", count, err, i+1)
		}
	}
}

func TestEncryptedSendRejectsInvalidSender(t *testing.T) {
	t.Parallel()
	s := open(t)
	recipient := mustUser(t, s, "+15551509141")
	for _, id := range []int64{0, -1} {
		_, _, err := s.SendEncryptedMessage(t.Context(), store.EncryptedSend{SenderID: id, RecipientID: recipient.ID, RandomID: 1})
		if !errors.Is(err, store.ErrMessageInvalid) {
			t.Errorf("sender %d: %v", id, err)
		}
	}
}

func TestDeletedUserAuthBinding(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	u := mustUser(t, s, "+15551509104")
	for _, id := range []int64{71, 72} {
		if err := s.SaveAuthKey(ctx, id, []byte("key")); err != nil {
			t.Fatal(err)
		}
	}
	started, _, err := s.StagePendingUser(ctx, 71, u.ID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	saveBoundAuthKey(t, ctx, s, 73, u.ID)
	if err := s.SaveTemporaryAuthKey(ctx, 74, []byte("temporary"), 3600); err != nil {
		t.Fatal(err)
	}
	tombstoneUser(t, s, u.ID)
	if bound, err := s.BindTemporaryAuthKey(ctx, 74, 73, time.Now().Add(time.Hour).Unix()); err != nil || bound {
		t.Errorf("temporary bind = %v, %v", bound, err)
	}
	if err := s.PromotePendingUser(ctx, 71, u.ID, started, time.Minute); err == nil {
		t.Error("promoted deleted user")
	}
	if err := s.BindAuthKeyUser(ctx, 72, u.ID); !errors.Is(err, store.ErrAuthKeyNotFound) {
		t.Errorf("bind: %v", err)
	}
	if err := s.BindAuthKeyUserWithMetadata(ctx, 72, u.ID, store.AuthorizationMetadata{}); !errors.Is(err, store.ErrAuthKeyNotFound) {
		t.Errorf("metadata bind: %v", err)
	}
	if err := s.SetPendingUser(ctx, 72, u.ID); !errors.Is(err, store.ErrAuthKeyNotFound) {
		t.Errorf("staged: %v", err)
	}
	requireAuthKey(t, ctx, s, 72, true, 0, 0)
}

func TestDeletedCreatorBasicChat(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	a := mustUser(t, s, "+15551509105")
	b := mustUser(t, s, "+15551509106")
	c := mustUser(t, s, "+15551509107")
	chat := chatWith(t, s, a, b)
	if _, _, err := s.SetChatAdmin(ctx, chat.ID, b.ID, a.ID, true); err != nil {
		t.Fatal(err)
	}
	tombstoneUser(t, s, a.ID)
	for _, id := range []int64{a.ID, b.ID} {
		if _, _, _, err := s.SetChatTitle(ctx, chat.ID, id, "bad"); err == nil {
			t.Errorf("%d renamed", id)
		}
		if _, _, err := s.SetChatPinnedMessage(ctx, chat.ID, id, nil); err == nil {
			t.Errorf("%d pinned", id)
		}
		if _, err := s.DeleteChat(ctx, chat.ID, id); err == nil {
			t.Fatalf("%d deleted", id)
		}
	}
	if _, _, _, err := s.RemoveChatUser(ctx, chat.ID, b.ID, a.ID); err == nil {
		t.Fatal("deleted creator removed member")
	}
	if _, pts, _, err := s.SendChatMessage(ctx, store.FanOut{ChatID: chat.ID, FromID: b.ID, Text: "still live", RandomID: 111}); err != nil || len(pts) != 1 || pts[b.ID] == 0 {
		t.Fatalf("send: %v, %v", pts, err)
	}
	if added, _, _, err := s.AddChatUser(ctx, chat.ID, c.ID, b.ID); err != nil || !added {
		t.Fatalf("add: %v, %v", added, err)
	}
	if left, _, _, err := s.RemoveChatUser(ctx, chat.ID, b.ID, b.ID); err != nil || !left {
		t.Fatalf("leave: %v, %v", left, err)
	}
}

// A table lock pauses the first membership write after liveness was decided.
// In the reverse order the tombstone itself holds the conflicting row lock.
func testCreateChatTombstoneRace(t *testing.T, deletionFirst bool) {
	t.Helper()
	s := open(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	b := mustUser(t, s, "+15551509108")
	a := mustUser(t, s, "+15551509109")
	if store.StoreUsesSQLiteForTest(s) {
		if deletionFirst {
			tombstoneUser(t, s, b.ID)
		}
		chat, err := s.CreateChat(ctx, a.ID, "race", []int64{b.ID})
		if err != nil {
			t.Fatal(err)
		}
		if !deletionFirst {
			tombstoneUser(t, s, b.ID)
		}
		member, err := s.IsMember(ctx, chat.ID, b.ID)
		if err != nil || member == deletionFirst {
			t.Fatalf("member = %v, err = %v, deletion first = %v", member, err, deletionFirst)
		}
		_, pts, _, err := s.SendChatMessage(ctx, store.FanOut{ChatID: chat.ID, FromID: a.ID, Text: "race", Action: store.ChatActionCreate})
		if err != nil || len(pts) != 1 || pts[a.ID] != 1 || statePts(t, s, b.ID) != 0 {
			t.Fatalf("announcement: %v, %v", pts, err)
		}
		return
	}
	pool := store.StorePool(s)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	const mark = "UPDATE users SET deleted_at = now() WHERE id = $1"
	if deletionFirst {
		_, err = tx.Exec(ctx, mark, b.ID)
	} else {
		_, err = tx.Exec(ctx, "LOCK TABLE chats IN SHARE MODE")
	}
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		chat store.Chat
		err  error
	}
	created := make(chan result, 1)
	go func() {
		chat, err := s.CreateChat(ctx, a.ID, "race", []int64{b.ID})
		created <- result{chat, err}
	}()
	if err := store.WaitForLockWaiters(ctx, s, 1); err != nil {
		t.Fatal(err)
	}
	marked := make(chan error, 1)
	if !deletionFirst {
		go func() {
			_, err := pool.Exec(ctx, mark, b.ID)
			marked <- err
		}()
		if err := store.WaitForLockWaiters(ctx, s, 2); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	r := <-created
	if r.err != nil {
		t.Fatal(r.err)
	}
	if !deletionFirst {
		if err := <-marked; err != nil {
			t.Fatal(err)
		}
	}
	member, err := s.IsMember(ctx, r.chat.ID, b.ID)
	if err != nil || member == deletionFirst {
		t.Fatalf("member = %v, err = %v, deletion first = %v", member, err, deletionFirst)
	}
	_, pts, _, err := s.SendChatMessage(ctx, store.FanOut{ChatID: r.chat.ID, FromID: a.ID, Text: "race", Action: store.ChatActionCreate})
	if err != nil || len(pts) != 1 || pts[a.ID] != 1 || statePts(t, s, b.ID) != 0 {
		t.Fatalf("announcement: %v, %v", pts, err)
	}
}

func TestCreateChatTombstoneRace(t *testing.T) {
	for _, tc := range []struct {
		name          string
		deletionFirst bool
	}{
		{name: "deletion first", deletionFirst: true},
		{name: "membership commit first", deletionFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testCreateChatTombstoneRace(t, tc.deletionFirst)
		})
	}
}

func TestDeletedUserChannelMembership(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	a := mustUser(t, s, "+15551509110")
	b := mustUser(t, s, "+15551509111")
	c := mustUser(t, s, "+15551509112")
	ch, err := s.CreateChannel(ctx, a.ID, "group", "", true)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := s.CreateChannelInvite(ctx, ch.ID, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EditChannelUsername(ctx, ch.ID, a.ID, "publicgroup"); err != nil {
		t.Fatal(err)
	}
	tombstoneUser(t, s, b.ID)
	if _, _, err := s.JoinChannelByInvite(ctx, hash, b.ID); !errors.Is(err, store.ErrInviteInvalid) {
		t.Errorf("invite: %v", err)
	}
	if _, _, err := s.JoinChannelByUsername(ctx, ch.ID, b.ID); !errors.Is(err, store.ErrNotMember) {
		t.Errorf("public join: %v", err)
	}
	added, err := s.AddChannelMembers(ctx, ch.ID, a.ID, []int64{c.ID, b.ID})
	if !errors.Is(err, store.ErrNotMember) || len(added) != 0 {
		t.Errorf("mixed invite added %v: %v", added, err)
	}
	if _, ok, err := s.ChannelMemberOf(ctx, ch.ID, c.ID); err != nil || ok {
		t.Fatalf("live target after refused invite = %v, %v", ok, err)
	}
	added, err = s.AddChannelMembers(ctx, ch.ID, a.ID, []int64{c.ID})
	if err != nil || !slices.Equal(added, []int64{c.ID}) {
		t.Fatalf("added %v: %v", added, err)
	}
	if err := s.SetChannelRoleWithRights(ctx, ch.ID, a.ID, c.ID, 1, true); err != nil {
		t.Fatal(err)
	}
	tombstoneUser(t, s, a.ID)
	if _, ok, err := s.ChannelMemberOf(ctx, ch.ID, a.ID); err != nil || ok {
		t.Errorf("deleted creator still active: %v, %v", ok, err)
	}
	if _, _, _, err := s.SetChannelTitle(ctx, ch.ID, a.ID, "invalid"); !errors.Is(err, store.ErrNotMember) {
		t.Errorf("deleted creator rename: %v", err)
	}
	if _, _, _, err := s.SetChannelTitle(ctx, ch.ID, c.ID, "valid"); err != nil {
		t.Errorf("admin rename: %v", err)
	}
}

func TestDeletedChannelCreatorMembershipViews(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	creator := mustUser(t, s, "+15551509151")
	admin := mustUser(t, s, "+15551509152")
	ch := mustChannel(t, s, creator.ID, "Orchard")
	if err := s.EditChannelUsername(ctx, ch.ID, creator.ID, "orchardnews"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddChannelMembers(ctx, ch.ID, creator.ID, []int64{admin.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetChannelRoleWithRights(ctx, ch.ID, creator.ID, admin.ID, 1, true); err != nil {
		t.Fatal(err)
	}
	tombstoneUser(t, s, creator.ID)
	_, pts, _, err := s.PostChannelMessage(ctx, ch.ID, admin.ID, "news", 1, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	members, ceiling, err := s.ChannelDeliverySnapshot(ctx, ch.ID)
	if err != nil || ceiling != pts || len(members) != 1 || members[0].UserID != admin.ID {
		t.Errorf("delivery snapshot = %v at %d, err = %v", members, ceiling, err)
	}
	members, ceiling, err = s.ChannelDeliverySnapshotForUsers(ctx, ch.ID, []int64{creator.ID, admin.ID})
	if err != nil || ceiling != pts || len(members) != 1 || members[0].UserID != admin.ID {
		t.Errorf("connected snapshot = %v at %d, err = %v", members, ceiling, err)
	}
	for id, want := range map[int64]int{creator.ID: 0, admin.ID: 1} {
		q := store.QueriesForTest(s)
		peers, err := q.PeerChannelDialogsForOwner(ctx, db.PeerChannelDialogsForOwnerParams{OwnerID: id, ChannelIds: []int64{ch.ID}})
		if err != nil || len(peers) != want || (want == 1 && peers[0].TopMessage != "news") {
			t.Errorf("user %d peer dialogs = %+v, err = %v", id, peers, err)
		}
		if unread, err := q.UnreadCountForOwner(ctx, id); err != nil || unread.UnreadCount != 0 {
			t.Errorf("user %d unread = %+v, err = %v", id, unread, err)
		}
		if hits := searchGlobal(t, s, id, "news", nil, 10); len(hits) != want {
			t.Errorf("user %d global search = %+v", id, hits)
		}
		admined, err := s.AdminedPublicChannels(ctx, id)
		if err != nil || len(admined) != want || (want == 1 && admined[0].Role != 1) {
			t.Errorf("user %d administered channels = %+v, err = %v", id, admined, err)
		}
		dialogs, err := s.ChannelDialogsForUser(ctx, id)
		if err != nil || len(dialogs) != want || (want == 1 && dialogs[0].Member.Role != 1) {
			t.Errorf("user %d dialogs = %+v, err = %v", id, dialogs, err)
		}
		for _, query := range []string{"Orchard", "orchardnews"} {
			matches, err := s.SearchMemberChannels(ctx, id, query, 10)
			if err != nil || len(matches) != want || (want == 1 && matches[0].Member.Role != 1) {
				t.Errorf("user %d member search %q = %+v, err = %v", id, query, matches, err)
			}
		}
	}
}

func TestDeletedChannelCreatorFreesOneSeat(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	store.SetChannelCaps(s, 2, 500)
	creator := mustUser(t, s, "+15551509113")
	admin := mustUser(t, s, "+15551509114")
	joiner := mustUser(t, s, "+15551509115")
	extra := mustUser(t, s, "+15551509116")
	ch := mustChannel(t, s, creator.ID, "Capacity")
	if err := s.EditChannelUsername(ctx, ch.ID, creator.ID, "capacitygroup"); err != nil {
		t.Fatal(err)
	}
	hash, err := s.CreateChannelInvite(ctx, ch.ID, creator.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.JoinChannelByInvite(ctx, hash, admin.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetChannelRoleWithRights(ctx, ch.ID, creator.ID, admin.ID, 1, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.JoinChannelByInvite(ctx, hash, joiner.ID); !errors.Is(err, store.ErrChannelFull) {
		t.Fatalf("join before deletion: %v, want ErrChannelFull", err)
	}

	tombstoneUser(t, s, creator.ID)
	if _, _, err := s.JoinChannelByInvite(ctx, hash, joiner.ID); err != nil {
		t.Fatalf("join in deleted creator's seat: %v", err)
	}
	if _, _, err := s.JoinChannelByInvite(ctx, hash, extra.ID); !errors.Is(err, store.ErrChannelFull) {
		t.Fatalf("join past cap: %v, want ErrChannelFull", err)
	}
	if count, err := s.CountChannelParticipants(ctx, ch.ID); err != nil || count != 3 {
		t.Fatalf("roster count including deleted creator = %d, %v", count, err)
	}
	if left, err := s.LeaveChannel(ctx, ch.ID, joiner.ID); err != nil || !left {
		t.Fatalf("leave after invite: %v, %v", left, err)
	}
	if _, _, err := s.JoinChannelByUsername(ctx, ch.ID, joiner.ID); err != nil {
		t.Fatalf("public join in deleted creator's seat: %v", err)
	}
	if left, err := s.LeaveChannel(ctx, ch.ID, joiner.ID); err != nil || !left {
		t.Fatalf("leave after public join: %v, %v", left, err)
	}
	added, err := s.AddChannelMembers(ctx, ch.ID, admin.ID, []int64{joiner.ID, extra.ID})
	if err != nil || !slices.Equal(added, []int64{joiner.ID}) {
		t.Fatalf("admin added %v, %v, want only %d", added, err, joiner.ID)
	}
}

func TestDeletedCreatorBetweenSearchReads(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	creator := mustUser(t, s, "+15551509166")
	ch := mustChannel(t, s, creator.ID, "Search")
	for id := int64(1); id <= 2; id++ {
		if _, _, _, err := s.PostChannelMessage(ctx, ch.ID, creator.ID, "orchard", id, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	pages := 0
	store.SetSearchPageHook(s, func() {
		pages++
		if pages == 1 {
			tombstoneUser(t, s, creator.ID)
		}
	})
	defer store.SetSearchPageHook(s, nil)
	if hits := searchGlobal(t, s, creator.ID, "orchard", nil, 1); len(hits) != 0 || pages != 1 {
		t.Errorf("got %d hits across %d nonempty key pages, want no hits and only the initial page", len(hits), pages)
	}
}

func TestDeletedCreatorCommonSupergroup(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	creator := mustUser(t, s, "+15551509167")
	member := mustUser(t, s, "+15551509168")
	ch, err := s.CreateChannel(ctx, creator.ID, "Shared", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddChannelMembers(ctx, ch.ID, creator.ID, []int64{member.ID}); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		for viewer, target := range map[int64]int64{creator.ID: member.ID, member.ID: creator.ID} {
			page, err := s.CommonChatsForUsers(ctx, viewer, target, 0, 10)
			if err != nil || len(page.Chats) != want || page.Count != int64(want) {
				t.Errorf("viewer %d common chats = %+v, %v, want %d", viewer, page, err, want)
			}
		}
	}
	check(1)
	if left, err := s.LeaveChannel(ctx, ch.ID, member.ID); err != nil || !left {
		t.Fatalf("leave = %v, %v", left, err)
	}
	check(0)
	if _, err := s.AddChannelMembers(ctx, ch.ID, creator.ID, []int64{member.ID}); err != nil {
		t.Fatal(err)
	}
	check(1)
	tombstoneUser(t, s, creator.ID)
	check(0)
}

func TestDeletedUserBasicChatNotCommon(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	a := mustUser(t, s, "+15551509169")
	b := mustUser(t, s, "+15551509170")
	chatWith(t, s, a, b)
	tombstoneUser(t, s, b.ID)

	for viewer, target := range map[int64]int64{a.ID: b.ID, b.ID: a.ID} {
		page, err := s.CommonChatsForUsers(ctx, viewer, target, 0, 10)
		if err != nil || len(page.Chats) != 0 || page.Count != 0 {
			t.Errorf("viewer %d common chats = %+v, %v, want empty page", viewer, page, err)
		}
	}
}

func TestDeletedPartyCannotAcceptSecretChat(t *testing.T) {
	t.Parallel()
	for _, party := range []string{"initiator", "responder"} {
		t.Run(party, func(t *testing.T) {
			t.Parallel()
			s := open(t)
			ctx := t.Context()
			admin := mustUser(t, s, "+15551509169")
			member := mustUser(t, s, "+15551509170")
			ga := gaFor(1)
			hash := sha256.Sum256(ga)
			chat, _, err := s.CreateSecretChatRequest(ctx, admin.ID, member.ID, ga, hash[:], 0, store.RateLimitConfig{})
			if err != nil {
				t.Fatal(err)
			}
			deleted := admin.ID
			if party == "responder" {
				deleted = member.ID
			}
			tombstoneUser(t, s, deleted)
			if _, err := s.AcceptSecretChat(ctx, chat.ID, member.ID, gaFor(2), 42); !errors.Is(err, store.ErrSecretChatStale) {
				t.Errorf("accept = %v, want stale request", err)
			}
			if row, err := s.SecretChatByID(ctx, chat.ID); err != nil || row.State != store.SecretChatRequested {
				t.Errorf("state = %q, err = %v", row.State, err)
			}
		})
	}
}

func TestDeletedCreatorChannelRepliesAndDialogWrites(t *testing.T) {
	t.Parallel()
	ctx, s := t.Context(), open(t)
	creator := mustUser(t, s, "+15551509311")
	admin := mustUser(t, s, "+15551509312")
	ch, err := s.CreateChannel(ctx, creator.ID, "replies", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddChannelMembers(ctx, ch.ID, creator.ID, []int64{admin.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetChannelRoleWithRights(ctx, ch.ID, creator.ID, admin.ID, 1, true); err != nil {
		t.Fatal(err)
	}
	root, _, _, err := s.PostChannelMessage(ctx, ch.ID, creator.ID, "root", 1, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	tombstoneUser(t, s, creator.ID)
	if _, _, _, err := s.PostChannelMessage(ctx, ch.ID, admin.ID, "reply", 2, nil, root.LocalID); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]int{creator.ID: 0, admin.ID: 1} {
		page, err := s.ChannelRepliesWithOffset(ctx, ch.ID, id, root.LocalID, 0, 0, 0, 0, 10)
		if err != nil || page.IsMember != (want == 1) || page.Count != want || len(page.Messages) != want {
			t.Errorf("viewer %d replies = %+v, %v", id, page, err)
		}
	}
	peer := store.PeerDialogKey{PeerType: store.PeerTypeChannel, PeerID: ch.ID}
	if _, err := s.MarkDialogUnreadUnmetered(ctx, creator.ID, peer, true); !errors.Is(err, store.ErrDialogUnreadMarkPeerInvalid) {
		t.Errorf("mark unread = %v", err)
	}
	key := store.NotifySettingsKey{Scope: store.NotifySettingsScopePeer, PeerType: peer.PeerType, PeerID: ch.ID}
	silent := true
	if _, err := s.UpdateNotifySettingsUnmetered(ctx, creator.ID, key, store.NotifySettingsValue{Silent: &silent}); !errors.Is(err, store.ErrNotifySettingsPeerInvalid) {
		t.Errorf("notify settings = %v", err)
	}
	pin := store.DialogPinPeer{PeerType: peer.PeerType, PeerID: ch.ID}
	if _, err := s.ToggleDialogPin(ctx, creator.ID, pin, true, time.Now()); !errors.Is(err, store.ErrDialogPinPeerInvalid) {
		t.Errorf("pin = %v", err)
	}
	var written int
	if err := store.StoreDBTXForTest(s).QueryRow(ctx, `
		SELECT (SELECT count(*) FROM user_dialog_unread_marks WHERE owner_id = $1)
		     + (SELECT count(*) FROM user_notify_settings WHERE owner_id = $1)
		     + (SELECT count(*) FROM user_dialog_pins WHERE owner_id = $1)`, creator.ID).Scan(&written); err != nil || written != 0 {
		t.Errorf("dialog rows = %d, %v", written, err)
	}
}

func TestDeleteChannelRemovesDeletedMembersWithoutDelivery(t *testing.T) {
	t.Parallel()
	ctx, s := t.Context(), open(t)
	creator := mustUser(t, s, "+15551509321")
	member := mustUser(t, s, "+15551509322")
	deleted := mustUser(t, s, "+15551509323")
	ch := mustChannel(t, s, creator.ID, "mixed")
	if _, err := s.AddChannelMembers(ctx, ch.ID, creator.ID, []int64{member.ID, deleted.ID}); err != nil {
		t.Fatal(err)
	}
	tombstoneUser(t, s, deleted.ID)
	recipients, err := s.DeleteChannel(ctx, ch.ID, creator.ID)
	if err != nil || !slices.Equal(recipients, []int64{creator.ID, member.ID}) {
		t.Errorf("removal recipients = %v, %v", recipients, err)
	}
	var remaining int
	if err := store.StoreDBTXForTest(s).QueryRow(ctx,
		"SELECT count(*) FROM channel_participants WHERE channel_id = $1", ch.ID).Scan(&remaining); err != nil || remaining != 0 {
		t.Errorf("remaining participants = %d, %v", remaining, err)
	}
}
