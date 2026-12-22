package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// ChatAction classifies a chat message. 0 is a plain text message; the rest are
// the service messages M6 emits. Values match messages.action_type.
type ChatAction int16

const (
	ChatActionNone           ChatAction = 0
	ChatActionCreate         ChatAction = 1
	ChatActionAddUser        ChatAction = 2
	ChatActionDeleteUser     ChatAction = 3
	ChatActionEditTitle      ChatAction = 4
	ChatActionSetMessagesTTL ChatAction = 5
	ChatActionEditPhoto      ChatAction = 6
	ChatActionDeletePhoto    ChatAction = 7
)

// FanOut is one chat write to deliver to every member.
type FanOut struct {
	ChatID       int64
	FromID       int64
	Text         string // message body, or the title for Create/EditTitle
	Action       ChatAction
	ActionUserID int64 // subject of AddUser/DeleteUser; 0 otherwise
	TTLPeriod    int   // period carried by a set-messages-TTL service action
	RandomID     int64 // sender dedup token; 0 for service messages
	// FileID attaches an uploaded file to every per-member copy. 0 = no media.
	FileID int64
	// StickerDocumentID attaches a built-in catalogue document through its
	// separate identity column, never through files.
	StickerDocumentID *int64
	// MediaRights names the document subtype flags derived from the input
	// document attributes. The handler only supplies values it recognizes.
	MediaRights []string
	// Entities are the canonical spans persisted with each ordinary message copy.
	Entities []PollDescriptionEntity

	additionalCustomEmojiDocumentIDs []int64

	// ReplyToMsgID is the message-local-id the message should quote in this chat.
	// Non-zero to link; 0 means the message is not a reply.
	ReplyToMsgID int64

	// Extra is a member id to include in this fan-out even though the chat's
	// current member set may not contain them — needed so a removed user
	// receives the service message announcing their own removal. Nil otherwise.
	//
	// It writes a message row, an event and a pts bump into a user id that is
	// not in the member set, which makes it an arbitrary-write primitive by
	// construction. Two constraints hold it shut: it is server-set only and is
	// never derived from request input, and it is deduped against the member set
	// so no owner can take two rows out of one fan-out.
	Extra []int64

	// Forwarding fields: populated when this fan-out is a forwarded message.
	// FwdFromID is the original sender's user id.
	FwdFromID *int64
	// FwdDate is the date of the original message.
	FwdDate pgtype.Timestamptz
	// FwdChannelID is the source channel id when the source is a channel post.
	FwdChannelID *int64
	// FwdChannelPost is the local_id of the source channel post.
	FwdChannelPost *int32

	// chatPhotoAuthorized is set only by SetChatPhoto after it checked current
	// membership and change_info under the chats row lock. Keeping it private
	// prevents callers of SendChatMessage from forging a photo service action.
	chatPhotoAuthorized bool
}

// SendChatMessage writes one chat message to every member of the chat: one
// messages row, one message_events row and one pts bump per member, all in one
// transaction, all sharing one fanout_id. Returns the sender's own stored copy,
// each member's resulting pts keyed by user id, and dup=true for a repeated
// RandomID.
//
// The sender's copy is the zero Message when FromID is not among the recipients,
// which happens only for a service message announcing its own sender's removal.
func (s *Store) SendChatMessage(ctx context.Context, f FanOut) (sender Message, perOwner map[int64]int, dup bool, err error) {
	return s.sendChatMessage(ctx, f, nil)
}

// SendChatMessageWithChatSnapshot returns the chat row and full member roster
// read under the chats row lock used by the fan-out. The snapshot is captured
// before deleted accounts are filtered from delivery recipients.
func (s *Store) SendChatMessageWithChatSnapshot(ctx context.Context, f FanOut) (sender Message, perOwner map[int64]int, dup bool, snapshot ChatEdit, err error) {
	sender, perOwner, dup, err = s.sendChatMessage(ctx, f, &snapshot)
	return sender, perOwner, dup, snapshot, err
}

