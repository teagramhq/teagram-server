package api

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

// reactionQueryCounter counts the runs of each sqlc query that reads reactions.
type reactionQueryCounter struct{ counts, choices, own atomic.Int64 }

func (c *reactionQueryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	switch {
	case strings.HasPrefix(data.SQL, "-- name: ChannelReactionCountsByMessageIDs "):
		c.counts.Add(1)
	case strings.HasPrefix(data.SQL, "-- name: ChannelReactionChoicesByReactors "):
		c.choices.Add(1)
	case strings.HasPrefix(data.SQL, "-- name: ChannelOwnReactionsByMessageIDs "):
		c.own.Add(1)
	}
	return ctx
}

func (c *reactionQueryCounter) read() reactionQueries {
	return reactionQueries{counts: c.counts.Load(), choices: c.choices.Load(), own: c.own.Load()}
}

type reactionQueries struct{ counts, choices, own int64 }

func (*reactionQueryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type editPushFixture struct {
	s       *store.Store
	u       *Updater
	creator int64
	members []int64
	channel int64
	post    int64
}

func newEditPushFixture(t *testing.T, members int, options ...store.Option) editPushFixture {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), append(options, store.WithoutBlobStore())...)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	users := make([]int64, members+1)
	for i := range users {
		user, err := s.CreateUser(ctx, "+1555649"+strconv.Itoa(3000+i))
		if err != nil {
			t.Fatalf("create user %d: %v", i, err)
		}
		users[i] = user.ID
	}
	channel, err := s.CreateChannel(ctx, users[0], "edit push", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	if _, err = s.AddChannelMembers(ctx, channel.ID, users[0], users[1:]); err != nil {
		t.Fatalf("add members: %v", err)
	}
	post, _, _, err := s.PostChannelMessage(ctx, channel.ID, users[0], "original", 5649023, nil, 0)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	log := slog.New(slog.DiscardHandler)
	u := &Updater{h: &handlers{store: s, log: log, peers: pgtest.PeerDeriver()}, log: log}
	return editPushFixture{s: s, u: u, creator: users[0], members: users[1:], channel: channel.ID, post: post.LocalID}
}

func (f editPushFixture) edit(t *testing.T, text string) {
	t.Helper()
	if _, err := f.s.EditChannelMessage(context.Background(), f.channel, f.creator, f.post, text, nil, store.ChannelEditLimits{Text: messageLengthMax, Caption: captionLengthMax}); err != nil {
		t.Fatalf("edit to %q: %v", text, err)
	}
}

// deliver pushes the newest channel event to userIDs, each with one live conn.
func (f editPushFixture) deliver(userIDs []int64) map[int64]*fakePushConn {
	conns := make(map[int64]*fakePushConn, len(userIDs))
	for _, id := range userIDs {
		conns[id] = &fakePushConn{}
	}
	f.u.deliverChannelPost(context.Background(), f.channel, userIDs, func(userID int64) []pushConn {
		if conn, ok := conns[userID]; ok {
			return []pushConn{conn}
		}
		return nil
	})
	return conns
}

func pushedEdit(t *testing.T, conn *fakePushConn) (*tg.UpdateEditChannelMessage, *tg.Message) {
	t.Helper()
	if len(conn.got) != 1 || len(conn.got[0].Updates) != 1 {
		t.Fatalf("pushes = %#v, want one edit", conn.got)
	}
	edit, ok := conn.got[0].Updates[0].(*tg.UpdateEditChannelMessage)
	if !ok {
		t.Fatalf("update = %T, want *tg.UpdateEditChannelMessage", conn.got[0].Updates[0])
	}
	message, ok := edit.Message.(*tg.Message)
	if !ok {
		t.Fatalf("message = %T", edit.Message)
	}
	return edit, message
}

// A member who leaves after the delivery snapshot gets the edit they were
// entitled to, not the text written after they left.
func TestDeliverChannelEditCarriesItsSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newEditPushFixture(t, 1)
	f.edit(t, "first edit")
	pts, err := f.s.ChannelState(ctx, f.channel)
	if err != nil {
		t.Fatalf("channel state: %v", err)
	}
	f.u.channelPostSnapshotHook = func() {
		if _, err := f.s.LeaveChannel(ctx, f.channel, f.members[0]); err != nil {
			t.Errorf("leave: %v", err)
		}
		f.edit(t, "after they left")
	}
	conns := f.deliver(f.members)
	edit, message := pushedEdit(t, conns[f.members[0]])
	if edit.Pts != pts || message.Message != "first edit" {
		t.Fatalf("push = pts %d %q, want pts %d with the first edit", edit.Pts, message.Message, pts)
	}
}

// Reaction counts are read once per delivery and viewers' own choices in one
// batch, however many are connected.
func TestDeliverChannelEditReadsReactionsOncePerDelivery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	counter := &reactionQueryCounter{}
	f := newEditPushFixture(t, 100, store.WithQueryTracer(counter))
	for _, reactor := range f.members[:2] {
		if _, err := f.s.SetChannelMessageReaction(ctx, f.channel, reactor, f.post, "👍"); err != nil {
			t.Fatalf("react: %v", err)
		}
	}
	f.edit(t, "edited")

	for _, recipients := range []int{1, 100} {
		before := counter.read()
		conns := f.deliver(f.members[:recipients])
		after := counter.read()
		got := reactionQueries{after.counts - before.counts, after.choices - before.choices, after.own - before.own}
		if want := (reactionQueries{counts: 1, choices: 1}); got != want {
			t.Fatalf("reaction queries for %d recipients = %+v, want %+v", recipients, got, want)
		}
		for i, member := range f.members[:recipients] {
			_, message := pushedEdit(t, conns[member])
			reactions, ok := message.GetReactions()
			if !ok || len(reactions.Results) != 1 || reactions.Results[0].Count != 2 {
				t.Fatalf("member %d reactions = %#v, want two thumbs up", i, reactions)
			}
			if _, chosen := reactions.Results[0].GetChosenOrder(); chosen != (i < 2) {
				t.Fatalf("member %d chosen = %v, want %v", i, chosen, i < 2)
			}
		}
	}
}
