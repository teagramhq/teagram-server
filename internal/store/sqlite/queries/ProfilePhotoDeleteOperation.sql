-- name: ProfilePhotoDeleteOperation :one
SELECT 1
FROM profile_delete_operation
WHERE user_id = sqlc.arg(user_id)
  AND auth_key_id = sqlc.arg(auth_key_id)
  AND session_id = sqlc.arg(session_id)
  AND msg_id = sqlc.arg(msg_id)
  AND created_at >= sqlite_now_unix_micros() - 7776000000000;
