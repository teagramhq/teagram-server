-- name: UserStickerSetsInReadableChannelMessagesForReport :many
WITH requested_messages AS (
    SELECT CAST(value AS INTEGER) AS local_id
    FROM json_each(sqlc.arg(message_ids))
), visible_messages AS (
    SELECT post.*
    FROM channel_messages post
    JOIN requested_messages requested ON requested.local_id = post.local_id
    JOIN channel_participants participant
      ON participant.channel_id = post.channel_id
     AND participant.user_id = sqlc.arg(reporter_id)
    JOIN users reporter
      ON reporter.id = participant.user_id
     AND reporter.deleted_at IS NULL
    JOIN channels channel ON channel.id = post.channel_id AND channel.deleted_at IS NULL
    WHERE post.channel_id = sqlc.arg(peer_id)
      AND post.deleted = false
      AND (post.expires_at IS NULL OR post.expires_at > sqlite_now_unix_micros())
      AND post.local_id > participant.available_min_id
      AND (participant.banned_until IS NULL OR participant.banned_until <= sqlite_now_unix_micros())
), referenced_sets AS (
    SELECT m.local_id, item.set_id
    FROM visible_messages m
    JOIN user_created_sticker_set_items item ON item.file_id = m.sticker_document_id
    UNION
    SELECT m.local_id, item.set_id
    FROM visible_messages m
    JOIN json_each(
        CASE WHEN json_type(m.entities, '$.entities') = 'array'
             THEN json_extract(m.entities, '$.entities') ELSE '[]' END
    ) AS entity
    JOIN user_created_sticker_set_items item
      ON item.file_id = CASE WHEN entity.type = 'object'
                             THEN CAST(json_extract(entity.value, '$.argument') AS INTEGER) END
    WHERE CASE WHEN entity.type = 'object' THEN
               json_type(entity.value, '$.type') = 'integer'
               AND json_extract(entity.value, '$.type') = 18
               AND json_type(entity.value, '$.argument') = 'integer'
          END
)
SELECT DISTINCT m.local_id, s.id AS set_id
FROM visible_messages m
LEFT JOIN referenced_sets referenced ON referenced.local_id = m.local_id
LEFT JOIN user_created_sticker_sets s ON s.id = referenced.set_id AND s.is_live = true
ORDER BY s.id IS NULL, s.id;
