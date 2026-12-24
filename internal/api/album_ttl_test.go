package api_test

import (
	"context"
	"testing"

	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/store"
)

func TestAlbumTimerZeroMeansNoTimerAndOtherValuesRefuseTheAlbum(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	blobs := s.PartBlobs()
	users := documentUsers(t, s, "+15551574811", "+15551574812")
	a, b := users[0], users[1]
	peer := api.InputPeerUser(a.ID, b.ID)
	nextID := int64(57490)

	upload := func(media tg.InputMediaClass, body []byte, fileID int64) any {
		t.Helper()
		saveParts(t, s, a.ID, fileID, body)
		reply, err := api.UploadMediaForTest(s, a.ID, blobs, &tg.MessagesUploadMediaRequest{Peer: peer, Media: media})
		if err != nil {
			t.Fatalf("upload: %v", err)
		}
		return reply
	}
	// item uploads one file and returns it as an album entry carrying ttl.
	item := func(photo bool, ttl int) tg.InputSingleMedia {
		t.Helper()
		nextID++
		if photo {
			body := jpegPhotoPayload(t, 32, 32)
			reply := upload(uploadedPhoto(nextID, 1, "p.jpg", jpegPhotoMD5(body)), body, nextID)
			stored, ok := reply.(*tg.MessageMediaPhoto)
			if !ok {
				t.Fatalf("upload reply = %T", reply)
			}
			p, ok := stored.Photo.(*tg.Photo)
			if !ok {
				t.Fatalf("uploaded photo = %T", stored.Photo)
			}
			media := &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: p.ID, AccessHash: p.AccessHash}}
			media.SetTTLSeconds(ttl)
			return tg.InputSingleMedia{RandomID: nextID + 1000, Media: media}
		}
		reply := upload(uploadedDocument(nextID, 1, "file.txt", "text/plain"), []byte("file"), nextID)
		stored, ok := reply.(*tg.MessageMediaDocument)
		if !ok {
			t.Fatalf("upload reply = %T", reply)
		}
		d, ok := stored.Document.(*tg.Document)
		if !ok {
			t.Fatalf("uploaded document = %T", stored.Document)
		}
		media := &tg.InputMediaDocument{ID: &tg.InputDocument{ID: d.ID, AccessHash: d.AccessHash}}
		media.SetTTLSeconds(ttl)
		return tg.InputSingleMedia{RandomID: nextID + 1000, Media: media}
	}
	send := func(multi ...tg.InputSingleMedia) (any, error) {
		return api.SendMultiMediaForTestWithDemoGeneralChat(s, a.ID, &tg.MessagesSendMultiMediaRequest{Peer: peer, MultiMedia: multi})
	}
	received := func() []store.Message {
		t.Helper()
		history, err := s.History(context.Background(), b.ID, store.PeerTypeUser, a.ID, 0, 20)
		if err != nil {
			t.Fatalf("recipient history: %v", err)
		}
		return history
	}

	for _, photo := range []bool{true, false} {
		for _, ttl := range []int{10, 2147483647} {
			// The timer sits on the second item, so the whole album is refused.
			_, err := send(item(photo, 0), item(photo, ttl))
			if mediaAssemblyRPCCode(err) != "MEDIA_INVALID" {
				t.Fatalf("album (photo %v, ttl %d) = %v, want MEDIA_INVALID", photo, ttl, err)
			}
		}
	}
	if got := received(); len(got) != 0 {
		t.Fatalf("refused albums delivered %d messages", len(got))
	}

	if _, err := send(item(true, 0), item(true, 0)); err != nil {
		t.Fatalf("photo album with ttl_seconds 0: %v", err)
	}
	got := received()
	if len(got) != 2 || got[0].GroupedID == nil || got[1].GroupedID == nil || *got[0].GroupedID != *got[1].GroupedID {
		t.Fatalf("photo album arrived as %+v, want one album of two", got)
	}
}

func TestDocumentTimerZeroMeansNoTimer(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	blobs := s.PartBlobs()
	users := documentUsers(t, s, "+15551574821", "+15551574822")
	a, b := users[0], users[1]
	peer := api.InputPeerUser(a.ID, b.ID)

	saveParts(t, s, a.ID, 57491, []byte("send"))
	sent := uploadedDocument(57491, 1, "send.txt", "text/plain")
	sent.SetTTLSeconds(0)
	if _, err := api.SendMediaForTest(s, a.ID, blobs, api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: peer, Media: sent, RandomID: 57492,
	}); err != nil {
		t.Fatalf("sendMedia with ttl_seconds 0: %v", err)
	}
	saveParts(t, s, a.ID, 57493, []byte("upload"))
	uploaded := uploadedDocument(57493, 1, "upload.txt", "text/plain")
	uploaded.SetTTLSeconds(0)
	if _, err := api.UploadMediaForTest(s, a.ID, blobs, &tg.MessagesUploadMediaRequest{Peer: peer, Media: uploaded}); err != nil {
		t.Fatalf("uploadMedia with ttl_seconds 0: %v", err)
	}
}
