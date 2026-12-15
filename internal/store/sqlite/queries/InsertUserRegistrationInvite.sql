-- name: InsertUserRegistrationInvite :one
INSERT INTO registration_invites (handle, inviter_user_id, secret_digest, issued_at, expires_at)
SELECT
    NULL,
    sqlc.arg(inviter_user_id),
    sqlc.arg(secret_digest),
    issued.at,
    issued.at + sqlc.arg(lifetime_us)
FROM (SELECT sqlite_now_unix_micros() AS at) AS issued
RETURNING id, handle, inviter_user_id, issued_at, expires_at, state, consumed_at, revoked_at;
