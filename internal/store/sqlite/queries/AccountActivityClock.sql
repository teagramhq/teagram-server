-- name: AccountActivityClock :one
SELECT last_activity_at,
       sqlite_now_unix_micros() AS database_now
FROM users
WHERE id = sqlc.arg(user_id);
