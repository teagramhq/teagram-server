-- Store what kind of file a message carries on the message row, so
-- messages.searchGlobal can find media through an index. The bits are judged as
-- messages.search judges the file: 1 photo, 2 document, 4 video, 8 GIF,
-- 16 round video, 32 voice, 64 music. NULL means the row carries no file.
--
-- A trigger sets the column, so writes by the previous binary get it too. The
-- change only adds: rolling the server back needs no data change.

ALTER TABLE messages ADD COLUMN media_kinds INTEGER;
ALTER TABLE channel_messages ADD COLUMN media_kinds INTEGER;

CREATE FUNCTION public.file_media_kinds(file_id BIGINT)
RETURNS INTEGER
LANGUAGE sql
STABLE
AS $$
    SELECT coalesce((
        SELECT (
            CASE WHEN f.media_kind = 'photo' THEN 1 ELSE 0 END
            + CASE WHEN f.media_kind = 'document' THEN 2 ELSE 0 END
            + CASE WHEN f.subtype_rights @> ARRAY['send_videos']::TEXT[] THEN 4 ELSE 0 END
            + CASE WHEN f.subtype_rights @> ARRAY['send_gifs']::TEXT[] THEN 8 ELSE 0 END
            + CASE WHEN f.subtype_rights @> ARRAY['send_roundvideos']::TEXT[] THEN 16 ELSE 0 END
            + CASE WHEN f.subtype_rights @> ARRAY['send_voices']::TEXT[] THEN 32 ELSE 0 END
            + CASE WHEN f.subtype_rights @> ARRAY['send_audios']::TEXT[] THEN 64 ELSE 0 END
        )
        FROM public.files AS f
        WHERE f.id = $1 AND f.stored
    ), 0);
$$;

CREATE FUNCTION public.set_message_media_kinds()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.file_id IS NULL OR NEW.file_id = 0 THEN
        NEW.media_kinds := NULL;
    ELSE
        NEW.media_kinds := public.file_media_kinds(NEW.file_id);
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER messages_media_kinds_before_insert
BEFORE INSERT ON messages
FOR EACH ROW
WHEN (new.file_id <> 0)
EXECUTE FUNCTION public.set_message_media_kinds();

CREATE TRIGGER messages_media_kinds_before_update
BEFORE UPDATE OF file_id ON messages
FOR EACH ROW
WHEN (old.file_id IS DISTINCT FROM new.file_id)
EXECUTE FUNCTION public.set_message_media_kinds();

CREATE TRIGGER channel_messages_media_kinds_before_insert
BEFORE INSERT ON channel_messages
FOR EACH ROW
WHEN (new.file_id IS NOT NULL)
EXECUTE FUNCTION public.set_message_media_kinds();

CREATE TRIGGER channel_messages_media_kinds_before_update
BEFORE UPDATE OF file_id ON channel_messages
FOR EACH ROW
WHEN (old.file_id IS DISTINCT FROM new.file_id)
EXECUTE FUNCTION public.set_message_media_kinds();
