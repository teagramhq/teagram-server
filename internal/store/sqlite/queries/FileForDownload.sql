-- name: FileForDownload :one
-- SQLite indexes message and poll entities by document ID. A soft delete
-- leaves the reference in place, so recheck the source message on every read.
-- Poll copies can lose a document ID while the description still indexes it.
-- Per-copy IDs are indexed separately because they can grant access without a
-- matching poll-description entity.
-- CROSS JOIN puts the viewer's memberships before the scoped index probe.
SELECT f.* FROM files f
WHERE f.id = ?1 AND f.access_hash = ?2 AND f.stored = true
  AND (
      EXISTS (
          SELECT 1 FROM user_created_sticker_set_items i
          JOIN user_created_sticker_sets s ON s.id = i.set_id AND s.is_live = true
          WHERE i.file_id = f.id AND i.is_active = true
      )
      OR EXISTS (
          SELECT 1 FROM user_created_sticker_sets s
          WHERE s.thumb_file_id = f.id AND s.is_live = true
      )
      OR (
          NOT EXISTS (
              SELECT 1
              FROM user_created_sticker_set_items i
              JOIN user_created_sticker_sets s ON s.id = i.set_id
              WHERE i.file_id = f.id AND s.is_live = false
                AND (
                    SELECT e.action
                    FROM admin_sticker_set_events e
                    WHERE e.set_id = s.id
                    ORDER BY e.id DESC
                    LIMIT 1
                ) = 'takedown'
          )
          AND (
              EXISTS (
                  SELECT 1 FROM messages m
                  WHERE m.owner_id = ?3 AND m.sticker_document_id = f.id
                    AND m.deleted = 0
                    AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
              )
              OR EXISTS (
                  SELECT 1 FROM channel_messages cm
                  JOIN channel_participants cp
                    ON cp.channel_id = cm.channel_id AND cp.user_id = ?3
                  JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
                  WHERE cm.sticker_document_id = f.id
                    AND cm.deleted = 0
                    AND cm.local_id > cp.available_min_id
                    AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
                    AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros())
              )
              OR (
                  EXISTS (SELECT 1 FROM user_created_sticker_set_items i WHERE i.file_id = f.id)
                  AND (
                      EXISTS (
                          SELECT 1
                          FROM _sqlite_custom_emoji_message_references ref
                              INDEXED BY _sqlite_custom_emoji_message_references_lookup_idx
                          JOIN messages m ON m.owner_id = ref.scope_id AND m.local_id = ref.local_id
                          WHERE ref.entity_type = 18 AND ref.scope_id = ?3 AND ref.file_id = f.id
                            AND (ref.source_kind = 0 OR (ref.source_kind = 2 AND EXISTS (
                                SELECT 1 FROM poll_message_copies copy
                                WHERE copy.owner_id = ref.scope_id AND copy.local_id = ref.local_id
                                  AND sqlite_text_array_contains(copy.custom_emoji_document_ids, CAST(f.id AS TEXT))
                            )))
                            AND m.deleted = 0
                            AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
                      )
                      OR EXISTS (
                          SELECT 1
                          FROM _sqlite_poll_copy_emoji_document_ids ref
                              INDEXED BY _sqlite_poll_copy_emoji_document_ids_lookup_idx
                          JOIN poll_message_copies copy
                            ON copy.owner_id = ref.scope_id AND copy.local_id = ref.local_id
                          JOIN messages m ON m.owner_id = copy.owner_id AND m.local_id = copy.local_id
                          WHERE ref.copy_kind = 2 AND ref.scope_id = ?3 AND ref.file_id = CAST(f.id AS TEXT)
                            AND sqlite_text_array_contains(copy.custom_emoji_document_ids, CAST(f.id AS TEXT))
                            AND m.deleted = 0
                            AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
                      )
                      OR EXISTS (
                          SELECT 1
                          FROM channel_participants cp
                          JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
                          CROSS JOIN _sqlite_custom_emoji_message_references ref
                              INDEXED BY _sqlite_custom_emoji_message_references_lookup_idx
                            ON ref.scope_id = cp.channel_id AND ref.entity_type = 18 AND ref.file_id = f.id
                          JOIN channel_messages cm ON cm.channel_id = ref.scope_id AND cm.local_id = ref.local_id
                          WHERE cp.user_id = ?3 AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros())
                            AND (ref.source_kind = 1 OR (ref.source_kind = 3 AND EXISTS (
                                SELECT 1 FROM channel_poll_messages copy
                                JOIN channels c ON c.id = copy.channel_id AND c.deleted_at IS NULL
                                WHERE copy.channel_id = ref.scope_id AND copy.local_id = ref.local_id
                                  AND sqlite_text_array_contains(copy.custom_emoji_document_ids, CAST(f.id AS TEXT))
                            )))
                            AND cm.local_id > cp.available_min_id
                            AND cm.deleted = 0
                            AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
                      )
                      OR EXISTS (
                          SELECT 1
                          FROM channel_participants cp
                          JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
                          CROSS JOIN _sqlite_poll_copy_emoji_document_ids ref
                              INDEXED BY _sqlite_poll_copy_emoji_document_ids_lookup_idx
                            ON ref.copy_kind = 3 AND ref.scope_id = cp.channel_id AND ref.file_id = CAST(f.id AS TEXT)
                          JOIN channel_poll_messages copy
                            ON copy.channel_id = ref.scope_id AND copy.local_id = ref.local_id
                          JOIN channels c ON c.id = copy.channel_id AND c.deleted_at IS NULL
                          JOIN channel_messages cm ON cm.channel_id = copy.channel_id AND cm.local_id = copy.local_id
                          WHERE cp.user_id = ?3 AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros())
                            AND sqlite_text_array_contains(copy.custom_emoji_document_ids, CAST(f.id AS TEXT))
                            AND cm.local_id > cp.available_min_id
                            AND cm.deleted = 0
                            AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
                      )
                  )
              )
          )
      )
      OR (
          NOT EXISTS (
              SELECT 1 FROM user_created_sticker_set_items i WHERE i.file_id = f.id
          )
          AND NOT EXISTS (
              SELECT 1 FROM user_created_sticker_sets s WHERE s.thumb_file_id = f.id
          )
          AND (
              EXISTS (
                  SELECT 1 FROM messages m
                  WHERE m.owner_id = ?3 AND m.file_id = f.id AND m.file_id <> 0 AND m.deleted = 0
                    AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
              )
              OR EXISTS (
                  SELECT 1 FROM channel_messages cm
                  JOIN channel_participants cp
                    ON cp.channel_id = cm.channel_id AND cp.user_id = ?3
                  JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
                  WHERE cm.file_id = f.id
                    AND cm.deleted = 0
                    AND cm.local_id > cp.available_min_id
                    AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
                    AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros())
              )
              OR EXISTS (
                  SELECT 1 FROM channel_messages cm
                  JOIN channel_public_readers reader
                    ON reader.channel_id = cm.channel_id AND reader.user_id = ?3
                  WHERE cm.file_id = f.id
                    AND cm.action_type = 0
                    AND cm.deleted = 0
                    AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
              )
          )
      )
  );
