-- SQLite form of PostgreSQL migration 20261227000005.

CREATE INDEX channel_messages_document_idx
    ON channel_messages (channel_id, ttl_period, date DESC, local_id DESC)
    WHERE deleted = false AND action_type = 0 AND (media_kinds & 2) <> 0;
