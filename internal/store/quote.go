package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// maxQuoteLength is the longest quote a reply may carry, in characters. The
// messages and channel_messages checks hold the same bound.
const maxQuoteLength = 1024

// ErrQuoteTextInvalid is returned when a reply quotes text that its target,
// which the sender can read, does not hold.
var ErrQuoteTextInvalid = errors.New("quote text invalid")

// ErrReplyTargetInvalid is the ErrMessageInvalid of a reply target the sender
// cannot use, for callers that answer their other invalid messages differently.
var ErrReplyTargetInvalid = fmt.Errorf("reply target: %w", ErrMessageInvalid)

// QuoteRequest is a client's untrusted selection of part of the message it
// replies to. Offset counts UTF-16 units and only says which occurrence of Text
// is meant. An empty Text quotes nothing.
type QuoteRequest struct {
	Text   string
	Offset int
}

// Quote is the part of its reply target that a message keeps. An empty Text
// means the message quotes nothing.
type Quote struct {
	Text string
	// Offset is where the matched occurrence starts, in UTF-16 units.
	Offset int
	// Entities is encoded like Message.Entities, relative to Text.
	Entities string
}

func quoteFromRow(text *string, entities []byte, offset *int32) Quote {
	if text == nil {
		return Quote{}
	}
	quote := Quote{Text: *text, Entities: string(entities)}
	if offset != nil {
		quote.Offset = int(*offset)
	}
	return quote
}

// columns returns the values a row stores for the quote.
func (q Quote) columns() (text *string, entities string, offset *int32) {
	if q.Text == "" {
		return nil, "", nil
	}
	at := int32(q.Offset) //nolint:gosec // G115: an offset into a stored message fits int32
	return &q.Text, q.Entities, &at
}

// onTrusted keeps the quote off a copy that has no reply target of its own.
func (q Quote) onTrusted(trusted bool) Quote {
	if !trusted {
		return Quote{}
	}
	return q
}

// quoteMatch is a quote found in its reply target, before the custom emoji it
// takes from the target are known to still exist.
type quoteMatch struct {
	text     string
	offset   int
	entities []PollDescriptionEntity
}

// matchQuote finds the requested text in a reply target and takes the target's
// own formatting for it. Nothing the client says about formatting reaches it.
// The caller must have established that the sender can read the target.
func matchQuote(request QuoteRequest, text string, entityData []byte) (quoteMatch, error) {
	if request.Text == "" {
		return quoteMatch{}, nil
	}
	// Invalid UTF-8 could otherwise match from the middle of a character.
	if !utf8.ValidString(request.Text) || utf8.RuneCountInString(request.Text) > maxQuoteLength {
		return quoteMatch{}, ErrQuoteTextInvalid
	}
	offset, found := nearestOccurrence(text, request.Text, request.Offset)
	if !found {
		return quoteMatch{}, ErrQuoteTextInvalid
	}
	match := quoteMatch{text: request.Text, offset: offset}
	end := offset + utf16Units(request.Text)
	for _, entity := range DecodeMessageEntities(entityData) {
		from, to := max(entity.Offset, offset), min(entity.Offset+entity.Length, end)
		if from >= to {
			continue
		}
		switch entity.Type {
		case PollDescriptionEntityBold, PollDescriptionEntityItalic, PollDescriptionEntityUnderline,
			PollDescriptionEntityStrike, PollDescriptionEntitySpoiler:
		case PollDescriptionEntityCustomEmoji:
			// Part of a custom emoji is not that emoji.
			if from != entity.Offset || to != entity.Offset+entity.Length {
				continue
			}
		default:
			continue
		}
		entity.Offset, entity.Length = from-offset, to-from
		match.entities = append(match.entities, entity)
	}
	return match, nil
}

// nearestOccurrence returns the UTF-16 offset of the occurrence of part in text
// that starts closest to want, the earlier one on a tie.
func nearestOccurrence(text, part string, want int) (nearest int, found bool) {
	// Every negative hint means the first occurrence, and a huge one would
	// overflow the distances below where int is 32 bits.
	want = max(want, 0)
	units, counted := 0, 0
	for from := 0; ; {
		index := strings.Index(text[from:], part)
		if index < 0 {
			return nearest, found
		}
		start := from + index
		units += utf16Units(text[counted:start])
		counted = start
		if !found || max(units-want, want-units) < max(nearest-want, want-nearest) {
			nearest, found = units, true
		}
		_, size := utf8.DecodeRuneInString(text[start:])
		from = start + size
	}
}

func utf16Units(text string) int {
	units := 0
	for _, r := range text {
		units += utf16.RuneLen(r)
	}
	return units
}

// lockReplyDocuments locks the user sticker documents a send names together
// with the custom emoji its quote takes from the target, and returns the quote
// to store. A document of the send's own that is gone refuses it; an emoji of
// the quote that is gone is left out of the quote.
func lockReplyDocuments(ctx context.Context, qtx Querier, documentIDs []int64, match quoteMatch) (Quote, error) {
	live, err := lockUserStickerDocuments(ctx, qtx, documentIDs, positiveCustomEmojiDocumentIDs(match.entities))
	if err != nil {
		return Quote{}, err
	}
	if match.text == "" {
		return Quote{}, nil
	}
	var kept []PollDescriptionEntity
	for _, entity := range match.entities {
		if entity.Type == PollDescriptionEntityCustomEmoji && entity.Argument > 0 && !live[entity.Argument] {
			continue
		}
		kept = append(kept, entity)
	}
	entities, err := EncodeMessageEntities(kept)
	if err != nil {
		return Quote{}, fmt.Errorf("encode quote entities: %w", err)
	}
	return Quote{Text: match.text, Offset: match.offset, Entities: entities}, nil
}

