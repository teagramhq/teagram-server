-- name: ChannelHistoryPageByDate :many
WITH member AS MATERIALIZED (
    SELECT participant.channel_id, participant.available_min_id
    FROM channel_participants participant
    JOIN channels channel
      ON channel.id = participant.channel_id AND channel.deleted_at IS NULL
    WHERE participant.channel_id = sqlc.arg(channel_id)
      AND participant.user_id = sqlc.arg(owner_id)
      AND (participant.banned_until IS NULL OR participant.banned_until <= sqlite_now_unix_micros())
), visible AS NOT MATERIALIZED (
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
    SELECT cm.local_id, cm.date
    FROM member
    CROSS JOIN channel_messages cm INDEXED BY channel_messages_history_date_idx
    WHERE cm.channel_id = member.channel_id
      AND cm.deleted = 0
      AND cm.ttl_period IN (0, 86400, 604800, 2592000)
      AND cm.local_id > member.available_min_id
      AND cm.date >= max(sqlc.arg(offset_date) * 1000000, COALESCE((SELECT date FROM floor_anchor), sqlc.arg(offset_date) * 1000000))
      AND (
          (cm.ttl_period = 0 AND cm.expires_at IS NULL)
          OR (cm.ttl_period <> 0 AND (
              cm.expires_at IS NULL
              OR (cm.expires_at > sqlite_now_unix_micros()
                  AND cm.date > sqlite_now_unix_micros() - cm.ttl_period * 1000000)
          ))
      )
    ORDER BY cm.date, cm.local_id
    LIMIT 1
), history_tail AS MATERIALIZED (
    SELECT cm.local_id, cm.date
    FROM member
    CROSS JOIN channel_messages cm INDEXED BY sqlite_autoindex_channel_messages_1
    WHERE cm.channel_id = member.channel_id
      AND cm.local_id > member.available_min_id
      AND cm.deleted = 0
      AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
      AND (
          cm.expires_at IS NULL
          OR (cm.ttl_period = 86400 AND cm.date > sqlite_now_unix_micros() - 86400000000)
          OR (cm.ttl_period = 604800 AND cm.date > sqlite_now_unix_micros() - 604800000000)
          OR (cm.ttl_period = 2592000 AND cm.date > sqlite_now_unix_micros() - 2592000000000)
      )
    ORDER BY cm.local_id DESC
    LIMIT 1
), cursor AS MATERIALIZED (
    SELECT COALESCE((SELECT local_id FROM date_anchor), (SELECT local_id + 1 FROM history_tail)) AS local_id,
           COALESCE((SELECT date FROM date_anchor), (SELECT date FROM history_tail)) AS date
), visible_ends AS MATERIALIZED (
    SELECT 0 AS ttl_stream, cursor.local_id, cursor.date
    FROM cursor
    UNION ALL
    SELECT -1 AS ttl_stream, local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM channel_messages cm INDEXED BY channel_messages_history_ttl_service_date_idx
        WHERE cm.channel_id = sqlc.arg(channel_id)
          AND cm.deleted = 0
          AND cm.ttl_period <> 0
          AND cm.expires_at IS NULL
          AND cm.local_id > (SELECT available_min_id FROM member)
          AND (cm.date, cm.local_id) < (SELECT date, local_id FROM cursor)
        ORDER BY cm.date DESC, cm.local_id DESC
        LIMIT 1
    )
    UNION ALL
    SELECT 86400 AS ttl_stream, local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM channel_messages cm INDEXED BY channel_messages_history_date_idx
        WHERE cm.channel_id = sqlc.arg(channel_id)
          AND cm.deleted = 0
          AND cm.ttl_period = 86400
          AND cm.expires_at > sqlite_now_unix_micros()
          AND cm.local_id > (SELECT available_min_id FROM member)
          AND (cm.date, cm.local_id) < (SELECT date, local_id FROM cursor)
          AND cm.date > sqlite_now_unix_micros() - 86400000000
        ORDER BY cm.date DESC, cm.local_id DESC
        LIMIT 1
    )
    UNION ALL
    SELECT 604800 AS ttl_stream, local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM channel_messages cm INDEXED BY channel_messages_history_date_idx
        WHERE cm.channel_id = sqlc.arg(channel_id)
          AND cm.deleted = 0
          AND cm.ttl_period = 604800
          AND cm.expires_at > sqlite_now_unix_micros()
          AND cm.local_id > (SELECT available_min_id FROM member)
          AND (cm.date, cm.local_id) < (SELECT date, local_id FROM cursor)
          AND cm.date > sqlite_now_unix_micros() - 604800000000
        ORDER BY cm.date DESC, cm.local_id DESC
        LIMIT 1
    )
    UNION ALL
    SELECT 2592000 AS ttl_stream, local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM channel_messages cm INDEXED BY channel_messages_history_date_idx
        WHERE cm.channel_id = sqlc.arg(channel_id)
          AND cm.deleted = 0
          AND cm.ttl_period = 2592000
          AND cm.expires_at > sqlite_now_unix_micros()
          AND cm.local_id > (SELECT available_min_id FROM member)
          AND (cm.date, cm.local_id) < (SELECT date, local_id FROM cursor)
          AND cm.date > sqlite_now_unix_micros() - 2592000000000
        ORDER BY cm.date DESC, cm.local_id DESC
        LIMIT 1
    )
), positive_ttl_0_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.deleted = 0
      AND cm.ttl_period = 0
      AND cm.expires_at IS NULL
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id < (SELECT local_id FROM cursor)
    ORDER BY cm.local_id DESC
    LIMIT max(1, sqlc.arg(add_offset) + 1)
), positive_service_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_service_local_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.deleted = 0
      AND cm.ttl_period <> 0
      AND cm.expires_at IS NULL
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id <= (SELECT local_id FROM visible_ends WHERE ttl_stream = -1)
    ORDER BY cm.local_id DESC
    LIMIT max(1, sqlc.arg(add_offset) + 1)
), positive_day_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.deleted = 0
      AND cm.ttl_period = 86400
      AND cm.expires_at > sqlite_now_unix_micros()
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id <= (SELECT local_id FROM visible_ends WHERE ttl_stream = 86400)
      AND cm.date > sqlite_now_unix_micros() - 86400000000
    ORDER BY cm.local_id DESC
    LIMIT max(1, sqlc.arg(add_offset) + 1)
), positive_week_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.deleted = 0
      AND cm.ttl_period = 604800
      AND cm.expires_at > sqlite_now_unix_micros()
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id <= (SELECT local_id FROM visible_ends WHERE ttl_stream = 604800)
      AND cm.date > sqlite_now_unix_micros() - 604800000000
    ORDER BY cm.local_id DESC
    LIMIT max(1, sqlc.arg(add_offset) + 1)
), positive_month_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.deleted = 0
      AND cm.ttl_period = 2592000
      AND cm.expires_at > sqlite_now_unix_micros()
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id <= (SELECT local_id FROM visible_ends WHERE ttl_stream = 2592000)
      AND cm.date > sqlite_now_unix_micros() - 2592000000000
    ORDER BY cm.local_id DESC
    LIMIT max(1, sqlc.arg(add_offset) + 1)
), positive_candidates AS MATERIALIZED (
    SELECT local_id FROM positive_ttl_0_candidates
    UNION ALL SELECT local_id FROM positive_service_candidates
    UNION ALL SELECT local_id FROM positive_day_candidates
    UNION ALL SELECT local_id FROM positive_week_candidates
    UNION ALL SELECT local_id FROM positive_month_candidates
), positive_page_start AS (
    SELECT local_id FROM positive_candidates
    ORDER BY local_id DESC
    LIMIT 1 OFFSET sqlc.arg(add_offset)
), page_start AS (
    SELECT local_id FROM positive_page_start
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
