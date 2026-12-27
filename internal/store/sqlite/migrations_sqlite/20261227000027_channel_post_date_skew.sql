-- SQLite form of PostgreSQL migration 20261227000027: how far behind an earlier
-- post any post of a channel has been dated, in microseconds.

ALTER TABLE channel_state
ADD COLUMN post_date_high INTEGER NULL
CONSTRAINT channel_state_post_date_high_integer
CHECK (post_date_high IS NULL OR typeof(post_date_high) = 'integer');

ALTER TABLE channel_state ADD COLUMN post_date_skew INTEGER NOT NULL DEFAULT 0;

CREATE TRIGGER channel_messages_date_skew_after_insert
AFTER INSERT ON channel_messages
BEGIN
    UPDATE channel_state
    SET post_date_skew = max(post_date_skew, coalesce(post_date_high - NEW.date, 0)),
        post_date_high = max(coalesce(post_date_high, NEW.date), NEW.date)
    WHERE channel_id = NEW.channel_id;
END;
