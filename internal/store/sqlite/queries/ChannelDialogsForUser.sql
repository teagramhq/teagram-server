-- name: ChannelDialogsForUser :many
WITH RECURSIVE
members AS (
    SELECT participant.channel_id, participant.user_id, participant.available_min_id,
           participant.role, participant.banned_until, participant.join_pts,
           max(coalesce(read_state.read_max_id, 0), participant.available_min_id) AS marker,
           state.version AS summary_version, state.ready AS summary_ready,
           state.channel_id IS NOT NULL AS status_exists
    FROM channel_participants AS participant
    JOIN channels AS channel ON channel.id = participant.channel_id
    LEFT JOIN channel_read_state AS read_state
      ON read_state.channel_id = participant.channel_id AND read_state.user_id = participant.user_id
    LEFT JOIN channel_post_summary_state AS state ON state.channel_id = participant.channel_id
    WHERE participant.user_id = sqlc.arg(user_id)
      AND channel.deleted_at IS NULL
      AND (participant.banned_until IS NULL OR participant.banned_until <= sqlite_now_unix_micros())
      AND (sqlc.arg(exclude_pinned) = 0 OR NOT EXISTS (
          SELECT 1 FROM user_dialog_pins AS pin
          WHERE pin.owner_id = participant.user_id AND pin.peer_type = 3
            AND pin.peer_id = participant.channel_id AND pin.position IS NOT NULL
      ))
),
depths(depth) AS (
    SELECT 1 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
),
suffix_keys(channel_id, user_id, depth, prefix) AS (
    SELECT members.channel_id, members.user_id, 0, 0 FROM members WHERE members.marker = 0
    UNION ALL
    SELECT members.channel_id, members.user_id, depths.depth,
           ((members.marker >> (64 - depths.depth)) << 1) | 1
    FROM members CROSS JOIN depths
    WHERE members.marker > 0
      AND ((members.marker >> (63 - depths.depth)) & 1) = 0
),
summary_counts AS (
    SELECT members.channel_id, members.user_id,
           members.summary_version, members.summary_ready, members.status_exists,
           CASE WHEN members.summary_version = 1 AND members.summary_ready = 1
                THEN coalesce(sum(total.live_count), 0) + CASE
                    WHEN members.marker > 0 AND members.marker % 2 = 0
                    THEN coalesce((
                        SELECT CASE WHEN post.deleted = 0 AND post.action_type = 0 THEN 1 ELSE 0 END
                        FROM channel_messages AS post
                        WHERE post.channel_id = members.channel_id AND post.local_id = members.marker + 1
                    ), 0)
                    ELSE 0 END
                ELSE (SELECT count(*)
                      FROM channel_messages AS post
                      WHERE post.channel_id = members.channel_id
                        AND post.local_id > members.marker
                        AND post.deleted = 0 AND post.action_type = 0)
           END AS total_live,
           CASE WHEN members.summary_version = 1 AND members.summary_ready = 1
                THEN coalesce(sum(author.live_count), 0) + CASE
                    WHEN members.marker > 0 AND members.marker % 2 = 0
                    THEN coalesce((
                        SELECT CASE WHEN post.deleted = 0 AND post.action_type = 0
                                          AND post.from_id = members.user_id
                                    THEN 1 ELSE 0 END
                        FROM channel_messages AS post
                        WHERE post.channel_id = members.channel_id AND post.local_id = members.marker + 1
                    ), 0)
                    ELSE 0 END
                ELSE (SELECT count(*)
                      FROM channel_messages AS post
                      WHERE post.channel_id = members.channel_id
                        AND post.local_id > members.marker
                        AND post.deleted = 0 AND post.action_type = 0
                        AND post.from_id = members.user_id)
           END AS author_live
    FROM members
    LEFT JOIN suffix_keys AS key
      ON key.channel_id = members.channel_id AND key.user_id = members.user_id
    LEFT JOIN channel_post_summaries AS total
      ON total.channel_id = members.channel_id AND total.scope_kind = 0 AND total.author_id = 0
     AND total.depth = key.depth AND total.prefix = key.prefix
    LEFT JOIN channel_post_summaries AS author
      ON author.channel_id = members.channel_id AND author.scope_kind = 1 AND author.author_id = members.user_id
     AND author.depth = key.depth AND author.prefix = key.prefix
    GROUP BY members.channel_id, members.user_id, members.marker,
             members.summary_version, members.summary_ready, members.status_exists
)
SELECT c.id AS channel_id,
       c.title,
       c.about,
       c.creator_id,
       c.megagroup,
       c.signatures,
       c.version,
       c.username,
       c.default_banned_rights,
       c.ttl_period AS channel_ttl_period,
       c.date AS channel_date,
       p.role AS member_role,
       p.banned_until AS member_banned_until,
       p.join_pts AS member_join_pts,
       p.marker AS read_inbox_max_id,
       min(max(unread.total_live - unread.author_live, 0), 1000) AS unread_count,
       1 AS summary_entitled,
       unread.status_exists AS summary_status_exists,
       coalesce(unread.summary_version, 0) AS summary_version,
       coalesce(unread.summary_ready, 0) AS summary_ready,
       unread.total_live AS summary_total_live,
       unread.author_live AS summary_author_live,
       cs.pts,
       cs.next_local_id,
       cs.date AS state_date,
       coalesce(top.local_id, 0) AS top_local_id,
       coalesce(top.from_id, 0) AS top_from_id,
       top.date AS top_date,
       coalesce(top.message, '') AS top_message,
       top.edit_date AS top_edit_date,
       coalesce(top.deleted, 0) AS top_deleted,
       coalesce(top.random_id, 0) AS top_random_id,
       top.grouped_id AS top_grouped_id,
       top.file_id AS top_file_id,
       top.sticker_document_id AS top_sticker_document_id,
       top.reply_to_msg_id AS top_reply_to_msg_id,
       coalesce(top.action_type, 0) AS top_action_type,
       coalesce(top.ttl_period, 0) AS top_ttl_period,
       top.post_author AS top_post_author,
       top.entities AS top_entities,
       EXISTS (
           SELECT 1 FROM user_dialog_pins AS pin
           WHERE pin.owner_id = p.user_id AND pin.peer_type = 3
             AND pin.peer_id = c.id AND pin.position IS NOT NULL
       ) AS pinned
