-- name: SweepExpiredTemporaryAuthKeyBatch :execrows
DELETE FROM temporary_auth_keys
WHERE id IN (
    SELECT id
    FROM temporary_auth_keys
    WHERE expires_at <= sqlite_now_unix_micros()
    ORDER BY expires_at, id
    LIMIT sqlc.arg(batch)
);
