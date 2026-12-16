package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

// Locker is the store-owned boundary for transaction and session advisory locks.
// Implementations without a database transaction lock primitive serialize
// transaction locks through their single writer; their try-lock methods still
// report keyed contention.
type Locker interface {
	XactLock(context.Context, Tx, int64) error
	TryXactLock(context.Context, Tx, int64) (bool, error)
	XactLockPair(context.Context, Tx, int32, int32) error
	TryXactLockPair(context.Context, Tx, int32, int32) (bool, error)
	XactLockHashed(context.Context, Tx, int32, string) error
	XactLockExtendedHash(context.Context, Tx, string, string) error
	TryXactLockExtendedHash(context.Context, Tx, string, string) (bool, error)
	XactLockSharedPair(context.Context, Tx, int32, int32) error
	SessionLock(context.Context, DBTX, int64) error
	TrySessionLock(context.Context, DBTX, int64) (bool, error)
	SessionUnlock(context.Context, DBTX, int64) (bool, error)
	SessionLockPair(context.Context, DBTX, int32, int32) error
	SessionUnlockPair(context.Context, DBTX, int32, int32) (bool, error)
	ReleaseSessionLocks(DBTX) error
	ReleaseTransactionLocks(Tx) error
	SessionLocksBeforeWrite() bool
}

// Notification is the channel and payload delivered by a Notifier transport.
type Notification struct {
	Channel string
	Payload string
}

// NotificationTransport receives Postgres LISTEN/NOTIFY or a future backend's
// equivalent transport.
type NotificationTransport interface {
	WaitForNotification(context.Context) (*Notification, error)
	Close(context.Context) error
}

// Notifier publishes committed changes and owns the transport that receives
// those notifications.
type Notifier interface {
	Notify(context.Context, string, string) error
	NotifyTx(context.Context, NotifyingTx, string, string) error
	Listen(context.Context, string, []string) (NotificationTransport, error)
}

type transactionNotification struct {
	channel string
	payload string
}

type notificationBuffer interface {
	bufferNotification(string, string) error
}

// NotifyingTx is a Store transaction that buffers notifications until commit.
type NotifyingTx interface {
	Tx
	notificationBuffer
}

type notifyingTx struct {
	Tx

	notifier Notifier
	locker   Locker
	log      *slog.Logger
	parent   *notifyingTx
	pending  []transactionNotification
	seen     map[transactionNotification]struct{}
}

type transactionLocker interface {
	storeLocker() Locker
}

func (tx *notifyingTx) storeLocker() Locker {
	return tx.locker
}

func (tx *notifyingTx) takeSQLiteSequenceReservation(name sqlite.SequenceName) (int64, bool) {
	provider, ok := tx.Tx.(interface {
		takeSQLiteSequenceReservation(sqlite.SequenceName) (int64, bool)
	})
	if !ok {
		return 0, false
	}
	return provider.takeSQLiteSequenceReservation(name)
}

func (tx *notifyingTx) nextSQLiteSequenceID(ctx context.Context, name sqlite.SequenceName) (int64, error) {
	provider, ok := tx.Tx.(interface {
		nextSQLiteSequenceID(context.Context, sqlite.SequenceName) (int64, error)
	})
	if !ok {
		return 0, errors.New("store: SQLite transaction cannot allocate sequence IDs")
	}
	return provider.nextSQLiteSequenceID(ctx, name)
}

func (tx *notifyingTx) bufferNotification(channel, payload string) error {
	if channel == "" {
		return errors.New("store: notification channel is empty")
	}
	n := transactionNotification{channel: channel, payload: payload}
	if tx.seen == nil {
		tx.seen = make(map[transactionNotification]struct{})
	}
	if _, exists := tx.seen[n]; exists {
		return nil
	}
	tx.seen[n] = struct{}{}
	tx.pending = append(tx.pending, n)
	return nil
}

