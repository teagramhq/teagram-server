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

var errSQLiteRawQueryUnsupported = errors.New("store: raw PostgreSQL query is unavailable in SQLite mode")

type sqlitePool struct {
	db        *sqlite.DB
	closeOnce sync.Once
	closeErr  error
}

func (pool *sqlitePool) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errSQLiteRawQueryUnsupported
}

func (pool *sqlitePool) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errSQLiteRawQueryUnsupported
}

func (pool *sqlitePool) QueryRow(context.Context, string, ...any) pgx.Row {
	return sqliteErrorRow{err: errSQLiteRawQueryUnsupported}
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

type sqlitePoolTx struct{ tx *sqlite.Tx }

func (*sqlitePoolTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errSQLiteRawQueryUnsupported
}

func (*sqlitePoolTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errSQLiteRawQueryUnsupported
}

func (*sqlitePoolTx) QueryRow(context.Context, string, ...any) pgx.Row {
	return sqliteErrorRow{err: errSQLiteRawQueryUnsupported}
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

func (tx *sqlitePoolTx) IsSQLiteWriteTransaction() bool { return tx.tx.IsSQLiteWriteTransaction() }

type sqlitePoolConn struct{ pool *sqlitePool }

func (*sqlitePoolConn) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errSQLiteRawQueryUnsupported
}

func (*sqlitePoolConn) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errSQLiteRawQueryUnsupported
}

func (*sqlitePoolConn) QueryRow(context.Context, string, ...any) pgx.Row {
	return sqliteErrorRow{err: errSQLiteRawQueryUnsupported}
}

func (conn *sqlitePoolConn) Begin(ctx context.Context) (Tx, error) { return conn.pool.Begin(ctx) }

func (conn *sqlitePoolConn) BeginTx(ctx context.Context, opts pgx.TxOptions) (Tx, error) {
	return conn.pool.BeginTx(ctx, opts)
}

func (*sqlitePoolConn) Conn() *pgx.Conn   { return nil }
func (*sqlitePoolConn) Hijack() *pgx.Conn { return nil }
func (*sqlitePoolConn) Release()          {}

func (conn *sqlitePoolConn) sqliteQueries() *dbsqlite.Queries { return conn.pool.sqliteQueries() }

type sqliteErrorRow struct{ err error }

func (row sqliteErrorRow) Scan(...any) error { return row.err }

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
		return newSQLiteDateHistoryQuerier(base, queries)
	}
	store.q = store.queriesForDBTX(pool)
	store.assemblyLimit = max(1, int(maxConns)/assemblyPoolShareDivisor)
	store.assemblyHeadroom = int(maxConns) - store.assemblyLimit
	store.assemblySlots = make(chan struct{}, store.assemblyLimit)
	store.profileAssemblySlots = make(chan struct{}, min(store.assemblyLimit, max(0, store.assemblyHeadroom-1)))
	return store, nil
}
