package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

func TestSQLitePoolRawSQLSupportsPoolAndTransactionCalls(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	key := make([]byte, 32)
	key[0] = 42
	path := filepath.Join(t.TempDir(), "store.db")
	database, err := sqlite.Open(path, key, sqlite.Options{})
	if err != nil {
		t.Fatalf("create SQLite database: %v", err)
	}
	if err := database.Close(); err != nil {
		t.Fatalf("close SQLite database: %v", err)
	}

	store, err := Open(ctx, "sqlite:"+path, key, WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	user, err := store.CreateUser(ctx, "+15551234570")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	tag, err := store.rawDB().Exec(ctx, `UPDATE users SET about = $1 WHERE id = $2`, "pool raw SQL", user.ID)
	if err != nil {
		t.Fatalf("execute raw SQL through pool: %v", err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("pool raw SQL changed %d rows, want 1", tag.RowsAffected())
	}
	rows, err := store.rawDB().Query(ctx, `SELECT about FROM users WHERE id = $1`, user.ID)
	if err != nil {
		t.Fatalf("query raw SQL through pool: %v", err)
	}
	if !rows.Next() {
		rows.Close()
		t.Fatalf("pool raw SQL returned no row: %v", rows.Err())
	}
	var about string
	if err := rows.Scan(&about); err != nil {
		rows.Close()
		t.Fatalf("scan pool raw SQL row: %v", err)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("finish pool raw SQL rows: %v", err)
	}
	if about != "pool raw SQL" {
		t.Fatalf("pool raw SQL returned about %q, want %q", about, "pool raw SQL")
	}
	if _, err := store.rawDB().Exec(ctx,
		`UPDATE users SET about = $2 WHERE id = $1`, user.ID, "reordered raw SQL write"); err != nil {
		t.Fatalf("execute reordered raw SQL through pool: %v", err)
	}
	var first, second, repeated string
	if err := store.rawDB().QueryRow(ctx,
		`SELECT $2, $1, $2`, "first", "second").Scan(&first, &second, &repeated); err != nil {
		t.Fatalf("query reordered and repeated raw SQL arguments: %v", err)
	}
	if first != "second" || second != "first" || repeated != "second" {
		t.Fatalf("reordered raw SQL values = %q, %q, %q, want %q, %q, %q", first, second, repeated,
			"second", "first", "second")
	}
	if got := rewriteSQLiteRawSQL(`SELECT $2, '$1', $1 -- $2`); got != `SELECT ?2, '$1', ?1 -- $2` {
		t.Fatalf("SQLite raw placeholder rewrite changed protected text: %q", got)
	}
	arrayRows, err := store.rawDB().Query(ctx,
		`SELECT id FROM users WHERE id = ANY($1::bigint[]) FOR SHARE`, []int64{user.ID})
	if err != nil {
		t.Fatalf("query raw SQL with a PostgreSQL array predicate: %v", err)
	}
	if !arrayRows.Next() {
		arrayRows.Close()
		t.Fatalf("array predicate returned no row: %v", arrayRows.Err())
	}
	var arrayUserID int64
	if err := arrayRows.Scan(&arrayUserID); err != nil {
		arrayRows.Close()
		t.Fatalf("scan array predicate: %v", err)
	}
	arrayRows.Close()
	if arrayUserID != user.ID {
		t.Fatalf("array predicate returned user %d, want %d", arrayUserID, user.ID)
	}

	tx, err := store.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin raw SQL transaction: %v", err)
	}
	t.Cleanup(func() {
		if err := tx.Rollback(ctx); err != nil {
			t.Errorf("rollback raw SQL transaction: %v", err)
		}
	})
	if _, err := tx.Exec(ctx, `UPDATE users SET about = $1 WHERE id = $2`, "transaction raw SQL", user.ID); err != nil {
		t.Fatalf("execute raw SQL through transaction: %v", err)
	}
	var transactionAbout string
	if err := tx.QueryRow(ctx, `SELECT about FROM users WHERE id = $1`, user.ID).Scan(&transactionAbout); err != nil {
		t.Fatalf("query raw SQL through transaction: %v", err)
	}
	if transactionAbout != "transaction raw SQL" {
		t.Fatalf("transaction raw SQL returned about %q, want %q", transactionAbout, "transaction raw SQL")
	}
}
