package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"

	"github.com/jackc/pgx/v5"
)

// ErrSessionLockInsideSQLiteWrite reports a session lock requested after the
// SQLite writer transaction has begun.
var ErrSessionLockInsideSQLiteWrite = errors.New("store: session locks must be taken before a SQLite write transaction")

type inProcessLockKey struct {
	kind   uint8
	first  int64
	second int64
}

type inProcessSessionID struct {
	typeOf reflect.Type
	ptr    uintptr
}

type inProcessLockEntry struct {
	available chan struct{}
	owner     inProcessSessionID
	depth     int
	users     int
}

// InProcessLocker replaces advisory locks for a single-process SQLite store.
// Transaction try-locks share keys with session locks to preserve file claims.
type InProcessLocker struct {
	mu         sync.Mutex
	locks      map[inProcessLockKey]*inProcessLockEntry
	xactOwners map[inProcessSessionID]map[inProcessLockKey]int
}

// NewInProcessLocker creates the session lock table for one store instance.
func NewInProcessLocker() *InProcessLocker {
	return &InProcessLocker{
		locks:      make(map[inProcessLockKey]*inProcessLockEntry),
		xactOwners: make(map[inProcessSessionID]map[inProcessLockKey]int),
	}
}

func (*InProcessLocker) XactLock(ctx context.Context, _ Tx, _ int64) error {
	return inProcessContextError(ctx)
}

func (locker *InProcessLocker) TryXactLock(ctx context.Context, tx Tx, key int64) (bool, error) {
	return locker.tryXactLock(ctx, tx, inProcessLockKey{kind: 1, first: key})
}

func (*InProcessLocker) XactLockPair(ctx context.Context, _ Tx, _, _ int32) error {
	return inProcessContextError(ctx)
}

func (locker *InProcessLocker) TryXactLockPair(ctx context.Context, tx Tx, class, object int32) (bool, error) {
	return locker.tryXactLock(ctx, tx, inProcessLockKey{kind: 2, first: int64(class), second: int64(object)})
}

func (*InProcessLocker) XactLockHashed(ctx context.Context, _ Tx, _ int32, _ string) error {
	return inProcessContextError(ctx)
}

func (*InProcessLocker) XactLockExtendedHash(ctx context.Context, _ Tx, _, _ string) error {
	return inProcessContextError(ctx)
}

func (*InProcessLocker) TryXactLockExtendedHash(ctx context.Context, _ Tx, _, _ string) (bool, error) {
	err := inProcessContextError(ctx)
	return err == nil, err
}

func (*InProcessLocker) XactLockSharedPair(ctx context.Context, _ Tx, _, _ int32) error {
	return inProcessContextError(ctx)
}

func (locker *InProcessLocker) SessionLock(ctx context.Context, conn DBTX, key int64) error {
	_, err := locker.acquire(ctx, conn, inProcessLockKey{kind: 1, first: key}, true)
	return err
}

func (locker *InProcessLocker) TrySessionLock(ctx context.Context, conn DBTX, key int64) (bool, error) {
	return locker.acquire(ctx, conn, inProcessLockKey{kind: 1, first: key}, false)
}

