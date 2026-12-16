package sqlite

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	sqlite3 "github.com/ncruces/go-sqlite3"
)

const (
	writeBatchDelay = time.Millisecond
	writeQueueLimit = 256
)

var ErrNestedWrite = errors.New("sqlite: a write cannot be queued from inside a write closure")

// ErrRowsOpen reports that a write transaction cannot continue while query rows
// remain open. A refused Commit leaves the transaction open so its caller can
// close the rows and retry or roll back.
var ErrRowsOpen = errors.New("sqlite: close query rows before issuing another command")

type writeContextKey struct{}
type writeQueueObserverKey struct{}

// WithWriteQueueObserver attaches a callback that runs after the writer group
// has admitted a write caller as active or pending. The callback runs in the
// enqueueing goroutine and should be nonblocking. It is not called if admission
// fails.
func WithWriteQueueObserver(ctx context.Context, observer func()) context.Context {
	if ctx == nil || observer == nil {
		return ctx
	}
	return context.WithValue(ctx, writeQueueObserverKey{}, observer)
}

type writeContextScope struct {
	active atomic.Bool
}

type groupedWrite struct {
	db            *DB
	batchDelay    time.Duration
	newBatchTimer func(time.Duration) groupedWriteTimer
	queue         chan *groupedTx
	cancel        chan groupedCancellation
	stop          chan struct{}
	done          chan struct{}
	stopOnce      sync.Once
	// failureMu is a leaf lock; release it before SQL, hooks, or other locks.
	failureMu sync.Mutex
	failure   error
}

// groupedWriteTimer lets writer tests advance batch deadlines without wall-clock timing.
type groupedWriteTimer interface {
	C() <-chan time.Time
	Stop() bool
	Reset(time.Duration) bool
}

type realGroupedWriteTimer struct {
	timer *time.Timer
}

func (timer realGroupedWriteTimer) C() <-chan time.Time { return timer.timer.C }

func (timer realGroupedWriteTimer) Stop() bool { return timer.timer.Stop() }

func (timer realGroupedWriteTimer) Reset(delay time.Duration) bool {
	return timer.timer.Reset(delay)
}

type groupedCancellation struct {
	tx      *groupedTx
	err     error
	handled chan bool
}

type groupedTx struct {
	group                  *groupedWrite
	ctx                    context.Context
	admitted               chan struct{}
	admitOnce              sync.Once
	started                chan error
	commands               chan groupedCommand
	finished               chan struct{}
	finish                 sync.Once
	completeOnce           sync.Once
	completionMu           sync.Mutex
	completed              bool
	completionErr          error
	completionHooks        []func()
	rollbackRestores       []sequenceRestore
	rollbackRestoresClosed bool
	stopCancel             func() bool
}

type groupedCommandKind uint8

const (
	groupedExec groupedCommandKind = iota
	groupedQuery
	groupedCommit
	groupedRollback
	groupedRowsClosed
)

type groupedCommand struct {
	kind       groupedCommandKind
	ctx        context.Context
	query      string
	args       []any
	rows       *sql.Rows
	rowsErr    error
	postCommit func()
	result     chan groupedResult
}

func newGroupedExecCommand(ctx context.Context, query string, args []any) groupedCommand {
	return groupedCommand{kind: groupedExec, ctx: ctx, query: query, args: args, result: make(chan groupedResult, 1)}
}

func newGroupedQueryCommand(ctx context.Context, query string, args []any) groupedCommand {
	return groupedCommand{kind: groupedQuery, ctx: ctx, query: query, args: args, result: make(chan groupedResult, 1)}
}

func newGroupedCommitCommand(ctx context.Context, postCommit func()) groupedCommand {
	return groupedCommand{kind: groupedCommit, ctx: ctx, postCommit: postCommit, result: make(chan groupedResult, 1)}
}

func newGroupedRollbackCommand() groupedCommand {
	return groupedCommand{kind: groupedRollback, ctx: context.Background(), result: make(chan groupedResult, 1)}
}

func newGroupedRowsClosedCommand(rows *sql.Rows, rowsErr error) groupedCommand {
	return groupedCommand{kind: groupedRowsClosed, ctx: context.Background(), rows: rows, rowsErr: rowsErr, result: make(chan groupedResult, 1)}
}

type groupedResult struct {
	result sql.Result
	rows   *Rows
	err    error
}

type completedWrite struct {
	tx         *groupedTx
	postCommit func()
}

