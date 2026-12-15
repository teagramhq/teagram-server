-- SQLite keeps the same sparse prefix summaries as PostgreSQL. Existing
-- channels remain unavailable until the explicit per-channel initializer
-- rebuilds their nodes; newly created channels start ready and empty.
-- Dialog previews find their top row through separate indexes for never-expiring
-- rows and currently unexpired TTL rows, skipping arbitrarily long hidden tails.
CREATE INDEX channel_messages_visible_local_idx
ON channel_messages(channel_id, local_id DESC)
WHERE deleted = 0 AND expires_at IS NULL;

CREATE TRIGGER channels_post_summary_ready_after_insert
AFTER INSERT ON channels
BEGIN
    INSERT INTO channel_post_summary_state(channel_id, version, ready, expiring_ready)
    VALUES (NEW.id, 1, 1, 1)
    ON CONFLICT(channel_id) DO NOTHING;
END;

-- SQLite's channel-post marker query updates the participant timestamp in one
-- statement. Mirror it into the durable table so leave/rejoin keeps slow mode.
CREATE TRIGGER channel_participants_post_marker_after_update
AFTER UPDATE OF last_post_at ON channel_participants
WHEN NEW.last_post_at IS NOT NULL
BEGIN
    INSERT INTO channel_post_markers(channel_id, user_id, last_post_at)
    VALUES (NEW.channel_id, NEW.user_id, NEW.last_post_at)
    ON CONFLICT(channel_id, user_id) DO UPDATE
    SET last_post_at = excluded.last_post_at;
END;

CREATE TRIGGER channel_messages_post_summary_insert
AFTER INSERT ON channel_messages
WHEN NEW.deleted = 0 AND NEW.action_type = 0
 AND EXISTS (
     SELECT 1 FROM channel_post_summary_state
     WHERE channel_id = NEW.channel_id AND (ready = 1 OR version <> 1)
 )
BEGIN
    SELECT CASE WHEN EXISTS (
        SELECT 1 FROM channel_post_summary_state
        WHERE channel_id = NEW.channel_id AND version <> 1
    ) THEN RAISE(ABORT, 'unsupported channel post summary version') END;

    INSERT INTO channel_post_summaries(channel_id, scope_kind, author_id, depth, prefix, live_count)
    WITH RECURSIVE depths(depth) AS (
        SELECT 0 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
    ), source_scopes(scope_kind, author_id, node_key) AS (
        SELECT 0, 0, NEW.local_id
        UNION ALL SELECT 1, NEW.from_id, NEW.local_id
        UNION ALL SELECT 2, 0, NEW.local_id WHERE NEW.expires_at IS NOT NULL
        UNION ALL SELECT 3, 0, max(NEW.expires_at, 0) WHERE NEW.expires_at IS NOT NULL
    )
    SELECT NEW.channel_id, source.scope_kind, source.author_id, depths.depth,
           source.node_key >> (63 - depths.depth),
           coalesce(current.live_count, 0) + sum(1)
    FROM source_scopes AS source
    CROSS JOIN depths
    JOIN channel_post_summary_state AS state
      ON state.channel_id = NEW.channel_id
     AND state.version = 1
     AND state.ready = 1
     AND (source.scope_kind < 2 OR state.expiring_ready = 1)
    LEFT JOIN channel_post_summaries AS current
      ON current.channel_id = NEW.channel_id
     AND current.scope_kind = source.scope_kind
     AND current.author_id = source.author_id
     AND current.depth = depths.depth
     AND current.prefix = (source.node_key >> (63 - depths.depth))
    GROUP BY source.scope_kind, source.author_id, depths.depth,
             source.node_key >> (63 - depths.depth)
    ON CONFLICT(channel_id, scope_kind, author_id, depth, prefix)
    DO UPDATE SET live_count = excluded.live_count;
END;

CREATE TRIGGER channel_messages_post_summary_update
AFTER UPDATE OF channel_id, local_id, from_id, deleted, action_type, expires_at ON channel_messages
WHEN ((OLD.deleted = 0 AND OLD.action_type = 0)
   OR (NEW.deleted = 0 AND NEW.action_type = 0))
 AND EXISTS (
     SELECT 1 FROM channel_post_summary_state
     WHERE channel_id IN (OLD.channel_id, NEW.channel_id)
       AND (ready = 1 OR version <> 1)
 )
