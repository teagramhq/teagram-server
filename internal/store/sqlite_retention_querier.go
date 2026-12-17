package store

import (
	"context"
	_ "embed"
	"errors"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

//go:embed sqlite/queries/SweepExpiredAuthorizationBatch.sql
var sqliteSweepExpiredAuthorizationBatchSQL string

type sqliteRetentionQuerier struct {
	Querier

	db            *sqlite.DB
	dbtx          DBTX
	queries       *dbsqlite.Queries
	inTransaction bool
	dbtxIsTx      bool
}

func newSQLiteRetentionQuerier(base Querier, database *sqlite.DB, dbtx DBTX, queries *dbsqlite.Queries) Querier {
	return &sqliteRetentionQuerier{
		Querier:       base,
		db:            database,
		dbtx:          dbtx,
		queries:       queries,
		inTransaction: sqliteDBTXInTransaction(dbtx),
		dbtxIsTx:      sqliteDBTXIsTransaction(dbtx),
	}
}

func sqliteDBTXIsTransaction(dbtx DBTX) bool {
	if notifying, ok := dbtx.(*notifyingTx); ok {
		return sqliteDBTXIsTransaction(notifying.Tx)
	}
	if tx, ok := dbtx.(*sqlitePoolTx); ok {
		return tx != nil && tx.tx != nil
	}
	_, ok := dbtx.(interface{ IsSQLiteWriteTransaction() bool })
	return ok
}

func sqliteDBTXInTransaction(dbtx DBTX) bool {
	if notifying, ok := dbtx.(*notifyingTx); ok {
		return sqliteDBTXInTransaction(notifying.Tx)
	}
	if tx, ok := dbtx.(*sqlitePoolTx); ok {
		return tx != nil && tx.tx != nil && tx.tx.IsSQLiteWriteTransaction()
	}
	if transaction, ok := dbtx.(interface{ IsSQLiteWriteTransaction() bool }); ok {
		return transaction.IsSQLiteWriteTransaction()
	}
	return false
}

func (q *sqliteRetentionQuerier) SQLiteFileIDCeiling(ctx context.Context) (int64, error) {
	reader, ok := q.Querier.(interface {
		SQLiteFileIDCeiling(context.Context) (int64, error)
	})
	if !ok {
		return 0, errors.New("SQLite retention adapter cannot read the file id ceiling")
	}
	return reader.SQLiteFileIDCeiling(ctx)
}

func (q *sqliteRetentionQuerier) withWriteTx(
	ctx context.Context,
	fn func(context.Context, DBTX, *dbsqlite.Queries) error,
) error {
	if q.inTransaction {
		return fn(ctx, q.dbtx, q.queries)
	}
	if q.dbtxIsTx {
		return errors.New("SQLite retention write query cannot run in a read-only transaction")
	}
	return q.db.WithWriteTx(ctx, func(writeCtx context.Context, tx *sqlite.Tx) error {
		return fn(writeCtx, newSQLitePoolTx(tx), dbsqlite.New(tx))
	})
}

func sqliteTransactionClockArgument(dbtx DBTX, at *int64) (any, error) {
	if at != nil {
		if *at == 0 {
			return nil, errors.New("SQLite retention query requires a nonzero transaction start clock")
		}
		return *at, nil
	}
	if notifying, ok := dbtx.(*notifyingTx); ok {
		return sqliteTransactionClockArgument(notifying.Tx, nil)
	}
	if tx, ok := dbtx.(*sqlitePoolTx); ok {
		if tx == nil || tx.transactionStartedAtMicros == 0 {
			return nil, errors.New("SQLite retention query requires a nonzero transaction start clock")
		}
		return tx.transactionStartedAtMicros, nil
	}
	return nil, errors.New("SQLite retention query requires a transaction start clock")
}

func (q *sqliteRetentionQuerier) InsertSavedGIF(ctx context.Context, arg db.InsertSavedGIFParams) (int64, error) {
	return q.insertSavedGIFAt(ctx, arg, nil)
}

func (q *sqliteRetentionQuerier) insertSavedGIFAt(ctx context.Context, arg db.InsertSavedGIFParams, at *int64) (int64, error) {
	var changed int64
	err := q.withWriteTx(ctx, func(ctx context.Context, dbtx DBTX, queries *dbsqlite.Queries) error {
		transactionClock, err := sqliteTransactionClockArgument(dbtx, nil)
		if err != nil {
			return err
		}
		transactionMicros, ok := transactionClock.(int64)
		if !ok {
			return errors.New("SQLite retention query requires a transaction start clock")
		}
		arg.TestStatementAtUnixMicros = at
		arg.TestTransactionAtUnixMicros = &transactionMicros
		sqliteArg, err := sqliteConvert[dbsqlite.InsertSavedGIFParams](arg)
		if err != nil {
			return err
		}
		changed, err = queries.InsertSavedGIF(ctx, sqliteArg)
		if err != nil {
			return err
		}
		return nil
	})
	return changed, normalizeSQLiteQueryError(err)
}

func (q *sqliteRetentionQuerier) InsertMessageDeleteNoChangeReceipt(
	ctx context.Context,
	arg db.InsertMessageDeleteNoChangeReceiptParams,
) (db.MessageDeleteReceipt, error) {
	if arg.RetainUntil.Valid && arg.RetainUntil.InfinityModifier == pgtype.Infinity {
		return db.MessageDeleteReceipt{}, errors.New("SQLite cannot store positive-infinite message delete receipt retention")
	}
	return q.insertMessageDeleteNoChangeReceiptAt(ctx, arg, nil)
}

func (q *sqliteRetentionQuerier) insertMessageDeleteNoChangeReceiptAt(
	ctx context.Context,
	arg db.InsertMessageDeleteNoChangeReceiptParams,
	at *int64,
) (db.MessageDeleteReceipt, error) {
	var result db.MessageDeleteReceipt
	err := q.withWriteTx(ctx, func(ctx context.Context, _ DBTX, queries *dbsqlite.Queries) error {
		arg.TestStatementAtUnixMicros = at
		sqliteArg, err := sqliteConvert[dbsqlite.InsertMessageDeleteNoChangeReceiptParams](arg)
		if err != nil {
			return err
		}
		stored, err := queries.InsertMessageDeleteNoChangeReceipt(ctx, sqliteArg)
		if err != nil {
			return err
		}
		converted, err := sqliteConvert[db.MessageDeleteReceipt](stored)
		if err != nil {
			return err
		}
		result = converted
		return nil
	})
	return result, normalizeSQLiteQueryError(err)
}

func (q *sqliteRetentionQuerier) SweepExpiredAuthorizationBatch(
	ctx context.Context,
	arg db.SweepExpiredAuthorizationBatchParams,
) ([]db.SweepExpiredAuthorizationBatchRow, error) {
	return q.sweepExpiredAuthorizationBatchAt(ctx, arg, nil)
}

func (q *sqliteRetentionQuerier) sweepExpiredAuthorizationBatchAt(
	ctx context.Context,
	arg db.SweepExpiredAuthorizationBatchParams,
	at *int64,
) ([]db.SweepExpiredAuthorizationBatchRow, error) {
	var result []db.SweepExpiredAuthorizationBatchRow
	err := q.withWriteTx(ctx, func(ctx context.Context, dbtx DBTX, queries *dbsqlite.Queries) error {
		clock, err := sqliteTransactionClockArgument(dbtx, at)
		if err != nil {
			return err
		}
		transactionMicros, ok := clock.(int64)
		if !ok {
			return errors.New("SQLite retention query requires a transaction start clock")
		}
		stored, err := queries.SweepExpiredAuthorizationBatch(ctx, dbsqlite.SweepExpiredAuthorizationBatchParams{
			Batch: arg.Batch, TestTransactionAtUnixMicros: &transactionMicros,
		})
		if err != nil {
			return err
		}
		result, err = sqliteConvert[[]db.SweepExpiredAuthorizationBatchRow](stored)
		return err
	})
	return result, normalizeSQLiteQueryError(err)
}

func (q *sqliteRetentionQuerier) SweepNeverBoundAuthKeyBatch(
	ctx context.Context,
	arg db.SweepNeverBoundAuthKeyBatchParams,
) (int64, error) {
	return q.sweepNeverBoundAuthKeyBatchAt(ctx, arg, nil)
}

func (q *sqliteRetentionQuerier) sweepNeverBoundAuthKeyBatchAt(
	ctx context.Context,
	arg db.SweepNeverBoundAuthKeyBatchParams,
	at *int64,
) (int64, error) {
	var changed int64
	err := q.withWriteTx(ctx, func(ctx context.Context, _ DBTX, queries *dbsqlite.Queries) error {
		arg.TestClockUnixMicros = at
		sqliteArg, err := sqliteConvert[dbsqlite.SweepNeverBoundAuthKeyBatchParams](arg)
		if err != nil {
			return err
		}
		changed, err = queries.SweepNeverBoundAuthKeyBatch(ctx, sqliteArg)
		if err != nil {
			return err
		}
		return nil
	})
	return changed, normalizeSQLiteQueryError(err)
}

func (q *sqliteRetentionQuerier) ConfirmErasureFlushPosition(
	ctx context.Context,
	arg db.ConfirmErasureFlushPositionParams,
) (int64, error) {
	return q.confirmErasureFlushPositionAt(ctx, arg, nil)
}

func (q *sqliteRetentionQuerier) confirmErasureFlushPositionAt(
	ctx context.Context,
	arg db.ConfirmErasureFlushPositionParams,
	at *int64,
) (int64, error) {
	var confirmed int64
	err := q.withWriteTx(ctx, func(ctx context.Context, dbtx DBTX, queries *dbsqlite.Queries) error {
		clock, err := sqliteTransactionClockArgument(dbtx, at)
		if err != nil {
			return err
		}
		transactionMicros, ok := clock.(int64)
		if !ok {
			return errors.New("SQLite retention query requires a transaction start clock")
		}
		count, err := queries.ConfirmErasureFlushPosition(ctx, dbsqlite.ConfirmErasureFlushPositionParams{
			Epoch:                       arg.Epoch,
			StreamID:                    arg.StreamID,
			Seq:                         arg.Seq,
			Generation:                  arg.Generation,
			Checksum:                    arg.Checksum,
			ArrivalSeq:                  arg.ArrivalSeq,
			ProofKind:                   arg.ProofKind,
			OperationKey:                arg.OperationKey,
			TestTransactionAtUnixMicros: &transactionMicros,
		})
		if err != nil {
			return err
		}
		confirmed = count
		return nil
	})
	return confirmed, normalizeSQLiteQueryError(err)
}

func (q *sqliteRetentionQuerier) ExtendMessageDeleteReceiptRetention(
	ctx context.Context,
	arg db.ExtendMessageDeleteReceiptRetentionParams,
) (db.ExtendMessageDeleteReceiptRetentionRow, error) {
	var result db.ExtendMessageDeleteReceiptRetentionRow
	err := q.withWriteTx(ctx, func(ctx context.Context, _ DBTX, queries *dbsqlite.Queries) error {
		stored, err := queries.ExtendMessageDeleteReceiptRetention(ctx, dbsqlite.ExtendMessageDeleteReceiptRetentionParams{
			InventoryOutcome: arg.InventoryOutcome,
			InventoryDays:    arg.InventoryDays,
			OwnerID:          arg.OwnerID,
			AuthKeyID:        arg.AuthKeyID,
			SessionID:        arg.SessionID,
			MsgID:            arg.MsgID,
		})
		if err != nil {
			return err
		}
		result, err = sqliteConvert[db.ExtendMessageDeleteReceiptRetentionRow](stored)
		return err
	})
	return result, normalizeSQLiteQueryError(err)
}

var _ Querier = (*sqliteRetentionQuerier)(nil)
