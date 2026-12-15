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

CREATE TRIGGER update_channel_post_marker
AFTER UPDATE OF last_post_at ON channel_participants
BEGIN
    INSERT INTO channel_post_markers (channel_id, user_id, last_post_at)
    VALUES (NEW.channel_id, NEW.user_id, NEW.last_post_at)
    ON CONFLICT (channel_id, user_id) DO UPDATE
    SET last_post_at = excluded.last_post_at;
END;
