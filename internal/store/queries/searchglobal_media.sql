-- The searchGlobal media tabs: one page of hit keys for one filter, the union of
-- what messages.search matches in each of the caller's chats. Rows come from
-- three sources, each already filtered by a partial index on the message rows:
-- private chats by date across the account; basic groups the caller is in now,
-- per chat; channels the caller is an unbanned member of, per channel. So a page
-- costs the page and the number of chats, not the messages that do not match.
-- These queries take no text: SearchGlobalMediaText does.
--
-- Expired rows stay in the indexes until the sweeper deletes them, so no range
-- may walk them. A message lives for one of four periods and its expires_at is
-- date plus that period, so each source reads one range per lifetime, from the
-- oldest date still alive. Only the set-TTL notices carry a period without an
-- expiry, and they have neither a file nor a text to find.
--
-- tie_hi is an index bound, not only a tie break: without a cursor the caller
-- passes a date past every row.
--
-- A member whose history starts late has hidden posts below their floor, and a
-- date range alone cannot leave them out: a post's date is when its transaction
-- began and its id comes later, so dates run slightly out of id order.
-- channel_post_date_skews keeps the furthest a post has ever been dated behind
-- an earlier one, so no hidden post is dated more than that past the post the
-- member joined after (joined_end).
--
-- A lifetime whose oldest live date is no older than that post is read by date,
-- as for a member who sees all, above the floor. The only hidden posts in the
-- range are dated within one skew of its start, and no expired one is in it.
--
-- The other lifetimes, the one that never expires among them, are read in two
-- parts. Past joined_end every post is visible, so that part is read by date as
-- well, from the cursor down. The rest, up to joined_end and the cursor, is read
-- by id above the floor from partial indexes keyed by id, so no hidden post is
-- read however the dates fall. Every expired post there is dated within one skew
-- of the oldest live date. Those indexes hold local_id + 0, so that the range
-- can come from them only, never from the primary key with the kind filtered
-- afterwards.
--
-- The id range ends at a post dated more than one skew past that part, since
-- every later id is dated past the part. It is looked for 1, 2, 4 and so on ids
-- above the floor, so the range stays near the join whatever date the newest
-- posts carry. Within it the newest matching ids are taken first; no id can
-- outrank them once it is older than the oldest date among them by more than
-- the skew; and the ids above that bound are ordered by date.

