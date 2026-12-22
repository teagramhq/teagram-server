package store_test

import (
	"errors"
	"maps"
	"slices"
	"strconv"
	"testing"

	"github.com/teagramhq/teagram-server/internal/store"
)

func assertDeletedOwnerUnchanged(t *testing.T, s *store.Store, ownerID int64, before int) {
	t.Helper()
	if pts := ptsOf(t, s, ownerID); pts != before {
		t.Errorf("deleted owner pts = %d, want %d", pts, before)
	}
	if events := eventsOf(t, s, ownerID, before); len(events) != 0 {
		t.Errorf("deleted owner events = %+v", events)
	}
}

func TestDeletedCreatorCannotRevokeChatMessage(t *testing.T) {
	t.Parallel()
	s := open(t)
	creator := mustUser(t, s, "+15551509142")
	author := mustUser(t, s, "+15551509143")
	member := mustUser(t, s, "+15551509144")
	chat := chatWith(t, s, creator, author, member)
	_, owners := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: author.ID, Text: "keep", RandomID: 1})
	tombstoneUser(t, s, creator.ID)
	if targets, err := s.DeleteMessages(t.Context(), creator.ID, []int64{1}, true); !errors.Is(err, store.ErrMessageInvalid) || len(targets) != 0 {
		t.Errorf("revoke targets = %v, err = %v", targets, err)
	}
	for id, before := range owners {
		if msg := msgAt(t, s, id, 1); msg.Deleted || msg.Text != "keep" {
			t.Errorf("owner %d lost message after refused revoke", id)
		}
		if pts, events := ptsOf(t, s, id), eventsOf(t, s, id, before); pts != before || len(events) != 0 {
			t.Errorf("owner %d pts = %d, events = %v", id, pts, events)
		}
	}
}

func TestDeletedUserRevokeUpdates(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	author := mustUser(t, s, "+15551509145")
	member := mustUser(t, s, "+15551509146")
	deleted := mustUser(t, s, "+15551509147")
	chat := chatWith(t, s, author, member, deleted)
	group, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: author.ID, Text: "group", RandomID: 1})
	direct := send(t, s, author, deleted, "direct", 2)
	send(t, s, author, deleted, "history", 3)
	tombstoneUser(t, s, deleted.ID)
	targets, err := s.DeleteMessages(ctx, author.ID, []int64{group.LocalID, direct.LocalID}, true)
	if err != nil || !maps.Equal(targets, map[int64]int{author.ID: 5, member.ID: 2}) {
		t.Errorf("mixed revoke targets = %v, err = %v", targets, err)
	}
	assertDeletedOwnerUnchanged(t, s, deleted.ID, 3)
	result, err := s.DeleteHistoryBatch(ctx, author.ID, store.PeerTypeUser, deleted.ID, 0, true, false)
	if err != nil || !maps.Equal(result.PerOwner, map[int64]int{author.ID: 6}) || result.PtsCount != 1 {
		t.Errorf("history revoke = %+v, err = %v", result, err)
	}
	assertDeletedOwnerUnchanged(t, s, deleted.ID, 3)
	for _, owner := range []struct {
		id     int64
		before int
		want   []int64
	}{{author.ID, 3, []int64{1, 2, 3}}, {member.ID, 1, []int64{1}}} {
		removed := make([]int64, 0, len(owner.want))
		for _, event := range eventsOf(t, s, owner.id, owner.before) {
			if event.Type != store.EventDelete || !msgAt(t, s, owner.id, event.LocalID).Deleted {
				t.Errorf("owner %d unexpected delete event = %+v", owner.id, event)
			}
			removed = append(removed, event.LocalID)
		}
		if !slices.Equal(removed, owner.want) {
			t.Errorf("owner %d delete events = %v, want %v", owner.id, removed, owner.want)
		}
	}
}

