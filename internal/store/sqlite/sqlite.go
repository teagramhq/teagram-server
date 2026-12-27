// Package sqlite opens the encrypted SQLite database used by the local store.
package sqlite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"math/big"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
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
	// WriteBatchDelay sets how long SQLite waits to coalesce writer commits. Zero uses the default.
	WriteBatchDelay time.Duration
}

// DB owns the single writer and read-only connection pools for one database file.
type DB struct {
	writer           *sql.DB
	reader           *sql.DB
	writerGroup      *groupedWrite
	serverAdminGuard bool
	writeBatchDelay  time.Duration

	lockFile       *os.File
	closeOnce      sync.Once
	closeErr       error
	lifecycleMu    sync.Mutex
	lifecycleCond  *sync.Cond
	lifecycleErr   error
	activeResource int
	closing        bool
}

var errDBClosing = errors.New("sqlite: database is closed or closing")

var sqliteURLPattern = regexp.MustCompile(`(?i)(^|[^[:alnum:]_@])(([[:alpha:]][[:alnum:]+.-]*://|www\.)[^\s]+|[[:alnum:]-]+\.[[:alpha:]]{2,}(:[0-9]{1,5})?(/[[:graph:]]*)?)`)
var errServerAdministrationElectionOpen = errors.New("server administrator election is open")

// Rows wraps sql.Rows so Close can keep the process lock until the connection returns to its pool.
type Rows struct {
	rows              *sql.Rows
	closeProxy        func(error) error
	queryContext      context.Context
	snapshotRowsErr   bool
	release           func()
	recordError       func(error)
	finishTransaction func(error) error
	contextMu         sync.Mutex
	errMu             sync.Mutex
	stopContext       func() bool
	closeOnce         sync.Once
	closeErr          error
	rowsErr           error
	transactionErr    error
	finished          bool
}

// Row is the single-row read result returned by DB and Tx query methods.
type Row struct {
	rows *Rows
	err  error
}

// Tx wraps a writer or reader transaction and tracks its lifetime for DB.Close.
type Tx struct {
	backend                    txBackend
	conn                       *sql.Conn
	ctx                        context.Context
	release                    func()
	recordError                func(error)
	transactionStartedAtMicros int64
	contextMu                  sync.Mutex // protects stopContext and serializes terminal transaction calls.
	stopContext                func() bool
	releaseOnce                sync.Once
}

type txBackend interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*Rows, error)
	Commit(context.Context, context.Context, func()) error
	Rollback() error
	OnFinish(func()) bool
	IsWriteTransaction() bool
}

type sqlTxBackend struct {
	tx               *sql.Tx
	writer           bool
	serverAdminGuard bool
	recordError      func(error)
}

func (backend *sqlTxBackend) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return backend.tx.ExecContext(ctx, query, args...)
}

func (backend *sqlTxBackend) QueryContext(ctx context.Context, query string, args ...any) (*Rows, error) {
	rows, err := backend.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		result := &Rows{rows: rows, queryContext: ctx, snapshotRowsErr: backend.writer, recordError: backend.recordError}
		return nil, errors.Join(err, result.Close())
	}
	return &Rows{rows: rows, queryContext: ctx, snapshotRowsErr: backend.writer, recordError: backend.recordError}, nil
}

func (backend *sqlTxBackend) Commit(_ context.Context, txCtx context.Context, hook func()) error {
	if backend.serverAdminGuard {
		if err := validateServerAdministrationGuard(context.WithoutCancel(txCtx), backend.tx); err != nil {
			return errors.Join(err, backend.tx.Rollback())
		}
	}
	err := backend.tx.Commit()
	if err == nil && hook != nil {
		hook()
	}
	return err
}

func (backend *sqlTxBackend) Rollback() error { return backend.tx.Rollback() }

func (*sqlTxBackend) OnFinish(func()) bool             { return false }
func (backend *sqlTxBackend) IsWriteTransaction() bool { return backend.writer }

type groupedTxBackend struct{ tx *groupedTx }

func (backend groupedTxBackend) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return backend.tx.exec(ctx, query, args...)
}

func (backend groupedTxBackend) QueryContext(ctx context.Context, query string, args ...any) (*Rows, error) {
	return backend.tx.query(ctx, query, args...)
}

func (backend groupedTxBackend) Commit(ctx, _ context.Context, hook func()) error {
	return backend.tx.commit(ctx, hook)
}

func (backend groupedTxBackend) Rollback() error           { return backend.tx.rollback() }
func (backend groupedTxBackend) OnFinish(hook func()) bool { return backend.tx.onFinish(hook) }
func (groupedTxBackend) IsWriteTransaction() bool          { return true }

// IsSQLiteWriteTransaction marks transactions that hold a writer slot so
// session locks can reject acquisition after entering the serialized writer.
func (tx *Tx) IsSQLiteWriteTransaction() bool {
	return tx != nil && tx.backend != nil && tx.backend.IsWriteTransaction()
}

// OnFinish registers a hook for the end of this caller's savepoint lifecycle.
// The grouped writer invokes it only after that caller can no longer affect the
// batch; ordinary transactions have no deferred finish point.
func (tx *Tx) OnFinish(hook func()) bool {
	return tx != nil && tx.backend != nil && tx.backend.OnFinish(hook)
}

// Open opens the encrypted database, verifies its format, and applies embedded migrations.
func Open(path string, key []byte, opts Options) (*DB, error) {
	migrations, err := fs.Sub(embeddedMigrations, "migrations_sqlite")
	if err != nil {
		return nil, fmt.Errorf("sqlite: locate embedded migrations: %w", err)
	}
	db, err := openWithMigrations(context.Background(), path, key, opts, migrations)
	if err != nil {
		return nil, err
	}
	if err := initializeChannelDialogTTLPrefixes(context.Background(), db); err != nil {
		return nil, errors.Join(fmt.Errorf("sqlite: initialize channel dialog TTL prefixes before serving: %w", err), db.Close())
	}
	return db, nil
}

const channelDialogTTLPrefixInitializationBatchSize = 1000

// initializeChannelDialogTTLPrefixes completes the per-channel preview index
// rebuilds left pending by the migration before the database can serve dialogs.
// Each state transition commits its trigger-backed rebuild separately, while
// the bounded keyset batch caps the amount of channel state held in memory.
func initializeChannelDialogTTLPrefixes(ctx context.Context, db *DB) error {
	for {
		rows, err := db.QueryContext(ctx, `
			SELECT dialog_state.channel_id
			FROM channel_post_dialog_ttl_state AS dialog_state
			JOIN channel_post_summary_state AS summary_state
			  ON summary_state.channel_id = dialog_state.channel_id
			JOIN channels AS channel ON channel.id = dialog_state.channel_id
			WHERE dialog_state.ready = 0
			  AND summary_state.version = 1
			  AND summary_state.ready = 1
			  AND channel.deleted_at IS NULL
			ORDER BY dialog_state.channel_id
			LIMIT ?1
		`, channelDialogTTLPrefixInitializationBatchSize)
		if err != nil {
			return fmt.Errorf("list ready channels with pending dialog TTL prefixes: %w", err)
		}
		channelIDs := make([]int64, 0, channelDialogTTLPrefixInitializationBatchSize)
		for rows.Next() {
			var channelID int64
			if err := rows.Scan(&channelID); err != nil {
				return errors.Join(fmt.Errorf("scan channel with pending dialog TTL prefixes: %w", err), rows.Close())
			}
			channelIDs = append(channelIDs, channelID)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("read channels with pending dialog TTL prefixes: %w", err)
		}
		if len(channelIDs) == 0 {
			return nil
		}
		for _, channelID := range channelIDs {
			if _, err := db.ExecContext(ctx, `
				UPDATE channel_post_dialog_ttl_state
				SET ready = 1
				WHERE channel_id = ?1 AND ready = 0
			`, channelID); err != nil {
				return fmt.Errorf("rebuild dialog TTL prefixes for channel %d: %w", channelID, err)
			}
		}
	}
}

