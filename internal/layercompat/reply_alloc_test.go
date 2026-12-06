package layercompat_test

import (
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/layercompat"
)

func TestForLayerReplyBearingHistoryAllocations(t *testing.T) {
	reply := &tg.MessageReplyHeader{ReplyToMsgID: 1}
	message := &tg.Message{
		ID:      1,
		PeerID:  &tg.PeerUser{UserID: 7},
		Date:    1_700_000_000,
		Message: "reply-bearing history message",
		ReplyTo: reply,
	}
	encoder := layercompat.ForLayer(&tg.MessagesMessages{Messages: []tg.MessageClass{message}}, 228, true)
	var output bin.Buffer
	if err := encoder.Encode(&output); err != nil {
		t.Fatalf("encode reply-bearing history: %v", err)
	}
	allocs := testing.AllocsPerRun(100, func() {
		output.Reset()
		if err := encoder.Encode(&output); err != nil {
			t.Fatalf("encode reply-bearing history: %v", err)
		}
	})
	if allocs > 6 {
		t.Fatalf("reply-bearing history allocated %.1f objects, want at most 6", allocs)
	}
	if message.ReplyTo != reply {
		t.Fatal("legacy adaptation mutated the source message")
	}
}
