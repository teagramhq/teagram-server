-- name: ChannelHistoryPageUnexpired :many
WITH member AS (
    SELECT participant.available_min_id
    FROM channel_participants participant
    JOIN channels channel
      ON channel.id = participant.channel_id AND channel.deleted_at IS NULL
    WHERE participant.channel_id = sqlc.arg(channel_id)
      AND participant.user_id = sqlc.arg(owner_id)
      AND (participant.banned_until IS NULL OR participant.banned_until <= sqlite_now_unix_micros())
), plain_ids AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_local_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.ttl_period = 0
      AND cm.deleted = 0
      AND cm.expires_at IS NULL
      AND cm.local_id < (CASE WHEN sqlc.arg(offset_id) = 0 THEN 9223372036854775807 ELSE sqlc.arg(offset_id) END)
    ORDER BY cm.local_id DESC
    LIMIT sqlc.arg(lim) + max(0, sqlc.arg(add_offset))
), service_ids AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_ttl_service_local_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.action_type <> 0
      AND cm.ttl_period <> 0
      AND cm.deleted = 0
      AND cm.expires_at IS NULL
      AND cm.local_id < (CASE WHEN sqlc.arg(offset_id) = 0 THEN 9223372036854775807 ELSE sqlc.arg(offset_id) END)
    ORDER BY cm.local_id DESC
    LIMIT sqlc.arg(lim) + max(0, sqlc.arg(add_offset))
), day_ids AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_date_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.ttl_period = 86400
      AND cm.action_type = 0
      AND cm.deleted = 0
      AND cm.expires_at > sqlite_now_unix_micros()
      AND cm.date > sqlite_now_unix_micros() - 86400000000
      AND cm.local_id < (CASE WHEN sqlc.arg(offset_id) = 0 THEN 9223372036854775807 ELSE sqlc.arg(offset_id) END)
    ORDER BY cm.local_id DESC
    LIMIT sqlc.arg(lim) + max(0, sqlc.arg(add_offset))
), week_ids AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_date_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.ttl_period = 604800
      AND cm.action_type = 0
      AND cm.deleted = 0
      AND cm.expires_at > sqlite_now_unix_micros()
      AND cm.date > sqlite_now_unix_micros() - 604800000000
      AND cm.local_id < (CASE WHEN sqlc.arg(offset_id) = 0 THEN 9223372036854775807 ELSE sqlc.arg(offset_id) END)
    ORDER BY cm.local_id DESC
    LIMIT sqlc.arg(lim) + max(0, sqlc.arg(add_offset))
), month_ids AS MATERIALIZED (
    SELECT cm.local_id
    FROM channel_messages cm INDEXED BY channel_messages_history_date_idx
    WHERE cm.channel_id = sqlc.arg(channel_id)
      AND cm.local_id > (SELECT available_min_id FROM member)
      AND cm.ttl_period = 2592000
      AND cm.action_type = 0
      AND cm.deleted = 0
      AND cm.expires_at > sqlite_now_unix_micros()
      AND cm.date > sqlite_now_unix_micros() - 2592000000000
      AND cm.local_id < (CASE WHEN sqlc.arg(offset_id) = 0 THEN 9223372036854775807 ELSE sqlc.arg(offset_id) END)
    ORDER BY cm.local_id DESC
    LIMIT sqlc.arg(lim) + max(0, sqlc.arg(add_offset))
), page_ids AS (
    SELECT local_id
    FROM (
        SELECT local_id FROM plain_ids
        UNION ALL SELECT local_id FROM service_ids
        UNION ALL SELECT local_id FROM day_ids
        UNION ALL SELECT local_id FROM week_ids
        UNION ALL SELECT local_id FROM month_ids
    )
    WHERE sqlc.arg(offset_id) >= 0
    ORDER BY local_id DESC
    LIMIT sqlc.arg(lim) OFFSET max(0, sqlc.arg(add_offset))
)
SELECT cm.channel_id, cm.local_id, cm.from_id, cm.date, cm.message, cm.edit_date, cm.deleted,
       cm.random_id, cm.grouped_id, cm.file_id, cm.sticker_document_id, cm.reply_to_msg_id,
       cm.action_type, cm.ttl_period, cm.post_author, cm.entities
FROM page_ids
JOIN channel_messages cm ON cm.channel_id = sqlc.arg(channel_id) AND cm.local_id = page_ids.local_id
WHERE (sqlc.arg(max_id) <= 0 OR cm.local_id < sqlc.arg(max_id))
  AND (sqlc.arg(min_id) <= 0 OR cm.local_id > sqlc.arg(min_id))
ORDER BY cm.local_id DESC;