// Close waits for active rows and transactions to finish, then closes both pools and releases the process lock.
func (db *DB) Close() error {
	if db == nil {
		return nil
	}
	db.closeOnce.Do(func() {
		db.lifecycleMu.Lock()
		db.closing = true
		for db.activeResource > 0 {
			if db.lifecycleCond == nil {
				db.lifecycleCond = sync.NewCond(&db.lifecycleMu)
			}
			db.lifecycleCond.Wait()
		}
		db.lifecycleMu.Unlock()
		if db.writerGroup != nil {
			db.writerGroup.close()
		}
		db.lifecycleMu.Lock()
		lifecycleErr := db.lifecycleErr
		db.lifecycleMu.Unlock()

		var readerErr, writerErr error
		if db.reader != nil {
			readerErr = db.reader.Close()
		}
		if db.writer != nil {
			writerErr = db.writer.Close()
		}
		db.closeErr = errors.Join(lifecycleErr, readerErr, writerErr, releaseDatabaseLock(db.lockFile))
		db.lockFile = nil
	})
	return db.closeErr
}

// ExecContext executes a statement through the single writer connection.
func (db *DB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if db.writerGroup != nil {
		tx, err := db.BeginWriteTx(ctx)
		if err != nil {
			return nil, err
		}
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return nil, errors.Join(err, tx.Rollback())
		}
		if err := commitOrRollbackOnOpenRows(tx); err != nil {
			return nil, err
		}
		return result, nil
	}
	if db != nil && db.serverAdminGuard {
		tx, err := db.BeginWriteTx(ctx)
		if err != nil {
			return nil, err
		}
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return nil, errors.Join(err, tx.Rollback())
		}
		if err := commitOrRollbackOnOpenRows(tx); err != nil {
			return nil, err
		}
		return result, nil
	}
	if !db.acquireResource() {
		return nil, errDBClosing
	}
	defer db.releaseResource()
	converted, err := sqliteArgs(args)
	if err != nil {
		return nil, err
	}
	return db.writer.ExecContext(ctx, query, converted...)
}

// QueryContext executes a read query through the read-only connection pool.
func (db *DB) QueryContext(ctx context.Context, query string, args ...any) (*Rows, error) {
	return db.queryContext(ctx, db.reader, query, args...)
}

// QueryRowContext executes a single-row read query through the read-only connection pool.
func (db *DB) QueryRowContext(ctx context.Context, query string, args ...any) *Row {
	return queryRow(db.QueryContext(ctx, query, args...))
}

// WriteQueryContext executes a writer query that returns rows, such as a RETURNING statement.
func (db *DB) WriteQueryContext(ctx context.Context, query string, args ...any) (*Rows, error) {
	if db.writerGroup != nil {
		tx, err := db.BeginWriteTx(ctx)
		if err != nil {
			return nil, err
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, errors.Join(err, tx.Rollback())
		}
		rows.finishTransaction = func(queryErr error) error {
			if queryErr != nil {
				rollbackErr := tx.Rollback()
				if errors.Is(rollbackErr, sql.ErrTxDone) {
					rollbackErr = nil
				}
				return errors.Join(queryErr, rollbackErr)
			}
			return commitOrRollbackOnOpenRows(tx)
		}
		return rows, nil
	}
	if db != nil && db.serverAdminGuard {
		tx, err := db.BeginWriteTx(ctx)
		if err != nil {
			return nil, err
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, errors.Join(err, tx.Rollback())
		}
		rows.finishTransaction = func(queryErr error) error {
			if queryErr != nil {
				rollbackErr := tx.Rollback()
				if errors.Is(rollbackErr, sql.ErrTxDone) {
					rollbackErr = nil
				}
				return errors.Join(queryErr, rollbackErr)
			}
			return commitOrRollbackOnOpenRows(tx)
		}
		return rows, nil
	}
	return db.queryContext(ctx, db.writer, query, args...)
}

// WriteQueryRowContext executes a writer query that returns one row, such as a RETURNING statement.
func (db *DB) WriteQueryRowContext(ctx context.Context, query string, args ...any) *Row {
	return queryRow(db.WriteQueryContext(ctx, query, args...))
}

// BeginWriteTx starts a transaction on the single writer connection.
func (db *DB) BeginWriteTx(ctx context.Context) (*Tx, error) {
	if db.writerGroup != nil {
		if !db.acquireResource() {
			return nil, errDBClosing
		}
		groupTx, err := db.writerGroup.begin(ctx)
		if err != nil {
			db.releaseResource()
			return nil, err
		}
		result := &Tx{
			ctx: ctx, backend: groupedTxBackend{tx: groupTx}, release: db.releaseResource,
			recordError:                db.recordResourceError,
			transactionStartedAtMicros: time.Now().UTC().UnixMicro(),
		}
		result.contextMu.Lock()
		result.stopContext = context.AfterFunc(ctx, result.rollbackFromContext)
		result.contextMu.Unlock()
		return result, nil
	}
	return db.beginTx(ctx, db.writer)
}

// WithWriteTx runs one caller's writes inside a savepoint in the batched
// writer. A closure must use the context it is given for DB write calls;
// nested writes with that context return ErrNestedWrite. A write using a
// captured outer context is a caller bug outside this guarantee; use tx instead.
func (db *DB) WithWriteTx(ctx context.Context, fn func(context.Context, *Tx) error) error {
	if fn == nil {
		return errors.New("sqlite: write closure is nil")
	}
	if ctx == nil {
		return errors.New("sqlite: write context is nil")
	}
	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		return err
	}
	writeCtx := ctx
	var scope *writeContextScope
	if db.writerGroup != nil {
		scope = &writeContextScope{}
		scope.active.Store(true)
		writeCtx = context.WithValue(ctx, writeContextKey{}, scope)
	}
	var closureErr error
	if scope == nil {
		closureErr = fn(writeCtx, tx)
	} else {
		func() {
			defer scope.active.Store(false)
			closureErr = fn(writeCtx, tx)
		}()
	}
	if closureErr != nil {
		rollbackErr := tx.Rollback()
		return errors.Join(closureErr, rollbackErr)
	}
	return commitOrRollbackOnOpenRows(tx)
}

func commitOrRollbackOnOpenRows(tx *Tx) error {
	err := tx.Commit()
	if !errors.Is(err, ErrRowsOpen) {
		return err
	}
	return errors.Join(err, tx.Rollback())
}

// BeginReadTx starts a transaction on the read-only connection pool.
func (db *DB) BeginReadTx(ctx context.Context) (*Tx, error) {
	return db.beginTx(ctx, db.reader)
}

