package store_test

import (
	"context"
	"slices"
	"testing"

	"github.com/teagramhq/teagram-server/internal/store"
)

func TestSearchMessagesDialectParityCases(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15551260101")
	peer := mustUser(t, s, "+15551260102")

	first := send(t, s, owner, peer, "red fox crossing", 6101)
	second := send(t, s, owner, peer, "red fox sleeping", 6102)
	third := send(t, s, owner, peer, "red bird crossing", 6103)
	hyphenated := send(t, s, owner, peer, "red-fox landing", 6104)

	for _, tc := range []struct {
		name    string
		query   string
		wantIDs []int64
	}{
		{name: "multiple words", query: "red fox", wantIDs: []int64{hyphenated.LocalID, second.LocalID, first.LocalID}},
		{name: "hyphenated word component", query: "fox", wantIDs: []int64{hyphenated.LocalID, second.LocalID, first.LocalID}},
		{name: "single word", query: "crossing", wantIDs: []int64{third.LocalID, first.LocalID}},
		{name: "prefix term", query: "cross", wantIDs: nil},
		{name: "no match", query: "zzzz-no-such-message", wantIDs: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.SearchMessages(ctx, owner.ID, store.PeerTypeUser, peer.ID, tc.query, 0, 10)
			if err != nil {
				t.Fatalf("search %q: %v", tc.query, err)
			}
			gotIDs := make([]int64, len(got))
			for i, message := range got {
				gotIDs[i] = message.LocalID
			}
			if !slices.Equal(gotIDs, tc.wantIDs) {
				t.Fatalf("search %q ids = %v, want %v", tc.query, gotIDs, tc.wantIDs)
			}
		})
	}
}

func TestSearchFilteredMessagesUsesFTS5ForText(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15551260111")
	peer := mustUser(t, s, "+15551260112")
	want := send(t, s, peer, owner, "red fox at https://example.com", 6111)
	send(t, s, peer, owner, "red fox with no link", 6112)

	hits, count, err := s.SearchFilteredMessages(ctx, owner.ID, store.PeerTypeUser, peer.ID,
		"fox", store.MediaSearchFilterURL, 0, 0, 0, 0, 10)
	if err != nil {
		t.Fatalf("filtered search: %v", err)
	}
	if count != 1 || len(hits) != 1 || hits[0].Text != want.Text {
		t.Fatalf("filtered search = (%d, %v), want one URL hit %q", count, hits, want.Text)
	}
}

func TestMessageSearchFTS5TracksMessageChanges(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15551260121")
	peer := mustUser(t, s, "+15551260122")
	send(t, s, peer, owner, "searchable before token", 6121)

	before, err := s.SearchMessages(ctx, owner.ID, store.PeerTypeUser, peer.ID, "before", 0, 10)
	if err != nil || len(before) != 1 {
		t.Fatalf("initial search = %d rows, err %v", len(before), err)
	}
	if err := store.ExecStoreSQLForTest(ctx, s,
		`UPDATE messages SET message = $1 WHERE owner_id = $2 AND local_id = $3`,
		"searchable after token", owner.ID, before[0].LocalID); err != nil {
		t.Fatalf("update message: %v", err)
	}
	oldTerm, err := s.SearchMessages(ctx, owner.ID, store.PeerTypeUser, peer.ID, "before", 0, 10)
	if err != nil || len(oldTerm) != 0 {
		t.Fatalf("old term search = %d rows, err %v, want none", len(oldTerm), err)
	}
	after, err := s.SearchMessages(ctx, owner.ID, store.PeerTypeUser, peer.ID, "after", 0, 10)
	if err != nil || len(after) != 1 {
		t.Fatalf("updated term search = %d rows, err %v, want one", len(after), err)
	}
	if err := store.ExecStoreSQLForTest(ctx, s,
		`DELETE FROM messages WHERE owner_id = $1 AND local_id = $2`, owner.ID, after[0].LocalID); err != nil {
		t.Fatalf("delete message: %v", err)
	}
	deleted, err := s.SearchMessages(ctx, owner.ID, store.PeerTypeUser, peer.ID, "after", 0, 10)
	if err != nil || len(deleted) != 0 {
		t.Fatalf("deleted term search = %d rows, err %v, want none", len(deleted), err)
	}
}

