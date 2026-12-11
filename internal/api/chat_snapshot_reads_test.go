package api_test

import (
	"context"
	"slices"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/store"
)

// snapshotRoom is a basic chat whose create row lists its three original
// members. The viewer is removed and a joiner is added while a reply reads the
// room, so every reply here must show the room either as it was before the
// removal or as it is after it, never a mix of the two.
type snapshotRoom struct {
	creator, viewer, stable, joiner store.User
	chat                            store.Chat
}

const snapshotRoomTitle = "Snapshot Room"

func newSnapshotRoom(t *testing.T, s *store.Store) snapshotRoom {
	t.Helper()
	ctx := context.Background()
	var room snapshotRoom
	var err error
	if room.creator, err = s.CreateUser(ctx, "+15551300001"); err != nil {
		t.Fatalf("creator: %v", err)
	}
	if room.viewer, err = s.CreateUser(ctx, "+15551300002"); err != nil {
		t.Fatalf("viewer: %v", err)
	}
	if room.stable, err = s.CreateUser(ctx, "+15551300003"); err != nil {
		t.Fatalf("stable: %v", err)
	}
	if room.joiner, err = s.CreateUser(ctx, "+15551300004"); err != nil {
		t.Fatalf("joiner: %v", err)
	}
	if room.chat, err = s.CreateChat(ctx, room.creator.ID, snapshotRoomTitle, []int64{room.viewer.ID, room.stable.ID}); err != nil {
		t.Fatalf("create chat: %v", err)
	}
	// The create row is the announcement createChat writes; it is what carries
	// the roster that these replies render.
	if _, _, _, err = s.SendChatMessage(ctx, store.FanOut{
		ChatID: room.chat.ID, FromID: room.creator.ID, Text: snapshotRoomTitle, Action: store.ChatActionCreate,
	}); err != nil {
		t.Fatalf("create row: %v", err)
	}
	return room
}

// swapViewerForJoiner removes the viewer and then adds the joiner. It runs once,
// from inside a store snapshot, so the change commits between the reads of that
// snapshot's reply. The first error is kept for the caller to check.
func (r snapshotRoom) swapViewerForJoiner(t *testing.T, s *store.Store, err *error) func() {
	t.Helper()
	ctx := context.Background()
	fired := false
	return func() {
		if fired {
			return
		}
		fired = true
		if _, _, _, rerr := s.RemoveChatUser(ctx, r.chat.ID, r.viewer.ID, r.creator.ID); rerr != nil {
			*err = rerr
			return
		}
		if _, _, _, aerr := s.AddChatUser(ctx, r.chat.ID, r.joiner.ID, r.creator.ID); aerr != nil {
			*err = aerr
		}
	}
}

// roomChatEntries returns the chat entries for the room in a reply.
func roomChatEntries(chats []tg.ChatClass, chatID int64) []tg.ChatClass {
	var out []tg.ChatClass
	for _, c := range chats {
		switch chat := c.(type) {
		case *tg.Chat:
			if chat.ID == chatID {
				out = append(out, c)
			}
		case *tg.ChatForbidden:
			if chat.ID == chatID {
				out = append(out, c)
			}
		}
	}
	return out
}

// createRowUsers returns the member ids a create-row service message carries in
// msgs, and whether such a row is present.
func createRowUsers(msgs []tg.MessageClass) ([]int64, bool) {
	for _, m := range msgs {
		service, ok := m.(*tg.MessageService)
		if !ok {
			continue
		}
		if action, ok := service.Action.(*tg.MessageActionChatCreate); ok {
			return action.Users, true
		}
	}
	return nil, false
}

// assertRoomNotMixed checks one reply's view of the room. Live entries must all
// be tg.Chat with the pre-removal count and create-row roster; forbidden entries
// must carry no roster. The joiner must appear nowhere in the reply.
func assertRoomNotMixed(t *testing.T, room snapshotRoom, chats []tg.ChatClass, users []tg.UserClass, createUsers []int64, hasCreate bool) {
	t.Helper()
	entries := roomChatEntries(chats, room.chat.ID)
	if len(entries) == 0 {
		t.Fatalf("reply has no entry for the room; chats = %v", chats)
	}
	live, forbidden := 0, 0
	for _, entry := range entries {
		switch chat := entry.(type) {
		case *tg.Chat:
			live++
			if chat.ParticipantsCount != 3 {
				t.Errorf("live room count = %d, want 3 (the pre-removal roster)", chat.ParticipantsCount)
			}
		case *tg.ChatForbidden:
			forbidden++
		}
	}
	if live > 0 && forbidden > 0 {
		t.Fatalf("reply mixes a live room with ChatForbidden: %d live, %d forbidden", live, forbidden)
	}
	if hasCreate {
		if forbidden > 0 && len(createUsers) > 0 {
			t.Fatalf("removed viewer got a create-row roster %v next to ChatForbidden", createUsers)
		}
		if live > 0 {
			want := []int64{room.creator.ID, room.viewer.ID, room.stable.ID}
			slices.Sort(want)
			got := slices.Clone(createUsers)
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("create-row roster = %v, want %v", got, want)
			}
		}
	}
	if slices.Contains(createUsers, room.joiner.ID) {
		t.Fatalf("create-row roster names the joiner added after the viewer left: %v", createUsers)
	}
	for _, u := range users {
		if user, ok := u.(*tg.User); ok && user.ID == room.joiner.ID {
			t.Fatalf("reply names the joiner added after the viewer left")
		}
	}
}

