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
	// ErrTextTooLong refuses a text over the limit for a post without media.
	ErrTextTooLong = errors.New("message text too long")
	// ErrCaptionTooLong refuses a text over the limit for a post with media.
	ErrCaptionTooLong = errors.New("media caption too long")
)

// ChannelEditLimits is what one edit is held to. Only the locked row tells
// which of the two lengths applies.
type ChannelEditLimits struct {
	Text, Caption int
	// DemoGeneralSticker admits a sticker's caption under demo General's
	// send_docs default ban, as its send is admitted.
	DemoGeneralSticker bool
}

// ChannelEdit is one committed edit of a channel post.
type ChannelEdit struct {
	Broadcast bool
	// Log holds the edit's own event, the post as this edit wrote it and its
	// reactions as the editor sees them.
	Log ChannelLog
	pts int
}

// Pts is the channel pts of the edit's event.
func (e ChannelEdit) Pts() int {
	return e.pts
}

// EditChannelMessage replaces the text and formatting of one live post and
// appends one edit event. newTextCharges are consumed, with the edit, only when
// the text differs from the stored one: a refused edit or a change of formatting
// alone spends nothing.
//
// A broadcast channel's creator and admins may edit any post. In a supergroup
// only the author may edit a message, under the default restrictions of a send.
// Nobody may edit a forwarded post.
// The transaction locks channel state, then the caller's current participant
// row, then the post, the order DeleteChannelMessages takes.
func (s *Store) EditChannelMessage(
	ctx context.Context, channelID, userID, localID int64,
	text string, entities []PollDescriptionEntity, limits ChannelEditLimits, newTextCharges ...RateLimitCharge,
) (ChannelEdit, error) {
	entityData, err := EncodeMessageEntities(entities)
	if err != nil {
		return ChannelEdit{}, fmt.Errorf("encode message entities: %w", err)
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return ChannelEdit{}, fmt.Errorf("begin channel message edit: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	state, err := qtx.LockChannelState(ctx, channelID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ChannelEdit{}, ErrNotMember
	case err != nil:
		return ChannelEdit{}, fmt.Errorf("lock channel state for edit: %w", err)
	}
	// The row is absent for a banned or erased account as for a non-member.
	participant, err := qtx.ChannelParticipantForDelete(ctx, db.ChannelParticipantForDeleteParams{
		ChannelID: channelID,
		UserID:    userID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ChannelEdit{}, ErrNotMember
	case err != nil:
		return ChannelEdit{}, fmt.Errorf("lock channel participant for edit: %w", err)
	}
	member := channelMemberFromRow(participant)
	channel, err := qtx.ChannelPostDefaults(ctx, channelID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ChannelEdit{}, ErrNotMember
	case err != nil:
		return ChannelEdit{}, fmt.Errorf("read channel for edit: %w", err)
	}
	if !channel.Megagroup && member.Role < channelRoleAdmin || localID <= member.AvailableMinID {
		return ChannelEdit{}, ErrMessageInvalid
	}

	post, err := qtx.ChannelMessageForEdit(ctx, db.ChannelMessageForEditParams{ChannelID: channelID, LocalID: localID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ChannelEdit{}, ErrMessageInvalid
	case err != nil:
		return ChannelEdit{}, fmt.Errorf("lock channel message for edit: %w", err)
	}
	if post.Deleted || post.ActionType != int16(ChannelMessageActionNone) || channel.Megagroup && post.FromID != userID {
		return ChannelEdit{}, ErrMessageInvalid
	}
	// A forward header attributes the text to its source, so nobody rewrites it.
	if post.FwdDate.Valid {
		return ChannelEdit{}, ErrMessageInvalid
	}
	_, err = qtx.PollByChannelMessage(ctx, db.PollByChannelMessageParams{ChannelID: channelID, LocalID: localID})
	switch {
	case err == nil:
		return ChannelEdit{}, ErrPollTextEdit
	case !errors.Is(err, pgx.ErrNoRows):
		return ChannelEdit{}, fmt.Errorf("check channel message poll for edit: %w", err)
	}

	var fileID int64
	if post.FileID != nil {
		fileID = *post.FileID
	}
	isMedia := fileID != 0 || post.StickerDocumentID != nil
	if channel.Megagroup {
		mediaRights, err := storedMediaRights(ctx, qtx, fileID, post.StickerDocumentID)
		if err != nil {
			return ChannelEdit{}, err
		}
		restriction, err := megagroupMessageRestriction(ctx, qtx, channelID, channel.DefaultBannedRights, mediaRights,
			limits.DemoGeneralSticker && post.StickerDocumentID != nil)
		if err != nil {
			return ChannelEdit{}, err
		}
		if err = restriction(channel.DefaultBannedRights, member.Role >= channelRoleAdmin, isMedia, mediaRights); err != nil {
			return ChannelEdit{}, err
		}
	}
	limit, tooLong := limits.Text, ErrTextTooLong
	if isMedia {
		limit, tooLong = limits.Caption, ErrCaptionTooLong
	}
	if utf8.RuneCountInString(text) > limit {
		return ChannelEdit{}, tooLong
	}

	previous := DecodeMessageEntities(post.Entities)
	if post.Message == text && sameFormatting(previous, entities) {
		return ChannelEdit{}, ErrMessageNotModified
	}
	newEmojiDocumentIDs := newPositiveCustomEmojiDocumentIDs(previous, entities)
	if err = lockLiveUserStickerDocuments(ctx, qtx, newEmojiDocumentIDs...); err != nil {
		return ChannelEdit{}, err
	}
	if err = validateLiveUserCustomEmojiDocuments(ctx, qtx, newEmojiDocumentIDs...); err != nil {
		return ChannelEdit{}, err
	}

	if err = requireChannelStateCapacity(channelID, state.Pts, state.NextLocalID, 1, 0); err != nil {
		return ChannelEdit{}, err
	}
	written, err := qtx.UpdateChannelMessageText(ctx, db.UpdateChannelMessageTextParams{
		ChannelID: channelID, LocalID: localID, Message: text, Entities: entityData,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ChannelEdit{}, ErrMessageInvalid
	case err != nil:
		return ChannelEdit{}, fmt.Errorf("edit channel message %d: %w", localID, err)
	}
	reactions, err := readChannelReactions(ctx, qtx, channelID, []int64{userID}, []int64{localID})
	if err != nil {
		return ChannelEdit{}, err
	}
	pts, err := bumpChannelPtsOnly(ctx, qtx, channelID)
	if err != nil {
		return ChannelEdit{}, fmt.Errorf("bump channel pts for edit %d: %w", localID, err)
	}
	if err = qtx.InsertChannelEvent(ctx, db.InsertChannelEventParams{
		ChannelID: channelID,
		Pts:       pts,
		Type:      int16(EventEdit),
		LocalID:   localID,
	}); err != nil {
		return ChannelEdit{}, fmt.Errorf("insert channel edit event %d: %w", localID, err)
	}
	if post.Message != text {
		if err = s.consumeRateLimitChargesTx(ctx, qtx, userID, newTextCharges); err != nil {
			return ChannelEdit{}, fmt.Errorf("charge channel edit rate limits: %w", err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return ChannelEdit{}, fmt.Errorf("commit channel message edit: %w", err)
	}
	return ChannelEdit{
		Broadcast: !channel.Megagroup,
		pts:       int(pts),
		Log: ChannelLog{
			events:    []ChannelEvent{{Pts: int(pts), Type: EventEdit, LocalID: localID}},
			messages:  map[int64]ChannelMessage{localID: channelMessageFromFields(channelMsgFields(written))},
			reactions: reactions,
		},
	}, nil
}

// sameFormatting reports whether two entity lists mark the same spans, in
// whatever order each lists them.
func sameFormatting(a, b []PollDescriptionEntity) bool {
	if len(a) != len(b) {
		return false
	}
	unmatched := make(map[PollDescriptionEntity]int, len(a))
	for _, entity := range a {
		unmatched[entity]++
	}
	for _, entity := range b {
		if unmatched[entity] == 0 {
			return false
		}
		unmatched[entity]--
	}
	return true
}
