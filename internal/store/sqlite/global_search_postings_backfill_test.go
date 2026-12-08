//nolint:testpackage // in-package test exercises the internal migrator and backfill hooks.
package sqlite

import (
	"context"
	"io/fs"
	"path/filepath"
	"testing"
)

func TestGlobalSearchPostingsMigrationBackfillsAndMaintainsTokens(t *testing.T) {
	ctx := context.Background()
	const migrationName = "20261207000003_search_global_postings.sql"
	migrationSQL, err := fs.ReadFile(embeddedMigrations, "migrations_sqlite/"+migrationName)
	if err != nil {
		t.Fatalf("read global search postings migration: %v", err)
	}
	schema := migration("20261206000001_schema.sql", `
CREATE TABLE messages (
	owner_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	peer_type INTEGER NOT NULL,
	peer_id INTEGER NOT NULL,
	message TEXT NOT NULL,
	PRIMARY KEY (owner_id, local_id)
);
CREATE TABLE channel_messages (
	channel_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	message TEXT NOT NULL,
	PRIMARY KEY (channel_id, local_id)
);
`)
	path := filepath.Join(t.TempDir(), "store.db")
	h, err := openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(schema))
	if err != nil {
		t.Fatalf("open pre-postings SQLite schema: %v", err)
	}
	defer closeTestDB(t, h)
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO messages(owner_id, local_id, peer_type, peer_id, message) VALUES (1, 1, 1, 2, 'blue silver')`, nil},
		{`INSERT INTO channel_messages(channel_id, local_id, message) VALUES (9, 1, 'blue gold')`, nil},
	} {
		if _, err := h.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatalf("seed pre-postings row: %v", err)
		}
	}
	if err := h.Close(); err != nil {
		t.Fatalf("close pre-postings SQLite schema: %v", err)
	}

	h, err = openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(schema, migration(migrationName, string(migrationSQL))))
	if err != nil {
		t.Fatalf("apply global search postings migration: %v", err)
	}
	defer closeTestDB(t, h)
	for _, want := range []struct {
		table string
		args  []any
	}{
		{`SELECT lexeme FROM _sqlite_message_search_postings WHERE owner_id = 1 AND local_id = 1 AND lexeme = ?`, []any{"silver"}},
		{`SELECT lexeme FROM _sqlite_channel_message_search_postings WHERE channel_id = 9 AND local_id = 1 AND lexeme = ?`, []any{"gold"}},
	} {
		var lexeme string
		if err := h.QueryRowContext(ctx, want.table, want.args...).Scan(&lexeme); err != nil {
			t.Fatalf("read backfilled search token: %v", err)
		}
	}

	if _, err := h.ExecContext(ctx, `UPDATE messages SET message = 'green silver' WHERE owner_id = 1 AND local_id = 1`); err != nil {
		t.Fatalf("update message search text: %v", err)
	}
	var oldMessageTokenCount, newMessageTokenCount int
	if err := h.QueryRowContext(ctx, `SELECT count(*) FROM _sqlite_message_search_postings WHERE owner_id = 1 AND local_id = 1 AND lexeme = 'blue'`).Scan(&oldMessageTokenCount); err != nil {
		t.Fatalf("count replaced message token: %v", err)
	}
	if err := h.QueryRowContext(ctx, `SELECT count(*) FROM _sqlite_message_search_postings WHERE owner_id = 1 AND local_id = 1 AND lexeme = 'green'`).Scan(&newMessageTokenCount); err != nil {
		t.Fatalf("count updated message token: %v", err)
	}
	if oldMessageTokenCount != 0 || newMessageTokenCount != 1 {
		t.Fatalf("updated message tokens: old=%d new=%d, want old=0 new=1", oldMessageTokenCount, newMessageTokenCount)
	}
	if _, err := h.ExecContext(ctx, `UPDATE channel_messages SET message = 'green gold' WHERE channel_id = 9 AND local_id = 1`); err != nil {
		t.Fatalf("update channel message search text: %v", err)
	}
	var oldPostTokenCount, newPostTokenCount int
	if err := h.QueryRowContext(ctx, `SELECT count(*) FROM _sqlite_channel_message_search_postings WHERE channel_id = 9 AND local_id = 1 AND lexeme = 'blue'`).Scan(&oldPostTokenCount); err != nil {
		t.Fatalf("count replaced channel token: %v", err)
	}
	if err := h.QueryRowContext(ctx, `SELECT count(*) FROM _sqlite_channel_message_search_postings WHERE channel_id = 9 AND local_id = 1 AND lexeme = 'green'`).Scan(&newPostTokenCount); err != nil {
		t.Fatalf("count updated channel token: %v", err)
	}
	if oldPostTokenCount != 0 || newPostTokenCount != 1 {
		t.Fatalf("updated channel message tokens: old=%d new=%d, want old=0 new=1", oldPostTokenCount, newPostTokenCount)
	}
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`DELETE FROM messages WHERE owner_id = 1 AND local_id = 1`, nil},
		{`DELETE FROM channel_messages WHERE channel_id = 9 AND local_id = 1`, nil},
	} {
		if _, err := h.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatalf("delete indexed search source row: %v", err)
		}
	}
	var messageTokens, postTokens int
	if err := h.QueryRowContext(ctx, `SELECT count(*) FROM _sqlite_message_search_postings`).Scan(&messageTokens); err != nil {
		t.Fatalf("count message tokens after delete: %v", err)
	}
	if err := h.QueryRowContext(ctx, `SELECT count(*) FROM _sqlite_channel_message_search_postings`).Scan(&postTokens); err != nil {
		t.Fatalf("count channel tokens after delete: %v", err)
	}
	if messageTokens != 0 || postTokens != 0 {
		t.Fatalf("tokens after source deletes: messages=%d channel posts=%d, want both zero", messageTokens, postTokens)
	}
}

func TestGlobalSearchPostingsTokenizerUpgradeRebuildsCompletedBackfill(t *testing.T) {
	ctx := context.Background()
	const (
		postingsMigrationName = "20261207000003_search_global_postings.sql"
		refreshMigrationName  = "20261207000004_search_global_compound_terms.sql"
	)
	postingsMigrationSQL, err := fs.ReadFile(embeddedMigrations, "migrations_sqlite/"+postingsMigrationName)
	if err != nil {
		t.Fatalf("read global search postings migration: %v", err)
	}
	schema := migration("20261206000000_search_sources.sql", `
