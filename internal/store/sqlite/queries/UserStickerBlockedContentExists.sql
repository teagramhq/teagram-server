-- name: UserStickerBlockedContentExists :one
SELECT EXISTS (
    SELECT 1
    FROM user_created_sticker_set_items i
    JOIN user_created_sticker_sets s ON s.id = i.set_id
    WHERE s.is_live = false AND i.is_active = true
      AND (
          SELECT e.action
          FROM admin_sticker_set_events e
          WHERE e.set_id = s.id
          ORDER BY e.id DESC
          LIMIT 1
      ) = 'takedown'
      AND i.content_sha256 IN (
          SELECT sqlite_blob_from_base64(value)
          FROM json_each(CAST(sqlc.arg(content_sha256) AS TEXT))
      )
);
