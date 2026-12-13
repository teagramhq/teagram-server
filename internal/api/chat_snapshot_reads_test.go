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
// members. The viewer is removed and two joiners are added while a reply reads
// the room, so every reply here must show the room either as it was before the
// removal or as it is after it, never a mix of the two. The two joiners make the
// post-change count differ from the pre-removal count of three.
type snapshotRoom struct {
	creator, viewer, stable, joiner, joiner2 store.User
	chat                                     store.Chat
}

// joinerIDs returns the ids of the users added after the viewer left.
func (r snapshotRoom) joinerIDs() []int64 {
	return []int64{r.joiner.ID, r.joiner2.ID}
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
	if room.joiner2, err = s.CreateUser(ctx, "+15551300005"); err != nil {
		t.Fatalf("second joiner: %v", err)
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

// swapPoint says where in a reply the room change commits.
type swapPoint int

const (
	// swapBeforeSnapshot commits the change before the reply's chat snapshot
	// opens, so the whole reply reads the post-change room.
	swapBeforeSnapshot swapPoint = iota
	// swapMidSnapshot commits the change after the snapshot's membership select
	// and before its roster read. A roster read outside that snapshot would then
	// name the joiner while the membership decision still shows the viewer.
	swapMidSnapshot
	// swapAtSeam commits the change at the reply's own seam, which the test names
	// with a handler hook: after the create-row roster read for getDifference and
	// searchGlobal, and after the chat peer's membership check for search-in-chat.
	// The roster read is the step the reply must not answer from a later state.
	swapAtSeam
)

var swapPoints = []struct {
	name  string
	point swapPoint
}{
	{name: "before snapshot", point: swapBeforeSnapshot},
	{name: "mid snapshot", point: swapMidSnapshot},
}

// seamSwapPoints adds the reply's own seam to the store-level points.
var seamSwapPoints = []struct {
	name  string
	point swapPoint
}{
	{name: "before snapshot", point: swapBeforeSnapshot},
	{name: "mid snapshot", point: swapMidSnapshot},
	{name: "at reply seam", point: swapAtSeam},
}

// roomSwap is the viewer's removal followed by the joiners' adds. It runs once,
// from a hook inside a read, so the change commits between that read's steps.
type roomSwap struct {
	s     *store.Store
	room  snapshotRoom
	fired bool
	err   error
}

func (r snapshotRoom) newSwap(s *store.Store) *roomSwap {
	return &roomSwap{s: s, room: r}
}

// run removes the viewer and then adds each joiner. Later calls do nothing.
func (w *roomSwap) run() {
	if w.fired {
		return
	}
	w.fired = true
	ctx := context.Background()
	if _, _, _, err := w.s.RemoveChatUser(ctx, w.room.chat.ID, w.room.viewer.ID, w.room.creator.ID); err != nil {
		w.err = err
		return
	}
	for _, joiner := range []store.User{w.room.joiner, w.room.joiner2} {
		if _, _, _, err := w.s.AddChatUser(ctx, w.room.chat.ID, joiner.ID, w.room.creator.ID); err != nil {
			w.err = err
			return
		}
	}
}

// install points the store hook for point at run. The hook is cleared when the
// test ends. Callers of getDialogs use its own before-load hook instead.
func (w *roomSwap) install(t *testing.T, point swapPoint) {
	t.Helper()
	switch point {
	case swapBeforeSnapshot:
		store.SetChatListInfoBeforeSnapshotHook(w.s, func() { w.run() })
		t.Cleanup(func() { store.SetChatListInfoBeforeSnapshotHook(w.s, nil) })
	case swapMidSnapshot:
		store.SetChatListInfoSnapshotHook(w.s, func([]int64) { w.run() })
		t.Cleanup(func() { store.SetChatListInfoSnapshotHook(w.s, nil) })
	}
}

// seamHook returns the hook a reply's seam runs for point, or nil when point is a
// store-level pause that install sets instead.
func (w *roomSwap) seamHook(point swapPoint) func() {
	if point == swapAtSeam {
		return w.run
	}
	return nil
}

// check fails the test unless the change ran during the read and committed.
// A read that never reaches its hook would otherwise pass without exercising
// the race.
func (w *roomSwap) check(t *testing.T) {
	t.Helper()
	if !w.fired {
		t.Fatal("room change never ran, so the reply was not read against a concurrent change")
	}
	if w.err != nil {
		t.Fatalf("commit room change during read: %v", w.err)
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
			// The roster is in user id order, which is what a reply without a
			// concurrent change serves, so the order itself is compared.
			want := []int64{room.creator.ID, room.viewer.ID, room.stable.ID}
			slices.Sort(want)
			if !slices.Equal(createUsers, want) {
				t.Fatalf("create-row roster = %v, want %v", createUsers, want)
			}
		}
	}
	for _, joiner := range room.joinerIDs() {
		if slices.Contains(createUsers, joiner) {
			t.Fatalf("create-row roster names a joiner added after the viewer left: %v", createUsers)
		}
	}
	for _, u := range users {
		if slices.Contains(room.joinerIDs(), u.GetID()) {
			t.Fatalf("reply names a joiner added after the viewer left: user %d", u.GetID())
		}
	}
}

func TestGetDialogsReplyNeverMixesRemovedViewerRoomState(t *testing.T) {
	t.Parallel()
	for _, tc := range swapPoints {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t)
			room := newSnapshotRoom(t, s)
			swap := room.newSwap(s)

			var enc bin.Encoder
			var err error
			if tc.point == swapBeforeSnapshot {
				enc, err = api.GetDialogsForTestWithBeforeLoadChatsHook(s, room.viewer.ID, swap.run)
			} else {
				swap.install(t, tc.point)
				enc, err = api.GetDialogsForTest(s, room.viewer.ID)
			}
			if err != nil {
				t.Fatalf("getDialogs: %v", err)
			}
			swap.check(t)
			res := dialogsResult(t, enc)
			createUsers, hasCreate := createRowUsers(res.Messages)
			if !hasCreate {
				t.Fatalf("reply carries no create row, so the roster is not checked")
			}
			assertRoomNotMixed(t, room, res.Chats, res.Users, createUsers, hasCreate)
		})
	}
}

