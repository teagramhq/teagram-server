-- name: RemoveProfilePhotoStateEntries :one
UPDATE profile_photo_state
SET current_file_id = CASE
        WHEN current_file_id IN (
            SELECT CAST(requested.value AS INTEGER)
            FROM json_each(sqlc.arg(file_ids)) AS requested
        ) THEN NULL
        ELSE current_file_id
    END,
    mutation_revision = mutation_revision + json_array_length(sqlc.arg(file_ids))
WHERE user_id = sqlc.arg(user_id)
RETURNING user_id, current_file_id, mutation_revision;
