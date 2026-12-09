-- name: CaptureChatReadReceipts :execrows
INSERT INTO chat_read_receipts (chat_id, fanout_id, reader_id, sent_at)
SELECT sqlc.arg(peer_id), m.fanout_id, sqlc.arg(owner_id), m.date
FROM messages AS m
WHERE m.owner_id = sqlc.arg(owner_id)
  AND m.peer_type = sqlc.arg(peer_type)
  AND m.peer_id = sqlc.arg(peer_id)
  AND m.out = false AND m.deleted = false AND m.fanout_id <> 0
  AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
  AND m.local_id > sqlc.arg(after_id)
  AND m.local_id <= sqlc.arg(max_id)
  AND m.from_id IN (SELECT CAST(value AS INTEGER) FROM json_each(sqlc.arg(member_ids)))
  AND m.date > sqlite_now_unix_micros() - 604800000000
  AND EXISTS (
      SELECT 1 FROM messages AS sender
      WHERE sender.owner_id = m.from_id
        AND sender.fanout_id = m.fanout_id
        AND sender.out = true
        AND sender.peer_type = m.peer_type
        AND sender.peer_id = m.peer_id
  )
ON CONFLICT (chat_id, fanout_id, reader_id) DO NOTHING;
