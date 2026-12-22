package api

import (
	"testing"

	"github.com/gotd/td/tg"
)

func TestRenameReplyUsesCommittedRoster(t *testing.T) {
	t.Parallel()
	ctx, s, _ := openCreateChatDB(t)
	creator, err := s.CreateUser(ctx, "+15551509233")
	if err != nil {
		t.Fatal(err)
	}
	late, err := s.CreateUser(ctx, "+15551509234")
	if err != nil {
		t.Fatal(err)
	}
	chat, err := s.CreateChat(ctx, creator.ID, "before", nil)
	if err != nil {
		t.Fatal(err)
	}
	edit, sender, pts, err := s.SetChatTitle(ctx, chat.ID, creator.ID, "after")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.AddChatUser(ctx, chat.ID, late.ID, creator.ID); err != nil {
		t.Fatal(err)
	}
	reply, err := testHandlers(s).chatUpdate(ctx, creator.ID, edit, sender, pts)
	if err != nil {
		t.Fatal(err)
	}
	wire, ok := reply.Chats[0].(*tg.Chat)
	if !ok || wire.Version != chat.Version+1 || wire.ParticipantsCount != 1 || len(reply.Users) != 1 {
		t.Fatalf("rename reply = %+v with %d users, want only the creator", reply.Chats[0], len(reply.Users))
	}
}
