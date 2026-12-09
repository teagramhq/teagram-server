-- name: HistoryPageByDate :many
SELECT * FROM messages
WHERE owner_id = sqlc.arg(owner_id)
  AND peer_type = sqlc.arg(peer_type)
  AND peer_id = sqlc.arg(peer_id)
  AND deleted = false
  AND (expires_at IS NULL OR expires_at > sqlite_now_unix_micros())
  AND date < sqlc.arg(offset_date) * 1000000
ORDER BY date DESC, local_id DESC
LIMIT sqlc.arg(lim)
OFFSET max(0, sqlc.arg(add_offset));