func newGroupedWrite(db *DB) *groupedWrite {
	group := &groupedWrite{
		db:         db,
		batchDelay: db.writeBatchDelay,
		newBatchTimer: func(delay time.Duration) groupedWriteTimer {
			return realGroupedWriteTimer{timer: time.NewTimer(delay)}
		},
		queue:  make(chan *groupedTx, writeQueueLimit),
		cancel: make(chan groupedCancellation, writeQueueLimit),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	go group.run()
	return group
}

func (group *groupedWrite) begin(ctx context.Context) (*groupedTx, error) {
	if ctx == nil {
		return nil, errors.New("sqlite: write context is nil")
	}
	if group != nil {
		if scope, ok := ctx.Value(writeContextKey{}).(*writeContextScope); ok && scope.active.Load() {
			return nil, ErrNestedWrite
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := group.failureError(); err != nil {
		return nil, fmt.Errorf("sqlite: writer unavailable: %w", err)
	}
	tx := &groupedTx{
		group:    group,
		ctx:      ctx,
		admitted: make(chan struct{}),
		started:  make(chan error, 1),
		commands: make(chan groupedCommand, 32),
		finished: make(chan struct{}),
	}
	tx.stopCancel = context.AfterFunc(ctx, func() {
		tx.requestCancel(ctx.Err())
	})
	select {
	case group.queue <- tx:
	case <-ctx.Done():
		tx.markFinished()
		return nil, ctx.Err()
	case <-group.done:
		tx.markFinished()
		return nil, errDBClosing
	}
	notifyAdmitted := func() {
		if observer, ok := ctx.Value(writeQueueObserverKey{}).(func()); ok {
			observer()
		}
	}
	select {
	case <-tx.admitted:
		notifyAdmitted()
	case err := <-tx.started:
		if err != nil {
			return nil, err
		}
		notifyAdmitted()
		return tx, nil
	case <-ctx.Done():
		tx.requestCancel(ctx.Err())
		return nil, ctx.Err()
	case <-group.done:
		return nil, errDBClosing
	}
	select {
	case err := <-tx.started:
		if err != nil {
			return nil, err
		}
		return tx, nil
	case <-ctx.Done():
		tx.requestCancel(ctx.Err())
		return nil, ctx.Err()
	case <-group.done:
		tx.markFinished()
		return nil, errDBClosing
	}
}

func (group *groupedWrite) failureError() error {
	group.failureMu.Lock()
	defer group.failureMu.Unlock()
	return group.failure
}

func (group *groupedWrite) fail(err error) {
	if err == nil {
		return
	}
	group.failureMu.Lock()
	if group.failure == nil {
		group.failure = err
	}
	group.failureMu.Unlock()
	group.stopOnce.Do(func() { close(group.stop) })
}

func (group *groupedWrite) close() {
	group.stopOnce.Do(func() { close(group.stop) })
	<-group.done
}

func (tx *groupedTx) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	result, err := tx.request(newGroupedExecCommand(ctx, query, args))
	return result.result, err
}

func (tx *groupedTx) query(ctx context.Context, query string, args ...any) (*Rows, error) {
	result, err := tx.request(newGroupedQueryCommand(ctx, query, args))
	return result.rows, err
}

func (tx *groupedTx) commit(ctx context.Context, postCommit func()) error {
	if ctx == nil {
		return errors.New("sqlite: commit context is nil")
	}
	command := newGroupedCommitCommand(ctx, postCommit)
	if err := tx.send(command, true); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return tx.cancelAndWait(err)
		}
		return err
	}
	select {
	case response := <-command.result:
		return response.err
	case <-tx.finished:
		return tx.finishedError()
	case <-ctx.Done():
		return tx.cancelAndWait(ctx.Err())
	case <-tx.group.done:
		select {
		case <-tx.finished:
			return tx.finishedError()
		default:
			return errDBClosing
		}
	}
}

func (tx *groupedTx) rollback() error {
	command := newGroupedRollbackCommand()
	if err := tx.send(command, false); err != nil {
		if errors.Is(err, errDBClosing) {
			return nil
		}
		return err
	}
	select {
	case response := <-command.result:
		return response.err
	case <-tx.finished:
		return tx.finishedError()
	case <-tx.group.done:
		select {
		case <-tx.finished:
			return tx.finishedError()
		default:
			return nil
		}
	}
}

func (tx *groupedTx) requestCancel(err error) {
	tx.requestCancelWithAck(err, nil)
}

