package api

import (
	"context"
	"slices"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
)

func invokeCreateChat(t *testing.T, h *handlers, ctx context.Context, creatorID int64, req *tg.MessagesCreateChatRequest) (bin.Encoder, error) {
	t.Helper()
	var body bin.Buffer
	if err := req.Encode(&body); err != nil {
		return nil, err
	}
	return h.handleCreateChat(&mtproto.Request{Ctx: ctx, UserID: creatorID, Buf: &body})
}

func createMessageRowUsers(messages []tg.MessageClass) ([]int64, bool) {
	for _, message := range messages {
		service, ok := message.(*tg.MessageService)
		if !ok {
			continue
		}
		if action, ok := service.Action.(*tg.MessageActionChatCreate); ok {
			return action.Users, true
		}
	}
	return nil, false
}

func findCreatedChat(chats []tg.ChatClass, chatID int64) tg.ChatClass {
	for _, item := range chats {
		switch chat := item.(type) {
		case *tg.Chat:
			if chat.ID == chatID {
				return item
			}
		case *tg.ChatForbidden:
			if chat.ID == chatID {
				return item
			}
		}
	}
	return nil
}

func TestHandleCreateChatDoesNotReportDeletedChatAsActive(t *testing.T) {
	t.Parallel()
	ctx, s, _ := openCreateChatDB(t)
	creator, err := s.CreateUser(ctx, "+15551509301")
	if err != nil {
		t.Fatal(err)
	}

	h := testHandlers(s)
	var deleteErr error
	h.createChatBeforeAnnouncementHook = func(ctx context.Context, chatID int64) {
		_, deleteErr = s.DeleteChat(ctx, chatID, creator.ID)
	}
	response, err := invokeCreateChat(t, h, ctx, creator.ID, &tg.MessagesCreateChatRequest{Title: "Deleted before announce"})
	if deleteErr != nil {
		t.Fatalf("delete newly created chat before announcement: %v", deleteErr)
	}
	if err == nil {
		t.Fatalf("create chat response = %T, want an error for a chat deleted before announcement", response)
	}
}

func TestHandleCreateChatReplyMatchesDifferenceAfterConcurrentLeave(t *testing.T) {
	t.Parallel()
	ctx, s, _ := openCreateChatDB(t)
	creator, err := s.CreateUser(ctx, "+15551509302")
	if err != nil {
		t.Fatal(err)
	}
	member, err := s.CreateUser(ctx, "+15551509303")
	if err != nil {
		t.Fatal(err)
	}

	h := testHandlers(s)
	announcementReady := make(chan int64, 1)
	continueAnnouncement := make(chan struct{})
	h.createChatBeforeAnnouncementHook = func(ctx context.Context, chatID int64) {
		announcementReady <- chatID
		select {
		case <-continueAnnouncement:
		case <-ctx.Done():
		}
	}
	type result struct {
		response bin.Encoder
		err      error
	}
	request := &tg.MessagesCreateChatRequest{
		Title: "Concurrent leave",
		Users: []tg.InputUserClass{InputUser(creator.ID, member.ID)},
	}
	var body bin.Buffer
	if err := request.Encode(&body); err != nil {
		t.Fatal(err)
	}
	done := make(chan result, 1)
	go func() {
		response, err := h.handleCreateChat(&mtproto.Request{Ctx: ctx, UserID: creator.ID, Buf: &body})
		done <- result{response: response, err: err}
	}()

	var chatID int64
	select {
	case chatID = <-announcementReady:
	case <-ctx.Done():
		t.Fatalf("create chat did not reach the pre-announcement pause: %v", ctx.Err())
	}
	if removed, _, _, err := s.RemoveChatUser(ctx, chatID, member.ID, member.ID); err != nil || !removed {
		t.Fatalf("concurrent member leave: removed=%v err=%v", removed, err)
	}
	close(continueAnnouncement)

	var created result
	select {
	case created = <-done:
	case <-ctx.Done():
		t.Fatalf("create chat did not return after leave: %v", ctx.Err())
	}
	if created.err != nil {
		t.Fatalf("create chat: %v", created.err)
	}
	invited, ok := created.response.(*tg.MessagesInvitedUsers)
	if !ok {
		t.Fatalf("create chat response = %T, want *tg.MessagesInvitedUsers", created.response)
	}
	updates, ok := invited.Updates.(*tg.Updates)
	if !ok || len(updates.Updates) != 1 || len(updates.Chats) != 1 {
		t.Fatalf("create chat updates = %+v, want one update and one chat", invited.Updates)
	}
	newMessage, ok := updates.Updates[0].(*tg.UpdateNewMessage)
	if !ok {
		t.Fatalf("create update = %T, want *tg.UpdateNewMessage", updates.Updates[0])
	}
	service, ok := newMessage.Message.(*tg.MessageService)
	if !ok {
		t.Fatalf("create message = %T, want *tg.MessageService", newMessage.Message)
	}
	createAction, ok := service.Action.(*tg.MessageActionChatCreate)
	if !ok || !slices.Equal(createAction.Users, []int64{creator.ID}) {
		t.Fatalf("create action = %+v, want only creator %d", service.Action, creator.ID)
	}
	chat, ok := updates.Chats[0].(*tg.Chat)
	if !ok || chat.ParticipantsCount != 1 {
		t.Fatalf("create chat = %+v, want one current participant", updates.Chats[0])
	}
	current, found, err := s.ChatByID(ctx, chatID)
	if err != nil || !found {
		t.Fatalf("read created chat: found=%v err=%v", found, err)
	}
	if chat.Version != current.Version {
		t.Fatalf("create reply version = %d, want locked announcement version %d", chat.Version, current.Version)
	}

	differenceEnc, err := GetDifferenceForTest(s, creator.ID, &tg.UpdatesGetDifferenceRequest{Pts: 0})
	if err != nil {
		t.Fatalf("getDifference: %v", err)
	}
	difference, ok := differenceEnc.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("getDifference = %T, want *tg.UpdatesDifference", differenceEnc)
	}
	differenceUsers, foundCreate := createMessageRowUsers(difference.NewMessages)
	if !foundCreate || !slices.Equal(differenceUsers, createAction.Users) {
		t.Fatalf("replayed create roster = %v, found=%v; reply roster = %v", differenceUsers, foundCreate, createAction.Users)
	}
	differenceChatEntry := findCreatedChat(difference.Chats, chatID)
	if differenceChatEntry == nil {
		t.Fatalf("getDifference has no chat entry for %d", chatID)
	}
	differenceChat, ok := differenceChatEntry.(*tg.Chat)
	if !ok || differenceChat.ParticipantsCount != chat.ParticipantsCount || differenceChat.Version != chat.Version {
		t.Fatalf("replayed chat = %+v, reply chat = %+v", differenceChatEntry, chat)
	}
}
