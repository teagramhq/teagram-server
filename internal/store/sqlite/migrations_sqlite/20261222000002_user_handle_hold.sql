-- teagram: foreign-keys=off
-- A user_hold keeps an erased account's username unclaimable until hold_until.
-- SQLite cannot alter a CHECK constraint in place, so the table is rebuilt.

CREATE TABLE usernames_rebuilt (
    handle TEXT NOT NULL,
    owner_type TEXT NOT NULL,
    owner_id INTEGER NOT NULL,
    hold_creator_id INTEGER,
    hold_until INTEGER CONSTRAINT usernames_hold_until_integer CHECK (hold_until IS NULL OR typeof(hold_until) = 'integer'),
    CONSTRAINT usernames_pkey PRIMARY KEY (handle),
    CONSTRAINT usernames_channel_hold_fields_check CHECK ((((owner_type = 'channel_hold') AND (hold_creator_id IS NOT NULL) AND (hold_until IS NOT NULL)) OR ((owner_type = 'user_hold') AND (hold_creator_id IS NULL) AND (hold_until IS NOT NULL)) OR ((owner_type NOT IN ('channel_hold', 'user_hold')) AND (hold_creator_id IS NULL) AND (hold_until IS NULL)))),
    CONSTRAINT usernames_owner_type_check CHECK ((owner_type IN ('user', 'channel', 'channel_hold', 'user_hold')))
);

INSERT INTO usernames_rebuilt (handle, owner_type, owner_id, hold_creator_id, hold_until)
SELECT handle, owner_type, owner_id, hold_creator_id, hold_until
FROM usernames;

DROP TABLE usernames;

ALTER TABLE usernames_rebuilt RENAME TO usernames;

CREATE INDEX usernames_owner_idx ON usernames (owner_type, owner_id);
