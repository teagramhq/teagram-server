-- name: SetPendingUser :one
UPDATE auth_keys
SET user_id = NULL, pending_user_id = sqlc.arg(user_id), pending_started_at = sqlite_now_unix_micros(),
    device_model = NULL, platform = NULL, system_version = NULL,
    api_id = NULL, app_version = NULL, ip = NULL
WHERE id = sqlc.arg(id)
RETURNING pending_started_at,
       max(0, pending_started_at + sqlc.arg(lifetime_micros)
           - sqlite_now_unix_micros()) AS pending_remaining_micros;
