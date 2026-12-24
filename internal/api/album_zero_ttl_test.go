package api_test

import (
	"context"
	"testing"

	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/store"
)

// The web client sends ttl_seconds=0 ("no timer") on every album item.
func TestAlbumAcceptsZeroTTLSeconds(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	blobs := s.PartBlobs()
	users := documentUsers(t, s, "+15551574801", "+15551574802")
	a, b := users[0], users[1]

	multi := make([]tg.InputSingleMedia, 0, 2)
	documentIDs := make([]int64, 0, 2)
	for i, fileID := range []int64{57481, 57482} {
		saveParts(t, s, a.ID, fileID, []byte{byte('a' + i)})
		reply, err := api.UploadMediaForTest(s, a.ID, blobs, &tg.MessagesUploadMediaRequest{
			Peer:  api.InputPeerUser(a.ID, b.ID),
			Media: uploadedDocument(fileID, 1, "file.txt", "text/plain"),
		})
		if err != nil {
			t.Fatalf("upload: %v", err)
		}
		md, ok := reply.(*tg.MessageMediaDocument)
		if !ok {
			t.Fatalf("upload reply = %T", reply)
		}
		d, ok := md.Document.(*tg.Document)
		if !ok {
			t.Fatalf("upload document = %T", md.Document)
		}
		media := &tg.InputMediaDocument{ID: &tg.InputDocument{ID: d.ID, AccessHash: d.AccessHash, FileReference: d.FileReference}}
		media.SetTTLSeconds(0)
		documentIDs = append(documentIDs, d.ID)
		multi = append(multi, tg.InputSingleMedia{RandomID: fileID + 100, Media: media})
	}
	if _, err := api.SendMultiMediaForTestWithDemoGeneralChat(s, a.ID, &tg.MessagesSendMultiMediaRequest{
		Peer: api.InputPeerUser(a.ID, b.ID), MultiMedia: multi,
	}); err != nil {
		t.Fatalf("send album with ttl_seconds=0: %v", err)
	}

	history, err := s.History(context.Background(), b.ID, store.PeerTypeUser, a.ID, 0, 10)
	if err != nil || len(history) != len(multi) {
		t.Fatalf("recipient history = %d messages, %v; want the two files", len(history), err)
	}
	groups := make(map[int64]int64, len(history))
	for _, message := range history {
		if message.GroupedID == nil || *message.GroupedID == 0 {
			t.Fatalf("message with file %d has no grouped id", message.FileID)
		}
		groups[message.FileID] = *message.GroupedID
	}
	first, second := documentIDs[0], documentIDs[1]
	if groups[first] == 0 || groups[first] != groups[second] {
		t.Fatalf("grouped ids by file = %v, want files %d and %d in one album", groups, first, second)
	}
}