func (tx *groupedTx) requestCancelWithAck(err error, handled chan bool) {
	if tx == nil || tx.group == nil {
		return
	}
	if err == nil {
		err = context.Canceled
	}
	select {
	case tx.group.cancel <- groupedCancellation{tx: tx, err: err, handled: handled}:
	case <-tx.group.done:
	}
}

func (tx *groupedTx) cancelAndWait(err error) error {
	handled := make(chan bool, 1)
	tx.requestCancelWithAck(err, handled)
	select {
	case released := <-handled:
		if released {
			return err
		}
		select {
		case <-tx.finished:
			return tx.finishedError()
		case <-tx.group.done:
			select {
			case <-tx.finished:
				return tx.finishedError()
			default:
				return errDBClosing
			}
		}
	case <-tx.finished:
		return tx.finishedError()
	case <-tx.group.done:
		select {
		case <-tx.finished:
			return tx.finishedError()
		default:
			return errDBClosing
		}
	}
}

func (tx *groupedTx) request(command groupedCommand) (groupedResult, error) {
	if command.result == nil {
		return groupedResult{}, errors.New("sqlite: writer command has no result channel")
	}
	if command.ctx == nil {
		command.ctx = context.Background()
	}
	if err := tx.send(command, true); err != nil {
		return groupedResult{}, err
	}
	select {
	case result := <-command.result:
		return result, result.err
	case <-tx.finished:
		return groupedResult{}, tx.requestFinishedError()
	case <-command.ctx.Done():
		tx.requestCancel(command.ctx.Err())
		return groupedResult{}, command.ctx.Err()
	case <-tx.group.done:
		return groupedResult{}, tx.groupClosedError()
	}
}

func (tx *groupedTx) send(command groupedCommand, honorContext bool) error {
	if command.result == nil {
		return errors.New("sqlite: writer command has no result channel")
	}
	select {
	case <-tx.finished:
		return sql.ErrTxDone
	default:
	}
	if command.ctx == nil {
		command.ctx = context.Background()
	}
	if honorContext {
		if err := command.ctx.Err(); err != nil {
			return err
		}
		select {
		case tx.commands <- command:
		case <-command.ctx.Done():
			return command.ctx.Err()
		case <-tx.group.done:
			return errDBClosing
		case <-tx.finished:
			return sql.ErrTxDone
		}
		return nil
	}
	select {
	case tx.commands <- command:
		return nil
	case <-tx.group.done:
		return errDBClosing
	case <-tx.finished:
		return sql.ErrTxDone
	}
}

func (tx *groupedTx) markFinished() {
	tx.finish.Do(func() {
		if tx.stopCancel != nil {
			tx.stopCancel()
		}
		tx.completionMu.Lock()
		tx.completed = true
		hooks := tx.completionHooks
		tx.completionHooks = nil
		tx.completionMu.Unlock()
		close(tx.finished)
		for _, hook := range hooks {
			hook()
		}
	})
}

func (tx *groupedTx) markAdmitted() {
	if tx == nil {
		return
	}
	tx.admitOnce.Do(func() { close(tx.admitted) })
}

func (tx *groupedTx) onFinish(hook func()) bool {
	if tx == nil || hook == nil {
		return false
	}
	tx.completionMu.Lock()
	if tx.completed {
		tx.completionMu.Unlock()
		return false
	}
	tx.completionHooks = append(tx.completionHooks, hook)
	tx.completionMu.Unlock()
	return true
}

func (tx *groupedTx) onRollbackRestoreSequence(name SequenceName, value int64) bool {
	if tx == nil || name.String() == "" || value <= 0 {
		return false
	}
	tx.completionMu.Lock()
	defer tx.completionMu.Unlock()
	if tx.completed || tx.rollbackRestoresClosed {
		return false
	}
	tx.rollbackRestores = append(tx.rollbackRestores, sequenceRestore{name: name, value: value})
	return true
}

func (tx *groupedTx) hasRollbackRestores() bool {
	tx.completionMu.Lock()
	defer tx.completionMu.Unlock()
	return len(tx.rollbackRestores) != 0
}

func (tx *groupedTx) runRollbackRestores(conn *sql.Conn) error {
	return executeRollbackRestores(conn, tx.snapshotRollbackRestores())
}

// Keep the statements attached until the outer batch commits; its rollback can
// undo reservations replayed after a caller savepoint rollback.
func (tx *groupedTx) snapshotRollbackRestores() []sequenceRestore {
	tx.completionMu.Lock()
	tx.rollbackRestoresClosed = true
	restores := append([]sequenceRestore(nil), tx.rollbackRestores...)
	tx.completionMu.Unlock()
	return restores
}

