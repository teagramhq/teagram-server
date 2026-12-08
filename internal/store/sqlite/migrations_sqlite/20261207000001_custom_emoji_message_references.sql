-- source_kind: 0 owner message, 1 channel message, 2 owner poll, 3 channel poll.
-- Store custom-emoji document IDs (entity type 18) for indexed history lookup.
CREATE TABLE _sqlite_custom_emoji_message_references (
    source_kind INTEGER NOT NULL CHECK (source_kind BETWEEN 0 AND 3),
    scope_id INTEGER NOT NULL,
    local_id INTEGER NOT NULL,
    entity_type INTEGER NOT NULL,
    file_id INTEGER NOT NULL CHECK (file_id > 0),
    PRIMARY KEY (source_kind, scope_id, local_id, entity_type, file_id)
) WITHOUT ROWID;

CREATE INDEX _sqlite_custom_emoji_message_references_lookup_idx
    ON _sqlite_custom_emoji_message_references (entity_type, scope_id, file_id, source_kind, local_id);

CREATE TABLE _sqlite_custom_emoji_reference_backfill (
    source_kind INTEGER PRIMARY KEY CHECK (source_kind BETWEEN 0 AND 3),
    last_scope_id INTEGER,
    last_local_id INTEGER,
    high_scope_id INTEGER,
    high_local_id INTEGER,
    complete INTEGER NOT NULL DEFAULT 0 CHECK (complete IN (0, 1))
);

INSERT INTO _sqlite_custom_emoji_reference_backfill (source_kind) VALUES (0), (1), (2), (3);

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
    WHERE json_type(entity.value, '$.type') = 'integer'
      AND json_extract(entity.value, '$.type') = 18
      AND json_type(entity.value, '$.argument') = 'integer'
      AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0;
END;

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
    WHERE json_type(entity.value, '$.type') = 'integer'
      AND json_extract(entity.value, '$.type') = 18
      AND json_type(entity.value, '$.argument') = 'integer'
      AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0;
END;

CREATE TRIGGER messages_custom_emoji_references_after_delete
AFTER DELETE ON messages
BEGIN
    DELETE FROM _sqlite_custom_emoji_message_references
    WHERE source_kind = 0 AND scope_id = OLD.owner_id AND local_id = OLD.local_id;
END;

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
    WHERE json_type(entity.value, '$.type') = 'integer'
      AND json_extract(entity.value, '$.type') = 18
      AND json_type(entity.value, '$.argument') = 'integer'
      AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0;
END;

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
    WHERE json_type(entity.value, '$.type') = 'integer'
      AND json_extract(entity.value, '$.type') = 18
      AND json_type(entity.value, '$.argument') = 'integer'
      AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0;
END;

CREATE TRIGGER channel_messages_custom_emoji_references_after_delete
AFTER DELETE ON channel_messages
BEGIN
    DELETE FROM _sqlite_custom_emoji_message_references
    WHERE source_kind = 1 AND scope_id = OLD.channel_id AND local_id = OLD.local_id;
END;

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
      AND json_type(entity.value, '$.type') = 'integer'
      AND json_extract(entity.value, '$.type') = 18
      AND json_type(entity.value, '$.argument') = 'integer'
      AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0;
END;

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
      AND json_type(entity.value, '$.type') = 'integer'
      AND json_extract(entity.value, '$.type') = 18
      AND json_type(entity.value, '$.argument') = 'integer'
      AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0;
END;

CREATE TRIGGER poll_message_copies_custom_emoji_references_after_delete
AFTER DELETE ON poll_message_copies
BEGIN
    DELETE FROM _sqlite_custom_emoji_message_references
    WHERE source_kind = 2 AND scope_id = OLD.owner_id AND local_id = OLD.local_id;
END;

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
      AND json_type(entity.value, '$.type') = 'integer'
      AND json_extract(entity.value, '$.type') = 18
      AND json_type(entity.value, '$.argument') = 'integer'
      AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0;
END;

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
      AND json_type(entity.value, '$.type') = 'integer'
      AND json_extract(entity.value, '$.type') = 18
      AND json_type(entity.value, '$.argument') = 'integer'
      AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0;
END;

CREATE TRIGGER channel_poll_messages_custom_emoji_references_after_delete
AFTER DELETE ON channel_poll_messages
BEGIN
    DELETE FROM _sqlite_custom_emoji_message_references
    WHERE source_kind = 3 AND scope_id = OLD.channel_id AND local_id = OLD.local_id;
END;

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
      AND json_type(entity.value, '$.type') = 'integer'
      AND json_extract(entity.value, '$.type') = 18
      AND json_type(entity.value, '$.argument') = 'integer'
      AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0;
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
      AND json_type(entity.value, '$.type') = 'integer'
      AND json_extract(entity.value, '$.type') = 18
      AND json_type(entity.value, '$.argument') = 'integer'
      AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0;
END;

