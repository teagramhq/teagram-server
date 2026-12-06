-- name: PendingLoginByID :one
SELECT pending_user_id, pending_started_at,
       COALESCE(
           pending_started_at + sqlc.arg(lifetime_micros) > sqlite_now_unix_micros(),
           false
       ) AS active
FROM auth_keys
WHERE id = sqlc.arg(id) AND pending_user_id IS NOT NULL;
