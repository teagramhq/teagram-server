-- name: RegistrationInviteBySecretDigestForUpdate :one
WITH current_clock AS (SELECT sqlite_now_unix_micros() AS now),
operator_handle AS (
    SELECT EXISTS (
        SELECT 1
        FROM registration_invites candidate
        CROSS JOIN current_clock
        WHERE candidate.handle = lower(sqlc.arg(handle))
          AND candidate.state = 'issued'
          AND candidate.expires_at > current_clock.now
          AND candidate.inviter_user_id IS NULL
    ) AS reserved
),
locked AS (
    SELECT id, handle, secret_digest, inviter_user_id, issued_at, expires_at,
           state, consumed_at, revoked_at, consumed_by_user_id
    FROM registration_invites invite
    WHERE invite.secret_digest = sqlc.arg(secret_digest)
)
SELECT locked.id, locked.handle, locked.secret_digest, locked.inviter_user_id,
       locked.issued_at, locked.expires_at, locked.state, locked.consumed_at,
       locked.revoked_at, locked.consumed_by_user_id,
       1 AS found,
       COALESCE(locked.state = 'issued' AND locked.expires_at > current_clock.now, 0) AS live,
       operator_handle.reserved AS operator_handle_reserved
FROM locked
CROSS JOIN operator_handle
CROSS JOIN current_clock
UNION ALL
SELECT 0,
       NULL,
       zeroblob(64),
       NULL,
       NULL,
       NULL,
       'expired',
       NULL,
       NULL,
       NULL,
       0,
       0,
       operator_handle.reserved
FROM operator_handle
CROSS JOIN current_clock
WHERE NOT EXISTS (SELECT 1 FROM locked);
