-- The SQLite migration trigger upserts the durable marker from this update.
-- name: UpdateChannelPostMarker :execrows
UPDATE channel_participants
SET last_post_at = sqlite_now_unix_micros()
WHERE channel_id = sqlc.arg(channel_id)
  AND user_id = sqlc.arg(user_id);
