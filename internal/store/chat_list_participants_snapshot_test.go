package store_test

import (
	"context"
	"testing"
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
