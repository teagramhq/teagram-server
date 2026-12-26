-- The media kind of each message that carries a file, as PostgreSQL migration
-- 20261227000001 stores it: 1 photo, 2 document, 4 video, 8 GIF,
-- 16 round video, 32 voice, 64 music. NULL means the row carries no file.

ALTER TABLE messages ADD COLUMN media_kinds INTEGER;
ALTER TABLE channel_messages ADD COLUMN media_kinds INTEGER;

CREATE VIEW _sqlite_file_media_kinds AS
SELECT f.id AS file_id,
       (CASE WHEN f.media_kind = 'photo' THEN 1 ELSE 0 END
        + CASE WHEN f.media_kind = 'document' THEN 2 ELSE 0 END
        + CASE WHEN sqlite_text_array_contains(f.subtype_rights, 'send_videos') THEN 4 ELSE 0 END
        + CASE WHEN sqlite_text_array_contains(f.subtype_rights, 'send_gifs') THEN 8 ELSE 0 END
        + CASE WHEN sqlite_text_array_contains(f.subtype_rights, 'send_roundvideos') THEN 16 ELSE 0 END
        + CASE WHEN sqlite_text_array_contains(f.subtype_rights, 'send_voices') THEN 32 ELSE 0 END
        + CASE WHEN sqlite_text_array_contains(f.subtype_rights, 'send_audios') THEN 64 ELSE 0 END
       ) AS media_kinds
FROM files AS f
WHERE f.stored = true;

CREATE TRIGGER messages_media_kinds_after_insert
AFTER INSERT ON messages
WHEN NEW.file_id <> 0
BEGIN
    UPDATE messages
    SET media_kinds = coalesce((SELECT media_kinds FROM _sqlite_file_media_kinds WHERE file_id = NEW.file_id), 0)
    WHERE owner_id = NEW.owner_id AND local_id = NEW.local_id;
END;

CREATE TRIGGER messages_media_kinds_after_update
AFTER UPDATE OF file_id ON messages
WHEN OLD.file_id IS NOT NEW.file_id
BEGIN
    UPDATE messages
    SET media_kinds = CASE WHEN NEW.file_id <> 0 THEN
        coalesce((SELECT media_kinds FROM _sqlite_file_media_kinds WHERE file_id = NEW.file_id), 0)
    END
    WHERE owner_id = NEW.owner_id AND local_id = NEW.local_id;
END;

CREATE TRIGGER channel_messages_media_kinds_after_insert
AFTER INSERT ON channel_messages
WHEN NEW.file_id IS NOT NULL
BEGIN
    UPDATE channel_messages
    SET media_kinds = coalesce((SELECT media_kinds FROM _sqlite_file_media_kinds WHERE file_id = NEW.file_id), 0)
    WHERE channel_id = NEW.channel_id AND local_id = NEW.local_id;
END;

CREATE TRIGGER channel_messages_media_kinds_after_update
AFTER UPDATE OF file_id ON channel_messages
WHEN OLD.file_id IS NOT NEW.file_id
BEGIN
    UPDATE channel_messages
    SET media_kinds = CASE WHEN NEW.file_id IS NOT NULL THEN
        coalesce((SELECT media_kinds FROM _sqlite_file_media_kinds WHERE file_id = NEW.file_id), 0)
    END
    WHERE channel_id = NEW.channel_id AND local_id = NEW.local_id;
END;
