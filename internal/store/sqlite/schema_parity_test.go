//nolint:testpackage // In-package parity checks need read pools and the internal migrator.
package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
)

type columnShape struct {
	class    string
	nullable bool
}

type indexShape struct {
	table            string
	name             string
	method           string
	unique           bool
	nullsNotDistinct bool
	partial          bool
	primary          bool
	columns          []string
	expressions      []string
	directions       []string
	collations       []string
	predicate        string
}

type foreignKeyShape struct {
	table      string
	columns    []string
	reference  string
	refColumns []string
	onUpdate   string
	onDelete   string
}

type schemaShape struct {
	tables          map[string]map[string]columnShape
	primaryKeys     map[string][]string
	indexes         []indexShape
	foreignKeys     []foreignKeyShape
	timestampFields map[string][]string
}

// SQLite does not provide equivalent access methods for these PostgreSQL indexes.
// The reason for each omission is part of the schema parity contract.
var postgresOnlyIndexes = map[string]string{
	"channel_messages_channel_custom_emoji_document_ids_gin_idx":      "GIN custom-emoji array search; search query port is deferred",
	"channel_messages_message_tsv_idx":                                "PostgreSQL GIN full-text index is replaced by the SQLite FTS5 index and triggers",
	"channel_messages_media_text_idx":                                 "GIN media-and-text index is replaced by ordered SQLite posting tables and triggers",
	"channel_messages_visible_channels_custom_emoji_gist_idx":         "GiST trigram search; search query port is deferred",
	"channel_poll_messages_channel_custom_emoji_document_ids_gin_idx": "GIN custom-emoji array search; search query port is deferred",
	"channels_public_title_tsv_idx":                                   "PostgreSQL GIN full-text index is replaced by the SQLite FTS5 index and triggers",
	"messages_message_tsv_idx":                                        "PostgreSQL GIN full-text index is replaced by the SQLite FTS5 index and triggers",
	"messages_media_text_idx":                                         "GIN media-and-text index is replaced by ordered SQLite posting tables and triggers",
	"messages_owner_custom_emoji_document_ids_gin_idx":                "GIN custom-emoji array search; search query port is deferred",
	"poll_message_copies_owner_custom_emoji_document_ids_gin_idx":     "GIN custom-emoji array search; search query port is deferred",
	"user_created_sticker_sets_live_short_name_literal_trgm_idx":      "GIN trigram search; search query port is deferred",
	"user_created_sticker_sets_live_short_name_trgm_idx":              "GIN trigram search; search query port is deferred",
	"user_created_sticker_sets_live_title_literal_trgm_idx":           "GIN trigram search; search query port is deferred",
	"user_created_sticker_sets_live_title_trgm_idx":                   "GIN trigram search; search query port is deferred",
	"users_name_tsv_idx":                                              "PostgreSQL GIN full-text index is replaced by the SQLite FTS5 index and triggers",
}

// SQLite-only indexes keep the SQLite dialog-preview and calendar plans bounded
// without changing the PostgreSQL schema or queries.
var sqliteOnlyIndexes = map[string]string{
	"channel_messages_visible_local_idx":     "SQLite dialog-preview index for never-expiring posts",
	"channel_messages_visible_expiry_idx":    "SQLite dialog-preview index for unexpired TTL existence checks",
	"channel_messages_visible_ttl_local_idx": "SQLite dialog-preview index for local-ID ordered TTL lookups",
	"messages_owner_peer_media_idx":          "SQLite calendar index for one dialog's media by ID",
	"messages_owner_peer_media_date_idx":     "SQLite calendar index for one dialog's media by date",
}

// SQLite-only tables maintain the bounded per-local-ID TTL expiry lookup.
var sqliteOnlyTables = map[string]string{
	"channel_post_dialog_ttl_state":    "readiness state for the SQLite dialog-preview TTL expiry index",
	"channel_post_dialog_ttl_expiries": "per-local-ID expiry prefixes for bounded SQLite dialog previews",
}

func TestEmbeddedSQLiteSchemaMatchesPostgres(t *testing.T) {
	t.Parallel()
	pgtest.SkipSQLite(t, "compares SQLite schema against Postgres metadata")
	ctx := context.Background()
	postgres, err := pgx.Connect(ctx, pgtest.DSN(t))
	if err != nil {
		t.Fatalf("connect to migrated Postgres schema: %v", err)
	}
	assertPostgresDatabaseUsesBytewiseDefaultCollation(t, ctx, postgres)
	t.Cleanup(func() {
		if err := postgres.Close(ctx); err != nil {
			t.Errorf("close Postgres schema connection: %v", err)
		}
	})

	sqliteDB, err := Open(filepath.Join(t.TempDir(), "schema.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open embedded SQLite schema: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteDB.Close(); err != nil {
			t.Errorf("close SQLite schema database: %v", err)
		}
	})

	postgresSchema := readPostgresSchema(t, ctx, postgres)
	differences := compareSchemaShapes(postgresSchema, readSQLiteSchema(t, ctx, sqliteDB.reader))
	if len(differences) != 0 {
		t.Fatalf("SQLite schema differs from Postgres:\n - %s", strings.Join(differences, "\n - "))
	}
	timestampDifferences := compareTimestampStorage(ctx, postgresSchema, sqliteDB.reader)
	if len(timestampDifferences) != 0 {
		t.Fatalf("SQLite timestamp columns lack INTEGER storage checks:\n - %s", strings.Join(timestampDifferences, "\n - "))
	}
}

func assertPostgresDatabaseUsesBytewiseDefaultCollation(t *testing.T, ctx context.Context, conn *pgx.Conn) {
	t.Helper()
	var collation string
	if err := conn.QueryRow(ctx, `SELECT datcollate FROM pg_database WHERE datname=current_database()`).Scan(&collation); err != nil {
		t.Fatalf("read Postgres database collation: %v", err)
	}
	if collation != "C" && collation != "POSIX" {
		t.Fatalf("Postgres database collation is %q, want C or POSIX for SQLite BINARY parity", collation)
	}
}

func TestPostgresMigrationsAfterSQLiteCutoffHaveSQLiteCoverage(t *testing.T) {
	const cutoff uint64 = 20261127000002

	postgresDir := filepath.Join("..", "..", "..", "migrations")
	sqliteDir := "migrations_sqlite"
	if err := validatePostgresMigrationsHaveSQLiteCoverage(t, os.DirFS(postgresDir), os.DirFS(sqliteDir), cutoff); err != nil {
		t.Fatal(err)
	}
}

func validatePostgresMigrationsHaveSQLiteCoverage(t *testing.T, postgresFS, sqliteFS fs.FS, cutoff uint64) error {
	t.Helper()
	sqliteMigrations, err := readMigrations(sqliteFS)
	if err != nil {
		return fmt.Errorf("read SQLite migrations: %w", err)
	}
	sqliteVersions := make(map[uint64]bool, len(sqliteMigrations))
	for _, migration := range sqliteMigrations {
		sqliteVersions[migration.order] = true
	}
	postgresMigrations, err := readMigrations(postgresFS)
	if err != nil {
		return fmt.Errorf("read Postgres migrations: %w", err)
	}
	for _, migration := range postgresMigrations {
		if migration.order <= cutoff || sqliteVersions[migration.order] {
			continue
		}
		chain, err := sqliteMigrationChainFS(postgresFS, sqliteFS, cutoff, migration.order)
		if err != nil {
			return fmt.Errorf("build SQLite migration chain through %s: %w", migration.name, err)
		}
		db, err := openWithMigrations(context.Background(), filepath.Join(t.TempDir(), "migration-"+migration.version+".db"), testKey(), Options{}, chain)
		if err != nil {
			return fmt.Errorf("apply SQLite-compatible migration chain through %s: Postgres migration needs migrations_sqlite/%s_*.sql: %w", migration.version, migration.version, err)
		}
		if err := db.Close(); err != nil {
			return fmt.Errorf("close SQLite migration chain through %s: %w", migration.version, err)
		}
	}
	return nil
}

func TestPostgresMigrationCoverageGate(t *testing.T) {
	const cutoff uint64 = 20261127000002

	tests := []struct {
		name           string
		postgres       string
		sqlite         string
		wantErrorMatch string
	}{
		{
			name:           "unpaired non-applicable migration fails",
			postgres:       "CREATE INDEX baseline_value_idx ON baseline USING gin (value);",
			wantErrorMatch: "migrations_sqlite/20261128000001_*.sql",
		},
		{
			name:     "unpaired applicable migration passes",
			postgres: "ALTER TABLE baseline ADD COLUMN extra TEXT;",
		},
		{
			name:     "paired migration is skipped by coverage gate",
			postgres: "CREATE INDEX baseline_value_idx ON baseline USING gin (value);",
			sqlite:   "THIS IS NOT SQLITE SQL;",
		},
		{
			name:     "paired migration with Teagram PostgreSQL header is skipped",
			postgres: "-- Teagram migration notes\nCREATE INDEX baseline_value_idx ON baseline USING gin (value);",
			sqlite:   "ALTER TABLE baseline ADD COLUMN extra TEXT;",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			postgresFS := fstest.MapFS{
				"20261128000001_candidate.sql": {Data: []byte(tt.postgres)},
			}
			sqliteFS := fstest.MapFS{
				"20261127000002_baseline.sql": {Data: []byte("CREATE TABLE baseline (id INTEGER PRIMARY KEY, value TEXT);\n")},
			}
			if tt.sqlite != "" {
				sqliteFS["20261128000001_candidate.sql"] = &fstest.MapFile{Data: []byte(tt.sqlite)}
			}

			err := validatePostgresMigrationsHaveSQLiteCoverage(t, postgresFS, sqliteFS, cutoff)
			if tt.wantErrorMatch != "" {
				if err == nil {
					t.Fatal("coverage gate accepted an unpaired non-applicable migration")
				}
				if !strings.Contains(err.Error(), tt.wantErrorMatch) {
					t.Fatalf("coverage gate failed for the wrong reason: %v", err)
				}
			}
			if tt.wantErrorMatch == "" && err != nil {
				t.Fatalf("coverage gate rejected migration: %v", err)
			}
		})
	}
}

func sqliteMigrationChainFS(postgresFS, sqliteFS fs.FS, cutoff, through uint64) (fstest.MapFS, error) {
	if through < cutoff {
		return nil, fmt.Errorf("migration %d precedes SQLite baseline %d", through, cutoff)
	}
	postgresMigrations, err := readMigrations(postgresFS)
	if err != nil {
		return nil, fmt.Errorf("read Postgres migrations: %w", err)
	}
	sqliteMigrations, err := readMigrations(sqliteFS)
	if err != nil {
		return nil, fmt.Errorf("read SQLite migrations: %w", err)
	}
	var baseline *migrationSource
	selected := make(map[uint64]migrationSource)
	for _, migration := range postgresMigrations {
		if migration.order > cutoff && migration.order <= through {
			selected[migration.order] = migration
		}
	}
	for i := range sqliteMigrations {
		migration := sqliteMigrations[i]
		if migration.order == cutoff {
			baseline = &sqliteMigrations[i]
			continue
		}
		if migration.order > cutoff && migration.order <= through {
			selected[migration.order] = migration
		}
	}
	if baseline == nil {
		return nil, fmt.Errorf("SQLite migrations have no baseline at cutoff %d", cutoff)
	}
	if _, ok := selected[through]; !ok {
		return nil, fmt.Errorf("no SQLite or Postgres migration at candidate version %d", through)
	}
	chain := fstest.MapFS{baseline.name: &fstest.MapFile{Data: baseline.sql}}
	for _, migration := range selected {
		chain[migration.name] = &fstest.MapFile{Data: migration.sql}
	}
	return chain, nil
}

func TestSQLiteMigrationChainUsesPriorSidecar(t *testing.T) {
	const cutoff uint64 = 20261127000002
	const candidate uint64 = 20261128000002

	postgresMigrations := fstest.MapFS{
		"20261127000002_baseline.sql":  {Data: []byte("CREATE TABLE baseline (id INTEGER PRIMARY KEY);\n")},
		"20261128000001_prior.sql":     {Data: []byte("CREATE TABLE sidecar_dependency (id INTEGER GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY);\n")},
		"20261128000002_candidate.sql": {Data: []byte("CREATE INDEX sidecar_dependency_id_idx ON sidecar_dependency (id);\n")},
	}
	sqliteMigrations := fstest.MapFS{
		"20261127000002_baseline.sql": {Data: []byte("CREATE TABLE baseline (id INTEGER PRIMARY KEY);\n")},
		"20261128000001_prior.sql":    {Data: []byte("CREATE TABLE sidecar_dependency (id INTEGER PRIMARY KEY);\n")},
	}

	chain, err := sqliteMigrationChainFS(postgresMigrations, sqliteMigrations, cutoff, candidate)
	if err != nil {
		t.Fatalf("build SQLite migration chain: %v", err)
	}
	db, err := openWithMigrations(context.Background(), filepath.Join(t.TempDir(), "migration-chain.db"), testKey(), Options{}, chain)
	if err != nil {
		t.Fatalf("open SQLite migration chain through candidate %d: %v", candidate, err)
	}
	defer closeTestDB(t, db)

	var indexCount int
	if err := db.reader.QueryRowContext(context.Background(), `SELECT count(*) FROM sqlite_schema WHERE type='index' AND name='sidecar_dependency_id_idx'`).Scan(&indexCount); err != nil {
		t.Fatalf("check candidate index: %v", err)
	}
	if indexCount != 1 {
		t.Fatalf("candidate index count = %d, want 1", indexCount)
	}
}

