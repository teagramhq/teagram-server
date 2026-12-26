-- SQLite form of PostgreSQL migration 20261227000020.

CREATE INDEX channel_messages_music_idx
    ON channel_messages (channel_id, date DESC, local_id DESC)
    WHERE deleted = false AND action_type = 0 AND (media_kinds & 64) <> 0;