func (db *DB) queryContext(ctx context.Context, pool *sql.DB, query string, args ...any) (*Rows, error) {
	if !db.acquireResource() {
		return nil, errDBClosing
	}
	converted, err := sqliteArgs(args)
	if err != nil {
		db.releaseResource()
		return nil, err
	}
	rows, err := pool.QueryContext(ctx, query, converted...)
	if err != nil {
		db.releaseResource()
		return nil, err
	}
	result := &Rows{
		rows: rows, queryContext: ctx, snapshotRowsErr: pool == db.writer,
		release: db.releaseResource, recordError: db.recordResourceError,
	}
	if err := rows.Err(); err != nil {
		closeErr := result.Close()
		return nil, errors.Join(err, closeErr)
	}
	result.contextMu.Lock()
	result.stopContext = context.AfterFunc(ctx, func() {
		result.finishWithContextError(ctx.Err())
	})
	result.contextMu.Unlock()
	return result, nil
}

func (db *DB) beginTx(ctx context.Context, pool *sql.DB) (*Tx, error) {
	if !db.acquireResource() {
		return nil, errDBClosing
	}
	conn, err := pool.Conn(ctx)
	if err != nil {
		db.releaseResource()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		closeErr := conn.Close()
		db.releaseResource()
		return nil, errors.Join(err, closeErr)
	}
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		closeErr := conn.Close()
		db.releaseResource()
		return nil, errors.Join(err, closeErr)
	}
	result := &Tx{
		backend: &sqlTxBackend{
			tx: tx, writer: pool == db.writer,
			serverAdminGuard: pool == db.writer && db.serverAdminGuard,
			recordError:      db.recordResourceError,
		},
		conn: conn, ctx: ctx, release: db.releaseResource, recordError: db.recordResourceError,
	}
	result.transactionStartedAtMicros = time.Now().UTC().UnixMicro()
	result.contextMu.Lock()
	result.stopContext = context.AfterFunc(ctx, result.rollbackFromContext)
	result.contextMu.Unlock()
	return result, nil
}

func (db *DB) acquireResource() bool {
	if db == nil {
		return false
	}
	db.lifecycleMu.Lock()
	defer db.lifecycleMu.Unlock()
	if db.closing || db.writer == nil || db.reader == nil {
		return false
	}
	db.activeResource++
	return true
}

func (db *DB) releaseResource() {
	db.lifecycleMu.Lock()
	db.activeResource--
	if db.activeResource == 0 && db.lifecycleCond != nil {
		db.lifecycleCond.Broadcast()
	}
	db.lifecycleMu.Unlock()
}

func (db *DB) recordResourceError(err error) {
	if err == nil || errors.Is(err, sql.ErrTxDone) {
		return
	}
	db.lifecycleMu.Lock()
	db.lifecycleErr = errors.Join(db.lifecycleErr, err)
	db.lifecycleMu.Unlock()
}

func queryRow(rows *Rows, err error) *Row {
	if err != nil {
		return &Row{err: err}
	}
	return &Row{rows: rows}
}

// Next advances to the next row and releases its connection at end of results.
func (rows *Rows) Next() bool {
	if rows == nil || rows.rows == nil {
		return false
	}
	if rows.rows.Next() {
		return true
	}
	rows.finishAfterIteration()
	return false
}

// NextResultSet advances to the next result set and releases its connection when exhausted.
func (rows *Rows) NextResultSet() bool {
	if rows == nil || rows.rows == nil {
		return false
	}
	if rows.rows.NextResultSet() {
		return true
	}
	rows.finishAfterIteration()
	return false
}

// Scan copies the current row's columns into dest.
func (rows *Rows) Scan(dest ...any) error {
	if rows == nil || rows.rows == nil {
		return sql.ErrNoRows
	}
	converted := make([]any, len(dest))
	timestamps := make(map[int]timestampScanTarget)
	for i, target := range dest {
		switch value := target.(type) {
		case *[]string:
			converted[i] = &jsonSliceScanner[string]{target: value, elementType: "string"}
		case *[]int64:
			converted[i] = &jsonSliceScanner[int64]{target: value, elementType: "int64"}
		case *[]int32:
			converted[i] = &jsonSliceScanner[int32]{target: value, elementType: "int32"}
		case *time.Time:
			scan := &unixMicroScanner{}
			converted[i] = scan
			timestamps[i] = timestampScanTarget{scanner: scan, timeValue: value}
		case *pgtype.Timestamptz:
			scan := &unixMicroScanner{}
			converted[i] = scan
			timestamps[i] = timestampScanTarget{scanner: scan, timestamptz: value}
		case *sql.NullTime:
			scan := &unixMicroScanner{}
			converted[i] = scan
			timestamps[i] = timestampScanTarget{scanner: scan, nullableTime: value}
		case **time.Time:
			scan := &unixMicroScanner{}
			converted[i] = scan
			timestamps[i] = timestampScanTarget{scanner: scan, timePointer: value}
		default:
			converted[i] = target
		}
	}
	if err := rows.rows.Scan(converted...); err != nil {
		return err
	}
	for _, target := range timestamps {
		if target.scanner == nil {
			continue
		}
		if target.timeValue != nil {
			if !target.scanner.valid {
				return errors.New("sqlite: cannot scan NULL timestamp into time.Time")
			}
			*target.timeValue = time.UnixMicro(target.scanner.value).UTC()
		}
		if target.nullableTime != nil {
			target.nullableTime.Valid = target.scanner.valid
			if target.scanner.valid {
				target.nullableTime.Time = time.UnixMicro(target.scanner.value).UTC()
			} else {
				target.nullableTime.Time = time.Time{}
			}
		}
		if target.timePointer != nil {
			if target.scanner.valid {
				value := time.UnixMicro(target.scanner.value).UTC()
				*target.timePointer = &value
			} else {
				*target.timePointer = nil
			}
		}
		if target.timestamptz != nil {
			if !target.scanner.valid {
				*target.timestamptz = pgtype.Timestamptz{}
				continue
			}
			switch target.scanner.value {
			case math.MaxInt64:
				*target.timestamptz = pgtype.Timestamptz{InfinityModifier: pgtype.Infinity, Valid: true}
			case math.MinInt64:
				*target.timestamptz = pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true}
			default:
				*target.timestamptz = pgtype.Timestamptz{
					Time: time.UnixMicro(target.scanner.value).UTC(), InfinityModifier: pgtype.Finite, Valid: true,
				}
			}
		}
	}
	return nil
}

// Err returns the error, if any, encountered during iteration.
func (rows *Rows) Err() error {
	if rows == nil || rows.rows == nil {
		return nil
	}
	rows.errMu.Lock()
	if rows.finished {
		err := errors.Join(rows.rowsErr, rows.transactionErr)
		rows.errMu.Unlock()
		return err
	}
	transactionErr := rows.transactionErr
	rows.errMu.Unlock()
	queryErr := error(nil)
	if rows.queryContext != nil {
		queryErr = rows.queryContext.Err()
	}
	return errors.Join(joinRowsError(rows.rows.Err(), queryErr), transactionErr)
}

// Close closes the result set and releases its connection.
func (rows *Rows) Close() error {
	if rows == nil || rows.rows == nil {
		return nil
	}
	rows.finish()
	rows.errMu.Lock()
	err := errors.Join(rows.closeErr, rows.transactionErr)
	rows.errMu.Unlock()
	return err
}

func (rows *Rows) finish() {
	rows.finishWithErrors(nil, nil)
}

func (rows *Rows) finishWithContextError(contextErr error) {
	rows.finishWithErrors(nil, contextErr)
}

func (rows *Rows) finishAfterIteration() {
	if rows == nil || rows.rows == nil {
		return
	}
	rows.finishWithErrors(rows.rows.Err(), nil)
}

