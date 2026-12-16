package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// Secret chat lifecycle states, matching the secret_chats.state CHECK constraint.
// 'discarded' is terminal: nothing leaves it, and the id is never reused.
const (
	SecretChatRequested = "requested"
	SecretChatActive    = "active"
	SecretChatDiscarded = "discarded"
)

// MaxOutstandingSecretChats caps how many 'requested' rows one account may hold
// as admin. Each pending row is a durable allocation plus a push to the
// responder, so an uncapped requestEncryption is a spam and storage amplifier on
// an authenticated endpoint. Inbound requests are not counted: the cap must not
// let one account exhaust another's ability to start chats.
//
// The cap is not a rate bound. It counts pending rows, so a request that is
// discarded on the same iteration frees a slot and the loop keeps producing rows
// forever. The per-account budgets below are what bound row production.
const MaxOutstandingSecretChats = 10

// Rate-limit surfaces the two lifecycle mutations charge. They are named here
// because the charge lives inside these mutations' transactions, not in the
// handler.
const (
	// RequestEncryptionRateLimitSurface budgets new 'requested' rows per account.
	RequestEncryptionRateLimitSurface = "secret_chat_request"
	// DiscardEncryptionRateLimitSurface budgets state-changing discards per
	// account. It is separate from the request surface so a spent request
	// allowance can never block cleanup.
	DiscardEncryptionRateLimitSurface = "secret_chat_discard"
)

// Sentinel errors returned by the secret chat methods.
var (
	// ErrSecretChatsTooMany is returned when a request would take the caller
	// past MaxOutstandingSecretChats.
	ErrSecretChatsTooMany = errors.New("too many outstanding secret chat requests")
	// ErrSecretChatNotFound is returned when no secret_chats row has that id.
	ErrSecretChatNotFound = errors.New("secret chat not found")
	// ErrSecretChatStale is returned when a guarded transition matched no row:
	// the chat is no longer in the state the transition requires, or the caller
	// is not the party allowed to make it.
	ErrSecretChatStale = errors.New("secret chat state changed")
)

// SecretChat is one key-exchange row. GAHash, GA, GAOrB are nil until the step
// that fills them; KeyFingerprint is zero until accept.
type SecretChat struct {
	ID             int32
	AdminID        int64
	ParticipantID  int64
	State          string
	GAHash         []byte
	GA             []byte
	GAOrB          []byte
	KeyFingerprint int64
	RandomID       int64
	Date           time.Time
	// Withheld marks a request from a user the participant had blocked when
	// it was made. It is set at insert and never changes.
	Withheld bool
}

func secretChatFromRow(r db.SecretChat) SecretChat {
	c := SecretChat{
		ID:            r.ID,
		AdminID:       r.AdminID,
		ParticipantID: r.ParticipantID,
		State:         r.State,
		GAHash:        r.GAHash,
		GA:            r.GA,
		GAOrB:         r.GAOrB,
		RandomID:      r.RandomID,
		Date:          r.Date.Time,
		Withheld:      r.Withheld,
	}
	if r.KeyFingerprint != nil {
		c.KeyFingerprint = *r.KeyFingerprint
	}
	return c
}

// Party reports whether userID is one of the chat's two participants. Every
// authorization decision on a secret chat is this membership plus, where the
// step is one-sided, an explicit comparison against AdminID or ParticipantID.
func (c SecretChat) Party(userID int64) bool {
	return userID == c.AdminID || userID == c.ParticipantID
}

// Visible reports whether userID may see the chat at all: a party, other than
// the participant of a withheld request, who must never learn it existed.
func (c SecretChat) Visible(userID int64) bool {
	if c.Withheld && userID == c.ParticipantID {
		return false
	}
	return c.Party(userID)
}

// Other returns the id of the party that is not userID. It is what a push is
// addressed to, so it is only meaningful for a userID that is a party.
func (c SecretChat) Other(userID int64) int64 {
	if userID == c.AdminID {
		return c.ParticipantID
	}
	return c.AdminID
}

