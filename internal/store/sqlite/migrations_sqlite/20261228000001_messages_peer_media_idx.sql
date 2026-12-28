-- The calendar search reads one dialog's media by ID or by date. Its text
-- history must not add to the cost.
CREATE INDEX messages_owner_peer_media_idx
ON messages(owner_id, peer_type, peer_id, local_id)
WHERE file_id <> 0;

CREATE INDEX messages_owner_peer_media_date_idx
ON messages(owner_id, peer_type, peer_id, date DESC, local_id DESC)
WHERE file_id <> 0;
