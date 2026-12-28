-- SQLite form of PostgreSQL migration 20261227000025: the postings are
-- ordered by their primary key; this finds a message's rows to replace.

CREATE INDEX _sqlite_messages_media_text_idx
    ON _sqlite_media_search_postings (owner_id, local_id);
