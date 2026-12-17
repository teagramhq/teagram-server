-- Keep per-local-ID prefixes for TTL posts that are live when indexed. Dialog
-- previews can descend to the newest live TTL post without scanning history.
CREATE TABLE channel_post_dialog_ttl_state (
    channel_id INTEGER PRIMARY KEY NOT NULL,
    ready INTEGER NOT NULL CHECK (ready IN (0, 1)),
    CONSTRAINT channel_post_dialog_ttl_state_channel_id_fkey
        FOREIGN KEY (channel_id) REFERENCES channel_post_summary_state(channel_id) ON DELETE CASCADE
);

CREATE TABLE channel_post_dialog_ttl_expiries (
    channel_id INTEGER NOT NULL,
    depth INTEGER NOT NULL CHECK (depth BETWEEN 0 AND 62),
    prefix INTEGER NOT NULL CHECK (prefix >= 0 AND prefix < (1 << depth)),
    expires_at INTEGER NOT NULL,
    post_count INTEGER NOT NULL CHECK (post_count > 0),
    PRIMARY KEY (channel_id, depth, prefix, expires_at),
    CONSTRAINT channel_post_dialog_ttl_expiries_state_fkey
        FOREIGN KEY (channel_id) REFERENCES channel_post_dialog_ttl_state(channel_id) ON DELETE CASCADE
) WITHOUT ROWID;

-- Existing channels need the normal bounded per-channel initializer to build
-- these derived rows. The initializer commits preview readiness separately
-- from expiring-summary readiness, and this migration schedules that work.
INSERT INTO channel_post_dialog_ttl_state(channel_id, ready)
SELECT channel_id, 0 FROM channel_post_summary_state;

UPDATE channel_post_summary_state
SET expiring_ready = 0
WHERE version = 1 AND expiring_ready = 1;

CREATE TRIGGER channel_post_dialog_ttl_state_after_insert
AFTER INSERT ON channel_post_summary_state
BEGIN
    INSERT INTO channel_post_dialog_ttl_state(channel_id, ready)
    VALUES (NEW.channel_id, NEW.ready = 1)
    ON CONFLICT(channel_id) DO NOTHING;
END;

CREATE TRIGGER channel_post_dialog_ttl_expiries_after_ready
AFTER UPDATE OF ready ON channel_post_dialog_ttl_state
WHEN NEW.ready = 1 AND OLD.ready = 0
BEGIN
    DELETE FROM channel_post_dialog_ttl_expiries
    WHERE channel_id = NEW.channel_id;

    INSERT INTO channel_post_dialog_ttl_expiries(channel_id, depth, prefix, expires_at, post_count)
    WITH RECURSIVE depths(depth) AS (
        SELECT 0 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
    )
    SELECT post.channel_id, depths.depth,
           post.local_id >> (63 - depths.depth), post.expires_at, count(*)
    FROM channel_messages AS post INDEXED BY channel_messages_visible_expiry_idx
    CROSS JOIN depths
    WHERE post.channel_id = NEW.channel_id
      AND post.local_id > 0
      AND post.deleted = 0
      AND post.expires_at IS NOT NULL
      AND post.expires_at > sqlite_now_unix_micros()
    GROUP BY post.channel_id, depths.depth,
             post.local_id >> (63 - depths.depth), post.expires_at
    ON CONFLICT(channel_id, depth, prefix, expires_at)
    DO UPDATE SET post_count = excluded.post_count;

    UPDATE channel_post_dialog_ttl_state
    SET ready = 1
    WHERE channel_id = NEW.channel_id;
END;

CREATE TRIGGER channel_messages_dialog_ttl_expiry_after_insert
AFTER INSERT ON channel_messages
WHEN NEW.local_id > 0 AND NEW.deleted = 0 AND NEW.expires_at IS NOT NULL
 AND NEW.expires_at > sqlite_now_unix_micros()
 AND EXISTS (
     SELECT 1 FROM channel_post_dialog_ttl_state
     WHERE channel_id = NEW.channel_id AND ready = 1
 )
