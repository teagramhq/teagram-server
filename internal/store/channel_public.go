package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// An account with no participant row in a channel may read it while the channel
// has a public username, is not deleted and does not hide its earlier history.
// The channel_public_readers view is that rule. Every method here decides it
// from the current state, in the same snapshot as whatever it returns, and
// answers ErrNotMember otherwise. A participant row, banned or not, never
// satisfies it: those accounts are served by the member paths only.

// PublicChannelRead is what one non-member read of a public channel returns.
type PublicChannelRead struct {
	Channel      Channel
	Participants int
	Pts          int
	// Messages is the history page, or the posts asked for by id.
	Messages []ChannelMessage
	// Count is the number of posts in the whole history.
	Count     int
	Reactions map[int64][]ChannelReactionCount
	// Events and EventMessages are one difference window after the requested
	// pts. Events holds up to one more than the limit, to show truncation.
	Events        []ChannelEvent
	EventMessages map[int64]ChannelMessage
}

// IsPublicChannelReader reports whether userID may read channelID without
// having joined it. It gates a request early; the read itself decides again.
func (s *Store) IsPublicChannelReader(ctx context.Context, channelID, userID int64) (bool, error) {
	ok, err := s.q.IsPublicChannelReader(ctx, db.IsPublicChannelReaderParams{ChannelID: channelID, UserID: userID})
	if err != nil {
		return false, fmt.Errorf("public channel reader: %w", err)
	}
	return ok, nil
}

// PublicChannel returns the channel an account that never joined may be shown.
func (s *Store) PublicChannel(ctx context.Context, channelID, userID int64) (PublicChannelRead, error) {
	return s.readPublicChannel(ctx, channelID, userID, nil)
}

// PublicChannelHistory is ChannelHistoryWithOffset for a non-member.
func (s *Store) PublicChannelHistory(
	ctx context.Context,
	channelID, userID, offsetID, offsetDate, addOffset, maxID, minID int64,
	limit int,
) (PublicChannelRead, error) {
	return s.readPublicChannel(ctx, channelID, userID, func(qtx Querier, read *PublicChannelRead) error {
		var err error
		read.Messages, read.Count, err = channelHistoryPage(ctx, qtx, true, channelID, userID, offsetID, offsetDate, addOffset, maxID, minID, limit)
		return err
	})
}

// PublicChannelMessages returns the named posts for a non-member, in the order
// asked, with payload-free tombstones for deleted ones.
func (s *Store) PublicChannelMessages(ctx context.Context, channelID, userID int64, localIDs []int64) (PublicChannelRead, error) {
	return s.readPublicChannel(ctx, channelID, userID, func(qtx Querier, read *PublicChannelRead) error {
		found, err := channelMessagesByLocalIDs(ctx, qtx, channelID, localIDs)
		if err != nil {
			return err
		}
		for _, id := range localIDs {
			if m, ok := found[id]; ok {
				read.Messages = append(read.Messages, m)
			}
		}
		return nil
	})
}

// PublicChannelDifference reads the events after fromPts, and the posts the
// first limit of them name, for a non-member.
func (s *Store) PublicChannelDifference(ctx context.Context, channelID, userID int64, fromPts, limit int) (PublicChannelRead, error) {
	return s.readPublicChannel(ctx, channelID, userID, func(qtx Querier, read *PublicChannelRead) error {
		if fromPts >= read.Pts {
			return nil
		}
		var err error
		read.Events, err = channelEventsWindow(ctx, qtx, channelID, fromPts, read.Pts, limit+1)
		if err != nil {
			return err
		}
		var localIDs []int64
		for _, ev := range read.Events[:min(len(read.Events), limit)] {
			if ev.Type == EventNewMessage || ev.Type == EventEdit {
				localIDs = append(localIDs, ev.LocalID)
			}
		}
		read.EventMessages, err = channelMessagesByLocalIDs(ctx, qtx, channelID, localIDs)
		if err != nil {
			return err
		}
		var editedIDs []int64
		for _, ev := range read.Events[:min(len(read.Events), limit)] {
			if ev.Type == EventEdit {
				editedIDs = append(editedIDs, ev.LocalID)
			}
		}
		if len(editedIDs) == 0 {
			return nil
		}
		read.Reactions, err = channelMessageReactionsByMessageIDs(ctx, qtx, channelID, userID, editedIDs)
		return err
	})
}

