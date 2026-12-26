-- name: SearchGlobalPhotoVideos :many
WITH lifetimes AS (
    SELECT 0 AS ttl_period, -9223372036854775808 AS live_after
    UNION ALL SELECT 86400, sqlite_now_unix_micros() - 86400000000
    UNION ALL SELECT 604800, sqlite_now_unix_micros() - 604800000000
    UNION ALL SELECT 2592000, sqlite_now_unix_micros() - 2592000000000
), photo_private_hits AS (
    SELECT hit.date AS date,
           1 AS peer_type,
           hit.peer_id AS peer_id,
           hit.local_id AS msg_id
    FROM lifetimes AS lifetime
    CROSS JOIN messages AS hit
    WHERE hit.rowid IN (
          SELECT m.rowid
          FROM messages AS m INDEXED BY messages_private_photo_idx
          WHERE m.owner_id = sqlc.arg(owner_id)
            AND m.peer_type = 1
            AND m.deleted = false
            AND (m.media_kinds & 1) <> 0
            AND m.ttl_period = lifetime.ttl_period
            AND m.date > lifetime.live_after
            AND sqlc.arg(want_photo)
            AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
            AND (sqlc.arg(query) = '' OR EXISTS (
                SELECT 1 FROM messages_search_fts
                WHERE messages_search_fts.rowid = m.rowid AND messages_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))
            ))
            AND m.date <= sqlc.arg(tie_hi)
            AND (sqlc.arg(has_cursor) = false
                 OR m.date < sqlc.arg(tie_lo)
                 OR (1, m.peer_id, m.local_id)
                     < (sqlc.arg(offset_peer_type), sqlc.arg(offset_peer_id),
                        sqlc.arg(offset_id)))
          ORDER BY m.date DESC, m.peer_id DESC, m.local_id DESC
          LIMIT sqlc.arg(lim)
      )
    ORDER BY hit.date DESC, hit.peer_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)
), photo_group_hits AS (
    SELECT hit.date AS date,
           2 AS peer_type,
           hit.peer_id AS peer_id,
           hit.local_id AS msg_id
    FROM chat_participants AS member
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN messages AS hit
    WHERE member.user_id = sqlc.arg(owner_id)
      AND hit.rowid IN (
          SELECT m.rowid
          FROM messages AS m INDEXED BY messages_group_photo_idx
          WHERE m.owner_id = sqlc.arg(owner_id)
            AND m.peer_type = 2
            AND m.peer_id = member.chat_id
            AND m.deleted = false
            AND (m.media_kinds & 1) <> 0
            AND m.ttl_period = lifetime.ttl_period
            AND m.date > lifetime.live_after
            AND sqlc.arg(want_photo)
            AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
            AND (sqlc.arg(query) = '' OR EXISTS (
                SELECT 1 FROM messages_search_fts
                WHERE messages_search_fts.rowid = m.rowid AND messages_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))
            ))
            AND m.date <= sqlc.arg(tie_hi)
            AND (sqlc.arg(has_cursor) = false
                 OR m.date < sqlc.arg(tie_lo)
                 OR (2, m.peer_id, m.local_id)
                     < (sqlc.arg(offset_peer_type), sqlc.arg(offset_peer_id),
                        sqlc.arg(offset_id)))
          ORDER BY m.date DESC, m.local_id DESC
          LIMIT sqlc.arg(lim)
      )
    ORDER BY hit.date DESC, hit.peer_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)
), photo_post_hits AS (
    SELECT hit.date AS date,
           3 AS peer_type,
           hit.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM channel_participants AS member
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN channel_messages AS hit
    WHERE member.user_id = sqlc.arg(owner_id)
      AND (member.banned_until IS NULL OR member.banned_until <= sqlite_now_unix_micros())
      AND hit.rowid IN (
          SELECT cm.rowid
          FROM channel_messages AS cm INDEXED BY channel_messages_photo_idx
          WHERE cm.channel_id = member.channel_id
            AND cm.deleted = false
            AND cm.action_type = 0
            AND (cm.media_kinds & 1) <> 0
            AND cm.ttl_period = lifetime.ttl_period
            AND cm.local_id > member.available_min_id
            AND cm.date >= sqlite_greatest(lifetime.live_after, coalesce((
                SELECT below.date - 3600000000
                FROM channel_messages AS below
                WHERE below.channel_id = member.channel_id
                  AND below.local_id <= member.available_min_id
                ORDER BY below.local_id DESC
                LIMIT 1
            ), -9223372036854775808))
            AND sqlc.arg(want_photo)
            AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
            AND (sqlc.arg(query) = '' OR EXISTS (
                SELECT 1 FROM channel_messages_search_fts
                WHERE channel_messages_search_fts.rowid = cm.rowid AND channel_messages_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))
            ))
            AND cm.date <= sqlc.arg(tie_hi)
            AND (sqlc.arg(has_cursor) = false
                 OR cm.date < sqlc.arg(tie_lo)
                 OR (3, cm.channel_id, cm.local_id)
                     < (sqlc.arg(offset_peer_type), sqlc.arg(offset_peer_id),
                        sqlc.arg(offset_id)))
          ORDER BY cm.date DESC, cm.local_id DESC
          LIMIT sqlc.arg(lim)
      )
    ORDER BY hit.date DESC, hit.channel_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)
), video_private_hits AS (
    SELECT hit.date AS date,
           1 AS peer_type,
           hit.peer_id AS peer_id,
           hit.local_id AS msg_id
    FROM lifetimes AS lifetime
    CROSS JOIN messages AS hit
    WHERE hit.rowid IN (
          SELECT m.rowid
          FROM messages AS m INDEXED BY messages_private_video_idx
          WHERE m.owner_id = sqlc.arg(owner_id)
            AND m.peer_type = 1
            AND m.deleted = false
            AND (m.media_kinds & 4) <> 0
            AND m.ttl_period = lifetime.ttl_period
            AND m.date > lifetime.live_after
            AND sqlc.arg(want_video)
            AND (sqlc.arg(want_photo) = false OR (m.media_kinds & 1) = 0)
            AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
            AND (sqlc.arg(query) = '' OR EXISTS (
                SELECT 1 FROM messages_search_fts
                WHERE messages_search_fts.rowid = m.rowid AND messages_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))
            ))
            AND m.date <= sqlc.arg(tie_hi)
            AND (sqlc.arg(has_cursor) = false
                 OR m.date < sqlc.arg(tie_lo)
                 OR (1, m.peer_id, m.local_id)
                     < (sqlc.arg(offset_peer_type), sqlc.arg(offset_peer_id),
                        sqlc.arg(offset_id)))
          ORDER BY m.date DESC, m.peer_id DESC, m.local_id DESC
          LIMIT sqlc.arg(lim)
      )
    ORDER BY hit.date DESC, hit.peer_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)
), video_group_hits AS (
    SELECT hit.date AS date,
           2 AS peer_type,
           hit.peer_id AS peer_id,
           hit.local_id AS msg_id
    FROM chat_participants AS member
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN messages AS hit
    WHERE member.user_id = sqlc.arg(owner_id)
      AND hit.rowid IN (
          SELECT m.rowid
          FROM messages AS m INDEXED BY messages_group_video_idx
          WHERE m.owner_id = sqlc.arg(owner_id)
            AND m.peer_type = 2
            AND m.peer_id = member.chat_id
            AND m.deleted = false
            AND (m.media_kinds & 4) <> 0
            AND m.ttl_period = lifetime.ttl_period
            AND m.date > lifetime.live_after
            AND sqlc.arg(want_video)
            AND (sqlc.arg(want_photo) = false OR (m.media_kinds & 1) = 0)
            AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
            AND (sqlc.arg(query) = '' OR EXISTS (
                SELECT 1 FROM messages_search_fts
                WHERE messages_search_fts.rowid = m.rowid AND messages_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))
            ))
            AND m.date <= sqlc.arg(tie_hi)
            AND (sqlc.arg(has_cursor) = false
                 OR m.date < sqlc.arg(tie_lo)
                 OR (2, m.peer_id, m.local_id)
                     < (sqlc.arg(offset_peer_type), sqlc.arg(offset_peer_id),
                        sqlc.arg(offset_id)))
          ORDER BY m.date DESC, m.local_id DESC
          LIMIT sqlc.arg(lim)
      )
    ORDER BY hit.date DESC, hit.peer_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)
), video_post_hits AS (
    SELECT hit.date AS date,
           3 AS peer_type,
           hit.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM channel_participants AS member
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN channel_messages AS hit
    WHERE member.user_id = sqlc.arg(owner_id)
      AND (member.banned_until IS NULL OR member.banned_until <= sqlite_now_unix_micros())
      AND hit.rowid IN (
          SELECT cm.rowid
          FROM channel_messages AS cm INDEXED BY channel_messages_video_idx
          WHERE cm.channel_id = member.channel_id
            AND cm.deleted = false
            AND cm.action_type = 0
            AND (cm.media_kinds & 4) <> 0
            AND cm.ttl_period = lifetime.ttl_period
            AND cm.local_id > member.available_min_id
            AND cm.date >= sqlite_greatest(lifetime.live_after, coalesce((
                SELECT below.date - 3600000000
                FROM channel_messages AS below
                WHERE below.channel_id = member.channel_id
                  AND below.local_id <= member.available_min_id
                ORDER BY below.local_id DESC
                LIMIT 1
            ), -9223372036854775808))
            AND sqlc.arg(want_video)
            AND (sqlc.arg(want_photo) = false OR (cm.media_kinds & 1) = 0)
            AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
            AND (sqlc.arg(query) = '' OR EXISTS (
                SELECT 1 FROM channel_messages_search_fts
                WHERE channel_messages_search_fts.rowid = cm.rowid AND channel_messages_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))
            ))
            AND cm.date <= sqlc.arg(tie_hi)
            AND (sqlc.arg(has_cursor) = false
                 OR cm.date < sqlc.arg(tie_lo)
                 OR (3, cm.channel_id, cm.local_id)
                     < (sqlc.arg(offset_peer_type), sqlc.arg(offset_peer_id),
                        sqlc.arg(offset_id)))
          ORDER BY cm.date DESC, cm.local_id DESC
          LIMIT sqlc.arg(lim)
      )
    ORDER BY hit.date DESC, hit.channel_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)
)
SELECT date, peer_type, peer_id, msg_id
FROM (
    SELECT * FROM photo_private_hits
    UNION ALL
    SELECT * FROM photo_group_hits
    UNION ALL
    SELECT * FROM photo_post_hits
    UNION ALL
    SELECT * FROM video_private_hits
    UNION ALL
    SELECT * FROM video_group_hits
    UNION ALL
    SELECT * FROM video_post_hits
) AS hits
ORDER BY date DESC, peer_type DESC, peer_id DESC, msg_id DESC
LIMIT sqlc.arg(lim);
