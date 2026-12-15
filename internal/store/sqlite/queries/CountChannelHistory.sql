-- name: CountChannelHistory :one
WITH RECURSIVE
clock AS (
    SELECT sqlite_now_unix_micros() AS now
),
member AS (
    SELECT participant.available_min_id
    FROM channel_participants AS participant
    JOIN channels AS channel
      ON channel.id = participant.channel_id AND channel.deleted_at IS NULL
    WHERE participant.channel_id = sqlc.arg(channel_id)
      AND participant.user_id = sqlc.arg(owner_id)
      AND (participant.banned_until IS NULL OR participant.banned_until <= (SELECT now FROM clock))
),
depths(depth) AS (
    SELECT 1 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
),
summary_state AS (
    SELECT state.version, state.ready, state.expiring_ready
    FROM channel_post_summary_state AS state
    WHERE state.channel_id = sqlc.arg(channel_id)
),
post_suffix_keys(depth, prefix) AS (
    SELECT 0, 0 FROM member WHERE available_min_id = 0
    UNION ALL
    SELECT depths.depth,
           ((member.available_min_id >> (64 - depths.depth)) << 1) | 1
    FROM member CROSS JOIN depths
    WHERE member.available_min_id > 0
      AND ((member.available_min_id >> (63 - depths.depth)) & 1) = 0
),
summary AS (
    SELECT EXISTS (SELECT 1 FROM member) AS entitled,
           EXISTS (SELECT 1 FROM summary_state) AS status_exists,
           coalesce((SELECT version FROM summary_state), 0) AS summary_version,
           coalesce((SELECT ready FROM summary_state), 0) AS summary_ready,
           CASE WHEN coalesce((SELECT version FROM summary_state), 0) = 1
                     AND coalesce((SELECT ready FROM summary_state), 0) = 1
                THEN coalesce((
                    SELECT sum(node.live_count)
                    FROM post_suffix_keys AS key
                    JOIN channel_post_summaries AS node
                      ON node.channel_id = sqlc.arg(channel_id) AND node.scope_kind = 0
                     AND node.author_id = 0 AND node.depth = key.depth AND node.prefix = key.prefix
                ), 0) + CASE
                    WHEN (SELECT available_min_id FROM member) > 0
                     AND (SELECT available_min_id FROM member) % 2 = 0
                    THEN coalesce((
                        SELECT CASE WHEN post.deleted = 0 AND post.action_type = 0 THEN 1 ELSE 0 END
                        FROM channel_messages AS post
                        WHERE post.channel_id = sqlc.arg(channel_id)
                          AND post.local_id = (SELECT available_min_id + 1 FROM member)
                    ), 0)
                    ELSE 0 END
                ELSE (SELECT count(*)
                      FROM member
                      JOIN channel_messages AS post
                        ON post.channel_id = sqlc.arg(channel_id)
                       AND post.local_id > member.available_min_id
                      WHERE post.deleted = 0 AND post.action_type = 0)
           END AS total_live
    FROM member
),
expiring_suffix_keys(depth, prefix) AS (
    SELECT 0, 0 FROM member WHERE available_min_id = 0
    UNION ALL
    SELECT depths.depth,
           ((member.available_min_id >> (64 - depths.depth)) << 1) | 1
    FROM member CROSS JOIN depths
    WHERE member.available_min_id > 0
      AND ((member.available_min_id >> (63 - depths.depth)) & 1) = 0
),
expiry_bound AS (
    SELECT max((SELECT now FROM clock), 0) + 1 AS key
),
expired_keys(depth, prefix) AS (
    SELECT depths.depth,
           (((expiry_bound.key >> (63 - depths.depth)) >> 1) << 1)
    FROM expiry_bound CROSS JOIN depths
    WHERE ((expiry_bound.key >> (63 - depths.depth)) & 1) = 1
),
expiring AS (
    SELECT coalesce((SELECT version = 1 AND ready = 1 AND expiring_ready = 1 FROM summary_state), 0) AS expiring_ready,
           CASE WHEN coalesce((SELECT version = 1 AND ready = 1 AND expiring_ready = 1 FROM summary_state), 0) = 1
                THEN coalesce((
                    SELECT sum(node.live_count)
                    FROM expiring_suffix_keys AS key
                    JOIN channel_post_summaries AS node
                      ON node.channel_id = sqlc.arg(channel_id) AND node.scope_kind = 2 AND node.author_id = 0
                     AND node.depth = key.depth AND node.prefix = key.prefix
                ), 0) + CASE
                    WHEN (SELECT available_min_id FROM member) > 0
                     AND (SELECT available_min_id FROM member) % 2 = 0
                    THEN coalesce((
                        SELECT CASE WHEN post.deleted = 0 AND post.action_type = 0
                                          AND post.expires_at IS NOT NULL THEN 1 ELSE 0 END
                        FROM channel_messages AS post
                        WHERE post.channel_id = sqlc.arg(channel_id)
                          AND post.local_id = (SELECT available_min_id + 1 FROM member)
                    ), 0)
                    ELSE 0 END
                ELSE 0 END AS expiring_live,
           CASE WHEN coalesce((SELECT version = 1 AND ready = 1 AND expiring_ready = 1 FROM summary_state), 0) = 1
                THEN coalesce((
                    SELECT node.live_count FROM channel_post_summaries AS node
                    WHERE node.channel_id = sqlc.arg(channel_id) AND node.scope_kind = 2
                      AND node.author_id = 0 AND node.depth = 0 AND node.prefix = 0
                ), 0)
                ELSE 0 END AS expiring_total,
           CASE WHEN coalesce((SELECT version = 1 AND ready = 1 AND expiring_ready = 1 FROM summary_state), 0) = 1
                THEN coalesce((
                    SELECT sum(node.live_count)
                    FROM expired_keys AS key
                    JOIN channel_post_summaries AS node
                      ON node.channel_id = sqlc.arg(channel_id) AND node.scope_kind = 3 AND node.author_id = 0
                     AND node.depth = key.depth AND node.prefix = key.prefix
                ), 0) + CASE
                    WHEN (SELECT now FROM clock) % 2 = 0
                    THEN (SELECT count(*)
                          FROM channel_messages AS post, clock
                          WHERE post.channel_id = sqlc.arg(channel_id)
                            AND post.deleted = 0 AND post.action_type = 0
                            AND post.expires_at = clock.now)
                    ELSE 0 END
                ELSE 0 END AS expiring_expired
    FROM member
),
expiring_totals AS (
    SELECT expiring.*,
           max(expiring.expiring_total - expiring.expiring_expired, 0) AS expiring_unexpired,
           expiring.expiring_expired > expiring.expiring_total
             OR expiring.expiring_live > expiring.expiring_total AS corrupt
    FROM expiring
),
plan AS (
    SELECT NOT expiring_ready AS scan_fallback,
           expiring_ready AND NOT corrupt AND expiring_expired <= expiring_unexpired AS scan_expired,
           expiring_ready AND NOT corrupt AND expiring_expired > expiring_unexpired AS scan_unexpired
    FROM expiring_totals
),
service_count AS (
    SELECT count(*) AS count
    FROM member
    JOIN channel_messages AS service
      ON service.channel_id = sqlc.arg(channel_id)
     AND service.local_id > member.available_min_id
    CROSS JOIN clock
    WHERE service.deleted = 0
      AND service.action_type <> 0
      AND (service.expires_at IS NULL OR service.expires_at > clock.now)
),
expired_fallback AS (
    SELECT count(*) AS count
    FROM member
    JOIN channel_messages AS expired
      ON expired.channel_id = sqlc.arg(channel_id)
     AND expired.expires_at <= (SELECT now FROM clock)
    WHERE (SELECT scan_fallback FROM plan)
      AND expired.local_id > member.available_min_id
      AND expired.deleted = 0
      AND expired.action_type = 0
),
expired_scan AS (
    SELECT count(*) AS count
    FROM (
        SELECT candidate.local_id
        FROM channel_messages AS candidate
        CROSS JOIN clock
        WHERE (SELECT scan_expired FROM plan)
          AND candidate.channel_id = sqlc.arg(channel_id)
          AND candidate.deleted = 0 AND candidate.action_type = 0
          AND candidate.expires_at IS NOT NULL AND candidate.expires_at <= clock.now
        ORDER BY candidate.expires_at
        LIMIT (SELECT expiring_expired FROM expiring_totals)
    ) AS expired_window
    WHERE expired_window.local_id > (SELECT available_min_id FROM member)
),
unexpired_scan AS (
    SELECT count(*) AS count
    FROM (
        SELECT candidate.local_id
        FROM channel_messages AS candidate
        CROSS JOIN clock
        WHERE (SELECT scan_unexpired FROM plan)
          AND candidate.channel_id = sqlc.arg(channel_id)
          AND candidate.deleted = 0 AND candidate.action_type = 0
          AND candidate.expires_at IS NOT NULL AND candidate.expires_at > clock.now
        ORDER BY candidate.expires_at DESC
        LIMIT (SELECT expiring_unexpired FROM expiring_totals)
    ) AS unexpired_window
    WHERE unexpired_window.local_id > (SELECT available_min_id FROM member)
)
SELECT summary.entitled AS entitled,
       summary.status_exists AS status_exists,
       summary.summary_version,
       summary.summary_ready,
       summary.total_live,
       coalesce(service_count.count, 0) AS service_count,
       CASE WHEN plan.scan_fallback THEN expired_fallback.count
            WHEN plan.scan_expired THEN expired_scan.count
            WHEN plan.scan_unexpired THEN expiring.expiring_live - unexpired_scan.count
            ELSE 0 END AS expired_post_count,
       (expiring.expiring_ready AND expiring.corrupt) AS expiring_corrupt,
       plan.scan_unexpired AS expired_backlog_larger
FROM summary
CROSS JOIN service_count
CROSS JOIN expiring_totals AS expiring
CROSS JOIN plan
CROSS JOIN expired_fallback
CROSS JOIN expired_scan
CROSS JOIN unexpired_scan;
