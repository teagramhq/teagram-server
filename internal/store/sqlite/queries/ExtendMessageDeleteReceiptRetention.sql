-- name: ExtendMessageDeleteReceiptRetention :one
WITH requested AS MATERIALIZED (
    SELECT stored.state, stored.retain_until,
           sqlc.arg(inventory_outcome) AS inventory_outcome,
           CASE
               WHEN sqlc.arg(inventory_outcome) = 'known'
                    AND stored.state IN ('confirmed', 'local_no_change')
               THEN COALESCE(stored.confirmed_at, stored.local_completed_at)
                    + sqlite_greatest(97, sqlc.arg(inventory_days)) * 86400000000
           END AS requested_until
    FROM message_delete_receipts AS stored
    WHERE stored.owner_id = sqlc.arg(owner_id)
      AND stored.auth_key_id = sqlc.arg(auth_key_id)
      AND stored.session_id = sqlc.arg(session_id)
      AND stored.msg_id = sqlc.arg(msg_id)
)
SELECT CASE
           WHEN requested.inventory_outcome = 'unknown' THEN 'refused_unknown'
           WHEN requested.inventory_outcome = 'conflicting' THEN 'refused_conflicting'
           WHEN requested.state = 'pending' THEN 'pending'
           WHEN requested.requested_until > requested.retain_until THEN 'extended'
           ELSE 'unchanged'
       END AS outcome,
       requested.state,
       CASE
           WHEN requested.requested_until > requested.retain_until THEN requested.requested_until
           ELSE requested.retain_until
       END AS retain_until
FROM requested;
