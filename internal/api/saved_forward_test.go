package api_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/store"
)

const savedForwardSticker = int64(-5642)

func savedForwardFile(t *testing.T, s *store.Store, ownerID int64, photo bool) store.File {
	t.Helper()
	ctx := context.Background()
	var file store.File
	var err error
	if photo {
		file, _, err = s.AllocateAndCompletePhotoFileWithDerivativesAndUploadGrant(ctx, ownerID, 10, "image/jpeg", "photo.jpg", 1<<30, time.Hour,
			func(store.File) (store.PhotoAssembly, error) {
				digest := sha256.Sum256([]byte("jpeg bytes"))
				return store.PhotoAssembly{
					Dimensions:    store.PhotoDimensions{Width: 640, Height: 480},
					ContentSHA256: digest[:],
				}, nil
			})
	} else {
		file, err = s.AllocateAndCompleteFileWithUploadGrant(ctx, ownerID, 10, "text/plain", "notes.txt", 1<<30, nil, nil, time.Hour,
			func(store.File) error { return nil })
	}
	if err != nil {
		t.Fatalf("store file: %v", err)
	}
	return file
}

func savedForwardAlbum(t *testing.T, s *store.Store, ownerID, randomID int64) store.AlbumSend {
	t.Helper()
	items := make([]store.AlbumItem, 2)
	for i := range items {
		file := savedForwardFile(t, s, ownerID, true)
		items[i] = store.AlbumItem{
			FileID: file.ID, AccessHash: file.AccessHash, Photo: true,
			RandomID: randomID + int64(i), Text: fmt.Sprintf("album %d", i),
		}
	}
	return store.AlbumSend{FromID: ownerID, Items: items, GroupedID: randomID, GrantTTL: time.Hour}
}

// oldestFirstHistory returns viewerID's ordinary messages with peer, oldest first.
func oldestFirstHistory(t *testing.T, s *store.Store, viewerID int64, peer tg.InputPeerClass) []*tg.Message {
	t.Helper()
	enc, err := api.GetHistoryForTest(s, viewerID, &tg.MessagesGetHistoryRequest{Peer: peer, Limit: 100})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	var raw []tg.MessageClass
	switch res := enc.(type) {
	case *tg.MessagesMessages:
		raw = res.Messages
	case *tg.MessagesMessagesSlice:
		raw = res.Messages
	case *tg.MessagesChannelMessages:
		raw = res.Messages
	default:
		t.Fatalf("history type = %T", enc)
	}
	var out []*tg.Message
	for _, m := range raw {
		if msg, ok := m.(*tg.Message); ok {
			out = append(out, msg)
		}
	}
	slices.Reverse(out)
	return out
}

// messageContent is what a forward must carry over: the text and which media.
func messageContent(t *testing.T, m *tg.Message) string {
	t.Helper()
	switch media := m.Media.(type) {
	case nil:
		return m.Message
	case *tg.MessageMediaPhoto:
		photo, ok := media.Photo.(*tg.Photo)
		if !ok {
			t.Fatalf("photo = %T", media.Photo)
		}
		return fmt.Sprintf("%s photo %d", m.Message, photo.ID)
	case *tg.MessageMediaDocument:
		doc, ok := media.Document.(*tg.Document)
		if !ok {
			t.Fatalf("document = %T", media.Document)
		}
		return fmt.Sprintf("%s document %d", m.Message, doc.ID)
	default:
		return fmt.Sprintf("%s %T", m.Message, media)
	}
}

func newMessageIDs(t *testing.T, enc any) []int {
	t.Helper()
	ups, ok := enc.(*tg.Updates)
	if !ok {
		t.Fatalf("result = %T, want *tg.Updates", enc)
	}
	var ids []int
	for _, u := range ups.Updates {
		if up, ok := u.(*tg.UpdateNewMessage); ok {
			m, ok := up.Message.(*tg.Message)
			if !ok {
				t.Fatalf("update message = %T", up.Message)
			}
			if _, ok := m.GetFwdFrom(); !ok {
				t.Fatalf("message %d has no forward header", m.ID)
			}
			ids = append(ids, m.ID)
		}
	}
	return ids
}

