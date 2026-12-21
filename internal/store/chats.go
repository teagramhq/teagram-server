package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// A chats row lock (SELECT ... FROM chats WHERE id = $1 FOR UPDATE) is the
// serialisation point for everything that touches one chat's member set. Chat
// paths always take it BEFORE any lockOwners advisory lock and never inside one,
// and a transaction locks at most one chats row. Channel admission also uses
// lockOwners after its channel-specific locks; see channels.go. lockOwners'
// argument space is user ids only — never pass a chat id, or chat 7 and user 7
// falsely serialise.
//
// CreateChat does not take it — the chat does not exist yet. The fan-out in
// fanout.go takes it, and every membership mutation acquires it after
// beginChatMutation's row-lock prelude and its operation-specific authority
// check, before any write or fan-out.

// maxChatParticipants caps a basic chat at Telegram's own limit. It is what
// bounds the fan-out transaction: one send to a full chat writes 200 message
// rows, 200 events and 200 pts bumps under 200 advisory locks.
const maxChatParticipants = 200

// Chat is a basic group chat.
type Chat struct {
	ID                     int64
	Title                  string
	CreatorID              int64
	Version                int
	TTLPeriod              int
	Date                   time.Time
	PinnedMessageID        *int32
	DefaultBannedRights    []string
	CurrentPhotoFileID     *int64
	CurrentPhotoUploaderID *int64
}

// Participant is one member of a chat.
type Participant struct {
	UserID    int64
	InviterID int64
	Date      time.Time
	Admin     bool
}

// ChatRemovalEvent is the durable, PTS-neutral dialog removal sent to one
// member when a basic group is deleted.
type ChatRemovalEvent struct {
	OwnerID int64
	ChatID  int64
	Version int
}

// ChatDeletion separates normal PTS-bearing message deletions from the
// PTS-neutral participant removal markers.
type ChatDeletion struct {
	OwnerPts      map[int64]int
	RemovalEvents []ChatRemovalEvent
}

// ChatPinSnapshot contains one committed pin state and each member's copy as
// observed by the same database statement.
type ChatPinSnapshot struct {
	Pinned     bool
	Recipients []ChatPinRecipient
}

// ChatPinRecipient identifies a member and, when it exists, their local copy of
// the selected pin.
type ChatPinRecipient struct {
	UserID  int64
	LocalID int64
	HasCopy bool
}

// ChatPinChange reports what a pin or unpin recorded. Changed is false when
// the chat already had the requested pin state; then nothing was written.
// MessageID is the affected message (the new pin, or the cleared one) as the
// creator's local id. OwnerPts holds the pts of the event recorded for each
// member who holds a copy of it. OwnerMessageIDs holds their local IDs.
type ChatPinChange struct {
	Changed         bool
	MessageID       int32
	OwnerPts        map[int64]int
	OwnerMessageIDs map[int64]int64
}

func chatFromRow(r db.Chat) Chat {
	return Chat{
		ID:                     r.ID,
		Title:                  r.Title,
		CreatorID:              r.CreatorID,
		Version:                int(r.Version),
		TTLPeriod:              int(r.TtlPeriod),
		Date:                   r.Date.Time,
		PinnedMessageID:        r.PinnedMessageID,
		DefaultBannedRights:    r.DefaultBannedRights,
		CurrentPhotoFileID:     r.CurrentPhotoFileID,
		CurrentPhotoUploaderID: r.CurrentPhotoUploaderID,
	}
}

// ErrChatPhotoUnavailable is the uniform result for a missing, foreign,
// unstored, invalid, or previously referenced upload. Those states do not
// describe an eligible fresh photo for this selection operation.
var ErrChatPhotoUnavailable = errors.New("chat photo upload unavailable")

