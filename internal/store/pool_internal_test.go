package store

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

type testStorePool struct {
	DBTX

	tx       Tx
	conn     PoolConn
	beginTx  pgx.TxOptions
	beginErr error
}

func (p *testStorePool) Begin(context.Context) (Tx, error) {
	return p.tx, p.beginErr
}

func (p *testStorePool) BeginTx(_ context.Context, opts pgx.TxOptions) (Tx, error) {
	p.beginTx = opts
	return p.tx, p.beginErr
}

func (p *testStorePool) Acquire(context.Context) (PoolConn, error) {
	return p.conn, p.beginErr
}

func (*testStorePool) Close() {}

func TestStoreOperationsUseStoreOwnedPool(t *testing.T) {
	ctx := context.Background()
	wantTx := &testStoreTx{}
	wantConn := &testStorePoolConn{}
	options := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	pool := &testStorePool{tx: wantTx, conn: wantConn}
	s := &Store{pool: pool}

	gotTx, err := s.begin(ctx)
	wrappedTx, ok := gotTx.(*notifyingTx)
	if err != nil || !ok || wrappedTx.Tx != wantTx {
		t.Fatalf("begin() = (%v, %v), want (%v, nil)", gotTx, err, wantTx)
	}
	gotTx, err = s.beginTx(ctx, options)
	wrappedTx, ok = gotTx.(*notifyingTx)
	if err != nil || !ok || wrappedTx.Tx != wantTx {
		t.Fatalf("beginTx() = (%v, %v), want (%v, nil)", gotTx, err, wantTx)
	}
	if pool.beginTx != options {
		t.Fatalf("beginTx options = %+v, want %+v", pool.beginTx, options)
	}
	gotConn, err := s.acquire(ctx)
	if err != nil || gotConn != wantConn {
		t.Fatalf("acquire() = (%v, %v), want (%v, nil)", gotConn, err, wantConn)
	}
}

type testStoreTx struct{ DBTX }

func (*testStoreTx) Commit(context.Context) error   { return nil }
func (*testStoreTx) Rollback(context.Context) error { return nil }

type testStorePoolConn struct{ DBTX }

func (*testStorePoolConn) Begin(context.Context) (Tx, error) { return &testStoreTx{}, nil }
func (*testStorePoolConn) BeginTx(context.Context, pgx.TxOptions) (Tx, error) {
	return &testStoreTx{}, nil
}
func (*testStorePoolConn) Conn() *pgx.Conn   { return nil }
func (*testStorePoolConn) Hijack() *pgx.Conn { return nil }
func (*testStorePoolConn) Release()          {}