func TestGetDifferenceReplyNeverMixesRemovedViewerRoomState(t *testing.T) {
	t.Parallel()
	for _, tc := range seamSwapPoints {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t)
			room := newSnapshotRoom(t, s)
			swap := room.newSwap(s)
			swap.install(t, tc.point)

			updates, users, chats, err := api.BuildUpdatesChatsWithAfterEventsHookForTest(s, room.viewer.ID, 0, swap.seamHook(tc.point))
			if err != nil {
				t.Fatalf("getDifference: %v", err)
			}
			swap.check(t)
			assertDifferenceNotMixed(t, room, updates, users, chats)
		})
	}
}

// TestPushReplyNeverMixesRemovedViewerRoomState renders the batch the push path
// builds for the removed viewer. Deliver calls buildUpdates with the basic unread
// count off, so this runs the same reads with that flag cleared.
func TestPushReplyNeverMixesRemovedViewerRoomState(t *testing.T) {
	t.Parallel()
	for _, tc := range seamSwapPoints {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t)
			room := newSnapshotRoom(t, s)
			swap := room.newSwap(s)
			swap.install(t, tc.point)

			updates, users, chats, err := api.BuildUpdatesChatsForPushWithAfterEventsHookForTest(s, room.viewer.ID, 0, swap.seamHook(tc.point))
			if err != nil {
				t.Fatalf("push batch: %v", err)
			}
			swap.check(t)
			assertDifferenceNotMixed(t, room, updates, users, chats)
		})
	}
}

