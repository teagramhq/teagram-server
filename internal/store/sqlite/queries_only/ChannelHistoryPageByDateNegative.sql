-- name: ChannelHistoryPageByDateNegative :many
WITH member AS MATERIALIZED (
    SELECT participant.channel_id, participant.available_min_id
    FROM channel_readers participant
    JOIN channels channel
      ON channel.id = participant.channel_id AND channel.deleted_at IS NULL
    WHERE participant.channel_id = ?7
      AND participant.user_id = ?8
      AND (participant.banned_until IS NULL OR participant.banned_until <= ?5)
), cursor AS MATERIALIZED (
    SELECT ?3 AS local_id, ?4 AS date
), visible_starts AS MATERIALIZED (
    SELECT 0 AS ttl_stream, cursor.local_id, cursor.date
    FROM cursor
    UNION ALL
    SELECT -1 AS ttl_stream, local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM channel_messages cm INDEXED BY channel_messages_history_ttl_service_local_idx
        WHERE cm.channel_id = ?7
          AND cm.deleted = 0
          AND cm.ttl_period <> 0
          AND cm.expires_at IS NULL
          AND cm.local_id > (SELECT available_min_id FROM member)
          AND cm.local_id >= (SELECT local_id FROM cursor)
        ORDER BY cm.local_id
        LIMIT 1
    )
    UNION ALL
    SELECT ttl_streams.column1 AS ttl_stream,
           (
               SELECT cm.local_id
               FROM channel_messages cm INDEXED BY channel_messages_history_date_idx
               WHERE cm.channel_id = ?7
                 AND cm.deleted = 0
                 AND cm.ttl_period = ttl_streams.column1
                 AND cm.expires_at > ?5
                 AND cm.local_id > (SELECT available_min_id FROM member)
                 AND cm.local_id >= (SELECT local_id FROM cursor)
                 AND cm.date >= max((SELECT date FROM cursor), ?5 - ttl_streams.column1 * 1000000)
               ORDER BY cm.date, cm.local_id
               LIMIT 1
           ) AS local_id,
           NULL AS date
    FROM (VALUES (86400), (604800), (2592000)) AS ttl_streams
), negative_ttl_0_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
    WHERE cm.channel_id = ?7
      AND cm.deleted = 0
      AND cm.ttl_period = 0
      AND cm.expires_at IS NULL
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id >= (SELECT local_id FROM visible_starts WHERE ttl_stream = 0)
    ORDER BY cm.local_id
    LIMIT max(1, 0 - ?10)
), negative_service_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_service_local_idx
    WHERE cm.channel_id = ?7
      AND cm.deleted = 0
      AND cm.ttl_period <> 0
      AND cm.expires_at IS NULL
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id >= (SELECT local_id FROM visible_starts WHERE ttl_stream = -1)
    ORDER BY cm.local_id
    LIMIT max(1, 0 - ?10)
), negative_day_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
    WHERE cm.channel_id = ?7
      AND cm.deleted = 0
      AND cm.ttl_period = 86400
      AND cm.expires_at > ?5
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id >= (SELECT local_id FROM visible_starts WHERE ttl_stream = 86400)
    ORDER BY cm.local_id
    LIMIT max(1, 0 - ?10)
), negative_week_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
    WHERE cm.channel_id = ?7
      AND cm.deleted = 0
      AND cm.ttl_period = 604800
      AND cm.expires_at > ?5
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id >= (SELECT local_id FROM visible_starts WHERE ttl_stream = 604800)
    ORDER BY cm.local_id
    LIMIT max(1, 0 - ?10)
), negative_month_candidates AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
    WHERE cm.channel_id = ?7
      AND cm.deleted = 0
      AND cm.ttl_period = 2592000
      AND cm.expires_at > ?5
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.local_id >= (SELECT local_id FROM visible_starts WHERE ttl_stream = 2592000)
    ORDER BY cm.local_id
    LIMIT max(1, 0 - ?10)
), negative_candidates AS MATERIALIZED (
    SELECT local_id FROM negative_ttl_0_candidates
    UNION ALL SELECT local_id FROM negative_service_candidates
    UNION ALL SELECT local_id FROM negative_day_candidates
    UNION ALL SELECT local_id FROM negative_week_candidates
    UNION ALL SELECT local_id FROM negative_month_candidates
), negative_page_start AS (
    SELECT local_id FROM negative_candidates
    ORDER BY local_id
    LIMIT 1 OFFSET 0 - ?10 - 1
), page_start AS (
    SELECT COALESCE((SELECT local_id FROM negative_page_start), ?6) AS local_id
), page AS (
    SELECT cm.channel_id, cm.local_id, cm.from_id, cm.date, cm.message, cm.edit_date, cm.deleted,
           cm.random_id, cm.grouped_id, cm.file_id, cm.sticker_document_id, cm.reply_to_msg_id,
           cm.action_type, cm.ttl_period, cm.expires_at, cm.post_author, cm.entities, cm.quote_text, cm.quote_entities, cm.quote_offset,
       cm.fwd_from_id, cm.fwd_date, cm.fwd_channel_id, cm.fwd_channel_post, cm.fwd_post_author
    FROM channel_messages cm
    JOIN member ON cm.channel_id = member.channel_id AND cm.local_id > member.available_min_id
    CROSS JOIN page_start
    WHERE cm.deleted = 0
      AND (cm.expires_at IS NULL OR cm.expires_at > ?5)
      AND (
          cm.expires_at IS NULL
          OR (cm.ttl_period = 86400 AND cm.date > ?5 - 86400000000)
          OR (cm.ttl_period = 604800 AND cm.date > ?5 - 604800000000)
          OR (cm.ttl_period = 2592000 AND cm.date > ?5 - 2592000000000)
      )
      AND cm.local_id <= page_start.local_id
    ORDER BY cm.local_id DESC
    LIMIT ?11
)
SELECT channel_id, local_id, from_id, date, message, edit_date, deleted,
       random_id, grouped_id, file_id, sticker_document_id, reply_to_msg_id,
       action_type, ttl_period, post_author, entities, quote_text, quote_entities, quote_offset,
       fwd_from_id, fwd_date, fwd_channel_id, fwd_channel_post, fwd_post_author
FROM page
WHERE (?1 <= 0 OR local_id < ?1)
  AND (?2 <= 0 OR local_id > ?2)
ORDER BY local_id DESC;
