package api_test

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/store"
)

// globalMediaFile stores a file the caller's counterpart sends: a photo, or a
// document with the given subtype rights.
func globalMediaFile(t *testing.T, s *store.Store, uploaderID int64, rights []string, photo bool) int64 {
	t.Helper()
	ctx := context.Background()
	blobs := testBlobs(t)
	put := func(file store.File) error {
		_, err := blobs.Put(ctx, blob.Key(file.ID), bytes.NewReader([]byte("media byte")))
		return err
	}
	var file store.File
	var err error
	if photo {
		file, err = s.AllocateAndCompletePhotoFile(ctx, uploaderID, 10, "image/jpeg", "photo.jpg", 1<<30,
			func(f store.File) (store.PhotoDimensions, error) {
				return store.PhotoDimensions{Width: 64, Height: 48}, put(f)
			})
	} else {
		file, err = s.AllocateAndCompleteFile(ctx, uploaderID, 10, "application/octet-stream", "file.bin", 1<<30, rights, nil, put)
	}
	if err != nil {
		t.Fatalf("store file: %v", err)
	}
	return file.ID
}

// globalMediaWorld seats the caller of seedDialogSet and adds, in each of its
// three chats, one message of one kind.
func globalMediaWorld(t *testing.T, s *store.Store, d dialogSet, text string, rights []string, photo bool) {
	t.Helper()
	ctx := context.Background()
	var fileID int64
	channelFile := new(int64)
	if strings.Contains(text, "http") {
		channelFile = nil
	} else {
		fileID = globalMediaFile(t, s, d.other.ID, rights, photo)
		*channelFile = globalMediaFile(t, s, d.caller.ID, rights, photo)
	}
	if _, _, _, _, err := s.SendMessage(ctx, d.other.ID, d.caller.ID, text, 9001, fileID, 0); err != nil {
		t.Fatalf("send private: %v", err)
	}
	if _, _, _, err := s.SendChatMessage(ctx, store.FanOut{
		ChatID: d.chat.ID, FromID: d.other.ID, Text: text, RandomID: 9002, FileID: fileID,
	}); err != nil {
		t.Fatalf("send group: %v", err)
	}
	if _, _, _, err := s.PostChannelMessage(ctx, d.channel.ID, d.caller.ID, text, 9003, channelFile, 0); err != nil {
		t.Fatalf("post: %v", err)
	}
}

// searchGlobalTab pages one media tab the way the client does, one hit at a
// time, and returns the peers and texts served.
func searchGlobalTab(t *testing.T, s *store.Store, d dialogSet, filter tg.MessagesFilterClass, q string) (peers, texts []string) {
	t.Helper()
	req := &tg.MessagesSearchGlobalRequest{Q: q, Filter: filter, OffsetPeer: &tg.InputPeerEmpty{}, Limit: 1}
	for range 20 {
		enc, err := api.SearchGlobalForTest(s, d.caller.ID, req)
		if err != nil {
			t.Fatalf("search global %T: %v", filter, err)
		}
		res := globalSlice(t, enc)
		if len(res.Messages) == 0 {
			slices.Sort(peers)
			return peers, texts
		}
		msg, ok := res.Messages[0].(*tg.Message)
		if !ok || len(res.Messages) != 1 {
			t.Fatalf("page = %v, want one message", res.Messages)
		}
		peers = append(peers, msg.PeerID.String())
		texts = append(texts, msg.Message)
		var offsetPeer tg.InputPeerClass
		switch p := msg.PeerID.(type) {
		case *tg.PeerUser:
			offsetPeer = api.InputPeerUser(d.caller.ID, p.UserID)
		case *tg.PeerChat:
			offsetPeer = api.InputPeerChat(d.caller.ID, p.ChatID)
		case *tg.PeerChannel:
			offsetPeer = api.InputPeerChannel(d.caller.ID, p.ChannelID)
		default:
			t.Fatalf("peer = %T", msg.PeerID)
		}
		rate, ok := res.GetNextRate()
		if !ok {
			t.Fatal("non-empty page carries no next_rate")
		}
		req = &tg.MessagesSearchGlobalRequest{
			Q: q, Filter: filter, OffsetRate: rate, OffsetPeer: offsetPeer, OffsetID: msg.ID, Limit: 1,
		}
	}
	t.Fatal("paging did not end")
	return nil, nil
}

func wantEveryPeer(d dialogSet) []string {
	want := []string{
		(&tg.PeerUser{UserID: d.other.ID}).String(),
		(&tg.PeerChat{ChatID: d.chat.ID}).String(),
		(&tg.PeerChannel{ChannelID: d.channel.ID}).String(),
	}
	slices.Sort(want)
	return want
}