// readPublicChannel runs one non-member read in a repeatable-read snapshot that
// starts with the access decision. load fills in the posts; their polls and
// reactions are then read from the same snapshot.
func (s *Store) readPublicChannel(
	ctx context.Context,
	channelID, userID int64,
	load func(Querier, *PublicChannelRead) error,
) (PublicChannelRead, error) {
	tx, err := s.beginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return PublicChannelRead{}, fmt.Errorf("begin public channel read: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	access, err := qtx.PublicChannelForReader(ctx, db.PublicChannelForReaderParams{ChannelID: channelID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return PublicChannelRead{}, ErrNotMember
	}
	if err != nil {
		return PublicChannelRead{}, fmt.Errorf("public channel access: %w", err)
	}
	row, err := qtx.ChannelByID(ctx, channelID)
	if err != nil {
		return PublicChannelRead{}, fmt.Errorf("public channel: %w", err)
	}
	read := PublicChannelRead{
		Channel:      channelFromRow(row),
		Participants: int(access.ParticipantCount),
		Pts:          int(access.Pts),
	}
	if load != nil {
		if err := load(qtx, &read); err != nil {
			return PublicChannelRead{}, err
		}
	}
	if err := completePublicChannelRead(ctx, qtx, userID, &read); err != nil {
		return PublicChannelRead{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return PublicChannelRead{}, fmt.Errorf("commit public channel read: %w", err)
	}
	return read, nil
}

// completePublicChannelRead withholds the channel's picture from the posts read
// and adds their polls. Only the history and by-id posts get reaction counts
// here, as counting them reads every reaction on the posts; a difference has
// already counted them for its edited posts alone.
func completePublicChannelRead(ctx context.Context, qtx Querier, userID int64, read *PublicChannelRead) error {
	var posts []int64
	for i, m := range read.Messages {
		read.Messages[i] = withholdPicture(m)
		if !m.Deleted {
			posts = append(posts, m.LocalID)
		}
	}
	listed := len(posts)
	for id, m := range read.EventMessages {
		read.EventMessages[id] = withholdPicture(m)
		if !m.Deleted {
			posts = append(posts, id)
		}
	}
	if len(posts) == 0 {
		return nil
	}

	polls, err := channelPolls(ctx, qtx, read.Channel.ID, userID, posts)
	if err != nil {
		return err
	}
	for i, m := range read.Messages {
		read.Messages[i].Poll = polls[m.LocalID]
	}
	for id, m := range read.EventMessages {
		m.Poll = polls[id]
		read.EventMessages[id] = m
	}

	if listed == 0 {
		return nil
	}
	read.Reactions, err = channelMessageReactionsByMessageIDs(ctx, qtx, read.Channel.ID, userID, posts[:listed])
	return err
}

// channelPolls returns the polls of the posts that carry one, by post id. It
// runs two statements however many polls there are: a public read has no rate
// limit, and a delivery repeats the read for every subscriber. A post that
// expired since the page was read has no row here and is shown without its poll.
// The caller checks that userID may read these posts.
func channelPolls(ctx context.Context, qtx Querier, channelID, userID int64, posts []int64) (map[int64]*Poll, error) {
	rows, err := qtx.PollsByChannelMessages(ctx, db.PollsByChannelMessagesParams{
		ChannelID: channelID, ViewerID: userID, LocalIds: posts,
	})
	if err != nil {
		return nil, fmt.Errorf("channel polls: %w", err)
	}
	polls := make(map[int64]*Poll, len(rows))
	if len(rows) == 0 {
		return polls, nil
	}
	pollIDs := make([]int64, len(rows))
	for i, row := range rows {
		pollIDs[i] = row.ID
	}
	optionRows, err := qtx.PollOptionResultsByPolls(ctx, db.PollOptionResultsByPollsParams{
		ViewerID: userID, PollIds: pollIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("channel poll options: %w", err)
	}
	options := make(map[int64][]db.PollOptionResultsRow, len(rows))
	for _, o := range optionRows {
		options[o.PollID] = append(options[o.PollID], db.PollOptionResultsRow{
			Option: o.Option, Text: o.Text, MediaUrl: o.MediaUrl, Correct: o.Correct,
			Position: o.Position, VoterCount: o.VoterCount, Chosen: o.Chosen,
		})
	}
	for _, row := range rows {
		poll := newPollView(db.Poll{
			ID: row.ID, CreatorID: row.CreatorID, Question: row.Question,
			DescriptionEntities: row.DescriptionEntities, PublicVoters: row.PublicVoters,
			MultipleChoice: row.MultipleChoice, Quiz: row.Quiz, ShuffleAnswers: row.ShuffleAnswers,
			RevotingDisabled: row.RevotingDisabled, CloseDate: row.CloseDate, Solution: row.Solution,
		}, userID, row.IsClosed, row.HasVoted, row.VoterCount, options[row.ID])
		polls[row.LocalID] = &poll
	}
	return polls, nil
}

// withholdPicture drops the file of a "channel photo changed" post: the
// channel's picture stays with its members.
func withholdPicture(m ChannelMessage) ChannelMessage {
	if m.Action == ChannelMessageActionEditPhoto {
		m.FileID = nil
		m.PictureWithheld = true
	}
	return m
}
