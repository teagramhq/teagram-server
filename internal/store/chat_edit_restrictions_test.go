package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/teagramhq/teagram-server/internal/store"
)

// Runs on both dialects: the edit reads the chat's restrictions and the file's
// media rights inside its own transaction.
func TestEditChatMessageFollowsDefaultRestrictions(t *testing.T) {
	t.Parallel()
	f := newAlbumFixture(t)
	ctx := context.Background()
	creator, member := mustUser(t, f.s, "+15559186001"), mustUser(t, f.s, "+15559186002")
	chat, err := f.s.CreateChat(ctx, creator.ID, "edit restrictions", []int64{member.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	send := func(senderID, fileID, randomID int64) int64 {
		t.Helper()
		message, _, _, err := f.s.SendChatMessage(ctx, store.FanOut{
			ChatID: chat.ID, FromID: senderID, Text: "original", RandomID: randomID, FileID: fileID,
		})
		if err != nil {
			t.Fatalf("send: %v", err)
		}
		return message.LocalID
	}
	memberText := send(member.ID, 0, 86001)
	memberPhoto := send(member.ID, f.granted(t, member.ID, true).ID, 86002)
	creatorPhoto := send(creator.ID, f.granted(t, creator.ID, true).ID, 86003)
	if _, _, err = f.s.SetChatDefaultBannedRights(ctx, chat.ID, creator.ID, []string{"send_photos"}); err != nil {
		t.Fatalf("ban photos: %v", err)
	}

	if _, _, err = f.s.EditMessage(ctx, member.ID, memberPhoto, "edited"); !errors.Is(err, store.ErrChatWriteForbidden) {
		t.Fatalf("member caption edit = %v, want ErrChatWriteForbidden", err)
	}
	message, found, err := f.s.MessageByOwnerLocal(ctx, member.ID, memberPhoto)
	if err != nil || !found || message.Text != "original" || message.EditDate != nil {
		t.Fatalf("refused caption = %+v (found=%v err=%v), want the original", message, found, err)
	}
	if _, _, err = f.s.EditMessage(ctx, member.ID, memberText, "edited"); err != nil {
		t.Fatalf("member text edit: %v", err)
	}
	if _, _, err = f.s.EditMessage(ctx, creator.ID, creatorPhoto, "edited"); err != nil {
		t.Fatalf("creator caption edit: %v", err)
	}
}
