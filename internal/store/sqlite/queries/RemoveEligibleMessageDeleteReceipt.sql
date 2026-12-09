-- name: RemoveEligibleMessageDeleteReceipt :execrows
DELETE FROM message_delete_receipts
WHERE owner_id = sqlc.arg(owner_id)
  AND auth_key_id = sqlc.arg(auth_key_id)
  AND session_id = sqlc.arg(session_id)
  AND msg_id = sqlc.arg(msg_id)
  AND CASE
      WHEN state IN ('confirmed', 'local_no_change')
           AND sqlc.arg(inventory_outcome) = 'known'
      THEN COALESCE(
               sqlc.narg(test_clock_unix_nano),
               sqlite_now_unix_micros() * 1000
           ) > max(
               retain_until * 1000,
               (COALESCE(confirmed_at, local_completed_at)
                   + max(97, sqlc.arg(inventory_days)) * 86400000000) * 1000
           )
      ELSE false
  END;
