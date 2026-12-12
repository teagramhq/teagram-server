-- name: ChatMarkedParticipantsByChatUsers :many
WITH chat_ids AS (
    SELECT key AS pos, CAST(value AS INTEGER) AS chat_id FROM json_each(sqlc.arg(chat_ids))
), user_ids AS (
    SELECT key AS pos, CAST(value AS INTEGER) AS user_id FROM json_each(sqlc.arg(user_ids))
), pairs AS (
    SELECT chat_ids.chat_id, user_ids.user_id
    FROM chat_ids
    JOIN user_ids ON user_ids.pos = chat_ids.pos
)
SELECT p.chat_id, p.user_id, p.inviter_id, p.date, p.is_admin
FROM pairs
JOIN chat_participants p ON p.chat_id = pairs.chat_id AND p.user_id = pairs.user_id
ORDER BY p.chat_id, p.user_id;
