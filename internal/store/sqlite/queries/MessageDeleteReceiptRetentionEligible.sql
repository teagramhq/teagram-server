-- name: MessageDeleteReceiptRetentionEligible :one
WITH receipt AS (
    SELECT stored.state, stored.confirmed_at, stored.local_completed_at, stored.retain_until,
           COALESCE(
               sqlc.narg(test_clock_unix_nano),
               sqlite_now_unix_micros() * 1000
           ) AS database_now_unix_nano
    FROM message_delete_receipts AS stored
    WHERE stored.owner_id = sqlc.arg(owner_id)
      AND stored.auth_key_id = sqlc.arg(auth_key_id)
      AND stored.session_id = sqlc.arg(session_id)
      AND stored.msg_id = sqlc.arg(msg_id)
)
SELECT CASE
    WHEN receipt.state IN ('confirmed', 'local_no_change')
         AND sqlc.arg(inventory_outcome) = 'known'
    THEN receipt.database_now_unix_nano > receipt.retain_until * 1000
         AND receipt.database_now_unix_nano > (
             COALESCE(receipt.confirmed_at, receipt.local_completed_at)
             + max(97, sqlc.arg(inventory_days)) * 86400000000
         ) * 1000
    ELSE false
END AS eligible
FROM receipt;
