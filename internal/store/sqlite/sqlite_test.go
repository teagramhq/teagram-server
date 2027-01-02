//nolint:testpackage // in-package tests need migration injection for the internal migrator.
package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	sqlite3 "github.com/ncruces/go-sqlite3"
	sqlite3driver "github.com/ncruces/go-sqlite3/driver"
)

func testKey() []byte {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	return key
}

func TestTransactionStartedAtUnixMicrosReportsValiditySeparately(t *testing.T) {
	writer := &Tx{backend: groupedTxBackend{}}
	if got, valid := writer.TransactionStartedAtUnixMicros(); got != 0 || !valid {
		t.Fatalf("zero-valued writer clock = %d, valid %t; want 0 and true", got, valid)
	}
	reader := &Tx{backend: &sqlTxBackend{}}
	if got, valid := reader.TransactionStartedAtUnixMicros(); got != 0 || !valid {
		t.Fatalf("zero-valued reader clock = %d, valid %t; want 0 and true", got, valid)
	}
	if got, valid := (&Tx{}).TransactionStartedAtUnixMicros(); got != 0 || valid {
		t.Fatalf("clock without a transaction = %d, valid %t; want 0 and false", got, valid)
	}
}

func cleanupWriteTx(t *testing.T, tx *Tx) {
	t.Helper()
	t.Cleanup(func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Errorf("rollback write transaction during cleanup: %v", err)
		}
	})
}

func TestWriteGroupWaitsForBatchCommit(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "write-group.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	if _, err := db.ExecContext(ctx, `CREATE TABLE grouped_writes (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create grouped write table: %v", err)
	}

	first, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin first write: %v", err)
	}
	cleanupWriteTx(t, first)
	if _, err := first.ExecContext(ctx, `INSERT INTO grouped_writes (id) VALUES (1)`); err != nil {
		t.Fatalf("write first row: %v", err)
	}

	secondStarted := make(chan struct{})
	secondResult := make(chan struct {
		tx  *Tx
		err error
	}, 1)
	go func() {
		close(secondStarted)
		tx, err := db.BeginWriteTx(ctx)
		secondResult <- struct {
			tx  *Tx
			err error
		}{tx: tx, err: err}
	}()
	<-secondStarted
	time.Sleep(10 * time.Millisecond)

	firstCommit := make(chan error, 1)
	go func() { firstCommit <- first.Commit() }()
	second := <-secondResult
	if second.err != nil {
		t.Fatalf("begin second write: %v", second.err)
	}
	cleanupWriteTx(t, second.tx)
	if _, err := second.tx.ExecContext(ctx, `INSERT INTO grouped_writes (id) VALUES (2)`); err != nil {
		t.Fatalf("write second row: %v", err)
	}

	var visible int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM grouped_writes`).Scan(&visible); err != nil {
		t.Fatalf("read before batch commit: %v", err)
	}
	if visible != 0 {
		t.Fatalf("visible rows before the second caller commits = %d, want 0 until the batch COMMIT", visible)
	}

	if err := second.tx.Commit(); err != nil {
		t.Fatalf("commit second write: %v", err)
	}
	if err := <-firstCommit; err != nil {
		t.Fatalf("commit first write: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM grouped_writes`).Scan(&visible); err != nil {
		t.Fatalf("read after batch commit: %v", err)
	}
	if visible != 2 {
		t.Fatalf("visible rows after batch commit = %d, want 2", visible)
	}
}

func TestBeginWriteTxReturnsStartupFailures(t *testing.T) {
	for _, command := range []string{"BEGIN IMMEDIATE", "SAVEPOINT STORE_WRITE_1"} {
		t.Run(command, func(t *testing.T) {
			startupErr := errors.New("injected " + command + " failure")
			commandStarted := make(chan struct{})
			releaseCommand := make(chan struct{})
			close(releaseCommand)
			db, err := Open(filepath.Join(t.TempDir(), "begin-startup-failure.db"), testKey(), Options{})
			if err != nil {
				t.Fatalf("open SQLite database: %v", err)
			}
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Errorf("close SQLite database: %v", err)
				}
			})
			if err := db.writer.Close(); err != nil {
				t.Fatalf("close original writer pool: %v", err)
			}
			db.writer = sql.OpenDB(&blockingExecConnector{blocks: map[string]blockingExec{
				command: {started: commandStarted, release: releaseCommand, execErr: startupErr},
			}})
			db.writer.SetMaxOpenConns(1)
			db.serverAdminGuard = false

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			beginDone := make(chan struct {
				tx  *Tx
				err error
			}, 1)
			go func() {
				tx, err := db.BeginWriteTx(ctx)
				beginDone <- struct {
					tx  *Tx
					err error
				}{tx: tx, err: err}
			}()
			select {
			case <-commandStarted:
			case <-time.After(time.Second):
				t.Fatalf("begin did not execute %s", command)
			}

			select {
			case result := <-beginDone:
				if result.tx != nil {
					if err := result.tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
						t.Errorf("roll back unexpectedly successful startup: %v", err)
					}
				}
				if !errors.Is(result.err, startupErr) {
					t.Fatalf("BeginWriteTx error = %v, want injected startup error %v", result.err, startupErr)
				}
			case <-time.After(time.Second):
				cancel()
				select {
				case result := <-beginDone:
					t.Fatalf("BeginWriteTx did not return startup error %v; after cancellation got tx=%v err=%v", startupErr, result.tx, result.err)
				case <-time.After(time.Second):
					t.Fatalf("BeginWriteTx did not return after %s failed or context was canceled", command)
				}
			}
		})
	}
}

func TestWriteQueryRowContextOnWriteTransaction(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "write-query-row-tx.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	if _, err := db.ExecContext(ctx, `CREATE TABLE write_query_row_tx (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create write query row table: %v", err)
	}

	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin write transaction: %v", err)
	}
	cleanupWriteTx(t, tx)
	var id int64
	if err := tx.WriteQueryRowContext(ctx, `INSERT INTO write_query_row_tx DEFAULT VALUES RETURNING id`).Scan(&id); err != nil {
		t.Fatalf("insert through write query row: %v", err)
	}
	if id != 1 {
		t.Fatalf("returned id = %d, want 1", id)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit write transaction: %v", err)
	}
}

func TestWriteRowsCloseAfterTransactionCommitIsIdempotent(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "rows-close-after-commit.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin write transaction: %v", err)
	}
	cleanupWriteTx(t, tx)
	rows, err := tx.QueryContext(ctx, `SELECT 1`)
	if err != nil {
		t.Fatalf("query from write transaction: %v", err)
	}
	if !rows.Next() {
		t.Fatalf("write transaction query had no row: %v", rows.Err())
	}
	if err := tx.Commit(); !errors.Is(err, ErrRowsOpen) {
		t.Fatalf("commit write transaction with open rows = %v, want ErrRowsOpen", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close rows before transaction commit: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit write transaction after closing rows: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close rows again after transaction commit: %v", err)
	}
}

func TestWriteGroupRollsBackOnlyTheFailedCallerSavepoint(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "caller-savepoints.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	if _, err := db.ExecContext(ctx, `CREATE TABLE grouped_writes (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create grouped write table: %v", err)
	}

	first, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin first caller: %v", err)
	}
	cleanupWriteTx(t, first)
	if _, err := first.ExecContext(ctx, `INSERT INTO grouped_writes (id) VALUES (1)`); err != nil {
		t.Fatalf("write first caller: %v", err)
	}

	type beginResult struct {
		tx  *Tx
		err error
	}
	beginPending := func() (<-chan beginResult, <-chan struct{}) {
		result := make(chan beginResult, 1)
		admitted := make(chan struct{})
		pendingCtx, cancelPending := context.WithCancel(ctx)
		t.Cleanup(cancelPending)
		pendingCtx = WithWriteQueueObserver(pendingCtx, func() { close(admitted) })
		go func() {
			tx, err := db.BeginWriteTx(pendingCtx)
			result <- beginResult{tx: tx, err: err}
		}()
		return result, admitted
	}
	waitForAdmission := func(admitted <-chan struct{}, caller string) {
		t.Helper()
		select {
		case <-admitted:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s caller was not admitted to the writer queue", caller)
		}
	}
	secondResult, secondAdmitted := beginPending()
	waitForAdmission(secondAdmitted, "second")
	thirdResult, thirdAdmitted := beginPending()
	waitForAdmission(thirdAdmitted, "third")
	firstCommit := make(chan error, 1)
	go func() { firstCommit <- first.Commit() }()

	second := <-secondResult
	if second.err != nil {
		t.Fatalf("begin second caller: %v", second.err)
	}
	cleanupWriteTx(t, second.tx)
	if _, err := second.tx.ExecContext(ctx, `INSERT INTO grouped_writes (id) VALUES (1)`); err == nil {
		t.Fatal("second caller's duplicate insert succeeded")
	}
	if err := second.tx.Rollback(); err != nil {
		t.Fatalf("rollback failed caller savepoint: %v", err)
	}

	third := <-thirdResult
	if third.err != nil {
		t.Fatalf("begin third caller: %v", third.err)
	}
	cleanupWriteTx(t, third.tx)
	if _, err := third.tx.ExecContext(ctx, `INSERT INTO grouped_writes (id) VALUES (3)`); err != nil {
		t.Fatalf("write third caller: %v", err)
	}
	thirdCommit := make(chan error, 1)
	go func() { thirdCommit <- third.tx.Commit() }()
	if err := <-firstCommit; err != nil {
		t.Fatalf("commit first caller: %v", err)
	}
	if err := <-thirdCommit; err != nil {
		t.Fatalf("commit third caller: %v", err)
	}

	rows, err := db.QueryContext(ctx, `SELECT id FROM grouped_writes ORDER BY id`)
	if err != nil {
		t.Fatalf("read committed callers: %v", err)
	}
	t.Cleanup(func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close committed caller rows during cleanup: %v", err)
		}
	})
	var got []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan committed id: %v", err)
		}
		got = append(got, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate committed ids: %v", err)
	}
	if !reflect.DeepEqual(got, []int64{1, 3}) {
		t.Fatalf("committed caller rows = %v, want [1 3]", got)
	}
}

func TestWriteGroupFailedStatementCommitReturnsFailureAndRollsBackCaller(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "failed-statement-commit.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	if _, err := db.ExecContext(ctx, `CREATE TABLE failed_statement (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create failed statement table: %v", err)
	}
	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin caller: %v", err)
	}
	cleanupWriteTx(t, tx)
	if _, err := tx.ExecContext(ctx, `INSERT INTO failed_statement (id) VALUES (1)`); err != nil {
		t.Fatalf("insert caller's first row: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO failed_statement (id) VALUES (1)`); err == nil {
		t.Fatal("duplicate statement unexpectedly succeeded")
	}
	if err := tx.Commit(); err == nil {
		t.Fatal("Commit after a failed statement returned nil")
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM failed_statement`).Scan(&count); err != nil {
		t.Fatalf("count failed statement rows: %v", err)
	}
	if count != 0 {
		t.Fatalf("rows after failed caller commit = %d, want 0", count)
	}
}

func TestOuterRollbackFailureDiscardsWriterConnection(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "rollback-failure-discards-connection.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	rollbackErr := errors.New("outer rollback failed")
	dbClosed := false
	rollbackFailureObserved := false
	t.Cleanup(func() {
		if !dbClosed {
			closeErr := db.Close()
			dbClosed = true
			if rollbackFailureObserved {
				if !errors.Is(closeErr, rollbackErr) {
					t.Errorf("Close() error = %v, want outer rollback failure %v", closeErr, rollbackErr)
				}
			} else if closeErr != nil {
				t.Errorf("Close() error = %v, want nil before rollback failure", closeErr)
			}
		}
	})
	if err := db.writer.Close(); err != nil {
		t.Fatal(err)
	}

	connector := &rollbackFailureConnector{rollbackErr: rollbackErr}
	db.writer = sql.OpenDB(connector)
	db.writer.SetMaxOpenConns(1)
	db.serverAdminGuard = false

	ctx := context.Background()
	first, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin first caller: %v", err)
	}
	cleanupWriteTx(t, first)
	if _, err := first.ExecContext(ctx, "FIRST"); err != nil {
		t.Fatalf("write first caller: %v", err)
	}

	secondQueued := make(chan struct{})
	secondBeginDone := make(chan struct {
		tx  *Tx
		err error
	}, 1)
	secondCtx, cancelSecond := context.WithCancel(ctx)
	t.Cleanup(cancelSecond)
	secondCtx = WithWriteQueueObserver(secondCtx, func() { close(secondQueued) })
	go func() {
		tx, err := db.BeginWriteTx(secondCtx)
		secondBeginDone <- struct {
			tx  *Tx
			err error
		}{tx: tx, err: err}
	}()
	select {
	case <-secondQueued:
	case <-time.After(5 * time.Second):
		t.Fatal("second caller was not admitted to the writer queue")
	}

	var abortedNotifications atomic.Int64
	firstCommitDone := make(chan error, 1)
	go func() {
		firstCommitDone <- first.CommitWithPostCommitHook(ctx, func() {
			abortedNotifications.Add(1)
		})
	}()
	var second *Tx
	select {
	case result := <-secondBeginDone:
		if result.err != nil {
			t.Fatalf("begin second caller: %v", result.err)
		}
		second = result.tx
	case <-time.After(5 * time.Second):
		t.Fatal("second caller did not start after the first savepoint released")
	}
	cleanupWriteTx(t, second)
	if _, err := second.ExecContext(ctx, "FATAL"); !errors.Is(err, sqlite3.IOERR) {
		t.Fatalf("fatal second statement error = %v, want sqlite IOERR", err)
	}
	select {
	case err := <-firstCommitDone:
		if !errors.Is(err, sqlite3.IOERR) || !errors.Is(err, rollbackErr) {
			t.Fatalf("first caller commit error = %v, want IOERR and outer rollback failure", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first caller did not receive the failed group result")
	}
	rollbackFailureObserved = true
	if got := abortedNotifications.Load(); got != 0 {
		t.Fatalf("aborted group published %d notifications, want 0", got)
	}

	next, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin write after failed outer rollback: %v", err)
	}
	cleanupWriteTx(t, next)
	if _, err := next.ExecContext(ctx, "NEXT"); err != nil {
		t.Fatalf("write after failed outer rollback: %v", err)
	}
	var recoveredNotifications atomic.Int64
	if err := next.CommitWithPostCommitHook(ctx, func() { recoveredNotifications.Add(1) }); err != nil {
		t.Fatalf("commit write after failed outer rollback: %v", err)
	}
	if got := recoveredNotifications.Load(); got != 1 {
		t.Fatalf("next write published %d notifications, want 1", got)
	}
	if got := connector.connectionCount(); got < 2 {
		t.Fatalf("physical writer connections = %d, want a fresh connection after rollback failure", got)
	}
}

func TestCanceledBeginSavepointFailureRecordsOuterRollbackError(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "canceled-begin-savepoint-rollback-failure.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	rollbackErr := errors.New("outer rollback failed after savepoint startup error")
	savepointStarted := make(chan struct{})
	releaseSavepoint := make(chan struct{})
	rollbackStarted := make(chan struct{})
	releaseRollback := make(chan struct{})
	close(releaseRollback)
	var releaseSavepointOnce sync.Once
	releaseBlockedSavepoint := func() {
		releaseSavepointOnce.Do(func() { close(releaseSavepoint) })
	}
	closeResultReceived := false
	rollbackFailureObserved := false
	t.Cleanup(func() {
		releaseBlockedSavepoint()
		if !closeResultReceived {
			closeErr := db.Close()
			if rollbackFailureObserved {
				if !errors.Is(closeErr, rollbackErr) {
					t.Errorf("Close() error = %v, want outer rollback failure %v", closeErr, rollbackErr)
				}
			} else if closeErr != nil {
				t.Errorf("Close() error = %v, want nil before rollback failure", closeErr)
			}
		}
	})
	if err := db.writer.Close(); err != nil {
		t.Fatalf("close original writer pool: %v", err)
	}
	db.writer = sql.OpenDB(&blockingExecConnector{blocks: map[string]blockingExec{
		"SAVEPOINT STORE_WRITE_1": {
			started: savepointStarted, release: releaseSavepoint, execErr: sqlite3.IOERR,
		},
		"ROLLBACK": {
			started: rollbackStarted, release: releaseRollback, execErr: rollbackErr,
		},
	}})
	db.writer.SetMaxOpenConns(1)
	db.serverAdminGuard = false

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	beginDone := make(chan struct {
		tx  *Tx
		err error
	}, 1)
	go func() {
		tx, err := db.BeginWriteTx(ctx)
		beginDone <- struct {
			tx  *Tx
			err error
		}{tx: tx, err: err}
	}()
	select {
	case <-savepointStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first caller savepoint did not start")
	}
	cancel()
	select {
	case result := <-beginDone:
		if result.tx != nil {
			t.Fatalf("canceled BeginWriteTx returned transaction %v", result.tx)
		}
		if !errors.Is(result.err, context.Canceled) {
			t.Fatalf("canceled BeginWriteTx error = %v, want context cancellation", result.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("BeginWriteTx did not return after cancellation while savepoint was blocked")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- db.Close() }()
	select {
	case <-db.writerGroup.stop:
	case <-time.After(5 * time.Second):
		t.Fatal("DB.Close did not request writer shutdown")
	}
	releaseBlockedSavepoint()
	select {
	case <-rollbackStarted:
		rollbackFailureObserved = true
	case <-time.After(5 * time.Second):
		t.Fatal("outer rollback did not run after the savepoint returned SQLITE_IOERR")
	}
	select {
	case closeErr := <-closeDone:
		closeResultReceived = true
		if !errors.Is(closeErr, rollbackErr) {
			t.Fatalf("DB.Close() error = %v, want outer rollback failure %v", closeErr, rollbackErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("DB.Close did not return after the blocked savepoint and rollback completed")
	}
}

func TestGroupedRowsCloseReturnsWhenCallerFinishesAfterCloseQueued(t *testing.T) {
	pool := sql.OpenDB(&rowsCloseErrorConnector{})
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close test pool: %v", err)
		}
	})
	sqlRows, err := pool.QueryContext(context.Background(), `SELECT 1`)
	if err != nil {
		t.Fatalf("open test rows: %v", err)
	}
	if err := sqlRows.Err(); err != nil {
		t.Fatalf("read test rows error: %v", err)
	}
	group := &groupedWrite{done: make(chan struct{})}
	tx := &groupedTx{
		group:    group,
		commands: make(chan groupedCommand, 1),
		finished: make(chan struct{}),
	}
	rows := &Rows{rows: sqlRows, closeProxy: func(rowsErr error) error { return tx.rowsClosed(sqlRows, rowsErr) }}
	closeResult := make(chan error, 1)
	go func() { closeResult <- rows.Close() }()
	select {
	case command := <-tx.commands:
		if command.kind != groupedRowsClosed {
			t.Fatalf("queued command kind = %d, want groupedRowsClosed", command.kind)
		}
	case <-time.After(time.Second):
		t.Fatal("Rows.Close did not queue its writer command")
	}
	if err := sqlRows.Close(); err != nil {
		t.Fatalf("simulate writer closing rows during cancellation: %v", err)
	}
	tx.complete(context.Canceled)
	select {
	case err := <-closeResult:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Rows.Close after caller completion = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Rows.Close remained blocked after caller completion")
	}
}

func TestWriteGroupFatalRowsIterationAbortsReleasedNeighbors(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "fatal-row-iteration.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	if err := db.writer.Close(); err != nil {
		t.Fatalf("close original writer pool: %v", err)
	}
	connector := &fatalIterationConnector{}
	db.writer = sql.OpenDB(connector)
	db.writer.SetMaxOpenConns(1)
	db.serverAdminGuard = false
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	first, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin neighbor caller: %v", err)
	}
	cleanupWriteTx(t, first)
	firstHook := make(chan struct{}, 1)
	firstCommit := make(chan error, 1)
	secondQueued := make(chan struct{})
	secondCtx, cancelSecond := context.WithCancel(ctx)
	t.Cleanup(cancelSecond)
	secondCtx = WithWriteQueueObserver(secondCtx, func() { close(secondQueued) })
	secondResult := make(chan struct {
		tx  *Tx
		err error
	}, 1)
	go func() {
		tx, err := db.BeginWriteTx(secondCtx)
		secondResult <- struct {
			tx  *Tx
			err error
		}{tx: tx, err: err}
	}()
	select {
	case <-secondQueued:
	case <-time.After(time.Second):
		t.Fatal("second caller was not admitted to the writer queue")
	}
	go func() { firstCommit <- first.CommitWithPostCommitHook(ctx, func() { firstHook <- struct{}{} }) }()
	second := <-secondResult
	if second.err != nil {
		t.Fatalf("begin rows caller: %v", second.err)
	}
	cleanupWriteTx(t, second.tx)
	rows, err := second.tx.QueryContext(ctx, `SELECT fatal_iteration`)
	if err != nil {
		t.Fatalf("query fatal iteration rows: %v", err)
	}
	if !rows.Next() {
		t.Fatalf("first row missing: %v", rows.Err())
	}
	if rows.Next() {
		t.Fatal("fatal rows unexpectedly returned a second row")
	}
	if !errors.Is(rows.Err(), sqlite3.IOERR) {
		t.Fatalf("Rows.Err() = %v, want SQLITE_IOERR", rows.Err())
	}
	if err := rows.Close(); !errors.Is(err, sqlite3.IOERR) {
		t.Fatalf("close rows after fatal iteration = %v, want SQLITE_IOERR", err)
	}
	select {
	case err := <-firstCommit:
		if !errors.Is(err, sqlite3.IOERR) {
			t.Fatalf("released neighbor commit = %v, want SQLITE_IOERR", err)
		}
	case <-time.After(time.Second):
		t.Fatal("released neighbor did not finish after fatal row iteration")
	}
	select {
	case <-firstHook:
		t.Fatal("released neighbor published its post-commit hook after fatal row iteration")
	default:
	}
	if got := connector.commitCount.Load(); got != 0 {
		t.Fatalf("writer COMMIT count = %d, want 0 after fatal row iteration", got)
	}
}

func TestWriteGroupBatchDeadlineBoundsAdmissionWithPendingCallers(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "bounded-batch-admission.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	if _, err := db.ExecContext(ctx, `CREATE TABLE bounded_batch (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create bounded batch table: %v", err)
	}
	first, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin first caller: %v", err)
	}
	cleanupWriteTx(t, first)
	if _, err := first.ExecContext(ctx, `INSERT INTO bounded_batch (id) VALUES (1)`); err != nil {
		t.Fatalf("insert first row: %v", err)
	}
	type beginResult struct {
		tx  *Tx
		err error
	}
	beginQueued := func() (<-chan beginResult, <-chan struct{}) {
		queued := make(chan struct{})
		result := make(chan beginResult, 1)
		queuedCtx, cancelQueued := context.WithCancel(ctx)
		t.Cleanup(cancelQueued)
		queuedCtx = WithWriteQueueObserver(queuedCtx, func() { close(queued) })
		go func() {
			tx, err := db.BeginWriteTx(queuedCtx)
			result <- beginResult{tx: tx, err: err}
		}()
		select {
		case <-queued:
		case <-time.After(time.Second):
			t.Fatal("caller was not admitted to the writer queue")
		}
		return result, queued
	}
	secondResult, _ := beginQueued()
	firstCommit := make(chan error, 1)
	go func() { firstCommit <- first.Commit() }()
	second := <-secondResult
	if second.err != nil {
		t.Fatalf("begin second caller: %v", second.err)
	}
	cleanupWriteTx(t, second.tx)
	if _, err := second.tx.ExecContext(ctx, `INSERT INTO bounded_batch (id) VALUES (2)`); err != nil {
		t.Fatalf("insert second row: %v", err)
	}
	thirdResult, _ := beginQueued()
	// The timer starts at the first RELEASE while the second caller is still
	// active. Keep later callers queued beyond that deadline before finishing it.
	time.Sleep(20 * writeBatchDelay)
	fourthResult, _ := beginQueued()
	secondCommit := make(chan error, 1)
	go func() { secondCommit <- second.tx.Commit() }()
	for _, item := range []struct {
		name   string
		result <-chan error
	}{{name: "first", result: firstCommit}, {name: "second", result: secondCommit}} {
		select {
		case err := <-item.result:
			if err != nil {
				t.Errorf("commit %s caller: %v", item.name, err)
			}
		case <-time.After(time.Second):
			t.Errorf("%s batch caller did not commit while later callers remained queued", item.name)
		}
	}
	for _, item := range []struct {
		name   string
		result <-chan beginResult
	}{{name: "third", result: thirdResult}, {name: "fourth", result: fourthResult}} {
		select {
		case got := <-item.result:
			if got.err != nil {
				t.Errorf("begin %s caller after batch deadline: %v", item.name, got.err)
				continue
			}
			cleanupWriteTx(t, got.tx)
			if err := got.tx.Rollback(); err != nil {
				t.Errorf("rollback %s caller: %v", item.name, err)
			}
		case <-time.After(time.Second):
			t.Errorf("%s caller did not enter the next batch", item.name)
		}
	}
}

