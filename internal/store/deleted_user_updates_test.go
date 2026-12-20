package store_test

import (
	"maps"
	"slices"
	"testing"

	"github.com/teagramhq/teagram-server/internal/store"
)

func assertDeletedOwnerUnchanged(t *testing.T, s *store.Store, ownerID int64, before int) {
	t.Helper()
	if pts := ptsOf(t, s, ownerID); pts != before {
		t.Errorf("deleted owner pts = %d, want %d", pts, before)
	}
	if events := eventsOf(t, s, ownerID, before); len(events) != 0 {
		t.Errorf("deleted owner events = %+v", events)
	}
}

func TestDeletedUserPollUpdates(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"direct", "group"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			s := open(t)
			creator := mustUser(t, s, "+15551509124")
			deleted := mustUser(t, s, "+15551509125")
			live := []int64{creator.ID}
			var ref store.PollMessageRef
			if kind == "direct" {
				msg := send(t, s, creator, deleted, "poll", 1)
				ref = store.PollMessageRef{PeerType: store.PeerTypeUser, PeerID: deleted.ID, LocalID: msg.LocalID}
			} else {
				member := mustUser(t, s, "+15551509126")
				live = append(live, member.ID)
				chat := chatWith(t, s, creator, deleted, member)
				msg, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "poll", RandomID: 1})
				ref = store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: msg.LocalID}
			}
			if _, _, err := s.CreatePoll(ctx, creator.ID, ref, ordinaryPollDraft()); err != nil {
				t.Fatal(err)
			}
			tombstoneUser(t, s, deleted.ID)
			_, vote, changed, err := s.CastPollVoteWithUpdates(ctx, creator.ID, ref, [][]byte{[]byte("a")})
			if err != nil || !changed {
				t.Fatalf("vote changed = %v, %v", changed, err)
			}
			changed, closed, err := s.ClosePollWithUpdates(ctx, creator.ID, ref)
			if err != nil || !changed {
				t.Fatalf("close changed = %v, %v", changed, err)
			}
			if len(vote) != len(live) || len(closed) != len(live) {
				t.Errorf("vote targets = %v, close targets = %v", vote, closed)
			}
			for _, id := range live {
				if vote[id] != 2 || closed[id] != 3 || ptsOf(t, s, id) != 3 {
					t.Errorf("live owner %d vote = %v, close = %v", id, vote, closed)
				}
			}
			assertDeletedOwnerUnchanged(t, s, deleted.ID, 1)
			if msg := msgAt(t, s, deleted.ID, 1); msg.EditDate != nil {
				t.Errorf("deleted owner's poll edited at %v", msg.EditDate)
			}
		})
	}
}

func TestDeletedUserChatPinUpdates(t *testing.T) {
	t.Parallel()
	s := open(t)
	creator := mustUser(t, s, "+15551509127")
	member := mustUser(t, s, "+15551509128")
	deleted := mustUser(t, s, "+15551509129")
	chat := chatWith(t, s, creator, member, deleted)
	sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "pin", RandomID: 1})
	tombstoneUser(t, s, deleted.ID)
	id := int32(1)
	for i, pin := range []*int32{&id, nil} {
		_, change, err := s.SetChatPinnedMessage(t.Context(), chat.ID, creator.ID, pin)
		if err != nil || !change.Changed {
			t.Fatalf("pin change = %+v, %v", change, err)
		}
		if !maps.Equal(change.OwnerPts, map[int64]int{creator.ID: 2 + i, member.ID: 2 + i}) ||
			!maps.Equal(change.OwnerMessageIDs, map[int64]int64{creator.ID: 1, member.ID: 1}) {
			t.Errorf("pin targets = %+v", change)
		}
	}
	for _, owner := range []int64{creator.ID, member.ID} {
		events := eventsOf(t, s, owner, 1)
		if len(events) != 2 || events[0].Type != store.EventPin || events[1].Type != store.EventUnpin {
			t.Errorf("owner %d pin events = %+v", owner, events)
		}
	}
	assertDeletedOwnerUnchanged(t, s, deleted.ID, 1)
}

