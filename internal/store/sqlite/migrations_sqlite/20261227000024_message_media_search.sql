-- SQLite form of PostgreSQL migrations 20261227000024 to 20261227000026: one
-- row per message, media filter and word, ordered so that a media search with a
-- text reads only the words' live rows, and the number of rows each word has in
-- a chat or channel, so that the search walks the rarest one. SQLite applies
-- migrations before the store serves anything, so existing rows are indexed
-- here.

CREATE TABLE _sqlite_media_search_postings (
    owner_id INTEGER NOT NULL,
    tag INTEGER NOT NULL,
    scope INTEGER NOT NULL,
    lexeme TEXT NOT NULL,
    ttl_period INTEGER NOT NULL,
    date INTEGER NOT NULL,
    peer_id INTEGER NOT NULL,
    local_id INTEGER NOT NULL,
    PRIMARY KEY (owner_id, tag, lexeme, scope, ttl_period, date, peer_id, local_id)
) WITHOUT ROWID;

CREATE TABLE _sqlite_channel_media_search_postings (
    channel_id INTEGER NOT NULL,
    tag INTEGER NOT NULL,
    lexeme TEXT NOT NULL,
    ttl_period INTEGER NOT NULL,
    date INTEGER NOT NULL,
    local_id INTEGER NOT NULL,
    PRIMARY KEY (channel_id, tag, lexeme, ttl_period, date, local_id)
) WITHOUT ROWID;

CREATE TABLE _sqlite_media_search_counts (
    owner_id INTEGER NOT NULL,
    tag INTEGER NOT NULL,
    lexeme TEXT NOT NULL,
    scope INTEGER NOT NULL,
    postings INTEGER NOT NULL,
    PRIMARY KEY (owner_id, tag, lexeme, scope)
) WITHOUT ROWID;

-- The message triggers insert with OR IGNORE, which would override an upsert
-- here, so the row is created and then counted.
CREATE TRIGGER _sqlite_media_search_postings_counted
AFTER INSERT ON _sqlite_media_search_postings
BEGIN
    INSERT OR IGNORE INTO _sqlite_media_search_counts (owner_id, tag, lexeme, scope, postings)
    VALUES (NEW.owner_id, NEW.tag, NEW.lexeme, NEW.scope, 0);
    UPDATE _sqlite_media_search_counts SET postings = postings + 1
    WHERE owner_id = NEW.owner_id AND tag = NEW.tag AND lexeme = NEW.lexeme AND scope = NEW.scope;
END;

CREATE TRIGGER _sqlite_media_search_postings_uncounted
AFTER DELETE ON _sqlite_media_search_postings
BEGIN
    UPDATE _sqlite_media_search_counts SET postings = postings - 1
    WHERE owner_id = OLD.owner_id AND tag = OLD.tag AND lexeme = OLD.lexeme AND scope = OLD.scope;
    DELETE FROM _sqlite_media_search_counts
    WHERE owner_id = OLD.owner_id AND tag = OLD.tag AND lexeme = OLD.lexeme AND scope = OLD.scope AND postings = 0;
END;

CREATE TABLE _sqlite_channel_media_search_counts (
    channel_id INTEGER NOT NULL,
    tag INTEGER NOT NULL,
    lexeme TEXT NOT NULL,
    postings INTEGER NOT NULL,
    PRIMARY KEY (channel_id, tag, lexeme)
) WITHOUT ROWID;

-- The message triggers insert with OR IGNORE, which would override an upsert
-- here, so the row is created and then counted.
CREATE TRIGGER _sqlite_channel_media_search_postings_counted
AFTER INSERT ON _sqlite_channel_media_search_postings
BEGIN
    INSERT OR IGNORE INTO _sqlite_channel_media_search_counts (channel_id, tag, lexeme, postings)
    VALUES (NEW.channel_id, NEW.tag, NEW.lexeme, 0);
    UPDATE _sqlite_channel_media_search_counts SET postings = postings + 1
    WHERE channel_id = NEW.channel_id AND tag = NEW.tag AND lexeme = NEW.lexeme;
END;

