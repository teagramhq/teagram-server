-- SQLite form of PostgreSQL migration 20261228000029.

WITH run AS (
    SELECT channel_id, date, max(date) OVER (PARTITION BY channel_id ORDER BY local_id) AS high
    FROM channel_messages
), found AS (
    SELECT channel_id, max(date) AS high, max(high - date) AS skew
    FROM run
    GROUP BY channel_id
)
INSERT INTO channel_post_date_skews (channel_id, high, skew)
SELECT channel_id, high, skew FROM found WHERE true
ON CONFLICT (channel_id) DO UPDATE
SET high = max(channel_post_date_skews.high, excluded.high),
    skew = max(channel_post_date_skews.skew, excluded.skew)
WHERE channel_post_date_skews.high < excluded.high OR channel_post_date_skews.skew < excluded.skew;