-- name: SearchGlobalDocuments :many
WITH lifetimes AS (
    SELECT 0 AS ttl_period, '-infinity'::timestamptz AS live_after
    UNION ALL SELECT 86400, statement_timestamp() - make_interval(secs => 86400)
    UNION ALL SELECT 604800, statement_timestamp() - make_interval(secs => 604800)
    UNION ALL SELECT 2592000, statement_timestamp() - make_interval(secs => 2592000)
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
               FROM generate_series(0, 30) AS step (n)
               CROSS JOIN LATERAL (
                   SELECT post.local_id, post.date
                   FROM channel_messages AS post
                   WHERE post.channel_id = joined.channel_id
                     AND post.local_id >= joined.floor_id + (1::bigint << step.n)
                   ORDER BY post.local_id
                   LIMIT 1
               ) AS probe
               WHERE joined.floor_id + (1::bigint << step.n) <= joined.last_id
                 AND probe.date > least(sqlc.arg(tie_hi)::timestamptz, joined.joined_at + joined.skew) + joined.skew
               LIMIT 1
           ), 9223372036854775807) AS ceiling_id
    FROM (
        SELECT member.channel_id AS channel_id,
               member.available_min_id AS floor_id,
               coalesce(dated.skew, 0) * interval '1 microsecond' AS skew,
               floor_post.date AS joined_at,
               (
                   SELECT last_post.local_id
                   FROM channel_messages AS last_post
                   WHERE last_post.channel_id = member.channel_id
                   ORDER BY last_post.local_id DESC
                   LIMIT 1
               ) AS last_id
        FROM channel_participants AS member
        LEFT JOIN channel_post_date_skews AS dated ON dated.channel_id = member.channel_id
        LEFT JOIN LATERAL (
            SELECT post.date
            FROM channel_messages AS post
            WHERE post.channel_id = member.channel_id
              AND post.local_id >= member.available_min_id
            ORDER BY post.local_id
            LIMIT 1
        ) AS floor_post ON true
        WHERE member.user_id = sqlc.arg(owner_id)::bigint
          AND member.available_min_id > 0
    ) AS joined
), floored_spans AS (
    -- Per channel joined late, for the lifetimes that began before the join:
    -- the ids that can hold a hit dated up to joined_end.
    SELECT member.channel_id AS channel_id,
           lifetime.ttl_period AS ttl_period,
           lifetime.live_after AS live_after,
           late.skew AS skew,
           late.joined_end AS joined_end,
           member.available_min_id AS floor_id,
           late.ceiling_id AS ceiling_id
    FROM channel_participants AS member
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    JOIN late_joins AS late ON late.channel_id = member.channel_id
    CROSS JOIN lifetimes AS lifetime
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
      AND member.available_min_id > 0
      AND NOT coalesce(lifetime.live_after >= late.joined_at, false)
      AND (member.banned_until IS NULL OR member.banned_until <= now())
), private_hits AS (
    SELECT hit.date AS date,
           1::smallint AS peer_type,
           hit.peer_id AS peer_id,
           hit.local_id AS msg_id
    FROM lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT m.date, m.peer_id, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 1
          AND m.deleted = false
          AND (m.media_kinds & 2) <> 0
          AND m.ttl_period = lifetime.ttl_period
          AND m.date > lifetime.live_after
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND m.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR m.date < sqlc.arg(tie_lo)::timestamptz
               OR (1::smallint, m.peer_id, m.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY m.date DESC, m.peer_id DESC, m.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    ORDER BY hit.date DESC, hit.peer_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), group_hits AS (
    SELECT hit.date AS date,
           2::smallint AS peer_type,
           member.chat_id AS peer_id,
           hit.local_id AS msg_id
    FROM chat_participants AS member
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT m.date, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 2
          AND m.peer_id = member.chat_id
          AND m.deleted = false
          AND (m.media_kinds & 2) <> 0
          AND m.ttl_period = lifetime.ttl_period
          AND m.date > lifetime.live_after
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND m.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR m.date < sqlc.arg(tie_lo)::timestamptz
               OR (2::smallint, m.peer_id, m.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY m.date DESC, m.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
    ORDER BY hit.date DESC, member.chat_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), post_hits AS (
    SELECT hit.date AS date,
           3::smallint AS peer_type,
           member.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM channel_participants AS member
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    LEFT JOIN late_joins AS late ON late.channel_id = member.channel_id
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 2) <> 0
          AND cm.ttl_period = lifetime.ttl_period
          AND cm.date >= CASE
              WHEN member.available_min_id = 0 OR lifetime.live_after >= late.joined_at THEN lifetime.live_after
              ELSE late.joined_end + interval '1 microsecond'
          END
          AND cm.local_id + 0 > member.available_min_id
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          AND cm.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR cm.date < sqlc.arg(tie_lo)::timestamptz
               OR (3::smallint, cm.channel_id, cm.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY cm.date DESC, cm.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
      AND (member.banned_until IS NULL OR member.banned_until <= now())
    ORDER BY hit.date DESC, member.channel_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), floored_edges AS (
    -- The newest matching ids, then down to where no older id can outrank them.
    SELECT span.channel_id,
           span.ttl_period,
           span.live_after,
           span.ceiling_id,
           span.joined_end,
           CASE
               WHEN page.full_since IS NULL THEN span.floor_id
               ELSE greatest(span.floor_id, coalesce((
                   SELECT older.local_id
                   FROM channel_messages AS older
                   WHERE older.channel_id = span.channel_id
                     AND older.deleted = false
                     AND older.ttl_period = span.ttl_period
                     AND older.date < page.full_since - span.skew
                   ORDER BY older.date DESC, older.local_id DESC
                   LIMIT 1
               ), 0))
           END AS floor_id
    FROM floored_spans AS span
    CROSS JOIN LATERAL (
        SELECT CASE WHEN count(*) = sqlc.arg(lim)::int THEN min(newest.date) END AS full_since
        FROM (
            SELECT cm.date
            FROM channel_messages AS cm
            WHERE cm.channel_id = span.channel_id
              AND cm.deleted = false
              AND cm.action_type = 0
              AND (cm.media_kinds & 2) <> 0
              AND cm.ttl_period = span.ttl_period
              AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
              -- Not indexable: the ids carry these ranges, never a date index.
              AND cm.date + interval '0' >= span.live_after
              AND cm.date + interval '0' <= span.joined_end
              AND cm.date + interval '0' <= sqlc.arg(tie_hi)::timestamptz
              AND (sqlc.arg(has_cursor)::bool = false
                   OR cm.date + interval '0' < sqlc.arg(tie_lo)::timestamptz
                   OR (3::smallint, cm.channel_id, cm.local_id)
                       < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                          sqlc.arg(offset_id)::bigint))
              AND cm.local_id + 0 > span.floor_id
              AND cm.local_id + 0 <= span.ceiling_id
            ORDER BY cm.local_id + 0 DESC
            LIMIT sqlc.arg(lim)::int
        ) AS newest
    ) AS page
), floored_hits AS (
    SELECT hit.date AS date,
           3::smallint AS peer_type,
           edge.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM floored_edges AS edge
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = edge.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 2) <> 0
          AND cm.ttl_period = edge.ttl_period
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          -- Not indexable: the ids carry these ranges, never a date index.
          AND cm.date + interval '0' >= edge.live_after
          AND cm.date + interval '0' <= edge.joined_end
          AND cm.date + interval '0' <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR cm.date + interval '0' < sqlc.arg(tie_lo)::timestamptz
               OR (3::smallint, cm.channel_id, cm.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
          AND cm.local_id + 0 > edge.floor_id
          AND cm.local_id + 0 <= edge.ceiling_id
        ORDER BY cm.date + interval '0' DESC, cm.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    ORDER BY hit.date DESC, edge.channel_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
)
SELECT date, peer_type, peer_id, msg_id
FROM (
    SELECT * FROM private_hits
    UNION ALL
    SELECT * FROM group_hits
    UNION ALL
    SELECT * FROM post_hits
    UNION ALL
    SELECT * FROM floored_hits
) AS hits
ORDER BY date DESC, peer_type DESC, peer_id DESC, msg_id DESC
LIMIT sqlc.arg(lim)::int;

-- name: SearchGlobalPhotoVideos :many
WITH lifetimes AS (
    SELECT 0 AS ttl_period, '-infinity'::timestamptz AS live_after
    UNION ALL SELECT 86400, statement_timestamp() - make_interval(secs => 86400)
    UNION ALL SELECT 604800, statement_timestamp() - make_interval(secs => 604800)
    UNION ALL SELECT 2592000, statement_timestamp() - make_interval(secs => 2592000)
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
               FROM generate_series(0, 30) AS step (n)
               CROSS JOIN LATERAL (
                   SELECT post.local_id, post.date
                   FROM channel_messages AS post
                   WHERE post.channel_id = joined.channel_id
                     AND post.local_id >= joined.floor_id + (1::bigint << step.n)
                   ORDER BY post.local_id
                   LIMIT 1
               ) AS probe
               WHERE joined.floor_id + (1::bigint << step.n) <= joined.last_id
                 AND probe.date > least(sqlc.arg(tie_hi)::timestamptz, joined.joined_at + joined.skew) + joined.skew
               LIMIT 1
           ), 9223372036854775807) AS ceiling_id
    FROM (
        SELECT member.channel_id AS channel_id,
               member.available_min_id AS floor_id,
               coalesce(dated.skew, 0) * interval '1 microsecond' AS skew,
               floor_post.date AS joined_at,
               (
                   SELECT last_post.local_id
                   FROM channel_messages AS last_post
                   WHERE last_post.channel_id = member.channel_id
                   ORDER BY last_post.local_id DESC
                   LIMIT 1
               ) AS last_id
        FROM channel_participants AS member
        LEFT JOIN channel_post_date_skews AS dated ON dated.channel_id = member.channel_id
        LEFT JOIN LATERAL (
            SELECT post.date
            FROM channel_messages AS post
            WHERE post.channel_id = member.channel_id
              AND post.local_id >= member.available_min_id
            ORDER BY post.local_id
            LIMIT 1
        ) AS floor_post ON true
        WHERE member.user_id = sqlc.arg(owner_id)::bigint
          AND member.available_min_id > 0
    ) AS joined
), floored_spans AS (
    -- Per channel joined late, for the lifetimes that began before the join:
    -- the ids that can hold a hit dated up to joined_end.
    SELECT member.channel_id AS channel_id,
           lifetime.ttl_period AS ttl_period,
           lifetime.live_after AS live_after,
           late.skew AS skew,
           late.joined_end AS joined_end,
           member.available_min_id AS floor_id,
           late.ceiling_id AS ceiling_id
    FROM channel_participants AS member
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    JOIN late_joins AS late ON late.channel_id = member.channel_id
    CROSS JOIN lifetimes AS lifetime
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
      AND member.available_min_id > 0
      AND NOT coalesce(lifetime.live_after >= late.joined_at, false)
      AND (member.banned_until IS NULL OR member.banned_until <= now())
), photo_private_hits AS (
    SELECT hit.date AS date,
           1::smallint AS peer_type,
           hit.peer_id AS peer_id,
           hit.local_id AS msg_id
    FROM lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT m.date, m.peer_id, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 1
          AND m.deleted = false
          AND (m.media_kinds & 1) <> 0
          AND m.ttl_period = lifetime.ttl_period
          AND m.date > lifetime.live_after
          AND sqlc.arg(want_photo)::bool
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND m.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR m.date < sqlc.arg(tie_lo)::timestamptz
               OR (1::smallint, m.peer_id, m.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY m.date DESC, m.peer_id DESC, m.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    ORDER BY hit.date DESC, hit.peer_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), photo_group_hits AS (
    SELECT hit.date AS date,
           2::smallint AS peer_type,
           member.chat_id AS peer_id,
           hit.local_id AS msg_id
    FROM chat_participants AS member
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT m.date, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 2
          AND m.peer_id = member.chat_id
          AND m.deleted = false
          AND (m.media_kinds & 1) <> 0
          AND m.ttl_period = lifetime.ttl_period
          AND m.date > lifetime.live_after
          AND sqlc.arg(want_photo)::bool
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND m.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR m.date < sqlc.arg(tie_lo)::timestamptz
               OR (2::smallint, m.peer_id, m.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY m.date DESC, m.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
    ORDER BY hit.date DESC, member.chat_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), photo_post_hits AS (
    SELECT hit.date AS date,
           3::smallint AS peer_type,
           member.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM channel_participants AS member
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    LEFT JOIN late_joins AS late ON late.channel_id = member.channel_id
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 1) <> 0
          AND cm.ttl_period = lifetime.ttl_period
          AND cm.date >= CASE
              WHEN member.available_min_id = 0 OR lifetime.live_after >= late.joined_at THEN lifetime.live_after
              ELSE late.joined_end + interval '1 microsecond'
          END
          AND cm.local_id + 0 > member.available_min_id
          AND sqlc.arg(want_photo)::bool
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          AND cm.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR cm.date < sqlc.arg(tie_lo)::timestamptz
               OR (3::smallint, cm.channel_id, cm.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY cm.date DESC, cm.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
      AND (member.banned_until IS NULL OR member.banned_until <= now())
    ORDER BY hit.date DESC, member.channel_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), photo_floored_edges AS (
    -- The newest matching ids, then down to where no older id can outrank them.
    SELECT span.channel_id,
           span.ttl_period,
           span.live_after,
           span.ceiling_id,
           span.joined_end,
           CASE
               WHEN page.full_since IS NULL THEN span.floor_id
               ELSE greatest(span.floor_id, coalesce((
                   SELECT older.local_id
                   FROM channel_messages AS older
                   WHERE older.channel_id = span.channel_id
                     AND older.deleted = false
                     AND older.ttl_period = span.ttl_period
                     AND older.date < page.full_since - span.skew
                   ORDER BY older.date DESC, older.local_id DESC
                   LIMIT 1
               ), 0))
           END AS floor_id
    FROM floored_spans AS span
    CROSS JOIN LATERAL (
        SELECT CASE WHEN count(*) = sqlc.arg(lim)::int THEN min(newest.date) END AS full_since
        FROM (
            SELECT cm.date
            FROM channel_messages AS cm
            WHERE cm.channel_id = span.channel_id
              AND cm.deleted = false
              AND cm.action_type = 0
              AND (cm.media_kinds & 1) <> 0
              AND cm.ttl_period = span.ttl_period
              AND sqlc.arg(want_photo)::bool
              AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
              -- Not indexable: the ids carry these ranges, never a date index.
              AND cm.date + interval '0' >= span.live_after
              AND cm.date + interval '0' <= span.joined_end
              AND cm.date + interval '0' <= sqlc.arg(tie_hi)::timestamptz
              AND (sqlc.arg(has_cursor)::bool = false
                   OR cm.date + interval '0' < sqlc.arg(tie_lo)::timestamptz
                   OR (3::smallint, cm.channel_id, cm.local_id)
                       < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                          sqlc.arg(offset_id)::bigint))
              AND cm.local_id + 0 > span.floor_id
              AND cm.local_id + 0 <= span.ceiling_id
            ORDER BY cm.local_id + 0 DESC
            LIMIT sqlc.arg(lim)::int
        ) AS newest
    ) AS page
), photo_floored_hits AS (
    SELECT hit.date AS date,
           3::smallint AS peer_type,
           edge.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM photo_floored_edges AS edge
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = edge.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 1) <> 0
          AND cm.ttl_period = edge.ttl_period
          AND sqlc.arg(want_photo)::bool
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          -- Not indexable: the ids carry these ranges, never a date index.
          AND cm.date + interval '0' >= edge.live_after
          AND cm.date + interval '0' <= edge.joined_end
          AND cm.date + interval '0' <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR cm.date + interval '0' < sqlc.arg(tie_lo)::timestamptz
               OR (3::smallint, cm.channel_id, cm.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
          AND cm.local_id + 0 > edge.floor_id
          AND cm.local_id + 0 <= edge.ceiling_id
        ORDER BY cm.date + interval '0' DESC, cm.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    ORDER BY hit.date DESC, edge.channel_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), video_private_hits AS (
    SELECT hit.date AS date,
           1::smallint AS peer_type,
           hit.peer_id AS peer_id,
           hit.local_id AS msg_id
    FROM lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT m.date, m.peer_id, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 1
          AND m.deleted = false
          AND (m.media_kinds & 4) <> 0
          AND m.ttl_period = lifetime.ttl_period
          AND m.date > lifetime.live_after
          AND sqlc.arg(want_video)::bool
          AND (sqlc.arg(want_photo)::bool = false OR (m.media_kinds & 1) = 0)
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND m.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR m.date < sqlc.arg(tie_lo)::timestamptz
               OR (1::smallint, m.peer_id, m.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY m.date DESC, m.peer_id DESC, m.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    ORDER BY hit.date DESC, hit.peer_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), video_group_hits AS (
    SELECT hit.date AS date,
           2::smallint AS peer_type,
           member.chat_id AS peer_id,
           hit.local_id AS msg_id
    FROM chat_participants AS member
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT m.date, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 2
          AND m.peer_id = member.chat_id
          AND m.deleted = false
          AND (m.media_kinds & 4) <> 0
          AND m.ttl_period = lifetime.ttl_period
          AND m.date > lifetime.live_after
          AND sqlc.arg(want_video)::bool
          AND (sqlc.arg(want_photo)::bool = false OR (m.media_kinds & 1) = 0)
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND m.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR m.date < sqlc.arg(tie_lo)::timestamptz
               OR (2::smallint, m.peer_id, m.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY m.date DESC, m.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
    ORDER BY hit.date DESC, member.chat_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), video_post_hits AS (
    SELECT hit.date AS date,
           3::smallint AS peer_type,
           member.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM channel_participants AS member
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    LEFT JOIN late_joins AS late ON late.channel_id = member.channel_id
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 4) <> 0
          AND cm.ttl_period = lifetime.ttl_period
          AND cm.date >= CASE
              WHEN member.available_min_id = 0 OR lifetime.live_after >= late.joined_at THEN lifetime.live_after
              ELSE late.joined_end + interval '1 microsecond'
          END
          AND cm.local_id + 0 > member.available_min_id
          AND sqlc.arg(want_video)::bool
          AND (sqlc.arg(want_photo)::bool = false OR (cm.media_kinds & 1) = 0)
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          AND cm.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR cm.date < sqlc.arg(tie_lo)::timestamptz
               OR (3::smallint, cm.channel_id, cm.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY cm.date DESC, cm.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
      AND (member.banned_until IS NULL OR member.banned_until <= now())
    ORDER BY hit.date DESC, member.channel_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), video_floored_edges AS (
    -- The newest matching ids, then down to where no older id can outrank them.
    SELECT span.channel_id,
           span.ttl_period,
           span.live_after,
           span.ceiling_id,
           span.joined_end,
           CASE
               WHEN page.full_since IS NULL THEN span.floor_id
               ELSE greatest(span.floor_id, coalesce((
                   SELECT older.local_id
                   FROM channel_messages AS older
                   WHERE older.channel_id = span.channel_id
                     AND older.deleted = false
                     AND older.ttl_period = span.ttl_period
                     AND older.date < page.full_since - span.skew
                   ORDER BY older.date DESC, older.local_id DESC
                   LIMIT 1
               ), 0))
           END AS floor_id
    FROM floored_spans AS span
    CROSS JOIN LATERAL (
        SELECT CASE WHEN count(*) = sqlc.arg(lim)::int THEN min(newest.date) END AS full_since
        FROM (
            SELECT cm.date
            FROM channel_messages AS cm
            WHERE cm.channel_id = span.channel_id
              AND cm.deleted = false
              AND cm.action_type = 0
              AND (cm.media_kinds & 4) <> 0
              AND cm.ttl_period = span.ttl_period
              AND sqlc.arg(want_video)::bool
              AND (sqlc.arg(want_photo)::bool = false OR (cm.media_kinds & 1) = 0)
              AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
              -- Not indexable: the ids carry these ranges, never a date index.
              AND cm.date + interval '0' >= span.live_after
              AND cm.date + interval '0' <= span.joined_end
              AND cm.date + interval '0' <= sqlc.arg(tie_hi)::timestamptz
              AND (sqlc.arg(has_cursor)::bool = false
                   OR cm.date + interval '0' < sqlc.arg(tie_lo)::timestamptz
                   OR (3::smallint, cm.channel_id, cm.local_id)
                       < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                          sqlc.arg(offset_id)::bigint))
              AND cm.local_id + 0 > span.floor_id
              AND cm.local_id + 0 <= span.ceiling_id
            ORDER BY cm.local_id + 0 DESC
            LIMIT sqlc.arg(lim)::int
        ) AS newest
    ) AS page
), video_floored_hits AS (
    SELECT hit.date AS date,
           3::smallint AS peer_type,
           edge.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM video_floored_edges AS edge
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = edge.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 4) <> 0
          AND cm.ttl_period = edge.ttl_period
          AND sqlc.arg(want_video)::bool
          AND (sqlc.arg(want_photo)::bool = false OR (cm.media_kinds & 1) = 0)
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          -- Not indexable: the ids carry these ranges, never a date index.
          AND cm.date + interval '0' >= edge.live_after
          AND cm.date + interval '0' <= edge.joined_end
          AND cm.date + interval '0' <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR cm.date + interval '0' < sqlc.arg(tie_lo)::timestamptz
               OR (3::smallint, cm.channel_id, cm.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
          AND cm.local_id + 0 > edge.floor_id
          AND cm.local_id + 0 <= edge.ceiling_id
        ORDER BY cm.date + interval '0' DESC, cm.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    ORDER BY hit.date DESC, edge.channel_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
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
LIMIT sqlc.arg(lim)::int;

-- name: SearchGlobalGifs :many
WITH lifetimes AS (
    SELECT 0 AS ttl_period, '-infinity'::timestamptz AS live_after
    UNION ALL SELECT 86400, statement_timestamp() - make_interval(secs => 86400)
    UNION ALL SELECT 604800, statement_timestamp() - make_interval(secs => 604800)
    UNION ALL SELECT 2592000, statement_timestamp() - make_interval(secs => 2592000)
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
               FROM generate_series(0, 30) AS step (n)
               CROSS JOIN LATERAL (
                   SELECT post.local_id, post.date
                   FROM channel_messages AS post
                   WHERE post.channel_id = joined.channel_id
                     AND post.local_id >= joined.floor_id + (1::bigint << step.n)
                   ORDER BY post.local_id
                   LIMIT 1
               ) AS probe
               WHERE joined.floor_id + (1::bigint << step.n) <= joined.last_id
                 AND probe.date > least(sqlc.arg(tie_hi)::timestamptz, joined.joined_at + joined.skew) + joined.skew
               LIMIT 1
           ), 9223372036854775807) AS ceiling_id
    FROM (
        SELECT member.channel_id AS channel_id,
               member.available_min_id AS floor_id,
               coalesce(dated.skew, 0) * interval '1 microsecond' AS skew,
               floor_post.date AS joined_at,
               (
                   SELECT last_post.local_id
                   FROM channel_messages AS last_post
                   WHERE last_post.channel_id = member.channel_id
                   ORDER BY last_post.local_id DESC
                   LIMIT 1
               ) AS last_id
        FROM channel_participants AS member
        LEFT JOIN channel_post_date_skews AS dated ON dated.channel_id = member.channel_id
        LEFT JOIN LATERAL (
            SELECT post.date
            FROM channel_messages AS post
            WHERE post.channel_id = member.channel_id
              AND post.local_id >= member.available_min_id
            ORDER BY post.local_id
            LIMIT 1
        ) AS floor_post ON true
        WHERE member.user_id = sqlc.arg(owner_id)::bigint
          AND member.available_min_id > 0
    ) AS joined
), floored_spans AS (
    -- Per channel joined late, for the lifetimes that began before the join:
    -- the ids that can hold a hit dated up to joined_end.
    SELECT member.channel_id AS channel_id,
           lifetime.ttl_period AS ttl_period,
           lifetime.live_after AS live_after,
           late.skew AS skew,
           late.joined_end AS joined_end,
           member.available_min_id AS floor_id,
           late.ceiling_id AS ceiling_id
    FROM channel_participants AS member
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    JOIN late_joins AS late ON late.channel_id = member.channel_id
    CROSS JOIN lifetimes AS lifetime
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
      AND member.available_min_id > 0
      AND NOT coalesce(lifetime.live_after >= late.joined_at, false)
      AND (member.banned_until IS NULL OR member.banned_until <= now())
), private_hits AS (
    SELECT hit.date AS date,
           1::smallint AS peer_type,
           hit.peer_id AS peer_id,
           hit.local_id AS msg_id
    FROM lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT m.date, m.peer_id, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 1
          AND m.deleted = false
          AND (m.media_kinds & 8) <> 0
          AND m.ttl_period = lifetime.ttl_period
          AND m.date > lifetime.live_after
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND m.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR m.date < sqlc.arg(tie_lo)::timestamptz
               OR (1::smallint, m.peer_id, m.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY m.date DESC, m.peer_id DESC, m.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    ORDER BY hit.date DESC, hit.peer_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), group_hits AS (
    SELECT hit.date AS date,
           2::smallint AS peer_type,
           member.chat_id AS peer_id,
           hit.local_id AS msg_id
    FROM chat_participants AS member
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT m.date, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 2
          AND m.peer_id = member.chat_id
          AND m.deleted = false
          AND (m.media_kinds & 8) <> 0
          AND m.ttl_period = lifetime.ttl_period
          AND m.date > lifetime.live_after
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND m.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR m.date < sqlc.arg(tie_lo)::timestamptz
               OR (2::smallint, m.peer_id, m.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY m.date DESC, m.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
    ORDER BY hit.date DESC, member.chat_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), post_hits AS (
    SELECT hit.date AS date,
           3::smallint AS peer_type,
           member.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM channel_participants AS member
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    LEFT JOIN late_joins AS late ON late.channel_id = member.channel_id
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 8) <> 0
          AND cm.ttl_period = lifetime.ttl_period
          AND cm.date >= CASE
              WHEN member.available_min_id = 0 OR lifetime.live_after >= late.joined_at THEN lifetime.live_after
              ELSE late.joined_end + interval '1 microsecond'
          END
          AND cm.local_id + 0 > member.available_min_id
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          AND cm.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR cm.date < sqlc.arg(tie_lo)::timestamptz
               OR (3::smallint, cm.channel_id, cm.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY cm.date DESC, cm.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
      AND (member.banned_until IS NULL OR member.banned_until <= now())
    ORDER BY hit.date DESC, member.channel_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), floored_edges AS (
    -- The newest matching ids, then down to where no older id can outrank them.
    SELECT span.channel_id,
           span.ttl_period,
           span.live_after,
           span.ceiling_id,
           span.joined_end,
           CASE
               WHEN page.full_since IS NULL THEN span.floor_id
               ELSE greatest(span.floor_id, coalesce((
                   SELECT older.local_id
                   FROM channel_messages AS older
                   WHERE older.channel_id = span.channel_id
                     AND older.deleted = false
                     AND older.ttl_period = span.ttl_period
                     AND older.date < page.full_since - span.skew
                   ORDER BY older.date DESC, older.local_id DESC
                   LIMIT 1
               ), 0))
           END AS floor_id
    FROM floored_spans AS span
    CROSS JOIN LATERAL (
        SELECT CASE WHEN count(*) = sqlc.arg(lim)::int THEN min(newest.date) END AS full_since
        FROM (
            SELECT cm.date
            FROM channel_messages AS cm
            WHERE cm.channel_id = span.channel_id
              AND cm.deleted = false
              AND cm.action_type = 0
              AND (cm.media_kinds & 8) <> 0
              AND cm.ttl_period = span.ttl_period
              AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
              -- Not indexable: the ids carry these ranges, never a date index.
              AND cm.date + interval '0' >= span.live_after
              AND cm.date + interval '0' <= span.joined_end
              AND cm.date + interval '0' <= sqlc.arg(tie_hi)::timestamptz
              AND (sqlc.arg(has_cursor)::bool = false
                   OR cm.date + interval '0' < sqlc.arg(tie_lo)::timestamptz
                   OR (3::smallint, cm.channel_id, cm.local_id)
                       < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                          sqlc.arg(offset_id)::bigint))
              AND cm.local_id + 0 > span.floor_id
              AND cm.local_id + 0 <= span.ceiling_id
            ORDER BY cm.local_id + 0 DESC
            LIMIT sqlc.arg(lim)::int
        ) AS newest
    ) AS page
), floored_hits AS (
    SELECT hit.date AS date,
           3::smallint AS peer_type,
           edge.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM floored_edges AS edge
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = edge.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 8) <> 0
          AND cm.ttl_period = edge.ttl_period
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          -- Not indexable: the ids carry these ranges, never a date index.
          AND cm.date + interval '0' >= edge.live_after
          AND cm.date + interval '0' <= edge.joined_end
          AND cm.date + interval '0' <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR cm.date + interval '0' < sqlc.arg(tie_lo)::timestamptz
               OR (3::smallint, cm.channel_id, cm.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
          AND cm.local_id + 0 > edge.floor_id
          AND cm.local_id + 0 <= edge.ceiling_id
        ORDER BY cm.date + interval '0' DESC, cm.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    ORDER BY hit.date DESC, edge.channel_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
)
SELECT date, peer_type, peer_id, msg_id
FROM (
    SELECT * FROM private_hits
    UNION ALL
    SELECT * FROM group_hits
    UNION ALL
    SELECT * FROM post_hits
    UNION ALL
    SELECT * FROM floored_hits
) AS hits
ORDER BY date DESC, peer_type DESC, peer_id DESC, msg_id DESC
LIMIT sqlc.arg(lim)::int;

-- name: SearchGlobalVoices :many
WITH lifetimes AS (
    SELECT 0 AS ttl_period, '-infinity'::timestamptz AS live_after
    UNION ALL SELECT 86400, statement_timestamp() - make_interval(secs => 86400)
    UNION ALL SELECT 604800, statement_timestamp() - make_interval(secs => 604800)
    UNION ALL SELECT 2592000, statement_timestamp() - make_interval(secs => 2592000)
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
               FROM generate_series(0, 30) AS step (n)
               CROSS JOIN LATERAL (
                   SELECT post.local_id, post.date
                   FROM channel_messages AS post
                   WHERE post.channel_id = joined.channel_id
                     AND post.local_id >= joined.floor_id + (1::bigint << step.n)
                   ORDER BY post.local_id
                   LIMIT 1
               ) AS probe
               WHERE joined.floor_id + (1::bigint << step.n) <= joined.last_id
                 AND probe.date > least(sqlc.arg(tie_hi)::timestamptz, joined.joined_at + joined.skew) + joined.skew
               LIMIT 1
           ), 9223372036854775807) AS ceiling_id
    FROM (
        SELECT member.channel_id AS channel_id,
               member.available_min_id AS floor_id,
               coalesce(dated.skew, 0) * interval '1 microsecond' AS skew,
               floor_post.date AS joined_at,
               (
                   SELECT last_post.local_id
                   FROM channel_messages AS last_post
                   WHERE last_post.channel_id = member.channel_id
                   ORDER BY last_post.local_id DESC
                   LIMIT 1
               ) AS last_id
        FROM channel_participants AS member
        LEFT JOIN channel_post_date_skews AS dated ON dated.channel_id = member.channel_id
        LEFT JOIN LATERAL (
            SELECT post.date
            FROM channel_messages AS post
            WHERE post.channel_id = member.channel_id
              AND post.local_id >= member.available_min_id
            ORDER BY post.local_id
            LIMIT 1
        ) AS floor_post ON true
        WHERE member.user_id = sqlc.arg(owner_id)::bigint
          AND member.available_min_id > 0
    ) AS joined
), floored_spans AS (
    -- Per channel joined late, for the lifetimes that began before the join:
    -- the ids that can hold a hit dated up to joined_end.
    SELECT member.channel_id AS channel_id,
           lifetime.ttl_period AS ttl_period,
           lifetime.live_after AS live_after,
           late.skew AS skew,
           late.joined_end AS joined_end,
           member.available_min_id AS floor_id,
           late.ceiling_id AS ceiling_id
    FROM channel_participants AS member
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    JOIN late_joins AS late ON late.channel_id = member.channel_id
    CROSS JOIN lifetimes AS lifetime
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
      AND member.available_min_id > 0
      AND NOT coalesce(lifetime.live_after >= late.joined_at, false)
      AND (member.banned_until IS NULL OR member.banned_until <= now())
), private_hits AS (
    SELECT hit.date AS date,
           1::smallint AS peer_type,
           hit.peer_id AS peer_id,
           hit.local_id AS msg_id
    FROM lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT m.date, m.peer_id, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 1
          AND m.deleted = false
          AND (m.media_kinds & 48) <> 0
          AND m.ttl_period = lifetime.ttl_period
          AND m.date > lifetime.live_after
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND m.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR m.date < sqlc.arg(tie_lo)::timestamptz
               OR (1::smallint, m.peer_id, m.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY m.date DESC, m.peer_id DESC, m.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    ORDER BY hit.date DESC, hit.peer_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), group_hits AS (
    SELECT hit.date AS date,
           2::smallint AS peer_type,
           member.chat_id AS peer_id,
           hit.local_id AS msg_id
    FROM chat_participants AS member
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT m.date, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 2
          AND m.peer_id = member.chat_id
          AND m.deleted = false
          AND (m.media_kinds & 48) <> 0
          AND m.ttl_period = lifetime.ttl_period
          AND m.date > lifetime.live_after
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND m.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR m.date < sqlc.arg(tie_lo)::timestamptz
               OR (2::smallint, m.peer_id, m.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY m.date DESC, m.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
    ORDER BY hit.date DESC, member.chat_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), post_hits AS (
    SELECT hit.date AS date,
           3::smallint AS peer_type,
           member.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM channel_participants AS member
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    LEFT JOIN late_joins AS late ON late.channel_id = member.channel_id
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 48) <> 0
          AND cm.ttl_period = lifetime.ttl_period
          AND cm.date >= CASE
              WHEN member.available_min_id = 0 OR lifetime.live_after >= late.joined_at THEN lifetime.live_after
              ELSE late.joined_end + interval '1 microsecond'
          END
          AND cm.local_id + 0 > member.available_min_id
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          AND cm.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR cm.date < sqlc.arg(tie_lo)::timestamptz
               OR (3::smallint, cm.channel_id, cm.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY cm.date DESC, cm.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
      AND (member.banned_until IS NULL OR member.banned_until <= now())
    ORDER BY hit.date DESC, member.channel_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), floored_edges AS (
    -- The newest matching ids, then down to where no older id can outrank them.
    SELECT span.channel_id,
           span.ttl_period,
           span.live_after,
           span.ceiling_id,
           span.joined_end,
           CASE
               WHEN page.full_since IS NULL THEN span.floor_id
               ELSE greatest(span.floor_id, coalesce((
                   SELECT older.local_id
                   FROM channel_messages AS older
                   WHERE older.channel_id = span.channel_id
                     AND older.deleted = false
                     AND older.ttl_period = span.ttl_period
                     AND older.date < page.full_since - span.skew
                   ORDER BY older.date DESC, older.local_id DESC
                   LIMIT 1
               ), 0))
           END AS floor_id
    FROM floored_spans AS span
    CROSS JOIN LATERAL (
        SELECT CASE WHEN count(*) = sqlc.arg(lim)::int THEN min(newest.date) END AS full_since
        FROM (
            SELECT cm.date
            FROM channel_messages AS cm
            WHERE cm.channel_id = span.channel_id
              AND cm.deleted = false
              AND cm.action_type = 0
              AND (cm.media_kinds & 48) <> 0
              AND cm.ttl_period = span.ttl_period
              AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
              -- Not indexable: the ids carry these ranges, never a date index.
              AND cm.date + interval '0' >= span.live_after
              AND cm.date + interval '0' <= span.joined_end
              AND cm.date + interval '0' <= sqlc.arg(tie_hi)::timestamptz
              AND (sqlc.arg(has_cursor)::bool = false
                   OR cm.date + interval '0' < sqlc.arg(tie_lo)::timestamptz
                   OR (3::smallint, cm.channel_id, cm.local_id)
                       < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                          sqlc.arg(offset_id)::bigint))
              AND cm.local_id + 0 > span.floor_id
              AND cm.local_id + 0 <= span.ceiling_id
            ORDER BY cm.local_id + 0 DESC
            LIMIT sqlc.arg(lim)::int
        ) AS newest
    ) AS page
), floored_hits AS (
    SELECT hit.date AS date,
           3::smallint AS peer_type,
           edge.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM floored_edges AS edge
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = edge.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 48) <> 0
          AND cm.ttl_period = edge.ttl_period
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          -- Not indexable: the ids carry these ranges, never a date index.
          AND cm.date + interval '0' >= edge.live_after
          AND cm.date + interval '0' <= edge.joined_end
          AND cm.date + interval '0' <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR cm.date + interval '0' < sqlc.arg(tie_lo)::timestamptz
               OR (3::smallint, cm.channel_id, cm.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
          AND cm.local_id + 0 > edge.floor_id
          AND cm.local_id + 0 <= edge.ceiling_id
        ORDER BY cm.date + interval '0' DESC, cm.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    ORDER BY hit.date DESC, edge.channel_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
)
SELECT date, peer_type, peer_id, msg_id
FROM (
    SELECT * FROM private_hits
    UNION ALL
    SELECT * FROM group_hits
    UNION ALL
    SELECT * FROM post_hits
    UNION ALL
    SELECT * FROM floored_hits
) AS hits
ORDER BY date DESC, peer_type DESC, peer_id DESC, msg_id DESC
LIMIT sqlc.arg(lim)::int;

-- name: SearchGlobalMusic :many
WITH lifetimes AS (
    SELECT 0 AS ttl_period, '-infinity'::timestamptz AS live_after
    UNION ALL SELECT 86400, statement_timestamp() - make_interval(secs => 86400)
    UNION ALL SELECT 604800, statement_timestamp() - make_interval(secs => 604800)
    UNION ALL SELECT 2592000, statement_timestamp() - make_interval(secs => 2592000)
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
               FROM generate_series(0, 30) AS step (n)
               CROSS JOIN LATERAL (
                   SELECT post.local_id, post.date
                   FROM channel_messages AS post
                   WHERE post.channel_id = joined.channel_id
                     AND post.local_id >= joined.floor_id + (1::bigint << step.n)
                   ORDER BY post.local_id
                   LIMIT 1
               ) AS probe
               WHERE joined.floor_id + (1::bigint << step.n) <= joined.last_id
                 AND probe.date > least(sqlc.arg(tie_hi)::timestamptz, joined.joined_at + joined.skew) + joined.skew
               LIMIT 1
           ), 9223372036854775807) AS ceiling_id
    FROM (
        SELECT member.channel_id AS channel_id,
               member.available_min_id AS floor_id,
               coalesce(dated.skew, 0) * interval '1 microsecond' AS skew,
               floor_post.date AS joined_at,
               (
                   SELECT last_post.local_id
                   FROM channel_messages AS last_post
                   WHERE last_post.channel_id = member.channel_id
                   ORDER BY last_post.local_id DESC
                   LIMIT 1
               ) AS last_id
        FROM channel_participants AS member
        LEFT JOIN channel_post_date_skews AS dated ON dated.channel_id = member.channel_id
        LEFT JOIN LATERAL (
            SELECT post.date
            FROM channel_messages AS post
            WHERE post.channel_id = member.channel_id
              AND post.local_id >= member.available_min_id
            ORDER BY post.local_id
            LIMIT 1
        ) AS floor_post ON true
        WHERE member.user_id = sqlc.arg(owner_id)::bigint
          AND member.available_min_id > 0
    ) AS joined
), floored_spans AS (
    -- Per channel joined late, for the lifetimes that began before the join:
    -- the ids that can hold a hit dated up to joined_end.
    SELECT member.channel_id AS channel_id,
           lifetime.ttl_period AS ttl_period,
           lifetime.live_after AS live_after,
           late.skew AS skew,
           late.joined_end AS joined_end,
           member.available_min_id AS floor_id,
           late.ceiling_id AS ceiling_id
    FROM channel_participants AS member
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    JOIN late_joins AS late ON late.channel_id = member.channel_id
    CROSS JOIN lifetimes AS lifetime
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
      AND member.available_min_id > 0
      AND NOT coalesce(lifetime.live_after >= late.joined_at, false)
      AND (member.banned_until IS NULL OR member.banned_until <= now())
), private_hits AS (
    SELECT hit.date AS date,
           1::smallint AS peer_type,
           hit.peer_id AS peer_id,
           hit.local_id AS msg_id
    FROM lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT m.date, m.peer_id, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 1
          AND m.deleted = false
          AND (m.media_kinds & 64) <> 0
          AND m.ttl_period = lifetime.ttl_period
          AND m.date > lifetime.live_after
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND m.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR m.date < sqlc.arg(tie_lo)::timestamptz
               OR (1::smallint, m.peer_id, m.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY m.date DESC, m.peer_id DESC, m.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    ORDER BY hit.date DESC, hit.peer_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), group_hits AS (
    SELECT hit.date AS date,
           2::smallint AS peer_type,
           member.chat_id AS peer_id,
           hit.local_id AS msg_id
    FROM chat_participants AS member
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT m.date, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 2
          AND m.peer_id = member.chat_id
          AND m.deleted = false
          AND (m.media_kinds & 64) <> 0
          AND m.ttl_period = lifetime.ttl_period
          AND m.date > lifetime.live_after
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND m.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR m.date < sqlc.arg(tie_lo)::timestamptz
               OR (2::smallint, m.peer_id, m.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY m.date DESC, m.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
    ORDER BY hit.date DESC, member.chat_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), post_hits AS (
    SELECT hit.date AS date,
           3::smallint AS peer_type,
           member.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM channel_participants AS member
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    LEFT JOIN late_joins AS late ON late.channel_id = member.channel_id
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 64) <> 0
          AND cm.ttl_period = lifetime.ttl_period
          AND cm.date >= CASE
              WHEN member.available_min_id = 0 OR lifetime.live_after >= late.joined_at THEN lifetime.live_after
              ELSE late.joined_end + interval '1 microsecond'
          END
          AND cm.local_id + 0 > member.available_min_id
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          AND cm.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR cm.date < sqlc.arg(tie_lo)::timestamptz
               OR (3::smallint, cm.channel_id, cm.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY cm.date DESC, cm.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
      AND (member.banned_until IS NULL OR member.banned_until <= now())
    ORDER BY hit.date DESC, member.channel_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), floored_edges AS (
    -- The newest matching ids, then down to where no older id can outrank them.
    SELECT span.channel_id,
           span.ttl_period,
           span.live_after,
           span.ceiling_id,
           span.joined_end,
           CASE
               WHEN page.full_since IS NULL THEN span.floor_id
               ELSE greatest(span.floor_id, coalesce((
                   SELECT older.local_id
                   FROM channel_messages AS older
                   WHERE older.channel_id = span.channel_id
                     AND older.deleted = false
                     AND older.ttl_period = span.ttl_period
                     AND older.date < page.full_since - span.skew
                   ORDER BY older.date DESC, older.local_id DESC
                   LIMIT 1
               ), 0))
           END AS floor_id
    FROM floored_spans AS span
    CROSS JOIN LATERAL (
        SELECT CASE WHEN count(*) = sqlc.arg(lim)::int THEN min(newest.date) END AS full_since
        FROM (
            SELECT cm.date
            FROM channel_messages AS cm
            WHERE cm.channel_id = span.channel_id
              AND cm.deleted = false
              AND cm.action_type = 0
              AND (cm.media_kinds & 64) <> 0
              AND cm.ttl_period = span.ttl_period
              AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
              -- Not indexable: the ids carry these ranges, never a date index.
              AND cm.date + interval '0' >= span.live_after
              AND cm.date + interval '0' <= span.joined_end
              AND cm.date + interval '0' <= sqlc.arg(tie_hi)::timestamptz
              AND (sqlc.arg(has_cursor)::bool = false
                   OR cm.date + interval '0' < sqlc.arg(tie_lo)::timestamptz
                   OR (3::smallint, cm.channel_id, cm.local_id)
                       < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                          sqlc.arg(offset_id)::bigint))
              AND cm.local_id + 0 > span.floor_id
              AND cm.local_id + 0 <= span.ceiling_id
            ORDER BY cm.local_id + 0 DESC
            LIMIT sqlc.arg(lim)::int
        ) AS newest
    ) AS page
), floored_hits AS (
    SELECT hit.date AS date,
           3::smallint AS peer_type,
           edge.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM floored_edges AS edge
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = edge.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 64) <> 0
          AND cm.ttl_period = edge.ttl_period
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          -- Not indexable: the ids carry these ranges, never a date index.
          AND cm.date + interval '0' >= edge.live_after
          AND cm.date + interval '0' <= edge.joined_end
          AND cm.date + interval '0' <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR cm.date + interval '0' < sqlc.arg(tie_lo)::timestamptz
               OR (3::smallint, cm.channel_id, cm.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
          AND cm.local_id + 0 > edge.floor_id
          AND cm.local_id + 0 <= edge.ceiling_id
        ORDER BY cm.date + interval '0' DESC, cm.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    ORDER BY hit.date DESC, edge.channel_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
)
SELECT date, peer_type, peer_id, msg_id
FROM (
    SELECT * FROM private_hits
    UNION ALL
    SELECT * FROM group_hits
    UNION ALL
    SELECT * FROM post_hits
    UNION ALL
    SELECT * FROM floored_hits
) AS hits
ORDER BY date DESC, peer_type DESC, peer_id DESC, msg_id DESC
LIMIT sqlc.arg(lim)::int;

-- name: SearchGlobalLinks :many
WITH lifetimes AS (
    SELECT 0 AS ttl_period, '-infinity'::timestamptz AS live_after
    UNION ALL SELECT 86400, statement_timestamp() - make_interval(secs => 86400)
    UNION ALL SELECT 604800, statement_timestamp() - make_interval(secs => 604800)
    UNION ALL SELECT 2592000, statement_timestamp() - make_interval(secs => 2592000)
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
               FROM generate_series(0, 30) AS step (n)
               CROSS JOIN LATERAL (
                   SELECT post.local_id, post.date
                   FROM channel_messages AS post
                   WHERE post.channel_id = joined.channel_id
                     AND post.local_id >= joined.floor_id + (1::bigint << step.n)
                   ORDER BY post.local_id
                   LIMIT 1
               ) AS probe
               WHERE joined.floor_id + (1::bigint << step.n) <= joined.last_id
                 AND probe.date > least(sqlc.arg(tie_hi)::timestamptz, joined.joined_at + joined.skew) + joined.skew
               LIMIT 1
           ), 9223372036854775807) AS ceiling_id
    FROM (
        SELECT member.channel_id AS channel_id,
               member.available_min_id AS floor_id,
               coalesce(dated.skew, 0) * interval '1 microsecond' AS skew,
               floor_post.date AS joined_at,
               (
                   SELECT last_post.local_id
                   FROM channel_messages AS last_post
                   WHERE last_post.channel_id = member.channel_id
                   ORDER BY last_post.local_id DESC
                   LIMIT 1
               ) AS last_id
        FROM channel_participants AS member
        LEFT JOIN channel_post_date_skews AS dated ON dated.channel_id = member.channel_id
        LEFT JOIN LATERAL (
            SELECT post.date
            FROM channel_messages AS post
            WHERE post.channel_id = member.channel_id
              AND post.local_id >= member.available_min_id
            ORDER BY post.local_id
            LIMIT 1
        ) AS floor_post ON true
        WHERE member.user_id = sqlc.arg(owner_id)::bigint
          AND member.available_min_id > 0
    ) AS joined
), floored_spans AS (
    -- Per channel joined late, for the lifetimes that began before the join:
    -- the ids that can hold a hit dated up to joined_end.
    SELECT member.channel_id AS channel_id,
           lifetime.ttl_period AS ttl_period,
           lifetime.live_after AS live_after,
           late.skew AS skew,
           late.joined_end AS joined_end,
           member.available_min_id AS floor_id,
           late.ceiling_id AS ceiling_id
    FROM channel_participants AS member
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    JOIN late_joins AS late ON late.channel_id = member.channel_id
    CROSS JOIN lifetimes AS lifetime
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
      AND member.available_min_id > 0
      AND NOT coalesce(lifetime.live_after >= late.joined_at, false)
      AND (member.banned_until IS NULL OR member.banned_until <= now())
), private_hits AS (
    SELECT hit.date AS date,
           1::smallint AS peer_type,
           hit.peer_id AS peer_id,
           hit.local_id AS msg_id
    FROM lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT m.date, m.peer_id, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 1
          AND m.deleted = false
          AND m.message ~* '(^|[^[:alnum:]_@])(([[:alpha:]][[:alnum:]+.-]*://|www[.])[^[:space:]]+|[[:alnum:]-]+[.][[:alpha:]]{2,}(:[0-9]{1,5})?(/[[:graph:]]*)?)' -- noqa: LT05
          AND m.ttl_period = lifetime.ttl_period
          AND m.date > lifetime.live_after
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND m.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR m.date < sqlc.arg(tie_lo)::timestamptz
               OR (1::smallint, m.peer_id, m.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY m.date DESC, m.peer_id DESC, m.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    ORDER BY hit.date DESC, hit.peer_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), group_hits AS (
    SELECT hit.date AS date,
           2::smallint AS peer_type,
           member.chat_id AS peer_id,
           hit.local_id AS msg_id
    FROM chat_participants AS member
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT m.date, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 2
          AND m.peer_id = member.chat_id
          AND m.deleted = false
          AND m.message ~* '(^|[^[:alnum:]_@])(([[:alpha:]][[:alnum:]+.-]*://|www[.])[^[:space:]]+|[[:alnum:]-]+[.][[:alpha:]]{2,}(:[0-9]{1,5})?(/[[:graph:]]*)?)' -- noqa: LT05
          AND m.ttl_period = lifetime.ttl_period
          AND m.date > lifetime.live_after
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND m.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR m.date < sqlc.arg(tie_lo)::timestamptz
               OR (2::smallint, m.peer_id, m.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY m.date DESC, m.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
    ORDER BY hit.date DESC, member.chat_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), post_hits AS (
    SELECT hit.date AS date,
           3::smallint AS peer_type,
           member.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM channel_participants AS member
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    LEFT JOIN late_joins AS late ON late.channel_id = member.channel_id
    CROSS JOIN lifetimes AS lifetime
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND cm.message ~* '(^|[^[:alnum:]_@])(([[:alpha:]][[:alnum:]+.-]*://|www[.])[^[:space:]]+|[[:alnum:]-]+[.][[:alpha:]]{2,}(:[0-9]{1,5})?(/[[:graph:]]*)?)' -- noqa: LT05
          AND cm.ttl_period = lifetime.ttl_period
          AND cm.date >= CASE
              WHEN member.available_min_id = 0 OR lifetime.live_after >= late.joined_at THEN lifetime.live_after
              ELSE late.joined_end + interval '1 microsecond'
          END
          AND cm.local_id + 0 > member.available_min_id
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          AND cm.date <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR cm.date < sqlc.arg(tie_lo)::timestamptz
               OR (3::smallint, cm.channel_id, cm.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
        ORDER BY cm.date DESC, cm.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    WHERE member.user_id = sqlc.arg(owner_id)::bigint
      AND (member.banned_until IS NULL OR member.banned_until <= now())
    ORDER BY hit.date DESC, member.channel_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
), floored_edges AS (
    -- The newest matching ids, then down to where no older id can outrank them.
    SELECT span.channel_id,
           span.ttl_period,
           span.live_after,
           span.ceiling_id,
           span.joined_end,
           CASE
               WHEN page.full_since IS NULL THEN span.floor_id
               ELSE greatest(span.floor_id, coalesce((
                   SELECT older.local_id
                   FROM channel_messages AS older
                   WHERE older.channel_id = span.channel_id
                     AND older.deleted = false
                     AND older.ttl_period = span.ttl_period
                     AND older.date < page.full_since - span.skew
                   ORDER BY older.date DESC, older.local_id DESC
                   LIMIT 1
               ), 0))
           END AS floor_id
    FROM floored_spans AS span
    CROSS JOIN LATERAL (
        SELECT CASE WHEN count(*) = sqlc.arg(lim)::int THEN min(newest.date) END AS full_since
        FROM (
            SELECT cm.date
            FROM channel_messages AS cm
            WHERE cm.channel_id = span.channel_id
              AND cm.deleted = false
              AND cm.action_type = 0
              AND cm.message ~* '(^|[^[:alnum:]_@])(([[:alpha:]][[:alnum:]+.-]*://|www[.])[^[:space:]]+|[[:alnum:]-]+[.][[:alpha:]]{2,}(:[0-9]{1,5})?(/[[:graph:]]*)?)' -- noqa: LT05
              AND cm.ttl_period = span.ttl_period
              AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
              -- Not indexable: the ids carry these ranges, never a date index.
              AND cm.date + interval '0' >= span.live_after
              AND cm.date + interval '0' <= span.joined_end
              AND cm.date + interval '0' <= sqlc.arg(tie_hi)::timestamptz
              AND (sqlc.arg(has_cursor)::bool = false
                   OR cm.date + interval '0' < sqlc.arg(tie_lo)::timestamptz
                   OR (3::smallint, cm.channel_id, cm.local_id)
                       < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                          sqlc.arg(offset_id)::bigint))
              AND cm.local_id + 0 > span.floor_id
              AND cm.local_id + 0 <= span.ceiling_id
            ORDER BY cm.local_id + 0 DESC
            LIMIT sqlc.arg(lim)::int
        ) AS newest
    ) AS page
), floored_hits AS (
    SELECT hit.date AS date,
           3::smallint AS peer_type,
           edge.channel_id AS peer_id,
           hit.local_id AS msg_id
    FROM floored_edges AS edge
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = edge.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND cm.message ~* '(^|[^[:alnum:]_@])(([[:alpha:]][[:alnum:]+.-]*://|www[.])[^[:space:]]+|[[:alnum:]-]+[.][[:alpha:]]{2,}(:[0-9]{1,5})?(/[[:graph:]]*)?)' -- noqa: LT05
          AND cm.ttl_period = edge.ttl_period
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          -- Not indexable: the ids carry these ranges, never a date index.
          AND cm.date + interval '0' >= edge.live_after
          AND cm.date + interval '0' <= edge.joined_end
          AND cm.date + interval '0' <= sqlc.arg(tie_hi)::timestamptz
          AND (sqlc.arg(has_cursor)::bool = false
               OR cm.date + interval '0' < sqlc.arg(tie_lo)::timestamptz
               OR (3::smallint, cm.channel_id, cm.local_id)
                   < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                      sqlc.arg(offset_id)::bigint))
          AND cm.local_id + 0 > edge.floor_id
          AND cm.local_id + 0 <= edge.ceiling_id
        ORDER BY cm.date + interval '0' DESC, cm.local_id DESC
        LIMIT sqlc.arg(lim)::int
    ) AS hit
    ORDER BY hit.date DESC, edge.channel_id DESC, hit.local_id DESC
    LIMIT sqlc.arg(lim)::int
)
SELECT date, peer_type, peer_id, msg_id
FROM (
    SELECT * FROM private_hits
    UNION ALL
    SELECT * FROM group_hits
    UNION ALL
    SELECT * FROM post_hits
    UNION ALL
    SELECT * FROM floored_hits
) AS hits
ORDER BY date DESC, peer_type DESC, peer_id DESC, msg_id DESC
LIMIT sqlc.arg(lim)::int;

