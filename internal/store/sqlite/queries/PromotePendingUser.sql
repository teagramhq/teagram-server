-- name: PromotePendingUser :execrows
UPDATE auth_keys
SET user_id = sqlc.arg(user_id), ever_bound_at = COALESCE(ever_bound_at, sqlite_now_unix_micros()),
    pending_user_id = NULL, pending_started_at = NULL,
    device_model = sqlc.arg(device_model), platform = sqlc.arg(platform),
    system_version = sqlc.arg(system_version), api_id = sqlc.arg(api_id),
    app_version = sqlc.arg(app_version), ip = sqlc.arg(ip)
WHERE auth_keys.id = sqlc.arg(id)
  AND EXISTS (SELECT 1 FROM users WHERE users.id = sqlc.arg(user_id) AND deleted_at IS NULL)
  AND pending_user_id = sqlc.arg(user_id)
  AND pending_started_at = sqlc.arg(started_at)
  AND pending_started_at IS NOT NULL
  AND pending_started_at + sqlc.arg(lifetime_micros) > sqlite_now_unix_micros();