func (s *Store) sendChatMessage(ctx context.Context, f FanOut, snapshot *ChatEdit) (sender Message, perOwner map[int64]int, dup bool, err error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return Message{}, nil, false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit

	sender, perOwner, dup, err = fanOutWithChatSnapshot(ctx, tx, s.queriesForTx(tx), s.log, f, snapshot)
	if err != nil {
		return Message{}, nil, false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Message{}, nil, false, fmt.Errorf("commit: %w", err)
	}
	return sender, perOwner, dup, nil
}

// SendChatPollMessage commits the chat message copies and their canonical poll
// metadata together. A rejected poll draft or a poll persistence error rolls
// back the entire fan-out, including pts and dialog changes.
func (s *Store) SendChatPollMessage(ctx context.Context, f FanOut, draft PollDraft) (sender Message, perOwner map[int64]int, poll Poll, dup bool, err error) {
	if _, err = normalizePollDraftShape(draft); err != nil {
		return Message{}, nil, Poll{}, false, err
	}
	f.additionalCustomEmojiDocumentIDs = positiveCustomEmojiDocumentIDs(draft.DescriptionEntities)
	tx, err := s.begin(ctx)
	if err != nil {
		return Message{}, nil, Poll{}, false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)
	sender, perOwner, dup, err = fanOut(ctx, tx, qtx, s.log, f)
	if err != nil {
		return Message{}, nil, Poll{}, false, err
	}
	row, err := qtx.MessageByOwnerLocal(ctx, db.MessageByOwnerLocalParams{OwnerID: f.FromID, LocalID: sender.LocalID})
	if err != nil {
		return Message{}, nil, Poll{}, false, fmt.Errorf("reload poll message: %w", err)
	}
	if !pollMessageMatches(row, PollMessageRef{PeerType: PeerTypeChat, PeerID: f.ChatID, LocalID: row.LocalID}) || row.FromID != f.FromID {
		return Message{}, nil, Poll{}, false, ErrMessageInvalid
	}
	copies := []db.Message{row}
	if row.FanoutID != 0 {
		copies, err = qtx.MessagesByFanout(ctx, row.FanoutID)
		if err != nil {
			return Message{}, nil, Poll{}, false, fmt.Errorf("load poll fanout copies: %w", err)
		}
	}
	poll, pollDup, err := createPollForMessageTx(ctx, qtx, f.FromID, row, copies, draft, s.now(), s.newPollID, dup)
	if err != nil {
		return Message{}, nil, Poll{}, false, err
	}
	if dup != pollDup {
		return Message{}, nil, Poll{}, false, ErrPollInvalid
	}
	if err = tx.Commit(ctx); err != nil {
		return Message{}, nil, Poll{}, false, fmt.Errorf("commit chat poll: %w", err)
	}
	return sender, perOwner, poll, dup, nil
}

// fanOut is the in-transaction fan-out primitive. It is what a caller that has
// already opened a transaction composes with — MAIN-49's membership mutations
// change the member set and announce the change in one transaction, so they call
// this after their own write rather than going through SendChatMessage.
//
// Lock order, and why it is this way round:
//
//   - The chats row is taken FOR UPDATE first, the member set is read under it,
//     and only then are the per-owner advisory locks taken, ascending. Reading
//     the member set before the lock would let a send that is already in flight
//     deliver to a member whose removal has since committed — message content
//     to a non-member, which is the one thing chat membership exists to prevent.
//     The opposite race, a member added mid-send receiving no row, is harmless
//     and consistent with M6 forwarding no history to a new member; nothing here
//     compensates for it.
//   - A chats row lock is never taken inside an advisory lock, and one
//     transaction locks at most one chats row. A caller that already holds this
//     chat's row lock pays one redundant no-op FOR UPDATE, not a second lock.
//
// Sender membership (the F4 exception), and why it is derived rather than a flag:
// a plain text message is the only fan-out a client causes directly, and the
// handler's membership check ran in a different transaction, so a removal can
// commit between it and this write — the re-check under the chats row lock is the
// actual authorization boundary. A service message carries a non-zero Action, is
// constructed by the server, and its caller has already taken this chat's row
// lock and made its own authorization decision under it; checking those here as
// well would reject the announcement of a self-removal, whose sender is
// deliberately no longer a member by the time it is written. Keying the check on
// Action rather than on a RequireSenderMember field means no caller can open the
// hole by forgetting to ask for it, at the cost of every future non-text action
// owing its own in-transaction check.
func fanOut(ctx context.Context, tx Tx, qtx Querier, log *slog.Logger, f FanOut) (sender Message, perOwner map[int64]int, dup bool, err error) {
	return fanOutWithChatSnapshot(ctx, tx, qtx, log, f, nil)
}

