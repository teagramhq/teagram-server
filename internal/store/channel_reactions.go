package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// ChannelReactionCount is an aggregate count for one channel post. Chosen is
// derived only from the requesting member's own reaction row.
type ChannelReactionCount struct {
	Reaction              string
	CustomEmojiDocumentID int64
	Count                 int
	Chosen                bool
}

// SetChannelAvailableReactions changes the channel reaction setting under the
// channel row lock. Only the creator or an admin with change-info may do so.
func (s *Store) SetChannelAvailableReactions(
	ctx context.Context,
	channelID, callerID int64,
	available ChatAvailableReactions,
) error {
	if err := validateAvailableReactions(available); err != nil {
		return err
	}
	if channelID <= 0 || callerID <= 0 {
		return ErrNotMember
	}
	emoticons := available.Emoticons
	if emoticons == nil {
		emoticons = []string{}
	}
	customEmojiIDs := available.CustomEmojiIDs
	if customEmojiIDs == nil {
		customEmojiIDs = []int64{}
	}

	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("begin channel reaction setting: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	channel, err := qtx.LockChannel(ctx, channelID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotMember
	}
	if err != nil {
		return fmt.Errorf("lock channel for reaction setting: %w", err)
	}
	if channel.DeletedAt.Valid {
		return ErrNotMember
	}
	row, err := qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: channelID,
		UserID:    callerID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotMember
	}
	if err != nil {
		return fmt.Errorf("load channel reaction-setting member: %w", err)
	}
	member := channelMemberFromRow(row)
	if member.Banned(time.Now()) {
		return ErrNotMember
	}
	if member.Role != channelRoleCreator && (member.Role != channelRoleAdmin || !member.AdminChangeInfo) {
		return ErrChatAdminRequired
	}

	if err := qtx.SetChannelAvailableReactions(ctx, db.SetChannelAvailableReactionsParams{
		ChannelID: channelID, Mode: available.Mode, Reactions: emoticons,
		AllowCustom: available.AllowCustom, CustomEmojiIds: customEmojiIDs,
	}); err != nil {
		return fmt.Errorf("set channel available reactions: %w", err)
	}
	updated, err := qtx.BumpChannelVersionForAvailableReactions(ctx, channelID)
	if err != nil {
		return fmt.Errorf("bump channel version for available reactions: %w", err)
	}
	if updated != 1 {
		return fmt.Errorf("bump channel version for available reactions: updated %d rows, want 1", updated)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit channel available reactions: %w", err)
	}
	return nil
}

func validateAvailableReactions(available ChatAvailableReactions) error {
	if (available.Mode != ChatAvailableReactionsAll && available.Mode != ChatAvailableReactionsSome && available.Mode != ChatAvailableReactionsNone) ||
		(available.Mode != ChatAvailableReactionsSome && len(available.Emoticons) != 0) ||
		(available.Mode != ChatAvailableReactionsSome && len(available.CustomEmojiIDs) != 0) ||
		(available.Mode != ChatAvailableReactionsAll && available.AllowCustom) ||
		slices.Contains(available.Emoticons, "") {
		return ErrReactionInvalid
	}
	seenCustomEmojiIDs := make(map[int64]struct{}, len(available.CustomEmojiIDs))
	for _, documentID := range available.CustomEmojiIDs {
		if documentID == 0 {
			return ErrReactionInvalid
		}
		if _, exists := seenCustomEmojiIDs[documentID]; exists {
			return ErrReactionInvalid
		}
		seenCustomEmojiIDs[documentID] = struct{}{}
	}
	return nil
}

func channelAvailableReactions(ctx context.Context, qtx Querier, channelID int64) (ChatAvailableReactions, error) {
	rows, err := qtx.ChannelAvailableReactionsByIDs(ctx, []int64{channelID})
	if err != nil {
		return ChatAvailableReactions{}, fmt.Errorf("load channel available reactions: %w", err)
	}
	if len(rows) == 0 {
		return ChatAvailableReactions{Mode: ChatAvailableReactionsAll}, nil
	}
	if len(rows) != 1 {
		return ChatAvailableReactions{}, fmt.Errorf("load channel available reactions: got %d rows for channel %d", len(rows), channelID)
	}
	return ChatAvailableReactions{
		Mode: rows[0].Mode, Emoticons: rows[0].Reactions,
		CustomEmojiIDs: rows[0].CustomEmojiIds, AllowCustom: rows[0].AllowCustom,
	}, nil
}