func TestWriteGroupFailedCommitFailsEveryCallerAndPublishesNoCommit(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "failed-group-commit.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	for _, query := range []string{
		`CREATE TABLE parent (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE child (parent_id INTEGER NOT NULL REFERENCES parent(id) DEFERRABLE INITIALLY DEFERRED)`,
		`INSERT INTO parent (id) VALUES (1)`,
	} {
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatalf("prepare deferred constraint fixture: %v", err)
		}
	}

	first, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin first caller: %v", err)
	}
	cleanupWriteTx(t, first)
	if _, err := first.ExecContext(ctx, `INSERT INTO child (parent_id) VALUES (99)`); err != nil {
		t.Fatalf("write deferred invalid row: %v", err)
	}
	secondResult := make(chan struct {
		tx  *Tx
		err error
	}, 1)
	secondStarted := make(chan struct{})
	go func() {
		close(secondStarted)
		tx, err := db.BeginWriteTx(ctx)
		secondResult <- struct {
			tx  *Tx
			err error
		}{tx: tx, err: err}
	}()
	<-secondStarted
	time.Sleep(10 * time.Millisecond)
	firstCommit := make(chan error, 1)
	go func() { firstCommit <- first.Commit() }()
	second := <-secondResult
	if second.err != nil {
		t.Fatalf("begin second caller: %v", second.err)
	}
	cleanupWriteTx(t, second.tx)
	if _, err := second.tx.ExecContext(ctx, `INSERT INTO child (parent_id) VALUES (1)`); err != nil {
		t.Fatalf("write second caller row: %v", err)
	}
	secondCommit := make(chan error, 1)
	go func() { secondCommit <- second.tx.Commit() }()
	if err := <-firstCommit; err == nil {
		t.Fatal("first caller reported success after the group's COMMIT failed")
	}
	if err := <-secondCommit; err == nil {
		t.Fatal("second caller reported success after the group's COMMIT failed")
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM child`).Scan(&count); err != nil {
		t.Fatalf("read after failed group: %v", err)
	}
	if count != 0 {
		t.Fatalf("rows after failed group = %d, want 0", count)
	}
}

func TestWriteClosureRejectsNestedWritePromptly(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "nested-write.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	if _, err := db.ExecContext(ctx, `CREATE TABLE nested_writes (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create nested write table: %v", err)
	}
	closureCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	err = db.WithWriteTx(closureCtx, func(writeCtx context.Context, tx *Tx) error {
		if _, err := tx.ExecContext(writeCtx, `INSERT INTO nested_writes (id) VALUES (1)`); err != nil {
			return err
		}
		nestedErr := db.WithWriteTx(writeCtx, func(context.Context, *Tx) error { return nil })
		if !errors.Is(nestedErr, ErrNestedWrite) {
			return fmt.Errorf("nested write error = %w, want %w", nestedErr, ErrNestedWrite)
		}
		if _, err := db.ExecContext(writeCtx, `INSERT INTO nested_writes (id) VALUES (2)`); !errors.Is(err, ErrNestedWrite) {
			return fmt.Errorf("nested DB exec error = %w, want %w", err, ErrNestedWrite)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("complete outer write: %v", err)
	}
}

func TestWriteClosureContextIsNoLongerNestedAfterClosureReturns(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "nested-write-context-scope.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	if _, err := db.ExecContext(ctx, `CREATE TABLE nested_write_context_scope (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create nested-write table: %v", err)
	}

	var closureCtx context.Context
	if err := db.WithWriteTx(ctx, func(writeCtx context.Context, tx *Tx) error {
		//nolint:fatcontext // Retaining the closure context verifies its scope closes after return.
		closureCtx = writeCtx
		_, err := tx.ExecContext(writeCtx, `INSERT INTO nested_write_context_scope (id) VALUES (1)`)
		return err
	}); err != nil {
		t.Fatalf("complete write closure: %v", err)
	}
	if _, err := db.ExecContext(closureCtx, `INSERT INTO nested_write_context_scope (id) VALUES (2)`); err != nil {
		t.Fatalf("write with the returned closure context: %v", err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM nested_write_context_scope`).Scan(&count); err != nil {
		t.Fatalf("count nested-write rows: %v", err)
	}
	if count != 2 {
		t.Fatalf("nested-write rows = %d, want 2", count)
	}
}

func TestWithWriteTxRollsBackWhenClosureLeavesRowsOpen(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "write-closure-open-rows.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	err = db.WithWriteTx(ctx, func(writeCtx context.Context, tx *Tx) error {
		cleanupWriteTx(t, tx)
		rows, err := tx.QueryContext(writeCtx, `SELECT 1 UNION ALL SELECT 2`)
		if err != nil {
			return fmt.Errorf("query in write closure: %w", err)
		}
		if !rows.Next() {
			return fmt.Errorf("first row missing: %w", rows.Err())
		}
		return nil
	})
	if !errors.Is(err, ErrRowsOpen) {
		t.Fatalf("WithWriteTx with open rows = %v, want ErrRowsOpen", err)
	}

	secondDone := make(chan error, 1)
	go func() {
		tx, err := db.BeginWriteTx(context.Background())
		if err == nil {
			err = tx.Commit()
		}
		secondDone <- err
	}()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("second write transaction: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("second write transaction did not commit within one second")
	}
}

func TestWriteCommandDuringOpenRowsReturnsErrorWithoutTruncatingRows(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "write-with-open-rows.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin write transaction: %v", err)
	}
	cleanupWriteTx(t, tx)
	rows, err := tx.QueryContext(ctx, `SELECT 1 UNION ALL SELECT 2`)
	if err != nil {
		t.Fatalf("query rows: %v", err)
	}
	if !rows.Next() {
		t.Fatalf("first row missing: %v", rows.Err())
	}
	if _, err := tx.ExecContext(ctx, `CREATE TABLE should_not_run (id INTEGER)`); err == nil {
		t.Fatal("ExecContext during open rows succeeded")
	}
	if err := tx.Commit(); !errors.Is(err, ErrRowsOpen) {
		t.Fatalf("Commit during open rows = %v, want ErrRowsOpen", err)
	}
	if !rows.Next() {
		t.Fatalf("second row was truncated by rejected write command: %v", rows.Err())
	}
	if rows.Next() {
		t.Fatal("query returned more than two rows")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read query rows: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close query rows: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit after rows closed: %v", err)
	}
}

func TestWriteClosuresAllowConcurrentWritesWithSharedBackgroundContext(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "concurrent-shared-context-writes.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	if _, err := db.ExecContext(ctx, `CREATE TABLE shared_context_writes (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create shared context table: %v", err)
	}

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	t.Cleanup(release)
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- db.WithWriteTx(ctx, func(writeCtx context.Context, tx *Tx) error {
			if _, err := tx.ExecContext(writeCtx, `INSERT INTO shared_context_writes (id) VALUES (1)`); err != nil {
				return err
			}
			close(firstStarted)
			<-releaseFirst
			return nil
		})
	}()
	select {
	case <-firstStarted:
	case <-time.After(time.Second):
		t.Fatal("first write closure did not start")
	}

	secondAttempted := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		close(secondAttempted)
		secondDone <- db.WithWriteTx(ctx, func(writeCtx context.Context, tx *Tx) error {
			_, err := tx.ExecContext(writeCtx, `INSERT INTO shared_context_writes (id) VALUES (2)`)
			return err
		})
	}()
	<-secondAttempted
	var secondErr error
	completedEarly := false
	select {
	case secondErr = <-secondDone:
		completedEarly = true
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("complete first write closure: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("first write closure did not finish")
	}
	if completedEarly {
		if errors.Is(secondErr, ErrNestedWrite) {
			t.Fatalf("independent write sharing context.Background() was rejected as nested: %v", secondErr)
		}
		t.Fatalf("second write returned before the first closure finished: %v", secondErr)
	}
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("complete second write closure: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("second write closure did not commit")
	}

	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM shared_context_writes`).Scan(&count); err != nil {
		t.Fatalf("count shared context writes: %v", err)
	}
	if count != 2 {
		t.Fatalf("shared context write count = %d, want 2", count)
	}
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

func TestSQLiteJSONEachArrayMembershipPreservesTypesAndEmptyArrays(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "array-membership.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	for _, test := range []struct {
		name  string
		array any
		value any
		want  sql.NullBool
	}{
		{name: "64-bit integer", array: []int64{9_007_199_254_740_992, 9_007_199_254_740_993}, value: int64(9_007_199_254_740_993), want: sql.NullBool{Bool: true, Valid: true}},
		{name: "distinct 64-bit integer", array: []int64{9_007_199_254_740_992, 9_007_199_254_740_993}, value: int64(9_007_199_254_740_994), want: sql.NullBool{Bool: false, Valid: true}},
		{name: "empty", array: []int64{}, value: int64(42), want: sql.NullBool{Bool: false, Valid: true}},
		{name: "text", array: []string{"alpha", "beta"}, value: "beta", want: sql.NullBool{Bool: true, Valid: true}},
		{name: "null element", array: `[null,1]`, value: int64(2), want: sql.NullBool{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var got sql.NullBool
			if err := db.QueryRowContext(context.Background(), `SELECT ? IN (SELECT value FROM json_each(CAST(? AS TEXT)))`, test.value, test.array).Scan(&got); err != nil {
				t.Fatalf("query array membership: %v", err)
			}
			if got != test.want {
				t.Fatalf("array membership = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestSQLiteArgsEncodeArrayJSONAndPostgresTimestamps(t *testing.T) {
	when := time.Unix(1_700_000_000, 123_456_000).UTC()
	got, err := sqliteArgs([]any{
		[]int64{9_007_199_254_740_993, 17},
		[]int64{},
		[]int16{1, 2},
		[]string{"first", "second"},
		[]string(nil),
		[]bool{true, false},
		[][]byte{{0x01, 0x02}, {0xff}},
		pgtype.Timestamptz{Time: when, Valid: true},
		pgtype.Timestamptz{},
		pgtype.Interval{Microseconds: time.Minute.Microseconds(), Valid: true},
		pgtype.Interval{},
	})
	if err != nil {
		t.Fatalf("sqliteArgs(): %v", err)
	}
	want := []any{
		`[9007199254740993,17]`,
		`[]`,
		`[1,2]`,
		`["first","second"]`,
		nil,
		`[true,false]`,
		`["AQI=","/w=="]`,
		when.UnixMicro(),
		nil,
		time.Minute.Microseconds(),
		nil,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sqliteArgs() = %#v, want %#v", got, want)
	}
}

func TestSQLiteArgsRejectsCalendarIntervalsAndPropagatesError(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "calendar-interval.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	_, err = db.ExecContext(context.Background(), `SELECT ?`, pgtype.Interval{Months: 1, Valid: true})
	if err == nil || !strings.Contains(err.Error(), "calendar interval") {
		t.Fatalf("execute with calendar interval error = %v, want unsupported calendar interval", err)
	}
}

func TestSQLiteGreatestAndLeastIgnoreNullsAndPreserveInt64(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "extrema.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	const lower int64 = 9007199254740992
	const upper int64 = 9007199254740993
	var greatest, least int64
	if err := db.QueryRowContext(context.Background(), `SELECT sqlite_greatest(?, ?, ?), sqlite_least(?, ?, ?)`, lower, nil, upper, upper, nil, lower).Scan(&greatest, &least); err != nil {
		t.Fatalf("query integer extrema: %v", err)
	}
	if greatest != upper || least != lower {
		t.Fatalf("extrema = %d/%d, want %d/%d", greatest, least, upper, lower)
	}

	var nullGreatest, nullLeast sql.NullInt64
	if err := db.QueryRowContext(context.Background(), `SELECT sqlite_greatest(NULL, NULL), sqlite_least(NULL, NULL)`).Scan(&nullGreatest, &nullLeast); err != nil {
		t.Fatalf("query all-NULL extrema: %v", err)
	}
	if nullGreatest.Valid || nullLeast.Valid {
		t.Fatalf("all-NULL extrema = %#v/%#v, want NULL/NULL", nullGreatest, nullLeast)
	}
}

func TestSQLiteUnescapeLikeMatchesLiteralSearchTerms(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "unescape-like.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	var got string
	if err := db.QueryRowContext(context.Background(), `SELECT sqlite_unescape_like(?)`, `literal\%\_\\`).Scan(&got); err != nil {
		t.Fatalf("unescape SQLite LIKE query: %v", err)
	}
	if want := `literal%_\`; got != want {
		t.Fatalf("unescaped search term = %q, want %q", got, want)
	}
	var nullValue sql.NullString
	if err := db.QueryRowContext(context.Background(), `SELECT sqlite_unescape_like(NULL)`).Scan(&nullValue); err != nil {
		t.Fatalf("unescape NULL LIKE query: %v", err)
	}
	if nullValue.Valid {
		t.Fatalf("unescaped NULL = %#v, want NULL", nullValue)
	}
}

func TestSQLiteRowsScanIntegerMicrosecondsIntoPostgresTimestamp(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "timestamp-scan.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	want := time.Date(2026, time.December, 3, 12, 34, 56, 789123000, time.FixedZone("test", 3600)).UTC()
	var got pgtype.Timestamptz
	if err := db.QueryRowContext(context.Background(), `SELECT ?`, want.UnixMicro()).Scan(&got); err != nil {
		t.Fatalf("scan timestamp: %v", err)
	}
	if !got.Valid || !got.Time.Equal(want) || got.InfinityModifier != pgtype.Finite {
		t.Fatalf("timestamp = %#v, want finite valid %s", got, want)
	}

	got = pgtype.Timestamptz{Time: want, Valid: true}
	if err := db.QueryRowContext(context.Background(), `SELECT NULL`).Scan(&got); err != nil {
		t.Fatalf("scan nullable timestamp: %v", err)
	}
	if got.Valid {
		t.Fatalf("NULL timestamp = %#v, want invalid", got)
	}
}

func TestSQLiteRowsScanPostgresTimestampInfinities(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "timestamp-infinity-scan.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	for _, test := range []struct {
		name     string
		value    int64
		modifier pgtype.InfinityModifier
	}{
		{name: "positive", value: math.MaxInt64, modifier: pgtype.Infinity},
		{name: "negative", value: math.MinInt64, modifier: pgtype.NegativeInfinity},
	} {
		t.Run(test.name, func(t *testing.T) {
			var got pgtype.Timestamptz
			if err := db.QueryRowContext(context.Background(), `SELECT ?`, test.value).Scan(&got); err != nil {
				t.Fatalf("scan timestamp infinity: %v", err)
			}
			if !got.Valid || got.InfinityModifier != test.modifier || !got.Time.IsZero() {
				t.Fatalf("timestamp infinity = %#v, want valid zero time with modifier %v", got, test.modifier)
			}
		})
	}
}

func TestSQLiteArgsPreservePostgresTimestampInfinities(t *testing.T) {
	positive := pgtype.Timestamptz{InfinityModifier: pgtype.Infinity, Valid: true}
	negative := pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true}
	got, err := sqliteArgs([]any{
		positive,
		&positive,
		negative,
		&negative,
		sql.Named("positive", positive),
		sql.Named("negative", &negative),
	})
	if err != nil {
		t.Fatalf("sqliteArgs(): %v", err)
	}
	want := []any{
		int64(math.MaxInt64), int64(math.MaxInt64), int64(math.MinInt64), int64(math.MinInt64),
		sql.Named("positive", int64(math.MaxInt64)), sql.Named("negative", int64(math.MinInt64)),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sqliteArgs() = %#v, want %#v", got, want)
	}
}

func TestSQLiteNowAndBoundTimeShareOrderedIntegerMicroseconds(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "timestamp-order.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE timestamp_order (source TEXT NOT NULL, happened_at INTEGER NOT NULL)`); err != nil {
		t.Fatalf("create timestamp table: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO timestamp_order(source, happened_at) VALUES ('now', sqlite_now_unix_micros())`); err != nil {
		t.Fatalf("insert query clock: %v", err)
	}
	bound := time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond)
	if _, err := db.ExecContext(ctx, `INSERT INTO timestamp_order(source, happened_at) VALUES ('bound', ?)`, bound); err != nil {
		t.Fatalf("insert bound time: %v", err)
	}
	rows, err := db.QueryContext(ctx, `SELECT source, happened_at FROM timestamp_order ORDER BY happened_at`)
	if err != nil {
		t.Fatalf("order timestamp rows: %v", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close timestamp rows: %v", err)
		}
	}()
	var sources []string
	var values []int64
	for rows.Next() {
		var source string
		var value int64
		if err := rows.Scan(&source, &value); err != nil {
			t.Fatalf("scan timestamp row: %v", err)
		}
		sources = append(sources, source)
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read timestamp rows: %v", err)
	}
	if len(sources) != 2 || sources[0] != "now" || sources[1] != "bound" {
		t.Fatalf("timestamp order = %v, want [now bound]", sources)
	}
	if values[1] != bound.UnixMicro() || values[0] >= values[1] {
		t.Fatalf("timestamp micros = %v, bound = %d", values, bound.UnixMicro())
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
		_, err := Open(helperDatabasePath(t, "store.db"), testKey(), Options{})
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

	output, err := runSQLiteHelperProcess(t, "TestOpenEnforcesSingleProcessPerDatabase", filepath.Dir(path), helperEnv+"=1")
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

func TestCloseKeepsProcessLockWhileRowsAreActive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	h, err := Open(path, testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.ExecContext(context.Background(), `CREATE TABLE shutdown_lock_test (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ExecContext(context.Background(), `INSERT INTO shutdown_lock_test(id) VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	rows, err := h.QueryContext(context.Background(), `SELECT id FROM shutdown_lock_test`)
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		closeTestRows(t, rows)
		t.Fatalf("read active row: %v", rows.Err())
	}
	var id int
	if err := rows.Scan(&id); err != nil {
		closeTestRows(t, rows)
		t.Fatal(err)
	}
	if id != 1 {
		closeTestRows(t, rows)
		t.Fatalf("active row id = %d, want 1", id)
	}

	closeStarted := make(chan struct{})
	closeDone := make(chan error, 1)
	go func() {
		close(closeStarted)
		closeDone <- h.Close()
	}()
	<-closeStarted
	select {
	case err := <-closeDone:
		t.Fatalf("Close() returned while rows still held a connection: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	output, err := runSQLiteHelperProcess(t, "TestOpenEnforcesSingleProcessPerDatabase", filepath.Dir(path), "TEAGRAM_SQLITE_LOCK_HELPER=1")
	if err != nil {
		closeTestRows(t, rows)
		t.Fatalf("second-process open helper failed during shutdown: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "already open") || !strings.Contains(string(output), strconv.Itoa(os.Getpid())) {
		closeTestRows(t, rows)
		t.Fatalf("second-process error during shutdown = %q, want holder PID %d", output, os.Getpid())
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close() after rows closed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close() remained blocked after rows closed")
	}
}

func TestRowsErrCanRaceWithClose(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "store.db"), testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestDB(t, h)

	for iteration := range 50 {
		rows, err := h.QueryContext(context.Background(), `SELECT 1`)
		if err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var inspectors sync.WaitGroup
		for range 4 {
			inspectors.Go(func() {
				<-start
				for range 100 {
					if err := rows.Err(); err != nil {
						t.Errorf("Rows.Err() at iteration %d: %v", iteration, err)
					}
				}
			})
		}
		closeDone := make(chan error, 1)
		go func() {
			<-start
			closeDone <- rows.Close()
		}()
		close(start)
		inspectors.Wait()
		if err := <-closeDone; err != nil {
			t.Fatalf("close rows at iteration %d: %v", iteration, err)
		}
	}

	for iteration := range 50 {
		rows, err := h.WriteQueryContext(context.Background(), `INSERT INTO users(id, kind) VALUES (1, 'human') RETURNING id`)
		if err != nil {
			t.Fatalf("open writer rows at iteration %d: %v", iteration, err)
		}
		if !rows.Next() {
			t.Fatalf("writer rows at iteration %d returned no row: %v", iteration, rows.Err())
		}
		var userID int64
		if err := rows.Scan(&userID); err != nil {
			t.Fatalf("scan writer row at iteration %d: %v", iteration, err)
		}
		start := make(chan struct{})
		var inspectors sync.WaitGroup
		for range 4 {
			inspectors.Go(func() {
				<-start
				for range 100 {
					if err := rows.Err(); err != nil && !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "server administrator election is open") {
						t.Errorf("writer Rows.Err() at iteration %d: %v", iteration, err)
					}
				}
			})
		}
		closeDone := make(chan error, 1)
		go func() {
			<-start
			closeDone <- rows.Close()
		}()
		close(start)
		inspectors.Wait()
		if err := <-closeDone; err == nil || !strings.Contains(err.Error(), "server administrator election is open") {
			t.Fatalf("close writer rows at iteration %d: %v, want election commit failure", iteration, err)
		}
		if err := rows.Err(); err == nil || !strings.Contains(err.Error(), "server administrator election is open") {
			t.Fatalf("writer Rows.Err() after close at iteration %d: %v, want election commit failure", iteration, err)
		}
	}
}

func TestWriteQueryEarlyCloseKeepsSuccessfulErrAndInsert(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "store.db"), testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestDB(t, h)

	for iteration := range 50 {
		userID := int64(iteration + 1)
		rows, err := h.WriteQueryContext(context.Background(), `INSERT INTO users(id, kind) VALUES (?, 'bot') RETURNING id`, userID)
		if err != nil {
			t.Fatalf("open writer rows at iteration %d: %v", iteration, err)
		}
		if !rows.Next() {
			t.Fatalf("writer rows at iteration %d returned no row: %v", iteration, rows.Err())
		}
		var returnedID int64
		if err := rows.Scan(&returnedID); err != nil {
			t.Fatalf("scan writer row at iteration %d: %v", iteration, err)
		}
		if returnedID != userID {
			t.Fatalf("returned user id at iteration %d = %d, want %d", iteration, returnedID, userID)
		}
		if err := rows.Close(); err != nil {
			t.Fatalf("close writer rows at iteration %d: %v", iteration, err)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("writer Rows.Err() after successful close at iteration %d: %v", iteration, err)
		}

		var persistedID int64
		if err := h.QueryRowContext(context.Background(), `SELECT id FROM users WHERE id = ?`, userID).Scan(&persistedID); err != nil {
			t.Fatalf("read inserted user at iteration %d: %v", iteration, err)
		}
		if persistedID != userID {
			t.Fatalf("persisted user id at iteration %d = %d, want %d", iteration, persistedID, userID)
		}
	}
}

func TestReaderRowsPreserveCancellationDuringIteration(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "store.db"), testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestDB(t, h)

	for iteration := range 50 {
		ctx, cancel := context.WithCancel(context.Background())
		rows, err := h.QueryContext(ctx, `
			WITH RECURSIVE sequence(value) AS (
				SELECT 1
				UNION ALL SELECT value + 1 FROM sequence WHERE value < 10000
			)
			SELECT value FROM sequence
		`)
		if err != nil {
			cancel()
			t.Fatalf("open reader rows at iteration %d: %v", iteration, err)
		}
		if !rows.Next() {
			cancel()
			closeTestRows(t, rows)
			t.Fatalf("reader rows at iteration %d returned no first row: %v", iteration, rows.Err())
		}
		var value int64
		if err := rows.Scan(&value); err != nil {
			cancel()
			closeTestRows(t, rows)
			t.Fatalf("scan first reader row at iteration %d: %v", iteration, err)
		}
		if value != 1 {
			cancel()
			closeTestRows(t, rows)
			t.Fatalf("first reader value at iteration %d = %d, want 1", iteration, value)
		}

		cancel()
		for rows.Next() {
			if err := rows.Scan(&value); err != nil {
				closeTestRows(t, rows)
				t.Fatalf("scan reader row at iteration %d: %v", iteration, err)
			}
			if value == 10000 {
				closeTestRows(t, rows)
				t.Fatalf("reader query completed after cancellation at iteration %d", iteration)
			}
		}
		if err := rows.Close(); err != nil {
			t.Fatalf("close canceled reader rows at iteration %d: %v", iteration, err)
		}
		if err := rows.Err(); !errors.Is(err, context.Canceled) {
			t.Fatalf("reader Rows.Err() after cancellation at iteration %d: %v, want context.Canceled", iteration, err)
		}
	}
}

func TestRowsErrIgnoresCancellationAfterIterationCompletes(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "store.db"), testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestDB(t, h)

	t.Run("reader", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		rows, err := h.QueryContext(ctx, `SELECT 1 UNION ALL SELECT 2`)
		if err != nil {
			cancel()
			t.Fatalf("open reader rows: %v", err)
		}
		var count int
		for rows.Next() {
			var value int
			if err := rows.Scan(&value); err != nil {
				cancel()
				closeTestRows(t, rows)
				t.Fatalf("scan reader row: %v", err)
			}
			count++
		}
		if count != 2 {
			cancel()
			closeTestRows(t, rows)
			t.Fatalf("reader returned %d rows, want 2", count)
		}
		if err := rows.Err(); err != nil {
			cancel()
			t.Fatalf("reader Rows.Err() after iteration: %v", err)
		}

		cancel()
		if err := rows.Close(); err != nil {
			t.Fatalf("close exhausted reader rows: %v", err)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("reader Rows.Err() after later cancellation: %v", err)
		}
	})

	t.Run("writer returning", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		const userID int64 = 9876543
		rows, err := h.WriteQueryContext(ctx, `INSERT INTO users(id, kind) VALUES (?, 'bot') RETURNING id`, userID)
		if err != nil {
			cancel()
			t.Fatalf("open writer rows: %v", err)
		}
		if !rows.Next() {
			cancel()
			closeTestRows(t, rows)
			t.Fatalf("writer rows returned no row: %v", rows.Err())
		}
		var returnedID int64
		if err := rows.Scan(&returnedID); err != nil {
			cancel()
			closeTestRows(t, rows)
			t.Fatalf("scan writer row: %v", err)
		}
		if returnedID != userID {
			cancel()
			closeTestRows(t, rows)
			t.Fatalf("returned user id = %d, want %d", returnedID, userID)
		}
		if rows.Next() {
			cancel()
			closeTestRows(t, rows)
			t.Fatal("writer RETURNING query returned more than one row")
		}
		if err := rows.Err(); err != nil {
			cancel()
			t.Fatalf("writer Rows.Err() after iteration: %v", err)
		}

		cancel()
		if err := rows.Close(); err != nil {
			t.Fatalf("close exhausted writer rows: %v", err)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("writer Rows.Err() after later cancellation: %v", err)
		}

		var persistedID int64
		if err := h.QueryRowContext(context.Background(), `SELECT id FROM users WHERE id = ?`, userID).Scan(&persistedID); err != nil {
			t.Fatalf("read inserted user: %v", err)
		}
		if persistedID != userID {
			t.Fatalf("persisted user id = %d, want %d", persistedID, userID)
		}
	})
}

