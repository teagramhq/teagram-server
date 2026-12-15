-- teagram: foreign-keys=off
-- The baseline checked expires_at against issued_at + '30 days', which SQLite
-- reads as 30 microseconds because timestamps are Unix microseconds. Rebuild
-- the table with the 30-day lifetime expressed in microseconds (2592000000000).
-- SQLite cannot alter a CHECK constraint in place, so every column, default,
-- other check, index and foreign key is restated here.

CREATE TABLE registration_invites_rebuilt (
    id INTEGER PRIMARY KEY,
    handle TEXT,
    secret_digest BLOB NOT NULL,
    issued_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT registration_invites_issued_at_integer CHECK (issued_at IS NULL OR typeof(issued_at) = 'integer'),
    expires_at INTEGER NOT NULL CONSTRAINT registration_invites_expires_at_integer CHECK (expires_at IS NULL OR typeof(expires_at) = 'integer'),
    state TEXT DEFAULT 'issued' NOT NULL,
    consumed_at INTEGER CONSTRAINT registration_invites_consumed_at_integer CHECK (consumed_at IS NULL OR typeof(consumed_at) = 'integer'),
    revoked_at INTEGER CONSTRAINT registration_invites_revoked_at_integer CHECK (revoked_at IS NULL OR typeof(revoked_at) = 'integer'),
    inviter_user_id INTEGER,
    consumed_by_user_id INTEGER,
    CONSTRAINT registration_invites_consumed_by_user_id_fkey FOREIGN KEY (consumed_by_user_id) REFERENCES users(id),
    CONSTRAINT registration_invites_inviter_user_id_fkey FOREIGN KEY (inviter_user_id) REFERENCES users(id),
    CONSTRAINT registration_invites_check CHECK ((expires_at > issued_at)),
    CONSTRAINT registration_invites_check1 CHECK ((expires_at <= (issued_at + 2592000000000))),
    CONSTRAINT registration_invites_check2 CHECK ((((state IN ('issued', 'expired')) AND (consumed_at IS NULL) AND (revoked_at IS NULL)) OR ((state = 'consumed') AND (consumed_at IS NOT NULL) AND (revoked_at IS NULL)) OR ((state = 'revoked') AND (consumed_at IS NULL) AND (revoked_at IS NOT NULL)))),
    CONSTRAINT registration_invites_handle_check CHECK ((handle <> '')),
    CONSTRAINT registration_invites_handle_inviter_kind_check CHECK ((((handle IS NOT NULL) AND (handle <> '') AND (inviter_user_id IS NULL)) OR ((handle IS NULL) AND (inviter_user_id IS NOT NULL)))),
    CONSTRAINT registration_invites_secret_digest_check CHECK ((length(CAST(secret_digest AS BLOB)) = 32)),
    CONSTRAINT registration_invites_state_check CHECK ((state IN ('issued', 'consumed', 'revoked', 'expired')))
);

INSERT INTO registration_invites_rebuilt (
    id, handle, secret_digest, issued_at, expires_at, state, consumed_at, revoked_at,
    inviter_user_id, consumed_by_user_id
)
SELECT
    id, handle, secret_digest, issued_at, expires_at, state, consumed_at, revoked_at,
    inviter_user_id, consumed_by_user_id
FROM registration_invites;

DROP TABLE registration_invites;

ALTER TABLE registration_invites_rebuilt RENAME TO registration_invites;

CREATE INDEX registration_invites_consumed_by_user_id_idx ON registration_invites (consumed_by_user_id) WHERE (consumed_by_user_id IS NOT NULL);
CREATE INDEX registration_invites_handle_idx ON registration_invites (handle, id);
CREATE INDEX registration_invites_inviter_issued_at_idx ON registration_invites (inviter_user_id, issued_at DESC, id DESC);
CREATE INDEX registration_invites_inviter_user_id_idx ON registration_invites (inviter_user_id) WHERE (inviter_user_id IS NOT NULL);
CREATE UNIQUE INDEX registration_invites_live_handle_idx ON registration_invites (handle) WHERE (state = 'issued');
CREATE UNIQUE INDEX registration_invites_secret_digest_idx ON registration_invites (secret_digest);
