-- name: SearchGlobalMediaPosts :many
SELECT cm.channel_id, cm.local_id, cm.from_id, cm.date, cm.message, cm.edit_date, cm.deleted,
       cm.random_id, cm.grouped_id, cm.file_id, cm.sticker_document_id, cm.reply_to_msg_id,
       cm.action_type, cm.ttl_period,
       cm.post_author, cm.entities, cm.quote_text, cm.quote_entities, cm.quote_offset,
       cm.fwd_from_id, cm.fwd_date, cm.fwd_channel_id, cm.fwd_channel_post, cm.fwd_post_author
FROM channel_messages AS cm
JOIN channel_participants AS cp ON cp.channel_id = cm.channel_id AND cp.user_id = sqlc.arg(user_id)
JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
WHERE cm.channel_id = sqlc.arg(channel_id)
  AND cm.local_id IN (SELECT CAST(value AS INTEGER) FROM json_each(sqlc.arg(local_ids)))
  AND cm.deleted = false
  AND cm.action_type = 0
  AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
  AND cm.local_id > cp.available_min_id
  AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros())
  AND EXISTS (
      SELECT 1 FROM channels AS c
      WHERE c.id = cm.channel_id AND c.deleted_at IS NULL
  )
  AND EXISTS (
      SELECT 1 FROM json_each(sqlc.arg(tags)) AS wanted
      WHERE CASE CAST(wanted.value AS INTEGER)
          WHEN 3 THEN sqlite_message_has_url(cm.message)
          ELSE (cm.media_kinds & CASE CAST(wanted.value AS INTEGER)
              WHEN 1 THEN 2 WHEN 2 THEN 1 WHEN 4 THEN 4 WHEN 5 THEN 8 WHEN 7 THEN 48 WHEN 8 THEN 64
          END) <> 0
      END
  )
  AND NOT EXISTS (
      SELECT 1 FROM json_each(sqlite_search_terms_json(sqlc.arg(query))) AS word
      WHERE word.value NOT IN (
          SELECT have.value FROM json_each(sqlite_search_terms_json(cm.message)) AS have
      )
  );
