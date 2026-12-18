-- Keep the dialog preview lookup through unexpired TTL posts indexed while
-- expired posts accumulate above the newest visible post.
CREATE INDEX channel_messages_visible_expiry_idx
ON channel_messages(channel_id, expires_at, local_id)
WHERE deleted = 0 AND expires_at IS NOT NULL;
