package sqlite

import (
	"context"
	"database/sql"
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

// WithWriteQueueObserver attaches a callback that runs after a write caller is
// admitted to the grouped-writer queue. The callback runs in the enqueueing
// goroutine and should be nonblocking. It is not called if enqueueing fails.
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
	db       *DB
	queue    chan *groupedTx
	cancel   chan groupedCancellation
	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

type groupedCancellation struct {
	tx      *groupedTx
	err     error
	handled chan bool
}

type groupedTx struct {
	group           *groupedWrite
	ctx             context.Context
	started         chan error
	commands        chan groupedCommand
	done            chan error
	finished        chan struct{}
	finish          sync.Once
	completeOnce    sync.Once
	completionMu    sync.Mutex
	completed       bool
	completionHooks []func()
	stopCancel      func() bool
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

func newGroupedRowsClosedCommand(rows *sql.Rows) groupedCommand {
	return groupedCommand{kind: groupedRowsClosed, ctx: context.Background(), rows: rows, result: make(chan groupedResult, 1)}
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
		db:     db,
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
	tx := &groupedTx{
		group:    group,
		ctx:      ctx,
		started:  make(chan error, 1),
		commands: make(chan groupedCommand, 32),
		done:     make(chan error, 1),
		finished: make(chan struct{}),
	}
	tx.stopCancel = context.AfterFunc(ctx, func() {
		tx.requestCancel(ctx.Err())
	})
	select {
	case group.queue <- tx:
		if observer, ok := ctx.Value(writeQueueObserverKey{}).(func()); ok {
			observer()
		}
	case <-ctx.Done():
		tx.markFinished()
		return nil, ctx.Err()
	case <-group.done:
		tx.markFinished()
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
	case err := <-tx.done:
		tx.markFinished()
		return err
	case <-ctx.Done():
		return tx.cancelAndWait(ctx.Err())
	case <-tx.group.done:
		return errDBClosing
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
	case err := <-tx.done:
		tx.markFinished()
		return err
	case <-tx.finished:
		select {
		case err := <-tx.done:
			return err
		default:
			return sql.ErrTxDone
		}
	case <-tx.group.done:
		return nil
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
		case resultErr := <-tx.done:
			tx.markFinished()
			return resultErr
		case <-tx.group.done:
			select {
			case resultErr := <-tx.done:
				tx.markFinished()
				return resultErr
			default:
				return errDBClosing
			}
		}
	case resultErr := <-tx.done:
		tx.markFinished()
		return resultErr
	case <-tx.group.done:
		select {
		case resultErr := <-tx.done:
			tx.markFinished()
			return resultErr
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
		return groupedResult{}, sql.ErrTxDone
	case <-command.ctx.Done():
		tx.requestCancel(command.ctx.Err())
		return groupedResult{}, command.ctx.Err()
	case <-tx.group.done:
		return groupedResult{}, errDBClosing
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

func (tx *groupedTx) complete(err error) {
	tx.completeOnce.Do(func() {
		tx.done <- err
		tx.markFinished()
	})
}

func (tx *groupedTx) rowsClosed(rows *sql.Rows) error {
	command := newGroupedRowsClosedCommand(rows)
	if err := tx.send(command, false); err != nil {
		if errors.Is(err, errDBClosing) || errors.Is(err, sql.ErrTxDone) {
			return nil
		}
		return err
	}
	select {
	case response := <-command.result:
		return response.err
	case <-tx.group.done:
		return nil
	}
}

func (group *groupedWrite) run() {
	defer close(group.done)

	var conn *sql.Conn
	var active *groupedTx
	var activeRows *sql.Rows
	var pending []*groupedTx
	var committed []completedWrite
	var scopeName string
	var scopeErr error
	var scopeSequence uint64
	var timer *time.Timer
	var timerC <-chan time.Time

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
			case <-timer.C:
			default:
			}
		}
		timerC = nil
	}

	startBatchTimer := func() {
		if timer == nil {
			timer = time.NewTimer(writeBatchDelay)
			timerC = timer.C
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(writeBatchDelay)
		timerC = timer.C
	}

	closeBatch := func(batchErr error) {
		committedOK := false
		if batchErr == nil {
			if _, err := conn.ExecContext(context.Background(), "COMMIT"); err != nil {
				batchErr = fmt.Errorf("sqlite: commit write group: %w", err)
				_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK")
				batchErr = errors.Join(batchErr, rollbackErr)
			} else {
				committedOK = true
			}
		} else {
			_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK")
			batchErr = errors.Join(batchErr, rollbackErr)
		}
		if committedOK {
			for _, item := range committed {
				if item.postCommit != nil {
					item.postCommit()
				}
			}
		}
		if conn != nil {
			closeErr := conn.Close()
			if committedOK && closeErr != nil {
				slog.Default().Warn("sqlite: return writer connection after committed group failed", "err", closeErr)
			} else if !committedOK {
				batchErr = errors.Join(batchErr, closeErr)
			}
			conn = nil
		}
		for _, item := range committed {
			item.tx.complete(batchErr)
		}
		committed = nil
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
			tx.started <- beginErr
			tx.markFinished()
			if isGroupAbortError(err) {
				closeBatch(beginErr)
				failPending(beginErr)
			} else if len(pending) == 0 {
				if len(committed) > 0 {
					startBatchTimer()
				} else if conn != nil {
					closeBatch(nil)
				}
			}
			return
		}
		active = tx
		scopeErr = nil
		tx.started <- nil
	}

	activateNext := func() {
		if active != nil || len(pending) == 0 {
			return
		}
		stopTimer()
		next := pending[0]
		pending = pending[1:]
		activate(next)
	}

	finishScope := func(err error) {
		active.complete(err)
		active = nil
		activeRows = nil
		scopeErr = nil
		activateNext()
		if active == nil && len(pending) == 0 {
			if len(committed) > 0 {
				startBatchTimer()
			} else if conn != nil {
				closeBatch(nil)
			}
		}
	}

	abortBatch := func(err error) {
		stopTimer()
		if activeRows != nil {
			err = errors.Join(err, activeRows.Close())
			activeRows = nil
		}
		if conn != nil {
			closeBatch(err)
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
	}

	cancelActive := func(err error) {
		if activeRows != nil {
			if closeErr := activeRows.Close(); closeErr != nil {
				err = errors.Join(err, closeErr)
				if isGroupAbortError(closeErr) {
					abortBatch(err)
					return
				}
			}
			activeRows = nil
		}
		if scopeErr != nil {
			err = errors.Join(err, scopeErr)
		}
		_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK TO "+scopeName)
		_, releaseErr := conn.ExecContext(context.Background(), "RELEASE "+scopeName)
		if cleanupErr := errors.Join(rollbackErr, releaseErr); cleanupErr != nil {
			abortBatch(errors.Join(err, cleanupErr))
			return
		}
		finishScope(err)
	}

	for {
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
				continue
			}
			activate(tx)
		case <-timerC:
			timerC = nil
			closeBatch(nil)
		case cancellation := <-group.cancel:
			cancelled := cancellation.tx
			if active == cancelled {
				cancelActive(cancellation.err)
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
				abortBatch(errDBClosing)
			}
			if conn != nil {
				closeBatch(errDBClosing)
			}
			return
		case command := <-activeCommands:
			if activeRows != nil && command.kind != groupedRowsClosed {
				if command.kind != groupedRollback {
					command.result <- groupedResult{err: ErrRowsOpen}
					continue
				}
				if err := activeRows.Close(); err != nil && scopeErr == nil {
					scopeErr = err
				}
				activeRows = nil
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
				command.result <- groupedResult{result: result, err: err}
				if isGroupAbortError(err) {
					abortBatch(fmt.Errorf("sqlite: write group aborted: %w", err))
				} else if command.ctx.Err() != nil && active != nil {
					cancelActive(command.ctx.Err())
				}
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
					command.result <- groupedResult{err: err}
					if isGroupAbortError(err) {
						abortBatch(fmt.Errorf("sqlite: write group aborted: %w", err))
					} else if command.ctx.Err() != nil && active != nil {
						cancelActive(command.ctx.Err())
					}
					continue
				}
				if err := rows.Err(); err != nil {
					if closeErr := rows.Close(); closeErr != nil {
						err = errors.Join(err, closeErr)
					}
					if scopeErr == nil {
						scopeErr = err
					}
					command.result <- groupedResult{err: err}
					if isGroupAbortError(err) {
						abortBatch(fmt.Errorf("sqlite: write group aborted: %w", err))
					}
					continue
				}
				activeRows = rows
				scope := active
				command.result <- groupedResult{rows: &Rows{
					rows: rows, queryContext: command.ctx, snapshotRowsErr: true,
					closeProxy: func() error { return scope.rowsClosed(rows) },
				}}
			case groupedRowsClosed:
				var err error
				if command.rows == activeRows {
					err = activeRows.Close()
					activeRows = nil
				}
				command.result <- groupedResult{err: err}
			case groupedCommit:
				if scopeErr != nil {
					_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK TO "+scopeName)
					_, releaseErr := conn.ExecContext(context.Background(), "RELEASE "+scopeName)
					rollbackErr = errors.Join(rollbackErr, releaseErr)
					if rollbackErr != nil {
						abortBatch(errors.Join(scopeErr, rollbackErr))
					} else {
						finishScope(scopeErr)
					}
					command.result <- groupedResult{err: scopeErr}
					continue
				}
				if err := command.ctx.Err(); err != nil {
					_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK TO "+scopeName)
					_, releaseErr := conn.ExecContext(context.Background(), "RELEASE "+scopeName)
					cleanupErr := errors.Join(rollbackErr, releaseErr)
					if cleanupErr != nil {
						abortBatch(errors.Join(err, cleanupErr))
					} else {
						finishScope(err)
					}
					command.result <- groupedResult{err: err}
					continue
				}
				if group.db.serverAdminGuard {
					if err := validateServerAdministrationGuard(context.WithoutCancel(command.ctx), conn); err != nil {
						_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK TO "+scopeName)
						_, releaseErr := conn.ExecContext(context.Background(), "RELEASE "+scopeName)
						cleanupErr := errors.Join(rollbackErr, releaseErr)
						if cleanupErr != nil {
							abortBatch(errors.Join(err, cleanupErr))
						} else {
							finishScope(err)
						}
						command.result <- groupedResult{err: err}
						continue
					}
				}
				if err := command.ctx.Err(); err != nil {
					_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK TO "+scopeName)
					_, releaseErr := conn.ExecContext(context.Background(), "RELEASE "+scopeName)
					cleanupErr := errors.Join(rollbackErr, releaseErr)
					if cleanupErr != nil {
						abortBatch(errors.Join(err, cleanupErr))
					} else {
						finishScope(err)
					}
					command.result <- groupedResult{err: err}
					continue
				}
				if _, err := conn.ExecContext(context.WithoutCancel(command.ctx), "RELEASE "+scopeName); err != nil {
					if isGroupAbortError(err) {
						abortBatch(fmt.Errorf("sqlite: release caller savepoint: %w", err))
					} else {
						_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK TO "+scopeName)
						_, releaseErr := conn.ExecContext(context.Background(), "RELEASE "+scopeName)
						if cleanupErr := errors.Join(rollbackErr, releaseErr); cleanupErr != nil {
							abortBatch(errors.Join(err, cleanupErr))
						} else {
							finishScope(err)
						}
					}
					command.result <- groupedResult{err: err}
					continue
				}
				committed = append(committed, completedWrite{tx: active, postCommit: command.postCommit})
				active = nil
				activeRows = nil
				activateNext()
				if active == nil && len(pending) == 0 {
					startBatchTimer()
				}
			case groupedRollback:
				_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK TO "+scopeName)
				_, releaseErr := conn.ExecContext(context.Background(), "RELEASE "+scopeName)
				err := errors.Join(rollbackErr, releaseErr)
				if isGroupAbortError(err) || rollbackErr != nil || releaseErr != nil {
					abortBatch(fmt.Errorf("sqlite: rollback caller savepoint: %w", err))
				} else {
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