func TestWriterRowsCleanupErrorIsRecordedBeforeDBClose(t *testing.T) {
	cleanupErr := errors.New("writer rows close failed")
	pool := sql.OpenDB(&rowsCloseErrorConnector{closeErr: cleanupErr})
	pool.SetMaxOpenConns(1)
	db := &DB{writer: pool, reader: pool}
	db.lifecycleCond = sync.NewCond(&db.lifecycleMu)
	tx, err := db.BeginWriteTx(context.Background())
	if err != nil {
		t.Fatalf("begin writer transaction: %v", err)
	}
	rows, err := tx.QueryContext(context.Background(), `SELECT 1`)
	if err != nil {
		t.Fatalf("query writer rows: %v", err)
	}
	actualRelease := tx.release
	releaseStarted := make(chan struct{})
	allowRelease := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(allowRelease) })
	}
	tx.release = func() {
		actualRelease()
		close(releaseStarted)
		<-allowRelease
	}
	rows.finishTransaction = func(error) error { return tx.Commit() }
	defer release()

	closeDone := make(chan error, 1)
	go func() { closeDone <- db.Close() }()
	select {
	case err := <-closeDone:
		t.Fatalf("DB.Close() returned while writer rows held the transaction: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	rowsCloseDone := make(chan error, 1)
	go func() { rowsCloseDone <- rows.Close() }()
	select {
	case <-releaseStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("writer rows did not release their transaction")
	}
	select {
	case err := <-closeDone:
		if !errors.Is(err, cleanupErr) {
			t.Fatalf("DB.Close() error = %v, want writer rows cleanup error %v", err, cleanupErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("DB.Close() remained blocked after writer transaction release")
	}
	release()
	if err := <-rowsCloseDone; !errors.Is(err, cleanupErr) {
		t.Fatalf("writer Rows.Close() error = %v, want %v", err, cleanupErr)
	}
}

func TestGroupedRollbackReportsFatalRowsCloseAndOuterRollbackErrors(t *testing.T) {
	rollbackErr := errors.New("outer rollback failed")
	queryStarted := make(chan struct{})
	releaseQuery := make(chan struct{})
	close(releaseQuery)
	outerRollbackStarted := make(chan struct{})
	releaseOuterRollback := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseOuterRollback) }) }
	defer release()

	db, err := Open(filepath.Join(t.TempDir(), "fatal-rows-close-rollback.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	if err := db.writer.Close(); err != nil {
		t.Fatalf("close original writer pool: %v", err)
	}
	connector := &blockingExecConnector{
		blocks: map[string]blockingExec{
			"ROLLBACK": {started: outerRollbackStarted, release: releaseOuterRollback, execErr: rollbackErr},
		},
		queryBlocks: map[string]blockingQuery{
			"OPEN ROWS": {started: queryStarted, release: releaseQuery, closeErr: sqlite3.IOERR},
		},
	}
	db.writer = sql.OpenDB(connector)
	db.writer.SetMaxOpenConns(1)
	db.serverAdminGuard = false
	closeCalled := false
	t.Cleanup(func() {
		if closeCalled {
			return
		}
		release()
		if err := db.Close(); err != nil && !errors.Is(err, sqlite3.IOERR) && !errors.Is(err, rollbackErr) {
			t.Errorf("close SQLite database during cleanup: %v", err)
		}
	})

	tx, err := db.BeginWriteTx(context.Background())
	if err != nil {
		t.Fatalf("begin grouped write: %v", err)
	}
	rows, err := tx.QueryContext(context.Background(), "OPEN ROWS")
	if err != nil {
		t.Fatalf("query open writer rows: %v", err)
	}
	if rows == nil {
		t.Fatal("query open writer rows returned nil rows")
	}
	select {
	case <-queryStarted:
	case <-time.After(time.Second):
		t.Fatal("open-row query did not reach the driver")
	}

	rollbackDone := make(chan error, 1)
	go func() { rollbackDone <- tx.Rollback() }()
	select {
	case <-outerRollbackStarted:
	case <-time.After(time.Second):
		t.Fatal("outer rollback did not start after the fatal rows close")
	}
	release()
	select {
	case err := <-rollbackDone:
		if !errors.Is(err, sqlite3.IOERR) || !errors.Is(err, rollbackErr) {
			t.Fatalf("Rollback() error = %v, want rows-close IOERR and outer rollback error", err)
		}
	case <-time.After(time.Second):
		t.Fatal("rollback waiter did not finish after releasing outer rollback")
	}

	closeErr := db.Close()
	closeCalled = true
	if !errors.Is(closeErr, sqlite3.IOERR) || !errors.Is(closeErr, rollbackErr) {
		t.Fatalf("DB.Close() error = %v, want rows-close IOERR and outer rollback error", closeErr)
	}
}

