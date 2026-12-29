package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// ErrMessageInvalid is returned when an edit, delete, reply target, or forward
// source is invalid for the caller and destination dialog.
var ErrMessageInvalid = errors.New("message id invalid")

// PeerType discriminates the peer_id namespace. Chat ids and user ids come from
// different sequences and can collide, so peer_id is meaningless without it.
type PeerType int16

const (
	deleteHistoryBatchSize = 100

	PeerTypeUser PeerType = 1
	PeerTypeChat PeerType = 2
	// PeerTypeChannel is a channel peer; its ids come from the channels sequence.
	PeerTypeChannel PeerType = 3
)

// MediaSearchFilter selects representable messages in a shared-media view.
type MediaSearchFilter int16

const (
	MediaSearchFilterDocument MediaSearchFilter = iota + 1
	MediaSearchFilterPhoto
	MediaSearchFilterURL
	MediaSearchFilterVideo
	MediaSearchFilterGif
	MediaSearchFilterPoll
	MediaSearchFilterRoundVoice
	MediaSearchFilterMusic
	MediaSearchFilterPhotoVideo
)

// Message is a persisted message row (one side of a two-sided pair).
type Message struct {
	OwnerID     int64
	LocalID     int64
	PeerType    PeerType
	PeerID      int64
	FromID      int64
	Date        time.Time
	TTLPeriod   int
	Text        string
	Entities    string
	Out         bool
	EditDate    *time.Time
	Deleted     bool
	RandomID    int64
	PeerLocalID int64
	// FanoutID links every per-member copy of one chat message; 0 on 1:1 rows,
	// where the linkage is PeerLocalID instead.
	FanoutID int64
	// GroupedID is the shared album id; nil means the message is not grouped.
	GroupedID *int64
	// FileID is the uploaded file attached to this message; 0 = no media.
	FileID int64
	// StickerDocumentID is a built-in catalogue document; it is stored outside
	// the files table and never grants FileForDownload entitlement.
	StickerDocumentID *int64
	Action            ChatAction
	ActionUserID      int64
	// ReplyToMsgID is the local_id of the message this message replies to,
	// in this row's owner's local_id space.
	ReplyToMsgID int32
	// ReplyToTrusted is true only when this row's reply target was validated
	// active in the same owner-local dialog as part of the atomic send.
	ReplyToTrusted bool
	// FwdFromID is the user id of the original sender when this is a forwarded
	// message; 0 when not forwarded.
	FwdFromID int64
	// FwdDate is the date of the original message when this is a forwarded
	// message; zero time when not forwarded.
	FwdDate time.Time
	// FwdChannelID is the channel id when the source is a channel post; 0 otherwise.
	FwdChannelID int64
	// FwdChannelPost is the local_id of the channel post when the source is a
	// channel; 0 otherwise.
	FwdChannelPost int32
	// FwdPostAuthor is the source channel post's stored signature, if any.
	FwdPostAuthor *string
	// Quote is the part of the reply target this message quotes.
	Quote Quote
}

func messageFromRow(r db.Message) Message {
	m := Message{
		OwnerID:     r.OwnerID,
		LocalID:     r.LocalID,
		PeerType:    PeerType(r.PeerType),
		PeerID:      r.PeerID,
		FromID:      r.FromID,
		Date:        r.Date.Time,
		TTLPeriod:   int(r.TtlPeriod),
		Text:        r.Message,
		Entities:    string(r.Entities),
		Out:         r.Out,
		Deleted:     r.Deleted,
		RandomID:    r.RandomID,
		PeerLocalID: r.PeerLocalID,

		FanoutID:          r.FanoutID,
		GroupedID:         r.GroupedID,
		FileID:            r.FileID,
		StickerDocumentID: r.StickerDocumentID,
		Action:            ChatAction(r.ActionType),
		ActionUserID:      r.ActionUserID,
		ReplyToTrusted:    r.ReplyToTrusted,
	}
	// A deleted row keeps its quote, but a repeated send still answers with it.
	if !r.Deleted {
		m.Quote = quoteFromRow(r.QuoteText, r.QuoteEntities, r.QuoteOffset)
	}
	if r.EditDate.Valid {
		t := r.EditDate.Time
		m.EditDate = &t
	}
	if r.ReplyToMsgID != nil {
		m.ReplyToMsgID = *r.ReplyToMsgID
	}
	if r.FwdFromID != nil {
		m.FwdFromID = *r.FwdFromID
	}
	if r.FwdDate.Valid {
		m.FwdDate = r.FwdDate.Time
	}
	if r.FwdChannelID != nil {
		m.FwdChannelID = *r.FwdChannelID
	}
	if r.FwdChannelPost != nil {
		m.FwdChannelPost = *r.FwdChannelPost
	}
	m.FwdPostAuthor = r.FwdPostAuthor
	return m
}

