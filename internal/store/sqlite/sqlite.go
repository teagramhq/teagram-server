// Package sqlite opens the encrypted SQLite database used by the local store.
package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	sqlite3 "github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
	"github.com/ncruces/go-sqlite3/ext/fts5"
	_ "github.com/ncruces/go-sqlite3/vfs/adiantum"
)

const (
	pageKeySize             = 32
	readConnections         = 4
	cacheSizeKiB            = 2048
	busyTimeout             = 5 * time.Second
	storeFormat             = "teagram-sqlite-v1"
	storeMetadataTable      = "_sqlite_store_meta"
	migrationMetadataTable  = "_sqlite_migrations"
	defaultSynchronousValue = "NORMAL"
)

//go:embed migrations_sqlite
var embeddedMigrations embed.FS

// SyncMode controls SQLite's synchronous pragma.
type SyncMode uint8

const (
	// SyncNormal is the default and may lose the latest committed transactions on power loss.
	SyncNormal SyncMode = iota
	// SyncFull asks SQLite to sync the database file after each commit.
	SyncFull
)

// Options contains SQLite settings that may vary by deployment.
type Options struct {
	Synchronous SyncMode
}

// DB owns the single writer and read-only connection pools for one database file.
type DB struct {
	writer *sql.DB
	reader *sql.DB

	lockFile  *os.File
	closeOnce sync.Once
	closeErr  error
}

// Open opens the encrypted database, verifies its format, and applies embedded migrations.
func Open(path string, key []byte, opts Options) (*DB, error) {
	migrations, err := fs.Sub(embeddedMigrations, "migrations_sqlite")
	if err != nil {
		return nil, fmt.Errorf("sqlite: locate embedded migrations: %w", err)
	}
	return openWithMigrations(context.Background(), path, key, opts, migrations)
}

// Close closes both pools and returns any errors encountered.
func (db *DB) Close() error {
	if db == nil {
		return nil
	}
	db.closeOnce.Do(func() {
		var readerErr, writerErr error
		if db.reader != nil {
			readerErr = db.reader.Close()
		}
		if db.writer != nil {
			writerErr = db.writer.Close()
		}
		db.closeErr = errors.Join(readerErr, writerErr, releaseDatabaseLock(db.lockFile))
		db.lockFile = nil
	})
	return db.closeErr
}

// ExecContext executes a statement through the single writer connection.
func (db *DB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return db.writer.ExecContext(ctx, query, args...)
}

// QueryContext executes a read query through the read-only connection pool.
func (db *DB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return db.reader.QueryContext(ctx, query, args...)
}

// QueryRowContext executes a single-row read query through the read-only connection pool.
func (db *DB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return db.reader.QueryRowContext(ctx, query, args...)
}

// WriteQueryContext executes a writer query that returns rows, such as a RETURNING statement.
func (db *DB) WriteQueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return db.writer.QueryContext(ctx, query, args...)
}

// WriteQueryRowContext executes a writer query that returns one row, such as a RETURNING statement.
func (db *DB) WriteQueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return db.writer.QueryRowContext(ctx, query, args...)
}

// BeginWriteTx starts a transaction on the single writer connection.
func (db *DB) BeginWriteTx(ctx context.Context) (*sql.Tx, error) {
	return db.writer.BeginTx(ctx, nil)
}

// BeginReadTx starts a transaction on the read-only connection pool.
func (db *DB) BeginReadTx(ctx context.Context) (*sql.Tx, error) {
	return db.reader.BeginTx(ctx, nil)
}

