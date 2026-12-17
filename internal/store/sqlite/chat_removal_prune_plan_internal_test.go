package sqlite

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestChatRemovalHistoryPrunePlanUsesHistoryPrimaryKey keeps pruning on the
// composite history key when an auth key has unrelated history.
func TestChatRemovalHistoryPrunePlanUsesHistoryPrimaryKey(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "chat-removal-prune-plan.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	source, err := os.ReadFile(filepath.Join("queries", "PruneChatRemovalClientStateHistoryForAuthKey.sql"))
	if err != nil {
		t.Fatalf("read chat removal history prune query: %v", err)
	}
	query := strings.NewReplacer(
		"sqlc.arg(keep_count)", "?1",
		"sqlc.arg(owner_id)", "?2",
		"sqlc.arg(auth_key_id)", "?3",
		"sqlc.arg(chat_ids)", "?4",
	).Replace(string(source))
	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, int64(1), int64(1), int64(1), "[1,2]")
	if err != nil {
		t.Fatalf("explain chat removal history prune: %v", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close query plan rows: %v", err)
		}
	}()

	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan query plan row: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read query plan rows: %v", err)
	}

	plan := strings.Join(details, "\n")
	if !strings.Contains(plan, "sqlite_autoindex_chat_removal_client_state_history_1") {
		t.Fatalf("prune plan does not use the history primary-key index:\n%s", plan)
	}
}
