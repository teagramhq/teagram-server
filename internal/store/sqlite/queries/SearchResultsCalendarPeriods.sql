-- name: SearchResultsCalendarPeriods :many
SELECT (m.date / 86400000000) * 86400 AS date,
       MIN(m.local_id) AS min_msg_id,
       MAX(m.local_id) AS max_msg_id,
       COUNT(*) AS count
FROM messages AS m
WHERE m.owner_id = sqlc.arg(owner_id)
  AND m.peer_type = sqlc.arg(peer_type)
  AND m.peer_id = sqlc.arg(peer_id)
  AND m.peer_type IN (1, 2)
  AND m.deleted = false
  AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
  AND m.file_id <> 0
  AND (sqlc.arg(offset_date) = 0 OR m.date <= sqlc.arg(offset_date) * 1000000)
  AND (sqlc.arg(offset_id) = 0 OR m.local_id < sqlc.arg(offset_id))
  AND (m.peer_type <> 2 OR EXISTS (
      SELECT 1 FROM chat_participants cp
      WHERE cp.chat_id = m.peer_id AND cp.user_id = m.owner_id
  ))
  AND EXISTS (
      SELECT 1 FROM files f
      WHERE f.id = m.file_id AND f.stored = true
        AND (f.media_kind = 'photo' OR sqlite_text_array_contains(f.subtype_rights, 'send_videos'))
  )
GROUP BY m.date / 86400000000
ORDER BY 1 DESC;
