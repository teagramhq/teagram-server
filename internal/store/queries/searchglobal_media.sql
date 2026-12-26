-- The searchGlobal media tabs: one page of hit keys for one filter, the union of
-- what messages.search matches in each of the caller's chats. Rows come from
-- three sources, each already filtered by a partial index on the message rows:
-- private chats by date across the account; basic groups the caller is in now,
-- one index range per chat; channels the caller is an unbanned member of, one
-- range per channel. So a page costs the page and the number of chats, not the
-- messages that do not match. With a text, matching also walks the caller's rows
-- of that kind that lack the words.
--
-- tie_hi is an index bound, not only a tie break: without a cursor the caller
-- passes a date past every row. A channel range stops an hour before the newest
-- post under the caller's history floor, so hidden history is never walked; the
-- hour covers a post dated by a transaction that waited to get its id.

-- name: SearchGlobalDocuments :many
WITH private_hits AS (
    SELECT m.date AS date,
           m.peer_type AS peer_type,
           m.peer_id AS peer_id,
           m.local_id AS msg_id
    FROM messages AS m
    WHERE m.owner_id = sqlc.arg(owner_id)::bigint
      AND m.peer_type = 1
      AND m.deleted = false
      AND (m.media_kinds & 2) <> 0
      AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
      AND (sqlc.arg(query)::text = ''
           OR m.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
      AND m.date <= sqlc.arg(tie_hi)::timestamptz
      AND (sqlc.arg(has_cursor)::bool = false
           OR m.date < sqlc.arg(tie_lo)::timestamptz
           OR (1::smallint, m.peer_id, m.local_id)
               < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                  sqlc.arg(offset_id)::bigint))
    ORDER BY m.date DESC, m.peer_id DESC, m.local_id DESC
    LIMIT sqlc.arg(lim)::int
), group_hits AS (
    SELECT hit.date AS date,
           2::smallint AS peer_type,
           member.chat_id AS peer_id,
           hit.local_id AS msg_id
    FROM chat_participants AS member
    CROSS JOIN LATERAL (
        SELECT m.date, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 2
          AND m.peer_id = member.chat_id
          AND m.deleted = false
          AND (m.media_kinds & 2) <> 0
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND (sqlc.arg(query)::text = ''
               OR m.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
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
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 2) <> 0
          AND cm.local_id > member.available_min_id
          AND cm.date >= coalesce((
              SELECT below.date - interval '1 hour'
              FROM channel_messages AS below
              WHERE below.channel_id = member.channel_id
                AND below.local_id <= member.available_min_id
              ORDER BY below.local_id DESC
              LIMIT 1
          ), '-infinity'::timestamptz)
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          AND (sqlc.arg(query)::text = ''
               OR cm.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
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
)
SELECT date, peer_type, peer_id, msg_id
FROM (
    SELECT * FROM private_hits
    UNION ALL
    SELECT * FROM group_hits
    UNION ALL
    SELECT * FROM post_hits
) AS hits
ORDER BY date DESC, peer_type DESC, peer_id DESC, msg_id DESC
LIMIT sqlc.arg(lim)::int;

-- name: SearchGlobalPhotoVideos :many
WITH photo_private_hits AS (
    SELECT m.date AS date,
           m.peer_type AS peer_type,
           m.peer_id AS peer_id,
           m.local_id AS msg_id
    FROM messages AS m
    WHERE m.owner_id = sqlc.arg(owner_id)::bigint
      AND m.peer_type = 1
      AND m.deleted = false
      AND (m.media_kinds & 1) <> 0
      AND sqlc.arg(want_photo)::bool
      AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
      AND (sqlc.arg(query)::text = ''
           OR m.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
      AND m.date <= sqlc.arg(tie_hi)::timestamptz
      AND (sqlc.arg(has_cursor)::bool = false
           OR m.date < sqlc.arg(tie_lo)::timestamptz
           OR (1::smallint, m.peer_id, m.local_id)
               < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                  sqlc.arg(offset_id)::bigint))
    ORDER BY m.date DESC, m.peer_id DESC, m.local_id DESC
    LIMIT sqlc.arg(lim)::int
), photo_group_hits AS (
    SELECT hit.date AS date,
           2::smallint AS peer_type,
           member.chat_id AS peer_id,
           hit.local_id AS msg_id
    FROM chat_participants AS member
    CROSS JOIN LATERAL (
        SELECT m.date, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 2
          AND m.peer_id = member.chat_id
          AND m.deleted = false
          AND (m.media_kinds & 1) <> 0
          AND sqlc.arg(want_photo)::bool
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND (sqlc.arg(query)::text = ''
               OR m.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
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
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 1) <> 0
          AND cm.local_id > member.available_min_id
          AND cm.date >= coalesce((
              SELECT below.date - interval '1 hour'
              FROM channel_messages AS below
              WHERE below.channel_id = member.channel_id
                AND below.local_id <= member.available_min_id
              ORDER BY below.local_id DESC
              LIMIT 1
          ), '-infinity'::timestamptz)
          AND sqlc.arg(want_photo)::bool
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          AND (sqlc.arg(query)::text = ''
               OR cm.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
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
), video_private_hits AS (
    SELECT m.date AS date,
           m.peer_type AS peer_type,
           m.peer_id AS peer_id,
           m.local_id AS msg_id
    FROM messages AS m
    WHERE m.owner_id = sqlc.arg(owner_id)::bigint
      AND m.peer_type = 1
      AND m.deleted = false
      AND (m.media_kinds & 4) <> 0
      AND sqlc.arg(want_video)::bool
      AND (sqlc.arg(want_photo)::bool = false OR (m.media_kinds & 1) = 0)
      AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
      AND (sqlc.arg(query)::text = ''
           OR m.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
      AND m.date <= sqlc.arg(tie_hi)::timestamptz
      AND (sqlc.arg(has_cursor)::bool = false
           OR m.date < sqlc.arg(tie_lo)::timestamptz
           OR (1::smallint, m.peer_id, m.local_id)
               < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                  sqlc.arg(offset_id)::bigint))
    ORDER BY m.date DESC, m.peer_id DESC, m.local_id DESC
    LIMIT sqlc.arg(lim)::int
), video_group_hits AS (
    SELECT hit.date AS date,
           2::smallint AS peer_type,
           member.chat_id AS peer_id,
           hit.local_id AS msg_id
    FROM chat_participants AS member
    CROSS JOIN LATERAL (
        SELECT m.date, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 2
          AND m.peer_id = member.chat_id
          AND m.deleted = false
          AND (m.media_kinds & 4) <> 0
          AND sqlc.arg(want_video)::bool
          AND (sqlc.arg(want_photo)::bool = false OR (m.media_kinds & 1) = 0)
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND (sqlc.arg(query)::text = ''
               OR m.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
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
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 4) <> 0
          AND cm.local_id > member.available_min_id
          AND cm.date >= coalesce((
              SELECT below.date - interval '1 hour'
              FROM channel_messages AS below
              WHERE below.channel_id = member.channel_id
                AND below.local_id <= member.available_min_id
              ORDER BY below.local_id DESC
              LIMIT 1
          ), '-infinity'::timestamptz)
          AND sqlc.arg(want_video)::bool
          AND (sqlc.arg(want_photo)::bool = false OR (cm.media_kinds & 1) = 0)
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          AND (sqlc.arg(query)::text = ''
               OR cm.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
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
LIMIT sqlc.arg(lim)::int;

-- name: SearchGlobalGifs :many
WITH private_hits AS (
    SELECT m.date AS date,
           m.peer_type AS peer_type,
           m.peer_id AS peer_id,
           m.local_id AS msg_id
    FROM messages AS m
    WHERE m.owner_id = sqlc.arg(owner_id)::bigint
      AND m.peer_type = 1
      AND m.deleted = false
      AND (m.media_kinds & 8) <> 0
      AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
      AND (sqlc.arg(query)::text = ''
           OR m.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
      AND m.date <= sqlc.arg(tie_hi)::timestamptz
      AND (sqlc.arg(has_cursor)::bool = false
           OR m.date < sqlc.arg(tie_lo)::timestamptz
           OR (1::smallint, m.peer_id, m.local_id)
               < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                  sqlc.arg(offset_id)::bigint))
    ORDER BY m.date DESC, m.peer_id DESC, m.local_id DESC
    LIMIT sqlc.arg(lim)::int
), group_hits AS (
    SELECT hit.date AS date,
           2::smallint AS peer_type,
           member.chat_id AS peer_id,
           hit.local_id AS msg_id
    FROM chat_participants AS member
    CROSS JOIN LATERAL (
        SELECT m.date, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 2
          AND m.peer_id = member.chat_id
          AND m.deleted = false
          AND (m.media_kinds & 8) <> 0
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND (sqlc.arg(query)::text = ''
               OR m.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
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
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 8) <> 0
          AND cm.local_id > member.available_min_id
          AND cm.date >= coalesce((
              SELECT below.date - interval '1 hour'
              FROM channel_messages AS below
              WHERE below.channel_id = member.channel_id
                AND below.local_id <= member.available_min_id
              ORDER BY below.local_id DESC
              LIMIT 1
          ), '-infinity'::timestamptz)
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          AND (sqlc.arg(query)::text = ''
               OR cm.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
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
)
SELECT date, peer_type, peer_id, msg_id
FROM (
    SELECT * FROM private_hits
    UNION ALL
    SELECT * FROM group_hits
    UNION ALL
    SELECT * FROM post_hits
) AS hits
ORDER BY date DESC, peer_type DESC, peer_id DESC, msg_id DESC
LIMIT sqlc.arg(lim)::int;

-- name: SearchGlobalVoices :many
WITH private_hits AS (
    SELECT m.date AS date,
           m.peer_type AS peer_type,
           m.peer_id AS peer_id,
           m.local_id AS msg_id
    FROM messages AS m
    WHERE m.owner_id = sqlc.arg(owner_id)::bigint
      AND m.peer_type = 1
      AND m.deleted = false
      AND (m.media_kinds & 48) <> 0
      AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
      AND (sqlc.arg(query)::text = ''
           OR m.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
      AND m.date <= sqlc.arg(tie_hi)::timestamptz
      AND (sqlc.arg(has_cursor)::bool = false
           OR m.date < sqlc.arg(tie_lo)::timestamptz
           OR (1::smallint, m.peer_id, m.local_id)
               < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                  sqlc.arg(offset_id)::bigint))
    ORDER BY m.date DESC, m.peer_id DESC, m.local_id DESC
    LIMIT sqlc.arg(lim)::int
), group_hits AS (
    SELECT hit.date AS date,
           2::smallint AS peer_type,
           member.chat_id AS peer_id,
           hit.local_id AS msg_id
    FROM chat_participants AS member
    CROSS JOIN LATERAL (
        SELECT m.date, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 2
          AND m.peer_id = member.chat_id
          AND m.deleted = false
          AND (m.media_kinds & 48) <> 0
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND (sqlc.arg(query)::text = ''
               OR m.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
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
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 48) <> 0
          AND cm.local_id > member.available_min_id
          AND cm.date >= coalesce((
              SELECT below.date - interval '1 hour'
              FROM channel_messages AS below
              WHERE below.channel_id = member.channel_id
                AND below.local_id <= member.available_min_id
              ORDER BY below.local_id DESC
              LIMIT 1
          ), '-infinity'::timestamptz)
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          AND (sqlc.arg(query)::text = ''
               OR cm.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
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
)
SELECT date, peer_type, peer_id, msg_id
FROM (
    SELECT * FROM private_hits
    UNION ALL
    SELECT * FROM group_hits
    UNION ALL
    SELECT * FROM post_hits
) AS hits
ORDER BY date DESC, peer_type DESC, peer_id DESC, msg_id DESC
LIMIT sqlc.arg(lim)::int;

-- name: SearchGlobalMusic :many
WITH private_hits AS (
    SELECT m.date AS date,
           m.peer_type AS peer_type,
           m.peer_id AS peer_id,
           m.local_id AS msg_id
    FROM messages AS m
    WHERE m.owner_id = sqlc.arg(owner_id)::bigint
      AND m.peer_type = 1
      AND m.deleted = false
      AND (m.media_kinds & 64) <> 0
      AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
      AND (sqlc.arg(query)::text = ''
           OR m.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
      AND m.date <= sqlc.arg(tie_hi)::timestamptz
      AND (sqlc.arg(has_cursor)::bool = false
           OR m.date < sqlc.arg(tie_lo)::timestamptz
           OR (1::smallint, m.peer_id, m.local_id)
               < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                  sqlc.arg(offset_id)::bigint))
    ORDER BY m.date DESC, m.peer_id DESC, m.local_id DESC
    LIMIT sqlc.arg(lim)::int
), group_hits AS (
    SELECT hit.date AS date,
           2::smallint AS peer_type,
           member.chat_id AS peer_id,
           hit.local_id AS msg_id
    FROM chat_participants AS member
    CROSS JOIN LATERAL (
        SELECT m.date, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 2
          AND m.peer_id = member.chat_id
          AND m.deleted = false
          AND (m.media_kinds & 64) <> 0
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND (sqlc.arg(query)::text = ''
               OR m.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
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
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND (cm.media_kinds & 64) <> 0
          AND cm.local_id > member.available_min_id
          AND cm.date >= coalesce((
              SELECT below.date - interval '1 hour'
              FROM channel_messages AS below
              WHERE below.channel_id = member.channel_id
                AND below.local_id <= member.available_min_id
              ORDER BY below.local_id DESC
              LIMIT 1
          ), '-infinity'::timestamptz)
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          AND (sqlc.arg(query)::text = ''
               OR cm.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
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
)
SELECT date, peer_type, peer_id, msg_id
FROM (
    SELECT * FROM private_hits
    UNION ALL
    SELECT * FROM group_hits
    UNION ALL
    SELECT * FROM post_hits
) AS hits
ORDER BY date DESC, peer_type DESC, peer_id DESC, msg_id DESC
LIMIT sqlc.arg(lim)::int;

-- name: SearchGlobalLinks :many
WITH private_hits AS (
    SELECT m.date AS date,
           m.peer_type AS peer_type,
           m.peer_id AS peer_id,
           m.local_id AS msg_id
    FROM messages AS m
    WHERE m.owner_id = sqlc.arg(owner_id)::bigint
      AND m.peer_type = 1
      AND m.deleted = false
      AND m.message ~* '(^|[^[:alnum:]_@])(([[:alpha:]][[:alnum:]+.-]*://|www[.])[^[:space:]]+|[[:alnum:]-]+[.][[:alpha:]]{2,}(:[0-9]{1,5})?(/[[:graph:]]*)?)' -- noqa: LT05
      AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
      AND (sqlc.arg(query)::text = ''
           OR m.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
      AND m.date <= sqlc.arg(tie_hi)::timestamptz
      AND (sqlc.arg(has_cursor)::bool = false
           OR m.date < sqlc.arg(tie_lo)::timestamptz
           OR (1::smallint, m.peer_id, m.local_id)
               < (sqlc.arg(offset_peer_type)::smallint, sqlc.arg(offset_peer_id)::bigint,
                  sqlc.arg(offset_id)::bigint))
    ORDER BY m.date DESC, m.peer_id DESC, m.local_id DESC
    LIMIT sqlc.arg(lim)::int
), group_hits AS (
    SELECT hit.date AS date,
           2::smallint AS peer_type,
           member.chat_id AS peer_id,
           hit.local_id AS msg_id
    FROM chat_participants AS member
    CROSS JOIN LATERAL (
        SELECT m.date, m.local_id
        FROM messages AS m
        WHERE m.owner_id = sqlc.arg(owner_id)::bigint
          AND m.peer_type = 2
          AND m.peer_id = member.chat_id
          AND m.deleted = false
          AND m.message ~* '(^|[^[:alnum:]_@])(([[:alpha:]][[:alnum:]+.-]*://|www[.])[^[:space:]]+|[[:alnum:]-]+[.][[:alpha:]]{2,}(:[0-9]{1,5})?(/[[:graph:]]*)?)' -- noqa: LT05
          AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
          AND (sqlc.arg(query)::text = ''
               OR m.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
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
    CROSS JOIN LATERAL (
        SELECT cm.date, cm.local_id
        FROM channel_messages AS cm
        WHERE cm.channel_id = member.channel_id
          AND cm.deleted = false
          AND cm.action_type = 0
          AND cm.message ~* '(^|[^[:alnum:]_@])(([[:alpha:]][[:alnum:]+.-]*://|www[.])[^[:space:]]+|[[:alnum:]-]+[.][[:alpha:]]{2,}(:[0-9]{1,5})?(/[[:graph:]]*)?)' -- noqa: LT05
          AND cm.local_id > member.available_min_id
          AND cm.date >= coalesce((
              SELECT below.date - interval '1 hour'
              FROM channel_messages AS below
              WHERE below.channel_id = member.channel_id
                AND below.local_id <= member.available_min_id
              ORDER BY below.local_id DESC
              LIMIT 1
          ), '-infinity'::timestamptz)
          AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
          AND (sqlc.arg(query)::text = ''
               OR cm.message_tsv @@ plainto_tsquery('simple', sqlc.arg(query)))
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
)
SELECT date, peer_type, peer_id, msg_id
FROM (
    SELECT * FROM private_hits
    UNION ALL
    SELECT * FROM group_hits
    UNION ALL
    SELECT * FROM post_hits
) AS hits
ORDER BY date DESC, peer_type DESC, peer_id DESC, msg_id DESC
LIMIT sqlc.arg(lim)::int;
