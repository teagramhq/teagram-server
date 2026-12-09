package sqlite

import (
	"context"
	"io/fs"
	"path/filepath"
	"slices"
	"testing"
)

func TestCustomEmojiReferenceBackfillReopensStringEntities(t *testing.T) {
	ctx := context.Background()
	const (
		referenceMigrationName = "20261207000001_custom_emoji_message_references.sql"
		guardMigrationName     = "20261208000003_custom_emoji_entity_object_guard.sql"
	)
	readMigration := func(name string) migrationFile {
		t.Helper()
		body, err := fs.ReadFile(embeddedMigrations, "migrations_sqlite/"+name)
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		return migration(name, string(body))
	}
	schema := migration("20261206000000_emoji_sources.sql", `
CREATE TABLE messages (
	owner_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	entities TEXT,
	PRIMARY KEY (owner_id, local_id)
);
CREATE TABLE channel_messages (
	channel_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	entities TEXT,
	PRIMARY KEY (channel_id, local_id)
);
CREATE TABLE polls (
	id INTEGER PRIMARY KEY,
	description_entities TEXT
);
CREATE TABLE poll_message_copies (
	owner_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	poll_id INTEGER NOT NULL,
	PRIMARY KEY (owner_id, local_id)
);
CREATE TABLE channel_poll_messages (
	channel_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	poll_id INTEGER NOT NULL,
	PRIMARY KEY (channel_id, local_id)
);
`)
	path := filepath.Join(t.TempDir(), "store.db")
	h, err := openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(schema))
	if err != nil {
		t.Fatalf("open pre-reference SQLite schema: %v", err)
	}
	// A valid entities array with a plain string entry, written before the
	// reference triggers existed. PostgreSQL skips the string and keeps the emoji.
	const entities = `{"entities":["plain string entry",{"type":18,"offset":0,"length":1,"argument":7}]}`
	for _, statement := range []string{
		`INSERT INTO messages(owner_id, local_id, entities) VALUES (1, 1, '` + entities + `')`,
		`INSERT INTO channel_messages(channel_id, local_id, entities) VALUES (9, 1, '` + entities + `')`,
		`INSERT INTO polls(id, description_entities) VALUES (3, '` + entities + `')`,
		`INSERT INTO poll_message_copies(owner_id, local_id, poll_id) VALUES (1, 2, 3)`,
		`INSERT INTO channel_poll_messages(channel_id, local_id, poll_id) VALUES (9, 2, 3)`,
	} {
		if _, err := h.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed pre-reference row: %v", err)
		}
	}
	if err := h.Close(); err != nil {
		t.Fatalf("close pre-reference SQLite schema: %v", err)
	}

	h, err = openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(
		schema,
		readMigration(referenceMigrationName),
		readMigration(guardMigrationName),
	))
	if err != nil {
		t.Fatalf("reopen database with the reference migration: %v", err)
	}
	defer closeTestDB(t, h)

	var kinds []int64
	rows, err := h.QueryContext(ctx, `SELECT source_kind FROM _sqlite_custom_emoji_message_references WHERE file_id = 7 ORDER BY source_kind`)
	if err != nil {
		t.Fatalf("read backfilled emoji references: %v", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close backfilled emoji references: %v", err)
		}
	}()
	for rows.Next() {
		var kind int64
		if err := rows.Scan(&kind); err != nil {
			t.Fatalf("scan backfilled emoji reference: %v", err)
		}
		kinds = append(kinds, kind)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read backfilled emoji references: %v", err)
	}
	if want := []int64{0, 1, 2, 3}; !slices.Equal(kinds, want) {
		t.Fatalf("backfilled emoji reference source kinds = %v, want %v", kinds, want)
	}
}
