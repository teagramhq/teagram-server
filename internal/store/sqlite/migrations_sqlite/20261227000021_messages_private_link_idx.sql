-- SQLite form of PostgreSQL migration 20261227000021.

CREATE INDEX messages_private_link_idx
    ON messages (owner_id, ttl_period, date DESC, peer_id DESC, local_id DESC)
    WHERE peer_type = 1 AND deleted = false AND sqlite_message_has_url(message);
