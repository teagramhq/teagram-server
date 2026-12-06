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
	pgtest.SkipSQLite(t, "compares positional query behavior against Postgres")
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

	const postgresQuery = `SELECT $2::bigint AS second_value, $1::bigint AS first_value, $2::bigint AS repeated_second_value`
	var postgresRow positionalParameterProbeRow
	err = postgres.QueryRow(ctx, postgresQuery, int64(11), int64(22)).Scan(
		&postgresRow.SecondValue,
		&postgresRow.FirstValue,
		&postgresRow.RepeatedSecondValue,
	)
	if err != nil {
		t.Fatalf("query Postgres positional parameters: %v", err)
	}
	sqliteRow, err := positionalParameterProbe(ctx, database, 11, 22)
	if err != nil {
		t.Fatalf("query SQLite generated positional parameters: %v", err)
	}
	want := positionalParameterProbeRow{SecondValue: 22, FirstValue: 11, RepeatedSecondValue: 22}
	if postgresRow != want {
		t.Fatalf("Postgres generated row = %#v, want %#v", postgresRow, want)
	}
	if sqliteRow != postgresRow {
		t.Fatalf("SQLite generated row = %#v, Postgres generated row = %#v", sqliteRow, postgresRow)
	}
}
