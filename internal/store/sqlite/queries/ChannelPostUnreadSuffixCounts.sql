-- name: ChannelPostUnreadSuffixCounts :one
WITH member AS (
    SELECT user_id
    FROM channel_participants
    WHERE channel_id = sqlc.arg(channel_id)
      AND user_id = sqlc.arg(viewer_id)
      AND (banned_until IS NULL OR banned_until <= sqlite_now_unix_micros())
)
SELECT EXISTS (SELECT 1 FROM member) AS entitled,
       EXISTS (SELECT 1 FROM member) AS status_exists,
       CASE WHEN EXISTS (SELECT 1 FROM member) THEN 1 ELSE 0 END AS summary_version,
       EXISTS (SELECT 1 FROM member) AS summary_ready,
       COALESCE((
           SELECT count(*)
           FROM channel_messages cm
           WHERE cm.channel_id = sqlc.arg(channel_id)
             AND cm.local_id > sqlc.arg(marker)
             AND cm.deleted = false AND cm.action_type = 0
             AND EXISTS (SELECT 1 FROM member)
       ), 0) AS total_live,
       COALESCE((
           SELECT count(*)
           FROM channel_messages cm
           JOIN member ON member.user_id = cm.from_id
           WHERE cm.channel_id = sqlc.arg(channel_id)
             AND cm.local_id > sqlc.arg(marker)
             AND cm.deleted = false AND cm.action_type = 0
       ), 0) AS author_live;
