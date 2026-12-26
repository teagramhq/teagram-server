package store

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

var (
	// ErrMessageNotModified refuses an edit that changes neither the text nor
	// the formatting.
	ErrMessageNotModified = errors.New("message not modified")
	// ErrPollTextEdit refuses an edit of a poll's text.
	ErrPollTextEdit = errors.New("poll text cannot be edited")
	// ErrCaptionTooLong refuses a text over the limit for a post with media.
	ErrCaptionTooLong = errors.New("media caption too long")
)

// EditChannelMessage replaces the text and formatting of one live post and
// appends one edit event, returning the channel pts of that event. captionLimit
// bounds the text of a post with media, which only the locked row can tell.
//
// A broadcast channel's creator and admins may edit any post. In a supergroup
// only the author may edit a message, under the default restrictions of a send.
// The transaction locks channel state, then the caller's current participant
// row, then the post, the order DeleteChannelMessages takes.
func (s *Store) EditChannelMessage(
	ctx context.Context, channelID, userID, localID int64,
	text string, entities []PollDescriptionEntity, captionLimit int,
) (int, error) {
	entityData, err := EncodeMessageEntities(entities)
	if err != nil {
		return 0, fmt.Errorf("encode message entities: %w", err)
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin channel message edit: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	state, err := qtx.LockChannelState(ctx, channelID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, ErrNotMember
	case err != nil:
		return 0, fmt.Errorf("lock channel state for edit: %w", err)
	}
	// The row is absent for a banned or erased account as for a non-member.
	participant, err := qtx.ChannelParticipantForDelete(ctx, db.ChannelParticipantForDeleteParams{
		ChannelID: channelID,
		UserID:    userID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, ErrNotMember
	case err != nil:
		return 0, fmt.Errorf("lock channel participant for edit: %w", err)
	}
	member := channelMemberFromRow(participant)
	channel, err := qtx.ChannelPostDefaults(ctx, channelID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, ErrNotMember
	case err != nil:
		return 0, fmt.Errorf("read channel for edit: %w", err)
	}
	if !channel.Megagroup && member.Role < channelRoleAdmin || localID <= member.AvailableMinID {
		return 0, ErrMessageInvalid
	}

	post, err := qtx.ChannelMessageByLocal(ctx, db.ChannelMessageByLocalParams{ChannelID: channelID, LocalID: localID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, ErrMessageInvalid
	case err != nil:
		return 0, fmt.Errorf("load channel message for edit: %w", err)
	}
	if post.Deleted || post.ActionType != int16(ChannelMessageActionNone) || channel.Megagroup && post.FromID != userID {
		return 0, ErrMessageInvalid
	}
	_, err = qtx.PollByChannelMessage(ctx, db.PollByChannelMessageParams{ChannelID: channelID, LocalID: localID})
	switch {
	case err == nil:
		return 0, ErrPollTextEdit
	case !errors.Is(err, pgx.ErrNoRows):
		return 0, fmt.Errorf("check channel message poll for edit: %w", err)
	}

	var fileID int64
	if post.FileID != nil {
		fileID = *post.FileID
	}
	isMedia := fileID != 0 || post.StickerDocumentID != nil
	if channel.Megagroup {
		mediaRights, err := storedMediaRights(ctx, qtx, fileID, post.StickerDocumentID)
		if err != nil {
			return 0, err
		}
		if err = checkDefaultMessageRestriction(channel.DefaultBannedRights, member.Role >= channelRoleAdmin, isMedia, mediaRights); err != nil {
			return 0, err
		}
	}
	if isMedia && utf8.RuneCountInString(text) > captionLimit {
		return 0, ErrCaptionTooLong
	}

	// Stored formatting is re-encoded so that only a real change counts.
	previous := DecodeMessageEntities(post.Entities)
	previousData, err := EncodeMessageEntities(previous)
	if err != nil {
		return 0, fmt.Errorf("encode stored message entities: %w", err)
	}
	if post.Message == text && previousData == entityData {
		return 0, ErrMessageNotModified
	}
	newEmojiDocumentIDs := newPositiveCustomEmojiDocumentIDs(previous, entities)
	if err = lockLiveUserStickerDocuments(ctx, qtx, newEmojiDocumentIDs...); err != nil {
		return 0, err
	}
	if err = validateLiveUserCustomEmojiDocuments(ctx, qtx, newEmojiDocumentIDs...); err != nil {
		return 0, err
	}

	if err = requireChannelStateCapacity(channelID, state.Pts, state.NextLocalID, 1, 0); err != nil {
		return 0, err
	}
	updated, err := qtx.UpdateChannelMessageText(ctx, db.UpdateChannelMessageTextParams{
		ChannelID: channelID, LocalID: localID, Message: text, Entities: entityData,
	})
	if err != nil {
		return 0, fmt.Errorf("edit channel message %d: %w", localID, err)
	}
	if updated != 1 {
		return 0, fmt.Errorf("edit channel message %d: updated %d rows, want 1", localID, updated)
	}
	pts, err := bumpChannelPtsOnly(ctx, qtx, channelID)
	if err != nil {
		return 0, fmt.Errorf("bump channel pts for edit %d: %w", localID, err)
	}
	if err = qtx.InsertChannelEvent(ctx, db.InsertChannelEventParams{
		ChannelID: channelID,
		Pts:       pts,
		Type:      int16(EventEdit),
		LocalID:   localID,
	}); err != nil {
		return 0, fmt.Errorf("insert channel edit event %d: %w", localID, err)
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit channel message edit: %w", err)
	}
	return int(pts), nil
}
