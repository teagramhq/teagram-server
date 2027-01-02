-- The outbox and restore state of the node-local erasure journal. The journal
-- itself is a separate file, never inside this database or its WAL.
CREATE TABLE account_erasures (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT DEFAULT 'account' NOT NULL,
    user_id INTEGER NOT NULL,
    deleted_at INTEGER NOT NULL CONSTRAINT account_erasures_deleted_at_integer CHECK (typeof(deleted_at) = 'integer'),
    flushed INTEGER DEFAULT 0 NOT NULL,
    CONSTRAINT account_erasures_kind_check CHECK ((kind IN ('account'))),
    CONSTRAINT account_erasures_kind_user_id_key UNIQUE (kind, user_id)
);

CREATE INDEX account_erasures_pending_idx ON account_erasures (seq) WHERE NOT flushed;

CREATE TABLE account_erasure_state (
    singleton_id INTEGER NOT NULL,
    beat INTEGER NOT NULL,
    last_restore_at INTEGER CONSTRAINT account_erasure_state_last_restore_at_integer CHECK (
        last_restore_at IS NULL OR typeof(last_restore_at) = 'integer'
    ),
    CONSTRAINT account_erasure_state_pkey PRIMARY KEY (singleton_id),
    CONSTRAINT account_erasure_state_singleton_id_check CHECK ((singleton_id = 1))
);

-- A replayed tombstone takes no part in the administrator election, so a dump
-- from before the first registration can take one and leave the election open.
DROP TRIGGER users_require_closed_server_administration;

CREATE TRIGGER users_require_closed_server_administration
AFTER INSERT ON users
WHEN NEW.kind <> 'bot' AND NEW.deleted_at IS NULL
BEGIN
    INSERT INTO _sqlite_human_user_guard(user_id) VALUES (NEW.id);
END;
