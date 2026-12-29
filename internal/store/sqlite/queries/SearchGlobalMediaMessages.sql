-- name: SearchGlobalMediaMessages :many
SELECT * FROM messages AS m
WHERE m.owner_id = sqlc.arg(owner_id)
  AND m.local_id IN (SELECT CAST(value AS INTEGER) FROM json_each(sqlc.arg(local_ids)))
  AND m.deleted = false
  AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
  AND (m.peer_type <> 2 OR EXISTS (
      SELECT 1 FROM chat_participants AS cp
      WHERE cp.chat_id = m.peer_id AND cp.user_id = m.owner_id
  ))
  AND EXISTS (
      SELECT 1 FROM json_each(sqlc.arg(tags)) AS wanted
      WHERE CASE CAST(wanted.value AS INTEGER)
          WHEN 3 THEN sqlite_message_has_url(m.message)
          ELSE (m.media_kinds & CASE CAST(wanted.value AS INTEGER)
              WHEN 1 THEN 2 WHEN 2 THEN 1 WHEN 4 THEN 4 WHEN 5 THEN 8 WHEN 7 THEN 48 WHEN 8 THEN 64
          END) <> 0
      END
  )
  AND NOT EXISTS (
      SELECT 1 FROM json_each(sqlite_search_terms_json(sqlc.arg(query))) AS word
      WHERE word.value NOT IN (
          SELECT have.value FROM json_each(sqlite_search_terms_json(m.message)) AS have
      )
  );
