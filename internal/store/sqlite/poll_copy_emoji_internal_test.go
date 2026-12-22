package sqlite

import (
	"path/filepath"
	"testing"
)

func TestPollCopyEmojiUpgradeBackfillsLegacyIDs(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "poll-emoji.db")
	key := testKey()
	before, err := openWithMigrations(ctx, path, key, Options{}, registrationInviteMigrationsBefore(t, "20261220000001"))
	if err != nil {
		t.Fatal(err)
	}
	// Copy 2 still has the baseline default; copies 1 and 3 already have IDs.
	for _, stmt := range []string{
		`UPDATE server_administration SET election_closed = 1 WHERE singleton_id = 1`,
		`INSERT INTO users (id, phone) VALUES (1, '+15550000001'), (2, '+15550000002')`,
		`INSERT INTO channels (id, title, creator_id) VALUES (9, 'polls', 1)`,
		`INSERT INTO channel_state (channel_id) VALUES (9)`,
		`WITH RECURSIVE ids(id) AS (
			SELECT 1 UNION ALL SELECT id + 1 FROM ids WHERE id < 502
		)
		 INSERT INTO polls (id, creator_id, source_local_id, question, description_entities)
		 SELECT id, 1, id, x'71', '{"entities":["skip",{"type":18,"argument":7}]}' FROM ids`,
		`INSERT INTO messages (owner_id, local_id, peer_id, from_id, message, "out", fanout_id)
		 SELECT 1, id, 2, 1, 'poll', 1, id FROM polls`,
		`INSERT INTO channel_messages (channel_id, local_id, from_id, message) SELECT 9, id, 1, 'poll' FROM polls`,
		`INSERT INTO poll_message_copies (owner_id, local_id, poll_id) SELECT 1, id, id FROM polls`,
		`INSERT INTO channel_poll_messages (channel_id, local_id, poll_id) SELECT 9, id, id FROM polls`,
		`UPDATE poll_message_copies SET custom_emoji_document_ids = '["7"]' WHERE poll_id IN (1, 3)`,
		`UPDATE channel_poll_messages SET custom_emoji_document_ids = '["7"]' WHERE poll_id IN (1, 3)`,
	} {
		if _, err := before.ExecContext(ctx, stmt); err != nil {
			closeTestDB(t, before)
			t.Fatalf("seed poll copies: %v", err)
		}
	}
	closeTestDB(t, before)

	db, err := Open(path, key, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestDB(t, db)
	for _, table := range []string{"poll_message_copies", "channel_poll_messages"} {
		for i, want := range []string{`["7"]`, `["7"]`, `["7"]`} {
			var got string
			if err := db.QueryRowContext(ctx, `SELECT custom_emoji_document_ids FROM `+table+` WHERE poll_id = ?`, i+1).Scan(&got); err != nil || got != want {
				t.Errorf("%s poll %d after upgrade = %s, want %s: %v", table, i+1, got, want, err)
			}
		}
	}
	for _, tc := range []struct {
		kind  int
		scope int
	}{
		{kind: 2, scope: 1},
		{kind: 3, scope: 9},
	} {
		var count int
		if err := db.QueryRowContext(ctx, `
			SELECT count(*) FROM _sqlite_poll_copy_emoji_document_ids
			WHERE copy_kind = ? AND scope_id = ? AND file_id = '7'
		`, tc.kind, tc.scope).Scan(&count); err != nil {
			t.Fatalf("count indexed legacy poll copy IDs: %v", err)
		}
		if count != 502 {
			t.Errorf("indexed copy IDs for kind %d scope %d = %d, want all 502 rows", tc.kind, tc.scope, count)
		}
	}
}
