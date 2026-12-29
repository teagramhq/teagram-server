package store_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/store"
)

var globalMediaFilters = []struct {
	name   string
	filter store.MediaSearchFilter
	// kind is a mediaWorld message the filter matches.
	kind string
	// hits is how many of mediaWorld's messages of each chat the filter matches.
	hits int
}{
	{name: "document", filter: store.MediaSearchFilterDocument, kind: "doc", hits: 6},
	{name: "photo", filter: store.MediaSearchFilterPhoto, kind: "photo", hits: 1},
	{name: "video", filter: store.MediaSearchFilterVideo, kind: "video", hits: 2},
	{name: "gif", filter: store.MediaSearchFilterGif, kind: "gifvideo", hits: 1},
	{name: "round_voice", filter: store.MediaSearchFilterRoundVoice, kind: "voice", hits: 2},
	{name: "music", filter: store.MediaSearchFilterMusic, kind: "music", hits: 1},
	{name: "photo_video", filter: store.MediaSearchFilterPhotoVideo, kind: "photo", hits: 3},
	{name: "url", filter: store.MediaSearchFilterURL, kind: "link", hits: 1},
}

// mediaWorld is a caller with a private chat, a basic group and a channel, each
// holding one message of every kind plus one plain text message.
type mediaWorld struct {
	s       *store.Store
	caller  store.User
	other   store.User
	chat    store.Chat
	channel store.Channel
	rid     int64
}

