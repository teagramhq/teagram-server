-- name: ChatReadParticipantsForMessage :many
WITH source AS (
    SELECT message.fanout_id, message.date
    FROM messages AS message
    JOIN chat_participants AS sender
      ON sender.chat_id = message.peer_id
     AND sender.user_id = message.owner_id
    WHERE message.owner_id = sqlc.arg(owner_id)
      AND message.local_id = sqlc.arg(local_id)
      AND message.peer_type = sqlc.arg(peer_type)
      AND message.peer_id = sqlc.arg(peer_id)
      AND message.out = true
      AND message.deleted = false
      AND message.fanout_id <> 0
      AND (message.expires_at IS NULL OR message.expires_at > sqlite_now_unix_micros())
    LIMIT 1
), eligible_source AS (
    SELECT source.fanout_id
    FROM source
    WHERE source.date > sqlite_now_unix_micros() - sqlc.arg(expire_period) * 1000000
      AND (SELECT count(*) FROM chat_participants
           WHERE chat_id = sqlc.arg(peer_id)) < sqlc.arg(size_threshold)
)
SELECT EXISTS (SELECT 1 FROM source) AS authorized,
       EXISTS (SELECT 1 FROM eligible_source) AS eligible,
       receipt.reader_id,
       receipt.read_at
FROM (SELECT 1 AS available) AS singleton
LEFT JOIN eligible_source AS eligible ON true
LEFT JOIN chat_read_receipts AS receipt
  ON receipt.chat_id = sqlc.arg(peer_id)
 AND receipt.fanout_id = eligible.fanout_id
 AND receipt.reader_id <> sqlc.arg(owner_id)
 AND EXISTS (
     SELECT 1 FROM chat_participants AS current_member
     WHERE current_member.chat_id = receipt.chat_id
       AND current_member.user_id = receipt.reader_id
 )
ORDER BY receipt.reader_id;
