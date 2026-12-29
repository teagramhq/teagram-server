-- name: ChannelReactionsByPosts :many
WITH clock AS MATERIALIZED (
    SELECT sqlite_now_unix_micros() AS now
), requested AS MATERIALIZED (
    -- One grouping pass pairs the arrays by position. Joining two json_each
    -- scans is quadratic because their keys are not indexed.
    SELECT max(CASE WHEN field = 1 THEN value END) AS channel_id,
           max(CASE WHEN field = 2 THEN value END) AS local_id
    FROM (
        SELECT key AS position, 1 AS field, CAST(value AS INTEGER) AS value
        FROM json_each(sqlc.arg(channel_ids))
        UNION ALL
        SELECT key AS position, 2 AS field, CAST(value AS INTEGER) AS value
        FROM json_each(sqlc.arg(local_ids))
    )
    GROUP BY position
), visible AS MATERIALIZED (
    -- Access is decided before any reaction is read, on one clock value.
    SELECT message.channel_id, message.local_id
    FROM requested
    CROSS JOIN channel_messages AS message
      ON message.channel_id = requested.channel_id
     AND message.local_id = requested.local_id
    CROSS JOIN channels AS channel ON channel.id = message.channel_id
    CROSS JOIN channel_participants AS participant
      ON participant.channel_id = message.channel_id
     AND participant.user_id = sqlc.arg(viewer_id)
    CROSS JOIN users AS viewer ON viewer.id = participant.user_id AND viewer.deleted_at IS NULL
    WHERE message.action_type = 0
      AND message.deleted = false
      AND (message.expires_at IS NULL OR message.expires_at > (SELECT now FROM clock))
      AND channel.deleted_at IS NULL
      AND message.local_id > participant.available_min_id
      AND (participant.banned_until IS NULL OR participant.banned_until <= (SELECT now FROM clock))
)
SELECT reaction.channel_id, reaction.local_id, reaction.reaction,
       CAST(count(*) AS INTEGER) AS reaction_count,
       CAST(count(*) FILTER (WHERE reaction.reactor_id = sqlc.arg(viewer_id)) AS INTEGER) AS viewer_count
FROM visible
CROSS JOIN channel_message_reactions AS reaction
  ON reaction.channel_id = visible.channel_id
 AND reaction.local_id = visible.local_id
GROUP BY reaction.channel_id, reaction.local_id, reaction.reaction
ORDER BY reaction.channel_id, reaction.local_id, reaction.reaction;
