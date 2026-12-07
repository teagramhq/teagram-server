-- Temporary MTProto keys have no authorization state of their own. The only
-- authorization they may resolve to is an existing permanent key.
CREATE TABLE temporary_auth_keys (
    id                     BIGINT PRIMARY KEY,
    key_value              BYTEA NOT NULL,
    permanent_auth_key_id  BIGINT NULL REFERENCES auth_keys (id) ON DELETE CASCADE,
    created_at             TIMESTAMPTZ NOT NULL,
    expires_at             TIMESTAMPTZ NOT NULL
);

CREATE INDEX temporary_auth_keys_permanent_auth_key_id_idx
    ON temporary_auth_keys (permanent_auth_key_id)
    WHERE permanent_auth_key_id IS NOT NULL;