func newMediaWorld(t *testing.T) *mediaWorld {
	t.Helper()
	ctx := context.Background()
	s := open(t)
	w := &mediaWorld{s: s, caller: mustUser(t, s, "+15551348001"), other: mustUser(t, s, "+15551348002"), rid: 48000}
	chat, err := s.CreateChat(ctx, w.other.ID, "Media group", []int64{w.caller.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	w.chat = chat
	channel, err := s.CreateChannel(ctx, w.other.ID, "Media channel", "", true)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	w.channel = channel
	channelJoinInvite(t, s, channel.ID, w.other.ID, w.caller.ID)

	for _, kind := range []string{"doc", "photo", "video", "gifvideo", "voice", "round", "music", "link", "plain"} {
		text := kind + " item"
		if kind == "link" {
			text = "see https://example.org/page item"
		}
		w.private(t, text, w.file(t, kind))
		w.group(t, text, w.file(t, kind))
		w.post(t, text, w.file(t, kind))
	}
	return w
}

// file stores a file of the given kind uploaded by the other account, or
// returns 0 for a text-only kind.
func (w *mediaWorld) file(t *testing.T, kind string) int64 {
	t.Helper()
	ctx := context.Background()
	rights := map[string][]string{
		"doc":      {},
		"video":    {"send_videos"},
		"gifvideo": {"send_gifs", "send_videos"},
		"voice":    {"send_voices"},
		"round":    {"send_roundvideos"},
		"music":    {"send_audios"},
	}
	blobs := testBlobs(t)
	put := func(file store.File) error {
		_, err := blobs.Put(ctx, blob.Key(file.ID), bytes.NewReader([]byte("media byte")))
		return err
	}
	switch kind {
	case "link", "plain":
		return 0
	case "photo":
		file, err := w.s.AllocateAndCompletePhotoFile(ctx, w.other.ID, 10, "image/jpeg", "photo.jpg", int64(1)<<30,
			func(file store.File) (store.PhotoDimensions, error) {
				return store.PhotoDimensions{Width: 64, Height: 48}, put(file)
			})
		if err != nil {
			t.Fatalf("store photo: %v", err)
		}
		return file.ID
	default:
		file, err := w.s.AllocateAndCompleteFile(ctx, w.other.ID, 10, "application/octet-stream", kind, int64(1)<<30, rights[kind], nil, put)
		if err != nil {
			t.Fatalf("store %s: %v", kind, err)
		}
		return file.ID
	}
}

func (w *mediaWorld) next() int64 {
	w.rid++
	return w.rid
}

// private sends from the other account to the caller and returns the caller's copy id.
func (w *mediaWorld) private(t *testing.T, text string, fileID int64) int64 {
	t.Helper()
	msg, senderPts, recipientPts, duplicate, err := w.s.SendMessage(context.Background(), w.other.ID, w.caller.ID, text, w.next(), fileID, 0)
	if err != nil || duplicate || senderPts == 0 || recipientPts == 0 {
		t.Fatalf("send private %q: %v", text, err)
	}
	return msg.PeerLocalID
}

// group sends to the basic group and returns the sender's copy id.
func (w *mediaWorld) group(t *testing.T, text string, fileID int64) {
	t.Helper()
	if _, _, _, err := w.s.SendChatMessage(context.Background(), store.FanOut{
		ChatID: w.chat.ID, FromID: w.other.ID, Text: text, RandomID: w.next(), FileID: fileID,
	}); err != nil {
		t.Fatalf("send group %q: %v", text, err)
	}
}

func (w *mediaWorld) post(t *testing.T, text string, fileID int64) int64 {
	t.Helper()
	var file *int64
	if fileID != 0 {
		file = &fileID
	}
	msg, _, _, err := w.s.PostChannelMessage(context.Background(), w.channel.ID, w.other.ID, text, w.next(), file, 0)
	if err != nil {
		t.Fatalf("post %q: %v", text, err)
	}
	return msg.LocalID
}

// pages reads every page of the caller's media search.
func (w *mediaWorld) pages(t *testing.T, filter store.MediaSearchFilter, query string, limit int) []store.GlobalSearchHit {
	t.Helper()
	var all []store.GlobalSearchHit
	var cursor *store.GlobalSearchCursor
	for range 100 {
		page, err := w.s.SearchGlobalMedia(context.Background(), w.caller.ID, filter, query, cursor, limit)
		if err != nil {
			t.Fatalf("search global media: %v", err)
		}
		if len(page) == 0 {
			return all
		}
		if len(page) > limit {
			t.Fatalf("page of %d hits exceeds limit %d", len(page), limit)
		}
		all = append(all, page...)
		last := page[len(page)-1]
		cursor = &store.GlobalSearchCursor{Rate: last.Rate, PeerType: last.PeerType, PeerID: last.PeerID, MsgID: hitID(last)}
	}
	t.Fatal("paging did not end")
	return nil
}

// perChat is the oracle: what the filter gives in each of the caller's chats.
func (w *mediaWorld) perChat(t *testing.T, filter store.MediaSearchFilter, query string) []globalKey {
	t.Helper()
	ctx := context.Background()
	var out []globalKey
	for _, peer := range []struct {
		peerType store.PeerType
		peerID   int64
	}{{store.PeerTypeUser, w.other.ID}, {store.PeerTypeChat, w.chat.ID}} {
		msgs, _, err := w.s.SearchFilteredMessages(ctx, w.caller.ID, peer.peerType, peer.peerID, query, filter, 0, 0, 0, 0, 100)
		if err != nil {
			t.Fatalf("search chat: %v", err)
		}
		for _, m := range msgs {
			out = append(out, globalKey{peerType: peer.peerType, peerID: peer.peerID, msgID: m.LocalID})
		}
	}
	posts, _, err := w.s.SearchFilteredChannelPosts(ctx, w.caller.ID, w.channel.ID, query, filter, 0, 100)
	if err != nil {
		t.Fatalf("search channel: %v", err)
	}
	for _, p := range posts {
		out = append(out, globalKey{peerType: store.PeerTypeChannel, peerID: w.channel.ID, msgID: p.LocalID})
	}
	return out
}

func sortedKeys(keys []globalKey) []globalKey {
	out := slices.Clone(keys)
	slices.SortFunc(out, func(a, b globalKey) int {
		if a.peerType != b.peerType {
			return int(a.peerType) - int(b.peerType)
		}
		if a.peerID != b.peerID {
			return int(a.peerID - b.peerID)
		}
		return int(a.msgID - b.msgID)
	})
	return out
}

func hitDate(h store.GlobalSearchHit) time.Time {
	if h.Post != nil {
		return h.Post.Date
	}
	return h.Owned.Date
}

func TestSearchGlobalMediaPagesEachFilterAcrossEveryChatKind(t *testing.T) {
	t.Parallel()
	w := newMediaWorld(t)
	for _, test := range globalMediaFilters {
		t.Run(test.name, func(t *testing.T) {
			want := w.perChat(t, test.filter, "")
			if len(want) != 3*test.hits {
				t.Fatalf("per-chat search finds %d, want %d", len(want), 3*test.hits)
			}
			for _, limit := range []int{1, 2, 100} {
				hits := w.pages(t, test.filter, "", limit)
				if got := sortedKeys(keysOf(hits)); !slices.Equal(got, sortedKeys(want)) {
					t.Fatalf("limit %d: hits = %v, want %v", limit, got, sortedKeys(want))
				}
				if !slices.IsSortedFunc(hits, func(a, b store.GlobalSearchHit) int { return hitDate(b).Compare(hitDate(a)) }) {
					t.Fatalf("limit %d: hits are not newest first", limit)
				}
			}
		})
	}
}

func TestSearchGlobalMediaNarrowsByText(t *testing.T) {
	t.Parallel()
	w := newMediaWorld(t)
	w.private(t, "quarterly report", w.file(t, "doc"))
	w.group(t, "quarterly report", w.file(t, "doc"))
	w.post(t, "quarterly report", w.file(t, "doc"))
	w.post(t, "quarterly report without a file", 0)

	want := w.perChat(t, store.MediaSearchFilterDocument, "quarterly")
	if len(want) != 3 {
		t.Fatalf("per-chat search finds %d, want 3", len(want))
	}
	got := sortedKeys(keysOf(w.pages(t, store.MediaSearchFilterDocument, "quarterly", 2)))
	if !slices.Equal(got, sortedKeys(want)) {
		t.Fatalf("hits = %v, want %v", got, sortedKeys(want))
	}
	for _, test := range globalMediaFilters {
		if hits := w.pages(t, test.filter, "zzzznothing", 10); len(hits) != 0 {
			t.Fatalf("%s: text without a match returned %d hits", test.name, len(hits))
		}
	}
}

func TestSearchGlobalMediaWithoutAMatchIsEmpty(t *testing.T) {
	t.Parallel()
	s := open(t)
	alice := mustUser(t, s, "+15551348101")
	bob := mustUser(t, s, "+15551348102")
	send(t, s, bob, alice, "no media here", 48101)
	for _, test := range globalMediaFilters {
		hits, err := s.SearchGlobalMedia(context.Background(), alice.ID, test.filter, "", nil, 10)
		if err != nil || len(hits) != 0 {
			t.Fatalf("%s: hits = %d, err = %v, want an empty page", test.name, len(hits), err)
		}
	}
	if _, err := s.SearchGlobalMedia(context.Background(), alice.ID, store.MediaSearchFilterPoll, "", nil, 10); err == nil {
		t.Fatal("poll filter was accepted")
	}
}

// Every way a caller loses a message must hide it on the first page and on a
// page reached by a cursor taken while the message was still visible.
func TestSearchGlobalMediaHidesWhatTheCallerCanNoLongerRead(t *testing.T) {
	t.Parallel()
	past := time.Now().Add(-time.Hour)
	exec := func(t *testing.T, w *mediaWorld, query string, args ...any) {
		t.Helper()
		if err := store.ExecStoreSQLForTest(context.Background(), w.s, query, args...); err != nil {
			t.Fatalf("change state: %v", err)
		}
	}
	cases := []struct {
		name string
		// lose removes access to the chat of kind lost.
		lost store.PeerType
		lose func(t *testing.T, w *mediaWorld)
	}{
		{name: "channel left", lost: store.PeerTypeChannel, lose: func(t *testing.T, w *mediaWorld) {
			t.Helper()
			if _, err := w.s.LeaveChannel(context.Background(), w.channel.ID, w.caller.ID); err != nil {
				t.Fatalf("leave: %v", err)
			}
		}},
		{name: "channel banned", lost: store.PeerTypeChannel, lose: func(t *testing.T, w *mediaWorld) {
			t.Helper()
			if err := w.s.SetChannelBan(context.Background(), w.channel.ID, w.other.ID, w.caller.ID, nil, true); err != nil {
				t.Fatalf("ban: %v", err)
			}
		}},
		{name: "below the readable start", lost: store.PeerTypeChannel, lose: func(t *testing.T, w *mediaWorld) {
			t.Helper()
			exec(t, w, `UPDATE channel_participants SET available_min_id = 1000 WHERE channel_id = $1 AND user_id = $2`,
				w.channel.ID, w.caller.ID)
		}},
		{name: "channel deleted", lost: store.PeerTypeChannel, lose: func(t *testing.T, w *mediaWorld) {
			t.Helper()
			exec(t, w, `UPDATE channels SET deleted_at = $2 WHERE id = $1`, w.channel.ID, past)
		}},
		{name: "post deleted", lost: store.PeerTypeChannel, lose: func(t *testing.T, w *mediaWorld) {
			t.Helper()
			exec(t, w, `UPDATE channel_messages SET deleted = true WHERE channel_id = $1`, w.channel.ID)
		}},
		{name: "post expired", lost: store.PeerTypeChannel, lose: func(t *testing.T, w *mediaWorld) {
			t.Helper()
			exec(t, w, `UPDATE channel_messages SET expires_at = $2 WHERE channel_id = $1`, w.channel.ID, past)
		}},
		// Own copies of a deleted account are kept from it by session revocation
		// and erasure; the shared posts are gated by the search itself.
		{name: "account deleted", lost: store.PeerTypeChannel, lose: func(t *testing.T, w *mediaWorld) {
			t.Helper()
			exec(t, w, `UPDATE users SET deleted_at = $2 WHERE id = $1`, w.caller.ID, past)
		}},
		{name: "removed from the group", lost: store.PeerTypeChat, lose: func(t *testing.T, w *mediaWorld) {
			t.Helper()
			if _, _, _, err := w.s.RemoveChatUser(context.Background(), w.chat.ID, w.caller.ID, w.other.ID); err != nil {
				t.Fatalf("remove: %v", err)
			}
		}},
		{name: "message deleted", lost: store.PeerTypeUser, lose: func(t *testing.T, w *mediaWorld) {
			t.Helper()
			exec(t, w, `UPDATE messages SET deleted = true WHERE owner_id = $1 AND peer_type = 1`, w.caller.ID)
		}},
		{name: "message expired", lost: store.PeerTypeUser, lose: func(t *testing.T, w *mediaWorld) {
			t.Helper()
			exec(t, w, `UPDATE messages SET expires_at = $2 WHERE owner_id = $1 AND peer_type = 1`, w.caller.ID, past)
		}},
	}
	for _, test := range cases {
		for name, query := range map[string]string{test.name: "", test.name + " with a text": "item"} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				w := newMediaWorld(t)
				ctx := context.Background()
				// The cursor is a newer hit in a chat the caller keeps, so the
				// hits about to be lost are all on the page behind it.
				retained := store.PeerTypeUser
				if test.lost == store.PeerTypeUser {
					retained = store.PeerTypeChat
				}
				cursors := make([]*store.GlobalSearchCursor, len(globalMediaFilters))
				for i, media := range globalMediaFilters {
					text, fileID := media.name+" item", int64(0)
					if media.kind == "link" {
						text = "see https://example.org/page item"
					} else {
						fileID = w.file(t, media.kind)
					}
					if retained == store.PeerTypeUser {
						w.private(t, text, fileID)
					} else {
						w.group(t, text, fileID)
					}
					newest := w.pages(t, media.filter, query, 100)[0]
					if newest.PeerType != retained {
						t.Fatalf("%s: the newest hit is of kind %d, want %d", media.name, newest.PeerType, retained)
					}
					cursors[i] = &store.GlobalSearchCursor{Rate: newest.Rate, PeerType: newest.PeerType, PeerID: newest.PeerID, MsgID: hitID(newest)}
				}
				behind := func(i int) []store.GlobalSearchHit {
					t.Helper()
					hits, err := w.s.SearchGlobalMedia(ctx, w.caller.ID, globalMediaFilters[i].filter, query, cursors[i], 100)
					if err != nil {
						t.Fatalf("%s page by cursor: %v", globalMediaFilters[i].name, err)
					}
					return hits
				}
				kept := func(hits []store.GlobalSearchHit) []globalKey {
					var out []globalKey
					for _, hit := range hits {
						if hit.PeerType != test.lost {
							out = append(out, keysOf([]store.GlobalSearchHit{hit})...)
						}
					}
					return out
				}
				wantFirst := make([][]globalKey, len(globalMediaFilters))
				wantNext := make([][]globalKey, len(globalMediaFilters))
				for i, media := range globalMediaFilters {
					first, next := w.pages(t, media.filter, query, 100), behind(i)
					wantFirst[i], wantNext[i] = kept(first), kept(next)
					if len(wantFirst[i]) == len(first) || len(wantNext[i]) == len(next) || len(wantNext[i]) == 0 {
						t.Fatalf("%s before: %d of %d and %d of %d hits are kept, want both pages to hold some of each",
							media.name, len(wantFirst[i]), len(first), len(wantNext[i]), len(next))
					}
				}

				test.lose(t, w)

				for i, media := range globalMediaFilters {
					if got := keysOf(w.pages(t, media.filter, query, 100)); !slices.Equal(got, wantFirst[i]) {
						t.Fatalf("%s first page = %v, want %v", media.name, got, wantFirst[i])
					}
					if got := keysOf(behind(i)); !slices.Equal(got, wantNext[i]) {
						t.Fatalf("%s page behind the cursor = %v, want %v", media.name, got, wantNext[i])
					}
					// The page query itself leaves the lost rows out: were it to pick them
					// and leave the body read to drop them, this page would come up short.
					want := len(wantFirst[i])
					full, err := w.s.SearchGlobalMedia(ctx, w.caller.ID, media.filter, query, nil, want)
					if err != nil || len(full) != want {
						t.Fatalf("%s page of %d = %d hits, err %v, want it full", media.name, want, len(full), err)
					}
				}
			})
		}
	}
}

