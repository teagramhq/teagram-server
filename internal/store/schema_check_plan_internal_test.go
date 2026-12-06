package store

import (
	"context"
	"regexp"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
)

// maxSchemaCheckPlanningKiB bounds the planner memory of the startup schema
// check. The Lima demo runs postgres in 56 MiB; a check that plans in tens of
// MiB gets a backend OOM-killed on the first start after a migration.
const maxSchemaCheckPlanningKiB = 4096

var planningMemoryUsed = regexp.MustCompile(`Memory: used=(\d+)kB`)

func TestSchemaCheckQueryPlansInBoundedMemory(t *testing.T) {
	pgtest.SkipSQLite(t, "uses PostgreSQL query plans and raw schema fixtures")
	t.Parallel()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, pgtest.DSN(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() {
		if err := conn.Close(ctx); err != nil {
			t.Error(err)
		}
	})

	rows, err := conn.Query(ctx, "EXPLAIN (MEMORY, COSTS OFF) "+schemaCheckQuery)
	if err != nil {
		t.Fatalf("explain schema check: %v", err)
	}
	defer rows.Close()
	used := -1
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan explain: %v", err)
		}
		if m := planningMemoryUsed.FindStringSubmatch(line); m != nil {
			kib, err := strconv.Atoi(m[1])
			if err != nil {
				t.Fatalf("parse planning memory %q: %v", m[1], err)
			}
			used = kib
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("explain rows: %v", err)
	}
	if used < 0 {
		t.Fatal("EXPLAIN (MEMORY) reported no planning memory")
	}
	if used > maxSchemaCheckPlanningKiB {
		t.Fatalf("schema check plans in %d kB, limit %d kB", used, maxSchemaCheckPlanningKiB)
	}
}
