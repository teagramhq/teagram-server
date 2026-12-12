-- The expired temporary key sweep selects rows by expires_at on every batch.
-- The concurrent build avoids blocking temporary key writes; rollback drops
-- only this additive index.
-- atlas:txmode none

CREATE INDEX CONCURRENTLY temporary_auth_keys_expires_at_id_idx
    ON temporary_auth_keys (expires_at, id);