func TestGroupedRowsCloseRecordsFatalDriverCloseBeforeQueuedRollback(t *testing.T) {
	queryStarted := make(chan struct{})
	releaseQuery := make(chan struct{})
	close(releaseQuery)
	outerRollbackStarted := make(chan struct{})
	releaseOuterRollback := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseOuterRollback) }) }
	defer release()

	db, err := Open(filepath.Join(t.TempDir(), "fatal-rows-close-queued-rollback.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	if err := db.writer.Close(); err != nil {
		t.Fatalf("close original writer pool: %v", err)
	}
	db.writer = sql.OpenDB(&blockingExecConnector{
		blocks: map[string]blockingExec{
			"ROLLBACK": {started: outerRollbackStarted, release: releaseOuterRollback},
		},
		queryBlocks: map[string]blockingQuery{
			"OPEN ROWS": {started: queryStarted, release: releaseQuery, closeErr: sqlite3.IOERR},
		},
	})
	db.writer.SetMaxOpenConns(1)
	db.serverAdminGuard = false
	closeCalled := false
	t.Cleanup(func() {
		if closeCalled {
			return
		}
		release()
		if err := db.Close(); err != nil && !errors.Is(err, sqlite3.IOERR) {
			t.Errorf("close SQLite database during cleanup: %v", err)
		}
	})

	tx, err := db.BeginWriteTx(context.Background())
	if err != nil {
		t.Fatalf("begin grouped write: %v", err)
	}
	rows, err := tx.QueryContext(context.Background(), "OPEN ROWS")
	if err != nil {
		t.Fatalf("query open writer rows: %v", err)
	}
	select {
	case <-queryStarted:
	case <-time.After(time.Second):
		t.Fatal("open-row query did not reach the driver")
	}

	rowsCloseDone := make(chan error, 1)
	go func() { rowsCloseDone <- rows.Close() }()
	select {
	case <-outerRollbackStarted:
	case <-time.After(time.Second):
		t.Fatal("outer rollback did not start after the fatal rows close")
	}

	rollbackDone := make(chan error, 1)
	go func() { rollbackDone <- tx.Rollback() }()
	groupedBackend, ok := tx.backend.(groupedTxBackend)
	if !ok {
		t.Fatal("write transaction does not use the grouped backend")
	}
	waitForGroupedCommandCount(t, groupedBackend.tx, 1)

	closeDone := make(chan error, 1)
	go func() { closeDone <- db.Close() }()
	release()

	select {
	case err := <-rowsCloseDone:
		if !errors.Is(err, sqlite3.IOERR) {
			t.Fatalf("Rows.Close() error = %v, want SQLITE_IOERR", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Rows.Close() did not finish after releasing outer rollback")
	}
	select {
	case err := <-rollbackDone:
		if !errors.Is(err, sqlite3.IOERR) {
			t.Fatalf("Rollback() error = %v, want SQLITE_IOERR cleanup error", err)
		}
	case <-time.After(time.Second):
		t.Fatal("rollback waiter did not finish after releasing outer rollback")
	}
	select {
	case err := <-closeDone:
		closeCalled = true
		if !errors.Is(err, sqlite3.IOERR) {
			t.Fatalf("DB.Close() error = %v, want SQLITE_IOERR cleanup error", err)
		}
	case <-time.After(time.Second):
		t.Fatal("DB.Close() did not finish after rows and rollback cleanup")
	}
}

func TestCloseKeepsProcessLockWhileTransactionIsActive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	h, err := Open(path, testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.ExecContext(context.Background(), `CREATE TABLE shutdown_tx_lock_test (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	tx, err := h.BeginWriteTx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	txActive := true
	closeStarted := make(chan struct{})
	closeDone := make(chan error, 1)
	go func() {
		close(closeStarted)
		closeDone <- h.Close()
	}()
	defer func() {
		if txActive {
			if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
				t.Errorf("rollback transaction after test failure: %v", err)
			}
			select {
			case err := <-closeDone:
				if err != nil {
					t.Errorf("Close() after transaction rollback: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("Close() remained blocked after transaction rollback")
			}
		}
	}()
	<-closeStarted
	select {
	case err := <-closeDone:
		t.Fatalf("Close() returned while a transaction still held a connection: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := tx.ExecContext(context.Background(), `INSERT INTO shutdown_tx_lock_test(id) VALUES (1)`); err != nil {
		t.Fatalf("transaction could not use its connection while Close was waiting: %v", err)
	}

	assertSecondProcessOpenFails(t, path)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	txActive = false
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close() after transaction commit: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close() remained blocked after transaction commit")
	}
}

func TestOpenRejectsHardLinkedDatabaseAliasAcrossProcesses(t *testing.T) {
	const helperEnv = "TEAGRAM_SQLITE_HARDLINK_HELPER"
	if os.Getenv(helperEnv) == "1" {
		_, err := Open(helperDatabasePath(t, "store-alias.db"), testKey(), Options{})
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

	output, err := runSQLiteHelperProcess(t, "TestOpenRejectsHardLinkedDatabaseAliasAcrossProcesses", dir, helperEnv+"=1")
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

func TestOpenWrongKeyPreservesUncheckpointedWAL(t *testing.T) {
	const helperEnv = "TEAGRAM_SQLITE_UNCLEAN_SHUTDOWN_HELPER"
	if os.Getenv(helperEnv) == "1" {
		h, err := Open(helperDatabasePath(t, "store.db"), testKey(), Options{})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		if _, err := h.ExecContext(context.Background(), `CREATE TABLE unclean_shutdown_marker (id INTEGER PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		for id := range 3 {
			value := fmt.Sprintf("marker-%d", id+1)
			if _, err := h.ExecContext(context.Background(), `INSERT INTO unclean_shutdown_marker(id, value) VALUES (?, ?)`, id+1, value); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
		}
		os.Exit(0)
	}

	path := filepath.Join(t.TempDir(), "store.db")
	output, err := runSQLiteHelperProcess(t, "TestOpenWrongKeyPreservesUncheckpointedWAL", filepath.Dir(path), helperEnv+"=1")
	if err != nil {
		t.Fatalf("unclean-shutdown helper failed: %v\n%s", err, output)
	}
	walInfo, err := os.Stat(path + "-wal")
	if err != nil {
		t.Fatalf("stat WAL after unclean shutdown: %v", err)
	}
	if walInfo.Size() <= 32 {
		t.Fatalf("unclean-shutdown WAL size = %d, want a header and committed frames", walInfo.Size())
	}

	wrong := testKey()
	wrong[0] ^= 0xff
	if h, err := Open(path, wrong, Options{}); err == nil {
		if closeErr := h.Close(); closeErr != nil {
			t.Errorf("close database unexpectedly opened with wrong key: %v", closeErr)
		}
		t.Fatal("Open() with wrong key succeeded")
	}
	walInfo, err = os.Stat(path + "-wal")
	if err != nil {
		t.Fatalf("stat WAL after wrong-key open: %v", err)
	}
	if walInfo.Size() <= 32 {
		t.Fatalf("wrong-key open discarded the uncheckpointed WAL (size %d)", walInfo.Size())
	}

	h, err := Open(path, testKey(), Options{})
	if err != nil {
		t.Fatalf("open with original key after wrong-key attempt: %v", err)
	}
	defer closeTestDB(t, h)
	rows, err := h.QueryContext(context.Background(), `SELECT id, value FROM unclean_shutdown_marker ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestRows(t, rows)
	for id := range 3 {
		if !rows.Next() {
			t.Fatalf("read marker row %d: %v", id+1, rows.Err())
		}
		var gotID int
		var gotValue string
		if err := rows.Scan(&gotID, &gotValue); err != nil {
			t.Fatal(err)
		}
		if gotID != id+1 || gotValue != fmt.Sprintf("marker-%d", id+1) {
			t.Fatalf("marker row %d = (%d, %q), want (%d, %q)", id+1, gotID, gotValue, id+1, fmt.Sprintf("marker-%d", id+1))
		}
	}
	if rows.Next() {
		t.Fatal("read an unexpected extra marker row")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read marker rows: %v", err)
	}
}

func TestOpenRecoversInterruptedInitializationWithoutAcceptingWrongKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	key := testKey()
	pool, err := openPool(path, key, "rwc", defaultSynchronousValue)
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.PingContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	var journalMode string
	if err := pool.QueryRowContext(context.Background(), `PRAGMA journal_mode=WAL`).Scan(&journalMode); err != nil {
		if closeErr := pool.Close(); closeErr != nil {
			t.Errorf("close interrupted-initialization pool: %v", closeErr)
		}
		t.Fatalf("simulate WAL header written before format marker: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("simulated journal_mode = %q, want wal", journalMode)
	}
	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() == 0 {
		t.Fatal("interrupted initialization did not leave a database header")
	}

	wrongKey := append([]byte(nil), key...)
	wrongKey[0] ^= 0xff
	if h, err := Open(path, wrongKey, Options{}); err == nil {
		if closeErr := h.Close(); closeErr != nil {
			t.Errorf("close database opened with wrong key: %v", closeErr)
		}
		t.Fatal("Open() recovered interrupted initialization with a wrong key")
	}
	h, err := Open(path, key, Options{})
	if err != nil {
		t.Fatalf("Open() with original key after interrupted initialization: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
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

func TestCanceledCommitDoesNotPoisonClose(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "store.db"), testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestDB(t, h)

	ctx, cancel := context.WithCancel(context.Background())
	tx, err := h.BeginWriteTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := tx.Commit(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Commit() error = %v, want context.Canceled", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close() after canceled Commit(): %v", err)
	}
}

func TestExpiredExecDeadlineDoesNotPoisonCloseAfterParentCancel(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "expired-exec-close.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	var releaseExecOnce sync.Once
	releaseExec := make(chan struct{})
	releaseBlockedExec := func() { releaseExecOnce.Do(func() { close(releaseExec) }) }
	closeCalled := false
	t.Cleanup(func() {
		releaseBlockedExec()
		if !closeCalled {
			if err := h.Close(); err != nil {
				t.Errorf("close SQLite database during cleanup: %v", err)
			}
		}
	})
	if err := h.writer.Close(); err != nil {
		t.Fatalf("close original writer pool: %v", err)
	}
	execStarted := make(chan struct{})
	h.writer = sql.OpenDB(&blockingExecConnector{blocks: map[string]blockingExec{
		"BLOCKED STATEMENT": {started: execStarted, release: releaseExec},
	}})
	h.writer.SetMaxOpenConns(1)
	h.serverAdminGuard = false

	parentCtx, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	tx, err := h.BeginWriteTx(parentCtx)
	if err != nil {
		t.Fatalf("begin write transaction: %v", err)
	}
	childCtx, cancelChild := context.WithTimeout(parentCtx, 20*time.Millisecond)
	defer cancelChild()
	execDone := make(chan error, 1)
	go func() {
		_, err := tx.ExecContext(childCtx, "BLOCKED STATEMENT")
		execDone <- err
	}()
	select {
	case <-execStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("statement did not reach the blocked driver")
	}
	select {
	case <-childCtx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("statement child deadline did not expire")
	}
	cancelParent()

	groupedBackend, ok := tx.backend.(groupedTxBackend)
	if !ok {
		t.Fatal("write transaction does not use the grouped backend")
	}
	groupTx := groupedBackend.tx
	select {
	case command := <-groupTx.commands:
		if command.kind != groupedRollback {
			t.Fatalf("queued command kind = %d, want groupedRollback", command.kind)
		}
		groupTx.commands <- command
	case <-time.After(5 * time.Second):
		t.Fatal("parent cancellation did not queue transaction rollback")
	}
	releaseBlockedExec()
	select {
	case err := <-execDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ExecContext() error = %v, want the child deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ExecContext did not return after releasing the driver")
	}

	closeCalled = true
	closeDone := make(chan error, 1)
	go func() { closeDone <- h.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close() recorded the statement deadline as a lifecycle error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close() did not finish after statement and rollback cleanup")
	}
}

func TestGroupedRollbackRecordsOpenRowsCloseError(t *testing.T) {
	for _, test := range []struct {
		name     string
		cancelTx bool
	}{
		{name: "explicit rollback"},
		{name: "context cancellation", cancelTx: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			closeErr := errors.New("query rows close failed")
			queryStarted := make(chan struct{})
			releaseQuery := make(chan struct{})
			close(releaseQuery)
			db, err := Open(filepath.Join(t.TempDir(), "open-rows-rollback.db"), testKey(), Options{})
			if err != nil {
				t.Fatalf("open SQLite database: %v", err)
			}
			if err := db.writer.Close(); err != nil {
				t.Fatalf("close original writer pool: %v", err)
			}
			db.writer = sql.OpenDB(&blockingExecConnector{queryBlocks: map[string]blockingQuery{
				"BLOCKED QUERY": {started: queryStarted, release: releaseQuery, closeErr: closeErr},
			}})
			db.writer.SetMaxOpenConns(1)
			db.serverAdminGuard = false
			closeCalled := false
			t.Cleanup(func() {
				if closeCalled {
					return
				}
				if err := db.Close(); err != nil && !errors.Is(err, closeErr) {
					t.Errorf("close SQLite database during cleanup: %v", err)
				}
			})

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if !test.cancelTx {
				ctx = context.Background()
			}
			tx, err := db.BeginWriteTx(ctx)
			if err != nil {
				t.Fatalf("begin grouped write: %v", err)
			}
			if _, err := tx.QueryContext(context.Background(), "BLOCKED QUERY"); err != nil {
				t.Fatalf("query with open rows: %v", err)
			}
			select {
			case <-queryStarted:
			case <-time.After(time.Second):
				t.Fatal("query did not reach the driver")
			}

			if test.cancelTx {
				cancel()
			} else if err := tx.Rollback(); !errors.Is(err, closeErr) {
				t.Fatalf("Rollback() error = %v, want query rows close error %v", err, closeErr)
			}
			if err := db.Close(); !errors.Is(err, closeErr) {
				t.Fatalf("DB.Close() error = %v, want query rows close error %v", err, closeErr)
			}
			closeCalled = true
		})
	}
}

func TestCanceledBlockedGroupedStatementRecordsOnlyCleanupFailure(t *testing.T) {
	for _, test := range []struct {
		name         string
		query        bool
		rollbackErr  error
		rowsCloseErr error
		statementErr error
	}{
		{name: "Exec successful rollback"},
		{name: "Exec failed rollback", rollbackErr: errors.New("savepoint rollback failed")},
		{name: "Exec constraint error after cancellation", statementErr: errors.New("UNIQUE constraint failed: grouped_writes.id")},
		{name: "query successful cleanup", query: true},
		{name: "query failed rows close", query: true, rowsCloseErr: errors.New("query rows close failed")},
		{name: "query failed rollback", query: true, rollbackErr: errors.New("savepoint rollback failed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			blockStarted := make(chan struct{})
			releaseBlock := make(chan struct{})
			rollbackStarted := make(chan struct{})
			releaseRollback := make(chan struct{})
			if test.rollbackErr == nil {
				close(releaseRollback)
			}
			var releaseOnce sync.Once
			release := func() {
				releaseOnce.Do(func() {
					close(releaseBlock)
					if test.rollbackErr != nil {
						close(releaseRollback)
					}
				})
			}
			defer release()

			db, err := Open(filepath.Join(t.TempDir(), "cancel-blocked-write.db"), testKey(), Options{})
			if err != nil {
				t.Fatalf("open SQLite database: %v", err)
			}
			if err := db.writer.Close(); err != nil {
				t.Fatalf("close original writer pool: %v", err)
			}
			connector := &blockingExecConnector{blocks: map[string]blockingExec{
				"ROLLBACK TO STORE_WRITE_1": {started: rollbackStarted, release: releaseRollback, execErr: test.rollbackErr},
			}}
			if test.query {
				connector.queryBlocks = map[string]blockingQuery{
					"BLOCKED QUERY": {started: blockStarted, release: releaseBlock, closeErr: test.rowsCloseErr},
				}
			} else {
				connector.blocks["BLOCKED WRITE"] = blockingExec{
					started: blockStarted, release: releaseBlock, execErr: test.statementErr,
				}
			}
			db.writer = sql.OpenDB(connector)
			db.writer.SetMaxOpenConns(1)
			db.serverAdminGuard = false
			closeCalled := false
			t.Cleanup(func() {
				if closeCalled {
					return
				}
				if err := db.Close(); err != nil && !errors.Is(err, test.rollbackErr) {
					t.Errorf("close SQLite database during cleanup: %v", err)
				}
			})

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tx, err := db.BeginWriteTx(ctx)
			if err != nil {
				t.Fatalf("begin grouped write: %v", err)
			}
			statementDone := make(chan error, 1)
			go func() {
				if test.query {
					rows, err := tx.QueryContext(ctx, "BLOCKED QUERY")
					if rows != nil {
						err = errors.Join(err, rows.Close())
					}
					statementDone <- err
					return
				}
				_, err := tx.ExecContext(ctx, "BLOCKED WRITE")
				statementDone <- err
			}()
			select {
			case <-blockStarted:
			case <-time.After(time.Second):
				t.Fatal("grouped statement did not block in the driver")
			}

			cancel()
			groupBackend, ok := tx.backend.(groupedTxBackend)
			if !ok {
				t.Fatal("write transaction does not use the grouped writer")
			}
			groupTx := groupBackend.tx
			deadline := time.Now().Add(time.Second)
			for len(groupTx.commands) == 0 {
				if time.Now().After(deadline) {
					t.Fatal("context rollback was not queued while grouped Exec was blocked")
				}
				runtime.Gosched()
			}
			release()
			select {
			case err := <-statementDone:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("blocked statement error = %v, want context.Canceled", err)
				}
			case <-time.After(time.Second):
				t.Fatal("blocked statement did not return after release")
			}
			select {
			case <-rollbackStarted:
			case <-time.After(time.Second):
				t.Fatal("savepoint rollback did not run")
			}

			closeErr := db.Close()
			closeCalled = true
			if test.statementErr != nil && errors.Is(closeErr, test.statementErr) {
				t.Fatalf("DB.Close() recorded statement result as rollback cleanup failure: %v", closeErr)
			}
			wantCleanupErr := errors.Join(test.rollbackErr, test.rowsCloseErr)
			if wantCleanupErr == nil {
				if closeErr != nil {
					t.Fatalf("DB.Close() after successful cancellation cleanup = %v, want nil", closeErr)
				}
			} else {
				for _, cleanupErr := range []error{test.rollbackErr, test.rowsCloseErr} {
					if cleanupErr != nil && !errors.Is(closeErr, cleanupErr) {
						t.Fatalf("DB.Close() = %v, want cleanup error %v", closeErr, cleanupErr)
					}
				}
			}
		})
	}
}

func TestCanceledInterruptedGroupedExecDoesNotPoisonRollbackOrClose(t *testing.T) {
	execStarted := make(chan struct{})
	releaseExec := make(chan struct{})
	var releaseExecOnce sync.Once
	release := func() { releaseExecOnce.Do(func() { close(releaseExec) }) }
	db, err := Open(filepath.Join(t.TempDir(), "canceled-interrupted-exec.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	if err := db.writer.Close(); err != nil {
		t.Fatalf("close original writer pool: %v", err)
	}
	connector := &blockingExecConnector{blocks: map[string]blockingExec{
		"BLOCKED WRITE": {
			started: execStarted, release: releaseExec, execErr: sqlite3.INTERRUPT,
		},
	}}
	db.writer = sql.OpenDB(connector)
	db.writer.SetMaxOpenConns(1)
	db.serverAdminGuard = false
	closeCalled := false
	t.Cleanup(func() {
		if closeCalled {
			return
		}
		release()
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	tx, err := db.BeginWriteTx(context.Background())
	if err != nil {
		t.Fatalf("begin grouped write: %v", err)
	}

	execCtx, cancelExec := context.WithCancel(context.Background())
	defer cancelExec()
	execDone := make(chan error, 1)
	go func() {
		_, err := tx.ExecContext(execCtx, "BLOCKED WRITE")
		execDone <- err
	}()
	select {
	case <-execStarted:
	case <-time.After(time.Second):
		t.Fatal("grouped Exec did not block in the driver")
	}

	cancelExec()
	select {
	case err := <-execDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ExecContext() error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled Exec did not return while the driver remained blocked")
	}

	rollbackDone := make(chan error, 1)
	go func() { rollbackDone <- tx.Rollback() }()
	groupedBackend, ok := tx.backend.(groupedTxBackend)
	if !ok {
		t.Fatal("write transaction does not use the grouped backend")
	}
	groupTx := groupedBackend.tx
	deadline := time.Now().Add(time.Second)
	for len(groupTx.commands) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("rollback was not queued while the grouped Exec was blocked")
		}
		runtime.Gosched()
	}
	command := <-groupTx.commands
	if command.kind != groupedRollback {
		t.Fatalf("queued command kind = %d, want groupedRollback", command.kind)
	}
	groupTx.commands <- command

	abortedExecDone := make(chan error, 1)
	go func() {
		_, err := tx.ExecContext(context.Background(), "AFTER ABORT")
		abortedExecDone <- err
	}()
	deadline = time.Now().Add(time.Second)
	for len(groupTx.commands) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("second Exec was not queued while the first remained blocked")
		}
		runtime.Gosched()
	}

	release()
	select {
	case err := <-rollbackDone:
		if !errors.Is(err, sql.ErrTxDone) {
			t.Errorf("Rollback() error = %v, want sql.ErrTxDone after interrupted Exec cleanup", err)
		}
	case <-time.After(time.Second):
		t.Fatal("queued rollback did not return after interrupted Exec cleanup")
	}
	select {
	case err := <-abortedExecDone:
		if !errors.Is(err, sqlite3.INTERRUPT) {
			t.Errorf("queued Exec() error = %v, want the interrupted statement cause", err)
		}
	case <-time.After(time.Second):
		t.Fatal("queued Exec did not return after interrupted statement cleanup")
	}

	closeErr := db.Close()
	closeCalled = true
	if closeErr != nil {
		t.Fatalf("DB.Close() after successful outer rollback = %v, want nil", closeErr)
	}
}

func TestCanceledChildGroupedStatementSeparatesResultFromCleanup(t *testing.T) {
	for _, test := range []struct {
		name         string
		query        bool
		rowsCloseErr error
		rollbackErr  error
	}{
		{name: "Exec", query: false},
		{name: "Query", query: true},
		{name: "Query rows close failure", query: true, rowsCloseErr: errors.New("query rows close failed")},
		{name: "Exec rollback failure", rollbackErr: errors.New("savepoint rollback failed")},
		{name: "Query rollback failure", query: true, rollbackErr: errors.New("savepoint rollback failed")},
		{name: "Query rows close and rollback failures", query: true, rowsCloseErr: errors.New("query rows close failed"), rollbackErr: errors.New("savepoint rollback failed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			blockStarted := make(chan struct{})
			releaseBlock := make(chan struct{})
			rollbackStarted := make(chan struct{})
			releaseRollback := make(chan struct{})
			var releaseBlockOnce, releaseRollbackOnce sync.Once
			if test.rollbackErr == nil {
				releaseRollbackOnce.Do(func() { close(releaseRollback) })
			}
			release := func() {
				releaseBlockOnce.Do(func() { close(releaseBlock) })
				releaseRollbackOnce.Do(func() { close(releaseRollback) })
			}
			defer release()

			db, err := Open(filepath.Join(t.TempDir(), "cancel-child-write.db"), testKey(), Options{})
			if err != nil {
				t.Fatalf("open SQLite database: %v", err)
			}
			if err := db.writer.Close(); err != nil {
				t.Fatalf("close original writer pool: %v", err)
			}
			connector := &blockingExecConnector{blocks: map[string]blockingExec{
				"ROLLBACK TO STORE_WRITE_1": {started: rollbackStarted, release: releaseRollback, execErr: test.rollbackErr},
			}}
			if test.query {
				connector.queryBlocks = map[string]blockingQuery{
					"BLOCKED QUERY": {started: blockStarted, release: releaseBlock, closeErr: test.rowsCloseErr},
				}
			} else {
				connector.blockQuery = "BLOCKED WRITE"
				connector.execStarted = blockStarted
				connector.releaseExec = releaseBlock
			}
			db.writer = sql.OpenDB(connector)
			db.writer.SetMaxOpenConns(1)
			db.serverAdminGuard = false
			closeCalled := false
			t.Cleanup(func() {
				if closeCalled {
					return
				}
				release()
				if err := db.Close(); err != nil && !errors.Is(err, test.rowsCloseErr) {
					t.Errorf("close SQLite database during cleanup: %v", err)
				}
			})

			statementCtx, cancelStatement := context.WithCancel(context.Background())
			defer cancelStatement()
			tx, err := db.BeginWriteTx(context.Background())
			if err != nil {
				t.Fatalf("begin grouped write: %v", err)
			}
			cleanupWriteTx(t, tx)
			statementDone := make(chan error, 1)
			go func() {
				if test.query {
					rows, err := tx.QueryContext(statementCtx, "BLOCKED QUERY")
					if rows != nil {
						err = errors.Join(err, rows.Close())
					}
					statementDone <- err
					return
				}
				_, err := tx.ExecContext(statementCtx, "BLOCKED WRITE")
				statementDone <- err
			}()
			select {
			case <-blockStarted:
			case <-time.After(time.Second):
				t.Fatal("grouped statement did not block in the driver")
			}

			cancelStatement()
			rollbackDone := make(chan error, 1)
			go func() { rollbackDone <- tx.Rollback() }()
			groupBackend, ok := tx.backend.(groupedTxBackend)
			if !ok {
				t.Fatal("write transaction does not use the grouped writer")
			}
			groupTx := groupBackend.tx
			deadline := time.Now().Add(time.Second)
			for len(groupTx.commands) == 0 {
				if time.Now().After(deadline) {
					t.Fatal("rollback was not queued while the grouped statement was blocked")
				}
				runtime.Gosched()
			}
			release()

			select {
			case err := <-statementDone:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("blocked statement error = %v, want context.Canceled", err)
				}
			case <-time.After(time.Second):
				t.Fatal("blocked statement did not return after release")
			}
			select {
			case <-rollbackStarted:
			case <-time.After(time.Second):
				t.Fatal("queued rollback did not reach the driver")
			}
			if test.rollbackErr != nil {
				releaseRollbackOnce.Do(func() { close(releaseRollback) })
			}
			select {
			case err := <-rollbackDone:
				for _, cleanupErr := range []error{test.rollbackErr, test.rowsCloseErr} {
					if cleanupErr != nil {
						if !errors.Is(err, cleanupErr) {
							t.Fatalf("rollback after cancellation = %v, want cleanup error %v", err, cleanupErr)
						}
						continue
					}
				}
				if test.rollbackErr == nil && test.rowsCloseErr == nil && !errors.Is(err, sql.ErrTxDone) {
					t.Fatalf("rollback after cancellation = %v, want sql.ErrTxDone", err)
				}
			case <-time.After(time.Second):
				t.Fatal("queued rollback did not return after statement cleanup")
			}

			closeErr := db.Close()
			closeCalled = true
			if errors.Is(closeErr, context.Canceled) {
				t.Fatalf("DB.Close() recorded statement cancellation as cleanup failure: %v", closeErr)
			}
			for _, cleanupErr := range []error{test.rowsCloseErr, test.rollbackErr} {
				if cleanupErr != nil && !errors.Is(closeErr, cleanupErr) {
					t.Fatalf("DB.Close() = %v, want cleanup error %v", closeErr, cleanupErr)
				}
			}
			if test.rowsCloseErr == nil && test.rollbackErr == nil {
				if closeErr != nil {
					t.Fatalf("DB.Close() after clean cancellation rollback = %v, want nil", closeErr)
				}
			}
		})
	}
}

func TestCanceledRollbackDoesNotPoisonDBClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	groupTx := &groupedTx{
		group:    &groupedWrite{done: make(chan struct{})},
		commands: make(chan groupedCommand),
		finished: make(chan struct{}),
	}
	t.Cleanup(func() {
		groupTx.complete(nil)
		close(groupTx.group.done)
	})
	db := &DB{}
	tx := &Tx{
		backend:     groupedTxBackend{tx: groupTx},
		ctx:         ctx,
		recordError: db.recordResourceError,
	}
	commitDone := make(chan error, 1)
	go func() { commitDone <- tx.Commit() }()
	select {
	case command := <-groupTx.commands:
		if command.kind != groupedRollback {
			t.Fatalf("rollback command kind = %d, want groupedRollback", command.kind)
		}
		command.result <- groupedResult{err: context.Canceled}
	case <-time.After(time.Second):
		t.Fatal("canceled Commit did not send the grouped rollback")
	}
	if err := <-commitDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("Commit() error = %v, want context.Canceled", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("DB.Close() after expected canceled rollback: %v", err)
	}
}

func TestContextRollbackWarnsForBareContextError(t *testing.T) {
	originalLogger := slog.Default()
	logRecords := make(chan slog.Record, 1)
	slog.SetDefault(slog.New(recordChannelHandler{records: logRecords}))
	defer slog.SetDefault(originalLogger)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	db := &DB{}
	groupTx := &groupedTx{}
	tx := &Tx{
		backend:     groupedTxBackend{tx: groupTx},
		ctx:         ctx,
		recordError: db.recordResourceError,
	}
	tx.recordRollbackError(context.Canceled)

	select {
	case record := <-logRecords:
		if record.Level != slog.LevelWarn {
			t.Fatalf("rollback log level = %s, want WARN", record.Level)
		}
		if record.Message != "sqlite: transaction rollback returned a context error" {
			t.Fatalf("rollback log message = %q", record.Message)
		}
		var loggedErr error
		var hasErrorAttr bool
		record.Attrs(func(attr slog.Attr) bool {
			if attr.Key == "err" {
				loggedErr, hasErrorAttr = attr.Value.Any().(error)
			}
			return true
		})
		if !hasErrorAttr || !errors.Is(loggedErr, context.Canceled) {
			t.Fatalf("logged rollback error = %v, want context.Canceled", loggedErr)
		}
	default:
		t.Fatal("bare context rollback error was not logged")
	}

	db.lifecycleMu.Lock()
	defer db.lifecycleMu.Unlock()
	if db.lifecycleErr != nil {
		t.Fatalf("expected context rollback error was recorded as lifecycle failure: %v", db.lifecycleErr)
	}
}

func TestGroupedTxRollbackReturnsWhenCancellationFinishesCaller(t *testing.T) {
	group := &groupedWrite{done: make(chan struct{})}
	defer close(group.done)
	tx := &groupedTx{
		group:    group,
		commands: make(chan groupedCommand, 1),
		finished: make(chan struct{}),
	}

	rollbackResult := make(chan error, 1)
	go func() { rollbackResult <- tx.rollback() }()
	select {
	case command := <-tx.commands:
		if command.kind != groupedRollback {
			t.Fatalf("rollback command kind = %d, want groupedRollback", command.kind)
		}
	case <-time.After(time.Second):
		t.Fatal("rollback command was not enqueued")
	}

	// The writer's cancellation handler completes the active caller before it
	// can consume the already-enqueued rollback command.
	tx.complete(context.Canceled)
	select {
	case err := <-rollbackResult:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("rollback after cancellation = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("rollback did not return after cancellation finished the caller")
	}
}

func TestQueuedRequestAfterSuccessfulRollbackReturnsErrTxDone(t *testing.T) {
	group := &groupedWrite{done: make(chan struct{})}
	defer close(group.done)
	tx := &groupedTx{
		group:    group,
		commands: make(chan groupedCommand, 1),
		finished: make(chan struct{}),
	}

	statementDone := make(chan error, 1)
	go func() {
		_, err := tx.exec(context.Background(), "QUEUED_EXEC")
		statementDone <- err
	}()
	deadline := time.Now().Add(time.Second)
	for len(tx.commands) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("statement was not queued")
		}
		runtime.Gosched()
	}

	// A successful rollback completes the transaction with nil while this
	// caller's independent statement is still queued.
	tx.complete(nil)
	select {
	case err := <-statementDone:
		if !errors.Is(err, sql.ErrTxDone) {
			t.Fatalf("queued statement error = %v, want sql.ErrTxDone", err)
		}
	case <-time.After(time.Second):
		t.Fatal("queued statement remained blocked after rollback")
	}
}

func TestStatementAndCommitWaitersShareTerminalError(t *testing.T) {
	terminalErr := errors.New("injected group failure")
	group := &groupedWrite{done: make(chan struct{})}
	defer close(group.done)
	tx := &groupedTx{
		group:    group,
		commands: make(chan groupedCommand, 2),
		finished: make(chan struct{}),
	}

	statementDone := make(chan error, 1)
	go func() {
		_, err := tx.exec(context.Background(), "QUEUED_EXEC")
		statementDone <- err
	}()
	waitForGroupedCommandCount(t, tx, 1)

	commitDone := make(chan error, 1)
	go func() { commitDone <- tx.commit(context.Background(), nil) }()
	waitForGroupedCommandCount(t, tx, 2)

	// A batch abort completes the tx once, but both queued callers need the
	// same saved terminal failure rather than competing for a one-shot value.
	tx.complete(terminalErr)
	for name, result := range map[string]<-chan error{
		"statement": statementDone,
		"commit":    commitDone,
	} {
		select {
		case err := <-result:
			if !errors.Is(err, terminalErr) {
				t.Errorf("%s error = %v, want injected terminal failure %v", name, err, terminalErr)
			}
		case <-time.After(time.Second):
			t.Errorf("%s waiter did not return after transaction completion", name)
		}
	}
}

func TestCanceledBeginWriteTxLogsSavepointRollbackFailure(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "canceled-begin-rollback-error.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	dbClosed := false
	t.Cleanup(func() {
		if !dbClosed {
			closeTestDB(t, h)
		}
	})
	if err := h.writer.Close(); err != nil {
		t.Fatal(err)
	}

	rollbackErr := errors.New("savepoint rollback failed")
	savepointStarted := make(chan struct{})
	releaseSavepoint := make(chan struct{})
	var releaseSavepointOnce sync.Once
	releaseSavepointDriver := func() { releaseSavepointOnce.Do(func() { close(releaseSavepoint) }) }
	defer releaseSavepointDriver()
	rollbackStarted := make(chan struct{})
	releaseRollback := make(chan struct{})
	close(releaseRollback)
	h.writer = sql.OpenDB(&blockingExecConnector{
		blocks: map[string]blockingExec{
			"SAVEPOINT STORE_WRITE_1":   {started: savepointStarted, release: releaseSavepoint},
			"ROLLBACK TO STORE_WRITE_1": {started: rollbackStarted, release: releaseRollback, execErr: rollbackErr},
		},
	})
	h.writer.SetMaxOpenConns(1)
	h.serverAdminGuard = false

	originalLogger := slog.Default()
	logRecords := make(chan slog.Record, 16)
	slog.SetDefault(slog.New(recordChannelHandler{records: logRecords}))
	defer slog.SetDefault(originalLogger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	beginDone := make(chan error, 1)
	go func() {
		_, err := h.BeginWriteTx(ctx)
		beginDone <- err
	}()
	select {
	case <-savepointStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("begin did not reach the blocked savepoint")
	}

	cancel()
	select {
	case err := <-beginDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("BeginWriteTx error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("BeginWriteTx did not return after cancellation")
	}
	releaseSavepointDriver()
	select {
	case <-rollbackStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation cleanup did not reach savepoint rollback")
	}

	deadline := time.After(5 * time.Second)
	logged := false
	for {
		select {
		case record := <-logRecords:
			if record.Message != "sqlite: write group cancellation cleanup failed" {
				continue
			}
			var loggedErr error
			var hasErrorAttr bool
			record.Attrs(func(attr slog.Attr) bool {
				if attr.Key == "err" {
					loggedErr, hasErrorAttr = attr.Value.Any().(error)
				}
				return true
			})
			if !hasErrorAttr {
				t.Fatal("cleanup log has no error attribute")
			}
			if !errors.Is(loggedErr, rollbackErr) {
				t.Fatalf("logged cleanup error = %v, want %v", loggedErr, rollbackErr)
			}
			logged = true
		case <-deadline:
			t.Fatal("savepoint rollback failure after BeginWriteTx returned was not logged")
		}
		if logged {
			break
		}
	}
	closeErr := h.Close()
	dbClosed = true
	if !errors.Is(closeErr, rollbackErr) {
		t.Fatalf("Close() error = %v, want savepoint rollback failure %v", closeErr, rollbackErr)
	}
}

func TestWriterShutdownLogsRollbackFailure(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "shutdown-rollback-error.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	dbClosed := false
	t.Cleanup(func() {
		if !dbClosed {
			closeTestDB(t, h)
		}
	})
	if err := h.writer.Close(); err != nil {
		t.Fatal(err)
	}

	rollbackErr := errors.New("outer rollback failed")
	rollbackStarted := make(chan struct{})
	releaseRollback := make(chan struct{})
	var releaseRollbackOnce sync.Once
	releaseRollbackDriver := func() { releaseRollbackOnce.Do(func() { close(releaseRollback) }) }
	defer releaseRollbackDriver()
	h.writer = sql.OpenDB(&blockingExecConnector{
		blocks: map[string]blockingExec{
			"ROLLBACK": {started: rollbackStarted, release: releaseRollback, execErr: rollbackErr},
		},
	})
	h.writer.SetMaxOpenConns(1)
	h.serverAdminGuard = false

	tx, err := h.BeginWriteTx(context.Background())
	if err != nil {
		t.Fatalf("begin caller: %v", err)
	}
	cleanupWriteTx(t, tx)

	originalLogger := slog.Default()
	logRecords := make(chan slog.Record, 16)
	slog.SetDefault(slog.New(recordChannelHandler{records: logRecords}))
	defer slog.SetDefault(originalLogger)

	groupCloseDone := make(chan struct{})
	go func() {
		h.writerGroup.close()
		close(groupCloseDone)
	}()
	select {
	case <-rollbackStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("writer shutdown did not reach outer rollback")
	}
	releaseRollbackDriver()
	select {
	case <-groupCloseDone:
	case <-time.After(5 * time.Second):
		t.Fatal("writer shutdown remained blocked after rollback failure")
	}

	var shutdownCleanupLogged bool
	deadline := time.After(time.Second)
	for !shutdownCleanupLogged {
		select {
		case record := <-logRecords:
			if record.Message != "sqlite: write group shutdown cleanup failed" {
				continue
			}
			var loggedErr error
			var hasErrorAttr bool
			record.Attrs(func(attr slog.Attr) bool {
				if attr.Key == "err" {
					loggedErr, hasErrorAttr = attr.Value.Any().(error)
				}
				return true
			})
			if !hasErrorAttr {
				t.Fatal("shutdown log has no error attribute")
			}
			if !errors.Is(loggedErr, rollbackErr) {
				t.Fatalf("logged shutdown cleanup error = %v, want %v", loggedErr, rollbackErr)
			}
			shutdownCleanupLogged = true
		case <-deadline:
			t.Fatal("outer rollback failure during shutdown was not logged")
		}
	}
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		t.Fatalf("rollback after writer shutdown: %v", err)
	}
	closeErr := h.Close()
	dbClosed = true
	if !errors.Is(closeErr, rollbackErr) {
		t.Fatalf("Close() error = %v, want outer rollback failure %v", closeErr, rollbackErr)
	}
}

func TestContextRollbackErrorSurvivesConcurrentFinish(t *testing.T) {
	rollbackErr := errors.New("driver rollback failed")
	rollbackStarted := make(chan struct{})
	releaseRollback := make(chan struct{})
	pool := sql.OpenDB(&failingRollbackConnector{
		rollbackStarted: rollbackStarted,
		releaseRollback: releaseRollback,
		rollbackErr:     rollbackErr,
	})
	defer func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close test pool: %v", err)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sqlTx, err := pool.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	db := &DB{writer: pool, reader: pool}
	tx := &Tx{backend: &sqlTxBackend{tx: sqlTx}, ctx: ctx, recordError: db.recordResourceError}

	cancel()
	rollbackDone := make(chan struct{})
	go func() {
		tx.rollbackFromContext()
		close(rollbackDone)
	}()
	select {
	case <-rollbackStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("context rollback did not reach the driver")
	}

	finishDone := make(chan struct{})
	go func() {
		tx.finish(nil)
		close(finishDone)
	}()
	select {
	case <-finishDone:
		t.Fatal("concurrent finish completed while context rollback held the transaction lock")
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseRollback)
	select {
	case <-rollbackDone:
	case <-time.After(5 * time.Second):
		t.Fatal("context rollback remained blocked after the driver was released")
	}
	select {
	case <-finishDone:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent finish remained blocked after context rollback")
	}

	if err := db.Close(); !errors.Is(err, rollbackErr) {
		t.Fatalf("DB.Close() error = %v, want the context rollback error %v", err, rollbackErr)
	}
}

func TestExplicitRollbackFailureIsReportedByDBClose(t *testing.T) {
	rollbackErr := errors.New("driver rollback failed")
	rollbackStarted := make(chan struct{})
	releaseRollback := make(chan struct{})
	close(releaseRollback)
	pool := sql.OpenDB(&failingRollbackConnector{
		rollbackStarted: rollbackStarted,
		releaseRollback: releaseRollback,
		rollbackErr:     rollbackErr,
	})
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close test pool: %v", err)
		}
	})
	sqlTx, err := pool.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	db := &DB{writer: pool, reader: pool}
	tx := &Tx{backend: &sqlTxBackend{tx: sqlTx}, ctx: context.Background(), recordError: db.recordResourceError}

	if err := tx.Rollback(); !errors.Is(err, rollbackErr) {
		t.Fatalf("explicit rollback error = %v, want injected driver error %v", err, rollbackErr)
	}
	select {
	case <-rollbackStarted:
	default:
		t.Fatal("explicit rollback did not reach the driver")
	}
	if err := db.Close(); !errors.Is(err, rollbackErr) {
		t.Fatalf("DB.Close() error = %v, want the ignored rollback error %v", err, rollbackErr)
	}
}

func TestCloseIncludesCanceledBeginSavepointRollbackFailure(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "canceled-begin-close-error.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	closeCalled := false
	rollbackErr := errors.New("savepoint rollback failed")
	var releaseSavepointOnce, releaseRollbackOnce sync.Once
	releaseSavepoint := make(chan struct{})
	releaseRollback := make(chan struct{})
	releaseSavepointDriver := func() { releaseSavepointOnce.Do(func() { close(releaseSavepoint) }) }
	releaseRollbackDriver := func() { releaseRollbackOnce.Do(func() { close(releaseRollback) }) }
	releaseDriver := func() {
		releaseSavepointDriver()
		releaseRollbackDriver()
	}
	t.Cleanup(func() {
		releaseDriver()
		if !closeCalled {
			if err := h.Close(); err != nil && !errors.Is(err, rollbackErr) {
				t.Errorf("close SQLite database during cleanup: %v", err)
			}
		}
	})
	if err := h.writer.Close(); err != nil {
		t.Fatalf("close original writer pool: %v", err)
	}
	savepointStarted := make(chan struct{})
	rollbackStarted := make(chan struct{})
	h.writer = sql.OpenDB(&blockingExecConnector{blocks: map[string]blockingExec{
		"SAVEPOINT STORE_WRITE_1":   {started: savepointStarted, release: releaseSavepoint},
		"ROLLBACK TO STORE_WRITE_1": {started: rollbackStarted, release: releaseRollback, execErr: rollbackErr},
	}})
	h.writer.SetMaxOpenConns(1)
	h.serverAdminGuard = false

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	beginDone := make(chan error, 1)
	go func() {
		_, err := h.BeginWriteTx(ctx)
		beginDone <- err
	}()
	select {
	case <-savepointStarted:
	case <-time.After(time.Second):
		t.Fatal("begin did not reach the blocked savepoint")
	}
	cancel()
	select {
	case err := <-beginDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("BeginWriteTx() error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("BeginWriteTx did not return after cancellation")
	}
	releaseSavepointDriver()
	select {
	case <-rollbackStarted:
	case <-time.After(time.Second):
		t.Fatal("cancellation cleanup did not reach savepoint rollback")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- h.Close() }()
	select {
	case <-h.writerGroup.stop:
	case <-time.After(time.Second):
		t.Fatal("DB.Close did not stop the grouped writer")
	}
	releaseRollbackDriver()
	closeErr := <-closeDone
	closeCalled = true
	if !errors.Is(closeErr, rollbackErr) {
		t.Fatalf("DB.Close() error = %v, want canceled savepoint rollback error %v", closeErr, rollbackErr)
	}
}

func TestBeginWriteTxSavepointRollbackFailureIsReportedByDBClose(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "begin-write-savepoint-rollback-error.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	wantCloseError := false
	t.Cleanup(func() {
		if err := h.Close(); err != nil && !wantCloseError {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	tx, err := h.BeginWriteTx(context.Background())
	if err != nil {
		t.Fatalf("begin write transaction: %v", err)
	}
	cleanupWriteTx(t, tx)
	if _, err := tx.ExecContext(context.Background(), "RELEASE store_write_1"); err != nil {
		t.Fatalf("release caller savepoint: %v", err)
	}
	rollbackErr := tx.Rollback()
	if rollbackErr == nil {
		t.Fatal("rollback succeeded after its caller savepoint was released")
	}

	closeErr := h.Close()
	wantCloseError = true
	if !errors.Is(closeErr, rollbackErr) {
		t.Fatalf("DB.Close() error = %v, want grouped rollback error %v", closeErr, rollbackErr)
	}
}

func TestCanceledCommitRecordsOwnedRollbackErrorBeforeUnlock(t *testing.T) {
	rollbackErr := errors.New("driver rollback failed")
	rollbackStarted := make(chan struct{})
	releaseRollback := make(chan struct{})
	pool := sql.OpenDB(&failingRollbackConnector{
		rollbackStarted: rollbackStarted,
		releaseRollback: releaseRollback,
		rollbackErr:     rollbackErr,
	})
	defer func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close test pool: %v", err)
		}
	}()
	sqlTx, err := pool.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	db := &DB{writer: pool, reader: pool}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	defer cancel()
	var tx *Tx
	rollbackRecordedWhileLocked := make(chan bool, 1)
	tx = &Tx{
		backend: &sqlTxBackend{tx: sqlTx},
		ctx:     ctx,
		recordError: func(err error) {
			if errors.Is(err, rollbackErr) {
				if tx.contextMu.TryLock() {
					tx.contextMu.Unlock()
					rollbackRecordedWhileLocked <- false
				} else {
					rollbackRecordedWhileLocked <- true
				}
			}
			db.recordResourceError(err)
		},
	}

	commitDone := make(chan error, 1)
	go func() { commitDone <- tx.Commit() }()
	select {
	case <-rollbackStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("canceled Commit did not reach the driver rollback")
	}
	close(releaseRollback)
	select {
	case err := <-commitDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Commit() error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled Commit remained blocked after the driver rollback was released")
	}
	select {
	case locked := <-rollbackRecordedWhileLocked:
		if !locked {
			t.Fatal("canceled Commit recorded the rollback error after unlocking")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled Commit did not record its rollback error")
	}
	if err := db.Close(); !errors.Is(err, rollbackErr) {
		t.Fatalf("DB.Close() error = %v, want the canceled Commit rollback error %v", err, rollbackErr)
	}
}

func TestCanceledBeginWriteTxDoesNotWaitForOccupiedWriter(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "store.db"), testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestDB(t, h)

	activeTx, err := h.BeginWriteTx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	type beginResult struct {
		tx  *Tx
		err error
	}
	beginDone := make(chan beginResult, 1)
	go func() {
		tx, err := h.BeginWriteTx(ctx)
		beginDone <- beginResult{tx: tx, err: err}
	}()
	beginResultRead := false
	defer func() {
		cancel()
		if err := activeTx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Errorf("rollback active transaction after test failure: %v", err)
		}
		if !beginResultRead {
			select {
			case result := <-beginDone:
				if result.tx != nil {
					rollbackTestTx(t, result.tx)
				}
			case <-time.After(5 * time.Second):
				t.Error("second BeginWriteTx did not finish during cleanup")
			}
		}
	}()

	select {
	case result := <-beginDone:
		beginResultRead = true
		if result.tx != nil {
			rollbackTestTx(t, result.tx)
		}
		t.Fatalf("second BeginWriteTx returned while the active writer was occupied: %v", result.err)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	var result beginResult
	select {
	case result = <-beginDone:
		beginResultRead = true
	case <-time.After(2 * time.Second):
		t.Fatal("canceled BeginWriteTx remained blocked behind the active writer")
	}
	if result.tx != nil {
		rollbackTestTx(t, result.tx)
		t.Fatal("canceled BeginWriteTx returned an active transaction")
	}
	if !errors.Is(result.err, context.Canceled) {
		t.Fatalf("canceled BeginWriteTx error = %v, want context.Canceled", result.err)
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- h.Close() }()
	select {
	case err := <-closeDone:
		t.Fatalf("Close() returned while the original transaction was active: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := activeTx.Rollback(); err != nil {
		t.Fatalf("rollback original transaction: %v", err)
	}
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close() after original transaction rollback: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close() remained blocked after the original transaction was released")
	}
}

func TestCanceledSeparateCommitContextReleasesWriter(t *testing.T) {
	h, err := Open(filepath.Join(t.TempDir(), "canceled-commit-context.db"), testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestDB(t, h)
	if err := h.writer.Close(); err != nil {
		t.Fatal(err)
	}

	blockStarted := make(chan struct{})
	releaseBlock := make(chan struct{})
	connector := &blockingExecConnector{blockQuery: "BLOCK", execStarted: blockStarted, releaseExec: releaseBlock}
	h.writer = sql.OpenDB(connector)
	h.writer.SetMaxOpenConns(1)
	h.serverAdminGuard = false

	var releaseOnce sync.Once
	releaseDriverBlock := func() {
		releaseOnce.Do(func() { close(releaseBlock) })
	}
	var tx *Tx
	defer func() {
		releaseDriverBlock()
		if tx != nil {
			if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
				t.Errorf("rollback transaction after test failure: %v", err)
			}
		}
	}()

	tx, err = h.BeginWriteTx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	blockDone := make(chan error, 1)
	go func() {
		_, err := tx.ExecContext(context.Background(), "BLOCK")
		blockDone <- err
	}()
	select {
	case <-blockStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("blocking writer command did not start")
	}
	backend, ok := tx.backend.(groupedTxBackend)
	if !ok {
		t.Fatal("write transaction is not using the grouped backend")
	}
	group := backend.tx
	for range cap(group.commands) {
		group.commands <- groupedCommand{
			kind: groupedExec, ctx: context.Background(), query: "NOOP", result: make(chan groupedResult, 1),
		}
	}

	commitCtx, cancelCommit := context.WithCancel(context.Background())
	cancelCommit()
	commitDone := make(chan error, 1)
	go func() { commitDone <- tx.CommitWithPostCommitHook(commitCtx, nil) }()
	select {
	case err := <-commitDone:
		t.Fatalf("CommitWithPostCommitHook returned before the blocked writer could cancel the caller: %v", err)
	case <-time.After(25 * time.Millisecond):
	}

	releaseDriverBlock()
	select {
	case err := <-blockDone:
		if err != nil {
			t.Fatalf("blocked writer command after release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked writer command remained blocked after release")
	}
	select {
	case err := <-commitDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CommitWithPostCommitHook error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled commit remained blocked after writer release")
	}

	nextCtx, cancelNext := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelNext()
	next, err := h.BeginWriteTx(nextCtx)
	if err != nil {
		t.Fatalf("begin later write after canceled commit: %v", err)
	}
	if _, err := next.ExecContext(nextCtx, "NOOP"); err != nil {
		t.Fatalf("execute later write after canceled commit: %v", err)
	}
	if err := next.Commit(); err != nil {
		t.Fatalf("commit later write after canceled commit: %v", err)
	}
}

func TestCanceledActiveStatementOnlyRollsBackItsCaller(t *testing.T) {
	firstBlockStarted := make(chan struct{})
	firstRelease := make(chan struct{})
	secondBlockStarted := make(chan struct{})
	secondRelease := make(chan struct{})
	var releaseFirstOnce, releaseSecondOnce sync.Once
	releaseFirst := func() { releaseFirstOnce.Do(func() { close(firstRelease) }) }
	releaseSecond := func() { releaseSecondOnce.Do(func() { close(secondRelease) }) }
	defer releaseFirst()
	defer releaseSecond()
	connector := &blockingExecConnector{
		blocks: map[string]blockingExec{
			"BLOCK_FIRST":  {started: firstBlockStarted, release: firstRelease},
			"BLOCK_SECOND": {started: secondBlockStarted, release: secondRelease, cancelErr: sqlite3.INTERRUPT},
		},
	}
	h := &DB{
		writer:          sql.OpenDB(connector),
		reader:          sql.OpenDB(connector),
		writeBatchDelay: writeBatchDelay,
	}
	h.writer.SetMaxOpenConns(1)
	h.writerGroup = newGroupedWrite(h)
	t.Cleanup(func() { closeTestDB(t, h) })
	batchDeadline := make(chan time.Time, 1)
	h.writerGroup.newBatchTimer = func(time.Duration) groupedWriteTimer {
		return manualGroupedWriteTimer{channel: batchDeadline}
	}

	first, err := h.BeginWriteTx(context.Background())
	if err != nil {
		t.Fatalf("begin first caller: %v", err)
	}
	cleanupWriteTx(t, first)
	firstExecDone := make(chan error, 1)
	go func() {
		_, err := first.ExecContext(context.Background(), "BLOCK_FIRST")
		firstExecDone <- err
	}()
	select {
	case <-firstBlockStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first caller did not reach the blocking driver")
	}

	secondStarted := make(chan struct{})
	secondResult := make(chan struct {
		tx  *Tx
		err error
	}, 1)
	secondResultRead := false
	t.Cleanup(func() {
		releaseFirst()
		releaseSecond()
		if err := first.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Errorf("rollback first caller during cleanup: %v", err)
		}
		h.writerGroup.close()
		if !secondResultRead {
			select {
			case result := <-secondResult:
				if result.tx != nil {
					if err := result.tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
						t.Errorf("rollback second caller during cleanup: %v", err)
					}
				}
			case <-time.After(time.Second):
				t.Error("second begin did not finish during cleanup")
			}
		}
	})
	go func() {
		tx, err := h.BeginWriteTx(context.Background())
		secondStarted <- struct{}{}
		secondResult <- struct {
			tx  *Tx
			err error
		}{tx: tx, err: err}
	}()
	waitForQueuedWriteCount(t, h.writerGroup, 1)
	thirdResult := make(chan struct {
		tx  *Tx
		err error
	}, 1)
	thirdResultRead := false
	t.Cleanup(func() {
		if !thirdResultRead {
			select {
			case result := <-thirdResult:
				if result.tx != nil {
					if err := result.tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
						t.Errorf("rollback third caller during cleanup: %v", err)
					}
				}
			case <-time.After(time.Second):
				t.Error("third begin did not finish during cleanup")
			}
		}
	})
	go func() {
		tx, err := h.BeginWriteTx(context.Background())
		thirdResult <- struct {
			tx  *Tx
			err error
		}{tx: tx, err: err}
	}()
	waitForQueuedWriteCount(t, h.writerGroup, 2)
	releaseFirst()
	if err := <-firstExecDone; err != nil {
		t.Fatalf("first caller blocking statement: %v", err)
	}
	firstCommit := make(chan error, 1)
	go func() { firstCommit <- first.Commit() }()
	<-secondStarted
	second := <-secondResult
	secondResultRead = true
	if second.err != nil {
		t.Fatalf("begin second caller: %v", second.err)
	}
	cleanupWriteTx(t, second.tx)

	statementCtx, cancelStatement := context.WithCancel(context.Background())
	statementDone := make(chan error, 1)
	go func() {
		_, err := second.tx.ExecContext(statementCtx, "BLOCK_SECOND")
		statementDone <- err
	}()
	select {
	case <-secondBlockStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("active statement did not reach the blocking driver")
	}
	cancelStatement()
	select {
	case err := <-statementDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("active statement error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled active statement did not return promptly")
	}
	releaseSecond()
	third := <-thirdResult
	thirdResultRead = true
	if third.err != nil {
		t.Fatalf("begin third caller after active cancellation: %v", third.err)
	}
	cleanupWriteTx(t, third.tx)
	if _, err := third.tx.ExecContext(context.Background(), "THIRD"); err != nil {
		t.Fatalf("write third caller: %v", err)
	}
	thirdCommit := make(chan error, 1)
	go func() { thirdCommit <- third.tx.Commit() }()
	batchDeadline <- time.Now()
	if err := <-firstCommit; err != nil {
		t.Fatalf("first caller after sibling cancellation: %v", err)
	}
	if err := <-thirdCommit; err != nil {
		t.Fatalf("third caller after sibling cancellation: %v", err)
	}

	connector.mu.Lock()
	queries := append([]string(nil), connector.queries...)
	connector.mu.Unlock()
	commits, batchRollbacks := 0, 0
	var callerRollbacks []string
	for _, query := range queries {
		normalized := strings.ToUpper(strings.TrimSpace(query))
		if normalized == "COMMIT" {
			commits++
		}
		if normalized == "ROLLBACK" {
			batchRollbacks++
		}
		if strings.HasPrefix(normalized, "ROLLBACK TO ") {
			callerRollbacks = append(callerRollbacks, normalized)
		}
	}
	if commits != 1 || batchRollbacks != 0 || len(callerRollbacks) != 1 || callerRollbacks[0] != "ROLLBACK TO STORE_WRITE_2" {
		t.Fatalf("writer commands have COMMIT=%d, ROLLBACK=%d, caller rollbacks=%v; want one batch commit and only the canceled caller's rollback: %v", commits, batchRollbacks, callerRollbacks, queries)
	}
}

func waitForQueuedWriteCount(t *testing.T, group *groupedWrite, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(group.queue) < want {
		if time.Now().After(deadline) {
			t.Fatalf("queued writes = %d, want at least %d", len(group.queue), want)
		}
		runtime.Gosched()
	}
}

func waitForGroupedCommandCount(t *testing.T, tx *groupedTx, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for len(tx.commands) < want {
		if time.Now().After(deadline) {
			t.Fatalf("queued transaction commands = %d, want at least %d", len(tx.commands), want)
		}
		runtime.Gosched()
	}
}

func TestCloseKeepsProcessLockDuringCanceledCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	h, err := Open(path, testKey(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestDB(t, h)
	if err := h.writer.Close(); err != nil {
		t.Fatal(err)
	}

	commitStarted := make(chan struct{})
	releaseCommit := make(chan struct{})
	connector := &blockingCommitConnector{commitStarted: commitStarted, releaseCommit: releaseCommit}
	h.writer = sql.OpenDB(connector)
	h.writer.SetMaxOpenConns(1)
	h.serverAdminGuard = false

	var releaseOnce sync.Once
	releaseDriverCommit := func() {
		releaseOnce.Do(func() { close(releaseCommit) })
	}
	ctx, cancel := context.WithCancel(context.Background())
	var tx *Tx
	defer func() {
		releaseDriverCommit()
		if tx != nil {
			if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
				t.Errorf("rollback transaction after test failure: %v", err)
			}
		}
	}()

	tx, err = h.BeginWriteTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	commitDone := make(chan error, 1)
	go func() { commitDone <- tx.Commit() }()
	select {
	case <-commitStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("driver Commit did not start")
	}

	cancel()
	rollbackDone := make(chan struct{})
	go func() {
		tx.rollbackFromContext()
		close(rollbackDone)
	}()
	closeDone := make(chan error, 1)
	closeStarted := make(chan struct{})
	go func() {
		close(closeStarted)
		closeDone <- h.Close()
	}()
	<-closeStarted
	select {
	case <-rollbackDone:
		t.Fatal("context rollback finished while driver Commit was still blocked")
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case err := <-closeDone:
		t.Fatalf("Close() returned while driver Commit was still blocked: %v", err)
	default:
	}
	assertSecondProcessOpenFails(t, path)

	releaseDriverCommit()
	select {
	case err := <-commitDone:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Commit() after releasing driver: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Commit() remained blocked after releasing driver")
	}
	select {
	case <-rollbackDone:
	case <-time.After(5 * time.Second):
		t.Fatal("context rollback remained blocked after Commit() returned")
	}
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close() after Commit() returned: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close() remained blocked after Commit() returned")
	}

	reopened, err := Open(path, testKey(), Options{})
	if err != nil {
		t.Fatalf("Open() after transaction connection was released: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("Close() reopened database: %v", err)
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
	const rowCount = 100
	type scanRequest struct {
		minimumRows int
		release     <-chan struct{}
	}
	type scanReady struct {
		readerID int
		err      error
	}
	type scanResult struct {
		readerID int
		err      error
	}
	requests := make([]chan scanRequest, readerCount)
	ready := make(chan scanReady, readerCount)
	results := make(chan scanResult, readerCount)
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for readerID := range readerCount {
		requests[readerID] = make(chan scanRequest)
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				case request := <-requests[readerID]:
					results <- scanResult{readerID: readerID, err: verifyConcurrentRowsAtSnapshot(h, request.minimumRows, func(err error) {
						ready <- scanReady{readerID: readerID, err: err}
						<-request.release
					})}
				}
			}
		})
	}
	defer func() {
		close(stop)
		readers.Wait()
	}()

	if _, err := h.ExecContext(context.Background(), `INSERT INTO concurrent_rows(id, value) VALUES (1, ?)`, "row-0001"); err != nil {
		t.Fatal(err)
	}
	for id := 1; id <= rowCount; id++ {
		release := make(chan struct{})
		for readerID := range readerCount {
			requests[readerID] <- scanRequest{minimumRows: id, release: release}
		}
		for range readerCount {
			if result := <-ready; result.err != nil {
				close(release)
				t.Fatalf("reader %d could not start scan after %d committed rows: %v", result.readerID, id, result.err)
			}
		}
		if id < rowCount {
			nextID := id + 1
			if _, err := h.ExecContext(context.Background(), `INSERT INTO concurrent_rows(id, value) VALUES (?, ?)`, nextID, fmt.Sprintf("row-%04d", nextID)); err != nil {
				close(release)
				t.Fatal(err)
			}
		}
		close(release)
		for range readerCount {
			if result := <-results; result.err != nil {
				t.Fatalf("reader %d scan failed: %v", result.readerID, result.err)
			}
		}
	}
	var count int
	if err := h.QueryRowContext(context.Background(), `SELECT count(*) FROM concurrent_rows`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != rowCount {
		t.Fatalf("committed row count = %d, want %d", count, rowCount)
	}
	if err := verifyConcurrentRowsAtSnapshot(h, rowCount, nil); err != nil {
		t.Fatalf("final committed row values: %v", err)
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

func TestMigratorRebuildPreservesCascadingChildrenAndRestoresForeignKeys(t *testing.T) {
	migrations := migrationFS(
		migration("000001_create_parent.sql", `
CREATE TABLE parents (
	id INTEGER PRIMARY KEY,
	name TEXT NOT NULL
);
CREATE TABLE children (
	id INTEGER PRIMARY KEY,
	parent_id INTEGER NOT NULL REFERENCES parents(id) ON DELETE CASCADE
);
INSERT INTO parents(id, name) VALUES (1, 'parent');
INSERT INTO children(id, parent_id) VALUES (1, 1);
`),
		migration("000002_rebuild_parent.sql", `-- teagram: foreign-keys=off
CREATE TABLE parents_new (
	id INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	note TEXT NOT NULL DEFAULT ''
);
INSERT INTO parents_new(id, name) SELECT id, name FROM parents;
DROP TABLE parents;
ALTER TABLE parents_new RENAME TO parents;
`),
	)
	h, err := openWithMigrations(context.Background(), filepath.Join(t.TempDir(), "store.db"), testKey(), Options{}, migrations)
	if err != nil {
		t.Fatalf("open database with parent rebuild migration: %v", err)
	}
	defer closeTestDB(t, h)

	var childCount int
	if err := h.QueryRowContext(context.Background(), `SELECT count(*) FROM children`).Scan(&childCount); err != nil {
		t.Fatalf("count children after parent rebuild: %v", err)
	}
	if childCount != 1 {
		t.Fatalf("child count after parent rebuild = %d, want 1", childCount)
	}
	if got := pragmaInt(t, h.writer, "foreign_keys"); got != 1 {
		t.Fatalf("foreign_keys after migration = %d, want 1", got)
	}
	if _, err := h.ExecContext(context.Background(), `DELETE FROM parents WHERE id = 1`); err != nil {
		t.Fatalf("delete parent after migration: %v", err)
	}
	if err := h.QueryRowContext(context.Background(), `SELECT count(*) FROM children`).Scan(&childCount); err != nil {
		t.Fatalf("count children after cascading delete: %v", err)
	}
	if childCount != 0 {
		t.Fatalf("child count after cascading delete = %d, want 0", childCount)
	}
}

func TestMigratorRejectsUnsafeDropTableDirectiveForms(t *testing.T) {
	const schema = `
CREATE TABLE parents (id INTEGER PRIMARY KEY);
CREATE TABLE children (
	id INTEGER PRIMARY KEY,
	parent_id INTEGER NOT NULL REFERENCES parents(id) ON DELETE CASCADE
);
INSERT INTO parents(id) VALUES (1);
INSERT INTO children(id, parent_id) VALUES (1, 1);
`
	const rebuild = `
CREATE TABLE parents_new (id INTEGER PRIMARY KEY);
INSERT INTO parents_new(id) SELECT id FROM parents;
DROP TABLE parents;
ALTER TABLE parents_new RENAME TO parents;
`

	for _, test := range []struct {
		name          string
		directive     string
		dropStatement string
	}{
		{name: "missing directive"},
		{name: "comment between drop table keywords", dropStatement: "DROP/* a comment is SQLite whitespace */TABLE"},
		{name: "misplaced", directive: "-- migration header\n-- teagram: foreign-keys=off\n"},
		{name: "misspelled", directive: "--teagram: foreign-keys=off\n"},
		{name: "uppercase marker", directive: "-- Teagram: foreign-keys=off\n"},
		{name: "missing colon", directive: "-- teagram foreign-keys=off\n"},
		{name: "alphanumeric marker", directive: "-- teagramforeignkeys=off\n"},
		{name: "underscore marker", directive: "-- teagram_foreign_keys=off\n"},
		{name: "hyphen marker", directive: "-- teagram-foreign-keys=off\n"},
		{name: "byte order mark", directive: "\ufeff-- teagram: foreign-keys=off\n"},
		{name: "unknown directive", directive: "-- teagram: foreign-keys=on\n"},
		{name: "whitespace", directive: " -- teagram: foreign-keys=off\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "store.db")
			key := testKey()
			baseline := migrationFS(migration("000001_schema.sql", schema))
			h, err := openWithMigrations(context.Background(), path, key, Options{}, baseline)
			if err != nil {
				t.Fatalf("open baseline database: %v", err)
			}
			if err := h.Close(); err != nil {
				t.Fatalf("close baseline database: %v", err)
			}

			rebuildSQL := rebuild
			if test.dropStatement != "" {
				rebuildSQL = strings.Replace(rebuild, "DROP TABLE", test.dropStatement, 1)
			}
			migrations := migrationFS(
				migration("000001_schema.sql", schema),
				migration("000002_rebuild_parent.sql", test.directive+rebuildSQL),
			)
			if _, err := openWithMigrations(context.Background(), path, key, Options{}, migrations); err == nil || !strings.Contains(err.Error(), "directive") {
				t.Fatalf("migration error = %v, want rejection requiring the exact directive", err)
			}

			h, err = openWithMigrations(context.Background(), path, key, Options{}, baseline)
			if err != nil {
				t.Fatalf("reopen after rejecting malformed directive: %v", err)
			}
			defer closeTestDB(t, h)

			var childCount int
			if err := h.QueryRowContext(context.Background(), `SELECT count(*) FROM children`).Scan(&childCount); err != nil {
				t.Fatalf("count children after rejecting malformed directive: %v", err)
			}
			if childCount != 1 {
				t.Fatalf("child count after rejecting malformed directive = %d, want 1", childCount)
			}
		})
	}
}

func TestMigratorAllowsDropTableMentionsInCommentsAndStrings(t *testing.T) {
	migrations := migrationFS(
		migration("000001_schema.sql", `
CREATE TABLE parents (id INTEGER PRIMARY KEY);
CREATE TABLE children (
	id INTEGER PRIMARY KEY,
	parent_id INTEGER NOT NULL REFERENCES parents(id) ON DELETE CASCADE
);
INSERT INTO parents(id) VALUES (1);
INSERT INTO children(id, parent_id) VALUES (1, 1);
`),
		migration("000002_notes.sql", `
-- DROP TABLE parents is mentioned here, but this migration keeps the table.
CREATE TABLE migration_notes (
	message TEXT NOT NULL DEFAULT 'DROP TABLE parents'
);
INSERT INTO migration_notes DEFAULT VALUES;
`),
	)
	h, err := openWithMigrations(context.Background(), filepath.Join(t.TempDir(), "store.db"), testKey(), Options{}, migrations)
	if err != nil {
		t.Fatalf("open database with DROP TABLE mentions in comments and strings: %v", err)
	}
	defer closeTestDB(t, h)

	if got := pragmaInt(t, h.writer, "foreign_keys"); got != 1 {
		t.Fatalf("foreign_keys after migration = %d, want 1", got)
	}
	var childCount int
	if err := h.QueryRowContext(context.Background(), `SELECT count(*) FROM children`).Scan(&childCount); err != nil {
		t.Fatalf("count children after mention-only migration: %v", err)
	}
	if childCount != 1 {
		t.Fatalf("child count after mention-only migration = %d, want 1", childCount)
	}
	var message string
	if err := h.QueryRowContext(context.Background(), `SELECT message FROM migration_notes`).Scan(&message); err != nil {
		t.Fatalf("read migration note: %v", err)
	}
	if message != "DROP TABLE parents" {
		t.Fatalf("migration note = %q, want literal DROP TABLE mention", message)
	}
}

func TestMigratorKeepsForeignKeyActionsEnabledForOrdinaryMigrations(t *testing.T) {
	migrations := migrationFS(
		migration("000001_create_parent.sql", `
CREATE TABLE parents (
	id INTEGER PRIMARY KEY,
	name TEXT NOT NULL
);
CREATE TABLE children (
	id INTEGER PRIMARY KEY,
	parent_id INTEGER NOT NULL REFERENCES parents(id) ON DELETE CASCADE
);
INSERT INTO parents(id, name) VALUES (1, 'original');
INSERT INTO children(id, parent_id) VALUES (1, 1);
`),
		migration("000002_replace_parent.sql", `
DELETE FROM parents WHERE id = 1;
INSERT INTO parents(id, name) VALUES (1, 'replacement');
`),
	)
	h, err := openWithMigrations(context.Background(), filepath.Join(t.TempDir(), "store.db"), testKey(), Options{}, migrations)
	if err != nil {
		t.Fatalf("open database with parent replacement migration: %v", err)
	}
	defer closeTestDB(t, h)

	var childCount int
	if err := h.QueryRowContext(context.Background(), `SELECT count(*) FROM children`).Scan(&childCount); err != nil {
		t.Fatalf("count children after parent replacement: %v", err)
	}
	if childCount != 0 {
		t.Fatalf("child count after parent replacement = %d, want 0 after ON DELETE CASCADE", childCount)
	}
}

func TestMigratorRejectsForeignKeyViolationsAndKeepsMigrationPending(t *testing.T) {
	const schema = `
CREATE TABLE parents (id INTEGER PRIMARY KEY);
CREATE TABLE children (
	id INTEGER PRIMARY KEY,
	parent_id INTEGER NOT NULL REFERENCES parents(id) ON DELETE CASCADE
);
INSERT INTO parents(id) VALUES (1);
INSERT INTO children(id, parent_id) VALUES (1, 1);
`
	path := filepath.Join(t.TempDir(), "store.db")
	key := testKey()
	baseline := migrationFS(migration("000001_schema.sql", schema))
	h, err := openWithMigrations(context.Background(), path, key, Options{}, baseline)
	if err != nil {
		t.Fatalf("open baseline database: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("close baseline database: %v", err)
	}

	withOrphan := migrationFS(
		migration("000001_schema.sql", schema),
		migration("000002_orphan_child.sql", `-- teagram: foreign-keys=off
DELETE FROM parents WHERE id = 1;`),
	)
	if _, err := openWithMigrations(context.Background(), path, key, Options{}, withOrphan); err == nil || !strings.Contains(err.Error(), "foreign-key violation") {
		t.Fatalf("orphaning migration error = %v, want a foreign-key violation", err)
	}

	h, err = openWithMigrations(context.Background(), path, key, Options{}, baseline)
	if err != nil {
		t.Fatalf("reopen after rejecting orphaning migration: %v", err)
	}
	defer closeTestDB(t, h)
	for _, table := range []string{"parents", "children"} {
		var count int
		if err := h.QueryRowContext(context.Background(), `SELECT count(*) FROM `+table).Scan(&count); err != nil {
			t.Fatalf("count %s after rejected migration: %v", table, err)
		}
		if count != 1 {
			t.Fatalf("%s row count after rejected migration = %d, want 1", table, count)
		}
	}
	var applied int
	if err := h.QueryRowContext(context.Background(), `SELECT count(*) FROM _sqlite_migrations WHERE version = '2'`).Scan(&applied); err != nil {
		t.Fatalf("read migration history after rejection: %v", err)
	}
	if applied != 0 {
		t.Fatalf("orphaning migration history rows = %d, want 0", applied)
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

func TestCanceledMigrationRollsBackBeforeCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	h, err := openWithMigrations(context.Background(), path, testKey(), Options{}, migrationFS())
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestDB(t, h)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := h.writer.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		if closeErr := conn.Close(); closeErr != nil {
			t.Errorf("close migration connection after begin failure: %v", closeErr)
		}
		t.Fatal(err)
	}
	migrationFinished := false
	defer func() {
		if migrationFinished {
			return
		}
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Errorf("rollback migration transaction: %v", err)
		}
		if err := conn.Close(); err != nil {
			t.Errorf("close migration connection: %v", err)
		}
	}()
	if _, err := tx.ExecContext(context.Background(), `CREATE TABLE canceled_migration (id INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(context.Background(), `INSERT INTO _sqlite_migrations(version, sha256) VALUES ('1', 'test-hash')`); err != nil {
		t.Fatal(err)
	}
	cancel()
	err = commitMigration(ctx, conn, tx, "000001_test")
	migrationFinished = true
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("commitMigration() error = %v, want context.Canceled", err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	pool, err := openPool(path, testKey(), "rw", defaultSynchronousValue)
	if err != nil {
		t.Fatalf("inspect database after canceled migration: %v", err)
	}
	defer func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close database inspection pool: %v", err)
		}
	}()
	var schemaCount int
	if err := pool.QueryRowContext(context.Background(), `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'canceled_migration'`).Scan(&schemaCount); err != nil {
		t.Fatal(err)
	}
	if schemaCount != 0 {
		t.Fatalf("canceled migration left %d schema tables behind, want 0", schemaCount)
	}
	var migrationCount int
	if err := pool.QueryRowContext(context.Background(), `SELECT count(*) FROM _sqlite_migrations WHERE version = '1'`).Scan(&migrationCount); err != nil {
		t.Fatal(err)
	}
	if migrationCount != 0 {
		t.Fatalf("canceled migration left %d history rows behind, want 0", migrationCount)
	}
}

func TestMigratorRejectsTransactionControlAndRollsBackSchemaAndHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	key := testKey()
	h, err := openWithMigrations(context.Background(), path, key, Options{}, migrationFS())
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	bad := migrationFS(migration("000001_bad.sql", `CREATE TABLE committed_outside_history (id INTEGER); COMMIT;`))
	if _, err := openWithMigrations(context.Background(), path, key, Options{}, bad); err == nil {
		t.Fatal("migration with COMMIT succeeded")
	}

	pool, err := openPool(path, key, "rw", defaultSynchronousValue)
	if err != nil {
		t.Fatalf("inspect database after rejected migration: %v", err)
	}
	defer func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close database inspection pool: %v", err)
		}
	}()
	var schemaCount int
	if err := pool.QueryRowContext(context.Background(), `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'committed_outside_history'`).Scan(&schemaCount); err != nil {
		t.Fatal(err)
	}
	if schemaCount != 0 {
		t.Fatalf("transaction-control migration left %d schema tables behind, want 0", schemaCount)
	}
	var migrationTableCount int
	if err := pool.QueryRowContext(context.Background(), `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = '_sqlite_migrations'`).Scan(&migrationTableCount); err != nil {
		t.Fatal(err)
	}
	if migrationTableCount != 1 {
		t.Fatalf("migration history table count = %d, want the existing table", migrationTableCount)
	}
	var migrationCount int
	if err := pool.QueryRowContext(context.Background(), `SELECT count(*) FROM _sqlite_migrations`).Scan(&migrationCount); err != nil {
		t.Fatal(err)
	}
	if migrationCount != 0 {
		t.Fatalf("transaction-control migration recorded %d applied versions, want 0", migrationCount)
	}
}

func TestMigratorAuthorizerRejectsControlAfterKeywordIdentifiers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	key := testKey()
	h, err := openWithMigrations(context.Background(), path, key, Options{}, migrationFS())
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	bad := migrationFS(migration("000001_bad.sql", `CREATE TABLE trigger (begin TEXT); COMMIT;`))
	if _, err := openWithMigrations(context.Background(), path, key, Options{}, bad); err == nil {
		t.Fatal("migration COMMIT after keyword identifiers succeeded")
	}

	pool, err := openPool(path, key, "rw", defaultSynchronousValue)
	if err != nil {
		t.Fatalf("inspect database after rejected migration: %v", err)
	}
	defer func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close database inspection pool: %v", err)
		}
	}()
	var schemaCount int
	if err := pool.QueryRowContext(context.Background(), `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'trigger'`).Scan(&schemaCount); err != nil {
		t.Fatal(err)
	}
	if schemaCount != 0 {
		t.Fatalf("transaction-control migration left %d schema tables behind, want 0", schemaCount)
	}
	var migrationCount int
	if err := pool.QueryRowContext(context.Background(), `SELECT count(*) FROM _sqlite_migrations`).Scan(&migrationCount); err != nil {
		t.Fatal(err)
	}
	if migrationCount != 0 {
		t.Fatalf("transaction-control migration recorded %d applied versions, want 0", migrationCount)
	}
}

