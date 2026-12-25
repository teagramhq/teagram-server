package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/jackc/pgx/v5"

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
	text, photo, document, sticker, gif, video int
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
	// The stored subtype, not the name or type, decides which right a caption needs.
	sendDocument := func(id int64, attribute tg.DocumentAttributeClass) int {
		t.Helper()
		saveParts(t, s, author.ID, id, []byte("file"))
		media := uploadedDocument(id, 1, "source.bin", "application/octet-stream")
		media.Attributes = []tg.DocumentAttributeClass{attribute}
		sent, err := api.SendMediaForTest(s, author.ID, blobs, api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
			Peer: peer, Media: media, Message: "original media caption", RandomID: id,
		})
		if err != nil {
			t.Fatalf("send %T: %v", attribute, err)
		}
		return messageOf(t, sent).ID
	}
	return editableChatMessages{
		gif:      sendDocument(firstID+4, &tg.DocumentAttributeAnimated{}),
		video:    sendDocument(firstID+5, &tg.DocumentAttributeVideo{}),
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
		text, photo, document, sticker, gif, video bool
	}{
		{name: "send messages", rights: tg.ChatBannedRights{SendMessages: true}, text: true, photo: true, document: true, sticker: true, gif: true, video: true},
		{name: "send plain", rights: tg.ChatBannedRights{SendPlain: true}, text: true},
		{name: "send media", rights: tg.ChatBannedRights{SendMedia: true}, photo: true, document: true, sticker: true, gif: true, video: true},
		{name: "send photos", rights: tg.ChatBannedRights{SendPhotos: true}, photo: true},
		{name: "send docs", rights: tg.ChatBannedRights{SendDocs: true}, document: true, sticker: true, gif: true, video: true},
		{name: "send stickers", rights: tg.ChatBannedRights{SendStickers: true}, sticker: true},
		{name: "send gifs", rights: tg.ChatBannedRights{SendGifs: true}, gif: true},
		{name: "send videos", rights: tg.ChatBannedRights{SendVideos: true}, video: true},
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
				{kind: "gif caption", localID: memberOwn.gif, refused: tc.gif},
				{kind: "video caption", localID: memberOwn.video, refused: tc.video},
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

			for _, localID := range []int{
				creatorOwn.text, creatorOwn.photo, creatorOwn.document,
				creatorOwn.sticker, creatorOwn.gif, creatorOwn.video,
			} {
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

// An edit that waits for any of its locks must follow a save answered while it
// waited, so the restrictions are read only after the last of them.
func TestBasicChatEditReadsRestrictionsAfterItsLocks(t *testing.T) {
	t.Parallel()
	for i, tc := range []struct {
		name string
		hold string // takes, for the member, a lock the edit needs
	}{
		{name: "owner lock", hold: `SELECT pg_advisory_xact_lock($1)`},
		{name: "message copy lock", hold: `SELECT local_id FROM messages WHERE owner_id = $1 FOR UPDATE`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s, dsn := openStoreDSN(t)
			member := chatUser(t, s, 9702)
			g := newDefaultRightsGroup(t, s, false, 9701, member)
			own := sendEditableChatMessages(t, s, member, g.chat.ID, int64(97000+i*100))
			before := chatCopiesSnapshot(t, s, g.chat.ID, g.creator, member)

			connect := func() *pgx.Conn {
				conn, err := pgx.Connect(ctx, dsn)
				if err != nil {
					t.Fatalf("connect: %v", err)
				}
				t.Cleanup(func() { _ = conn.Close(context.Background()) }) //nolint:errcheck // best-effort close
				return conn
			}
			observer := connect()
			holder, err := connect().Begin(ctx)
			if err != nil {
				t.Fatalf("begin holder: %v", err)
			}
			defer func() { _ = holder.Rollback(context.Background()) }() //nolint:errcheck // no-op after release
			if _, err = holder.Exec(ctx, tc.hold, member.ID); err != nil {
				t.Fatalf("hold %s: %v", tc.name, err)
			}

			done := make(chan error, 1)
			go func() { done <- editChatMessageText(s, member, g.chat.ID, own.photo, "edited") }()
			deadline := time.Now().Add(time.Minute)
			for blocked := false; !blocked; time.Sleep(10 * time.Millisecond) {
				select {
				case err = <-done:
					t.Fatalf("edit finished without waiting for the %s: %v", tc.name, err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatalf("edit never waited for the %s", tc.name)
				}
				if err = observer.QueryRow(ctx, `
					SELECT EXISTS (
						SELECT 1 FROM pg_stat_activity
						WHERE datname = current_database() AND wait_event_type = 'Lock'
					)`).Scan(&blocked); err != nil {
					t.Fatalf("inspect blocked edit: %v", err)
				}
			}

			if _, rpc := g.save(t, g.creator.ID, tg.ChatBannedRights{SendPhotos: true}); rpc != "" {
				t.Fatalf("save while the edit waits: %s", rpc)
			}
			if err = holder.Rollback(ctx); err != nil {
				t.Fatalf("release %s: %v", tc.name, err)
			}

			err = <-done
			if err == nil || rpcMessage(t, err) != "CHAT_WRITE_FORBIDDEN" {
				t.Fatalf("edit released after the save = %v, want CHAT_WRITE_FORBIDDEN", err)
			}
			if after := chatCopiesSnapshot(t, s, g.chat.ID, g.creator, member); after != before {
				t.Fatalf("refused edit changed the chat:\nbefore\n%s\nafter\n%s", before, after)
			}
		})
	}
}