// A ban or a removal that lands between the key read and the body read still
// stops the row.
func TestSearchGlobalMediaRechecksAccessWhenReadingBodies(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, test := range []struct {
		name string
		lost store.PeerType
		lose func(w *mediaWorld) error
	}{
		{name: "channel ban", lost: store.PeerTypeChannel, lose: func(w *mediaWorld) error {
			return w.s.SetChannelBan(ctx, w.channel.ID, w.other.ID, w.caller.ID, nil, true)
		}},
		{name: "group removal", lost: store.PeerTypeChat, lose: func(w *mediaWorld) error {
			_, _, _, err := w.s.RemoveChatUser(ctx, w.chat.ID, w.caller.ID, w.other.ID)
			return err
		}},
	} {
		for _, media := range globalMediaFilters {
			t.Run(test.name+"/"+media.name, func(t *testing.T) {
				t.Parallel()
				w := newMediaWorld(t)
				var once sync.Once
				store.SetSearchPageHook(w.s, func() {
					once.Do(func() {
						if err := test.lose(w); err != nil {
							t.Errorf("lose access: %v", err)
						}
					})
				})
				hits, err := w.s.SearchGlobalMedia(ctx, w.caller.ID, media.filter, "", nil, 100)
				if err != nil && !errors.Is(err, store.ErrSearchContended) {
					t.Fatalf("search: %v", err)
				}
				if len(hits) != 2*media.hits {
					t.Fatalf("hits = %d, want the %d the caller can still read", len(hits), 2*media.hits)
				}
				for _, hit := range hits {
					if hit.PeerType == test.lost {
						t.Fatalf("served %+v after access was lost", keysOf([]store.GlobalSearchHit{hit}))
					}
				}
			})
		}
	}
}

