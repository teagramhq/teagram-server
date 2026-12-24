-- name: UpsertUploadPart :one
WITH superseded AS MATERIALIZED (
    SELECT COALESCE((
        SELECT prev.blob_key
        FROM upload_parts AS prev
        WHERE prev.user_id = sqlc.arg(user_id)
          AND prev.file_id = sqlc.arg(file_id)
          AND prev.part_index = sqlc.arg(part_index)
    ), '') AS blob_key
)
INSERT INTO upload_parts (user_id, file_id, part_index, size, blob_key)
SELECT sqlc.arg(user_id), sqlc.arg(file_id), sqlc.arg(part_index),
       sqlc.arg(size), sqlc.arg(blob_key)
FROM superseded
WHERE true
ON CONFLICT (user_id, file_id, part_index)
DO UPDATE SET size = excluded.size, blob_key = excluded.blob_key
RETURNING (SELECT superseded.blob_key FROM superseded) AS superseded_key;