func TestDeletedUserChatReactions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := open(t)
	creator := mustUser(t, s, "+15551509130")
	member := mustUser(t, s, "+15551509131")
	deleted := mustUser(t, s, "+15551509132")
	chat := chatWith(t, s, creator, member, deleted)
	sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "react", RandomID: 1})
	if _, err := s.SendReaction(ctx, member.ID, 1, "👍"); err != nil {
		t.Fatal(err)
	}
	tombstoneUser(t, s, deleted.ID)
	check := func(targets []store.ReactionTarget, live []store.Reaction) {
		t.Helper()
		if len(targets) != 2 {
			t.Errorf("reaction targets = %v", targets)
		}
		for _, owner := range []int64{creator.ID, member.ID, deleted.ID} {
			want := live
			if owner == deleted.ID {
				want = []store.Reaction{{ReactorID: member.ID, Reaction: "👍"}}
			}
			if slices.Contains(targets, store.ReactionTarget{OwnerID: owner, LocalID: 1}) != (owner != deleted.ID) {
				t.Errorf("wrong target for %d in %v", owner, targets)
			}
			got, err := s.ReactionsByOwnerLocal(ctx, owner, 1)
			if err != nil || !slices.Equal(got, want) {
				t.Errorf("owner %d reactions = %v, %v, want %v", owner, got, err, want)
			}
		}
	}
	targets, err := s.SendReaction(ctx, member.ID, 1, "🔥")
	if err != nil {
		t.Fatal(err)
	}
	check(targets, []store.Reaction{{ReactorID: member.ID, Reaction: "🔥"}})
	targets, err = s.ClearReaction(ctx, member.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	check(targets, nil)
}

func TestDeletedUserReadHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := open(t)
	sender := mustUser(t, s, "+15551509133")
	reader := mustUser(t, s, "+15551509134")
	send(t, s, sender, reader, "direct", 1)
	tombstoneUser(t, s, sender.ID)
	readerPts, peerPts, err := s.ReadHistory(ctx, reader.ID, sender.ID, 1)
	if err != nil || readerPts != 2 || peerPts != 0 {
		t.Errorf("read pts = %d, peer notification pts = %d, %v", readerPts, peerPts, err)
	}
	if d := dialogWith(t, s, reader.ID, sender.ID); d.ReadInboxMaxID != 1 || d.UnreadCount != 0 {
		t.Errorf("reader dialog = %+v", d)
	}
	if d := dialogWith(t, s, sender.ID, reader.ID); d.ReadOutboxMaxID != 0 {
		t.Errorf("deleted sender dialog = %+v", d)
	}
	if events := eventsOf(t, s, reader.ID, 1); len(events) != 1 || events[0].Type != store.EventReadIn {
		t.Errorf("reader events = %+v", events)
	}
	assertDeletedOwnerUnchanged(t, s, sender.ID, 1)
}

func TestDeletedUserChatReadHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := open(t)
	live := mustUser(t, s, "+15551509135")
	reader := mustUser(t, s, "+15551509136")
	deleted := mustUser(t, s, "+15551509137")
	chat := chatWith(t, s, live, reader, deleted)
	sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: live.ID, Text: "live", RandomID: 1})
	sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: deleted.ID, Text: "deleted", RandomID: 2})
	tombstoneUser(t, s, deleted.ID)
	result, err := s.ReadChatHistory(ctx, reader.ID, chat.ID, 2)
	if err != nil || result.Pts != 3 || result.PtsCount != 1 || !slices.Equal(result.NotifyUserIDs, []int64{reader.ID, live.ID}) {
		t.Errorf("read result = %+v, %v", result, err)
	}
	if d := dialogOf(t, s, reader.ID, chat.ID); d.ReadInboxMaxID != 2 || d.UnreadCount != 0 {
		t.Errorf("reader dialog = %+v", d)
	}
	if d := dialogOf(t, s, live.ID, chat.ID); d.ReadOutboxMaxID != 1 {
		t.Errorf("live sender dialog = %+v", d)
	}
	if d := dialogOf(t, s, deleted.ID, chat.ID); d.ReadOutboxMaxID != 0 {
		t.Errorf("deleted sender dialog = %+v", d)
	}
	if _, receipts, err := s.ChatReadParticipantsForMessage(ctx, deleted.ID, chat.ID, 2); err != nil || len(receipts) != 0 {
		t.Errorf("deleted sender receipts = %v, %v", receipts, err)
	}
	assertDeletedOwnerUnchanged(t, s, deleted.ID, 2)
}