func TestMigratorAppliesTriggerWithUnquotedEndColumn(t *testing.T) {
	migrations := migrationFS(migration("000001_trigger.sql", `
CREATE TABLE trigger_end_test (
	id INTEGER PRIMARY KEY,
	source_value TEXT NOT NULL,
	end TEXT NOT NULL DEFAULT ''
);
CREATE TRIGGER trigger_end_test_insert AFTER INSERT ON trigger_end_test BEGIN
	UPDATE trigger_end_test SET end = NEW.source_value WHERE id = NEW.id;
END;
`))
	h, err := openWithMigrations(context.Background(), filepath.Join(t.TempDir(), "store.db"), testKey(), Options{}, migrations)
	if err != nil {
		t.Fatalf("open database with end-column trigger migration: %v", err)
	}
	defer closeTestDB(t, h)

	if _, err := h.ExecContext(context.Background(), `INSERT INTO trigger_end_test(source_value) VALUES ('trigger applied')`); err != nil {
		t.Fatalf("insert row for migration trigger: %v", err)
	}
	var got string
	if err := h.QueryRowContext(context.Background(), `SELECT end FROM trigger_end_test WHERE id = 1`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "trigger applied" {
		t.Fatalf("trigger column value = %q, want %q", got, "trigger applied")
	}
}

func TestCustomEmojiReferenceMigrationBackfillsAndMaintainsIndexedReferences(t *testing.T) {
	ctx := context.Background()
	const migrationName = "20261207000001_custom_emoji_message_references.sql"
	migrationSQL, err := fs.ReadFile(embeddedMigrations, "migrations_sqlite/"+migrationName)
	if err != nil {
		t.Fatalf("read custom emoji reference migration: %v", err)
	}
	schema := migration("20261206000001_schema.sql", `
CREATE TABLE messages (
	owner_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	deleted INTEGER NOT NULL DEFAULT 0,
	expires_at INTEGER,
	entities TEXT,
	PRIMARY KEY (owner_id, local_id)
);
CREATE TABLE channel_messages (
	channel_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	deleted INTEGER NOT NULL DEFAULT 0,
	expires_at INTEGER,
	entities TEXT,
	PRIMARY KEY (channel_id, local_id)
);
CREATE TABLE polls (
	id INTEGER PRIMARY KEY,
	description_entities TEXT NOT NULL
);
CREATE TABLE poll_message_copies (
	owner_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	poll_id INTEGER NOT NULL,
	PRIMARY KEY (owner_id, local_id)
);
CREATE TABLE channel_poll_messages (
	channel_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	poll_id INTEGER NOT NULL,
	PRIMARY KEY (channel_id, local_id)
);
`)
	path := filepath.Join(t.TempDir(), "store.db")
	h, err := openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(schema))
	if err != nil {
		t.Fatalf("open pre-reference SQLite schema: %v", err)
	}
	seed := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO messages(owner_id, local_id, entities) VALUES (1, 1, ?)`, []any{`{"version":1,"entities":[{"type":18,"argument":101}]}`}},
		{`INSERT INTO channel_messages(channel_id, local_id, entities) VALUES (9, 1, ?)`, []any{`{"version":1,"entities":[{"type":18,"argument":201}]}`}},
		{`INSERT INTO polls(id, description_entities) VALUES (1, ?)`, []any{`{"version":1,"entities":[{"type":18,"argument":301}]}`}},
		{`INSERT INTO polls(id, description_entities) VALUES (2, ?)`, []any{`{"version":1,"entities":[{"type":18,"argument":401}]}`}},
		{`INSERT INTO poll_message_copies(owner_id, local_id, poll_id) VALUES (1, 2, 1)`, nil},
		{`INSERT INTO channel_poll_messages(channel_id, local_id, poll_id) VALUES (9, 2, 2)`, nil},
		{`WITH RECURSIVE ids(id) AS (
			SELECT 1 UNION ALL SELECT id + 1 FROM ids WHERE id < 502
		) INSERT INTO messages(owner_id, local_id, entities)
		  SELECT 2, id, ? FROM ids`, []any{`{"version":1,"entities":[{"type":18,"argument":501}]}`}},
	}
	for _, statement := range seed {
		if _, err := h.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatalf("seed pre-reference SQLite row: %v", err)
		}
	}
	if err := h.Close(); err != nil {
		t.Fatalf("close pre-reference SQLite schema: %v", err)
	}

	allMigrations := migrationFS(schema, migration(migrationName, string(migrationSQL)))
	h, err = openWithMigrations(ctx, path, testKey(), Options{}, allMigrations)
	if err != nil {
		t.Fatalf("apply custom emoji reference migration: %v", err)
	}
	defer closeTestDB(t, h)
	for _, want := range []struct {
		kind, scope, local, file int64
	}{
		{0, 1, 1, 101},
		{1, 9, 1, 201},
		{2, 1, 2, 301},
		{3, 9, 2, 401},
	} {
		var count int
		if err := h.QueryRowContext(ctx, `
			SELECT count(*) FROM _sqlite_custom_emoji_message_references
			WHERE source_kind = ? AND scope_id = ? AND local_id = ? AND file_id = ?`,
			want.kind, want.scope, want.local, want.file).Scan(&count); err != nil {
			t.Fatalf("read backfilled custom emoji reference %+v: %v", want, err)
		}
		if count != 1 {
			t.Errorf("backfilled custom emoji reference %+v appears %d times, want once", want, count)
		}
	}
	var pagedCount int
	if err := h.QueryRowContext(ctx, `
		SELECT count(*) FROM _sqlite_custom_emoji_message_references
		WHERE source_kind = 0 AND scope_id = 2 AND file_id = 501
	`).Scan(&pagedCount); err != nil {
		t.Fatalf("count references across backfill batches: %v", err)
	}
	if pagedCount != 502 {
		t.Fatalf("backfilled message references = %d, want all 502 rows across batches", pagedCount)
	}

	var plan strings.Builder
	rows, err := h.QueryContext(ctx, `EXPLAIN QUERY PLAN
		SELECT file_id FROM _sqlite_custom_emoji_message_references
		INDEXED BY _sqlite_custom_emoji_message_references_lookup_idx
		WHERE source_kind = 0 AND scope_id = 1 AND entity_type = 18 AND file_id = 101`)
	if err != nil {
		t.Fatalf("explain indexed custom emoji lookup: %v", err)
	}
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			if closeErr := rows.Close(); closeErr != nil {
				t.Errorf("close custom emoji lookup plan: %v", closeErr)
			}
			t.Fatalf("scan custom emoji lookup plan: %v", err)
		}
		fmt.Fprintln(&plan, detail)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close custom emoji lookup plan: %v", err)
	}
	if !strings.Contains(plan.String(), "_sqlite_custom_emoji_message_references_lookup_idx") {
		t.Fatalf("custom emoji lookup plan = %q, want scoped reference index", plan.String())
	}

	for _, update := range []struct {
		query string
		args  []any
	}{
		{`UPDATE messages SET entities = ? WHERE owner_id = 1 AND local_id = 1`, []any{`{"version":1,"entities":[{"type":18,"argument":102}]}`}},
		{`UPDATE channel_messages SET entities = ? WHERE channel_id = 9 AND local_id = 1`, []any{`{"version":1,"entities":[{"type":18,"argument":202}]}`}},
		{`UPDATE polls SET description_entities = ? WHERE id = 1`, []any{`{"version":1,"entities":[{"type":18,"argument":302}]}`}},
	} {
		if _, err := h.ExecContext(ctx, update.query, update.args...); err != nil {
			t.Fatalf("update custom emoji reference source: %v", err)
		}
	}
	for _, want := range []struct {
		kind, scope, local, file int64
	}{
		{0, 1, 1, 102},
		{1, 9, 1, 202},
		{2, 1, 2, 302},
	} {
		var count int
		if err := h.QueryRowContext(ctx, `
			SELECT count(*) FROM _sqlite_custom_emoji_message_references
			WHERE source_kind = ? AND scope_id = ? AND local_id = ? AND file_id = ?`,
			want.kind, want.scope, want.local, want.file).Scan(&count); err != nil {
			t.Fatalf("read refreshed custom emoji reference %+v: %v", want, err)
		}
		if count != 1 {
			t.Errorf("refreshed custom emoji reference %+v appears %d times, want once", want, count)
		}
	}
}

func TestSearchTokenizerMigrationRebuildsExistingIndexes(t *testing.T) {
	ctx := context.Background()
	const previousMigrationName = "20261207000000_search_fts5.sql"
	const migrationName = "20261207000002_search_postgres_email_tokens.sql"
	previousSQL, err := fs.ReadFile(embeddedMigrations, "migrations_sqlite/"+previousMigrationName)
	if err != nil {
		t.Fatalf("read previous search migration: %v", err)
	}
	migrationSQL, err := fs.ReadFile(embeddedMigrations, "migrations_sqlite/"+migrationName)
	if err != nil {
		t.Fatalf("read search tokenizer migration: %v", err)
	}
	schema := migration("20261206000000_search_sources.sql", `
CREATE TABLE messages (message TEXT);
CREATE TABLE channel_messages (message TEXT);
CREATE TABLE users (first_name TEXT, last_name TEXT);
CREATE TABLE channels (title TEXT);
`)
	previousMigration := migration(previousMigrationName, string(previousSQL))
	path := filepath.Join(t.TempDir(), "store.db")
	h, err := openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(schema, previousMigration))
	if err != nil {
		t.Fatalf("open prior search schema: %v", err)
	}
	for _, statement := range []string{
		`INSERT INTO messages(message) VALUES ('contact foo@example.com')`,
		`INSERT INTO channel_messages(message) VALUES ('contact foo@example.com')`,
		`INSERT INTO users(first_name, last_name) VALUES ('foo@example.com', '')`,
		`INSERT INTO channels(title) VALUES ('foo@example.com')`,
	} {
		if _, err := h.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed prior search row: %v", err)
		}
	}
	if err := h.Close(); err != nil {
		t.Fatalf("close prior search schema: %v", err)
	}
	h, err = openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(
		schema,
		previousMigration,
		migration(migrationName, string(migrationSQL)),
	))
	if err != nil {
		t.Fatalf("apply search tokenizer migration: %v", err)
	}
	defer closeTestDB(t, h)
	for _, table := range []string{
		"messages_search_fts", "channel_messages_search_fts", "users_search_fts", "channels_search_fts",
	} {
		query := `SELECT count(*) FROM ` + table + ` WHERE ` + table + ` MATCH ?`
		var matches int
		if err := h.QueryRowContext(ctx, query, `"foo@example.com"`).Scan(&matches); err != nil {
			t.Fatalf("search rebuilt %s email token: %v", table, err)
		}
		if matches != 1 {
			t.Errorf("rebuilt %s email matches = %d, want 1", table, matches)
		}
	}
	var separatedMatches int
	if err := h.QueryRowContext(ctx, `SELECT count(*) FROM messages_search_fts
		WHERE messages_search_fts MATCH ?`, `"foo" AND "example" AND "com"`).Scan(&separatedMatches); err != nil {
		t.Fatalf("search separated email components: %v", err)
	}
	if separatedMatches != 0 {
		t.Fatalf("separated email component matches = %d, want 0", separatedMatches)
	}
}

func TestSearchNumericURLTokenizerMigrationRebuildsExistingIndexes(t *testing.T) {
	ctx := context.Background()
	const (
		ftsMigrationName       = "20261207000000_search_fts5.sql"
		tokenizerMigrationName = "20261207000002_search_postgres_email_tokens.sql"
		postingsMigrationName  = "20261207000003_search_global_postings.sql"
		compoundMigrationName  = "20261207000004_search_global_compound_terms.sql"
		migrationName          = "20261207000005_search_numeric_url_tokens.sql"
	)
	readMigration := func(name string) migrationFile {
		t.Helper()
		body, err := fs.ReadFile(embeddedMigrations, "migrations_sqlite/"+name)
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		return migration(name, string(body))
	}
	ftsMigration := readMigration(ftsMigrationName)
	tokenizerMigration := readMigration(tokenizerMigrationName)
	postingsMigration := readMigration(postingsMigrationName)
	compoundMigration := readMigration(compoundMigrationName)
	parserMigration := readMigration(migrationName)
	schema := migration("20261206000000_search_sources.sql", `
CREATE TABLE messages (
	owner_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	peer_type INTEGER NOT NULL,
	peer_id INTEGER NOT NULL,
	message TEXT NOT NULL,
	PRIMARY KEY (owner_id, local_id)
);
CREATE TABLE channel_messages (
	channel_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	message TEXT NOT NULL,
	PRIMARY KEY (channel_id, local_id)
);
CREATE TABLE users (first_name TEXT NOT NULL, last_name TEXT NOT NULL);
CREATE TABLE channels (title TEXT NOT NULL);
`)
	path := filepath.Join(t.TempDir(), "store.db")
	h, err := openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(
		schema, ftsMigration, tokenizerMigration, postingsMigration, compoundMigration,
	))
	if err != nil {
		t.Fatalf("open database before numeric and URL tokenizer migration: %v", err)
	}
	defer func() {
		if h != nil {
			closeTestDB(t, h)
		}
	}()
	for _, statement := range []string{
		`INSERT INTO messages(owner_id, local_id, peer_type, peer_id, message) VALUES (1, 1, 1, 2, 'price 12.34 units')`,
		`INSERT INTO messages(owner_id, local_id, peer_type, peer_id, message) VALUES (1, 2, 1, 2, 'visit https://example.com/path/index.html now')`,
		`INSERT INTO messages(owner_id, local_id, peer_type, peer_id, message) VALUES (1, 3, 1, 2, 'answer yes/no')`,
		`INSERT INTO channel_messages(channel_id, local_id, message) VALUES (9, 1, 'price 12.34 units')`,
		`INSERT INTO channel_messages(channel_id, local_id, message) VALUES (9, 2, 'visit https://example.com/path/index.html now')`,
		`INSERT INTO channel_messages(channel_id, local_id, message) VALUES (9, 3, 'answer yes/no')`,
		`INSERT INTO users(first_name, last_name) VALUES ('price 12.34', '')`,
		`INSERT INTO users(first_name, last_name) VALUES ('visit https://example.com/path/index.html', '')`,
		`INSERT INTO users(first_name, last_name) VALUES ('answer yes/no', '')`,
		`INSERT INTO channels(title) VALUES ('release 8.3.0')`,
		`INSERT INTO channels(title) VALUES ('visit https://example.com/path/index.html')`,
		`INSERT INTO channels(title) VALUES ('answer yes/no')`,
	} {
		if _, err := h.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed prior search index: %v", err)
		}
	}
	for _, statement := range []string{
		`INSERT INTO messages_search_fts(messages_search_fts) VALUES ('delete-all')`,
		`INSERT INTO messages_search_fts(rowid, message) SELECT rowid, replace(replace(replace(message, '.', ' '), '://', ' '), '/', ' ') FROM messages WHERE rowid <> 3`,
		`INSERT INTO messages_search_fts(rowid, message) SELECT rowid, 'answer yes /no' FROM messages WHERE rowid = 3`,
		`INSERT INTO channel_messages_search_fts(channel_messages_search_fts) VALUES ('delete-all')`,
		`INSERT INTO channel_messages_search_fts(rowid, message) SELECT rowid, replace(replace(replace(message, '.', ' '), '://', ' '), '/', ' ') FROM channel_messages WHERE rowid <> 3`,
		`INSERT INTO channel_messages_search_fts(rowid, message) SELECT rowid, 'answer yes /no' FROM channel_messages WHERE rowid = 3`,
		`INSERT INTO users_search_fts(users_search_fts) VALUES ('delete-all')`,
		`INSERT INTO users_search_fts(rowid, first_name, last_name) SELECT rowid, replace(replace(replace(first_name, '.', ' '), '://', ' '), '/', ' '), last_name FROM users WHERE rowid <> 3`,
		`INSERT INTO users_search_fts(rowid, first_name, last_name) SELECT rowid, 'answer yes /no', last_name FROM users WHERE rowid = 3`,
		`INSERT INTO channels_search_fts(channels_search_fts) VALUES ('delete-all')`,
		`INSERT INTO channels_search_fts(rowid, title) SELECT rowid, replace(replace(replace(title, '.', ' '), '://', ' '), '/', ' ') FROM channels WHERE rowid <> 3`,
		`INSERT INTO channels_search_fts(rowid, title) SELECT rowid, 'answer yes /no' FROM channels WHERE rowid = 3`,
		`DELETE FROM _sqlite_message_search_postings WHERE owner_id = 1 AND local_id = 1 AND lexeme = '12.34'`,
		`INSERT INTO _sqlite_message_search_postings(owner_id, local_id, lexeme) VALUES (1, 1, '12'), (1, 1, '34')`,
		`DELETE FROM _sqlite_channel_message_search_postings WHERE channel_id = 9 AND local_id = 1 AND lexeme = '12.34'`,
		`INSERT INTO _sqlite_channel_message_search_postings(channel_id, local_id, lexeme) VALUES (9, 1, '12'), (9, 1, '34')`,
		`DELETE FROM _sqlite_message_search_postings WHERE owner_id = 1 AND local_id = 2`,
		`INSERT INTO _sqlite_message_search_postings(owner_id, local_id, lexeme) VALUES (1, 2, 'visit'), (1, 2, 'https'), (1, 2, 'example'), (1, 2, 'com'), (1, 2, 'path'), (1, 2, 'index'), (1, 2, 'html'), (1, 2, 'now')`,
		`DELETE FROM _sqlite_channel_message_search_postings WHERE channel_id = 9 AND local_id = 2`,
		`INSERT INTO _sqlite_channel_message_search_postings(channel_id, local_id, lexeme) VALUES (9, 2, 'visit'), (9, 2, 'https'), (9, 2, 'example'), (9, 2, 'com'), (9, 2, 'path'), (9, 2, 'index'), (9, 2, 'html'), (9, 2, 'now')`,
		`DELETE FROM _sqlite_message_search_postings WHERE owner_id = 1 AND local_id = 3`,
		`INSERT INTO _sqlite_message_search_postings(owner_id, local_id, lexeme) VALUES (1, 3, 'answer'), (1, 3, 'yes'), (1, 3, '/no')`,
		`DELETE FROM _sqlite_channel_message_search_postings WHERE channel_id = 9 AND local_id = 3`,
		`INSERT INTO _sqlite_channel_message_search_postings(channel_id, local_id, lexeme) VALUES (9, 3, 'answer'), (9, 3, 'yes'), (9, 3, '/no')`,
	} {
		if _, err := h.ExecContext(ctx, statement); err != nil {
			t.Fatalf("simulate prior tokenizer indexes: %v", err)
		}
	}
	for _, test := range []struct {
		table string
		query string
	}{
		{table: "messages_search_fts", query: `"12" AND "34"`},
		{table: "channel_messages_search_fts", query: `"12" AND "34"`},
		{table: "users_search_fts", query: `"12" AND "34"`},
		{table: "channels_search_fts", query: `"8" AND "3" AND "0"`},
		{table: "messages_search_fts", query: `"https" AND "example" AND "com" AND "path" AND "index" AND "html"`},
		{table: "channel_messages_search_fts", query: `"https" AND "example" AND "com" AND "path" AND "index" AND "html"`},
		{table: "users_search_fts", query: `"https" AND "example" AND "com" AND "path" AND "index" AND "html"`},
		{table: "channels_search_fts", query: `"https" AND "example" AND "com" AND "path" AND "index" AND "html"`},
		{table: "messages_search_fts", query: `"yes" AND "/no"`},
		{table: "channel_messages_search_fts", query: `"yes" AND "/no"`},
		{table: "users_search_fts", query: `"yes" AND "/no"`},
		{table: "channels_search_fts", query: `"yes" AND "/no"`},
	} {
		var matches int
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+test.table+` WHERE `+test.table+` MATCH ?`, test.query).Scan(&matches); err != nil {
			t.Fatalf("verify prior split-token index in %s: %v", test.table, err)
		}
		if matches != 1 {
			t.Fatalf("prior split-token matches in %s = %d, want 1", test.table, matches)
		}
	}
	if err := h.Close(); err != nil {
		t.Fatalf("close prior tokenizer database: %v", err)
	}
	h = nil

	h, err = openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(
		schema, ftsMigration, tokenizerMigration, postingsMigration, compoundMigration, parserMigration,
	))
	if err != nil {
		t.Fatalf("apply numeric and URL tokenizer migration: %v", err)
	}
	for _, test := range []struct {
		table       string
		matching    string
		nonMatching string
	}{
		{table: "messages_search_fts", matching: `"12.34"`, nonMatching: `"12" AND "34"`},
		{table: "channel_messages_search_fts", matching: `"12.34"`, nonMatching: `"12" AND "34"`},
		{table: "users_search_fts", matching: `"12.34"`, nonMatching: `"12" AND "34"`},
		{table: "channels_search_fts", matching: `"8.3.0"`, nonMatching: `"8" AND "3" AND "0"`},
		{table: "messages_search_fts", matching: `"example.com/path/index.html" AND "example.com" AND "/path/index.html"`, nonMatching: `"https" AND "example" AND "com" AND "path" AND "index" AND "html"`},
		{table: "channel_messages_search_fts", matching: `"example.com/path/index.html" AND "example.com" AND "/path/index.html"`, nonMatching: `"https" AND "example" AND "com" AND "path" AND "index" AND "html"`},
		{table: "users_search_fts", matching: `"example.com/path/index.html" AND "example.com" AND "/path/index.html"`, nonMatching: `"https" AND "example" AND "com" AND "path" AND "index" AND "html"`},
		{table: "channels_search_fts", matching: `"example.com/path/index.html" AND "example.com" AND "/path/index.html"`, nonMatching: `"https" AND "example" AND "com" AND "path" AND "index" AND "html"`},
		{table: "messages_search_fts", matching: `"yes/no"`, nonMatching: `"yes" AND "/no"`},
		{table: "channel_messages_search_fts", matching: `"yes/no"`, nonMatching: `"yes" AND "/no"`},
		{table: "users_search_fts", matching: `"yes/no"`, nonMatching: `"yes" AND "/no"`},
		{table: "channels_search_fts", matching: `"yes/no"`, nonMatching: `"yes" AND "/no"`},
	} {
		for _, query := range []struct {
			text string
			want int
		}{{text: test.matching, want: 1}, {text: test.nonMatching, want: 0}} {
			var matches int
			if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+test.table+` WHERE `+test.table+` MATCH ?`, query.text).Scan(&matches); err != nil {
				t.Fatalf("search rebuilt %s for %q: %v", test.table, query.text, err)
			}
			if matches != query.want {
				t.Errorf("rebuilt %s matches for %q = %d, want %d", test.table, query.text, matches, query.want)
			}
		}
	}
	for _, table := range []struct {
		name  string
		where string
	}{
		{name: "_sqlite_message_search_postings", where: "owner_id = 1 AND local_id = 1"},
		{name: "_sqlite_channel_message_search_postings", where: "channel_id = 9 AND local_id = 1"},
	} {
		var decimalTokens, staleTokens int
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table.name+` WHERE `+table.where+` AND lexeme = '12.34'`).Scan(&decimalTokens); err != nil {
			t.Fatalf("count refreshed decimal postings in %s: %v", table.name, err)
		}
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table.name+` WHERE `+table.where+` AND lexeme IN ('12', '34')`).Scan(&staleTokens); err != nil {
			t.Fatalf("count stale split-number postings in %s: %v", table.name, err)
		}
		if decimalTokens != 1 || staleTokens != 0 {
			t.Errorf("refreshed %s postings: decimal=%d stale=%d, want decimal=1 stale=0", table.name, decimalTokens, staleTokens)
		}
	}
	for _, table := range []struct {
		name  string
		where string
	}{
		{name: "_sqlite_message_search_postings", where: "owner_id = 1 AND local_id = 2"},
		{name: "_sqlite_channel_message_search_postings", where: "channel_id = 9 AND local_id = 2"},
	} {
		var urlTokens, staleTokens int
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table.name+` WHERE `+table.where+` AND lexeme IN ('example.com/path/index.html', 'example.com', '/path/index.html')`).Scan(&urlTokens); err != nil {
			t.Fatalf("count refreshed URL postings in %s: %v", table.name, err)
		}
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table.name+` WHERE `+table.where+` AND lexeme IN ('https', 'example', 'com', 'path', 'index', 'html')`).Scan(&staleTokens); err != nil {
			t.Fatalf("count stale split URL postings in %s: %v", table.name, err)
		}
		if urlTokens != 3 || staleTokens != 0 {
			t.Errorf("refreshed %s postings: URL=%d stale=%d, want URL=3 stale=0", table.name, urlTokens, staleTokens)
		}
	}
	for _, table := range []struct {
		name  string
		where string
	}{
		{name: "_sqlite_message_search_postings", where: "owner_id = 1 AND local_id = 3"},
		{name: "_sqlite_channel_message_search_postings", where: "channel_id = 9 AND local_id = 3"},
	} {
		var compoundTokens, staleTokens int
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table.name+` WHERE `+table.where+` AND lexeme = 'yes/no'`).Scan(&compoundTokens); err != nil {
			t.Fatalf("count refreshed slash compound postings in %s: %v", table.name, err)
		}
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table.name+` WHERE `+table.where+` AND lexeme IN ('yes', '/no')`).Scan(&staleTokens); err != nil {
			t.Fatalf("count stale split slash postings in %s: %v", table.name, err)
		}
		if compoundTokens != 1 || staleTokens != 0 {
			t.Errorf("refreshed %s postings: compound=%d stale=%d, want compound=1 stale=0", table.name, compoundTokens, staleTokens)
		}
	}
}

func TestSearchSlashCompoundTokenizerMigrationRebuildsCompletedIndexes(t *testing.T) {
	ctx := context.Background()
	const (
		ftsMigrationName        = "20261207000000_search_fts5.sql"
		tokenizerMigrationName  = "20261207000002_search_postgres_email_tokens.sql"
		postingsMigrationName   = "20261207000003_search_global_postings.sql"
		compoundMigrationName   = "20261207000004_search_global_compound_terms.sql"
		numericURLMigrationName = "20261207000005_search_numeric_url_tokens.sql"
		migrationName           = "20261208000001_search_slash_compound_tokens.sql"
	)
	readMigration := func(name string) migrationFile {
		t.Helper()
		body, err := fs.ReadFile(embeddedMigrations, "migrations_sqlite/"+name)
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		return migration(name, string(body))
	}
	ftsMigration := readMigration(ftsMigrationName)
	tokenizerMigration := readMigration(tokenizerMigrationName)
	postingsMigration := readMigration(postingsMigrationName)
	compoundMigration := readMigration(compoundMigrationName)
	numericURLMigration := readMigration(numericURLMigrationName)
	slashCompoundMigration := readMigration(migrationName)
	schema := migration("20261206000000_search_sources.sql", `
CREATE TABLE messages (
	owner_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	peer_type INTEGER NOT NULL,
	peer_id INTEGER NOT NULL,
	message TEXT NOT NULL,
	PRIMARY KEY (owner_id, local_id)
);
CREATE TABLE channel_messages (
	channel_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	message TEXT NOT NULL,
	PRIMARY KEY (channel_id, local_id)
);
CREATE TABLE users (first_name TEXT NOT NULL, last_name TEXT NOT NULL);
CREATE TABLE channels (title TEXT NOT NULL);
`)
	path := filepath.Join(t.TempDir(), "store.db")
	h, err := openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(
		schema, ftsMigration, tokenizerMigration, postingsMigration, compoundMigration,
	))
	if err != nil {
		t.Fatalf("open database before numeric and URL tokenizer migration: %v", err)
	}
	defer func() {
		if h != nil {
			closeTestDB(t, h)
		}
	}()
	for _, statement := range []string{
		`INSERT INTO messages(owner_id, local_id, peer_type, peer_id, message) VALUES (1, 1, 1, 2, 'answer yes/no')`,
		`INSERT INTO channel_messages(channel_id, local_id, message) VALUES (9, 1, 'answer yes/no')`,
		`INSERT INTO users(first_name, last_name) VALUES ('answer yes/no', '')`,
		`INSERT INTO channels(title) VALUES ('answer yes/no')`,
	} {
		if _, err := h.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed slash compound source: %v", err)
		}
	}
	if err := h.Close(); err != nil {
		t.Fatalf("close pre-05 tokenizer database: %v", err)
	}
	h = nil

	h, err = openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(
		schema, ftsMigration, tokenizerMigration, postingsMigration, compoundMigration, numericURLMigration,
	))
	if err != nil {
		t.Fatalf("apply numeric and URL tokenizer migration: %v", err)
	}
	var incompleteSources int
	if err := h.QueryRowContext(ctx, `SELECT count(*) FROM _sqlite_global_search_postings_backfill WHERE complete = 0`).Scan(&incompleteSources); err != nil {
		t.Fatalf("read completed postings state after migration 05: %v", err)
	}
	if incompleteSources != 0 {
		t.Fatalf("incomplete source count after migration 05 = %d, want 0", incompleteSources)
	}

	for _, statement := range []string{
		`INSERT INTO messages_search_fts(messages_search_fts) VALUES ('delete-all')`,
		`INSERT INTO messages_search_fts(rowid, message) VALUES (1, 'answer yes /no')`,
		`INSERT INTO channel_messages_search_fts(channel_messages_search_fts) VALUES ('delete-all')`,
		`INSERT INTO channel_messages_search_fts(rowid, message) VALUES (1, 'answer yes /no')`,
		`INSERT INTO users_search_fts(users_search_fts) VALUES ('delete-all')`,
		`INSERT INTO users_search_fts(rowid, first_name, last_name) VALUES (1, 'answer yes /no', '')`,
		`INSERT INTO channels_search_fts(channels_search_fts) VALUES ('delete-all')`,
		`INSERT INTO channels_search_fts(rowid, title) VALUES (1, 'answer yes /no')`,
		`DELETE FROM _sqlite_message_search_postings WHERE owner_id = 1 AND local_id = 1`,
		`INSERT INTO _sqlite_message_search_postings(owner_id, local_id, lexeme) VALUES (1, 1, 'answer'), (1, 1, 'yes'), (1, 1, '/no')`,
		`DELETE FROM _sqlite_channel_message_search_postings WHERE channel_id = 9 AND local_id = 1`,
		`INSERT INTO _sqlite_channel_message_search_postings(channel_id, local_id, lexeme) VALUES (9, 1, 'answer'), (9, 1, 'yes'), (9, 1, '/no')`,
	} {
		if _, err := h.ExecContext(ctx, statement); err != nil {
			t.Fatalf("simulate completed indexes from migration 05: %v", err)
		}
	}
	for _, table := range []string{
		"messages_search_fts",
		"channel_messages_search_fts",
		"users_search_fts",
		"channels_search_fts",
	} {
		var priorMatches int
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE `+table+` MATCH ?`, `"yes" AND "/no"`).Scan(&priorMatches); err != nil {
			t.Fatalf("search prior slash-split index in %s: %v", table, err)
		}
		if priorMatches != 1 {
			t.Fatalf("prior slash-split matches in %s = %d, want 1", table, priorMatches)
		}
	}
	if err := h.Close(); err != nil {
		t.Fatalf("close database with completed migration 05 indexes: %v", err)
	}
	h = nil

	h, err = openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(
		schema, ftsMigration, tokenizerMigration, postingsMigration, compoundMigration,
		numericURLMigration, slashCompoundMigration,
	))
	if err != nil {
		t.Fatalf("apply slash compound tokenizer migration: %v", err)
	}
	for _, table := range []string{
		"messages_search_fts",
		"channel_messages_search_fts",
		"users_search_fts",
		"channels_search_fts",
	} {
		for _, query := range []struct {
			text string
			want int
		}{{text: `"yes/no"`, want: 1}, {text: `"yes" AND "/no"`, want: 0}} {
			var matches int
			if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE `+table+` MATCH ?`, query.text).Scan(&matches); err != nil {
				t.Fatalf("search rebuilt slash compound index in %s for %q: %v", table, query.text, err)
			}
			if matches != query.want {
				t.Errorf("rebuilt slash compound matches in %s for %q = %d, want %d", table, query.text, matches, query.want)
			}
		}
	}
	for _, table := range []struct {
		name  string
		where string
	}{
		{name: "_sqlite_message_search_postings", where: "owner_id = 1 AND local_id = 1"},
		{name: "_sqlite_channel_message_search_postings", where: "channel_id = 9 AND local_id = 1"},
	} {
		var compoundTokens, staleTokens int
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table.name+` WHERE `+table.where+` AND lexeme = 'yes/no'`).Scan(&compoundTokens); err != nil {
			t.Fatalf("count refreshed slash compound postings in %s: %v", table.name, err)
		}
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table.name+` WHERE `+table.where+` AND lexeme IN ('yes', '/no')`).Scan(&staleTokens); err != nil {
			t.Fatalf("count stale split slash postings in %s: %v", table.name, err)
		}
		if compoundTokens != 1 || staleTokens != 0 {
			t.Errorf("refreshed %s postings: compound=%d stale=%d, want compound=1 stale=0", table.name, compoundTokens, staleTokens)
		}
	}
	if err := h.QueryRowContext(ctx, `SELECT count(*) FROM _sqlite_global_search_postings_backfill WHERE complete = 0`).Scan(&incompleteSources); err != nil {
		t.Fatalf("read completed postings state after migration 06: %v", err)
	}
	if incompleteSources != 0 {
		t.Fatalf("incomplete source count after migration 06 = %d, want 0", incompleteSources)
	}
}

func TestSearchURLSchemeTokenizerMigrationRebuildsCompletedIndexes(t *testing.T) {
	ctx := context.Background()
	const (
		ftsMigrationName           = "20261207000000_search_fts5.sql"
		tokenizerMigrationName     = "20261207000002_search_postgres_email_tokens.sql"
		postingsMigrationName      = "20261207000003_search_global_postings.sql"
		compoundMigrationName      = "20261207000004_search_global_compound_terms.sql"
		numericURLMigrationName    = "20261207000005_search_numeric_url_tokens.sql"
		slashCompoundMigrationName = "20261208000001_search_slash_compound_tokens.sql"
		migrationName              = "20261208000002_search_url_scheme_tokens.sql"
	)
	readMigration := func(name string) migrationFile {
		t.Helper()
		body, err := fs.ReadFile(embeddedMigrations, "migrations_sqlite/"+name)
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		return migration(name, string(body))
	}
	ftsMigration := readMigration(ftsMigrationName)
	tokenizerMigration := readMigration(tokenizerMigrationName)
	postingsMigration := readMigration(postingsMigrationName)
	compoundMigration := readMigration(compoundMigrationName)
	numericURLMigration := readMigration(numericURLMigrationName)
	slashCompoundMigration := readMigration(slashCompoundMigrationName)
	urlSchemeMigration := readMigration(migrationName)
	schema := migration("20261206000000_search_sources.sql", `
CREATE TABLE messages (
	owner_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	peer_type INTEGER NOT NULL,
	peer_id INTEGER NOT NULL,
	message TEXT NOT NULL,
	PRIMARY KEY (owner_id, local_id)
);
CREATE TABLE channel_messages (
	channel_id INTEGER NOT NULL,
	local_id INTEGER NOT NULL,
	message TEXT NOT NULL,
	PRIMARY KEY (channel_id, local_id)
);
CREATE TABLE users (first_name TEXT NOT NULL, last_name TEXT NOT NULL);
CREATE TABLE channels (title TEXT NOT NULL);
`)
	path := filepath.Join(t.TempDir(), "store.db")
	previousMigrations := migrationFS(schema, ftsMigration, tokenizerMigration, postingsMigration,
		compoundMigration, numericURLMigration, slashCompoundMigration)
	h, err := openWithMigrations(ctx, path, testKey(), Options{}, previousMigrations)
	if err != nil {
		t.Fatalf("open database through completed URL tokenizer migration: %v", err)
	}
	defer func() {
		if h != nil {
			closeTestDB(t, h)
		}
	}()
	for _, statement := range []string{
		`INSERT INTO messages(owner_id, local_id, peer_type, peer_id, message) VALUES (1, 1, 1, 2, 'visit http://example.com/path/index.html now')`,
		`INSERT INTO channel_messages(channel_id, local_id, message) VALUES (9, 1, 'visit http://example.com/path/index.html now')`,
		`INSERT INTO users(first_name, last_name) VALUES ('visit http://example.com/path/index.html', '')`,
		`INSERT INTO channels(title) VALUES ('visit http://example.com/path/index.html')`,
		`INSERT OR IGNORE INTO _sqlite_message_search_postings(owner_id, local_id, lexeme) VALUES (1, 1, 'http://')`,
		`INSERT OR IGNORE INTO _sqlite_channel_message_search_postings(channel_id, local_id, lexeme) VALUES (9, 1, 'http://')`,
	} {
		if _, err := h.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed completed URL-token indexes: %v", err)
		}
	}
	for _, table := range []struct {
		name  string
		where string
	}{
		{name: "_sqlite_message_search_postings", where: "owner_id = 1 AND local_id = 1"},
		{name: "_sqlite_channel_message_search_postings", where: "channel_id = 9 AND local_id = 1"},
	} {
		var staleTokens int
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table.name+` WHERE `+table.where+` AND lexeme = 'http://'`).Scan(&staleTokens); err != nil {
			t.Fatalf("count prior scheme postings in %s: %v", table.name, err)
		}
		if staleTokens != 1 {
			t.Fatalf("prior scheme postings in %s = %d, want 1", table.name, staleTokens)
		}
	}
	if err := h.Close(); err != nil {
		t.Fatalf("close database with completed URL-token indexes: %v", err)
	}
	h = nil

	h, err = openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(schema, ftsMigration,
		tokenizerMigration, postingsMigration, compoundMigration, numericURLMigration,
		slashCompoundMigration, urlSchemeMigration))
	if err != nil {
		t.Fatalf("apply URL scheme tokenizer migration: %v", err)
	}
	for i, table := range []string{
		"messages_search_fts", "channel_messages_search_fts", "users_search_fts", "channels_search_fts",
	} {
		vocab := fmt.Sprintf("search_scheme_vocab_%d", i)
		if _, err := h.ExecContext(ctx, `CREATE VIRTUAL TABLE `+vocab+` USING fts5vocab(`+table+`, 'row')`); err != nil {
			t.Fatalf("create %s vocabulary: %v", table, err)
		}
		var staleTerms int
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+vocab+` WHERE term IN ('http://', 'https://')`).Scan(&staleTerms); err != nil {
			t.Fatalf("count stale URL scheme terms in %s: %v", table, err)
		}
		if staleTerms != 0 {
			t.Errorf("rebuilt %s still contains %d URL scheme terms, want 0", table, staleTerms)
		}
		var matches int
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE `+table+` MATCH ?`, `"example.com/path/index.html"`).Scan(&matches); err != nil {
			t.Fatalf("search rebuilt %s URL: %v", table, err)
		}
		if matches != 1 {
			t.Errorf("rebuilt %s URL matches = %d, want 1", table, matches)
		}
	}
	for _, table := range []struct {
		name  string
		where string
	}{
		{name: "_sqlite_message_search_postings", where: "owner_id = 1 AND local_id = 1"},
		{name: "_sqlite_channel_message_search_postings", where: "channel_id = 9 AND local_id = 1"},
	} {
		var schemeTokens, urlTokens int
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table.name+` WHERE `+table.where+` AND lexeme IN ('http://', 'https://')`).Scan(&schemeTokens); err != nil {
			t.Fatalf("count refreshed scheme postings in %s: %v", table.name, err)
		}
		if err := h.QueryRowContext(ctx, `SELECT count(*) FROM `+table.name+` WHERE `+table.where+` AND lexeme = 'example.com/path/index.html'`).Scan(&urlTokens); err != nil {
			t.Fatalf("count refreshed URL postings in %s: %v", table.name, err)
		}
		if schemeTokens != 0 || urlTokens != 1 {
			t.Errorf("refreshed %s postings: schemes=%d URL=%d, want schemes=0 URL=1", table.name, schemeTokens, urlTokens)
		}
	}
	var incompleteSources int
	if err := h.QueryRowContext(ctx, `SELECT count(*) FROM _sqlite_global_search_postings_backfill WHERE complete = 0`).Scan(&incompleteSources); err != nil {
		t.Fatalf("read completed postings state after URL scheme migration: %v", err)
	}
	if incompleteSources != 0 {
		t.Fatalf("incomplete source count after URL scheme migration = %d, want 0", incompleteSources)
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

func TestMessageWriteSequenceMigrationSeedsExistingIDs(t *testing.T) {
	ctx := context.Background()
	migrationRoot, err := fs.Sub(embeddedMigrations, "migrations_sqlite")
	if err != nil {
		t.Fatalf("locate embedded migrations: %v", err)
	}
	sources, err := readMigrations(migrationRoot)
	if err != nil {
		t.Fatalf("read embedded migrations: %v", err)
	}
	const priorMigrationOrder = 20261213000001
	var priorMigrations []migrationFile
	for _, source := range sources {
		if source.order > priorMigrationOrder {
			break
		}
		priorMigrations = append(priorMigrations, migration(source.name, string(source.sql)))
	}
	if len(priorMigrations) == 0 || !strings.HasPrefix(priorMigrations[len(priorMigrations)-1].name, "20261213000001_") {
		t.Fatalf("prior migration set does not end at %d: %v", priorMigrationOrder, priorMigrations)
	}

	const (
		fanoutID     int64 = 82_001
		secretChatID int64 = 83_001
	)
	path := filepath.Join(t.TempDir(), "message-write-sequences.db")
	h, err := openWithMigrations(ctx, path, testKey(), Options{}, migrationFS(priorMigrations...))
	if err != nil {
		t.Fatalf("open database before sequence migration: %v", err)
	}
	h.serverAdminGuard = false
	for _, statement := range []string{
		`UPDATE server_administration SET election_closed = 1 WHERE singleton_id = 1`,
		`INSERT INTO users (id, phone) VALUES (1, '+15550000001'), (2, '+15550000002')`,
		`INSERT INTO messages (owner_id, local_id, peer_id, from_id, message, "out", fanout_id)
		 VALUES (1, 1, 2, 1, 'existing fanout row', 1, 82001)`,
		`INSERT INTO secret_chats (id, admin_id, participant_id, state) VALUES (83001, 1, 2, 'active')`,
	} {
		if _, err := h.ExecContext(ctx, statement); err != nil {
			closeErr := h.Close()
			t.Fatalf("seed pre-migration row with %q: %v", statement, errors.Join(err, closeErr))
		}
	}
	if err := h.Close(); err != nil {
		t.Fatalf("close database before sequence migration: %v", err)
	}

	h, err = openWithMigrations(ctx, path, testKey(), Options{}, migrationRoot)
	if err != nil {
		t.Fatalf("apply message write sequence migration: %v", err)
	}
	h.serverAdminGuard = false
	t.Cleanup(func() {
		if err := h.Close(); err != nil {
			t.Errorf("close database after sequence migration: %v", err)
		}
	})
	nextID := func(query string) (int64, error) {
		rows, err := h.WriteQueryContext(ctx, query)
		if err != nil {
			return 0, err
		}
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return 0, errors.Join(err, rows.Close())
			}
			return 0, errors.Join(sql.ErrNoRows, rows.Close())
		}
		var value int64
		if err := rows.Scan(&value); err != nil {
			return 0, errors.Join(err, rows.Close())
		}
		if rows.Next() {
			return 0, errors.Join(errors.New("sequence allocator returned multiple rows"), rows.Close())
		}
		if err := rows.Err(); err != nil {
			return 0, errors.Join(err, rows.Close())
		}
		return value, rows.Close()
	}
	for _, sequence := range []struct {
		name  string
		query string
		prior int64
	}{
		{
			name: "message fanout",
			query: `INSERT INTO _sqlite_allocator_sequences (name, value)
				VALUES ('message_fanout_seq', 1)
				ON CONFLICT (name) DO UPDATE SET value = value + 1
				RETURNING value`,
			prior: fanoutID,
		},
		{
			name: "secret chat",
			query: `INSERT INTO _sqlite_allocator_sequences (name, value)
				VALUES ('secret_chats_id_seq', 1)
				ON CONFLICT (name) DO UPDATE SET value = value + 1
				RETURNING value`,
			prior: secretChatID,
		},
	} {
		next, err := nextID(sequence.query)
		if err != nil {
			t.Fatalf("allocate next %s ID: %v", sequence.name, err)
		}
		if next <= sequence.prior {
			t.Errorf("next %s ID = %d, want greater than existing ID %d", sequence.name, next, sequence.prior)
		}
	}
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