BEGIN
    SELECT CASE WHEN EXISTS (
        SELECT 1 FROM channel_post_summary_state
        WHERE channel_id IN (OLD.channel_id, NEW.channel_id) AND version <> 1
    ) THEN RAISE(ABORT, 'unsupported channel post summary version') END;

    INSERT INTO channel_post_summaries(channel_id, scope_kind, author_id, depth, prefix, live_count)
    WITH RECURSIVE depths(depth) AS (
        SELECT 0 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
    ), source_changes(channel_id, scope_kind, author_id, node_key, delta) AS (
        SELECT OLD.channel_id, 0, 0, OLD.local_id, -1
        WHERE OLD.deleted = 0 AND OLD.action_type = 0
        UNION ALL
        SELECT OLD.channel_id, 1, OLD.from_id, OLD.local_id, -1
        WHERE OLD.deleted = 0 AND OLD.action_type = 0
        UNION ALL
        SELECT OLD.channel_id, 2, 0, OLD.local_id, -1
        WHERE OLD.deleted = 0 AND OLD.action_type = 0 AND OLD.expires_at IS NOT NULL
        UNION ALL
        SELECT OLD.channel_id, 3, 0, max(OLD.expires_at, 0), -1
        WHERE OLD.deleted = 0 AND OLD.action_type = 0 AND OLD.expires_at IS NOT NULL
        UNION ALL
        SELECT NEW.channel_id, 0, 0, NEW.local_id, 1
        WHERE NEW.deleted = 0 AND NEW.action_type = 0
        UNION ALL
        SELECT NEW.channel_id, 1, NEW.from_id, NEW.local_id, 1
        WHERE NEW.deleted = 0 AND NEW.action_type = 0
        UNION ALL
        SELECT NEW.channel_id, 2, 0, NEW.local_id, 1
        WHERE NEW.deleted = 0 AND NEW.action_type = 0 AND NEW.expires_at IS NOT NULL
        UNION ALL
        SELECT NEW.channel_id, 3, 0, max(NEW.expires_at, 0), 1
        WHERE NEW.deleted = 0 AND NEW.action_type = 0 AND NEW.expires_at IS NOT NULL
    ), node_changes(channel_id, scope_kind, author_id, depth, prefix, delta) AS (
        SELECT change.channel_id, change.scope_kind, change.author_id, depths.depth,
               change.node_key >> (63 - depths.depth), sum(change.delta)
        FROM source_changes AS change
        CROSS JOIN depths
        GROUP BY change.channel_id, change.scope_kind, change.author_id, depths.depth,
                 change.node_key >> (63 - depths.depth)
        HAVING sum(change.delta) <> 0
    )
    SELECT change.channel_id, change.scope_kind, change.author_id, change.depth,
           change.prefix, coalesce(current.live_count, 0) + change.delta
    FROM node_changes AS change
    JOIN channel_post_summary_state AS state
      ON state.channel_id = change.channel_id
     AND state.version = 1
     AND state.ready = 1
     AND (change.scope_kind < 2 OR state.expiring_ready = 1)
    LEFT JOIN channel_post_summaries AS current
      ON current.channel_id = change.channel_id
     AND current.scope_kind = change.scope_kind
     AND current.author_id = change.author_id
     AND current.depth = change.depth
     AND current.prefix = change.prefix
    ORDER BY change.channel_id, change.scope_kind, change.author_id, change.depth, change.prefix
    ON CONFLICT(channel_id, scope_kind, author_id, depth, prefix)
    DO UPDATE SET live_count = excluded.live_count;

    DELETE FROM channel_post_summaries
    WHERE live_count = 0
      AND (channel_id, scope_kind, author_id, depth, prefix) IN (
          WITH RECURSIVE depths(depth) AS (
              SELECT 0 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
          ), source_changes(channel_id, scope_kind, author_id, node_key) AS (
              SELECT OLD.channel_id, 0, 0, OLD.local_id
              WHERE OLD.deleted = 0 AND OLD.action_type = 0
              UNION ALL
              SELECT OLD.channel_id, 1, OLD.from_id, OLD.local_id
              WHERE OLD.deleted = 0 AND OLD.action_type = 0
              UNION ALL
              SELECT OLD.channel_id, 2, 0, OLD.local_id
              WHERE OLD.deleted = 0 AND OLD.action_type = 0 AND OLD.expires_at IS NOT NULL
              UNION ALL
              SELECT OLD.channel_id, 3, 0, max(OLD.expires_at, 0)
              WHERE OLD.deleted = 0 AND OLD.action_type = 0 AND OLD.expires_at IS NOT NULL
              UNION ALL
              SELECT NEW.channel_id, 0, 0, NEW.local_id
              WHERE NEW.deleted = 0 AND NEW.action_type = 0
              UNION ALL
              SELECT NEW.channel_id, 1, NEW.from_id, NEW.local_id
              WHERE NEW.deleted = 0 AND NEW.action_type = 0
              UNION ALL
              SELECT NEW.channel_id, 2, 0, NEW.local_id
              WHERE NEW.deleted = 0 AND NEW.action_type = 0 AND NEW.expires_at IS NOT NULL
              UNION ALL
              SELECT NEW.channel_id, 3, 0, max(NEW.expires_at, 0)
              WHERE NEW.deleted = 0 AND NEW.action_type = 0 AND NEW.expires_at IS NOT NULL
          )
          SELECT change.channel_id, change.scope_kind, change.author_id, depths.depth,
                 change.node_key >> (63 - depths.depth)
          FROM source_changes AS change CROSS JOIN depths
      );
