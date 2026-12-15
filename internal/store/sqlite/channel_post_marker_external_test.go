package sqlite_test

import (
	"path/filepath"
	"testing"

	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

func TestUpdateChannelPostMarkerMirrorsDurableSQLiteMarker(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "channel-post-marker.db"), make([]byte, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	for _, statement := range []string{
		`INSERT INTO users (id, kind) VALUES (1, 'bot')`,
		`INSERT INTO channels (id, title, creator_id) VALUES (1, 'marker', 1)`,
		`INSERT INTO channel_state (channel_id) VALUES (1)`,
		`INSERT INTO channel_participants (channel_id, user_id) VALUES (1, 1)`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed channel marker fixture: %v", err)
		}
	}

	queries := dbsqlite.New(db)
	for range 2 {
		if affected, err := queries.UpdateChannelPostMarker(ctx, dbsqlite.UpdateChannelPostMarkerParams{
			ChannelID: 1,
			UserID:    1,
		}); err != nil || affected != 1 {
			t.Fatalf("update channel post marker = rows %d, err %v; want 1 row", affected, err)
		}
		var participantAt, markerAt int64
		if err := db.QueryRowContext(ctx, `
			SELECT participant.last_post_at, marker.last_post_at
			FROM channel_participants AS participant
			JOIN channel_post_markers AS marker
			  ON marker.channel_id = participant.channel_id AND marker.user_id = participant.user_id
			WHERE participant.channel_id = 1 AND participant.user_id = 1
		`).Scan(&participantAt, &markerAt); err != nil {
			t.Fatalf("read durable channel post marker: %v", err)
		}
		if participantAt <= 0 || markerAt != participantAt {
			t.Fatalf("participant and durable post markers = %d/%d, want equal positive timestamps", participantAt, markerAt)
		}
	}
}
