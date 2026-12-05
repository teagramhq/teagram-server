package layercompat_test

import (
	"fmt"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/layercompat"
)

func BenchmarkForLayerMessageVectors(b *testing.B) {
	for _, count := range []int{1, 100} {
		messages := make([]tg.MessageClass, count)
		replyMessages := make([]tg.MessageClass, count)
		for i := range count {
			messages[i] = &tg.Message{
				ID:      i + 1,
				PeerID:  &tg.PeerUser{UserID: 7},
				Date:    1_700_000_000,
				Message: "representative history message body",
			}
			replyMessages[i] = &tg.Message{
				ID:      i + 1,
				PeerID:  &tg.PeerUser{UserID: 7},
				Date:    1_700_000_000,
				Message: "representative reply-bearing history message body",
				ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 1},
			}
		}
		updates := make([]tg.UpdateClass, count)
		replyUpdates := make([]tg.UpdateClass, count)
		for i := range count {
			updates[i] = &tg.UpdateNewMessage{Message: messages[i], Pts: i + 1, PtsCount: 1}
			replyUpdates[i] = &tg.UpdateNewMessage{Message: replyMessages[i], Pts: i + 1, PtsCount: 1}
		}
		cases := []struct {
			name string
			enc  bin.Encoder
		}{
			{name: "history", enc: &tg.MessagesMessages{Messages: messages}},
			{name: "difference-slice", enc: &tg.UpdatesDifferenceSlice{NewMessages: messages}},
			{name: "difference-updates", enc: &tg.UpdatesDifferenceSlice{OtherUpdates: updates}},
			{name: "history-with-replies", enc: &tg.MessagesMessages{Messages: replyMessages}},
			{name: "difference-slice-with-replies", enc: &tg.UpdatesDifferenceSlice{NewMessages: replyMessages}},
			{name: "difference-updates-with-replies", enc: &tg.UpdatesDifferenceSlice{OtherUpdates: replyUpdates}},
		}

		for _, tc := range cases {
			for _, layer := range []int64{228, 233} {
				b.Run(fmt.Sprintf("%s/layer=%d/messages=%d", tc.name, layer, count), func(b *testing.B) {
					enc := layercompat.ForLayer(tc.enc, layer, true)
					var output bin.Buffer
					b.ReportAllocs()
					b.ResetTimer()
					for range b.N {
						output.Reset()
						if err := enc.Encode(&output); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		}
	}
}