func (tx *notifyingTx) Commit(ctx context.Context) error {
	pending := tx.pending
	var err error
	if tx.parent != nil {
		err = tx.Tx.Commit(ctx)
		if err == nil {
			for _, notification := range pending {
				if mergeErr := tx.parent.bufferNotification(notification.channel, notification.payload); mergeErr != nil {
					err = fmt.Errorf("merge notification from savepoint: %w", mergeErr)
					break
				}
			}
		}
	} else if len(pending) == 0 {
		err = tx.Tx.Commit(ctx)
	} else if committer, ok := tx.Tx.(interface {
		CommitWithPostCommitHook(context.Context, func()) error
	}); ok {
		err = committer.CommitWithPostCommitHook(ctx, func() {
			tx.publishNotifications(ctx, pending)
		})
	} else {
		err = tx.Tx.Commit(ctx)
		if err == nil {
			tx.publishNotifications(ctx, pending)
		}
	}
	if errors.Is(err, sqlite.ErrRowsOpen) {
		return err
	}
	tx.pending = nil
	tx.seen = nil
	tx.finishTransactionLocks()
	return err
}

func (tx *notifyingTx) publishNotifications(ctx context.Context, pending []transactionNotification) {
	notifyCtx, cancel := NotificationContext(ctx)
	defer cancel()
	for _, notification := range pending {
		if err := tx.notifier.Notify(notifyCtx, notification.channel, notification.payload); err != nil {
			tx.log.Error("post-commit notification failed", "channel", notification.channel, "err", err)
		}
	}
}

func (tx *notifyingTx) Rollback(ctx context.Context) error {
	defer tx.finishTransactionLocks()
	tx.pending = nil
	tx.seen = nil
	return tx.Tx.Rollback(ctx)
}

func (tx *notifyingTx) OnSQLiteRollbackRestoreSequence(name sqlite.SequenceName, value int64) bool {
	registrar, ok := tx.Tx.(interface {
		OnSQLiteRollbackRestoreSequence(sqlite.SequenceName, int64) bool
	})
	return ok && registrar.OnSQLiteRollbackRestoreSequence(name, value)
}

func (tx *notifyingTx) allocateSQLiteSecretChatIDAfterCharge(ctx context.Context) (int64, error) {
	allocator, ok := tx.Tx.(interface {
		allocateSQLiteSecretChatIDAfterCharge(context.Context) (int64, error)
	})
	if !ok {
		return 0, errors.New("store: transaction cannot allocate a SQLite sequence ID")
	}
	return allocator.allocateSQLiteSecretChatIDAfterCharge(ctx)
}

func (tx *notifyingTx) finishTransactionLocks() {
	release := func() {
		if err := tx.locker.ReleaseTransactionLocks(tx); err != nil {
			logger := tx.log
			if logger == nil {
				logger = slog.Default()
			}
			logger.Error("release in-process transaction locks failed", "err", err)
		}
	}
	if finisher, ok := tx.Tx.(interface{ OnFinish(func()) bool }); ok && finisher.OnFinish(release) {
		return
	}
	release()
}

func (s *Store) lockerForUse() Locker {
	if s.locker != nil {
		return s.locker
	}
	return postgresLocker{}
}

func (s *Store) notifierForUse() Notifier {
	if s.notifier != nil {
		return s.notifier
	}
	return postgresNotifier{db: s.rawDB()}
}

func (s *Store) notifyTx(ctx context.Context, tx NotifyingTx, channel, payload string) error {
	return s.notifierForUse().NotifyTx(ctx, tx, channel, payload)
}

func (s *Store) wrapTransaction(tx Tx) NotifyingTx {
	if wrapped, ok := wrapPostgresTransaction(tx, s.notifierForUse(), s.lockerForUse(), s.log, nil); ok {
		return wrapped
	}
	return &notifyingTx{Tx: tx, notifier: s.notifierForUse(), locker: s.lockerForUse(), log: s.log}
}

func lockerForTransaction(tx Tx) Locker {
	if holder, ok := tx.(transactionLocker); ok && holder.storeLocker() != nil {
		return holder.storeLocker()
	}
	return postgresLocker{}
}