func TestGetDialogsReplyNeverMixesRemovedViewerRoomState(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	room := newSnapshotRoom(t, s)

	var mutationErr error
	enc, err := api.GetDialogsForTestWithBeforeLoadChatsHook(s, room.viewer.ID, room.swapViewerForJoiner(t, s, &mutationErr))
	if err != nil {
		t.Fatalf("getDialogs: %v", err)
	}
	if mutationErr != nil {
		t.Fatalf("mutate room during read: %v", mutationErr)
	}
	res := dialogsResult(t, enc)
	createUsers, hasCreate := createRowUsers(res.Messages)
	if !hasCreate {
		t.Fatalf("reply carries no create row, so the roster is not checked")
	}
	assertRoomNotMixed(t, room, res.Chats, res.Users, createUsers, hasCreate)
}

func TestGetDifferenceReplyNeverMixesRemovedViewerRoomState(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	room := newSnapshotRoom(t, s)

	var mutationErr error
	swap := room.swapViewerForJoiner(t, s, &mutationErr)
	store.SetChatListInfoBeforeSnapshotHook(s, func() { swap() })
	t.Cleanup(func() { store.SetChatListInfoBeforeSnapshotHook(s, nil) })

	updates, users, chats, err := api.BuildUpdatesChatsForTest(s, room.viewer.ID, 0)
	if err != nil {
		t.Fatalf("getDifference: %v", err)
	}
	if mutationErr != nil {
		t.Fatalf("mutate room during read: %v", mutationErr)
	}
	var msgs []tg.MessageClass
	for _, u := range updates {
		if m, ok := u.(*tg.UpdateNewMessage); ok {
			msgs = append(msgs, m.Message)
		}
	}
	createUsers, hasCreate := createRowUsers(msgs)
	if !hasCreate {
		t.Fatalf("reply carries no create row, so the roster is not checked")
	}
	assertRoomNotMixed(t, room, chats, users, createUsers, hasCreate)
}

// TestGetDifferenceParticipantDeleteNeverDisclosesPostRemovalVersion removes the
// viewer, adds a joiner, then renders a participant-delete event for the room.
// The update must not carry the room's live version, which the add has moved
// past the removal, and the room must be ChatForbidden in the same reply.
func TestGetDifferenceParticipantDeleteNeverDisclosesPostRemovalVersion(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	room := newSnapshotRoom(t, s)

	var mutationErr error
	room.swapViewerForJoiner(t, s, &mutationErr)()
	if mutationErr != nil {
		t.Fatalf("remove viewer and add joiner: %v", mutationErr)
	}
	live, ok, err := s.ChatByID(context.Background(), room.chat.ID)
	if err != nil || !ok {
		t.Fatalf("live chat: ok=%v err=%v", ok, err)
	}

	events := []store.Event{{Pts: 1, Type: store.EventChatParticipantDelete, LocalID: room.chat.ID}}
	updates, _, chats, err := api.BuildUpdateBatchForTest(s, room.viewer.ID, events)
	if err != nil {
		t.Fatalf("render participant delete: %v", err)
	}
	if len(updates) != 1 {
		t.Fatalf("updates = %d, want 1", len(updates))
	}
	removal, ok := updates[0].(*tg.UpdateChatParticipantDelete)
	if !ok {
		t.Fatalf("update = %T, want *tg.UpdateChatParticipantDelete", updates[0])
	}
	if removal.Version == live.Version {
		t.Fatalf("removed viewer got the live version %d, which is post-add", live.Version)
	}
	if removal.Version != 0 {
		t.Fatalf("removed viewer got version %d, want 0 (no event-time version is stored)", removal.Version)
	}
	entries := roomChatEntries(chats, room.chat.ID)
	if len(entries) != 1 {
		t.Fatalf("room entries = %d, want 1", len(entries))
	}
	if _, ok := entries[0].(*tg.ChatForbidden); !ok {
		t.Fatalf("room entry = %T, want *tg.ChatForbidden", entries[0])
	}
}