func TestDeletedUserChatDeletionUpdates(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	creator := mustUser(t, s, "+15551509148")
	member := mustUser(t, s, "+15551509149")
	deleted := mustUser(t, s, "+15551509150")
	chat := chatWith(t, s, creator, member, deleted)
	sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: member.ID, Text: "group", RandomID: 1})
	tombstoneUser(t, s, deleted.ID)
	result, err := s.DeleteChat(ctx, chat.ID, creator.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ids := participantIDs(t, s, chat.ID); len(ids) != 0 {
		t.Errorf("remaining participants = %v", ids)
	}
	if !maps.Equal(result.OwnerPts, map[int64]int{creator.ID: 2, member.ID: 2}) || len(result.RemovalEvents) != 2 {
		t.Errorf("chat deletion = %+v", result)
	}
	for _, id := range []int64{creator.ID, member.ID, deleted.ID} {
		event, ok, err := s.ChatRemovalEventForOwnerChat(ctx, id, chat.ID)
		if err != nil || ok != (id != deleted.ID) || (ok && !slices.Contains(result.RemovalEvents, event)) {
			t.Errorf("owner %d removal = %+v, ok = %v, err = %v", id, event, ok, err)
		}
	}
	assertDeletedOwnerUnchanged(t, s, deleted.ID, 1)
}

func TestDeletedUserPollUpdates(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"direct", "group"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			s := open(t)
			creator := mustUser(t, s, "+15551509124")
			deleted := mustUser(t, s, "+15551509125")
			live := []int64{creator.ID}
			var ref store.PollMessageRef
			if kind == "direct" {
				msg := send(t, s, creator, deleted, "poll", 1)
				ref = store.PollMessageRef{PeerType: store.PeerTypeUser, PeerID: deleted.ID, LocalID: msg.LocalID}
			} else {
				member := mustUser(t, s, "+15551509126")
				live = append(live, member.ID)
				chat := chatWith(t, s, creator, deleted, member)
				msg, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "poll", RandomID: 1})
				ref = store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: msg.LocalID}
			}
			if _, _, err := s.CreatePoll(ctx, creator.ID, ref, ordinaryPollDraft()); err != nil {
				t.Fatal(err)
			}
			tombstoneUser(t, s, deleted.ID)
			_, vote, changed, err := s.CastPollVoteWithUpdates(ctx, creator.ID, ref, [][]byte{[]byte("a")})
			if err != nil || !changed {
				t.Fatalf("vote changed = %v, %v", changed, err)
			}
			changed, closed, err := s.ClosePollWithUpdates(ctx, creator.ID, ref)
			if err != nil || !changed {
				t.Fatalf("close changed = %v, %v", changed, err)
			}
			if len(vote) != len(live) || len(closed) != len(live) {
				t.Errorf("vote targets = %v, close targets = %v", vote, closed)
			}
			for _, id := range live {
				if vote[id] != 2 || closed[id] != 3 || ptsOf(t, s, id) != 3 {
					t.Errorf("live owner %d vote = %v, close = %v", id, vote, closed)
				}
			}
			assertDeletedOwnerUnchanged(t, s, deleted.ID, 1)
			if msg := msgAt(t, s, deleted.ID, 1); msg.EditDate != nil {
				t.Errorf("deleted owner's poll edited at %v", msg.EditDate)
			}
		})
	}
}

func TestDeletedUserChatPinUpdates(t *testing.T) {
	t.Parallel()
	s := open(t)
	creator := mustUser(t, s, "+15551509127")
	member := mustUser(t, s, "+15551509128")
	deleted := mustUser(t, s, "+15551509129")
	chat := chatWith(t, s, creator, member, deleted)
	sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "pin", RandomID: 1})
	tombstoneUser(t, s, deleted.ID)
	id := int32(1)
	for i, pin := range []*int32{&id, nil} {
		_, change, err := s.SetChatPinnedMessage(t.Context(), chat.ID, creator.ID, pin)
		if err != nil || !change.Changed {
			t.Fatalf("pin change = %+v, %v", change, err)
		}
		if !maps.Equal(change.OwnerPts, map[int64]int{creator.ID: 2 + i, member.ID: 2 + i}) ||
			!maps.Equal(change.OwnerMessageIDs, map[int64]int64{creator.ID: 1, member.ID: 1}) {
			t.Errorf("pin targets = %+v", change)
		}
	}
	for _, owner := range []int64{creator.ID, member.ID} {
		events := eventsOf(t, s, owner, 1)
		if len(events) != 2 || events[0].Type != store.EventPin || events[1].Type != store.EventUnpin {
			t.Errorf("owner %d pin events = %+v", owner, events)
		}
	}
	assertDeletedOwnerUnchanged(t, s, deleted.ID, 1)
}

