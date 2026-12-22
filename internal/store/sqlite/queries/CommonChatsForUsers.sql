-- name: CommonChatsForUsers :many
WITH common_chats AS (
    SELECT c.id,
           2 AS peer_type,
           c.title,
           c.creator_id,
           c.version,
           c.date,
           c.default_banned_rights,
           count(all_members.user_id) AS participant_count,
           NULL AS username,
           0 AS member_role
    FROM chats AS c
    JOIN chat_participants AS viewer
      ON viewer.chat_id = c.id AND viewer.user_id = sqlc.arg(viewer_id)
    JOIN users AS viewer_user ON viewer_user.id = viewer.user_id AND viewer_user.deleted_at IS NULL
    JOIN chat_participants AS target
      ON target.chat_id = c.id AND target.user_id = sqlc.arg(target_id)
    JOIN users AS target_user ON target_user.id = target.user_id AND target_user.deleted_at IS NULL
    JOIN chat_participants AS all_members ON all_members.chat_id = c.id
    GROUP BY c.id

    UNION ALL

    SELECT c.id,
           3 AS peer_type,
           c.title,
           c.creator_id,
           c.version,
           c.date,
           c.default_banned_rights,
           0 AS participant_count,
           c.username,
           viewer.role AS member_role
    FROM channels AS c
    JOIN channel_participants AS viewer
      ON viewer.channel_id = c.id
     AND viewer.user_id = sqlc.arg(viewer_id)
     AND (viewer.banned_until IS NULL OR viewer.banned_until <= sqlite_now_unix_micros())
    JOIN users AS viewer_user ON viewer_user.id = viewer.user_id AND viewer_user.deleted_at IS NULL
    JOIN channel_participants AS target
      ON target.channel_id = c.id
     AND target.user_id = sqlc.arg(target_id)
     AND (target.banned_until IS NULL OR target.banned_until <= sqlite_now_unix_micros())
    JOIN users AS target_user ON target_user.id = target.user_id AND target_user.deleted_at IS NULL
    WHERE c.megagroup = true
), counted AS (
    SELECT common_chats.*, count(*) OVER() AS total_count
    FROM common_chats
), candidate_page AS (
    SELECT id
    FROM counted
    WHERE sqlc.arg(max_id) <= 0 OR id < sqlc.arg(max_id)
    ORDER BY id DESC, peer_type DESC
    LIMIT sqlc.arg(lim)
), page AS (
    SELECT counted.*
    FROM counted
    WHERE (sqlc.arg(max_id) <= 0 OR id < sqlc.arg(max_id))
      AND id >= (SELECT MIN(id) FROM candidate_page)
), results AS (
    SELECT page.*, false AS is_empty FROM page
    UNION ALL
    SELECT 0 AS id,
           0 AS peer_type,
           '' AS title,
           0 AS creator_id,
           0 AS version,
           0 AS date,
           '[]' AS default_banned_rights,
           0 AS participant_count,
           NULL AS username,
           0 AS member_role,
           COALESCE(MAX(total_count), 0) AS total_count,
           true AS is_empty
    FROM counted
    WHERE NOT EXISTS (SELECT 1 FROM page)
)
SELECT id, peer_type, title, creator_id, version, date,
       default_banned_rights, participant_count, username, member_role,
       total_count
FROM results
ORDER BY is_empty, id DESC, peer_type DESC;
