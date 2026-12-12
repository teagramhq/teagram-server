CREATE INDEX temporary_auth_keys_expires_at_id_idx
    ON temporary_auth_keys (expires_at, id);
