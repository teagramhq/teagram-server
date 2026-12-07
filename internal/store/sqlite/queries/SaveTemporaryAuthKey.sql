-- name: SaveTemporaryAuthKey :exec
INSERT INTO temporary_auth_keys (id, key_value, created_at, expires_at)
VALUES (
    sqlc.arg(id),
    sqlc.arg(key_value),
    sqlite_now_unix_micros(),
    sqlite_now_unix_micros() + CAST(
        CASE WHEN sqlc.arg(expires_in_seconds) > 86400 THEN 86400 ELSE sqlc.arg(expires_in_seconds) END
        AS INTEGER
    ) * 1000000
)
ON CONFLICT (id) DO UPDATE
SET key_value = excluded.key_value,
    created_at = excluded.created_at,
    expires_at = excluded.expires_at;
