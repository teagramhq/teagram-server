package sqlite_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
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

	params := db.PositionalParameterProbeParams{Column1: 11, Column2: 22}
	postgresRow, err := db.New(postgres).PositionalParameterProbe(ctx, params)
	if err != nil {
		t.Fatalf("query Postgres generated positional parameters: %v", err)
	}
	sqliteRow, err := dbsqlite.New(database).PositionalParameterProbe(ctx, dbsqlite.PositionalParameterProbeParams{Column1: 11, Column2: 22})
	if err != nil {
		t.Fatalf("query SQLite generated positional parameters: %v", err)
	}
	want := db.PositionalParameterProbeRow{SecondValue: 22, FirstValue: 11, RepeatedSecondValue: 22}
	if postgresRow != want {
		t.Fatalf("Postgres generated row = %#v, want %#v", postgresRow, want)
	}
	if sqliteRow != (dbsqlite.PositionalParameterProbeRow{SecondValue: postgresRow.SecondValue, FirstValue: postgresRow.FirstValue, RepeatedSecondValue: postgresRow.RepeatedSecondValue}) {
		t.Fatalf("SQLite generated row = %#v, Postgres generated row = %#v", sqliteRow, postgresRow)
	}
}
