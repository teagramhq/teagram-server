-- SQLite form of PostgreSQL migration 20261227000023.

CREATE INDEX channel_messages_link_idx
    ON channel_messages (channel_id, ttl_period, date DESC, local_id DESC)
    WHERE deleted = false AND action_type = 0 AND sqlite_message_has_url(message);