// assertDifferenceNotMixed checks the room in a getDifference or push batch: the
// create row among its new messages must carry a roster the room agrees with.
func assertDifferenceNotMixed(t *testing.T, room snapshotRoom, updates []tg.UpdateClass, users []tg.UserClass, chats []tg.ChatClass) {
	t.Helper()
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

// TestCreateRowRosterInUserIDOrderWithoutConcurrency pins the roster order a
// reply serves when nothing changes the room during the read.
func TestCreateRowRosterInUserIDOrderWithoutConcurrency(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	room := newSnapshotRoom(t, s)

	enc, err := api.GetDialogsForTest(s, room.viewer.ID)
	if err != nil {
		t.Fatalf("getDialogs: %v", err)
	}
	res := dialogsResult(t, enc)
	createUsers, hasCreate := createRowUsers(res.Messages)
	if !hasCreate {
		t.Fatalf("reply carries no create row, so the roster is not checked")
	}
	want := []int64{room.creator.ID, room.viewer.ID, room.stable.ID}
	if !slices.Equal(createUsers, want) {
		t.Fatalf("create-row roster = %v, want %v in user id order", createUsers, want)
	}
	assertRoomNotMixed(t, room, res.Chats, res.Users, createUsers, hasCreate)
}

// TestGetDifferenceParticipantDeleteNeverDisclosesPostRemovalVersion removes the
// viewer, adds a joiner, then renders a participant-delete event for the room.
// The update must not carry the room's live version, which the add has moved
// past the removal, and the room must be ChatForbidden in the same reply.
func TestGetDifferenceParticipantDeleteNeverDisclosesPostRemovalVersion(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	room := newSnapshotRoom(t, s)

	swap := room.newSwap(s)
	swap.run()
	swap.check(t)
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

// TestGetDifferenceParticipantDeleteShowsLiveVersionToMember renders a
// participant-delete event for a viewer who is still in the room. That viewer may
// see the live version, and the room must come back as a live chat.
func TestGetDifferenceParticipantDeleteShowsLiveVersionToMember(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	room := newSnapshotRoom(t, s)
	ctx := context.Background()
	live, ok, err := s.ChatByID(ctx, room.chat.ID)
	if err != nil || !ok {
		t.Fatalf("live chat: ok=%v err=%v", ok, err)
	}

	events := []store.Event{{Pts: 1, Type: store.EventChatParticipantDelete, LocalID: room.chat.ID}}
	updates, _, chats, err := api.BuildUpdateBatchForTest(s, room.stable.ID, events)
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
	if removal.Version != live.Version {
		t.Fatalf("member got version %d, want the live version %d", removal.Version, live.Version)
	}
	entries := roomChatEntries(chats, room.chat.ID)
	if len(entries) != 1 {
		t.Fatalf("room entries = %d, want 1", len(entries))
	}
	if _, ok := entries[0].(*tg.Chat); !ok {
		t.Fatalf("room entry = %T, want a live *tg.Chat for the member", entries[0])
	}
}

// TestGetDifferenceParticipantDeleteFailsForMissingChat pins the error a
// participant-delete event gets when its chat row does not exist. The batch must
// fail rather than emit an update that names no chat.
func TestGetDifferenceParticipantDeleteFailsForMissingChat(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	room := newSnapshotRoom(t, s)

	events := []store.Event{{Pts: 1, Type: store.EventChatParticipantDelete, LocalID: room.chat.ID + 1_000_000}}
	if _, _, _, err := api.BuildUpdateBatchForTest(s, room.viewer.ID, events); err == nil {
		t.Fatal("participant delete for a missing chat rendered, want an error")
	}
}

// TestChatListInfoParticipantsOmitMemberAddedMidSnapshot checks the store read
// the participant-list replies build on. A removal and a joiner add commit
// between the membership select and the roster read of one snapshot, so the
// returned participants must omit the joiner. It lives here rather than in
// internal/store because that package runs under SQLite, where the fan-out
// writes this test needs are not ported.
func TestChatListInfoParticipantsOmitMemberAddedMidSnapshot(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	room := newSnapshotRoom(t, s)
	swap := room.newSwap(s)
	swap.install(t, swapMidSnapshot)

	snapshot, err := s.ChatListInfoWithParticipantsForMemberSnapshot(context.Background(), room.viewer.ID, []int64{room.chat.ID}, []int64{room.chat.ID})
	if err != nil {
		t.Fatalf("chat list info snapshot: %v", err)
	}
	swap.check(t)
	member, ok := snapshot.Member(room.chat.ID)
	if !ok {
		t.Fatal("viewer's snapshot has no chat entry; the viewer was a member when the snapshot opened")
	}
	if got := member.ParticipantCount; got != 3 {
		t.Errorf("participant count = %d, want 3 (the pre-removal roster)", got)
	}
	participants, loaded := member.Roster()
	if !loaded {
		t.Fatal("roster was requested for the room but the snapshot reports it unloaded")
	}
	got := make([]int64, 0, len(participants))
	for _, p := range participants {
		got = append(got, p.UserID)
	}
	want := []int64{room.creator.ID, room.viewer.ID, room.stable.ID}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("participants = %v, want %v with the joiner %d absent", got, want, room.joiner.ID)
	}
}

// TestLoadChatsFromSnapshotRejectsUnrequestedMemberChat pins the chat-list
// contract: a viewer who is a member of a chat the snapshot was not asked for
// gets an error, never ChatForbidden, which would read as a removal. A requested
// chat the viewer is not in still degrades to ChatForbidden.
func TestLoadChatsFromSnapshotRejectsUnrequestedMemberChat(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	room := newSnapshotRoom(t, s)
	ctx := context.Background()
	other, err := s.CreateChat(ctx, room.creator.ID, "Other Room", []int64{room.viewer.ID})
	if err != nil {
		t.Fatalf("create other chat: %v", err)
	}

	snapshot, err := s.ChatListInfoForMemberSnapshot(ctx, room.viewer.ID, []int64{room.chat.ID})
	if err != nil {
		t.Fatalf("chat list info snapshot: %v", err)
	}
	if _, err := api.LoadChatsFromSnapshotForTest(s, []int64{other.ID}, room.viewer.ID, snapshot); err == nil {
		t.Fatal("member chat outside the snapshot's request rendered, want an error")
	}

	nonMember, err := s.ChatListInfoForMemberSnapshot(ctx, room.joiner.ID, []int64{room.chat.ID})
	if err != nil {
		t.Fatalf("chat list info snapshot for non-member: %v", err)
	}
	chats, err := api.LoadChatsFromSnapshotForTest(s, []int64{room.chat.ID}, room.joiner.ID, nonMember)
	if err != nil {
		t.Fatalf("requested non-member chat: %v", err)
	}
	if len(chats) != 1 {
		t.Fatalf("requested non-member chats = %d entries, want 1", len(chats))
	}
	if _, ok := chats[0].(*tg.ChatForbidden); !ok {
		t.Fatalf("requested non-member entry = %T, want ChatForbidden", chats[0])
	}
}

func TestSearchGlobalReplyNeverMixesRemovedViewerRoomState(t *testing.T) {
	t.Parallel()
	for _, tc := range seamSwapPoints {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t)
			room := newSnapshotRoom(t, s)
			swap := room.newSwap(s)
			swap.install(t, tc.point)

			enc, err := api.SearchGlobalForTestWithAfterRostersHook(s, room.viewer.ID, &tg.MessagesSearchGlobalRequest{
				Q: "Snapshot", Filter: &tg.InputMessagesFilterEmpty{}, OffsetPeer: &tg.InputPeerEmpty{},
			}, swap.seamHook(tc.point))
			if err != nil {
				t.Fatalf("searchGlobal: %v", err)
			}
			swap.check(t)
			res, ok := enc.(*tg.MessagesMessagesSlice)
			if !ok {
				t.Fatalf("searchGlobal = %T, want messagesSlice", enc)
			}
			createUsers, hasCreate := createRowUsers(res.Messages)
			if !hasCreate {
				t.Fatalf("reply carries no create row, so the roster is not checked")
			}
			assertRoomNotMixed(t, room, res.Chats, res.Users, createUsers, hasCreate)
		})
	}
}

