package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// beginProfilePhotoMutation preserves PostgreSQL's transaction-scoped lock
// ordering. SQLite takes its in-process session lock first so a waiter cannot
// occupy the single writer needed by an upload that owns the key.
func (s *Store) beginProfilePhotoMutation(ctx context.Context, ownerID int64) (PoolConn, Tx, error) {
	return s.beginProfilePhotoMutationWithWait(ctx, ownerID, ProfilePhotoSelectionWait)
}

func (s *Store) beginProfilePhotoMutationWithWait(
	ctx context.Context,
	ownerID int64,
	wait time.Duration,
) (PoolConn, Tx, error) {
	class, object, ok := profileOwnerLockKey(ownerID)
	if !ok {
		return nil, nil, ErrProfilePhotoUnavailable
	}
	if wait <= 0 {
		wait = ProfilePhotoSelectionWait
	}
	lockCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	lockWaitExpired := func() bool {
		return ctx.Err() == nil && errors.Is(lockCtx.Err(), context.DeadlineExceeded)
	}
	busyOr := func(err error) error {
		switch {
		case lockWaitExpired():
			return ErrProfilePhotoBusy
		case ctx.Err() != nil:
			return ctx.Err()
		default:
			return err
		}
	}

	conn, err := s.acquire(lockCtx)
	if err != nil {
		if lockWaitExpired() {
			return nil, nil, ErrProfilePhotoBusy
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fmt.Errorf("profile photo mutation: acquire connection: %w", err)
	}

	locker := s.lockerForUse()
	if !locker.SessionLocksBeforeWrite() {
		tx, err := beginWith(lockCtx, conn)
		if err != nil {
			conn.Release()
			if lockWaitExpired() {
				return nil, nil, ErrProfilePhotoBusy
			}
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			return nil, nil, fmt.Errorf("profile photo mutation: begin transaction: %w", err)
		}
		for {
			acquired, err := locker.TryXactLockPair(lockCtx, tx, class, object)
			if err != nil {
				rollbackErr := tx.Rollback(context.Background())
				conn.Release()
				if mapped := busyOr(err); errors.Is(mapped, ErrProfilePhotoBusy) || errors.Is(mapped, context.Canceled) || errors.Is(mapped, context.DeadlineExceeded) {
					return nil, nil, mapped
				}
				if rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
					return nil, nil, fmt.Errorf("profile photo mutation: acquire profile-domain lock: %w; rollback: %w", err, rollbackErr)
				}
				return nil, nil, fmt.Errorf("profile photo mutation: acquire profile-domain lock: %w", err)
			}
			if acquired {
				return conn, tx, nil
			}

			timer := time.NewTimer(profilePhotoSelectionPoll)
			select {
			case <-lockCtx.Done():
				timer.Stop()
				rollbackErr := tx.Rollback(context.Background())
				conn.Release()
				if ctx.Err() != nil {
					return nil, nil, ctx.Err()
				}
				if rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
					return nil, nil, fmt.Errorf("profile photo mutation: lock wait expired: %w; rollback: %w", ErrProfilePhotoBusy, rollbackErr)
				}
				return nil, nil, ErrProfilePhotoBusy
			case <-timer.C:
			}
		}
	}
	lockedConn := &profilePhotoMutationConn{
		PoolConn: conn,
		locker:   locker,
		class:    class,
		object:   object,
		log:      s.log,
	}
	if err := locker.SessionLockPair(lockCtx, conn, class, object); err != nil {
		lockedConn.Release()
		if mapped := busyOr(err); errors.Is(mapped, ErrProfilePhotoBusy) || errors.Is(mapped, context.Canceled) || errors.Is(mapped, context.DeadlineExceeded) {
			return nil, nil, mapped
		}
		return nil, nil, fmt.Errorf("profile photo mutation: acquire profile-domain lock: %w", err)
	}
	lockedConn.lockHeld = true
	if err := lockCtx.Err(); err != nil {
		lockedConn.Release()
		if mapped := busyOr(err); errors.Is(mapped, ErrProfilePhotoBusy) || errors.Is(mapped, context.Canceled) || errors.Is(mapped, context.DeadlineExceeded) {
			return nil, nil, mapped
		}
		return nil, nil, err
	}

	tx, err := beginWith(ctx, conn)
	if err != nil {
		lockedConn.Release()
		if lockWaitExpired() {
			return nil, nil, ErrProfilePhotoBusy
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fmt.Errorf("profile photo mutation: begin transaction: %w", err)
	}
	if err := lockCtx.Err(); err != nil {
		rollbackErr := tx.Rollback(context.Background())
		lockedConn.Release()
		mapped := busyOr(err)
		if rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			return nil, nil, fmt.Errorf("profile photo mutation: lock wait expired: %w; rollback: %w", mapped, rollbackErr)
		}
		return nil, nil, mapped
	}
	return lockedConn, tx, nil
}

