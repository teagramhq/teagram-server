package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// ErrInvalidBlock is returned when a block operation names no user or the
// caller themselves. The API validates this at its peer boundary as well; the
// store keeps the invariant true for every caller.
var ErrInvalidBlock = errors.New("invalid block target")

// ErrYouBlockedUser is returned when a 1:1 send names a recipient the sender
// has blocked. Nothing is written.
var ErrYouBlockedUser = errors.New("sender blocked the recipient")

// BlockedUser is one entry in an account's directed block list.
type BlockedUser struct {
	UserID int64
	Date   time.Time
}

// BlockedUsersPage is a page of an account's directed block list.
type BlockedUsersPage struct {
	Users []BlockedUser
	Total int
}

func validBlockIDs(blockerID, blockedID int64) bool {
	return blockerID > 0 && blockedID > 0 && blockerID != blockedID
}

// BlockUser adds blockedID to blockerID's directed block list. The sorted
// owner locks are the same locks membership adds take, so a block committed
// before an add cannot be missed by the add's check.
func (s *Store) BlockUser(ctx context.Context, blockerID, blockedID int64) (changed bool, err error) {
	if !validBlockIDs(blockerID, blockedID) {
		return false, ErrInvalidBlock
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	if err := lockOwners(ctx, tx, blockerID, blockedID); err != nil {
		return false, err
	}
	qtx := s.queriesForTx(tx)
	if err := requireLiveUsers(ctx, qtx, ErrUserDeleted, blockerID); err != nil {
		return false, err
	}
	inputsByViewer, err := lastSeenPrivacyInputsForViewers(ctx, qtx, blockerID, []int64{blockedID})
	if err != nil {
		return false, fmt.Errorf("evaluate status access before blocking user: %w", err)
	}
	changedViewers, err := changedLastSeenAccessViewers(inputsByViewer, func(_ int64, inputs *lastSeenPrivacyInputs) {
		inputs.ownerBlocked = true
	})
	if err != nil {
		return false, fmt.Errorf("compare status access after blocking user: %w", err)
	}
	n, err := qtx.InsertBlockedUser(ctx, db.InsertBlockedUserParams{
		BlockerID: blockerID,
		BlockedID: blockedID,
	})
	if err != nil {
		return false, fmt.Errorf("insert blocked user: %w", err)
	}
	if n > 0 {
		if err := s.notifyStatusReconcile(ctx, tx, blockerID, changedViewers...); err != nil {
			return false, fmt.Errorf("notify status after blocking user: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return n > 0, nil
}

// UnblockUser removes blockedID from blockerID's directed block list.
// Removing an absent row is a successful no-op.
func (s *Store) UnblockUser(ctx context.Context, blockerID, blockedID int64) (changed bool, err error) {
	if !validBlockIDs(blockerID, blockedID) {
		return false, ErrInvalidBlock
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	if err := lockOwners(ctx, tx, blockerID, blockedID); err != nil {
		return false, err
	}
	qtx := s.queriesForTx(tx)
	inputsByViewer, err := lastSeenPrivacyInputsForViewers(ctx, qtx, blockerID, []int64{blockedID})
	if err != nil {
		return false, fmt.Errorf("evaluate status access before unblocking user: %w", err)
	}
	changedViewers, err := changedLastSeenAccessViewers(inputsByViewer, func(_ int64, inputs *lastSeenPrivacyInputs) {
		inputs.ownerBlocked = false
	})
	if err != nil {
		return false, fmt.Errorf("compare status access after unblocking user: %w", err)
	}
	n, err := qtx.DeleteBlockedUser(ctx, db.DeleteBlockedUserParams{
		BlockerID: blockerID,
		BlockedID: blockedID,
	})
	if err != nil {
		return false, fmt.Errorf("delete blocked user: %w", err)
	}
	if n > 0 {
		if err := s.notifyStatusReconcile(ctx, tx, blockerID, changedViewers...); err != nil {
			return false, fmt.Errorf("notify status after unblocking user: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return n > 0, nil
}

// ErrUserDeleted refuses a direct delivery involving a deleted account.
var ErrUserDeleted = errors.New("user deleted")

// withholdDirectSend decides a new 1:1 send from fromID to toID. The caller
// holds lockOwners(fromID, toID), the lock BlockUser and UnblockUser take on
// the same pair, and has already answered any random_id resend, so the block
// state read here is ordered against every block change and never rewrites a
// stored answer. ErrYouBlockedUser when the sender blocked the recipient, which
// is checked first so a mutual block reads the sender's own state; withhold is
// true when the recipient blocked the sender and must receive nothing.
func withholdDirectSend(ctx context.Context, qtx Querier, fromID, toID int64) (withhold bool, err error) {
	if err := requireLiveUsers(ctx, qtx, ErrUserDeleted, fromID, toID); err != nil {
		return false, err
	}
	if fromID == toID {
		return false, nil
	}
	own, err := qtx.IsBlocked(ctx, db.IsBlockedParams{BlockerID: fromID, BlockedID: toID})
	if err != nil {
		return false, fmt.Errorf("sender block: %w", err)
	}
	if own {
		return false, ErrYouBlockedUser
	}
	withhold, err = qtx.IsBlocked(ctx, db.IsBlockedParams{BlockerID: toID, BlockedID: fromID})
	if err != nil {
		return false, fmt.Errorf("recipient block: %w", err)
	}
	return withhold, nil
}

// withheldDirectCopy reports whether m is the sender's copy of a 1:1 send that
// was withheld from a recipient who blocked the sender: it has no mirror, so
// every follow-up on it touches the sender's side alone.
func withheldDirectCopy(m db.Message) bool {
	return PeerType(m.PeerType) == PeerTypeUser && m.PeerID != m.OwnerID && m.Out && m.PeerLocalID == 0
}

// IsBlocked reports whether blockerID has blocked blockedID for callers that
// need a direct store read. Membership enforcement uses the transaction-scoped
// db.Queries.IsBlocked query directly.
func (s *Store) IsBlocked(ctx context.Context, blockerID, blockedID int64) (bool, error) {
	blocked, err := s.q.IsBlocked(ctx, db.IsBlockedParams{
		BlockerID: blockerID,
		BlockedID: blockedID,
	})
	if err != nil {
		return false, fmt.Errorf("is blocked: %w", err)
	}
	return blocked, nil
}

// BlockedUsers returns one deterministic page of the blocker's directed block
// list. Newest blocks sort first; blocked_id breaks ties from the same clock
// value. Total is the count before pagination.
func (s *Store) BlockedUsers(ctx context.Context, blockerID int64, offset, limit int) (BlockedUsersPage, error) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.q.BlockedUsers(ctx, db.BlockedUsersParams{
		BlockerID: blockerID,
		Lim:       int32(limit),  // API bounds this page to a small value.
		Off:       int32(offset), // API rejects negative offsets and bounds pages.
	})
	if err != nil {
		return BlockedUsersPage{}, fmt.Errorf("blocked users: %w", err)
	}
	page := BlockedUsersPage{Users: make([]BlockedUser, len(rows))}
	if len(rows) == 0 {
		total, err := s.q.CountBlockedUsers(ctx, blockerID)
		if err != nil {
			return BlockedUsersPage{}, fmt.Errorf("count blocked users: %w", err)
		}
		page.Total = int(total) // a table row count fits in int on supported hosts.
		return page, nil
	}
	for i, row := range rows {
		page.Users[i] = BlockedUser{UserID: row.BlockedID, Date: row.CreatedAt.Time}
		page.Total = int(row.Total) // a table row count fits in int on supported hosts.
	}
	return page, nil
}