// SetChannelMessageReaction records or clears the caller's single reaction.
// It rechecks visibility in the transaction and holds locks in channel,
// participant, post order. This stays compatible with other reaction writers
// and never takes channel_state; tombstones and bans therefore either follow a
// committed reaction or make the reaction observe the new hidden state.
func (s *Store) SetChannelMessageReaction(
	ctx context.Context,
	channelID, reactorID, localID int64,
	reaction string,
) ([]ChannelReactionCount, error) {
	if strings.HasPrefix(reaction, customEmojiReactionPrefix) {
		return nil, ErrReactionInvalid
	}
	return s.setChannelMessageReaction(ctx, channelID, reactorID, localID, reaction, 0)
}

// SetChannelCustomEmojiReaction records the caller's custom emoji reaction on
// a visible channel post. User-created documents are locked and checked live
// in the same transaction as the reaction write.
func (s *Store) SetChannelCustomEmojiReaction(
	ctx context.Context,
	channelID, reactorID, localID, documentID int64,
) ([]ChannelReactionCount, error) {
	reaction, ok := CustomEmojiReactionValue(documentID)
	if !ok {
		return nil, ErrReactionInvalid
	}
	return s.setChannelMessageReaction(ctx, channelID, reactorID, localID, reaction, documentID)
}

func (s *Store) setChannelMessageReaction(
	ctx context.Context,
	channelID, reactorID, localID int64,
	reaction string,
	customDocumentID int64,
) ([]ChannelReactionCount, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin channel message reaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	if _, err := qtx.LockChannelForReaction(ctx, channelID); errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotMember
	} else if err != nil {
		return nil, fmt.Errorf("lock live channel for reaction: %w", err)
	}
	participant, err := qtx.ChannelReactionParticipantForShare(ctx, db.ChannelReactionParticipantForShareParams{
		ChannelID: channelID,
		UserID:    reactorID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotMember
	}
	if err != nil {
		return nil, fmt.Errorf("lock channel reaction member: %w", err)
	}
	member := channelMemberFromRow(participant)
	if member.Banned(time.Now()) {
		return nil, ErrNotMember
	}
	if _, err := qtx.ChannelReactionMessageForShare(ctx, db.ChannelReactionMessageForShareParams{
		ChannelID:      channelID,
		LocalID:        localID,
		AvailableMinID: member.AvailableMinID,
	}); errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrMessageInvalid
	} else if err != nil {
		return nil, fmt.Errorf("lock readable channel post for reaction: %w", err)
	}

	available, err := channelAvailableReactions(ctx, qtx, channelID)
	if err != nil {
		return nil, err
	}
	if reaction != "" && !available.Allows(reaction) {
		return nil, ErrReactionInvalid
	}
	// The custom-emoji set row FOR SHARE lock follows the channel, participant,
	// and post row locks, matching the established channel reaction lock order.
	if err = lockLiveReactionCustomEmoji(ctx, qtx, customDocumentID); err != nil {
		return nil, err
	}
	if reaction == "" {
		err = qtx.DeleteChannelMessageReaction(ctx, db.DeleteChannelMessageReactionParams{
			ChannelID: channelID,
			LocalID:   localID,
			ReactorID: reactorID,
		})
	} else {
		err = qtx.UpsertChannelMessageReaction(ctx, db.UpsertChannelMessageReactionParams{
			ChannelID: channelID,
			LocalID:   localID,
			ReactorID: reactorID,
			Reaction:  reaction,
		})
	}
	if err != nil {
		return nil, fmt.Errorf("write channel message reaction: %w", err)
	}
	counts, err := channelMessageReactionsByMessageIDs(ctx, qtx, channelID, reactorID, []int64{localID})
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit channel message reaction: %w", err)
	}
	return counts[localID], nil
}

