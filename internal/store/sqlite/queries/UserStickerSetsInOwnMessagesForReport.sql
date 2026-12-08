-- name: UserStickerSetsInOwnMessagesForReport :many
WITH requested_messages AS (
    SELECT CAST(value AS INTEGER) AS local_id
    FROM json_each(sqlc.arg(message_ids))
), visible_messages AS (
    SELECT m.*
    FROM messages m
    JOIN requested_messages requested ON requested.local_id = m.local_id
    WHERE m.owner_id = sqlc.arg(reporter_id)
      AND m.peer_type = sqlc.arg(peer_type)
      AND m.peer_id = sqlc.arg(peer_id)
      AND m.deleted = false
      AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
      AND (
          m.peer_type <> 2
          OR EXISTS (
              SELECT 1 FROM chat_participants cp
              WHERE cp.chat_id = m.peer_id AND cp.user_id = m.owner_id
          )
      )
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
