package store_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/teagramhq/teagram-server/internal/store"
)

func publicStoreChannel(t *testing.T, s *store.Store, creatorID int64, username string, megagroup bool) store.Channel {
	t.Helper()
	ctx := context.Background()
	channel, err := s.CreateChannel(ctx, creatorID, username, "", megagroup)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	if err := s.EditChannelUsername(ctx, channel.ID, creatorID, username); err != nil {
		t.Fatalf("set username: %v", err)
	}
	return channel
}

func markAccountDeleted(t *testing.T, s *store.Store, userID int64) {
	t.Helper()
	if err := store.StoreExecDialectSQLForTest(context.Background(), s,
		`UPDATE users SET deleted_at = now() WHERE id = $1`,
		`UPDATE users SET deleted_at = sqlite_now_unix_micros() WHERE id = $1`,
		userID,
	); err != nil {
		t.Fatalf("delete account: %v", err)
	}
}

func postIDs(msgs []store.ChannelMessage) []int64 {
	ids := make([]int64, len(msgs))
	for i, m := range msgs {
		ids[i] = m.LocalID
	}
	return ids
}

// A non-member's history pages are the pages of a member with no history floor,
// with or without an expired backlog waiting to be swept.
func TestPublicChannelHistoryMatchesMemberHistory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	creator := mustUser(t, s, "+15556630001")
	reader := mustUser(t, s, "+15556630002")
	channel := publicStoreChannel(t, s, creator.ID, "publicpages", false)
	for i := range 12 {
		if _, _, _, err := s.PostChannelMessage(ctx, channel.ID, creator.ID, "post", int64(100+i), nil, 0); err != nil {
			t.Fatalf("post: %v", err)
		}
	}

	compare := func(label string) {
		t.Helper()
		for name, p := range map[string]struct{ offsetID, offsetDate, addOffset, maxID, minID int64 }{
			"newest":      {},
			"seek":        {offsetID: 8},
			"skip":        {addOffset: 2},
			"around":      {offsetID: 8, addOffset: -2},
			"date":        {offsetDate: 1 << 31},
			"date around": {offsetDate: 1, addOffset: -3},
			"bounded":     {maxID: 11, minID: 2},
		} {
			member, memberCount, err := s.ChannelHistoryWithOffset(ctx, channel.ID, creator.ID, p.offsetID, p.offsetDate, p.addOffset, p.maxID, p.minID, 4)
			if err != nil {
				t.Fatalf("%s %s member: %v", label, name, err)
			}
			read, err := s.PublicChannelHistory(ctx, channel.ID, reader.ID, p.offsetID, p.offsetDate, p.addOffset, p.maxID, p.minID, 4)
			if err != nil {
				t.Fatalf("%s %s public: %v", label, name, err)
			}
			if !slices.Equal(postIDs(read.Messages), postIDs(member)) || read.Count != memberCount {
				t.Errorf("%s %s = %v of %d, member sees %v of %d",
					label, name, postIDs(read.Messages), read.Count, postIDs(member), memberCount)
			}
			if len(member) == 0 {
				t.Errorf("%s %s compared two empty pages", label, name)
			}
		}
	}
	compare("plain")

	// Expire more posts than stay unexpired, so the backlog-skipping pages run.
	expire := func(when, sqliteWhen string, from, to int64) {
		t.Helper()
		if err := store.StoreExecDialectSQLForTest(ctx, s,
			`UPDATE channel_messages SET ttl_period = 86400, expires_at = now() `+when+` WHERE channel_id = $1 AND local_id BETWEEN $2 AND $3`,
			`UPDATE channel_messages SET ttl_period = 86400, expires_at = sqlite_now_unix_micros() `+sqliteWhen+` WHERE channel_id = $1 AND local_id BETWEEN $2 AND $3`,
			channel.ID, from, to,
		); err != nil {
			t.Fatalf("expire posts: %v", err)
		}
	}
	expire(`- interval '1 hour'`, `- 3600000000`, 3, 7)
	expire(`+ interval '1 hour'`, `+ 3600000000`, 9, 10)
	compare("expired backlog")
}

