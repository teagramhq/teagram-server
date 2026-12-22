-- name: AllocatedFileIDCeiling :one
SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'files'), 0);
