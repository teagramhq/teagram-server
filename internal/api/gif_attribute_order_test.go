package api_test

import (
	"testing"

	"github.com/gotd/td/tg"
)

// The web client reads attributes in order: documentAttributeVideo sets the
// type to video, so the animated marker only makes a GIF when it follows.
func TestGIFAnimatedAttributeFollowsVideo(t *testing.T) {
	t.Parallel()
	p := newPreviewHarness(t)
	thumb := jpegPhotoPayload(t, 320, 240)
	_, sent := p.sendToRecipient(t, p.video(t, p.upload(t, thumb, "thumb.jpg"), &tg.DocumentAttributeAnimated{}))
	received := p.recipientDocument(t, sent.ID)

	video, animated := -1, -1
	for i, attribute := range received.Attributes {
		switch attribute.(type) {
		case *tg.DocumentAttributeVideo:
			video = i
		case *tg.DocumentAttributeAnimated:
			animated = i
		}
	}
	if video < 0 || animated < 0 || animated < video {
		t.Fatalf("video at %d, animated at %d in %v, want animated after video", video, animated, received.Attributes)
	}
}
