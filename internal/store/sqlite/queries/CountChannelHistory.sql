-- name: CountChannelHistory :one
WITH member AS (
    SELECT participant.available_min_id
    FROM channel_participants AS participant
    JOIN channels AS channel
      ON channel.id = participant.channel_id
     AND channel.deleted_at IS NULL
    WHERE participant.channel_id = sqlc.arg(channel_id)
      AND participant.user_id = sqlc.arg(owner_id)
      AND (participant.banned_until IS NULL OR participant.banned_until <= sqlite_now_unix_micros())
), counts AS (
    SELECT
        (SELECT count(*)
         FROM channel_messages cm
         WHERE cm.channel_id = sqlc.arg(channel_id)
           AND cm.local_id > member.available_min_id
           AND cm.deleted = false AND cm.action_type = 0) AS total_live,
        (SELECT count(*)
         FROM channel_messages cm
         WHERE cm.channel_id = sqlc.arg(channel_id)
           AND cm.local_id > member.available_min_id
           AND cm.deleted = false AND cm.action_type <> 0
           AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())) AS service_count,
        (SELECT count(*)
         FROM channel_messages cm
         WHERE cm.channel_id = sqlc.arg(channel_id)
           AND cm.local_id > member.available_min_id
           AND cm.deleted = false AND cm.action_type = 0
           AND cm.expires_at <= sqlite_now_unix_micros()) AS expired_post_count,
        (SELECT count(*)
         FROM channel_messages cm
         WHERE cm.channel_id = sqlc.arg(channel_id)
           AND cm.local_id > member.available_min_id
           AND cm.deleted = false AND cm.action_type = 0
           AND cm.expires_at > sqlite_now_unix_micros()) AS unexpired_expiring_count
    FROM member
)
SELECT true AS entitled,
       true AS status_exists,
       1 AS summary_version,
       true AS summary_ready,
       counts.total_live,
       counts.service_count,
       counts.expired_post_count,
       false AS expiring_corrupt,
       counts.expired_post_count > counts.unexpired_expiring_count AS expired_backlog_larger
FROM counts;
