-- name: RevokeUserRegistrationInvite :execrows
WITH current_clock AS (SELECT sqlite_now_unix_micros() AS now)
UPDATE registration_invites
SET state = 'revoked', revoked_at = (SELECT now FROM current_clock)
WHERE id = sqlc.arg(id)
  AND inviter_user_id = sqlc.arg(inviter_user_id)
  AND state = 'issued'
  AND expires_at > (SELECT now FROM current_clock);