// A link filter follows the text through an edit, in both directions.
func TestSearchGlobalMediaLinksFollowAnEdit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	alice := mustUser(t, s, "+15551348201")
	bob := mustUser(t, s, "+15551348202")
	sent := send(t, s, bob, alice, "no link yet", 48201)

	count := func() int {
		t.Helper()
		hits, err := s.SearchGlobalMedia(ctx, alice.ID, store.MediaSearchFilterURL, "", nil, 10)
		if err != nil {
			t.Fatalf("search links: %v", err)
		}
		return len(hits)
	}
	if got := count(); got != 0 {
		t.Fatalf("before edit: %d links, want 0", got)
	}
	for _, step := range []struct {
		text string
		want int
	}{{"now www.example.org", 1}, {"gone again", 0}} {
		if _, _, err := s.EditMessage(ctx, bob.ID, sent.LocalID, step.text); err != nil {
			t.Fatalf("edit: %v", err)
		}
		if got := count(); got != step.want {
			t.Fatalf("after edit to %q: %d links, want %d", step.text, got, step.want)
		}
	}
}

// Disappearing media is found while it lives, for every lifetime and every kind
// of chat, and is gone once it expires, before any sweeper has run.
func TestSearchGlobalMediaFollowsEveryMessageLifetime(t *testing.T) {
	t.Parallel()
	for _, period := range []int{86400, 604800, 2592000} {
		t.Run(strconv.Itoa(period), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			w := newMediaWorld(t)
			exec := func(query string, args ...any) {
				t.Helper()
				if err := store.ExecStoreSQLForTest(ctx, w.s, query, args...); err != nil {
					t.Fatalf("change state: %v", err)
				}
			}
			low, high := min(w.caller.ID, w.other.ID), max(w.caller.ID, w.other.ID)
			exec(`INSERT INTO user_dialog_history_ttls (user_low_id, user_high_id, ttl_period) VALUES ($1, $2, $3)`, low, high, period)
			exec(`UPDATE chats SET ttl_period = $1 WHERE id = $2`, period, w.chat.ID)
			exec(`UPDATE channels SET ttl_period = $1 WHERE id = $2`, period, w.channel.ID)
			w.private(t, "lasting a while", w.file(t, "doc"))
			w.group(t, "lasting a while", w.file(t, "doc"))
			postID := w.post(t, "lasting a while", w.file(t, "doc"))

			if got := len(w.pages(t, store.MediaSearchFilterDocument, "", 2)); got != 21 {
				t.Fatalf("live: %d hits, want the 18 lasting ones and the 3 disappearing ones", got)
			}
			if got := len(w.pages(t, store.MediaSearchFilterDocument, "lasting while", 2)); got != 3 {
				t.Fatalf("live with a text: %d hits, want the 3 disappearing ones", got)
			}

			// Move the disappearing rows a lifetime and a second into the past.
			age := time.Duration(period+1) * time.Second
			dated, expired := time.Now().Add(-age), time.Now().Add(-time.Second)
			exec(`UPDATE messages SET date = $1, expires_at = $2 WHERE owner_id = $3 AND ttl_period <> 0`,
				dated, expired, w.caller.ID)
			exec(`UPDATE channel_messages SET date = $1, expires_at = $2 WHERE channel_id = $3 AND local_id = $4`,
				dated, expired, w.channel.ID, postID)
			if got := len(w.pages(t, store.MediaSearchFilterDocument, "", 2)); got != 18 {
				t.Fatalf("expired: %d hits, want only the 18 lasting ones", got)
			}
			if got := len(w.pages(t, store.MediaSearchFilterDocument, "lasting while", 2)); got != 0 {
				t.Fatalf("expired with a text: %d hits, want none", got)
			}
		})
	}
}

