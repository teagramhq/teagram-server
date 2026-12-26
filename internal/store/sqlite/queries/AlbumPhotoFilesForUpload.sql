-- name: AlbumPhotoFilesForUpload :many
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
SELECT f.id, f.uploader_id, f.access_hash, f.size, f.mime_type, f.file_name,
       f.stored, f.date, f.subtype_rights, f.media_kind, f.width, f.height,
       f.content_sha256, f.document_attributes
FROM requested
CROSS JOIN files AS f ON f.id = requested.file_id
CROSS JOIN file_upload_grants AS g ON g.file_id = f.id
WHERE g.owner_id = sqlc.arg(owner_id)
  AND f.uploader_id = sqlc.arg(owner_id)
  AND f.access_hash = requested.access_hash
  AND f.stored = true
  AND f.media_kind = 'photo'
  AND g.created_at >= sqlc.arg(not_before)
ORDER BY f.id;
