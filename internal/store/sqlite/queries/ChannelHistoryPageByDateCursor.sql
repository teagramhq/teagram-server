-- name: ChannelHistoryPageByDateCursor :one
WITH clock AS MATERIALIZED (SELECT sqlite_now_unix_micros() AS now), member AS MATERIALIZED (
    SELECT participant.channel_id, participant.available_min_id
    FROM channel_participants participant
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
        JOIN channel_messages cm ON cm.channel_id = member.channel_id
          AND cm.local_id = (
              SELECT max(candidate.local_id)
              FROM channel_messages candidate INDEXED BY channel_messages_history_date_idx
              WHERE candidate.channel_id = member.channel_id
                AND candidate.deleted = 0
                AND candidate.ttl_period = 86400
                AND candidate.expires_at > (SELECT now FROM clock)
                AND candidate.date > (SELECT now FROM clock) - 86400000000
                AND candidate.local_id > member.available_min_id
          )
    )
    UNION ALL
    SELECT local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM member
        JOIN channel_messages cm ON cm.channel_id = member.channel_id
          AND cm.local_id = (
              SELECT max(candidate.local_id)
              FROM channel_messages candidate INDEXED BY channel_messages_history_date_idx
              WHERE candidate.channel_id = member.channel_id
                AND candidate.deleted = 0
                AND candidate.ttl_period = 604800
                AND candidate.expires_at > (SELECT now FROM clock)
                AND candidate.date > (SELECT now FROM clock) - 604800000000
                AND candidate.local_id > member.available_min_id
          )
    )
    UNION ALL
    SELECT local_id, date
    FROM (
        SELECT cm.local_id, cm.date
        FROM member
        JOIN channel_messages cm ON cm.channel_id = member.channel_id
          AND cm.local_id = (
              SELECT max(candidate.local_id)
              FROM channel_messages candidate INDEXED BY channel_messages_history_date_idx
              WHERE candidate.channel_id = member.channel_id
                AND candidate.deleted = 0
                AND candidate.ttl_period = 2592000
                AND candidate.expires_at > (SELECT now FROM clock)
                AND candidate.date > (SELECT now FROM clock) - 2592000000000
                AND candidate.local_id > member.available_min_id
          )
    )
    ORDER BY local_id DESC
    LIMIT 1
)
SELECT COALESCE(date_anchor.local_id, history_tail.local_id + 1, 0) AS cursor_local_id,
       COALESCE(date_anchor.date, history_tail.date, 0) AS cursor_date,
       COALESCE(history_tail.local_id, 0) AS tail_local_id,
       (SELECT now FROM clock) AS cursor_now
FROM member
LEFT JOIN date_anchor ON true
LEFT JOIN history_tail ON true
