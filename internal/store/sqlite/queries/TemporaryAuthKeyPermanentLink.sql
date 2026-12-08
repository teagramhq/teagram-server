-- name: TemporaryAuthKeyPermanentLink :one
SELECT permanent_auth_key_id
FROM temporary_auth_keys
WHERE id = sqlc.arg(id);
