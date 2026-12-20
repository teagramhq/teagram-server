-- Match the text IDs on Postgres poll copies. Keep extraction independent of
-- reference trigger order, including when a description loses its last emoji.
CREATE VIEW _sqlite_poll_emoji_ids AS
SELECT p.id AS poll_id, (
    SELECT json_group_array(CAST(json_extract(entity.value, '$.argument') AS TEXT))
    FROM json_each(
        CASE WHEN json_valid(p.description_entities) THEN
            CASE WHEN json_type(p.description_entities, '$.entities') = 'array'
                 THEN json_extract(p.description_entities, '$.entities') ELSE '[]' END
        ELSE '[]' END
    ) AS entity
    WHERE CASE WHEN entity.type = 'object' THEN
        json_type(entity.value, '$.type') = 'integer'
        AND json_extract(entity.value, '$.type') = 18
        AND json_type(entity.value, '$.argument') = 'integer'
    END
) AS ids
FROM polls AS p;

CREATE TRIGGER poll_message_copies_emoji_ids_after_insert
AFTER INSERT ON poll_message_copies
BEGIN
    UPDATE poll_message_copies
    SET custom_emoji_document_ids = (SELECT ids FROM _sqlite_poll_emoji_ids WHERE poll_id = NEW.poll_id)
    WHERE owner_id = NEW.owner_id AND local_id = NEW.local_id;
END;

CREATE TRIGGER channel_poll_messages_emoji_ids_after_insert
AFTER INSERT ON channel_poll_messages
BEGIN
    UPDATE channel_poll_messages
    SET custom_emoji_document_ids = (SELECT ids FROM _sqlite_poll_emoji_ids WHERE poll_id = NEW.poll_id)
    WHERE channel_id = NEW.channel_id AND local_id = NEW.local_id;
END;

CREATE TRIGGER polls_emoji_ids_after_description_update
AFTER UPDATE OF description_entities ON polls
WHEN OLD.description_entities IS NOT NEW.description_entities
BEGIN
    UPDATE poll_message_copies
    SET custom_emoji_document_ids = (SELECT ids FROM _sqlite_poll_emoji_ids WHERE poll_id = NEW.id)
    WHERE poll_id = NEW.id;
    UPDATE channel_poll_messages
    SET custom_emoji_document_ids = (SELECT ids FROM _sqlite_poll_emoji_ids WHERE poll_id = NEW.id)
    WHERE poll_id = NEW.id;
END;

-- Replay only the two poll sources in the opener's resumable batches.
UPDATE _sqlite_custom_emoji_reference_backfill
SET last_scope_id = NULL, last_local_id = NULL, high_scope_id = NULL, high_local_id = NULL, complete = 0
WHERE source_kind IN (2, 3);
