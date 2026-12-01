//nolint:testpackage // in-package tests need migration injection for the internal migrator.
package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	sqlite3driver "github.com/ncruces/go-sqlite3/driver"
)

func testKey() []byte {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	return key
}

func TestOpenRejectsMissingOrWrongLengthKey(t *testing.T) {
	for _, test := range []struct {
		name string
		key  []byte
		want string
	}{
		{name: "missing", want: "key is required"},
		{name: "wrong length", key: []byte("short"), want: "32 bytes"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Open(filepath.Join(t.TempDir(), "store.db"), test.key, Options{})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Open() error = %v, want error containing %q", err, test.want)
			}
		})
	}
}

func TestOpenConfiguresEncryptedWALAndReadPool(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store.db")
	marker := "sqlite page encryption marker 74d0f0b5"
	h, err := Open(path, testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.ExecContext(context.Background(), `CREATE TABLE secrets (value TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ExecContext(context.Background(), `INSERT INTO secrets(value) VALUES (?)`, marker); err != nil {
		t.Fatal(err)
	}
	walInfo, err := os.Stat(path + "-wal")
	if err != nil {
		t.Fatalf("stat populated WAL: %v", err)
	}
	if walInfo.Size() == 0 {
		t.Fatal("populated WAL is empty")
	}
	assertNoPlaintextMarker(t, dir, marker)
	if got := pragmaString(t, h.writer, "journal_mode"); got != "wal" {
		t.Fatalf("journal_mode = %q, want wal", got)
	}
	if got := pragmaInt(t, h.writer, "synchronous"); got != 1 {
		t.Fatalf("synchronous = %d, want NORMAL (1)", got)
	}
	if got := pragmaInt(t, h.writer, "busy_timeout"); got != 5000 {
		t.Fatalf("busy_timeout = %d, want 5000", got)
	}
	if got := pragmaInt(t, h.writer, "temp_store"); got != 2 {
		t.Fatalf("temp_store = %d, want MEMORY (2)", got)
	}
	if got := pragmaInt(t, h.writer, "cache_size"); got >= 0 {
		t.Fatalf("cache_size = %d, want a bounded KiB value", got)
	}
	if got, supported := pragmaIntOptional(t, h.writer, "mmap_size"); supported && got != 0 {
		t.Fatalf("mmap_size = %d, want 0", got)
	}
	var busy, walFrames, checkpointedFrames int
	if err := h.writer.QueryRowContext(context.Background(), `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &walFrames, &checkpointedFrames); err != nil {
		t.Fatalf("checkpoint WAL: %v", err)
	}
	if busy != 0 {
		t.Fatalf("WAL checkpoint busy = %d", busy)
	}
	if _, err := h.reader.ExecContext(context.Background(), `CREATE TABLE forbidden (id INTEGER)`); err == nil {
		t.Fatal("read pool accepted a write")
	}
	var readMarker string
	if err := h.QueryRowContext(context.Background(), `SELECT value FROM secrets`).Scan(&readMarker); err != nil {
		t.Fatalf("read pool cannot read encrypted database: %v", err)
	}
	if readMarker != marker {
		t.Fatalf("read pool value = %q, want marker", readMarker)
	}
	if got := pragmaString(t, h.reader, "journal_mode"); got != "wal" {
		t.Fatalf("read pool journal_mode = %q, want wal", got)
	}
	if got := pragmaInt(t, h.reader, "busy_timeout"); got != 5000 {
		t.Fatalf("read pool busy_timeout = %d, want 5000", got)
	}
	if got := h.reader.Stats().MaxOpenConnections; got != 4 {
		t.Fatalf("read pool max connections = %d, want 4", got)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	assertNoPlaintextMarker(t, dir, marker)

	plain, err := sqlite3driver.Open("file:" + path + "?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := plain.Close(); err != nil {
			t.Errorf("close plain SQLite pool: %v", err)
		}
	})
	var plainValue string
	if err := plain.QueryRowContext(context.Background(), `SELECT value FROM secrets LIMIT 1`).Scan(&plainValue); err == nil || !strings.Contains(strings.ToLower(err.Error()), "file is not a database") {
		t.Fatalf("plain SQLite query error = %v, want file is not a database", err)
	}
}

