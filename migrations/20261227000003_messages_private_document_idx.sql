-- One source of a messages.searchGlobal media filter, read newest first
-- within each message lifetime.
-- atlas:txmode none

CREATE INDEX CONCURRENTLY messages_private_document_idx
    ON messages (owner_id, ttl_period, date DESC, peer_id DESC, local_id DESC)
    WHERE peer_type = 1 AND deleted = false AND (media_kinds & 2) <> 0;
