-- name: SearchResultsCalendarPeriods :many
WITH RECURSIVE clock AS MATERIALIZED (
    SELECT sqlite_now_unix_micros() AS now
), bound AS MATERIALIZED (
    SELECT CASE WHEN sqlc.arg(offset_date) = 0 THEN 9223372036854775807
                ELSE sqlc.arg(offset_date) * 1000000 END AS date
), race(skip_date, skip_id, seek_id) AS (
    -- Postgres picks the date or the ID index from its statistics. Here both
    -- ranges are walked a row at a time, and the one that ends first is read.
    SELECT skip.date, skip.local_id, (
        SELECT local_id FROM messages INDEXED BY messages_owner_peer_media_idx
        WHERE owner_id = sqlc.arg(owner_id)
          AND peer_type = sqlc.arg(peer_type)
          AND peer_id = sqlc.arg(peer_id)
          AND file_id <> 0
          AND local_id < sqlc.arg(offset_id)
        ORDER BY local_id DESC LIMIT 1
    )
    FROM bound
    LEFT JOIN messages AS skip ON skip.owner_id = sqlc.arg(owner_id) AND skip.local_id = (
        SELECT local_id FROM messages INDEXED BY messages_owner_peer_media_date_idx
        WHERE owner_id = sqlc.arg(owner_id)
          AND peer_type = sqlc.arg(peer_type)
          AND peer_id = sqlc.arg(peer_id)
          AND file_id <> 0
          AND date <= bound.date
        ORDER BY date DESC, local_id DESC LIMIT 1
    )
    WHERE sqlc.arg(offset_id) <> 0
      -- Without a date bound the ID range is never the larger one.
      AND sqlc.arg(offset_date) <> 0
    UNION ALL
    SELECT skip.date, skip.local_id, (
        SELECT local_id FROM messages INDEXED BY messages_owner_peer_media_idx
        WHERE owner_id = sqlc.arg(owner_id)
          AND peer_type = sqlc.arg(peer_type)
          AND peer_id = sqlc.arg(peer_id)
          AND file_id <> 0
          AND local_id < race.seek_id
        ORDER BY local_id DESC LIMIT 1
    )
    FROM race
    LEFT JOIN messages AS skip ON skip.owner_id = sqlc.arg(owner_id) AND skip.local_id = COALESCE((
        -- Two seeks: a (date, local_id) row value seeks the date alone, so
        -- every step would reread the messages sharing it.
        SELECT local_id FROM messages INDEXED BY messages_owner_peer_media_date_idx
        WHERE owner_id = sqlc.arg(owner_id)
          AND peer_type = sqlc.arg(peer_type)
          AND peer_id = sqlc.arg(peer_id)
          AND file_id <> 0
          AND date = race.skip_date AND local_id < race.skip_id
        ORDER BY local_id DESC LIMIT 1
    ), (
        SELECT local_id FROM messages INDEXED BY messages_owner_peer_media_date_idx
        WHERE owner_id = sqlc.arg(owner_id)
          AND peer_type = sqlc.arg(peer_type)
          AND peer_id = sqlc.arg(peer_id)
          AND file_id <> 0
          AND date < race.skip_date
        ORDER BY date DESC, local_id DESC LIMIT 1
    ))
    WHERE race.seek_id IS NOT NULL AND race.skip_id IS NOT NULL
), plan AS MATERIALIZED (
    SELECT sqlc.arg(offset_id) <> 0 AND (
        sqlc.arg(offset_date) = 0 OR EXISTS (SELECT 1 FROM race WHERE seek_id IS NULL)
    ) AS by_id
), matched AS (
    SELECT m.date / 86400000000 AS day, m.local_id
    FROM messages AS m INDEXED BY messages_owner_peer_media_date_idx
    WHERE m.owner_id = sqlc.arg(owner_id)
      AND m.peer_type = sqlc.arg(peer_type)
      AND m.peer_id = sqlc.arg(peer_id)
      AND m.peer_type IN (1, 2)
      AND m.deleted = false
      AND (m.expires_at IS NULL OR m.expires_at > (SELECT now FROM clock))
      AND m.file_id <> 0
      AND m.date <= CASE WHEN (SELECT by_id FROM plan) THEN -9223372036854775808
                         ELSE (SELECT date FROM bound) END
      AND (sqlc.arg(offset_id) = 0 OR m.local_id < sqlc.arg(offset_id))
      AND (m.peer_type <> 2 OR EXISTS (
          SELECT 1 FROM chat_participants cp
          WHERE cp.chat_id = m.peer_id AND cp.user_id = m.owner_id
      ))
      AND EXISTS (
          SELECT 1 FROM files f
          WHERE f.id = m.file_id AND f.stored = true
            AND (f.media_kind = 'photo' OR sqlite_text_array_contains(f.subtype_rights, 'send_videos'))
      )
    UNION ALL
    SELECT m.date / 86400000000 AS day, m.local_id
    FROM messages AS m INDEXED BY messages_owner_peer_media_idx
    WHERE m.owner_id = sqlc.arg(owner_id)
      AND m.peer_type = sqlc.arg(peer_type)
      AND m.peer_id = sqlc.arg(peer_id)
      AND m.peer_type IN (1, 2)
      AND m.deleted = false
      AND (m.expires_at IS NULL OR m.expires_at > (SELECT now FROM clock))
      AND m.file_id <> 0
      AND m.local_id < CASE WHEN (SELECT by_id FROM plan) THEN sqlc.arg(offset_id)
                            ELSE -9223372036854775808 END
      AND m.date <= (SELECT date FROM bound)
      AND (m.peer_type <> 2 OR EXISTS (
          SELECT 1 FROM chat_participants cp
          WHERE cp.chat_id = m.peer_id AND cp.user_id = m.owner_id
      ))
      AND EXISTS (
          SELECT 1 FROM files f
          WHERE f.id = m.file_id AND f.stored = true
            AND (f.media_kind = 'photo' OR sqlite_text_array_contains(f.subtype_rights, 'send_videos'))
      )
)
SELECT day * 86400 AS date,
       MIN(local_id) AS min_msg_id,
       MAX(local_id) AS max_msg_id,
       COUNT(*) AS count
FROM matched
GROUP BY day
ORDER BY 1 DESC;
