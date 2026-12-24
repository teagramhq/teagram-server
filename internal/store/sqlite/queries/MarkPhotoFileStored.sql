-- name: MarkPhotoFileStored :execrows
UPDATE files
SET stored = true,
    media_kind = 'photo',
    width = sqlc.arg(width),
    height = sqlc.arg(height),
    content_sha256 = sqlc.arg(content_sha256),
    subtype_rights = json_array('send_photos')
WHERE id = sqlc.arg(id) AND stored = false;