// A tab with a text follows an edit of a caption and wants every word.
func TestSearchGlobalMediaTextFollowsAnEdit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newMediaWorld(t)
	sent, _, _, _, err := w.s.SendMessage(ctx, w.other.ID, w.caller.ID, "first draft", w.next(), w.file(t, "doc"), 0) //nolint:dogsled // only the message matters
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	count := func(query string) int {
		t.Helper()
		return len(w.pages(t, store.MediaSearchFilterDocument, query, 10))
	}
	if got := count("draft first"); got != 1 {
		t.Fatalf("before edit: %d hits, want 1", got)
	}
	if got := count("first missing"); got != 0 {
		t.Fatalf("one word of two: %d hits, want 0", got)
	}
	if got := count("!!!"); got != 0 {
		t.Fatalf("a text without a word: %d hits, want 0", got)
	}
	if _, _, err := w.s.EditMessage(ctx, w.other.ID, sent.LocalID, "final version"); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if got, want := count("draft"), 0; got != want {
		t.Fatalf("old word after edit: %d hits, want %d", got, want)
	}
	if got := count("final version"); got != 1 {
		t.Fatalf("new words after edit: %d hits, want 1", got)
	}
}

// A member whose history starts late in a long channel finds the posts after
// their floor and none before it, with and without a text.
func TestSearchGlobalMediaHonoursALateHistoryStart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newMediaWorld(t)
	const floor = 2500
	if err := store.ExecStoreSQLForTest(ctx, w.s,
		`UPDATE channel_state SET next_local_id = $1 WHERE channel_id = $2`, floor, w.channel.ID); err != nil {
		t.Fatalf("advance post ids: %v", err)
	}
	for range 3 {
		w.post(t, "after the floor", w.file(t, "doc"))
	}
	if err := store.ExecStoreSQLForTest(ctx, w.s,
		`UPDATE channel_participants SET available_min_id = $1 WHERE channel_id = $2 AND user_id = $3`,
		floor-1, w.channel.ID, w.caller.ID); err != nil {
		t.Fatalf("set floor: %v", err)
	}
	for _, query := range []string{"", "floor"} {
		posts := 0
		for _, hit := range w.pages(t, store.MediaSearchFilterDocument, query, 2) {
			if hit.PeerType == store.PeerTypeChannel {
				posts++
			}
		}
		if posts != 3 {
			t.Fatalf("query %q: %d posts, want the 3 after the floor", query, posts)
		}
	}
	if hits := w.pages(t, store.MediaSearchFilterDocument, "item", 100); slices.ContainsFunc(hits, func(h store.GlobalSearchHit) bool {
		return h.PeerType == store.PeerTypeChannel
	}) {
		t.Fatal("a text finds posts below the floor")
	}
}