func TestPublicChannelReadNeedsAPublicChannelAndNoParticipantRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	creator := mustUser(t, s, "+15556630101")
	reader := mustUser(t, s, "+15556630102")

	check := func(label string, channelID, userID int64, want bool) {
		t.Helper()
		got, err := s.IsPublicChannelReader(ctx, channelID, userID)
		if err != nil || got != want {
			t.Errorf("%s: IsPublicChannelReader = %v, %v, want %v", label, got, err, want)
		}
		reads := map[string]func() error{
			"channel": func() error { _, err := s.PublicChannel(ctx, channelID, userID); return err },
			"history": func() error {
				_, err := s.PublicChannelHistory(ctx, channelID, userID, 0, 0, 0, 0, 0, 10)
				return err
			},
			"messages": func() error {
				_, err := s.PublicChannelMessages(ctx, channelID, userID, []int64{1})
				return err
			},
			"difference": func() error {
				_, err := s.PublicChannelDifference(ctx, channelID, userID, 0, 10)
				return err
			},
		}
		for name, read := range reads {
			err := read()
			if want && err != nil {
				t.Errorf("%s: %s: %v", label, name, err)
			}
			if !want && !errors.Is(err, store.ErrNotMember) {
				t.Errorf("%s: %s = %v, want ErrNotMember", label, name, err)
			}
		}
	}

	channel := publicStoreChannel(t, s, creator.ID, "publicgate", true)
	check("public supergroup", channel.ID, reader.ID, true)
	check("member", channel.ID, creator.ID, false)
	check("unknown channel", channel.ID+1, reader.ID, false)

	deleted := mustUser(t, s, "+15556630103")
	check("live account", channel.ID, deleted.ID, true)
	markAccountDeleted(t, s, deleted.ID)
	check("deleted account", channel.ID, deleted.ID, false)

	if err := store.StoreExecDialectSQLForTest(ctx, s,
		`UPDATE channels SET pre_history_hidden = true WHERE id = $1`,
		`UPDATE channels SET pre_history_hidden = 1 WHERE id = $1`,
		channel.ID,
	); err != nil {
		t.Fatalf("hide history: %v", err)
	}
	check("hidden earlier history", channel.ID, reader.ID, false)

	private, err := s.CreateChannel(ctx, creator.ID, "private", "", false)
	if err != nil {
		t.Fatalf("create private channel: %v", err)
	}
	check("private", private.ID, reader.ID, false)

	gone := publicStoreChannel(t, s, creator.ID, "publicgone", false)
	if _, err := s.DeleteChannel(ctx, gone.ID, creator.ID); err != nil {
		t.Fatalf("delete channel: %v", err)
	}
	check("deleted", gone.ID, reader.ID, false)
}

func TestPublicChannelFileAccess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	creator := mustUser(t, s, "+15556630201")
	reader := mustUser(t, s, "+15556630202")
	channel := publicStoreChannel(t, s, creator.ID, "publicfiles", false)

	file, err := s.AllocateFile(ctx, creator.ID, 8, "image/jpeg", "photo.jpg", bigQuota)
	if err != nil {
		t.Fatalf("allocate file: %v", err)
	}
	if _, err := store.StoreDBTXForTest(s).Exec(ctx, `
		INSERT INTO photo_derivatives (file_id, m_width, m_height, m_size, m_bytes, stripped)
		VALUES ($1, 320, 240, 7, $2, $3)`, file.ID, []byte("preview"), []byte{1, 1, 1}); err != nil {
		t.Fatalf("insert small size: %v", err)
	}
	if err := store.StoreExecDialectSQLForTest(ctx, s,
		`UPDATE files SET stored = true, media_kind = 'photo', width = 640, height = 480,
		 subtype_rights = ARRAY['send_photos']::text[] WHERE id = $1`,
		`UPDATE files SET stored = true, media_kind = 'photo', width = 640, height = 480,
		 subtype_rights = '["send_photos"]' WHERE id = $1`,
		file.ID,
	); err != nil {
		t.Fatalf("publish file: %v", err)
	}
	post, _, _, err := s.PostChannelMessage(ctx, channel.ID, creator.ID, "", 1, &file.ID, 0)
	if err != nil {
		t.Fatalf("post file: %v", err)
	}

	check := func(label string, want bool) {
		t.Helper()
		_, fileErr := s.FileForDownload(ctx, file.ID, file.AccessHash, reader.ID)
		_, sizeErr := s.PhotoDerivativeForDownload(ctx, file.ID, file.AccessHash, reader.ID)
		chunk, chunkErr := s.PhotoDerivativeChunkForDownload(ctx, file.ID, file.AccessHash, reader.ID, 0, 7)
		for name, err := range map[string]error{"file": fileErr, "small size": sizeErr, "small size bytes": chunkErr} {
			if want && err != nil {
				t.Errorf("%s: %s: %v", label, name, err)
			}
			if !want && !errors.Is(err, store.ErrFileNotFound) {
				t.Errorf("%s: %s = %v, want ErrFileNotFound", label, name, err)
			}
		}
		if want && string(chunk) != "preview" {
			t.Errorf("%s: bytes = %q", label, chunk)
		}
	}
	check("public post", true)

	if _, _, err := s.DeleteChannelMessages(ctx, channel.ID, creator.ID, []int64{post.LocalID}); err != nil {
		t.Fatalf("delete post: %v", err)
	}
	check("post deleted", false)

	if _, _, _, err := s.PostChannelMessage(ctx, channel.ID, creator.ID, "", 2, &file.ID, 0); err != nil {
		t.Fatalf("post file again: %v", err)
	}
	check("posted again", true)

	gone := mustUser(t, s, "+15556630203")
	if _, err := s.FileForDownload(ctx, file.ID, file.AccessHash, gone.ID); err != nil {
		t.Fatalf("live account: %v", err)
	}
	markAccountDeleted(t, s, gone.ID)
	_, fileErr := s.FileForDownload(ctx, file.ID, file.AccessHash, gone.ID)
	_, sizeErr := s.PhotoDerivativeForDownload(ctx, file.ID, file.AccessHash, gone.ID)
	_, chunkErr := s.PhotoDerivativeChunkForDownload(ctx, file.ID, file.AccessHash, gone.ID, 0, 7)
	for name, err := range map[string]error{"file": fileErr, "small size": sizeErr, "small size bytes": chunkErr} {
		if !errors.Is(err, store.ErrFileNotFound) {
			t.Errorf("deleted account: %s = %v, want ErrFileNotFound", name, err)
		}
	}

	if err := s.EditChannelUsername(ctx, channel.ID, creator.ID, ""); err != nil {
		t.Fatalf("remove username: %v", err)
	}
	check("username removed", false)
}

