-- One source of a messages.searchGlobal media filter, read newest first.
-- atlas:txmode none

CREATE INDEX CONCURRENTLY messages_private_voice_idx
    ON messages (owner_id, date DESC, peer_id DESC, local_id DESC)
    WHERE peer_type = 1 AND deleted = false AND (media_kinds & 48) <> 0;
