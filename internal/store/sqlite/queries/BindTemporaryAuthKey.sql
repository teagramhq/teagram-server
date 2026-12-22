-- name: BindTemporaryAuthKey :execrows
UPDATE temporary_auth_keys
SET permanent_auth_key_id = sqlc.arg(permanent_auth_key_id),
    expires_at = MIN(expires_at, sqlc.arg(expires_at_unix) * 1000000)
WHERE temporary_auth_keys.id = sqlc.arg(id)
  AND permanent_auth_key_id IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM auth_keys AS permanent
      JOIN users AS owner ON owner.id = permanent.user_id
      WHERE permanent.id = sqlc.arg(permanent_auth_key_id)
        AND owner.deleted_at IS NOT NULL
  )
  AND expires_at > sqlite_now_unix_micros()
  AND sqlc.arg(expires_at_unix) * 1000000 > sqlite_now_unix_micros();
