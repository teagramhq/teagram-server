-- Guard custom-emoji reference extraction by entity object type. A string
-- entry in a valid entities array failed the write, while PostgreSQL skips
-- non-object entries. Recreates the reference triggers with the same bodies,
-- adding only the object guard.

DROP TRIGGER IF EXISTS messages_custom_emoji_references_after_insert;
CREATE TRIGGER messages_custom_emoji_references_after_insert
AFTER INSERT ON messages
BEGIN
    INSERT OR IGNORE INTO _sqlite_custom_emoji_message_references
        (source_kind, scope_id, local_id, entity_type, file_id)
    SELECT 0, NEW.owner_id, NEW.local_id,
           CAST(json_extract(entity.value, '$.type') AS INTEGER),
           CAST(json_extract(entity.value, '$.argument') AS INTEGER)
    FROM json_each(
        CASE
            WHEN json_valid(NEW.entities) THEN
                CASE WHEN json_type(NEW.entities, '$.entities') = 'array'
                     THEN json_extract(NEW.entities, '$.entities') ELSE '[]' END
            ELSE '[]'
        END
    ) AS entity
    WHERE CASE WHEN entity.type = 'object' THEN
        json_type(entity.value, '$.type') = 'integer'
        AND json_extract(entity.value, '$.type') = 18
        AND json_type(entity.value, '$.argument') = 'integer'
        AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0
    END;
END;

DROP TRIGGER IF EXISTS messages_custom_emoji_references_after_update;
CREATE TRIGGER messages_custom_emoji_references_after_update
AFTER UPDATE OF owner_id, local_id, entities ON messages
BEGIN
    DELETE FROM _sqlite_custom_emoji_message_references
    WHERE source_kind = 0 AND scope_id = OLD.owner_id AND local_id = OLD.local_id;
    INSERT OR IGNORE INTO _sqlite_custom_emoji_message_references
        (source_kind, scope_id, local_id, entity_type, file_id)
    SELECT 0, NEW.owner_id, NEW.local_id,
           CAST(json_extract(entity.value, '$.type') AS INTEGER),
           CAST(json_extract(entity.value, '$.argument') AS INTEGER)
    FROM json_each(
        CASE
            WHEN json_valid(NEW.entities) THEN
                CASE WHEN json_type(NEW.entities, '$.entities') = 'array'
                     THEN json_extract(NEW.entities, '$.entities') ELSE '[]' END
            ELSE '[]'
        END
    ) AS entity
    WHERE CASE WHEN entity.type = 'object' THEN
        json_type(entity.value, '$.type') = 'integer'
        AND json_extract(entity.value, '$.type') = 18
        AND json_type(entity.value, '$.argument') = 'integer'
        AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0
    END;
END;

DROP TRIGGER IF EXISTS channel_messages_custom_emoji_references_after_insert;
CREATE TRIGGER channel_messages_custom_emoji_references_after_insert
AFTER INSERT ON channel_messages
BEGIN
    INSERT OR IGNORE INTO _sqlite_custom_emoji_message_references
        (source_kind, scope_id, local_id, entity_type, file_id)
    SELECT 1, NEW.channel_id, NEW.local_id,
           CAST(json_extract(entity.value, '$.type') AS INTEGER),
           CAST(json_extract(entity.value, '$.argument') AS INTEGER)
    FROM json_each(
        CASE
            WHEN json_valid(NEW.entities) THEN
                CASE WHEN json_type(NEW.entities, '$.entities') = 'array'
                     THEN json_extract(NEW.entities, '$.entities') ELSE '[]' END
            ELSE '[]'
        END
    ) AS entity
    WHERE CASE WHEN entity.type = 'object' THEN
        json_type(entity.value, '$.type') = 'integer'
        AND json_extract(entity.value, '$.type') = 18
        AND json_type(entity.value, '$.argument') = 'integer'
        AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0
    END;
END;

