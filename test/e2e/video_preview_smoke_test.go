package e2e_test

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"testing"

	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/config"
)

// testSmokeVideoPreview sends a video with a thumbnail, as clients do for every
// video, and downloads the server's preview of it from the second account.
func testSmokeVideoPreview(t *testing.T) {
	t.Helper()
	f := newSmokeFixtureWithSetup(t, config.RegistrationClosed, func(f *smokeFixture) {
		f.photoThumbs = buildSmokePhotoThumbSupervisor(t)
	})
	const phoneA, phoneB = "+15551048921", "+15551048922"
	seedSmokeUsers(t, f, phoneA, phoneB)
	sender := newSmokeClientWithRequests(t, f, "video sender", phoneA, &clientRequestRecorder{})
	recipient := newSmokeClient(t, f, "video recipient", phoneB)

	source := image.NewRGBA(image.Rect(0, 0, 640, 360))
	for y := range 360 {
		for x := range 640 {
			source.SetRGBA(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 90, A: 255})
		}
	}
	var thumb bytes.Buffer
	if err := jpeg.Encode(&thumb, source, nil); err != nil {
		t.Fatalf("encode thumbnail: %v", err)
	}
	const (
		videoID, thumbID = int64(1048921), int64(1048922)
		caption          = "fixture video with preview"
	)
	body := []byte("smoke video body")
	if err := sender.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
		for _, upload := range []struct {
			id    int64
			bytes []byte
		}{{videoID, body}, {thumbID, thumb.Bytes()}} {
			ok, err := api.UploadSaveFilePart(ctx, &tg.UploadSaveFilePartRequest{FileID: upload.id, Bytes: upload.bytes})
			if err != nil {
				return err
			}
			if !ok {
				return errors.New("upload part returned false")
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("upload video: %v", err)
	}
	if err := fixtureClientCall(t, sender, "messages_sendMedia.video.1", func(ctx context.Context, api *tg.Client) error {
		media := &tg.InputMediaUploadedDocument{
			File:     &tg.InputFile{ID: videoID, Parts: 1, Name: "smoke.mp4"},
			MimeType: "video/mp4",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{Duration: 5, W: 640, H: 360},
			},
		}
		media.SetThumb(&tg.InputFile{ID: thumbID, Parts: 1, Name: "thumb.jpg"})
		_, err := api.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
			Peer: peerUser(sender.id, recipient.id), Media: media, Message: caption, RandomID: 1048923,
		})
		return err
	}); err != nil {
		t.Fatalf("send video with thumbnail: %v", err)
	}

	document := documentOf(t, recvMessageWithText(t, recipient, caption, "video receive"))
	thumbs, ok := document.GetThumbs()
	if !ok || len(thumbs) != 2 {
		t.Fatalf("video thumbs = %#v, want stripped and m", thumbs)
	}
	m, ok := thumbs[1].(*tg.PhotoSize)
	if !ok || m.Type != "m" || m.W != 320 || m.H != 180 {
		t.Fatalf("video preview = %#v, want m 320x180", thumbs[1])
	}
	if err := recipient.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
		result, err := api.UploadGetFile(ctx, &tg.UploadGetFileRequest{
			Location: &tg.InputDocumentFileLocation{ID: document.ID, AccessHash: document.AccessHash, ThumbSize: "m"},
			Limit:    64 << 10,
		})
		if err != nil {
			return err
		}
		file, ok := result.(*tg.UploadFile)
		if !ok || len(file.Bytes) != m.Size || bytes.Equal(file.Bytes, thumb.Bytes()) {
			return errors.New("preview download differs from the advertised server preview")
		}
		preview, err := jpeg.Decode(bytes.NewReader(file.Bytes))
		if err != nil {
			return err
		}
		if preview.Bounds().Dx() != 320 || preview.Bounds().Dy() != 180 {
			return errors.New("preview pixels are not 320x180")
		}
		return nil
	}); err != nil {
		t.Fatalf("download video preview: %v", err)
	}
}
