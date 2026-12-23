-- name: StickerFilesForUserSet :many
WITH requested AS MATERIALIZED (
    -- One grouping pass pairs the arrays by position. Joining two json_each
    -- scans is quadratic because their keys are not indexed.
    SELECT position,
           max(CASE WHEN field = 1 THEN value END) AS file_id,
           max(CASE WHEN field = 2 THEN value END) AS access_hash
    FROM (
        SELECT key AS position, 1 AS field, CAST(value AS INTEGER) AS value
        FROM json_each(sqlc.arg(file_ids))
        UNION ALL
        SELECT key AS position, 2 AS field, CAST(value AS INTEGER) AS value
        FROM json_each(sqlc.arg(access_hashes))
    )
    GROUP BY position
)
SELECT files.id, files.uploader_id, files.access_hash, files.size, files.mime_type,
       files.file_name, files.stored, files.date, files.subtype_rights,
       files.media_kind, files.width, files.height
FROM requested
CROSS JOIN files ON files.id = requested.file_id
          AND files.uploader_id = sqlc.arg(uploader_id)
          AND files.access_hash = requested.access_hash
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
ORDER BY requested.position;
