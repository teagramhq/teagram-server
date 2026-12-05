package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
)

type postgresLocker struct{}

func (postgresLocker) ReleaseSessionLocks(DBTX) error { return nil }

func (postgresLocker) ReleaseTransactionLocks(Tx) error { return nil }

func (postgresLocker) SessionLocksBeforeWrite() bool { return false }

type postgresNotifyingTx struct {
	*notifyingTx
	pgx.Tx
}

func wrapPostgresTransaction(tx Tx, notifier Notifier, locker Locker, log *slog.Logger, parent *notifyingTx) (NotifyingTx, bool) {
	postgresTx, ok := tx.(pgx.Tx)
	if !ok {
		return nil, false
	}
	buffer := &notifyingTx{Tx: postgresTx, notifier: notifier, locker: locker, log: log, parent: parent}
	return &postgresNotifyingTx{notifyingTx: buffer, Tx: postgresTx}, true
}

func (tx *postgresNotifyingTx) Begin(ctx context.Context) (pgx.Tx, error) {
	nested, err := tx.Tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	wrapped, ok := wrapPostgresTransaction(nested, tx.notifier, tx.locker, tx.log, tx.notifyingTx)
	if !ok {
		return nil, errors.New("store: Postgres savepoint did not return a pgx transaction")
	}
	postgresTx, ok := wrapped.(pgx.Tx)
	if !ok {
		return nil, errors.New("store: wrapped Postgres savepoint lost pgx capabilities")
	}
	return postgresTx, nil
}

func (tx *postgresNotifyingTx) Commit(ctx context.Context) error {
	return tx.notifyingTx.Commit(ctx)
}

func (tx *postgresNotifyingTx) Rollback(ctx context.Context) error {
	return tx.notifyingTx.Rollback(ctx)
}

func (postgresLocker) XactLock(ctx context.Context, tx Tx, key int64) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", key)
	return err
}

func (postgresLocker) TryXactLock(ctx context.Context, tx Tx, key int64) (bool, error) {
	var acquired bool
	err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1)", key).Scan(&acquired)
	return acquired, err
}

func (postgresLocker) XactLockPair(ctx context.Context, tx Tx, class, object int32) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1::int, $2::int)", class, object)
	return err
}

func (postgresLocker) TryXactLockPair(ctx context.Context, tx Tx, class, object int32) (bool, error) {
	var acquired bool
	err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1::int, $2::int)", class, object).Scan(&acquired)
	return acquired, err
}

func (postgresLocker) XactLockHashed(ctx context.Context, tx Tx, class int32, value string) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, hashtext($2))", class, value)
	return err
}

func (postgresLocker) XactLockExtendedHash(ctx context.Context, tx Tx, prefix, value string) error {
	_, err := tx.Exec(ctx, `
		SELECT pg_advisory_xact_lock(
		    hashtextextended($1 || $2, 0)
		)
	`, prefix, value)
	return err
}

func (postgresLocker) TryXactLockExtendedHash(ctx context.Context, tx Tx, prefix, value string) (bool, error) {
	var acquired bool
	err := tx.QueryRow(ctx, `
		SELECT pg_try_advisory_xact_lock(
		    hashtextextended($1 || $2, 0)
		)
	`, prefix, value).Scan(&acquired)
	return acquired, err
}

func (postgresLocker) XactLockSharedPair(ctx context.Context, tx Tx, class, object int32) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared($1::int, $2::int)", class, object)
	return err
}

func (postgresLocker) SessionLock(ctx context.Context, conn DBTX, key int64) error {
	_, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", key)
	return err
}

func (postgresLocker) TrySessionLock(ctx context.Context, conn DBTX, key int64) (bool, error) {
	var acquired bool
	err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&acquired)
	return acquired, err
}

func (postgresLocker) SessionUnlock(ctx context.Context, conn DBTX, key int64) (bool, error) {
	var released bool
	err := conn.QueryRow(ctx, "SELECT pg_advisory_unlock($1)", key).Scan(&released)
	return released, err
}

func (postgresLocker) SessionLockPair(ctx context.Context, conn DBTX, class, object int32) error {
	_, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1::int, $2::int)", class, object)
	return err
}

func (postgresLocker) SessionUnlockPair(ctx context.Context, conn DBTX, class, object int32) (bool, error) {
	var released bool
	err := conn.QueryRow(ctx, "SELECT pg_advisory_unlock($1::int, $2::int)", class, object).Scan(&released)
	return released, err
}

type postgresNotifier struct {
	db DBTX
}

func (n postgresNotifier) Notify(ctx context.Context, channel, payload string) error {
	if n.db == nil {
		return errors.New("store: Postgres notifier has no database")
	}
	if _, err := n.db.Exec(ctx, "SELECT pg_notify($1, $2)", channel, payload); err != nil {
		return fmt.Errorf("notify %s: %w", channel, err)
	}
	return nil
}

func (postgresNotifier) NotifyTx(_ context.Context, tx NotifyingTx, channel, payload string) error {
	return tx.bufferNotification(channel, payload)
}

func (postgresNotifier) Listen(ctx context.Context, dsn string, channels []string) (NotificationTransport, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("listener connect: %w", err)
	}
	for _, channel := range channels {
		// Channels are store constants, never external input.
		if _, err := conn.Exec(ctx, "LISTEN "+channel); err != nil {
			_ = conn.Close(ctx) //nolint:errcheck // best-effort close after setup failure
			return nil, fmt.Errorf("listen %s: %w", channel, err)
		}
	}
	return postgresNotificationTransport{conn: conn}, nil
}

type postgresNotificationTransport struct {
	conn *pgx.Conn
}

func (t postgresNotificationTransport) WaitForNotification(ctx context.Context) (*Notification, error) {
	notification, err := t.conn.WaitForNotification(ctx)
	if err != nil {
		return nil, err
	}
	return &Notification{Channel: notification.Channel, Payload: notification.Payload}, nil
}

func (t postgresNotificationTransport) Close(ctx context.Context) error {
	return t.conn.Close(ctx)
}

var (
	_ Locker                    = postgresLocker{}
	_ Notifier                  = postgresNotifier{}
	_ NotificationTransport     = postgresNotificationTransport{}
	_ pgx.Tx                    = (*postgresNotifyingTx)(nil)
	_ postgresSavepointBeginner = (*postgresNotifyingTx)(nil)
	_ postgresCopyFrom          = (*postgresNotifyingTx)(nil)
)