END;

CREATE TRIGGER channel_messages_post_summary_delete
AFTER DELETE ON channel_messages
WHEN OLD.deleted = 0 AND OLD.action_type = 0
 AND EXISTS (
     SELECT 1 FROM channel_post_summary_state
     WHERE channel_id = OLD.channel_id AND (ready = 1 OR version <> 1)
 )
BEGIN
    SELECT CASE WHEN EXISTS (
        SELECT 1 FROM channel_post_summary_state
        WHERE channel_id = OLD.channel_id AND version <> 1
    ) THEN RAISE(ABORT, 'unsupported channel post summary version') END;

    INSERT INTO channel_post_summaries(channel_id, scope_kind, author_id, depth, prefix, live_count)
    WITH RECURSIVE depths(depth) AS (
        SELECT 0 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
    ), source_scopes(scope_kind, author_id, node_key) AS (
        SELECT 0, 0, OLD.local_id
        UNION ALL SELECT 1, OLD.from_id, OLD.local_id
        UNION ALL SELECT 2, 0, OLD.local_id WHERE OLD.expires_at IS NOT NULL
        UNION ALL SELECT 3, 0, max(OLD.expires_at, 0) WHERE OLD.expires_at IS NOT NULL
    )
    SELECT OLD.channel_id, source.scope_kind, source.author_id, depths.depth,
           source.node_key >> (63 - depths.depth),
           coalesce(current.live_count, 0) - 1
    FROM source_scopes AS source
    CROSS JOIN depths
    JOIN channel_post_summary_state AS state
      ON state.channel_id = OLD.channel_id
     AND state.version = 1
     AND state.ready = 1
     AND (source.scope_kind < 2 OR state.expiring_ready = 1)
    LEFT JOIN channel_post_summaries AS current
      ON current.channel_id = OLD.channel_id
     AND current.scope_kind = source.scope_kind
     AND current.author_id = source.author_id
     AND current.depth = depths.depth
     AND current.prefix = (source.node_key >> (63 - depths.depth))
    ON CONFLICT(channel_id, scope_kind, author_id, depth, prefix)
    DO UPDATE SET live_count = excluded.live_count;

    DELETE FROM channel_post_summaries
    WHERE live_count = 0
      AND (channel_id, scope_kind, author_id, depth, prefix) IN (
          WITH RECURSIVE depths(depth) AS (
              SELECT 0 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
          ), source_scopes(scope_kind, author_id, node_key) AS (
              SELECT 0, 0, OLD.local_id
              UNION ALL SELECT 1, OLD.from_id, OLD.local_id
              UNION ALL SELECT 2, 0, OLD.local_id WHERE OLD.expires_at IS NOT NULL
              UNION ALL SELECT 3, 0, max(OLD.expires_at, 0) WHERE OLD.expires_at IS NOT NULL
          )
          SELECT OLD.channel_id, source.scope_kind, source.author_id, depths.depth,
                 source.node_key >> (63 - depths.depth)
          FROM source_scopes AS source CROSS JOIN depths
      );
