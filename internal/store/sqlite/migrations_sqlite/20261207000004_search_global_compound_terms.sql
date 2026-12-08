-- Re-run existing postings with the compound-aware search tokenizer.
UPDATE _sqlite_global_search_postings_backfill
SET last_rowid = 0, high_rowid = NULL, complete = 0;
