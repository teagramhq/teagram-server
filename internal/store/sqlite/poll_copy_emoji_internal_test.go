package sqlite

import (
	"path/filepath"
	"testing"
)

func TestPollCopyEmojiBackfill(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "poll-emoji.db")
	key := testKey()
	before, err := openWithMigrations(ctx, path, key, Options{}, registrationInviteMigrationsBefore(t, "20261220000001"))
	if err != nil {
		t.Fatal(err)
	}
	// The old reference backfill is already complete. Seed more than one batch.
	const copies = 501
	for _, stmt := range []string{
		`UPDATE server_administration SET election_closed = 1 WHERE singleton_id = 1`,
		`INSERT INTO users (id, phone) VALUES (1, '+15550000001'), (2, '+15550000002')`,
		`INSERT INTO channels (id, title, creator_id) VALUES (9, 'polls', 1)`,
		`INSERT INTO channel_state (channel_id) VALUES (9)`,
		`WITH RECURSIVE ids(id) AS (VALUES(1) UNION ALL SELECT id+1 FROM ids WHERE id < 501)
		 INSERT INTO polls (id, creator_id, source_local_id, question, description_entities)
		 SELECT id, 1, id, x'71', '{"entities":["skip",{"type":18,"argument":7}]}' FROM ids`,
		`INSERT INTO messages (owner_id, local_id, peer_id, from_id, message, "out", fanout_id)
		 SELECT 1, id, 2, 1, 'poll', 1, id FROM polls`,
		`INSERT INTO channel_messages (channel_id, local_id, from_id, message) SELECT 9, id, 1, 'poll' FROM polls`,
		`INSERT INTO poll_message_copies (owner_id, local_id, poll_id) SELECT 1, id, id FROM polls`,
		`INSERT INTO channel_poll_messages (channel_id, local_id, poll_id) SELECT 9, id, id FROM polls`,
	} {
		if _, err := before.ExecContext(ctx, stmt); err != nil {
			closeTestDB(t, before)
			t.Fatalf("seed poll copies: %v", err)
		}
	}
	closeTestDB(t, before)

	for _, want := range []int{copies, copies - 1} {
		db, err := Open(path, key, Options{})
		if err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{"poll_message_copies", "channel_poll_messages"} {
			var got int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE custom_emoji_document_ids = '["7"]'`).Scan(&got); err != nil || got != want {
				t.Errorf("%s backfilled copies = %d, want %d: %v", table, got, want, err)
			}
			// A later reopen must not undo an explicit clear.
			if _, err := db.ExecContext(ctx, `UPDATE `+table+` SET custom_emoji_document_ids = '[]' WHERE poll_id = 1`); err != nil {
				t.Error(err)
			}
		}
		closeTestDB(t, db)
	}
}
