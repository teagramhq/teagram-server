-- name: SearchMessagesByPostings :many
SELECT m.*
FROM messages_search_fts
JOIN messages AS m ON m.rowid = messages_search_fts.rowid
WHERE m.owner_id = sqlc.arg(owner_id)
  AND m.peer_type = sqlc.arg(peer_type)
  AND m.peer_id = sqlc.arg(peer_id)
  AND m.deleted = false
  AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
  AND messages_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))
  AND (sqlc.arg(offset_id) = 0 OR m.local_id < sqlc.arg(offset_id))
ORDER BY m.local_id DESC
LIMIT sqlc.arg(lim);
