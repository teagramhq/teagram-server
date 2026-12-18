-- name: SweepNeverBoundAuthKeyBatch :execrows
WITH clock AS MATERIALIZED (
    SELECT COALESCE(sqlc.narg(test_clock_unix_micros), sqlite_now_unix_micros()) AS at
), candidates AS MATERIALIZED (
    SELECT auth_key.id
    FROM auth_keys AS auth_key INDEXED BY auth_keys_never_bound_sweep_idx
    CROSS JOIN clock
    WHERE auth_key.user_id IS NULL
      AND auth_key.ever_bound_at IS NULL
      AND (
          auth_key.last_seen_at < clock.at - ?1
          OR auth_key.created_at < clock.at - ?2
      )
      AND NOT (
          auth_key.pending_user_id IS NOT NULL
          AND auth_key.pending_started_at IS NOT NULL
          AND auth_key.pending_started_at + ?3 > clock.at
      )
    ORDER BY auth_key.last_seen_at, auth_key.id
    LIMIT max(0, sqlc.arg(batch))
)
DELETE FROM auth_keys AS auth_key
WHERE auth_key.id IN (SELECT id FROM candidates)
  AND auth_key.user_id IS NULL
  AND auth_key.ever_bound_at IS NULL;
