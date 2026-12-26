-- Give existing messages their media kind, as PostgreSQL migration
-- 20261227000002 does in batches. SQLite applies migrations before the store
-- serves anything, so one statement per table is enough.

UPDATE messages
SET
    media_kinds
    = coalesce((SELECT k.media_kinds FROM _sqlite_file_media_kinds AS k WHERE k.file_id = messages.file_id), 0)
WHERE
    file_id <> 0
    AND media_kinds IS NOT coalesce((SELECT k.media_kinds FROM _sqlite_file_media_kinds AS k WHERE k.file_id = messages.file_id), 0);

UPDATE channel_messages
SET
    media_kinds
    = coalesce((SELECT k.media_kinds FROM _sqlite_file_media_kinds AS k WHERE k.file_id = channel_messages.file_id), 0)
WHERE
    file_id IS NOT NULL
    AND media_kinds IS NOT coalesce((SELECT k.media_kinds FROM _sqlite_file_media_kinds AS k WHERE k.file_id = channel_messages.file_id), 0);
