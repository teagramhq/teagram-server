-- name: PermanentAuthKeyValue :one
SELECT key_value
FROM auth_keys
WHERE id = sqlc.arg(id);
