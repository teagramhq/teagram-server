-- SQLite form of PostgreSQL migration 20261227000009.

CREATE INDEX messages_private_video_idx
    ON messages (owner_id, ttl_period, date DESC, peer_id DESC, local_id DESC)
    WHERE peer_type = 1 AND deleted = false AND (media_kinds & 4) <> 0;
