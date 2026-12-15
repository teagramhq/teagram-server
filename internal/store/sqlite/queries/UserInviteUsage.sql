-- name: UserInviteUsage :one
WITH current_clock AS (SELECT sqlite_now_unix_micros() AS now),
usage AS (
    SELECT count(*) AS weekly_count,
           min(invite.issued_at) AS oldest_issued_at
    FROM current_clock
    CROSS JOIN registration_invites AS invite
    WHERE invite.inviter_user_id = sqlc.arg(inviter_user_id)
      AND invite.issued_at > current_clock.now - 604800000000
)
SELECT usage.weekly_count, usage.oldest_issued_at, current_clock.now AS now
FROM usage CROSS JOIN current_clock;
