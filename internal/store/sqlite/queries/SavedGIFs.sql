-- name: SavedGIFs :many
SELECT f.* FROM saved_gifs sg
JOIN files f ON f.id = sg.file_id
WHERE sg.owner_id = ?1
  AND f.stored = true
  AND f.media_kind = 'document'
  AND sqlite_text_array_contains(f.subtype_rights, 'send_gifs')
  AND f.mime_type IN ('video/mp4', 'image/gif')
  AND (
      EXISTS (
          SELECT 1 FROM messages m
          WHERE m.owner_id = ?1 AND m.file_id <> 0 AND m.file_id = f.id AND m.deleted = 0
            AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
      )
      OR EXISTS (
          SELECT 1 FROM channel_messages cm
          JOIN channel_participants cp
            ON cp.channel_id = cm.channel_id AND cp.user_id = ?1
          JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
          WHERE cm.file_id = f.id
            AND cm.deleted = 0
            AND cm.local_id > cp.available_min_id
            AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
            AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros())
      )
  )
ORDER BY sg.saved_at DESC, sg.file_id DESC
LIMIT ?2;
