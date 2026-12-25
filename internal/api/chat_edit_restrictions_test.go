package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/store"
)

// chatCopiesSnapshot renders everything an edit could change for every member:
// each copy's text, entities and edit date, and each account's pts.
func chatCopiesSnapshot(t *testing.T, s *store.Store, chatID int64, users ...store.User) string {
	t.Helper()
	var out strings.Builder
	for _, user := range users {
		history, err := s.History(context.Background(), user.ID, store.PeerTypeChat, chatID, 0, 50)
		if err != nil {
			t.Fatalf("history %d: %v", user.ID, err)
		}
		fmt.Fprintf(&out, "user %d pts %d\n", user.ID, apiPts(t, s, user.ID))
		for _, m := range history {
			fmt.Fprintf(&out, "%d %q %q %v\n", m.LocalID, m.Text, m.Entities, m.EditDate)
		}
	}
	return out.String()
}

type editableChatMessages struct {
	text, photo, document, sticker int
}

func sendEditableChatMessages(t *testing.T, s *store.Store, author store.User, chatID, firstID int64) editableChatMessages {
	t.Helper()
	blobs := newBlobs(t)
	peer := api.InputPeerChat(author.ID, chatID)

	text, err := api.SendMessageForTest(s, author.ID, &tg.MessagesSendMessageRequest{
		Peer: peer, Message: "original text", RandomID: firstID,
	})
	if err != nil {
		t.Fatalf("send text: %v", err)
	}

	body := jpegPhotoPayload(t, 32, 32)
	saveParts(t, s, author.ID, firstID+1, body)
	photo, err := api.SendMediaForTest(s, author.ID, blobs, api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: peer, Media: uploadedPhoto(firstID+1, 1, "p.jpg", jpegPhotoMD5(body)),
		Message: "original caption", RandomID: firstID + 1,
	})
	if err != nil {
		t.Fatalf("send photo: %v", err)
	}

	saveParts(t, s, author.ID, firstID+2, []byte("file"))
	document, err := api.SendMediaForTest(s, author.ID, blobs, api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: peer, Media: uploadedDocument(firstID+2, 1, "file.txt", "text/plain"),
		Message: "original file caption", RandomID: firstID + 2,
	})
	if err != nil {
		t.Fatalf("send document: %v", err)
	}
	set := getStickerSet(t, fullChannelDispatcher(s), author.ID, &tg.InputStickerSetShortName{ShortName: "twemoji_reactions"}, 0).Set
	full := getStickerSet(t, fullChannelDispatcher(s), author.ID, &tg.InputStickerSetID{ID: set.ID, AccessHash: set.AccessHash}, 0)
	if len(full.Documents) == 0 {
		t.Fatal("sticker set has no documents")
	}
	catalogue, ok := full.Documents[0].(*tg.Document)
	if !ok {
		t.Fatalf("sticker document = %T", full.Documents[0])
	}
	sticker, err := api.SendMediaForTest(s, author.ID, blobs, api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer:    peer,
		Media:   &tg.InputMediaDocument{ID: &tg.InputDocument{ID: catalogue.ID, AccessHash: catalogue.AccessHash}},
		Message: "original sticker caption", RandomID: firstID + 3,
	})
	if err != nil {
		t.Fatalf("send sticker: %v", err)
	}
	return editableChatMessages{
		text:     messageOf(t, text).ID,
		photo:    messageOf(t, photo).ID,
		document: messageOf(t, document).ID,
		sticker:  messageOf(t, sticker).ID,
	}
}

func editChatMessageText(s *store.Store, user store.User, chatID int64, localID int, text string) error {
	_, err := api.EditMessageForTest(s, user.ID, &tg.MessagesEditMessageRequest{
		Peer: api.InputPeerChat(user.ID, chatID), ID: localID, Message: text,
	})
	return err
}

