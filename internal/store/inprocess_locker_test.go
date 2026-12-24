//nolint:testpackage // verify that the store's SQLite adapter marker is enforced.
package store

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

type lockerTestDBTX struct{ id int }

type lockerTestTransaction struct{ *lockerTestDBTX }

func (*lockerTestTransaction) Commit(context.Context) error   { return nil }
func (*lockerTestTransaction) Rollback(context.Context) error { return nil }

func (*lockerTestDBTX) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (*lockerTestDBTX) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unexpected locker test query")
}
func (*lockerTestDBTX) QueryRow(context.Context, string, ...any) pgx.Row { return nil }

func TestInProcessLockerSessionLocksAndTryLockShareKeys(t *testing.T) {
	ctx := context.Background()
	locker := NewInProcessLocker()
	firstSession := &lockerTestDBTX{id: 1}
	secondSession := &lockerTestDBTX{id: 2}

	if err := locker.SessionLock(ctx, firstSession, 42); err != nil {
		t.Fatalf("take first session lock: %v", err)
	}
	if acquired, err := locker.TrySessionLock(ctx, secondSession, 42); err != nil || acquired {
		t.Fatalf("try same key on second session = %t, %v; want false", acquired, err)
	}
	if acquired, err := locker.TrySessionLock(ctx, firstSession, 42); err != nil || !acquired {
		t.Fatalf("re-enter same session lock = %t, %v; want true", acquired, err)
	}
	if released, err := locker.SessionUnlock(ctx, secondSession, 42); err != nil || released {
		t.Fatalf("unlock from second session = %t, %v; want false", released, err)
	}
	for range 2 {
		if released, err := locker.SessionUnlock(ctx, firstSession, 42); err != nil || !released {
			t.Fatalf("unlock from first session = %t, %v; want true", released, err)
		}
	}
	if acquired, err := locker.TrySessionLock(ctx, secondSession, 42); err != nil || !acquired {
		t.Fatalf("try released key from second session = %t, %v; want true", acquired, err)
	}
	if released, err := locker.SessionUnlock(ctx, secondSession, 42); err != nil || !released {
		t.Fatalf("release second session lock = %t, %v; want true", released, err)
	}
}

func TestInProcessLockerWaitHonorsContextCancellation(t *testing.T) {
	locker := NewInProcessLocker()
	firstSession := &lockerTestDBTX{id: 1}
	secondSession := &lockerTestDBTX{id: 2}
	if err := locker.SessionLock(context.Background(), firstSession, 7); err != nil {
		t.Fatalf("take first session lock: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := locker.SessionLock(ctx, secondSession, 7); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait for held session lock = %v, want deadline exceeded", err)
	}
	if released, err := locker.SessionUnlock(context.Background(), firstSession, 7); err != nil || !released {
		t.Fatalf("release first session lock = %t, %v; want true", released, err)
	}
}

