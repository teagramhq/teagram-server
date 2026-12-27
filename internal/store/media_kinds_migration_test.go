package store_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

const (
	mediaKindsMigration         = "20261227000001_message_media_kinds.sql"
	mediaKindsBackfillMigration = "20261227000002_backfill_message_media_kinds.sql"
)

// Messages written before the update are found like new ones, a row the previous
// binary writes during the rollout gets its kind too, and running the fill again
// rewrites nothing.
func TestMessageMediaKindsMigrationFillsOlderMessages(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if os.Getenv("TG_DIALECT") == "sqlite" {
		// The SQLite package replays the fill on an older database. Check here
		// that the triggers give a new message of each kind its bits.
		w := newMediaWorld(t)
		for _, filter := range globalMediaFilters {
			if got := len(w.pages(t, filter.filter, "", 100)); got != 3*filter.hits {
				t.Fatalf("%s finds %d, want %d", filter.name, got, 3*filter.hits)
			}
		}
		return
	}
	conn, name := profilePhotoDatabaseBefore(t, ctx, mediaKindsMigration)

	ownerID := profilePhotoUser(t, ctx, conn)
	peerID := profilePhotoUser(t, ctx, conn)
	const channelID = 80648001
	if _, err := conn.Exec(ctx, `INSERT INTO channels (id, title, creator_id, megagroup) VALUES ($1, 'Old media', $2, true)`,
		channelID, ownerID); err != nil {
		t.Fatalf("insert channel: %v", err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO channel_state (channel_id) VALUES ($1)`, channelID); err != nil {
		t.Fatalf("insert channel state: %v", err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO channel_participants (channel_id, user_id, role, join_pts) VALUES ($1, $2, 2, 0)`,
		channelID, ownerID); err != nil {
		t.Fatalf("insert participant: %v", err)
	}
	var fileID int64
	if err := conn.QueryRow(ctx, `
		INSERT INTO files (uploader_id, access_hash, size, mime_type, file_name, stored, subtype_rights)
		VALUES ($1, 1, 1, 'video/mp4', 'old.mp4', true, ARRAY['send_gifs', 'send_videos'])
		RETURNING id`, ownerID).Scan(&fileID); err != nil {
		t.Fatalf("insert file: %v", err)
	}
	insert := func(localID int64) {
		t.Helper()
		if _, err := conn.Exec(ctx, `
			INSERT INTO messages (owner_id, local_id, peer_id, peer_type, from_id, message, out, file_id)
			VALUES ($1, $2, $3, 1, $1, 'file', true, $4)`, ownerID, localID, peerID, fileID); err != nil {
			t.Fatalf("insert message %d: %v", localID, err)
		}
	}
	// More rows than one batch of the fill.
	if _, err := conn.Exec(ctx, `
		INSERT INTO messages (owner_id, local_id, peer_id, peer_type, from_id, message, out, file_id)
		SELECT $1, g, $2, 1, $1, 'bulk', true, $3 FROM generate_series(100, 1300) AS g`, ownerID, peerID, fileID); err != nil {
		t.Fatalf("insert bulk messages: %v", err)
	}
	insert(1)
	if _, err := conn.Exec(ctx, `
		INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id)
		VALUES ($1, 1, $2, 'old post', $3)`, channelID, ownerID, fileID); err != nil {
		t.Fatalf("insert post: %v", err)
	}

	// A later id dated 40 seconds earlier, as a slow transaction leaves it.
	if _, err := conn.Exec(ctx, `
		INSERT INTO channel_messages (channel_id, local_id, from_id, message, date)
		SELECT $1, 2, $2, 'late', date - interval '40 seconds' FROM channel_messages WHERE channel_id = $1 AND local_id = 1`,
		channelID, ownerID); err != nil {
		t.Fatalf("insert late post: %v", err)
	}

	if _, err := conn.Exec(ctx, profilePhotoReadMigration(t, mediaKindsMigration)); err != nil {
		t.Fatalf("add media kinds: %v", err)
	}
	insert(2)
	entries, err := os.ReadDir(filepath.Join("..", "..", "migrations"))
	if err != nil {
		t.Fatalf("read migrations: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".sql") && entry.Name() > mediaKindsMigration {
			if _, err := conn.Exec(ctx, profilePhotoReadMigration(t, entry.Name())); err != nil {
				t.Fatalf("apply %s: %v", entry.Name(), err)
			}
		}
	}

	var messages, posts int
	if err := conn.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM messages WHERE media_kinds = 14),
		       (SELECT count(*) FROM channel_messages WHERE media_kinds = 14)`).Scan(&messages, &posts); err != nil {
		t.Fatalf("count filled rows: %v", err)
	}
	if messages != 1203 || posts != 1 {
		t.Fatalf("filled rows = %d messages and %d posts, want 1203 and 1", messages, posts)
	}

	var skew int64
	if err := conn.QueryRow(ctx, `SELECT skew FROM channel_post_date_skews WHERE channel_id = $1`, channelID).Scan(&skew); err != nil {
		t.Fatalf("read date skew: %v", err)
	}
	if skew != 40_000_000 {
		t.Fatalf("date skew = %d microseconds, want 40 seconds", skew)
	}

	versions := func() []string {
		t.Helper()
		rows, err := conn.Query(ctx, `
			SELECT xmin::text || ':' || ctid::text FROM messages
			UNION ALL SELECT xmin::text || ':' || ctid::text FROM channel_messages
			UNION ALL SELECT xmin::text || ':' || ctid::text FROM channel_post_date_skews ORDER BY 1`)
		if err != nil {
			t.Fatalf("read row versions: %v", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var version string
			if err := rows.Scan(&version); err != nil {
				t.Fatalf("scan row version: %v", err)
			}
			out = append(out, version)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read row versions: %v", err)
		}
		return out
	}
	before := versions()
	if _, err := conn.Exec(ctx, profilePhotoReadMigration(t, mediaKindsBackfillMigration)); err != nil {
		t.Fatalf("run the fill again: %v", err)
	}
	if _, err := conn.Exec(ctx, profilePhotoReadMigration(t, "20261227000028_backfill_channel_post_date_skew.sql")); err != nil {
		t.Fatalf("run the date skew fill again: %v", err)
	}
	if !slices.Equal(before, versions()) {
		t.Fatal("the second fill rewrote rows")
	}

	s := openStore(t, pgtest.DSNFrom(name))
	hits, err := s.SearchGlobalMedia(ctx, ownerID, store.MediaSearchFilterGif, "", nil, 100)
	if err != nil {
		t.Fatalf("search old media: %v", err)
	}
	if len(hits) != 100 {
		t.Fatalf("hits = %d, want a full page of old messages", len(hits))
	}
	hits, err = s.SearchGlobalMedia(ctx, ownerID, store.MediaSearchFilterGif, "post", nil, 100)
	if err != nil || len(hits) != 1 {
		t.Fatalf("old post by text: hits = %d, err = %v, want 1", len(hits), err)
	}
}
