-- name: SearchFilteredMessagesPageAround :many
WITH matching AS MATERIALIZED (
    SELECT m.local_id
    FROM messages m
    WHERE m.owner_id = sqlc.arg(owner_id)
      AND m.peer_type = sqlc.arg(peer_type)
      AND m.peer_id = sqlc.arg(peer_id)
      AND m.peer_type IN (1, 2)
      AND m.deleted = false
      AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
      AND (m.peer_type <> 2 OR EXISTS (
          SELECT 1 FROM chat_participants cp
          WHERE cp.chat_id = m.peer_id AND cp.user_id = m.owner_id
      ))
      AND CASE sqlc.arg(filter)
          WHEN 1 THEN m.file_id <> 0 AND EXISTS (
              SELECT 1 FROM files f WHERE f.id = m.file_id AND f.stored = true
                AND f.media_kind = 'document'
          )
          WHEN 2 THEN m.file_id <> 0 AND EXISTS (
              SELECT 1 FROM files f WHERE f.id = m.file_id AND f.stored = true
                AND f.media_kind = 'photo'
          )
          WHEN 3 THEN sqlite_message_has_url(m.message)
          WHEN 4 THEN m.file_id <> 0 AND EXISTS (
              SELECT 1 FROM files f WHERE f.id = m.file_id AND f.stored = true
                AND sqlite_text_array_contains(f.subtype_rights, 'send_videos')
          )
          WHEN 5 THEN m.file_id <> 0 AND EXISTS (
              SELECT 1 FROM files f WHERE f.id = m.file_id AND f.stored = true
                AND sqlite_text_array_contains(f.subtype_rights, 'send_gifs')
          )
          WHEN 6 THEN EXISTS (
              SELECT 1 FROM poll_message_copies pmc
              WHERE pmc.owner_id = m.owner_id AND pmc.local_id = m.local_id
          )
          WHEN 7 THEN m.file_id <> 0 AND EXISTS (
              SELECT 1 FROM files f WHERE f.id = m.file_id AND f.stored = true
                AND (sqlite_text_array_contains(f.subtype_rights, 'send_roundvideos') OR sqlite_text_array_contains(f.subtype_rights, 'send_voices'))
          )
          WHEN 8 THEN m.file_id <> 0 AND EXISTS (
              SELECT 1 FROM files f WHERE f.id = m.file_id AND f.stored = true
                AND sqlite_text_array_contains(f.subtype_rights, 'send_audios')
          )
          WHEN 9 THEN m.file_id <> 0 AND EXISTS (
              SELECT 1 FROM files f WHERE f.id = m.file_id AND f.stored = true
                AND (f.media_kind = 'photo' OR sqlite_text_array_contains(f.subtype_rights, 'send_videos'))
          )
          ELSE false
      END
      AND (sqlc.arg(query) = '' OR EXISTS (SELECT 1 FROM messages_search_fts WHERE messages_search_fts.rowid = m.rowid AND messages_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))))
      AND (sqlc.arg(max_id) <= 0 OR m.local_id < sqlc.arg(max_id))
      AND (sqlc.arg(min_id) <= 0 OR m.local_id > sqlc.arg(min_id))
), page_offset AS (
    SELECT sqlite_greatest(
        COUNT(*) FILTER (WHERE local_id >= sqlc.arg(offset_id)) + sqlc.arg(add_offset),
        0
    ) AS skip
    FROM matching
), page AS (
    SELECT local_id FROM matching
    ORDER BY local_id DESC
    LIMIT sqlc.arg(lim)
    OFFSET (SELECT skip FROM page_offset)
)
SELECT m.*
FROM messages m
JOIN page ON page.local_id = m.local_id
WHERE m.owner_id = sqlc.arg(owner_id)
  AND m.peer_type = sqlc.arg(peer_type)
  AND m.peer_id = sqlc.arg(peer_id)
  AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
ORDER BY m.local_id DESC;

-- One bit per MediaSearchFilter, in enum order. Keep each predicate aligned
-- with CountFilteredMessages so batched counters match individual searches.
-- Each requested filter runs its original count predicate in one statement,
-- preserving its index plan while sharing the transaction and round trip.
