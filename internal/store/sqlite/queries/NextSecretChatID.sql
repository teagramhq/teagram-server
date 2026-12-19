-- name: NextSecretChatID :one
INSERT INTO _sqlite_allocator_sequences (name, value)
VALUES ('secret_chats_id_seq', 1)
ON CONFLICT (name) DO UPDATE SET value = value + 1
RETURNING value;