func TestSearchGlobalReplyNeverMixesRemovedViewerRoomState(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	room := newSnapshotRoom(t, s)

	var mutationErr error
	swap := room.swapViewerForJoiner(t, s, &mutationErr)
	store.SetChatListInfoBeforeSnapshotHook(s, func() { swap() })
	t.Cleanup(func() { store.SetChatListInfoBeforeSnapshotHook(s, nil) })

	enc, err := api.SearchGlobalForTest(s, room.viewer.ID, &tg.MessagesSearchGlobalRequest{
		Q: "Snapshot", Filter: &tg.InputMessagesFilterEmpty{}, OffsetPeer: &tg.InputPeerEmpty{},
	})
	if err != nil {
		t.Fatalf("searchGlobal: %v", err)
	}
	if mutationErr != nil {
		t.Fatalf("mutate room during read: %v", mutationErr)
	}
	res, ok := enc.(*tg.MessagesMessagesSlice)
	if !ok {
		t.Fatalf("searchGlobal = %T, want messagesSlice", enc)
	}
	createUsers, hasCreate := createRowUsers(res.Messages)
	if !hasCreate {
		t.Fatalf("reply carries no create row, so the roster is not checked")
	}
	assertRoomNotMixed(t, room, res.Chats, res.Users, createUsers, hasCreate)
}

func TestSearchChatReplyNeverMixesRemovedViewerRoomState(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	room := newSnapshotRoom(t, s)

	var mutationErr error
	swap := room.swapViewerForJoiner(t, s, &mutationErr)
	store.SetChatListInfoBeforeSnapshotHook(s, func() { swap() })
	t.Cleanup(func() { store.SetChatListInfoBeforeSnapshotHook(s, nil) })

	enc, err := api.SearchForTest(s, room.viewer.ID, &tg.MessagesSearchRequest{
		Peer:   &tg.InputPeerChat{ChatID: room.chat.ID},
		Q:      "Snapshot",
		Filter: &tg.InputMessagesFilterEmpty{},
	})
	if err != nil {
		t.Fatalf("search chat: %v", err)
	}
	if mutationErr != nil {
		t.Fatalf("mutate room during read: %v", mutationErr)
	}
	res, ok := enc.(*tg.MessagesMessages)
	if !ok {
		t.Fatalf("search chat = %T, want messages", enc)
	}
	createUsers, hasCreate := createRowUsers(res.Messages)
	if !hasCreate {
		t.Fatalf("reply carries no create row, so the roster is not checked")
	}
	assertRoomNotMixed(t, room, res.Chats, res.Users, createUsers, hasCreate)
}

func TestForwardReplyNeverMixesRemovedViewerRoomState(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	room := newSnapshotRoom(t, s)

	sent, err := api.SendMessageForTest(s, room.viewer.ID, &tg.MessagesSendMessageRequest{
		Peer: &tg.InputPeerChat{ChatID: room.chat.ID}, Message: "forward me", RandomID: 7001,
	})
	if err != nil {
		t.Fatalf("send source: %v", err)
	}
	sourceID := updateMessageID(t, sent)

	var mutationErr error
	swap := room.swapViewerForJoiner(t, s, &mutationErr)
	store.SetChatListInfoSnapshotHook(s, func([]int64) { swap() })
	t.Cleanup(func() { store.SetChatListInfoSnapshotHook(s, nil) })

	enc, err := api.ForwardMessagesForTest(s, room.viewer.ID, &tg.MessagesForwardMessagesRequest{
		FromPeer: &tg.InputPeerChat{ChatID: room.chat.ID},
		ToPeer:   &tg.InputPeerChat{ChatID: room.chat.ID},
		ID:       []int{sourceID},
		RandomID: []int64{7002},
	})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	if mutationErr != nil {
		t.Fatalf("mutate room during read: %v", mutationErr)
	}
	res, ok := enc.(*tg.Updates)
	if !ok {
		t.Fatalf("forward = %T, want updates", enc)
	}
	assertRoomNotMixed(t, room, res.Chats, res.Users, nil, false)
}

// dialogsResult asserts the reply is a full messages.dialogs and returns it.
func dialogsResult(t *testing.T, enc bin.Encoder) *tg.MessagesDialogs {
	t.Helper()
	res, ok := enc.(*tg.MessagesDialogs)
	if !ok {
		t.Fatalf("getDialogs = %T, want messagesDialogs", enc)
	}
	return res
}

// updateMessageID returns the id the server assigned to the sender's message in
// a send reply.
func updateMessageID(t *testing.T, enc bin.Encoder) int {
	t.Helper()
	updates, ok := enc.(*tg.Updates)
	if !ok {
		t.Fatalf("send reply = %T, want updates", enc)
	}
	for _, u := range updates.Updates {
		if m, ok := u.(*tg.UpdateMessageID); ok {
			return m.ID
		}
	}
	t.Fatalf("send reply carries no UpdateMessageID")
	return 0
}
