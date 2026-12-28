-- SQLite form of PostgreSQL migration 20261227000026: the postings are
-- ordered by their primary key; this finds a message's rows to replace.

CREATE INDEX _sqlite_channel_messages_media_text_idx
    ON _sqlite_channel_media_search_postings (channel_id, local_id);