// CreateSecretChatRequest allocates a chat id and writes the 'requested' row for
// adminID, storing both g_a and its SHA-256. It returns ErrSecretChatsTooMany
// when adminID already holds MaxOutstandingSecretChats outstanding requests,
// and ErrYouBlockedUser, before anything is charged or written, when adminID
// has blocked participantID. When participantID has blocked adminID the row is
// written withheld: adminID's answer, dedup, cap and budget are unchanged, and
// the participant never sees it.
//
// budget is the per-account allowance for creating rows, charged inside this
// transaction; a zero RateLimitConfig leaves the call unbudgeted. The order
// inside the transaction is deliberate: dedup, then the block decision, then the
// outstanding cap, then the charge, then the id allocation and the insert. Only an
// otherwise valid new row pays. A dedup hit, a block refusal and a cap refusal
// leave the budget counter untouched, and a refusal from the budget rolls its
// charge back. SQLite allocates the ID in this transaction only after every
// refusal and the budget charge have passed. The returned ID is not exposed
// unless the row and sequence update commit together. Dedup comes before the
// block decision so a resend returns the stored answer, withheld or not,
// whatever the block state is now.
//
// When randomID is non-zero, a prior row with the same (adminID, randomID) is
// returned instead of creating a new one. This implements client-side dedup: a
// retried requestEncryption with the same random_id reuses the original row,
// fires no second push, and consumes no additional cap or budget.
//
// The transaction takes lockOwners(adminID, participantID), the sorted pair
// lock BlockUser and UnblockUser take, so the block decision is ordered against
// every block change on the pair. It includes the lock on adminID, so
// concurrent requests from one account still cannot each read the same
// pre-insert count and commit past the cap. The locks are released at commit
// and never taken by the message fan-out, so they take no position relative to
// writeMu in internal/mtproto/send.go. The counter row lock the charge takes is
// acquired after them and is the last lock this transaction takes.
func (s *Store) CreateSecretChatRequest(ctx context.Context, adminID, participantID int64, gA, gAHash []byte, randomID int64, budget RateLimitConfig) (SecretChat, bool, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return SecretChat{}, false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit

	if err := lockOwners(ctx, tx, adminID, participantID); err != nil {
		return SecretChat{}, false, err
	}
	qtx := s.queriesForTx(tx)

	// Dedup lookup: if the caller already has a 'requested' row with this
	// random_id, return it. Skips cap check and insert.
	if randomID != 0 {
		existing, err := qtx.GetSecretChatByAdminRandomID(ctx, db.GetSecretChatByAdminRandomIDParams{
			AdminID:  adminID,
			RandomID: randomID,
		})
		if err == nil {
			if rbErr := tx.Rollback(ctx); rbErr != nil {
				return SecretChat{}, false, fmt.Errorf("rollback after dedup: %w", rbErr)
			}
			return secretChatFromRow(existing), true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return SecretChat{}, false, fmt.Errorf("dedup lookup: %w", err)
		}
	}

	withheld, err := withholdDirectSend(ctx, qtx, adminID, participantID)
	if err != nil {
		return SecretChat{}, false, err
	}

	outstanding, err := qtx.CountRequestedSecretChats(ctx, adminID)
	if err != nil {
		return SecretChat{}, false, fmt.Errorf("count requested: %w", err)
	}
	if outstanding >= MaxOutstandingSecretChats {
		return SecretChat{}, false, ErrSecretChatsTooMany
	}

	// The charge is taken only now, after every pre-existing refusal has had its
	// chance to return, and before the id is allocated. A denial here rolls the
	// transaction back with nothing spent and nothing written.
	if err := s.consumeRateLimitTx(ctx, qtx, adminID, RequestEncryptionRateLimitSurface, budget, 1); err != nil {
		return SecretChat{}, false, err
	}

	var id int64
	if s.isSQLite() {
		allocator, ok := tx.(interface {
			allocateSQLiteSecretChatIDAfterCharge(context.Context) (int64, error)
		})
		if !ok {
			return SecretChat{}, false, errors.New("SQLite secret chat ID allocator is unavailable")
		}
		id, err = allocator.allocateSQLiteSecretChatIDAfterCharge(ctx)
	} else {
		id, err = qtx.NextSecretChatID(ctx)
	}
	if err != nil {
		return SecretChat{}, false, fmt.Errorf("next id: %w", err)
	}
	// Chat ids are int32 on the wire. Exhausting the sequence is not a client
	// error and must not be reported as one, so it fails loudly here rather than
	// as a truncated id.
	if id > math.MaxInt32 {
		return SecretChat{}, false, fmt.Errorf("secret chat id sequence exhausted: %d", id)
	}

	row, err := qtx.InsertSecretChat(ctx, db.InsertSecretChatParams{
		ID:            int32(id), //nolint:gosec // bounded above
		AdminID:       adminID,
		ParticipantID: participantID,
		GAHash:        gAHash,
		GA:            gA,
		RandomID:      randomID,
		Withheld:      withheld,
	})
	if err != nil {
		return SecretChat{}, false, fmt.Errorf("insert secret chat: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return SecretChat{}, false, fmt.Errorf("commit: %w", err)
	}
	return secretChatFromRow(row), false, nil
}

// SecretChatByID loads one chat. A missing row is ErrSecretChatNotFound.
func (s *Store) SecretChatByID(ctx context.Context, id int32) (SecretChat, error) {
	row, err := s.q.SecretChatByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return SecretChat{}, ErrSecretChatNotFound
	}
	if err != nil {
		return SecretChat{}, fmt.Errorf("secret chat by id: %w", err)
	}
	return secretChatFromRow(row), nil
}

