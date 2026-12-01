package store_test

import (
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/teagramhq/teagram-server/internal/store"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

var (
	_ store.Querier  = (*db.Queries)(nil)
	_ store.Tx       = (pgx.Tx)(nil)
	_ store.DBTX     = (*pgxpool.Pool)(nil)
	_ store.PoolConn = (*pgxpool.Conn)(nil)
)
