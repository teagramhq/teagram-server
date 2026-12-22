-- name: UnbindOtherAuthKeysForOwner :many
SELECT id, user_id
FROM auth_keys
WHERE id <> sqlc.arg(caller_id)
  AND (user_id = sqlc.arg(owner_id) OR pending_user_id = sqlc.arg(owner_id));
