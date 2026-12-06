-- name: DeleteExpiredChatReadReceipts :execrows
WITH expired AS (
    SELECT chat_id, fanout_id, reader_id
    FROM chat_read_receipts
    WHERE sent_at <= sqlite_now_unix_micros() - 604800000000
    ORDER BY sent_at, chat_id, fanout_id, reader_id
    LIMIT sqlc.arg(lim)
)
DELETE FROM chat_read_receipts AS receipt
WHERE EXISTS (
    SELECT 1 FROM expired
    WHERE receipt.chat_id = expired.chat_id
      AND receipt.fanout_id = expired.fanout_id
      AND receipt.reader_id = expired.reader_id
);
