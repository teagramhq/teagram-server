package store_test

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

// Every erase and every heartbeat lists the pending records, so that read must
// not grow with the erasures already flushed.
func TestPendingAccountErasuresUseAPartialIndex(t *testing.T) {
	t.Parallel()
	pgtest.SkipSQLite(t, "reads the PostgreSQL planner")
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, pgtest.DSN(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() {
		if err := conn.Close(t.Context()); err != nil {
			t.Logf("close test connection: %v", err)
		}
	})
	if _, err := conn.Exec(ctx, `
		INSERT INTO account_erasures (user_id, deleted_at, flushed)
		SELECT n, now(), true FROM generate_series(1, 10000) AS n
	`); err != nil {
		t.Fatalf("seed flushed erasures: %v", err)
	}
	if _, err := conn.Exec(ctx, `ANALYZE account_erasures`); err != nil {
		t.Fatalf("analyze erasures: %v", err)
	}
	rows, err := conn.Query(ctx, `EXPLAIN (COSTS OFF)
		SELECT seq, user_id, deleted_at, flushed FROM account_erasures
		WHERE NOT flushed
		ORDER BY seq
	`)
	if err != nil {
		t.Fatalf("explain pending erasures: %v", err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("read plan: %v", err)
	}
	if plan := strings.Join(lines, "\n"); !strings.Contains(plan, "account_erasures_pending_idx") {
		t.Fatalf("pending erasures are not read through the partial index:\n%s", plan)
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