func (rows *Rows) finishWithErrors(iterationErr, contextErr error) {
	if rows == nil || rows.rows == nil {
		return
	}
	rows.errMu.Lock()
	if rows.finished {
		rows.rowsErr = joinRowsError(rows.rowsErr, iterationErr)
		rows.errMu.Unlock()
		return
	}
	rows.rowsErr = joinRowsError(rows.rowsErr, iterationErr)
	rows.rowsErr = joinRowsError(rows.rowsErr, contextErr)
	rows.errMu.Unlock()
	rows.closeOnce.Do(func() {
		rows.contextMu.Lock()
		stopContext := rows.stopContext
		rows.stopContext = nil
		rows.contextMu.Unlock()
		if stopContext != nil {
			stopContext()
		}
		if contextErr == nil && rows.queryContext != nil {
			contextErr = rows.queryContext.Err()
		}
		if contextErr != nil {
			rows.errMu.Lock()
			rows.rowsErr = joinRowsError(rows.rowsErr, contextErr)
			rows.errMu.Unlock()
		}
		if rows.snapshotRowsErr && iterationErr == nil && contextErr == nil {
			rows.errMu.Lock()
			rows.rowsErr = joinRowsError(rows.rowsErr, rows.rows.Err())
			rows.errMu.Unlock()
		}
		var closeErr error
		if rows.closeProxy != nil {
			rows.errMu.Lock()
			rowsErr := rows.rowsErr
			rows.errMu.Unlock()
			closeErr = rows.closeProxy(rowsErr)
		} else {
			closeErr = rows.rows.Close()
		}
		rows.errMu.Lock()
		rows.closeErr = closeErr
		rows.errMu.Unlock()
		if rows.recordError != nil {
			rows.recordError(closeErr)
		}
		if rows.finishTransaction != nil {
			rows.errMu.Lock()
			rowsErr := rows.rowsErr
			rows.errMu.Unlock()
			transactionErr := rows.finishTransaction(errors.Join(rowsErr, closeErr))
			rows.errMu.Lock()
			rows.transactionErr = transactionErr
			rows.errMu.Unlock()
		}
		if rows.release != nil {
			rows.release()
		}
		rows.errMu.Lock()
		rows.finished = true
		rows.errMu.Unlock()
	})
}

func joinRowsError(err, other error) error {
	if other == nil || errors.Is(err, other) {
		return err
	}
	return errors.Join(err, other)
}

// Columns returns the column names.
func (rows *Rows) Columns() ([]string, error) {
	if rows == nil || rows.rows == nil {
		return nil, sql.ErrNoRows
	}
	return rows.rows.Columns()
}

// ColumnTypes returns column metadata.
func (rows *Rows) ColumnTypes() ([]*sql.ColumnType, error) {
	if rows == nil || rows.rows == nil {
		return nil, sql.ErrNoRows
	}
	return rows.rows.ColumnTypes()
}

// Scan reads the first result row and closes the result set.
func (row *Row) Scan(dest ...any) error {
	if row == nil {
		return errDBClosing
	}
	if row.err != nil {
		return row.err
	}
	if row.rows == nil {
		return sql.ErrNoRows
	}
	if !row.rows.Next() {
		err := row.rows.Err()
		if err == nil {
			err = sql.ErrNoRows
		}
		return errors.Join(err, row.rows.Close())
	}
	err := row.rows.Scan(dest...)
	return errors.Join(err, row.rows.Close())
}

// ExecContext executes a statement within the transaction.
func (tx *Tx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	converted, err := sqliteArgs(args)
	if err != nil {
		return nil, err
	}
	if tx == nil || tx.backend == nil {
		return nil, sql.ErrTxDone
	}
	return tx.backend.ExecContext(ctx, query, converted...)
}

// QueryContext executes a query within the transaction.
func (tx *Tx) QueryContext(ctx context.Context, query string, args ...any) (*Rows, error) {
	converted, err := sqliteArgs(args)
	if err != nil {
		return nil, err
	}
	if tx == nil || tx.backend == nil {
		return nil, sql.ErrTxDone
	}
	return tx.backend.QueryContext(ctx, query, converted...)
}

// WriteQueryContext executes a writer query that returns rows within the transaction.
func (tx *Tx) WriteQueryContext(ctx context.Context, query string, args ...any) (*Rows, error) {
	return tx.QueryContext(ctx, query, args...)
}

// QueryRowContext executes a single-row query within the transaction.
func (tx *Tx) QueryRowContext(ctx context.Context, query string, args ...any) *Row {
	return queryRow(tx.QueryContext(ctx, query, args...))
}

// WriteQueryRowContext executes a writer query that returns one row within the transaction.
func (tx *Tx) WriteQueryRowContext(ctx context.Context, query string, args ...any) *Row {
	return queryRow(tx.QueryContext(ctx, query, args...))
}

// TransactionStartedAtUnixMicros returns the transaction's stable start clock,
// which stands in for PostgreSQL now(), and whether there is one.
func (tx *Tx) TransactionStartedAtUnixMicros() (int64, bool) {
	if tx == nil || tx.backend == nil {
		return 0, false
	}
	return tx.transactionStartedAtMicros, true
}

// Commit commits the transaction and releases its database lifetime reference.
func (tx *Tx) Commit() error {
	return tx.CommitWithPostCommitHook(tx.ctx, nil)
}

// CommitWithPostCommitHook runs hook only after the whole writer batch commits.
// Hooks from one group run in the same order as their caller savepoints.
func (tx *Tx) CommitWithPostCommitHook(ctx context.Context, hook func()) error {
	if tx == nil || tx.backend == nil {
		return sql.ErrTxDone
	}
	if ctx == nil {
		return errors.New("sqlite: commit context is nil")
	}
	tx.contextMu.Lock()
	if err := tx.ctx.Err(); err != nil {
		rollbackErr := tx.backend.Rollback()
		tx.recordRollbackError(rollbackErr)
		tx.contextMu.Unlock()
		tx.finish(nil)
		return err
	}
	err := tx.backend.Commit(ctx, tx.ctx, hook)
	tx.contextMu.Unlock()
	if errors.Is(err, ErrRowsOpen) {
		return err
	}
	tx.finish(nil)
	return err
}

