-- name: ChannelHistoryPageAroundUnexpired :many
WITH clock AS MATERIALIZED (
    SELECT sqlite_now_unix_micros() AS now
), member AS MATERIALIZED (
    SELECT participant.available_min_id
    FROM channel_readers participant
    JOIN channels channel
      ON channel.id = participant.channel_id AND channel.deleted_at IS NULL
    WHERE participant.channel_id = sqlc.arg(channel_id)
      AND participant.user_id = sqlc.arg(owner_id)
      AND (participant.banned_until IS NULL OR participant.banned_until <= (SELECT now FROM clock))
), live_expiring AS MATERIALIZED (
    -- The live expiring rows are shared by the ordinal count and the page, so both
    -- read the same cutoff and the same set.
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_expiring_post_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.deleted = 0
      AND cm.action_type = 0
      AND cm.expires_at > (SELECT now FROM clock)
      AND cm.local_id > (SELECT available_min_id FROM member)
), page_offset AS (
    SELECT max(0, (
        (SELECT count(*)
         FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
         WHERE cm.channel_id = sqlc.arg(channel_id)
           AND cm.local_id > (SELECT available_min_id FROM member)
           AND cm.ttl_period = 0
           AND cm.deleted = 0
           AND cm.expires_at IS NULL
           AND cm.local_id >= sqlc.arg(offset_id))
        + (SELECT count(*)
           FROM channel_messages cm INDEXED BY channel_messages_history_ttl_service_local_idx
           WHERE cm.channel_id = sqlc.arg(channel_id)
             AND cm.local_id > (SELECT available_min_id FROM member)
             AND cm.action_type <> 0
             AND cm.ttl_period <> 0
             AND cm.deleted = 0
             AND cm.expires_at IS NULL
             AND cm.local_id >= sqlc.arg(offset_id))
        + (SELECT count(*) FROM live_expiring WHERE local_id >= sqlc.arg(offset_id))
        + sqlc.arg(add_offset)
    )) AS skip
), plain_ids AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.ttl_period = 0
      AND cm.deleted = 0
      AND cm.expires_at IS NULL
    ORDER BY cm.local_id DESC
    LIMIT (SELECT skip FROM page_offset) + sqlc.arg(lim)
), service_ids AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_service_local_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.action_type <> 0
      AND cm.ttl_period <> 0
      AND cm.deleted = 0
      AND cm.expires_at IS NULL
    ORDER BY cm.local_id DESC
    LIMIT (SELECT skip FROM page_offset) + sqlc.arg(lim)
), expiring_ids AS MATERIALIZED (
    SELECT local_id
    FROM live_expiring
    ORDER BY local_id DESC
    LIMIT (SELECT skip FROM page_offset) + sqlc.arg(lim)
), page_ids AS (
    SELECT local_id
    FROM (
        SELECT local_id FROM plain_ids
        UNION ALL SELECT local_id FROM service_ids
        UNION ALL SELECT local_id FROM expiring_ids
    )
    WHERE sqlc.arg(offset_id) >= 0
    ORDER BY local_id DESC
    LIMIT sqlc.arg(lim) OFFSET (SELECT skip FROM page_offset)
)
SELECT cm.channel_id, cm.local_id, cm.from_id, cm.date, cm.message, cm.edit_date, cm.deleted,
       cm.random_id, cm.grouped_id, cm.file_id, cm.sticker_document_id, cm.reply_to_msg_id,
       cm.action_type, cm.ttl_period, cm.post_author, cm.entities, cm.quote_text, cm.quote_entities, cm.quote_offset,
       cm.fwd_from_id, cm.fwd_date, cm.fwd_channel_id, cm.fwd_channel_post, cm.fwd_post_author
FROM page_ids
JOIN channel_messages cm ON cm.channel_id = sqlc.arg(channel_id) AND cm.local_id = page_ids.local_id
WHERE (sqlc.arg(max_id) <= 0 OR cm.local_id < sqlc.arg(max_id))
  AND (sqlc.arg(min_id) <= 0 OR cm.local_id > sqlc.arg(min_id))
ORDER BY cm.local_id DESC;