func TestSearchChatReplyNeverMixesRemovedViewerRoomState(t *testing.T) {
	t.Parallel()
	for _, tc := range seamSwapPoints {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t)
			room := newSnapshotRoom(t, s)
			swap := room.newSwap(s)
			swap.install(t, tc.point)

			enc, err := api.SearchForTestWithAfterMembershipHook(s, room.viewer.ID, &tg.MessagesSearchRequest{
				Peer:   &tg.InputPeerChat{ChatID: room.chat.ID},
				Q:      "Snapshot",
				Filter: &tg.InputMessagesFilterEmpty{},
			}, swap.seamHook(tc.point))
			if err != nil {
				t.Fatalf("search chat: %v", err)
			}
			swap.check(t)
			res, ok := enc.(*tg.MessagesMessages)
			if !ok {
				t.Fatalf("search chat = %T, want messages", enc)
			}
			createUsers, hasCreate := createRowUsers(res.Messages)
			if !hasCreate {
				t.Fatalf("reply carries no create row, so the roster is not checked")
			}
			assertRoomNotMixed(t, room, res.Chats, res.Users, createUsers, hasCreate)
		})
	}
}

// TestForwardReplyNeverMixesRemovedViewerRoomState forwards a message from a chat
// the viewer stays in into the room the viewer is removed from. A forward reply
// names only its destination, so the room the change hits is the destination, and
// it must come back wholly pre-removal or wholly post-removal. The source is a
// separate chat the change never touches.
func TestForwardReplyNeverMixesRemovedViewerRoomState(t *testing.T) {
	t.Parallel()
	for _, tc := range swapPoints {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t)
			room := newSnapshotRoom(t, s)
			ctx := context.Background()
			source, err := s.CreateChat(ctx, room.viewer.ID, "Forward Source", []int64{room.stable.ID})
			if err != nil {
				t.Fatalf("create source chat: %v", err)
			}

			sent, err := api.SendMessageForTest(s, room.viewer.ID, &tg.MessagesSendMessageRequest{
				Peer: &tg.InputPeerChat{ChatID: source.ID}, Message: "forward me", RandomID: 7001,
			})
			if err != nil {
				t.Fatalf("send source: %v", err)
			}
			sourceID := updateMessageID(t, sent)

			swap := room.newSwap(s)
			swap.install(t, tc.point)

			enc, err := api.ForwardMessagesForTest(s, room.viewer.ID, &tg.MessagesForwardMessagesRequest{
				FromPeer: &tg.InputPeerChat{ChatID: source.ID},
				ToPeer:   &tg.InputPeerChat{ChatID: room.chat.ID},
				ID:       []int{sourceID},
				RandomID: []int64{7002},
			})
			if err != nil {
				t.Fatalf("forward: %v", err)
			}
			swap.check(t)
			res, ok := enc.(*tg.Updates)
			if !ok {
				t.Fatalf("forward = %T, want updates", enc)
			}
			assertRoomNotMixed(t, room, res.Chats, res.Users, nil, false)
		})
	}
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

