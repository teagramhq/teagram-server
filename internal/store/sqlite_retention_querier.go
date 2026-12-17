package store

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

//go:embed sqlite/queries/InsertSavedGIF.sql
var sqliteInsertSavedGIFSQL string

//go:embed sqlite/queries/InsertMessageDeleteNoChangeReceipt.sql
var sqliteInsertMessageDeleteNoChangeReceiptSQL string

//go:embed sqlite/queries/SweepExpiredAuthorizationBatch.sql
var sqliteSweepExpiredAuthorizationBatchSQL string

//go:embed sqlite/queries/SweepNeverBoundAuthKeyBatch.sql
var sqliteSweepNeverBoundAuthKeyBatchSQL string

//go:embed sqlite/queries_only/ConfirmErasureFlushReceipt.sql
var sqliteConfirmErasureFlushReceiptSQL string

//go:embed sqlite/queries_only/ApplyMessageDeleteReceiptRetention.sql
var sqliteApplyMessageDeleteReceiptRetentionSQL string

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

func sqliteClockArgument(at *int64) any {
	if at == nil {
		return nil
	}
	return *at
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
	err := q.withWriteTx(ctx, func(ctx context.Context, dbtx DBTX, _ *dbsqlite.Queries) error {
		transactionClock, err := sqliteTransactionClockArgument(dbtx, nil)
		if err != nil {
			return err
		}
		result, err := dbtx.Exec(ctx, sqliteInsertSavedGIFSQL,
			arg.OwnerID, arg.ID, arg.AccessHash, sqliteClockArgument(at), transactionClock,
		)
		if err != nil {
			return err
		}
		changed = result.RowsAffected()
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
		row := queries.QueryRowContext(ctx, sqliteInsertMessageDeleteNoChangeReceiptSQL,
			arg.OwnerID,
			arg.AuthKeyID,
			arg.SessionID,
			arg.MsgID,
			arg.Method,
			arg.IDSpace,
			arg.Revoke,
			arg.TargetIds,
			arg.Pts,
			arg.PtsCount,
			arg.ReceiptKey,
			arg.RetainUntil,
			sqliteClockArgument(at),
		)
		var stored dbsqlite.MessageDeleteReceipt
		if err := scanSQLiteMessageDeleteReceipt(row, &stored); err != nil {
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

type sqliteRowScanner interface {
	Scan(...any) error
}

func scanSQLiteMessageDeleteReceipt(row sqliteRowScanner, receipt *dbsqlite.MessageDeleteReceipt) error {
	var targetIDs string
	if err := row.Scan(
		&receipt.OwnerID,
		&receipt.AuthKeyID,
		&receipt.SessionID,
		&receipt.MsgID,
		&receipt.Method,
		&receipt.IDSpace,
		&receipt.Revoke,
		&targetIDs,
		&receipt.Pts,
		&receipt.PtsCount,
		&receipt.ReceiptKey,
		&receipt.State,
		&receipt.OperationKey,
		&receipt.Epoch,
		&receipt.StreamID,
		&receipt.Position,
		&receipt.ConfirmedAt,
		&receipt.LocalCompletedAt,
		&receipt.RetainUntil,
	); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(targetIDs), &receipt.TargetIds); err != nil {
		return fmt.Errorf("decode SQLite message delete receipt target IDs: %w", err)
	}
	return nil
}

func (q *sqliteRetentionQuerier) SweepExpiredAuthorizationBatch(
	ctx context.Context,
	batch int32,
) ([]db.SweepExpiredAuthorizationBatchRow, error) {
	return q.sweepExpiredAuthorizationBatchAt(ctx, batch, nil)
}

func (q *sqliteRetentionQuerier) sweepExpiredAuthorizationBatchAt(
	ctx context.Context,
	batch int32,
	at *int64,
) ([]db.SweepExpiredAuthorizationBatchRow, error) {
	var result []db.SweepExpiredAuthorizationBatchRow
	err := q.withWriteTx(ctx, func(ctx context.Context, dbtx DBTX, queries *dbsqlite.Queries) (queryErr error) {
		clock, err := sqliteTransactionClockArgument(dbtx, at)
		if err != nil {
			return err
		}
		rows, err := queries.QueryContext(ctx, sqliteSweepExpiredAuthorizationBatchSQL, batch, clock)
		if err != nil {
			return err
		}
		defer func() {
			if closeErr := rows.Close(); closeErr != nil {
				queryErr = errors.Join(queryErr, closeErr)
			}
		}()
		var stored []dbsqlite.SweepExpiredAuthorizationBatchRow
		for rows.Next() {
			var row dbsqlite.SweepExpiredAuthorizationBatchRow
			if err := rows.Scan(&row.ID, &row.UserID); err != nil {
				return err
			}
			stored = append(stored, row)
		}
		if err := rows.Err(); err != nil {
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
	err := q.withWriteTx(ctx, func(ctx context.Context, dbtx DBTX, _ *dbsqlite.Queries) error {
		result, err := dbtx.Exec(ctx, sqliteSweepNeverBoundAuthKeyBatchSQL,
			arg.IdleWindowMicros,
			arg.MaxAgeMicros,
			arg.PendingLifetimeMicros,
			arg.Batch,
			sqliteClockArgument(at),
		)
		if err != nil {
			return err
		}
		changed = result.RowsAffected()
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
		count, err := queries.ConfirmErasureFlushPosition(ctx, dbsqlite.ConfirmErasureFlushPositionParams{
			Epoch:        arg.Epoch,
			StreamID:     arg.StreamID,
			Seq:          arg.Seq,
			Generation:   arg.Generation,
			Checksum:     arg.Checksum,
			ArrivalSeq:   arg.ArrivalSeq,
			ProofKind:    arg.ProofKind,
			OperationKey: arg.OperationKey,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = dbtx.Exec(ctx, sqliteConfirmErasureFlushReceiptSQL,
			clock, arg.OperationKey, arg.Epoch, arg.StreamID, arg.Seq,
		)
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
	err := q.withWriteTx(ctx, func(ctx context.Context, dbtx DBTX, queries *dbsqlite.Queries) error {
		preview, err := queries.ExtendMessageDeleteReceiptRetention(ctx, dbsqlite.ExtendMessageDeleteReceiptRetentionParams{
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
		if preview.Outcome == "extended" {
			updated, err := dbtx.Exec(ctx, sqliteApplyMessageDeleteReceiptRetentionSQL,
				arg.OwnerID, arg.AuthKeyID, arg.SessionID, arg.MsgID,
				preview.RetainUntil,
			)
			if err != nil {
				return err
			}
			count := updated.RowsAffected()
			if count != 1 {
				return fmt.Errorf("SQLite message delete receipt extension changed %d rows after an extending preview", count)
			}
		}
		result, err = sqliteConvert[db.ExtendMessageDeleteReceiptRetentionRow](preview)
		return err
	})
	return result, normalizeSQLiteQueryError(err)
}

var _ Querier = (*sqliteRetentionQuerier)(nil)
