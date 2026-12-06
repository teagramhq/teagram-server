-- name: ChannelHistoryPageAroundUnexpired :many
WITH member AS (
    SELECT participant.available_min_id
    FROM channel_participants participant
    JOIN channels channel
      ON channel.id = participant.channel_id AND channel.deleted_at IS NULL
    WHERE participant.channel_id = sqlc.arg(channel_id)
      AND participant.user_id = sqlc.arg(owner_id)
      AND (participant.banned_until IS NULL OR participant.banned_until <= sqlite_now_unix_micros())
), visible AS (
    SELECT cm.local_id
    FROM channel_messages cm
    JOIN member ON cm.local_id > member.available_min_id
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.deleted = false
      AND (
          (cm.ttl_period = 0 AND cm.expires_at IS NULL)
          OR (cm.action_type <> 0 AND cm.ttl_period <> 0 AND cm.expires_at IS NULL)
          OR (cm.action_type = 0 AND cm.expires_at IS NOT NULL AND cm.expires_at > sqlite_now_unix_micros())
      )
), page_offset AS (
    SELECT max(0, (SELECT count(*) FROM visible WHERE local_id >= sqlc.arg(offset_id)) + sqlc.arg(add_offset)) AS skip
), page_ids AS (
    SELECT local_id
    FROM visible
    WHERE sqlc.arg(offset_id) >= 0
    ORDER BY local_id DESC
    LIMIT sqlc.arg(lim) OFFSET (SELECT skip FROM page_offset)
)
SELECT cm.channel_id, cm.local_id, cm.from_id, cm.date, cm.message, cm.edit_date, cm.deleted,
       cm.random_id, cm.grouped_id, cm.file_id, cm.sticker_document_id, cm.reply_to_msg_id,
       cm.action_type, cm.ttl_period, cm.post_author, cm.entities
FROM page_ids
JOIN channel_messages cm ON cm.channel_id = sqlc.arg(channel_id) AND cm.local_id = page_ids.local_id
WHERE (sqlc.arg(max_id) <= 0 OR cm.local_id < sqlc.arg(max_id))
  AND (sqlc.arg(min_id) <= 0 OR cm.local_id > sqlc.arg(min_id))
ORDER BY cm.local_id DESC;