// dialogReply resolves a private or group reply in the sender's own dialog and
// the quote taken from it. A message the sender cannot read is ErrMessageInvalid
// whatever the quote says. A zero replyToMsgID is no reply and returns nil.
func dialogReply(
	ctx context.Context, qtx Querier, ownerID int64, peerType PeerType, peerID, replyToMsgID int64, request QuoteRequest,
) (*db.Message, quoteMatch, error) {
	if replyToMsgID < 0 || replyToMsgID > int64(1<<31-1) {
		return nil, quoteMatch{}, ErrReplyTargetInvalid
	}
	if replyToMsgID == 0 {
		return nil, quoteMatch{}, nil
	}
	target, err := qtx.ActiveOrdinaryMessageInDialog(ctx, db.ActiveOrdinaryMessageInDialogParams{
		OwnerID: ownerID, LocalID: replyToMsgID, PeerType: int16(peerType), PeerID: peerID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, quoteMatch{}, ErrReplyTargetInvalid
	}
	if err != nil {
		return nil, quoteMatch{}, fmt.Errorf("reply target: %w", err)
	}
	// A poll keeps its description's formatting on the poll, not the message row.
	formatting := target.Entities
	if request.Text != "" {
		poll, err := qtx.PollByMessage(ctx, db.PollByMessageParams{
			OwnerID: ownerID, LocalID: replyToMsgID, PeerType: int16(peerType), PeerID: peerID,
		})
		switch {
		case err == nil:
			formatting = poll.DescriptionEntities
		case !errors.Is(err, pgx.ErrNoRows):
			return nil, quoteMatch{}, fmt.Errorf("reply target poll: %w", err)
		}
	}
	match, err := matchQuote(request, target.Message, formatting)
	if err != nil {
		return nil, quoteMatch{}, err
	}
	return &target, match, nil
}

// recipientReplyID returns the recipient's local id of a private reply target,
// or 0 when they hold no live copy of it and so get neither reply nor quote.
func recipientReplyID(ctx context.Context, qtx Querier, fromID, toID int64, target db.Message) (int64, error) {
	if target.PeerLocalID <= 0 {
		return 0, nil
	}
	copied, err := qtx.ActiveOrdinaryMessageInDialog(ctx, db.ActiveOrdinaryMessageInDialogParams{
		OwnerID: toID, LocalID: target.PeerLocalID, PeerType: int16(PeerTypeUser), PeerID: fromID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, nil
	case err != nil:
		return 0, fmt.Errorf("recipient reply target: %w", err)
	case copied.PeerLocalID != target.LocalID || copied.FromID != target.FromID:
		return 0, nil
	}
	return copied.LocalID, nil
}

// chatReplyIDs returns each member's local id of a group reply target. A member
// without a live copy is absent and gets neither reply nor quote.
func chatReplyIDs(ctx context.Context, qtx Querier, chatID int64, target db.Message) (map[int64]int64, error) {
	ids := make(map[int64]int64)
	if target.FanoutID != 0 {
		copies, err := qtx.MessagesByFanout(ctx, target.FanoutID)
		if err != nil {
			return nil, fmt.Errorf("reply target copies: %w", err)
		}
		for _, copied := range copies {
			if PeerType(copied.PeerType) == PeerTypeChat && copied.PeerID == chatID && !copied.Deleted && copied.ActionType == int16(ChatActionNone) {
				ids[copied.OwnerID] = copied.LocalID
			}
		}
	}
	ids[target.OwnerID] = target.LocalID
	return ids, nil
}

// channelReply resolves a channel reply and the quote taken from it under the
// caller's channel_state lock. A post the sender cannot read is
// ErrMessageInvalid whatever the quote says, without telling a deleted post from
// an absent one. A replyToMsgID of 0 or less is no reply and returns nil, and
// refuses a quote, which has no post to come from.
func channelReply(
	ctx context.Context, qtx Querier, channelID, fromID, replyToMsgID int64, request QuoteRequest,
) (*int32, quoteMatch, error) {
	if replyToMsgID <= 0 {
		if request.Text != "" {
			return nil, quoteMatch{}, ErrReplyTargetInvalid
		}
		return nil, quoteMatch{}, nil
	}
	target, err := qtx.ChannelPostExistsActive(ctx, db.ChannelPostExistsActiveParams{
		ChannelID: channelID, LocalID: replyToMsgID, UserID: fromID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, quoteMatch{}, ErrReplyTargetInvalid
	}
	if err != nil {
		return nil, quoteMatch{}, fmt.Errorf("reply_to_msg_id check: %w", err)
	}
	formatting := target.Entities
	if request.Text != "" {
		poll, err := qtx.PollByChannelMessage(ctx, db.PollByChannelMessageParams{ChannelID: channelID, LocalID: replyToMsgID})
		switch {
		case err == nil:
			formatting = poll.DescriptionEntities
		case !errors.Is(err, pgx.ErrNoRows):
			return nil, quoteMatch{}, fmt.Errorf("reply target poll: %w", err)
		}
	}
	match, err := matchQuote(request, target.Message, formatting)
	if err != nil {
		return nil, quoteMatch{}, err
	}
	id := int32(replyToMsgID) //nolint:gosec // G115: local_id fits int32 wire space
	return &id, match, nil
}
