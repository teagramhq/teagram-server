//nolint:testpackage // Internal transaction access exercises rollback buffering.
package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
)

func TestNotifierBuffersTransactionNotificationsUntilCommit(t *testing.T) {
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
}