CREATE TRIGGER _sqlite_channel_media_search_postings_uncounted
AFTER DELETE ON _sqlite_channel_media_search_postings
BEGIN
    UPDATE _sqlite_channel_media_search_counts SET postings = postings - 1
    WHERE channel_id = OLD.channel_id AND tag = OLD.tag AND lexeme = OLD.lexeme;
    DELETE FROM _sqlite_channel_media_search_counts
    WHERE channel_id = OLD.channel_id AND tag = OLD.tag AND lexeme = OLD.lexeme AND postings = 0;
END;

CREATE TRIGGER messages_media_postings_after_insert
AFTER INSERT ON messages
WHEN NEW.file_id <> 0 OR sqlite_message_has_url(NEW.message)
BEGIN
    INSERT OR IGNORE INTO _sqlite_media_search_postings
        (owner_id, tag, scope, lexeme, ttl_period, date, peer_id, local_id)
    SELECT m.owner_id, kind.tag, CASE WHEN m.peer_type = 1 THEN 0 ELSE m.peer_id END,
           CAST(term.value AS TEXT), m.ttl_period, m.date, m.peer_id, m.local_id
    FROM messages AS m
    CROSS JOIN (SELECT 1 AS tag, 2 AS bits
        UNION ALL SELECT 2, 1
        UNION ALL SELECT 3, 0
        UNION ALL SELECT 4, 4
        UNION ALL SELECT 5, 8
        UNION ALL SELECT 7, 48
        UNION ALL SELECT 8, 64) AS kind
    CROSS JOIN json_each(sqlite_search_terms_json(m.message)) AS term
    WHERE m.owner_id = NEW.owner_id AND m.local_id = NEW.local_id AND m.deleted = false
      AND ((m.media_kinds & kind.bits) <> 0 OR (kind.bits = 0 AND sqlite_message_has_url(m.message)));
END;

CREATE TRIGGER messages_media_postings_after_update
AFTER UPDATE OF message, media_kinds, deleted, ttl_period, date, peer_type, peer_id ON messages
WHEN coalesce(NEW.media_kinds, 0) <> 0 OR coalesce(OLD.media_kinds, 0) <> 0
    OR sqlite_message_has_url(NEW.message) OR sqlite_message_has_url(OLD.message)
BEGIN
    DELETE FROM _sqlite_media_search_postings
    WHERE owner_id = OLD.owner_id AND local_id = OLD.local_id;
    INSERT OR IGNORE INTO _sqlite_media_search_postings
        (owner_id, tag, scope, lexeme, ttl_period, date, peer_id, local_id)
    SELECT m.owner_id, kind.tag, CASE WHEN m.peer_type = 1 THEN 0 ELSE m.peer_id END,
           CAST(term.value AS TEXT), m.ttl_period, m.date, m.peer_id, m.local_id
    FROM messages AS m
    CROSS JOIN (SELECT 1 AS tag, 2 AS bits
        UNION ALL SELECT 2, 1
        UNION ALL SELECT 3, 0
        UNION ALL SELECT 4, 4
        UNION ALL SELECT 5, 8
        UNION ALL SELECT 7, 48
        UNION ALL SELECT 8, 64) AS kind
    CROSS JOIN json_each(sqlite_search_terms_json(m.message)) AS term
    WHERE m.owner_id = NEW.owner_id AND m.local_id = NEW.local_id AND m.deleted = false
      AND ((m.media_kinds & kind.bits) <> 0 OR (kind.bits = 0 AND sqlite_message_has_url(m.message)));
END;

CREATE TRIGGER messages_media_postings_after_delete
AFTER DELETE ON messages
BEGIN
    DELETE FROM _sqlite_media_search_postings
    WHERE owner_id = OLD.owner_id AND local_id = OLD.local_id;
END;

CREATE TRIGGER channel_messages_media_postings_after_insert
AFTER INSERT ON channel_messages
WHEN NEW.file_id IS NOT NULL OR sqlite_message_has_url(NEW.message)
BEGIN
    INSERT OR IGNORE INTO _sqlite_channel_media_search_postings
        (channel_id, tag, lexeme, ttl_period, date, local_id)
    SELECT m.channel_id, kind.tag, CAST(term.value AS TEXT), m.ttl_period, m.date, m.local_id
    FROM channel_messages AS m
    CROSS JOIN (SELECT 1 AS tag, 2 AS bits
        UNION ALL SELECT 2, 1
        UNION ALL SELECT 3, 0
        UNION ALL SELECT 4, 4
        UNION ALL SELECT 5, 8
        UNION ALL SELECT 7, 48
        UNION ALL SELECT 8, 64) AS kind
    CROSS JOIN json_each(sqlite_search_terms_json(m.message)) AS term
    WHERE m.channel_id = NEW.channel_id AND m.local_id = NEW.local_id AND m.deleted = false AND m.action_type = 0
      AND ((m.media_kinds & kind.bits) <> 0 OR (kind.bits = 0 AND sqlite_message_has_url(m.message)));