// CreateChat creates a chat owned by creatorID with the creator and each
// live, unblocked memberID as participants, all in one transaction. Duplicate ids in
// memberIDs and creatorID appearing in memberIDs are deduped rather than
// rejected. ErrChatFull if the deduped requested member count exceeds
// maxChatParticipants; no rows are written then.
func (s *Store) CreateChat(ctx context.Context, creatorID int64, title string, memberIDs []int64) (Chat, error) {
	// The cap bounds the allocation, not just the transaction: memberIDs arrives
	// from a client vector and is only capped at the transport frame size, so
	// neither the deduped set nor its index may be sized from it. The set only
	// grows, so stopping at the first id past the cap decides ErrChatFull on the
	// same condition the full scan would.
	members := make([]int64, 0, maxChatParticipants+1)
	seen := make(map[int64]bool, maxChatParticipants+1)
	members = append(members, creatorID)
	seen[creatorID] = true
	for _, id := range memberIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		members = append(members, id)
		if len(members) > maxChatParticipants {
			return Chat{}, ErrChatFull
		}
	}

	tx, err := s.begin(ctx)
	if err != nil {
		return Chat{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	// There is no chats row lock here: the chat does not exist yet. The block
	// check runs in this transaction before any participant row is written, so a
	// block committed before this check cannot be missed. Two accepted residuals
	// are recorded on the issue rather than closed here: a block committing
	// after this read may lose, because closing the window would need owner
	// advisory locks that any caller could hold for a transaction by naming 200
	// arbitrary ids; and a blocked invitee is reported as a MissingInvitee, which
	// a creator who already resolved that invitee can read as a block.
	filtered := members[:0]
	for _, id := range members {
		if id != creatorID {
			blocked, err := qtx.IsBlocked(ctx, db.IsBlockedParams{
				BlockerID: id,
				BlockedID: creatorID,
			})
			if err != nil {
				return Chat{}, fmt.Errorf("check blocked invitee %d: %w", id, err)
			}
			if blocked {
				continue
			}
		}
		filtered = append(filtered, id)
	}
	// Lock only block-eligible accounts, in user ID order. A tombstone
	// either wins before this read or waits for the membership commit.
	members, err = qtx.LockChatCreationUsers(ctx, filtered)
	if err != nil {
		return Chat{}, fmt.Errorf("lock initial chat members: %w", err)
	}
	if !slices.Contains(members, creatorID) {
		return Chat{}, ErrNotMember
	}

	row, err := qtx.InsertChat(ctx, db.InsertChatParams{Title: title, CreatorID: creatorID})
	if err != nil {
		return Chat{}, fmt.Errorf("insert chat: %w", err)
	}
	for _, id := range members {
		if err = qtx.InsertChatParticipant(ctx, db.InsertChatParticipantParams{
			ChatID: row.ID, UserID: id, InviterID: creatorID,
		}); err != nil {
			return Chat{}, fmt.Errorf("insert participant %d: %w", id, err)
		}
	}

	if err = tx.Commit(ctx); err != nil {
		return Chat{}, fmt.Errorf("commit: %w", err)
	}
	return chatFromRow(row), nil
}

// ChatByID returns one chat; ok=false when absent.
func (s *Store) ChatByID(ctx context.Context, chatID int64) (Chat, bool, error) {
	r, err := s.q.ChatByID(ctx, chatID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Chat{}, false, nil
	case err != nil:
		return Chat{}, false, fmt.Errorf("chat by id: %w", err)
	}
	return chatFromRow(r), true, nil
}

// Participants lists the chat's members ordered by user_id ascending.
func (s *Store) Participants(ctx context.Context, chatID int64) ([]Participant, error) {
	rows, err := s.q.ChatParticipants(ctx, chatID)
	if err != nil {
		return nil, fmt.Errorf("chat participants: %w", err)
	}
	out := make([]Participant, len(rows))
	for i, r := range rows {
		out[i] = Participant{UserID: r.UserID, InviterID: r.InviterID, Date: r.Date.Time, Admin: r.IsAdmin}
	}
	return out, nil
}

// IsMember reports whether userID is a participant of chatID. This is the whole
// authorization boundary for the chat RPCs: an unknown chat id and a non-member
// both report false, and nothing but a chat_participants row makes it true.
func (s *Store) IsMember(ctx context.Context, chatID, userID int64) (bool, error) {
	ok, err := s.q.IsChatMember(ctx, db.IsChatMemberParams{ChatID: chatID, UserID: userID})
	if err != nil {
		return false, fmt.Errorf("is chat member: %w", err)
	}
	return ok, nil
}

// chatMutation is the open transaction a membership change runs in: the chats
// row locked FOR UPDATE and the member set read under that lock. Its operation
// acquires the needed advisory locks after checking operation-specific authority.
type chatMutation struct {
	tx                  Tx
	qtx                 Querier
	chat                db.Chat
	creatorID           int64
	defaultBannedRights []string
	members             []int64        // ascending, as read under the chats row lock
	seen                map[int64]bool // membership of members, for O(1) tests
	admins              map[int64]bool // admin status of members, read under the same lock
}

func (m *chatMutation) canChangeInfo(callerID int64) bool {
	return callerID == m.creatorID || !hasChatRight(m.defaultBannedRights, "change_info")
}

// CheckChatPhotoEditPermission is the early authorization check for a photo
// upload. The upload assembly runs after it with no chat or owner lock held;
// SetChatPhoto repeats this check at the final mutation serialization point.
func (s *Store) CheckChatPhotoEditPermission(ctx context.Context, chatID, callerID int64) error {
	m, err := s.beginChatMutation(ctx, chatID, callerID)
	if err != nil {
		return err
	}
	defer func() { _ = m.tx.Rollback(ctx) }() //nolint:errcheck // read-only preflight
	if !m.canChangeInfo(callerID) {
		return ErrChatAdminRequired
	}
	return nil
}

// ChatEdit keeps the chat version and roster from the same locked edit.
// Deleted members remain in the roster but receive no service message.
type ChatEdit struct {
	Chat

	MemberIDs []int64
}

func (m *chatMutation) edit(row db.Chat) ChatEdit {
	return ChatEdit{Chat: chatFromRow(row), MemberIDs: m.members}
}

// SetChatPhoto replaces or clears a basic group's current photo and stores one
// immutable service-message copy per member in the same transaction. fileID is
// zero to clear. A changed selection bumps the chat version and every recipient's
// local message id, event and PTS together; an authorized retry of the same
// selection, or a clear of an already-empty selection, is a no-op.
//
// A replacement accepts only a caller-owned, validated, stored photo that has
// no prior media, gallery, grant, receipt, or chat reference. The upload assembly
// caller must run before this method, so JPEG and blob I/O never hold chat or
// member-owner locks. The final eligibility check runs after those locks and
// holds the terminal file reference lock through commit.
func (s *Store) SetChatPhoto(ctx context.Context, chatID, callerID, fileID int64) (changed bool, chat ChatEdit, sender Message, perOwner map[int64]int, err error) {
	m, err := s.beginChatMutation(ctx, chatID, callerID)
	if err != nil {
		return false, ChatEdit{}, Message{}, nil, err
	}
	defer func() { _ = m.tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit

	if !m.canChangeInfo(callerID) {
		return false, ChatEdit{}, Message{}, nil, ErrChatAdminRequired
	}
	if fileID < 0 {
		return false, ChatEdit{}, Message{}, nil, ErrChatPhotoUnavailable
	}

	if fileID == 0 {
		if m.chat.CurrentPhotoFileID == nil {
			return false, m.edit(m.chat), Message{}, nil, nil
		}
	} else if m.chat.CurrentPhotoFileID != nil && *m.chat.CurrentPhotoFileID == fileID {
		if m.chat.CurrentPhotoUploaderID == nil || *m.chat.CurrentPhotoUploaderID != callerID {
			return false, ChatEdit{}, Message{}, nil, ErrChatPhotoUnavailable
		}
		return false, m.edit(m.chat), Message{}, nil, nil
	}

	// Authority was decided before the recipient-sized lock set. Keep the lock
	// order chat row -> sorted member-owner keys -> terminal file row.
	if err = m.lockOwners(ctx); err != nil {
		return false, ChatEdit{}, Message{}, nil, err
	}
	action := ChatActionEditPhoto
	var fileIDValue, uploaderIDValue *int64
	if fileID == 0 {
		action = ChatActionDeletePhoto
	} else {
		_, err = m.qtx.LockPhotoFileForAttach(ctx, db.LockPhotoFileForAttachParams{
			FileID: fileID, UploaderID: callerID,
		})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return false, ChatEdit{}, Message{}, nil, ErrChatPhotoUnavailable
		case err != nil:
			return false, ChatEdit{}, Message{}, nil, fmt.Errorf("lock chat photo upload: %w", err)
		}
		_, err = m.qtx.FreshPhotoFileForAttach(ctx, db.FreshPhotoFileForAttachParams{
			FileID: fileID, UploaderID: callerID,
		})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return false, ChatEdit{}, Message{}, nil, ErrChatPhotoUnavailable
		case err != nil:
			return false, ChatEdit{}, Message{}, nil, fmt.Errorf("check chat photo eligibility: %w", err)
		}
		fileIDValue = &fileID
		uploaderIDValue = &callerID
	}

	row, err := m.qtx.SetChatCurrentPhoto(ctx, db.SetChatCurrentPhotoParams{
		ID: chatID, CurrentPhotoFileID: fileIDValue, CurrentPhotoUploaderID: uploaderIDValue,
	})
	if err != nil {
		return false, ChatEdit{}, Message{}, nil, fmt.Errorf("set chat current photo: %w", err)
	}
	sender, perOwner, _, err = fanOut(ctx, m.tx, m.qtx, s.log, FanOut{
		ChatID: chatID, FromID: callerID, Action: action, FileID: fileID,
		chatPhotoAuthorized: true,
	})
	if err != nil {
		return false, ChatEdit{}, Message{}, nil, err
	}
	if err = m.tx.Commit(ctx); err != nil {
		return false, ChatEdit{}, Message{}, nil, fmt.Errorf("commit chat photo: %w", err)
	}
	return true, m.edit(row), sender, perOwner, nil
}

