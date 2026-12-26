-- SQLite form of PostgreSQL migration 20261227000004.

CREATE INDEX messages_group_document_idx
    ON messages (owner_id, peer_id, ttl_period, date DESC, local_id DESC)
    WHERE peer_type = 2 AND deleted = false AND (media_kinds & 2) <> 0;
