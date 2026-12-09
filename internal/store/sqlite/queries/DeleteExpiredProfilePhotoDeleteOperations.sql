-- name: DeleteExpiredProfilePhotoDeleteOperations :execrows
DELETE FROM profile_delete_operation
WHERE user_id = sqlc.arg(user_id)
  AND created_at < sqlite_now_unix_micros() - 7776000000000;