// beginChatMutation opens the transaction AddChatUser, RemoveChatUser and
// SetChatTitle share, and is where their separate obligations are discharged
// once instead of three times.
//
// F4: the caller's membership is re-checked here, inside this transaction and
// under the chats row lock. The handler's check ran in a different transaction
// and is an early error only — a caller removed in the window between the two
// would otherwise get one action through. It is also the only membership check
// these mutations get downstream: fanOut deliberately skips the sender check for
// a non-zero Action, so that a self-removal can announce itself. An outsider is
// filtered out before the row lock is taken, but that filter decides nothing —
// see both comments in the body. The locked creator id is returned with the
// mutation so RemoveChatUser and SetChatTitle make their authority decisions
// under the same lock as their writes.
//
// No owner advisory lock is taken here. The operation-specific authority checks
// must run first, so a refused member cannot hold a lock set proportional to
// the chat size. An authorized operation then calls chatMutation.lockOwners
// once with every owner it will touch, including any added or removed user,
// before mutation and fan-out. Taking that whole set in one sorted pass is what
// keeps concurrent removals from deadlocking; removeParticipant and fanOut only
// reacquire subsets of the already-held set.
//
// The caller owns the transaction from here: it must roll back or commit.
func (s *Store) beginChatMutation(ctx context.Context, chatID, callerID int64) (*chatMutation, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	qtx := s.queriesForTx(tx)

	ok := false
	defer func() {
		if !ok {
			_ = tx.Rollback(ctx) //nolint:errcheck // best effort on the error path
		}
	}()

	// Early reject, ahead of the chats row lock. A caller who takes that lock
	// holds it for the rest of the transaction, so letting a non-member reach it
	// hands an outsider two things: the members' own renames, adds and removals
	// serialised behind them, and a wait whose length answers whether the chat
	// exists — the timing half of the oracle the uniform ErrNotMember closes.
	// This is a filter and not the authorization decision: it reads outside the
	// row lock, so a caller removed after it passes still gets through, and the
	// re-check below decides. Same error either way, so an absent chat stays
	// indistinguishable from one the caller is not in.
	member, err := qtx.IsChatMember(ctx, db.IsChatMemberParams{ChatID: chatID, UserID: callerID})
	if err != nil {
		return nil, fmt.Errorf("is chat member: %w", err)
	}
	if !member {
		return nil, ErrNotMember
	}

	// An absent chat and a chat the caller is not in report the same error, as
	// fanOut does: the pair is what keeps chat ids unprobeable over a dense id
	// space, and a distinct "no such chat" here would reopen that oracle from the
	// mutation side.
	chat, err := qtx.ChatByIDForUpdate(ctx, chatID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotMember
	} else if err != nil {
		return nil, fmt.Errorf("lock chat: %w", err)
	}

	// Read under the lock, and this is the membership authorization decision. Store.Participants
	// and Store.IsMember run on the pool, outside this transaction's snapshot and
	// outside the row lock, so a re-check through either would be decoration — and
	// so would the early reject above if it were read as replacing this one. It
	// runs on qtx and still ahead of the lock, which is what makes it a filter:
	// it can turn away a caller who was never a member, and nothing else.
	parts, err := qtx.ChatParticipants(ctx, chatID)
	if err != nil {
		return nil, fmt.Errorf("chat participants: %w", err)
	}
	m := &chatMutation{
		tx:                  tx,
		qtx:                 qtx,
		chat:                chat,
		creatorID:           chat.CreatorID,
		defaultBannedRights: chat.DefaultBannedRights,
		members:             make([]int64, len(parts)),
		seen:                make(map[int64]bool, len(parts)),
		admins:              make(map[int64]bool, len(parts)),
	}
	for i, p := range parts {
		m.members[i] = p.UserID
		m.seen[p.UserID] = true
		m.admins[p.UserID] = p.IsAdmin
	}
	if !m.seen[callerID] {
		return nil, ErrNotMember
	}
	if err := requireLiveUsers(ctx, qtx, ErrNotMember, callerID); err != nil {
		return nil, err
	}

	ok = true
	return m, nil
}