// firstSnapshotChange installs a store hook that runs change once, just before
// the reply's first chat snapshot opens. Every admin marker has been read by
// then, and no chat has. The returned pointer reports whether the change ran.
func firstSnapshotChange(t *testing.T, s *store.Store, change func()) *bool {
	t.Helper()
	fired := new(bool)
	store.SetChatListInfoBeforeSnapshotHook(s, func() {
		if *fired {
			return
		}
		*fired = true
		change()
	})
	t.Cleanup(func() { store.SetChatListInfoBeforeSnapshotHook(s, nil) })
	return fired
}

// chatVersionForTest reads the room's current version.
func chatVersionForTest(t *testing.T, s *store.Store, chatID int64) int {
	t.Helper()
	chat, ok, err := s.ChatByID(context.Background(), chatID)
	if err != nil || !ok {
		t.Fatalf("read chat %d: ok=%v err=%v", chatID, ok, err)
	}
	return chat.Version
}

// TestGetDifferenceAdminUpdateAgreesWithChatSnapshot demotes the promoted member
// after the admin marker is read and before the reply's chat snapshot opens. The
// admin update must carry the snapshot's role and version, the same ones the
// room's Chats entry carries, never the marker-time role and version.
func TestGetDifferenceAdminUpdateAgreesWithChatSnapshot(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	room := newSnapshotRoom(t, s)
	ctx := context.Background()
	if _, _, err := s.SetChatAdmin(ctx, room.chat.ID, room.stable.ID, room.creator.ID, true); err != nil {
		t.Fatalf("promote stable: %v", err)
	}
	versionBefore := chatVersionForTest(t, s, room.chat.ID)

	var changeErr error
	fired := firstSnapshotChange(t, s, func() {
		_, _, changeErr = s.SetChatAdmin(ctx, room.chat.ID, room.stable.ID, room.creator.ID, false)
	})
	enc, err := api.GetDifferenceForTest(s, room.viewer.ID, &tg.UpdatesGetDifferenceRequest{Pts: 0})
	if err != nil {
		t.Fatalf("getDifference: %v", err)
	}
	if !*fired {
		t.Fatal("demotion never ran, so the reply was not read against a concurrent change")
	}
	if changeErr != nil {
		t.Fatalf("demote during read: %v", changeErr)
	}
	if got := chatVersionForTest(t, s, room.chat.ID); got == versionBefore {
		t.Fatal("demotion did not move the chat version, so the test cannot tell the reads apart")
	}

	difference, ok := enc.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("getDifference = %T, want *tg.UpdatesDifference", enc)
	}
	var admin []*tg.UpdateChatParticipantAdmin
	for _, u := range difference.OtherUpdates {
		if a, ok := u.(*tg.UpdateChatParticipantAdmin); ok && a.ChatID == room.chat.ID && a.UserID == room.stable.ID {
			admin = append(admin, a)
		}
	}
	if len(admin) != 1 {
		t.Fatalf("reply has %d admin updates for the promoted member, want 1", len(admin))
	}
	entries := roomChatEntries(difference.Chats, room.chat.ID)
	if len(entries) != 1 {
		t.Fatalf("reply has %d entries for the room, want 1", len(entries))
	}
	live, ok := entries[0].(*tg.Chat)
	if !ok {
		t.Fatalf("room entry = %T, want a live *tg.Chat for the member", entries[0])
	}
	if admin[0].Version != live.Version {
		t.Fatalf("admin update version = %d, Chats entry version = %d; they must come from one snapshot", admin[0].Version, live.Version)
	}
	if admin[0].IsAdmin {
		t.Fatal("admin update still reports the promoted role after the demotion committed before the snapshot")
	}
}