func TestSearchFilteredChannelPostsUsesFTS5ForText(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15551260131")
	channelID := owner.ID
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{query: `INSERT INTO channels (id, title, creator_id, megagroup) VALUES ($1, 'search links', $2, false)`, args: []any{channelID, owner.ID}},
		{query: `INSERT INTO channel_state (channel_id, pts, next_local_id) VALUES ($1, 1, 2)`, args: []any{channelID}},
		{query: `INSERT INTO channel_participants (channel_id, user_id, role, join_pts) VALUES ($1, $2, 2, 1)`, args: []any{channelID, owner.ID}},
		{query: `INSERT INTO channel_messages (channel_id, local_id, from_id, message) VALUES ($1, 1, $2, 'link https://example.com')`, args: []any{channelID, owner.ID}},
		{query: `INSERT INTO channel_messages (channel_id, local_id, from_id, message) VALUES ($1, 2, $2, 'plain message')`, args: []any{channelID, owner.ID}},
	} {
		if err := store.ExecStoreSQLForTest(ctx, s, statement.query, statement.args...); err != nil {
			t.Fatalf("seed channel search: %v", err)
		}
	}

	hits, count, err := s.SearchFilteredChannelPosts(ctx, owner.ID, channelID, "link", store.MediaSearchFilterURL, 0, 10)
	if err != nil {
		t.Fatalf("filtered channel search: %v", err)
	}
	if count != 1 || len(hits) != 1 || hits[0].LocalID != 1 {
		t.Fatalf("filtered channel search = (%d, %v), want post 1", count, hits)
	}
	textHits, err := s.SearchChannelPosts(ctx, owner.ID, channelID, "link", 0, 10)
	if err != nil {
		t.Fatalf("channel text search: %v", err)
	}
	if len(textHits) != 1 || textHits[0].LocalID != 1 {
		t.Fatalf("channel text search = %v, want post 1", textHits)
	}
}

