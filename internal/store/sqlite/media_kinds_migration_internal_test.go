package sqlite

import (
	"context"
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
	// Document, video and GIF, each under both words.
	var postings int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM _sqlite_media_search_postings`).Scan(&postings); err != nil {
		t.Fatalf("count filled postings: %v", err)
	}
	if postings != 6 {
		t.Fatalf("media postings = %d, want 6", postings)
	}
}