func executeRollbackRestores(conn *sql.Conn, restores []sequenceRestore) error {
	var result error
	for _, restore := range restores {
		if _, err := conn.ExecContext(context.Background(), sequenceRestoreSQL, restore.name.String(), restore.value); err != nil {
			result = errors.Join(result, fmt.Errorf("sqlite: execute rollback reservation: %w", err))
		}
	}
	return result
}

func (tx *groupedTx) discardRollbackRestores() {
	tx.completionMu.Lock()
	tx.rollbackRestores = nil
	tx.completionMu.Unlock()
}

func (tx *groupedTx) complete(err error) {
	tx.completeOnce.Do(func() {
		tx.completionMu.Lock()
		tx.completionErr = err
		tx.completionMu.Unlock()
		tx.markFinished()
	})
}

func (tx *groupedTx) finishedError() error {
	tx.completionMu.Lock()
	defer tx.completionMu.Unlock()
	return tx.completionErr
}

func (tx *groupedTx) requestFinishedError() error {
	if err := tx.finishedError(); err != nil {
		return err
	}
	return sql.ErrTxDone
}

func (tx *groupedTx) groupClosedError() error {
	select {
	case <-tx.finished:
		return tx.requestFinishedError()
	default:
		return errDBClosing
	}
}

func (tx *groupedTx) rowsClosed(rows *sql.Rows, rowsErr error) error {
	command := newGroupedRowsClosedCommand(rows, rowsErr)
	if err := tx.send(command, false); err != nil {
		if errors.Is(err, sql.ErrTxDone) {
			return tx.finishedError()
		}
		if errors.Is(err, errDBClosing) {
			select {
			case <-tx.finished:
				return tx.finishedError()
			default:
				return nil
			}
		}
		return err
	}
	select {
	case response := <-command.result:
		return response.err
	case <-tx.finished:
		return tx.finishedError()
	case <-tx.group.done:
		return tx.finishedError()
	}
}

