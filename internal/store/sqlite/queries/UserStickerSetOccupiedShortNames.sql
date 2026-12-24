-- name: UserStickerSetOccupiedShortNames :many
SELECT lower(short_name) AS short_name
FROM user_created_sticker_sets
WHERE lower(short_name) IN (
    SELECT value FROM json_each(sqlc.arg(dollar_1))
);
