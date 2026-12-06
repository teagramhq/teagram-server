//nolint:testpackage // Internal transaction access exercises rollback buffering.
package store

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
)

func TestNotifierBuffersTransactionNotificationsUntilCommit(t *testing.T) {
	pgtest.SkipSQLite(t, "uses PostgreSQL LISTEN/NOTIFY listener transport")
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dsn := pgtest.DSN(t)
	s, err := Open(ctx, dsn, pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	listener, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect listener: %v", err)
	}
	t.Cleanup(func() {
		if err := listener.Close(context.Background()); err != nil {
			t.Errorf("close listener: %v", err)
		}
	})
	if _, err := listener.Exec(ctx, "LISTEN "+ChannelUpdates); err != nil {
		t.Fatalf("listen: %v", err)
	}

	rolledBack, err := s.begin(ctx)
	if err != nil {
		t.Fatalf("begin rollback transaction: %v", err)
	}
	defer func() { _ = rolledBack.Rollback(context.Background()) }() //nolint:errcheck // cleanup after assertion failure
	rollbackSavepoint, err := beginPostgresSavepoint(ctx, rolledBack)
	if err != nil {
		t.Fatalf("begin rollback savepoint: %v", err)
	}
	if err := s.notifier.NotifyTx(ctx, rollbackSavepoint, ChannelUpdates, "rolled-back"); err != nil {
		t.Fatalf("buffer rollback notification: %v", err)
	}
	if err := rollbackSavepoint.Commit(ctx); err != nil {
		t.Fatalf("commit rollback savepoint: %v", err)
	}
	if err := rolledBack.Rollback(ctx); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	noNotificationCtx, noNotificationCancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer noNotificationCancel()
	if notification, err := listener.WaitForNotification(noNotificationCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("rollback notification = %+v, error = %v; want no delivery before deadline", notification, err)
	}

	committed, err := s.begin(ctx)
	if err != nil {
		t.Fatalf("begin commit transaction: %v", err)
	}
	defer func() { _ = committed.Rollback(context.Background()) }() //nolint:errcheck // cleanup after assertion failure
	commitSavepoint, err := beginPostgresSavepoint(ctx, committed)
	if err != nil {
		t.Fatalf("begin commit savepoint: %v", err)
	}
	if err := s.notifier.NotifyTx(ctx, commitSavepoint, ChannelUpdates, "committed"); err != nil {
		t.Fatalf("buffer commit notification: %v", err)
	}
	if err := commitSavepoint.Commit(ctx); err != nil {
		t.Fatalf("commit notification savepoint: %v", err)
	}
	noSavepointNotificationCtx, noSavepointNotificationCancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer noSavepointNotificationCancel()
	if notification, err := listener.WaitForNotification(noSavepointNotificationCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("savepoint notification = %+v, error = %v; want no delivery before root commit", notification, err)
	}
	if err := committed.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}

	notification, err := listener.WaitForNotification(ctx)
	if err != nil {
		t.Fatalf("wait for commit notification: %v", err)
	}
	if notification.Channel != ChannelUpdates || notification.Payload != "committed" {
		t.Fatalf("notification = %s/%q, want %s/%q", notification.Channel, notification.Payload, ChannelUpdates, "committed")
	}

	rollbackNested, err := s.begin(ctx)
	if err != nil {
		t.Fatalf("begin nested rollback transaction: %v", err)
	}
	defer func() { _ = rollbackNested.Rollback(context.Background()) }() //nolint:errcheck // cleanup after assertion failure
	rollbackNestedSavepoint, err := beginPostgresSavepoint(ctx, rollbackNested)
	if err != nil {
		t.Fatalf("begin nested rollback savepoint: %v", err)
	}
	if err := s.notifier.NotifyTx(ctx, rollbackNestedSavepoint, ChannelUpdates, "discarded-savepoint"); err != nil {
		t.Fatalf("buffer rollback savepoint notification: %v", err)
	}
	if err := rollbackNestedSavepoint.Rollback(ctx); err != nil {
		t.Fatalf("rollback notification savepoint: %v", err)
	}
	if err := s.notifier.NotifyTx(ctx, rollbackNested, ChannelUpdates, "root-after-savepoint"); err != nil {
		t.Fatalf("buffer root notification after savepoint rollback: %v", err)
	}
	noSavepointRollbackNotificationCtx, noSavepointRollbackNotificationCancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer noSavepointRollbackNotificationCancel()
	if notification, err := listener.WaitForNotification(noSavepointRollbackNotificationCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("rolled-back savepoint notification = %+v, error = %v; want no delivery before root commit", notification, err)
	}
	if err := rollbackNested.Commit(ctx); err != nil {
		t.Fatalf("commit root after savepoint rollback: %v", err)
	}
	rootNotification, err := listener.WaitForNotification(ctx)
	if err != nil {
		t.Fatalf("wait for root notification after savepoint rollback: %v", err)
	}
	if rootNotification.Channel != ChannelUpdates || rootNotification.Payload != "root-after-savepoint" {
		t.Fatalf("notification after savepoint rollback = %s/%q, want %s/%q", rootNotification.Channel, rootNotification.Payload, ChannelUpdates, "root-after-savepoint")
	}
	noExtraNotificationCtx, noExtraNotificationCancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer noExtraNotificationCancel()
	if notification, err := listener.WaitForNotification(noExtraNotificationCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("extra notification after savepoint rollback = %+v, error = %v; want none", notification, err)
	}
}

