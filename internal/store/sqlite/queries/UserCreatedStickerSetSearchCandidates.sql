-- name: UserCreatedStickerSetSearchCandidates :many
SELECT id, access_hash
FROM user_created_sticker_sets
WHERE is_live = true
  AND (
      instr(sqlite_unicode_lower(title), sqlite_unicode_lower(sqlite_unescape_like(sqlc.arg(lower)))) > 0
      OR instr(sqlite_unicode_lower(short_name), sqlite_unicode_lower(sqlite_unescape_like(sqlc.arg(lower)))) > 0
  )
ORDER BY id
LIMIT 50;