// A member read that loses its access before it runs is refused, not answered
// with an empty page.
func TestPublicChannelMemberHistoryLostAccessIsNotMember(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	creator := mustUser(t, s, "+15556630301")
	outsider := mustUser(t, s, "+15556630302")
	private, err := s.CreateChannel(ctx, creator.ID, "private", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	if _, _, err := s.ChannelHistoryWithOffset(ctx, private.ID, outsider.ID, 0, 0, 0, 0, 0, 10); !errors.Is(err, store.ErrNotMember) {
		t.Errorf("history without a participant row = %v, want ErrNotMember", err)
	}
	// The member read never falls through to what a public channel serves.
	public := publicStoreChannel(t, s, creator.ID, "memberonlyread", false)
	if msgs, _, err := s.ChannelHistoryWithOffset(ctx, public.ID, outsider.ID, 0, 0, 0, 0, 0, 10); !errors.Is(err, store.ErrNotMember) {
		t.Errorf("member history of a public channel without a row = %v, %v, want ErrNotMember", postIDs(msgs), err)
	}
}

// A non-member's page shows each poll as the same account saw it as a member:
// its votes, the closed state, and the quiz answer only where it is revealed.
func TestPublicChannelPollsMatchMemberPollViews(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	creator := mustUser(t, s, "+15556630501")
	reader := mustUser(t, s, "+15556630502")
	channel := publicStoreChannel(t, s, creator.ID, "publicpolls", true)
	hash, err := s.CreateChannelInvite(ctx, channel.ID, creator.ID)
	if err != nil {
		t.Fatalf("invite: %v", err)
	}
	if _, _, err := s.JoinChannelByInvite(ctx, hash, reader.ID); err != nil {
		t.Fatalf("join: %v", err)
	}

	quiz := ordinaryPollDraft()
	quiz.Quiz = true
	quiz.Answers[1].Correct = true
	quiz.Solution = []byte("because")
	several := ordinaryPollDraft()
	several.MultipleChoice = true
	several.PublicVoters = true

	cases := []struct {
		name  string
		draft store.PollDraft
		vote  [][]byte
		close bool
	}{
		{name: "unvoted", draft: ordinaryPollDraft()},
		{name: "unvoted quiz", draft: quiz},
		{name: "voted quiz", draft: quiz, vote: [][]byte{[]byte("a")}},
		{name: "closed quiz", draft: quiz, close: true},
		{name: "voted several", draft: several, vote: [][]byte{[]byte("a"), []byte("b")}},
	}
	refs := make([]store.PollMessageRef, len(cases))
	for i, tc := range cases {
		post, _, _, _, err := s.PostChannelPollAs(ctx, channel.ID, creator.ID, int64(i+1), tc.name, tc.draft, 0, store.QuoteRequest{})
		if err != nil {
			t.Fatalf("%s: post: %v", tc.name, err)
		}
		refs[i] = store.PollMessageRef{PeerType: store.PeerTypeChannel, PeerID: channel.ID, LocalID: post.LocalID}
		// A second voter, so counts differ from the reader's own choice.
		if _, err := s.CastPollVote(ctx, creator.ID, refs[i], [][]byte{[]byte("b")}); err != nil {
			t.Fatalf("%s: creator vote: %v", tc.name, err)
		}
		if tc.vote != nil {
			if _, err := s.CastPollVote(ctx, reader.ID, refs[i], tc.vote); err != nil {
				t.Fatalf("%s: vote: %v", tc.name, err)
			}
		}
		if tc.close {
			if _, err := s.ClosePoll(ctx, creator.ID, refs[i]); err != nil {
				t.Fatalf("%s: close: %v", tc.name, err)
			}
		}
	}

	member := make([]store.Poll, len(cases))
	for i, tc := range cases {
		if member[i], err = s.PollForMessage(ctx, reader.ID, refs[i]); err != nil {
			t.Fatalf("%s: member view: %v", tc.name, err)
		}
	}
	if left, err := s.LeaveChannel(ctx, channel.ID, reader.ID); err != nil || !left {
		t.Fatalf("leave: left=%v err=%v", left, err)
	}
	read, err := s.PublicChannelHistory(ctx, channel.ID, reader.ID, 0, 0, 0, 0, 0, len(cases))
	if err != nil {
		t.Fatalf("public history: %v", err)
	}
	shown := map[int64]*store.Poll{}
	for _, m := range read.Messages {
		shown[m.LocalID] = m.Poll
	}
	for i, tc := range cases {
		got := shown[refs[i].LocalID]
		if got == nil {
			t.Errorf("%s: no poll shown", tc.name)
			continue
		}
		if !reflect.DeepEqual(*got, member[i]) {
			t.Errorf("%s: shown %+v, member saw %+v", tc.name, *got, member[i])
		}
	}
}

// The batch read of a page's polls shows each viewer what PollForMessage does:
// nothing to an outsider or a banned member, and nothing before the history a
// member joined at.
func TestChannelPollViewsKeepMemberAndHistoryChecks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	creator := mustUser(t, s, "+15555662051")
	late := mustUser(t, s, "+15555662052")
	banned := mustUser(t, s, "+15555662053")
	outsider := mustUser(t, s, "+15555662054")
	channel, err := s.CreateChannel(ctx, creator.ID, "poll views", "", true)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	hash, err := s.CreateChannelInvite(ctx, channel.ID, creator.ID)
	if err != nil {
		t.Fatalf("invite: %v", err)
	}
	join := func(userID int64) {
		t.Helper()
		if _, _, err := s.JoinChannelByInvite(ctx, hash, userID); err != nil {
			t.Fatalf("join: %v", err)
		}
	}
	var ids []int64
	post := func() {
		t.Helper()
		message, _, _, _, err := s.PostChannelPollAs(ctx, channel.ID, creator.ID, int64(len(ids)+1), "", ordinaryPollDraft(), 0, store.QuoteRequest{})
		if err != nil {
			t.Fatalf("post poll: %v", err)
		}
		ids = append(ids, message.LocalID)
	}
	join(banned.ID)
	post()
	if _, _, _, err = s.SetChannelPreHistoryHidden(ctx, channel.ID, creator.ID, true); err != nil {
		t.Fatalf("hide history: %v", err)
	}
	join(late.ID)
	post()
	if err = s.SetChannelBan(ctx, channel.ID, creator.ID, banned.ID, nil, true); err != nil {
		t.Fatalf("ban: %v", err)
	}

	for name, c := range map[string]struct {
		viewerID int64
		want     []int64
	}{
		"creator":     {viewerID: creator.ID, want: ids},
		"late member": {viewerID: late.ID, want: ids[1:]},
		"banned":      {viewerID: banned.ID},
		"outsider":    {viewerID: outsider.ID},
	} {
		views, err := s.ChannelPollViews(ctx, c.viewerID, channel.ID, ids)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(views) != len(c.want) {
			t.Fatalf("%s: %d polls, want %d", name, len(views), len(c.want))
		}
		for _, id := range c.want {
			single, err := s.PollForMessage(ctx, c.viewerID, store.PollMessageRef{PeerType: store.PeerTypeChannel, PeerID: channel.ID, LocalID: id})
			if err != nil {
				t.Fatalf("%s: single view of %d: %v", name, id, err)
			}
			if views[id] == nil || !reflect.DeepEqual(*views[id], single) {
				t.Fatalf("%s: batch view of %d = %+v, single %+v", name, id, views[id], single)
			}
		}
	}
}
