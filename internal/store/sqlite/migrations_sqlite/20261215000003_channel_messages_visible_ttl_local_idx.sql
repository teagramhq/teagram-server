-- Order TTL rows by local ID so dialog fallbacks can seek the newest visible
-- post without aggregating every unexpired TTL row.
CREATE INDEX channel_messages_visible_ttl_local_idx
ON channel_messages(channel_id, local_id DESC)
WHERE deleted = 0 AND expires_at IS NOT NULL;