// AcceptSecretChat moves a 'requested' chat to 'active' in one guarded
// statement, storing g_b and the acceptor's key fingerprint. participantID must
// be the responder; the initiator matches no row.
//
// ErrSecretChatStale means the guard rejected the transition — the chat was
// already accepted, already discarded, withheld, or the caller is not the
// responder. The
// guard, not a prior read, is what makes a replayed accept safe: a second one
// that succeeded would rewrite the fingerprint under a chat the initiator has
// already keyed.
func (s *Store) AcceptSecretChat(ctx context.Context, id int32, participantID int64, gB []byte, keyFingerprint int64) (SecretChat, error) {
	row, err := s.q.AcceptSecretChat(ctx, db.AcceptSecretChatParams{
		ID:             id,
		ParticipantID:  participantID,
		GAOrB:          gB,
		KeyFingerprint: &keyFingerprint,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return SecretChat{}, ErrSecretChatStale
	}
	if err != nil {
		return SecretChat{}, fmt.Errorf("accept secret chat: %w", err)
	}
	return secretChatFromRow(row), nil
}

// DiscardSecretChat moves a 'requested' or 'active' chat to 'discarded'. An
// already-discarded chat matches no row and reports ErrSecretChatStale, which
// the caller turns into the idempotent success discard owes a client.
//
// It deliberately does not check who the caller is: authorization is one rule
// (either party may discard) and belongs with the handler that already loaded
// the row to decide whom to notify. callerID is not an authorization check and
// decides nothing about the transition; it names whose budget the winning
// transition charges.
//
// budget is that allowance, charged inside the same transaction as the guarded
// UPDATE, after it. Ordering is what makes the replay safe: the
// UPDATE runs first, so a chat that is already discarded matches no row, the
// charge never runs, and the call is an uncharged idempotent success even with a
// spent budget. Only the caller that wins the transition pays. A refusal from the
// budget rolls the UPDATE back, leaving state and date exactly as they were.
func (s *Store) DiscardSecretChat(ctx context.Context, id int32, callerID int64, budget RateLimitConfig) (SecretChat, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return SecretChat{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	row, err := qtx.DiscardSecretChat(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		// Terminal already: no transition, so no charge and no budget needed.
		return SecretChat{}, ErrSecretChatStale
	}
	if err != nil {
		return SecretChat{}, fmt.Errorf("discard secret chat: %w", err)
	}
	if err := s.consumeRateLimitTx(ctx, qtx, callerID, DiscardEncryptionRateLimitSurface, budget, 1); err != nil {
		return SecretChat{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return SecretChat{}, fmt.Errorf("commit: %w", err)
	}
	return secretChatFromRow(row), nil
}

// EncryptedEvent is one per-recipient event row.
type EncryptedEvent struct {
	OwnerID  int64
	Qts      int
	ChatID   int32
	RandomID int64
	Bytes    []byte
	Date     time.Time
	// Withheld marks the answer to a new send withheld from a recipient who
	// blocked the sender. Nothing was stored for the recipient, so only
	// OwnerID, RandomID and Date are set. A dedup answer never sets it: a
	// resend reads the same answer whichever way the send went.
	Withheld bool
}

// EncryptedSend holds the inputs to SendEncryptedMessage.
type EncryptedSend struct {
	SenderID    int64
	RecipientID int64
	ChatID      int32
	RandomID    int64
	Data        []byte
}

// SendEncryptedMessage atomically inserts the encrypted payload for the
// recipient and increments their qts. Returns dup=true when the random_id
// was already answered (idempotent dedup); the returned event carries the
// original date. Returns dup=false on a new insert; the event carries the
// new qts.
//
// Every new send, delivered or withheld, records its dedup key and answer date
// in encrypted_send_answers. That record outlives the encrypted_events row,
// which the recipient's ack deletes, so a resend gets the original date
// whatever happened since, and its answer never reveals whether the recipient
// received the message or blocked the sender.
//
// When the recipient has blocked the sender, nothing is stored for the
// recipient and qts does not move: only the answer is recorded, and the event
// comes back with Withheld set and no qts. ErrYouBlockedUser, with nothing
// written, when the sender has blocked the recipient. Dedup runs before the
// block decision, so a resend returns the stored answer whatever the block
// state is now, and a withheld message is never delivered by a resend after an
// unblock.
//
// The transaction takes lockOwners(SenderID, RecipientID), the sorted pair
// lock BlockUser and UnblockUser take, so the block decision is ordered
// against every block change on the pair. It includes the lock on
// RecipientID, so concurrent sends to one recipient still serialise and the
// (owner_id, qts) primary key is never contended. The locks are released at
// commit and never taken by the message fan-out, so they take no position
// relative to writeMu in internal/mtproto/send.go. The transaction takes no
// other lock; the message_send rate limit is charged by the handler before it.
func (s *Store) SendEncryptedMessage(ctx context.Context, p EncryptedSend) (event EncryptedEvent, dup bool, err error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return EncryptedEvent{}, false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit

	if err := lockOwners(ctx, tx, p.SenderID, p.RecipientID); err != nil {
		return EncryptedEvent{}, false, err
	}
	qtx := s.queriesForTx(tx)

	existing, ok, err := encryptedAnswerByRandomID(ctx, qtx, p.RecipientID, p.RandomID)
	if err != nil {
		return EncryptedEvent{}, false, fmt.Errorf("dedup lookup: %w", err)
	}
	if ok {
		return existing, true, nil
	}

	withhold, err := withholdDirectSend(ctx, qtx, p.SenderID, p.RecipientID)
	if err != nil {
		return EncryptedEvent{}, false, err
	}
	if withhold {
		answer, err := qtx.InsertEncryptedSendAnswer(ctx, db.InsertEncryptedSendAnswerParams{
			RecipientID: p.RecipientID,
			RandomID:    p.RandomID,
		})
		if err != nil {
			return EncryptedEvent{}, false, fmt.Errorf("insert send answer: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return EncryptedEvent{}, false, fmt.Errorf("commit: %w", err)
		}
		withheld := encryptedAnswerFromRow(answer)
		withheld.Withheld = true
		return withheld, false, nil
	}

	row, err := qtx.InsertEncryptedEvent(ctx, db.InsertEncryptedEventParams{
		OwnerID:  p.RecipientID,
		ChatID:   p.ChatID,
		RandomID: p.RandomID,
		Bytes:    p.Data,
	})
	if err != nil {
		// The dedup lookup ran under the recipient lock, so a conflict on
		// (owner_id, random_id) here is a broken invariant, not a resend.
		return EncryptedEvent{}, false, fmt.Errorf("insert encrypted event: %w", err)
	}

	if _, err := qtx.InsertEncryptedSendAnswer(ctx, db.InsertEncryptedSendAnswerParams{
		RecipientID: p.RecipientID,
		RandomID:    p.RandomID,
		Date:        row.Date,
	}); err != nil {
		return EncryptedEvent{}, false, fmt.Errorf("insert send answer: %w", err)
	}

	if _, err := qtx.BumpQts(ctx, p.RecipientID); err != nil {
		return EncryptedEvent{}, false, fmt.Errorf("bump qts: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return EncryptedEvent{}, false, fmt.Errorf("commit: %w", err)
	}
	return encryptedEventFromRow(row), false, nil
}

// encryptedAnswerByRandomID returns the answer already given for
// (recipientID, randomID): the stored event while the recipient has not acked
// it, else the recorded answer. Events from before encrypted_send_answers
// existed have no answer row, so the event is read first.
func encryptedAnswerByRandomID(ctx context.Context, q Querier, recipientID, randomID int64) (EncryptedEvent, bool, error) {
	row, err := q.GetEncryptedEventByRandomID(ctx, db.GetEncryptedEventByRandomIDParams{
		OwnerID:  recipientID,
		RandomID: randomID,
	})
	if err == nil {
		return encryptedEventFromRow(row), true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return EncryptedEvent{}, false, fmt.Errorf("encrypted event: %w", err)
	}
	answer, err := q.GetEncryptedSendAnswer(ctx, db.GetEncryptedSendAnswerParams{
		RecipientID: recipientID,
		RandomID:    randomID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return EncryptedEvent{}, false, nil
	}
	if err != nil {
		return EncryptedEvent{}, false, fmt.Errorf("send answer: %w", err)
	}
	return encryptedAnswerFromRow(answer), true, nil
}

// EncryptedMessageByRandomID looks up the answer already given for the
// sender's random_id, delivered, acked or withheld. Returns ok=false when absent. It
// is the read half of the dedup token for encrypted sends, used by the handler
// to catch transport retries before the rate limit.
func (s *Store) EncryptedMessageByRandomID(ctx context.Context, recipientID, randomID int64) (EncryptedEvent, bool, error) {
	if randomID == 0 {
		return EncryptedEvent{}, false, nil
	}
	event, ok, err := encryptedAnswerByRandomID(ctx, s.q, recipientID, randomID)
	if err != nil {
		return EncryptedEvent{}, false, fmt.Errorf("encrypted message by random id: %w", err)
	}
	return event, ok, nil
}

// GetEncryptedEvent loads one event by its (ownerID, qts) primary key.
// Used by the push handler to build updateNewEncryptedMessage from a NOTIFY.
func (s *Store) GetEncryptedEvent(ctx context.Context, ownerID int64, qts int) (EncryptedEvent, error) {
	row, err := s.q.GetEncryptedEvent(ctx, db.GetEncryptedEventParams{
		OwnerID: ownerID,
		Qts:     int64(qts),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return EncryptedEvent{}, fmt.Errorf("encrypted event not found: owner=%d qts=%d", ownerID, qts)
	}
	if err != nil {
		return EncryptedEvent{}, fmt.Errorf("get encrypted event: %w", err)
	}
	return encryptedEventFromRow(row), nil
}

func encryptedEventFromRow(r db.EncryptedEvent) EncryptedEvent {
	return EncryptedEvent{
		OwnerID:  r.OwnerID,
		Qts:      int(r.Qts),
		ChatID:   r.ChatID,
		RandomID: r.RandomID,
		Bytes:    r.Bytes,
		Date:     r.Date.Time,
	}
}

func encryptedAnswerFromRow(r db.EncryptedSendAnswer) EncryptedEvent {
	return EncryptedEvent{
		OwnerID:  r.RecipientID,
		RandomID: r.RandomID,
		Date:     r.Date.Time,
	}
}

// SecretChatsAfterPosition returns secret-chat lifecycle rows after a date and
// optional ID watermark. Used by getDifference to deliver missed
// updateEncryption events in stable date/ID order.
func (s *Store) SecretChatsAfterPosition(ctx context.Context, userID int64, afterDate time.Time, afterID *int32) ([]SecretChat, error) {
	rows, err := s.q.SecretChatsAfterPosition(ctx, db.SecretChatsAfterPositionParams{
		UserID:    userID,
		AfterDate: pgtype.Timestamptz{Time: afterDate, Valid: true},
		AfterID:   afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("secret chats after position: %w", err)
	}
	out := make([]SecretChat, len(rows))
	for i, r := range rows {
		out[i] = secretChatFromRow(r)
	}
	return out, nil
}

// SecretChatsFromDate returns lifecycle rows at or after the start of a guarded
// replay overlap. The caller deduplicates versions acknowledged by this auth
// key's difference cursor.
func (s *Store) SecretChatsFromDate(ctx context.Context, userID int64, fromDate time.Time) ([]SecretChat, error) {
	rows, err := s.q.SecretChatsFromDate(ctx, db.SecretChatsFromDateParams{
		UserID:   userID,
		FromDate: pgtype.Timestamptz{Time: fromDate, Valid: true},
	})
	if err != nil {
		return nil, fmt.Errorf("secret chats from date: %w", err)
	}
	out := make([]SecretChat, len(rows))
	for i, row := range rows {
		out[i] = secretChatFromRow(row)
	}
	return out, nil
}
