-- name: BindTemporaryAuthKey :execrows
UPDATE temporary_auth_keys
SET permanent_auth_key_id = sqlc.arg(permanent_auth_key_id),
    expires_at = MIN(expires_at, sqlc.arg(expires_at_unix) * 1000000)
WHERE id = sqlc.arg(id)
  AND permanent_auth_key_id IS NULL
  AND expires_at > sqlite_now_unix_micros()
  AND sqlc.arg(expires_at_unix) * 1000000 > sqlite_now_unix_micros();
