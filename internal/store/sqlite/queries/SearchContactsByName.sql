-- name: SearchContactsByName :many
WITH candidates AS (
    SELECT DISTINCT peer_id AS id
    FROM dialogs
    WHERE owner_id = sqlc.arg(owner_id)
      AND peer_type = 1
)
SELECT u.id, u.phone, u.first_name, u.last_name, u.created_at, u.is_online, u.last_seen_at, u.deleted_at,
       un.handle AS username, u.kind,
       COALESCE(u.emoji_status_document_id, 0) AS emoji_status_document_id
FROM candidates
CROSS JOIN users u
CROSS JOIN users_search_fts
LEFT JOIN usernames un ON un.owner_type = 'user' AND un.owner_id = u.id
WHERE u.id = candidates.id
  AND u.deleted_at IS NULL
  AND users_search_fts.rowid = u.rowid
  AND users_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))
ORDER BY u.id
LIMIT sqlc.arg(lim);