func (group *groupedWrite) run() {
	defer close(group.done)

	var conn *sql.Conn
	var active *groupedTx
	var activeRows *sql.Rows
	var pending []*groupedTx
	var committed []completedWrite
	var rollbackCompleted []*groupedTx
	var scopeName string
	var scopeErr error
	var scopeSequence uint64
	var timer groupedWriteTimer
	var timerC <-chan time.Time
	var batchExpired bool

	failPending := func(err error) {
		for _, tx := range pending {
			tx.started <- err
			tx.markFinished()
		}
		pending = nil
	}

	stopTimer := func() {
		if timer == nil {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C():
			default:
			}
		}
		timerC = nil
	}

	startBatchTimer := func() {
		if timerC != nil || batchExpired {
			return
		}
		if timer == nil {
			timer = group.newBatchTimer(group.batchDelay)
			timerC = timer.C()
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C():
			default:
			}
		}
		timer.Reset(group.batchDelay)
		timerC = timer.C()
	}

	consumeExpiredBatchTimer := func() {
		if timerC == nil {
			return
		}
		select {
		case <-timerC:
			timerC = nil
			batchExpired = true
		default:
		}
	}

	closeBatch := func(batchErr error) (error, error) {
		stopTimer()
		committedOK := false
		rollbackSucceeded := false
		var cleanupErr error
		var rollbackDiscardErr error
		discardAfterRollbackFailure := func() error {
			discardErr := conn.Raw(func(any) error { return sqldriver.ErrBadConn })
			if discardErr != nil && !errors.Is(discardErr, sqldriver.ErrBadConn) {
				return fmt.Errorf("sqlite: discard writer connection after failed rollback: %w", discardErr)
			}
			return nil
		}
		if batchErr == nil {
			if _, err := conn.ExecContext(context.Background(), "COMMIT"); err != nil {
				batchErr = fmt.Errorf("sqlite: commit write group: %w", err)
				_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK")
				rollbackSucceeded = rollbackErr == nil
				cleanupErr = errors.Join(cleanupErr, rollbackErr)
				batchErr = errors.Join(batchErr, rollbackErr)
				if rollbackErr != nil {
					rollbackDiscardErr = discardAfterRollbackFailure()
					cleanupErr = errors.Join(cleanupErr, rollbackDiscardErr)
					batchErr = errors.Join(batchErr, rollbackDiscardErr)
				}
			} else {
				committedOK = true
			}
		} else {
			_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK")
			rollbackSucceeded = rollbackErr == nil
			cleanupErr = errors.Join(cleanupErr, rollbackErr)
			batchErr = errors.Join(batchErr, rollbackErr)
			if rollbackErr != nil {
				rollbackDiscardErr = discardAfterRollbackFailure()
				cleanupErr = errors.Join(cleanupErr, rollbackDiscardErr)
				batchErr = errors.Join(batchErr, rollbackDiscardErr)
			}
		}
		if committedOK {
			for _, item := range committed {
				if item.postCommit != nil {
					item.postCommit()
				}
			}
		} else {
			var rollbackStatements []sequenceRestore
			rollbackTxs := make([]*groupedTx, 0, len(committed)+len(rollbackCompleted)+1)
			for _, item := range committed {
				rollbackTxs = append(rollbackTxs, item.tx)
			}
			rollbackTxs = append(rollbackTxs, rollbackCompleted...)
			if active != nil {
				rollbackTxs = append(rollbackTxs, active)
			}
			for _, tx := range rollbackTxs {
				rollbackStatements = append(rollbackStatements, tx.snapshotRollbackRestores()...)
			}
			if len(rollbackStatements) > 0 {
				var restoreErr error
				switch {
				case rollbackSucceeded:
					restoreErr = executeRollbackRestores(conn, rollbackStatements)
				case rollbackDiscardErr != nil:
					restoreErr = fmt.Errorf("sqlite: cannot restore sequence reservations after failed rollback: %w", rollbackDiscardErr)
				default:
					failedConn := conn
					conn = nil
					if failedConn != nil {
						if err := failedConn.Close(); err != nil {
							cleanupErr = errors.Join(cleanupErr, err)
							batchErr = errors.Join(batchErr, err)
						}
					}
					cleanConn, err := group.db.writer.Conn(context.Background())
					if err != nil {
						restoreErr = fmt.Errorf("sqlite: acquire clean writer connection to restore sequence reservations: %w", err)
					} else {
						restoreErr = executeRollbackRestores(cleanConn, rollbackStatements)
						if err := cleanConn.Close(); err != nil {
							restoreErr = errors.Join(restoreErr, fmt.Errorf("sqlite: close clean writer connection after restoring sequence reservations: %w", err))
						}
					}
				}
				if restoreErr != nil {
					batchErr = errors.Join(batchErr, restoreErr)
					cleanupErr = errors.Join(cleanupErr, restoreErr)
					group.fail(restoreErr)
				}
			} else if rollbackDiscardErr != nil {
				group.fail(rollbackDiscardErr)
			}
		}
		if conn != nil {
			closeErr := conn.Close()
			if committedOK && closeErr != nil {
				slog.Default().Warn("sqlite: return writer connection after committed group failed", "err", closeErr)
			} else if !committedOK {
				cleanupErr = errors.Join(cleanupErr, closeErr)
				batchErr = errors.Join(batchErr, closeErr)
			}
			conn = nil
		}
		for _, item := range committed {
			item.tx.discardRollbackRestores()
			item.tx.complete(batchErr)
		}
		for _, tx := range rollbackCompleted {
			tx.discardRollbackRestores()
		}
		if active != nil {
			active.discardRollbackRestores()
		}
		committed = nil
		rollbackCompleted = nil
		batchExpired = false
		return batchErr, cleanupErr
	}
	closeBatchAndReport := func(batchErr error) {
		err, cleanupErr := closeBatch(batchErr)
		if cleanupErr != nil {
			slog.Default().Error("sqlite: write group cleanup failed", "err", cleanupErr)
		}
		if err != nil && batchErr == nil {
			slog.Default().Error("sqlite: write group failed while closing", "err", err)
		}
	}

	beginOuter := func(ctx context.Context) error {
		var err error
		conn, err = group.db.writer.Conn(ctx)
		if err != nil {
			return fmt.Errorf("sqlite: acquire write connection: %w", err)
		}
		if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			closeErr := conn.Close()
			conn = nil
			return errors.Join(fmt.Errorf("sqlite: begin immediate write group: %w", err), closeErr)
		}
		return nil
	}

	activate := func(tx *groupedTx) {
		if err := group.failureError(); err != nil {
			tx.started <- fmt.Errorf("sqlite: writer unavailable: %w", err)
			tx.markFinished()
			return
		}
		if err := tx.ctx.Err(); err != nil {
			tx.started <- err
			tx.markFinished()
			return
		}
		if conn == nil {
			if err := beginOuter(tx.ctx); err != nil {
				tx.started <- err
				tx.markFinished()
				if isGroupAbortError(err) {
					failPending(err)
				}
				return
			}
		}
		scopeSequence++
		scopeName = fmt.Sprintf("store_write_%d", scopeSequence)
		if _, err := conn.ExecContext(context.Background(), "SAVEPOINT "+scopeName); err != nil {
			beginErr := fmt.Errorf("sqlite: begin caller savepoint: %w", err)
			tx.markFinished()
			if isGroupAbortError(err) {
				var cleanupErr error
				beginErr, cleanupErr = closeBatch(beginErr)
				if cleanupErr != nil {
					slog.Default().Error("sqlite: write group cleanup failed", "err", cleanupErr)
				}
				failPending(beginErr)
			} else if len(pending) == 0 {
				if len(committed) > 0 {
					startBatchTimer()
				} else if conn != nil {
					closeBatchAndReport(nil)
				}
			}
			tx.started <- beginErr
			return
		}
		active = tx
		tx.markAdmitted()
		scopeErr = nil
		tx.started <- nil
	}

	activateNext := func() {
		if active != nil || len(pending) == 0 {
			return
		}
		next := pending[0]
		pending = pending[1:]
		activate(next)
	}

	finishScope := func(err error) {
		if active.hasRollbackRestores() {
			rollbackCompleted = append(rollbackCompleted, active)
		}
		active.complete(err)
		active = nil
		activeRows = nil
		scopeErr = nil
		consumeExpiredBatchTimer()
		if batchExpired {
			if len(committed) > 0 {
				closeBatchAndReport(nil)
			} else {
				stopTimer()
			}
			batchExpired = false
		}
		activateNext()
		if active == nil && len(pending) == 0 {
			if len(committed) > 0 {
				startBatchTimer()
			} else if conn != nil {
				closeBatchAndReport(nil)
			}
		}
	}

	closeActiveRows := func() error {
		if activeRows == nil {
			return nil
		}
		rowsErr := activeRows.Err()
		closeErr := activeRows.Close()
		activeRows = nil
		return errors.Join(rowsErr, closeErr)
	}

	abortBatchWithCleanup := func(err error) (error, error) {
		stopTimer()
		batchExpired = false
		rowsErr := closeActiveRows()
		cleanupErr := rowsErr
		err = errors.Join(err, rowsErr)
		if conn != nil {
			var batchCleanupErr error
			err, batchCleanupErr = closeBatch(err)
			cleanupErr = errors.Join(cleanupErr, batchCleanupErr)
		}
		if active != nil {
			active.complete(err)
			active = nil
		}
		for _, tx := range pending {
			tx.started <- err
			tx.markFinished()
		}
		pending = nil
		activeRows = nil
		scopeErr = nil
		return err, cleanupErr
	}
	abortBatch := func(err error) error {
		terminalErr, cleanupErr := abortBatchWithCleanup(err)
		if cleanupErr != nil {
			slog.Default().Error("sqlite: write group abort cleanup failed", "err", cleanupErr)
		}
		return terminalErr
	}

	cancelActive := func(err error) (error, error) {
		var cleanupErr error
		if closeErr := closeActiveRows(); closeErr != nil {
			cleanupErr = errors.Join(cleanupErr, closeErr)
			err = errors.Join(err, closeErr)
			if isGroupAbortError(closeErr) {
				terminalErr, abortCleanupErr := abortBatchWithCleanup(err)
				return terminalErr, errors.Join(cleanupErr, abortCleanupErr)
			}
		}
		if scopeErr != nil {
			err = errors.Join(err, scopeErr)
		}
		_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK TO "+scopeName)
		_, releaseErr := conn.ExecContext(context.Background(), "RELEASE "+scopeName)
		rollbackCleanupErr := errors.Join(rollbackErr, releaseErr)
		if rollbackCleanupErr != nil {
			cleanupErr = errors.Join(cleanupErr, rollbackCleanupErr)
			terminalErr, abortCleanupErr := abortBatchWithCleanup(errors.Join(err, rollbackCleanupErr))
			return terminalErr, errors.Join(cleanupErr, abortCleanupErr)
		}
		if hookErr := active.runRollbackRestores(conn); hookErr != nil {
			cleanupErr = errors.Join(cleanupErr, hookErr)
			terminalErr, abortCleanupErr := abortBatchWithCleanup(errors.Join(err, hookErr))
			return terminalErr, errors.Join(cleanupErr, abortCleanupErr)
		}
		finishScope(err)
		return err, cleanupErr
	}

	rollbackActiveScope := func(primaryErr error) error {
		_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK TO "+scopeName)
		_, releaseErr := conn.ExecContext(context.Background(), "RELEASE "+scopeName)
		cleanupErr := errors.Join(rollbackErr, releaseErr)
		terminalErr := errors.Join(primaryErr, cleanupErr)
		if cleanupErr != nil || isGroupAbortError(primaryErr) {
			if cleanupErr != nil {
				slog.Default().Error("sqlite: caller savepoint rollback cleanup failed", "err", cleanupErr)
			}
			return abortBatch(terminalErr)
		}
		if hookErr := active.runRollbackRestores(conn); hookErr != nil {
			return abortBatch(errors.Join(terminalErr, hookErr))
		}
		finishScope(terminalErr)
		return terminalErr
	}

	for {
		consumeExpiredBatchTimer()
		if active == nil && batchExpired {
			if len(committed) > 0 {
				closeBatchAndReport(nil)
			} else {
				stopTimer()
			}
			batchExpired = false
		}
		if active == nil {
			activateNext()
		}
		var activeCommands <-chan groupedCommand
		if active != nil {
			activeCommands = active.commands
		}
		select {
		case tx := <-group.queue:
			if active != nil || conn != nil {
				pending = append(pending, tx)
				tx.markAdmitted()
				continue
			}
			activate(tx)
		case <-timerC:
			timerC = nil
			if active != nil {
				batchExpired = true
			} else {
				closeBatchAndReport(nil)
			}
		case cancellation := <-group.cancel:
			cancelled := cancellation.tx
			if active == cancelled {
				terminalErr, cleanupErr := cancelActive(cancellation.err)
				if cleanupErr != nil {
					slog.Default().Error("sqlite: write group cancellation cleanup failed", "err", cleanupErr)
				} else if terminalErr != nil && !errors.Is(terminalErr, cancellation.err) {
					slog.Default().Error("sqlite: write group cancellation failed", "err", terminalErr)
				}
				if cancellation.handled != nil {
					cancellation.handled <- false
				}
				continue
			}
			committedFound := false
			for _, item := range committed {
				if item.tx == cancelled {
					if cancellation.handled != nil {
						cancellation.handled <- true
					}
					committedFound = true
					break
				}
			}
			if committedFound {
				continue
			}
			for i, pendingTx := range pending {
				if pendingTx != cancelled {
					continue
				}
				pending = append(pending[:i], pending[i+1:]...)
				pendingTx.started <- cancellation.err
				pendingTx.markFinished()
				break
			}
			if cancellation.handled != nil {
				cancellation.handled <- false
			}
		case <-group.stop:
			stopTimer()
			if active != nil || len(pending) > 0 {
				terminalErr, cleanupErr := abortBatchWithCleanup(errDBClosing)
				if cleanupErr != nil {
					slog.Default().Error("sqlite: write group shutdown cleanup failed", "err", cleanupErr)
				} else if terminalErr != nil && !errors.Is(terminalErr, errDBClosing) {
					slog.Default().Error("sqlite: write group shutdown failed", "err", terminalErr)
				}
			}
			if conn != nil {
				terminalErr, cleanupErr := closeBatch(errDBClosing)
				if cleanupErr != nil {
					slog.Default().Error("sqlite: write group shutdown cleanup failed", "err", cleanupErr)
				} else if terminalErr != nil && !errors.Is(terminalErr, errDBClosing) {
					slog.Default().Error("sqlite: write group shutdown failed", "err", terminalErr)
				}
			}
			return
		case command := <-activeCommands:
			if activeRows != nil && command.kind != groupedRowsClosed {
				if command.kind != groupedRollback {
					command.result <- groupedResult{err: ErrRowsOpen}
					continue
				}
				if err := closeActiveRows(); err != nil {
					if isGroupAbortError(err) {
						terminalErr := abortBatch(fmt.Errorf("sqlite: close write rows before rollback: %w", err))
						command.result <- groupedResult{err: terminalErr}
						continue
					}
					if scopeErr == nil {
						scopeErr = err
					}
				}
			}
			switch command.kind {
			case groupedExec:
				result, err := conn.ExecContext(context.WithoutCancel(command.ctx), command.query, command.args...)
				if err == nil {
					err = command.ctx.Err()
				}
				if err != nil && scopeErr == nil {
					scopeErr = err
				}
				if isGroupAbortError(err) {
					err = abortBatch(fmt.Errorf("sqlite: write group aborted: %w", err))
				} else if command.ctx.Err() != nil && active != nil {
					var cleanupErr error
					err, cleanupErr = cancelActive(command.ctx.Err())
					if cleanupErr != nil {
						slog.Default().Error("sqlite: write group cancellation cleanup failed", "err", cleanupErr)
					}
				}
				command.result <- groupedResult{result: result, err: err}
			case groupedQuery:
				rows, err := conn.QueryContext(context.WithoutCancel(command.ctx), command.query, command.args...)
				if err == nil {
					err = command.ctx.Err()
					if err != nil {
						err = errors.Join(err, rows.Close())
					}
				}
				if err != nil {
					if scopeErr == nil {
						scopeErr = err
					}
					if isGroupAbortError(err) {
						err = abortBatch(fmt.Errorf("sqlite: write group aborted: %w", err))
					} else if command.ctx.Err() != nil && active != nil {
						var cleanupErr error
						err, cleanupErr = cancelActive(command.ctx.Err())
						if cleanupErr != nil {
							slog.Default().Error("sqlite: write group cancellation cleanup failed", "err", cleanupErr)
						}
					}
					command.result <- groupedResult{err: err}
					continue
				}
				if err := rows.Err(); err != nil {
					if closeErr := rows.Close(); closeErr != nil {
						err = errors.Join(err, closeErr)
					}
					if scopeErr == nil {
						scopeErr = err
					}
					if isGroupAbortError(err) {
						err = abortBatch(fmt.Errorf("sqlite: write group aborted: %w", err))
					}
					command.result <- groupedResult{err: err}
					continue
				}
				activeRows = rows
				scope := active
				command.result <- groupedResult{rows: &Rows{
					rows: rows, queryContext: command.ctx, snapshotRowsErr: true,
					closeProxy: func(rowsErr error) error { return scope.rowsClosed(rows, rowsErr) },
				}}
			case groupedRowsClosed:
				var err error
				if command.rows == activeRows {
					err = errors.Join(command.rowsErr, closeActiveRows())
					if err != nil && scopeErr == nil {
						scopeErr = err
					}
					if isGroupAbortError(err) {
						err = abortBatch(fmt.Errorf("sqlite: write group aborted while closing rows: %w", err))
					}
				}
				command.result <- groupedResult{err: err}
			case groupedCommit:
				if scopeErr != nil {
					terminalErr := rollbackActiveScope(scopeErr)
					command.result <- groupedResult{err: terminalErr}
					continue
				}
				if err := command.ctx.Err(); err != nil {
					command.result <- groupedResult{err: rollbackActiveScope(err)}
					continue
				}
				if group.db.serverAdminGuard {
					if err := validateServerAdministrationGuard(context.WithoutCancel(command.ctx), conn); err != nil {
						command.result <- groupedResult{err: rollbackActiveScope(err)}
						continue
					}
				}
				if err := command.ctx.Err(); err != nil {
					command.result <- groupedResult{err: rollbackActiveScope(err)}
					continue
				}
				if _, err := conn.ExecContext(context.WithoutCancel(command.ctx), "RELEASE "+scopeName); err != nil {
					if isGroupAbortError(err) {
						err = abortBatch(fmt.Errorf("sqlite: release caller savepoint: %w", err))
					} else {
						err = rollbackActiveScope(err)
					}
					command.result <- groupedResult{err: err}
					continue
				}
				committed = append(committed, completedWrite{tx: active, postCommit: command.postCommit})
				active = nil
				activeRows = nil
				startBatchTimer()
				consumeExpiredBatchTimer()
				if batchExpired {
					closeBatchAndReport(nil)
				}
				activateNext()
			case groupedRollback:
				_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK TO "+scopeName)
				_, releaseErr := conn.ExecContext(context.Background(), "RELEASE "+scopeName)
				err := errors.Join(rollbackErr, releaseErr)
				if err == nil {
					err = active.runRollbackRestores(conn)
				}
				switch {
				case isGroupAbortError(err) || rollbackErr != nil || releaseErr != nil:
					err = abortBatch(fmt.Errorf("sqlite: rollback caller savepoint: %w", err))
				case err != nil:
					err = abortBatch(fmt.Errorf("sqlite: persist caller rollback reservation: %w", err))
				default:
					finishScope(err)
				}
				command.result <- groupedResult{err: err}
			}
		}
	}
}

func isGroupAbortError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, sqlite3.IOERR) || errors.Is(err, sqlite3.FULL) || errors.Is(err, sqlite3.INTERRUPT)
}