BEGIN
    INSERT INTO channel_post_dialog_ttl_expiries(channel_id, depth, prefix, expires_at, post_count)
    WITH RECURSIVE depths(depth) AS (
        SELECT 0 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
    )
    SELECT NEW.channel_id, depths.depth, NEW.local_id >> (63 - depths.depth), NEW.expires_at, 1
    FROM depths
    WHERE 1
    ON CONFLICT(channel_id, depth, prefix, expires_at)
    DO UPDATE SET post_count = post_count + 1;
END;

CREATE TRIGGER channel_messages_dialog_ttl_expiry_after_update
AFTER UPDATE OF channel_id, local_id, deleted, expires_at ON channel_messages
WHEN (OLD.local_id > 0 AND OLD.deleted = 0 AND OLD.expires_at IS NOT NULL)
  OR (NEW.local_id > 0 AND NEW.deleted = 0 AND NEW.expires_at IS NOT NULL)
BEGIN
    DELETE FROM channel_post_dialog_ttl_expiries
    WHERE channel_id = OLD.channel_id
      AND expires_at = OLD.expires_at
      AND post_count = 1
      AND OLD.local_id > 0 AND OLD.deleted = 0 AND OLD.expires_at IS NOT NULL
      AND EXISTS (
          SELECT 1 FROM channel_post_dialog_ttl_state
          WHERE channel_id = OLD.channel_id AND ready = 1
      )
      AND (depth, prefix) IN (
          WITH RECURSIVE depths(depth) AS (
              SELECT 0 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
          )
          SELECT depth, OLD.local_id >> (63 - depth) FROM depths
      );

    UPDATE channel_post_dialog_ttl_expiries
    SET post_count = post_count - 1
    WHERE channel_id = OLD.channel_id
      AND expires_at = OLD.expires_at
      AND post_count > 1
      AND OLD.local_id > 0 AND OLD.deleted = 0 AND OLD.expires_at IS NOT NULL
      AND EXISTS (
          SELECT 1 FROM channel_post_dialog_ttl_state
          WHERE channel_id = OLD.channel_id AND ready = 1
      )
      AND (depth, prefix) IN (
          WITH RECURSIVE depths(depth) AS (
              SELECT 0 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
          )
          SELECT depth, OLD.local_id >> (63 - depth) FROM depths
      );

    INSERT INTO channel_post_dialog_ttl_expiries(channel_id, depth, prefix, expires_at, post_count)
    WITH RECURSIVE depths(depth) AS (
        SELECT 0 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
    )
    SELECT NEW.channel_id, depths.depth, NEW.local_id >> (63 - depths.depth), NEW.expires_at, 1
    FROM depths
    WHERE NEW.local_id > 0 AND NEW.deleted = 0 AND NEW.expires_at IS NOT NULL
      AND NEW.expires_at > sqlite_now_unix_micros()
      AND EXISTS (
          SELECT 1 FROM channel_post_dialog_ttl_state
          WHERE channel_id = NEW.channel_id AND ready = 1
      )
    ON CONFLICT(channel_id, depth, prefix, expires_at)
    DO UPDATE SET post_count = post_count + 1;
END;

CREATE TRIGGER channel_messages_dialog_ttl_expiry_after_delete
AFTER DELETE ON channel_messages
WHEN OLD.local_id > 0 AND OLD.deleted = 0 AND OLD.expires_at IS NOT NULL
 AND EXISTS (
     SELECT 1 FROM channel_post_dialog_ttl_state
     WHERE channel_id = OLD.channel_id AND ready = 1
 )
BEGIN
    DELETE FROM channel_post_dialog_ttl_expiries
    WHERE channel_id = OLD.channel_id
      AND expires_at = OLD.expires_at
      AND post_count = 1
      AND (depth, prefix) IN (
          WITH RECURSIVE depths(depth) AS (
              SELECT 0 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
          )
          SELECT depth, OLD.local_id >> (63 - depth) FROM depths
      );

    UPDATE channel_post_dialog_ttl_expiries
    SET post_count = post_count - 1
    WHERE channel_id = OLD.channel_id
      AND expires_at = OLD.expires_at
      AND post_count > 1
      AND (depth, prefix) IN (
          WITH RECURSIVE depths(depth) AS (
              SELECT 0 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
          )
          SELECT depth, OLD.local_id >> (63 - depth) FROM depths
      );
END;