// runSQLiteHelperProcess re-runs this test binary, or the configured local
// emulator, as a child process that executes only testName. The child starts
// in dir and opens its database by a fixed name there (see helperDatabasePath),
// so no path is passed through the environment or the command line. Resolution
// failures are returned, not fatal, so the caller's cleanup still runs.
func runSQLiteHelperProcess(t *testing.T, testName, dir string, env ...string) ([]byte, error) {
	t.Helper()
	self, err := testBinaryPath()
	if err != nil {
		return nil, fmt.Errorf("resolve test binary: %w", err)
	}
	command := self
	args := []string{"-test.run=^" + testName + "$"}
	if emulator := os.Getenv("TEAGRAM_SQLITE_TEST_EMULATOR"); emulator != "" {
		command, err = resolveEmulator(emulator)
		if err != nil {
			return nil, fmt.Errorf("resolve test emulator: %w", err)
		}
		args = append([]string{self}, args...)
	}
	//nolint:gosec // command is this test binary or its configured local emulator.
	cmd := exec.CommandContext(context.Background(), command, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	return cmd.CombinedOutput()
}

// resolveEmulator returns the absolute path of the configured emulator. A bare
// name is looked up on PATH. A path is made absolute against the current working
// directory, so callers that change directory must resolve it first.
func resolveEmulator(name string) (string, error) {
	found, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	return filepath.Abs(found)
}

// testBinaryPath returns the absolute path of this test binary. A bare argv[0]
// is resolved on PATH, except under a configured emulator: the emulator passes
// argv[0] as typed and opens it in the working directory, so it is looked up
// there first.
func testBinaryPath() (string, error) {
	name := os.Args[0]
	if filepath.Base(name) != name {
		return filepath.Abs(name)
	}
	if os.Getenv("TEAGRAM_SQLITE_TEST_EMULATOR") != "" {
		inDir, err := workingDirHas(name)
		if err != nil {
			return "", err
		}
		if inDir {
			return filepath.Abs(name)
		}
	}
	found, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	return filepath.Abs(found)
}

// workingDirHas reports whether the working directory lists an entry called
// name. It compares against the directory listing instead of statting name.
func workingDirHas(name string) (bool, error) {
	entries, err := os.ReadDir(".")
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.Name() == name {
			return true, nil
		}
	}
	return false, nil
}