func TestSQLiteMigrationCommitClearsServerAdministrationGuard(t *testing.T) {
	t.Parallel()
	migrations := fstest.MapFS{
		"20261127000002_baseline.sql": {Data: []byte(`
CREATE TABLE server_administration (
    singleton_id INTEGER PRIMARY KEY,
    election_closed INTEGER NOT NULL
);
INSERT INTO server_administration(singleton_id, election_closed) VALUES (1, 1);
CREATE TABLE _sqlite_server_admin_closed (singleton_id INTEGER PRIMARY KEY);
INSERT INTO _sqlite_server_admin_closed(singleton_id) VALUES (1);
CREATE TABLE _sqlite_human_user_guard (
    guard_id INTEGER PRIMARY KEY,
    user_id INTEGER NOT NULL,
    singleton_id INTEGER NOT NULL DEFAULT 1
        REFERENCES _sqlite_server_admin_closed(singleton_id) DEFERRABLE INITIALLY DEFERRED
);
CREATE TABLE users (id INTEGER PRIMARY KEY, kind TEXT NOT NULL);
CREATE TRIGGER users_require_closed_server_administration
AFTER INSERT ON users
WHEN NEW.kind <> 'bot'
BEGIN
    INSERT INTO _sqlite_human_user_guard(user_id) VALUES (NEW.id);
END;
`)},
		"20261128000001_insert_human.sql": {Data: []byte(`INSERT INTO users(id, kind) VALUES (1, 'human');`)},
	}
	db, err := openWithMigrations(context.Background(), filepath.Join(t.TempDir(), "migration-election-guard.db"), testKey(), Options{}, migrations)
	if err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	defer closeTestDB(t, db)

	var guardRows int
	if err := db.QueryRowContext(context.Background(), `SELECT count(*) FROM _sqlite_human_user_guard`).Scan(&guardRows); err != nil {
		t.Fatalf("read migration election guards: %v", err)
	}
	if guardRows != 0 {
		t.Fatalf("guard rows after migration = %d, want 0", guardRows)
	}

	tx, err := db.BeginWriteTx(context.Background())
	if err != nil {
		t.Fatalf("begin election reopen transaction: %v", err)
	}
	if _, err := tx.ExecContext(context.Background(), `UPDATE server_administration SET election_closed=0 WHERE singleton_id=1`); err != nil {
		t.Fatalf("reopen election after migration: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit election reopen after migration: %v", err)
	}
}

func TestSQLiteMigrationRejectsHumanWhenElectionOpen(t *testing.T) {
	t.Parallel()
	migrations := fstest.MapFS{
		"20261127000002_baseline.sql": {Data: []byte(`
CREATE TABLE server_administration (
    singleton_id INTEGER PRIMARY KEY,
    election_closed INTEGER NOT NULL
);
INSERT INTO server_administration(singleton_id, election_closed) VALUES (1, 0);
CREATE TABLE _sqlite_server_admin_closed (singleton_id INTEGER PRIMARY KEY);
CREATE TABLE _sqlite_human_user_guard (
    guard_id INTEGER PRIMARY KEY,
    user_id INTEGER NOT NULL,
    singleton_id INTEGER NOT NULL DEFAULT 1
        REFERENCES _sqlite_server_admin_closed(singleton_id) DEFERRABLE INITIALLY DEFERRED
);
CREATE TABLE users (id INTEGER PRIMARY KEY, kind TEXT NOT NULL);
CREATE TRIGGER users_require_closed_server_administration
AFTER INSERT ON users
WHEN NEW.kind <> 'bot'
BEGIN
    INSERT INTO _sqlite_human_user_guard(user_id) VALUES (NEW.id);
END;
`)},
		"20261128000001_insert_human.sql": {Data: []byte(`INSERT INTO users(id, kind) VALUES (1, 'human');`)},
	}
	_, err := openWithMigrations(context.Background(), filepath.Join(t.TempDir(), "migration-open-election.db"), testKey(), Options{}, migrations)
	if err == nil || !strings.Contains(err.Error(), "server administrator election is open") {
		t.Fatalf("open-election human migration error = %v, want election-open error", err)
	}
}

func TestSQLiteTimestampsRoundTripAsUnixMicroseconds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "timestamps.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	if _, err := db.ExecContext(ctx, `CREATE TABLE timestamp_probe (id INTEGER PRIMARY KEY, at INTEGER NOT NULL)`); err != nil {
		t.Fatalf("create timestamp probe: %v", err)
	}

	wholeSecond := time.Date(2026, time.December, 2, 1, 2, 3, 0, time.UTC)
	firstFraction := wholeSecond.Add(123456 * time.Microsecond)
	secondFraction := firstFraction.Add(time.Microsecond)
	halfMicrosecond := wholeSecond.Add(500 * time.Nanosecond)
	if _, err := db.ExecContext(ctx, `INSERT INTO timestamp_probe(id, at) VALUES (?, ?)`, 1, secondFraction); err != nil {
		t.Fatalf("insert timestamp %s: %v", secondFraction.Format(time.RFC3339Nano), err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO timestamp_probe(id, at) VALUES (:id, :at)`, sql.Named("id", 2), sql.Named("at", sql.NullTime{Time: wholeSecond, Valid: true})); err != nil {
		t.Fatalf("insert timestamp %s through named NullTime: %v", wholeSecond.Format(time.RFC3339Nano), err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO timestamp_probe(id, at) VALUES (?, ?)`, 3, sql.NullTime{Time: firstFraction, Valid: true}); err != nil {
		t.Fatalf("insert timestamp %s through NullTime: %v", firstFraction.Format(time.RFC3339Nano), err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO timestamp_probe(id, at) VALUES (?, ?)`, 4, halfMicrosecond); err != nil {
		t.Fatalf("insert sub-microsecond timestamp %s: %v", halfMicrosecond.Format(time.RFC3339Nano), err)
	}

	var nonIntegerValues int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM timestamp_probe WHERE typeof(at) <> 'integer'`).Scan(&nonIntegerValues); err != nil {
		t.Fatalf("inspect stored timestamp type: %v", err)
	}
	if nonIntegerValues != 0 {
		t.Fatalf("%d timestamps are not stored as integers", nonIntegerValues)
	}

	rows, err := db.QueryContext(ctx, `SELECT at FROM timestamp_probe ORDER BY at, id`)
	if err != nil {
		t.Fatalf("read timestamps in order: %v", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close timestamp rows: %v", err)
		}
	}()
	want := []time.Time{wholeSecond, wholeSecond, firstFraction, secondFraction}
	for i, expected := range want {
		if !rows.Next() {
			t.Fatalf("timestamp row %d missing: %v", i, rows.Err())
		}
		var got time.Time
		if err := rows.Scan(&got); err != nil {
			t.Fatalf("scan timestamp row %d: %v", i, err)
		}
		if !got.Equal(expected) {
			t.Errorf("timestamp row %d = %s, want %s", i, got.Format(time.RFC3339Nano), expected.Format(time.RFC3339Nano))
		}
	}
	if rows.Next() {
		t.Fatal("unexpected extra timestamp row")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate timestamps: %v", err)
	}
}

func TestSQLiteNullableTimestampBindingUsesIntegerStorage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "nullable-timestamp.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id, kind) VALUES (1, 'bot')`); err != nil {
		t.Fatalf("insert message owner: %v", err)
	}

	at := time.Date(2026, 12, 2, 11, 12, 13, 123456000, time.UTC)
	value := sql.Null[time.Time]{V: at, Valid: true}
	if _, err := db.ExecContext(ctx, `INSERT INTO messages(owner_id, local_id, peer_id, from_id, message, out, edit_date) VALUES (1, 1, 2, 1, 'timestamp probe', 1, ?)`, value); err != nil {
		t.Fatalf("insert nullable timestamp: %v", err)
	}
	var storageClass string
	var got int64
	if err := db.QueryRowContext(ctx, `SELECT typeof(edit_date), edit_date FROM messages WHERE owner_id=1 AND local_id=1`).Scan(&storageClass, &got); err != nil {
		t.Fatalf("read nullable timestamp: %v", err)
	}
	if storageClass != "integer" {
		t.Fatalf("nullable timestamp storage class = %q, want integer", storageClass)
	}
	if got != at.UnixMicro() {
		t.Fatalf("nullable timestamp = %d, want Unix microseconds %d", got, at.UnixMicro())
	}

	var inRange int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM messages WHERE edit_date >= ? AND edit_date < ?`, at.Add(-time.Microsecond), at.Add(time.Microsecond)).Scan(&inRange); err != nil {
		t.Fatalf("query timestamp range: %v", err)
	}
	if inRange != 1 {
		t.Fatalf("timestamp range count = %d, want 1", inRange)
	}
	if _, err := db.ExecContext(ctx, `UPDATE messages SET edit_date='2026-12-02T11:12:13Z' WHERE owner_id=1 AND local_id=1`); err == nil {
		t.Fatal("messages.edit_date accepted text instead of integer microseconds")
	} else {
		requireErrorContains(t, err, "messages_edit_date_integer")
	}
}

func TestSQLiteFileIDsAreNotReusedAfterCommittedDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "file-id-allocation.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id, kind) VALUES (1, 'bot')`); err != nil {
		t.Fatalf("insert file uploader: %v", err)
	}
	insertFile := func() int64 {
		t.Helper()
		var id int64
		if err := db.WriteQueryRowContext(ctx, `INSERT INTO files(uploader_id, access_hash, size, mime_type, file_name) VALUES (1, 1, 1, 'application/octet-stream', 'probe') RETURNING id`).Scan(&id); err != nil {
			t.Fatalf("insert file: %v", err)
		}
		return id
	}
	firstID := insertFile()
	highestID := insertFile()
	if highestID <= firstID {
		t.Fatalf("second file id = %d, want greater than %d", highestID, firstID)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM files WHERE id=?`, highestID); err != nil {
		t.Fatalf("delete highest committed file id %d: %v", highestID, err)
	}
	newID := insertFile()
	if newID <= highestID {
		t.Fatalf("new file id = %d, reused deleted committed id %d", newID, highestID)
	}
}

func TestSQLiteServerAdministrationSeedAndTransactionScopeMatchPostgres(t *testing.T) {
	pgtest.SkipSQLite(t, "compares SQLite election behavior against Postgres")
	t.Parallel()
	ctx := context.Background()
	postgres, err := pgx.Connect(ctx, pgtest.DSN(t))
	if err != nil {
		t.Fatalf("connect to Postgres: %v", err)
	}
	t.Cleanup(func() {
		if err := postgres.Close(ctx); err != nil {
			t.Errorf("close Postgres connection: %v", err)
		}
	})
	sqliteDB, err := Open(filepath.Join(t.TempDir(), "server-administration.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteDB.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	var postgresSingleton int
	var postgresClosed bool
	if err := postgres.QueryRow(ctx, `SELECT singleton_id, election_closed FROM server_administration`).Scan(&postgresSingleton, &postgresClosed); err != nil {
		t.Fatalf("read seeded Postgres election: %v", err)
	}
	var sqliteSingleton, sqliteClosed int
	if err := sqliteDB.QueryRowContext(ctx, `SELECT singleton_id, election_closed FROM server_administration`).Scan(&sqliteSingleton, &sqliteClosed); err != nil {
		t.Fatalf("read seeded SQLite election: %v", err)
	}
	if postgresSingleton != 1 || postgresClosed || sqliteSingleton != 1 || sqliteClosed != 0 {
		t.Fatalf("fresh election states: Postgres=(%d,%t), SQLite=(%d,%d), want (1,false) in both", postgresSingleton, postgresClosed, sqliteSingleton, sqliteClosed)
	}

	pgTx, err := postgres.Begin(ctx)
	if err != nil {
		t.Fatalf("begin Postgres first-user transaction: %v", err)
	}
	defer pgTx.Rollback(ctx) //nolint:errcheck // Rollback releases the transaction when a prior assertion fails.
	if _, err := pgTx.Exec(ctx, `INSERT INTO users(id, phone, kind) VALUES (1, 'election-user', 'human')`); err != nil {
		t.Fatalf("insert first Postgres human: %v", err)
	}
	if _, err := pgTx.Exec(ctx, `UPDATE server_administration SET administrator_user_id=1, election_closed=true WHERE singleton_id=1`); err != nil {
		t.Fatalf("close Postgres election: %v", err)
	}
	if err := pgTx.Commit(ctx); err != nil {
		t.Fatalf("commit closed Postgres election: %v", err)
	}

	sqliteTx, err := sqliteDB.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin SQLite first-user transaction: %v", err)
	}
	defer sqliteTx.Rollback() //nolint:errcheck // Rollback releases the transaction when a prior assertion fails.
	if _, err := sqliteTx.ExecContext(ctx, `INSERT INTO users(id, phone, kind) VALUES (1, 'election-user', 'human')`); err != nil {
		t.Fatalf("insert first SQLite human: %v", err)
	}
	if _, err := sqliteTx.ExecContext(ctx, `UPDATE server_administration SET administrator_user_id=1, election_closed=1 WHERE singleton_id=1`); err != nil {
		t.Fatalf("close SQLite election: %v", err)
	}
	if err := sqliteTx.Commit(); err != nil {
		t.Fatalf("commit closed SQLite election: %v", err)
	}
	var sqliteGuardRows int
	if err := sqliteDB.QueryRowContext(ctx, `SELECT count(*) FROM _sqlite_human_user_guard`).Scan(&sqliteGuardRows); err != nil {
		t.Fatalf("read cleared SQLite election guard: %v", err)
	}
	if sqliteGuardRows != 0 {
		t.Fatalf("committed SQLite election guard rows = %d, want 0", sqliteGuardRows)
	}

	pgOpenTx, err := postgres.Begin(ctx)
	if err != nil {
		t.Fatalf("begin Postgres open-election transaction: %v", err)
	}
	defer pgOpenTx.Rollback(ctx) //nolint:errcheck // Rollback releases the transaction when a prior assertion fails.
	if _, err := pgOpenTx.Exec(ctx, `UPDATE server_administration SET administrator_user_id=NULL, election_closed=false WHERE singleton_id=1`); err != nil {
		t.Fatalf("reopen Postgres election: %v", err)
	}
	if _, err := pgOpenTx.Exec(ctx, `INSERT INTO users(id, phone, kind) VALUES (2, 'open-election-user', 'human')`); err != nil {
		t.Fatalf("insert human into reopened Postgres election: %v", err)
	}
	if _, err := pgOpenTx.Exec(ctx, `UPDATE server_administration SET election_closed=true WHERE singleton_id=1`); err != nil {
		t.Fatalf("close Postgres election after human insert: %v", err)
	}
	if _, err := pgOpenTx.Exec(ctx, `UPDATE server_administration SET election_closed=false WHERE singleton_id=1`); err != nil {
		t.Fatalf("reopen Postgres election before commit: %v", err)
	}
	if err := pgOpenTx.Commit(ctx); err != nil {
		requireErrorContains(t, err, "server administrator election is open")
	} else {
		t.Fatal("Postgres committed a human insert with an open election")
	}

	sqliteOpenTx, err := sqliteDB.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin SQLite open-election transaction: %v", err)
	}
	defer sqliteOpenTx.Rollback() //nolint:errcheck // Rollback releases the transaction when a prior assertion fails.
	if _, err := sqliteOpenTx.ExecContext(ctx, `UPDATE server_administration SET administrator_user_id=NULL, election_closed=0 WHERE singleton_id=1`); err != nil {
		t.Fatalf("reopen SQLite election: %v", err)
	}
	if _, err := sqliteOpenTx.ExecContext(ctx, `INSERT INTO users(id, phone, kind) VALUES (2, 'open-election-user', 'human')`); err != nil {
		t.Fatalf("insert human into reopened SQLite election: %v", err)
	}
	if _, err := sqliteOpenTx.ExecContext(ctx, `UPDATE server_administration SET election_closed=1 WHERE singleton_id=1`); err != nil {
		t.Fatalf("close SQLite election after human insert: %v", err)
	}
	if _, err := sqliteOpenTx.ExecContext(ctx, `UPDATE server_administration SET election_closed=0 WHERE singleton_id=1`); err != nil {
		t.Fatalf("reopen SQLite election before commit: %v", err)
	}
	if err := sqliteOpenTx.Commit(); err != nil {
		requireErrorContains(t, err, "server administrator election is open")
	} else {
		t.Fatal("SQLite committed a human insert with an open election")
	}

	pgClosedInsertTx, err := postgres.Begin(ctx)
	if err != nil {
		t.Fatalf("begin Postgres closed-election insert transaction: %v", err)
	}
	if _, err := pgClosedInsertTx.Exec(ctx, `INSERT INTO users(id, phone, kind) VALUES (3, 'closed-election-user', 'human')`); err != nil {
		t.Fatalf("insert human into closed Postgres election: %v", err)
	}
	if _, err := pgClosedInsertTx.Exec(ctx, `UPDATE server_administration SET administrator_user_id=NULL, election_closed=false WHERE singleton_id=1`); err != nil {
		t.Fatalf("reopen Postgres election after human insert: %v", err)
	}
	if err := pgClosedInsertTx.Commit(ctx); err != nil {
		requireErrorContains(t, err, "server administrator election is open")
	} else {
		t.Fatal("Postgres committed a human insert after reopening the election")
	}

	sqliteClosedInsertTx, err := sqliteDB.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin SQLite closed-election insert transaction: %v", err)
	}
	if _, err := sqliteClosedInsertTx.ExecContext(ctx, `INSERT INTO users(id, phone, kind) VALUES (3, 'closed-election-user', 'human')`); err != nil {
		t.Fatalf("insert human into closed SQLite election: %v", err)
	}
	if _, err := sqliteClosedInsertTx.ExecContext(ctx, `UPDATE server_administration SET administrator_user_id=NULL, election_closed=0 WHERE singleton_id=1`); err != nil {
		t.Fatalf("reopen SQLite election after human insert: %v", err)
	}
	if err := sqliteClosedInsertTx.Commit(); err != nil {
		requireErrorContains(t, err, "server administrator election is open")
	} else {
		t.Fatal("SQLite committed a human insert after reopening the election")
	}

	if _, err := postgres.Exec(ctx, `INSERT INTO users(id, phone, kind) VALUES (4, 'committed-closed-election-user', 'human')`); err != nil {
		t.Fatalf("insert human into closed Postgres election in autocommit: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO users(id, phone, kind) VALUES (4, 'committed-closed-election-user', 'human')`); err != nil {
		t.Fatalf("insert human into closed SQLite election in autocommit: %v", err)
	}
	var postgresReturnedUserID, sqliteReturnedUserID int64
	if err := postgres.QueryRow(ctx, `INSERT INTO users(id, phone, kind) VALUES (5, 'returned-closed-election-user', 'human') RETURNING id`).Scan(&postgresReturnedUserID); err != nil {
		t.Fatalf("insert human into closed Postgres election with RETURNING: %v", err)
	}
	if err := sqliteDB.WriteQueryRowContext(ctx, `INSERT INTO users(id, phone, kind) VALUES (5, 'returned-closed-election-user', 'human') RETURNING id`).Scan(&sqliteReturnedUserID); err != nil {
		t.Fatalf("insert human into closed SQLite election with RETURNING: %v", err)
	}
	if postgresReturnedUserID != sqliteReturnedUserID || sqliteReturnedUserID != 5 {
		t.Fatalf("returned human IDs: Postgres=%d SQLite=%d, want 5", postgresReturnedUserID, sqliteReturnedUserID)
	}

	pgLaterTx, err := postgres.Begin(ctx)
	if err != nil {
		t.Fatalf("begin later Postgres admin transaction: %v", err)
	}
	defer pgLaterTx.Rollback(ctx) //nolint:errcheck // Rollback releases the transaction when a prior assertion fails.
	if _, err := pgLaterTx.Exec(ctx, `UPDATE server_administration SET administrator_user_id=NULL, election_closed=false WHERE singleton_id=1`); err != nil {
		t.Fatalf("reopen Postgres election in later transaction: %v", err)
	}
	if _, err := pgLaterTx.Exec(ctx, `DELETE FROM server_administration WHERE singleton_id=1`); err != nil {
		t.Fatalf("delete Postgres singleton in later transaction: %v", err)
	}
	if err := pgLaterTx.Commit(ctx); err != nil {
		t.Fatalf("commit later Postgres admin transaction: %v", err)
	}
	sqliteLaterTx, err := sqliteDB.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin later SQLite admin transaction: %v", err)
	}
	defer sqliteLaterTx.Rollback() //nolint:errcheck // Rollback releases the transaction when a prior assertion fails.
	if _, err := sqliteLaterTx.ExecContext(ctx, `UPDATE server_administration SET administrator_user_id=NULL, election_closed=0 WHERE singleton_id=1`); err != nil {
		t.Fatalf("reopen SQLite election in later transaction: %v", err)
	}
	if _, err := sqliteLaterTx.ExecContext(ctx, `DELETE FROM server_administration WHERE singleton_id=1`); err != nil {
		t.Fatalf("delete SQLite singleton in later transaction: %v", err)
	}
	if err := sqliteLaterTx.Commit(); err != nil {
		t.Fatalf("commit later SQLite admin transaction: %v", err)
	}
}