func TestSearchContactsUsesFTS5Names(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15551260141")
	peer := mustUser(t, s, "+15551260142")
	send(t, s, peer, owner, "contact search dialog", 6141)
	if err := store.ExecStoreSQLForTest(ctx, s,
		`UPDATE users SET first_name = $1, last_name = $2 WHERE id = $3`, "Mina", "Fox", peer.ID); err != nil {
		t.Fatalf("set contact name: %v", err)
	}

	hits, err := s.SearchContacts(ctx, owner.ID, "mina fox", 10)
	if err != nil {
		t.Fatalf("search contacts: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != peer.ID {
		t.Fatalf("contact hits = %v, want user %d", hits, peer.ID)
	}
}

func TestSearchContactsIncludesDialogsWithoutMessages(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15551260149")
	if err := store.ExecStoreSQLForTest(ctx, s,
		`UPDATE users SET first_name = $1, last_name = $2 WHERE id = $3`, "Mina", "Fox", owner.ID); err != nil {
		t.Fatalf("set contact name: %v", err)
	}
	if err := store.ExecStoreSQLForTest(ctx, s,
		`INSERT INTO dialogs (owner_id, peer_type, peer_id, top_message) VALUES ($1, 1, $1, 0)`, owner.ID); err != nil {
		t.Fatalf("seed empty self dialog: %v", err)
	}

	hits, err := s.SearchContacts(ctx, owner.ID, "mina fox", 10)
	if err != nil {
		t.Fatalf("search contacts: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != owner.ID {
		t.Fatalf("contact hits = %v, want dialog peer %d without a message", hits, owner.ID)
	}
}

func TestSearchPinnedChatMessageUsesFTS5ForViewerCopy(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15551260145")
	member := mustUser(t, s, "+15551260146")
	chatID := owner.ID
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{query: `INSERT INTO chats (id, title, creator_id, pinned_message_id) VALUES ($1, 'pinned search', $2, 1)`, args: []any{chatID, owner.ID}},
		{query: `INSERT INTO chat_participants (chat_id, user_id, inviter_id) VALUES ($1, $2, $2)`, args: []any{chatID, owner.ID}},
		{query: `INSERT INTO chat_participants (chat_id, user_id, inviter_id) VALUES ($1, $2, $3)`, args: []any{chatID, member.ID, owner.ID}},
		{query: `INSERT INTO messages (owner_id, local_id, peer_id, from_id, message, "out", peer_type, fanout_id) VALUES ($1, 1, $2, $3, 'pinned red fox', false, 2, 6145)`, args: []any{owner.ID, chatID, owner.ID}},
		{query: `INSERT INTO messages (owner_id, local_id, peer_id, from_id, message, "out", peer_type, fanout_id) VALUES ($1, 1, $2, $3, 'pinned red fox', false, 2, 6145)`, args: []any{member.ID, chatID, owner.ID}},
	} {
		if err := store.ExecStoreSQLForTest(ctx, s, statement.query, statement.args...); err != nil {
			t.Fatalf("seed pinned chat message: %v", err)
		}
	}

	hits, err := s.SearchPinnedChatMessageForOwner(ctx, chatID, member.ID, "red fox", 0, 10)
	if err != nil {
		t.Fatalf("search pinned chat message: %v", err)
	}
	if len(hits) != 1 || hits[0].Text != "pinned red fox" {
		t.Fatalf("pinned chat hits = %v, want the viewer's pinned copy", hits)
	}
}

func TestSearchPublicAndMemberChannelsUsesFTS5Titles(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15551260151")
	publicID := owner.ID
	privateID := owner.ID + 1
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{query: `INSERT INTO channels (id, title, creator_id, megagroup, publicly_discoverable) VALUES ($1, 'open source news', $2, false, true)`, args: []any{publicID, owner.ID}},
		{query: `INSERT INTO channels (id, title, creator_id, megagroup, publicly_discoverable) VALUES ($1, 'open source private', $2, false, false)`, args: []any{privateID, owner.ID}},
		{query: `INSERT INTO channel_state (channel_id, pts, next_local_id) VALUES ($1, 1, 2)`, args: []any{publicID}},
		{query: `INSERT INTO channel_state (channel_id, pts, next_local_id) VALUES ($1, 1, 2)`, args: []any{privateID}},
		{query: `INSERT INTO channel_participants (channel_id, user_id, role, join_pts) VALUES ($1, $2, 2, 1)`, args: []any{publicID, owner.ID}},
		{query: `INSERT INTO channel_participants (channel_id, user_id, role, join_pts) VALUES ($1, $2, 2, 1)`, args: []any{privateID, owner.ID}},
		{query: `INSERT INTO channel_messages (channel_id, local_id, from_id, message) VALUES ($1, 1, $2, 'open source post')`, args: []any{publicID, owner.ID}},
		{query: `INSERT INTO usernames (handle, owner_type, owner_id) VALUES ('open_news', 'channel', $1)`, args: []any{publicID}},
		{query: `INSERT INTO usernames (handle, owner_type, owner_id) VALUES ('open_private', 'channel', $1)`, args: []any{privateID}},
		{query: `UPDATE users SET first_name = 'Mina', last_name = 'Fox' WHERE id = $1`, args: []any{owner.ID}},
	} {
		if err := store.ExecStoreSQLForTest(ctx, s, statement.query, statement.args...); err != nil {
			t.Fatalf("seed channel search: %v", err)
		}
	}

	public, err := s.SearchPublicChannels(ctx, "open source", 10)
	if err != nil {
		t.Fatalf("search public channels: %v", err)
	}
	if len(public) != 1 || public[0].Channel.ID != publicID {
		t.Fatalf("public channel hits = %v, want %d", public, publicID)
	}
	member, err := s.SearchMemberChannels(ctx, owner.ID, "open source", 10)
	if err != nil {
		t.Fatalf("search member channels: %v", err)
	}
	if len(member) != 2 || member[0].Channel.ID != publicID || member[1].Channel.ID != privateID {
		t.Fatalf("member channel hits = %v, want %d and %d", member, publicID, privateID)
	}
	participants, found, err := s.ChannelParticipantsPageForViewer(ctx, publicID, owner.ID,
		store.ChannelParticipantFilterSearch, "mina", 0, 10)
	if err != nil {
		t.Fatalf("search channel participants: %v", err)
	}
	if !found || participants.Count != 1 || len(participants.Participants) != 1 || participants.Participants[0].UserID != owner.ID {
		t.Fatalf("participant search = (found %v, count %d, rows %v), want owner %d", found, participants.Count, participants.Participants, owner.ID)
	}
	global := searchGlobal(t, s, owner.ID, "open source", nil, 10)
	if len(global) != 1 || global[0].Post == nil || global[0].Post.ChannelID != publicID {
		t.Fatalf("global channel hits = %+v, want the post from %d", global, publicID)
	}
	if err := store.ExecStoreSQLForTest(ctx, s,
		`UPDATE channels SET pinned_message_id = 1 WHERE id = $1`, publicID); err != nil {
		t.Fatalf("pin channel post: %v", err)
	}
	pinned, err := s.SearchPinnedChannelPost(ctx, owner.ID, publicID, "open source", 0, 10)
	if err != nil {
		t.Fatalf("search pinned channel post: %v", err)
	}
	if len(pinned) != 1 || pinned[0].LocalID != 1 {
		t.Fatalf("pinned channel hits = %v, want post 1", pinned)
	}
}
