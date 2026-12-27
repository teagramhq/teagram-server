-- SQLite form of PostgreSQL migration 20261227000028.

WITH run AS (
    SELECT channel_id, date, max(date) OVER (PARTITION BY channel_id ORDER BY local_id) AS high
    FROM channel_messages
), found AS (
    SELECT channel_id, max(date) AS high, max(high - date) AS skew
    FROM run
    GROUP BY channel_id
)
UPDATE channel_state
SET post_date_high = found.high, post_date_skew = found.skew
FROM found
WHERE channel_state.channel_id = found.channel_id
    AND (channel_state.post_date_high IS NOT found.high OR channel_state.post_date_skew <> found.skew);
