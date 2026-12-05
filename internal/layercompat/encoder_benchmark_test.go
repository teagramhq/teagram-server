package layercompat_test

import (
	"fmt"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/layercompat"
)

type benchmarkCase struct {
	name string
	enc  bin.Encoder
}

func BenchmarkForLayerMessageVectors(b *testing.B) {
	for _, count := range []int{1, 100} {
		users := make([]tg.UserClass, 100)
		chats := make([]tg.ChatClass, 100)
		for i := range users {
			users[i] = &tg.User{ID: int64(i + 1), FirstName: "benchmark user"}
			chats[i] = &tg.Chat{ID: int64(i + 1), Title: "benchmark group", Photo: &tg.ChatPhotoEmpty{}}
		}

		messages := make([]tg.MessageClass, count)
		replyMessages := make([]tg.MessageClass, count)
		mixedReplyMessages := make([]tg.MessageClass, count)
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
			mixedReplyMessages[i] = messages[i]
			if i%10 == 0 {
				mixedReplyMessages[i] = replyMessages[i]
			}
		}
		updates := make([]tg.UpdateClass, count)
		replyUpdates := make([]tg.UpdateClass, count)
		mixedReplyUpdates := make([]tg.UpdateClass, count)
		for i := range count {
			updates[i] = &tg.UpdateNewMessage{Message: messages[i], Pts: i + 1, PtsCount: 1}
			replyUpdates[i] = &tg.UpdateNewMessage{Message: replyMessages[i], Pts: i + 1, PtsCount: 1}
			mixedReplyUpdates[i] = &tg.UpdateNewMessage{Message: mixedReplyMessages[i], Pts: i + 1, PtsCount: 1}
		}
		cases := []benchmarkCase{
			{name: "history", enc: &tg.MessagesMessages{Messages: messages, Chats: chats, Users: users}},
			{name: "difference-slice", enc: &tg.UpdatesDifferenceSlice{NewMessages: messages, Chats: chats, Users: users}},
			{name: "difference-updates", enc: &tg.UpdatesDifferenceSlice{OtherUpdates: updates, Chats: chats, Users: users}},
			{name: "history-with-replies", enc: &tg.MessagesMessages{Messages: replyMessages, Chats: chats, Users: users}},
			{name: "difference-slice-with-replies", enc: &tg.UpdatesDifferenceSlice{NewMessages: replyMessages, Chats: chats, Users: users}},
			{name: "difference-updates-with-replies", enc: &tg.UpdatesDifferenceSlice{OtherUpdates: replyUpdates, Chats: chats, Users: users}},
		}
		if count == 100 {
			cases = append(cases,
				benchmarkCase{name: "history-with-10pct-replies", enc: &tg.MessagesMessages{Messages: mixedReplyMessages, Chats: chats, Users: users}},
				benchmarkCase{name: "difference-slice-with-10pct-replies", enc: &tg.UpdatesDifferenceSlice{NewMessages: mixedReplyMessages, Chats: chats, Users: users}},
				benchmarkCase{name: "difference-updates-with-10pct-replies", enc: &tg.UpdatesDifferenceSlice{OtherUpdates: mixedReplyUpdates, Chats: chats, Users: users}},
			)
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