func TestInProcessLockerBlockingLockWaitsForUnlock(t *testing.T) {
	locker := NewInProcessLocker()
	firstSession := &lockerTestDBTX{id: 1}
	secondSession := &lockerTestDBTX{id: 2}
	if err := locker.SessionLock(context.Background(), firstSession, 8); err != nil {
		t.Fatalf("take first session lock: %v", err)
	}

	locked := make(chan error, 1)
	go func() { locked <- locker.SessionLock(context.Background(), secondSession, 8) }()
	time.Sleep(10 * time.Millisecond)
	select {
	case err := <-locked:
		t.Fatalf("second session lock returned before release: %v", err)
	default:
	}
	if released, err := locker.SessionUnlock(context.Background(), firstSession, 8); err != nil || !released {
		t.Fatalf("release first session lock = %t, %v; want true", released, err)
	}
	select {
	case err := <-locked:
		if err != nil {
			t.Fatalf("waiting session lock: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiting session lock was not released")
	}
	if released, err := locker.SessionUnlock(context.Background(), secondSession, 8); err != nil || !released {
		t.Fatalf("release second session lock = %t, %v; want true", released, err)
	}
}

func TestInProcessLockerReleasesLocksForDiscardedSession(t *testing.T) {
	locker := NewInProcessLocker()
	firstSession := &lockerTestDBTX{id: 1}
	secondSession := &lockerTestDBTX{id: 2}
	for _, key := range []int64{9, 10} {
		if err := locker.SessionLock(context.Background(), firstSession, key); err != nil {
			t.Fatalf("take session lock %d: %v", key, err)
		}
	}
	if err := locker.ReleaseSessionLocks(firstSession); err != nil {
		t.Fatalf("release discarded session locks: %v", err)
	}
	for _, key := range []int64{9, 10} {
		if acquired, err := locker.TrySessionLock(context.Background(), secondSession, key); err != nil || !acquired {
			t.Fatalf("take released session lock %d = %t, %v; want true", key, acquired, err)
		}
		if released, err := locker.SessionUnlock(context.Background(), secondSession, key); err != nil || !released {
			t.Fatalf("release session lock %d = %t, %v; want true", key, released, err)
		}
	}
}

func TestInProcessLockerRejectsSessionLockInsideSQLiteWrite(t *testing.T) {
	database, err := sqlite.Open(t.TempDir()+"/lock-order.db", bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	locker := NewInProcessLocker()
	ctx := context.Background()
	err = database.WithWriteTx(ctx, func(writeCtx context.Context, tx *sqlite.Tx) error {
		return locker.SessionLock(writeCtx, &sqliteSmokeTx{tx: tx}, 11)
	})
	if !errors.Is(err, ErrSessionLockInsideSQLiteWrite) {
		t.Fatalf("lock taken inside SQLite write = %v, want %v", err, ErrSessionLockInsideSQLiteWrite)
	}
}

func TestInProcessLockerXactTryLockContendsWithFileAssemblySessionLock(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(t.TempDir()+"/cross-mode-lock.db", bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	locker := NewInProcessLocker()
	session := &lockerTestDBTX{id: 1}
	otherSession := &lockerTestDBTX{id: 2}
	key := fileAssemblyLockKey(27)
	if err := locker.SessionLock(ctx, session, key); err != nil {
		t.Fatalf("take file assembly session lock: %v", err)
	}

	pool := &sqliteSmokePool{db: database}
	rawTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin SQLite write: %v", err)
	}
	tx := &notifyingTx{Tx: rawTx, locker: locker}
	cleanupStoreTx(t, ctx, tx)
	if acquired, err := locker.TryXactLock(ctx, tx, key); err != nil || acquired {
		t.Fatalf("transaction try-lock while assembly session lock is held = %t, %v; want false", acquired, err)
	}
	if released, err := locker.SessionUnlock(ctx, session, key); err != nil || !released {
		t.Fatalf("release file assembly session lock = %t, %v; want true", released, err)
	}
	if acquired, err := locker.TryXactLock(ctx, tx, key); err != nil || !acquired {
		t.Fatalf("transaction try-lock after session unlock = %t, %v; want true", acquired, err)
	}
	if acquired, err := locker.TrySessionLock(ctx, otherSession, key); err != nil || acquired {
		t.Fatalf("session try-lock while transaction lock is held = %t, %v; want false", acquired, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback SQLite write: %v", err)
	}
	if acquired, err := locker.TrySessionLock(ctx, otherSession, key); err != nil || !acquired {
		t.Fatalf("session try-lock after transaction rollback = %t, %v; want true", acquired, err)
	}
	if released, err := locker.SessionUnlock(ctx, otherSession, key); err != nil || !released {
		t.Fatalf("release other session lock = %t, %v; want true", released, err)
	}
}

func TestInProcessLockerXactPairTryLockContendsWithProfileSessionLockPair(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(t.TempDir()+"/cross-mode-profile-lock.db", bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	locker := NewInProcessLocker()
	session := &lockerTestDBTX{id: 1}
	otherSession := &lockerTestDBTX{id: 2}
	class, object, ok := profileOwnerLockKey(27)
	if !ok {
		t.Fatal("profile owner lock key was unavailable")
	}
	if err := locker.SessionLockPair(ctx, session, class, object); err != nil {
		t.Fatalf("take profile gallery session lock pair: %v", err)
	}

	pool := &sqliteSmokePool{db: database}
	rawTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin SQLite write: %v", err)
	}
	tx := &notifyingTx{Tx: rawTx, locker: locker}
	cleanupStoreTx(t, ctx, tx)
	if acquired, err := locker.TryXactLockPair(ctx, tx, class, object); err != nil || acquired {
		t.Fatalf("profile mutation try-lock while gallery session lock pair is held = %t, %v; want false", acquired, err)
	}
	if released, err := locker.SessionUnlockPair(ctx, session, class, object); err != nil || !released {
		t.Fatalf("release profile gallery session lock pair = %t, %v; want true", released, err)
	}
	if acquired, err := locker.TryXactLockPair(ctx, tx, class, object); err != nil || !acquired {
		t.Fatalf("profile mutation try-lock after gallery unlock = %t, %v; want true", acquired, err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if err := locker.SessionLockPair(waitCtx, otherSession, class, object); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("gallery session lock pair while profile mutation holds it = %v, want deadline exceeded", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback SQLite profile mutation: %v", err)
	}
	if err := locker.SessionLockPair(ctx, otherSession, class, object); err != nil {
		t.Fatalf("take profile gallery session lock pair after rollback: %v", err)
	}
	if released, err := locker.SessionUnlockPair(ctx, otherSession, class, object); err != nil || !released {
		t.Fatalf("release profile gallery session lock pair = %t, %v; want true", released, err)
	}
}

type sqliteAllocationOrderLocker struct {
	*InProcessLocker

	pool *sqliteSmokePool
	mu   sync.Mutex
	keys []int64
	err  error
}

func (locker *sqliteAllocationOrderLocker) TrySessionLock(ctx context.Context, conn DBTX, key int64) (bool, error) {
	if _, pinned := conn.(*sqlitePinnedSmokeConn); pinned {
		locker.mu.Lock()
		defer locker.mu.Unlock()
		locker.keys = append(locker.keys, key)
		if locker.pool.currentTx() != nil {
			locker.err = errors.New("session try-lock occurred after writer admission")
			return false, locker.err
		}
	}
	return locker.InProcessLocker.TrySessionLock(ctx, conn, key)
}

func TestSQLiteFreshUploadAllocationClaimsBeforeWriterAdmission(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "fresh-upload-lock-order.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	smokePool := &sqliteSmokePool{db: database}
	pool := &sqlitePinnedSmokePool{sqliteSmokePool: smokePool}
	locker := &sqliteAllocationOrderLocker{InProcessLocker: NewInProcessLocker(), pool: smokePool}
	store := &Store{
		pool: pool,
		q:    newSQLiteQuerier(dbsqlite.New(sqliteSmokeDBQueries{db: database})),
		queryForDBTX: func(dbtx DBTX) Querier {
			if notifying, ok := dbtx.(*notifyingTx); ok {
				if tx, ok := notifying.Tx.(*sqliteSmokeTx); ok {
					return newSQLiteQuerier(dbsqlite.New(sqliteSmokeTxQueries{tx: tx.tx}))
				}
			}
			if tx, ok := dbtx.(*sqliteSmokeTx); ok {
				return newSQLiteQuerier(dbsqlite.New(sqliteSmokeTxQueries{tx: tx.tx}))
			}
			return newSQLiteQuerier(dbsqlite.New(sqliteSmokeDBQueries{db: database}))
		},
		locker:        locker,
		notifier:      sqliteSmokeNotifier{},
		log:           slog.Default(),
		assemblySlots: make(chan struct{}, 1),
	}
	owner, err := store.CreateUser(ctx, "+15551249991")
	if err != nil {
		t.Fatalf("create upload owner: %v", err)
	}
	otherSession := &lockerTestDBTX{id: 808}
	var messageClaimKey int64
	store.assemblyClaimHook = func(fileID int64) {
		messageClaimKey = fileAssemblyLockKey(fileID)
		acquired, err := locker.TrySessionLock(ctx, otherSession, messageClaimKey)
		if err != nil {
			t.Errorf("probe message allocation claim: %v", err)
		} else if acquired {
			t.Errorf("message allocation claim for file %d was not held during assembly", fileID)
			if _, err := locker.SessionUnlock(ctx, otherSession, fileAssemblyLockKey(fileID)); err != nil {
				t.Errorf("release unexpected message allocation claim: %v", err)
			}
		}
	}

	assemblyErr := errors.New("stop after allocation")
	if _, err := store.allocateAndCompleteFile(ctx, owner.ID, 10, "text/plain", "message.txt", 1<<30, nil, nil, false,
		func(File) (PhotoAssembly, error) { return PhotoAssembly{}, assemblyErr }, nil, 0, nil); !errors.Is(err, assemblyErr) {
		t.Fatalf("stop message file assembly: %v", err)
	}
	if acquired, err := locker.TrySessionLock(ctx, otherSession, messageClaimKey); err != nil || !acquired {
		t.Fatalf("message allocation claim after assembly returns = %t, %v; want free", acquired, err)
	}
	if _, err := locker.SessionUnlock(ctx, otherSession, messageClaimKey); err != nil {
		t.Fatalf("release message claim probe: %v", err)
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire profile upload connection: %v", err)
	}
	claim := &fileAssemblyClaim{conn: conn, locker: locker}
	request := ProfileUploadRequest{
		OwnerID: owner.ID, ClientFileID: 99001, Parts: 1,
		MimeType: "image/jpeg", FileName: "profile.jpg", MaxUserBytes: 1 << 30,
	}
	parts := profileParts{refs: []UploadPartRef{{}}, total: 10}
	if _, err := store.profileAllocate(ctx, conn, request, parts, claim, false); err != nil {
		t.Fatalf("allocate profile upload: %v", err)
	}
	if acquired, err := locker.TrySessionLock(ctx, otherSession, claim.key); err != nil || acquired {
		t.Fatalf("profile allocation claim after commit = %t, %v; want held", acquired, err)
	}
	if err := claim.release(); err != nil {
		t.Fatalf("release profile upload claim: %v", err)
	}
	if acquired, err := locker.TrySessionLock(ctx, otherSession, claim.key); err != nil || !acquired {
		t.Fatalf("profile allocation claim after release = %t, %v; want free", acquired, err)
	}
	if _, err := locker.SessionUnlock(ctx, otherSession, claim.key); err != nil {
		t.Fatalf("release profile claim probe: %v", err)
	}
	conn.Release()

	locker.mu.Lock()
	defer locker.mu.Unlock()
	if locker.err != nil {
		t.Fatal(locker.err)
	}
	if len(locker.keys) != 2 {
		t.Fatalf("fresh allocation claim attempts = %d, want one for each upload path", len(locker.keys))
	}
}

func TestInProcessLockerSurfacesInvalidReleaseOwner(t *testing.T) {
	locker := NewInProcessLocker()
	if err := locker.ReleaseSessionLocks(nil); err == nil {
		t.Fatal("ReleaseSessionLocks(nil) returned nil")
	}
	if err := locker.ReleaseTransactionLocks(nil); err == nil {
		t.Fatal("ReleaseTransactionLocks(nil) returned nil")
	}
}

func TestInProcessLockerReportsTransactionReleaseInvariant(t *testing.T) {
	ctx := context.Background()
	locker := NewInProcessLocker()
	tx := &lockerTestTransaction{lockerTestDBTX: &lockerTestDBTX{id: 3}}
	key := inProcessLockKey{kind: 3, text: "fleet:generation-b"}
	if acquired, err := locker.TryXactLockExtendedHash(ctx, tx, "fleet:", "generation-b"); err != nil || !acquired {
		t.Fatalf("acquire transaction lock = %t, %v; want acquired", acquired, err)
	}
	owner, err := inProcessSession(tx)
	if err != nil {
		t.Fatalf("resolve transaction owner: %v", err)
	}
	locker.mu.Lock()
	locker.xactOwners[owner][key]++
	locker.mu.Unlock()

	if err := locker.ReleaseTransactionLocks(tx); err == nil {
		t.Fatal("release with a count above the lock depth returned nil")
	}
	if acquired, err := locker.TryXactLockExtendedHash(ctx, &lockerTestTransaction{lockerTestDBTX: &lockerTestDBTX{id: 4}}, "fleet:", "generation-b"); err != nil || acquired {
		t.Fatalf("transaction lock after invariant error = %t, %v; want still held", acquired, err)
	}

	locker.mu.Lock()
	locker.xactOwners[owner][key]--
	locker.mu.Unlock()
	if err := locker.ReleaseTransactionLocks(tx); err != nil {
		t.Fatalf("release corrected transaction lock record: %v", err)
	}
}

func TestInProcessLockerTryExtendedHashReportsHeldTransactionLock(t *testing.T) {
	ctx := context.Background()
	locker := NewInProcessLocker()
	first := &lockerTestTransaction{lockerTestDBTX: &lockerTestDBTX{id: 1}}
	second := &lockerTestTransaction{lockerTestDBTX: &lockerTestDBTX{id: 2}}
	if acquired, err := locker.TryXactLockExtendedHash(ctx, first, "fleet:", "generation-a"); err != nil || !acquired {
		t.Fatalf("first extended-hash try-lock = %t, %v; want acquired", acquired, err)
	}
	if acquired, err := locker.TryXactLockExtendedHash(ctx, second, "fleet:", "generation-a"); err != nil || acquired {
		t.Fatalf("duplicate extended-hash try-lock = %t, %v; want busy", acquired, err)
	}
	if err := locker.ReleaseTransactionLocks(first); err != nil {
		t.Fatalf("release first transaction locks: %v", err)
	}
	if acquired, err := locker.TryXactLockExtendedHash(ctx, second, "fleet:", "generation-a"); err != nil || !acquired {
		t.Fatalf("extended-hash try-lock after release = %t, %v; want acquired", acquired, err)
	}
	if err := locker.ReleaseTransactionLocks(second); err != nil {
		t.Fatalf("release second transaction locks: %v", err)
	}
}
