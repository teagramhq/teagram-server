-- name: StickerFilesForUserSet :many
SELECT files.id, files.uploader_id, files.access_hash, files.size, files.mime_type,
       files.file_name, files.stored, files.date, files.subtype_rights,
       files.media_kind, files.width, files.height
FROM json_each(sqlc.arg(file_ids)) AS requested
JOIN json_each(sqlc.arg(access_hashes)) AS hashes ON hashes.key = requested.key
JOIN files ON files.id = CAST(requested.value AS INTEGER)
          AND files.uploader_id = sqlc.arg(uploader_id)
          AND files.access_hash = CAST(hashes.value AS INTEGER)
          AND files.stored = true
          AND files.media_kind = 'document'
WHERE NOT EXISTS (
    SELECT 1
    FROM user_created_sticker_set_items AS i
    WHERE i.file_id = files.id
      AND (i.set_id <> sqlc.arg(set_id) OR i.is_active = true)
)
AND NOT EXISTS (
    SELECT 1
    FROM user_created_sticker_sets AS s
    WHERE s.thumb_file_id = files.id
)
ORDER BY CAST(requested.key AS INTEGER);
