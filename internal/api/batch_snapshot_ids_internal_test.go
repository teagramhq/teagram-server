package api

import (
	"slices"
	"testing"

	"github.com/teagramhq/teagram-server/internal/store"
)

// A read or pin event renders no create row, so a batch made only of them must
// not ask for the create action's member list. Only a new message or an edit
// that serializes the create row names its chat.
func TestBatchChatSnapshotIDsReadOnlyBatchSkipsCreateRoster(t *testing.T) {
	t.Parallel()
	createRow := store.Message{
		LocalID: 7, PeerType: store.PeerTypeChat, PeerID: 3,
		Action: store.ChatActionCreate,
	}
	msgs := map[int64]store.Message{7: createRow}

	for _, typ := range []store.EventType{store.EventReadIn, store.EventReadOut, store.EventPin, store.EventUnpin} {
		events := []store.Event{{Pts: 1, Type: typ, LocalID: 7}}
		chatIDs, createIDs := batchChatSnapshotIDs(events, msgs)
		if !slices.Equal(chatIDs, []int64{3}) {
			t.Fatalf("event %d: chat ids = %v, want [3]", typ, chatIDs)
		}
		if len(createIDs) != 0 {
			t.Fatalf("event %d: create chat ids = %v, want none", typ, createIDs)
		}
	}
}

func TestBatchChatSnapshotIDsCreateRosterOnlyForSerializedCreateRows(t *testing.T) {
	t.Parallel()
	create := store.Message{LocalID: 7, PeerType: store.PeerTypeChat, PeerID: 3, Action: store.ChatActionCreate}
	deletedCreate := store.Message{LocalID: 8, PeerType: store.PeerTypeChat, PeerID: 4, Action: store.ChatActionCreate, Deleted: true}
	msgs := map[int64]store.Message{7: create, 8: deletedCreate}

	events := []store.Event{
		{Pts: 1, Type: store.EventNewMessage, LocalID: 7},
		{Pts: 2, Type: store.EventEdit, LocalID: 8},
		{Pts: 3, Type: store.EventReadIn, LocalID: 7},
	}
	chatIDs, createIDs := batchChatSnapshotIDs(events, msgs)
	slices.Sort(chatIDs)
	slices.Sort(createIDs)
	if !slices.Equal(chatIDs, []int64{3}) {
		t.Fatalf("chat ids = %v, want [3]: a deleted create row renders no chat", chatIDs)
	}
	if !slices.Equal(createIDs, []int64{3}) {
		t.Fatalf("create chat ids = %v, want [3]: a deleted create row serializes no roster", createIDs)
	}
}

// A deleted new message or edit renders only MessageEmpty, so its chat must not
// be loaded or counted. A batch of only such events names no chat at all.
func TestBatchChatSnapshotIDsDeletedOnlyBatchNamesNoChat(t *testing.T) {
	t.Parallel()
	deletedCreate := store.Message{LocalID: 8, PeerType: store.PeerTypeChat, PeerID: 4, Action: store.ChatActionCreate, Deleted: true}
	deletedText := store.Message{LocalID: 9, PeerType: store.PeerTypeChat, PeerID: 5, Deleted: true}
	msgs := map[int64]store.Message{8: deletedCreate, 9: deletedText}

	events := []store.Event{
		{Pts: 1, Type: store.EventNewMessage, LocalID: 8},
		{Pts: 2, Type: store.EventEdit, LocalID: 9},
	}
	chatIDs, createIDs := batchChatSnapshotIDs(events, msgs)
	if len(chatIDs) != 0 {
		t.Fatalf("chat ids = %v, want none", chatIDs)
	}
	if len(createIDs) != 0 {
		t.Fatalf("create chat ids = %v, want none", createIDs)
	}
}

// A read or pin event on a deleted row still names its chat, so that chat stays
// in the snapshot even though the row itself renders no message.
func TestBatchChatSnapshotIDsDeletedRowKeepsReadAndPinChat(t *testing.T) {
	t.Parallel()
	deletedText := store.Message{LocalID: 9, PeerType: store.PeerTypeChat, PeerID: 5, Deleted: true}
	msgs := map[int64]store.Message{9: deletedText}

	for _, typ := range []store.EventType{store.EventReadIn, store.EventPin} {
		events := []store.Event{{Pts: 1, Type: typ, LocalID: 9}}
		chatIDs, createIDs := batchChatSnapshotIDs(events, msgs)
		if !slices.Equal(chatIDs, []int64{5}) {
			t.Fatalf("event %d: chat ids = %v, want [5]", typ, chatIDs)
		}
		if len(createIDs) != 0 {
			t.Fatalf("event %d: create chat ids = %v, want none", typ, createIDs)
		}
	}
}
