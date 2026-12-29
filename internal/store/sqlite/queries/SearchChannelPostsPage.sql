-- name: SearchChannelPostsPage :many
SELECT post.channel_id, post.local_id, post.from_id, post.date, post.message,
       post.edit_date, post.deleted, post.random_id, post.grouped_id, post.file_id,
       post.sticker_document_id, post.reply_to_msg_id, post.action_type,
       post.ttl_period, post.post_author, post.entities, post.quote_text, post.quote_entities, post.quote_offset,
       post.fwd_from_id, post.fwd_date, post.fwd_channel_id, post.fwd_channel_post, post.fwd_post_author
FROM channel_messages post
JOIN channel_participants cp
  ON cp.channel_id = post.channel_id
 AND cp.user_id = sqlc.arg(owner_id)
JOIN users viewer
  ON viewer.id = cp.user_id
 AND viewer.deleted_at IS NULL
WHERE post.channel_id = sqlc.arg(channel_id)
  AND post.deleted = false
  AND (post.expires_at IS NULL OR post.expires_at > sqlite_now_unix_micros())
  AND post.local_id > cp.available_min_id
  AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros())
  AND EXISTS (
      SELECT 1 FROM channels c
      WHERE c.id = sqlc.arg(channel_id) AND c.deleted_at IS NULL
  )
  AND post.action_type = 0
  AND EXISTS (
      SELECT 1 FROM channel_messages_search_fts
      WHERE channel_messages_search_fts.rowid = post.rowid
        AND channel_messages_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))
  )
  AND (sqlc.arg(offset_id) = 0 OR post.local_id < sqlc.arg(offset_id))
ORDER BY post.local_id DESC
LIMIT sqlc.arg(lim);