func TestSearchGlobalServesEveryMediaTab(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		filter tg.MessagesFilterClass
		rights []string
		photo  bool
		text   string
	}{
		{name: "document", filter: &tg.InputMessagesFilterDocument{}, rights: []string{}},
		{name: "photos", filter: &tg.InputMessagesFilterPhotos{}, photo: true},
		{name: "video", filter: &tg.InputMessagesFilterVideo{}, rights: []string{"send_videos"}},
		{name: "photo video with a photo", filter: &tg.InputMessagesFilterPhotoVideo{}, photo: true},
		{name: "photo video with a video", filter: &tg.InputMessagesFilterPhotoVideo{}, rights: []string{"send_videos"}},
		{name: "gif", filter: &tg.InputMessagesFilterGif{}, rights: []string{"send_gifs", "send_videos"}},
		{name: "voice", filter: &tg.InputMessagesFilterRoundVoice{}, rights: []string{"send_voices"}},
		{name: "round video", filter: &tg.InputMessagesFilterRoundVoice{}, rights: []string{"send_roundvideos"}},
		{name: "music", filter: &tg.InputMessagesFilterMusic{}, rights: []string{"send_audios"}},
		{name: "link", filter: &tg.InputMessagesFilterURL{}, text: "read https://example.org/a"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t)
			d := seedDialogSet(t, s, "+15551321101", "+15551321102")
			text := test.text
			if text == "" {
				text = "quarterly " + test.name
			}
			globalMediaWorld(t, s, d, text, test.rights, test.photo)

			peers, _ := searchGlobalTab(t, s, d, test.filter, "")
			if !slices.Equal(peers, wantEveryPeer(d)) {
				t.Fatalf("tab serves %v, want one from each of %v", peers, wantEveryPeer(d))
			}
			// Only rows matching both the filter and the text come back.
			query := "quarterly"
			if test.text != "" {
				query = "read"
			}
			peers, texts := searchGlobalTab(t, s, d, test.filter, query)
			if !slices.Equal(peers, wantEveryPeer(d)) || slices.ContainsFunc(texts, func(got string) bool { return got != text }) {
				t.Fatalf("text %q serves %v %v", query, peers, texts)
			}
			if peers, _ = searchGlobalTab(t, s, d, test.filter, "deadline"); len(peers) != 0 {
				t.Fatalf("a text matching only other messages serves %v", peers)
			}

			// The client's first request for a tab carries limit 0.
			enc, err := api.SearchGlobalForTest(s, d.caller.ID, &tg.MessagesSearchGlobalRequest{
				Filter: test.filter, OffsetPeer: &tg.InputPeerEmpty{},
			})
			if err != nil {
				t.Fatalf("limit 0: %v", err)
			}
			if got := len(globalSlice(t, enc).Messages); got != 3 {
				t.Fatalf("limit 0 serves %d, want 3", got)
			}
		})
	}
}

func TestSearchGlobalMediaTabWithoutAMatchIsEmpty(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	d := seedDialogSet(t, s, "+15551321111", "+15551321112")
	for _, filter := range []tg.MessagesFilterClass{
		&tg.InputMessagesFilterDocument{}, &tg.InputMessagesFilterPhotoVideo{}, &tg.InputMessagesFilterURL{},
		&tg.InputMessagesFilterMusic{}, &tg.InputMessagesFilterRoundVoice{}, &tg.InputMessagesFilterGif{},
	} {
		if peers, _ := searchGlobalTab(t, s, d, filter, ""); len(peers) != 0 {
			t.Fatalf("%T serves %v, want nothing", filter, peers)
		}
	}
}

// A channel cursor is checked again on every page of a media tab.
func TestSearchGlobalMediaRefusesACursorIntoALostChannel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	d := seedDialogSet(t, s, "+15551321121", "+15551321122")
	channelJoinInvite(t, s, d.channel.ID, d.caller.ID, d.other.ID)
	req := &tg.MessagesSearchGlobalRequest{
		Filter:     &tg.InputMessagesFilterDocument{},
		OffsetPeer: api.InputPeerChannel(d.other.ID, d.channel.ID),
		OffsetID:   2,
	}
	if _, err := api.SearchGlobalForTest(s, d.other.ID, req); err != nil {
		t.Fatalf("member cursor: %v", err)
	}
	if err := s.SetChannelBan(ctx, d.channel.ID, d.caller.ID, d.other.ID, nil, true); err != nil {
		t.Fatalf("ban: %v", err)
	}
	if _, err := api.SearchGlobalForTest(s, d.other.ID, req); err == nil {
		t.Fatal("a banned member's channel cursor was accepted")
	}
}

// The quota is charged for a tab without a text, before anything is read.
func TestSearchGlobalMediaTabIsRateLimited(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	d := seedDialogSet(t, s, "+15551321131", "+15551321132")
	limit := store.RateLimitConfig{Limit: 1, Window: 3600e9}
	req := &tg.MessagesSearchGlobalRequest{Filter: &tg.InputMessagesFilterDocument{}, OffsetPeer: &tg.InputPeerEmpty{}}
	if _, err := api.SearchGlobalForTestWithLimits(s, d.caller.ID, limit, req); err != nil {
		t.Fatalf("first call: %v", err)
	}
	if _, err := api.SearchGlobalForTestWithLimits(s, d.caller.ID, limit, req); !isFloodWait(err) {
		t.Fatalf("second call: err = %v, want FLOOD_WAIT", err)
	}
}

func channelJoinInvite(t *testing.T, s *store.Store, channelID, creatorID, userID int64) {
	t.Helper()
	hash, err := s.CreateChannelInvite(context.Background(), channelID, creatorID)
	if err != nil {
		t.Fatalf("create invite: %v", err)
	}
	if _, _, err = s.JoinChannelByInvite(context.Background(), hash, userID); err != nil {
		t.Fatalf("join channel: %v", err)
	}
}
