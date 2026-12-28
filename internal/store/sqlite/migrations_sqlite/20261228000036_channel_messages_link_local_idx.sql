-- SQLite form of PostgreSQL migration 20261228000036.

CREATE INDEX channel_messages_link_local_idx
    ON channel_messages (channel_id, ttl_period, (local_id + 0))
    WHERE deleted = false AND action_type = 0 AND sqlite_message_has_url(message);