FROM members AS p
JOIN channels AS c ON c.id = p.channel_id
JOIN channel_state AS cs ON cs.channel_id = c.id
LEFT JOIN summary_counts AS unread
  ON unread.channel_id = p.channel_id AND unread.user_id = p.user_id
-- Probe the newest post first; bound local-ID TTL probing before seeking through live TTL rows by expiry.
LEFT JOIN channel_messages AS top
  ON top.channel_id = c.id
 AND top.local_id = coalesce(
     (
         SELECT CASE WHEN post.deleted = 0 AND post.local_id > p.available_min_id
                           AND (post.expires_at IS NULL OR post.expires_at > sqlite_now_unix_micros())
                     THEN post.local_id END
         FROM channel_messages AS post
         WHERE post.channel_id = c.id
         ORDER BY post.local_id DESC LIMIT 1
     ),
     (
         SELECT max(candidate.local_id)
         FROM (
             SELECT max(post.local_id) AS local_id
             FROM channel_messages AS post INDEXED BY channel_messages_visible_local_idx
             WHERE post.channel_id = c.id AND post.deleted = 0
               AND post.local_id > p.available_min_id AND post.expires_at IS NULL
             UNION ALL
             SELECT coalesce(
                 (
                     SELECT max(recent.local_id)
                     FROM (
                         SELECT post.local_id, post.expires_at
                         FROM channel_messages AS post INDEXED BY channel_messages_visible_ttl_local_idx
                         WHERE post.channel_id = c.id AND post.deleted = 0
                           AND post.local_id > p.available_min_id
                           AND post.expires_at IS NOT NULL
                         ORDER BY post.local_id DESC LIMIT 32
                     ) AS recent
                     WHERE recent.expires_at > sqlite_now_unix_micros()
                 ),
                 (
                     SELECT max(post.local_id)
                     FROM channel_messages AS post INDEXED BY channel_messages_visible_expiry_idx
                     WHERE post.channel_id = c.id AND post.deleted = 0
                       AND post.local_id > p.available_min_id
                       AND post.expires_at > sqlite_now_unix_micros()
                 )
             ) AS local_id
         ) AS candidate
     )
 )
ORDER BY c.id;
