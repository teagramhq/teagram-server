-- name: TouchAccountActivity :execrows
UPDATE users
SET last_activity_at = sqlite_now_unix_micros()
WHERE id = sqlc.arg(user_id)
  AND last_activity_at < sqlite_now_unix_micros() - 3600000000;
