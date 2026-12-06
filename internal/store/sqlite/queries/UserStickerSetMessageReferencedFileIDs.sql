-- name: UserStickerSetMessageReferencedFileIDs :many
WITH requested AS (
    SELECT DISTINCT CAST(value AS TEXT) AS file_id
    FROM json_each(sqlc.arg(file_ids))
), visible_channels AS (
    SELECT participant.channel_id, participant.available_min_id
    FROM channel_participants participant
    JOIN channels channel ON channel.id = participant.channel_id
    WHERE participant.user_id = sqlc.arg(owner_id)
      AND (participant.banned_until IS NULL OR participant.banned_until <= sqlite_now_unix_micros())
      AND channel.deleted_at IS NULL
), visible_user_emoji AS (
    SELECT DISTINCT requested.file_id
    FROM messages m
    JOIN json_each(
        CASE WHEN json_type(m.entities, '$.entities') = 'array'
             THEN json_extract(m.entities, '$.entities') ELSE '[]' END
    ) AS entity
    JOIN requested ON requested.file_id = CAST(json_extract(entity.value, '$.argument') AS TEXT)
    WHERE m.owner_id = sqlc.arg(owner_id)
      AND m.deleted = false
      AND m.entities IS NOT NULL
      AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
      AND json_type(entity.value, '$.type') = 'integer'
      AND json_extract(entity.value, '$.type') = sqlc.arg(entity_type)
      AND json_extract(entity.value, '$.type') = 18
      AND json_type(entity.value, '$.argument') = 'integer'
), visible_channel_emoji AS (
    SELECT DISTINCT requested.file_id
    FROM visible_channels visible
    JOIN channel_messages cm ON cm.channel_id = visible.channel_id
    JOIN json_each(
        CASE WHEN json_type(cm.entities, '$.entities') = 'array'
             THEN json_extract(cm.entities, '$.entities') ELSE '[]' END
    ) AS entity
    JOIN requested ON requested.file_id = CAST(json_extract(entity.value, '$.argument') AS TEXT)
    WHERE cm.deleted = false
      AND cm.local_id > visible.available_min_id
      AND cm.entities IS NOT NULL
      AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
      AND json_type(entity.value, '$.type') = 'integer'
      AND json_extract(entity.value, '$.type') = sqlc.arg(entity_type)
      AND json_extract(entity.value, '$.type') = 18
      AND json_type(entity.value, '$.argument') = 'integer'
), visible_user_poll_emoji AS (
    SELECT DISTINCT requested.file_id
    FROM poll_message_copies copy
    JOIN messages m ON m.owner_id = copy.owner_id AND m.local_id = copy.local_id
    JOIN json_each(
        CASE WHEN json_type(copy.custom_emoji_document_ids) = 'array'
             THEN copy.custom_emoji_document_ids ELSE '[]' END
    ) AS document
    JOIN requested ON requested.file_id = CAST(document.value AS TEXT)
    WHERE copy.owner_id = sqlc.arg(owner_id)
      AND m.deleted = false
      AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
), visible_channel_poll_emoji AS (
    SELECT DISTINCT requested.file_id
    FROM visible_channels visible
    JOIN channel_poll_messages copy ON copy.channel_id = visible.channel_id
    JOIN channel_messages cm ON cm.channel_id = copy.channel_id AND cm.local_id = copy.local_id
    JOIN json_each(
        CASE WHEN json_type(copy.custom_emoji_document_ids) = 'array'
             THEN copy.custom_emoji_document_ids ELSE '[]' END
    ) AS document
    JOIN requested ON requested.file_id = CAST(document.value AS TEXT)
    WHERE cm.local_id > visible.available_min_id
      AND cm.deleted = false
      AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
)
SELECT CAST(file_id AS INTEGER) AS file_id FROM visible_user_emoji
UNION
SELECT CAST(file_id AS INTEGER) FROM visible_channel_emoji
UNION
SELECT CAST(file_id AS INTEGER) FROM visible_user_poll_emoji
UNION
SELECT CAST(file_id AS INTEGER) FROM visible_channel_poll_emoji
ORDER BY file_id;
