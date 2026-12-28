-- name: ChannelMessageReactionListForMember :many
WITH clock AS MATERIALIZED (
    SELECT sqlite_now_unix_micros() AS now
), visible_message AS MATERIALIZED (
    SELECT message.channel_id, message.local_id
    FROM channel_messages AS message
    JOIN channels AS channel ON channel.id = message.channel_id
    JOIN channel_participants AS participant
      ON participant.channel_id = message.channel_id
     AND participant.user_id = sqlc.arg(user_id)
    WHERE message.channel_id = sqlc.arg(channel_id)
      AND message.local_id = sqlc.arg(local_id)
      AND (participant.banned_until IS NULL OR participant.banned_until <= (SELECT now FROM clock))
      AND message.local_id > participant.available_min_id
      AND message.deleted = false
      AND message.action_type = 0
      AND (message.expires_at IS NULL OR message.expires_at > (SELECT now FROM clock))
      AND channel.deleted_at IS NULL
      AND EXISTS (
          SELECT 1 FROM users AS viewer
          WHERE viewer.id = sqlc.arg(user_id) AND viewer.deleted_at IS NULL
      )
      AND channel.megagroup = true
), matching AS MATERIALIZED (
    SELECT reaction.reactor_id, reaction.reaction, reaction.created_at
    FROM visible_message AS message
    CROSS JOIN channel_message_reactions AS reaction
      ON reaction.channel_id = message.channel_id
     AND reaction.local_id = message.local_id
    WHERE sqlc.arg(reaction) = ''
       OR reaction.reaction = sqlc.arg(reaction)
), page AS MATERIALIZED (
    SELECT reactor_id, reaction, created_at
    FROM matching
    WHERE reactor_id > sqlc.arg(offset_reactor_id)
    ORDER BY reactor_id
    LIMIT sqlc.arg(page_size)
)
SELECT EXISTS (SELECT 1 FROM visible_message) AS message_visible,
       (SELECT count(*) FROM matching) AS reaction_count,
       page.reactor_id,
       page.reaction,
       page.created_at
FROM (SELECT 1) AS requested
LEFT JOIN page ON true
ORDER BY page.reactor_id NULLS LAST;
