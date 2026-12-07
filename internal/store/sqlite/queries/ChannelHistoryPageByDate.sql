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
    SELECT COALESCE((SELECT local_id FROM date_anchor), (SELECT local_id + 1 FROM history_tail)) AS local_id,
           COALESCE((SELECT date FROM date_anchor), (SELECT date FROM history_tail)) AS date
), visible_streams AS (
    SELECT visible.*,
           CASE
               WHEN visible.ttl_period <> 0 AND visible.expires_at IS NULL THEN -1
               ELSE visible.ttl_period
           END AS ttl_stream
    FROM visible
), visible_ends AS (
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
                   ORDER BY visible_streams.date DESC, visible_streams.local_id DESC
               ) AS predecessor_rank
        FROM visible_streams
        JOIN cursor ON visible_streams.date < cursor.date
                   OR (visible_streams.date = cursor.date AND visible_streams.local_id < cursor.local_id)
        WHERE visible_streams.ttl_stream <> 0
    )
    WHERE predecessor_rank = 1
), positive_candidates AS (
    SELECT local_id
    FROM (
        SELECT local_id,
               row_number() OVER (PARTITION BY ttl_stream ORDER BY local_id DESC) AS stream_rank
        FROM (
            SELECT 0 AS ttl_stream, visible_streams.local_id
            FROM visible_streams
            JOIN cursor ON visible_streams.local_id < cursor.local_id
            WHERE visible_streams.ttl_stream = 0
            UNION ALL
            SELECT visible_ends.ttl_stream, visible_streams.local_id
            FROM visible_streams
            JOIN visible_ends
              ON visible_ends.ttl_stream = visible_streams.ttl_stream
             AND visible_streams.local_id <= visible_ends.local_id
            WHERE visible_streams.ttl_stream <> 0
        )
    )
    WHERE stream_rank <= max(1, sqlc.arg(add_offset) + 1)
), positive_page_start AS (
    SELECT local_id
    FROM (
        SELECT local_id, row_number() OVER (ORDER BY local_id DESC) AS page_rank
        FROM positive_candidates
    )
    WHERE page_rank = sqlc.arg(add_offset) + 1
), visible_starts AS (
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
), negative_candidates AS (
    SELECT ttl_stream, local_id
    FROM (
        SELECT visible_streams.ttl_stream,
               visible_streams.local_id,
               row_number() OVER (
                   PARTITION BY visible_streams.ttl_stream
                   ORDER BY visible_streams.local_id
               ) AS stream_rank
        FROM visible_streams
        JOIN visible_starts
          ON visible_starts.ttl_stream = visible_streams.ttl_stream
         AND visible_streams.local_id >= visible_starts.local_id
    )
    WHERE stream_rank <= max(1, 0 - sqlc.arg(add_offset))
), negative_page_start AS (
    SELECT local_id
    FROM (
        SELECT local_id, row_number() OVER (ORDER BY local_id) AS page_rank
        FROM negative_candidates
    )
    WHERE page_rank = 0 - sqlc.arg(add_offset)
), page_start AS (
    SELECT CASE
        WHEN sqlc.arg(add_offset) < 0 THEN COALESCE(
            (SELECT local_id FROM negative_page_start),
            (SELECT local_id FROM history_tail)
        )
        ELSE (SELECT local_id FROM positive_page_start)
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
