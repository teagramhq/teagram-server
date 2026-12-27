-- A post is dated when its transaction began and numbered once it holds the
-- channel, so a post can be dated before an earlier one. Keep how far behind that
-- has ever happened in each channel: no post is older than an earlier post by
-- more, which bounds by date the posts above a member's history floor.
--
-- A trigger records it, so posts of the previous binary are counted too. The
-- change only adds.

ALTER TABLE channel_state
    ADD COLUMN post_date_high TIMESTAMPTZ NULL,
    ADD COLUMN post_date_skew BIGINT NOT NULL DEFAULT 0;

-- The posting transaction already holds the channel_state row, so this takes no
-- new lock.
CREATE FUNCTION public.track_channel_post_date_skew()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    UPDATE public.channel_state AS state
    SET post_date_skew = greatest(
            state.post_date_skew,
            coalesce((extract(EPOCH FROM state.post_date_high - NEW.date) * 1000000)::BIGINT, 0)
        ),
        post_date_high = greatest(state.post_date_high, NEW.date)
    WHERE state.channel_id = NEW.channel_id;
    RETURN NULL;
END;
$$;

CREATE TRIGGER channel_messages_date_skew_after_insert
AFTER INSERT ON channel_messages
FOR EACH ROW
EXECUTE FUNCTION public.track_channel_post_date_skew();
