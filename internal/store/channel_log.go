package store

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// ChannelLog is a stretch of a channel's event log with what its events name,
// all as of one moment. Only the store builds one, so its events are in pts
// order and the posts they name were read with them.
type ChannelLog struct {
	events []ChannelEvent
	// messages holds the posts the new-post and edit events name.
	messages  map[int64]ChannelMessage
	reactions channelReactions
}

// Events returns a copy of the events, in pts order.
func (l ChannelLog) Events() []ChannelEvent {
	return slices.Clone(l.events)
}

// Message returns the post localID as read with the events.
func (l ChannelLog) Message(localID int64) (ChannelMessage, bool) {
	message, ok := l.messages[localID]
	return message, ok
}

// After returns the log without the events up to pts.
func (l ChannelLog) After(pts int) ChannelLog {
	first := slices.IndexFunc(l.events, func(ev ChannelEvent) bool { return ev.Pts > pts })
	if first < 0 {
		first = len(l.events)
	}
	l.events = l.events[first:]
	return l
}

// ReactionsFor returns the reactions of the edited posts as viewerID sees them.
func (l ChannelLog) ReactionsFor(viewerID int64) map[int64][]ChannelReactionCount {
	seen := make(map[int64][]ChannelReactionCount, len(l.reactions.counts))
	for localID, counts := range l.reactions.counts {
		marked := slices.Clone(counts)
		for i := range marked {
			marked[i].Chosen = l.reactions.chosen[channelReactionChoice{viewerID, localID, marked[i].Reaction}]
		}
		seen[localID] = marked
	}
	return seen
}

type channelReactionChoice struct {
	reactorID, localID int64
	reaction           string
}

// channelReactions is one count of some posts' reactions and the choices of the
// viewers it was read for.
type channelReactions struct {
	counts map[int64][]ChannelReactionCount
	chosen map[channelReactionChoice]bool
}

// readChannelReactions runs two statements however many viewers and posts it is
// asked about, and none when no post is named.
func readChannelReactions(
	ctx context.Context, qtx Querier, channelID int64, viewerIDs, localIDs []int64,
) (channelReactions, error) {
	var read channelReactions
	if len(localIDs) == 0 {
		return read, nil
	}
	var err error
	read.counts, err = channelReactionCounts(ctx, qtx, channelID, localIDs)
	if err != nil {
		return channelReactions{}, err
	}
	choices, err := qtx.ChannelReactionChoicesByReactors(ctx, db.ChannelReactionChoicesByReactorsParams{
		ChannelID: channelID, ReactorIds: viewerIDs, LocalIds: localIDs,
	})
	if err != nil {
		return channelReactions{}, fmt.Errorf("load channel reaction choices: %w", err)
	}
	read.chosen = make(map[channelReactionChoice]bool, len(choices))
	for _, row := range choices {
		read.chosen[channelReactionChoice{row.ReactorID, row.LocalID, row.Reaction}] = true
	}
	return read, nil
}

// ChannelUpdatesRead is the members among the accounts asked about, the channel
// pts and the log, read from one database snapshot. A post or reaction written
// after a member's access ended is therefore never in it.
type ChannelUpdatesRead struct {
	Members []ChannelMember
	Pts     int
	Log     ChannelLog
}

// ReadChannelUpdates reads for userIDs the events window selects from the
// members and pts found: those after fromPts, at most limit of them. With no
// member among userIDs who is free of a ban at now it reads nothing further, so
// a caller refuses the banned at that same now.
func (s *Store) ReadChannelUpdates(
	ctx context.Context, channelID int64, userIDs []int64, now time.Time,
	window func(members []ChannelMember, pts int) (fromPts, limit int),
) (ChannelUpdatesRead, error) {
	var read ChannelUpdatesRead
	if len(userIDs) == 0 {
		return read, nil
	}
	tx, err := s.beginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return read, fmt.Errorf("begin channel updates read: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	read.Members, read.Pts, err = channelDeliveryMembers(ctx, qtx, channelID, userIDs)
	if err != nil {
		return ChannelUpdatesRead{}, err
	}
	if slices.ContainsFunc(read.Members, func(m ChannelMember) bool { return !m.Banned(now) }) {
		fromPts, limit := window(read.Members, read.Pts)
		if fromPts < read.Pts {
			read.Log, err = readChannelLog(ctx, qtx, channelID, userIDs, fromPts, read.Pts, limit)
			if err != nil {
				return ChannelUpdatesRead{}, err
			}
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return ChannelUpdatesRead{}, fmt.Errorf("commit channel updates read: %w", err)
	}
	return read, nil
}

func readChannelLog(
	ctx context.Context, qtx Querier, channelID int64, viewerIDs []int64, fromPts, toPts, limit int,
) (ChannelLog, error) {
	events, err := channelEventsWindow(ctx, qtx, channelID, fromPts, toPts, limit)
	if err != nil {
		return ChannelLog{}, err
	}
	var postIDs, editedIDs []int64
	for _, ev := range events {
		switch ev.Type {
		case EventEdit:
			editedIDs = append(editedIDs, ev.LocalID)
			postIDs = append(postIDs, ev.LocalID)
		case EventNewMessage:
			postIDs = append(postIDs, ev.LocalID)
		}
	}
	messages, err := channelMessagesByLocalIDs(ctx, qtx, channelID, postIDs)
	if err != nil {
		return ChannelLog{}, err
	}
	reactions, err := readChannelReactions(ctx, qtx, channelID, viewerIDs, editedIDs)
	if err != nil {
		return ChannelLog{}, err
	}
	return ChannelLog{events: events, messages: messages, reactions: reactions}, nil
}