func TestSQLiteHelperProcessRunsBareEmulatorFromPath(t *testing.T) {
	const probeEnv = "TEAGRAM_SQLITE_EMULATOR_PROBE"
	if os.Getenv(probeEnv) == "1" {
		if _, err := fmt.Fprintln(os.Stdout, "emulator probe ran"); err != nil {
			t.Fatal(err)
		}
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("the probe runs env, which is a POSIX utility")
	}
	// With no emulator configured, env stands in for one: it runs the test
	// binary it is given. Naming it bare checks the PATH lookup. A configured
	// emulator is left as it is.
	if os.Getenv("TEAGRAM_SQLITE_TEST_EMULATOR") == "" {
		t.Setenv("TEAGRAM_SQLITE_TEST_EMULATOR", "env")
	}

	output, err := runSQLiteHelperProcess(t, "TestSQLiteHelperProcessRunsBareEmulatorFromPath", t.TempDir(), probeEnv+"=1")
	if err != nil {
		t.Fatalf("bare emulator helper failed: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "emulator probe ran") {
		t.Fatalf("bare emulator helper output = %q, want probe marker", output)
	}
}

func TestSQLiteHelperProcessRunsBareTestBinaryFromPath(t *testing.T) {
	const probeEnv = "TEAGRAM_SQLITE_BARE_SELF_PROBE"
	if os.Getenv(probeEnv) == "1" {
		if _, err := fmt.Fprintln(os.Stdout, "bare self probe ran"); err != nil {
			t.Fatal(err)
		}
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("the probe links the test binary under a bare name, which needs POSIX symlinks")
	}
	self, err := testBinaryPath()
	if err != nil {
		t.Fatal(err)
	}
	// Launch the test binary under a bare name that only PATH can resolve, from
	// a working directory that does not hold it, as a shell would.
	const bareName = "teagram-sqlite-bare-self.test"
	binDir := t.TempDir()
	if err := os.Symlink(self, filepath.Join(binDir, bareName)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	origArg0 := os.Args[0]
	os.Args[0] = bareName
	t.Cleanup(func() { os.Args[0] = origArg0 })

	output, err := runSQLiteHelperProcess(t, "TestSQLiteHelperProcessRunsBareTestBinaryFromPath", t.TempDir(), probeEnv+"=1")
	if err != nil {
		t.Fatalf("bare test binary helper failed: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "bare self probe ran") {
		t.Fatalf("bare test binary helper output = %q, want probe marker", output)
	}
}

func TestSQLiteHelperProcessResolvesEmulatorGuestFromWorkingDir(t *testing.T) {
	const probeEnv = "TEAGRAM_SQLITE_GUEST_PROBE"
	if os.Getenv(probeEnv) == "1" {
		if _, err := fmt.Fprintln(os.Stdout, "emulator guest probe ran"); err != nil {
			t.Fatal(err)
		}
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("the probe links the test binary under a bare name, which needs POSIX symlinks")
	}
	self, err := testBinaryPath()
	if err != nil {
		t.Fatal(err)
	}
	// Under an emulator, argv[0] is the guest path as typed, and the emulator
	// resolves it in the working directory, not PATH. The directory holding the
	// guest is not on PATH, so only the working-directory lookup can find it.
	const guestName = "teagram-sqlite-guest.test"
	guestDir := t.TempDir()
	if err := os.Symlink(self, filepath.Join(guestDir, guestName)); err != nil {
		t.Fatal(err)
	}
	// The emulator is reached through a relative path from the directory the
	// test starts in. With no emulator configured, env stands in for one, as in
	// the probe above. The relative path is resolved before the guest's directory
	// is entered, the same way a configured relative path must be.
	base := "env"
	if configured := os.Getenv("TEAGRAM_SQLITE_TEST_EMULATOR"); configured != "" {
		base = configured
	}
	baseAbs, err := resolveEmulator(base)
	if err != nil {
		t.Fatal(err)
	}
	// The link keeps the emulator's own name: multi-call binaries such as
	// coreutils env refuse to run under a name they do not provide.
	emuName := filepath.Base(baseAbs)
	emuDir := t.TempDir()
	if err := os.Symlink(baseAbs, filepath.Join(emuDir, emuName)); err != nil {
		t.Fatal(err)
	}
	t.Chdir(emuDir)
	relEmulator := "./" + emuName
	t.Setenv("TEAGRAM_SQLITE_TEST_EMULATOR", relEmulator)
	emulatorAbs, err := resolveEmulator(relEmulator)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEAGRAM_SQLITE_TEST_EMULATOR", emulatorAbs)
	t.Chdir(guestDir)
	origArg0 := os.Args[0]
	os.Args[0] = guestName
	t.Cleanup(func() { os.Args[0] = origArg0 })

	output, err := runSQLiteHelperProcess(t, "TestSQLiteHelperProcessResolvesEmulatorGuestFromWorkingDir", t.TempDir(), probeEnv+"=1")
	if err != nil {
		t.Fatalf("emulator guest helper failed: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "emulator guest probe ran") {
		t.Fatalf("emulator guest helper output = %q, want probe marker", output)
	}
}

func TestSQLiteHelperProcessReturnsMissingEmulatorError(t *testing.T) {
	// A configured emulator that does not exist must come back as an error, so
	// a caller holding a lock can release it before failing.
	t.Setenv("TEAGRAM_SQLITE_TEST_EMULATOR", filepath.Join(t.TempDir(), "missing-emulator"))

	output, err := runSQLiteHelperProcess(t, "TestSQLiteHelperProcessReturnsMissingEmulatorError", t.TempDir(), "TEAGRAM_SQLITE_UNUSED=1")
	if err == nil {
		t.Fatalf("runSQLiteHelperProcess() with a missing emulator succeeded, output %q", output)
	}
	if !strings.Contains(err.Error(), "resolve test emulator") {
		t.Fatalf("error = %v, want emulator resolution failure", err)
	}
}

// helperDatabasePath names the database a child process opens: name inside the
// working directory the parent started the child in.
func helperDatabasePath(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, name)
}

func assertSecondProcessOpenFails(t *testing.T, path string) {
	t.Helper()
	if filepath.Base(path) != "store.db" {
		t.Fatalf("second-process helper opens store.db in its working directory, got %q", path)
	}
	output, err := runSQLiteHelperProcess(t, "TestOpenEnforcesSingleProcessPerDatabase", filepath.Dir(path), "TEAGRAM_SQLITE_LOCK_HELPER=1")
	if err != nil {
		t.Fatalf("second-process open helper failed: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "already open") || !strings.Contains(string(output), strconv.Itoa(os.Getpid())) {
		t.Fatalf("second-process open error = %q, want holder PID %d", output, os.Getpid())
	}
}

type blockingCommitConnector struct {
	commitStarted chan<- struct{}
	releaseCommit <-chan struct{}
}

type blockingExecConnector struct {
	blockQuery  string
	execStarted chan<- struct{}
	releaseExec <-chan struct{}
	cancelErr   error
	blocks      map[string]blockingExec
	queryBlocks map[string]blockingQuery
	mu          sync.Mutex
	queries     []string
}

type manualGroupedWriteTimer struct {
	channel <-chan time.Time
}

func (timer manualGroupedWriteTimer) C() <-chan time.Time { return timer.channel }

func (manualGroupedWriteTimer) Stop() bool { return true }

func (manualGroupedWriteTimer) Reset(time.Duration) bool { return true }

type blockingExec struct {
	started   chan<- struct{}
	release   <-chan struct{}
	cancelErr error
	execErr   error
}

type blockingQuery struct {
	started  chan<- struct{}
	release  <-chan struct{}
	closeErr error
}

type recordChannelHandler struct {
	records chan<- slog.Record
}

func (handler recordChannelHandler) Enabled(context.Context, slog.Level) bool { return true }

func (handler recordChannelHandler) Handle(_ context.Context, record slog.Record) error {
	select {
	case handler.records <- record.Clone():
	default:
	}
	return nil
}

func (handler recordChannelHandler) WithAttrs([]slog.Attr) slog.Handler { return handler }

func (handler recordChannelHandler) WithGroup(string) slog.Handler { return handler }

func (connector *blockingExecConnector) Connect(context.Context) (driver.Conn, error) {
	return &blockingExecConn{connector: connector}, nil
}

func (connector *blockingExecConnector) Driver() driver.Driver {
	return connector
}

func (connector *blockingExecConnector) Open(string) (driver.Conn, error) {
	return connector.Connect(context.Background())
}

type blockingExecConn struct {
	connector *blockingExecConnector
}

func (conn *blockingExecConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare is not supported")
}

func (conn *blockingExecConn) Close() error {
	return nil
}

func (conn *blockingExecConn) Begin() (driver.Tx, error) {
	return nil, errors.New("transaction API is not supported")
}

func (conn *blockingExecConn) ExecContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	queryKey := strings.ToUpper(strings.TrimSpace(query))
	conn.connector.mu.Lock()
	conn.connector.queries = append(conn.connector.queries, query)
	block, hasBlock := conn.connector.blocks[queryKey]
	conn.connector.mu.Unlock()
	if hasBlock {
		close(block.started)
		select {
		case <-block.release:
			if block.execErr != nil {
				return nil, block.execErr
			}
		case <-ctx.Done():
			if block.cancelErr != nil {
				return nil, block.cancelErr
			}
			return nil, ctx.Err()
		}
	} else if strings.EqualFold(strings.TrimSpace(query), conn.connector.blockQuery) {
		close(conn.connector.execStarted)
		select {
		case <-conn.connector.releaseExec:
		case <-ctx.Done():
			if conn.connector.cancelErr != nil {
				return nil, conn.connector.cancelErr
			}
			return nil, ctx.Err()
		}
	}
	return driver.RowsAffected(1), nil
}

func (conn *blockingExecConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	queryKey := strings.ToUpper(strings.TrimSpace(query))
	conn.connector.mu.Lock()
	conn.connector.queries = append(conn.connector.queries, query)
	block, hasBlock := conn.connector.queryBlocks[queryKey]
	conn.connector.mu.Unlock()
	if !hasBlock {
		return nil, fmt.Errorf("unsupported test query %q", query)
	}
	close(block.started)
	<-block.release
	return &rowsCloseErrorRows{closeErr: block.closeErr}, nil
}

type rollbackFailureConnector struct {
	mu             sync.Mutex
	conns          []*rollbackFailureConn
	rollbackErr    error
	rollbackFailed bool
}

func (connector *rollbackFailureConnector) Connect(context.Context) (driver.Conn, error) {
	connector.mu.Lock()
	conn := &rollbackFailureConn{connector: connector, id: len(connector.conns) + 1}
	connector.conns = append(connector.conns, conn)
	connector.mu.Unlock()
	return conn, nil
}

func (connector *rollbackFailureConnector) Driver() driver.Driver { return connector }

func (connector *rollbackFailureConnector) Open(string) (driver.Conn, error) {
	return connector.Connect(context.Background())
}

func (connector *rollbackFailureConnector) connectionCount() int {
	connector.mu.Lock()
	defer connector.mu.Unlock()
	return len(connector.conns)
}

type rollbackFailureConn struct {
	connector *rollbackFailureConnector
	id        int
	mu        sync.Mutex
	txOpen    bool
	closed    bool
}

func (*rollbackFailureConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare is not supported")
}

func (conn *rollbackFailureConn) Close() error {
	conn.mu.Lock()
	conn.closed = true
	conn.txOpen = false
	conn.mu.Unlock()
	return nil
}

func (*rollbackFailureConn) Begin() (driver.Tx, error) {
	return nil, errors.New("transaction API is not supported")
}

func (conn *rollbackFailureConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if conn.closed {
		return nil, driver.ErrBadConn
	}
	switch normalized := strings.ToUpper(strings.TrimSpace(query)); {
	case normalized == "BEGIN IMMEDIATE":
		if conn.txOpen {
			return nil, errors.New("transaction is already open")
		}
		conn.txOpen = true
	case normalized == "COMMIT":
		if !conn.txOpen {
			return nil, errors.New("no transaction is open")
		}
		conn.txOpen = false
	case normalized == "ROLLBACK":
		if conn.id == 1 {
			conn.connector.mu.Lock()
			failRollback := !conn.connector.rollbackFailed
			conn.connector.rollbackFailed = true
			conn.connector.mu.Unlock()
			if failRollback {
				return nil, conn.connector.rollbackErr
			}
		}
		conn.txOpen = false
	case normalized == "FATAL":
		return nil, sqlite3.IOERR
	case strings.HasPrefix(normalized, "SAVEPOINT "), strings.HasPrefix(normalized, "RELEASE "), strings.HasPrefix(normalized, "ROLLBACK TO "):
		if !conn.txOpen {
			return nil, errors.New("savepoint command has no open transaction")
		}
	}
	return driver.RowsAffected(1), nil
}

type rowsCloseErrorConnector struct {
	closeErr error
}

func (connector *rowsCloseErrorConnector) Connect(context.Context) (driver.Conn, error) {
	return &rowsCloseErrorConn{connector: connector}, nil
}

func (connector *rowsCloseErrorConnector) Driver() driver.Driver {
	return connector
}

func (connector *rowsCloseErrorConnector) Open(string) (driver.Conn, error) {
	return connector.Connect(context.Background())
}

type rowsCloseErrorConn struct {
	connector *rowsCloseErrorConnector
}

func (conn *rowsCloseErrorConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare is not supported")
}

func (conn *rowsCloseErrorConn) Close() error {
	return nil
}

func (conn *rowsCloseErrorConn) Begin() (driver.Tx, error) {
	return conn.BeginTx(context.Background(), driver.TxOptions{})
}

func (conn *rowsCloseErrorConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return rowsCloseErrorTx{}, nil
}

func (conn *rowsCloseErrorConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &rowsCloseErrorRows{closeErr: conn.connector.closeErr}, nil
}

type rowsCloseErrorTx struct{}

func (rowsCloseErrorTx) Commit() error {
	return nil
}

func (rowsCloseErrorTx) Rollback() error {
	return nil
}

type rowsCloseErrorRows struct {
	closeErr error
	yielded  bool
}

type fatalIterationConnector struct {
	commitCount atomic.Int64
}

func (connector *fatalIterationConnector) Connect(context.Context) (driver.Conn, error) {
	return &fatalIterationConn{connector: connector}, nil
}

func (connector *fatalIterationConnector) Driver() driver.Driver { return connector }

func (connector *fatalIterationConnector) Open(string) (driver.Conn, error) {
	return connector.Connect(context.Background())
}

type fatalIterationConn struct {
	connector *fatalIterationConnector
}

func (*fatalIterationConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare is not supported")
}

func (*fatalIterationConn) Close() error { return nil }

func (conn *fatalIterationConn) Begin() (driver.Tx, error) {
	return rowsCloseErrorTx{}, nil
}

func (conn *fatalIterationConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return rowsCloseErrorTx{}, nil
}

func (conn *fatalIterationConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if strings.EqualFold(strings.TrimSpace(query), "COMMIT") {
		conn.connector.commitCount.Add(1)
	}
	return driver.RowsAffected(1), nil
}

func (*fatalIterationConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &fatalIterationRows{}, nil
}

type fatalIterationRows struct {
	yielded bool
}

func (*fatalIterationRows) Columns() []string { return []string{"id"} }

func (*fatalIterationRows) Close() error { return nil }

func (rows *fatalIterationRows) Next(dest []driver.Value) error {
	if rows.yielded {
		return sqlite3.IOERR
	}
	dest[0] = int64(1)
	rows.yielded = true
	return nil
}

func (rows *rowsCloseErrorRows) Columns() []string {
	return []string{"id"}
}

func (rows *rowsCloseErrorRows) Close() error {
	return rows.closeErr
}

func (rows *rowsCloseErrorRows) Next(dest []driver.Value) error {
	if rows.yielded {
		return io.EOF
	}
	dest[0] = int64(1)
	rows.yielded = true
	return nil
}

func (connector *blockingCommitConnector) Connect(context.Context) (driver.Conn, error) {
	return &blockingCommitConn{connector: connector}, nil
}

func (connector *blockingCommitConnector) Driver() driver.Driver {
	return connector
}

func (connector *blockingCommitConnector) Open(string) (driver.Conn, error) {
	return connector.Connect(context.Background())
}

type blockingCommitConn struct {
	connector *blockingCommitConnector
}

func (conn *blockingCommitConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare is not supported")
}

func (conn *blockingCommitConn) Close() error {
	return nil
}

func (conn *blockingCommitConn) Begin() (driver.Tx, error) {
	return nil, errors.New("transaction API is not supported")
}

func (conn *blockingCommitConn) ExecContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if strings.EqualFold(strings.TrimSpace(query), "COMMIT") {
		close(conn.connector.commitStarted)
		select {
		case <-conn.connector.releaseCommit:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return driver.RowsAffected(0), nil
}

type failingRollbackConnector struct {
	rollbackStarted chan struct{}
	releaseRollback <-chan struct{}
	rollbackErr     error
}

func (connector *failingRollbackConnector) Connect(context.Context) (driver.Conn, error) {
	return &failingRollbackConn{connector: connector}, nil
}

func (connector *failingRollbackConnector) Driver() driver.Driver {
	return connector
}

func (connector *failingRollbackConnector) Open(string) (driver.Conn, error) {
	return connector.Connect(context.Background())
}

type failingRollbackConn struct {
	connector *failingRollbackConnector
}

func (conn *failingRollbackConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare is not supported")
}

func (conn *failingRollbackConn) Close() error {
	return nil
}

func (conn *failingRollbackConn) Begin() (driver.Tx, error) {
	return conn.BeginTx(context.Background(), driver.TxOptions{})
}

func (conn *failingRollbackConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &failingRollbackTx{connector: conn.connector}, nil
}

type failingRollbackTx struct {
	connector *failingRollbackConnector
}

func (tx *failingRollbackTx) Commit() error {
	return nil
}

func (tx *failingRollbackTx) Rollback() error {
	close(tx.connector.rollbackStarted)
	<-tx.connector.releaseRollback
	return tx.connector.rollbackErr
}

func closeTestRows(t *testing.T, rows *Rows) {
	t.Helper()
	if err := rows.Close(); err != nil {
		t.Errorf("close rows: %v", err)
	}
}

func verifyConcurrentRowsAtSnapshot(db interface {
	QueryContext(context.Context, string, ...any) (*Rows, error)
}, minimumRows int, onReady func(error)) (resultErr error) {
	rows, err := db.QueryContext(context.Background(), `SELECT id, value FROM concurrent_rows ORDER BY id`)
	if err != nil {
		if onReady != nil {
			onReady(err)
		}
		return err
	}
	defer func() {
		resultErr = errors.Join(resultErr, rows.Close())
	}()
	seen := 0
	var firstErr error
	if !rows.Next() {
		firstErr = rows.Err()
		if firstErr == nil {
			firstErr = errors.New("reader scan returned no rows")
		}
	} else {
		var id int
		var value string
		if err := rows.Scan(&id, &value); err != nil {
			firstErr = err
		} else if id != 1 || value != "row-0001" {
			firstErr = fmt.Errorf("reader saw id=%d value=%q, expected id=1 value=%q", id, value, "row-0001")
		} else {
			seen = 1
		}
	}
	if onReady != nil {
		onReady(firstErr)
	}
	if firstErr != nil {
		return firstErr
	}
	for expectedID := 2; rows.Next(); expectedID++ {
		var id int
		var value string
		if err := rows.Scan(&id, &value); err != nil {
			return err
		}
		if id != expectedID || value != fmt.Sprintf("row-%04d", expectedID) {
			return fmt.Errorf("reader saw id=%d value=%q, expected id=%d value=%q", id, value, expectedID, fmt.Sprintf("row-%04d", expectedID))
		}
		seen++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if seen != minimumRows {
		return fmt.Errorf("reader scan saw %d rows, want exactly %d rows committed before it began", seen, minimumRows)
	}
	return nil
}

func rollbackTestTx(t *testing.T, tx interface{ Rollback() error }) {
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
