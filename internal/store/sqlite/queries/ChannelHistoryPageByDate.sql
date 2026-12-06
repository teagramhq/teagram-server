-- name: ChannelHistoryPageByDate :many
WITH member AS (
    SELECT participant.channel_id, participant.available_min_id
    FROM channel_participants participant
    JOIN channels channel
      ON channel.id = participant.channel_id AND channel.deleted_at IS NULL
    WHERE participant.channel_id = sqlc.arg(channel_id)
      AND participant.user_id = sqlc.arg(owner_id)
      AND (participant.banned_until IS NULL OR participant.banned_until <= sqlite_now_unix_micros())
), visible AS (
    SELECT cm.channel_id, cm.local_id, cm.from_id, cm.date, cm.message, cm.edit_date, cm.deleted,
           cm.random_id, cm.grouped_id, cm.file_id, cm.sticker_document_id, cm.reply_to_msg_id,
           cm.action_type, cm.ttl_period, cm.post_author, cm.entities
    FROM channel_messages cm
    JOIN member ON cm.channel_id = member.channel_id AND cm.local_id > member.available_min_id
    WHERE cm.deleted = false
      AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
      AND (
          cm.expires_at IS NULL
          OR (cm.ttl_period = 86400 AND cm.date > sqlite_now_unix_micros() - 86400000000)
          OR (cm.ttl_period = 604800 AND cm.date > sqlite_now_unix_micros() - 604800000000)
          OR (cm.ttl_period = 2592000 AND cm.date > sqlite_now_unix_micros() - 2592000000000)
      )
), floor_anchor AS (
    SELECT cm.date
    FROM channel_messages cm
    JOIN member ON member.channel_id = cm.channel_id
    WHERE cm.local_id > member.available_min_id
    ORDER BY cm.local_id
    LIMIT 1
), date_anchor AS (
    SELECT local_id, date
    FROM visible
    WHERE date >= max(sqlc.arg(offset_date) * 1000000, COALESCE((SELECT date FROM floor_anchor), sqlc.arg(offset_date) * 1000000))
    ORDER BY date, local_id
    LIMIT 1
), history_tail AS (
    SELECT local_id, date
    FROM visible
    ORDER BY local_id DESC
    LIMIT 1
), cursor AS (
    SELECT COALESCE((SELECT local_id FROM date_anchor), (SELECT local_id + 1 FROM history_tail)) AS local_id
), page_start AS (
    SELECT CASE
        WHEN sqlc.arg(add_offset) < 0 THEN COALESCE(
            (SELECT local_id FROM visible
             WHERE local_id >= (SELECT local_id FROM cursor)
             ORDER BY local_id
             LIMIT 1 OFFSET max(0, -sqlc.arg(add_offset) - 1)),
            (SELECT local_id FROM history_tail)
        )
        ELSE (
            SELECT local_id FROM visible
            WHERE local_id < (SELECT local_id FROM cursor)
               OR (local_id = (SELECT local_id FROM cursor) AND ttl_period <> 0)
            ORDER BY local_id DESC
            LIMIT 1 OFFSET max(0, sqlc.arg(add_offset))
        )
    END AS local_id
), page AS (
    SELECT visible.*
    FROM visible
    CROSS JOIN page_start
    WHERE visible.local_id <= page_start.local_id
    ORDER BY visible.local_id DESC
    LIMIT sqlc.arg(lim)
)
SELECT channel_id, local_id, from_id, date, message, edit_date, deleted,
       random_id, grouped_id, file_id, sticker_document_id, reply_to_msg_id,
       action_type, ttl_period, post_author, entities
FROM page
WHERE (sqlc.arg(max_id) <= 0 OR local_id < sqlc.arg(max_id))
  AND (sqlc.arg(min_id) <= 0 OR local_id > sqlc.arg(min_id))
ORDER BY local_id DESC;
