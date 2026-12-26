package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/teagramhq/teagram-server/internal/store"
)

func forwardSourceOf(m store.Message) store.ForwardSource {
	return store.ForwardSource{FromID: m.FromID, Date: m.Date, Text: m.Text, FileID: m.FileID}
}

func ownerState(t *testing.T, s *store.Store, ownerID int64) store.State {
	t.Helper()
	state, err := s.State(context.Background(), ownerID)
	if err != nil {
		t.Fatalf("state of %d: %v", ownerID, err)
	}
	return state
}

func savedHistory(t *testing.T, s *store.Store, ownerID int64) []store.Message {
	t.Helper()
	history, err := s.History(context.Background(), ownerID, store.PeerTypeUser, ownerID, 0, 20)
	if err != nil {
		t.Fatalf("saved history of %d: %v", ownerID, err)
	}
	return history
}

func TestForwardToSelfStoresOneCopyPerSource(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	me := mustUser(t, s, "+15555642001")
	other := mustUser(t, s, "+15555642002")
	file := storedFile(t, s, other.ID)
	send(t, s, other, me, "note", 5642001)
	if _, _, _, _, err := s.SendMessage(ctx, other.ID, me.ID, "document", 5642002, file.ID, 0); err != nil {
		t.Fatalf("send file: %v", err)
	}
	received, err := s.History(ctx, me.ID, store.PeerTypeUser, other.ID, 0, 10)
	if err != nil || len(received) != 2 {
		t.Fatalf("source history = %d messages, err %v; want 2", len(received), err)
	}
	// History is newest first; forward in the order the messages were sent.
	sources := []store.ForwardSource{forwardSourceOf(received[1]), forwardSourceOf(received[0])}
	before, otherBefore := ownerState(t, s, me.ID), ownerState(t, s, other.ID)
	rowsBefore, otherRowsBefore := ownerMessageRows(t, s, me.ID), ownerMessageRows(t, s, other.ID)

	perOwner, sent, err := s.ForwardMessages(ctx, me.ID, store.PeerTypeUser, me.ID, sources, []int64{5642101, 5642102})
	if err != nil {
		t.Fatalf("forward to self: %v", err)
	}

	if len(sent) != 2 {
		t.Fatalf("sent = %d messages, want 2", len(sent))
	}
	for i, fwd := range sent {
		m := fwd.Message
		if m.OwnerID != me.ID || m.PeerType != store.PeerTypeUser || m.PeerID != me.ID || m.FromID != me.ID || !m.Out || m.PeerLocalID != 0 {
			t.Fatalf("copy %d = %+v, want one outgoing Saved Messages row", i, m)
		}
		if m.Text != sources[i].Text || m.FileID != sources[i].FileID || m.FwdFromID != other.ID || !m.FwdDate.Equal(sources[i].Date) {
			t.Fatalf("copy %d = %+v, want the content and forward header of %+v", i, m, sources[i])
		}
		if fwd.Duplicate || fwd.Pts != before.Pts+i+1 {
			t.Fatalf("copy %d pts = %d duplicate = %v, want new message at pts %d", i, fwd.Pts, fwd.Duplicate, before.Pts+i+1)
		}
	}
	if len(perOwner) != 1 || perOwner[me.ID] != before.Pts+2 {
		t.Fatalf("per-owner pts = %v, want only %d at %d", perOwner, me.ID, before.Pts+2)
	}
	after := ownerState(t, s, me.ID)
	if after.Pts != before.Pts+2 || after.UnreadCount != before.UnreadCount {
		t.Fatalf("state = %+v, want pts %d and unread %d", after, before.Pts+2, before.UnreadCount)
	}
	events, err := s.EventsSince(ctx, me.ID, before.Pts)
	if err != nil || len(events) != 2 {
		t.Fatalf("events = %+v, err %v; want 2", events, err)
	}
	for i, event := range events {
		if event.Type != store.EventNewMessage || event.LocalID != sent[i].Message.LocalID {
			t.Fatalf("event %d = %+v, want new message %d", i, event, sent[i].Message.LocalID)
		}
	}
	saved := savedHistory(t, s, me.ID)
	if len(saved) != 2 || saved[0].LocalID != sent[1].Message.LocalID || saved[1].LocalID != sent[0].Message.LocalID {
		t.Fatalf("saved history = %+v, want the copies in source order", saved)
	}
	if n := ownerMessageRows(t, s, me.ID); n != rowsBefore+2 {
		t.Fatalf("rows %d -> %d, want +2", rowsBefore, n)
	}
	if got := ownerState(t, s, other.ID); got.Pts != otherBefore.Pts || ownerMessageRows(t, s, other.ID) != otherRowsBefore {
		t.Fatalf("other account changed: pts %d -> %d", otherBefore.Pts, got.Pts)
	}

	t.Run("repeated random_id", func(t *testing.T) {
		perOwner, again, err := s.ForwardMessages(ctx, me.ID, store.PeerTypeUser, me.ID, sources, []int64{5642101, 5642102})
		if err != nil {
			t.Fatalf("repeat forward: %v", err)
		}
		if len(perOwner) != 0 || len(again) != 2 {
			t.Fatalf("repeat = %+v per-owner %v, want the two stored copies and no owner to notify", again, perOwner)
		}
		for i, fwd := range again {
			if !fwd.Duplicate || fwd.Message.LocalID != sent[i].Message.LocalID || fwd.Pts != sent[i].Pts {
				t.Fatalf("repeat %d = %+v, want stored copy %d at pts %d", i, fwd, sent[i].Message.LocalID, sent[i].Pts)
			}
		}
		if got := ownerState(t, s, me.ID); got.Pts != after.Pts || ownerMessageRows(t, s, me.ID) != rowsBefore+2 {
			t.Fatalf("repeat added something: pts %d -> %d", after.Pts, got.Pts)
		}
	})

	t.Run("saved to saved", func(t *testing.T) {
		source := sent[1].Message
		_, again, err := s.ForwardMessages(ctx, me.ID, store.PeerTypeUser, me.ID, []store.ForwardSource{forwardSourceOf(source)}, []int64{5642103})
		if err != nil || len(again) != 1 {
			t.Fatalf("forward saved copy: sent=%d err=%v", len(again), err)
		}
		m := again[0].Message
		if m.LocalID == source.LocalID || m.PeerID != me.ID || m.Text != source.Text || m.FileID != source.FileID || m.FwdFromID != me.ID {
			t.Fatalf("copy = %+v, want a new Saved Messages copy of %+v", m, source)
		}
		if got := ownerState(t, s, me.ID); got.Pts != after.Pts+1 || got.UnreadCount != before.UnreadCount {
			t.Fatalf("state = %+v, want pts %d and unread %d", got, after.Pts+1, before.UnreadCount)
		}
	})
}

