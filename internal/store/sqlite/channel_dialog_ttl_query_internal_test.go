package sqlite

import (
	"context"
	"path/filepath"
	"testing"
)

func TestChannelDialogQueriesIncludeTTLPostImmediatelyAfterEvenFloor(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "channel-dialog-even-floor.db"), make([]byte, 32), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	for _, statement := range []string{
		`INSERT INTO users (id, kind) VALUES (1, 'bot')`,
		`INSERT INTO channels (id, title, creator_id) VALUES (1, 'TTL floor successor', 1)`,
		`INSERT INTO channel_state (channel_id, next_local_id) VALUES (1, 5)`,
		`INSERT INTO channel_participants (channel_id, user_id, available_min_id) VALUES (1, 1, 2)`,
		`INSERT INTO channel_messages(channel_id, local_id, from_id, date, message, deleted) VALUES (1, 3, 1, 3, 'live TTL successor', 0), (1, 4, 1, 4, 'newer deleted post', 1)`,
		`UPDATE channel_messages SET expires_at = 4102444800000000 WHERE channel_id = 1 AND local_id = 3`,
	} {
		if _, err := store.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed even-floor dialog fixture: %v", err)
		}
	}
	values := map[string]any{
		"channel_ids":    "[1]",
		"exclude_pinned": int64(0),
		"owner_id":       int64(1),
		"user_id":        int64(1),
		"top_local_id":   int64(3),
	}
	for name, query := range map[string]string{
		"ChannelDialogsForUser":      channelDialogsForUserSummarySQL,
		"PeerChannelDialogsForOwner": peerChannelDialogsForOwnerSummarySQL,
	} {
		t.Run(name, func(t *testing.T) {
			channelSummaryQuerySteps(t, store, query, values)
		})
	}
}