// Whatever post the history starts after, a tab finds exactly the posts above
// it, with and without a text.
func TestSearchGlobalMediaSplitsHistoryExactlyAtTheFloor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newMediaWorld(t)
	ids := []int64{31, 32, 255, 256, 257, 4095, 4096, 65535, 65536, 1<<20 + 7}
	for _, id := range ids {
		if err := store.ExecStoreSQLForTest(ctx, w.s,
			`UPDATE channel_state SET next_local_id = $1 WHERE channel_id = $2`, id, w.channel.ID); err != nil {
			t.Fatalf("advance post ids: %v", err)
		}
		if got := w.post(t, "marker", w.file(t, "doc")); got != id {
			t.Fatalf("post id = %d, want %d", got, id)
		}
	}
	for _, floor := range []int64{0, 30, 31, 254, 255, 256, 4094, 4095, 65535, 65536, 1<<20 + 6, 1<<20 + 7} {
		if err := store.ExecStoreSQLForTest(ctx, w.s,
			`UPDATE channel_participants SET available_min_id = $1 WHERE channel_id = $2 AND user_id = $3`,
			floor, w.channel.ID, w.caller.ID); err != nil {
			t.Fatalf("set floor: %v", err)
		}
		// Without a text the posts are found by date from the floor, over gaps in
		// their ids too; with one, by the keys of the blocks above it.
		for _, query := range []string{"", "marker"} {
			hits := w.pages(t, store.MediaSearchFilterDocument, query, 3)
			var got []int64
			for _, hit := range hits {
				if hit.PeerType == store.PeerTypeChannel && (query != "" || hitID(hit) >= ids[0]) {
					got = append(got, hitID(hit))
				}
			}
			slices.Sort(got)
			above := slices.IndexFunc(ids, func(id int64) bool { return id > floor })
			if above < 0 {
				above = len(ids)
			}
			if want := ids[above:]; !slices.Equal(got, want) {
				t.Fatalf("floor %d, query %q: posts %v, want %v", floor, query, got, want)
			}
		}
	}
}