// TestGetDifferenceRemovedViewerGetsNoAdminUpdate removes the viewer after the
// admin marker is read and before the reply's chat snapshot opens. The room must
// come back once, as ChatForbidden, and the removed viewer must get no admin
// update for it: that update would carry a live version the viewer may not see.
func TestGetDifferenceRemovedViewerGetsNoAdminUpdate(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	room := newSnapshotRoom(t, s)
	ctx := context.Background()
	if _, _, err := s.SetChatAdmin(ctx, room.chat.ID, room.stable.ID, room.creator.ID, true); err != nil {
		t.Fatalf("promote stable: %v", err)
	}

	swap := room.newSwap(s)
	fired := firstSnapshotChange(t, s, swap.run)
	enc, err := api.GetDifferenceForTest(s, room.viewer.ID, &tg.UpdatesGetDifferenceRequest{Pts: 0})
	if err != nil {
		t.Fatalf("getDifference: %v", err)
	}
	if !*fired {
		t.Fatal("removal never ran, so the reply was not read against a concurrent change")
	}
	swap.check(t)

	difference, ok := enc.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("getDifference = %T, want *tg.UpdatesDifference", enc)
	}
	entries := roomChatEntries(difference.Chats, room.chat.ID)
	if len(entries) != 1 {
		t.Fatalf("reply has %d entries for the room, want exactly one: %v", len(entries), entries)
	}
	if _, ok := entries[0].(*tg.ChatForbidden); !ok {
		t.Fatalf("removed viewer's room entry = %T, want ChatForbidden", entries[0])
	}
	for _, u := range difference.OtherUpdates {
		if a, ok := u.(*tg.UpdateChatParticipantAdmin); ok && a.ChatID == room.chat.ID {
			t.Fatalf("removed viewer got an admin update for the room: %+v", a)
		}
	}
}