func TestBasicChatEditFollowsDefaultRestrictions(t *testing.T) {
	t.Parallel()
	for i, tc := range []struct {
		name   string
		rights tg.ChatBannedRights
		// whether the member's edit is refused
		text, photo, document, sticker bool
	}{
		{name: "send messages", rights: tg.ChatBannedRights{SendMessages: true}, text: true, photo: true, document: true, sticker: true},
		{name: "send plain", rights: tg.ChatBannedRights{SendPlain: true}, text: true},
		{name: "send media", rights: tg.ChatBannedRights{SendMedia: true}, photo: true, document: true, sticker: true},
		{name: "send photos", rights: tg.ChatBannedRights{SendPhotos: true}, photo: true},
		{name: "send docs", rights: tg.ChatBannedRights{SendDocs: true}, document: true, sticker: true},
		{name: "send stickers", rights: tg.ChatBannedRights{SendStickers: true}, sticker: true},
		{name: "send gifs", rights: tg.ChatBannedRights{SendGifs: true}},
		{name: "change info", rights: tg.ChatBannedRights{ChangeInfo: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t)
			member := chatUser(t, s, 9502)
			other := chatUser(t, s, 9503)
			g := newDefaultRightsGroup(t, s, false, 9501, member, other)
			chatID := g.chat.ID
			base := int64(95000 + i*100)
			memberOwn := sendEditableChatMessages(t, s, member, chatID, base)
			creatorOwn := sendEditableChatMessages(t, s, g.creator, chatID, base+10)

			if _, rpc := g.save(t, g.creator.ID, tc.rights); rpc != "" {
				t.Fatalf("save: %s", rpc)
			}

			for _, edit := range []struct {
				kind    string
				localID int
				refused bool
			}{
				{kind: "text", localID: memberOwn.text, refused: tc.text},
				{kind: "photo caption", localID: memberOwn.photo, refused: tc.photo},
				{kind: "document caption", localID: memberOwn.document, refused: tc.document},
				{kind: "sticker caption", localID: memberOwn.sticker, refused: tc.sticker},
			} {
				before := chatCopiesSnapshot(t, s, chatID, g.creator, member, other)
				err := editChatMessageText(s, member, chatID, edit.localID, "edited "+edit.kind)
				if !edit.refused {
					if err != nil {
						t.Errorf("member %s edit: %v", edit.kind, err)
					}
					continue
				}
				if err == nil || rpcMessage(t, err) != "CHAT_WRITE_FORBIDDEN" {
					t.Errorf("member %s edit = %v, want CHAT_WRITE_FORBIDDEN", edit.kind, err)
				}
				if after := chatCopiesSnapshot(t, s, chatID, g.creator, member, other); after != before {
					t.Errorf("refused %s edit changed the chat:\nbefore\n%s\nafter\n%s", edit.kind, before, after)
				}
			}

			for _, localID := range []int{creatorOwn.text, creatorOwn.photo, creatorOwn.document, creatorOwn.sticker} {
				if err := editChatMessageText(s, g.creator, chatID, localID, "creator edit"); err != nil {
					t.Errorf("creator edit of %d: %v", localID, err)
				}
			}
		})
	}
}

func TestBasicChatRestrictionDoesNotStopClosingAPoll(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	member := chatUser(t, s, 9602)
	g := newDefaultRightsGroup(t, s, false, 9601, member)
	poll := tg.Poll{
		Question: tg.TextWithEntities{Text: "Which option?"},
		Answers: []tg.PollAnswerClass{
			&tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "First"}},
			&tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "Second"}},
		},
	}
	sent, err := api.SendMediaForTest(s, member.ID, newBlobs(t), api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: g.peer(member.ID), Media: &tg.InputMediaPoll{Poll: poll}, RandomID: 96001,
	})
	if err != nil {
		t.Fatalf("send poll: %v", err)
	}
	if _, rpc := g.save(t, g.creator.ID, tg.ChatBannedRights{SendMessages: true}); rpc != "" {
		t.Fatalf("save: %s", rpc)
	}

	poll.Closed = true
	if _, err = api.EditMessageForTest(s, member.ID, &tg.MessagesEditMessageRequest{
		Peer: g.peer(member.ID), ID: messageOf(t, sent).ID, Media: &tg.InputMediaPoll{Poll: poll},
	}); err != nil {
		t.Fatalf("close own poll: %v", err)
	}
	stored, err := s.PollForMessage(context.Background(), member.ID, store.PollMessageRef{
		PeerType: store.PeerTypeChat, PeerID: g.chat.ID, LocalID: int64(messageOf(t, sent).ID),
	})
	if err != nil {
		t.Fatalf("reload poll: %v", err)
	}
	if !stored.Closed {
		t.Fatal("poll is still open after the close was accepted")
	}
}