DROP TRIGGER IF EXISTS channel_messages_custom_emoji_references_after_update;
CREATE TRIGGER channel_messages_custom_emoji_references_after_update
AFTER UPDATE OF channel_id, local_id, entities ON channel_messages
BEGIN
    DELETE FROM _sqlite_custom_emoji_message_references
    WHERE source_kind = 1 AND scope_id = OLD.channel_id AND local_id = OLD.local_id;
    INSERT OR IGNORE INTO _sqlite_custom_emoji_message_references
        (source_kind, scope_id, local_id, entity_type, file_id)
    SELECT 1, NEW.channel_id, NEW.local_id,
           CAST(json_extract(entity.value, '$.type') AS INTEGER),
           CAST(json_extract(entity.value, '$.argument') AS INTEGER)
    FROM json_each(
        CASE
            WHEN json_valid(NEW.entities) THEN
                CASE WHEN json_type(NEW.entities, '$.entities') = 'array'
                     THEN json_extract(NEW.entities, '$.entities') ELSE '[]' END
            ELSE '[]'
        END
    ) AS entity
    WHERE CASE WHEN entity.type = 'object' THEN
        json_type(entity.value, '$.type') = 'integer'
        AND json_extract(entity.value, '$.type') = 18
        AND json_type(entity.value, '$.argument') = 'integer'
        AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0
    END;
END;

DROP TRIGGER IF EXISTS poll_message_copies_custom_emoji_references_after_insert;
CREATE TRIGGER poll_message_copies_custom_emoji_references_after_insert
AFTER INSERT ON poll_message_copies
BEGIN
    INSERT OR IGNORE INTO _sqlite_custom_emoji_message_references
        (source_kind, scope_id, local_id, entity_type, file_id)
    SELECT 2, NEW.owner_id, NEW.local_id,
           CAST(json_extract(entity.value, '$.type') AS INTEGER),
           CAST(json_extract(entity.value, '$.argument') AS INTEGER)
    FROM polls p
    JOIN json_each(
        CASE
            WHEN json_valid(p.description_entities) THEN
                CASE WHEN json_type(p.description_entities, '$.entities') = 'array'
                     THEN json_extract(p.description_entities, '$.entities') ELSE '[]' END
            ELSE '[]'
        END
    ) AS entity
    WHERE p.id = NEW.poll_id
      AND CASE WHEN entity.type = 'object' THEN
        json_type(entity.value, '$.type') = 'integer'
        AND json_extract(entity.value, '$.type') = 18
        AND json_type(entity.value, '$.argument') = 'integer'
        AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0
    END;
END;

DROP TRIGGER IF EXISTS poll_message_copies_custom_emoji_references_after_update;
CREATE TRIGGER poll_message_copies_custom_emoji_references_after_update
AFTER UPDATE OF owner_id, local_id, poll_id ON poll_message_copies
BEGIN
    DELETE FROM _sqlite_custom_emoji_message_references
    WHERE source_kind = 2 AND scope_id = OLD.owner_id AND local_id = OLD.local_id;
    INSERT OR IGNORE INTO _sqlite_custom_emoji_message_references
        (source_kind, scope_id, local_id, entity_type, file_id)
    SELECT 2, NEW.owner_id, NEW.local_id,
           CAST(json_extract(entity.value, '$.type') AS INTEGER),
           CAST(json_extract(entity.value, '$.argument') AS INTEGER)
    FROM polls p
    JOIN json_each(
        CASE
            WHEN json_valid(p.description_entities) THEN
                CASE WHEN json_type(p.description_entities, '$.entities') = 'array'
                     THEN json_extract(p.description_entities, '$.entities') ELSE '[]' END
            ELSE '[]'
        END
    ) AS entity
    WHERE p.id = NEW.poll_id
      AND CASE WHEN entity.type = 'object' THEN
        json_type(entity.value, '$.type') = 'integer'
        AND json_extract(entity.value, '$.type') = 18
        AND json_type(entity.value, '$.argument') = 'integer'
        AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0
    END;
END;

DROP TRIGGER IF EXISTS channel_poll_messages_custom_emoji_references_after_insert;
CREATE TRIGGER channel_poll_messages_custom_emoji_references_after_insert
AFTER INSERT ON channel_poll_messages
BEGIN
    INSERT OR IGNORE INTO _sqlite_custom_emoji_message_references
        (source_kind, scope_id, local_id, entity_type, file_id)
    SELECT 3, NEW.channel_id, NEW.local_id,
           CAST(json_extract(entity.value, '$.type') AS INTEGER),
           CAST(json_extract(entity.value, '$.argument') AS INTEGER)
    FROM polls p
    JOIN json_each(
        CASE
            WHEN json_valid(p.description_entities) THEN
                CASE WHEN json_type(p.description_entities, '$.entities') = 'array'
                     THEN json_extract(p.description_entities, '$.entities') ELSE '[]' END
            ELSE '[]'
        END
    ) AS entity
    WHERE p.id = NEW.poll_id
      AND CASE WHEN entity.type = 'object' THEN
        json_type(entity.value, '$.type') = 'integer'
        AND json_extract(entity.value, '$.type') = 18
        AND json_type(entity.value, '$.argument') = 'integer'
        AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0
    END;
