-- name: SearchGlobalPhotoVideos :many
WITH lifetimes AS (
    SELECT 0 AS ttl_period, -9223372036854775808 AS live_after
    UNION ALL SELECT 86400, sqlite_now_unix_micros() - 86400000000
    UNION ALL SELECT 604800, sqlite_now_unix_micros() - 604800000000
    UNION ALL SELECT 2592000, sqlite_now_unix_micros() - 2592000000000
), gaps AS (
    SELECT 1 AS gap
    UNION ALL
    SELECT gap * 2 FROM gaps WHERE gap < 1073741824
), late_joins AS MATERIALIZED (
    -- Per channel joined late: the date of the post its history starts after, the
    -- last date a hidden post can have, and an id that ends the posts up to it
    -- and up to the cursor.
    SELECT joined.channel_id AS channel_id,
           joined.joined_at AS joined_at,
           joined.skew AS skew,
           joined.joined_at + joined.skew AS joined_end,
           coalesce((
               SELECT probe.local_id
               FROM gaps
               CROSS JOIN channel_messages AS probe
               WHERE joined.floor_id + gaps.gap <= joined.last_id
                 AND probe.rowid = (
                     SELECT post.rowid
                     FROM channel_messages AS post
                     WHERE post.channel_id = joined.channel_id
                       AND post.local_id >= joined.floor_id + gaps.gap
                     ORDER BY post.local_id
                     LIMIT 1
                 )
                 AND probe.date > min(sqlc.arg(tie_hi), joined.joined_at + joined.skew) + joined.skew
               LIMIT 1
           ), 9223372036854775807) AS ceiling_id
    FROM (
        SELECT member.channel_id AS channel_id,
               member.available_min_id + 0 AS floor_id,
               coalesce(dated.skew, 0) AS skew,
               (
                   SELECT floor_post.date
                   FROM channel_messages AS floor_post
                   WHERE floor_post.channel_id = member.channel_id
                     AND floor_post.local_id >= member.available_min_id
                   ORDER BY floor_post.local_id
                   LIMIT 1
               ) AS joined_at,
               (
                   SELECT last_post.local_id
                   FROM channel_messages AS last_post
                   WHERE last_post.channel_id = member.channel_id
                   ORDER BY last_post.local_id DESC
                   LIMIT 1
               ) AS last_id
        FROM channel_participants AS member
        LEFT JOIN channel_post_date_skews AS dated ON dated.channel_id = member.channel_id
        WHERE member.user_id = sqlc.arg(owner_id)
          AND member.available_min_id > 0
    ) AS joined
), floored_spans AS MATERIALIZED (
    -- Per channel joined late, for the lifetimes that began before the join:
    -- the ids that can hold a hit dated up to joined_end.
    SELECT member.channel_id AS channel_id,
           lifetime.ttl_period AS ttl_period,
           lifetime.live_after AS live_after,
           late.skew AS skew,
           late.joined_end AS joined_end,
           -- An expression, not the column: its affinity would keep the range off
           -- the index on local_id + 0.
           member.available_min_id + 0 AS floor_id,
           late.ceiling_id AS ceiling_id
    FROM channel_participants AS member
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    JOIN late_joins AS late ON late.channel_id = member.channel_id
    CROSS JOIN lifetimes AS lifetime
    WHERE member.user_id = sqlc.arg(owner_id)
      AND member.available_min_id > 0
      AND NOT coalesce(lifetime.live_after >= late.joined_at, false)
      AND (member.banned_until IS NULL OR member.banned_until <= sqlite_now_unix_micros())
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
    LEFT JOIN late_joins AS late ON late.channel_id = member.channel_id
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
            AND cm.date >= CASE
                WHEN member.available_min_id = 0 OR lifetime.live_after >= late.joined_at THEN lifetime.live_after
                ELSE late.joined_end + 1
            END
            AND cm.local_id + 0 > member.available_min_id
            AND sqlc.arg(want_photo)
            AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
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
), photo_floored_pages AS MATERIALIZED (
    -- The oldest date on a full page of the newest matching ids.
    SELECT span.channel_id,
           span.ttl_period,
           span.live_after,
           span.skew,
           span.floor_id,
           span.ceiling_id,
           span.joined_end,
           (
               SELECT CASE WHEN count(*) = sqlc.arg(lim) THEN min(newest.date) END
               FROM channel_messages AS newest
               WHERE newest.rowid IN (
                   SELECT cm.rowid
                   FROM channel_messages AS cm INDEXED BY channel_messages_photo_local_idx
                   WHERE cm.channel_id = span.channel_id
                     AND cm.deleted = false
                     AND cm.action_type = 0
                     AND (cm.media_kinds & 1) <> 0
                     AND cm.ttl_period = span.ttl_period
                     AND sqlc.arg(want_photo)
                     AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
                     AND cm.date >= span.live_after
                     AND cm.date <= span.joined_end
                     AND cm.date <= sqlc.arg(tie_hi)
                     AND (sqlc.arg(has_cursor) = false
                          OR cm.date < sqlc.arg(tie_lo)
                          OR (3, cm.channel_id, cm.local_id)
                              < (sqlc.arg(offset_peer_type), sqlc.arg(offset_peer_id),
                                 sqlc.arg(offset_id)))
                     AND cm.local_id + 0 > span.floor_id
                     AND cm.local_id + 0 <= span.ceiling_id
                   ORDER BY cm.local_id + 0 DESC
                   LIMIT sqlc.arg(lim)
               )
           ) AS full_since
    FROM floored_spans AS span
), photo_floored_edges AS MATERIALIZED (
    -- Down to where no older id can outrank that page.
    SELECT page.channel_id,
           page.ttl_period,
           page.live_after,
           page.ceiling_id,
           page.joined_end,
           CASE
               WHEN page.full_since IS NULL THEN page.floor_id
               ELSE sqlite_greatest(page.floor_id, coalesce((
                   SELECT older.local_id
                   FROM channel_messages AS older INDEXED BY channel_messages_history_date_idx
                   WHERE older.channel_id = page.channel_id
                     AND older.deleted = 0
                     AND older.ttl_period = page.ttl_period
                     AND older.date < page.full_since - page.skew
                   ORDER BY older.date DESC, older.local_id DESC
                   LIMIT 1
               ), 0))
           END AS floor_id
    FROM photo_floored_pages AS page
), photo_floored_hits AS (
    SELECT hit.date AS date,
           3 AS peer_type,
           hit.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM photo_floored_edges AS edge
    CROSS JOIN channel_messages AS hit
    WHERE hit.rowid IN (
          SELECT cm.rowid
          FROM channel_messages AS cm INDEXED BY channel_messages_photo_local_idx
          WHERE cm.channel_id = edge.channel_id
            AND cm.deleted = false
            AND cm.action_type = 0
            AND (cm.media_kinds & 1) <> 0
            AND cm.ttl_period = edge.ttl_period
            AND sqlc.arg(want_photo)
            AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
            AND cm.date >= edge.live_after
            AND cm.date <= edge.joined_end
            AND cm.date <= sqlc.arg(tie_hi)
            AND (sqlc.arg(has_cursor) = false
                 OR cm.date < sqlc.arg(tie_lo)
                 OR (3, cm.channel_id, cm.local_id)
                     < (sqlc.arg(offset_peer_type), sqlc.arg(offset_peer_id),
                        sqlc.arg(offset_id)))
            AND cm.local_id + 0 > edge.floor_id
            AND cm.local_id + 0 <= edge.ceiling_id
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
    LEFT JOIN late_joins AS late ON late.channel_id = member.channel_id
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
            AND cm.date >= CASE
                WHEN member.available_min_id = 0 OR lifetime.live_after >= late.joined_at THEN lifetime.live_after
                ELSE late.joined_end + 1
            END
            AND cm.local_id + 0 > member.available_min_id
            AND sqlc.arg(want_video)
            AND (sqlc.arg(want_photo) = false OR (cm.media_kinds & 1) = 0)
            AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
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
), video_floored_pages AS MATERIALIZED (
    -- The oldest date on a full page of the newest matching ids.
    SELECT span.channel_id,
           span.ttl_period,
           span.live_after,
           span.skew,
           span.floor_id,
           span.ceiling_id,
           span.joined_end,
           (
               SELECT CASE WHEN count(*) = sqlc.arg(lim) THEN min(newest.date) END
               FROM channel_messages AS newest
               WHERE newest.rowid IN (
                   SELECT cm.rowid
                   FROM channel_messages AS cm INDEXED BY channel_messages_video_local_idx
                   WHERE cm.channel_id = span.channel_id
                     AND cm.deleted = false
                     AND cm.action_type = 0
                     AND (cm.media_kinds & 4) <> 0
                     AND cm.ttl_period = span.ttl_period
                     AND sqlc.arg(want_video)
                     AND (sqlc.arg(want_photo) = false OR (cm.media_kinds & 1) = 0)
                     AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
                     AND cm.date >= span.live_after
                     AND cm.date <= span.joined_end
                     AND cm.date <= sqlc.arg(tie_hi)
                     AND (sqlc.arg(has_cursor) = false
                          OR cm.date < sqlc.arg(tie_lo)
                          OR (3, cm.channel_id, cm.local_id)
                              < (sqlc.arg(offset_peer_type), sqlc.arg(offset_peer_id),
                                 sqlc.arg(offset_id)))
                     AND cm.local_id + 0 > span.floor_id
                     AND cm.local_id + 0 <= span.ceiling_id
                   ORDER BY cm.local_id + 0 DESC
                   LIMIT sqlc.arg(lim)
               )
           ) AS full_since
    FROM floored_spans AS span
), video_floored_edges AS MATERIALIZED (
    -- Down to where no older id can outrank that page.
    SELECT page.channel_id,
           page.ttl_period,
           page.live_after,
           page.ceiling_id,
           page.joined_end,
           CASE
               WHEN page.full_since IS NULL THEN page.floor_id
               ELSE sqlite_greatest(page.floor_id, coalesce((
                   SELECT older.local_id
                   FROM channel_messages AS older INDEXED BY channel_messages_history_date_idx
                   WHERE older.channel_id = page.channel_id
                     AND older.deleted = 0
                     AND older.ttl_period = page.ttl_period
                     AND older.date < page.full_since - page.skew
                   ORDER BY older.date DESC, older.local_id DESC
                   LIMIT 1
               ), 0))
           END AS floor_id
    FROM video_floored_pages AS page
), video_floored_hits AS (
    SELECT hit.date AS date,
           3 AS peer_type,
           hit.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM video_floored_edges AS edge
    CROSS JOIN channel_messages AS hit
    WHERE hit.rowid IN (
          SELECT cm.rowid
          FROM channel_messages AS cm INDEXED BY channel_messages_video_local_idx
          WHERE cm.channel_id = edge.channel_id
            AND cm.deleted = false
            AND cm.action_type = 0
            AND (cm.media_kinds & 4) <> 0
            AND cm.ttl_period = edge.ttl_period
            AND sqlc.arg(want_video)
            AND (sqlc.arg(want_photo) = false OR (cm.media_kinds & 1) = 0)
            AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
            AND cm.date >= edge.live_after
            AND cm.date <= edge.joined_end
            AND cm.date <= sqlc.arg(tie_hi)
            AND (sqlc.arg(has_cursor) = false
                 OR cm.date < sqlc.arg(tie_lo)
                 OR (3, cm.channel_id, cm.local_id)
                     < (sqlc.arg(offset_peer_type), sqlc.arg(offset_peer_id),
                        sqlc.arg(offset_id)))
            AND cm.local_id + 0 > edge.floor_id
            AND cm.local_id + 0 <= edge.ceiling_id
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
    SELECT * FROM photo_floored_hits
    UNION ALL
    SELECT * FROM video_private_hits
    UNION ALL
    SELECT * FROM video_group_hits
    UNION ALL
    SELECT * FROM video_post_hits
    UNION ALL
    SELECT * FROM video_floored_hits
) AS hits
ORDER BY date DESC, peer_type DESC, peer_id DESC, msg_id DESC
LIMIT sqlc.arg(lim);