func TestSQLitePollMessageCleanupMatchesPostgres(t *testing.T) {
	pgtest.SkipSQLite(t, "compares SQLite cleanup behavior against Postgres")
	t.Parallel()
	ctx := context.Background()
	postgres, err := pgx.Connect(ctx, pgtest.DSN(t))
	if err != nil {
		t.Fatalf("connect to Postgres: %v", err)
	}
	t.Cleanup(func() {
		if err := postgres.Close(ctx); err != nil {
			t.Errorf("close Postgres connection: %v", err)
		}
	})
	sqliteDB, err := Open(filepath.Join(t.TempDir(), "poll-cleanup.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteDB.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	pgExec := func(query string) error {
		_, err := postgres.Exec(ctx, query)
		return err
	}
	sqliteExec := func(query string) error {
		_, err := sqliteDB.ExecContext(ctx, query)
		return err
	}
	for _, exec := range []struct {
		name string
		fn   func(string) error
	}{{"Postgres", pgExec}, {"SQLite", sqliteExec}} {
		for _, user := range []int{1, 2} {
			query := fmt.Sprintf(`INSERT INTO users(id, phone, kind) VALUES (%d, 'poll-user-%d', 'bot')`, user, user)
			if err := exec.fn(query); err != nil {
				t.Fatalf("insert %s poll user %d: %v", exec.name, user, err)
			}
		}
	}

	for _, scenario := range []struct {
		name      string
		pollID    int
		messageID int
		deleteSQL string
		wantPolls int
		wantVotes int
	}{
		{name: "hard delete preserves canonical poll and vote", pollID: 100, messageID: 100, deleteSQL: `DELETE FROM messages WHERE owner_id=1 AND local_id=100`, wantPolls: 1, wantVotes: 1},
		{name: "soft delete removes empty canonical poll and vote", pollID: 101, messageID: 101, deleteSQL: `UPDATE messages SET deleted=TRUE WHERE owner_id=1 AND local_id=101`},
	} {
		for _, exec := range []struct {
			name string
			fn   func(string) error
		}{{"Postgres", pgExec}, {"SQLite", sqliteExec}} {
			statements := []string{
				fmt.Sprintf(`INSERT INTO polls(id, creator_id, source_local_id, question) VALUES (%d, 1, %d, %s)`, scenario.pollID, scenario.messageID, map[bool]string{true: `decode('71','hex')`, false: `X'71'`}[exec.name == "Postgres"]),
				fmt.Sprintf(`INSERT INTO messages(owner_id, local_id, peer_id, from_id, message, out) VALUES (1, %d, 2, 1, 'poll message', FALSE)`, scenario.messageID),
				fmt.Sprintf(`INSERT INTO poll_message_copies(owner_id, local_id, poll_id) VALUES (1, %d, %d)`, scenario.messageID, scenario.pollID),
				fmt.Sprintf(`INSERT INTO poll_votes(poll_id, voter_id) VALUES (%d, 2)`, scenario.pollID),
				scenario.deleteSQL,
			}
			for _, statement := range statements {
				if err := exec.fn(statement); err != nil {
					t.Fatalf("%s %s: %v", exec.name, scenario.name, err)
				}
			}
		}
	}

	for _, exec := range []struct {
		name string
		pg   bool
	}{{"Postgres", true}, {"SQLite", false}} {
		for _, scenario := range []struct {
			name      string
			pollID    int
			wantPolls int
			wantVotes int
		}{
			{name: "hard delete", pollID: 100, wantPolls: 1, wantVotes: 1},
			{name: "soft delete", pollID: 101},
		} {
			var polls, votes, copies int
			if exec.pg {
				err = postgres.QueryRow(ctx, `SELECT count(*) FROM polls WHERE id=$1`, scenario.pollID).Scan(&polls)
				if err == nil {
					err = postgres.QueryRow(ctx, `SELECT count(*) FROM poll_votes WHERE poll_id=$1`, scenario.pollID).Scan(&votes)
				}
				if err == nil {
					err = postgres.QueryRow(ctx, `SELECT count(*) FROM poll_message_copies WHERE poll_id=$1`, scenario.pollID).Scan(&copies)
				}
			} else {
				err = sqliteDB.QueryRowContext(ctx, `SELECT count(*) FROM polls WHERE id=?`, scenario.pollID).Scan(&polls)
				if err == nil {
					err = sqliteDB.QueryRowContext(ctx, `SELECT count(*) FROM poll_votes WHERE poll_id=?`, scenario.pollID).Scan(&votes)
				}
				if err == nil {
					err = sqliteDB.QueryRowContext(ctx, `SELECT count(*) FROM poll_message_copies WHERE poll_id=?`, scenario.pollID).Scan(&copies)
				}
			}
			if err != nil {
				t.Fatalf("read %s %s state: %v", exec.name, scenario.name, err)
			}
			if polls != scenario.wantPolls || votes != scenario.wantVotes || copies != 0 {
				t.Errorf("%s %s state = polls/votes/copies %d/%d/%d, want %d/%d/0", exec.name, scenario.name, polls, votes, copies, scenario.wantPolls, scenario.wantVotes)
			}
		}
	}
}

func TestSQLiteBaselineMaintainsCoreTriggerInvariants(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "invariants.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	if _, err := db.ExecContext(ctx, `UPDATE server_administration SET election_closed=1 WHERE singleton_id=1`); err != nil {
		t.Fatalf("close server administration election: %v", err)
	}
	for _, user := range []struct {
		id   int64
		kind string
	}{{1, "human"}, {2, "bot"}, {3, "bot"}, {4, "bot"}} {
		if _, err := db.ExecContext(ctx, `INSERT INTO users(id, kind) VALUES (?, ?)`, user.id, user.kind); err != nil {
			t.Fatalf("insert %s user %d: %v", user.kind, user.id, err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE users SET kind='human' WHERE id=1`); err != nil {
		requireErrorContains(t, err, "user kind is immutable")
	} else {
		t.Fatal("users_kind_immutable allowed a user kind update")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_keys(id, key_value, user_id) VALUES (1, ?, 1)`, make([]byte, 256)); err != nil {
		t.Fatalf("insert bound auth key: %v", err)
	}
	var everBound int64
	if err := db.QueryRowContext(ctx, `SELECT ever_bound_at FROM auth_keys WHERE id=1`).Scan(&everBound); err != nil || everBound <= 0 {
		t.Fatalf("auth key ever_bound_at = %d, err=%v; want a positive Unix-microsecond timestamp", everBound, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_keys(id, key_value, user_id) VALUES (2, ?, NULL)`, make([]byte, 256)); err != nil {
		t.Fatalf("insert unbound auth key: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE auth_keys SET user_id=1 WHERE id=2`); err != nil {
		t.Fatalf("bind previously unbound auth key: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT ever_bound_at FROM auth_keys WHERE id=2`).Scan(&everBound); err != nil || everBound <= 0 {
		t.Fatalf("bound auth key ever_bound_at = %d, err=%v; want a positive Unix-microsecond timestamp", everBound, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO files(id, uploader_id, access_hash, size, mime_type, file_name) VALUES (10, 1, 1, 3, 'image/jpeg', 'trigger.jpg')`); err != nil {
		t.Fatalf("insert derivative parent file: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO photo_derivatives(file_id, stripped) VALUES (10, ?)`, []byte{1, 20, 20}); err != nil {
		t.Fatalf("insert photo derivative: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE photo_derivatives SET stripped=? WHERE file_id=10`, []byte{1, 21, 21}); err != nil {
		requireErrorContains(t, err, "photo derivatives cannot be updated")
	} else {
		t.Fatal("photo derivative update succeeded")
	}
	if _, err := db.ExecContext(ctx, `UPDATE files SET stored=1 WHERE id=10`); err != nil {
		t.Fatalf("publish derivative parent file: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM photo_derivatives WHERE file_id=10`); err != nil {
		requireErrorContains(t, err, "published photo derivatives cannot be deleted")
	} else {
		t.Fatal("published photo derivative delete succeeded")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO files(id, uploader_id, access_hash, size, mime_type, file_name) VALUES (11, 1, 2, 3, 'image/jpeg', 'published.jpg')`); err != nil {
		t.Fatalf("insert published derivative parent file: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE files SET stored=1 WHERE id=11`); err != nil {
		t.Fatalf("publish second derivative parent file: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO photo_derivatives(file_id, stripped) VALUES (11, ?)`, []byte{1, 20, 20}); err != nil {
		requireErrorContains(t, err, "photo derivatives require an unstored parent file")
	} else {
		t.Fatal("photo derivative insert succeeded for a stored parent file")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO profile_upload_receipt(user_id, client_file_id, file_id, state, request_size, part_count, payload_digest, media_mode) VALUES (1, 10, 10, 0, 0, 0, ?, 'photo')`, make([]byte, 32)); err != nil {
		t.Fatalf("insert profile upload receipt: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM files WHERE id=10`); err != nil {
		t.Fatalf("delete derivative parent file: %v", err)
	}
	var receiptFileID sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT file_id FROM profile_upload_receipt WHERE user_id=1 AND client_file_id=10`).Scan(&receiptFileID); err != nil || receiptFileID.Valid {
		t.Fatalf("profile receipt file_id after parent deletion = %#v, err=%v; want NULL", receiptFileID, err)
	}
	receiptCompletedAt := time.Date(2026, 12, 2, 1, 2, 3, 0, time.UTC)
	if _, err := db.ExecContext(ctx, `INSERT INTO message_delete_receipts(
		owner_id, auth_key_id, session_id, msg_id, method, id_space, revoke, target_ids,
		pts, pts_count, receipt_key, state, local_completed_at, retain_until
	) VALUES (1, ?, 1, 1, 'messages.deleteMessages', 'owner_message', 0, '[1,2]', 0, 0, ?, 'local_no_change', ?, ?)`,
		make([]byte, 8), append([]byte{1}, make([]byte, 15)...), receiptCompletedAt, receiptCompletedAt.Add(100*24*time.Hour)); err != nil {
		t.Fatalf("insert terminal message-delete receipt: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE message_delete_receipts SET local_completed_at=? WHERE owner_id=1 AND session_id=1 AND msg_id=1`, receiptCompletedAt.Add(time.Second)); err != nil {
		requireErrorContains(t, err, "terminal message-delete receipt fields are immutable")
	} else {
		t.Fatal("local no-change receipt completion anchor changed")
	}
	if _, err := db.ExecContext(ctx, `UPDATE message_delete_receipts SET retain_until=? WHERE owner_id=1 AND session_id=1 AND msg_id=1`, receiptCompletedAt.Add(99*24*time.Hour)); err != nil {
		requireErrorContains(t, err, "terminal message-delete receipt fields are immutable")
	} else {
		t.Fatal("terminal receipt retention deadline decreased")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO message_delete_receipts(
		owner_id, auth_key_id, session_id, msg_id, method, id_space, revoke, target_ids,
		pts, pts_count, receipt_key, state, local_completed_at, retain_until
	) VALUES (1, ?, 1, 2, 'messages.deleteMessages', 'owner_message', 0, '[2,1]', 0, 0, ?, 'local_no_change', ?, ?)`,
		[]byte{1, 0, 0, 0, 0, 0, 0, 0}, append([]byte{2}, make([]byte, 15)...), receiptCompletedAt, receiptCompletedAt.Add(100*24*time.Hour)); err != nil {
		requireErrorContains(t, err, "message_delete_receipts_target_ids_check")
	} else {
		t.Fatal("unnormalized message-delete receipt target IDs were accepted")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO admin_sticker_set_events(id, action, set_id, set_title, set_short_name, reason, session_fingerprint) VALUES (1, 'takedown', 10, 'title', 'short', 'reason', ?)`, make([]byte, 32)); err != nil {
		t.Fatalf("insert admin sticker-set audit event: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE admin_sticker_set_events SET reason='changed' WHERE id=1`); err != nil {
		requireErrorContains(t, err, "admin sticker-set audit records are append-only")
	} else {
		t.Fatal("admin sticker-set audit event update succeeded")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM admin_sticker_set_events WHERE id=1`); err != nil {
		requireErrorContains(t, err, "admin sticker-set audit records are append-only")
	} else {
		t.Fatal("admin sticker-set audit event delete succeeded")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO chats(id, title, creator_id) VALUES (20, 'archive probe', 1)`); err != nil {
		t.Fatalf("insert chat for removal archive: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO chat_removal_events(owner_id, chat_id, version) VALUES (1, 20, 1)`); err != nil {
		t.Fatalf("insert chat removal event: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO chat_removal_client_state(owner_id, chat_id, auth_key_id, delivered_at, difference_state_pts, difference_state_qts, difference_state_date, resume_date) VALUES (1, 20, 1, ?, 2, 3, 4, 5)`, receiptCompletedAt); err != nil {
		t.Fatalf("insert chat removal client state: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE chat_removal_client_state SET difference_state_date=6 WHERE owner_id=1 AND chat_id=20 AND auth_key_id=1`); err != nil {
		t.Fatalf("advance chat removal client state: %v", err)
	}
	var archivedDate, archivedResume int64
	if err := db.QueryRowContext(ctx, `SELECT difference_state_date, resume_date FROM chat_removal_client_state_history WHERE owner_id=1 AND chat_id=20 AND auth_key_id=1`).Scan(&archivedDate, &archivedResume); err != nil || archivedDate != 4 || archivedResume != 5 {
		t.Fatalf("archived chat removal state = %d/%d, err=%v; want 4/5", archivedDate, archivedResume, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO polls(id, creator_id, source_local_id, question) VALUES (20, 1, 1, 'question')`); err != nil {
		t.Fatalf("insert poll for deleted message: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO messages(owner_id, local_id, peer_id, from_id, message, out) VALUES (1, 20, 2, 1, 'poll copy', 1)`); err != nil {
		t.Fatalf("insert poll copy message: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO poll_message_copies(owner_id, local_id, poll_id) VALUES (1, 20, 20)`); err != nil {
		t.Fatalf("insert poll message copy: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE messages SET deleted=1 WHERE owner_id=1 AND local_id=20`); err != nil {
		t.Fatalf("delete poll copy message: %v", err)
	}
	var remainingCopies, remainingPolls int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM poll_message_copies WHERE poll_id=20`).Scan(&remainingCopies); err != nil {
		t.Fatalf("count poll message copies after message delete: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM polls WHERE id=20`).Scan(&remainingPolls); err != nil {
		t.Fatalf("count orphan poll after message delete: %v", err)
	}
	if remainingCopies != 0 || remainingPolls != 0 {
		t.Fatalf("deleted poll copy leaves %d copies and %d polls, want 0/0", remainingCopies, remainingPolls)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO channels(id, title, creator_id) VALUES (10, 'trigger probe', 1)`); err != nil {
		t.Fatalf("insert channel: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO channel_state(channel_id, next_local_id) VALUES (10, 7)`); err != nil {
		t.Fatalf("insert channel state: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO channel_participants(channel_id, user_id) VALUES (10, 2)`); err != nil {
		t.Fatalf("insert channel participant: %v", err)
	}
	var participantCount, readMaxID int64
	if err := db.QueryRowContext(ctx, `SELECT participant_count FROM channel_participant_counts WHERE channel_id=10`).Scan(&participantCount); err != nil {
		t.Fatalf("read channel participant count: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT read_max_id FROM channel_read_state WHERE channel_id=10 AND user_id=2`).Scan(&readMaxID); err != nil {
		t.Fatalf("read initialized channel read state: %v", err)
	}
	if participantCount != 1 || readMaxID != 6 {
		t.Fatalf("channel count/read marker = %d/%d, want 1/6", participantCount, readMaxID)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM channel_participants WHERE channel_id=10 AND user_id=2`); err != nil {
		t.Fatalf("delete channel participant: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT participant_count FROM channel_participant_counts WHERE channel_id=10`).Scan(&participantCount); err != nil || participantCount != 0 {
		t.Fatalf("channel participant count after delete = %d, err=%v; want 0", participantCount, err)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO dialogs(owner_id, peer_id, top_message, unread_count) VALUES (1, 99, 1, 3)`); err != nil {
		t.Fatalf("insert dialog: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE dialogs SET unread_count=5 WHERE owner_id=1 AND peer_id=99`); err != nil {
		t.Fatalf("update dialog unread count: %v", err)
	}
	var dialogCount, unreadTotal int64
	if err := db.QueryRowContext(ctx, `SELECT dialog_count, dialog_unread_total FROM owner_dialog_counts WHERE owner_id=1`).Scan(&dialogCount, &unreadTotal); err != nil {
		t.Fatalf("read owner dialog counts: %v", err)
	}
	if dialogCount != 1 || unreadTotal != 5 {
		t.Fatalf("owner dialog totals = %d/%d, want 1/5", dialogCount, unreadTotal)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM dialogs WHERE owner_id=1 AND peer_id=99`); err != nil {
		t.Fatalf("delete dialog: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT dialog_count, dialog_unread_total FROM owner_dialog_counts WHERE owner_id=1`).Scan(&dialogCount, &unreadTotal); err != nil || dialogCount != 0 || unreadTotal != 0 {
		t.Fatalf("owner dialog totals after delete = %d/%d, err=%v; want 0/0", dialogCount, unreadTotal, err)
	}

	ttlAt := time.Date(2026, 12, 2, 1, 2, 3, 123456000, time.UTC)
	if _, err := db.ExecContext(ctx, `INSERT INTO user_dialog_history_ttls(user_low_id, user_high_id, ttl_period) VALUES (3, 4, 86400)`); err != nil {
		t.Fatalf("insert history TTL: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO messages(owner_id, local_id, peer_id, from_id, date, message, out) VALUES (3, 1, 4, 3, ?, 'ttl probe', 0)`, ttlAt); err != nil {
		t.Fatalf("insert TTL message: %v", err)
	}
	var ttlPeriod int
	var expiresAt time.Time
	if err := db.QueryRowContext(ctx, `SELECT ttl_period, expires_at FROM messages WHERE owner_id=3 AND local_id=1`).Scan(&ttlPeriod, &expiresAt); err != nil {
		t.Fatalf("read TTL message: %v", err)
	}
	if ttlPeriod != 86400 || !expiresAt.Equal(ttlAt.Add(24*time.Hour)) {
		t.Fatalf("TTL message = %d/%s, want 86400/%s", ttlPeriod, expiresAt.Format(time.RFC3339Nano), ttlAt.Add(24*time.Hour).Format(time.RFC3339Nano))
	}
	if _, err := db.ExecContext(ctx, `UPDATE channels SET ttl_period=86400 WHERE id=10`); err != nil {
		t.Fatalf("set channel history TTL: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO channel_messages(channel_id, local_id, from_id, date, message) VALUES (10, 1, 1, ?, 'channel ttl probe')`, ttlAt); err != nil {
		t.Fatalf("insert channel TTL message: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT ttl_period, expires_at FROM channel_messages WHERE channel_id=10 AND local_id=1`).Scan(&ttlPeriod, &expiresAt); err != nil {
		t.Fatalf("read channel TTL message: %v", err)
	}
	if ttlPeriod != 86400 || !expiresAt.Equal(ttlAt.Add(24*time.Hour)) {
		t.Fatalf("channel TTL message = %d/%s, want 86400/%s", ttlPeriod, expiresAt.Format(time.RFC3339Nano), ttlAt.Add(24*time.Hour).Format(time.RFC3339Nano))
	}
	if _, err := db.ExecContext(ctx, `UPDATE channels SET ttl_period=0 WHERE id=10`); err != nil {
		t.Fatalf("clear channel history TTL: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO channel_messages(channel_id, local_id, from_id, date, message) VALUES (10, 2, 1, ?, 'channel no TTL probe')`, ttlAt); err != nil {
		t.Fatalf("insert channel message without history TTL: %v", err)
	}
	var noTTLExpiry sql.NullTime
	if err := db.QueryRowContext(ctx, `SELECT ttl_period, expires_at FROM channel_messages WHERE channel_id=10 AND local_id=2`).Scan(&ttlPeriod, &noTTLExpiry); err != nil {
		t.Fatalf("read channel message without history TTL: %v", err)
	}
	if ttlPeriod != 0 || noTTLExpiry.Valid {
		t.Fatalf("channel message without TTL = %d/%v, want 0/null", ttlPeriod, noTTLExpiry)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO channel_messages(channel_id, local_id, from_id, message, action_type) VALUES (10, 0, 1, 'invalid insert', 1)`); err != nil {
		requireErrorContains(t, err, "channel post identity IDs must be positive")
	} else {
		t.Fatal("channel message insert accepted a zero local ID")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO channel_messages(channel_id, local_id, from_id, message, action_type) VALUES (10, 3, 1, 'update guard', 1)`); err != nil {
		t.Fatalf("insert channel message for update guard: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE channel_messages SET from_id=0 WHERE channel_id=10 AND local_id=3`); err != nil {
		requireErrorContains(t, err, "channel post identity IDs must be positive")
	} else {
		t.Fatal("channel message update accepted a zero sender ID")
	}
	if _, err := db.ExecContext(ctx, `DROP TRIGGER channel_messages_summary_validate_ids`); err != nil {
		t.Fatalf("disable insert guard to seed a corrupt legacy row: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO channel_messages(channel_id, local_id, from_id, message, action_type) VALUES (10, 0, 1, 'legacy invalid row', 1)`); err != nil {
		t.Fatalf("seed corrupt legacy channel message: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM channel_messages WHERE channel_id=10 AND local_id=0`); err != nil {
		requireErrorContains(t, err, "channel post identity IDs must be positive")
	} else {
		t.Fatal("channel message delete accepted an invalid legacy row")
	}
}

func TestServerAdministrationDeleteClearsClosedElectionMarker(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "election-delete.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	if _, err := db.ExecContext(ctx, `UPDATE server_administration SET election_closed=1 WHERE singleton_id=1`); err != nil {
		t.Fatalf("close server administration election: %v", err)
	}
	var closedCount int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM _sqlite_server_admin_closed WHERE singleton_id=1`).Scan(&closedCount); err != nil || closedCount != 1 {
		t.Fatalf("closed-election marker count after insert = %d, err=%v; want 1", closedCount, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM server_administration WHERE singleton_id=1`); err != nil {
		t.Fatalf("delete server administration row: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM _sqlite_server_admin_closed WHERE singleton_id=1`).Scan(&closedCount); err != nil || closedCount != 0 {
		t.Fatalf("closed-election marker count after delete = %d, err=%v; want 0", closedCount, err)
	}
}

func requireErrorContains(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not contain %q", err, want)
	}
}

func TestSQLiteSchemaCheckFunctionBoundaries(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "check-boundaries.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	targetsJSON := func(count int) string {
		targets := make([]int, count)
		for i := range targets {
			targets[i] = i + 1
		}
		encoded, err := json.Marshal(targets)
		if err != nil {
			t.Fatalf("marshal %d target IDs: %v", count, err)
		}
		return string(encoded)
	}
	keywords := func(count int) string {
		values := make([]string, count)
		for i := range values {
			values[i] = "k"
		}
		return strings.Join(values, ",")
	}
	tests := []struct {
		name string
		sql  string
		arg  string
		want bool
	}{
		{"100 targets accepted", `SELECT message_delete_receipt_targets_are_normalized(?)`, targetsJSON(100), true},
		{"101 targets rejected", `SELECT message_delete_receipt_targets_are_normalized(?)`, targetsJSON(101), false},
		{"20 keywords accepted", `SELECT user_created_sticker_keywords_within_limits(?)`, keywords(20), true},
		{"21 keywords rejected", `SELECT user_created_sticker_keywords_within_limits(?)`, keywords(21), false},
		{"64-byte keyword accepted", `SELECT user_created_sticker_keywords_within_limits(?)`, strings.Repeat("a", 64), true},
		{"65-byte keyword rejected", `SELECT user_created_sticker_keywords_within_limits(?)`, strings.Repeat("a", 65), false},
		{"33 two-byte characters rejected by byte limit", `SELECT user_created_sticker_keywords_within_limits(?)`, strings.Repeat("é", 33), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got bool
			if err := db.QueryRowContext(ctx, tt.sql, tt.arg).Scan(&got); err != nil {
				t.Fatalf("evaluate CHECK helper: %v", err)
			}
			if got != tt.want {
				t.Fatalf("CHECK helper result = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestSQLiteServerAdministrationConstraintIsDeferred(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "election-closed.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin first-user transaction: %v", err)
	}
	defer tx.Rollback() //nolint:errcheck // Rollback releases the transaction when a prior assertion fails.
	if _, err := tx.ExecContext(ctx, `INSERT INTO users(id, kind) VALUES (1, 'human')`); err != nil {
		t.Fatalf("insert first human before closing election: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE server_administration SET election_closed=1 WHERE singleton_id=1`); err != nil {
		t.Fatalf("close election after first human insert: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit transaction after closing election: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close successful election database: %v", err)
	}

	openDB, err := Open(filepath.Join(t.TempDir(), "election-open.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open second SQLite store: %v", err)
	}
	openTx, err := openDB.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin open-election transaction: %v", err)
	}
	defer openTx.Rollback() //nolint:errcheck // Rollback releases the transaction when a prior assertion fails.
	if _, err := openTx.ExecContext(ctx, `INSERT INTO users(id, kind) VALUES (1, 'human')`); err != nil {
		t.Fatalf("insert human for deferred guard: %v", err)
	}
	if err := openTx.Commit(); err != nil {
		requireErrorContains(t, err, "server administrator election is open")
	} else {
		t.Fatal("commit succeeded with a human user and an open administrator election")
	}
	if err := openDB.Close(); err != nil {
		t.Fatalf("close failed election database: %v", err)
	}
}

func TestSQLiteWriteQueryReportsElectionCommitFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "write-query-election.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer closeTestDB(t, db)

	rows, err := db.WriteQueryContext(ctx, `INSERT INTO users(id, kind) VALUES (1, 'human') RETURNING id`)
	if err != nil {
		t.Fatalf("insert human with RETURNING: %v", err)
	}
	var returnedID int64
	for rows.Next() {
		if err := rows.Scan(&returnedID); err != nil {
			t.Fatalf("scan returned user ID: %v", err)
		}
	}
	if returnedID != 1 {
		t.Fatalf("returned user ID = %d, want 1", returnedID)
	}
	if err := rows.Err(); err == nil || !strings.Contains(err.Error(), "server administrator election is open") {
		t.Fatalf("Rows.Err() = %v, want election commit failure", err)
	}
	if err := rows.Close(); err == nil || !strings.Contains(err.Error(), "server administrator election is open") {
		t.Fatalf("close failed write rows: %v, want election commit failure", err)
	}

	var userCount int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE id=1`).Scan(&userCount); err != nil {
		t.Fatalf("check rolled-back user: %v", err)
	}
	if userCount != 0 {
		t.Fatalf("users after rejected write = %d, want 0", userCount)
	}
}

func TestSQLiteRejectedWriteQueryRowDoesNotPoisonClose(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "write-query-row-election.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer closeTestDB(t, db)

	var returnedID int64
	if err := db.WriteQueryRowContext(ctx, `INSERT INTO users(id, kind) VALUES (1, 'human') RETURNING id`).Scan(&returnedID); err == nil || !strings.Contains(err.Error(), "server administrator election is open") {
		t.Fatalf("WriteQueryRowContext error = %v, want election commit failure", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close SQLite store after rejected write: %v", err)
	}
}

func TestSQLiteOpenEnforcesMessageSearchPostingCascade(t *testing.T) {
	pgtest.SkipSQLite(t, "compares SQLite cascade behavior against Postgres")
	t.Parallel()
	ctx := context.Background()
	postgres, err := pgx.Connect(ctx, pgtest.DSN(t))
	if err != nil {
		t.Fatalf("connect to Postgres: %v", err)
	}
	t.Cleanup(func() {
		if err := postgres.Close(ctx); err != nil {
			t.Errorf("close Postgres connection: %v", err)
		}
	})

	sqliteDB, err := Open(filepath.Join(t.TempDir(), "cascade.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteDB.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	const ownerID = int64(873421)
	const peerID = int64(873422)
	const message = "foreign key cascade probe"
	const date = "2026-12-02T00:00:00.123456Z"
	if _, err := postgres.Exec(ctx, `INSERT INTO users(id, phone, kind) VALUES ($1, $2, 'bot')`, ownerID, "parity-cascade-owner"); err != nil {
		t.Fatalf("insert Postgres user: %v", err)
	}
	if _, err := postgres.Exec(ctx, `INSERT INTO messages(owner_id, local_id, peer_id, from_id, date, message, out) VALUES ($1, 1, $2, $1, $3, $4, TRUE)`, ownerID, peerID, date, message); err != nil {
		t.Fatalf("insert Postgres message: %v", err)
	}
	if _, err := postgres.Exec(ctx, `INSERT INTO message_search_postings(owner_id, local_id, peer_type, peer_id, lexeme) VALUES ($1, 1, 1, $2, 'zzqvprobeunique')`, ownerID, peerID); err != nil {
		t.Fatalf("insert Postgres search posting: %v", err)
	}

	if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO users(id, phone, kind) VALUES (?, ?, 'bot')`, ownerID, "parity-cascade-owner"); err != nil {
		t.Fatalf("insert SQLite user: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO messages(owner_id, local_id, peer_id, from_id, date, message, out) VALUES (?, 1, ?, ?, ?, ?, TRUE)`, ownerID, peerID, ownerID, time.Date(2026, 12, 2, 0, 0, 0, 123456000, time.UTC), message); err != nil {
		t.Fatalf("insert SQLite message: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO message_search_postings(owner_id, local_id, peer_type, peer_id, lexeme) VALUES (?, 1, 1, ?, 'zzqvprobeunique')`, ownerID, peerID); err != nil {
		t.Fatalf("insert SQLite search posting: %v", err)
	}

	if _, err := postgres.Exec(ctx, `DELETE FROM messages WHERE owner_id = $1 AND local_id = 1`, ownerID); err != nil {
		t.Fatalf("delete Postgres message: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, `DELETE FROM messages WHERE owner_id = ? AND local_id = 1`, ownerID); err != nil {
		t.Fatalf("delete SQLite message through opener: %v", err)
	}

	var postgresCount, sqliteCount int
	if err := postgres.QueryRow(ctx, `SELECT count(*) FROM message_search_postings WHERE owner_id = $1 AND local_id = 1`, ownerID).Scan(&postgresCount); err != nil {
		t.Fatalf("count Postgres search postings: %v", err)
	}
	if err := sqliteDB.QueryRowContext(ctx, `SELECT count(*) FROM message_search_postings WHERE owner_id = ? AND local_id = 1`, ownerID).Scan(&sqliteCount); err != nil {
		t.Fatalf("count SQLite search postings: %v", err)
	}
	if sqliteCount != postgresCount || sqliteCount != 0 {
		t.Fatalf("search postings after parent deletion: SQLite=%d Postgres=%d, want both 0", sqliteCount, postgresCount)
	}
	assertForeignKeysEnabled(t, ctx, sqliteDB)
}

func assertForeignKeysEnabled(t *testing.T, ctx context.Context, db *DB) {
	t.Helper()
	var enabled int
	if err := db.writer.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&enabled); err != nil {
		t.Fatalf("read writer foreign_keys: %v", err)
	}
	if enabled != 1 {
		t.Errorf("writer foreign_keys = %d, want 1", enabled)
	}

	connections := make([]*sql.Conn, 0, readConnections)
	for range readConnections {
		conn, err := db.reader.Conn(ctx)
		if err != nil {
			t.Fatalf("acquire reader connection: %v", err)
		}
		connections = append(connections, conn)
	}
	t.Cleanup(func() {
		for _, conn := range connections {
			if err := conn.Close(); err != nil {
				t.Errorf("close reader connection: %v", err)
			}
		}
	})
	for i, conn := range connections {
		if err := conn.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&enabled); err != nil {
			t.Errorf("read reader connection %d foreign_keys: %v", i, err)
			continue
		}
		if enabled != 1 {
			t.Errorf("reader connection %d foreign_keys = %d, want 1", i, enabled)
		}
	}
}

func readPostgresSchema(t *testing.T, ctx context.Context, conn *pgx.Conn) schemaShape {
	t.Helper()
	schema := schemaShape{tables: make(map[string]map[string]columnShape), primaryKeys: make(map[string][]string), timestampFields: make(map[string][]string)}
	rows, err := conn.Query(ctx, `SELECT table_name FROM information_schema.tables WHERE table_schema='public' AND table_type='BASE TABLE' ORDER BY table_name`)
	if err != nil {
		t.Fatalf("list Postgres tables: %v", err)
	}
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			rows.Close()
			t.Fatalf("scan Postgres table: %v", err)
		}
		schema.tables[table] = make(map[string]columnShape)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate Postgres tables: %v", err)
	}
	rows.Close()

	rows, err = conn.Query(ctx, `SELECT c.table_name,c.column_name,c.data_type,c.udt_name,c.is_nullable FROM information_schema.columns c JOIN information_schema.tables t USING(table_catalog,table_schema,table_name) WHERE c.table_schema='public' AND t.table_type='BASE TABLE' ORDER BY c.table_name,c.ordinal_position`)
	if err != nil {
		t.Fatalf("list Postgres columns: %v", err)
	}
	for rows.Next() {
		var table, name, dataType, udtName, nullable string
		if err := rows.Scan(&table, &name, &dataType, &udtName, &nullable); err != nil {
			rows.Close()
			t.Fatalf("scan Postgres column: %v", err)
		}
		class := postgresColumnClass(dataType, udtName)
		if strings.HasPrefix(class, "unmapped:") {
			rows.Close()
			t.Fatalf("unmapped Postgres column type %q (%s) at %s.%s", udtName, dataType, table, name)
		}
		schema.tables[table][name] = columnShape{class: class, nullable: nullable == "YES"}
		if udtName == "timestamptz" || udtName == "timestamp" {
			schema.timestampFields[table] = append(schema.timestampFields[table], name)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate Postgres columns: %v", err)
	}
	rows.Close()

	rows, err = conn.Query(ctx, `
		SELECT tbl.relname, idx.relname, am.amname, pi.indisunique, pi.indnullsnotdistinct, pi.indisprimary,
		       (pi.indpred IS NOT NULL),
		       ARRAY(SELECT COALESCE(att.attname, '<expression>')
	             FROM unnest(pi.indkey) WITH ORDINALITY AS key(attnum,ordinality)
	             LEFT JOIN pg_attribute att ON att.attrelid=pi.indrelid AND att.attnum=key.attnum
	             WHERE key.ordinality<=pi.indnkeyatts ORDER BY key.ordinality),
		       ARRAY(SELECT CASE WHEN att.attnum IS NULL THEN pg_get_indexdef(pi.indexrelid,key.ordinality::int,true) ELSE '' END
	             FROM unnest(pi.indkey) WITH ORDINALITY AS key(attnum,ordinality)
	             LEFT JOIN pg_attribute att ON att.attrelid=pi.indrelid AND att.attnum=key.attnum
	             WHERE key.ordinality<=pi.indnkeyatts ORDER BY key.ordinality),
		       ARRAY(SELECT CASE WHEN (option.flag & 1) = 1 THEN 'DESC' ELSE 'ASC' END
	             FROM unnest(pi.indoption) WITH ORDINALITY AS option(flag,ordinality)
	             WHERE option.ordinality<=pi.indnkeyatts ORDER BY option.ordinality),
		       ARRAY(SELECT COALESCE(col.collname, '')
	             FROM unnest(pi.indcollation) WITH ORDINALITY AS indexed(collation_oid,ordinality)
	             LEFT JOIN pg_collation col ON col.oid=indexed.collation_oid
	             WHERE indexed.ordinality<=pi.indnkeyatts ORDER BY indexed.ordinality),
		       COALESCE(pg_get_expr(pi.indpred, pi.indrelid, true), '')
		FROM pg_index pi JOIN pg_class tbl ON tbl.oid=pi.indrelid
		JOIN pg_namespace ns ON ns.oid=tbl.relnamespace JOIN pg_class idx ON idx.oid=pi.indexrelid
		JOIN pg_am am ON am.oid=idx.relam WHERE ns.nspname='public' ORDER BY tbl.relname,idx.relname`)
	if err != nil {
		t.Fatalf("list Postgres indexes: %v", err)
	}
	for rows.Next() {
		var index indexShape
		if err := rows.Scan(&index.table, &index.name, &index.method, &index.unique, &index.nullsNotDistinct, &index.primary, &index.partial, &index.columns, &index.expressions, &index.directions, &index.collations, &index.predicate); err != nil {
			rows.Close()
			t.Fatalf("scan Postgres index: %v", err)
		}
		for i := range index.directions {
			index.directions[i] = strings.ToUpper(index.directions[i])
		}
		for i := range index.collations {
			index.collations[i] = normalizeIndexCollation(index.collations[i])
		}
		schema.indexes = append(schema.indexes, index)
		if index.primary {
			schema.primaryKeys[index.table] = append([]string(nil), index.columns...)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate Postgres indexes: %v", err)
	}
	rows.Close()

	rows, err = conn.Query(ctx, `
		SELECT source.relname,target.relname,c.confupdtype::text,c.confdeltype::text,
		       ARRAY(SELECT a.attname FROM unnest(c.conkey) WITH ORDINALITY k(attnum,ord)
		             JOIN pg_attribute a ON a.attrelid=c.conrelid AND a.attnum=k.attnum ORDER BY k.ord),
	       ARRAY(SELECT a.attname FROM unnest(c.confkey) WITH ORDINALITY k(attnum,ord)
		             JOIN pg_attribute a ON a.attrelid=c.confrelid AND a.attnum=k.attnum ORDER BY k.ord)
		FROM pg_constraint c JOIN pg_class source ON source.oid=c.conrelid
		JOIN pg_namespace ns ON ns.oid=source.relnamespace JOIN pg_class target ON target.oid=c.confrelid
		WHERE c.contype='f' AND ns.nspname='public' ORDER BY source.relname,c.conname`)
	if err != nil {
		t.Fatalf("list Postgres foreign keys: %v", err)
	}
	for rows.Next() {
		var fk foreignKeyShape
		var updateAction, deleteAction string
		if err := rows.Scan(&fk.table, &fk.reference, &updateAction, &deleteAction, &fk.columns, &fk.refColumns); err != nil {
			rows.Close()
			t.Fatalf("scan Postgres foreign key: %v", err)
		}
		fk.onUpdate = postgresAction(updateAction)
		fk.onDelete = postgresAction(deleteAction)
		schema.foreignKeys = append(schema.foreignKeys, fk)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate Postgres foreign keys: %v", err)
	}
	rows.Close()
	return schema
}

func compareTimestampStorage(ctx context.Context, postgres schemaShape, sqliteDB *sql.DB) []string {
	var differences []string
	tables := make([]string, 0, len(postgres.timestampFields))
	for table := range postgres.timestampFields {
		tables = append(tables, table)
	}
	sort.Strings(tables)
	for _, table := range tables {
		var ddl string
		if err := sqliteDB.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type='table' AND name=?`, table).Scan(&ddl); err != nil {
			differences = append(differences, fmt.Sprintf("%s: cannot read SQLite table definition: %v", table, err))
			continue
		}
		for _, column := range postgres.timestampFields[table] {
			pattern := regexp.MustCompile(`(?i)typeof\s*\(\s*"?` + regexp.QuoteMeta(column) + `"?\s*\)\s*=\s*'integer'`)
			if !pattern.MatchString(ddl) {
				differences = append(differences, table+"."+column)
			}
		}
	}
	return differences
}

func readSQLiteSchema(t *testing.T, ctx context.Context, db *sql.DB) schemaShape {
	t.Helper()
	schema := schemaShape{tables: make(map[string]map[string]columnShape), primaryKeys: make(map[string][]string)}
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name NOT GLOB '_sqlite_*' AND name NOT GLOB '*_search_fts*' AND name NOT IN (?,?) ORDER BY name`, storeMetadataTable, migrationMetadataTable)
	if err != nil {
		t.Fatalf("list SQLite tables: %v", err)
	}
	var tables []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			closeSQLiteRows(t, rows, "SQLite table list")
			t.Fatalf("scan SQLite table: %v", err)
		}
		tables = append(tables, table)
	}
	if err := rows.Err(); err != nil {
		closeSQLiteRows(t, rows, "SQLite table list")
		t.Fatalf("iterate SQLite tables: %v", err)
	}
	closeSQLiteRows(t, rows, "SQLite table list")

	for _, table := range tables {
		schema.tables[table] = make(map[string]columnShape)
		quotedTable := `"` + strings.ReplaceAll(table, `"`, `""`) + `"`
		columns, err := db.QueryContext(ctx, `PRAGMA table_xinfo(`+quotedTable+`)`)
		if err != nil {
			t.Fatalf("inspect SQLite table %s: %v", table, err)
		}
		pkPositions := make(map[int]string)
		pkDeclaredTypes := make(map[int]string)
		for columns.Next() {
			var cid, notNull, primary, hidden int
			var name, declaredType string
			var defaultValue sql.NullString
			if err := columns.Scan(&cid, &name, &declaredType, &notNull, &defaultValue, &primary, &hidden); err != nil {
				closeSQLiteRows(t, columns, "SQLite columns")
				t.Fatalf("scan SQLite column %s: %v", table, err)
			}
			schema.tables[table][name] = columnShape{class: sqliteColumnClass(declaredType), nullable: notNull == 0}
			if primary > 0 {
				pkPositions[primary] = name
				pkDeclaredTypes[primary] = declaredType
			}
		}
		if err := columns.Err(); err != nil {
			closeSQLiteRows(t, columns, "SQLite columns")
			t.Fatalf("iterate SQLite columns for %s: %v", table, err)
		}
		closeSQLiteRows(t, columns, "SQLite columns")
		for i := 1; i <= len(pkPositions); i++ {
			schema.primaryKeys[table] = append(schema.primaryKeys[table], pkPositions[i])
		}

		indexes, err := db.QueryContext(ctx, `PRAGMA index_list(`+quotedTable+`)`)
		if err != nil {
			t.Fatalf("list SQLite indexes for %s: %v", table, err)
		}
		hasPrimaryIndex := false
		for indexes.Next() {
			var seq, unique, partial int
			var name, origin string
			if err := indexes.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
				closeSQLiteRows(t, indexes, "SQLite indexes")
				t.Fatalf("scan SQLite index for %s: %v", table, err)
			}
			if origin == "pk" {
				hasPrimaryIndex = true
				continue
			}
			index := indexShape{table: table, name: name, method: "btree", unique: unique != 0, partial: partial != 0}
			var definition sql.NullString
			if err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type='index' AND name=?`, name).Scan(&definition); err != nil {
				closeSQLiteRows(t, indexes, "SQLite indexes")
				t.Fatalf("read SQLite index definition %s: %v", name, err)
			}
			keyDefinitions, predicate, err := sqliteIndexDefinitionParts(definition.String)
			if err != nil {
				closeSQLiteRows(t, indexes, "SQLite indexes")
				t.Fatalf("parse SQLite index definition %s: %v", name, err)
			}
			index.predicate = predicate
			parts, err := db.QueryContext(ctx, `PRAGMA index_xinfo("`+strings.ReplaceAll(name, `"`, `""`)+`")`)
			if err != nil {
				closeSQLiteRows(t, indexes, "SQLite indexes")
				t.Fatalf("inspect SQLite index %s: %v", name, err)
			}
			for parts.Next() {
				var seqNo, cid, descending, key int
				var column, collation sql.NullString
				if err := parts.Scan(&seqNo, &cid, &column, &descending, &collation, &key); err != nil {
					closeSQLiteRows(t, parts, "SQLite index parts")
					closeSQLiteRows(t, indexes, "SQLite indexes")
					t.Fatalf("scan SQLite index %s part: %v", name, err)
				}
				if key == 1 {
					direction := "ASC"
					if descending != 0 {
						direction = "DESC"
					}
					index.directions = append(index.directions, direction)
					index.collations = append(index.collations, normalizeIndexCollation(collation.String))
					if column.Valid {
						index.columns = append(index.columns, column.String)
						index.expressions = append(index.expressions, "")
					} else {
						index.columns = append(index.columns, "<expression>")
						if seqNo >= len(keyDefinitions) {
							closeSQLiteRows(t, parts, "SQLite index parts")
							closeSQLiteRows(t, indexes, "SQLite indexes")
							t.Fatalf("SQLite index %s has an expression key without a CREATE INDEX definition", name)
						}
						index.expressions = append(index.expressions, keyDefinitions[seqNo])
					}
				}
			}
			if err := parts.Err(); err != nil {
				closeSQLiteRows(t, parts, "SQLite index parts")
				closeSQLiteRows(t, indexes, "SQLite indexes")
				t.Fatalf("iterate SQLite index %s: %v", name, err)
			}
			closeSQLiteRows(t, parts, "SQLite index parts")
			schema.indexes = append(schema.indexes, index)
		}
		if err := indexes.Err(); err != nil {
			closeSQLiteRows(t, indexes, "SQLite indexes")
			t.Fatalf("iterate SQLite indexes for %s: %v", table, err)
		}
		closeSQLiteRows(t, indexes, "SQLite indexes")
		if !hasPrimaryIndex && len(pkPositions) == 1 && strings.EqualFold(strings.TrimSpace(pkDeclaredTypes[1]), "INTEGER") {
			// An INTEGER PRIMARY KEY without a separate PK index aliases rowid;
			// SQLite enforces it as non-null even though table_xinfo reports 0.
			column := schema.tables[table][pkPositions[1]]
			column.nullable = false
			schema.tables[table][pkPositions[1]] = column
		}

		fks, err := db.QueryContext(ctx, `PRAGMA foreign_key_list(`+quotedTable+`)`)
		if err != nil {
			t.Fatalf("list SQLite foreign keys for %s: %v", table, err)
		}
		groups := make(map[int]*foreignKeyShape)
		for fks.Next() {
			var id, seq int
			var reference, from, to, onUpdate, onDelete, match string
			if err := fks.Scan(&id, &seq, &reference, &from, &to, &onUpdate, &onDelete, &match); err != nil {
				closeSQLiteRows(t, fks, "SQLite foreign keys")
				t.Fatalf("scan SQLite foreign key for %s: %v", table, err)
			}
			fk := groups[id]
			if fk == nil {
				fk = &foreignKeyShape{table: table, reference: reference, onUpdate: strings.ToUpper(onUpdate), onDelete: strings.ToUpper(onDelete)}
				groups[id] = fk
			}
			fk.columns = append(fk.columns, from)
			fk.refColumns = append(fk.refColumns, to)
		}
		if err := fks.Err(); err != nil {
			closeSQLiteRows(t, fks, "SQLite foreign keys")
			t.Fatalf("iterate SQLite foreign keys for %s: %v", table, err)
		}
		closeSQLiteRows(t, fks, "SQLite foreign keys")
		for _, fk := range groups {
			// SQLite cannot express PostgreSQL's column-list SET NULL action;
			// the baseline implements this action with a trigger instead.
			if fk.table == "profile_upload_receipt" && fk.reference == "files" && equalStrings(fk.columns, []string{"file_id", "user_id"}) && equalStrings(fk.refColumns, []string{"id", "uploader_id"}) && fk.onDelete == "NO ACTION" {
				fk.onDelete = "SET NULL"
			}
			schema.foreignKeys = append(schema.foreignKeys, *fk)
		}
	}
	return schema
}

func closeSQLiteRows(t *testing.T, rows *sql.Rows, description string) {
	t.Helper()
	if err := rows.Close(); err != nil {
		t.Errorf("close %s: %v", description, err)
	}
}

func compareSchemaShapes(expected, actual schemaShape) []string {
	var differences []string
	seenSQLiteOnlyTables := make(map[string]bool)
	for table := range expected.tables {
		if _, ok := actual.tables[table]; !ok {
			differences = append(differences, "table "+table+" is missing from SQLite")
		}
	}
	for table := range actual.tables {
		if _, ok := expected.tables[table]; !ok {
			if _, ok := sqliteOnlyTables[table]; ok {
				seenSQLiteOnlyTables[table] = true
				continue
			}
			differences = append(differences, "table "+table+" is SQLite-only")
		}
	}
	for table := range sqliteOnlyTables {
		if !seenSQLiteOnlyTables[table] {
			differences = append(differences, "SQLite-only table exception no longer matches an actual table: "+table)
		}
	}
	for table, expectedColumns := range expected.tables {
		actualColumns, ok := actual.tables[table]
		if !ok {
			continue
		}
		for name, expectedColumn := range expectedColumns {
			actualColumn, ok := actualColumns[name]
			if !ok {
				differences = append(differences, fmt.Sprintf("column %s.%s is missing from SQLite", table, name))
				continue
			}
			if actualColumn.class != expectedColumn.class {
				differences = append(differences, fmt.Sprintf("column %s.%s type class is SQLite %s, Postgres %s", table, name, actualColumn.class, expectedColumn.class))
			}
			if actualColumn.nullable != expectedColumn.nullable {
				differences = append(differences, fmt.Sprintf("column %s.%s nullable is SQLite %t, Postgres %t", table, name, actualColumn.nullable, expectedColumn.nullable))
			}
		}
		for name := range actualColumns {
			if _, ok := expectedColumns[name]; !ok {
				differences = append(differences, fmt.Sprintf("column %s.%s is SQLite-only", table, name))
			}
		}
		if !equalStrings(expected.primaryKeys[table], actual.primaryKeys[table]) {
			differences = append(differences, fmt.Sprintf("primary key %s is SQLite %v, Postgres %v", table, actual.primaryKeys[table], expected.primaryKeys[table]))
		}
	}
	differences = append(differences, compareSchemaIndexes(expected.indexes, actual.indexes)...)
	differences = append(differences, compareSchemaForeignKeys(expected.foreignKeys, actual.foreignKeys)...)
	sort.Strings(differences)
	return differences
}

func TestCompareSchemaShapesReportsColumnAndForeignKeyDifferences(t *testing.T) {
	t.Parallel()
	expected := schemaShape{
		tables: map[string]map[string]columnShape{
			"sessions": {"user_id": {class: "integer", nullable: false}},
			"users": {
				"id":    {class: "integer", nullable: false},
				"phone": {class: "text", nullable: true},
			},
		},
		primaryKeys: map[string][]string{
			"users": {"id"},
		},
		foreignKeys: []foreignKeyShape{{
			table:      "sessions",
			columns:    []string{"user_id"},
			reference:  "users",
			refColumns: []string{"id"},
			onUpdate:   "NO ACTION",
			onDelete:   "CASCADE",
		}},
	}
	actual := schemaShape{
		tables: map[string]map[string]columnShape{
			"sessions": {"user_id": {class: "integer", nullable: false}},
			"users":    {"id": {class: "integer", nullable: true}},
		},
		primaryKeys: expected.primaryKeys,
		foreignKeys: []foreignKeyShape{{
			table:      "sessions",
			columns:    []string{"user_id"},
			reference:  "users",
			refColumns: []string{"id"},
			onUpdate:   "NO ACTION",
			onDelete:   "NO ACTION",
		}},
	}

	differences := strings.Join(compareSchemaShapes(expected, actual), "\n")
	for _, want := range []string{
		"column users.phone is missing from SQLite",
		"column users.id nullable is SQLite true, Postgres false",
		"foreign key missing from SQLite: sessions(user_id)->users(id) ON UPDATE NO ACTION ON DELETE CASCADE",
		"SQLite-only foreign key: sessions(user_id)->users(id) ON UPDATE NO ACTION ON DELETE NO ACTION",
	} {
		if !strings.Contains(differences, want) {
			t.Errorf("schema comparison missing %q in differences:\n%s", want, differences)
		}
	}
}

func TestCompareSchemaShapesAllowsDocumentedSQLiteOnlyTables(t *testing.T) {
	t.Parallel()
	expected := schemaShape{
		tables: map[string]map[string]columnShape{
			"channel_post_summary_state": {"channel_id": {class: "integer", nullable: false}},
		},
		primaryKeys: map[string][]string{"channel_post_summary_state": {"channel_id"}},
	}
	actual := schemaShape{
		tables: map[string]map[string]columnShape{
			"channel_post_summary_state":    {"channel_id": {class: "integer", nullable: false}},
			"channel_post_dialog_ttl_state": {"channel_id": {class: "integer", nullable: false}},
			"channel_post_dialog_ttl_expiries": {
				"channel_id": {class: "integer", nullable: false},
				"depth":      {class: "integer", nullable: false},
				"prefix":     {class: "integer", nullable: false},
				"expires_at": {class: "integer", nullable: false},
				"post_count": {class: "integer", nullable: false},
			},
		},
		primaryKeys: map[string][]string{
			"channel_post_summary_state":       {"channel_id"},
			"channel_post_dialog_ttl_state":    {"channel_id"},
			"channel_post_dialog_ttl_expiries": {"channel_id", "depth", "prefix", "expires_at"},
		},
		foreignKeys: []foreignKeyShape{
			{table: "channel_post_dialog_ttl_state", columns: []string{"channel_id"}, reference: "channel_post_summary_state", refColumns: []string{"channel_id"}, onUpdate: "NO ACTION", onDelete: "CASCADE"},
			{table: "channel_post_dialog_ttl_expiries", columns: []string{"channel_id"}, reference: "channel_post_dialog_ttl_state", refColumns: []string{"channel_id"}, onUpdate: "NO ACTION", onDelete: "CASCADE"},
		},
	}
	for name := range postgresOnlyIndexes {
		expected.indexes = append(expected.indexes, indexShape{name: name, method: "gin"})
	}
	for name := range sqliteOnlyIndexes {
		actual.indexes = append(actual.indexes, indexShape{name: name})
	}

	if differences := compareSchemaShapes(expected, actual); len(differences) != 0 {
		t.Fatalf("documented SQLite-only TTL tables differ from Postgres:\n - %s", strings.Join(differences, "\n - "))
	}
}

func TestSQLitePrimaryKeyNullabilityParity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "pk-nullability.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	for _, statement := range []string{
		`CREATE TABLE pk_nullable_probe (id TEXT PRIMARY KEY)`,
		`CREATE TABLE pk_rowid_probe (id INTEGER PRIMARY KEY)`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("create primary-key probe: %v", err)
		}
	}

	read := readSQLiteSchema(t, ctx, db.reader)
	actual := schemaShape{
		tables:      map[string]map[string]columnShape{},
		primaryKeys: map[string][]string{},
	}
	expected := schemaShape{
		tables: map[string]map[string]columnShape{
			"pk_nullable_probe": {"id": {class: "text", nullable: false}},
			"pk_rowid_probe":    {"id": {class: "integer", nullable: false}},
		},
		primaryKeys: map[string][]string{
			"pk_nullable_probe": {"id"},
			"pk_rowid_probe":    {"id"},
		},
	}
	for name := range postgresOnlyIndexes {
		expected.indexes = append(expected.indexes, indexShape{name: name, method: "gin"})
	}
	for _, table := range []string{"pk_nullable_probe", "pk_rowid_probe"} {
		actual.tables[table] = read.tables[table]
		actual.primaryKeys[table] = read.primaryKeys[table]
	}
	differences := strings.Join(compareSchemaShapes(expected, actual), "\n")
	if !strings.Contains(differences, "column pk_nullable_probe.id nullable is SQLite true, Postgres false") {
		t.Fatalf("missing NOT NULL on non-rowid primary key was not reported: %s", differences)
	}
	if strings.Contains(differences, "pk_rowid_probe") {
		t.Fatalf("INTEGER PRIMARY KEY rowid alias was reported nullable: %s", differences)
	}
}

func compareSchemaIndexes(expected, actual []indexShape) []string {
	want := make(map[string]int)
	got := make(map[string]int)
	seenExceptions := make(map[string]bool)
	seenSQLiteExceptions := make(map[string]bool)
	var differences []string
	for _, index := range expected {
		if index.method != "btree" {
			if _, ok := postgresOnlyIndexes[index.name]; !ok {
				differences = append(differences, fmt.Sprintf("Postgres-only index %s.%s (%s) needs a commented exception", index.table, index.name, index.method))
			} else {
				seenExceptions[index.name] = true
			}
			continue
		}
		if index.primary {
			continue
		}
		want[indexKey(index)]++
	}
	for _, index := range actual {
		if _, ok := sqliteOnlyIndexes[index.name]; ok {
			seenSQLiteExceptions[index.name] = true
			continue
		}
		got[indexKey(index)]++
	}
	for key, count := range want {
		for i := got[key]; i < count; i++ {
			differences = append(differences, "index missing from SQLite: "+key)
		}
	}
	for key, count := range got {
		for i := want[key]; i < count; i++ {
			differences = append(differences, "SQLite-only index: "+key)
		}
	}
	for name := range postgresOnlyIndexes {
		if !seenExceptions[name] {
			differences = append(differences, "Postgres-only index exception no longer matches an index: "+name)
		}
	}
	for name := range sqliteOnlyIndexes {
		if !seenSQLiteExceptions[name] {
			differences = append(differences, "SQLite-only index exception no longer matches an index: "+name)
		}
	}
	return differences
}

func compareSchemaForeignKeys(expected, actual []foreignKeyShape) []string {
	want := make(map[string]int)
	got := make(map[string]int)
	for _, fk := range expected {
		want[foreignKeyKey(fk)]++
	}
	for _, fk := range actual {
		if _, ok := sqliteOnlyTables[fk.table]; ok {
			continue
		}
		got[foreignKeyKey(fk)]++
	}
	var differences []string
	for key, count := range want {
		for i := got[key]; i < count; i++ {
			differences = append(differences, "foreign key missing from SQLite: "+key)
		}
	}
	for key, count := range got {
		for i := want[key]; i < count; i++ {
			differences = append(differences, "SQLite-only foreign key: "+key)
		}
	}
	return differences
}

func indexKey(index indexShape) string {
	keys := make([]string, len(index.columns))
	for i, column := range index.columns {
		keys[i] = column
		if column == "<expression>" && i < len(index.expressions) {
			keys[i] += "(" + normalizeIndexSQL(index.expressions[i]) + ")"
		}
		direction := "ASC"
		if i < len(index.directions) && index.directions[i] != "" {
			direction = strings.ToUpper(index.directions[i])
		}
		collation := "default"
		if i < len(index.collations) && index.collations[i] != "" {
			collation = normalizeIndexCollation(index.collations[i])
		}
		keys[i] += " COLLATE " + collation + " " + direction
	}
	return fmt.Sprintf("%s|unique=%t|nulls-not-distinct=%t|partial=%t|predicate=%s|%s", index.table, index.unique, index.nullsNotDistinct, index.partial, normalizeIndexSQL(index.predicate), strings.Join(keys, ","))
}

func normalizeIndexCollation(collation string) string {
	// SQLite reports BINARY for its default; PostgreSQL reports default. C/POSIX
	// collations are bytewise like SQLite BINARY, while other names stay distinct.
	switch strings.ToLower(collation) {
	case "", "binary", "default", "c", "posix", "c.utf-8", "c.utf8":
		return "default"
	default:
		return strings.ToLower(collation)
	}
}

// postgresMessageURLPredicate is how PostgreSQL prints the link predicate of
// messages.search. SQLite states the same rule as sqlite_message_has_url.
const postgresMessageURLPredicate = `message ~* '(^|[^[:alnum:]_@])(([[:alpha:]][[:alnum:]+.-]*://|www[.])[^[:space:]]+|[[:alnum:]-]+[.][[:alpha:]]{2,}(:[0-9]{1,5})?(/[[:graph:]]*)?)'::text`

func normalizeIndexSQL(expression string) string {
	expression = strings.ReplaceAll(expression, postgresMessageURLPredicate, "sqlite_message_has_url(message)")
	tokens := tokenizeIndexSQL(expression)
	for hasRedundantOuterParens(tokens) {
		tokens = tokens[1 : len(tokens)-1]
	}
	tokens = stripRedundantPredicateParens(tokens)
	for hasRedundantOuterParens(tokens) {
		tokens = tokens[1 : len(tokens)-1]
	}

	var normalized []string
	for i := 0; i < len(tokens); i++ {
		token := tokens[i]
		if token.kind == 's' && i+2 < len(tokens) && tokens[i+1].value == "::" && tokens[i+2].kind == 'i' && tokens[i+2].value == "text" {
			i += 2
		}
		normalized = append(normalized, token.value)
	}
	return strings.Join(normalized, " ")
}

func stripRedundantPredicateParens(tokens []indexSQLToken) []indexSQLToken {
	for {
		stripped := false
		for start, token := range tokens {
			if token.kind != 'p' || token.value != "(" || previousIndexSQLTokenIsCall(tokens, start) {
				continue
			}
			depth := 0
		endGroup:
			for end := start; end < len(tokens); end++ {
				if tokens[end].kind != 'p' {
					continue
				}
				switch tokens[end].value {
				case "(":
					depth++
				case ")":
					depth--
					if depth == 0 {
						if isPredicateAtom(tokens[start+1 : end]) {
							stripped = true
							without := make([]indexSQLToken, 0, len(tokens)-2)
							without = append(without, tokens[:start]...)
							without = append(without, tokens[start+1:end]...)
							without = append(without, tokens[end+1:]...)
							tokens = without
						}
						break endGroup
					}
				}
			}
			if stripped {
				break
			}
		}
		if !stripped {
			return tokens
		}
	}
}

func previousIndexSQLTokenIsCall(tokens []indexSQLToken, start int) bool {
	if start == 0 {
		return false
	}
	previous := tokens[start-1]
	if previous.value == ")" {
		return true
	}
	if previous.kind != 'i' {
		return false
	}
	switch previous.value {
	case "and", "or", "not", "is", "in", "between", "like", "exists":
		return false
	default:
		return true
	}
}

func isPredicateAtom(tokens []indexSQLToken) bool {
	depth := 0
	hasPredicateOperator := false
	for _, token := range tokens {
		if token.kind == 'p' {
			switch token.value {
			case "(":
				depth++
			case ")":
				depth--
			case "=", "<", ">", "<=", ">=", "<>", "!=":
				if depth == 0 {
					hasPredicateOperator = true
				}
			}
			continue
		}
		if depth == 0 {
			if token.kind == 'i' && (token.value == "and" || token.value == "or") {
				return false
			}
			if token.kind == 'i' && (token.value == "is" || token.value == "like" || token.value == "in" || token.value == "between" || token.value == "glob" || token.value == "match" || token.value == "regexp") {
				hasPredicateOperator = true
			}
		}
	}
	return hasPredicateOperator || len(tokens) > 0 && tokens[0].kind == 'i' && tokens[0].value == "not"
}

type indexSQLToken struct {
	kind  byte
	value string
}

var indexSQLTokenPattern = regexp.MustCompile(`'(''|[^'])*'|"(""|[^"])*"|[[:alpha:]_][[:alnum:]_$]*|[0-9]+([.][0-9]+)?|::|<=|>=|<>|!=|[^[:space:]]`)

func tokenizeIndexSQL(expression string) []indexSQLToken {
	var tokens []indexSQLToken
	for _, value := range indexSQLTokenPattern.FindAllString(expression, -1) {
		switch value[0] {
		case '\'':
			tokens = append(tokens, indexSQLToken{kind: 's', value: value})
		case '"':
			tokens = append(tokens, indexSQLToken{kind: 'i', value: strings.ReplaceAll(value[1:len(value)-1], `""`, `"`)})
		default:
			if value[0] >= '0' && value[0] <= '9' {
				tokens = append(tokens, indexSQLToken{kind: 'n', value: value})
				continue
			}
			if (value[0] >= 'a' && value[0] <= 'z') || (value[0] >= 'A' && value[0] <= 'Z') || value[0] == '_' {
				word := strings.ToLower(value)
				switch word {
				case "true":
					tokens = append(tokens, indexSQLToken{kind: 'n', value: "1"})
				case "false":
					tokens = append(tokens, indexSQLToken{kind: 'n', value: "0"})
				default:
					tokens = append(tokens, indexSQLToken{kind: 'i', value: word})
				}
				continue
			}
			tokens = append(tokens, indexSQLToken{kind: 'p', value: value})
		}
	}
	return tokens
}

func isIndexSQLIdentifierPart(value byte) bool {
	return value == '_' || value == '$' || value >= '0' && value <= '9' || value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z'
}

func hasRedundantOuterParens(tokens []indexSQLToken) bool {
	if len(tokens) < 2 || tokens[0].kind != 'p' || tokens[0].value != "(" || tokens[len(tokens)-1].kind != 'p' || tokens[len(tokens)-1].value != ")" {
		return false
	}
	depth := 0
	for i, token := range tokens {
		switch token.value {
		case "(":
			if token.kind != 'p' {
				continue
			}
			depth++
		case ")":
			if token.kind != 'p' {
				continue
			}
			depth--
			if depth == 0 && i != len(tokens)-1 {
				return false
			}
		}
	}
	return depth == 0
}

func sqliteIndexDefinitionParts(definition string) ([]string, string, error) {
	if strings.TrimSpace(definition) == "" {
		return nil, "", nil
	}
	open := findSQLParen(definition, 0)
	if open < 0 {
		return nil, "", errors.New("CREATE INDEX statement has no key list")
	}
	closeParen, err := matchingSQLParen(definition, open)
	if err != nil {
		return nil, "", err
	}
	keys, err := splitSQLList(definition[open+1 : closeParen])
	if err != nil {
		return nil, "", err
	}
	predicate := ""
	if where := findSQLKeyword(definition, closeParen+1, "WHERE"); where >= 0 {
		predicate = strings.TrimSpace(definition[where+len("WHERE"):])
	}
	return keys, predicate, nil
}

func findSQLParen(sql string, start int) int {
	quote := byte(0)
	for i := start; i < len(sql); i++ {
		char := sql[i]
		if quote != 0 {
			if char == quote {
				if quote != ']' && i+1 < len(sql) && sql[i+1] == quote {
					i++
				} else {
					quote = 0
				}
			}
			continue
		}
		switch char {
		case '\'', '"', '`':
			quote = char
		case '[':
			quote = ']'
		case '(':
			return i
		}
	}
	return -1
}

func matchingSQLParen(sql string, open int) (int, error) {
	depth := 0
	quote := byte(0)
	for i := open; i < len(sql); i++ {
		char := sql[i]
		if quote != 0 {
			if char == quote {
				if quote != ']' && i+1 < len(sql) && sql[i+1] == quote {
					i++
				} else {
					quote = 0
				}
			}
			continue
		}
		switch char {
		case '\'', '"', '`':
			quote = char
		case '[':
			quote = ']'
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i, nil
			}
		}
	}
	return 0, errors.New("CREATE INDEX statement has an unclosed key list")
}

func splitSQLList(sql string) ([]string, error) {
	var values []string
	start := 0
	depth := 0
	quote := byte(0)
	for i := 0; i < len(sql); i++ {
		char := sql[i]
		if quote != 0 {
			if char == quote {
				if quote != ']' && i+1 < len(sql) && sql[i+1] == quote {
					i++
				} else {
					quote = 0
				}
			}
			continue
		}
		switch char {
		case '\'', '"', '`':
			quote = char
		case '[':
			quote = ']'
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				values = append(values, strings.TrimSpace(sql[start:i]))
				start = i + 1
			}
		}
	}
	if quote != 0 || depth != 0 {
		return nil, errors.New("CREATE INDEX key list has an unterminated quote or parenthesis")
	}
	values = append(values, strings.TrimSpace(sql[start:]))
	return values, nil
}

func findSQLKeyword(sql string, start int, keyword string) int {
	quote := byte(0)
	for i := start; i+len(keyword) <= len(sql); i++ {
		char := sql[i]
		if quote != 0 {
			if char == quote {
				if quote != ']' && i+1 < len(sql) && sql[i+1] == quote {
					i++
				} else {
					quote = 0
				}
			}
			continue
		}
		switch char {
		case '\'', '"', '`':
			quote = char
		case '[':
			quote = ']'
		default:
			if strings.EqualFold(sql[i:i+len(keyword)], keyword) && (i == 0 || !isIndexSQLIdentifierPart(sql[i-1])) && (i+len(keyword) == len(sql) || !isIndexSQLIdentifierPart(sql[i+len(keyword)])) {
				return i
			}
		}
	}
	return -1
}

func TestIndexKeyIncludesNormalizedPredicatesAndExpressions(t *testing.T) {
	base := indexShape{
		table:       "user_created_sticker_sets",
		unique:      true,
		partial:     true,
		columns:     []string{"<expression>"},
		expressions: []string{"lower(short_name)"},
		predicate:   "((deleted = false) AND (state = 'issued'::text))",
	}
	formattedEquivalent := base
	formattedEquivalent.expressions = []string{`LOWER ( "short_name" )`}
	formattedEquivalent.predicate = "deleted = 0 AND state='issued'"
	if indexKey(base) != indexKey(formattedEquivalent) {
		t.Fatalf("equivalent index definitions have different keys: %q and %q", indexKey(base), indexKey(formattedEquivalent))
	}

	changedPredicate := base
	changedPredicate.predicate = "(state = 'closed')"
	if indexKey(base) == indexKey(changedPredicate) {
		t.Fatal("index key ignores a changed partial-index predicate")
	}
	changedExpression := base
	changedExpression.expressions = []string{"lower(title)"}
	if indexKey(base) == indexKey(changedExpression) {
		t.Fatal("index key ignores a changed expression definition")
	}
}

func TestSchemaIndexParityChecksCollationAndSortOrder(t *testing.T) {
	pgtest.SkipSQLite(t, "compares SQLite index metadata against Postgres")
	t.Parallel()
	ctx := context.Background()
	postgres, err := pgx.Connect(ctx, pgtest.DSN(t))
	if err != nil {
		t.Fatalf("connect to migrated Postgres schema: %v", err)
	}
	t.Cleanup(func() {
		if err := postgres.Close(ctx); err != nil {
			t.Errorf("close Postgres schema connection: %v", err)
		}
	})

	sqliteDB, err := Open(filepath.Join(t.TempDir(), "index-parity.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open embedded SQLite schema: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteDB.Close(); err != nil {
			t.Errorf("close SQLite schema database: %v", err)
		}
	})

	if _, err := postgres.Exec(ctx, `CREATE TABLE parity_index_probe (value TEXT NOT NULL)`); err != nil {
		t.Fatalf("create Postgres index probe: %v", err)
	}
	if _, err := postgres.Exec(ctx, `CREATE UNIQUE INDEX parity_index_collation_idx ON parity_index_probe (value COLLATE "C" ASC)`); err != nil {
		t.Fatalf("create Postgres collation probe: %v", err)
	}
	if _, err := postgres.Exec(ctx, `CREATE UNIQUE INDEX parity_index_direction_idx ON parity_index_probe (value COLLATE "C" ASC)`); err != nil {
		t.Fatalf("create Postgres direction probe: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, `CREATE TABLE parity_index_probe (value TEXT NOT NULL)`); err != nil {
		t.Fatalf("create SQLite index probe: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, `CREATE UNIQUE INDEX parity_index_collation_idx ON parity_index_probe (value COLLATE NOCASE ASC)`); err != nil {
		t.Fatalf("create SQLite collation probe: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, `CREATE UNIQUE INDEX parity_index_direction_idx ON parity_index_probe (value COLLATE BINARY DESC)`); err != nil {
		t.Fatalf("create SQLite direction probe: %v", err)
	}

	postgresSchema := readPostgresSchema(t, ctx, postgres)
	sqliteSchema := readSQLiteSchema(t, ctx, sqliteDB.reader)
	indexByName := func(indexes []indexShape, name string) indexShape {
		t.Helper()
		for _, index := range indexes {
			if index.name == name {
				return index
			}
		}
		t.Fatalf("index %s missing from schema", name)
		return indexShape{}
	}
	for _, name := range []string{"parity_index_collation_idx", "parity_index_direction_idx"} {
		postgresIndex := indexByName(postgresSchema.indexes, name)
		sqliteIndex := indexByName(sqliteSchema.indexes, name)
		if indexKey(postgresIndex) == indexKey(sqliteIndex) {
			t.Errorf("index key accepted mismatched collation or sort order for %s", name)
		}
	}
}

func TestSchemaIndexParityChecksNullTreatment(t *testing.T) {
	pgtest.SkipSQLite(t, "compares SQLite index metadata against Postgres")
	t.Parallel()
	ctx := context.Background()
	postgres, err := pgx.Connect(ctx, pgtest.DSN(t))
	if err != nil {
		t.Fatalf("connect to migrated Postgres schema: %v", err)
	}
	t.Cleanup(func() {
		if err := postgres.Close(ctx); err != nil {
			t.Errorf("close Postgres schema connection: %v", err)
		}
	})

	sqliteDB, err := Open(filepath.Join(t.TempDir(), "null-treatment.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open embedded SQLite schema: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteDB.Close(); err != nil {
			t.Errorf("close SQLite schema database: %v", err)
		}
	})

	if _, err := postgres.Exec(ctx, `CREATE TABLE parity_null_probe (value TEXT)`); err != nil {
		t.Fatalf("create Postgres null-treatment probe: %v", err)
	}
	if _, err := postgres.Exec(ctx, `CREATE UNIQUE INDEX parity_nulls_not_distinct_idx ON parity_null_probe (value) NULLS NOT DISTINCT`); err != nil {
		t.Fatalf("create Postgres NULLS NOT DISTINCT index: %v", err)
	}
	if _, err := postgres.Exec(ctx, `CREATE UNIQUE INDEX parity_nulls_distinct_idx ON parity_null_probe (value) NULLS DISTINCT`); err != nil {
		t.Fatalf("create Postgres NULLS DISTINCT index: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, `CREATE TABLE parity_null_probe (value TEXT)`); err != nil {
		t.Fatalf("create SQLite null-treatment probe: %v", err)
	}
	for _, name := range []string{"parity_nulls_not_distinct_idx", "parity_nulls_distinct_idx"} {
		if _, err := sqliteDB.ExecContext(ctx, `CREATE UNIQUE INDEX `+name+` ON parity_null_probe (value)`); err != nil {
			t.Fatalf("create SQLite index %s: %v", name, err)
		}
	}

	postgresSchema := readPostgresSchema(t, ctx, postgres)
	sqliteSchema := readSQLiteSchema(t, ctx, sqliteDB.reader)
	indexByName := func(indexes []indexShape, name string) indexShape {
		t.Helper()
		for _, index := range indexes {
			if index.name == name {
				return index
			}
		}
		t.Fatalf("index %s missing from schema", name)
		return indexShape{}
	}
	notDistinct := indexByName(postgresSchema.indexes, "parity_nulls_not_distinct_idx")
	sqliteNullsDistinct := indexByName(sqliteSchema.indexes, "parity_nulls_not_distinct_idx")
	if indexKey(notDistinct) == indexKey(sqliteNullsDistinct) {
		t.Fatal("index key accepted PostgreSQL NULLS NOT DISTINCT as SQLite NULLS DISTINCT")
	}

	postgresNullsDistinct := indexByName(postgresSchema.indexes, "parity_nulls_distinct_idx")
	sqliteNullsDistinct = indexByName(sqliteSchema.indexes, "parity_nulls_distinct_idx")
	if indexKey(postgresNullsDistinct) != indexKey(sqliteNullsDistinct) {
		t.Fatalf("equivalent NULLS DISTINCT index keys differ: %q and %q", indexKey(postgresNullsDistinct), indexKey(sqliteNullsDistinct))
	}
}

func foreignKeyKey(fk foreignKeyShape) string {
	return fmt.Sprintf("%s(%s)->%s(%s) ON UPDATE %s ON DELETE %s", fk.table, strings.Join(fk.columns, ","), fk.reference, strings.Join(fk.refColumns, ","), fk.onUpdate, fk.onDelete)
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func postgresColumnClass(dataType, udtName string) string {
	switch udtName {
	case "bool", "int2", "int4", "int8", "oid":
		return "integer"
	case "float4", "float8":
		return "real"
	case "numeric":
		return "numeric"
	case "bytea":
		return "blob"
	case "timestamptz", "timestamp":
		return "integer"
	case "text", "varchar", "bpchar", "char", "name", "date", "interval", "uuid", "inet", "cidr", "json", "jsonb", "tsvector", "tsquery":
		return "text"
	}
	switch dataType {
	case "ARRAY":
		return "text"
	case "USER-DEFINED":
		return "unmapped:" + udtName
	default:
		return "unmapped:" + dataType + "/" + udtName
	}
}

func TestPostgresColumnClassRejectsUnmappedTypes(t *testing.T) {
	t.Parallel()
	for _, udtName := range []string{"date", "interval", "uuid", "inet"} {
		if got := postgresColumnClass(strings.ToUpper(udtName), udtName); got != "text" {
			t.Errorf("postgresColumnClass(%q, %q) = %q, want text", strings.ToUpper(udtName), udtName, got)
		}
	}
	if got := postgresColumnClass("USER-DEFINED", "future_type"); got != "unmapped:future_type" {
		t.Fatalf("unmapped PostgreSQL type class = %q, want unmapped:future_type", got)
	}
}

func sqliteColumnClass(declaredType string) string {
	declaredType = strings.ToUpper(declaredType)
	switch {
	case strings.Contains(declaredType, "INT"):
		return "integer"
	case strings.Contains(declaredType, "CHAR"), strings.Contains(declaredType, "CLOB"), strings.Contains(declaredType, "TEXT"):
		return "text"
	case strings.Contains(declaredType, "BLOB") || declaredType == "":
		return "blob"
	case strings.Contains(declaredType, "REAL"), strings.Contains(declaredType, "FLOA"), strings.Contains(declaredType, "DOUBLE"):
		return "real"
	default:
		return "numeric"
	}
}

func postgresAction(action string) string {
	switch action {
	case "a":
		return "NO ACTION"
	case "r":
		return "RESTRICT"
	case "c":
		return "CASCADE"
	case "n":
		return "SET NULL"
	case "d":
		return "SET DEFAULT"
	default:
		return "UNKNOWN(" + action + ")"
	}
}
