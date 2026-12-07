-- teagram: foreign-keys=off
DROP TRIGGER messages_search_fts_after_insert;
DROP TRIGGER messages_search_fts_after_delete;
DROP TRIGGER messages_search_fts_after_update;
DROP TRIGGER channel_messages_search_fts_after_insert;
DROP TRIGGER channel_messages_search_fts_after_delete;
DROP TRIGGER channel_messages_search_fts_after_update;
DROP TRIGGER users_search_fts_after_insert;
DROP TRIGGER users_search_fts_after_delete;
DROP TRIGGER users_search_fts_after_update;
DROP TRIGGER channels_search_fts_after_insert;
DROP TRIGGER channels_search_fts_after_delete;
DROP TRIGGER channels_search_fts_after_update;

DROP TABLE messages_search_fts;
DROP TABLE channel_messages_search_fts;
DROP TABLE users_search_fts;
DROP TABLE channels_search_fts;

CREATE VIRTUAL TABLE messages_search_fts USING fts5(
    message,
    content = 'messages',
    content_rowid = 'rowid',
    tokenize = 'teagram_search'
);

CREATE VIRTUAL TABLE channel_messages_search_fts USING fts5(
    message,
    content = 'channel_messages',
    content_rowid = 'rowid',
    tokenize = 'teagram_search'
);

CREATE VIRTUAL TABLE users_search_fts USING fts5(
    first_name,
    last_name,
    content = 'users',
    content_rowid = 'rowid',
    tokenize = 'teagram_search'
);

CREATE VIRTUAL TABLE channels_search_fts USING fts5(
    title,
    content = 'channels',
    content_rowid = 'rowid',
    tokenize = 'teagram_search'
);

INSERT INTO messages_search_fts(messages_search_fts) VALUES ('rebuild');
INSERT INTO channel_messages_search_fts(channel_messages_search_fts) VALUES ('rebuild');
INSERT INTO users_search_fts(users_search_fts) VALUES ('rebuild');
INSERT INTO channels_search_fts(channels_search_fts) VALUES ('rebuild');

CREATE TRIGGER messages_search_fts_after_insert
AFTER INSERT ON messages
BEGIN
    INSERT INTO messages_search_fts(rowid, message) VALUES (new.rowid, new.message);
END;

CREATE TRIGGER messages_search_fts_after_delete
AFTER DELETE ON messages
BEGIN
    INSERT INTO messages_search_fts(messages_search_fts, rowid, message)
    VALUES ('delete', old.rowid, old.message);
END;

CREATE TRIGGER messages_search_fts_after_update
AFTER UPDATE OF message ON messages
BEGIN
    INSERT INTO messages_search_fts(messages_search_fts, rowid, message)
    VALUES ('delete', old.rowid, old.message);
    INSERT INTO messages_search_fts(rowid, message) VALUES (new.rowid, new.message);
END;

CREATE TRIGGER channel_messages_search_fts_after_insert
AFTER INSERT ON channel_messages
BEGIN
    INSERT INTO channel_messages_search_fts(rowid, message) VALUES (new.rowid, new.message);
END;

CREATE TRIGGER channel_messages_search_fts_after_delete
AFTER DELETE ON channel_messages
BEGIN
    INSERT INTO channel_messages_search_fts(channel_messages_search_fts, rowid, message)
    VALUES ('delete', old.rowid, old.message);
END;

CREATE TRIGGER channel_messages_search_fts_after_update
AFTER UPDATE OF message ON channel_messages
BEGIN
    INSERT INTO channel_messages_search_fts(channel_messages_search_fts, rowid, message)
    VALUES ('delete', old.rowid, old.message);
    INSERT INTO channel_messages_search_fts(rowid, message) VALUES (new.rowid, new.message);
END;

CREATE TRIGGER users_search_fts_after_insert
AFTER INSERT ON users
BEGIN
    INSERT INTO users_search_fts(rowid, first_name, last_name)
    VALUES (new.rowid, new.first_name, new.last_name);
END;

CREATE TRIGGER users_search_fts_after_delete
AFTER DELETE ON users
BEGIN
    INSERT INTO users_search_fts(users_search_fts, rowid, first_name, last_name)
    VALUES ('delete', old.rowid, old.first_name, old.last_name);
END;

CREATE TRIGGER users_search_fts_after_update
AFTER UPDATE OF first_name, last_name ON users
BEGIN
    INSERT INTO users_search_fts(users_search_fts, rowid, first_name, last_name)
    VALUES ('delete', old.rowid, old.first_name, old.last_name);
    INSERT INTO users_search_fts(rowid, first_name, last_name)
    VALUES (new.rowid, new.first_name, new.last_name);
END;

CREATE TRIGGER channels_search_fts_after_insert
AFTER INSERT ON channels
BEGIN
    INSERT INTO channels_search_fts(rowid, title) VALUES (new.rowid, new.title);
END;

CREATE TRIGGER channels_search_fts_after_delete
AFTER DELETE ON channels
BEGIN
    INSERT INTO channels_search_fts(channels_search_fts, rowid, title)
    VALUES ('delete', old.rowid, old.title);
END;

CREATE TRIGGER channels_search_fts_after_update
AFTER UPDATE OF title ON channels
BEGIN
    INSERT INTO channels_search_fts(channels_search_fts, rowid, title)
    VALUES ('delete', old.rowid, old.title);
    INSERT INTO channels_search_fts(rowid, title) VALUES (new.rowid, new.title);
END;
