CREATE TABLE _sqlite_allocator_sequences (
    name TEXT PRIMARY KEY NOT NULL,
    value INTEGER NOT NULL CHECK (typeof(value) = 'integer' AND value >= 0)
);

INSERT INTO _sqlite_allocator_sequences (name, value)
SELECT 'message_fanout_seq', COALESCE(MAX(fanout_id), 0)
FROM messages;

INSERT INTO _sqlite_allocator_sequences (name, value)
SELECT 'secret_chats_id_seq', COALESCE(MAX(id), 0)
FROM secret_chats;