func TestForwardToSelfRefusesUnreadableChannelSource(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	author := mustUser(t, s, "+15555642011")
	outsider := mustUser(t, s, "+15555642012")
	channel := mustChannel(t, s, author.ID, "private source")
	source, _ := post(t, s, channel.ID, author.ID, "members only", 5642011)
	before := ownerState(t, s, outsider.ID)

	_, _, err := s.ForwardMessages(ctx, outsider.ID, store.PeerTypeUser, outsider.ID, []store.ForwardSource{{
		FromID: author.ID, Date: source.Date, Text: source.Message, ChannelID: channel.ID,
		ChannelPost: testChannelPostID(source.LocalID),
	}}, []int64{5642012})

	if !errors.Is(err, store.ErrNotMember) {
		t.Fatalf("forward = %v, want ErrNotMember", err)
	}
	if got := ownerState(t, s, outsider.ID); got.Pts != before.Pts || ownerMessageRows(t, s, outsider.ID) != 0 {
		t.Fatalf("refused forward stored something: pts %d -> %d", before.Pts, got.Pts)
	}
}

// Forwards to a person and to a group share the insert with Saved Messages: two
// items of an album keep one new grouped id across every copy, a lone item none.
func TestForwardKeepsAlbumsGroupedForEveryDestination(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	me := mustUser(t, s, "+15555642021")
	friend := mustUser(t, s, "+15555642022")
	chat, err := s.CreateChat(ctx, me.ID, "destination", []int64{friend.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	source := send(t, s, friend, me, "item", 5642021)
	const album, lone = int64(5642022), int64(5642023)
	sources := make([]store.ForwardSource, 3)
	for i, groupedID := range []int64{album, album, lone} {
		sources[i] = forwardSourceOf(source)
		sources[i].GroupedID = groupedID
	}

	for i, destination := range []struct {
		name     string
		peerType store.PeerType
		peerID   int64
	}{
		{"person", store.PeerTypeUser, friend.ID},
		{"group", store.PeerTypeChat, chat.ID},
	} {
		base := int64(5642030 + 10*i)
		_, sent, err := s.ForwardMessages(ctx, me.ID, destination.peerType, destination.peerID, sources, []int64{base, base + 1, base + 2})
		if err != nil || len(sent) != 3 {
			t.Fatalf("%s: sent=%d err=%v", destination.name, len(sent), err)
		}
		first, second := sent[0].Message.GroupedID, sent[1].Message.GroupedID
		if first == nil || second == nil || *first != *second || *first == album || sent[2].Message.GroupedID != nil {
			t.Fatalf("%s: grouped ids = %v, %v, %v; want one new id on the album only", destination.name, first, second, sent[2].Message.GroupedID)
		}
		peerID := destination.peerID
		if destination.peerType == store.PeerTypeUser {
			peerID = me.ID
		}
		history, err := s.History(ctx, friend.ID, destination.peerType, peerID, 0, 3)
		if err != nil || len(history) != 3 {
			t.Fatalf("%s: recipient history = %d, err %v", destination.name, len(history), err)
		}
		// Newest first: the lone item, then the two album items.
		if history[0].GroupedID != nil || history[1].GroupedID == nil || *history[1].GroupedID != *first ||
			history[2].GroupedID == nil || *history[2].GroupedID != *first {
			t.Fatalf("%s: recipient grouping differs from the sender's: %+v", destination.name, history)
		}
	}
}

// Two album items under one random_id store one message, which is no album.
func TestForwardAlbumUnderOneRandomIDStaysUngrouped(t *testing.T) {
	t.Parallel()
	s := open(t)
	me := mustUser(t, s, "+15555642031")
	source := forwardSourceOf(send(t, s, me, me, "item", 5642041))
	source.GroupedID = 5642042

	_, sent, err := s.ForwardMessages(context.Background(), me.ID, store.PeerTypeUser, me.ID,
		[]store.ForwardSource{source, source}, []int64{5642043, 5642043})
	if err != nil || len(sent) != 2 {
		t.Fatalf("sent=%d err=%v", len(sent), err)
	}
	if sent[0].Message.GroupedID != nil || !sent[1].Duplicate || sent[1].Message.LocalID != sent[0].Message.LocalID {
		t.Fatalf("sent = %+v, want one ungrouped message and its repeat", sent)
	}
}
