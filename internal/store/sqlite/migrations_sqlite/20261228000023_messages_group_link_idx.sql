-- SQLite form of PostgreSQL migration 20261227000022.

CREATE INDEX messages_group_link_idx
    ON messages (owner_id, peer_id, ttl_period, date DESC, local_id DESC)
    WHERE peer_type = 2 AND deleted = false AND sqlite_message_has_url(message);