// TestCreateRowUsersRejectsMemberWithoutRoster pins the reverse of the
// participant-chat contract: a viewer who is a member of a chat whose roster
// was not requested gets an error, never an empty member list that would read
// as an empty room. A non-member gets nil.
func TestCreateRowUsersRejectsMemberWithoutRoster(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	room := newSnapshotRoom(t, s)
	ctx := context.Background()

	withoutRoster, err := s.ChatListInfoForMemberSnapshot(ctx, room.viewer.ID, []int64{room.chat.ID})
	if err != nil {
		t.Fatalf("chat list info snapshot: %v", err)
	}
	if _, err := api.CreateRowUsersForTest(withoutRoster, room.chat.ID); err == nil {
		t.Fatal("member without a requested roster returned no error, want one")
	}

	withRoster, err := s.ChatListInfoWithParticipantsForMemberSnapshot(ctx, room.viewer.ID, []int64{room.chat.ID}, []int64{room.chat.ID})
	if err != nil {
		t.Fatalf("chat list info snapshot with roster: %v", err)
	}
	users, err := api.CreateRowUsersForTest(withRoster, room.chat.ID)
	if err != nil || len(users) != 3 {
		t.Fatalf("member with roster = %v, %v; want 3 users and no error", users, err)
	}

	nonMember, err := s.ChatListInfoWithParticipantsForMemberSnapshot(ctx, room.joiner.ID, []int64{room.chat.ID}, []int64{room.chat.ID})
	if err != nil {
		t.Fatalf("chat list info snapshot for non-member: %v", err)
	}
	users, err = api.CreateRowUsersForTest(nonMember, room.chat.ID)
	if err != nil || users != nil {
		t.Fatalf("non-member = %v, %v; want nil and no error", users, err)
	}

	// A chat the snapshot never requested says nothing about membership, so it
	// must error rather than read as a non-member's nil.
	other, err := s.CreateChat(ctx, room.creator.ID, "Unrequested Room", []int64{room.viewer.ID})
	if err != nil {
		t.Fatalf("create unrequested chat: %v", err)
	}
	unrequested, err := s.ChatListInfoWithParticipantsForMemberSnapshot(ctx, room.viewer.ID, []int64{other.ID}, []int64{other.ID})
	if err != nil {
		t.Fatalf("chat list info snapshot for unrequested chat: %v", err)
	}
	if _, err := api.CreateRowUsersForTest(unrequested, room.chat.ID); err == nil {
		t.Fatal("chat the snapshot never requested returned no error, want one")
	}
}