-- SearchGlobalMediaText is the media tabs' page with a text, for any filter:
-- tags holds the filter, or photo and video. It looks its keys up together in
-- the GIN index of each message table, so it reads the rows that have every
-- word and one of the tags, and no other message: not the caller's media
-- without the words, not other accounts', not basic groups the caller left,
-- not messages that expired before today, and no post below the caller's history
-- floor. A channel joined late takes at most 120 keys, the blocks of post ids
-- after the floor, however long it is. It reads every such row to order them, as
-- the text search without a filter does.
--
-- The index expressions must stay as the index states them.
-- name: SearchGlobalMediaText :many
WITH owned AS (
    SELECT m.date AS date,
           m.peer_type AS peer_type,
           m.peer_id AS peer_id,
           m.local_id AS msg_id
    FROM messages AS m
    WHERE message_media_scope(m.owner_id, m.peer_type, m.peer_id) && ARRAY(
              SELECT sqlc.arg(owner_id)::bigint::text || ':0'
              UNION ALL
              SELECT sqlc.arg(owner_id)::bigint::text || ':' || cp.chat_id::text
              FROM chat_participants AS cp
              WHERE cp.user_id = sqlc.arg(owner_id)::bigint
          )
      AND message_media_tags(m.media_kinds, m.message) && sqlc.arg(tags)::int[]
      AND message_media_expiry_day(m.expires_at) && ARRAY(
          SELECT 0
          UNION ALL
          SELECT generate_series(today.day, today.day + 31)
          FROM (SELECT floor(extract(EPOCH FROM statement_timestamp()) / 86400)::int AS day) AS today
      )
      AND tsvector_to_array(m.message_tsv) @> tsvector_to_array(to_tsvector('simple', sqlc.arg(query)::text))
      AND cardinality(tsvector_to_array(to_tsvector('simple', sqlc.arg(query)::text))) > 0
      AND m.deleted = false
      AND (m.media_kinds <> 0 OR m.message ~* '(^|[^[:alnum:]_@])(([[:alpha:]][[:alnum:]+.-]*://|www[.])[^[:space:]]+|[[:alnum:]-]+[.][[:alpha:]]{2,}(:[0-9]{1,5})?(/[[:graph:]]*)?)') -- noqa: LT05
      -- Not indexable: the scope key above is what finds the owner's rows.
      AND m.owner_id + 0 = sqlc.arg(owner_id)::bigint
      AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
      AND m.date <= sqlc.arg(tie_hi)::timestamptz
      AND (sqlc.arg(has_cursor)::bool = false
           OR m.date < sqlc.arg(tie_lo)::timestamptz
           OR (m.peer_type, m.peer_id, m.local_id)
               < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                  sqlc.arg(offset_id)::bigint))
    ORDER BY m.date DESC, m.peer_type DESC, m.peer_id DESC, m.local_id DESC
    LIMIT sqlc.arg(lim)::int
), post_matches AS MATERIALIZED (
    SELECT cm.date, cm.channel_id, cm.local_id
    FROM channel_messages AS cm
    WHERE channel_media_scope(cm.channel_id, cm.local_id) && ARRAY(
              SELECT member.channel_id::text
              FROM channel_participants AS member
          WHERE member.user_id = sqlc.arg(owner_id)::bigint
            AND (member.banned_until IS NULL OR member.banned_until <= now())
                AND member.available_min_id = 0
              UNION ALL
              SELECT member.channel_id::text || ':' || level.number::text || ':' || block.number::text
              FROM channel_participants AS member
              JOIN channel_state AS state ON state.channel_id = member.channel_id
              CROSS JOIN generate_series(0, 7) AS level (number)
              CROSS JOIN LATERAL generate_series(
                  (member.available_min_id >> (4 * level.number)) + 1,
                  least(
                      (member.available_min_id >> (4 * level.number)) | 15,
                      state.next_local_id >> (4 * level.number)
                  )
              ) AS block (number)
              WHERE member.user_id = sqlc.arg(owner_id)::bigint
                AND (member.banned_until IS NULL OR member.banned_until <= now())
                AND member.available_min_id > 0
          )
      AND message_media_tags(cm.media_kinds, cm.message) && sqlc.arg(tags)::int[]
      AND message_media_expiry_day(cm.expires_at) && ARRAY(
          SELECT 0
          UNION ALL
          SELECT generate_series(today.day, today.day + 31)
          FROM (SELECT floor(extract(EPOCH FROM statement_timestamp()) / 86400)::int AS day) AS today
      )
      AND tsvector_to_array(cm.message_tsv) @> tsvector_to_array(to_tsvector('simple', sqlc.arg(query)::text))
      AND cardinality(tsvector_to_array(to_tsvector('simple', sqlc.arg(query)::text))) > 0
      AND cm.deleted = false
      AND cm.action_type = 0
      AND (cm.media_kinds <> 0 OR cm.message ~* '(^|[^[:alnum:]_@])(([[:alpha:]][[:alnum:]+.-]*://|www[.])[^[:space:]]+|[[:alnum:]-]+[.][[:alpha:]]{2,}(:[0-9]{1,5})?(/[[:graph:]]*)?)') -- noqa: LT05
      AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
      AND cm.date <= sqlc.arg(tie_hi)::timestamptz
      AND (sqlc.arg(has_cursor)::bool = false
           OR cm.date < sqlc.arg(tie_lo)::timestamptz
           OR (3::smallint, cm.channel_id, cm.local_id)
               < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                  sqlc.arg(offset_id)::bigint))
), posts AS (
    SELECT pm.date AS date,
           3::smallint AS peer_type,
           pm.channel_id AS peer_id,
           pm.local_id AS msg_id
    FROM post_matches AS pm
    JOIN channel_participants AS member
      ON member.channel_id = pm.channel_id AND member.user_id = sqlc.arg(owner_id)::bigint
    JOIN users AS viewer ON viewer.id = member.user_id AND viewer.deleted_at IS NULL
    JOIN channels AS channel ON channel.id = member.channel_id AND channel.deleted_at IS NULL
    WHERE pm.local_id > member.available_min_id
      AND (member.banned_until IS NULL OR member.banned_until <= now())
    ORDER BY pm.date DESC, pm.channel_id DESC, pm.local_id DESC
    LIMIT sqlc.arg(lim)::int
)
SELECT date, peer_type, peer_id, msg_id
FROM (SELECT * FROM owned UNION ALL SELECT * FROM posts) AS hits
ORDER BY date DESC, peer_type DESC, peer_id DESC, msg_id DESC
LIMIT sqlc.arg(lim)::int;

