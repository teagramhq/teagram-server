package sqlite

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestUserInviteUsagePlanSearchesIssuedWindow pins the weekly quota read to an
// index search bounded by both inviter and issue time. The clock must be the
// outer loop of the join: a scan of the inviter's whole history returns the
// same count, but its cost grows with every invite that inviter ever issued.
func TestUserInviteUsagePlanSearchesIssuedWindow(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "user-invite-usage-plan.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	source, err := os.ReadFile(filepath.Join("queries", "UserInviteUsage.sql"))
	if err != nil {
		t.Fatalf("read UserInviteUsage query: %v", err)
	}
	query := strings.Replace(string(source), "sqlc.arg(inviter_user_id)", "?1", 1)

	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, int64(1))
	if err != nil {
		t.Fatalf("explain UserInviteUsage: %v", err)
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
	if !strings.Contains(plan, "issued_at>?") {
		t.Fatalf("UserInviteUsage plan does not bound the search by issued_at:\n%s", plan)
	}
	if !strings.Contains(plan, "inviter_user_id=?") {
		t.Fatalf("UserInviteUsage plan does not bound the search by inviter:\n%s", plan)
	}
}
