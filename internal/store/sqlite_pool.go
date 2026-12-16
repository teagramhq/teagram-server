package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

type sqlitePool struct {
	db        *sqlite.DB
	closeOnce sync.Once
	closeErr  error
}

type sqliteSequenceWriteQuery interface {
	WriteQueryRowContext(context.Context, string, ...any) *sqlite.Row
}

const reserveSQLiteSequenceBlockSQL = `
	UPDATE _sqlite_allocator_sequences
	SET value = value + ?2
	WHERE name = ?1
	RETURNING value`

func reserveSQLiteSequenceBlock(ctx context.Context, writer sqliteSequenceWriteQuery, name sqlite.SequenceName, count int) ([]int64, error) {
	key := name.String()
	if key == "" {
		return nil, fmt.Errorf("store: unknown SQLite allocator sequence %q", name)
	}
	if count <= 0 {
		return nil, errors.New("store: SQLite sequence reservation count must be positive")
	}
	var lastID int64
	if err := writer.WriteQueryRowContext(ctx, reserveSQLiteSequenceBlockSQL, key, count).Scan(&lastID); err != nil {
		return nil, normalizeSQLiteQueryError(err)
	}
	firstID := lastID - int64(count) + 1
	ids := make([]int64, count)
	for i := range ids {
		ids[i] = firstID + int64(i)
	}
	return ids, nil
}

func (pool *sqlitePool) Exec(ctx context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	return sqliteRawExec(ctx, pool.db, query, args...)
}

func (pool *sqlitePool) Query(ctx context.Context, query string, args ...any) (pgx.Rows, error) {
	return sqliteRawQuery(ctx, pool.db, query, args...)
}

func (pool *sqlitePool) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	return sqliteRawQueryRow(ctx, pool.db, query, args...)
}

func (pool *sqlitePool) Begin(ctx context.Context) (Tx, error) {
	tx, err := pool.db.BeginWriteTx(ctx)
	if err != nil {
		return nil, err
	}
	return &sqlitePoolTx{tx: tx}, nil
}

func (pool *sqlitePool) BeginTx(ctx context.Context, opts pgx.TxOptions) (Tx, error) {
	var tx *sqlite.Tx
	var err error
	if opts.AccessMode == pgx.ReadOnly {
		tx, err = pool.db.BeginReadTx(ctx)
	} else {
		tx, err = pool.db.BeginWriteTx(ctx)
	}
	if err != nil {
		return nil, err
	}
	return &sqlitePoolTx{tx: tx}, nil
}

func (pool *sqlitePool) Acquire(context.Context) (PoolConn, error) {
	return &sqlitePoolConn{pool: pool}, nil
}

func (pool *sqlitePool) Close() {
	pool.closeOnce.Do(func() { pool.closeErr = pool.db.Close() })
}

func (pool *sqlitePool) closeError() error {
	pool.Close()
	return pool.closeErr
}

func (pool *sqlitePool) sqliteQueries() *dbsqlite.Queries { return dbsqlite.New(pool.db) }

func (pool *sqlitePool) reserveSQLiteSequenceIDs(ctx context.Context, name sqlite.SequenceName, count int) ([]int64, error) {
	return reserveSQLiteSequenceBlock(ctx, pool.db, name, count)
}

func (pool *sqlitePool) nextSQLiteSequenceID(ctx context.Context, name sqlite.SequenceName) (int64, error) {
	ids, err := reserveSQLiteSequenceBlock(ctx, pool.db, name, 1)
	if err != nil {
		return 0, err
	}
	return ids[0], nil
}

type sqlitePoolTx struct {
	tx *sqlite.Tx
	// sequenceMu is a leaf lock: release it before SQL, hooks, or any other lock.
	sequenceMu  sync.Mutex
	sequenceIDs map[sqlite.SequenceName][]int64
}

func (tx *sqlitePoolTx) setSQLiteSequenceReservations(fanoutIDs, secretChatIDs []int64) {
	tx.sequenceMu.Lock()
	if tx.sequenceIDs == nil {
		tx.sequenceIDs = make(map[sqlite.SequenceName][]int64)
	}
	tx.sequenceIDs[sqlite.SequenceMessageFanout] = append(tx.sequenceIDs[sqlite.SequenceMessageFanout], fanoutIDs...)
	tx.sequenceIDs[sqlite.SequenceSecretChatID] = append(tx.sequenceIDs[sqlite.SequenceSecretChatID], secretChatIDs...)
	tx.sequenceMu.Unlock()
}

func (tx *sqlitePoolTx) takeSQLiteSequenceReservation(name sqlite.SequenceName) (int64, bool) {
	tx.sequenceMu.Lock()
	defer tx.sequenceMu.Unlock()
	ids := tx.sequenceIDs[name]
	if len(ids) == 0 {
		return 0, false
	}
	id := ids[0]
	tx.sequenceIDs[name] = ids[1:]
	return id, true
}

func (tx *sqlitePoolTx) allocateSQLiteSecretChatIDAfterCharge(ctx context.Context) (int64, error) {
	ids, err := reserveSQLiteSequenceBlock(ctx, tx.tx, sqlite.SequenceSecretChatID, 1)
	if err != nil {
		return 0, err
	}
	if !tx.tx.OnRollbackRestoreSequence(sqlite.SequenceSecretChatID, ids[0]) {
		return 0, fmt.Errorf("SQLite allocator %s cannot preserve its rollback reservation", sqlite.SequenceSecretChatID.String())
	}
	return ids[0], nil
}

