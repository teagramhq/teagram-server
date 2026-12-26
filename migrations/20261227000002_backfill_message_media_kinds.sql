-- Give existing messages their media kind in committed batches. The triggers of
-- the previous migration cover rows written meanwhile. Running this again
-- changes nothing.
-- atlas:txmode none
-- atlas:nolint blocking
-- atlas:lock-waiver: Backfill commits at most 500 rows; schema DDL is outside this block.

DO $migration$
DECLARE
    last_scope_id BIGINT := 0;
    last_local_id BIGINT := 0;
    high_scope_id BIGINT;
    high_local_id BIGINT;
    scope_ids BIGINT[];
    local_ids BIGINT[];
BEGIN
    SELECT source.owner_id, source.local_id
      INTO high_scope_id, high_local_id
      FROM messages AS source
     ORDER BY source.owner_id DESC, source.local_id DESC
     LIMIT 1;
    COMMIT;

    WHILE high_scope_id IS NOT NULL LOOP
        SELECT array_agg(batch.owner_id ORDER BY batch.owner_id, batch.local_id),
               array_agg(batch.local_id ORDER BY batch.owner_id, batch.local_id)
          INTO scope_ids, local_ids
          FROM (
              SELECT source.owner_id, source.local_id
                FROM messages AS source
               WHERE (source.owner_id, source.local_id) > (last_scope_id, last_local_id)
                 AND (source.owner_id, source.local_id) <= (high_scope_id, high_local_id)
               ORDER BY source.owner_id, source.local_id
               LIMIT 500
          ) AS batch;

        EXIT WHEN scope_ids IS NULL;

        -- Lock in primary-key order, the order application writers use.
        PERFORM 1
           FROM messages AS target
           JOIN unnest(scope_ids, local_ids) AS batch(owner_id, local_id)
             ON target.owner_id = batch.owner_id AND target.local_id = batch.local_id
          WHERE target.file_id <> 0
          ORDER BY target.owner_id, target.local_id
            FOR NO KEY UPDATE OF target;

        UPDATE messages AS target
           SET media_kinds = public.file_media_kinds(target.file_id)
          FROM unnest(scope_ids, local_ids) AS batch(owner_id, local_id)
         WHERE target.owner_id = batch.owner_id
           AND target.local_id = batch.local_id
           AND target.file_id <> 0
           AND target.media_kinds IS DISTINCT FROM public.file_media_kinds(target.file_id);

        last_scope_id := scope_ids[array_length(scope_ids, 1)];
        last_local_id := local_ids[array_length(local_ids, 1)];
        COMMIT;
    END LOOP;

    last_scope_id := 0;
    last_local_id := 0;
    high_scope_id := NULL;
    high_local_id := NULL;

    SELECT source.channel_id, source.local_id
      INTO high_scope_id, high_local_id
      FROM channel_messages AS source
     ORDER BY source.channel_id DESC, source.local_id DESC
     LIMIT 1;
    COMMIT;

    WHILE high_scope_id IS NOT NULL LOOP
        SELECT array_agg(batch.channel_id ORDER BY batch.channel_id, batch.local_id),
               array_agg(batch.local_id ORDER BY batch.channel_id, batch.local_id)
          INTO scope_ids, local_ids
          FROM (
              SELECT source.channel_id, source.local_id
                FROM channel_messages AS source
               WHERE (source.channel_id, source.local_id) > (last_scope_id, last_local_id)
                 AND (source.channel_id, source.local_id) <= (high_scope_id, high_local_id)
               ORDER BY source.channel_id, source.local_id
               LIMIT 500
          ) AS batch;

        EXIT WHEN scope_ids IS NULL;

        -- Lock in primary-key order, the order application writers use.
        PERFORM 1
           FROM channel_messages AS target
           JOIN unnest(scope_ids, local_ids) AS batch(channel_id, local_id)
             ON target.channel_id = batch.channel_id AND target.local_id = batch.local_id
          WHERE target.file_id IS NOT NULL
          ORDER BY target.channel_id, target.local_id
            FOR NO KEY UPDATE OF target;

        UPDATE channel_messages AS target
           SET media_kinds = public.file_media_kinds(target.file_id)
          FROM unnest(scope_ids, local_ids) AS batch(channel_id, local_id)
         WHERE target.channel_id = batch.channel_id
           AND target.local_id = batch.local_id
           AND target.file_id IS NOT NULL
           AND target.media_kinds IS DISTINCT FROM public.file_media_kinds(target.file_id);

        last_scope_id := scope_ids[array_length(scope_ids, 1)];
        last_local_id := local_ids[array_length(local_ids, 1)];
        COMMIT;
    END LOOP;
END;
$migration$;
