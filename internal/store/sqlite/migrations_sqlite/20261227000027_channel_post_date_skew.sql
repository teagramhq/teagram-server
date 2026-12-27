-- SQLite form of PostgreSQL migration 20261227000027: how far behind an earlier
-- post any post of a channel has been dated, in microseconds.

CREATE TABLE channel_post_date_skews (
    channel_id INTEGER PRIMARY KEY,
    high INTEGER NOT NULL
    CONSTRAINT channel_post_date_skews_high_integer
    CHECK (typeof(high) = 'integer'),
    skew INTEGER NOT NULL DEFAULT 0
);

CREATE TRIGGER channel_messages_track_date_skew_after_insert
AFTER INSERT ON channel_messages
BEGIN
    INSERT OR IGNORE INTO channel_post_date_skews (channel_id, high) VALUES (NEW.channel_id, NEW.date);
    UPDATE channel_post_date_skews
    SET skew = max(skew, high - NEW.date),
        high = max(high, NEW.date)
    WHERE channel_id = NEW.channel_id AND (high < NEW.date OR high - NEW.date > skew);
END;
