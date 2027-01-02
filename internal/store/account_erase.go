package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// UsernameHoldPeriod is how long an erased account's username stays
// unclaimable, counted from the deletion time.
const UsernameHoldPeriod = 90 * 24 * time.Hour

var (
	// ErrUserNotFound is returned when no account has the requested id.
	ErrUserNotFound = errors.New("user not found")
	// ErrEraseServerAdministrator refuses to erase the server administrator:
	// the election is one-shot, so the server could never elect another.
	ErrEraseServerAdministrator = errors.New("server administrator account cannot be erased")
)

// EraseAccount erases userID as of deletedAt in one transaction. The users row
// stays as a tombstone so the id is never reused, and other accounts keep their
// own copies of everything. Erasing an erased account changes nothing, so the
// username hold stays counted from the first deletion time.
//
// ErrUserNotFound, ErrBotAccount and ErrEraseServerAdministrator refuse the
// request with nothing written.
//
// Lock order: the account's owner lock first, which every send, add and join for
// the account also takes, then the username row before the users row, as a
// username change does. The users update comes before any read of what the
// account owns, because it is what initial basic-chat membership and key
// binding, which take no owner lock, wait on.
func (s *Store) EraseAccount(ctx context.Context, userID int64, deletedAt time.Time) error {
	return s.eraseAccount(ctx, userID, deletedAt, erasureOutbox{mode: erasureUnrecorded})
}

// EraseAccountRecorded is EraseAccount with the outbox record committed in the
// same transaction. The erasure is durable across a restore only once the
// journal holds that record, so callers go through the erasure service rather
// than report success from here. An account erased without a record gets one
// with its original deletion time.
func (s *Store) EraseAccountRecorded(ctx context.Context, userID int64, deletedAt time.Time) error {
	return s.eraseAccount(ctx, userID, deletedAt, erasureOutbox{mode: erasureRecorded})
}

// ReplayAccountErasure applies a journal record the database no longer has and
// writes the record back under its sequence. An account that was created after
// the restore point has no row, so it gets a tombstone that keeps its id.
func (s *Store) ReplayAccountErasure(ctx context.Context, r AccountErasure) error {
	if r.Seq <= 0 || r.UserID <= 0 {
		return fmt.Errorf("replay account erasure: sequence %d and user id %d must be positive", r.Seq, r.UserID)
	}
	return s.eraseAccount(ctx, r.UserID, r.DeletedAt, erasureOutbox{mode: erasureReplayed, seq: r.Seq})
}

// erasureMode is what an erase writes to the erasure outbox.
type erasureMode int

const (
	// erasureUnrecorded writes no record.
	erasureUnrecorded erasureMode = iota
	// erasureRecorded writes a record under a new sequence.
	erasureRecorded
	// erasureReplayed writes back the journal's record under its sequence.
	erasureReplayed
)

type erasureOutbox struct {
	mode erasureMode
	// seq is the journal's sequence, used only by erasureReplayed.
	seq int64
}

func (o erasureOutbox) write(ctx context.Context, qtx Querier, userID int64, deletedAt time.Time) error {
	if o.mode == erasureUnrecorded {
		return nil
	}
	at := pgtype.Timestamptz{Time: deletedAt, Valid: true}
	var (
		held int64
		err  error
	)
	if o.mode == erasureReplayed {
		held, err = qtx.CountAccountErasuresBySeq(ctx, o.seq)
	} else {
		held, err = qtx.CountAccountErasuresForUser(ctx, userID)
	}
	switch {
	case err != nil:
		return fmt.Errorf("read erasure record: %w", err)
	case held != 0:
		return nil
	case o.mode == erasureReplayed:
		err = qtx.RestoreAccountErasure(ctx, db.RestoreAccountErasureParams{Seq: o.seq, UserID: userID, DeletedAt: at})
	default:
		err = qtx.InsertAccountErasure(ctx, db.InsertAccountErasureParams{UserID: userID, DeletedAt: at})
	}
	if err != nil {
		return fmt.Errorf("write erasure record: %w", err)
	}
	return nil
}