// ChannelMessageReactionsByMessageIDs returns aggregate counts and only the
// caller's own chosen reaction for a batch of already-readable posts.
func (s *Store) ChannelMessageReactionsByMessageIDs(
	ctx context.Context,
	channelID, reactorID int64,
	localIDs []int64,
) (map[int64][]ChannelReactionCount, error) {
	if len(localIDs) == 0 {
		return map[int64][]ChannelReactionCount{}, nil
	}
	return channelMessageReactionsByMessageIDs(ctx, s.q, channelID, reactorID, localIDs)
}

// ChannelPostRef names one post among several channels.
type ChannelPostRef struct{ ChannelID, LocalID int64 }

// ChannelReactionsForPosts returns the reactions of posts, each named once, as
// viewerID sees them. A post viewerID cannot read as a member has none.
func (s *Store) ChannelReactionsForPosts(
	ctx context.Context, viewerID int64, posts []ChannelPostRef,
) (map[ChannelPostRef][]ChannelReactionCount, error) {
	return channelReactionsForPosts(ctx, s.q, viewerID, posts)
}

func channelReactionsForPosts(
	ctx context.Context, qtx Querier, viewerID int64, posts []ChannelPostRef,
) (map[ChannelPostRef][]ChannelReactionCount, error) {
	byPost := make(map[ChannelPostRef][]ChannelReactionCount, len(posts))
	if len(posts) == 0 {
		return byPost, nil
	}
	arg := db.ChannelReactionsByPostsParams{
		ViewerID:   viewerID,
		ChannelIds: make([]int64, len(posts)),
		LocalIds:   make([]int64, len(posts)),
	}
	for i, post := range posts {
		arg.ChannelIds[i], arg.LocalIds[i] = post.ChannelID, post.LocalID
	}
	rows, err := qtx.ChannelReactionsByPosts(ctx, arg)
	if err != nil {
		return nil, fmt.Errorf("load channel post reactions: %w", err)
	}
	for _, row := range rows {
		post := ChannelPostRef{row.ChannelID, row.LocalID}
		documentID, _ := CustomEmojiDocumentID(row.Reaction)
		byPost[post] = append(byPost[post], ChannelReactionCount{
			Reaction: row.Reaction, CustomEmojiDocumentID: documentID,
			Count: int(row.ReactionCount), Chosen: row.ViewerCount > 0,
		})
	}
	return byPost, nil
}

func channelReactionCounts(
	ctx context.Context, qtx Querier, channelID int64, localIDs []int64,
) (map[int64][]ChannelReactionCount, error) {
	counts, err := qtx.ChannelReactionCountsByMessageIDs(ctx, db.ChannelReactionCountsByMessageIDsParams{
		ChannelID: channelID,
		LocalIds:  localIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("load channel reaction counts: %w", err)
	}
	byMessage := make(map[int64][]ChannelReactionCount, len(localIDs))
	for _, row := range counts {
		documentID, _ := CustomEmojiDocumentID(row.Reaction)
		byMessage[row.LocalID] = append(byMessage[row.LocalID], ChannelReactionCount{
			Reaction: row.Reaction, CustomEmojiDocumentID: documentID,
			Count: int(row.ReactionCount),
		})
	}
	return byMessage, nil
}

func channelMessageReactionsByMessageIDs(
	ctx context.Context,
	qtx Querier,
	channelID, reactorID int64,
	localIDs []int64,
) (map[int64][]ChannelReactionCount, error) {
	byMessage, err := channelReactionCounts(ctx, qtx, channelID, localIDs)
	if err != nil {
		return nil, err
	}
	own, err := qtx.ChannelOwnReactionsByMessageIDs(ctx, db.ChannelOwnReactionsByMessageIDsParams{
		ChannelID: channelID,
		ReactorID: reactorID,
		LocalIds:  localIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("load caller channel reactions: %w", err)
	}
	for _, row := range own {
		for i := range byMessage[row.LocalID] {
			if byMessage[row.LocalID][i].Reaction == row.Reaction {
				byMessage[row.LocalID][i].Chosen = true
				break
			}
		}
	}
	return byMessage, nil
}
