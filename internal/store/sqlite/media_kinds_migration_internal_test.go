package sqlite

import (
	"context"
	"io/fs"
	"path/filepath"
	"testing"
)

func TestMessageMediaKindsMigrationFillsOlderMessages(t *testing.T) {
	ctx := context.Background()
	const migration = "20261227000001_message_media_kinds.sql"
	path := filepath.Join(t.TempDir(), "media-kinds-migration.db")
	key := testKey()
	before, err := openWithMigrations(ctx, path, key, Options{}, registrationInviteMigrationsBefore(t, migration))
	if err != nil {
		t.Fatalf("open database before the media kind migration: %v", err)
	}
	for _, seed := range []string{
		`UPDATE server_administration SET election_closed = 1 WHERE singleton_id = 1`,
		`INSERT INTO users (id, kind) VALUES (1, 'human'), (2, 'human')`,
		`INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name, stored, subtype_rights)
		 VALUES (7, 1, 1, 1, 'video/mp4', 'old.mp4', true, '["send_gifs","send_videos"]')`,
		`INSERT INTO messages (owner_id, local_id, peer_id, peer_type, from_id, message, out, file_id)
		 VALUES (1, 1, 2, 1, 1, 'old file', true, 7), (1, 2, 2, 1, 1, 'old text', true, 0)`,
		`INSERT INTO channels (id, title, creator_id, megagroup) VALUES (9, 'Old', 1, false)`,
		`INSERT INTO channel_state (channel_id, pts, next_local_id) VALUES (9, 1, 2)`,
		`INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id, date) VALUES (9, 1, 1, 'old post', 7, 100000000)`,
		`INSERT INTO channel_messages (channel_id, local_id, from_id, message, date) VALUES (9, 2, 1, 'late', 60000000)`,
	} {
		if _, err := before.ExecContext(ctx, seed); err != nil {
			t.Fatalf("seed before migration: %v", err)
		}
	}
	if err := before.Close(); err != nil {
		t.Fatalf("close pre-migration database: %v", err)
	}

	db, err := Open(path, key, Options{})
	if err != nil {
		t.Fatalf("apply media kind migrations: %v", err)
	}
	t.Cleanup(func() { closeTestDB(t, db) })
	var file, text any
	if err := db.QueryRowContext(ctx, `
		SELECT (SELECT media_kinds FROM messages WHERE owner_id = 1 AND local_id = 1),
		       (SELECT media_kinds FROM messages WHERE owner_id = 1 AND local_id = 2)`).Scan(&file, &text); err != nil {
		t.Fatalf("read filled kinds: %v", err)
	}
	if file != int64(14) || text != nil {
		t.Fatalf("media kinds = %v and %v, want 14 and NULL", file, text)
	}
	// Document, video and GIF, each under both words, for the one private copy.
	var postings int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM _sqlite_media_search_postings`).Scan(&postings); err != nil {
		t.Fatalf("count filled postings: %v", err)
	}
	if postings != 6 {
		t.Fatalf("media postings = %d, want 6", postings)
	}

	var skew int64
	if err := db.QueryRowContext(ctx, `SELECT post_date_skew FROM channel_state WHERE channel_id = 9`).Scan(&skew); err != nil {
		t.Fatalf("read date skew: %v", err)
	}
	if skew != 40_000_000 {
		t.Fatalf("date skew = %d microseconds, want 40 seconds", skew)
	}
	// Running the fills again finds nothing to do: no row is written, so no
	// trigger rebuilds a posting.
	var body []byte
	for _, fill := range []string{
		"20261227000002_backfill_message_media_kinds.sql", "20261227000028_backfill_channel_post_date_skew.sql",
	} {
		part, err := fs.ReadFile(embeddedMigrations, "migrations_sqlite/"+fill)
		if err != nil {
			t.Fatalf("read %s: %v", fill, err)
		}
		body = append(body, part...)
	}
	conn, err := db.writer.Conn(ctx)
	if err != nil {
		t.Fatalf("open writer connection: %v", err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Errorf("close writer connection: %v", err)
		}
	}()
	changes := func() (n int) {
		if err := conn.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&n); err != nil {
			t.Fatalf("count changes: %v", err)
		}
		return n
	}
	before2 := changes()
	if _, err := conn.ExecContext(ctx, string(body)); err != nil {
		t.Fatalf("run the fill again: %v", err)
	}
	if got := changes() - before2; got != 0 {
		t.Fatalf("the second fill changed %d rows, want 0", got)
	}
}
