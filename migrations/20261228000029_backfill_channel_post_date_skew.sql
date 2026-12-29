-- Record the date skew of posts that exist already, one channel per committed
-- transaction. A channel is scanned without a lock; its state is then locked only
-- to add the posts committed during the scan. Running this again changes nothing.
-- atlas:txmode none
-- atlas:nolint blocking
-- atlas:lock-waiver: Backfill locks one channel_state row per commit; schema DDL is outside this block.

DO $migration$
DECLARE
    last_channel BIGINT;
    found_high TIMESTAMPTZ;
    found_skew BIGINT;
    scanned BIGINT;
BEGIN
    SELECT min(channel_id) INTO last_channel FROM channel_state;

    WHILE last_channel IS NOT NULL LOOP
        SELECT max(run.date),
               coalesce(max((extract(EPOCH FROM run.high - run.date) * 1000000)::BIGINT), 0),
               coalesce(max(run.local_id), 0)
          INTO found_high, found_skew, scanned
          FROM (
              SELECT post.local_id, post.date, max(post.date) OVER (ORDER BY post.local_id) AS high
                FROM channel_messages AS post
               WHERE post.channel_id = last_channel
          ) AS run;

        PERFORM 1 FROM channel_state WHERE channel_id = last_channel FOR UPDATE;

        -- A post id is allocated under that lock, so the rest come after.
        SELECT greatest(found_high, max(run.date)),
               greatest(
                   found_skew,
                   coalesce(max((extract(EPOCH FROM greatest(found_high, run.high) - run.date) * 1000000)::BIGINT), 0)
               )
          INTO found_high, found_skew
          FROM (
              SELECT post.date, max(post.date) OVER (ORDER BY post.local_id) AS high
                FROM channel_messages AS post
               WHERE post.channel_id = last_channel AND post.local_id > scanned
          ) AS run;

        INSERT INTO channel_post_date_skews AS tracked (channel_id, high, skew)
        SELECT last_channel, found_high, found_skew
         WHERE found_high IS NOT NULL
        ON CONFLICT (channel_id) DO UPDATE
           SET high = greatest(tracked.high, excluded.high),
               skew = greatest(tracked.skew, excluded.skew)
         WHERE tracked.high < excluded.high OR tracked.skew < excluded.skew;
        COMMIT;

        SELECT min(channel_id) INTO last_channel FROM channel_state WHERE channel_id > last_channel;
    END LOOP;
END;
$migration$;
