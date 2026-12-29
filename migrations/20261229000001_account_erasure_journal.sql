-- account_erasures is the outbox of the node-local erasure journal. An erasure
-- and its row commit together, and the row is marked flushed once the journal
-- holds it. account_erasure_state carries the heartbeat that reveals a restore
-- and when one was last detected. Both tables are new, so an older binary
-- ignores them. There is no foreign key to users: a record outlives any
-- database state it was written against.
CREATE TABLE account_erasures (
    seq BIGSERIAL PRIMARY KEY,
    kind TEXT NOT NULL DEFAULT 'account',
    user_id BIGINT NOT NULL,
    deleted_at TIMESTAMPTZ NOT NULL,
    flushed BOOLEAN NOT NULL DEFAULT false,
    CONSTRAINT account_erasures_kind_check CHECK (kind IN ('account')),
    CONSTRAINT account_erasures_kind_user_id_key UNIQUE (kind, user_id)
);

CREATE TABLE account_erasure_state (
    singleton_id SMALLINT PRIMARY KEY,
    beat BIGINT NOT NULL,
    last_restore_at TIMESTAMPTZ NULL,
    CONSTRAINT account_erasure_state_singleton_id_check CHECK (singleton_id = 1)
);
