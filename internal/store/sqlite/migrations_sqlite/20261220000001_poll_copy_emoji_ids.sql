-- Match the text IDs on Postgres poll copies. Keep extraction independent of
-- reference trigger order, including when a description loses its last emoji.
-- Existing empty baseline arrays are backfilled in bounded startup batches;
-- after upgrade, an empty list can be an explicit revocation even when the
-- description still references the document.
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
WHEN NOT sqlite_json_equal(OLD.description_entities, NEW.description_entities)
BEGIN
    UPDATE poll_message_copies
    SET custom_emoji_document_ids = (SELECT ids FROM _sqlite_poll_emoji_ids WHERE poll_id = NEW.id)
    WHERE poll_id = NEW.id;
    UPDATE channel_poll_messages
    SET custom_emoji_document_ids = (SELECT ids FROM _sqlite_poll_emoji_ids WHERE poll_id = NEW.id)
    WHERE poll_id = NEW.id;
END;

-- Keep the per-copy IDs searchable even after the description stops naming
-- them. A copy can retain an explicit grant independently of its description.
CREATE TABLE _sqlite_poll_copy_emoji_document_ids (
    copy_kind INTEGER NOT NULL CHECK (copy_kind IN (2, 3)),
    scope_id INTEGER NOT NULL,
    local_id INTEGER NOT NULL,
    file_id TEXT NOT NULL,
    PRIMARY KEY (copy_kind, scope_id, local_id, file_id)
) WITHOUT ROWID;

CREATE INDEX _sqlite_poll_copy_emoji_document_ids_lookup_idx
    ON _sqlite_poll_copy_emoji_document_ids (copy_kind, scope_id, file_id, local_id);

-- Fill baseline default-empty arrays in bounded, resumable startup batches.
CREATE TABLE _sqlite_poll_copy_emoji_ids_backfill (
    copy_kind INTEGER PRIMARY KEY CHECK (copy_kind IN (2, 3)),
    last_scope_id INTEGER,
    last_local_id INTEGER,
    high_scope_id INTEGER,
    high_local_id INTEGER,
    complete INTEGER NOT NULL DEFAULT 0 CHECK (complete IN (0, 1))
);

INSERT INTO _sqlite_poll_copy_emoji_ids_backfill (copy_kind) VALUES (2), (3);

INSERT OR IGNORE INTO _sqlite_poll_copy_emoji_document_ids
    (copy_kind, scope_id, local_id, file_id)
SELECT 2, copy.owner_id, copy.local_id, CAST(id.value AS TEXT)
FROM poll_message_copies AS copy
JOIN json_each(
    CASE WHEN json_valid(copy.custom_emoji_document_ids) THEN
        CASE WHEN json_type(copy.custom_emoji_document_ids) = 'array'
             THEN copy.custom_emoji_document_ids ELSE '[]' END
    ELSE '[]' END
) AS id
WHERE id.type IN ('text', 'integer');

INSERT OR IGNORE INTO _sqlite_poll_copy_emoji_document_ids
    (copy_kind, scope_id, local_id, file_id)
SELECT 3, copy.channel_id, copy.local_id, CAST(id.value AS TEXT)
FROM channel_poll_messages AS copy
JOIN json_each(
    CASE WHEN json_valid(copy.custom_emoji_document_ids) THEN
        CASE WHEN json_type(copy.custom_emoji_document_ids) = 'array'
             THEN copy.custom_emoji_document_ids ELSE '[]' END
    ELSE '[]' END
) AS id
WHERE id.type IN ('text', 'integer');

CREATE TRIGGER poll_message_copies_emoji_document_ids_after_insert
AFTER INSERT ON poll_message_copies
BEGIN
    INSERT OR IGNORE INTO _sqlite_poll_copy_emoji_document_ids
        (copy_kind, scope_id, local_id, file_id)
    SELECT 2, NEW.owner_id, NEW.local_id, CAST(id.value AS TEXT)
    FROM json_each(
        CASE WHEN json_valid(NEW.custom_emoji_document_ids) THEN
            CASE WHEN json_type(NEW.custom_emoji_document_ids) = 'array'
                 THEN NEW.custom_emoji_document_ids ELSE '[]' END
        ELSE '[]' END
    ) AS id
    WHERE id.type IN ('text', 'integer');
END;

CREATE TRIGGER poll_message_copies_emoji_document_ids_after_update
AFTER UPDATE OF owner_id, local_id, custom_emoji_document_ids ON poll_message_copies
BEGIN
    DELETE FROM _sqlite_poll_copy_emoji_document_ids
    WHERE copy_kind = 2 AND scope_id = OLD.owner_id AND local_id = OLD.local_id;
    INSERT OR IGNORE INTO _sqlite_poll_copy_emoji_document_ids
        (copy_kind, scope_id, local_id, file_id)
    SELECT 2, NEW.owner_id, NEW.local_id, CAST(id.value AS TEXT)
    FROM json_each(
        CASE WHEN json_valid(NEW.custom_emoji_document_ids) THEN
            CASE WHEN json_type(NEW.custom_emoji_document_ids) = 'array'
                 THEN NEW.custom_emoji_document_ids ELSE '[]' END
        ELSE '[]' END
    ) AS id
    WHERE id.type IN ('text', 'integer');
END;

CREATE TRIGGER poll_message_copies_emoji_document_ids_after_delete
AFTER DELETE ON poll_message_copies
BEGIN
    DELETE FROM _sqlite_poll_copy_emoji_document_ids
    WHERE copy_kind = 2 AND scope_id = OLD.owner_id AND local_id = OLD.local_id;
END;

CREATE TRIGGER channel_poll_messages_emoji_document_ids_after_insert
AFTER INSERT ON channel_poll_messages
BEGIN
    INSERT OR IGNORE INTO _sqlite_poll_copy_emoji_document_ids
        (copy_kind, scope_id, local_id, file_id)
    SELECT 3, NEW.channel_id, NEW.local_id, CAST(id.value AS TEXT)
    FROM json_each(
        CASE WHEN json_valid(NEW.custom_emoji_document_ids) THEN
            CASE WHEN json_type(NEW.custom_emoji_document_ids) = 'array'
                 THEN NEW.custom_emoji_document_ids ELSE '[]' END
        ELSE '[]' END
    ) AS id
    WHERE id.type IN ('text', 'integer');
END;

CREATE TRIGGER channel_poll_messages_emoji_document_ids_after_update
AFTER UPDATE OF channel_id, local_id, custom_emoji_document_ids ON channel_poll_messages
BEGIN
    DELETE FROM _sqlite_poll_copy_emoji_document_ids
    WHERE copy_kind = 3 AND scope_id = OLD.channel_id AND local_id = OLD.local_id;
    INSERT OR IGNORE INTO _sqlite_poll_copy_emoji_document_ids
        (copy_kind, scope_id, local_id, file_id)
    SELECT 3, NEW.channel_id, NEW.local_id, CAST(id.value AS TEXT)
    FROM json_each(
        CASE WHEN json_valid(NEW.custom_emoji_document_ids) THEN
            CASE WHEN json_type(NEW.custom_emoji_document_ids) = 'array'
                 THEN NEW.custom_emoji_document_ids ELSE '[]' END
        ELSE '[]' END
    ) AS id
    WHERE id.type IN ('text', 'integer');
END;

CREATE TRIGGER channel_poll_messages_emoji_document_ids_after_delete
AFTER DELETE ON channel_poll_messages
BEGIN
    DELETE FROM _sqlite_poll_copy_emoji_document_ids
    WHERE copy_kind = 3 AND scope_id = OLD.channel_id AND local_id = OLD.local_id;
END;
