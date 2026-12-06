-- name: SearchGlobalPage :many
WITH owned AS (
    SELECT m.date AS date,
           m.peer_type AS peer_type,
           m.peer_id AS peer_id,
           m.local_id AS msg_id
    FROM messages m
    WHERE m.owner_id = sqlc.arg(owner_id)
      AND m.peer_type IN (1, 2)
      AND m.deleted = false
      AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
      AND EXISTS (
          SELECT 1 FROM messages_search_fts
          WHERE messages_search_fts.rowid = m.rowid
            AND messages_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))
      )
      AND (sqlc.arg(has_cursor) = false
           OR m.date < sqlc.arg(tie_lo)
           OR (m.date <= sqlc.arg(tie_hi)
               AND (m.peer_type, m.peer_id, m.local_id)
                   < (sqlc.arg(offset_peer_type), sqlc.arg(offset_peer_id), sqlc.arg(offset_id))))
    ORDER BY m.date DESC, m.peer_type DESC, m.peer_id DESC, m.local_id DESC
    LIMIT sqlc.arg(lim)
), posts AS (
    SELECT cm.date AS date,
           3 AS peer_type,
           cm.channel_id AS peer_id,
           cm.local_id AS msg_id
    FROM channel_messages cm
    WHERE cm.channel_id IN (SELECT CAST(value AS INTEGER) FROM json_each(sqlc.arg(channel_ids)))
      AND cm.deleted = false
      AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
      AND cm.action_type = 0
      AND EXISTS (
          SELECT 1 FROM channel_messages_search_fts
          WHERE channel_messages_search_fts.rowid = cm.rowid
            AND channel_messages_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))
      )
      AND EXISTS (
          SELECT 1 FROM channel_participants cp
          WHERE cp.channel_id = cm.channel_id
            AND cp.user_id = sqlc.arg(owner_id)
            AND cm.local_id > cp.available_min_id
            AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros())
      )
      AND (sqlc.arg(has_cursor) = false
           OR cm.date < sqlc.arg(tie_lo)
           OR (cm.date <= sqlc.arg(tie_hi)
               AND (3, cm.channel_id, cm.local_id)
                   < (sqlc.arg(offset_peer_type), sqlc.arg(offset_peer_id), sqlc.arg(offset_id))))
    ORDER BY cm.date DESC, peer_type DESC, cm.channel_id DESC, cm.local_id DESC
    LIMIT sqlc.arg(lim)
)
SELECT date, peer_type, peer_id, msg_id
FROM (SELECT * FROM owned UNION ALL SELECT * FROM posts) hits
ORDER BY date DESC, peer_type DESC, peer_id DESC, msg_id DESC
LIMIT sqlc.arg(lim);
