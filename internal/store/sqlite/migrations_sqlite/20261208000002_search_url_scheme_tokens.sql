-- Rebuild FTS5 indexes after URL scheme tokens were removed from search.
INSERT INTO messages_search_fts(messages_search_fts) VALUES ('rebuild');
INSERT INTO channel_messages_search_fts(channel_messages_search_fts) VALUES ('rebuild');
INSERT INTO users_search_fts(users_search_fts) VALUES ('rebuild');
INSERT INTO channels_search_fts(channels_search_fts) VALUES ('rebuild');

-- Re-scan postings so completed indexes drop prior URL scheme lexemes.
UPDATE _sqlite_global_search_postings_backfill
SET last_rowid = 0, high_rowid = NULL, complete = 0;