func TestDeletedUserChatReactions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := open(t)
	creator := mustUser(t, s, "+15551509130")
	member := mustUser(t, s, "+15551509131")
	deleted := mustUser(t, s, "+15551509132")
	chat := chatWith(t, s, creator, member, deleted)
	sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "react", RandomID: 1})
	if _, err := s.SendReaction(ctx, member.ID, 1, "👍"); err != nil {
		t.Fatal(err)
	}
	tombstoneUser(t, s, deleted.ID)
	check := func(targets []store.ReactionTarget, live []store.Reaction) {
		t.Helper()
		if len(targets) != 2 {
			t.Errorf("reaction targets = %v", targets)
		}
		for _, owner := range []int64{creator.ID, member.ID, deleted.ID} {
			want := live
			if owner == deleted.ID {
				want = []store.Reaction{{ReactorID: member.ID, Reaction: "👍"}}
			}
			if slices.Contains(targets, store.ReactionTarget{OwnerID: owner, LocalID: 1}) != (owner != deleted.ID) {
				t.Errorf("wrong target for %d in %v", owner, targets)
			}
			got, err := s.ReactionsByOwnerLocal(ctx, owner, 1)
			if err != nil || !slices.Equal(got, want) {
				t.Errorf("owner %d reactions = %v, %v, want %v", owner, got, err, want)
			}
		}
	}
	targets, err := s.SendReaction(ctx, member.ID, 1, "🔥")
	if err != nil {
		t.Fatal(err)
	}
	check(targets, []store.Reaction{{ReactorID: member.ID, Reaction: "🔥"}})
	targets, err = s.ClearReaction(ctx, member.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	check(targets, nil)
}

func TestDeletedUserReadHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := open(t)
	sender := mustUser(t, s, "+15551509133")
	reader := mustUser(t, s, "+15551509134")
	send(t, s, sender, reader, "direct", 1)
	tombstoneUser(t, s, sender.ID)
	readerPts, peerPts, err := s.ReadHistory(ctx, reader.ID, sender.ID, 1)
	if err != nil || readerPts != 2 || peerPts != 0 {
		t.Errorf("read pts = %d, peer notification pts = %d, %v", readerPts, peerPts, err)
	}
	if d := dialogWith(t, s, reader.ID, sender.ID); d.ReadInboxMaxID != 1 || d.UnreadCount != 0 {
		t.Errorf("reader dialog = %+v", d)
	}
	if d := dialogWith(t, s, sender.ID, reader.ID); d.ReadOutboxMaxID != 0 {
		t.Errorf("deleted sender dialog = %+v", d)
	}
	if events := eventsOf(t, s, reader.ID, 1); len(events) != 1 || events[0].Type != store.EventReadIn {
		t.Errorf("reader events = %+v", events)
	}
	assertDeletedOwnerUnchanged(t, s, sender.ID, 1)
}

func TestDeletedUserChatReadHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := open(t)
	live := mustUser(t, s, "+15551509135")
	reader := mustUser(t, s, "+15551509136")
	deleted := mustUser(t, s, "+15551509137")
	chat := chatWith(t, s, live, reader, deleted)
	sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: live.ID, Text: "live", RandomID: 1})
	sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: deleted.ID, Text: "deleted", RandomID: 2})
	tombstoneUser(t, s, deleted.ID)
	result, err := s.ReadChatHistory(ctx, reader.ID, chat.ID, 2)
	if err != nil || result.Pts != 3 || result.PtsCount != 1 || !slices.Equal(result.NotifyUserIDs, []int64{reader.ID, live.ID}) {
		t.Errorf("read result = %+v, %v", result, err)
	}
	if d := dialogOf(t, s, reader.ID, chat.ID); d.ReadInboxMaxID != 2 || d.UnreadCount != 0 {
		t.Errorf("reader dialog = %+v", d)
	}
	if d := dialogOf(t, s, live.ID, chat.ID); d.ReadOutboxMaxID != 1 {
		t.Errorf("live sender dialog = %+v", d)
	}
	if d := dialogOf(t, s, deleted.ID, chat.ID); d.ReadOutboxMaxID != 0 {
		t.Errorf("deleted sender dialog = %+v", d)
	}
	if _, receipts, err := s.ChatReadParticipantsForMessage(ctx, deleted.ID, chat.ID, 2); err != nil || len(receipts) != 0 {
		t.Errorf("deleted sender receipts = %v, %v", receipts, err)
	}
	assertDeletedOwnerUnchanged(t, s, deleted.ID, 2)
}

