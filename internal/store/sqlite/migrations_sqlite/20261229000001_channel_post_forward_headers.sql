-- The forward header of a channel post. SQLite adds one column per statement.
ALTER TABLE channel_messages ADD COLUMN fwd_from_id INTEGER;
ALTER TABLE channel_messages ADD COLUMN fwd_date INTEGER
    CONSTRAINT channel_messages_fwd_date_integer CHECK (fwd_date IS NULL OR typeof(fwd_date) = 'integer');
ALTER TABLE channel_messages ADD COLUMN fwd_channel_id INTEGER;
ALTER TABLE channel_messages ADD COLUMN fwd_channel_post INTEGER;
ALTER TABLE channel_messages ADD COLUMN fwd_post_author TEXT;