func TestEncryptedRollbackJournalDoesNotContainPlaintext(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store.db")
	marker := "rollback journal encryption marker 74d0f0b5"
	h, err := Open(path, testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.writer.ExecContext(context.Background(), `CREATE TABLE journal_marker (value TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.writer.ExecContext(context.Background(), `INSERT INTO journal_marker(value) VALUES (?)`, marker); err != nil {
		t.Fatal(err)
	}
	if _, err := h.writer.ExecContext(context.Background(), `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	if err := h.reader.Close(); err != nil {
		t.Fatal(err)
	}
	if got := pragmaString(t, h.writer, "journal_mode"); got != "wal" {
		t.Fatalf("journal_mode before rollback-journal test = %q, want wal", got)
	}
	var mode string
	if err := h.writer.QueryRowContext(context.Background(), `PRAGMA journal_mode=DELETE`).Scan(&mode); err != nil {
		t.Fatalf("switch to rollback journal: %v", err)
	}
	if mode != "delete" {
		t.Fatalf("journal_mode = %q, want delete", mode)
	}
	tx, err := h.writer.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(context.Background(), `UPDATE journal_marker SET value = 'replaced value'`); err != nil {
		rollbackTestTx(t, tx)
		t.Fatal(err)
	}
	journalInfo, err := os.Stat(path + "-journal")
	if err != nil {
		rollbackTestTx(t, tx)
		t.Fatalf("stat active rollback journal: %v", err)
	}
	if journalInfo.Size() == 0 {
		rollbackTestTx(t, tx)
		t.Fatal("active rollback journal is empty")
	}
	assertNoPlaintextMarker(t, dir, marker)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOpenEnforcesSingleProcessPerDatabase(t *testing.T) {
	const helperEnv = "TEAGRAM_SQLITE_LOCK_HELPER"
	if os.Getenv(helperEnv) == "1" {
		_, err := Open(os.Getenv("TEAGRAM_SQLITE_LOCK_PATH"), testKey(), Options{})
		if err == nil {
			t.Fatal("second process opened a database that is already in use")
		}
		if _, writeErr := fmt.Fprintln(os.Stdout, err); writeErr != nil {
			t.Fatal(writeErr)
		}
		return
	}

	path := filepath.Join(t.TempDir(), "store.db")
	h, err := Open(path, testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestDB(t, h)
	if _, err := h.writer.ExecContext(context.Background(), `CREATE TABLE process_lock_test (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}

	command := os.Args[0]
	args := []string{"-test.run=^TestOpenEnforcesSingleProcessPerDatabase$"}
	if emulator := os.Getenv("TEAGRAM_SQLITE_TEST_EMULATOR"); emulator != "" {
		command = emulator
		args = append([]string{os.Args[0]}, args...)
	}
	//nolint:gosec // command is this test binary or its configured local emulator.
	cmd := exec.CommandContext(context.Background(), command, args...)
	cmd.Env = append(os.Environ(), helperEnv+"=1", "TEAGRAM_SQLITE_LOCK_PATH="+path)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("second-process open helper failed: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "already open") || !strings.Contains(string(output), strconv.Itoa(os.Getpid())) {
		t.Fatalf("second-process error = %q, want holder PID %d", output, os.Getpid())
	}
	var writes int
	if err := h.writer.QueryRowContext(context.Background(), `SELECT count(*) FROM process_lock_test`).Scan(&writes); err != nil {
		t.Fatal(err)
	}
	if writes != 0 {
		t.Fatalf("second-process failed open wrote %d rows, want 0", writes)
	}
}

func TestOpenRejectsHardLinkedDatabaseAliasAcrossProcesses(t *testing.T) {
	const helperEnv = "TEAGRAM_SQLITE_HARDLINK_HELPER"
	if os.Getenv(helperEnv) == "1" {
		_, err := Open(os.Getenv("TEAGRAM_SQLITE_LOCK_PATH"), testKey(), Options{})
		if err == nil {
			t.Fatal("second process opened a hard-linked database alias")
		}
		if _, writeErr := fmt.Fprintln(os.Stdout, err); writeErr != nil {
			t.Fatal(writeErr)
		}
		return
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "store.db")
	alias := filepath.Join(dir, "store-alias.db")
	h, err := Open(path, testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestDB(t, h)
	if _, err := h.writer.ExecContext(context.Background(), `CREATE TABLE hard_link_test (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, alias); err != nil {
		t.Fatalf("create hard-linked database alias: %v", err)
	}

	command := os.Args[0]
	args := []string{"-test.run=^TestOpenRejectsHardLinkedDatabaseAliasAcrossProcesses$"}
	if emulator := os.Getenv("TEAGRAM_SQLITE_TEST_EMULATOR"); emulator != "" {
		command = emulator
		args = append([]string{os.Args[0]}, args...)
	}
	//nolint:gosec // command is this test binary or its configured local emulator.
	cmd := exec.CommandContext(context.Background(), command, args...)
	cmd.Env = append(os.Environ(), helperEnv+"=1", "TEAGRAM_SQLITE_LOCK_PATH="+alias)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("second-process alias helper failed: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "hard-linked database") {
		t.Fatalf("second-process alias error = %q, want hard-linked database rejection", output)
	}
	var writes int
	if err := h.writer.QueryRowContext(context.Background(), `SELECT count(*) FROM hard_link_test`).Scan(&writes); err != nil {
		t.Fatal(err)
	}
	if writes != 0 {
		t.Fatalf("second-process alias open wrote %d rows, want 0", writes)
	}
}

func TestOpenRejectsWrongKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	h, err := Open(path, testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.writer.ExecContext(context.Background(), `CREATE TABLE marker (value TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.writer.ExecContext(context.Background(), `INSERT INTO marker(value) VALUES ('preserved')`); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	wrong := testKey()
	wrong[0] ^= 0xff
	h, err = Open(path, wrong, Options{})
	if err == nil {
		if closeErr := h.Close(); closeErr != nil {
			t.Errorf("close unexpectedly opened database: %v", closeErr)
		}
		t.Fatal("Open() with wrong key succeeded")
	}
	h, err = Open(path, testKey(), Options{})
	if err != nil {
		t.Fatalf("Open() with original key after wrong-key attempt: %v", err)
	}
	defer closeTestDB(t, h)
	var value string
	if err := h.reader.QueryRowContext(context.Background(), `SELECT value FROM marker`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != "preserved" {
		t.Fatalf("stored value after wrong-key attempt = %q, want preserved", value)
	}
}

func TestOpenSupportsRequiredSQLiteFeaturesAndFullSync(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "store.db"), testKey(), Options{Synchronous: SyncFull})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestDB(t, h)

	var jsonValue int
	if err := h.writer.QueryRowContext(context.Background(), `SELECT value FROM json_each('[1,2,3]') WHERE value = 2`).Scan(&jsonValue); err != nil {
		t.Fatalf("json_each: %v", err)
	}
	if jsonValue != 2 {
		t.Fatalf("json_each returned %d, want 2", jsonValue)
	}
	if _, err := h.writer.ExecContext(context.Background(), `CREATE VIRTUAL TABLE search USING fts5(body)`); err != nil {
		t.Fatalf("FTS5 create: %v", err)
	}
	if _, err := h.writer.ExecContext(context.Background(), `INSERT INTO search(body) VALUES ('hello sqlite')`); err != nil {
		t.Fatalf("FTS5 insert: %v", err)
	}
	var matches int
	if err := h.writer.QueryRowContext(context.Background(), `SELECT count(*) FROM search WHERE search MATCH 'hello'`).Scan(&matches); err != nil {
		t.Fatalf("FTS5 query: %v", err)
	}
	if matches != 1 {
		t.Fatalf("FTS5 matches = %d, want 1", matches)
	}
	if _, err := h.writer.ExecContext(context.Background(), `CREATE TABLE upsert_test (id INTEGER PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	var value string
	if err := h.WriteQueryRowContext(context.Background(), `INSERT INTO upsert_test(id, value) VALUES (1, 'first') ON CONFLICT(id) DO UPDATE SET value = excluded.value RETURNING value`).Scan(&value); err != nil {
		t.Fatalf("UPSERT RETURNING: %v", err)
	}
	if value != "first" {
		t.Fatalf("UPSERT RETURNING value = %q, want first", value)
	}
	if got := pragmaInt(t, h.writer, "synchronous"); got != 2 {
		t.Fatalf("synchronous = %d, want FULL (2)", got)
	}
}

func TestReadPoolUsesDeferredTransactionsWhileWriterIsActive(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "store.db"), testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestDB(t, h)
	if _, err := h.ExecContext(context.Background(), `CREATE TABLE writer_tx_visibility (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ExecContext(context.Background(), `INSERT INTO writer_tx_visibility(id) VALUES (1)`); err != nil {
		t.Fatal(err)
	}

	writerTx, err := h.BeginWriteTx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := writerTx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Errorf("rollback writer transaction: %v", err)
		}
	}()
	if _, err := writerTx.ExecContext(context.Background(), `INSERT INTO writer_tx_visibility(id) VALUES (2)`); err != nil {
		t.Fatalf("write inside active writer transaction: %v", err)
	}

	readerTx, err := h.BeginReadTx(context.Background())
	if err != nil {
		t.Fatalf("read-only transaction blocked by writer: %v", err)
	}
	defer func() {
		if err := readerTx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Errorf("rollback reader transaction: %v", err)
		}
	}()
	var committedRows int
	if err := readerTx.QueryRowContext(context.Background(), `SELECT count(*) FROM writer_tx_visibility`).Scan(&committedRows); err != nil {
		t.Fatal(err)
	}
	if committedRows != 1 {
		t.Fatalf("reader saw %d rows while writer has an uncommitted insert, want 1 committed row", committedRows)
	}
}

func TestConcurrentReadersSeeIntactCommittedRows(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "store.db"), testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestDB(t, h)
	if _, err := h.ExecContext(context.Background(), `CREATE TABLE concurrent_rows (id INTEGER PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	const readerCount = 4
	const rowCount = 250
	stop := make(chan struct{})
	errs := make(chan error, readerCount)
	var readers sync.WaitGroup
	for range readerCount {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := verifyConcurrentRows(h); err != nil {
					errs <- err
					return
				}
			}
		})
	}

	for id := 1; id <= rowCount; id++ {
		if _, err := h.ExecContext(context.Background(), `INSERT INTO concurrent_rows(id, value) VALUES (?, ?)`, id, fmt.Sprintf("row-%04d", id)); err != nil {
			close(stop)
			readers.Wait()
			t.Fatal(err)
		}
	}
	close(stop)
	readers.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	var count int
	if err := h.QueryRowContext(context.Background(), `SELECT count(*) FROM concurrent_rows`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != rowCount {
		t.Fatalf("committed row count = %d, want %d", count, rowCount)
	}
}

func TestMigratorAppliesInVersionOrderOnceAndRejectsChangedHash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	key := testKey()
	migrations := migrationFS(
		migration("000002_second.sql", `INSERT INTO migration_order(value) VALUES ('second');`),
		migration("000001_first.sql", `CREATE TABLE migration_order (value TEXT NOT NULL); INSERT INTO migration_order(value) VALUES ('first');`),
	)
	h, err := openWithMigrations(context.Background(), path, key, Options{}, migrations)
	if err != nil {
		t.Fatal(err)
	}
	var gotHash string
	if err := h.writer.QueryRowContext(context.Background(), `SELECT sha256 FROM _sqlite_migrations WHERE version = '1'`).Scan(&gotHash); err != nil {
		t.Fatal(err)
	}
	wantHash := sha256.Sum256([]byte(`CREATE TABLE migration_order (value TEXT NOT NULL); INSERT INTO migration_order(value) VALUES ('first');`))
	if gotHash != hex.EncodeToString(wantHash[:]) {
		t.Fatalf("stored migration hash = %q, want %x", gotHash, wantHash)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	renamedMigrations := migrationFS(
		migration("2_second_renamed.sql", `INSERT INTO migration_order(value) VALUES ('second');`),
		migration("1_first_renamed.sql", `CREATE TABLE migration_order (value TEXT NOT NULL); INSERT INTO migration_order(value) VALUES ('first');`),
	)
	h, err = openWithMigrations(context.Background(), path, key, Options{}, renamedMigrations)
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	var count int
	if err := h.writer.QueryRowContext(context.Background(), `SELECT count(*) FROM migration_order`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("migration side effect count = %d, want 2", count)
	}
	var first, second string
	if err := h.writer.QueryRowContext(context.Background(), `SELECT value FROM migration_order ORDER BY rowid LIMIT 1`).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if err := h.writer.QueryRowContext(context.Background(), `SELECT value FROM migration_order ORDER BY rowid DESC LIMIT 1`).Scan(&second); err != nil {
		t.Fatal(err)
	}
	if first != "first" || second != "second" {
		t.Fatalf("migration order = %q, %q, want first, second", first, second)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	changed := migrationFS(
		migration("000002_second.sql", `INSERT INTO migration_order(value) VALUES ('second');`),
		migration("000001_first.sql", `CREATE TABLE changed (value TEXT);`),
	)
	_, err = openWithMigrations(context.Background(), path, key, Options{}, changed)
	if err == nil || !strings.Contains(err.Error(), "000001") {
		t.Fatalf("changed applied migration error = %v, want version 000001", err)
	}
}

func TestMigratorRejectsPendingMigrationBeforeAppliedVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	key := testKey()
	applied := migrationFS(migration("000002_second.sql", `CREATE TABLE applied_second (value TEXT); INSERT INTO applied_second VALUES ('second');`))
	h, err := openWithMigrations(context.Background(), path, key, Options{}, applied)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	withOlderPending := migrationFS(
		migration("000001_first.sql", `CREATE TABLE pending_first (value TEXT); INSERT INTO pending_first VALUES ('first');`),
		migration("000002_second.sql", `CREATE TABLE applied_second (value TEXT); INSERT INTO applied_second VALUES ('second');`),
	)
	unexpected, err := openWithMigrations(context.Background(), path, key, Options{}, withOlderPending)
	if err == nil {
		if closeErr := unexpected.Close(); closeErr != nil {
			t.Errorf("close database after applying out-of-order migration: %v", closeErr)
		}
		t.Fatal("pending migration below the highest applied version succeeded")
	}
	if !strings.Contains(err.Error(), "precedes applied migration") {
		t.Fatalf("out-of-order migration error = %v, want pending-version ordering context", err)
	}

	h, err = openWithMigrations(context.Background(), path, key, Options{}, applied)
	if err != nil {
		t.Fatalf("reopen after rejecting out-of-order migration: %v", err)
	}
	var pendingTables int
	if err := h.writer.QueryRowContext(context.Background(), `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'pending_first'`).Scan(&pendingTables); err != nil {
		t.Fatal(err)
	}
	if pendingTables != 0 {
		t.Fatalf("out-of-order migration created %d tables, want 0", pendingTables)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestMigratorRejectsMissingAppliedMigrationFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	key := testKey()
	applied := migrationFS(migration("000001_first.sql", `CREATE TABLE applied_first (value TEXT); INSERT INTO applied_first VALUES ('first');`))
	h, err := openWithMigrations(context.Background(), path, key, Options{}, applied)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	removedFirst := migrationFS(migration("000002_second.sql", `CREATE TABLE pending_second (value TEXT);`))
	unexpected, err := openWithMigrations(context.Background(), path, key, Options{}, removedFirst)
	if err == nil {
		if closeErr := unexpected.Close(); closeErr != nil {
			t.Errorf("close database after ignoring removed migration: %v", closeErr)
		}
		t.Fatal("missing applied migration file was ignored")
	}
	if !strings.Contains(err.Error(), "recorded migration 1 has no embedded file") {
		t.Fatalf("missing migration error = %v, want missing version 1", err)
	}

	h, err = openWithMigrations(context.Background(), path, key, Options{}, applied)
	if err != nil {
		t.Fatalf("reopen after rejecting removed migration: %v", err)
	}
	var pendingTables int
	if err := h.writer.QueryRowContext(context.Background(), `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'pending_second'`).Scan(&pendingTables); err != nil {
		t.Fatal(err)
	}
	if pendingTables != 0 {
		t.Fatalf("missing-migration open created %d pending tables, want 0", pendingTables)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestMigratorRollsBackFailedMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	bad := migrationFS(migration("000001_bad.sql", `CREATE TABLE rolled_back (id INTEGER); SELECT id FROM missing_table;`))
	h, err := openWithMigrations(context.Background(), path, testKey(), Options{}, bad)
	if err == nil {
		if closeErr := h.Close(); closeErr != nil {
			t.Errorf("close database after invalid migration: %v", closeErr)
		}
		t.Fatal("migration with invalid SQL succeeded")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "missing_table") {
		t.Fatalf("migration error = %v, want missing_table context", err)
	}
	if h != nil {
		if closeErr := h.Close(); closeErr != nil {
			t.Errorf("close database after failed migration: %v", closeErr)
		}
	}
	good := migrationFS(migration("000001_bad.sql", `CREATE TABLE rolled_back (id INTEGER);`))
	h, err = openWithMigrations(context.Background(), path, testKey(), Options{}, good)
	if err != nil {
		t.Fatalf("retry after failed migration: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
}

type migrationFile struct {
	name string
	body string
}

func migration(name, body string) migrationFile {
	return migrationFile{name: name, body: body}
}

func migrationFS(files ...migrationFile) fs.FS {
	mapped := make(fstest.MapFS, len(files))
	for _, file := range files {
		mapped[file.name] = &fstest.MapFile{Data: []byte(file.body)}
	}
	return mapped
}

func pragmaString(t *testing.T, db *sql.DB, name string) string {
	t.Helper()
	var value string
	if err := db.QueryRowContext(context.Background(), "PRAGMA "+name).Scan(&value); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return value
}

func pragmaInt(t *testing.T, db *sql.DB, name string) int {
	t.Helper()
	var value int
	if err := db.QueryRowContext(context.Background(), "PRAGMA "+name).Scan(&value); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return value
}

func pragmaIntOptional(t *testing.T, db *sql.DB, name string) (int, bool) {
	t.Helper()
	var value int
	err := db.QueryRowContext(context.Background(), "PRAGMA "+name).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false
	}
	if err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return value, true
}

func closeTestDB(t *testing.T, h *DB) {
	t.Helper()
	if err := h.Close(); err != nil {
		t.Errorf("Close(): %v", err)
	}
}

func verifyConcurrentRows(db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) (resultErr error) {
	rows, err := db.QueryContext(context.Background(), `SELECT id, value FROM concurrent_rows ORDER BY id`)
	if err != nil {
		return err
	}
	defer func() {
		resultErr = errors.Join(resultErr, rows.Close())
	}()
	for expectedID := 1; rows.Next(); expectedID++ {
		var id int
		var value string
		if err := rows.Scan(&id, &value); err != nil {
			return err
		}
		if id != expectedID || value != fmt.Sprintf("row-%04d", id) {
			return fmt.Errorf("reader saw id=%d value=%q, expected id=%d", id, value, expectedID)
		}
	}
	return rows.Err()
}

func rollbackTestTx(t *testing.T, tx *sql.Tx) {
	t.Helper()
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		t.Errorf("rollback transaction: %v", err)
	}
}

func assertNoPlaintextMarker(t *testing.T, dir, marker string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		contents, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(contents), marker) {
			t.Fatalf("database file %q contains plaintext marker", entry.Name())
		}
	}
}
