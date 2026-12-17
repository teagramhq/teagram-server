-- name: InsertMessageDeleteNoChangeReceipt :one
WITH clock AS MATERIALIZED (
    SELECT COALESCE(sqlc.narg(test_statement_at_unix_micros), sqlite_now_unix_micros()) AS at
)
INSERT INTO message_delete_receipts (
    owner_id, auth_key_id, session_id, msg_id, method, id_space, revoke, target_ids,
    pts, pts_count, receipt_key, state, local_completed_at, retain_until
)
SELECT ?1, ?2, ?3, ?4,
       ?5, ?6, ?7, ?8,
       ?9, ?10, ?11, 'local_no_change',
       clock.at,
       sqlite_greatest(clock.at + 8380800000000, ?12)
FROM clock
WHERE ?12 IS NULL
   OR ?12 NOT IN (-9223372036854775808, 9223372036854775807)
RETURNING *;