END;

CREATE TRIGGER channel_messages_media_postings_after_update
AFTER UPDATE OF message, media_kinds, deleted, ttl_period, date, action_type ON channel_messages
WHEN coalesce(NEW.media_kinds, 0) <> 0 OR coalesce(OLD.media_kinds, 0) <> 0
    OR sqlite_message_has_url(NEW.message) OR sqlite_message_has_url(OLD.message)
BEGIN
    DELETE FROM _sqlite_channel_media_search_postings
    WHERE channel_id = OLD.channel_id AND local_id = OLD.local_id;
    INSERT OR IGNORE INTO _sqlite_channel_media_search_postings
        (channel_id, tag, lexeme, ttl_period, date, local_id)
    SELECT m.channel_id, kind.tag, CAST(term.value AS TEXT), m.ttl_period, m.date, m.local_id
    FROM channel_messages AS m
    CROSS JOIN (SELECT 1 AS tag, 2 AS bits
        UNION ALL SELECT 2, 1
        UNION ALL SELECT 3, 0
        UNION ALL SELECT 4, 4
        UNION ALL SELECT 5, 8
        UNION ALL SELECT 7, 48
        UNION ALL SELECT 8, 64) AS kind
    CROSS JOIN json_each(sqlite_search_terms_json(m.message)) AS term
    WHERE m.channel_id = NEW.channel_id AND m.local_id = NEW.local_id AND m.deleted = false AND m.action_type = 0
      AND ((m.media_kinds & kind.bits) <> 0 OR (kind.bits = 0 AND sqlite_message_has_url(m.message)));
END;

CREATE TRIGGER channel_messages_media_postings_after_delete
AFTER DELETE ON channel_messages
BEGIN
    DELETE FROM _sqlite_channel_media_search_postings
    WHERE channel_id = OLD.channel_id AND local_id = OLD.local_id;
END;

INSERT OR IGNORE INTO _sqlite_media_search_postings
        (owner_id, tag, scope, lexeme, ttl_period, date, peer_id, local_id)
    SELECT m.owner_id, kind.tag, CASE WHEN m.peer_type = 1 THEN 0 ELSE m.peer_id END,
           CAST(term.value AS TEXT), m.ttl_period, m.date, m.peer_id, m.local_id
    FROM messages AS m
    CROSS JOIN (SELECT 1 AS tag, 2 AS bits
        UNION ALL SELECT 2, 1
        UNION ALL SELECT 3, 0
        UNION ALL SELECT 4, 4
        UNION ALL SELECT 5, 8
        UNION ALL SELECT 7, 48
        UNION ALL SELECT 8, 64) AS kind
    CROSS JOIN json_each(sqlite_search_terms_json(m.message)) AS term
    WHERE m.deleted = false
      AND ((m.media_kinds & kind.bits) <> 0 OR (kind.bits = 0 AND sqlite_message_has_url(m.message)));

INSERT OR IGNORE INTO _sqlite_channel_media_search_postings
        (channel_id, tag, lexeme, ttl_period, date, local_id)
    SELECT m.channel_id, kind.tag, CAST(term.value AS TEXT), m.ttl_period, m.date, m.local_id
    FROM channel_messages AS m
    CROSS JOIN (SELECT 1 AS tag, 2 AS bits
        UNION ALL SELECT 2, 1
        UNION ALL SELECT 3, 0
        UNION ALL SELECT 4, 4
        UNION ALL SELECT 5, 8
        UNION ALL SELECT 7, 48
        UNION ALL SELECT 8, 64) AS kind
    CROSS JOIN json_each(sqlite_search_terms_json(m.message)) AS term
    WHERE m.deleted = false AND m.action_type = 0
      AND ((m.media_kinds & kind.bits) <> 0 OR (kind.bits = 0 AND sqlite_message_has_url(m.message)));