// SetChatAdmin changes one participant's basic-group administrator status and
// records its versioned event in the same transaction.
func (s *Store) SetChatAdmin(ctx context.Context, chatID, targetID, callerID int64, isAdmin bool) (bool, int64, error) {
	m, err := s.beginChatMutation(ctx, chatID, callerID)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = m.tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit

	if callerID != m.creatorID {
		return false, 0, ErrChatAdminRequired
	}
	if targetID == m.creatorID {
		return false, 0, ErrChatAdminTargetCreator
	}
	if !m.seen[targetID] {
		return false, 0, ErrChatTargetNotMember
	}
	if m.admins[targetID] == isAdmin {
		return false, 0, nil
	}
	recipients, err := liveChatOwners(ctx, m.qtx, m.members, callerID)
	if err != nil {
		return false, 0, err
	}
	updated, err := m.qtx.SetChatParticipantAdmin(ctx, db.SetChatParticipantAdminParams{
		ChatID: chatID, UserID: targetID, IsAdmin: isAdmin,
	})
	if err != nil {
		return false, 0, fmt.Errorf("set chat participant admin: %w", err)
	}
	if updated != 1 {
		return false, 0, fmt.Errorf("set chat participant admin: updated %d rows, want 1", updated)
	}
	chat, err := m.qtx.BumpChatVersion(ctx, chatID)
	if err != nil {
		return false, 0, fmt.Errorf("bump chat version: %w", err)
	}
	event, err := m.qtx.InsertChatAdminEvent(ctx, db.InsertChatAdminEventParams{
		ChatID: chatID, UserID: targetID, IsAdmin: isAdmin, Version: chat.Version,
	})
	if err != nil {
		return false, 0, fmt.Errorf("insert chat admin event: %w", err)
	}
	if err := m.qtx.UpsertChatAdminEventRecipients(ctx, db.UpsertChatAdminEventRecipientsParams{
		ChatID:   chatID,
		TargetID: targetID,
		EventID:  event.ID,
		OwnerIds: recipients,
	}); err != nil {
		return false, 0, fmt.Errorf("upsert chat admin event recipients: %w", err)
	}
	if err := m.qtx.UpsertChatAdminStateMarkers(ctx, db.UpsertChatAdminStateMarkersParams{
		ChatID:   chatID,
		TargetID: targetID,
		EventID:  event.ID,
		OwnerIds: recipients,
	}); err != nil {
		return false, 0, fmt.Errorf("upsert chat admin state markers: %w", err)
	}
	if err := m.tx.Commit(ctx); err != nil {
		return false, 0, fmt.Errorf("commit: %w", err)
	}
	return true, event.ID, nil
}

// lockOwners acquires every owner lock this mutation will touch in one sorted
// pass. Callers must invoke it only after their operation-specific authority
// checks and before any write or fan-out.
func (m *chatMutation) lockOwners(ctx context.Context, extra ...int64) error {
	return lockOwners(ctx, m.tx, append(append([]int64(nil), m.members...), extra...)...)
}

// liveChatOwners filters the recipient set before delivery,
// including when deletion commits between creation and its announcement.
func liveChatOwners(ctx context.Context, q Querier, owners []int64, senderID int64) ([]int64, error) {
	live, err := q.LiveUserIDs(ctx, owners)
	if err != nil {
		return nil, fmt.Errorf("load live chat members: %w", err)
	}
	if !slices.Contains(live, senderID) {
		return nil, ErrNotMember
	}
	return live, nil
}

// removeParticipant deletes one chat_participants row and takes that user's
// per-owner advisory lock in the same transaction. It is the only path in the
// tree that deletes a chat_participants row, and that is the point.
//
// The invariant is: any transaction that deletes U's chat_participants row holds
// lockOwners(U) in that same transaction. EditMessage and DeleteMessages filter a
// chat message's copy set against the current member set so a member removed
// after the send keeps a frozen copy and receives no further content — and they
// take no chats row lock. Their membership read is authoritative for exactly one
// reason: a removal is assumed to hold the removed user's advisory lock, so it
// either committed before that read or is blocked behind the edit until the edit
// commits. A removal that commits without that lock lets an in-flight edit read a
// member set still containing U, then write edited content and a pts bump into
// U's row after U was removed — content delivered to a non-member.
//
// The obligation is on the delete, not on any announcement. Stated as "a removal
// announces with Extra" it breaks silently whenever a removal and its
// announcement split across transactions, whenever a removal path announces
// nothing (chat or account deletion, a purge, a self-leave someone decides needs
// no service message), or whenever an announcement's owner set omits U. Binding
// it to the delete survives all three.
//
// Advisory locks here are pg_advisory_xact_lock, held to commit, so the order of
// the delete and the announcement within the transaction does not matter. The
// caller must have acquired U along with every other owner in one sorted
// lockOwners pass — see chatMutation.lockOwners — because two acquisitions in one
// transaction is what reintroduces deadlock. The acquisition here is that set's
// subset and re-entrant; it is kept so the invariant holds for any future caller.
func removeParticipant(ctx context.Context, tx Tx, qtx Querier, chatID, userID int64) (bool, error) {
	if err := lockOwners(ctx, tx, userID); err != nil {
		return false, err
	}
	n, err := qtx.DeleteChatParticipant(ctx, db.DeleteChatParticipantParams{ChatID: chatID, UserID: userID})
	if err != nil {
		return false, fmt.Errorf("delete participant: %w", err)
	}
	return n > 0, nil
}

