-- Bound dialog preview lookup through unexpired TTL posts when expired rows
-- trail the newest visible post. Build concurrently to keep channel writes
-- available; rollback drops this additive index.
-- atlas:txmode none

CREATE INDEX CONCURRENTLY channel_messages_visible_expiry_idx
    ON channel_messages (channel_id, expires_at, local_id)
    WHERE deleted = false AND expires_at IS NOT NULL;
