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

-- Each erasure and heartbeat lists the unflushed rows among all ever recorded.
CREATE INDEX account_erasures_pending_idx ON account_erasures (seq) WHERE NOT flushed;

CREATE TABLE account_erasure_state (
    singleton_id SMALLINT PRIMARY KEY,
    beat BIGINT NOT NULL,
    last_restore_at TIMESTAMPTZ NULL,
    CONSTRAINT account_erasure_state_singleton_id_check CHECK (singleton_id = 1)
);

-- A replayed erasure inserts the tombstone of an account created after the
-- restore point, possibly into a dump from before the first registration. A
-- tombstone takes no part in the administrator election and leaves it open. No
-- older binary inserts a deleted user, so it behaves as before.
CREATE OR REPLACE FUNCTION ensure_server_administration_closed()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.kind = 'bot' OR NEW.deleted_at IS NOT NULL THEN
        RETURN NEW;
    END IF;

    IF NOT EXISTS (
        SELECT 1
        FROM server_administration
        WHERE singleton_id = 1
          AND election_closed
    ) THEN
        RAISE EXCEPTION 'server administrator election is open';
    END IF;
    RETURN NEW;
END;
$$;
