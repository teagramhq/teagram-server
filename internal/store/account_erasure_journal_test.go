package store_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/store"
)

// Every erase and every heartbeat lists the pending records, so that read must
// not grow with the erasures already flushed.
func TestPendingAccountErasuresUseAPartialIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := open(t)
	sqliteDialect := os.Getenv("TG_DIALECT") == "sqlite"
	explain := "EXPLAIN QUERY PLAN "
	// SQLite picks this plan without statistics. PostgreSQL needs a table worth
	// indexing.
	if !sqliteDialect {
		explain = "EXPLAIN (COSTS OFF) "
		for _, statement := range []string{
			`INSERT INTO account_erasures (user_id, deleted_at, flushed)
			 SELECT n, now(), true FROM generate_series(1, 10000) AS n`,
			`ANALYZE account_erasures`,
		} {
			if _, err := store.StorePool(s).Exec(ctx, statement); err != nil {
				t.Fatalf("seed flushed erasures: %v", err)
			}
		}
	}
	rows, err := store.QueryStoreSQLForTest(ctx, s, explain+`
		SELECT seq, user_id, deleted_at, flushed FROM account_erasures
		WHERE NOT flushed
		ORDER BY seq
	`)
	if err != nil {
		t.Fatalf("explain pending erasures: %v", err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		columns := []any{&line}
		if sqliteDialect {
			var id, parent, unused int
			columns = []any{&id, &parent, &unused, &line}
		}
		if err := rows.Scan(columns...); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan.WriteString(line + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read plan: %v", err)
	}
	if !strings.Contains(plan.String(), "account_erasures_pending_idx") {
		t.Fatalf("pending erasures are not read through the partial index:\n%s", plan.String())
	}
}

func TestReplayAccountErasureRefusesAnUnnumberedRecord(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := open(t)
	if _, err := s.CreateUser(ctx, "+15551830000"); err != nil {
		t.Fatalf("create administrator: %v", err)
	}
	u, err := s.CreateUser(ctx, "+15551830001")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	for _, r := range []store.AccountErasure{
		{Seq: 0, UserID: u.ID, DeletedAt: at},
		{Seq: -1, UserID: u.ID, DeletedAt: at},
		{Seq: 1, UserID: 0, DeletedAt: at},
		{Seq: 1, UserID: -1, DeletedAt: at},
	} {
		if err := s.ReplayAccountErasure(ctx, r); err == nil {
			t.Errorf("replay of sequence %d, user %d succeeded", r.Seq, r.UserID)
		}
	}
	rows, err := s.AccountErasures(ctx)
	if err != nil {
		t.Fatalf("list erasures: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("outbox = %+v, want empty", rows)
	}
}
