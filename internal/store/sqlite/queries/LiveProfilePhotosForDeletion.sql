-- name: LiveProfilePhotosForDeletion :many
WITH requested AS MATERIALIZED (
    SELECT CAST(value AS INTEGER) AS file_id,
           MIN(CAST(key AS INTEGER)) AS request_order
    FROM json_each(sqlc.arg(file_ids))
    GROUP BY CAST(value AS INTEGER)
)
SELECT up.file_id
FROM requested
JOIN user_photos AS up ON up.file_id = requested.file_id
WHERE up.user_id = sqlc.arg(user_id)
ORDER BY requested.request_order;