// An edit that lands between the key read and the body read takes the row out:
// the body is checked against the filter and the words again.
func TestSearchGlobalMediaRechecksTheMatchWhenReadingBodies(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, test := range []struct {
		name   string
		filter store.MediaSearchFilter
		query  string
		// like picks the matching messages the edit rewrites.
		like string
	}{
		{name: "link removed", filter: store.MediaSearchFilterURL, like: "%example.org%"},
		{name: "link removed with a text", filter: store.MediaSearchFilterURL, query: "see", like: "%example.org%"},
		{name: "word removed", filter: store.MediaSearchFilterDocument, query: "doc", like: "doc item"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			w := newMediaWorld(t)
			search := func() []store.GlobalSearchHit {
				t.Helper()
				hits, err := w.s.SearchGlobalMedia(ctx, w.caller.ID, test.filter, test.query, nil, 100)
				if err != nil {
					t.Fatalf("search: %v", err)
				}
				return hits
			}
			if got := len(search()); got != 3 {
				t.Fatalf("before the edit: %d hits, want one in each chat", got)
			}
			var once sync.Once
			store.SetSearchPageHook(w.s, func() {
				once.Do(func() {
					for _, edit := range []string{
						`UPDATE messages SET message = 'changed' WHERE message LIKE $1`,
						`UPDATE channel_messages SET message = 'changed' WHERE message LIKE $1`,
					} {
						if err := store.ExecStoreSQLForTest(ctx, w.s, edit, test.like); err != nil {
							t.Errorf("edit: %v", err)
						}
					}
				})
			})
			if hits := search(); len(hits) != 0 {
				t.Fatalf("served %v after the edit", keysOf(hits))
			}
		})
	}
}

