-- name: InsertRegistrationInvite :one
WITH issued AS (SELECT sqlite_now_unix_micros() AS at)
INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at)
SELECT
    lower(sqlc.arg(handle)),
    sqlc.arg(secret_digest),
    issued.at,
    issued.at + sqlc.arg(lifetime_us)
FROM issued
RETURNING id, handle, inviter_user_id, issued_at, expires_at, state, consumed_at, revoked_at;
