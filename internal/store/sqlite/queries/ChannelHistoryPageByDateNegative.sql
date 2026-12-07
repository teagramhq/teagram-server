-- name: ChannelHistoryPageByDateNegative :many
WITH member AS MATERIALIZED (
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
           cm.action_type, cm.ttl_period, cm.expires_at, cm.post_author, cm.entities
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
), floor_anchor AS MATERIALIZED (
    SELECT cm.date
    FROM channel_messages cm
    JOIN member ON member.channel_id = cm.channel_id
    WHERE cm.local_id > member.available_min_id
    ORDER BY cm.local_id
    LIMIT 1
), date_anchor AS MATERIALIZED (
    SELECT local_id, date
    FROM visible
    WHERE date >= max(sqlc.arg(offset_date) * 1000000, COALESCE((SELECT date FROM floor_anchor), sqlc.arg(offset_date) * 1000000))
    ORDER BY date, local_id
    LIMIT 1
), history_tail AS MATERIALIZED (
    SELECT local_id, date
    FROM visible
    ORDER BY local_id DESC
    LIMIT 1
), cursor AS MATERIALIZED (
    SELECT COALESCE((SELECT local_id FROM date_anchor), (SELECT local_id + 1 FROM history_tail)) AS local_id,
           COALESCE((SELECT date FROM date_anchor), (SELECT date FROM history_tail)) AS date
), visible_streams AS MATERIALIZED (
    SELECT visible.*,
           CASE
               WHEN visible.ttl_period <> 0 AND visible.expires_at IS NULL THEN -1
               ELSE visible.ttl_period
           END AS ttl_stream
    FROM visible
), visible_starts AS MATERIALIZED (
    SELECT 0 AS ttl_stream, cursor.local_id, cursor.date
    FROM cursor
    UNION ALL
    SELECT ttl_stream, local_id, date
    FROM (
        SELECT visible_streams.ttl_stream,
               visible_streams.local_id,
               visible_streams.date,
               row_number() OVER (
                   PARTITION BY visible_streams.ttl_stream
                   ORDER BY visible_streams.local_id
               ) AS start_rank
        FROM visible_streams
        JOIN cursor ON visible_streams.local_id >= cursor.local_id
        WHERE visible_streams.ttl_stream = -1
    )
    WHERE start_rank = 1
    UNION ALL
    SELECT ttl_stream, local_id, date
    FROM (
        SELECT visible_streams.ttl_stream,
               visible_streams.local_id,
               visible_streams.date,
               row_number() OVER (
                   PARTITION BY visible_streams.ttl_stream
                   ORDER BY visible_streams.date, visible_streams.local_id
               ) AS start_rank
        FROM visible_streams
        JOIN cursor ON visible_streams.local_id >= cursor.local_id
                   AND visible_streams.date >= cursor.date
        WHERE visible_streams.ttl_stream IN (86400, 604800, 2592000)
    )
    WHERE start_rank = 1
), negative_ttl_0_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.deleted = 0
      AND cm.ttl_period = 0
      AND cm.expires_at IS NULL
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id >= (SELECT local_id FROM visible_starts WHERE ttl_stream = 0)
    ORDER BY cm.local_id
    LIMIT max(1, 0 - sqlc.arg(add_offset))
), negative_service_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_service_local_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.deleted = 0
      AND cm.ttl_period <> 0
      AND cm.expires_at IS NULL
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id >= (SELECT local_id FROM visible_starts WHERE ttl_stream = -1)
      AND ((cm.ttl_period = 86400 AND cm.date > sqlite_now_unix_micros() - 86400000000)
        OR (cm.ttl_period = 604800 AND cm.date > sqlite_now_unix_micros() - 604800000000)
        OR (cm.ttl_period = 2592000 AND cm.date > sqlite_now_unix_micros() - 2592000000000))
    ORDER BY cm.local_id
    LIMIT max(1, 0 - sqlc.arg(add_offset))
), negative_day_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.deleted = 0
      AND cm.ttl_period = 86400
      AND cm.expires_at > sqlite_now_unix_micros()
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id >= (SELECT local_id FROM visible_starts WHERE ttl_stream = 86400)
    ORDER BY cm.local_id
    LIMIT max(1, 0 - sqlc.arg(add_offset))
), negative_week_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.deleted = 0
      AND cm.ttl_period = 604800
      AND cm.expires_at > sqlite_now_unix_micros()
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id >= (SELECT local_id FROM visible_starts WHERE ttl_stream = 604800)
    ORDER BY cm.local_id
    LIMIT max(1, 0 - sqlc.arg(add_offset))
), negative_month_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.deleted = 0
      AND cm.ttl_period = 2592000
      AND cm.expires_at > sqlite_now_unix_micros()
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id >= (SELECT local_id FROM visible_starts WHERE ttl_stream = 2592000)
    ORDER BY cm.local_id
    LIMIT max(1, 0 - sqlc.arg(add_offset))
), negative_candidates AS MATERIALIZED (
    SELECT local_id FROM negative_ttl_0_candidates
    UNION ALL SELECT local_id FROM negative_service_candidates
    UNION ALL SELECT local_id FROM negative_day_candidates
    UNION ALL SELECT local_id FROM negative_week_candidates
    UNION ALL SELECT local_id FROM negative_month_candidates
), negative_page_start AS (
    SELECT local_id FROM negative_candidates
    ORDER BY local_id
    LIMIT 1 OFFSET 0 - sqlc.arg(add_offset) - 1
), page_start AS (
    SELECT COALESCE((SELECT local_id FROM negative_page_start), (SELECT local_id FROM history_tail)) AS local_id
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