func (tx *sqlitePoolTx) Exec(ctx context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	return sqliteRawExec(ctx, tx.tx, query, args...)
}

func (tx *sqlitePoolTx) Query(ctx context.Context, query string, args ...any) (pgx.Rows, error) {
	return sqliteRawQuery(ctx, tx.tx, query, args...)
}

func (tx *sqlitePoolTx) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	return sqliteRawQueryRow(ctx, tx.tx, query, args...)
}

func (tx *sqlitePoolTx) Commit(ctx context.Context) error {
	return tx.tx.CommitWithPostCommitHook(ctx, nil)
}

func (tx *sqlitePoolTx) Rollback(context.Context) error { return tx.tx.Rollback() }

func (tx *sqlitePoolTx) sqliteQueries() *dbsqlite.Queries { return dbsqlite.New(tx.tx) }

func (tx *sqlitePoolTx) CommitWithPostCommitHook(ctx context.Context, hook func()) error {
	return tx.tx.CommitWithPostCommitHook(ctx, hook)
}

func (tx *sqlitePoolTx) OnFinish(hook func()) bool { return tx.tx.OnFinish(hook) }

func (tx *sqlitePoolTx) OnSQLiteRollbackRestoreSequence(name sqlite.SequenceName, value int64) bool {
	return tx.tx.OnRollbackRestoreSequence(name, value)
}

func (tx *sqlitePoolTx) IsSQLiteWriteTransaction() bool { return tx.tx.IsSQLiteWriteTransaction() }

type sqlitePoolConn struct{ pool *sqlitePool }

func (conn *sqlitePoolConn) Exec(ctx context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	return conn.pool.Exec(ctx, query, args...)
}

func (conn *sqlitePoolConn) Query(ctx context.Context, query string, args ...any) (pgx.Rows, error) {
	return conn.pool.Query(ctx, query, args...)
}

func (conn *sqlitePoolConn) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	return conn.pool.QueryRow(ctx, query, args...)
}

func (conn *sqlitePoolConn) Begin(ctx context.Context) (Tx, error) { return conn.pool.Begin(ctx) }

func (conn *sqlitePoolConn) BeginTx(ctx context.Context, opts pgx.TxOptions) (Tx, error) {
	return conn.pool.BeginTx(ctx, opts)
}

func (*sqlitePoolConn) Conn() *pgx.Conn   { return nil }
func (*sqlitePoolConn) Hijack() *pgx.Conn { return nil }
func (*sqlitePoolConn) Release()          {}

func (conn *sqlitePoolConn) sqliteQueries() *dbsqlite.Queries { return conn.pool.sqliteQueries() }

func sqliteQueriesForDBTX(db *sqlite.DB, dbtx DBTX) *dbsqlite.Queries {
	if notifying, ok := dbtx.(*notifyingTx); ok {
		return sqliteQueriesForDBTX(db, notifying.Tx)
	}
	if provider, ok := dbtx.(interface{ sqliteQueries() *dbsqlite.Queries }); ok {
		return provider.sqliteQueries()
	}
	return dbsqlite.New(db)
}

var (
	_ storePool = (*sqlitePool)(nil)
	_ PoolConn  = (*sqlitePoolConn)(nil)
	_ Tx        = (*sqlitePoolTx)(nil)
	_ Querier   = (*sqliteQuerier)(nil)
)

func openSQLiteStore(ctx context.Context, dsn string, encKey []byte, store *Store) (*Store, error) {
	if ctx == nil {
		return nil, errors.New("store: SQLite context is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := strings.TrimSpace(dsn)
	if path == "" {
		return nil, errors.New("store: SQLite path is empty")
	}
	if store.blobs == nil && !store.withoutBlobStore {
		return nil, errors.New("store: no blob backend configured; pass WithBlobStore")
	}
	maxConns := int32(4)
	if cfg := store.poolConfig; cfg != nil {
		if cfg.MaxConns < 2 || cfg.MinConns < 0 || cfg.MinConns > cfg.MaxConns || cfg.MaxConnIdleTime <= 0 {
			return nil, errors.New("store: invalid pool limits")
		}
		maxConns = cfg.MaxConns
	}
	database, err := sqlite.Open(path, encKey, sqlite.Options{})
	if err != nil {
		return nil, fmt.Errorf("open encrypted SQLite database: %w", err)
	}
	pool := &sqlitePool{db: database}
	store.pool = pool
	store.locker = NewInProcessLocker()
	store.notifier = NewInProcessNotifier(0, store.log)
	store.queryForDBTX = func(dbtx DBTX) Querier {
		queries := sqliteQueriesForDBTX(database, dbtx)
		base := newSQLiteQuerier(queries)
		base = newSQLiteMessageWritesQuerier(base, dbtx, queries)
		return newSQLiteDateHistoryQuerier(base, queries)
	}
	store.q = store.queriesForDBTX(pool)
	store.assemblyLimit = max(1, int(maxConns)/assemblyPoolShareDivisor)
	store.assemblyHeadroom = int(maxConns) - store.assemblyLimit
	store.assemblySlots = make(chan struct{}, store.assemblyLimit)
	store.profileAssemblySlots = make(chan struct{}, min(store.assemblyLimit, max(0, store.assemblyHeadroom-1)))
	return store, nil
}
