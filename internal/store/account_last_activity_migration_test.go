package store_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
)

func TestAccountLastActivityMigrationInitializesExistingAccounts(t *testing.T) {
	pgtest.SkipSQLite(t, "uses PostgreSQL migration history and schema inspection")
	t.Parallel()
	ctx := context.Background()
	const activityMigration = "20261219000001_account_last_activity.sql"
	migrationsDir := filepath.Join("..", "..", "migrations")
	entries, err := os.ReadDir(migrationsDir)
	if err != nil {
		t.Fatalf("read migrations: %v", err)
	}
	readMigration := func(name string) string {
		t.Helper()
		body, err := os.ReadFile(filepath.Join(migrationsDir, name))
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		return string(body)
	}

	admin, err := pgx.Connect(ctx, pgtest.AdminDSN())
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	defer func() { _ = admin.Close(ctx) }() //nolint:errcheck // best-effort close
	dbName := "t_" + pgtest.RandomHex()
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+dbName); err != nil {
		t.Fatalf("create database: %v", err)
	}
	pgtest.RegisterDatabaseCleanup(t, dbName)

	conn, err := pgx.Connect(ctx, pgtest.DSNFrom(dbName))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }() //nolint:errcheck // best-effort close
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") || entry.Name() >= activityMigration {
			continue
		}
		if _, err := conn.Exec(ctx, readMigration(entry.Name())); err != nil {
			t.Fatalf("apply migration %s: %v", entry.Name(), err)
		}
	}
	if _, err := conn.Exec(ctx, `UPDATE server_administration SET election_closed = TRUE WHERE singleton_id = 1`); err != nil {
		t.Fatalf("close empty server administrator election for legacy account fixture: %v", err)
	}

	var userID int64
	if err := conn.QueryRow(ctx, `INSERT INTO users (phone) VALUES ($1) RETURNING id`, "+1555"+pgtest.RandomHex()).Scan(&userID); err != nil {
		t.Fatalf("seed account before activity migration: %v", err)
	}

	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin activity migration: %v", err)
	}
	committed := false
	defer func() {
		if !committed {
			if err := tx.Rollback(ctx); err != nil {
				t.Errorf("rollback activity migration: %v", err)
			}
		}
	}()
	var migrationTime time.Time
	if err := tx.QueryRow(ctx, `SELECT transaction_timestamp()`).Scan(&migrationTime); err != nil {
		t.Fatalf("read migration transaction time: %v", err)
	}
	if _, err := tx.Exec(ctx, readMigration(activityMigration)); err != nil {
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
