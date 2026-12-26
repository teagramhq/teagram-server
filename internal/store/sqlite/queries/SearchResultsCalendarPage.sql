-- name: SearchResultsCalendarPage :many
SELECT m.owner_id, m.local_id, m.peer_id, m.from_id, m.date, m.message, m.out, m.edit_date, m.deleted, m.random_id, m.peer_local_id, m.peer_type, m.fanout_id, m.action_type, m.action_user_id, m.file_id, m.reply_to_msg_id, m.fwd_from_id, m.fwd_date, m.fwd_channel_id, m.fwd_channel_post, m.message_tsv, m.reply_to_trusted, m.grouped_id, m.fwd_post_author, m.ttl_period, m.expires_at, m.entities, m.sticker_document_id, m.quote_text, m.quote_entities, m.quote_offset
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
ORDER BY m.date DESC, m.local_id DESC
LIMIT sqlc.arg(lim);