type serverAdministrationTx interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func validateServerAdministrationGuard(ctx context.Context, tx serverAdministrationTx) error {
	var hasGuard bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM _sqlite_human_user_guard)`).Scan(&hasGuard); err != nil {
		return fmt.Errorf("sqlite: check human-user election guard: %w", err)
	}
	if !hasGuard {
		return nil
	}

	var electionClosed bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM server_administration
			WHERE singleton_id = 1 AND election_closed = 1
			  AND EXISTS (
				SELECT 1 FROM _sqlite_server_admin_closed WHERE singleton_id = 1
			  )
		)
	`).Scan(&electionClosed); err != nil {
		return fmt.Errorf("sqlite: check final server-administration election state: %w", err)
	}
	if !electionClosed {
		return errServerAdministrationElectionOpen
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM _sqlite_human_user_guard`); err != nil {
		return fmt.Errorf("sqlite: clear validated human-user election guard: %w", err)
	}
	return nil
}

// Rollback rolls back the transaction and releases its database lifetime reference.
func (tx *Tx) Rollback() error {
	if tx == nil || tx.backend == nil {
		return sql.ErrTxDone
	}
	tx.contextMu.Lock()
	err := tx.backend.Rollback()
	tx.recordRollbackError(err)
	tx.contextMu.Unlock()
	tx.finish(nil)
	return err
}

func (tx *Tx) rollbackFromContext() {
	if tx == nil || tx.backend == nil {
		return
	}
	tx.contextMu.Lock()
	err := tx.backend.Rollback()
	// Record before unlocking because another terminal call can win releaseOnce.
	tx.recordRollbackError(err)
	tx.contextMu.Unlock()
	tx.finish(nil)
}

func (tx *Tx) recordRollbackError(err error) {
	if tx.recordError == nil {
		return
	}
	if groupedBackend, grouped := tx.backend.(groupedTxBackend); grouped {
		if groupedBackend.tx.cleanupErrorRecorded(err) {
			return
		}
	}
	if _, grouped := tx.backend.(groupedTxBackend); grouped && tx.ctx != nil {
		// A completed statement can return a child-context error that differs
		// from the parent transaction's cancellation; it is not rollback failure.
		if ctxErr := tx.ctx.Err(); ctxErr != nil &&
			(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) && errors.Unwrap(err) == nil {
			if _, joined := err.(interface{ Unwrap() []error }); !joined {
				slog.Warn("sqlite: transaction rollback returned a context error", "err", err)
				return
			}
		}
	}
	tx.recordError(err)
}

func (tx *Tx) stopContextCleanup() {
	tx.contextMu.Lock()
	stopContext := tx.stopContext
	tx.stopContext = nil
	tx.contextMu.Unlock()
	if stopContext != nil {
		stopContext()
	}
}

func (tx *Tx) finish(err error) {
	tx.releaseOnce.Do(func() {
		tx.stopContextCleanup()
		if tx.recordError != nil {
			tx.recordError(err)
		}
		if tx.conn != nil {
			if closeErr := tx.conn.Close(); tx.recordError != nil {
				tx.recordError(closeErr)
			}
		}
		if tx.release != nil {
			tx.release()
		}
	})
}

func openWithMigrations(ctx context.Context, path string, key []byte, opts Options, migrations fs.FS) (result *DB, resultErr error) {
	return openWithMigrationsAndWriterGroup(ctx, path, key, opts, migrations, true)
}

func openWithMigrationsAndWriterGroup(ctx context.Context, path string, key []byte, opts Options, migrations fs.FS, useWriterGroup bool) (result *DB, resultErr error) {
	if opts.WriteBatchDelay < 0 {
		return nil, errors.New("sqlite: write batch delay cannot be negative")
	}
	writeDelay := opts.WriteBatchDelay
	if writeDelay == 0 {
		writeDelay = writeBatchDelay
	}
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
	pageKey := append([]byte(nil), key...)
	if err := verifyEncryptionKey(path, pageKey); err != nil {
		return nil, err
	}

	writer, err := openPool(path, pageKey, "rwc", synchronous)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open encrypted writer: %w", err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)
	if err := writer.PingContext(ctx); err != nil {
		return nil, closeWriterOnError(writer, fmt.Errorf("sqlite: initialize encrypted writer: %w", err))
	}
	if err := verifyDatabaseFormat(ctx, writer); err != nil {
		return nil, closeWriterOnError(writer, err)
	}
	if err := enableWAL(ctx, writer); err != nil {
		return nil, closeWriterOnError(writer, err)
	}
	if err := migrate(ctx, writer, migrations); err != nil {
		return nil, closeWriterOnError(writer, err)
	}
	if err := backfillCustomEmojiMessageReferences(ctx, writer); err != nil {
		return nil, closeWriterOnError(writer, err)
	}
	if err := backfillCustomEmojiPollCopyIDs(ctx, writer); err != nil {
		return nil, closeWriterOnError(writer, err)
	}
	if err := backfillGlobalSearchPostings(ctx, writer); err != nil {
		return nil, closeWriterOnError(writer, fmt.Errorf("sqlite: backfill global search postings: %w", err))
	}
	var serverAdminGuard bool
	if err := writer.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM sqlite_schema
			WHERE type = 'table' AND name = '_sqlite_human_user_guard'
		)
	`).Scan(&serverAdminGuard); err != nil {
		return nil, closeWriterOnError(writer, fmt.Errorf("sqlite: detect server-administration guard: %w", err))
	}

	reader, err := openPool(path, pageKey, "ro", synchronous)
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
	result = &DB{writer: writer, reader: reader, lockFile: lockFile, serverAdminGuard: serverAdminGuard, writeBatchDelay: writeDelay}
	result.lifecycleCond = sync.NewCond(&result.lifecycleMu)
	if useWriterGroup {
		result.writerGroup = newGroupedWrite(result)
	}
	return result, nil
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

func verifyEncryptionKey(path string, key []byte) (resultErr error) {
	conn, err := sqlite3.OpenFlags(encryptedDatabaseURI(path, "rwc"), sqlite3.OPEN_READWRITE|sqlite3.OPEN_CREATE|sqlite3.OPEN_URI)
	if err != nil {
		return fmt.Errorf("sqlite: open encrypted key probe: %w", err)
	}
	defer func() {
		resultErr = errors.Join(resultErr, conn.Close())
	}()
	if disabled, err := conn.Config(sqlite3.DBCONFIG_NO_CKPT_ON_CLOSE, true); err != nil {
		return fmt.Errorf("sqlite: disable checkpoint for encrypted key probe: %w", err)
	} else if !disabled {
		return errors.New("sqlite: failed to disable checkpoint for encrypted key probe")
	}
	if err := conn.Exec("PRAGMA hexkey='" + hex.EncodeToString(key) + "';"); err != nil {
		return fmt.Errorf("sqlite: set Adiantum page key for probe: %w", err)
	}
	stmt, _, err := conn.Prepare(`SELECT count(*) FROM sqlite_schema`)
	if err != nil {
		return fmt.Errorf("sqlite: verify encrypted database key: %w", err)
	}
	if !stmt.Step() {
		stepErr := stmt.Err()
		if stepErr == nil {
			stepErr = errors.New("sqlite: schema validation returned no row")
		}
		return errors.Join(fmt.Errorf("sqlite: verify encrypted database key: %w", stepErr), stmt.Close())
	}
	return stmt.Close()
}

func encryptedDatabaseURI(path string, mode string) string {
	u := url.URL{Scheme: "file", Path: path}
	query := u.Query()
	query.Set("mode", mode)
	query.Set("_timefmt", "unixepoch_micro")
	query.Set("vfs", "adiantum")
	u.RawQuery = query.Encode()
	return u.String()
}

