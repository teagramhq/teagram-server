-- name: ConsumeUploadGrants :many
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
DELETE FROM file_upload_grants
WHERE owner_id = sqlc.arg(owner_id)
  AND created_at >= sqlc.arg(not_before)
  AND file_id IN (
      SELECT requested.file_id
      FROM requested
      CROSS JOIN files AS f ON f.id = requested.file_id
      WHERE f.access_hash = requested.access_hash
        AND f.stored = true
  )
RETURNING file_id, '' AS media_kind, json_array() AS subtype_rights;
