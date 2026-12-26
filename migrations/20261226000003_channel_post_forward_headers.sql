-- The forward header of a channel post, with the same meaning as the columns of
-- the same name on messages. All are null on a post that is not a forward, and
-- fwd_from_id is null too when the source is a broadcast channel.
ALTER TABLE channel_messages
    ADD COLUMN fwd_from_id BIGINT NULL,
    ADD COLUMN fwd_date TIMESTAMPTZ NULL,
    ADD COLUMN fwd_channel_id BIGINT NULL,
    ADD COLUMN fwd_channel_post INTEGER NULL,
    ADD COLUMN fwd_post_author TEXT NULL;
