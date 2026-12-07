-- name: UserStickerSetMessageReferencedFileIDs :many
WITH requested AS (
    SELECT DISTINCT CAST(value AS TEXT) AS file_id
    FROM json_each(sqlc.arg(file_ids))
), visible_channels AS (
    SELECT cp.channel_id, cp.available_min_id
    FROM channel_participants cp
    JOIN channels c ON c.id = cp.channel_id
    WHERE cp.user_id = sqlc.arg(owner_id)
      AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros())
      AND c.deleted_at IS NULL
), referenced AS (
    SELECT CAST(json_extract(entity.value, '$.argument') AS TEXT) AS file_id
    FROM messages m
    JOIN json_each(
        CASE
            WHEN json_valid(m.entities) THEN
                CASE WHEN json_type(m.entities, '$.entities') = 'array'
                     THEN json_extract(m.entities, '$.entities') ELSE '[]' END
            ELSE '[]'
        END
    ) AS entity
    WHERE m.owner_id = sqlc.arg(owner_id)
      AND m.deleted = false
      AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
      AND json_type(entity.value, '$.type') = 'integer'
      AND json_extract(entity.value, '$.type') = sqlc.arg(entity_type)
      AND json_type(entity.value, '$.argument') = 'integer'
      AND CAST(json_extract(entity.value, '$.argument') AS TEXT) IN (SELECT file_id FROM requested)

    UNION ALL

    SELECT CAST(json_extract(entity.value, '$.argument') AS TEXT) AS file_id
    FROM channel_messages cm
    JOIN visible_channels vc ON vc.channel_id = cm.channel_id
    JOIN json_each(
        CASE
            WHEN json_valid(cm.entities) THEN
                CASE WHEN json_type(cm.entities, '$.entities') = 'array'
                     THEN json_extract(cm.entities, '$.entities') ELSE '[]' END
            ELSE '[]'
        END
    ) AS entity
    WHERE cm.local_id > vc.available_min_id
      AND cm.deleted = false
      AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
      AND json_type(entity.value, '$.type') = 'integer'
      AND json_extract(entity.value, '$.type') = sqlc.arg(entity_type)
      AND json_type(entity.value, '$.argument') = 'integer'
      AND CAST(json_extract(entity.value, '$.argument') AS TEXT) IN (SELECT file_id FROM requested)

    UNION ALL

    SELECT CAST(json_extract(document.value, '$.argument') AS TEXT) AS file_id
    FROM poll_message_copies copy
    JOIN messages m ON m.owner_id = copy.owner_id AND m.local_id = copy.local_id
    JOIN polls p ON p.id = copy.poll_id
    JOIN json_each(
        CASE
            WHEN json_valid(p.description_entities) THEN
                CASE WHEN json_type(p.description_entities, '$.entities') = 'array'
                     THEN json_extract(p.description_entities, '$.entities') ELSE '[]' END
            ELSE '[]'
        END
    ) AS document
    WHERE copy.owner_id = sqlc.arg(owner_id)
      AND m.deleted = false
      AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
      AND json_type(document.value, '$.type') = 'integer'
      AND json_extract(document.value, '$.type') = sqlc.arg(entity_type)
      AND json_type(document.value, '$.argument') = 'integer'
      AND CAST(json_extract(document.value, '$.argument') AS TEXT) IN (SELECT file_id FROM requested)

    UNION ALL

    SELECT CAST(json_extract(document.value, '$.argument') AS TEXT) AS file_id
    FROM visible_channels vc
    JOIN channel_poll_messages copy ON copy.channel_id = vc.channel_id
    JOIN channel_messages cm
      ON cm.channel_id = copy.channel_id AND cm.local_id = copy.local_id
    JOIN polls p ON p.id = copy.poll_id
    JOIN json_each(
        CASE
            WHEN json_valid(p.description_entities) THEN
                CASE WHEN json_type(p.description_entities, '$.entities') = 'array'
                     THEN json_extract(p.description_entities, '$.entities') ELSE '[]' END
            ELSE '[]'
        END
    ) AS document
    WHERE cm.local_id > vc.available_min_id
      AND cm.deleted = false
      AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
      AND json_type(document.value, '$.type') = 'integer'
      AND json_extract(document.value, '$.type') = sqlc.arg(entity_type)
      AND json_type(document.value, '$.argument') = 'integer'
      AND CAST(json_extract(document.value, '$.argument') AS TEXT) IN (SELECT file_id FROM requested)
)
SELECT DISTINCT CAST(requested.file_id AS INTEGER)
FROM requested
JOIN referenced USING (file_id);
