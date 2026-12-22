-- name: UserStickerSetMessageReferencedFileIDs :many
WITH requested AS (
    SELECT DISTINCT CAST(value AS TEXT) AS file_id
    FROM json_each(sqlc.arg(file_ids))
), visible_channels AS (
    SELECT cp.channel_id, cp.available_min_id
    FROM channel_participants cp
    JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
    JOIN channels c ON c.id = cp.channel_id
    WHERE cp.user_id = sqlc.arg(owner_id)
      AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros())
      AND c.deleted_at IS NULL
), referenced AS (
    SELECT CAST(ref.file_id AS TEXT) AS file_id
    FROM requested
    JOIN _sqlite_custom_emoji_message_references AS ref
      INDEXED BY _sqlite_custom_emoji_message_references_lookup_idx
      ON ref.file_id = CAST(requested.file_id AS INTEGER)
    JOIN messages m ON m.owner_id = ref.scope_id AND m.local_id = ref.local_id
    WHERE ref.source_kind = 0
      AND ref.scope_id = sqlc.arg(owner_id)
      AND ref.entity_type = sqlc.arg(entity_type)
      AND m.deleted = false
      AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())

    UNION ALL

    SELECT CAST(ref.file_id AS TEXT) AS file_id
    FROM requested
    JOIN _sqlite_custom_emoji_message_references AS ref
      INDEXED BY _sqlite_custom_emoji_message_references_lookup_idx
      ON ref.file_id = CAST(requested.file_id AS INTEGER)
    JOIN visible_channels vc ON vc.channel_id = ref.scope_id
    JOIN channel_messages cm ON cm.channel_id = ref.scope_id AND cm.local_id = ref.local_id
    WHERE ref.source_kind = 1
      AND ref.entity_type = sqlc.arg(entity_type)
      AND cm.local_id > vc.available_min_id
      AND cm.deleted = false
      AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())

    UNION ALL

    SELECT CAST(ref.file_id AS TEXT) AS file_id
    FROM requested
    JOIN _sqlite_custom_emoji_message_references AS ref
      INDEXED BY _sqlite_custom_emoji_message_references_lookup_idx
      ON ref.file_id = CAST(requested.file_id AS INTEGER)
    JOIN poll_message_copies copy
      ON copy.owner_id = ref.scope_id AND copy.local_id = ref.local_id
    JOIN messages m ON m.owner_id = copy.owner_id AND m.local_id = copy.local_id
    WHERE ref.source_kind = 2
      AND ref.scope_id = sqlc.arg(owner_id)
      AND ref.entity_type = sqlc.arg(entity_type)
      AND m.deleted = false
      AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())

    UNION ALL

    SELECT CAST(ref.file_id AS TEXT) AS file_id
    FROM requested
    JOIN _sqlite_custom_emoji_message_references AS ref
      INDEXED BY _sqlite_custom_emoji_message_references_lookup_idx
      ON ref.file_id = CAST(requested.file_id AS INTEGER)
    JOIN visible_channels vc ON vc.channel_id = ref.scope_id
    JOIN channel_poll_messages copy
      ON copy.channel_id = ref.scope_id AND copy.local_id = ref.local_id
    JOIN channel_messages cm
      ON cm.channel_id = copy.channel_id AND cm.local_id = copy.local_id
    WHERE ref.source_kind = 3
      AND ref.entity_type = sqlc.arg(entity_type)
      AND cm.local_id > vc.available_min_id
      AND cm.deleted = false
      AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
)
SELECT DISTINCT CAST(requested.file_id AS INTEGER)
FROM requested
JOIN referenced USING (file_id);
