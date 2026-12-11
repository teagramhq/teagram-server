package store_test

import (
	"context"
	"slices"
	"testing"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

// TestChatListInfoWithParticipantsOmitsMemberAddedMidSnapshot commits a removal
// of the viewer and an add of a joiner between the membership select and the
// participant read of one snapshot. The snapshot must keep the pre-removal view:
// the viewer's Chats entry and a participant list without the joiner.
func TestChatListInfoWithParticipantsOmitsMemberAddedMidSnapshot(t *testing.T) {
	pgtest.SkipSQLite(t, "commits a removal and an add while a PostgreSQL REPEATABLE READ snapshot is open")
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551275001")
	viewer := mustUser(t, s, "+15551275002")
	stable := mustUser(t, s, "+15551275003")
	joiner := mustUser(t, s, "+15551275004")
	chat := chatWith(t, s, creator, viewer, stable)

	var hookErr error
	fired := false
	store.SetChatListInfoSnapshotHook(s, func([]int64) {
		fired = true
		if _, _, _, err := s.RemoveChatUser(ctx, chat.ID, viewer.ID, creator.ID); err != nil {
			hookErr = err
			return
		}
		if _, _, _, err := s.AddChatUser(ctx, chat.ID, joiner.ID, creator.ID); err != nil {
			hookErr = err
		}
	})
	t.Cleanup(func() { store.SetChatListInfoSnapshotHook(s, nil) })

	snapshot, err := s.ChatListInfoWithParticipantsForMemberSnapshot(ctx, viewer.ID, []int64{chat.ID}, []int64{chat.ID})
	if err != nil {
		t.Fatalf("chat list info snapshot: %v", err)
	}
	if !fired {
		t.Fatal("snapshot hook did not fire, so the mid-snapshot change was not exercised")
	}
	if hookErr != nil {
		t.Fatalf("commit removal and add from the hook: %v", hookErr)
	}
	if _, ok := snapshot.Chats[chat.ID]; !ok {
		t.Fatal("viewer's snapshot has no chat entry; the viewer was a member when the snapshot opened")
	}
	if got := snapshot.ParticipantCounts[chat.ID]; got != 3 {
		t.Errorf("participant count = %d, want 3 (the pre-removal roster)", got)
	}
	got := make([]int64, 0, len(snapshot.Participants[chat.ID]))
	for _, p := range snapshot.Participants[chat.ID] {
		got = append(got, p.UserID)
	}
	want := []int64{creator.ID, viewer.ID, stable.ID}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("participants = %v, want %v with the joiner %d absent", got, want, joiner.ID)
	}
}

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
