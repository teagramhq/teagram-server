-- name: MessageReactionListForOwner :many
WITH visible_message AS MATERIALIZED (
    SELECT m.owner_id, m.local_id
    FROM messages AS m
    JOIN chat_participants AS participant
      ON participant.chat_id = m.peer_id
     AND participant.user_id = sqlc.arg(owner_id)
    WHERE m.owner_id = sqlc.arg(owner_id)
      AND m.local_id = sqlc.arg(local_id)
      AND m.peer_type = 2
      AND m.peer_id = sqlc.arg(chat_id)
      AND m.deleted = false
      AND m.action_type = 0
      AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
), matching AS MATERIALIZED (
    SELECT reaction.reactor_id, reaction.reaction, reaction.created_at
    FROM visible_message AS message
    CROSS JOIN message_reactions AS reaction
      ON reaction.owner_id = message.owner_id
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
