-- Bound dialog preview lookup through never-expiring posts when deleted rows
-- trail the newest visible post. Build concurrently to keep channel writes
-- available; rollback drops this additive index.
-- atlas:txmode none

CREATE INDEX CONCURRENTLY channel_messages_visible_local_idx
    ON channel_messages (channel_id, local_id DESC)
    WHERE deleted = false AND expires_at IS NULL;
