-- SQLite form of PostgreSQL migration 20261227000014.

CREATE INDEX channel_messages_gif_idx
    ON channel_messages (channel_id, ttl_period, date DESC, local_id DESC)
    WHERE deleted = false AND action_type = 0 AND (media_kinds & 8) <> 0;