// AddChatUser adds target to the chat and announces it, in one transaction.
// added=false means target was already a member: nothing was written, no service
// message was emitted, and chats.version did not move.
func (s *Store) AddChatUser(ctx context.Context, chatID, target, callerID int64) (added bool, sender Message, perOwner map[int64]int, err error) {
	m, err := s.beginChatMutation(ctx, chatID, callerID)
	if err != nil {
		return false, Message{}, nil, err
	}
	defer func() { _ = m.tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	if !m.seen[target] && callerID != m.creatorID && hasChatRight(m.defaultBannedRights, "invite_users") {
		return false, Message{}, nil, ErrChatWriteForbidden
	}
	// Blocking is an authority decision, so a refused add must return before
	// taking any owner advisory lock. The authorized path below takes its full
	// owner set once, in the existing sorted order.
	if !m.seen[target] {
		blocked, err := m.qtx.IsBlocked(ctx, db.IsBlockedParams{
			BlockerID: target,
			BlockedID: callerID,
		})
		if err != nil {
			return false, Message{}, nil, fmt.Errorf("check blocked caller: %w", err)
		}
		if blocked {
			// A blocked add is the same refusal as every other add the caller
			// cannot make. Nothing has been written in this transaction yet.
			return false, Message{}, nil, ErrNotMember
		}
	}
	if err = m.lockOwners(ctx, target); err != nil {
		return false, Message{}, nil, err
	}
	if err := requireLiveUsers(ctx, m.qtx, ErrNotMember, callerID, target); err != nil {
		return false, Message{}, nil, err
	}
	if !m.seen[target] {
		blocked, err := m.qtx.IsBlocked(ctx, db.IsBlockedParams{
			BlockerID: target,
			BlockedID: callerID,
		})
		if err != nil {
			return false, Message{}, nil, fmt.Errorf("recheck blocked caller: %w", err)
		}
		if blocked {
			// A block that committed while this add waited for its owner locks
			// has the same uniform refusal as the pre-lock check.
			return false, Message{}, nil, ErrNotMember
		}
	}

	// Counting under the chats row lock is what stops two concurrent adds both
	// seeing 199. An add of an existing member changes no count, so it is not the
	// cap's business.
	if !m.seen[target] && len(m.members) >= maxChatParticipants {
		return false, Message{}, nil, ErrChatFull
	}
	n, err := m.qtx.InsertChatParticipantIfAbsent(ctx, db.InsertChatParticipantIfAbsentParams{
		ChatID: chatID, UserID: target, InviterID: callerID,
	})
	if err != nil {
		return false, Message{}, nil, fmt.Errorf("insert participant: %w", err)
	}
	if n == 0 {
		// Already a member: no version bump, no service message, no pts movement.
		if err = m.tx.Commit(ctx); err != nil {
			return false, Message{}, nil, fmt.Errorf("commit: %w", err)
		}
		return false, Message{}, nil, nil
	}
	if _, err = m.qtx.BumpChatVersion(ctx, chatID); err != nil {
		return false, Message{}, nil, fmt.Errorf("bump version: %w", err)
	}

	// target is in the member set by now, so their copy comes for free — and that
	// copy is what puts the chat in their dialog list.
	sender, perOwner, _, err = fanOut(ctx, m.tx, m.qtx, s.log, FanOut{
		ChatID: chatID, FromID: callerID, Action: ChatActionAddUser, ActionUserID: target,
	})
	if err != nil {
		return false, Message{}, nil, err
	}
	if err = m.tx.Commit(ctx); err != nil {
		return false, Message{}, nil, fmt.Errorf("commit: %w", err)
	}
	return true, sender, perOwner, nil
}

// RemoveChatUser removes target and announces it to the remaining members and to
// target, in one transaction. removed=false means target was not a member.
//
// target == callerID is allowed for non-creators: it is how leaving a chat works,
// and it is the case fanOut's F4 exception exists for — the announcement's sender
// is, by the time it is written, deliberately not a member. The creator is never
// removable, including by the creator itself.
func (s *Store) RemoveChatUser(ctx context.Context, chatID, target, callerID int64) (removed bool, sender Message, perOwner map[int64]int, err error) {
	m, err := s.beginChatMutation(ctx, chatID, callerID)
	if err != nil {
		return false, Message{}, nil, err
	}
	defer func() { _ = m.tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit

	// Only the creator may remove another member. Any member may leave, but the
	// creator is never removable, including by the creator itself.
	if target == m.creatorID || (callerID != m.creatorID && target != callerID) {
		return false, Message{}, nil, ErrNotMember
	}
	if err = m.lockOwners(ctx, target); err != nil {
		return false, Message{}, nil, err
	}

	if err := requireLiveUsers(ctx, m.qtx, ErrNotMember, callerID); err != nil {
		return false, Message{}, nil, err
	}
	removed, err = removeParticipant(ctx, m.tx, m.qtx, chatID, target)
	if err != nil {
		return false, Message{}, nil, err
	}
	if !removed {
		if err = m.tx.Commit(ctx); err != nil {
			return false, Message{}, nil, fmt.Errorf("commit: %w", err)
		}
		return false, Message{}, nil, nil
	}
	if _, err = m.qtx.BumpChatVersion(ctx, chatID); err != nil {
		return false, Message{}, nil, fmt.Errorf("bump version: %w", err)
	}

	// Extra carries the announcement to target, who is out of the member set by
	// now — without it the removed client shows the chat forever.
	sender, perOwner, _, err = fanOut(ctx, m.tx, m.qtx, s.log, FanOut{
		ChatID: chatID, FromID: callerID, Action: ChatActionDeleteUser,
		ActionUserID: target, Extra: []int64{target},
	})
	if err != nil {
		return false, Message{}, nil, err
	}
	if err = m.tx.Commit(ctx); err != nil {
		return false, Message{}, nil, fmt.Errorf("commit: %w", err)
	}
	return true, sender, perOwner, nil
}

// DeleteChat deactivates a basic chat and clears every live participant's
// message copies in one transaction. The creator check and member snapshot are
// made under the chats row lock, before the complete sorted owner-lock pass.
// Empty membership is the tombstone state: creators cannot leave, and the chats
// row remains so its id is never reused. Copies owned by former members are
// intentionally left frozen, matching group message revoke behavior.
func (s *Store) DeleteChat(ctx context.Context, chatID, callerID int64) (ChatDeletion, error) {
	if chatID <= 0 || callerID <= 0 {
		return ChatDeletion{}, ErrChatAdminRequired
	}
	// Refuse non-creators before taking the chat lock so a guessed ID cannot
	// make an outsider wait behind member mutations. Recheck under lock below.
	precheck, err := s.q.ChatByID(ctx, chatID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ChatDeletion{}, ErrChatAdminRequired
	case err != nil:
		return ChatDeletion{}, fmt.Errorf("check chat owner before deletion: %w", err)
	case precheck.CreatorID != callerID:
		return ChatDeletion{}, ErrChatAdminRequired
	}

	tx, err := s.begin(ctx)
	if err != nil {
		return ChatDeletion{}, fmt.Errorf("begin delete chat: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	chat, err := qtx.ChatByIDForUpdate(ctx, chatID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ChatDeletion{}, ErrChatAdminRequired
	case err != nil:
		return ChatDeletion{}, fmt.Errorf("lock chat for deletion: %w", err)
	case chat.CreatorID != callerID:
		return ChatDeletion{}, ErrChatAdminRequired
	}

	parts, err := qtx.ChatParticipants(ctx, chatID)
	if err != nil {
		return ChatDeletion{}, fmt.Errorf("list chat participants for deletion: %w", err)
	}
	if len(parts) == 0 {
		// The creator is never removable, so an empty chat is a completed delete.
		// Keep repeated calls successful and silent after the tombstone commit.
		if err := tx.Commit(ctx); err != nil {
			return ChatDeletion{}, fmt.Errorf("commit repeated chat deletion: %w", err)
		}
		return ChatDeletion{OwnerPts: map[int64]int{}}, nil
	}

	ownerIDs := make([]int64, len(parts))
	for i, part := range parts {
		ownerIDs[i] = part.UserID
	}
	if err := lockOwners(ctx, tx, ownerIDs...); err != nil {
		return ChatDeletion{}, err
	}
	live, err := liveDeleteOwners(ctx, qtx, ownerIDs, callerID, ErrChatAdminRequired)
	if err != nil {
		return ChatDeletion{}, err
	}
	if chat.CurrentPhotoFileID != nil {
		if _, err := qtx.ClearChatCurrentPhoto(ctx, chatID); err != nil {
			return ChatDeletion{}, fmt.Errorf("clear deleted chat photo: %w", err)
		}
	}

	copies, err := qtx.ChatMessageCopiesForDeletion(ctx, db.ChatMessageCopiesForDeletionParams{
		ChatID: chatID, OwnerIds: ownerIDs,
	})
	if err != nil {
		return ChatDeletion{}, fmt.Errorf("load current members' message copies: %w", err)
	}
	refs := make([]messageCopyRef, len(copies))
	for i, messageCopy := range copies {
		refs[i] = messageCopyRef{ownerID: messageCopy.OwnerID, localID: messageCopy.LocalID}
	}
	if err := s.lockPollsForDeletedMessageCopies(ctx, qtx, refs); err != nil {
		return ChatDeletion{}, err
	}
	// Lock the complete existing copy set before removeParticipant can fan out
	// service messages or the deletion loop reaches individual copies. This
	// keeps DeleteChat in the initializer's message-row-before-bucket order.
	if err := lockMessageCopiesForSearchPostings(ctx, qtx, refs); err != nil {
		return ChatDeletion{}, err
	}

	for _, part := range parts {
		removed, err := removeParticipant(ctx, tx, qtx, chatID, part.UserID)
		if err != nil {
			return ChatDeletion{}, fmt.Errorf("remove chat participant %d: %w", part.UserID, err)
		}
		if !removed {
			return ChatDeletion{}, fmt.Errorf("remove chat participant %d: row disappeared under chat lock", part.UserID)
		}
	}
	chat, err = qtx.BumpChatVersion(ctx, chatID)
	if err != nil {
		return ChatDeletion{}, fmt.Errorf("bump chat version after deletion: %w", err)
	}

	deletion := ChatDeletion{OwnerPts: make(map[int64]int, len(ownerIDs)), RemovalEvents: make([]ChatRemovalEvent, 0, len(ownerIDs))}
	for _, messageCopy := range copies {
		if !live[messageCopy.OwnerID] {
			continue
		}
		pts, changed, err := markMessageCopyDeleted(ctx, qtx, messageCopy.OwnerID, messageCopy.LocalID)
		if err != nil {
			return ChatDeletion{}, fmt.Errorf("delete chat message copy %d:%d: %w", messageCopy.OwnerID, messageCopy.LocalID, err)
		}
		if changed {
			deletion.OwnerPts[messageCopy.OwnerID] = pts
		}
	}

	// Removal is a durable PTS-neutral event because UpdateChatParticipantDelete
	// has no pts fields on the wire. Per-auth-key delivery and acknowledgement
	// state lets each client replay it until getDifference confirms its state.
	for _, ownerID := range ownerIDs {
		if live[ownerID] {
			event, err := qtx.InsertChatRemovalEvent(ctx, db.InsertChatRemovalEventParams{
				OwnerID: ownerID, ChatID: chatID, Version: chat.Version,
			})
			if err != nil {
				return ChatDeletion{}, fmt.Errorf("record chat removal for owner %d: %w", ownerID, err)
			}
			deletion.RemovalEvents = append(deletion.RemovalEvents, ChatRemovalEvent{
				OwnerID: ownerID, ChatID: chatID, Version: int(event.Version),
			})
		}
		if err := qtx.DeleteDialogForPeer(ctx, db.DeleteDialogForPeerParams{
			OwnerID: ownerID, PeerType: int16(PeerTypeChat), PeerID: chatID,
		}); err != nil {
			return ChatDeletion{}, fmt.Errorf("delete chat dialog for owner %d: %w", ownerID, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return ChatDeletion{}, fmt.Errorf("commit delete chat: %w", err)
	}
	return deletion, nil
}

// SetChatTitle renames the chat and announces it in one transaction. Current
// default rights authorize non-creators under the locked chat row.
func (s *Store) SetChatTitle(ctx context.Context, chatID, callerID int64, title string) (chat ChatEdit, sender Message, perOwner map[int64]int, err error) {
	m, err := s.beginChatMutation(ctx, chatID, callerID)
	if err != nil {
		return ChatEdit{}, Message{}, nil, err
	}
	defer func() { _ = m.tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit

	if !m.canChangeInfo(callerID) {
		return ChatEdit{}, Message{}, nil, ErrChatAdminRequired
	}
	if err = m.lockOwners(ctx); err != nil {
		return ChatEdit{}, Message{}, nil, err
	}

	if err := requireLiveUsers(ctx, m.qtx, ErrChatAdminRequired, m.creatorID, callerID); err != nil {
		return ChatEdit{}, Message{}, nil, err
	}
	row, err := m.qtx.SetChatTitle(ctx, db.SetChatTitleParams{ID: chatID, Title: title})
	if err != nil {
		return ChatEdit{}, Message{}, nil, fmt.Errorf("set title: %w", err)
	}
	sender, perOwner, _, err = fanOut(ctx, m.tx, m.qtx, s.log, FanOut{
		ChatID: chatID, FromID: callerID, Text: title, Action: ChatActionEditTitle,
	})
	if err != nil {
		return ChatEdit{}, Message{}, nil, err
	}
	if err = m.tx.Commit(ctx); err != nil {
		return ChatEdit{}, Message{}, nil, fmt.Errorf("commit: %w", err)
	}
	return m.edit(row), sender, perOwner, nil
}

// SetChatAbout replaces a basic chat's description. It uses the same locked
// change-info permission as SetChatTitle and returns the members at commit for
// live cache refresh notifications.
func (s *Store) SetChatAbout(ctx context.Context, chatID, callerID int64, about string) (bool, []int64, error) {
	m, err := s.beginChatMutation(ctx, chatID, callerID)
	if err != nil {
		return false, nil, err
	}
	defer func() { _ = m.tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit

	if !m.canChangeInfo(callerID) {
		return false, nil, ErrChatAdminRequired
	}
	current, err := m.qtx.ChatAboutByID(ctx, chatID)
	if err != nil {
		return false, nil, fmt.Errorf("get chat about: %w", err)
	}
	if current == about {
		return false, nil, nil
	}
	recipients, err := liveChatOwners(ctx, m.qtx, m.members, callerID)
	if err != nil {
		return false, nil, err
	}
	if about == "" {
		deleted, err := m.qtx.DeleteChatAbout(ctx, chatID)
		if err != nil {
			return false, nil, fmt.Errorf("delete chat about: %w", err)
		}
		if deleted != 1 {
			return false, nil, fmt.Errorf("delete chat about: deleted %d rows, want 1", deleted)
		}
	} else if err := m.qtx.SetChatAbout(ctx, db.SetChatAboutParams{ChatID: chatID, About: about}); err != nil {
		return false, nil, fmt.Errorf("set chat about: %w", err)
	}
	if _, err := m.qtx.BumpChatVersion(ctx, chatID); err != nil {
		return false, nil, fmt.Errorf("bump chat version: %w", err)
	}
	if err := m.tx.Commit(ctx); err != nil {
		return false, nil, fmt.Errorf("commit chat about: %w", err)
	}
	return true, recipients, nil
}

// SetChatDefaultBannedRights replaces a basic chat's default restriction set.
// Only the current creator may write it. Authorization and equality are both
// decided under the chat row lock, so an unauthorized caller never learns that
// a requested value is already stored. changed=false means the authorized
// request matched the stored set and wrote nothing.
func (s *Store) SetChatDefaultBannedRights(ctx context.Context, chatID, callerID int64, rights []string) (chat Chat, changed bool, err error) {
	m, err := s.beginChatMutation(ctx, chatID, callerID)
	if err != nil {
		return Chat{}, false, err
	}
	defer func() { _ = m.tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit

	if callerID != m.creatorID {
		return Chat{}, false, ErrNotMember
	}
	if sameDefaultBannedRights(m.defaultBannedRights, rights) {
		if err = m.tx.Commit(ctx); err != nil {
			return Chat{}, false, fmt.Errorf("commit unchanged default rights: %w", err)
		}
		return Chat{}, false, nil
	}

	row, err := m.qtx.SetChatDefaultBannedRights(ctx, db.SetChatDefaultBannedRightsParams{
		ID:                  chatID,
		DefaultBannedRights: rights,
	})
	if err != nil {
		return Chat{}, false, fmt.Errorf("set default banned rights: %w", err)
	}
	if err = m.tx.Commit(ctx); err != nil {
		return Chat{}, false, fmt.Errorf("commit default rights: %w", err)
	}
	return chatFromRow(row), true, nil
}

func sameDefaultBannedRights(a, b []string) bool {
	left := slices.Clone(a)
	right := slices.Clone(b)
	slices.Sort(left)
	slices.Sort(right)
	left = slices.Compact(left)
	right = slices.Compact(right)
	return slices.Equal(left, right)
}

// ChatsForUser returns every chat the user participates in.
func (s *Store) ChatsForUser(ctx context.Context, userID int64) ([]Chat, error) {
	rows, err := s.q.ChatsForUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("chats for user: %w", err)
	}
	out := make([]Chat, len(rows))
	for i, r := range rows {
		out[i] = chatFromRow(r)
	}
	return out, nil
}

// ChatPinnedMessage returns the current pinned message id for chatID.
// Returns nil when no message is pinned.
func (s *Store) ChatPinnedMessage(ctx context.Context, chatID int64) (*int32, error) {
	id, err := s.q.GetChatPinnedMessage(ctx, chatID)
	if err != nil {
		return nil, fmt.Errorf("chat pinned message: %w", err)
	}
	return id, nil
}

// ChatPinnedMessageForOwner resolves a chat's creator-owned pinned message to
// the requested member's local copy. Missing or deleted copies report
// found=false.
func (s *Store) ChatPinnedMessageForOwner(ctx context.Context, chatID, ownerID int64) (int64, bool, error) {
	id, err := s.q.ChatPinnedMessageForOwner(ctx, db.ChatPinnedMessageForOwnerParams{
		ChatID: chatID, OwnerID: ownerID, PeerType: int16(PeerTypeChat),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("chat pinned message for owner: %w", err)
	}
	return id, true, nil
}

// SearchPinnedChatMessageForOwner returns the active pinned message copy owned
// by ownerID, when that owner is still a chat participant. The creator's copy
// identifies the logical fan-out, but the returned message and local ID belong
// to ownerID. A non-empty query and offset narrow the pinned row as in search.
func (s *Store) SearchPinnedChatMessageForOwner(ctx context.Context, chatID, ownerID int64, query string, offsetID int64, limit int) ([]Message, error) {
	rows, err := s.q.SearchPinnedChatMessageForOwner(ctx, db.SearchPinnedChatMessageForOwnerParams{
		OwnerID:  ownerID,
		PeerType: int16(PeerTypeChat),
		ChatID:   chatID,
		Query:    query,
		OffsetID: offsetID,
		Lim:      int32(limit), //nolint:gosec // limit is a small validated page size
	})
	if err != nil {
		return nil, fmt.Errorf("search pinned chat message: %w", err)
	}
	return messagesFromRows(rows), nil
}

// ChatPinSnapshot returns the pin state and member-owned copies from one SQL
// statement, so a concurrent repin or unpin cannot change one recipient's
// notification midway through resolution.
func (s *Store) ChatPinSnapshot(ctx context.Context, chatID int64) (ChatPinSnapshot, error) {
	rows, err := s.q.ChatPinSnapshot(ctx, db.ChatPinSnapshotParams{
		ChatID: chatID, PeerType: int16(PeerTypeChat),
	})
	if err != nil {
		return ChatPinSnapshot{}, fmt.Errorf("chat pin snapshot: %w", err)
	}
	if len(rows) == 0 {
		return ChatPinSnapshot{}, nil
	}

	snapshot := ChatPinSnapshot{
		Pinned:     rows[0].PinnedMessageID != nil,
		Recipients: make([]ChatPinRecipient, len(rows)),
	}
	for i, row := range rows {
		recipient := ChatPinRecipient{UserID: row.UserID}
		if row.LocalID != nil {
			recipient.LocalID = *row.LocalID
			recipient.HasCopy = true
		}
		snapshot.Recipients[i] = recipient
	}
	return snapshot, nil
}

// SetChatPinnedMessage sets or clears the pinned message id on chatID.
// pinnedID names the caller-owned copy. It is translated through fanout_id to
// the creator-owned copy for storage. Passing nil clears the pin. Current
// default rights authorize non-creators under the locked chat row.
//
// When pinnedID is non-nil the message is validated inside this transaction:
// the caller's copy must exist, belong to chatID, and not be deleted. This
// prevents the TOCTOU window where a delete commits between an out-of-
// transaction check and the pin mutation.
//
// A change advances the pts of every member holding a copy of the affected
// message (the new pin, or the cleared one), deleted or not, by one and
// records an EventPin or EventUnpin naming that member's copy, so
// getDifference replays it. A request matching the current pin state records nothing and reports
// Changed false; the comparison runs under the chats row lock, so concurrent
// identical requests change the state, and spend pts, once.
//
// Returns the chat with its pinned_message_id and version.
// ErrNotMember when no chat exists or caller is not a member — indistinguishable
// on purpose to keep chat ids unprobeable.
// ErrChatAdminRequired when current default rights deny the member.
// ErrMessageInvalid when pinnedID names a message that does not exist, is
// deleted, does not belong to chatID, or has no live creator copy.
func (s *Store) SetChatPinnedMessage(ctx context.Context, chatID, callerID int64, pinnedID *int32) (chat Chat, change ChatPinChange, err error) {
	m, err := s.beginChatMutation(ctx, chatID, callerID)
	if err != nil {
		return Chat{}, ChatPinChange{}, err
	}
	defer func() { _ = m.tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	if callerID != m.creatorID && hasChatRight(m.defaultBannedRights, "pin_messages") {
		return Chat{}, ChatPinChange{}, ErrChatAdminRequired
	}
	if err = m.lockOwners(ctx); err != nil {
		return Chat{}, ChatPinChange{}, err
	}

	if err := requireLiveUsers(ctx, m.qtx, ErrChatAdminRequired, m.creatorID, callerID); err != nil {
		return Chat{}, ChatPinChange{}, err
	}
	current, err := m.qtx.GetChatPinnedMessage(ctx, chatID)
	if err != nil {
		return Chat{}, ChatPinChange{}, fmt.Errorf("read chat pin: %w", err)
	}

	// Validate the pinned message under the chats row lock so a concurrent
	// delete cannot slip between the check and the mutation.
	if pinnedID != nil {
		msg, err := m.qtx.MessageByOwnerLocal(ctx, db.MessageByOwnerLocalParams{
			OwnerID: callerID, LocalID: int64(*pinnedID),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return Chat{}, ChatPinChange{}, ErrMessageInvalid
		}
		if err != nil {
			return Chat{}, ChatPinChange{}, fmt.Errorf("validate chat pin: %w", err)
		}
		if msg.Deleted || PeerType(msg.PeerType) != PeerTypeChat || msg.PeerID != chatID {
			return Chat{}, ChatPinChange{}, ErrMessageInvalid
		}
		copies, err := m.qtx.MessagesByFanout(ctx, msg.FanoutID)
		if err != nil {
			return Chat{}, ChatPinChange{}, fmt.Errorf("resolve creator pin copy: %w", err)
		}
		var creatorLocalID int32
		for _, messageCopy := range copies {
			if messageCopy.OwnerID == m.creatorID && !messageCopy.Deleted && PeerType(messageCopy.PeerType) == PeerTypeChat && messageCopy.PeerID == chatID {
				creatorLocalID = int32(messageCopy.LocalID) //nolint:gosec // local_id fits int32 wire space
				break
			}
		}
		if creatorLocalID == 0 {
			return Chat{}, ChatPinChange{}, ErrMessageInvalid
		}
		pinnedID = &creatorLocalID
	}

	if pinStateEqual(current, pinnedID) {
		row, err := m.qtx.ChatByID(ctx, chatID)
		if err != nil {
			return Chat{}, ChatPinChange{}, fmt.Errorf("read chat: %w", err)
		}
		return chatFromRow(row), ChatPinChange{}, nil
	}

	row, err := m.qtx.SetChatPinnedMessage(ctx, db.SetChatPinnedMessageParams{
		ID: chatID, PinnedMessageID: pinnedID,
	})
	if err != nil {
		return Chat{}, ChatPinChange{}, fmt.Errorf("set chat pinned message: %w", err)
	}

	eventType, target := EventPin, pinnedID
	if pinnedID == nil {
		eventType, target = EventUnpin, current
	}
	copies, err := m.qtx.ChatPinEventCopies(ctx, db.ChatPinEventCopiesParams{
		CreatorID: m.creatorID, LocalID: int64(*target), PeerType: int16(PeerTypeChat), ChatID: chatID,
	})
	if err != nil {
		return Chat{}, ChatPinChange{}, fmt.Errorf("chat pin copies: %w", err)
	}
	change = ChatPinChange{Changed: true, MessageID: *target, OwnerPts: make(map[int64]int, len(copies)), OwnerMessageIDs: make(map[int64]int64, len(copies))}
	for _, c := range copies {
		pts, err := bumpPtsOnly(ctx, m.qtx, c.OwnerID)
		if err != nil {
			return Chat{}, ChatPinChange{}, fmt.Errorf("bump %d: %w", c.OwnerID, err)
		}
		if err = m.qtx.InsertEvent(ctx, db.InsertEventParams{OwnerID: c.OwnerID, Pts: pts, Type: int16(eventType), LocalID: c.LocalID}); err != nil {
			return Chat{}, ChatPinChange{}, fmt.Errorf("pin event %d: %w", c.OwnerID, err)
		}
		change.OwnerPts[c.OwnerID] = int(pts)
		change.OwnerMessageIDs[c.OwnerID] = c.LocalID
	}

	if err = m.tx.Commit(ctx); err != nil {
		return Chat{}, ChatPinChange{}, fmt.Errorf("commit: %w", err)
	}
	return chatFromRow(row), change, nil
}

// pinStateEqual reports whether a stored pin and a requested one are the same
// state: both cleared, or both naming the same message.
func pinStateEqual(current, requested *int32) bool {
	if current == nil || requested == nil {
		return current == nil && requested == nil
	}
	return *current == *requested
}