func TestForwardMessagesToSelfFromEverySource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	me := mustUser(t, s, "+15555642101")
	other := mustUser(t, s, "+15555642102")
	outsider := mustUser(t, s, "+15555642103")

	// Private chat: text, photo, file, sticker and an album from the other side.
	photo, file := savedForwardFile(t, s, other.ID, true), savedForwardFile(t, s, other.ID, false)
	for i, m := range []struct {
		text   string
		fileID int64
	}{{"private text", 0}, {"private photo", photo.ID}, {"private file", file.ID}} {
		if _, _, _, _, err := s.SendMessage(ctx, other.ID, me.ID, m.text, 100+int64(i), m.fileID, 0); err != nil {
			t.Fatalf("send private: %v", err)
		}
	}
	if _, _, _, _, err := s.SendStickerMessageWithEntities(ctx, other.ID, me.ID, "", 103, savedForwardSticker, 0, nil); err != nil {
		t.Fatalf("send private sticker: %v", err)
	}
	if _, err := s.SendUserAlbum(ctx, me.ID, savedForwardAlbum(t, s, other.ID, 110)); err != nil {
		t.Fatalf("send private album: %v", err)
	}

	// Group: the same five kinds.
	chat, err := s.CreateChat(ctx, other.ID, "source group", []int64{me.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	sticker := savedForwardSticker
	for i, f := range []store.FanOut{
		{Text: "group text"},
		{Text: "group photo", FileID: savedForwardFile(t, s, other.ID, true).ID},
		{Text: "group file", FileID: savedForwardFile(t, s, other.ID, false).ID},
		{StickerDocumentID: &sticker},
	} {
		f.ChatID, f.FromID, f.RandomID = chat.ID, other.ID, 200+int64(i)
		if _, _, _, err := s.SendChatMessage(ctx, f); err != nil {
			t.Fatalf("send group: %v", err)
		}
	}
	if _, err := s.SendChatAlbum(ctx, chat.ID, savedForwardAlbum(t, s, other.ID, 210)); err != nil {
		t.Fatalf("send group album: %v", err)
	}

	// Channel: the same five kinds.
	channel, err := s.CreateChannel(ctx, other.ID, "source channel", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	invite, err := s.CreateChannelInvite(ctx, channel.ID, other.ID)
	if err != nil {
		t.Fatalf("create invite: %v", err)
	}
	if _, _, err = s.JoinChannelByInvite(ctx, invite, me.ID); err != nil {
		t.Fatalf("join channel: %v", err)
	}
	if _, _, _, err = s.PostChannelMessage(ctx, channel.ID, other.ID, "channel text", 300, nil, 0); err != nil {
		t.Fatalf("post text: %v", err)
	}
	if _, _, _, err = s.PostChannelPhotoAs(ctx, channel.ID, other.ID, 301, "channel photo", savedForwardFile(t, s, other.ID, true).ID, 0); err != nil {
		t.Fatalf("post photo: %v", err)
	}
	channelFile := savedForwardFile(t, s, other.ID, false).ID
	if _, _, _, err = s.PostChannelMessage(ctx, channel.ID, other.ID, "channel file", 302, &channelFile, 0); err != nil {
		t.Fatalf("post file: %v", err)
	}
	if _, _, _, err = s.PostChannelStickerAsWithEntities(ctx, channel.ID, other.ID, "", 303, savedForwardSticker, 0, nil); err != nil {
		t.Fatalf("post sticker: %v", err)
	}
	if _, err = s.PostChannelAlbumAs(ctx, channel.ID, 0, savedForwardAlbum(t, s, other.ID, 310)); err != nil {
		t.Fatalf("post album: %v", err)
	}

	self := &tg.InputPeerSelf{}
	var saved []string
	var randomID int64 = 5642000
	forward := func(t *testing.T, from tg.InputPeerClass, ids []int) (*tg.MessagesForwardMessagesRequest, []int) {
		t.Helper()
		req := &tg.MessagesForwardMessagesRequest{FromPeer: from, ID: ids, ToPeer: self}
		for range ids {
			randomID++
			req.RandomID = append(req.RandomID, randomID)
		}
		enc, err := api.ForwardMessagesForTest(s, me.ID, req)
		if err != nil {
			t.Fatalf("forward to self: %v", err)
		}
		return req, newMessageIDs(t, enc)
	}
	// assertSaved reads the copies back as a reload does (history) and as a
	// second device does (difference from the state before the forward).
	assertSaved := func(t *testing.T, before store.State, ids []int) {
		t.Helper()
		history := oldestFirstHistory(t, s, me.ID, self)
		reloaded := make([]string, 0, len(history))
		for _, m := range history {
			reloaded = append(reloaded, messageContent(t, m))
		}
		if !slices.Equal(reloaded, saved) {
			t.Fatalf("saved history = %q, want %q", reloaded, saved)
		}
		enc, err := api.GetDifferenceForTest(s, me.ID, &tg.UpdatesGetDifferenceRequest{Pts: before.Pts, Date: before.Date})
		if err != nil {
			t.Fatalf("difference: %v", err)
		}
		diff, ok := enc.(*tg.UpdatesDifference)
		if !ok {
			t.Fatalf("difference = %T, want *tg.UpdatesDifference", enc)
		}
		caughtUp := make([]int, 0, len(diff.NewMessages))
		for _, m := range diff.NewMessages {
			caughtUp = append(caughtUp, m.GetID())
		}
		if !slices.Equal(caughtUp, ids) {
			t.Fatalf("difference message ids = %v, want %v", caughtUp, ids)
		}
		state := ownerUpdateState(t, s, me.ID)
		if state.Pts != before.Pts+len(ids) || state.UnreadCount != before.UnreadCount {
			t.Fatalf("state = %+v, want pts %d and unread %d", state, before.Pts+len(ids), before.UnreadCount)
		}
	}

	for _, source := range []struct {
		name string
		peer tg.InputPeerClass
	}{
		{"private", api.InputPeerUser(me.ID, other.ID)},
		{"group", api.InputPeerChat(me.ID, chat.ID)},
		{"channel", api.InputPeerChannel(me.ID, channel.ID)},
	} {
		t.Run(source.name, func(t *testing.T) {
			messages := oldestFirstHistory(t, s, me.ID, source.peer)
			if len(messages) != 6 {
				t.Fatalf("source messages = %d, want 6", len(messages))
			}
			var ids []int
			for _, m := range messages {
				ids = append(ids, m.ID)
				saved = append(saved, messageContent(t, m))
			}
			before := ownerUpdateState(t, s, me.ID)

			req, copies := forward(t, source.peer, ids)
			assertSaved(t, before, copies)

			enc, err := api.ForwardMessagesForTest(s, me.ID, req)
			if err != nil {
				t.Fatalf("repeat: %v", err)
			}
			if again := newMessageIDs(t, enc); !slices.Equal(again, copies) {
				t.Fatalf("repeat ids = %v, want the stored copies %v", again, copies)
			}
			assertSaved(t, before, copies)
		})
	}

	t.Run("saved messages", func(t *testing.T) {
		messages := oldestFirstHistory(t, s, me.ID, self)
		if len(messages) == 0 {
			t.Fatal("saved history is empty")
		}
		saved = append(saved, messageContent(t, messages[0]))
		before := ownerUpdateState(t, s, me.ID)
		_, copies := forward(t, self, []int{messages[0].ID})
		assertSaved(t, before, copies)
	})

	t.Run("unreadable source", func(t *testing.T) {
		private := oldestFirstHistory(t, s, me.ID, api.InputPeerUser(me.ID, other.ID))
		for name, req := range map[string]*tg.MessagesForwardMessagesRequest{
			"another account's message": {
				FromPeer: api.InputPeerUser(outsider.ID, other.ID), ID: []int{private[0].ID},
			},
			"group without membership":   {FromPeer: api.InputPeerChat(outsider.ID, chat.ID), ID: []int{1}},
			"channel without membership": {FromPeer: api.InputPeerChannel(outsider.ID, channel.ID), ID: []int{2}},
		} {
			before := ownerUpdateState(t, s, outsider.ID)
			req.ToPeer, req.RandomID = self, []int64{5642900}
			_, err := api.ForwardMessagesForTest(s, outsider.ID, req)
			if err == nil {
				t.Fatalf("%s: forward succeeded", name)
			}
			rpcError(t, err, "PEER_ID_INVALID")
			if got := oldestFirstHistory(t, s, outsider.ID, self); len(got) != 0 || ownerUpdateState(t, s, outsider.ID).Pts != before.Pts {
				t.Fatalf("%s: refused forward stored %d messages", name, len(got))
			}
		}
	})
}

func ownerUpdateState(t *testing.T, s *store.Store, ownerID int64) store.State {
	t.Helper()
	state, err := s.State(context.Background(), ownerID)
	if err != nil {
		t.Fatalf("state of %d: %v", ownerID, err)
	}
	return state
}
