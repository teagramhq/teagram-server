-- name: ChannelReadStateForViewer :one
WITH RECURSIVE
member AS (
    SELECT participant.channel_id,
           participant.user_id,
           participant.available_min_id,
           max(coalesce(read_state.read_max_id, 0), participant.available_min_id) AS marker
    FROM channel_participants AS participant
    LEFT JOIN channel_read_state AS read_state
      ON read_state.channel_id = participant.channel_id
     AND read_state.user_id = participant.user_id
    WHERE participant.channel_id = sqlc.arg(channel_id)
      AND participant.user_id = sqlc.arg(user_id)
      AND (participant.banned_until IS NULL OR participant.banned_until <= sqlite_now_unix_micros())
),
depths(depth) AS (
    SELECT 1 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
),
suffix_keys(channel_id, user_id, depth, prefix) AS (
    SELECT member.channel_id, member.user_id, 0, 0 FROM member WHERE member.marker = 0
    UNION ALL
    SELECT member.channel_id, member.user_id, depths.depth,
           ((member.marker >> (64 - depths.depth)) << 1) | 1
    FROM member CROSS JOIN depths
    WHERE member.marker > 0
      AND ((member.marker >> (63 - depths.depth)) & 1) = 0
),
summary_state AS (
    SELECT state.version, state.ready
    FROM channel_post_summary_state AS state
    WHERE state.channel_id = sqlc.arg(channel_id)
),
summary_counts AS (
    SELECT CASE WHEN coalesce(summary_state.version, 0) = 1 AND coalesce(summary_state.ready, 0) = 1
                THEN coalesce(sum(total.live_count), 0) + CASE
               WHEN member.marker > 0 AND member.marker % 2 = 0
                    AND coalesce(summary_state.version, 0) = 1 AND coalesce(summary_state.ready, 0) = 1
               THEN coalesce((
                   SELECT CASE WHEN post.deleted = 0 AND post.action_type = 0 THEN 1 ELSE 0 END
                   FROM channel_messages AS post
                   WHERE post.channel_id = member.channel_id AND post.local_id = member.marker + 1
               ), 0)
               ELSE 0
           END ELSE (SELECT count(*)
                     FROM channel_messages AS post
                     WHERE post.channel_id = member.channel_id
                       AND post.local_id > member.marker
                       AND post.deleted = 0 AND post.action_type = 0)
           END AS total_live,
           CASE WHEN coalesce(summary_state.version, 0) = 1 AND coalesce(summary_state.ready, 0) = 1
                THEN coalesce(sum(author.live_count), 0) + CASE
               WHEN member.marker > 0 AND member.marker % 2 = 0
                    AND coalesce(summary_state.version, 0) = 1 AND coalesce(summary_state.ready, 0) = 1
               THEN coalesce((
                   SELECT CASE WHEN post.deleted = 0 AND post.action_type = 0
                                     AND post.from_id = member.user_id
                               THEN 1 ELSE 0 END
                   FROM channel_messages AS post
                   WHERE post.channel_id = member.channel_id AND post.local_id = member.marker + 1
               ), 0)
               ELSE 0
           END ELSE (SELECT count(*)
                     FROM channel_messages AS post
                     WHERE post.channel_id = member.channel_id
                       AND post.local_id > member.marker
                       AND post.deleted = 0 AND post.action_type = 0
                       AND post.from_id = member.user_id)
           END AS author_live
    FROM member
    LEFT JOIN summary_state ON true
    LEFT JOIN suffix_keys AS key ON key.channel_id = member.channel_id AND key.user_id = member.user_id
    LEFT JOIN channel_post_summaries AS total
      ON total.channel_id = member.channel_id AND total.scope_kind = 0 AND total.author_id = 0
     AND total.depth = key.depth AND total.prefix = key.prefix
    LEFT JOIN channel_post_summaries AS author
      ON author.channel_id = member.channel_id AND author.scope_kind = 1 AND author.author_id = member.user_id
     AND author.depth = key.depth AND author.prefix = key.prefix
    GROUP BY member.channel_id, member.user_id, member.marker, summary_state.version, summary_state.ready
)
SELECT member.marker AS read_max_id,
       min(max(summary_counts.total_live - summary_counts.author_live, 0), 1000) AS unread_count,
       1 AS summary_entitled,
       EXISTS (SELECT 1 FROM summary_state) AS summary_status_exists,
       coalesce((SELECT version FROM summary_state), 0) AS summary_version,
       coalesce((SELECT ready FROM summary_state), 0) AS summary_ready,
       summary_counts.total_live AS summary_total_live,
       summary_counts.author_live AS summary_author_live
FROM member
CROSS JOIN summary_counts;