// MessageByOwnerLocal returns one message by its (owner, local_id); ok=false when absent.
func (s *Store) MessageByOwnerLocal(ctx context.Context, ownerID, localID int64) (Message, bool, error) {
	r, err := s.q.MessageByOwnerLocal(ctx, db.MessageByOwnerLocalParams{OwnerID: ownerID, LocalID: localID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Message{}, false, nil
	case err != nil:
		return Message{}, false, fmt.Errorf("message by owner local: %w", err)
	}
	return messageFromRow(r), true, nil
}

// MessageByRandomID returns the sender's live copy of the message carrying
// randomID; ok=false when absent. ErrRandomIDExpired identifies a retained
// dedup row whose content must not be replayed. It is the read half of the
// dedup token both send paths write, for a caller that has to know whether a
// send is a resend before it does work the send itself cannot undo.
func (s *Store) MessageByRandomID(ctx context.Context, ownerID, randomID int64) (Message, bool, error) {
	if randomID == 0 {
		return Message{}, false, nil
	}
	r, err := messageRowByRandomID(ctx, s.q, ownerID, randomID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Message{}, false, nil
	case errors.Is(err, ErrRandomIDExpired):
		return Message{}, false, ErrRandomIDExpired
	case err != nil:
		return Message{}, false, fmt.Errorf("message by random id: %w", err)
	}
	return messageFromRow(r), true, nil
}

func messageRowByRandomID(ctx context.Context, q Querier, ownerID, randomID int64) (db.Message, error) {
	r, err := q.MessageByRandomID(ctx, db.MessageByRandomIDParams{OwnerID: ownerID, RandomID: randomID})
	if !errors.Is(err, pgx.ErrNoRows) {
		return r, err
	}
	expired, err := q.MessageRandomIDExpired(ctx, db.MessageRandomIDExpiredParams{OwnerID: ownerID, RandomID: randomID})
	if err != nil {
		return db.Message{}, fmt.Errorf("message random id expiry lookup: %w", err)
	}
	if expired {
		return db.Message{}, ErrRandomIDExpired
	}
	return db.Message{}, pgx.ErrNoRows
}

// SendMessage persists both sides of a 1:1 message in one transaction. Each side
// gets its own local_id and its own pts++. A self message has one owner row and
// one pts event. A repeated randomID (per sender) is deduped: the original sender
// message is returned with dup=true and no new rows or events. replyToMsgID is
// the sender's local_id of the message being replied to (0 if no reply); a
// positive id must name an active ordinary message in this destination dialog.
// Returns the sender's stored copy plus both owners' resulting pts.
//
// quote names the part of that target the reply quotes. Text the target does not
// hold is ErrQuoteTextInvalid and nothing is written.
//
// A new send to a recipient who blocked the sender is withheld: the sender's
// copy is written as usual with peer_local_id 0, the recipient gets nothing,
// and recipientPts is 0. A sender who blocked the recipient gets
// ErrYouBlockedUser and nothing is written. A resend keeps its stored answer.
func (s *Store) SendMessage(ctx context.Context, fromID, toID int64, text string, randomID, fileID, replyToMsgID int64) (Message, int, int, bool, error) {
	return s.SendMessageWithEntities(ctx, fromID, toID, text, randomID, fileID, replyToMsgID, nil, QuoteRequest{})
}

// SendMessageWithEntities stores the same entity spans on both owner rows so
// send replies, updates and history all render one canonical message.
func (s *Store) SendMessageWithEntities(ctx context.Context, fromID, toID int64, text string, randomID, fileID, replyToMsgID int64, entities []PollDescriptionEntity, quote QuoteRequest) (sender Message, senderPts, recipientPts int, dup bool, err error) {
	return s.sendMessageWithMediaEntities(ctx, fromID, toID, text, randomID, fileID, nil, replyToMsgID, entities, quote, false)
}

// SendBotMessage sends a Bot API text message through the regular two-sided
// message and pts path after proving, under the send transaction's owner locks,
// that the target human has already sent this bot a private message.
func (s *Store) SendBotMessage(ctx context.Context, botID, userID int64, text string, randomID int64) (Message, int, int, error) {
	if botID <= 0 || userID <= 0 || botID == userID {
		return Message{}, 0, 0, ErrBotRecipientForbidden
	}
	sender, senderPts, recipientPts, _, err := s.sendMessageWithMediaEntities(ctx, botID, userID, text, randomID, 0, nil, 0, nil, QuoteRequest{}, true)
	return sender, senderPts, recipientPts, err
}

func requireBotSendTarget(ctx context.Context, qtx Querier, botID, userID int64) error {
	botKind, err := qtx.UserKindByID(ctx, botID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && botKind != UserKindBot) {
		return ErrBotRecipientForbidden
	}
	if err != nil {
		return fmt.Errorf("load Bot API sender kind: %w", err)
	}
	userKind, err := qtx.UserKindByID(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && userKind != UserKindHuman) {
		return ErrBotRecipientForbidden
	}
	if err != nil {
		return fmt.Errorf("load Bot API recipient kind: %w", err)
	}
	started, err := qtx.BotHasStartedPrivateChat(ctx, db.BotHasStartedPrivateChatParams{
		BotID:    botID,
		PeerType: int16(PeerTypeUser),
		UserID:   userID,
	})
	if err != nil {
		return fmt.Errorf("check Bot API start message: %w", err)
	}
	if !started {
		return ErrBotRecipientForbidden
	}
	blocked, err := qtx.IsBlocked(ctx, db.IsBlockedParams{BlockerID: userID, BlockedID: botID})
	if err != nil {
		return fmt.Errorf("check Bot API recipient block: %w", err)
	}
	if blocked {
		return ErrBotBlockedByUser
	}
	return nil
}

// SendStickerMessageWithEntities stores a catalogue or live user-set document
// on each owner row without treating its id as a files-table reference.
func (s *Store) SendStickerMessageWithEntities(ctx context.Context, fromID, toID int64, text string, randomID, stickerDocumentID, replyToMsgID int64, entities []PollDescriptionEntity, quote QuoteRequest) (sender Message, senderPts, recipientPts int, dup bool, err error) {
	if stickerDocumentID == 0 {
		return Message{}, 0, 0, false, ErrMessageInvalid
	}
	return s.sendMessageWithMediaEntities(ctx, fromID, toID, text, randomID, 0, &stickerDocumentID, replyToMsgID, entities, quote, false)
}

func (s *Store) sendMessageWithMediaEntities(ctx context.Context, fromID, toID int64, text string, randomID, fileID int64, stickerDocumentID *int64, replyToMsgID int64, entities []PollDescriptionEntity, quoteRequest QuoteRequest, botSend bool) (sender Message, senderPts, recipientPts int, dup bool, err error) {
	entityData, err := EncodeMessageEntities(entities)
	if err != nil {
		return Message{}, 0, 0, false, fmt.Errorf("encode message entities: %w", err)
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Message{}, 0, 0, false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	// Take the sorted advisory locks before any per-owner insert. Provisioning
	// state rows before locking could deadlock two opposite-direction first sends
	// on the update_state unique-key insert; locking first serializes them.
	if err = lockOwners(ctx, tx, fromID, toID); err != nil {
		return Message{}, 0, 0, false, err
	}
	if botSend {
		if err = requireBotSendTarget(ctx, qtx, fromID, toID); err != nil {
			return Message{}, 0, 0, false, err
		}
	}
	// Idempotency: a resend with the same random_id returns the original, at the
	// pts each side's stored copy occupies rather than that side's current pts.
	// The client applies updateNewMessage by pts, so an old message carrying a
	// current pts lands in a newer update's slot and silently displaces it.
	if randomID != 0 {
		existing, e := messageRowByRandomID(ctx, qtx, fromID, randomID)
		switch {
		case e == nil:
			if stickerDocumentID != nil && (existing.StickerDocumentID == nil || *existing.StickerDocumentID != *stickerDocumentID) {
				return Message{}, 0, 0, false, ErrMediaInvalid
			}
			// Duplicate custom-emoji messages bypass fresh set liveness checks so
			// retries still work after an emoji is removed. Uploaded files must
			// remain present, though, so keep their erasure interlock on this path.
			if err = lockFileRefs(ctx, qtx, fileID, existing.FileID); err != nil {
				return Message{}, 0, 0, false, err
			}
			sPts, e2 := newMessagePts(ctx, qtx, fromID, existing.LocalID)
			if e2 != nil {
				return Message{}, 0, 0, false, e2
			}
			rPts, e2 := mirrorPts(ctx, qtx, s.log, existing, toID)
			if e2 != nil {
				return Message{}, 0, 0, false, e2
			}
			return messageFromRow(existing), sPts, rPts, true, nil
		case !errors.Is(e, pgx.ErrNoRows):
			return Message{}, 0, 0, false, fmt.Errorf("random_id lookup: %w", e)
		}
	}
	customEmojiDocumentIDs := positiveCustomEmojiDocumentIDs(entities)
	stickerDocumentIDs := append([]int64(nil), customEmojiDocumentIDs...)
	if stickerDocumentID != nil {
		stickerDocumentIDs = append(stickerDocumentIDs, *stickerDocumentID)
	}
	target, match, err := dialogReply(ctx, qtx, fromID, PeerTypeUser, toID, replyToMsgID, quoteRequest)
	if err != nil {
		return Message{}, 0, 0, false, err
	}
	quote, err := lockReplyDocuments(ctx, qtx, stickerDocumentIDs, match)
	if err != nil {
		return Message{}, 0, 0, false, err
	}
	if err = validateLiveUserCustomEmojiDocuments(ctx, qtx, customEmojiDocumentIDs...); err != nil {
		return Message{}, 0, 0, false, err
	}
	// Both rows below carry fileID, so the file's row is locked here and held to
	// commit. Take it after the owner and set locks and before any insert; see
	// lockFileRefs for why that is the only order this class can be taken in.
	if err = lockFileRefs(ctx, qtx, fileID); err != nil {
		return Message{}, 0, 0, false, err
	}
	withhold, err := withholdDirectSend(ctx, qtx, fromID, toID)
	if err != nil {
		return Message{}, 0, 0, false, err
	}
	if botSend && withhold {
		return Message{}, 0, 0, false, ErrBotBlockedByUser
	}
	var senderReplyTo, recipientReplyTo *int32
	var senderReplyTrusted, recipientReplyTrusted bool
	if target != nil {
		id := int32(target.LocalID) //nolint:gosec // G115: validated Telegram message id fits int32
		senderReplyTo = &id
		senderReplyTrusted = true

		if fromID != toID && !withhold {
			copyID, copyErr := recipientReplyID(ctx, qtx, fromID, toID, *target)
			if copyErr != nil {
				return Message{}, 0, 0, false, copyErr
			}
			if copyID != 0 {
				id := int32(copyID) //nolint:gosec // G115: validated Telegram message id fits int32
				recipientReplyTo = &id
				recipientReplyTrusted = true
			}
		}
	}
	quoteText, quoteEntities, quoteOffset := quote.columns()

	if err = qtx.EnsureUpdateState(ctx, fromID); err != nil {
		return Message{}, 0, 0, false, fmt.Errorf("ensure sender state: %w", err)
	}
	if !withhold {
		if err = qtx.EnsureUpdateState(ctx, toID); err != nil {
			return Message{}, 0, 0, false, fmt.Errorf("ensure recipient state: %w", err)
		}
	}

	if fromID == toID {
		b, err := bumpState(ctx, qtx, fromID)
		if err != nil {
			return Message{}, 0, 0, false, fmt.Errorf("bump self: %w", err)
		}
		if err = qtx.InsertMessage(ctx, db.InsertMessageParams{
			OwnerID: fromID, LocalID: b.LocalID, PeerType: int16(PeerTypeUser), PeerID: fromID, FromID: fromID,
			Message: text, Out: true, RandomID: randomID, PeerLocalID: 0,
			FanoutID: 0, ActionType: 0, ActionUserID: 0, FileID: fileID, ReplyToMsgID: senderReplyTo,
			StickerDocumentID: stickerDocumentID,
			FwdFromID:         nil, FwdDate: pgtype.Timestamptz{}, FwdChannelID: nil, FwdChannelPost: nil,
			ReplyToTrusted: senderReplyTrusted,
			Entities:       entityData,
			QuoteText:      quoteText, QuoteEntities: quoteEntities, QuoteOffset: quoteOffset,
		}); err != nil {
			return Message{}, 0, 0, false, fmt.Errorf("insert self message: %w", err)
		}
		if err = qtx.InsertEvent(ctx, db.InsertEventParams{OwnerID: fromID, Pts: b.Pts, Type: int16(EventNewMessage), LocalID: b.LocalID}); err != nil {
			return Message{}, 0, 0, false, fmt.Errorf("self message event: %w", err)
		}
		if err = qtx.UpsertDialog(ctx, db.UpsertDialogParams{OwnerID: fromID, PeerType: int16(PeerTypeUser), PeerID: fromID, TopMessage: b.LocalID, UnreadCount: 0}); err != nil {
			return Message{}, 0, 0, false, fmt.Errorf("self dialog: %w", err)
		}
		stored, err := qtx.MessageByOwnerLocal(ctx, db.MessageByOwnerLocalParams{OwnerID: fromID, LocalID: b.LocalID})
		if err != nil {
			return Message{}, 0, 0, false, fmt.Errorf("reload self message: %w", err)
		}
		if err = tx.Commit(ctx); err != nil {
			return Message{}, 0, 0, false, fmt.Errorf("commit: %w", err)
		}
		return messageFromRow(stored), int(b.Pts), int(b.Pts), false, nil
	}

	sb, err := bumpState(ctx, qtx, fromID)
	if err != nil {
		return Message{}, 0, 0, false, fmt.Errorf("bump sender: %w", err)
	}
	// A withheld send leaves rb zero: the sender's copy records no mirror and
	// the recipient's pts is reported as 0.
	var rb db.BumpStateRow
	if !withhold {
		if rb, err = bumpState(ctx, qtx, toID); err != nil {
			return Message{}, 0, 0, false, fmt.Errorf("bump recipient: %w", err)
		}
	}

	// Sender outbox copy (dedup token lives here) + recipient inbox copy.
	if err = qtx.InsertMessage(ctx, db.InsertMessageParams{
		OwnerID: fromID, LocalID: sb.LocalID, PeerType: int16(PeerTypeUser), PeerID: toID, FromID: fromID,
		Message: text, Out: true, RandomID: randomID, PeerLocalID: rb.LocalID,
		FanoutID: 0, ActionType: 0, ActionUserID: 0, FileID: fileID, ReplyToMsgID: senderReplyTo,
		StickerDocumentID: stickerDocumentID,
		FwdFromID:         nil, FwdDate: pgtype.Timestamptz{}, FwdChannelID: nil, FwdChannelPost: nil,
		ReplyToTrusted: senderReplyTrusted,
		Entities:       entityData,
		QuoteText:      quoteText, QuoteEntities: quoteEntities, QuoteOffset: quoteOffset,
	}); err != nil {
		return Message{}, 0, 0, false, fmt.Errorf("insert sender message: %w", err)
	}
	if err = qtx.InsertEvent(ctx, db.InsertEventParams{OwnerID: fromID, Pts: sb.Pts, Type: int16(EventNewMessage), LocalID: sb.LocalID}); err != nil {
		return Message{}, 0, 0, false, fmt.Errorf("sender event: %w", err)
	}
	// Sender read their own message (unread +0); recipient gains one unread.
	if err = qtx.UpsertDialog(ctx, db.UpsertDialogParams{OwnerID: fromID, PeerType: int16(PeerTypeUser), PeerID: toID, TopMessage: sb.LocalID, UnreadCount: 0}); err != nil {
		return Message{}, 0, 0, false, fmt.Errorf("sender dialog: %w", err)
	}

	if !withhold {
		recipientQuoteText, recipientQuoteEntities, recipientQuoteOffset := quote.onTrusted(recipientReplyTrusted).columns()
		if err = qtx.InsertMessage(ctx, db.InsertMessageParams{
			OwnerID: toID, LocalID: rb.LocalID, PeerType: int16(PeerTypeUser), PeerID: fromID, FromID: fromID,
			Message: text, Out: false, RandomID: 0, PeerLocalID: sb.LocalID,
			FanoutID: 0, ActionType: 0, ActionUserID: 0, FileID: fileID, ReplyToMsgID: recipientReplyTo,
			StickerDocumentID: stickerDocumentID,
			FwdFromID:         nil, FwdDate: pgtype.Timestamptz{}, FwdChannelID: nil, FwdChannelPost: nil,
			ReplyToTrusted: recipientReplyTrusted,
			Entities:       entityData,
			QuoteText:      recipientQuoteText, QuoteEntities: recipientQuoteEntities, QuoteOffset: recipientQuoteOffset,
		}); err != nil {
			return Message{}, 0, 0, false, fmt.Errorf("insert recipient message: %w", err)
		}
		if err = qtx.InsertEvent(ctx, db.InsertEventParams{OwnerID: toID, Pts: rb.Pts, Type: int16(EventNewMessage), LocalID: rb.LocalID}); err != nil {
			return Message{}, 0, 0, false, fmt.Errorf("recipient event: %w", err)
		}
		if err = qtx.UpsertDialog(ctx, db.UpsertDialogParams{OwnerID: toID, PeerType: int16(PeerTypeUser), PeerID: fromID, TopMessage: rb.LocalID, UnreadCount: 1}); err != nil {
			return Message{}, 0, 0, false, fmt.Errorf("recipient dialog: %w", err)
		}
	}

	stored, err := qtx.MessageByOwnerLocal(ctx, db.MessageByOwnerLocalParams{OwnerID: fromID, LocalID: sb.LocalID})
	if err != nil {
		return Message{}, 0, 0, false, fmt.Errorf("reload sender message: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return Message{}, 0, 0, false, fmt.Errorf("commit: %w", err)
	}
	return messageFromRow(stored), int(sb.Pts), int(rb.Pts), false, nil
}

// SendUserPollMessage atomically stores both copies of a direct-message poll and
// its canonical poll metadata. The sender's random_id and message copies share
// the transaction with the poll, so retries cannot turn a poll into plain text.
// Blocks decide a new poll as they decide SendMessage: a withheld poll stores
// only the sender's copy and perOwner omits the recipient. A reply and its quote
// are decided as SendMessage decides them.
func (s *Store) SendUserPollMessage(ctx context.Context, fromID, toID, randomID int64, text string, draft PollDraft, replyToMsgID int64, quoteRequest QuoteRequest) (sender Message, perOwner map[int64]int, poll Poll, duplicate bool, err error) {
	if fromID <= 0 || toID <= 0 || fromID == toID {
		return Message{}, nil, Poll{}, false, ErrMessageInvalid
	}
	if _, err = normalizePollDraftShape(draft); err != nil {
		return Message{}, nil, Poll{}, false, err
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Message{}, nil, Poll{}, false, fmt.Errorf("begin private poll: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	if err = lockOwners(ctx, tx, fromID, toID); err != nil {
		return Message{}, nil, Poll{}, false, err
	}
	qtx := s.queriesForTx(tx)
	if err = qtx.EnsureUpdateState(ctx, fromID); err != nil {
		return Message{}, nil, Poll{}, false, fmt.Errorf("ensure private poll sender state: %w", err)
	}
	if err = qtx.EnsureUpdateState(ctx, toID); err != nil {
		return Message{}, nil, Poll{}, false, fmt.Errorf("ensure private poll recipient state: %w", err)
	}
	if randomID != 0 {
		existing, lookupErr := messageRowByRandomID(ctx, qtx, fromID, randomID)
		switch {
		case lookupErr == nil:
			if existing.Deleted || !existing.Out || existing.FromID != fromID || PeerType(existing.PeerType) != PeerTypeUser || existing.PeerID != toID {
				return Message{}, nil, Poll{}, false, ErrMessageInvalid
			}
			pollRow, pollErr := qtx.PollByMessage(ctx, db.PollByMessageParams{
				OwnerID: fromID, LocalID: existing.LocalID, PeerType: int16(PeerTypeUser), PeerID: toID,
			})
			if errors.Is(pollErr, pgx.ErrNoRows) {
				return Message{}, nil, Poll{}, false, ErrMessageInvalid
			}
			if pollErr != nil {
				return Message{}, nil, Poll{}, false, fmt.Errorf("private poll retry lookup: %w", pollErr)
			}
			if pollRow.CreatorID != fromID || pollRow.SourceLocalID != existing.LocalID {
				return Message{}, nil, Poll{}, false, ErrMessageInvalid
			}
			poll, err = pollView(ctx, qtx, pollRow, fromID)
			if err != nil {
				return Message{}, nil, Poll{}, false, err
			}
			senderPts, ptsErr := newMessagePts(ctx, qtx, fromID, existing.LocalID)
			if ptsErr != nil {
				return Message{}, nil, Poll{}, false, ptsErr
			}
			recipientPts, ptsErr := mirrorPts(ctx, qtx, s.log, existing, toID)
			if ptsErr != nil {
				return Message{}, nil, Poll{}, false, ptsErr
			}
			if err = tx.Commit(ctx); err != nil {
				return Message{}, nil, Poll{}, false, fmt.Errorf("commit private poll retry: %w", err)
			}
			perOwner = map[int64]int{fromID: senderPts}
			if recipientPts > 0 {
				perOwner[toID] = recipientPts
			}
			return messageFromRow(existing), perOwner, poll, true, nil
		case !errors.Is(lookupErr, pgx.ErrNoRows):
			return Message{}, nil, Poll{}, false, fmt.Errorf("private poll random id lookup: %w", lookupErr)
		}
	}
	target, match, err := dialogReply(ctx, qtx, fromID, PeerTypeUser, toID, replyToMsgID, quoteRequest)
	if err != nil {
		return Message{}, nil, Poll{}, false, err
	}
	quote, err := lockReplyDocuments(ctx, qtx, positiveCustomEmojiDocumentIDs(draft.DescriptionEntities), match)
	if err != nil {
		return Message{}, nil, Poll{}, false, err
	}
	if err = validateLiveUserCustomEmojiDocuments(ctx, qtx, positiveCustomEmojiDocumentIDs(draft.DescriptionEntities)...); err != nil {
		return Message{}, nil, Poll{}, false, err
	}
	withhold, err := withholdDirectSend(ctx, qtx, fromID, toID)
	if err != nil {
		return Message{}, nil, Poll{}, false, err
	}

	var senderReplyTo, recipientReplyTo *int32
	if target != nil {
		id := int32(target.LocalID) //nolint:gosec // G115: validated Telegram message id fits int32
		senderReplyTo = &id
		if !withhold {
			copyID, copyErr := recipientReplyID(ctx, qtx, fromID, toID, *target)
			if copyErr != nil {
				return Message{}, nil, Poll{}, false, copyErr
			}
			if copyID != 0 {
				id := int32(copyID) //nolint:gosec // G115: validated Telegram message id fits int32
				recipientReplyTo = &id
			}
		}
	}

	senderState, err := bumpState(ctx, qtx, fromID)
	if err != nil {
		return Message{}, nil, Poll{}, false, fmt.Errorf("bump private poll sender: %w", err)
	}
	var recipientState db.BumpStateRow
	if !withhold {
		if recipientState, err = bumpState(ctx, qtx, toID); err != nil {
			return Message{}, nil, Poll{}, false, fmt.Errorf("bump private poll recipient: %w", err)
		}
	}
	quoteText, quoteEntities, quoteOffset := quote.columns()
	if err = qtx.InsertMessage(ctx, db.InsertMessageParams{
		OwnerID: fromID, LocalID: senderState.LocalID, PeerType: int16(PeerTypeUser), PeerID: toID,
		FromID: fromID, Message: text, Out: true, RandomID: randomID, PeerLocalID: recipientState.LocalID,
		FanoutID: 0, ActionType: 0, ActionUserID: 0, FileID: 0,
		ReplyToMsgID: senderReplyTo, ReplyToTrusted: senderReplyTo != nil,
		QuoteText: quoteText, QuoteEntities: quoteEntities, QuoteOffset: quoteOffset,
		FwdFromID: nil, FwdDate: pgtype.Timestamptz{}, FwdChannelID: nil, FwdChannelPost: nil,
	}); err != nil {
		return Message{}, nil, Poll{}, false, fmt.Errorf("insert private poll sender copy: %w", err)
	}
	if err = qtx.InsertEvent(ctx, db.InsertEventParams{OwnerID: fromID, Pts: senderState.Pts, Type: int16(EventNewMessage), LocalID: senderState.LocalID}); err != nil {
		return Message{}, nil, Poll{}, false, fmt.Errorf("record private poll event for %d: %w", fromID, err)
	}
	if err = qtx.UpsertDialog(ctx, db.UpsertDialogParams{OwnerID: fromID, PeerType: int16(PeerTypeUser), PeerID: toID, TopMessage: senderState.LocalID, UnreadCount: 0}); err != nil {
		return Message{}, nil, Poll{}, false, fmt.Errorf("upsert private poll sender dialog: %w", err)
	}
	if !withhold {
		recipientQuoteText, recipientQuoteEntities, recipientQuoteOffset := quote.onTrusted(recipientReplyTo != nil).columns()
		if err = qtx.InsertMessage(ctx, db.InsertMessageParams{
			OwnerID: toID, LocalID: recipientState.LocalID, PeerType: int16(PeerTypeUser), PeerID: fromID,
			FromID: fromID, Message: text, Out: false, RandomID: 0, PeerLocalID: senderState.LocalID,
			FanoutID: 0, ActionType: 0, ActionUserID: 0, FileID: 0,
			ReplyToMsgID: recipientReplyTo, ReplyToTrusted: recipientReplyTo != nil,
			QuoteText: recipientQuoteText, QuoteEntities: recipientQuoteEntities, QuoteOffset: recipientQuoteOffset,
			FwdFromID: nil, FwdDate: pgtype.Timestamptz{}, FwdChannelID: nil, FwdChannelPost: nil,
		}); err != nil {
			return Message{}, nil, Poll{}, false, fmt.Errorf("insert private poll recipient copy: %w", err)
		}
		if err = qtx.InsertEvent(ctx, db.InsertEventParams{OwnerID: toID, Pts: recipientState.Pts, Type: int16(EventNewMessage), LocalID: recipientState.LocalID}); err != nil {
			return Message{}, nil, Poll{}, false, fmt.Errorf("record private poll event for %d: %w", toID, err)
		}
		if err = qtx.UpsertDialog(ctx, db.UpsertDialogParams{OwnerID: toID, PeerType: int16(PeerTypeUser), PeerID: fromID, TopMessage: recipientState.LocalID, UnreadCount: 1}); err != nil {
			return Message{}, nil, Poll{}, false, fmt.Errorf("upsert private poll recipient dialog: %w", err)
		}
	}
	senderRow, err := qtx.MessageByOwnerLocal(ctx, db.MessageByOwnerLocalParams{OwnerID: fromID, LocalID: senderState.LocalID})
	if err != nil {
		return Message{}, nil, Poll{}, false, fmt.Errorf("reload private poll sender: %w", err)
	}
	copies := []db.Message{senderRow}
	if !withhold {
		recipientRow, err := qtx.MessageByOwnerLocal(ctx, db.MessageByOwnerLocalParams{OwnerID: toID, LocalID: recipientState.LocalID})
		if err != nil {
			return Message{}, nil, Poll{}, false, fmt.Errorf("reload private poll recipient: %w", err)
		}
		copies = append(copies, recipientRow)
	}
	poll, duplicate, err = createPollForMessageTx(ctx, qtx, fromID, senderRow, copies, draft, s.now(), s.newPollID, false)
	if err != nil {
		return Message{}, nil, Poll{}, false, err
	}
	if duplicate {
		return Message{}, nil, Poll{}, false, ErrPollInvalid
	}
	if err = tx.Commit(ctx); err != nil {
		return Message{}, nil, Poll{}, false, fmt.Errorf("commit private poll: %w", err)
	}
	perOwner = map[int64]int{fromID: int(senderState.Pts)}
	if !withhold {
		perOwner[toID] = int(recipientState.Pts)
	}
	return messageFromRow(senderRow), perOwner, poll, false, nil
}

// SendSavedPollMessage writes a poll in Saved Messages and its poll rows in the
// same transaction. The self-message and poll therefore either both commit or
// neither does.
func (s *Store) SendSavedPollMessage(ctx context.Context, userID, randomID int64, text string, draft PollDraft, replyToMsgID int64, quoteRequest QuoteRequest) (sender Message, pts int, poll Poll, duplicate bool, err error) {
	if userID <= 0 {
		return Message{}, 0, Poll{}, false, ErrMessageInvalid
	}
	if _, err = normalizePollDraftShape(draft); err != nil {
		return Message{}, 0, Poll{}, false, err
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return Message{}, 0, Poll{}, false, fmt.Errorf("begin saved poll: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	if err = lockOwners(ctx, tx, userID); err != nil {
		return Message{}, 0, Poll{}, false, err
	}
	qtx := s.queriesForTx(tx)
	if err := requireLiveUsers(ctx, qtx, ErrUserDeleted, userID); err != nil {
		return Message{}, 0, Poll{}, false, err
	}
	if err = qtx.EnsureUpdateState(ctx, userID); err != nil {
		return Message{}, 0, Poll{}, false, fmt.Errorf("ensure saved poll state: %w", err)
	}
	if randomID != 0 {
		existing, lookupErr := messageRowByRandomID(ctx, qtx, userID, randomID)
		switch {
		case lookupErr == nil:
			if !pollMessageMatches(existing, PollMessageRef{PeerType: PeerTypeUser, PeerID: userID, LocalID: existing.LocalID}) {
				return Message{}, 0, Poll{}, false, ErrMessageInvalid
			}
			poll, _, err = createPollForMessageTx(ctx, qtx, userID, existing, []db.Message{existing}, draft, s.now(), s.newPollID, true)
			if err != nil {
				return Message{}, 0, Poll{}, false, err
			}
			pts, err = newMessagePts(ctx, qtx, userID, existing.LocalID)
			if err != nil {
				return Message{}, 0, Poll{}, false, err
			}
			if err = tx.Commit(ctx); err != nil {
				return Message{}, 0, Poll{}, false, fmt.Errorf("commit duplicate saved poll: %w", err)
			}
			return messageFromRow(existing), pts, poll, true, nil
		case !errors.Is(lookupErr, pgx.ErrNoRows):
			return Message{}, 0, Poll{}, false, fmt.Errorf("saved poll random id lookup: %w", lookupErr)
		}
	}
	target, match, err := dialogReply(ctx, qtx, userID, PeerTypeUser, userID, replyToMsgID, quoteRequest)
	if err != nil {
		return Message{}, 0, Poll{}, false, err
	}
	quote, err := lockReplyDocuments(ctx, qtx, positiveCustomEmojiDocumentIDs(draft.DescriptionEntities), match)
	if err != nil {
		return Message{}, 0, Poll{}, false, err
	}
	if err = validateLiveUserCustomEmojiDocuments(ctx, qtx, positiveCustomEmojiDocumentIDs(draft.DescriptionEntities)...); err != nil {
		return Message{}, 0, Poll{}, false, err
	}
	b, err := bumpState(ctx, qtx, userID)
	if err != nil {
		return Message{}, 0, Poll{}, false, fmt.Errorf("bump saved poll state: %w", err)
	}
	var replyTo *int32
	if target != nil {
		id := int32(target.LocalID) //nolint:gosec // G115: validated Telegram message id fits int32
		replyTo = &id
	}
	quoteText, quoteEntities, quoteOffset := quote.columns()
	if err = qtx.InsertMessage(ctx, db.InsertMessageParams{
		OwnerID: userID, LocalID: b.LocalID, PeerType: int16(PeerTypeUser), PeerID: userID,
		FromID: userID, Message: text, Out: true, RandomID: randomID, PeerLocalID: 0,
		FanoutID: 0, ActionType: 0, ActionUserID: 0, FileID: 0,
		ReplyToMsgID: replyTo, ReplyToTrusted: replyTo != nil,
		QuoteText: quoteText, QuoteEntities: quoteEntities, QuoteOffset: quoteOffset,
		FwdFromID: nil, FwdDate: pgtype.Timestamptz{}, FwdChannelID: nil, FwdChannelPost: nil,
	}); err != nil {
		return Message{}, 0, Poll{}, false, fmt.Errorf("insert saved poll message: %w", err)
	}
	if err = qtx.InsertEvent(ctx, db.InsertEventParams{OwnerID: userID, Pts: b.Pts, Type: int16(EventNewMessage), LocalID: b.LocalID}); err != nil {
		return Message{}, 0, Poll{}, false, fmt.Errorf("saved poll event: %w", err)
	}
	if err = qtx.UpsertDialog(ctx, db.UpsertDialogParams{OwnerID: userID, PeerType: int16(PeerTypeUser), PeerID: userID, TopMessage: b.LocalID, UnreadCount: 0}); err != nil {
		return Message{}, 0, Poll{}, false, fmt.Errorf("saved poll dialog: %w", err)
	}
	row, err := qtx.MessageByOwnerLocal(ctx, db.MessageByOwnerLocalParams{OwnerID: userID, LocalID: b.LocalID})
	if err != nil {
		return Message{}, 0, Poll{}, false, fmt.Errorf("reload saved poll message: %w", err)
	}
	poll, duplicate, err = createPollForMessageTx(ctx, qtx, userID, row, []db.Message{row}, draft, s.now(), s.newPollID, false)
	if err != nil {
		return Message{}, 0, Poll{}, false, err
	}
	if duplicate {
		return Message{}, 0, Poll{}, false, ErrPollInvalid
	}
	if err = tx.Commit(ctx); err != nil {
		return Message{}, 0, Poll{}, false, fmt.Errorf("commit saved poll: %w", err)
	}
	return messageFromRow(row), int(b.Pts), poll, false, nil
}

// History returns owner's messages with peer, newest-first, excluding deleted.
// offsetID > 0 pages strictly older than that local_id (0 = from newest).
func (s *Store) History(ctx context.Context, ownerID int64, peerType PeerType, peerID int64, offsetID, limit int) ([]Message, error) {
	return s.HistoryWithOffset(ctx, ownerID, peerType, peerID, offsetID, 0, limit)
}

// HistoryWithOffset returns an ordinal page from the owner's non-deleted
// messages with peer. offsetID locates the inclusive anchor in the newest-first
// result set, and addOffset shifts the start relative to that position.
func (s *Store) HistoryWithOffset(ctx context.Context, ownerID int64, peerType PeerType, peerID int64, offsetID, addOffset, limit int) ([]Message, error) {
	rows, err := historyPage(ctx, s.q, ownerID, peerType, peerID, offsetID, 0, addOffset, limit)
	if err != nil {
		return nil, fmt.Errorf("history page: %w", err)
	}
	return messagesFromRows(rows), nil
}

// HistoryWithDate returns a newest-first page around offsetDate. Negative addOffset shifts toward newer messages.
func (s *Store) HistoryWithDate(ctx context.Context, ownerID int64, peerType PeerType, peerID int64, offsetDate, addOffset, limit int) ([]Message, error) {
	rows, err := historyPage(ctx, s.q, ownerID, peerType, peerID, 0, offsetDate, addOffset, limit)
	if err != nil {
		return nil, fmt.Errorf("history page by date: %w", err)
	}
	return messagesFromRows(rows), nil
}

func historyPage(ctx context.Context, q Querier, ownerID int64, peerType PeerType, peerID int64, offsetID, offsetDate, addOffset, limit int) ([]db.Message, error) {
	if offsetID < 0 {
		return []db.Message{}, nil
	}
	if offsetID == 0 && offsetDate > 0 {
		if addOffset < 0 {
			rows, err := q.HistoryPageByDateAround(ctx, db.HistoryPageByDateAroundParams{
				OwnerID:    ownerID,
				PeerType:   int16(peerType),
				PeerID:     peerID,
				OffsetDate: int64(offsetDate),
				AddOffset:  int64(addOffset),
				Lim:        int32(limit), //nolint:gosec // limit is a small validated page size
			})
			if err != nil {
				return nil, err
			}
			messages := make([]db.Message, len(rows))
			for i, row := range rows {
				messages[i] = db.Message(row)
			}
			return messages, nil
		}
		return q.HistoryPageByDate(ctx, db.HistoryPageByDateParams{
			OwnerID:    ownerID,
			PeerType:   int16(peerType),
			PeerID:     peerID,
			OffsetDate: int64(offsetDate),
			AddOffset:  int64(addOffset),
			Lim:        int32(limit), //nolint:gosec // limit is a small validated page size
		})
	}
	if offsetID > 0 && addOffset < 0 {
		return q.HistoryPageAround(ctx, db.HistoryPageAroundParams{
			OwnerID:   ownerID,
			PeerType:  int16(peerType),
			PeerID:    peerID,
			OffsetID:  int64(offsetID),
			Lim:       int32(limit), //nolint:gosec // limit is a small validated page size
			AddOffset: int64(addOffset),
		})
	}
	return q.HistoryPage(ctx, db.HistoryPageParams{
		OwnerID:   ownerID,
		PeerType:  int16(peerType),
		PeerID:    peerID,
		OffsetID:  int64(offsetID),
		Lim:       int32(limit), //nolint:gosec // limit is a small validated page size
		AddOffset: int64(addOffset),
	})
}

func messagesFromRows(rows []db.Message) []Message {
	msgs := make([]Message, len(rows))
	for i, r := range rows {
		msgs[i] = messageFromRow(r)
	}
	return msgs
}

// SearchMessages returns the caller's messages in the named peer whose text
// matches query, ordered newest-first (descending local_id), with pagination by
// offsetID. Only non-deleted messages owned by ownerID are returned.
func (s *Store) SearchMessages(ctx context.Context, ownerID int64, peerType PeerType, peerID int64, query string, offsetID, limit int) ([]Message, error) {
	params := db.SearchMessagesParams{
		OwnerID:  ownerID,
		PeerType: int16(peerType),
		PeerID:   peerID,
		Query:    query,
		OffsetID: int64(offsetID),
		Lim:      int32(limit), //nolint:gosec // limit is a small validated page size
	}
	// Initialization writes postings and removes the marker in one transaction,
	// so a concurrent completion leaves either selected search path whole.
	ready, err := s.q.MessageSearchDialogReady(ctx, db.MessageSearchDialogReadyParams{
		OwnerID:  ownerID,
		PeerType: int16(peerType),
		PeerID:   peerID,
	})
	if err != nil {
		return nil, fmt.Errorf("check message search readiness: %w", err)
	}
	var rows []db.Message
	if ready {
		rows, err = s.q.SearchMessagesByPostings(ctx, db.SearchMessagesByPostingsParams{
			OwnerID:  ownerID,
			PeerType: int16(peerType),
			PeerID:   peerID,
			Query:    query,
			OffsetID: int64(offsetID),
			Lim:      int32(limit), //nolint:gosec // limit is a small validated page size
		})
	} else {
		rows, err = s.q.SearchMessages(ctx, params)
	}
	if err != nil {
		return nil, fmt.Errorf("search messages: %w", err)
	}
	msgs := make([]Message, len(rows))
	for i, row := range rows {
		msgs[i] = messageFromRow(row)
	}
	return msgs, nil
}

// SearchFilteredMessages returns the caller-owned rows in one user or chat
// peer that match a shared-media filter. Count and page share a repeatable-read
// snapshot; limit zero is count-only. A chat's membership is checked in that
// snapshot and repeated by both queries so retained copies do not outlive access.
// offsetID and addOffset page the filtered result set; minID and maxID constrain
// the selected page.
func (s *Store) SearchFilteredMessages(
	ctx context.Context,
	ownerID int64,
	peerType PeerType,
	peerID int64,
	query string,
	filter MediaSearchFilter,
	offsetID int64,
	addOffset int64,
	minID int64,
	maxID int64,
	limit int,
) ([]Message, int, error) {
	switch filter {
	case MediaSearchFilterDocument, MediaSearchFilterPhoto, MediaSearchFilterURL,
		MediaSearchFilterVideo, MediaSearchFilterGif, MediaSearchFilterPoll,
		MediaSearchFilterRoundVoice, MediaSearchFilterMusic, MediaSearchFilterPhotoVideo:
	default:
		return nil, 0, fmt.Errorf("unsupported message media search filter %d", filter)
	}
	tx, err := s.beginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("begin filtered message search snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	if peerType == PeerTypeChat {
		member, err := qtx.IsChatMember(ctx, db.IsChatMemberParams{ChatID: peerID, UserID: ownerID})
		if err != nil {
			return nil, 0, fmt.Errorf("check filtered chat search membership: %w", err)
		}
		if !member {
			return nil, 0, ErrNotMember
		}
	}

	params := db.CountFilteredMessagesParams{
		OwnerID:  ownerID,
		PeerType: int16(peerType),
		PeerID:   peerID,
		Filter:   int16(filter),
		Query:    query,
	}
	count, err := qtx.CountFilteredMessages(ctx, params)
	if err != nil {
		return nil, 0, fmt.Errorf("count filtered messages: %w", err)
	}

	var rows []db.Message
	if limit > 0 {
		if offsetID > 0 && addOffset < 0 {
			rows, err = qtx.SearchFilteredMessagesPageAround(ctx, db.SearchFilteredMessagesPageAroundParams{
				OwnerID:   ownerID,
				PeerType:  int16(peerType),
				PeerID:    peerID,
				Filter:    int16(filter),
				Query:     query,
				OffsetID:  offsetID,
				AddOffset: addOffset,
				MinID:     minID,
				MaxID:     maxID,
				Lim:       int32(limit), //nolint:gosec // caller caps this to maxHistoryLimit
			})
		} else {
			rows, err = qtx.SearchFilteredMessagesPage(ctx, db.SearchFilteredMessagesPageParams{
				OwnerID:   ownerID,
				PeerType:  int16(peerType),
				PeerID:    peerID,
				Filter:    int16(filter),
				Query:     query,
				OffsetID:  offsetID,
				AddOffset: addOffset,
				MinID:     minID,
				MaxID:     maxID,
				Lim:       int32(limit), //nolint:gosec // caller caps this to maxHistoryLimit
			})
		}
		if err != nil {
			return nil, 0, fmt.Errorf("page filtered messages: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, 0, fmt.Errorf("commit filtered message search snapshot: %w", err)
	}
	return messagesFromRows(rows), int(count), nil
}

// EditMessage edits the caller's own outgoing message and its mirror on the
// peer's side, bumping both owners' pts with an edit event. Returns the peer id
// and the editor's new pts. ErrMessageInvalid if the message is absent, deleted,
// or not an outgoing message the caller authored, or either account is deleted.
//
// A chat edit updates the copies of live members and returns the chat id.
// The caller must still be a live member of that chat, and ErrChatWriteForbidden
// refuses a member whom the chat's default restrictions stop from sending it.
func (s *Store) EditMessage(ctx context.Context, ownerID, localID int64, text string) (int64, int, error) {
	return s.EditMessageWithEntities(ctx, ownerID, localID, text, nil)
}

// EditMessageWithEntities updates entity metadata on every active copy in the
// same transaction as the text and edit event.
func (s *Store) EditMessageWithEntities(ctx context.Context, ownerID, localID int64, text string, entities []PollDescriptionEntity) (peerID int64, newPts int, err error) {
	entityData, err := EncodeMessageEntities(entities)
	if err != nil {
		return 0, 0, fmt.Errorf("encode message entities: %w", err)
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	// Discover the peer to lock; validated again after the lock (fail closed).
	pre, err := qtx.MessageByOwnerLocal(ctx, db.MessageByOwnerLocalParams{OwnerID: ownerID, LocalID: localID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, ErrMessageInvalid
	}
	if err != nil {
		return 0, 0, fmt.Errorf("load message: %w", err)
	}
	peerID = pre.PeerID
	if PeerType(pre.PeerType) == PeerTypeChat {
		if newPts, err = s.editChatMessage(ctx, tx, qtx, pre, text, entityData, entities); err != nil {
			return 0, 0, err
		}
		if err = tx.Commit(ctx); err != nil {
			return 0, 0, fmt.Errorf("commit: %w", err)
		}
		return peerID, newPts, nil
	}
	if err = lockOwners(ctx, tx, ownerID, peerID); err != nil {
		return 0, 0, err
	}
	if err = requireLiveUsers(ctx, qtx, ErrMessageInvalid, ownerID, peerID); err != nil {
		return 0, 0, err
	}
	msg, err := qtx.MessageByOwnerLocal(ctx, db.MessageByOwnerLocalParams{OwnerID: ownerID, LocalID: localID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, ErrMessageInvalid
	}
	if err != nil {
		return 0, 0, fmt.Errorf("reload message: %w", err)
	}
	if !msg.Out || msg.Deleted {
		return 0, 0, ErrMessageInvalid
	}
	newEmojiDocumentIDs := newPositiveCustomEmojiDocumentIDs(DecodeMessageEntities(msg.Entities), entities)
	if err = lockLiveUserStickerDocuments(ctx, qtx, newEmojiDocumentIDs...); err != nil {
		return 0, 0, err
	}
	if err = validateLiveUserCustomEmojiDocuments(ctx, qtx, newEmojiDocumentIDs...); err != nil {
		return 0, 0, err
	}

	// A send withheld from a recipient who blocked the sender has no mirror
	// (peer_local_id 0), so its edit touches the sender's side alone.
	mirrored := ownerID != peerID && msg.PeerLocalID != 0
	refs := []messageCopyRef{{ownerID: ownerID, localID: localID}}
	if mirrored {
		refs = append(refs, messageCopyRef{ownerID: peerID, localID: msg.PeerLocalID})
	}
	if err = s.lockMessageCopiesForSearchPostings(ctx, qtx, refs); err != nil {
		return 0, 0, err
	}
	if err = qtx.SetEditedTextWithEntities(ctx, db.SetEditedTextWithEntitiesParams{OwnerID: ownerID, LocalID: localID, Message: text, Entities: entityData}); err != nil {
		return 0, 0, fmt.Errorf("edit owner row: %w", err)
	}
	if mirrored {
		if err = qtx.SetEditedTextWithEntities(ctx, db.SetEditedTextWithEntitiesParams{OwnerID: peerID, LocalID: msg.PeerLocalID, Message: text, Entities: entityData}); err != nil {
			return 0, 0, fmt.Errorf("edit mirror row: %w", err)
		}
	}

	ownerPts, err := bumpPtsOnly(ctx, qtx, ownerID)
	if err != nil {
		return 0, 0, fmt.Errorf("bump owner: %w", err)
	}
	if err = qtx.InsertEvent(ctx, db.InsertEventParams{OwnerID: ownerID, Pts: ownerPts, Type: int16(EventEdit), LocalID: localID}); err != nil {
		return 0, 0, fmt.Errorf("owner edit event: %w", err)
	}
	if !mirrored {
		if err = tx.Commit(ctx); err != nil {
			return 0, 0, fmt.Errorf("commit: %w", err)
		}
		return peerID, int(ownerPts), nil
	}
	peerPts, err := bumpPtsOnly(ctx, qtx, peerID)
	if err != nil {
		return 0, 0, fmt.Errorf("bump peer: %w", err)
	}
	if err = qtx.InsertEvent(ctx, db.InsertEventParams{OwnerID: peerID, Pts: peerPts, Type: int16(EventEdit), LocalID: msg.PeerLocalID}); err != nil {
		return 0, 0, fmt.Errorf("peer edit event: %w", err)
	}

	if err = tx.Commit(ctx); err != nil {
		return 0, 0, fmt.Errorf("commit: %w", err)
	}
	return peerID, int(ownerPts), nil
}

// chatCopies loads every per-member copy of the chat message pre belongs to.
//
// A chat-peer row carrying fanout_id = 0 has no fan-out to walk: 0 is the "not a
// chat message" sentinel every 1:1 row carries, so treating it as an id would
// reach the entire 1:1 table. Fail closed rather than query on it.
func chatCopies(ctx context.Context, qtx Querier, pre db.Message) ([]db.Message, error) {
	if pre.FanoutID == 0 {
		return nil, ErrMessageInvalid
	}
	copies, err := qtx.MessagesByFanout(ctx, pre.FanoutID)
	if err != nil {
		return nil, fmt.Errorf("fanout copies: %w", err)
	}
	if len(copies) == 0 {
		return nil, ErrMessageInvalid
	}
	return copies, nil
}

// chatMembers returns the chat's current member set.
//
// Both of the things it feeds depend on it being read inside the transaction with
// the per-owner advisory locks already held, never before them. One is the
// authorization check: editMessage and deleteMessages take no peer — they are
// keyed on (owner_id, local_id) alone — and a removed member keeps their old
// copies, so without it they reach every current member's rows through one of
// them. The other is the filter that keeps the write out of a removed member's
// own rows, whose copies are theirs and frozen from the moment they left.
//
// A membership mutation announces itself with a fan-out that writes a row for the
// affected user, so once every copy owner's lock is held a removal has either
// committed and is visible here, or is blocked behind this transaction. Reading
// the set any earlier reopens exactly the window both uses exist to close.
func chatMembers(ctx context.Context, qtx Querier, chatID int64) (map[int64]bool, error) {
	parts, err := qtx.ChatParticipants(ctx, chatID)
	if err != nil {
		return nil, fmt.Errorf("chat participants: %w", err)
	}
	members := make(map[int64]bool, len(parts))
	for _, p := range parts {
		members[p.UserID] = true
	}
	return members, nil
}

func copyOwners(copies []db.Message) []int64 {
	ids := make([]int64, len(copies))
	for i, c := range copies {
		ids[i] = c.OwnerID
	}
	return ids
}

// liveCopyOwners runs under the copy owners' locks. A retained message or
// membership row alone does not entitle a deleted account to later updates.
func liveCopyOwners(ctx context.Context, qtx Querier, msg db.Message, owners []int64) (map[int64]bool, error) {
	live, err := qtx.LiveUserIDs(ctx, owners)
	if err != nil {
		return nil, fmt.Errorf("load live copy owners: %w", err)
	}
	if PeerType(msg.PeerType) == PeerTypeChat {
		members, err := chatMembers(ctx, qtx, msg.PeerID)
		if err != nil {
			return nil, err
		}
		for id := range members {
			if _, ok := slices.BinarySearch(live, id); !ok {
				delete(members, id)
			}
		}
		return members, nil
	}
	active := make(map[int64]bool, len(live))
	for _, id := range live {
		active[id] = true
	}
	return active, nil
}

type messageCopyRef struct {
	ownerID int64
	localID int64
}

type messageDeleteDialog struct {
	ownerID  int64
	peerType PeerType
	peerID   int64
}

// lockMessageCopiesForSearchPostings acquires every existing message row in
// stable owner/local order, then acquires the complete affected dialog-bucket
// set in the helper's stable bucket order. The initializer uses the same
// message-row-before-bucket order for each chunk, so a writer never holds a
// bucket while waiting for a row the initializer has locked.
func (s *Store) lockMessageCopiesForSearchPostings(ctx context.Context, qtx Querier, refs []messageCopyRef) error {
	// SQLite has one writer and no row or bucket locks, and its ID pairing
	// scans one array per element of the other.
	if s.isSQLite() {
		return nil
	}
	if len(refs) == 0 {
		return nil
	}
	refs = append([]messageCopyRef(nil), refs...)
	slices.SortFunc(refs, func(a, b messageCopyRef) int {
		if a.ownerID < b.ownerID {
			return -1
		}
		if a.ownerID > b.ownerID {
			return 1
		}
		if a.localID < b.localID {
			return -1
		}
		if a.localID > b.localID {
			return 1
		}
		return 0
	})
	refs = slices.CompactFunc(refs, func(a, b messageCopyRef) bool {
		return a.ownerID == b.ownerID && a.localID == b.localID
	})

	ownerIDs := make([]int64, len(refs))
	localIDs := make([]int64, len(refs))
	for i, ref := range refs {
		ownerIDs[i] = ref.ownerID
		localIDs[i] = ref.localID
	}
	locked, err := qtx.LockMessageCopiesForSearchPostings(ctx, db.LockMessageCopiesForSearchPostingsParams{
		OwnerIds: ownerIDs,
		LocalIds: localIDs,
	})
	if err != nil {
		return fmt.Errorf("lock message copies for search postings: %w", err)
	}
	if len(locked) == 0 {
		return nil
	}

	ownerIDs = make([]int64, len(locked))
	peerTypes := make([]int16, len(locked))
	peerIDs := make([]int64, len(locked))
	for i, message := range locked {
		ownerIDs[i] = message.OwnerID
		peerTypes[i] = message.PeerType
		peerIDs[i] = message.PeerID
	}
	if _, err = qtx.LockMessageSearchPostingDialogBuckets(ctx, db.LockMessageSearchPostingDialogBucketsParams{
		OwnerIds:  ownerIDs,
		PeerTypes: peerTypes,
		PeerIds:   peerIDs,
	}); err != nil {
		return fmt.Errorf("lock message search posting buckets: %w", err)
	}
	return nil
}

// lockMessageSearchPostingBucketsForOwners takes the whole fan-out's buckets
// before its first insert so per-row triggers cannot form opposing lock orders.
func lockMessageSearchPostingBucketsForOwners(ctx context.Context, qtx Querier, owners []int64, peerType PeerType, peerID int64) error {
	owners = ascendingUnique(owners)
	if len(owners) == 0 {
		return nil
	}
	peerTypes := make([]int16, len(owners))
	peerIDs := make([]int64, len(owners))
	for i := range owners {
		peerTypes[i] = int16(peerType)
		peerIDs[i] = peerID
	}
	if _, err := qtx.LockMessageSearchPostingDialogBuckets(ctx, db.LockMessageSearchPostingDialogBucketsParams{
		OwnerIds:  owners,
		PeerTypes: peerTypes,
		PeerIds:   peerIDs,
	}); err != nil {
		return fmt.Errorf("lock message search posting buckets: %w", err)
	}
	return nil
}

// lockPollsForDeletedMessageCopies locks every canonical poll referenced by
// the message rows a delete batch will update. One query locks them in id order
// so concurrent batches with different message orders share one lock
// order, and callers must already hold the complete owner-lock set.
func (s *Store) lockPollsForDeletedMessageCopies(ctx context.Context, qtx Querier, refs []messageCopyRef) error {
	if len(refs) == 0 {
		return nil
	}
	// SQLite pairs two json_each scans by position. Bound the nested scan
	// even for whole-chat deletion. Collect every ID before taking any lock.
	batchSize := len(refs)
	if s.isSQLite() {
		batchSize = min(batchSize, 64)
	}
	owners := make([]int64, batchSize)
	localIDs := make([]int64, batchSize)
	var pollIDs []int64
	for batch := range slices.Chunk(refs, batchSize) {
		for i, ref := range batch {
			owners[i] = ref.ownerID
			localIDs[i] = ref.localID
		}
		ids, err := qtx.PollIDsForMessageCopies(ctx, db.PollIDsForMessageCopiesParams{
			OwnerIds: owners[:len(batch)],
			LocalIds: localIDs[:len(batch)],
		})
		if err != nil {
			return fmt.Errorf("load polls for delete batch: %w", err)
		}
		pollIDs = append(pollIDs, ids...)
	}
	if len(pollIDs) == 0 {
		return nil
	}
	slices.Sort(pollIDs)
	// A poll a concurrent final-copy cleanup removed after the reference query
	// returns no row, and the corresponding trigger then has none to lock.
	if _, err := qtx.PollsByIDsForUpdate(ctx, slices.Compact(pollIDs)); err != nil {
		return fmt.Errorf("lock polls for delete batch: %w", err)
	}
	return nil
}

// editChatMessage applies an edit to every per-member copy of a chat message,
// with one edit event and one pts bump per affected owner. Returns the author's
// new pts.
//
// Only live accounts that hold a copy and are still in the chat receive edits.
//
// No chats row lock is taken here, deliberately. The member set is read after the
// per-owner advisory locks, and every copy owner's lock is held by then, which is
// what makes the read authoritative — see chatMembers for why that is as strong
// as the chats row lock here. Leaving the chats row out is what lets
// DeleteMessages accept a batch spanning several chats without breaking the
// one-chats-row-per-transaction rule.
func (s *Store) editChatMessage(ctx context.Context, tx Tx, qtx Querier, pre db.Message, text, entityData string, entities []PollDescriptionEntity) (int, error) {
	copies, err := chatCopies(ctx, qtx, pre)
	if err != nil {
		return 0, err
	}
	// Service messages are server-authored. Their subject's copy still carries
	// out = true, so without this an add/remove/rename announcement would be
	// rewritable in every member's history by whoever triggered it.
	if pre.ActionType != 0 {
		return 0, ErrMessageInvalid
	}
	owners := copyOwners(copies)
	if err = lockOwners(ctx, tx, owners...); err != nil {
		return 0, err
	}
	msg, err := qtx.MessageByOwnerLocal(ctx, db.MessageByOwnerLocalParams{OwnerID: pre.OwnerID, LocalID: pre.LocalID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrMessageInvalid
	}
	if err != nil {
		return 0, fmt.Errorf("reload message: %w", err)
	}
	if !msg.Out || msg.Deleted {
		return 0, ErrMessageInvalid
	}
	newEmojiDocumentIDs := newPositiveCustomEmojiDocumentIDs(DecodeMessageEntities(msg.Entities), entities)
	if err = lockLiveUserStickerDocuments(ctx, qtx, newEmojiDocumentIDs...); err != nil {
		return 0, err
	}
	if err = validateLiveUserCustomEmojiDocuments(ctx, qtx, newEmojiDocumentIDs...); err != nil {
		return 0, err
	}
	members, err := liveCopyOwners(ctx, qtx, msg, owners)
	if err != nil {
		return 0, err
	}
	// The author must still be in the chat. ErrMessageInvalid rather than a
	// distinct error keeps the RPC surface unchanged.
	if !members[pre.OwnerID] {
		return 0, ErrMessageInvalid
	}
	refs := make([]messageCopyRef, 0, len(copies))
	for _, c := range copies {
		if members[c.OwnerID] {
			refs = append(refs, messageCopyRef{ownerID: c.OwnerID, localID: c.LocalID})
		}
	}
	if err = s.lockMessageCopiesForSearchPostings(ctx, qtx, refs); err != nil {
		return 0, err
	}
	// Read after every lock this edit takes, so an edit that had to wait follows
	// the restrictions saved in the meantime.
	if err = checkChatEditRestriction(ctx, qtx, msg); err != nil {
		return 0, err
	}

	var authorPts int64
	for _, c := range copies {
		// A member removed after the send keeps the copy they had. A later edit
		// must not push new text, an event or a pts bump into it: that is content
		// delivered to a non-member, and their row stays as it was when they left.
		if !members[c.OwnerID] {
			continue
		}
		if err = qtx.SetEditedTextWithEntities(ctx, db.SetEditedTextWithEntitiesParams{OwnerID: c.OwnerID, LocalID: c.LocalID, Message: text, Entities: entityData}); err != nil {
			return 0, fmt.Errorf("edit copy %d: %w", c.OwnerID, err)
		}
		pts, e := bumpPtsOnly(ctx, qtx, c.OwnerID)
		if e != nil {
			return 0, fmt.Errorf("bump %d: %w", c.OwnerID, e)
		}
		if e = qtx.InsertEvent(ctx, db.InsertEventParams{OwnerID: c.OwnerID, Pts: pts, Type: int16(EventEdit), LocalID: c.LocalID}); e != nil {
			return 0, fmt.Errorf("edit event %d: %w", c.OwnerID, e)
		}
		if c.OwnerID == pre.OwnerID {
			authorPts = pts
		}
	}
	return int(authorPts), nil
}

// DeleteMessages marks the given owner-local messages deleted, emitting one
// delete event per message per affected owner. It fails closed
// (ErrMessageInvalid, no changes) if any id is absent or already deleted.
// Returns the resulting pts per affected user (owner and peers) for the caller
// to notify.
//
// revoke controls which side of a delete a message has. For a user-peer message
// true soft-deletes the owner row and any live peer's mirror and bumps their
// pts, false deletes only the caller's row and bumps only the caller's pts,
// leaving the peer's row, pts and event log untouched. For a chat message
// false deletes only the caller's copy and bumps only the caller's pts: any
// member may clear any message from their own view, including one they did not
// write, and a caller who has left the chat may clear a retained copy. True
// walks every live current member's copy of the fan-out, so only the author or chat
// creator may take it, a service message may not be deleted at all, and the
// caller must still be a member of every chat the batch touches. A batch may
// span several chats and both peer types; each message behaves per the rule for
// its own peer type.
func (s *Store) DeleteMessages(ctx context.Context, ownerID int64, localIDs []int64, revoke bool) (map[int64]int, error) {
	return s.deleteMessages(ctx, ownerID, localIDs, revoke, nil)
}

// DeleteHistoryResult describes one bounded messages.deleteHistory batch.
type DeleteHistoryResult struct {
	Pts      int
	PtsCount int
	Offset   int
	PerOwner map[int64]int
}

// liveDeleteOwners checks the full batch once under the owner locks. Retained
// copies confer neither permission to delete nor eligibility for updates.
func liveDeleteOwners(ctx context.Context, q Querier, owners []int64, callerID int64, refusal error) (map[int64]bool, error) {
	live, err := liveDeleteOwnerSet(ctx, q, owners)
	if err != nil {
		return nil, err
	}
	if !live[callerID] {
		return nil, refusal
	}
	return live, nil
}

func liveDeleteOwnerSet(ctx context.Context, q Querier, owners []int64) (map[int64]bool, error) {
	ids, err := q.LiveUserIDs(ctx, owners)
	if err != nil {
		return nil, fmt.Errorf("load live delete owners: %w", err)
	}
	live := make(map[int64]bool, len(ids))
	for _, id := range ids {
		live[id] = true
	}
	return live, nil
}

// DeleteHistoryBatch removes at most deleteHistoryBatchSize live messages from
// the caller's history for one user or basic-chat peer. The caller's rows are
// the only selected rows; a private-chat revoke reaches mirror copies only by
// following each selected row's stored peer_local_id.
func (s *Store) DeleteHistoryBatch(
	ctx context.Context,
	ownerID int64,
	peerType PeerType,
	peerID, maxID int64,
	revoke, justClear bool,
) (DeleteHistoryResult, error) {
	if ownerID <= 0 || peerID <= 0 || maxID < 0 || (peerType != PeerTypeUser && peerType != PeerTypeChat) || (peerType == PeerTypeChat && revoke) {
		return DeleteHistoryResult{}, ErrMessageInvalid
	}

	tx, err := s.begin(ctx)
	if err != nil {
		return DeleteHistoryResult{}, fmt.Errorf("begin delete history: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)
	lockIDs := []int64{ownerID}
	if revoke && peerID != ownerID {
		lockIDs = append(lockIDs, peerID)
	}
	if err = lockOwners(ctx, tx, lockIDs...); err != nil {
		return DeleteHistoryResult{}, err
	}
	live, err := liveDeleteOwners(ctx, qtx, lockIDs, ownerID, ErrMessageInvalid)
	if err != nil {
		return DeleteHistoryResult{}, err
	}
	revokeMirror := revoke && peerID != ownerID && live[peerID]

	rows, err := qtx.DeleteHistoryBatch(ctx, db.DeleteHistoryBatchParams{
		OwnerID: ownerID, PeerType: int16(peerType), PeerID: peerID,
		MaxID: maxID, Lim: deleteHistoryBatchSize,
	})
	if err != nil {
		return DeleteHistoryResult{}, fmt.Errorf("select delete history batch: %w", err)
	}
	pollRefs := make([]messageCopyRef, 0, len(rows)*2)
	for _, message := range rows {
		pollRefs = append(pollRefs, messageCopyRef{ownerID: ownerID, localID: message.LocalID})
		if revokeMirror && message.PeerLocalID > 0 {
			pollRefs = append(pollRefs, messageCopyRef{ownerID: message.PeerID, localID: message.PeerLocalID})
		}
	}
	if err = s.lockPollsForDeletedMessageCopies(ctx, qtx, pollRefs); err != nil {
		return DeleteHistoryResult{}, err
	}
	if err = s.lockMessageCopiesForSearchPostings(ctx, qtx, pollRefs); err != nil {
		return DeleteHistoryResult{}, err
	}

	perOwner := make(map[int64]int)
	ptsCount := 0
	refresh := make(map[messageDeleteDialog]struct{})
	if justClear {
		refresh[messageDeleteDialog{ownerID: ownerID, peerType: peerType, peerID: peerID}] = struct{}{}
	}
	if revokeMirror {
		refresh[messageDeleteDialog{ownerID: peerID, peerType: PeerTypeUser, peerID: ownerID}] = struct{}{}
	}
	for _, message := range rows {
		ownerPts, changed, deleteErr := markMessageCopyDeleted(ctx, qtx, ownerID, message.LocalID)
		if deleteErr != nil {
			return DeleteHistoryResult{}, fmt.Errorf("delete history row %d: %w", message.LocalID, deleteErr)
		}
		if !changed {
			continue
		}
		perOwner[ownerID] = ownerPts
		ptsCount++

		if !revokeMirror || message.PeerLocalID == 0 {
			continue
		}
		peerPts, peerChanged, deleteErr := markMessageCopyDeleted(ctx, qtx, message.PeerID, message.PeerLocalID)
		if deleteErr != nil {
			return DeleteHistoryResult{}, fmt.Errorf("delete history mirror %d:%d: %w", message.PeerID, message.PeerLocalID, deleteErr)
		}
		if peerChanged {
			perOwner[message.PeerID] = peerPts
			refresh[messageDeleteDialog{ownerID: message.PeerID, peerType: PeerTypeUser, peerID: ownerID}] = struct{}{}
		}
	}

	if !justClear {
		if err = qtx.DeleteDialogForPeer(ctx, db.DeleteDialogForPeerParams{
			OwnerID: ownerID, PeerType: int16(peerType), PeerID: peerID,
		}); err != nil {
			return DeleteHistoryResult{}, fmt.Errorf("delete caller dialog: %w", err)
		}
	}
	if err = refreshDialogSummariesAfterDelete(ctx, qtx, refresh); err != nil {
		return DeleteHistoryResult{}, err
	}
	remaining, err := qtx.DeleteHistoryRemaining(ctx, db.DeleteHistoryRemainingParams{
		OwnerID: ownerID, PeerType: int16(peerType), PeerID: peerID, MaxID: maxID,
	})
	if err != nil {
		return DeleteHistoryResult{}, fmt.Errorf("count remaining history: %w", err)
	}
	state, err := qtx.GetState(ctx, ownerID)
	if err != nil {
		return DeleteHistoryResult{}, fmt.Errorf("load caller pts: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return DeleteHistoryResult{}, fmt.Errorf("commit delete history: %w", err)
	}
	return DeleteHistoryResult{
		Pts: int(state.Pts), PtsCount: ptsCount, Offset: int(remaining), PerOwner: perOwner,
	}, nil
}

func refreshDialogSummariesAfterDelete(ctx context.Context, qtx Querier, keys map[messageDeleteDialog]struct{}) error {
	dialogs := make([]messageDeleteDialog, 0, len(keys))
	for key := range keys {
		dialogs = append(dialogs, key)
	}
	slices.SortFunc(dialogs, func(a, b messageDeleteDialog) int {
		if a.ownerID != b.ownerID {
			if a.ownerID < b.ownerID {
				return -1
			}
			return 1
		}
		if a.peerType != b.peerType {
			if a.peerType < b.peerType {
				return -1
			}
			return 1
		}
		if a.peerID < b.peerID {
			return -1
		}
		if a.peerID > b.peerID {
			return 1
		}
		return 0
	})
	for _, dialog := range dialogs {
		if err := qtx.RefreshDialogSummaryAfterDelete(ctx, db.RefreshDialogSummaryAfterDeleteParams{
			OwnerID: dialog.ownerID, PeerType: int16(dialog.peerType), PeerID: dialog.peerID,
		}); err != nil {
			return fmt.Errorf("refresh dialog summary %d/%d/%d: %w", dialog.ownerID, dialog.peerType, dialog.peerID, err)
		}
	}
	return nil
}

func markMessageCopyDeleted(ctx context.Context, qtx Querier, ownerID, localID int64) (int, bool, error) {
	return deleteMessageCopy(ctx, qtx, ownerID, localID, true)
}

// Expiry cleans up retained copies even when the owner no longer receives updates.
func deleteMessageCopy(ctx context.Context, qtx Querier, ownerID, localID int64, deliver bool) (int, bool, error) {
	changed, err := qtx.SetDeleted(ctx, db.SetDeletedParams{OwnerID: ownerID, LocalID: localID})
	if err != nil {
		return 0, false, fmt.Errorf("set deleted: %w", err)
	}
	if changed == 0 || !deliver {
		return 0, changed != 0, nil
	}
	pts, err := bumpPtsOnly(ctx, qtx, ownerID)
	if err != nil {
		return 0, false, fmt.Errorf("bump pts: %w", err)
	}
	if err = qtx.InsertEvent(ctx, db.InsertEventParams{
		OwnerID: ownerID, Pts: pts, Type: int16(EventDelete), LocalID: localID,
	}); err != nil {
		return 0, false, fmt.Errorf("insert delete event: %w", err)
	}
	return int(pts), true, nil
}

// deleteMessages is the shared resolution and mutation path for live deletes
// and the disposable verification seams. A live caller passes nil: it takes no
// extra lock and writes no erasure-ledger table.
type messageDeleteCaptureHook func(context.Context, Querier, []messageCopyRef) (MessageDeleteReceiptCaptureReference, error)

func (s *Store) deleteMessages(ctx context.Context, ownerID int64, localIDs []int64, revoke bool, capture messageDeleteCaptureHook) (map[int64]int, error) {
	return s.deleteMessagesWithReceipt(ctx, ownerID, localIDs, revoke, capture, nil)
}

func (s *Store) deleteMessagesWithReceipt(
	ctx context.Context,
	ownerID int64,
	localIDs []int64,
	revoke bool,
	capture messageDeleteCaptureHook,
	receipt *messageDeleteReceiptAttempt,
) (map[int64]int, error) {
	if len(localIDs) == 0 && receipt == nil {
		return map[int64]int{}, nil
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)
	if receipt != nil && s.messageDeleteReceiptBeforeResolutionHook != nil {
		if err := s.messageDeleteReceiptBeforeResolutionHook(); err != nil {
			return nil, err
		}
	}

	// Load every target first; a missing id fails the whole batch (fail closed).
	// Whether a target is already deleted is deliberately NOT decided here: this
	// read is taken before lockOwners, so it is a snapshot a concurrent delete
	// can overtake. The SetDeleted write below is the authority — its
	// AND NOT deleted predicate and row count decide, under the same
	// serialisation as the write, whether the row was already gone.
	msgs := make([]db.Message, 0, len(localIDs))
	owners := map[int64]bool{ownerID: true}
	chats := map[int64]bool{}
	fanouts := map[int64][]db.Message{}
	for _, id := range localIDs {
		m, e := qtx.MessageByOwnerLocal(ctx, db.MessageByOwnerLocalParams{OwnerID: ownerID, LocalID: id})
		if errors.Is(e, pgx.ErrNoRows) {
			return nil, ErrMessageInvalid
		}
		if e != nil {
			return nil, fmt.Errorf("load message %d: %w", id, e)
		}
		msgs = append(msgs, m)
		if PeerType(m.PeerType) == PeerTypeChat {
			if !revoke {
				// Self-only: the caller clears their own copy. No author check —
				// the write below touches only this row — and no membership
				// requirement, since a removed member keeps their retained copies
				// and may clear them. The service-message guard stays: an
				// announcement is server-authored and no member may destroy it,
				// even from their own view.
				if m.ActionType != 0 {
					return nil, ErrMessageInvalid
				}
				continue
			}
			// Service messages never, exactly as an edit. A revoke delete walks
			// the same copy set an edit does, so without this a member deletes any
			// message she holds a copy of out of every other member's history, and
			// the edit path's service-message guard buys nothing — the announcement
			// she cannot rewrite she can destroy.
			if m.ActionType != 0 {
				return nil, ErrMessageInvalid
			}
			// The creator may moderate an inbound copy. The creator column is
			// immutable, so this read does not need the chat row lock that the send
			// and membership paths take; the current member check below remains the
			// authoritative decision for whether the caller may act.
			if !m.Out {
				chat, e2 := qtx.ChatByID(ctx, m.PeerID)
				switch {
				case errors.Is(e2, pgx.ErrNoRows):
					return nil, ErrMessageInvalid
				case e2 != nil:
					return nil, fmt.Errorf("load chat %d: %w", m.PeerID, e2)
				case chat.CreatorID != ownerID:
					return nil, ErrMessageInvalid
				}
			}
			copies, e2 := chatCopies(ctx, qtx, m)
			if e2 != nil {
				return nil, e2
			}
			fanouts[m.FanoutID] = copies
			for _, c := range copies {
				owners[c.OwnerID] = true
			}
			chats[m.PeerID] = true
			continue
		}
		owners[m.PeerID] = true
	}

	// Test hook: fires after the fan-out copies are read (the snapshot the walk
	// will act on) and before the per-owner locks are taken. That is the window
	// a concurrent self-delete commits in while the walk is blocked on an owner
	// lock — the overlap the walk's already-deleted check has to survive.
	if s.deleteWalkHook != nil {
		s.deleteWalkHook()
	}

	lockIDs := make([]int64, 0, len(owners))
	for id := range owners {
		lockIDs = append(lockIDs, id)
	}
	if err = lockOwners(ctx, tx, lockIDs...); err != nil {
		return nil, err
	}
	live, err := liveDeleteOwners(ctx, qtx, lockIDs, ownerID, ErrMessageInvalid)
	if err != nil {
		return nil, err
	}
	if receipt != nil {
		lookup, lookupErr := lookupMessageDeleteReceipt(ctx, qtx, receipt.identity, receipt.request)
		if lookupErr != nil {
			return nil, lookupErr
		}
		if lookup.Outcome != MessageDeleteReceiptLookupMissing {
			receipt.lookup = lookup
			return nil, errMessageDeleteReceiptResolved
		}
		if s.messageDeleteReceiptAfterLockedMissHook != nil {
			s.messageDeleteReceiptAfterLockedMissHook()
		}
		// Capacity refusal applies only to an operation that would otherwise
		// reach receipt admission. Recheck targets whose SetDeleted result is
		// fail-closed while the full owner lock set is held; resolution happened
		// before those locks, so a concurrent delete may already have committed.
		// A revoke chat walk intentionally differs: an already-cleared member
		// copy is skipped while the remaining current copies are still revoked.
		for _, msg := range msgs {
			if PeerType(msg.PeerType) == PeerTypeChat && revoke {
				continue
			}
			current, currentErr := qtx.MessageByOwnerLocal(ctx, db.MessageByOwnerLocalParams{OwnerID: ownerID, LocalID: msg.LocalID})
			switch {
			case errors.Is(currentErr, pgx.ErrNoRows):
				return nil, ErrMessageInvalid
			case currentErr != nil:
				return nil, fmt.Errorf("revalidate message %d: %w", msg.LocalID, currentErr)
			case current.Deleted:
				return nil, ErrMessageInvalid
			}
		}
	}
	members := make(map[int64]map[int64]bool, len(chats))
	for chatID := range chats {
		set, e := chatMembers(ctx, qtx, chatID)
		if e != nil {
			return nil, e
		}
		if !set[ownerID] {
			return nil, ErrMessageInvalid
		}
		for id := range set {
			if !live[id] {
				delete(set, id)
			}
		}
		members[chatID] = set
	}
	if receipt != nil {
		seen := make(map[int64]struct{}, len(msgs))
		for _, msg := range msgs {
			if _, duplicate := seen[msg.LocalID]; duplicate &&
				(PeerType(msg.PeerType) != PeerTypeChat || !revoke) {
				return nil, ErrMessageInvalid
			}
			seen[msg.LocalID] = struct{}{}
		}
		count, countErr := qtx.MessageDeleteReceiptOwnerCount(ctx, ownerID)
		if countErr != nil {
			return nil, fmt.Errorf("count message delete receipts: %w", countErr)
		}
		if count >= messageDeleteReceiptOwnerCapacity {
			if _, err = qtx.IncrementMessageDeleteCapacityRefusal(ctx, ownerID); err != nil {
				return nil, fmt.Errorf("increment message delete capacity refusal: %w", err)
			}
			if err = tx.Commit(ctx); err != nil {
				return nil, fmt.Errorf("commit capacity refusal: %w", err)
			}
			return nil, ErrMessageDeleteReceiptCapacityExceeded
		}
	}

	// Take all canonical poll locks only after the complete owner set is held,
	// and before the first message update can fire per-copy cleanup triggers.
	// This extends the existing owner-lock order with a stable poll-ID order for
	// batches that contain copies of multiple polls.
	pollRefs := make([]messageCopyRef, 0, len(msgs))
	for _, m := range msgs {
		if PeerType(m.PeerType) == PeerTypeChat {
			copies := fanouts[m.FanoutID]
			if len(copies) == 0 {
				pollRefs = append(pollRefs, messageCopyRef{ownerID: ownerID, localID: m.LocalID})
				continue
			}
			for _, c := range copies {
				if members[m.PeerID][c.OwnerID] {
					pollRefs = append(pollRefs, messageCopyRef{ownerID: c.OwnerID, localID: c.LocalID})
				}
			}
			continue
		}
		pollRefs = append(pollRefs, messageCopyRef{ownerID: ownerID, localID: m.LocalID})
		if revoke && m.PeerID != ownerID && live[m.PeerID] {
			pollRefs = append(pollRefs, messageCopyRef{ownerID: m.PeerID, localID: m.PeerLocalID})
		}
	}
	if err = s.lockPollsForDeletedMessageCopies(ctx, qtx, pollRefs); err != nil {
		return nil, err
	}
	if err = s.lockMessageCopiesForSearchPostings(ctx, qtx, pollRefs); err != nil {
		return nil, err
	}

	perOwner := map[int64]int{}
	var changedCopies []messageCopyRef
	refreshDialogs := make(map[messageDeleteDialog]struct{})
	for _, m := range msgs {
		if PeerType(m.PeerType) == PeerTypeChat {
			if len(fanouts[m.FanoutID]) == 0 {
				// Self-only target: delete the caller's copy and nothing else.
				// The membership read above never ran for it, and no other
				// owner's row, pts or event log is touched. The write's row count
				// is the authority on whether the copy was already gone: a
				// concurrent self-delete that committed while this call waited on
				// the owner lock changes zero rows, and the batch fails closed
				// exactly as an unknown id would.
				pts, changed, e := markMessageCopyDeleted(ctx, qtx, ownerID, m.LocalID)
				if e != nil {
					return nil, fmt.Errorf("delete own copy: %w", e)
				}
				if !changed {
					return nil, ErrMessageInvalid
				}
				refreshDialogs[messageDeleteDialog{ownerID: ownerID, peerType: PeerTypeChat, peerID: m.PeerID}] = struct{}{}
				if capture != nil {
					changedCopies = append(changedCopies, messageCopyRef{ownerID: ownerID, localID: m.LocalID})
				}
				if s.deleteCopyHook != nil {
					s.deleteCopyHook(ownerID, m.LocalID)
				}
				perOwner[ownerID] = pts
				continue
			}
			for _, c := range fanouts[m.FanoutID] {
				// Same rule as an edit: a member removed after the send keeps
				// their copy, so the delete and its event stop at the current
				// member set rather than reaching into rows that are theirs.
				if !members[m.PeerID][c.OwnerID] {
					continue
				}
				// The write is the authority on whether the copy was already
				// cleared: a self-delete that committed while this walk waited on
				// the owner's lock changes zero rows, and the walk skips it rather
				// than bumping the owner's pts a second time or emitting a second
				// event for a row that is already gone from their view.
				pts, changed, e := markMessageCopyDeleted(ctx, qtx, c.OwnerID, c.LocalID)
				if e != nil {
					return nil, fmt.Errorf("delete copy %d: %w", c.OwnerID, e)
				}
				if !changed {
					continue
				}
				refreshDialogs[messageDeleteDialog{ownerID: c.OwnerID, peerType: PeerTypeChat, peerID: m.PeerID}] = struct{}{}
				if capture != nil {
					changedCopies = append(changedCopies, messageCopyRef{ownerID: c.OwnerID, localID: c.LocalID})
				}
				perOwner[c.OwnerID] = pts
			}
			continue
		}
		// The caller's own row is the named target: the write's row count is the
		// authority on whether it was already deleted, and zero rows fails the
		// batch closed rather than bumping the owner's pts for a gone row.
		ownerPts, changed, e := markMessageCopyDeleted(ctx, qtx, ownerID, m.LocalID)
		if e != nil {
			return nil, fmt.Errorf("delete owner row: %w", e)
		}
		if !changed {
			return nil, ErrMessageInvalid
		}
		refreshDialogs[messageDeleteDialog{ownerID: ownerID, peerType: PeerType(m.PeerType), peerID: m.PeerID}] = struct{}{}
		if capture != nil {
			changedCopies = append(changedCopies, messageCopyRef{ownerID: ownerID, localID: m.LocalID})
		}
		perOwner[ownerID] = ownerPts
		if !revoke || m.PeerID == ownerID || !live[m.PeerID] {
			continue
		}
		// The mirror is the peer's own copy. If the peer already cleared it with
		// a self-delete that committed while this revoke waited on their lock, the
		// write changes zero rows and the peer's pts and event log stay put — no
		// second bump or event for a row that is already gone.
		peerPts, peerChanged, e := markMessageCopyDeleted(ctx, qtx, m.PeerID, m.PeerLocalID)
		if e != nil {
			return nil, fmt.Errorf("delete mirror row: %w", e)
		}
		if !peerChanged {
			continue
		}
		refreshDialogs[messageDeleteDialog{ownerID: m.PeerID, peerType: PeerTypeUser, peerID: ownerID}] = struct{}{}
		if capture != nil {
			changedCopies = append(changedCopies, messageCopyRef{ownerID: m.PeerID, localID: m.PeerLocalID})
		}
		perOwner[m.PeerID] = peerPts
	}
	if err = refreshDialogSummariesAfterDelete(ctx, qtx, refreshDialogs); err != nil {
		return nil, err
	}

	// The verification seam allocates its transactional stream position here,
	// after the owner and poll locks, as the final contended lock before commit.
	// Live DeleteMessages calls never install this hook.
	if capture != nil && len(changedCopies) > 0 {
		captureReference, captureErr := capture(ctx, qtx, changedCopies)
		if captureErr != nil {
			return nil, fmt.Errorf("capture changed message copies: %w", captureErr)
		}
		if receipt != nil {
			result, resultErr := receipt.committedResult(perOwner[ownerID], len(localIDs), "pending", &captureReference)
			if resultErr != nil {
				return nil, resultErr
			}
			if _, err = qtx.InsertMessageDeletePendingReceipt(ctx, db.InsertMessageDeletePendingReceiptParams{
				OwnerID: ownerID, AuthKeyID: receipt.identity.AuthKeyID[:],
				SessionID: receipt.identity.SessionID, MsgID: receipt.identity.MsgID,
				Method: receipt.request.Method, IDSpace: receipt.request.IDSpace,
				Revoke: receipt.request.Revoke, TargetIds: receipt.normalizedTargets,
				Pts: result.Pts, PtsCount: result.PtsCount, ReceiptKey: result.ReceiptKey[:],
				OperationKey: captureReference.OperationKey[:], Epoch: &captureReference.Epoch,
				StreamID: captureReference.StreamID[:], Position: &captureReference.Position,
			}); err != nil {
				return nil, fmt.Errorf("insert pending message delete receipt: %w", err)
			}
			receipt.lookup = MessageDeleteReceiptLookup{
				Outcome: MessageDeleteReceiptLookupFoundLocalCommittedResult, Result: result,
			}
		}
	} else if receipt != nil {
		result, resultErr := receipt.committedResult(perOwner[ownerID], len(localIDs), "local_no_change", nil)
		if resultErr != nil {
			return nil, resultErr
		}
		if _, err = qtx.InsertMessageDeleteNoChangeReceipt(ctx, db.InsertMessageDeleteNoChangeReceiptParams{
			OwnerID: ownerID, AuthKeyID: receipt.identity.AuthKeyID[:],
			SessionID: receipt.identity.SessionID, MsgID: receipt.identity.MsgID,
			Method: receipt.request.Method, IDSpace: receipt.request.IDSpace,
			Revoke: receipt.request.Revoke, TargetIds: receipt.normalizedTargets,
			Pts: result.Pts, PtsCount: result.PtsCount, ReceiptKey: result.ReceiptKey[:],
		}); err != nil {
			return nil, fmt.Errorf("insert no-change message delete receipt: %w", err)
		}
		receipt.lookup = MessageDeleteReceiptLookup{
			Outcome: MessageDeleteReceiptLookupFoundLocalCommittedResult, Result: result,
		}
	}

	if err = tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return perOwner, nil
}

// mirrorPts returns the recipient's pts for the stored counterpart of a deduped
// 1:1 send: the pts toID's inbox copy occupies.
//
// The dedup key is (sender, random_id) with no destination in it, so a sender
// reusing one random_id across peers arrives here holding a row that is not this
// send's pair at all. That row has no counterpart on toID's side to name a pts
// from, and the recipient reports its current pts exactly as it did before —
// nothing this function can return reaches a client today, since only the
// sender's value is answered to a caller on the dedup path. That is a property
// of the callers, not of this branch, and a comment is the only thing holding
// it: the record is what keeps the branch observable if a caller ever starts
// reading the value.
//
// A send withheld from a recipient who blocked the sender is this send's own
// row with no counterpart by design; it reports 0, the same "no recipient
// copy" answer the original withheld send gave.
func mirrorPts(ctx context.Context, q Querier, log *slog.Logger, existing db.Message, toID int64) (int, error) {
	if PeerType(existing.PeerType) == PeerTypeUser && existing.OwnerID == toID && existing.PeerID == toID {
		return newMessagePts(ctx, q, existing.OwnerID, existing.LocalID)
	}
	if PeerType(existing.PeerType) == PeerTypeUser && existing.Out && existing.PeerID == toID && existing.PeerLocalID == 0 {
		return 0, nil
	}
	if PeerType(existing.PeerType) != PeerTypeUser || existing.PeerID != toID || existing.PeerLocalID == 0 {
		st, err := q.GetState(ctx, toID)
		if err != nil {
			return 0, fmt.Errorf("recipient state: %w", err)
		}
		log.Warn("dedup pts fallback",
			"path", "1:1 mirror",
			"from_id", existing.OwnerID,
			"to_id", toID,
			"random_id", existing.RandomID,
			"stored_local_id", existing.LocalID,
			"stored_peer_type", existing.PeerType,
			"stored_peer_id", existing.PeerID,
		)
		return int(st.Pts), nil
	}
	return newMessagePts(ctx, q, toID, existing.PeerLocalID)
}

// currentPts returns both owners' current pts without advancing them.
func currentPts(ctx context.Context, q Querier, aID, bID int64) (int, int, error) {
	as, err := q.GetState(ctx, aID)
	if err != nil {
		return 0, 0, fmt.Errorf("state a: %w", err)
	}
	bs, err := q.GetState(ctx, bID)
	if err != nil {
		return 0, 0, fmt.Errorf("state b: %w", err)
	}
	return int(as.Pts), int(bs.Pts), nil
}

// lockOwners takes per-owner advisory locks in ascending id order (deadlock-free)
// so concurrent sends touching the same two owners serialize.
//
// The argument space is user ids only. Never pass a chat id: advisory locks are
// one flat int64 space, so chat 7 and user 7 would falsely serialize against each
// other. Chat send and membership paths take their chats row lock before these;
// channel admission paths take their channel-specific locks before them. Other
// call sites document their own lock order.
func lockOwners(ctx context.Context, tx Tx, ids ...int64) error {
	return lockOwnersWith(lockerForTransaction(tx), ctx, tx, ids...)
}

func lockOwnersWith(locker Locker, ctx context.Context, tx Tx, ids ...int64) error {
	for _, id := range ascendingUnique(ids) {
		if err := locker.XactLock(ctx, tx, id); err != nil {
			return fmt.Errorf("advisory lock %d: %w", id, err)
		}
	}
	return nil
}

// ascendingUnique sorts ids ascending and drops duplicates. Every lock helper
// takes its locks in this order: two transactions reaching for the same pair
// then queue behind each other on the lower id instead of each holding one and
// waiting for the other.
func ascendingUnique(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	out := slices.Clone(ids)
	slices.Sort(out)
	return slices.Compact(out)
}

// ForwardSource describes one message to forward, resolved from its source.
type ForwardSource struct {
	// FromID is the original author.
	FromID int64
	// Date is the original message date.
	Date time.Time
	// Text is the message body.
	Text string
	// ChannelID is non-zero when the source is a channel post.
	ChannelID int64
	// ChannelPost is the local_id of the channel post when the source is a channel.
	ChannelPost int32
	// PostAuthor is the stored signature on a broadcast channel post, if any.
	PostAuthor *string
	// FileID is the file attached to the source message; 0 = no media.
	FileID int64
	// StickerDocumentID is a separate built-in catalogue identity; 0 = no sticker.
	StickerDocumentID int64
	// GroupedID is the source's album id; 0 = not part of an album.
	GroupedID int64
	// SourceID is the id the caller named the source by.
	SourceID int64
}

// resolvedForwardSource is a source as a forward may write it: a channel source
// as its locked row reads, any other as the caller resolved it from its own
// copy, which no lock here covers. Only lockChannelForwardSources makes one.
type resolvedForwardSource struct{ source ForwardSource }

// ForwardedMessage is one forwarded message returned by ForwardMessages, carrying
// the stored row and the pts at which it was inserted for the caller.
type ForwardedMessage struct {
	Message      Message
	Pts          int
	RecipientPts int
	Duplicate    bool
}

// ForwardMessages forwards one or more messages owned by userID to a destination.
// The destination is a 1:1 peer (peerType=PeerTypeUser) or a chat (peerType=PeerTypeChat).
// The sender as its own 1:1 peer is Saved Messages: each source stores one copy.
// Each forwarded message is a new message row with FwdFrom populated. Sources
// that share an album stay an album under a grouped id of their own.
// Returns the per-owner pts for each affected user and a slice of sent IDs.
//
// Ownership: the caller must own every user/chat source (be its sender or a
// recipient/recipient-member). Channel sources require a current unbanned
// participant row and a live, non-service post. Missing sources return
// ErrMessageInvalid; channel metadata and file identity come from the locked
// source rows rather than the handler snapshot.
//
// Dedup: a repeated random_id (per sender, per destination peer) returns the
// previously created forwarded message id without re-inserting.
//
// Blocks decide a 1:1 forward as they decide SendMessage, once for the batch
// at its first new message: ErrYouBlockedUser rejects the whole batch, and a
// withheld batch writes only the sender's copies and leaves the recipient out
// of perOwner. A batch of only resends returns the stored answers.
func (s *Store) ForwardMessages(ctx context.Context, fromID int64, destPeerType PeerType, destPeerID int64, sources []ForwardSource, randomIDs []int64) (map[int64]int, []ForwardedMessage, error) {
	if len(sources) == 0 || len(randomIDs) != len(sources) {
		return nil, nil, ErrMessageInvalid
	}
	for _, src := range sources {
		if src.StickerDocumentID != 0 && src.FileID != 0 {
			return nil, nil, ErrMessageInvalid
		}
	}

	tx, err := s.begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	// Collect all owners to lock: fromID + destPeerID (for 1:1) or chat members.
	var lockIDs []int64
	lockIDs = append(lockIDs, fromID)
	if destPeerType == PeerTypeUser {
		lockIDs = append(lockIDs, destPeerID)
	}

	// For chat destinations, we need the member set.
	var chatOwnerIDs []int64
	var chatDefaultBannedRights []string
	var chatCreatorID int64
	if destPeerType == PeerTypeChat {
		// Lock the chat row first.
		chat, lockErr := qtx.ChatByIDForUpdate(ctx, destPeerID)
		if errors.Is(lockErr, pgx.ErrNoRows) {
			return nil, nil, ErrNotMember
		} else if lockErr != nil {
			return nil, nil, fmt.Errorf("lock chat: %w", lockErr)
		}
		chatDefaultBannedRights = chat.DefaultBannedRights
		chatCreatorID = chat.CreatorID
		// Check sender membership.
		member, e := qtx.IsChatMember(ctx, db.IsChatMemberParams{ChatID: destPeerID, UserID: fromID})
		if e != nil {
			return nil, nil, fmt.Errorf("is chat member: %w", e)
		}
		if !member {
			return nil, nil, ErrNotMember
		}
		parts, e := qtx.ChatParticipants(ctx, destPeerID)
		if e != nil {
			return nil, nil, fmt.Errorf("chat participants: %w", e)
		}
		chatOwnerIDs = make([]int64, 0, len(parts))
		for _, p := range parts {
			chatOwnerIDs = append(chatOwnerIDs, p.UserID)
			lockIDs = append(lockIDs, p.UserID)
		}
	}

	if err = lockOwners(ctx, tx, lockIDs...); err != nil {
		return nil, nil, err
	}
	if destPeerType == PeerTypeChat {
		chatOwnerIDs, err = liveChatOwners(ctx, qtx, chatOwnerIDs, fromID)
		if err != nil {
			return nil, nil, err
		}
	}
	resolved, err := lockChannelForwardSources(ctx, qtx, fromID, sources)
	if err != nil {
		return nil, nil, err
	}
	// Rows already held under this batch's random_ids, read under the sender's
	// owner lock and before the albums, which count only new items.
	held := make(map[int64]db.Message)
	for _, randomID := range randomIDs {
		if randomID == 0 {
			continue
		}
		row, e := messageRowByRandomID(ctx, qtx, fromID, randomID)
		switch {
		case e == nil:
			held[randomID] = row
		case !errors.Is(e, pgx.ErrNoRows):
			return nil, nil, fmt.Errorf("random_id lookup: %w", e)
		}
	}
	// After the channel snapshot, which is what names a channel source's album.
	albumIDs, err := forwardAlbumIDs(resolved, randomIDs, held)
	if err != nil {
		return nil, nil, err
	}
	stickerDocumentIDs := make([]int64, 0, len(resolved))
	for _, r := range resolved {
		if r.source.StickerDocumentID > 0 {
			stickerDocumentIDs = append(stickerDocumentIDs, r.source.StickerDocumentID)
		}
	}
	if err = lockLiveUserStickerDocuments(ctx, qtx, stickerDocumentIDs...); err != nil {
		return nil, nil, err
	}

	// Every source's file is locked here, before the first insert, rather than
	// per source inside the loop: one batch is one ascending pass, which a
	// per-source lock would break into an order the caller chose. The liveness
	// read the caller did on the source messages happened in another
	// transaction and decides nothing — this is what the forward is predicated
	// on. A batch carrying no media takes no lock and issues no query.
	fileIDs := make([]int64, 0, len(resolved))
	for _, r := range resolved {
		if r.source.FileID != 0 {
			fileIDs = append(fileIDs, r.source.FileID)
		}
	}
	if err = lockFileRefs(ctx, qtx, fileIDs...); err != nil {
		return nil, nil, err
	}
	fileSubtypeRights := make(map[int64][]string, len(fileIDs))
	if destPeerType == PeerTypeChat && len(fileIDs) > 0 {
		files, e := qtx.FilesByIDs(ctx, fileIDs)
		if e != nil {
			return nil, nil, fmt.Errorf("load forwarded file subtype rights: %w", e)
		}
		for _, file := range files {
			fileSubtypeRights[file.ID] = file.SubtypeRights
		}
	}

	// Ensure state for all affected owners.
	if destPeerType == PeerTypeUser {
		if err = qtx.EnsureUpdateState(ctx, fromID); err != nil {
			return nil, nil, fmt.Errorf("ensure sender state: %w", err)
		}
		if err = qtx.EnsureUpdateState(ctx, destPeerID); err != nil {
			return nil, nil, fmt.Errorf("ensure dest state: %w", err)
		}
	} else {
		for _, uid := range chatOwnerIDs {
			if err = qtx.EnsureUpdateState(ctx, uid); err != nil {
				return nil, nil, fmt.Errorf("ensure state %d: %w", uid, err)
			}
		}
	}

	perOwner := make(map[int64]int)
	var sentMsgs []ForwardedMessage
	blockChecked, withhold := false, false
	postingBucketsLocked := false

	for i, r := range resolved {
		src := r.source
		randomID := randomIDs[i]
		var stickerDocumentID *int64
		if src.StickerDocumentID != 0 {
			stickerDocumentID = &src.StickerDocumentID
		}

		// Dedup: check if this random_id was already used for a forward to this
		// destination by this sender.
		if existing, ok := held[randomID]; ok {
			if stickerDocumentID != nil && (existing.StickerDocumentID == nil || *existing.StickerDocumentID != *stickerDocumentID) {
				return nil, nil, ErrMediaInvalid
			}
			// Already forwarded — return the existing message at the pts it
			// occupies, never the sender's current one, for the reason
			// SendMessage's dedup branch records.
			pts, e := newMessagePts(ctx, qtx, fromID, existing.LocalID)
			if e != nil {
				return nil, nil, e
			}
			sentMsgs = append(sentMsgs, ForwardedMessage{Message: messageFromRow(existing), Pts: pts, Duplicate: true})
			continue
		}
		if destPeerType == PeerTypeUser && !blockChecked {
			if withhold, err = withholdDirectSend(ctx, qtx, fromID, destPeerID); err != nil {
				return nil, nil, err
			}
			blockChecked = true
		}
		if destPeerType == PeerTypeChat {
			mediaRights := fileSubtypeRights[src.FileID]
			if stickerDocumentID != nil {
				mediaRights = []string{"send_stickers"}
			}
			if err = checkDefaultMessageRestriction(chatDefaultBannedRights, fromID == chatCreatorID, src.FileID != 0 || stickerDocumentID != nil, mediaRights); err != nil {
				return nil, nil, err
			}
			if !postingBucketsLocked {
				if err = lockMessageSearchPostingBucketsForOwners(ctx, qtx, chatOwnerIDs, PeerTypeChat, destPeerID); err != nil {
					return nil, nil, err
				}
				postingBucketsLocked = true
			}
		}

		// Build forwarding fields.
		fwdFromID := src.FromID
		fwdDate := pgtype.Timestamptz{Time: src.Date, Valid: true}
		var fwdChannelID *int64
		var fwdChannelPost *int32
		var fwdPostAuthor *string
		if src.ChannelID != 0 {
			fwdChannelID = &src.ChannelID
			fwdChannelPost = &src.ChannelPost
			fwdPostAuthor = src.PostAuthor
		}
		var groupedID *int64
		if id, ok := albumIDs[src.GroupedID]; ok {
			groupedID = &id
		}

		if destPeerType == PeerTypeUser {
			// 1:1 forward: insert sender + recipient rows. Saved Messages and
			// a withheld forward have the sender row alone.
			toSelf := destPeerID == fromID
			mirror := !toSelf && !withhold
			sb, err := bumpState(ctx, qtx, fromID)
			if err != nil {
				return nil, nil, fmt.Errorf("bump sender: %w", err)
			}
			var rb db.BumpStateRow
			if mirror {
				if rb, err = bumpState(ctx, qtx, destPeerID); err != nil {
					return nil, nil, fmt.Errorf("bump dest: %w", err)
				}
			}

			if err = qtx.InsertMessage(ctx, db.InsertMessageParams{
				OwnerID: fromID, LocalID: sb.LocalID, PeerType: int16(destPeerType), PeerID: destPeerID,
				FromID: fromID, Message: src.Text, Out: true, RandomID: randomID,
				PeerLocalID: rb.LocalID, FanoutID: 0, ActionType: 0, ActionUserID: 0,
				FileID: src.FileID, StickerDocumentID: stickerDocumentID, ReplyToMsgID: nil,
				FwdFromID: &fwdFromID, FwdDate: fwdDate, FwdChannelID: fwdChannelID, FwdChannelPost: fwdChannelPost,
				FwdPostAuthor: fwdPostAuthor, GroupedID: groupedID,
			}); err != nil {
				return nil, nil, fmt.Errorf("insert sender forward: %w", err)
			}
			if err = qtx.InsertEvent(ctx, db.InsertEventParams{OwnerID: fromID, Pts: sb.Pts, Type: int16(EventNewMessage), LocalID: sb.LocalID}); err != nil {
				return nil, nil, fmt.Errorf("sender event: %w", err)
			}
			if err = qtx.UpsertDialog(ctx, db.UpsertDialogParams{OwnerID: fromID, PeerType: int16(destPeerType), PeerID: destPeerID, TopMessage: sb.LocalID, UnreadCount: 0}); err != nil {
				return nil, nil, fmt.Errorf("sender dialog: %w", err)
			}
			perOwner[fromID] = int(sb.Pts)
			if mirror {
				if err = qtx.InsertMessage(ctx, db.InsertMessageParams{
					OwnerID: destPeerID, LocalID: rb.LocalID, PeerType: int16(destPeerType), PeerID: fromID,
					FromID: fromID, Message: src.Text, Out: false, RandomID: 0,
					PeerLocalID: sb.LocalID, FanoutID: 0, ActionType: 0, ActionUserID: 0,
					FileID: src.FileID, StickerDocumentID: stickerDocumentID, ReplyToMsgID: nil,
					FwdFromID: &fwdFromID, FwdDate: fwdDate, FwdChannelID: fwdChannelID, FwdChannelPost: fwdChannelPost,
					FwdPostAuthor: fwdPostAuthor, GroupedID: groupedID,
				}); err != nil {
					return nil, nil, fmt.Errorf("insert dest forward: %w", err)
				}
				if err = qtx.InsertEvent(ctx, db.InsertEventParams{OwnerID: destPeerID, Pts: rb.Pts, Type: int16(EventNewMessage), LocalID: rb.LocalID}); err != nil {
					return nil, nil, fmt.Errorf("dest event: %w", err)
				}
				if err = qtx.UpsertDialog(ctx, db.UpsertDialogParams{OwnerID: destPeerID, PeerType: int16(destPeerType), PeerID: fromID, TopMessage: rb.LocalID, UnreadCount: 1}); err != nil {
					return nil, nil, fmt.Errorf("dest dialog: %w", err)
				}
				perOwner[destPeerID] = int(rb.Pts)
			}

			// Reload the sender's copy for the reply.
			stored, err := qtx.MessageByOwnerLocal(ctx, db.MessageByOwnerLocalParams{OwnerID: fromID, LocalID: sb.LocalID})
			if err != nil {
				return nil, nil, fmt.Errorf("reload sender forward: %w", err)
			}
			recipientPts := int(rb.Pts) // 0 without a recipient row
			if toSelf {
				recipientPts = int(sb.Pts)
			}
			sentMsgs = append(sentMsgs, ForwardedMessage{
				Message: messageFromRow(stored), Pts: int(sb.Pts), RecipientPts: recipientPts,
			})
			if randomID != 0 {
				held[randomID] = stored
			}
		} else {
			// Chat forward: fan out to all members.
			fanoutID, err := qtx.NextFanoutID(ctx)
			if err != nil {
				return nil, nil, fmt.Errorf("next fanout id: %w", err)
			}
			var senderLocalID int64
			var senderPts int64
			for _, uid := range chatOwnerIDs {
				b, err := bumpState(ctx, qtx, uid)
				if err != nil {
					return nil, nil, fmt.Errorf("bump %d: %w", uid, err)
				}
				out := uid == fromID
				rID := int64(0)
				unread := int32(1)
				if out {
					rID = randomID
					unread = 0
					senderLocalID = b.LocalID
					senderPts = b.Pts
				}
				if err = qtx.InsertMessage(ctx, db.InsertMessageParams{
					OwnerID: uid, LocalID: b.LocalID, PeerType: int16(PeerTypeChat), PeerID: destPeerID,
					FromID: fromID, Message: src.Text, Out: out, RandomID: rID,
					PeerLocalID: 0, FanoutID: fanoutID, ActionType: 0, ActionUserID: 0,
					FileID: src.FileID, StickerDocumentID: stickerDocumentID, ReplyToMsgID: nil,
					FwdFromID: &fwdFromID, FwdDate: fwdDate, FwdChannelID: fwdChannelID, FwdChannelPost: fwdChannelPost,
					FwdPostAuthor: fwdPostAuthor, GroupedID: groupedID,
				}); err != nil {
					return nil, nil, fmt.Errorf("insert forward %d: %w", uid, err)
				}
				if err = qtx.InsertEvent(ctx, db.InsertEventParams{OwnerID: uid, Pts: b.Pts, Type: int16(EventNewMessage), LocalID: b.LocalID}); err != nil {
					return nil, nil, fmt.Errorf("event %d: %w", uid, err)
				}
				if err = qtx.UpsertDialog(ctx, db.UpsertDialogParams{OwnerID: uid, PeerType: int16(PeerTypeChat), PeerID: destPeerID, TopMessage: b.LocalID, UnreadCount: unread}); err != nil {
					return nil, nil, fmt.Errorf("dialog %d: %w", uid, err)
				}
				perOwner[uid] = int(b.Pts)
			}
			if senderLocalID != 0 {
				// Reload the sender's copy for the reply.
				stored, err := qtx.MessageByOwnerLocal(ctx, db.MessageByOwnerLocalParams{OwnerID: fromID, LocalID: senderLocalID})
				if err != nil {
					return nil, nil, fmt.Errorf("reload sender forward: %w", err)
				}
				sentMsgs = append(sentMsgs, ForwardedMessage{Message: messageFromRow(stored), Pts: int(senderPts)})
				if randomID != 0 {
					held[randomID] = stored
				}
			}
		}
	}

	if err = tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("commit: %w", err)
	}
	return perOwner, sentMsgs, nil
}

// forwardAlbumIDs draws a fresh grouped id for each album the batch inserts at
// least two items of, keyed by the source's grouped id. A lone item forwards as
// a plain message. An item whose random_id is held, or repeats an earlier one in
// the batch, inserts nothing and does not count.
func forwardAlbumIDs[T any](sources []resolvedForwardSource, randomIDs []int64, held map[int64]T) (map[int64]int64, error) {
	items := make(map[int64]int)
	ids := make(map[int64]int64)
	seen := make(map[int64]bool)
	for i, r := range sources {
		src := r.source
		randomID := randomIDs[i]
		if _, ok := held[randomID]; ok || seen[randomID] {
			continue
		}
		if randomID != 0 {
			seen[randomID] = true
		}
		if src.GroupedID == 0 {
			continue
		}
		items[src.GroupedID]++
		if items[src.GroupedID] == 2 {
			id, err := NewGroupedID()
			if err != nil {
				return nil, err
			}
			ids[src.GroupedID] = id
		}
	}
	return ids, nil
}

// lockChannelForwardSources authorizes and snapshots channel sources while
// holding the locks that make those facts authoritative. The participant lock
// serializes against bans, leaves, and role changes; post locks are then taken
// in ascending local_id order with SKIP LOCKED so a concurrent tombstone cannot
// block a forward or form a cycle with the eraser. The caller holds destination
// chat and advisory owner locks first, and takes file-reference locks only
// after this function succeeds.
func lockChannelForwardSources(
	ctx context.Context, qtx Querier, fromID int64, sources []ForwardSource,
) ([]resolvedForwardSource, error) {
	channelID := int64(0)
	for _, src := range sources {
		if src.ChannelID == 0 {
			if channelID != 0 {
				return nil, ErrMessageInvalid
			}
			continue
		}
		if src.ChannelID < 0 || src.ChannelPost <= 0 || (channelID != 0 && src.ChannelID != channelID) {
			return nil, ErrMessageInvalid
		}
		channelID = src.ChannelID
	}
	resolved := make([]resolvedForwardSource, len(sources))
	for i, src := range sources {
		resolved[i] = resolvedForwardSource{source: src}
	}
	if channelID == 0 {
		return resolved, nil
	}
	for _, src := range sources {
		if src.ChannelID != channelID {
			return nil, ErrMessageInvalid
		}
	}

	if _, err := qtx.ChannelParticipantForForward(ctx, db.ChannelParticipantForForwardParams{
		ChannelID: channelID, UserID: fromID,
	}); errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotMember
	} else if err != nil {
		return nil, fmt.Errorf("authorize channel forward source: %w", err)
	}
	channel, err := qtx.ChannelByID(ctx, channelID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotMember
	}
	if err != nil {
		return nil, fmt.Errorf("load channel forward source kind: %w", err)
	}

	postIDs := make([]int64, len(sources))
	for i, src := range sources {
		postIDs[i] = int64(src.ChannelPost)
	}
	postIDs = ascendingUnique(postIDs)
	rows, err := qtx.ChannelMessagesForForward(ctx, db.ChannelMessagesForForwardParams{
		ChannelID: channelID,
		UserID:    fromID,
		LocalIds:  postIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("lock channel forward source posts: %w", err)
	}
	posts := make(map[int64]db.ChannelMessagesForForwardRow, len(rows))
	for _, row := range rows {
		posts[row.LocalID] = row
	}
	for i, src := range sources {
		row, ok := posts[int64(src.ChannelPost)]
		if !ok {
			return nil, ErrMessageInvalid
		}
		locked := &resolved[i].source
		locked.FromID = row.FromID
		if !channel.Megagroup {
			locked.FromID = 0
		}
		locked.Date = row.Date.Time
		locked.Text = row.Message
		locked.ChannelID = row.ChannelID
		locked.ChannelPost = int32(row.LocalID) //nolint:gosec // G115: channel ids fit int32 on the wire
		locked.PostAuthor = row.PostAuthor
		locked.FileID = 0
		if row.FileID != nil {
			locked.FileID = *row.FileID
		}
		locked.StickerDocumentID = 0
		if row.StickerDocumentID != nil {
			locked.StickerDocumentID = *row.StickerDocumentID
		}
		locked.GroupedID = 0
		if row.GroupedID != nil {
			locked.GroupedID = *row.GroupedID
		}
	}
	return resolved, nil
}