func openPool(path string, key []byte, mode string, synchronous string) (*sql.DB, error) {
	keyHex := hex.EncodeToString(key)

	db, err := driver.Open(encryptedDatabaseURI(path, mode), func(conn *sqlite3.Conn) error {
		if err := conn.Exec("PRAGMA hexkey='" + keyHex + "';"); err != nil {
			return fmt.Errorf("set Adiantum page key: %w", err)
		}
		if err := conn.Exec(fmt.Sprintf("PRAGMA busy_timeout=%d;", busyTimeout.Milliseconds())); err != nil {
			return fmt.Errorf("set busy timeout: %w", err)
		}
		if err := conn.Exec("PRAGMA foreign_keys=ON;"); err != nil {
			return fmt.Errorf("enable foreign keys: %w", err)
		}
		if err := conn.Exec(fmt.Sprintf("PRAGMA synchronous=%s; PRAGMA temp_store=MEMORY; PRAGMA cache_size=-%d; PRAGMA mmap_size=0;", synchronous, cacheSizeKiB)); err != nil {
			return fmt.Errorf("configure SQLite connection: %w", err)
		}
		if err := RegisterSearchTokenizer(conn); err != nil {
			return fmt.Errorf("register FTS5: %w", err)
		}
		if err := registerSchemaFunctions(conn); err != nil {
			return fmt.Errorf("register schema functions: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return db, nil
}

// RegisterSearchTokenizer installs the FTS5 tokenizer used by SQLite search indexes.
func RegisterSearchTokenizer(conn *sqlite3.Conn) error {
	return fts5.RegisterCustom(conn, func(api *fts5.API) error {
		return api.CreateTokenizer("teagram_search", func(args []string) (fts5.Tokenizer, error) {
			if len(args) != 0 {
				return nil, fmt.Errorf("unexpected tokenizer arguments: %v", args)
			}
			return sqliteSearchTokenizer{}, nil
		})
	})
}

func registerSchemaFunctions(conn *sqlite3.Conn) error {
	functions := []struct {
		name  string
		args  int
		flags sqlite3.FunctionFlag
		fn    sqlite3.ScalarFunction
	}{
		{"message_delete_receipt_targets_are_normalized", 1, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, normalizedMessageDeleteTargets},
		{"user_created_sticker_keywords_within_limits", 1, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, stickerKeywordsWithinLimits},
		{"sqlite_text_array_valid", 2, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, sqliteTextArrayValid},
		{"sqlite_text_array_contains", 2, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, sqliteTextArrayContains},
		{"sqlite_text_array_equals", 2, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, sqliteTextArrayEquals},
		{"sqlite_json_equal", 2, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, sqliteJSONEqual},
		{"sqlite_blob_from_base64", 1, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, sqliteBlobFromBase64},
		{"sqlite_greatest", -1, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, sqliteGreatest},
		{"sqlite_least", -1, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, sqliteLeast},
		{"sqlite_sha256", 1, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, sqliteSHA256},
		{"sqlite_unicode_lower", 1, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, sqliteUnicodeLower},
		{"sqlite_fts5_query", 1, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, sqliteFTS5Query},
		{"sqlite_search_terms_json", 1, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, sqliteSearchTermsJSON},
		{"sqlite_message_has_url", 1, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, sqliteMessageHasURL},
		{"sqlite_unescape_like", 1, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, sqliteUnescapeLike},
		{"sqlite_blob_byte", 2, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, sqliteBlobByte},
		{"sqlite_base64", 1, sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS, sqliteBase64},
		{"sqlite_now_unix_micros", 0, sqlite3.INNOCUOUS, sqliteNowUnixMicros},
	}
	for _, function := range functions {
		if err := conn.CreateFunction(function.name, function.args, function.flags, function.fn); err != nil {
			return fmt.Errorf("%s: %w", function.name, err)
		}
	}
	return nil
}

func sqliteSHA256(ctx sqlite3.Context, args ...sqlite3.Value) {
	if len(args) == 0 || args[0].Type() == sqlite3.NULL {
		ctx.ResultNull()
		return
	}
	sum := sha256.Sum256(args[0].Blob(nil))
	ctx.ResultBlob(sum[:])
}

func sqliteMessageHasURL(ctx sqlite3.Context, args ...sqlite3.Value) {
	if len(args) == 0 || args[0].Type() == sqlite3.NULL {
		ctx.ResultNull()
		return
	}
	ctx.ResultBool(sqliteURLPattern.MatchString(args[0].Text()))
}

func sqliteFTS5Query(ctx sqlite3.Context, args ...sqlite3.Value) {
	if len(args) == 0 {
		ctx.ResultText(`"__teagram_no_search_terms_5a6f9e__"`)
		return
	}
	var terms []string
	for _, token := range tokenizeSQLiteSearchText(args[0].Text()) {
		terms = append(terms, `"`+token.text+`"`)
	}
	if len(terms) == 0 {
		ctx.ResultText(`"__teagram_no_search_terms_5a6f9e__"`)
		return
	}
	ctx.ResultText(strings.Join(terms, " AND "))
}

func sqliteSearchTermsJSON(ctx sqlite3.Context, args ...sqlite3.Value) {
	var text string
	if len(args) > 0 && args[0].Type() != sqlite3.NULL {
		text = args[0].Text()
	}
	terms := make([]string, 0)
	seen := make(map[string]struct{})
	for _, token := range tokenizeSQLiteSearchText(text) {
		if _, ok := seen[token.text]; ok {
			continue
		}
		seen[token.text] = struct{}{}
		terms = append(terms, token.text)
	}
	encoded, err := json.Marshal(terms)
	if err != nil {
		ctx.ResultError(fmt.Errorf("encode SQLite search terms: %w", err))
		return
	}
	ctx.ResultText(string(encoded))
}

func sqliteGreatest(ctx sqlite3.Context, args ...sqlite3.Value) {
	sqliteExtreme(ctx, true, args...)
}

func sqliteLeast(ctx sqlite3.Context, args ...sqlite3.Value) {
	sqliteExtreme(ctx, false, args...)
}

func sqliteExtreme(ctx sqlite3.Context, greatest bool, args ...sqlite3.Value) {
	best := -1
	for i, value := range args {
		if value.Type() == sqlite3.NULL {
			continue
		}
		if best == -1 {
			best = i
			continue
		}
		comparison := compareSQLiteValues(value, args[best])
		if (greatest && comparison > 0) || (!greatest && comparison < 0) {
			best = i
		}
	}
	if best == -1 {
		ctx.ResultNull()
		return
	}
	ctx.ResultValue(args[best])
}

func compareSQLiteValues(left, right sqlite3.Value) int {
	leftType, rightType := left.NumericType(), right.NumericType()
	leftNumeric := leftType == sqlite3.INTEGER || leftType == sqlite3.FLOAT
	rightNumeric := rightType == sqlite3.INTEGER || rightType == sqlite3.FLOAT
	if leftNumeric && rightNumeric {
		if leftType == sqlite3.INTEGER && rightType == sqlite3.INTEGER {
			switch {
			case left.Int64() < right.Int64():
				return -1
			case left.Int64() > right.Int64():
				return 1
			default:
				return 0
			}
		}
		switch {
		case left.Float() < right.Float():
			return -1
		case left.Float() > right.Float():
			return 1
		default:
			return 0
		}
	}
	leftRank, rightRank := sqliteStorageRank(left.Type()), sqliteStorageRank(right.Type())
	if leftRank < rightRank {
		return -1
	}
	if leftRank > rightRank {
		return 1
	}
	switch left.Type() {
	case sqlite3.TEXT:
		return bytes.Compare(left.RawText(), right.RawText())
	case sqlite3.BLOB:
		return bytes.Compare(left.RawBlob(), right.RawBlob())
	default:
		return 0
	}
}

func sqliteStorageRank(valueType sqlite3.Datatype) int {
	switch valueType {
	case sqlite3.INTEGER, sqlite3.FLOAT:
		return 1
	case sqlite3.TEXT:
		return 2
	case sqlite3.BLOB:
		return 3
	default:
		return 0
	}
}

func normalizedMessageDeleteTargets(ctx sqlite3.Context, args ...sqlite3.Value) {
	if args[0].Type() == sqlite3.NULL {
		ctx.ResultNull()
		return
	}
	var targets []int64
	if err := json.Unmarshal(args[0].RawText(), &targets); err != nil || targets == nil || len(targets) > 100 {
		ctx.ResultBool(false)
		return
	}
	for i, target := range targets {
		if target <= 0 || (i > 0 && targets[i-1] >= target) {
			ctx.ResultBool(false)
			return
		}
	}
	ctx.ResultBool(true)
}

func stickerKeywordsWithinLimits(ctx sqlite3.Context, args ...sqlite3.Value) {
	if args[0].Type() == sqlite3.NULL {
		ctx.ResultNull()
		return
	}
	keywords := strings.Split(args[0].Text(), ",")
	if len(keywords) > 20 {
		ctx.ResultBool(false)
		return
	}
	for _, keyword := range keywords {
		if len(keyword) > 64 {
			ctx.ResultBool(false)
			return
		}
	}
	ctx.ResultBool(true)
}

func sqliteTextArrayValid(ctx sqlite3.Context, args ...sqlite3.Value) {
	if args[0].Type() == sqlite3.NULL {
		ctx.ResultNull()
		return
	}
	var values, allowed []string
	if err := json.Unmarshal(args[0].RawText(), &values); err != nil || values == nil {
		ctx.ResultBool(false)
		return
	}
	if err := json.Unmarshal(args[1].RawText(), &allowed); err != nil {
		ctx.ResultBool(false)
		return
	}
	valid := make(map[string]struct{}, len(allowed))
	for _, value := range allowed {
		valid[value] = struct{}{}
	}
	for _, value := range values {
		if _, ok := valid[value]; !ok {
			ctx.ResultBool(false)
			return
		}
	}
	ctx.ResultBool(true)
}

func sqliteTextArrayContains(ctx sqlite3.Context, args ...sqlite3.Value) {
	if args[0].Type() == sqlite3.NULL {
		ctx.ResultNull()
		return
	}
	var values []string
	if err := json.Unmarshal(args[0].RawText(), &values); err != nil {
		ctx.ResultBool(false)
		return
	}
	ctx.ResultBool(slices.Contains(values, args[1].Text()))
}

func sqliteTextArrayEquals(ctx sqlite3.Context, args ...sqlite3.Value) {
	if args[0].Type() == sqlite3.NULL {
		ctx.ResultNull()
		return
	}
	var values, expected []string
	if err := json.Unmarshal(args[0].RawText(), &values); err != nil {
		ctx.ResultBool(false)
		return
	}
	if err := json.Unmarshal(args[1].RawText(), &expected); err != nil {
		ctx.ResultBool(false)
		return
	}
	if len(values) != len(expected) {
		ctx.ResultBool(false)
		return
	}
	for i := range values {
		if values[i] != expected[i] {
			ctx.ResultBool(false)
			return
		}
	}
	ctx.ResultBool(true)
}

func sqliteJSONEqual(ctx sqlite3.Context, args ...sqlite3.Value) {
	if args[0].Type() == sqlite3.NULL || args[1].Type() == sqlite3.NULL {
		ctx.ResultBool(args[0].Type() == sqlite3.NULL && args[1].Type() == sqlite3.NULL)
		return
	}
	decode := func(raw []byte) (any, bool) {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			return nil, false
		}
		var trailing any
		if err := decoder.Decode(&trailing); err != io.EOF {
			return nil, false
		}
		return value, true
	}
	left, leftOK := decode(args[0].RawText())
	right, rightOK := decode(args[1].RawText())
	ctx.ResultBool(leftOK && rightOK && sqliteJSONValuesEqual(left, right))
}

func sqliteJSONValuesEqual(left, right any) bool {
	switch left := left.(type) {
	case json.Number:
		rightNumber, ok := right.(json.Number)
		if !ok {
			return false
		}
		leftRat, leftOK := new(big.Rat).SetString(left.String())
		rightRat, rightOK := new(big.Rat).SetString(rightNumber.String())
		return leftOK && rightOK && leftRat.Cmp(rightRat) == 0
	case []any:
		rightArray, ok := right.([]any)
		if !ok || len(left) != len(rightArray) {
			return false
		}
		for i := range left {
			if !sqliteJSONValuesEqual(left[i], rightArray[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		rightObject, ok := right.(map[string]any)
		if !ok || len(left) != len(rightObject) {
			return false
		}
		for key, value := range left {
			rightValue, ok := rightObject[key]
			if !ok || !sqliteJSONValuesEqual(value, rightValue) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(left, right)
	}
}

func sqliteBlobFromBase64(ctx sqlite3.Context, args ...sqlite3.Value) {
	if args[0].Type() == sqlite3.NULL {
		ctx.ResultNull()
		return
	}
	value, err := base64.StdEncoding.DecodeString(args[0].Text())
	if err != nil {
		ctx.ResultError(fmt.Errorf("decode SQLite byte-array value: %w", err))
		return
	}
	ctx.ResultBlob(value)
}

func sqliteUnescapeLike(ctx sqlite3.Context, args ...sqlite3.Value) {
	if args[0].Type() == sqlite3.NULL {
		ctx.ResultNull()
		return
	}
	value := args[0].Text()
	var unescaped strings.Builder
	unescaped.Grow(len(value))
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && i+1 < len(value) {
			i++
		}
		unescaped.WriteByte(value[i])
	}
	ctx.ResultText(unescaped.String())
}

func sqliteUnicodeLower(ctx sqlite3.Context, args ...sqlite3.Value) {
	if args[0].Type() == sqlite3.NULL {
		ctx.ResultNull()
		return
	}
	ctx.ResultText(strings.ToLower(args[0].Text()))
}

func sqliteBlobByte(ctx sqlite3.Context, args ...sqlite3.Value) {
	index := args[1].Int()
	value := args[0].Blob(nil)
	if index < 0 || index >= len(value) {
		ctx.ResultError(fmt.Errorf("byte index %d out of range for blob of length %d", index, len(value)))
		return
	}
	ctx.ResultInt(int(value[index]))
}

// sqliteBase64 matches PostgreSQL encode(value, 'base64'), which adds a newline
// after each full 57-byte input block. A shorter last block gets none, even when
// its padding reaches 76 characters.
func sqliteBase64(ctx sqlite3.Context, args ...sqlite3.Value) {
	if args[0].Type() == sqlite3.NULL {
		ctx.ResultNull()
		return
	}
	const blockLength = 57
	value := args[0].RawBlob()
	var encoded strings.Builder
	for len(value) >= blockLength {
		encoded.WriteString(base64.StdEncoding.EncodeToString(value[:blockLength]))
		encoded.WriteByte('\n')
		value = value[blockLength:]
	}
	encoded.WriteString(base64.StdEncoding.EncodeToString(value))
	ctx.ResultText(encoded.String())
}

func sqliteNowUnixMicros(ctx sqlite3.Context, _ ...sqlite3.Value) {
	ctx.ResultInt64(time.Now().UTC().UnixMicro())
}

func sqliteArgs(args []any) ([]any, error) {
	converted := append([]any(nil), args...)
	for i, arg := range converted {
		switch value := arg.(type) {
		case time.Time:
			converted[i] = value.UTC().UnixMicro()
		case *time.Time:
			if value != nil {
				converted[i] = value.UTC().UnixMicro()
			}
		case sql.NullTime:
			if value.Valid {
				converted[i] = value.Time.UTC().UnixMicro()
			} else {
				converted[i] = nil
			}
		case sql.NamedArg:
			switch timestamp := value.Value.(type) {
			case netip.Prefix:
				converted[i] = sql.Named(value.Name, timestamp.String())
			case *netip.Prefix:
				if timestamp != nil {
					converted[i] = sql.Named(value.Name, timestamp.String())
				} else {
					converted[i] = sql.Named(value.Name, nil)
				}
			case time.Time:
				converted[i] = sql.Named(value.Name, timestamp.UTC().UnixMicro())
			case *time.Time:
				if timestamp != nil {
					converted[i] = sql.Named(value.Name, timestamp.UTC().UnixMicro())
				} else {
					converted[i] = sql.Named(value.Name, nil)
				}
			case sql.NullTime:
				if timestamp.Valid {
					converted[i] = sql.Named(value.Name, timestamp.Time.UTC().UnixMicro())
				} else {
					converted[i] = sql.Named(value.Name, nil)
				}
			case pgtype.Timestamptz:
				convertedValue, valid := sqliteTimestamptzArgument(timestamp)
				if valid {
					converted[i] = sql.Named(value.Name, convertedValue)
				} else {
					converted[i] = sql.Named(value.Name, nil)
				}
			case *pgtype.Timestamptz:
				if timestamp == nil {
					converted[i] = sql.Named(value.Name, nil)
					continue
				}
				convertedValue, valid := sqliteTimestamptzArgument(*timestamp)
				if valid {
					converted[i] = sql.Named(value.Name, convertedValue)
				} else {
					converted[i] = sql.Named(value.Name, nil)
				}
			case *sql.NullTime:
				if timestamp != nil && timestamp.Valid {
					converted[i] = sql.Named(value.Name, timestamp.Time.UTC().UnixMicro())
				} else {
					converted[i] = sql.Named(value.Name, nil)
				}
			case pgtype.Interval:
				convertedValue, valid, err := sqliteIntervalArgument(timestamp)
				if err != nil {
					return nil, fmt.Errorf("sqlite: convert argument %d: %w", i+1, err)
				}
				if valid {
					converted[i] = sql.Named(value.Name, convertedValue)
				} else {
					converted[i] = sql.Named(value.Name, nil)
				}
			case *pgtype.Interval:
				if timestamp == nil {
					converted[i] = sql.Named(value.Name, nil)
					continue
				}
				convertedValue, valid, err := sqliteIntervalArgument(*timestamp)
				if err != nil {
					return nil, fmt.Errorf("sqlite: convert argument %d: %w", i+1, err)
				}
				if valid {
					converted[i] = sql.Named(value.Name, convertedValue)
				} else {
					converted[i] = sql.Named(value.Name, nil)
				}
			}
		case *sql.NullTime:
			if value != nil && value.Valid {
				converted[i] = value.Time.UTC().UnixMicro()
			} else {
				converted[i] = nil
			}
		case pgtype.Timestamptz:
			convertedValue, valid := sqliteTimestamptzArgument(value)
			if valid {
				converted[i] = convertedValue
			} else {
				converted[i] = nil
			}
		case *pgtype.Timestamptz:
			if value == nil {
				converted[i] = nil
				continue
			}
			convertedValue, valid := sqliteTimestamptzArgument(*value)
			if valid {
				converted[i] = convertedValue
			} else {
				converted[i] = nil
			}
		case pgtype.Interval:
			convertedValue, valid, err := sqliteIntervalArgument(value)
			if err != nil {
				return nil, fmt.Errorf("sqlite: convert argument %d: %w", i+1, err)
			}
			if valid {
				converted[i] = convertedValue
			} else {
				converted[i] = nil
			}
		case *pgtype.Interval:
			if value == nil {
				converted[i] = nil
				continue
			}
			convertedValue, valid, err := sqliteIntervalArgument(*value)
			if err != nil {
				return nil, fmt.Errorf("sqlite: convert argument %d: %w", i+1, err)
			}
			if valid {
				converted[i] = convertedValue
			} else {
				converted[i] = nil
			}
		case netip.Prefix:
			converted[i] = value.String()
		case *netip.Prefix:
			if value != nil {
				converted[i] = value.String()
			} else {
				converted[i] = nil
			}
		case []int64, []int32, []int16, []string, []bool, [][]byte:
			if reflect.ValueOf(value).IsNil() {
				converted[i] = nil
				continue
			}
			encoded, err := json.Marshal(value)
			if err != nil {
				return nil, fmt.Errorf("sqlite: encode argument %d as JSON: %w", i+1, err)
			}
			converted[i] = string(encoded)
		}
	}
	return converted, nil
}

func sqliteTimestamptzArgument(value pgtype.Timestamptz) (int64, bool) {
	if !value.Valid {
		return 0, false
	}
	switch value.InfinityModifier {
	case pgtype.Infinity:
		return int64(math.MaxInt64), true
	case pgtype.NegativeInfinity:
		return int64(math.MinInt64), true
	default:
		return value.Time.UTC().UnixMicro(), true
	}
}

type jsonSliceScanner[T any] struct {
	target      *[]T
	elementType string
}

func (scanner *jsonSliceScanner[T]) Scan(source any) error {
	if source == nil {
		*scanner.target = nil
		return nil
	}
	var encoded []byte
	switch value := source.(type) {
	case string:
		encoded = []byte(value)
	case []byte:
		encoded = value
	default:
		return fmt.Errorf("sqlite: JSON %s array is %T, want text", scanner.elementType, source)
	}
	var decoded []T
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return fmt.Errorf("sqlite: decode JSON %s array: %w", scanner.elementType, err)
	}
	*scanner.target = decoded
	return nil
}

func sqliteIntervalArgument(value pgtype.Interval) (int64, bool, error) {
	if !value.Valid {
		return 0, false, nil
	}
	if value.Months != 0 || value.Days != 0 {
		return 0, false, fmt.Errorf("calendar interval with %d months and %d days has no fixed microsecond value", value.Months, value.Days)
	}
	return value.Microseconds, true, nil
}

type unixMicroScanner struct {
	value int64
	valid bool
}

func (scanner *unixMicroScanner) Scan(source any) error {
	switch value := source.(type) {
	case int64:
		scanner.value = value
		scanner.valid = true
		return nil
	case nil:
		scanner.value = 0
		scanner.valid = false
		return nil
	default:
		return fmt.Errorf("sqlite: timestamp is %T, want integer unix microseconds", source)
	}
}

type timestampScanTarget struct {
	scanner      *unixMicroScanner
	timeValue    *time.Time
	nullableTime *sql.NullTime
	timePointer  **time.Time
	timestamptz  *pgtype.Timestamptz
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

func verifyDatabaseFormat(ctx context.Context, db *sql.DB) error {
	var markerTable string
	if err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_schema WHERE type = 'table' AND name = ?`, storeMetadataTable).Scan(&markerTable); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("sqlite: verify encrypted database format: wrong key or unreadable database: %w", err)
		}
		var schemaObjects int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema`).Scan(&schemaObjects); err != nil {
			return fmt.Errorf("sqlite: inspect encrypted database schema: wrong key or unreadable database: %w", err)
		}
		if schemaObjects != 0 {
			return errors.New("sqlite: database format marker is missing from a nonempty database")
		}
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

func enableWAL(ctx context.Context, db *sql.DB) error {
	var mode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode=WAL`).Scan(&mode); err != nil {
		return fmt.Errorf("sqlite: enable WAL after database format initialization: %w", err)
	}
	if !strings.EqualFold(mode, "wal") {
		return fmt.Errorf("sqlite: enable WAL: journal mode is %q, want wal", mode)
	}
	return nil
}

func closeWriterOnError(writer *sql.DB, cause error) error {
	return errors.Join(cause, writer.Close())
}

func rollback(tx *sql.Tx, cause error) error {
	return errors.Join(cause, tx.Rollback())
}
