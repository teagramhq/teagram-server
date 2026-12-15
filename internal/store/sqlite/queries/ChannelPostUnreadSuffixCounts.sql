-- name: ChannelPostUnreadSuffixCounts :one
WITH RECURSIVE
args AS (
    SELECT sqlc.arg(channel_id) AS channel_id,
           sqlc.arg(viewer_id) AS viewer_id,
           sqlc.arg(marker) AS marker
),
depths(depth) AS (
    SELECT 1 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
),
member AS (
    SELECT participant.user_id
    FROM channel_participants AS participant, args
    WHERE participant.channel_id = args.channel_id
      AND participant.user_id = args.viewer_id
      AND (participant.banned_until IS NULL OR participant.banned_until <= sqlite_now_unix_micros())
),
summary_state AS (
    SELECT state.version, state.ready
    FROM channel_post_summary_state AS state, args
    WHERE state.channel_id = args.channel_id
),
suffix_keys(depth, prefix) AS (
    SELECT 0, 0 FROM args WHERE marker = 0
    UNION ALL
    SELECT depths.depth,
           ((args.marker >> (64 - depths.depth)) << 1) | 1
    FROM args CROSS JOIN depths
    WHERE args.marker > 0
      AND ((args.marker >> (63 - depths.depth)) & 1) = 0
)
SELECT EXISTS (SELECT 1 FROM member) AS entitled,
       EXISTS (SELECT 1 FROM summary_state) AS status_exists,
       coalesce((SELECT version FROM summary_state), 0) AS summary_version,
       coalesce((SELECT ready FROM summary_state), 0) AS summary_ready,
       CASE WHEN EXISTS (SELECT 1 FROM member)
                  AND EXISTS (SELECT 1 FROM summary_state WHERE version = 1 AND ready = 1)
            THEN coalesce((
                SELECT sum(summary.live_count)
                FROM suffix_keys AS key
                JOIN channel_post_summaries AS summary
                  ON summary.channel_id = (SELECT channel_id FROM args)
                 AND summary.scope_kind = 0
                 AND summary.author_id = 0
                 AND summary.depth = key.depth
                 AND summary.prefix = key.prefix
            ), 0) + CASE
                WHEN (SELECT marker FROM args) > 0 AND (SELECT marker FROM args) % 2 = 0
                THEN coalesce((
                    SELECT CASE WHEN post.deleted = 0 AND post.action_type = 0 THEN 1 ELSE 0 END
                    FROM channel_messages AS post, args
                    WHERE post.channel_id = args.channel_id
                      AND post.local_id = args.marker + 1
                ), 0)
                ELSE 0
            END
            WHEN EXISTS (SELECT 1 FROM member)
                 AND EXISTS (SELECT 1 FROM summary_state WHERE version = 1)
            THEN (SELECT count(*)
                  FROM channel_messages AS post, args
                  WHERE post.channel_id = args.channel_id
                    AND post.local_id > args.marker
                    AND post.deleted = 0 AND post.action_type = 0)
            ELSE 0
       END AS total_live,
       CASE WHEN EXISTS (SELECT 1 FROM member)
                  AND EXISTS (SELECT 1 FROM summary_state WHERE version = 1 AND ready = 1)
            THEN coalesce((
                SELECT sum(summary.live_count)
                FROM suffix_keys AS key
                JOIN channel_post_summaries AS summary
                  ON summary.channel_id = (SELECT channel_id FROM args)
                 AND summary.scope_kind = 1
                 AND summary.author_id = (SELECT user_id FROM member)
                 AND summary.depth = key.depth
                 AND summary.prefix = key.prefix
            ), 0) + CASE
                WHEN (SELECT marker FROM args) > 0 AND (SELECT marker FROM args) % 2 = 0
                THEN coalesce((
                    SELECT CASE WHEN post.deleted = 0 AND post.action_type = 0
                                      AND post.from_id = (SELECT user_id FROM member)
                                THEN 1 ELSE 0 END
                    FROM channel_messages AS post, args
                    WHERE post.channel_id = args.channel_id
                      AND post.local_id = args.marker + 1
                ), 0)
                ELSE 0
            END
            WHEN EXISTS (SELECT 1 FROM member)
                 AND EXISTS (SELECT 1 FROM summary_state WHERE version = 1)
            THEN (SELECT count(*)
                  FROM channel_messages AS post, args
                  WHERE post.channel_id = args.channel_id
                    AND post.local_id > args.marker
                    AND post.deleted = 0 AND post.action_type = 0
                    AND post.from_id = args.viewer_id)
            ELSE 0
       END AS author_live;
