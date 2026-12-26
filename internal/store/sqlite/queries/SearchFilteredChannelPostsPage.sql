-- name: SearchFilteredChannelPostsPage :many
SELECT post.channel_id, post.local_id, post.from_id, post.date, post.message,
       post.edit_date, post.deleted, post.random_id, post.grouped_id,
       post.file_id, post.sticker_document_id, post.reply_to_msg_id,
       post.action_type, post.ttl_period, post.post_author, post.entities, post.quote_text, post.quote_entities, post.quote_offset,
       post.fwd_from_id, post.fwd_date, post.fwd_channel_id, post.fwd_channel_post, post.fwd_post_author
FROM channel_messages post
WHERE post.channel_id = sqlc.arg(channel_id)
  AND post.deleted = false
  AND (post.expires_at IS NULL OR post.expires_at > sqlite_now_unix_micros())
  AND post.action_type = 0
  AND EXISTS (
      SELECT 1 FROM channel_participants cp
      WHERE cp.channel_id = post.channel_id
        AND cp.user_id = sqlc.arg(owner_id)
        AND post.local_id > cp.available_min_id
        AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros())
  )
  AND CASE sqlc.arg(filter)
      WHEN 1 THEN post.file_id IS NOT NULL AND EXISTS (
          SELECT 1 FROM files f WHERE f.id = post.file_id AND f.stored = true
            AND f.media_kind = 'document'
      )
      WHEN 2 THEN post.file_id IS NOT NULL AND EXISTS (
          SELECT 1 FROM files f WHERE f.id = post.file_id AND f.stored = true
            AND f.media_kind = 'photo'
      )
      WHEN 3 THEN sqlite_message_has_url(post.message)
      WHEN 4 THEN post.file_id IS NOT NULL AND EXISTS (
          SELECT 1 FROM files f WHERE f.id = post.file_id AND f.stored = true
            AND sqlite_text_array_contains(f.subtype_rights, 'send_videos')
      )
      WHEN 5 THEN post.file_id IS NOT NULL AND EXISTS (
          SELECT 1 FROM files f WHERE f.id = post.file_id AND f.stored = true
            AND sqlite_text_array_contains(f.subtype_rights, 'send_gifs')
      )
      WHEN 6 THEN false
      WHEN 7 THEN post.file_id IS NOT NULL AND EXISTS (
          SELECT 1 FROM files f WHERE f.id = post.file_id AND f.stored = true
            AND (sqlite_text_array_contains(f.subtype_rights, 'send_roundvideos') OR sqlite_text_array_contains(f.subtype_rights, 'send_voices'))
      )
      WHEN 8 THEN post.file_id IS NOT NULL AND EXISTS (
          SELECT 1 FROM files f WHERE f.id = post.file_id AND f.stored = true
            AND sqlite_text_array_contains(f.subtype_rights, 'send_audios')
      )
      WHEN 9 THEN post.file_id IS NOT NULL AND EXISTS (
          SELECT 1 FROM files f WHERE f.id = post.file_id AND f.stored = true
            AND (f.media_kind = 'photo' OR sqlite_text_array_contains(f.subtype_rights, 'send_videos'))
      )
      ELSE false
  END
  AND (sqlc.arg(query) = '' OR EXISTS (SELECT 1 FROM channel_messages_search_fts WHERE channel_messages_search_fts.rowid = post.rowid AND channel_messages_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))))
  AND (sqlc.arg(offset_id) = 0 OR post.local_id < sqlc.arg(offset_id))
ORDER BY post.local_id DESC
LIMIT sqlc.arg(lim);

-- SearchPinnedChannelPostForMember returns the active pinned post only while
-- the viewer has an unbanned participant row and the pin is above its history
-- floor. Posts are shared, so unlike chat pins the channel local_id is the wire id.
