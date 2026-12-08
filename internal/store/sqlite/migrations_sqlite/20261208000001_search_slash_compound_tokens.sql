-- Rebuild FTS5 indexes after slash-compound tokenization changed.
INSERT INTO messages_search_fts(messages_search_fts) VALUES ('rebuild');
INSERT INTO channel_messages_search_fts(channel_messages_search_fts) VALUES ('rebuild');
INSERT INTO users_search_fts(users_search_fts) VALUES ('rebuild');
INSERT INTO channels_search_fts(channels_search_fts) VALUES ('rebuild');

-- Re-scan postings so completed batches replace the prior split lexemes.
UPDATE _sqlite_global_search_postings_backfill
SET last_rowid = 0, high_rowid = NULL, complete = 0;
