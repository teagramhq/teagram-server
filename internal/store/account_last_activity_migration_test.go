package store_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/store"
)

func TestAccountLastActivityMigration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	if os.Getenv("TG_DIALECT") == "sqlite" {
		// The SQLite package replays the embedded backfill on a legacy database.
		// Check the migration's insert trigger with a creation time distinct from now.
		db := store.StoreDBTXForTest(open(t))
		const createdAt = int64(1577836800000000)
		if _, err := db.Exec(ctx, `UPDATE server_administration SET election_closed = 1 WHERE singleton_id = 1`); err != nil {
			t.Fatalf("close administrator election for fixture: %v", err)
		}
		if _, err := db.Exec(ctx, `INSERT INTO users (id, kind, created_at) VALUES (1, 'human', $1)`, createdAt); err != nil {
			t.Fatalf("insert account after activity migration: %v", err)
		}
		var got int64
		if err := db.QueryRow(ctx, `SELECT last_activity_at FROM users WHERE id = 1`).Scan(&got); err != nil {
			t.Fatalf("read inserted account activity: %v", err)
		}
		if got != createdAt {
			t.Fatalf("inserted account activity = %d, want creation time %d", got, createdAt)
		}
		return
	}

	const activityMigration = "20261219000001_account_last_activity.sql"
	conn, _ := profilePhotoDatabaseBefore(t, ctx, activityMigration)
	userID := profilePhotoUser(t, ctx, conn)

	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin activity migration: %v", err)
	}
	committed := false
	defer func() {
		if !committed {
			if err := tx.Rollback(context.Background()); err != nil {
				t.Errorf("rollback activity migration: %v", err)
			}
		}
	}()
	var migrationTime time.Time
	if err := tx.QueryRow(ctx, `SELECT transaction_timestamp()`).Scan(&migrationTime); err != nil {
		t.Fatalf("read migration transaction time: %v", err)
	}
	if _, err := tx.Exec(ctx, profilePhotoReadMigration(t, activityMigration)); err != nil {
		t.Fatalf("apply account activity migration: %v", err)
	}
	var got time.Time
	if err := tx.QueryRow(ctx, `SELECT last_activity_at FROM users WHERE id = $1`, userID).Scan(&got); err != nil {
		t.Fatalf("read migrated account activity: %v", err)
	}
	if !got.Equal(migrationTime) {
		t.Fatalf("migrated account activity = %s, want migration time %s", got, migrationTime)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit account activity migration: %v", err)
	}
	committed = true
}
