-- A post is dated when its transaction began and numbered once it holds the
-- channel, so a post can be dated before an earlier one. Keep how far behind that
-- has ever happened in each channel: no post is older than an earlier post by
-- more, which bounds by date the posts above a member's history floor.
--
-- A table of its own, so that channel_state is written no differently than
-- before. A trigger fills it, so posts of the previous binary are counted too.
-- The change only adds.
--
-- Lock order: channel_state, then the channel's row here. A post takes this row
-- lock through the trigger while it holds channel_state, so any other writer
-- must lock channel_state first or it can deadlock against a post.

CREATE TABLE channel_post_date_skews (
    channel_id BIGINT PRIMARY KEY,
    high TIMESTAMPTZ NOT NULL,
    skew BIGINT NOT NULL DEFAULT 0
);

CREATE FUNCTION public.track_channel_post_date_skew()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    INSERT INTO public.channel_post_date_skews AS tracked (channel_id, high)
    VALUES (NEW.channel_id, NEW.date)
    ON CONFLICT (channel_id) DO UPDATE
    SET skew = greatest(tracked.skew, (extract(EPOCH FROM tracked.high - NEW.date) * 1000000)::BIGINT),
        high = greatest(tracked.high, NEW.date)
    WHERE tracked.high < NEW.date
        OR (extract(EPOCH FROM tracked.high - NEW.date) * 1000000)::BIGINT > tracked.skew;
    RETURN NULL;
END;
$$;

-- Named to fire after the post summary trigger, whose refusals come first.
CREATE TRIGGER channel_messages_track_date_skew_after_insert
AFTER INSERT ON channel_messages
FOR EACH ROW
EXECUTE FUNCTION public.track_channel_post_date_skew();
