-- SQLite form of PostgreSQL migration 20261227000018.

CREATE INDEX messages_private_music_idx
    ON messages (owner_id, ttl_period, date DESC, peer_id DESC, local_id DESC)
    WHERE peer_type = 1 AND deleted = false AND (media_kinds & 64) <> 0;