CREATE TABLE messages (
	owner_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	peer_type INTEGER NOT NULL,
	peer_id INTEGER NOT NULL,
	message TEXT NOT NULL,
	PRIMARY KEY (owner_id, local_id)
);
CREATE TABLE channel_messages (
	channel_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	message TEXT NOT NULL,
	PRIMARY KEY (channel_id, local_id)
);
`)
	path := filepath.Join(t.TempDir(), "store.db")
	h, err := openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(schema))
	if err != nil {
		t.Fatalf("open source schema before postings: %v", err)
	}
	defer func() {
		if h != nil {
			closeTestDB(t, h)
		}
	}()
	seedTx, err := h.writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin pre-postings seed: %v", err)
	}
	const sourceRows = globalSearchPostingsBackfillBatchSize + 1
	for localID := 1; localID <= sourceRows; localID++ {
		if _, err := seedTx.ExecContext(ctx, `INSERT INTO messages(owner_id, local_id, peer_type, peer_id, message) VALUES (1, ?, 1, 2, 'red-fox 12.34 body')`, localID); err != nil {
			if rollbackErr := seedTx.Rollback(); rollbackErr != nil {
				t.Errorf("rollback pre-postings seed: %v", rollbackErr)
			}
			t.Fatalf("seed pre-postings message %d: %v", localID, err)
		}
		if _, err := seedTx.ExecContext(ctx, `INSERT INTO channel_messages(channel_id, local_id, message) VALUES (9, ?, 'red-fox 12.34 post')`, localID); err != nil {
			if rollbackErr := seedTx.Rollback(); rollbackErr != nil {
				t.Errorf("rollback pre-postings seed: %v", rollbackErr)
			}
			t.Fatalf("seed pre-postings channel post %d: %v", localID, err)
		}
	}
	if err := seedTx.Commit(); err != nil {
		t.Fatalf("commit pre-postings seed: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("close source schema before postings: %v", err)
	}
	h = nil

	postingsMigration := migration(postingsMigrationName, string(postingsMigrationSQL))
	h, err = openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(schema, postingsMigration))
	if err != nil {
		t.Fatalf("open completed postings backfill: %v", err)
	}
	for _, statement := range []string{
		`DELETE FROM _sqlite_message_search_postings WHERE lexeme = 'red-fox'`,
		`DELETE FROM _sqlite_channel_message_search_postings WHERE lexeme = 'red-fox'`,
		`DELETE FROM _sqlite_message_search_postings WHERE lexeme = '12.34'`,
		`DELETE FROM _sqlite_channel_message_search_postings WHERE lexeme = '12.34'`,
		`INSERT INTO _sqlite_message_search_postings(owner_id, local_id, lexeme) SELECT owner_id, local_id, '12' FROM messages`,
		`INSERT INTO _sqlite_message_search_postings(owner_id, local_id, lexeme) SELECT owner_id, local_id, '34' FROM messages`,
		`INSERT INTO _sqlite_channel_message_search_postings(channel_id, local_id, lexeme) SELECT channel_id, local_id, '12' FROM channel_messages`,
		`INSERT INTO _sqlite_channel_message_search_postings(channel_id, local_id, lexeme) SELECT channel_id, local_id, '34' FROM channel_messages`,
	} {
		if _, err := h.ExecContext(ctx, statement); err != nil {
			t.Fatalf("simulate postings from the prior tokenizer: %v", err)
		}
	}
	var incompleteSources int
	if err := h.QueryRowContext(ctx, `SELECT count(*) FROM _sqlite_global_search_postings_backfill WHERE complete = 0`).Scan(&incompleteSources); err != nil {
		t.Fatalf("read completed backfill state: %v", err)
	}
	if incompleteSources != 0 {
		t.Fatalf("incomplete source count = %d, want 0 before upgrade", incompleteSources)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("close legacy postings database: %v", err)
	}
	h = nil

	refreshMigrationSQL, err := fs.ReadFile(embeddedMigrations, "migrations_sqlite/"+refreshMigrationName)
	if err != nil {
		t.Fatalf("read compound-token refresh migration: %v", err)
	}
	h, err = openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(
		schema,
		postingsMigration,
		migration(refreshMigrationName, string(refreshMigrationSQL)),
	))
	if err != nil {
		t.Fatalf("reopen after compound-token migration: %v", err)
	}
	for _, table := range []string{"_sqlite_message_search_postings", "_sqlite_channel_message_search_postings"} {
		var got int
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE lexeme = 'red-fox'`).Scan(&got); err != nil {
			t.Fatalf("count refreshed compound tokens in %s: %v", table, err)
		}
		if got != sourceRows {
			t.Errorf("refreshed compound tokens in %s = %d, want %d", table, got, sourceRows)
		}
	}
	for _, table := range []string{"_sqlite_message_search_postings", "_sqlite_channel_message_search_postings"} {
		var decimalTokens, staleTokens int
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE lexeme = '12.34'`).Scan(&decimalTokens); err != nil {
			t.Fatalf("count refreshed decimal tokens in %s: %v", table, err)
		}
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE lexeme IN ('12', '34')`).Scan(&staleTokens); err != nil {
			t.Fatalf("count stale split-number tokens in %s: %v", table, err)
		}
		if decimalTokens != sourceRows || staleTokens != 0 {
			t.Errorf("refreshed numeric tokens in %s: decimal=%d stale=%d, want decimal=%d stale=0", table, decimalTokens, staleTokens, sourceRows)
		}
	}
	if err := h.QueryRowContext(ctx, `SELECT count(*) FROM _sqlite_global_search_postings_backfill WHERE complete = 0`).Scan(&incompleteSources); err != nil {
		t.Fatalf("read refreshed backfill state: %v", err)
	}
	if incompleteSources != 0 {
		t.Fatalf("incomplete source count = %d after upgrade, want 0", incompleteSources)
	}
}
