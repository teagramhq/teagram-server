package sqlite

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestChatRemovalHistoryPrunePlanSeeksOnlySelectedChats keeps pruning bounded
// by the requested chat ids even when an auth key has unrelated history.
func TestChatRemovalHistoryPrunePlanSeeksOnlySelectedChats(t *testing.T) {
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
	// This deliberately couples to the bundled SQLite planner's detail strings
	// to pin the composite-index seek and rowid delete. Recheck the equivalent
	// bounded access path whenever the SQLite engine version changes.
	if strings.Contains(plan, "SCAN history") || !strings.Contains(plan, "SEARCH history USING") || !strings.Contains(plan, "chat_id=?") {
		t.Fatalf("prune plan does not seek the history index by requested chat id:\n%s", plan)
	}
	if !strings.Contains(plan, "rowid=?") {
		t.Fatalf("prune plan does not delete ranked rows by rowid:\n%s", plan)
	}
}
