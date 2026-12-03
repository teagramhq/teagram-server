-- name: LockMessageCopiesForSearchPostings :many
WITH requested AS (
    SELECT DISTINCT CAST(owner.value AS INTEGER) AS owner_id,
                    CAST(local.value AS INTEGER) AS local_id
    FROM json_each(sqlc.arg(owner_ids)) AS owner
    JOIN json_each(sqlc.arg(local_ids)) AS local ON owner.key = local.key
)
SELECT message.owner_id, message.local_id, message.peer_type, message.peer_id
FROM messages AS message
JOIN requested USING (owner_id, local_id)
ORDER BY message.owner_id, message.local_id;
