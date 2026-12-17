package dbsqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const applyMessageDeleteReceiptRetention = `
UPDATE message_delete_receipts
SET retain_until = ?5
WHERE owner_id = ?1
  AND auth_key_id = ?2
  AND session_id = ?3
  AND msg_id = ?4
  AND state IN ('confirmed', 'local_no_change')
  AND ?5 > retain_until;
`

const confirmMessageDeleteReceiptRetention = `
WITH clock AS MATERIALIZED (
    SELECT COALESCE(?1, sqlite_now_unix_micros()) AS at
)
UPDATE message_delete_receipts AS receipt
SET state = 'confirmed',
    confirmed_at = clock.at,
    retain_until = clock.at + 8380800000000
FROM clock
WHERE receipt.operation_key = ?2
  AND receipt.epoch = ?3
  AND receipt.stream_id = ?4
  AND receipt.position = ?5
  AND receipt.state = 'pending';
`

// ExtendMessageDeleteReceiptRetention completes the preview and deadline write
// in the caller's writer transaction.
func (q *Queries) ExtendMessageDeleteReceiptRetention(
	ctx context.Context,
	arg ExtendMessageDeleteReceiptRetentionParams,
) (ExtendMessageDeleteReceiptRetentionRow, error) {
	result, err := q.PreviewMessageDeleteReceiptRetention(ctx, arg)
	if err != nil || result.Outcome != "extended" {
		return result, err
	}
	updated, err := q.db.ExecContext(ctx, applyMessageDeleteReceiptRetention,
		arg.OwnerID, arg.AuthKeyID, arg.SessionID, arg.MsgID, result.RetainUntil,
	)
	if err != nil {
		return ExtendMessageDeleteReceiptRetentionRow{}, err
	}
	count, err := updated.RowsAffected()
	if err != nil {
		return ExtendMessageDeleteReceiptRetentionRow{}, err
	}
	if count != 1 {
		return ExtendMessageDeleteReceiptRetentionRow{}, fmt.Errorf(
			"SQLite message delete receipt extension changed %d rows after an extending preview", count,
		)
	}
	return result, nil
}

// ConfirmErasureFlushPosition couples the inserted confirmation to the
// pending receipt before returning from the caller's writer transaction.
func (q *Queries) ConfirmErasureFlushPosition(
	ctx context.Context,
	arg ConfirmErasureFlushPositionParams,
) (int64, error) {
	count, err := q.InsertErasureFlushConfirmation(ctx, arg)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil || count == 0 {
		return count, err
	}
	_, err = q.db.ExecContext(ctx, confirmMessageDeleteReceiptRetention,
		arg.TestTransactionAtUnixMicros,
		arg.OperationKey,
		arg.Epoch,
		arg.StreamID,
		arg.Seq,
	)
	return count, err
}
