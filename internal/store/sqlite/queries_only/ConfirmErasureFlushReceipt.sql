WITH clock AS MATERIALIZED (
    SELECT COALESCE(?1, sqlite_now_unix_micros()) AS at
)
UPDATE message_delete_receipts
SET state = 'confirmed',
    confirmed_at = (SELECT at FROM clock),
    retain_until = (SELECT at FROM clock) + 8380800000000
WHERE operation_key = ?2
  AND epoch = ?3
  AND stream_id = ?4
  AND position = ?5
  AND state = 'pending';
