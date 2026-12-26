-- name: ChannelHistoryPageByDate :many
WITH clock AS MATERIALIZED (SELECT sqlite_now_unix_micros() AS now), member AS MATERIALIZED (
    SELECT participant.channel_id, participant.available_min_id
    FROM channel_readers participant
    JOIN channels channel
      ON channel.id = participant.channel_id AND channel.deleted_at IS NULL
    WHERE participant.channel_id = sqlc.arg(channel_id)
      AND participant.user_id = sqlc.arg(owner_id)
      AND (participant.banned_until IS NULL OR participant.banned_until <= (SELECT now FROM clock))
), floor_anchor AS MATERIALIZED (
    SELECT floor_id.channel_id, floor_id.local_id, cm.date, floor_id.available_min_id
    FROM (
        SELECT member.channel_id, member.available_min_id,
               (
                   SELECT min(candidate.local_id)
                   FROM channel_messages candidate INDEXED BY sqlite_autoindex_channel_messages_1
                   WHERE candidate.channel_id = member.channel_id
                     AND candidate.local_id > member.available_min_id
               ) AS local_id
        FROM member
    ) AS floor_id
    LEFT JOIN channel_messages cm INDEXED BY sqlite_autoindex_channel_messages_1
      ON cm.channel_id = floor_id.channel_id AND cm.local_id = floor_id.local_id
), date_anchor AS MATERIALIZED (
    SELECT local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM floor_anchor fa
        CROSS JOIN channel_messages cm INDEXED BY channel_messages_history_date_idx
        WHERE cm.channel_id = fa.channel_id
          AND cm.deleted = 0
          AND cm.ttl_period = 0 AND cm.expires_at IS NULL
          AND cm.local_id > fa.available_min_id
          AND cm.date >= max(sqlc.arg(offset_date) * 1000000, fa.date)
        ORDER BY cm.date, cm.local_id
        LIMIT 1
    )
    UNION ALL
    SELECT local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM floor_anchor fa
        CROSS JOIN channel_messages cm INDEXED BY channel_messages_history_ttl_service_date_idx
        WHERE cm.channel_id = fa.channel_id
          AND cm.deleted = 0
          AND cm.ttl_period <> 0 AND cm.expires_at IS NULL
          AND cm.local_id > fa.available_min_id
          AND cm.date >= max(sqlc.arg(offset_date) * 1000000, fa.date)
        ORDER BY cm.date, cm.local_id
        LIMIT 1
    )
    UNION ALL
    SELECT local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM floor_anchor fa
        CROSS JOIN channel_messages cm INDEXED BY channel_messages_history_date_idx
        WHERE cm.channel_id = fa.channel_id
          AND cm.deleted = 0
          AND cm.ttl_period = 86400 AND cm.expires_at > (SELECT now FROM clock)
          AND cm.local_id > fa.available_min_id
          AND cm.date > max((SELECT now FROM clock) - 86400000000, sqlc.arg(offset_date) * 1000000 - 1, fa.date - 1)
        ORDER BY cm.date, cm.local_id
        LIMIT 1
    )
    UNION ALL
    SELECT local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM floor_anchor fa
        CROSS JOIN channel_messages cm INDEXED BY channel_messages_history_date_idx
        WHERE cm.channel_id = fa.channel_id
          AND cm.deleted = 0
          AND cm.ttl_period = 604800 AND cm.expires_at > (SELECT now FROM clock)
          AND cm.local_id > fa.available_min_id
          AND cm.date > max((SELECT now FROM clock) - 604800000000, sqlc.arg(offset_date) * 1000000 - 1, fa.date - 1)
        ORDER BY cm.date, cm.local_id
        LIMIT 1
    )
    UNION ALL
    SELECT local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM floor_anchor fa
        CROSS JOIN channel_messages cm INDEXED BY channel_messages_history_date_idx
        WHERE cm.channel_id = fa.channel_id
          AND cm.deleted = 0
          AND cm.ttl_period = 2592000 AND cm.expires_at > (SELECT now FROM clock)
          AND cm.local_id > fa.available_min_id
          AND cm.date > max((SELECT now FROM clock) - 2592000000000, sqlc.arg(offset_date) * 1000000 - 1, fa.date - 1)
        ORDER BY cm.date, cm.local_id
        LIMIT 1
    )
    ORDER BY date, local_id
    LIMIT 1
), history_tail AS MATERIALIZED (
    SELECT local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM member
        CROSS JOIN channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = 0
          AND cm.ttl_period = 0 AND cm.expires_at IS NULL
          AND cm.local_id > member.available_min_id
        ORDER BY cm.local_id DESC
        LIMIT 1
    )
    UNION ALL
    SELECT local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM member
        CROSS JOIN channel_messages cm INDEXED BY channel_messages_history_ttl_service_local_idx
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = 0
          AND cm.ttl_period <> 0 AND cm.expires_at IS NULL
          AND cm.local_id > member.available_min_id
        ORDER BY cm.local_id DESC
        LIMIT 1
    )
    UNION ALL
    SELECT local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM member
        CROSS JOIN channel_messages cm INDEXED BY channel_messages_history_date_idx
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = 0
          AND cm.ttl_period = 86400
          AND cm.expires_at > (SELECT now FROM clock)
          AND cm.date > (SELECT now FROM clock) - 86400000000
          AND cm.local_id > member.available_min_id
        ORDER BY cm.date DESC, cm.local_id DESC
        LIMIT 1
    )
    UNION ALL
    SELECT local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM member
        CROSS JOIN channel_messages cm INDEXED BY channel_messages_history_date_idx
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = 0
          AND cm.ttl_period = 604800
          AND cm.expires_at > (SELECT now FROM clock)
          AND cm.date > (SELECT now FROM clock) - 604800000000
          AND cm.local_id > member.available_min_id
        ORDER BY cm.date DESC, cm.local_id DESC
        LIMIT 1
    )
    UNION ALL
    SELECT local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM member
        CROSS JOIN channel_messages cm INDEXED BY channel_messages_history_date_idx
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = 0
          AND cm.ttl_period = 2592000
          AND cm.expires_at > (SELECT now FROM clock)
          AND cm.date > (SELECT now FROM clock) - 2592000000000
          AND cm.local_id > member.available_min_id
        ORDER BY cm.date DESC, cm.local_id DESC
        LIMIT 1
    )
    ORDER BY local_id DESC
    LIMIT 1
), cursor AS MATERIALIZED (
    SELECT COALESCE(date_anchor.local_id, history_tail.local_id + 1, 0) AS local_id,
           COALESCE(date_anchor.date, history_tail.date, 0) AS date,
           COALESCE(history_tail.local_id, 0) AS tail_local_id,
           (SELECT now FROM clock) AS now
    FROM member
    LEFT JOIN date_anchor ON true
    LEFT JOIN history_tail ON true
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
          AND cm.expires_at > (SELECT now FROM cursor)
          AND cm.local_id > (SELECT available_min_id FROM member)
          AND (cm.date, cm.local_id) < (SELECT date, local_id FROM cursor)
          AND cm.date > (SELECT now FROM cursor) - 86400000000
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
          AND cm.expires_at > (SELECT now FROM cursor)
          AND cm.local_id > (SELECT available_min_id FROM member)
          AND (cm.date, cm.local_id) < (SELECT date, local_id FROM cursor)
          AND cm.date > (SELECT now FROM cursor) - 604800000000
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
          AND cm.expires_at > (SELECT now FROM cursor)
          AND cm.local_id > (SELECT available_min_id FROM member)
          AND (cm.date, cm.local_id) < (SELECT date, local_id FROM cursor)
          AND cm.date > (SELECT now FROM cursor) - 2592000000000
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
      AND cm.expires_at > (SELECT now FROM cursor)
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id <= (SELECT local_id FROM visible_ends WHERE ttl_stream = 86400)
      AND cm.date > (SELECT now FROM cursor) - 86400000000
    ORDER BY cm.local_id DESC
    LIMIT max(1, sqlc.arg(add_offset) + 1)
), positive_week_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.deleted = 0
      AND cm.ttl_period = 604800
      AND cm.expires_at > (SELECT now FROM cursor)
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id <= (SELECT local_id FROM visible_ends WHERE ttl_stream = 604800)
      AND cm.date > (SELECT now FROM cursor) - 604800000000
    ORDER BY cm.local_id DESC
    LIMIT max(1, sqlc.arg(add_offset) + 1)
), positive_month_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.deleted = 0
      AND cm.ttl_period = 2592000
      AND cm.expires_at > (SELECT now FROM cursor)
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id <= (SELECT local_id FROM visible_ends WHERE ttl_stream = 2592000)
      AND cm.date > (SELECT now FROM cursor) - 2592000000000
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
    SELECT cm.channel_id, cm.local_id, cm.from_id, cm.date, cm.message, cm.edit_date, cm.deleted,
           cm.random_id, cm.grouped_id, cm.file_id, cm.sticker_document_id, cm.reply_to_msg_id,
           cm.action_type, cm.ttl_period, cm.expires_at, cm.post_author, cm.entities, cm.quote_text, cm.quote_entities, cm.quote_offset,
       cm.fwd_from_id, cm.fwd_date, cm.fwd_channel_id, cm.fwd_channel_post, cm.fwd_post_author
    FROM channel_messages cm
    JOIN member ON cm.channel_id = member.channel_id AND cm.local_id > member.available_min_id
    CROSS JOIN page_start
    WHERE cm.deleted = 0
      AND (cm.expires_at IS NULL OR cm.expires_at > (SELECT now FROM cursor))
      AND (
          cm.expires_at IS NULL
          OR (cm.ttl_period = 86400 AND cm.date > (SELECT now FROM cursor) - 86400000000)
          OR (cm.ttl_period = 604800 AND cm.date > (SELECT now FROM cursor) - 604800000000)
          OR (cm.ttl_period = 2592000 AND cm.date > (SELECT now FROM cursor) - 2592000000000)
      )
      AND cm.local_id <= page_start.local_id
    ORDER BY cm.local_id DESC
    LIMIT sqlc.arg(lim)
)
SELECT channel_id, local_id, from_id, date, message, edit_date, deleted,
       random_id, grouped_id, file_id, sticker_document_id, reply_to_msg_id,
       action_type, ttl_period, post_author, entities, quote_text, quote_entities, quote_offset,
       fwd_from_id, fwd_date, fwd_channel_id, fwd_channel_post, fwd_post_author
FROM page
WHERE (sqlc.arg(max_id) <= 0 OR local_id < sqlc.arg(max_id))
  AND (sqlc.arg(min_id) <= 0 OR local_id > sqlc.arg(min_id))
ORDER BY local_id DESC;