END;

CREATE TRIGGER channel_post_summary_rebuild_after_ready
AFTER UPDATE OF ready ON channel_post_summary_state
WHEN OLD.ready = 0 AND NEW.ready = 1 AND NEW.version = 1
BEGIN
    SELECT CASE WHEN EXISTS (
        SELECT 1 FROM channel_messages
        WHERE channel_id = NEW.channel_id AND (local_id <= 0 OR from_id <= 0)
    ) THEN RAISE(ABORT, 'invalid source post IDs for summary initialization') END;

    DELETE FROM channel_post_summaries WHERE channel_id = NEW.channel_id;

    INSERT INTO channel_post_summaries(channel_id, scope_kind, author_id, depth, prefix, live_count)
    WITH RECURSIVE depths(depth) AS (
        SELECT 0 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
    ), source_scopes(scope_kind, author_id, node_key) AS (
        SELECT 0, 0, post.local_id
        FROM channel_messages AS post
        WHERE post.channel_id = NEW.channel_id AND post.deleted = 0 AND post.action_type = 0
        UNION ALL
        SELECT 1, post.from_id, post.local_id
        FROM channel_messages AS post
        WHERE post.channel_id = NEW.channel_id AND post.deleted = 0 AND post.action_type = 0
        UNION ALL
        SELECT 2, 0, post.local_id
        FROM channel_messages AS post
        WHERE post.channel_id = NEW.channel_id AND post.deleted = 0 AND post.action_type = 0
          AND post.expires_at IS NOT NULL
        UNION ALL
        SELECT 3, 0, max(post.expires_at, 0)
        FROM channel_messages AS post
        WHERE post.channel_id = NEW.channel_id AND post.deleted = 0 AND post.action_type = 0
          AND post.expires_at IS NOT NULL
    )
    SELECT NEW.channel_id, source.scope_kind, source.author_id, depths.depth,
           source.node_key >> (63 - depths.depth), count(*)
    FROM source_scopes AS source
    CROSS JOIN depths
    GROUP BY source.scope_kind, source.author_id, depths.depth,
             source.node_key >> (63 - depths.depth);
END;

CREATE TRIGGER channel_post_summary_rebuild_expiring_after_ready
AFTER UPDATE OF expiring_ready ON channel_post_summary_state
WHEN OLD.ready = 1 AND NEW.ready = 1
 AND OLD.expiring_ready = 0 AND NEW.expiring_ready = 1 AND NEW.version = 1
BEGIN
    DELETE FROM channel_post_summaries
    WHERE channel_id = NEW.channel_id AND scope_kind IN (2, 3);

    INSERT INTO channel_post_summaries(channel_id, scope_kind, author_id, depth, prefix, live_count)
    WITH RECURSIVE depths(depth) AS (
        SELECT 0 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
    ), source_scopes(scope_kind, node_key) AS (
        SELECT 2, post.local_id
        FROM channel_messages AS post
        WHERE post.channel_id = NEW.channel_id AND post.deleted = 0 AND post.action_type = 0
          AND post.expires_at IS NOT NULL
        UNION ALL
        SELECT 3, max(post.expires_at, 0)
        FROM channel_messages AS post
        WHERE post.channel_id = NEW.channel_id AND post.deleted = 0 AND post.action_type = 0
          AND post.expires_at IS NOT NULL
    )
    SELECT NEW.channel_id, source.scope_kind, 0, depths.depth,
           source.node_key >> (63 - depths.depth), count(*)
    FROM source_scopes AS source
    CROSS JOIN depths
    GROUP BY source.scope_kind, depths.depth, source.node_key >> (63 - depths.depth);
END;
