CREATE TABLE _sqlite_message_search_postings (
    owner_id INTEGER NOT NULL,
    local_id INTEGER NOT NULL,
    lexeme TEXT NOT NULL,
    PRIMARY KEY (owner_id, local_id, lexeme),
    FOREIGN KEY (owner_id, local_id) REFERENCES messages(owner_id, local_id) ON DELETE CASCADE
);

CREATE INDEX _sqlite_message_search_postings_owner_lexeme_idx
    ON _sqlite_message_search_postings (owner_id, lexeme, local_id);

CREATE TABLE _sqlite_channel_message_search_postings (
    channel_id INTEGER NOT NULL,
    local_id INTEGER NOT NULL,
    lexeme TEXT NOT NULL,
    PRIMARY KEY (channel_id, local_id, lexeme),
    FOREIGN KEY (channel_id, local_id) REFERENCES channel_messages(channel_id, local_id) ON DELETE CASCADE
);

CREATE INDEX _sqlite_channel_message_search_postings_channel_lexeme_idx
    ON _sqlite_channel_message_search_postings (channel_id, lexeme, local_id);

CREATE TABLE _sqlite_global_search_postings_backfill (
    source_kind INTEGER PRIMARY KEY,
    last_rowid INTEGER NOT NULL DEFAULT 0,
    high_rowid INTEGER,
    complete INTEGER NOT NULL DEFAULT 0 CHECK (complete IN (0, 1))
);

INSERT INTO _sqlite_global_search_postings_backfill (source_kind) VALUES (0), (1);

CREATE TRIGGER messages_search_postings_after_insert
AFTER INSERT ON messages
BEGIN
    INSERT OR IGNORE INTO _sqlite_message_search_postings (owner_id, local_id, lexeme)
    SELECT new.owner_id, new.local_id, CAST(term.value AS TEXT)
    FROM json_each(sqlite_search_terms_json(new.message)) AS term;
END;

CREATE TRIGGER messages_search_postings_after_delete
AFTER DELETE ON messages
BEGIN
    DELETE FROM _sqlite_message_search_postings WHERE owner_id = old.owner_id AND local_id = old.local_id;
END;

CREATE TRIGGER messages_search_postings_after_update
AFTER UPDATE OF message, owner_id, local_id, peer_type, peer_id ON messages
BEGIN
    DELETE FROM _sqlite_message_search_postings WHERE owner_id = old.owner_id AND local_id = old.local_id;
    INSERT OR IGNORE INTO _sqlite_message_search_postings (owner_id, local_id, lexeme)
    SELECT new.owner_id, new.local_id, CAST(term.value AS TEXT)
    FROM json_each(sqlite_search_terms_json(new.message)) AS term;
END;

CREATE TRIGGER channel_messages_search_postings_after_insert
AFTER INSERT ON channel_messages
BEGIN
    INSERT OR IGNORE INTO _sqlite_channel_message_search_postings (channel_id, local_id, lexeme)
    SELECT new.channel_id, new.local_id, CAST(term.value AS TEXT)
    FROM json_each(sqlite_search_terms_json(new.message)) AS term;
END;

CREATE TRIGGER channel_messages_search_postings_after_delete
AFTER DELETE ON channel_messages
BEGIN
    DELETE FROM _sqlite_channel_message_search_postings
    WHERE channel_id = old.channel_id AND local_id = old.local_id;
END;

CREATE TRIGGER channel_messages_search_postings_after_update
AFTER UPDATE OF message, channel_id, local_id ON channel_messages
BEGIN
    DELETE FROM _sqlite_channel_message_search_postings
    WHERE channel_id = old.channel_id AND local_id = old.local_id;
    INSERT OR IGNORE INTO _sqlite_channel_message_search_postings (channel_id, local_id, lexeme)
    SELECT new.channel_id, new.local_id, CAST(term.value AS TEXT)
    FROM json_each(sqlite_search_terms_json(new.message)) AS term;
END;
