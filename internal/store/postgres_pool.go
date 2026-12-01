package store

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type postgresPool struct {
	pool *pgxpool.Pool
}

func (p postgresPool) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return p.pool.Exec(ctx, sql, args...)
}

func (p postgresPool) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return p.pool.Query(ctx, sql, args...)
}

func (p postgresPool) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return p.pool.QueryRow(ctx, sql, args...)
}

func (p postgresPool) Begin(ctx context.Context) (Tx, error) {
	return p.pool.Begin(ctx)
}

func (p postgresPool) BeginTx(ctx context.Context, opts pgx.TxOptions) (Tx, error) {
	return p.pool.BeginTx(ctx, opts)
}

func (p postgresPool) Acquire(ctx context.Context) (PoolConn, error) {
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	return postgresPoolConn{conn: conn}, nil
}

func (p postgresPool) Close() {
	p.pool.Close()
}

type postgresPoolConn struct {
	conn *pgxpool.Conn
}

func (c postgresPoolConn) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return c.conn.Exec(ctx, sql, args...)
}

func (c postgresPoolConn) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return c.conn.Query(ctx, sql, args...)
}

func (c postgresPoolConn) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return c.conn.QueryRow(ctx, sql, args...)
}

func (c postgresPoolConn) Begin(ctx context.Context) (Tx, error) {
	return c.conn.Begin(ctx)
}

func (c postgresPoolConn) BeginTx(ctx context.Context, opts pgx.TxOptions) (Tx, error) {
	return c.conn.BeginTx(ctx, opts)
}

func (c postgresPoolConn) Conn() *pgx.Conn {
	return c.conn.Conn()
}

func (c postgresPoolConn) Hijack() *pgx.Conn {
	return c.conn.Hijack()
}

func (c postgresPoolConn) Release() {
	c.conn.Release()
}

var (
	_ storePool = postgresPool{}
	_ PoolConn  = postgresPoolConn{}
)
