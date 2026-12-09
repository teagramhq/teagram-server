-- name: ClearExpiredPendingUser :execrows
UPDATE auth_keys
SET pending_user_id = NULL, pending_started_at = NULL
WHERE id = sqlc.arg(id)
  AND pending_user_id = sqlc.arg(user_id)
  AND pending_started_at IS sqlc.narg(started_at)
  AND (
      pending_started_at IS NULL
      OR pending_started_at + sqlc.arg(lifetime_micros) <= sqlite_now_unix_micros()
  );
