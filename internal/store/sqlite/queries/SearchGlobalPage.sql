-- name: SearchGlobalPage :many
WITH query_terms AS (
    SELECT CAST(value AS TEXT) AS lexeme
    FROM json_each(sqlite_search_terms_json(sqlc.arg(query)))
), owned_anchor AS (
    SELECT q.lexeme
    FROM query_terms AS q
    ORDER BY EXISTS (
        SELECT 1 FROM _sqlite_message_search_postings AS probe INDEXED BY _sqlite_message_search_postings_owner_lexeme_idx
        WHERE probe.owner_id = sqlc.arg(owner_id)
          AND probe.lexeme = q.lexeme
    ), q.lexeme
    LIMIT 1
), owned_candidates AS (
    SELECT p.owner_id, p.local_id
    FROM owned_anchor AS anchor
    CROSS JOIN _sqlite_message_search_postings AS p INDEXED BY _sqlite_message_search_postings_owner_lexeme_idx
    WHERE p.owner_id = sqlc.arg(owner_id)
      AND p.lexeme = anchor.lexeme
      AND (
          SELECT COUNT(*)
          FROM query_terms AS q
          WHERE EXISTS (
              SELECT 1 FROM _sqlite_message_search_postings AS matched
              WHERE matched.owner_id = p.owner_id
                AND matched.local_id = p.local_id
                AND matched.lexeme = q.lexeme
          )
      ) = (SELECT COUNT(*) FROM query_terms)
), channel_anchors AS (
    SELECT DISTINCT CAST(scope.value AS INTEGER) AS channel_id,
           (
               SELECT q.lexeme
               FROM query_terms AS q
               ORDER BY EXISTS (
                   SELECT 1 FROM _sqlite_channel_message_search_postings AS probe INDEXED BY _sqlite_channel_message_search_postings_channel_lexeme_idx
                   WHERE probe.channel_id = CAST(scope.value AS INTEGER)
                     AND probe.lexeme = q.lexeme
               ), q.lexeme
               LIMIT 1
           ) AS lexeme
    FROM json_each(sqlc.arg(channel_ids)) AS scope
    WHERE EXISTS (SELECT 1 FROM query_terms)
), channel_candidates AS (
    SELECT p.channel_id, p.local_id
    FROM channel_anchors AS anchor
    CROSS JOIN _sqlite_channel_message_search_postings AS p INDEXED BY _sqlite_channel_message_search_postings_channel_lexeme_idx
    WHERE p.channel_id = anchor.channel_id
      AND p.lexeme = anchor.lexeme
      AND (
          SELECT COUNT(*)
          FROM query_terms AS q
          WHERE EXISTS (
              SELECT 1 FROM _sqlite_channel_message_search_postings AS matched
              WHERE matched.channel_id = p.channel_id
                AND matched.local_id = p.local_id
                AND matched.lexeme = q.lexeme
          )
      ) = (SELECT COUNT(*) FROM query_terms)
), owned AS (
    SELECT m.date AS date,
           m.peer_type AS peer_type,
           m.peer_id AS peer_id,
           m.local_id AS msg_id
    FROM owned_candidates AS candidate
    JOIN messages AS m
      ON m.owner_id = candidate.owner_id
     AND m.local_id = candidate.local_id
    WHERE m.owner_id = sqlc.arg(owner_id)
      AND m.peer_type IN (1, 2)
      AND m.deleted = false
      AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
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
    FROM channel_candidates AS candidate
    JOIN channel_messages AS cm
      ON cm.channel_id = candidate.channel_id
     AND cm.local_id = candidate.local_id
    WHERE cm.channel_id IN (SELECT CAST(value AS INTEGER) FROM json_each(sqlc.arg(channel_ids)))
      AND cm.deleted = false
      AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
      AND cm.action_type = 0
      AND EXISTS (
          SELECT 1 FROM channel_participants cp
          JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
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
