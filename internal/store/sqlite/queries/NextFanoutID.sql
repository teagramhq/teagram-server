-- name: NextFanoutID :one
INSERT INTO _sqlite_allocator_sequences (name, value)
VALUES ('message_fanout_seq', 1)
ON CONFLICT (name) DO UPDATE SET value = value + 1
RETURNING value AS fanout_id;
