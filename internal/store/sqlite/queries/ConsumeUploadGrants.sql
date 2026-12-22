-- name: ConsumeUploadGrants :many
DELETE FROM file_upload_grants
WHERE owner_id = sqlc.arg(owner_id)
  AND created_at >= sqlc.arg(not_before)
  AND file_id IN (
      SELECT CAST(requested.value AS INTEGER)
      FROM json_each(sqlc.arg(file_ids)) AS requested
      JOIN json_each(sqlc.arg(access_hashes)) AS hashes ON hashes.key = requested.key
      JOIN files AS f ON f.id = CAST(requested.value AS INTEGER)
      WHERE f.access_hash = CAST(hashes.value AS INTEGER)
        AND f.stored = true
  )
RETURNING file_id, '' AS media_kind, json_array() AS subtype_rights;