-- SearchGlobalMediaMessages reads the bodies behind the owned keys of a media
-- page. Who may read them, and whether they still match, is settled again here:
-- an edit between the two reads can take away the link or a word.
-- name: SearchGlobalMediaMessages :many
SELECT * FROM messages AS m
WHERE m.owner_id = sqlc.arg(owner_id)::bigint
  AND m.local_id = ANY(sqlc.arg(local_ids)::bigint[])
  AND m.deleted = false
  AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
  AND (m.peer_type <> 2 OR EXISTS (
      SELECT 1 FROM chat_participants AS cp
      WHERE cp.chat_id = m.peer_id AND cp.user_id = m.owner_id
  ))
  AND message_media_tags(m.media_kinds, m.message) && sqlc.arg(tags)::int[]
  AND (sqlc.arg(query)::text = ''
       OR m.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)::text));

-- SearchGlobalMediaPosts is ChannelMessagesForMember for a media page: the same
-- gate, and the filter and the words checked again on the row it reads.
-- name: SearchGlobalMediaPosts :many
SELECT cm.channel_id, cm.local_id, cm.from_id, cm.date, cm.message, cm.edit_date, cm.deleted,
       cm.random_id, cm.grouped_id, cm.file_id, cm.sticker_document_id, cm.reply_to_msg_id,
       cm.action_type, cm.ttl_period,
       cm.post_author, cm.entities, cm.quote_text, cm.quote_entities, cm.quote_offset,
       cm.fwd_from_id, cm.fwd_date, cm.fwd_channel_id, cm.fwd_channel_post, cm.fwd_post_author
FROM channel_messages AS cm
JOIN channel_participants AS cp ON cp.channel_id = cm.channel_id AND cp.user_id = sqlc.arg(user_id)::bigint
JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
WHERE cm.channel_id = sqlc.arg(channel_id)::bigint
  AND cm.local_id = ANY(sqlc.arg(local_ids)::bigint[])
  AND cm.deleted = false
  AND cm.action_type = 0
  AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
  AND cm.local_id > cp.available_min_id
  AND (cp.banned_until IS NULL OR cp.banned_until <= now())
  AND EXISTS (
      SELECT 1 FROM channels AS c
      WHERE c.id = cm.channel_id AND c.deleted_at IS NULL
  )
  AND message_media_tags(cm.media_kinds, cm.message) && sqlc.arg(tags)::int[]
  AND (sqlc.arg(query)::text = ''
       OR cm.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)::text));