// profilePhotoMutationConn owns the session lock until its transaction has
// finished and the checked-out connection is released. Waiting for this lock
// before Begin keeps a blocked mutation from occupying the SQLite writer an
// upload needs to commit and release the same profile key.
type profilePhotoMutationConn struct {
	PoolConn

	locker     Locker
	class      int32
	object     int32
	log        *slog.Logger
	lockHeld   bool
	releaseOne sync.Once
}

var errProfilePhotoMutationConnReleased = errors.New("store: profile photo mutation connection is released")

type profilePhotoMutationErrorRow struct{ err error }

func (row profilePhotoMutationErrorRow) Scan(...any) error { return row.err }

func (conn *profilePhotoMutationConn) available() (PoolConn, error) {
	if conn == nil || conn.PoolConn == nil {
		return nil, errProfilePhotoMutationConnReleased
	}
	return conn.PoolConn, nil
}

func (conn *profilePhotoMutationConn) Exec(ctx context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	base, err := conn.available()
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	return base.Exec(ctx, query, args...)
}

func (conn *profilePhotoMutationConn) Query(ctx context.Context, query string, args ...any) (pgx.Rows, error) {
	base, err := conn.available()
	if err != nil {
		return nil, err
	}
	return base.Query(ctx, query, args...)
}

func (conn *profilePhotoMutationConn) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	base, err := conn.available()
	if err != nil {
		return profilePhotoMutationErrorRow{err: err}
	}
	return base.QueryRow(ctx, query, args...)
}

func (conn *profilePhotoMutationConn) Begin(ctx context.Context) (Tx, error) {
	base, err := conn.available()
	if err != nil {
		return nil, err
	}
	return base.Begin(ctx)
}

func (conn *profilePhotoMutationConn) BeginTx(ctx context.Context, options pgx.TxOptions) (Tx, error) {
	base, err := conn.available()
	if err != nil {
		return nil, err
	}
	return base.BeginTx(ctx, options)
}

func (conn *profilePhotoMutationConn) Conn() *pgx.Conn {
	base, err := conn.available()
	if err != nil {
		return nil
	}
	return base.Conn()
}

func (conn *profilePhotoMutationConn) Hijack() *pgx.Conn {
	base, err := conn.available()
	if err != nil {
		return nil
	}
	return base.Hijack()
}

func (conn *profilePhotoMutationConn) Release() {
	conn.releaseOne.Do(func() {
		base := conn.PoolConn
		if base == nil {
			return
		}
		conn.PoolConn = nil
		logger := conn.log
		if logger == nil {
			logger = slog.Default()
		}

		unlockCtx, cancel := context.WithTimeout(context.Background(), assemblyClaimUnlockTimeout)
		released, err := conn.locker.SessionUnlockPair(unlockCtx, base, conn.class, conn.object)
		cancel()
		if err == nil {
			if conn.lockHeld && !released {
				logger.Error("profile photo mutation: profile-domain lock was not held during release")
			}
			base.Release()
			return
		}

		releaseLocksErr := conn.locker.ReleaseSessionLocks(base)
		raw := base.Hijack()
		if raw == nil {
			base.Release()
			logger.Error("profile photo mutation: failed to unlock profile-domain session lock", "err", errors.Join(err, releaseLocksErr))
			return
		}
		closeCtx, closeCancel := context.WithTimeout(context.Background(), assemblyClaimUnlockTimeout)
		closeErr := raw.Close(closeCtx)
		closeCancel()
		logger.Error("profile photo mutation: failed to unlock profile-domain session lock; discarded connection", "err", errors.Join(err, releaseLocksErr, closeErr))
	})
}
