package sqlite_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

func TestRepeatedOutOfOrderPositionalParametersMatchPostgres(t *testing.T) {
	ctx := context.Background()
	postgres, err := pgx.Connect(ctx, pgtest.DSN(t))
	if err != nil {
		t.Fatalf("connect Postgres: %v", err)
	}
	t.Cleanup(func() {
		if err := postgres.Close(ctx); err != nil {
			t.Errorf("close Postgres: %v", err)
		}
	})

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "positional.db"), key, sqlite.Options{})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	var postgresSecond, postgresFirst, postgresAgain int64
	if err := postgres.QueryRow(ctx, `SELECT $2::bigint, $1::bigint, $2::bigint`, int64(11), int64(22)).Scan(&postgresSecond, &postgresFirst, &postgresAgain); err != nil {
		t.Fatalf("query Postgres positional parameters: %v", err)
	}
	var sqliteSecond, sqliteFirst, sqliteAgain int64
	if err := database.QueryRowContext(ctx, `SELECT CAST(?2 AS INTEGER), CAST(?1 AS INTEGER), CAST(?2 AS INTEGER)`, int64(11), int64(22)).Scan(&sqliteSecond, &sqliteFirst, &sqliteAgain); err != nil {
		t.Fatalf("query SQLite positional parameters: %v", err)
	}
	if sqliteSecond != postgresSecond || sqliteFirst != postgresFirst || sqliteAgain != postgresAgain {
		t.Fatalf("Postgres rows = %d/%d/%d, SQLite rows = %d/%d/%d", postgresSecond, postgresFirst, postgresAgain, sqliteSecond, sqliteFirst, sqliteAgain)
	}
}
