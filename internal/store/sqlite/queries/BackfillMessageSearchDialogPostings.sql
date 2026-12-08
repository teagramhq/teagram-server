-- name: BackfillMessageSearchDialogPostings :one
WITH source_messages AS (
    SELECT local_id
    FROM messages
    WHERE owner_id = sqlc.arg(owner_id)
      AND peer_type = sqlc.arg(peer_type)
      AND peer_id = sqlc.arg(peer_id)
      AND local_id > sqlc.arg(last_local_id)
    ORDER BY local_id
    LIMIT sqlc.arg(batch_size)
)
SELECT COALESCE(MAX(local_id), sqlc.arg(last_local_id)) AS next_local_id,
       COUNT(local_id) AS processed_count
FROM source_messages;
