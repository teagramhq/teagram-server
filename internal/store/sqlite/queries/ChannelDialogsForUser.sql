-- name: ChannelDialogsForUser :many
WITH RECURSIVE
clock AS MATERIALIZED (
    SELECT sqlite_now_unix_micros() AS now
),
members AS (
    SELECT participant.channel_id, participant.user_id, participant.available_min_id,
           participant.role, participant.admin_change_info, participant.banned_until, participant.join_pts,
           max(coalesce(read_state.read_max_id, 0), participant.available_min_id) AS marker,
           state.version AS summary_version, state.ready AS summary_ready,
           state.channel_id IS NOT NULL AS status_exists,
           coalesce(dialog_ttl_state.ready, 0) AS dialog_ttl_ready
    FROM channel_participants AS participant
    JOIN channels AS channel ON channel.id = participant.channel_id
    JOIN users AS u ON u.id = participant.user_id AND u.deleted_at IS NULL
    LEFT JOIN channel_read_state AS read_state
      ON read_state.channel_id = participant.channel_id AND read_state.user_id = participant.user_id
    LEFT JOIN channel_post_summary_state AS state ON state.channel_id = participant.channel_id
    LEFT JOIN channel_post_dialog_ttl_state AS dialog_ttl_state
      ON dialog_ttl_state.channel_id = participant.channel_id
    WHERE participant.user_id = sqlc.arg(user_id)
      AND channel.deleted_at IS NULL
      AND (participant.banned_until IS NULL OR participant.banned_until <= (SELECT now FROM clock))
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
                ELSE 0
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
                ELSE 0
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
),
dialog_ttl_suffix_keys(channel_id, user_id, available_min_id, depth, prefix) AS (
    SELECT members.channel_id, members.user_id, members.available_min_id, 0, 0
    FROM members
    WHERE members.available_min_id = 0
      AND members.summary_version = 1 AND members.summary_ready = 1 AND members.dialog_ttl_ready = 1
    UNION ALL
    SELECT members.channel_id, members.user_id, members.available_min_id, depths.depth,
           ((members.available_min_id >> (64 - depths.depth)) << 1) | 1
    FROM members CROSS JOIN depths
    WHERE members.available_min_id > 0
      AND members.summary_version = 1 AND members.summary_ready = 1 AND members.dialog_ttl_ready = 1
      AND ((members.available_min_id >> (63 - depths.depth)) & 1) = 0
),
dialog_ttl_root_candidates AS (
    SELECT key.channel_id, key.user_id, key.available_min_id, key.depth, key.prefix,
           (
               SELECT expiry.expires_at
               FROM channel_post_dialog_ttl_expiries AS expiry
               WHERE expiry.channel_id = key.channel_id
                 AND expiry.depth = key.depth AND expiry.prefix = key.prefix
               ORDER BY expiry.expires_at DESC LIMIT 1
           ) AS max_expires_at
    FROM dialog_ttl_suffix_keys AS key
),
dialog_ttl_roots AS (
    SELECT channel_id, user_id, available_min_id, depth, prefix
    FROM (
        SELECT candidate.*,
               row_number() OVER (PARTITION BY channel_id, user_id ORDER BY depth) AS rank
        FROM dialog_ttl_root_candidates AS candidate
        WHERE candidate.max_expires_at > (SELECT now FROM clock)
    )
    WHERE rank = 1
),
dialog_ttl_path(channel_id, user_id, available_min_id, depth, prefix) AS (
    SELECT channel_id, user_id, available_min_id, depth, prefix
    FROM dialog_ttl_roots
    UNION ALL
    SELECT path.channel_id, path.user_id, path.available_min_id, path.depth + 1,
           path.prefix * 2 + CASE WHEN coalesce((
               SELECT expiry.expires_at
               FROM channel_post_dialog_ttl_expiries AS expiry
               WHERE expiry.channel_id = path.channel_id
                 AND expiry.depth = path.depth + 1
                 AND expiry.prefix = path.prefix * 2 + 1
               ORDER BY expiry.expires_at DESC LIMIT 1
           ), 0) > (SELECT now FROM clock) THEN 1 ELSE 0 END
    FROM dialog_ttl_path AS path
    WHERE path.depth < 62
),
dialog_ttl_path_top AS (
    SELECT path.channel_id, path.user_id, max(post.local_id) AS local_id
    FROM dialog_ttl_path AS path
    JOIN channel_messages AS post
      ON post.channel_id = path.channel_id
     AND post.local_id BETWEEN path.prefix * 2 AND path.prefix * 2 + 1
     AND post.local_id > path.available_min_id
     AND post.deleted = 0
     AND post.expires_at > (SELECT now FROM clock)
    WHERE path.depth = 62
    GROUP BY path.channel_id, path.user_id
),
dialog_ttl_top AS (
    SELECT candidate.channel_id, candidate.user_id, max(candidate.local_id) AS local_id
    FROM (
        SELECT path_top.channel_id, path_top.user_id, path_top.local_id
        FROM dialog_ttl_path_top AS path_top
        UNION ALL
        SELECT member.channel_id, member.user_id, post.local_id
        FROM members AS member
        JOIN channel_messages AS post
          ON post.channel_id = member.channel_id
         AND post.local_id = member.available_min_id + 1
         AND post.deleted = 0
         AND post.expires_at IS NOT NULL
         AND post.expires_at > (SELECT now FROM clock)
        WHERE member.available_min_id > 0
          AND member.available_min_id % 2 = 0
          AND member.summary_version = 1 AND member.summary_ready = 1 AND member.dialog_ttl_ready = 1
    ) AS candidate
    GROUP BY candidate.channel_id, candidate.user_id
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
       p.admin_change_info AS member_admin_change_info,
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
       top.quote_text AS top_quote_text,
       top.quote_entities AS top_quote_entities,
       top.quote_offset AS top_quote_offset,
       top.fwd_from_id AS top_fwd_from_id,
       top.fwd_date AS top_fwd_date,
       top.fwd_channel_id AS top_fwd_channel_id,
       top.fwd_channel_post AS top_fwd_channel_post,
       top.fwd_post_author AS top_fwd_post_author,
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
-- Pending TTL prefixes probe by expiry first, avoiding full history scans when no TTL post is live.
LEFT JOIN channel_messages AS top
  ON top.channel_id = c.id
 AND top.local_id = coalesce(
     (
         SELECT CASE WHEN post.deleted = 0 AND post.local_id > p.available_min_id
                           AND (post.expires_at IS NULL OR post.expires_at > (SELECT now FROM clock))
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
             SELECT CASE WHEN p.summary_version = 1 AND p.summary_ready = 1 THEN
                 CASE WHEN p.dialog_ttl_ready = 1 THEN (
                     SELECT candidate.local_id
                     FROM dialog_ttl_top AS candidate
                     WHERE candidate.channel_id = c.id AND candidate.user_id = p.user_id
                 ) ELSE CASE WHEN EXISTS (
                     SELECT 1
                     FROM channel_messages AS live INDEXED BY channel_messages_visible_expiry_idx
                     WHERE live.channel_id = c.id AND live.deleted = 0
                       AND live.expires_at > (SELECT now FROM clock)
                 ) THEN (
                     SELECT post.local_id
                     FROM channel_messages AS post INDEXED BY channel_messages_visible_ttl_local_idx
                     WHERE post.channel_id = c.id AND post.deleted = 0
                       AND post.local_id > p.available_min_id
                       AND post.expires_at > (SELECT now FROM clock)
                     ORDER BY post.local_id DESC LIMIT 1
                 ) END END
             END AS local_id
         ) AS candidate
     )
 )
ORDER BY c.id;
