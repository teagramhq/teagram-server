-- name: SetInstalledStickerSetPositions :execrows
WITH requested AS MATERIALIZED (
    SELECT CAST(value AS INTEGER) AS set_id, CAST(key AS INTEGER) + 1 AS position
    FROM json_each(sqlc.arg(set_ids))
)
UPDATE user_sticker_sets AS u
SET sort_position = requested.position
FROM requested
WHERE u.user_id = sqlc.arg(user_id)
  AND u.set_id = requested.set_id;
