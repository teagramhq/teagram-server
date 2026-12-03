-- name: UserCreatedStickerSetSearchCandidates :many
SELECT id, access_hash
FROM user_created_sticker_sets
WHERE is_live = true
  AND (
      instr(lower(title), lower(sqlite_unescape_like(sqlc.arg(lower)))) > 0
      OR instr(lower(short_name), lower(sqlite_unescape_like(sqlc.arg(lower)))) > 0
  )
ORDER BY id
LIMIT 50;