func TestPostCommitNotifyFailureDoesNotFailCommittedTransaction(t *testing.T) {
	pgtest.SkipSQLite(t, "uses StorePool raw SQL to seed PostgreSQL notification fixtures")
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	logs := &notificationSeamsLogHandler{}
	s, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore(), WithLogger(slog.New(logs)))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	if _, err := s.rawDB().Exec(ctx, `CREATE TABLE post_commit_notify_rows (id integer PRIMARY KEY)`); err != nil {
		t.Fatalf("create committed-row table: %v", err)
	}
	defer func() {
		if _, err := s.rawDB().Exec(context.Background(), `DROP TABLE IF EXISTS post_commit_notify_rows`); err != nil {
			t.Errorf("drop committed-row table: %v", err)
		}
	}()

	const notifyErrText = "notification transport unavailable"
	s.notifier = failingPostCommitNotifier{err: errors.New(notifyErrText)}
	tx, err := s.begin(ctx)
	if err != nil {
		t.Fatalf("begin transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() //nolint:errcheck // cleanup after assertion failure
	if _, err := tx.Exec(ctx, `INSERT INTO post_commit_notify_rows (id) VALUES (1)`); err != nil {
		t.Fatalf("insert committed row: %v", err)
	}
	if err := s.notifier.NotifyTx(ctx, tx, ChannelUpdates, "17"); err != nil {
		t.Fatalf("buffer notification: %v", err)
	}
	commitErr := tx.Commit(ctx)
	if commitErr != nil {
		t.Errorf("commit returned %v after the row had committed; want nil", commitErr)
	}
	var rows int
	if err := s.rawDB().QueryRow(ctx, `SELECT count(*) FROM post_commit_notify_rows WHERE id = 1`).Scan(&rows); err != nil {
		t.Fatalf("read committed row: %v", err)
	}
	if rows != 1 {
		t.Errorf("committed rows = %d, want 1", rows)
	}

	records := logs.snapshot()
	if len(records) != 1 {
		t.Fatalf("captured %d post-commit notification logs, want 1", len(records))
	}
	if records[0].Message != "post-commit notification failed" || records[0].Level != slog.LevelError {
		t.Errorf("log = %s/%s, want ERROR post-commit notification failed", records[0].Level, records[0].Message)
	}
	var loggedChannel, loggedError string
	records[0].Attrs(func(attr slog.Attr) bool {
		switch attr.Key {
		case "channel":
			loggedChannel = attr.Value.String()
		case "err":
			loggedError = attr.Value.String()
		}
		return true
	})
	if loggedChannel != ChannelUpdates || loggedError != notifyErrText {
		t.Errorf("logged channel/error = %q/%q, want %q/%q", loggedChannel, loggedError, ChannelUpdates, notifyErrText)
	}
}

type failingPostCommitNotifier struct {
	err error
}

func (n failingPostCommitNotifier) Notify(context.Context, string, string) error {
	return n.err
}

func (failingPostCommitNotifier) NotifyTx(_ context.Context, tx NotifyingTx, channel, payload string) error {
	return tx.bufferNotification(channel, payload)
}

func (failingPostCommitNotifier) Listen(context.Context, string, []string) (NotificationTransport, error) {
	return nil, errors.New("test notifier does not implement listening")
}

type notificationSeamsLogHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (*notificationSeamsLogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *notificationSeamsLogHandler) Handle(_ context.Context, record slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, record.Clone())
	return nil
}

func (h *notificationSeamsLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *notificationSeamsLogHandler) WithGroup(string) slog.Handler { return h }

func (h *notificationSeamsLogHandler) snapshot() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]slog.Record(nil), h.records...)
}
