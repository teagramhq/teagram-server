-- SQLite form of PostgreSQL migration 20261227000027.

CREATE INDEX channel_messages_local_date_idx
    ON channel_messages (channel_id, local_id, date)
    WHERE local_id > 0;
