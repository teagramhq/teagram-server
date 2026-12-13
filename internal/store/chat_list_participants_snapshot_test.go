package store_test

import (
	"context"
	"testing"

	"github.com/teagramhq/teagram-server/internal/store"
)

// TestChatListInfoWithParticipantsRejectsUnrequestedParticipantChat pins the
// caller contract: a member list may only be requested for a chat named in
// chatIDs. The store must fail rather than return an empty list for it.
func TestChatListInfoWithParticipantsRejectsUnrequestedParticipantChat(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551276001")
	member := mustUser(t, s, "+15551276002")
	chat := chatWith(t, s, creator, member)

	_, err := s.ChatListInfoWithParticipantsForMemberSnapshot(ctx, member.ID, nil, []int64{chat.ID})
	if err == nil {
		t.Fatal("participant chat outside chatIDs succeeded, want an error")
	}
}

// TestChatListInfoMarkedParticipantReadsOnlyMarkedRows pins the marker read: a
// marked member's row comes from the snapshot, and no other roster row does.
func TestChatListInfoMarkedParticipantReadsOnlyMarkedRows(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551276011")
	marked := mustUser(t, s, "+15551276012")
	other := mustUser(t, s, "+15551276013")
	chat := chatWith(t, s, creator, marked, other)

	snapshot, err := s.ChatListInfoWithRostersAndMarksForMemberSnapshot(ctx, creator.ID,
		[]int64{chat.ID}, nil, []store.ChatUserRef{{ChatID: chat.ID, UserID: marked.ID}})
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	p, ok := snapshot.MarkedParticipant(chat.ID, marked.ID)
	if !ok {
		t.Fatal("marked member row missing from snapshot")
	}
	if p.UserID != marked.ID {
		t.Fatalf("marked row user = %d, want %d", p.UserID, marked.ID)
	}
	if _, ok := snapshot.MarkedParticipant(chat.ID, other.ID); ok {
		t.Fatal("unmarked member row exposed by snapshot")
	}
	member, ok := snapshot.Member(chat.ID)
	if !ok {
		t.Fatal("creator is not a member of the chat in the snapshot")
	}
	if _, loaded := member.Roster(); loaded {
		t.Fatal("marker read loaded the full roster")
	}
}

// TestChatListInfoSnapshotRecordsRequestedChats pins what the snapshot knows
// about its own request: a chat named in chatIDs is requested, a member chat
// that was not named is not, so a renderer can tell the two apart.
func TestChatListInfoSnapshotRecordsRequestedChats(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551276021")
	member := mustUser(t, s, "+15551276022")
	requested := chatWith(t, s, creator, member)
	unrequested := chatWith(t, s, creator, member)

	snapshot, err := s.ChatListInfoForMemberSnapshot(ctx, member.ID, []int64{requested.ID})
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if !snapshot.Requested(requested.ID) {
		t.Fatal("requested member chat reported as not requested")
	}
	if _, ok := snapshot.Member(unrequested.ID); ok {
		t.Fatal("unrequested member chat present in snapshot")
	}
	if snapshot.Requested(unrequested.ID) {
		t.Fatal("unrequested member chat reported as requested")
	}
	if _, loaded := mustMember(t, snapshot, requested.ID).Roster(); loaded {
		t.Fatal("roster reported loaded without being requested")
	}
}

func mustMember(t *testing.T, snapshot store.ChatListInfoSnapshot, chatID int64) store.ChatListMember {
	t.Helper()
	member, ok := snapshot.Member(chatID)
	if !ok {
		t.Fatalf("chat %d missing from snapshot", chatID)
	}
	return member
}

// TestChatListInfoMarkedParticipantHidesNonMemberViewer pins the removed-viewer
// rule: a viewer who is not a member of the chat gets no marked member row.
func TestChatListInfoMarkedParticipantHidesNonMemberViewer(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551276021")
	marked := mustUser(t, s, "+15551276022")
	outsider := mustUser(t, s, "+15551276023")
	chat := chatWith(t, s, creator, marked)

	snapshot, err := s.ChatListInfoWithRostersAndMarksForMemberSnapshot(ctx, outsider.ID,
		[]int64{chat.ID}, nil, []store.ChatUserRef{{ChatID: chat.ID, UserID: marked.ID}})
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if _, ok := snapshot.MarkedParticipant(chat.ID, marked.ID); ok {
		t.Fatal("non-member viewer received a marked member row")
	}
}

// TestChatListInfoRejectsUnrequestedMarkedChat pins the caller contract: a mark
// may only name a chat listed in chatIDs.
func TestChatListInfoRejectsUnrequestedMarkedChat(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551276031")
	member := mustUser(t, s, "+15551276032")
	chat := chatWith(t, s, creator, member)

	_, err := s.ChatListInfoWithRostersAndMarksForMemberSnapshot(ctx, member.ID,
		nil, nil, []store.ChatUserRef{{ChatID: chat.ID, UserID: member.ID}})
	if err == nil {
		t.Fatal("mark outside chatIDs succeeded, want an error")
	}
}