// A post can get its id long after its transaction dated it, behind any number
// of newer posts. A member whose history starts late still finds it, and pages
// to it once.
func TestSearchGlobalMediaFindsALatePostDatedBeforeItsNeighbours(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newMediaWorld(t)
	const floor, newer = 100, 200
	fileID := w.file(t, "doc")
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	post := func(localID int64, at time.Time) {
		t.Helper()
		if err := store.ExecStoreSQLForTest(ctx, w.s,
			`INSERT INTO channel_messages (channel_id, local_id, from_id, date, message, file_id)
			 VALUES ($1, $2, $3, $4, 'dated', $5)`, w.channel.ID, localID, w.other.ID, at, fileID); err != nil {
			t.Fatalf("post %d: %v", localID, err)
		}
	}
	if err := store.ExecStoreSQLForTest(ctx, w.s,
		`UPDATE channel_state SET next_local_id = $1 WHERE channel_id = $2`, floor+newer+3, w.channel.ID); err != nil {
		t.Fatalf("advance post ids: %v", err)
	}
	// Hidden, then the first visible post, then more newer ones than any fixed
	// range of ids, then one dated before all of them.
	post(floor, base.Add(-time.Minute))
	post(floor+1, base)
	want := make([]int64, 1, newer+2)
	want[0] = floor + 1
	for n := range int64(newer) {
		post(floor+2+n, base.Add(time.Duration(n+1)*time.Second))
		want = append(want, floor+2+n)
	}
	const late = floor + newer + 2
	post(late, base.Add(-30*time.Second))
	want = append(want, late)
	if err := store.ExecStoreSQLForTest(ctx, w.s,
		`UPDATE channel_participants SET available_min_id = $1 WHERE channel_id = $2 AND user_id = $3`,
		floor, w.channel.ID, w.caller.ID); err != nil {
		t.Fatalf("set floor: %v", err)
	}
	for _, query := range []string{"", "dated"} {
		var got []int64
		for _, hit := range w.pages(t, store.MediaSearchFilterDocument, query, 7) {
			if hit.PeerType == store.PeerTypeChannel {
				got = append(got, hitID(hit))
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("query %q: %d posts, last %v, want %d with the late one %d", query, len(got), got[max(0, len(got)-3):], len(want), late)
		}
	}
}

// A member who joins late pages every post above the floor once, newest first,
// however far its dates have run out of id order and with expired posts among
// them.
func TestSearchGlobalMediaPagesScrambledDatesAboveTheFloor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newMediaWorld(t)
	const first, posts, floor = 1000, 96, 1020
	kinds := []string{"doc", "photo", "video", "gifvideo", "voice", "round", "music", "link"}
	files := make(map[string]int64, len(kinds))
	for _, kind := range kinds[:len(kinds)-1] {
		files[kind] = w.file(t, kind)
	}
	now := time.Now().Truncate(time.Second)
	for n := range posts {
		kind := kinds[n%len(kinds)]
		var fileID any
		message := "scrambled"
		if kind == "link" {
			message = "see https://example.org/page"
		} else {
			fileID = files[kind]
		}
		// Neighbouring ids are dated far apart, and some share a second.
		date := now.Add(-time.Duration((n*37)%61) * time.Minute)
		ttl, expires := 0, any(nil)
		switch n % 11 {
		case 3: // a disappearing post the sweeper has not reached
			date = date.Add(-25 * time.Hour)
			ttl, expires = 86400, date.Add(24*time.Hour)
		case 7: // a disappearing post still alive
			ttl, expires = 86400, date.Add(24*time.Hour)
		}
		if err := store.ExecStoreSQLForTest(ctx, w.s,
			`INSERT INTO channel_messages (channel_id, local_id, from_id, date, message, file_id, ttl_period, expires_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			w.channel.ID, first+n, w.other.ID, date, message, fileID, ttl, expires); err != nil {
			t.Fatalf("post %d: %v", first+n, err)
		}
	}
	for _, change := range []struct {
		sql  string
		args []any
	}{
		{sql: `UPDATE channel_state SET next_local_id = $1 WHERE channel_id = $2`, args: []any{first + posts, w.channel.ID}},
		{sql: `UPDATE channel_participants SET available_min_id = $1 WHERE channel_id = $2 AND user_id = $3`,
			args: []any{floor, w.channel.ID, w.caller.ID}},
	} {
		if err := store.ExecStoreSQLForTest(ctx, w.s, change.sql, change.args...); err != nil {
			t.Fatalf("change state: %v", err)
		}
	}
	for _, media := range globalMediaFilters {
		var want []int64
		for _, key := range w.perChat(t, media.filter, "") {
			if key.peerType == store.PeerTypeChannel {
				want = append(want, key.msgID)
			}
		}
		slices.Sort(want)
		if len(want) == 0 || want[0] <= floor {
			t.Fatalf("%s: messages.search finds %v, want posts above %d", media.name, want, floor)
		}
		for _, limit := range []int{1, 3, 7, 100} {
			var hits []store.GlobalSearchHit
			for _, hit := range w.pages(t, media.filter, "", limit) {
				if hit.PeerType == store.PeerTypeChannel {
					hits = append(hits, hit)
				}
			}
			got := make([]int64, len(hits))
			for i, hit := range hits {
				got[i] = hitID(hit)
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("%s limit %d: posts %v, want %v", media.name, limit, got, want)
			}
			if !slices.IsSortedFunc(hits, func(a, b store.GlobalSearchHit) int {
				if order := hitDate(b).Compare(hitDate(a)); order != 0 {
					return order
				}
				return int(hitID(b) - hitID(a))
			}) {
				t.Fatalf("%s limit %d: posts are not newest first", media.name, limit)
			}
		}
	}
}

// A member who joined late finds no disappearing post below their floor and no
// expired one, both when the join is older than the oldest date still alive and
// when it is newer, with a hidden live post dated after the floor's post.
func TestSearchGlobalMediaLateJoinerReadsOnlyLiveVisiblePosts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newMediaWorld(t)
	const first = 1000
	fileID := w.file(t, "doc")
	exec := func(query string, args ...any) {
		t.Helper()
		if err := store.ExecStoreSQLForTest(ctx, w.s, query, args...); err != nil {
			t.Fatalf("change state: %v", err)
		}
	}
	exec(`UPDATE channel_state SET next_local_id = $1 WHERE channel_id = $2`, first+10, w.channel.ID)
	exec(`UPDATE channels SET ttl_period = 86400 WHERE id = $1`, w.channel.ID)
	now := time.Now().Truncate(time.Second)
	for n, age := range []time.Duration{
		time.Hour,        // hidden and live
		48 * time.Hour,   // the floor's post, long expired
		30 * time.Minute, // visible and live
		25 * time.Hour,   // visible and expired
		10 * time.Minute, // visible and live
	} {
		date := now.Add(-age)
		exec(`INSERT INTO channel_messages (channel_id, local_id, from_id, date, message, file_id, ttl_period, expires_at)
		      VALUES ($1, $2, $3, $4, 'fleeting', $5, 86400, $6)`,
			w.channel.ID, first+n, w.other.ID, date, fileID, date.Add(24*time.Hour))
	}
	for _, tt := range []struct {
		floor int64
		want  []int64
	}{
		{floor: first + 1, want: []int64{first + 4, first + 2}},
		{floor: first + 2, want: []int64{first + 4}},
	} {
		exec(`UPDATE channel_participants SET available_min_id = $1 WHERE channel_id = $2 AND user_id = $3`,
			tt.floor, w.channel.ID, w.caller.ID)
		var got []int64
		for _, hit := range w.pages(t, store.MediaSearchFilterDocument, "", 1) {
			if hit.PeerType == store.PeerTypeChannel && hitID(hit) >= first {
				got = append(got, hitID(hit))
			}
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("floor %d: posts %v, want %v", tt.floor, got, tt.want)
		}
	}
}