func fanOutWithChatSnapshot(ctx context.Context, tx Tx, qtx Querier, log *slog.Logger, f FanOut, snapshot *ChatEdit) (sender Message, perOwner map[int64]int, dup bool, err error) {
	if f.ChatID == 0 || f.FromID == 0 {
		return Message{}, nil, false, ErrMessageInvalid
	}
	entityData, err := EncodeMessageEntities(f.Entities)
	if err != nil {
		return Message{}, nil, false, fmt.Errorf("encode message entities: %w", err)
	}
	if f.Action == ChatActionSetMessagesTTL && !ValidHistoryTTLPeriod(f.TTLPeriod) {
		return Message{}, nil, false, ErrHistoryTTLPeriodInvalid
	}
	switch f.Action {
	case ChatActionEditPhoto:
		if !f.chatPhotoAuthorized || f.FileID <= 0 {
			return Message{}, nil, false, ErrMessageInvalid
		}
	case ChatActionDeletePhoto:
		if !f.chatPhotoAuthorized || f.FileID != 0 {
			return Message{}, nil, false, ErrMessageInvalid
		}
	}
	if f.StickerDocumentID != nil && (*f.StickerDocumentID == 0 || f.FileID != 0) {
		return Message{}, nil, false, ErrMessageInvalid
	}

	// Early reject, ahead of the chats row lock, for the one fan-out a client
	// causes directly. A non-member that takes that lock holds it to commit, which
	// serialises the members' own writes behind an outsider and makes the wait a
	// timing oracle for the chat existence the uniform error hides. Gated on
	// Action exactly as the authoritative check below is, so a service message —
	// whose sender may deliberately no longer be a member — never reaches it. It
	// reads outside the row lock and therefore decides nothing: it turns away a
	// caller who was never a member, and the member-set read under the lock
	// remains the authorization boundary.
	if f.Action == ChatActionNone {
		member, e := qtx.IsChatMember(ctx, db.IsChatMemberParams{ChatID: f.ChatID, UserID: f.FromID})
		if e != nil {
			return Message{}, nil, false, fmt.Errorf("is chat member: %w", e)
		}
		if !member {
			return Message{}, nil, false, ErrNotMember
		}
	}

	// An absent chat and a chat the sender is not in report the same error: the
	// pair is what keeps chat ids unprobeable over a dense id space.
	chat, lockErr := qtx.ChatByIDForUpdate(ctx, f.ChatID)
	if errors.Is(lockErr, pgx.ErrNoRows) {
		return Message{}, nil, false, ErrNotMember
	} else if lockErr != nil {
		return Message{}, nil, false, fmt.Errorf("lock chat: %w", lockErr)
	}

	parts, err := qtx.ChatParticipants(ctx, f.ChatID)
	if err != nil {
		return Message{}, nil, false, fmt.Errorf("chat participants: %w", err)
	}
	if snapshot != nil {
		snapshot.Chat = chatFromRow(chat)
		snapshot.MemberIDs = make([]int64, len(parts))
	}
	owners := make([]int64, 0, len(parts)+len(f.Extra))
	seen := make(map[int64]bool, len(parts)+len(f.Extra))
	for i, p := range parts {
		seen[p.UserID] = true
		owners = append(owners, p.UserID)
		if snapshot != nil {
			snapshot.MemberIDs[i] = p.UserID
		}
	}
	creatorInRoster := chat.CreatorID == f.FromID && seen[f.FromID]
	// Sender membership, before Extra is merged in and before any advisory lock.
	// Reading it off the member set rather than a second IsChatMember query keeps
	// one read as the source of truth, and placing it here has two consequences
	// that are the point rather than a side effect: Extra can never vouch for its
	// own sender, and a non-member neither pays for nor serialises anyone behind
	// up to 200 advisory locks before being turned away. The chats row lock, not
	// the advisory locks, is what makes this read authoritative — which is why the
	// early reject above is a filter ahead of that lock and not a move of this
	// check out from under it.
	if f.Action == ChatActionNone && !seen[f.FromID] {
		return Message{}, nil, false, ErrNotMember
	}
	for _, id := range f.Extra {
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		owners = append(owners, id)
	}
	if len(owners) == 0 {
		return Message{}, nil, false, ErrNotMember
	}
	// The cap bounds this transaction's row, event, lock and round-trip count.
	// The membership mutations enforce it too; this is the last place it can be
	// caught before an unbounded transaction is already open.
	if len(owners) > maxChatParticipants {
		return Message{}, nil, false, ErrChatFull
	}

	if err = lockOwners(ctx, tx, owners...); err != nil {
		return Message{}, nil, false, err
	}
	owners, err = liveChatOwners(ctx, qtx, owners, f.FromID)
	if err != nil {
		if f.Action == ChatActionCreate && creatorInRoster && errors.Is(err, ErrNotMember) {
			return Message{}, nil, false, ErrChatCreatorDeleted
		}
		return Message{}, nil, false, err
	}
	// Idempotency: a resend with the same random_id returns the original. The
	// token lives on the sender's copy only, so the 1:1 contract carries over
	// unchanged — no new rows, no new events, no pts movement, and each owner
	// hears the pts its own copy occupies rather than where its log has since
	// moved to.
	if f.RandomID != 0 {
		existing, e := messageRowByRandomID(ctx, qtx, f.FromID, f.RandomID)
		switch {
		case e == nil:
			if f.StickerDocumentID != nil && (existing.StickerDocumentID == nil || *existing.StickerDocumentID != *f.StickerDocumentID) {
				return Message{}, nil, false, ErrMediaInvalid
			}
			// A duplicate can replay a removed custom emoji, but uploaded files
			// must still exist on both the request and stored message references.
			if err = lockFileRefs(ctx, qtx, f.FileID, existing.FileID); err != nil {
				return Message{}, nil, false, err
			}
			pts, e2 := fanoutPts(ctx, qtx, log, f, existing, owners)
			if e2 != nil {
				return Message{}, nil, false, e2
			}
			return messageFromRow(existing), pts, true, nil
		case !errors.Is(e, pgx.ErrNoRows):
			return Message{}, nil, false, fmt.Errorf("random_id lookup: %w", e)
		}
	}
	customEmojiDocumentIDs := append(positiveCustomEmojiDocumentIDs(f.Entities), f.additionalCustomEmojiDocumentIDs...)
	stickerDocumentIDs := append([]int64(nil), customEmojiDocumentIDs...)
	if f.StickerDocumentID != nil {
		stickerDocumentIDs = append(stickerDocumentIDs, *f.StickerDocumentID)
	}
	if err = lockLiveUserStickerDocuments(ctx, qtx, stickerDocumentIDs...); err != nil {
		return Message{}, nil, false, err
	}
	if err = validateLiveUserCustomEmojiDocuments(ctx, qtx, customEmojiDocumentIDs...); err != nil {
		return Message{}, nil, false, err
	}

	// One lock for the whole fan-out, taken before the first per-member insert,
	// which is what makes the fan-out all-or-nothing with respect to the file:
	// every copy carries the reference or the transaction writes none of them.
	// Photo-edit service messages are the only service action that carries a
	// file id, and SetChatPhoto has already checked its ownership and metadata.
	if err = lockFileRefs(ctx, qtx, f.FileID); err != nil {
		return Message{}, nil, false, err
	}
	if f.ReplyToMsgID < 0 || f.ReplyToMsgID > int64(1<<31-1) {
		return Message{}, nil, false, ErrMessageInvalid
	}

	var replyTarget *db.Message
	targetCopies := make(map[int64]db.Message)
	if f.ReplyToMsgID > 0 {
		if f.Action != ChatActionNone {
			return Message{}, nil, false, ErrMessageInvalid
		}
		target, targetErr := qtx.ActiveOrdinaryMessageInDialog(ctx, db.ActiveOrdinaryMessageInDialogParams{
			OwnerID: f.FromID, LocalID: f.ReplyToMsgID, PeerType: int16(PeerTypeChat), PeerID: f.ChatID,
		})
		if errors.Is(targetErr, pgx.ErrNoRows) {
			return Message{}, nil, false, ErrMessageInvalid
		}
		if targetErr != nil {
			return Message{}, nil, false, fmt.Errorf("reply target: %w", targetErr)
		}
		replyTarget = &target
		if target.FanoutID != 0 {
			copies, copyErr := qtx.MessagesByFanout(ctx, target.FanoutID)
			if copyErr != nil {
				return Message{}, nil, false, fmt.Errorf("reply target copies: %w", copyErr)
			}
			for _, messageCopy := range copies {
				if PeerType(messageCopy.PeerType) == PeerTypeChat && messageCopy.PeerID == f.ChatID && !messageCopy.Deleted && messageCopy.ActionType == int16(ChatActionNone) {
					targetCopies[messageCopy.OwnerID] = messageCopy
				}
			}
		}
	}
	if f.Action == ChatActionNone {
		isMedia := f.FileID != 0 || f.StickerDocumentID != nil || f.MediaRights != nil
		if err = checkDefaultMessageRestriction(chat.DefaultBannedRights, f.FromID == chat.CreatorID, isMedia, f.MediaRights); err != nil {
			return Message{}, nil, false, err
		}
	}
	if err = lockMessageSearchPostingBucketsForOwners(ctx, qtx, owners, PeerTypeChat, f.ChatID); err != nil {
		return Message{}, nil, false, err
	}

	fanoutID, err := qtx.NextFanoutID(ctx)
	if err != nil {
		return Message{}, nil, false, fmt.Errorf("next fanout id: %w", err)
	}

	perOwner = make(map[int64]int, len(owners))
	var senderLocalID int64
	for _, owner := range owners {
		if err = qtx.EnsureUpdateState(ctx, owner); err != nil {
			return Message{}, nil, false, fmt.Errorf("ensure state %d: %w", owner, err)
		}
		var b db.BumpStateRow
		if b, err = bumpState(ctx, qtx, owner); err != nil {
			return Message{}, nil, false, fmt.Errorf("bump %d: %w", owner, err)
		}

		// The sender authored the message wherever it lands, so from_id and the
		// chat peer are identical on every copy; only out and the dedup token
		// distinguish the sender's own row.
		out := owner == f.FromID
		randomID := int64(0)
		unread := int32(1)
		if out {
			randomID = f.RandomID
			unread = 0
			senderLocalID = b.LocalID
		}
		replyToMsgID := (*int32)(nil)
		replyToTrusted := false
		if replyTarget != nil {
			if owner == f.FromID {
				id := int32(replyTarget.LocalID) //nolint:gosec // G115: validated Telegram message id fits int32
				replyToMsgID = &id
				replyToTrusted = true
			} else if targetCopy, ok := targetCopies[owner]; ok {
				id := int32(targetCopy.LocalID) //nolint:gosec // G115: validated Telegram message id fits int32
				replyToMsgID = &id
				replyToTrusted = true
			}
		}
		if err = qtx.InsertMessage(ctx, db.InsertMessageParams{
			OwnerID: owner, LocalID: b.LocalID, PeerType: int16(PeerTypeChat), PeerID: f.ChatID, FromID: f.FromID,
			Message: f.Text, Out: out, RandomID: randomID, PeerLocalID: 0,
			FanoutID: fanoutID, ActionType: int16(f.Action), ActionUserID: f.ActionUserID, FileID: f.FileID,
			StickerDocumentID: f.StickerDocumentID,
			TtlPeriod:         historyTTLPeriodValue(f.TTLPeriod),
			ReplyToMsgID:      replyToMsgID,
			ReplyToTrusted:    replyToTrusted,
			FwdFromID:         f.FwdFromID,
			FwdDate:           f.FwdDate,
			FwdChannelID:      f.FwdChannelID,
			FwdChannelPost:    f.FwdChannelPost,
			Entities:          entityData,
		}); err != nil {
			return Message{}, nil, false, fmt.Errorf("insert message %d: %w", owner, err)
		}
		if err = qtx.InsertEvent(ctx, db.InsertEventParams{
			OwnerID: owner, Pts: b.Pts, Type: int16(EventNewMessage), LocalID: b.LocalID,
		}); err != nil {
			return Message{}, nil, false, fmt.Errorf("event %d: %w", owner, err)
		}
		if err = qtx.UpsertDialog(ctx, db.UpsertDialogParams{
			OwnerID: owner, PeerType: int16(PeerTypeChat), PeerID: f.ChatID,
			TopMessage: b.LocalID, UnreadCount: unread,
		}); err != nil {
			return Message{}, nil, false, fmt.Errorf("dialog %d: %w", owner, err)
		}
		perOwner[owner] = int(b.Pts)
	}

	if senderLocalID != 0 {
		stored, e := qtx.MessageByOwnerLocal(ctx, db.MessageByOwnerLocalParams{OwnerID: f.FromID, LocalID: senderLocalID})
		if e != nil {
			return Message{}, nil, false, fmt.Errorf("reload sender message: %w", e)
		}
		sender = messageFromRow(stored)
	}
	return sender, perOwner, false, nil
}