func openWithMigrations(ctx context.Context, path string, key []byte, opts Options, migrations fs.FS) (result *DB, resultErr error) {
	if len(key) == 0 {
		return nil, errors.New("sqlite: encryption key is required")
	}
	if len(key) != pageKeySize {
		return nil, fmt.Errorf("sqlite: encryption key must be exactly %d bytes (got %d)", pageKeySize, len(key))
	}
	if strings.TrimSpace(path) == "" || path == ":memory:" || strings.HasPrefix(path, "file:") {
		return nil, errors.New("sqlite: database path must be a filesystem path")
	}
	synchronous, err := synchronousPragma(opts.Synchronous)
	if err != nil {
		return nil, err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("sqlite: resolve database path: %w", err)
	}
	if err := rejectHardLinkedDatabase(path); err != nil {
		return nil, err
	}
	path, err = canonicalDatabasePath(path)
	if err != nil {
		return nil, fmt.Errorf("sqlite: resolve database path: %w", err)
	}
	lockFile, err := acquireDatabaseLock(path)
	if err != nil {
		return nil, err
	}
	keepLock := false
	defer func() {
		if !keepLock {
			resultErr = errors.Join(resultErr, releaseDatabaseLock(lockFile))
		}
	}()
	newDatabase, err := isNewDatabase(path)
	if err != nil {
		return nil, fmt.Errorf("sqlite: inspect database path: %w", err)
	}
	pageKey := append([]byte(nil), key...)

	writer, err := openPool(path, pageKey, "rwc", true, synchronous)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open encrypted writer: %w", err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)
	if err := writer.PingContext(ctx); err != nil {
		return nil, closeWriterOnError(writer, fmt.Errorf("sqlite: initialize encrypted writer: %w", err))
	}
	if err := verifyDatabaseFormat(ctx, writer, newDatabase); err != nil {
		return nil, closeWriterOnError(writer, err)
	}
	if err := migrate(ctx, writer, migrations); err != nil {
		return nil, closeWriterOnError(writer, err)
	}

	reader, err := openPool(path, pageKey, "ro", false, synchronous)
	if err != nil {
		return nil, closeWriterOnError(writer, fmt.Errorf("sqlite: open encrypted reader: %w", err))
	}
	reader.SetMaxOpenConns(readConnections)
	reader.SetMaxIdleConns(readConnections)
	if err := reader.PingContext(ctx); err != nil {
		readerErr := reader.Close()
		return nil, closeWriterOnError(writer, errors.Join(fmt.Errorf("sqlite: initialize encrypted reader: %w", err), readerErr))
	}

	keepLock = true
	return &DB{writer: writer, reader: reader, lockFile: lockFile}, nil
}

func canonicalDatabasePath(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	parent, parentErr := filepath.EvalSymlinks(filepath.Dir(path))
	if parentErr == nil {
		return filepath.Join(parent, filepath.Base(path)), nil
	}
	if !errors.Is(parentErr, os.ErrNotExist) {
		return "", parentErr
	}
	return filepath.Clean(path), nil
}

func rejectHardLinkedDatabase(path string) error {
	// The path is an explicit caller-supplied database location.
	//nolint:gosec // The API intentionally inspects the caller's local database path.
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("sqlite: inspect database hard links: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("sqlite: cannot inspect database hard links on this filesystem")
	}
	if stat.Nlink > 1 {
		return fmt.Errorf("sqlite: hard-linked database files are not supported: %q has %d links", path, stat.Nlink)
	}
	return nil
}

func acquireDatabaseLock(path string) (*os.File, error) {
	lockPath := path + ".lock"
	// The path is an explicit caller-supplied database location.
	//nolint:gosec // The API intentionally opens the caller's local database path.
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open database lock: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			var content [128]byte
			count, readErr := file.ReadAt(content[:], 0)
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				return nil, errors.Join(fmt.Errorf("sqlite: read database lock owner: %w", readErr), file.Close())
			}
			holder := strings.TrimSpace(string(content[:count]))
			if holder == "" {
				holder = "an unknown process"
			} else {
				holder = "pid " + holder
			}
			return nil, errors.Join(fmt.Errorf("sqlite: database is already open by %s", holder), file.Close())
		}
		return nil, errors.Join(fmt.Errorf("sqlite: lock database: %w", err), file.Close())
	}
	if err := file.Truncate(0); err != nil {
		return nil, errors.Join(fmt.Errorf("sqlite: write database lock owner: %w", err), releaseDatabaseLock(file))
	}
	owner := []byte(fmt.Sprintf("%d\n", os.Getpid()))
	if written, err := file.WriteAt(owner, 0); err != nil {
		return nil, errors.Join(fmt.Errorf("sqlite: write database lock owner: %w", err), releaseDatabaseLock(file))
	} else if written != len(owner) {
		return nil, errors.Join(fmt.Errorf("sqlite: write database lock owner: %w", io.ErrShortWrite), releaseDatabaseLock(file))
	}
	if err := file.Sync(); err != nil {
		return nil, errors.Join(fmt.Errorf("sqlite: sync database lock owner: %w", err), releaseDatabaseLock(file))
	}
	return file, nil
}