func TestDeletedUserChatInfoRecipients(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	creator := mustUser(t, s, "+15551509161")
	member := mustUser(t, s, "+15551509162")
	deleted := mustUser(t, s, "+15551509163")
	chat := chatWith(t, s, creator, member, deleted)
	_, pending, err := s.SetChatAdmin(ctx, chat.ID, member.ID, creator.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	tombstoneUser(t, s, deleted.ID)
	want := []int64{creator.ID, member.ID}
	if got, err := s.ChatAdminEventRecipientsByEvent(ctx, pending); err != nil || !slices.Equal(got, want) {
		t.Errorf("pending admin recipients = %v, %v, want %v", got, err, want)
	}
	if markers, err := s.ChatAdminMarkersForMember(ctx, deleted.ID, 10); err != nil || len(markers) != 0 {
		t.Errorf("pending replay = %v, %v", markers, err)
	}
	changed, event, err := s.SetChatAdmin(ctx, chat.ID, member.ID, creator.ID, false)
	if err != nil || !changed {
		t.Fatalf("admin change = %v, %v", changed, err)
	}
	// A read filter alone would hide new writes to the deleted owner.
	var pushID, replayID int64
	if err := store.StoreDBTXForTest(s).QueryRow(ctx, `SELECT r.event_id, m.event_id
		FROM chat_admin_event_recipients r
		JOIN chat_admin_state_markers m USING (owner_id, chat_id, target_id)
		WHERE r.owner_id = $1`, deleted.ID).Scan(&pushID, &replayID); err != nil || pushID != pending || replayID != pending {
		t.Errorf("deleted owner push and replay IDs = %d, %d, %v, want unchanged %d", pushID, replayID, err, pending)
	}
	if got, err := s.ChatAdminEventRecipientsByEvent(ctx, event); err != nil || !slices.Equal(got, want) {
		t.Errorf("admin recipients = %v, %v, want %v", got, err, want)
	}
	for id, count := range map[int64]int{creator.ID: 1, member.ID: 1, deleted.ID: 0} {
		markers, err := s.ChatAdminMarkersForMember(ctx, id, 10)
		if err != nil || len(markers) != count || (count == 1 && markers[0].EventID != event) {
			t.Errorf("owner %d replay = %v, %v", id, markers, err)
		}
	}
	if changed, got, err := s.SetChatAbout(ctx, chat.ID, creator.ID, "updated"); err != nil || !changed || !slices.Equal(got, want) {
		t.Errorf("about changed = %v, recipients = %v, %v, want %v", changed, got, err, want)
	}
}

func TestDeletedUserExpiryCleanup(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	live := mustUser(t, s, "+15551509164")
	deleted := mustUser(t, s, "+15551509165")
	send(t, s, live, deleted, "expires", 1)
	tombstoneUser(t, s, deleted.ID)
	if err := store.StoreExecDialectSQLForTest(ctx, s,
		"UPDATE messages SET expires_at = now() - interval '1 second'",
		"UPDATE messages SET expires_at = 1700000000000000"); err != nil {
		t.Fatal(err)
	}
	notifications := store.RecordNotificationsForTest(s)
	if count, more, err := s.SweepExpiredMessageCopies(ctx, 10); err != nil || more || count != 2 {
		t.Fatalf("expired = %d, more = %v, err = %v", count, more, err)
	}
	if count, _, err := s.SweepExpiredMessageCopies(ctx, 10); err != nil || count != 0 {
		t.Errorf("repeat sweep = %d, %v", count, err)
	}
	assertDeletedOwnerUnchanged(t, s, deleted.ID, 1)
	if events := eventsOf(t, s, live.ID, 1); len(events) != 1 || events[0].Type != store.EventDelete || ptsOf(t, s, live.ID) != 2 {
		t.Errorf("live expiry events = %+v", events)
	}
	want := store.Notification{Channel: store.ChannelUpdates, Payload: strconv.FormatInt(live.ID, 10)}
	if got := notifications(); !slices.Equal(got, []store.Notification{want}) {
		t.Errorf("expiry notifications = %v, want %v", got, want)
	}
}
