package api_test

import (
	"testing"

	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
)

// The web client sends ttl_seconds=0 ("no timer") on every album item.
func TestAlbumAcceptsZeroTTLSeconds(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	blobs := s.PartBlobs()
	users := documentUsers(t, s, "+15551574801", "+15551574802")
	a, b := users[0], users[1]

	multi := make([]tg.InputSingleMedia, 0, 2)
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
		multi = append(multi, tg.InputSingleMedia{RandomID: fileID + 100, Media: media})
	}
	if _, err := api.SendMultiMediaForTestWithDemoGeneralChat(s, a.ID, &tg.MessagesSendMultiMediaRequest{
		Peer: api.InputPeerUser(a.ID, b.ID), MultiMedia: multi,
	}); err != nil {
		t.Fatalf("send album with ttl_seconds=0: %v", err)
	}
}