func releaseDatabaseLock(file *os.File) error {
	if file == nil {
		return nil
	}
	unlockErr := syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	closeErr := file.Close()
	return errors.Join(unlockErr, closeErr)
}

func openPool(path string, key []byte, mode string, writer bool, synchronous string) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: path}
	query := u.Query()
	query.Set("mode", mode)
	query.Set("vfs", "adiantum")
	u.RawQuery = query.Encode()
	keyHex := hex.EncodeToString(key)

	db, err := driver.Open(u.String(), func(conn *sqlite3.Conn) error {
		if err := conn.Exec("PRAGMA hexkey='" + keyHex + "';"); err != nil {
			return fmt.Errorf("set Adiantum page key: %w", err)
		}
		if err := conn.Exec(fmt.Sprintf("PRAGMA busy_timeout=%d;", busyTimeout.Milliseconds())); err != nil {
			return fmt.Errorf("set busy timeout: %w", err)
		}
		if writer {
			if err := conn.Exec("PRAGMA journal_mode=WAL;"); err != nil {
				return fmt.Errorf("enable WAL: %w", err)
			}
		}
		if err := conn.Exec(fmt.Sprintf("PRAGMA synchronous=%s; PRAGMA temp_store=MEMORY; PRAGMA cache_size=-%d; PRAGMA mmap_size=0;", synchronous, cacheSizeKiB)); err != nil {
			return fmt.Errorf("configure SQLite connection: %w", err)
		}
		if err := fts5.Register(conn); err != nil {
			return fmt.Errorf("register FTS5: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return db, nil
}

func synchronousPragma(mode SyncMode) (string, error) {
	switch mode {
	case SyncNormal:
		return defaultSynchronousValue, nil
	case SyncFull:
		return "FULL", nil
	default:
		return "", fmt.Errorf("sqlite: unsupported synchronous mode %d", mode)
	}
}

func isNewDatabase(path string) (bool, error) {
	// The path is an explicit caller-supplied database location.
	//nolint:gosec // The API intentionally inspects the caller's local database path.
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if info.IsDir() {
		return false, fmt.Errorf("%q is a directory", path)
	}
	return info.Size() == 0, nil
}

func verifyDatabaseFormat(ctx context.Context, db *sql.DB, newDatabase bool) error {
	if newDatabase {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("sqlite: begin encrypted database initialization: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %s (id INTEGER PRIMARY KEY CHECK (id = 1), format TEXT NOT NULL)`, storeMetadataTable)); err != nil {
			return rollback(tx, fmt.Errorf("sqlite: create encrypted database marker: %w", err))
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s(id, format) VALUES (1, ?)`, storeMetadataTable), storeFormat); err != nil {
			return rollback(tx, fmt.Errorf("sqlite: write encrypted database marker: %w", err))
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("sqlite: commit encrypted database initialization: %w", err)
		}
		return nil
	}

	var format string
	if err := db.QueryRowContext(ctx, fmt.Sprintf(`SELECT format FROM %s WHERE id = 1`, storeMetadataTable)).Scan(&format); err != nil {
		return fmt.Errorf("sqlite: database format marker is missing or unreadable; wrong key or uninitialized database: %w", err)
	}
	if format != storeFormat {
		return fmt.Errorf("sqlite: unsupported database format %q", format)
	}
	return nil
}

func closeWriterOnError(writer *sql.DB, cause error) error {
	return errors.Join(cause, writer.Close())
}

func rollback(tx *sql.Tx, cause error) error {
	return errors.Join(cause, tx.Rollback())
}
