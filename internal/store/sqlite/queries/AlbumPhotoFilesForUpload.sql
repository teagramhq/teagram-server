-- name: AlbumPhotoFilesForUpload :many
SELECT f.id, f.uploader_id, f.access_hash, f.size, f.mime_type, f.file_name,
       f.stored, f.date, f.subtype_rights, f.media_kind, f.width, f.height,
       f.content_sha256
FROM files AS f
JOIN file_upload_grants AS g ON g.file_id = f.id
JOIN json_each(sqlc.arg(file_ids)) AS requested
JOIN json_each(sqlc.arg(access_hashes)) AS hashes ON hashes.key = requested.key
WHERE g.owner_id = sqlc.arg(owner_id)
  AND f.uploader_id = sqlc.arg(owner_id)
  AND f.id = CAST(requested.value AS INTEGER)
  AND f.access_hash = CAST(hashes.value AS INTEGER)
  AND f.stored = true
  AND f.media_kind = 'photo'
  AND g.created_at >= sqlc.arg(not_before)
ORDER BY f.id;
