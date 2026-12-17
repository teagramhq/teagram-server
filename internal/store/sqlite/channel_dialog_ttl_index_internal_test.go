package sqlite

import (
	"path/filepath"
	"slices"
	"testing"
)

type channelDialogTTLExpiryCount struct {
	channelID int64
	depth     int64
	prefix    int64
	expiresAt int64
	count     int64
}

func readChannelDialogTTLExpiryCounts(t *testing.T, store *DB, query string, channelID int64) []channelDialogTTLExpiryCount {
	t.Helper()
	rows, err := store.QueryContext(t.Context(), query, channelID)
	if err != nil {
		t.Fatalf("read channel dialog TTL expiry counts: %v", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close channel dialog TTL expiry count rows: %v", err)
		}
	}()

	var counts []channelDialogTTLExpiryCount
	for rows.Next() {
		var count channelDialogTTLExpiryCount
		if err := rows.Scan(&count.channelID, &count.depth, &count.prefix, &count.expiresAt, &count.count); err != nil {
			t.Fatalf("scan channel dialog TTL expiry count: %v", err)
		}
		counts = append(counts, count)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read channel dialog TTL expiry counts: %v", err)
	}
	return counts
}

func TestChannelDialogTTLExpiryPrefixesTrackPostMutations(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "channel-dialog-ttl-index.db"), make([]byte, 32), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	ctx := t.Context()
	for _, statement := range []string{
		`INSERT INTO users (id, kind) VALUES (1, 'bot')`,
		`INSERT INTO channels (id, title, creator_id, ttl_period) VALUES (1, 'TTL index', 1, 86400)`,
		`INSERT INTO channel_state (channel_id) VALUES (1)`,
		`INSERT INTO channel_messages(channel_id, local_id, from_id, date, message, ttl_period, expires_at, deleted, action_type)
		 VALUES (1, 1, 1, 4102444800000000, 'first', 86400, 4102444800000000, 0, 0),
		        (1, 2, 1, 4102444800000000, 'second', 86400, 4102444800000000, 0, 0),
		        (1, 3, 1, 4102444800000001, 'third', 86400, 4102444800000001, 0, 0),
		        (1, 4, 1, 4102444800000002, 'expired', 86400, -1, 0, 0),
		        (1, 5, 1, 4102444800000003, 'deleted', 86400, 4102444800000000, 1, 0),
		        (1, 6, 1, 4102444800000005, 'service', 86400, 4102444800000001, 0, 1),
		        (1, 7, 1, 4102444800000006, 'no expiry', 0, NULL, 0, 1)`,
	} {
		if _, err := store.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed channel dialog TTL index: %v", err)
		}
	}

	assertMatchesSource := func() {
		t.Helper()
		const source = `
			WITH RECURSIVE depths(depth) AS (
				SELECT 0 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
			)
			SELECT post.channel_id, depths.depth, post.local_id >> (63 - depths.depth) AS prefix,
			       post.expires_at, count(*)
			FROM channel_messages AS post CROSS JOIN depths
			WHERE post.channel_id = ?1 AND post.local_id > 0
			  AND post.deleted = 0 AND post.expires_at > sqlite_now_unix_micros()
			GROUP BY post.channel_id, depths.depth,
			         post.local_id >> (63 - depths.depth), post.expires_at
			ORDER BY channel_id, depth, prefix, expires_at
		`
		const index = `
			SELECT channel_id, depth, prefix, expires_at, post_count
			FROM channel_post_dialog_ttl_expiries
			WHERE channel_id = ?1
			ORDER BY channel_id, depth, prefix, expires_at
		`
		got := readChannelDialogTTLExpiryCounts(t, store, index, 1)
		want := readChannelDialogTTLExpiryCounts(t, store, source, 1)
		if !slices.Equal(got, want) {
			t.Fatalf("TTL expiry prefixes = %v, want from-source rebuild %v", got, want)
		}
	}
	assertReady := func(want bool) {
		t.Helper()
		var ready bool
		if err := store.QueryRowContext(ctx, `SELECT ready FROM channel_post_dialog_ttl_state WHERE channel_id = 1`).Scan(&ready); err != nil {
			t.Fatalf("read channel dialog TTL index readiness: %v", err)
		}
		if ready != want {
			t.Fatalf("channel dialog TTL index ready = %t, want %t", ready, want)
		}
	}

	assertReady(true)
	assertMatchesSource()
	for _, statement := range []string{
		`UPDATE channel_messages SET expires_at = 4102444800000002 WHERE channel_id = 1 AND local_id = 2`,
		`UPDATE channel_messages SET deleted = 1 WHERE channel_id = 1 AND local_id = 3`,
		`DELETE FROM channel_messages WHERE channel_id = 1 AND local_id = 1`,
		`UPDATE channel_messages SET expires_at = 4102444800000000 WHERE channel_id = 1 AND local_id = 4`,
		`UPDATE channel_messages SET expires_at = NULL WHERE channel_id = 1 AND local_id = 6`,
	} {
		if _, err := store.ExecContext(ctx, statement); err != nil {
			t.Fatalf("mutate channel dialog TTL index source: %v", err)
		}
		assertMatchesSource()
	}

	if _, err := store.ExecContext(ctx, `UPDATE channel_post_summary_state SET ready = 0, expiring_ready = 0 WHERE channel_id = 1`); err != nil {
		t.Fatalf("mark summary state unready: %v", err)
	}
	assertReady(true)
	if _, err := store.ExecContext(ctx, `
		INSERT INTO channel_messages(channel_id, local_id, from_id, date, message, ttl_period, expires_at)
		VALUES (1, 8, 1, 4102444800000008, 'inserted while unready', 86400, 4102444800000003)
	`); err != nil {
		t.Fatalf("insert while summary state is unready: %v", err)
	}
	assertMatchesSource()
	if _, err := store.ExecContext(ctx, `UPDATE channel_post_summary_state SET ready = 1, expiring_ready = 1 WHERE channel_id = 1`); err != nil {
		t.Fatalf("rebuild summary indexes: %v", err)
	}
	assertReady(true)
	assertMatchesSource()
}