func (s *Store) eraseAccount(ctx context.Context, userID int64, deletedAt time.Time, outbox erasureOutbox) error {
	if deletedAt.IsZero() {
		return errors.New("erase account: deletion time required")
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("erase account: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	if err := lockOwners(ctx, tx, userID); err != nil {
		return fmt.Errorf("erase account: %w", err)
	}
	qtx := s.queriesForTx(tx)

	account, err := qtx.UserByID(ctx, userID)
	// recordOnly commits an erasure record for an account that needs no erase.
	recordOnly := func(at time.Time) error {
		if err := outbox.write(ctx, qtx, userID, at); err != nil {
			return fmt.Errorf("erase account: %w", err)
		}
		return commitAuthKeyRevocation(ctx, tx, "erase account")
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows) && outbox.mode == erasureReplayed:
		if err := qtx.InsertUserTombstone(ctx, db.InsertUserTombstoneParams{
			UserID:    userID,
			DeletedAt: pgtype.Timestamptz{Time: deletedAt, Valid: true},
		}); err != nil {
			return fmt.Errorf("erase account: insert tombstone: %w", err)
		}
		return recordOnly(deletedAt)
	case errors.Is(err, pgx.ErrNoRows):
		return ErrUserNotFound
	case err != nil:
		return fmt.Errorf("erase account: load account: %w", err)
	case account.Kind == UserKindBot:
		return ErrBotAccount
	case account.DeletedAt.Valid && outbox.mode == erasureUnrecorded:
		return nil
	case account.DeletedAt.Valid:
		if outbox.mode == erasureRecorded {
			deletedAt = account.DeletedAt.Time
		}
		return recordOnly(deletedAt)
	}

	handles, err := qtx.HoldUserHandle(ctx, db.HoldUserHandleParams{
		UserID:    userID,
		HoldUntil: pgtype.Timestamptz{Time: deletedAt.Add(UsernameHoldPeriod), Valid: true},
	})
	if err != nil {
		return fmt.Errorf("erase account: hold username: %w", err)
	}
	marked, err := qtx.TombstoneUser(ctx, db.TombstoneUserParams{
		UserID:    userID,
		DeletedAt: pgtype.Timestamptz{Time: deletedAt, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("erase account: tombstone: %w", err)
	}
	if marked != 1 {
		return fmt.Errorf("erase account: tombstoned %d rows, want 1", marked)
	}
	// Read after the users write: an administrator assignment locks that table,
	// so it has either committed by now or will see the tombstone.
	administrator, err := qtx.IsServerAdministrator(ctx, &userID)
	if err != nil {
		return fmt.Errorf("erase account: check server administrator: %w", err)
	}
	if administrator {
		return ErrEraseServerAdministrator
	}

	revoked, err := revokeAccountCredentials(ctx, qtx, userID)
	if err != nil {
		return fmt.Errorf("erase account: %w", err)
	}
	if err := s.eraseAccountData(ctx, qtx, userID); err != nil {
		return fmt.Errorf("erase account: %w", err)
	}
	// Invites are written last. Redemption locks only the invite row, so it
	// finishes or waits without holding anything taken above.
	if err := qtx.RevokeErasedUserRegistrationInvites(ctx, userID); err != nil {
		return fmt.Errorf("erase account: revoke invites: %w", err)
	}
	for _, handle := range handles {
		if err := qtx.RevokeHandleRegistrationInvites(ctx, handle); err != nil {
			return fmt.Errorf("erase account: revoke handle invites: %w", err)
		}
	}

	if err := outbox.write(ctx, qtx, userID, deletedAt); err != nil {
		return fmt.Errorf("erase account: %w", err)
	}

	if err := commitAuthKeyRevocation(ctx, tx, "erase account"); err != nil {
		return err
	}
	for _, keyID := range revoked {
		s.logAuthKeyUnbind("account.erase", "account_erased", "cleared", keyID, userID)
	}
	return nil
}

// revokeAccountCredentials unbinds every key bound or password-pending for
// userID, drops their temporary bindings, and deletes the password state. It
// returns the unbound key ids.
func revokeAccountCredentials(ctx context.Context, qtx Querier, userID int64) ([]int64, error) {
	// Before the unbind, which is what says which keys were the account's.
	if err := qtx.DeleteTemporaryAuthKeysForUser(ctx, userID); err != nil {
		return nil, fmt.Errorf("delete temporary keys: %w", err)
	}
	// Caller id 0 names no key, so no key is retained.
	rows, err := qtx.UnbindOtherAuthKeysForOwner(ctx, db.UnbindOtherAuthKeysForOwnerParams{OwnerID: &userID})
	if err != nil {
		return nil, fmt.Errorf("unbind auth keys: %w", err)
	}
	keys := make([]int64, len(rows))
	for i, row := range rows {
		keys[i] = row.ID
	}
	if err := qtx.DeleteSRPChallengesForUser(ctx, userID); err != nil {
		return nil, fmt.Errorf("delete SRP challenges: %w", err)
	}
	if _, err := qtx.DeletePassword(ctx, userID); err != nil {
		return nil, fmt.Errorf("delete password: %w", err)
	}
	return keys, nil
}

// eraseAccountData removes what userID owns. Message copies are marked deleted
// and emptied of content, with no pts movement or event: the account has no key
// left to receive one.
func (s *Store) eraseAccountData(ctx context.Context, qtx Querier, userID int64) error {
	if err := qtx.EraseSecretChatsForUser(ctx, userID); err != nil {
		return fmt.Errorf("discard secret chats: %w", err)
	}
	if err := qtx.DeleteEncryptedEventsForOwner(ctx, userID); err != nil {
		return fmt.Errorf("delete encrypted events: %w", err)
	}
	if err := qtx.DeleteEncryptedSendAnswersForRecipient(ctx, userID); err != nil {
		return fmt.Errorf("delete encrypted send answers: %w", err)
	}

	localIDs, err := qtx.MessageLocalIDsForOwner(ctx, userID)
	if err != nil {
		return fmt.Errorf("list messages: %w", err)
	}
	refs := make([]messageCopyRef, len(localIDs))
	for i, localID := range localIDs {
		refs[i] = messageCopyRef{ownerID: userID, localID: localID}
	}
	if err := s.lockPollsForDeletedMessageCopies(ctx, qtx, refs); err != nil {
		return err
	}
	if err := s.lockMessageCopiesForSearchPostings(ctx, qtx, refs); err != nil {
		return err
	}
	if err := qtx.ScrubMessagesForOwner(ctx, userID); err != nil {
		return fmt.Errorf("scrub messages: %w", err)
	}
	if err := qtx.DeleteDialogsForOwner(ctx, userID); err != nil {
		return fmt.Errorf("delete dialogs: %w", err)
	}
	if err := qtx.DeleteDialogPinsForOwner(ctx, userID); err != nil {
		return fmt.Errorf("delete dialog pins: %w", err)
	}
	if err := qtx.DeleteContactsForOwner(ctx, userID); err != nil {
		return fmt.Errorf("delete contacts: %w", err)
	}
	if err := qtx.DeleteBlocksForBlocker(ctx, userID); err != nil {
		return fmt.Errorf("delete blocks: %w", err)
	}
	if err := qtx.DeletePrivacyRulesForOwner(ctx, userID); err != nil {
		return fmt.Errorf("delete privacy rules: %w", err)
	}
	return nil
}