// fanoutPts returns, for a resend the dedup caught, the pts each copy of the
// already-stored chat message occupies. Keyed on the copy owners rather than the
// current member set: a copy is what carries a pts, and a member who has since
// left still holds theirs.
//
// The dedup key carries no destination, so a sender reusing a random_id from a
// 1:1 send arrives holding a row with no fan-out to walk. There are no copies to
// read a pts from and every owner keeps its current pts, exactly as before — the
// one value a resend is otherwise never allowed to report. The reused id can
// carry a legitimate send, so the answer stands rather than failing the call;
// what does not stand is answering it quietly, hence the record. It names the
// dedup key that reached here and both destinations, which is what an
// investigation needs to tell a client bug from the id-space collision.
func fanoutPts(ctx context.Context, qtx Querier, log *slog.Logger, f FanOut, existing db.Message, owners []int64) (map[int64]int, error) {
	if existing.FanoutID == 0 {
		pts, err := ptsFor(ctx, qtx, owners)
		if err != nil {
			return nil, err
		}
		log.Warn("dedup pts fallback",
			"path", "chat fanout",
			"chat_id", f.ChatID,
			"from_id", f.FromID,
			"random_id", f.RandomID,
			"stored_local_id", existing.LocalID,
			"stored_peer_type", existing.PeerType,
			"stored_peer_id", existing.PeerID,
		)
		return pts, nil
	}
	copies, err := qtx.MessagesByFanout(ctx, existing.FanoutID)
	if err != nil {
		return nil, fmt.Errorf("fanout copies: %w", err)
	}
	out := make(map[int64]int, len(copies))
	for _, c := range copies {
		pts, e := newMessagePts(ctx, qtx, c.OwnerID, c.LocalID)
		if e != nil {
			return nil, e
		}
		out[c.OwnerID] = pts
	}
	return out, nil
}

// ptsFor reads each owner's current pts without advancing it.
func ptsFor(ctx context.Context, qtx Querier, owners []int64) (map[int64]int, error) {
	out := make(map[int64]int, len(owners))
	for _, owner := range owners {
		st, err := qtx.GetState(ctx, owner)
		if err != nil {
			return nil, fmt.Errorf("state %d: %w", owner, err)
		}
		out[owner] = int(st.Pts)
	}
	return out, nil
}
