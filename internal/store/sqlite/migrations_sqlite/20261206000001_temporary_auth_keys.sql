CREATE TABLE temporary_auth_keys (
    id INTEGER NOT NULL,
    key_value BLOB NOT NULL,
    permanent_auth_key_id INTEGER,
    created_at INTEGER NOT NULL CONSTRAINT temporary_auth_keys_created_at_integer CHECK (
        created_at IS NULL OR typeof(created_at) = 'integer'
    ),
    expires_at INTEGER NOT NULL CONSTRAINT temporary_auth_keys_expires_at_integer CHECK (
        expires_at IS NULL OR typeof(expires_at) = 'integer'
    ),
    CONSTRAINT temporary_auth_keys_pkey PRIMARY KEY (id),
    CONSTRAINT temporary_auth_keys_permanent_auth_key_id_fkey FOREIGN KEY (permanent_auth_key_id) REFERENCES auth_keys(
        id
    ) ON DELETE CASCADE
);

CREATE INDEX temporary_auth_keys_permanent_auth_key_id_idx
    ON temporary_auth_keys (permanent_auth_key_id)
    WHERE permanent_auth_key_id IS NOT NULL;
