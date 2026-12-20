//nolint:testpackage // in-package test replays the embedded SQLite migration chain.
package sqlite

import (
	"context"
	"path/filepath"
	"testing"
)

func TestAccountLastActivityMigrationInitializesExistingAccounts(t *testing.T) {
	ctx := context.Background()
	const (
		activityMigration = "20261219000001_account_last_activity.sql"
		legacyCreatedAt   = int64(1577836800000000)
	)
	path := filepath.Join(t.TempDir(), "account-activity-migration.db")
	key := testKey()
	before, err := openWithMigrations(ctx, path, key, Options{}, registrationInviteMigrationsBefore(t, activityMigration))
	if err != nil {
		t.Fatalf("open database before account activity migration: %v", err)
	}
	if _, err := before.ExecContext(ctx, `UPDATE server_administration SET election_closed = 1 WHERE singleton_id = 1`); err != nil {
		t.Fatalf("close empty server administrator election for legacy account fixture: %v", err)
	}
	if _, err := before.ExecContext(ctx, `INSERT INTO users (id, kind, created_at) VALUES (1, 'human', ?1)`, legacyCreatedAt); err != nil {
		t.Fatalf("seed account before activity migration: %v", err)
	}
	var migrationWindowStart int64
	if err := before.QueryRowContext(ctx, `SELECT sqlite_now_unix_micros()`).Scan(&migrationWindowStart); err != nil {
		t.Fatalf("read SQLite clock before activity migration: %v", err)
	}
	if err := before.Close(); err != nil {
		t.Fatalf("close pre-migration database: %v", err)
	}

	db, err := Open(path, key, Options{})
	if err != nil {
		t.Fatalf("apply account activity migration: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close migrated database: %v", err)
		}
	})
	var got, migrationWindowEnd int64
	if err := db.QueryRowContext(ctx, `
		SELECT last_activity_at, sqlite_now_unix_micros()
		FROM users WHERE id = 1
	`).Scan(&got, &migrationWindowEnd); err != nil {
		t.Fatalf("read migrated account activity: %v", err)
	}
	if got < migrationWindowStart || got > migrationWindowEnd || got <= legacyCreatedAt {
		t.Fatalf("migrated account activity = %d, want the migration time between %d and %d", got, migrationWindowStart, migrationWindowEnd)
	}
}
