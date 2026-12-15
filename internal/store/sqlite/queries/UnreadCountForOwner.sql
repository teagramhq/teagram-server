-- name: UnreadCountForOwner :one
WITH RECURSIVE
members AS (
    SELECT participant.channel_id,
           participant.user_id,
           coalesce(read_state.read_max_id, 0) AS marker,
           state.version AS summary_version,
           state.ready AS summary_ready,
           state.channel_id IS NOT NULL AS status_exists
    FROM channel_participants AS participant
    LEFT JOIN channel_read_state AS read_state
      ON read_state.channel_id = participant.channel_id
     AND read_state.user_id = participant.user_id
    LEFT JOIN channel_post_summary_state AS state ON state.channel_id = participant.channel_id
    WHERE participant.user_id = sqlc.arg(owner_id)
      AND (participant.banned_until IS NULL OR participant.banned_until <= sqlite_now_unix_micros())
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
),
channel_unread AS (
    SELECT summary_counts.*,
           min(max(summary_counts.total_live - summary_counts.author_live, 0), 1000) AS unread_count
    FROM summary_counts
)
SELECT (
           coalesce((SELECT sum(dialog.unread_count)
                     FROM dialogs AS dialog
                     WHERE dialog.owner_id = sqlc.arg(owner_id)), 0)
           + coalesce((SELECT sum(channel_unread.unread_count) FROM channel_unread), 0)
       ) AS unread_count,
       (SELECT count(*)
        FROM channel_unread
        WHERE NOT channel_unread.status_exists
           OR channel_unread.summary_version <> 1) AS unavailable_channel_count,
       (SELECT count(*)
        FROM channel_unread
        WHERE channel_unread.total_live < channel_unread.author_live) AS corrupt_channel_count;
