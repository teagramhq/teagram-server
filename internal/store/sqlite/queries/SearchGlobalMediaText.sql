-- name: SearchGlobalMediaText :many
WITH query_terms AS (
    SELECT CAST(value AS TEXT) AS lexeme
    FROM json_each(sqlite_search_terms_json(sqlc.arg(query)))
), wanted AS (
    SELECT CAST(value AS INTEGER) AS tag FROM json_each(sqlc.arg(tags))
), lifetimes AS (
    SELECT 0 AS ttl_period, -9223372036854775808 AS live_after
    UNION ALL SELECT 86400, sqlite_now_unix_micros() - 86400000000
    UNION ALL SELECT 604800, sqlite_now_unix_micros() - 604800000000
    UNION ALL SELECT 2592000, sqlite_now_unix_micros() - 2592000000000
), scopes AS (
    SELECT 1 AS peer_type, 0 AS scope
    UNION ALL
    SELECT 2, cp.chat_id FROM chat_participants AS cp WHERE cp.user_id = sqlc.arg(owner_id)
), owned_anchors AS MATERIALIZED (
    -- In each chat the word with the fewest postings there, so that a word the
    -- chat does not have leaves nothing to walk.
    SELECT wanted.tag, chat.peer_type, chat.scope, (
        SELECT q.lexeme
        FROM query_terms AS q
        ORDER BY (
            SELECT COUNT(*) FROM (
                SELECT 1 FROM _sqlite_media_search_postings AS n
                WHERE n.owner_id = sqlc.arg(owner_id) AND n.tag = wanted.tag AND n.lexeme = q.lexeme
                  AND n.scope = chat.scope
                LIMIT 1024
            )
        ), length(q.lexeme) DESC, q.lexeme
        LIMIT 1
    ) AS lexeme
    FROM wanted
    CROSS JOIN scopes AS chat
), owned_matches AS (
    SELECT DISTINCT p.local_id
    FROM owned_anchors AS anchor
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN _sqlite_media_search_postings AS p
    WHERE p.owner_id = sqlc.arg(owner_id)
      AND p.tag = anchor.tag
      AND p.lexeme = anchor.lexeme
      AND p.scope = anchor.scope
      AND p.ttl_period = lifetime.ttl_period
      AND p.date > lifetime.live_after
      AND p.date <= sqlc.arg(tie_hi)
      AND (sqlc.arg(has_cursor) = false
           OR p.date < sqlc.arg(tie_lo)
           OR (anchor.peer_type, p.peer_id, p.local_id)
               < (sqlc.arg(offset_peer_type), sqlc.arg(offset_peer_id), sqlc.arg(offset_id)))
      AND NOT EXISTS (
          SELECT 1 FROM query_terms AS q
          WHERE NOT EXISTS (
              SELECT 1 FROM _sqlite_media_search_postings AS o
              WHERE o.owner_id = p.owner_id AND o.tag = p.tag AND o.scope = p.scope AND o.lexeme = q.lexeme
                AND o.ttl_period = p.ttl_period AND o.date = p.date AND o.peer_id = p.peer_id
                AND o.local_id = p.local_id
          )
      )
), owned AS (
    SELECT m.date AS date,
           m.peer_type AS peer_type,
           m.peer_id AS peer_id,
           m.local_id AS msg_id
    FROM owned_matches AS found
    CROSS JOIN messages AS m
    WHERE m.owner_id = sqlc.arg(owner_id)
      AND m.local_id = found.local_id
      AND m.deleted = false
      AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
    ORDER BY m.date DESC, m.peer_type DESC, m.peer_id DESC, m.local_id DESC
    LIMIT sqlc.arg(lim)
), channel_anchors AS MATERIALIZED (
    SELECT member.channel_id, member.available_min_id, wanted.tag, (
        SELECT q.lexeme
        FROM query_terms AS q
        ORDER BY (
            SELECT COUNT(*) FROM (
                SELECT 1 FROM _sqlite_channel_media_search_postings AS n
                WHERE n.channel_id = member.channel_id AND n.tag = wanted.tag AND n.lexeme = q.lexeme
                LIMIT 1024
            )
        ), length(q.lexeme) DESC, q.lexeme
        LIMIT 1
    ) AS lexeme
    FROM channel_participants AS member
    CROSS JOIN wanted
    WHERE member.user_id = sqlc.arg(owner_id)
      AND (member.banned_until IS NULL OR member.banned_until <= sqlite_now_unix_micros())
), post_matches AS (
    SELECT DISTINCT p.channel_id, p.local_id
    FROM channel_anchors AS anchor
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN _sqlite_channel_media_search_postings AS p
    WHERE p.channel_id = anchor.channel_id
      AND p.tag = anchor.tag
      AND p.lexeme = anchor.lexeme
      AND p.ttl_period = lifetime.ttl_period
      AND p.date >= sqlite_greatest(lifetime.live_after, coalesce((
          SELECT below.date - 3600000000
          FROM channel_messages AS below
          WHERE below.channel_id = anchor.channel_id
            AND below.local_id <= anchor.available_min_id
          ORDER BY below.local_id DESC
          LIMIT 1
      ), -9223372036854775808))
      AND p.local_id > anchor.available_min_id
      AND p.date <= sqlc.arg(tie_hi)
      AND (sqlc.arg(has_cursor) = false
           OR p.date < sqlc.arg(tie_lo)
           OR (3, p.channel_id, p.local_id)
               < (sqlc.arg(offset_peer_type), sqlc.arg(offset_peer_id), sqlc.arg(offset_id)))
      AND NOT EXISTS (
          SELECT 1 FROM query_terms AS q
          WHERE NOT EXISTS (
              SELECT 1 FROM _sqlite_channel_media_search_postings AS o
              WHERE o.channel_id = p.channel_id AND o.tag = p.tag AND o.lexeme = q.lexeme
                AND o.ttl_period = p.ttl_period AND o.date = p.date AND o.local_id = p.local_id
          )
      )
), posts AS (
    SELECT cm.date AS date,
           3 AS peer_type,
           cm.channel_id AS peer_id,
           cm.local_id AS msg_id
    FROM post_matches AS found
    CROSS JOIN channel_messages AS cm
    JOIN users AS viewer ON viewer.id = sqlc.arg(owner_id) AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = found.channel_id AND channel.deleted_at IS NULL
    WHERE cm.channel_id = found.channel_id
      AND cm.local_id = found.local_id
      AND cm.deleted = false
      AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
    ORDER BY cm.date DESC, cm.channel_id DESC, cm.local_id DESC
    LIMIT sqlc.arg(lim)
)
SELECT date, peer_type, peer_id, msg_id
FROM (SELECT * FROM owned UNION ALL SELECT * FROM posts) hits
ORDER BY date DESC, peer_type DESC, peer_id DESC, msg_id DESC
LIMIT sqlc.arg(lim);
