-- The dates of a channel's posts in id order, so that a media tab of a member
-- whose history starts late finds where the visible posts begin without reading
-- a message. Partial only so that no other query picks it.
-- atlas:txmode none

CREATE INDEX CONCURRENTLY channel_messages_local_date_idx
    ON channel_messages (channel_id, local_id, date)
    WHERE local_id > 0;
