-- The same posts by id, for a member whose history starts late: the range
-- above their floor holds no hidden post.
-- atlas:txmode none

CREATE INDEX CONCURRENTLY channel_messages_document_local_idx
    ON channel_messages (channel_id, ttl_period, (local_id + 0))
    WHERE deleted = false AND action_type = 0 AND (media_kinds & 2) <> 0;