func (locker *InProcessLocker) tryXactLock(ctx context.Context, tx Tx, key inProcessLockKey) (bool, error) {
	if locker == nil {
		return false, errors.New("store: in-process locker is nil")
	}
	if ctx == nil {
		return false, errors.New("store: lock context is nil")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	owner, err := inProcessSession(tx)
	if err != nil {
		return false, err
	}

	locker.mu.Lock()
	defer locker.mu.Unlock()
	if locker.locks == nil {
		locker.locks = make(map[inProcessLockKey]*inProcessLockEntry)
	}
	entry := locker.locks[key]
	if entry == nil {
		entry = &inProcessLockEntry{available: make(chan struct{}, 1)}
		entry.available <- struct{}{}
		locker.locks[key] = entry
	}
	entry.users++
	if entry.depth > 0 && entry.owner == owner {
		entry.depth++
	} else {
		select {
		case <-entry.available:
			if err := ctx.Err(); err != nil {
				entry.available <- struct{}{}
				entry.users--
				if entry.users == 0 && entry.depth == 0 && locker.locks[key] == entry {
					delete(locker.locks, key)
				}
				return false, err
			}
			entry.owner = owner
			entry.depth = 1
		default:
			entry.users--
			if entry.users == 0 && entry.depth == 0 && locker.locks[key] == entry {
				delete(locker.locks, key)
			}
			return false, nil
		}
	}
	if locker.xactOwners == nil {
		locker.xactOwners = make(map[inProcessSessionID]map[inProcessLockKey]int)
	}
	if locker.xactOwners[owner] == nil {
		locker.xactOwners[owner] = make(map[inProcessLockKey]int)
	}
	locker.xactOwners[owner][key]++
	return true, nil
}

func (locker *InProcessLocker) releaseTransactionLocks(tx Tx) error {
	if locker == nil {
		return nil
	}
	owner, err := inProcessSession(tx)
	if err != nil {
		return fmt.Errorf("store: release transaction locks: %w", err)
	}
	locker.mu.Lock()
	defer locker.mu.Unlock()
	for key, count := range locker.xactOwners[owner] {
		entry := locker.locks[key]
		if entry == nil || entry.owner != owner || count > entry.depth {
			continue
		}
		entry.depth -= count
		entry.users -= count
		if entry.depth == 0 {
			entry.owner = inProcessSessionID{}
			entry.available <- struct{}{}
		}
		if entry.users == 0 {
			delete(locker.locks, key)
		}
	}
	delete(locker.xactOwners, owner)
	return nil
}

func (locker *InProcessLocker) SessionUnlock(ctx context.Context, conn DBTX, key int64) (bool, error) {
	return locker.release(ctx, conn, inProcessLockKey{kind: 1, first: key})
}

func (locker *InProcessLocker) SessionLockPair(ctx context.Context, conn DBTX, class, object int32) error {
	_, err := locker.acquire(ctx, conn, inProcessLockKey{kind: 2, first: int64(class), second: int64(object)}, true)
	return err
}

func (locker *InProcessLocker) SessionUnlockPair(ctx context.Context, conn DBTX, class, object int32) (bool, error) {
	return locker.release(ctx, conn, inProcessLockKey{kind: 2, first: int64(class), second: int64(object)})
}

// ReleaseSessionLocks clears locks when a held connection is discarded instead
// of returned through the normal unlock path.
func (locker *InProcessLocker) ReleaseSessionLocks(conn DBTX) error {
	if locker == nil {
		return nil
	}
	owner, err := inProcessSession(conn)
	if err != nil {
		return fmt.Errorf("store: release session locks: %w", err)
	}
	locker.mu.Lock()
	defer locker.mu.Unlock()
	for key, entry := range locker.locks {
		if entry.depth == 0 || entry.owner != owner {
			continue
		}
		entry.users -= entry.depth
		entry.depth = 0
		entry.owner = inProcessSessionID{}
		entry.available <- struct{}{}
		if entry.users == 0 {
			delete(locker.locks, key)
		}
	}
	return nil
}

func (locker *InProcessLocker) acquire(ctx context.Context, conn DBTX, key inProcessLockKey, wait bool) (bool, error) {
	if locker == nil {
		return false, errors.New("store: in-process locker is nil")
	}
	if ctx == nil {
		return false, errors.New("store: lock context is nil")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if isWriteTransaction(conn) {
		return false, ErrSessionLockInsideSQLiteWrite
	}
	owner, err := inProcessSession(conn)
	if err != nil {
		return false, err
	}

	locker.mu.Lock()
	if locker.locks == nil {
		locker.locks = make(map[inProcessLockKey]*inProcessLockEntry)
	}
	entry := locker.locks[key]
	if entry == nil {
		entry = &inProcessLockEntry{available: make(chan struct{}, 1)}
		entry.available <- struct{}{}
		locker.locks[key] = entry
	}
	entry.users++
	if entry.depth > 0 && entry.owner == owner {
		entry.depth++
		locker.mu.Unlock()
		return true, nil
	}
	locker.mu.Unlock()

	if wait {
		select {
		case <-entry.available:
			if err := ctx.Err(); err != nil {
				entry.available <- struct{}{}
				locker.abandon(key, entry)
				return false, err
			}
		case <-ctx.Done():
			locker.abandon(key, entry)
			return false, ctx.Err()
		}
	} else {
		select {
		case <-entry.available:
			if err := ctx.Err(); err != nil {
				entry.available <- struct{}{}
				locker.abandon(key, entry)
				return false, err
			}
		default:
			locker.abandon(key, entry)
			return false, nil
		}
	}

	locker.mu.Lock()
	entry.owner = owner
	entry.depth = 1
	locker.mu.Unlock()
	return true, nil
}

func (locker *InProcessLocker) abandon(key inProcessLockKey, entry *inProcessLockEntry) {
	locker.mu.Lock()
	defer locker.mu.Unlock()
	entry.users--
	if entry.users == 0 && entry.depth == 0 && locker.locks[key] == entry {
		delete(locker.locks, key)
	}
}

func (locker *InProcessLocker) release(ctx context.Context, conn DBTX, key inProcessLockKey) (bool, error) {
	if locker == nil {
		return false, errors.New("store: in-process locker is nil")
	}
	if ctx == nil {
		return false, errors.New("store: lock context is nil")
	}
	if isWriteTransaction(conn) {
		return false, ErrSessionLockInsideSQLiteWrite
	}
	owner, err := inProcessSession(conn)
	if err != nil {
		return false, err
	}

	locker.mu.Lock()
	defer locker.mu.Unlock()
	entry := locker.locks[key]
	if entry == nil || entry.depth == 0 || entry.owner != owner {
		return false, nil
	}
	entry.depth--
	entry.users--
	if entry.depth == 0 {
		entry.owner = inProcessSessionID{}
		entry.available <- struct{}{}
	}
	if entry.users == 0 {
		delete(locker.locks, key)
	}
	return true, nil
}

func inProcessSession(conn DBTX) (inProcessSessionID, error) {
	if conn == nil {
		return inProcessSessionID{}, errors.New("store: session lock connection is nil")
	}
	if session, ok := conn.(interface{ Conn() *pgx.Conn }); ok {
		if raw := session.Conn(); raw != nil {
			conn = raw
		}
	}
	value := reflect.ValueOf(conn)
	if value.Kind() != reflect.Pointer || value.IsNil() {
		return inProcessSessionID{}, fmt.Errorf("store: session lock connection %T is not a pointer", conn)
	}
	return inProcessSessionID{typeOf: value.Type(), ptr: value.Pointer()}, nil
}

func isWriteTransaction(conn DBTX) bool {
	if notifying, ok := conn.(*notifyingTx); ok {
		return isWriteTransaction(notifying.Tx)
	}
	transaction, ok := conn.(interface{ IsSQLiteWriteTransaction() bool })
	return ok && transaction.IsSQLiteWriteTransaction()
}

func inProcessContextError(ctx context.Context) error {
	if ctx == nil {
		return errors.New("store: lock context is nil")
	}
	return ctx.Err()
}

var _ Locker = (*InProcessLocker)(nil)