END;

DROP TRIGGER IF EXISTS channel_poll_messages_custom_emoji_references_after_update;
CREATE TRIGGER channel_poll_messages_custom_emoji_references_after_update
AFTER UPDATE OF channel_id, local_id, poll_id ON channel_poll_messages
BEGIN
    DELETE FROM _sqlite_custom_emoji_message_references
    WHERE source_kind = 3 AND scope_id = OLD.channel_id AND local_id = OLD.local_id;
    INSERT OR IGNORE INTO _sqlite_custom_emoji_message_references
        (source_kind, scope_id, local_id, entity_type, file_id)
    SELECT 3, NEW.channel_id, NEW.local_id,
           CAST(json_extract(entity.value, '$.type') AS INTEGER),
           CAST(json_extract(entity.value, '$.argument') AS INTEGER)
    FROM polls p
    JOIN json_each(
        CASE
            WHEN json_valid(p.description_entities) THEN
                CASE WHEN json_type(p.description_entities, '$.entities') = 'array'
                     THEN json_extract(p.description_entities, '$.entities') ELSE '[]' END
            ELSE '[]'
        END
    ) AS entity
    WHERE p.id = NEW.poll_id
      AND CASE WHEN entity.type = 'object' THEN
        json_type(entity.value, '$.type') = 'integer'
        AND json_extract(entity.value, '$.type') = 18
        AND json_type(entity.value, '$.argument') = 'integer'
        AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0
    END;
END;

DROP TRIGGER IF EXISTS polls_custom_emoji_references_after_description_update;
CREATE TRIGGER polls_custom_emoji_references_after_description_update
AFTER UPDATE OF description_entities ON polls
BEGIN
    DELETE FROM _sqlite_custom_emoji_message_references
    WHERE (source_kind = 2 AND EXISTS (
               SELECT 1 FROM poll_message_copies copy
               WHERE copy.poll_id = NEW.id
                 AND copy.owner_id = _sqlite_custom_emoji_message_references.scope_id
                 AND copy.local_id = _sqlite_custom_emoji_message_references.local_id
           ))
       OR (source_kind = 3 AND EXISTS (
               SELECT 1 FROM channel_poll_messages copy
               WHERE copy.poll_id = NEW.id
                 AND copy.channel_id = _sqlite_custom_emoji_message_references.scope_id
                 AND copy.local_id = _sqlite_custom_emoji_message_references.local_id
           ));
    INSERT OR IGNORE INTO _sqlite_custom_emoji_message_references
        (source_kind, scope_id, local_id, entity_type, file_id)
    SELECT 2, copy.owner_id, copy.local_id,
           CAST(json_extract(entity.value, '$.type') AS INTEGER),
           CAST(json_extract(entity.value, '$.argument') AS INTEGER)
    FROM poll_message_copies copy
    JOIN json_each(
        CASE
            WHEN json_valid(NEW.description_entities) THEN
                CASE WHEN json_type(NEW.description_entities, '$.entities') = 'array'
                     THEN json_extract(NEW.description_entities, '$.entities') ELSE '[]' END
            ELSE '[]'
        END
    ) AS entity
    WHERE copy.poll_id = NEW.id
      AND CASE WHEN entity.type = 'object' THEN
        json_type(entity.value, '$.type') = 'integer'
        AND json_extract(entity.value, '$.type') = 18
        AND json_type(entity.value, '$.argument') = 'integer'
        AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0
    END;
    INSERT OR IGNORE INTO _sqlite_custom_emoji_message_references
        (source_kind, scope_id, local_id, entity_type, file_id)
    SELECT 3, copy.channel_id, copy.local_id,
           CAST(json_extract(entity.value, '$.type') AS INTEGER),
           CAST(json_extract(entity.value, '$.argument') AS INTEGER)
    FROM channel_poll_messages copy
    JOIN json_each(
        CASE
            WHEN json_valid(NEW.description_entities) THEN
                CASE WHEN json_type(NEW.description_entities, '$.entities') = 'array'
                     THEN json_extract(NEW.description_entities, '$.entities') ELSE '[]' END
            ELSE '[]'
        END
    ) AS entity
    WHERE copy.poll_id = NEW.id
      AND CASE WHEN entity.type = 'object' THEN
        json_type(entity.value, '$.type') = 'integer'
        AND json_extract(entity.value, '$.type') = 18
        AND json_type(entity.value, '$.argument') = 'integer'
        AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0
    END;
END;
