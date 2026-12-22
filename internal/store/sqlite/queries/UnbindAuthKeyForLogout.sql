-- name: UnbindAuthKeyForLogout :one
SELECT COALESCE(user_id, 0) AS user_id
FROM auth_keys
WHERE id = sqlc.arg(id);
