-- name: ChannelParticipantsPage :many
SELECT cp.*
FROM channel_participants cp
JOIN users u ON u.id = cp.user_id
LEFT JOIN usernames un ON un.owner_type = 'user' AND un.owner_id = cp.user_id
WHERE cp.channel_id = sqlc.arg(channel_id)
  AND (
      (sqlc.arg(filter) = 0 AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros()))
      OR (sqlc.arg(filter) = 1 AND u.deleted_at IS NULL AND cp.role >= 1 AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros()))
      OR (sqlc.arg(filter) IN (2, 3) AND cp.banned_until > sqlite_now_unix_micros())
      OR (sqlc.arg(filter) = 4 AND u.deleted_at IS NULL AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros())
          AND (EXISTS (
                   SELECT 1 FROM users_search_fts
                   WHERE users_search_fts.rowid = u.rowid
                     AND users_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))
               )
               OR instr(sqlite_unicode_lower(COALESCE(un.handle, '')), sqlite_unicode_lower(sqlc.arg(query))) > 0))
      OR (sqlc.arg(filter) = 5 AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros())
          AND EXISTS (
              SELECT 1 FROM user_contacts uc
              WHERE uc.owner_id = sqlc.arg(viewer_id)
                AND uc.contact_id = cp.user_id
          ))
  )
  AND (sqlc.arg(filter) NOT IN (2, 3) OR sqlc.arg(query) = ''
       OR (u.deleted_at IS NULL
           AND (EXISTS (
                    SELECT 1 FROM users_search_fts
                    WHERE users_search_fts.rowid = u.rowid
                      AND users_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))
                )
                OR instr(sqlite_unicode_lower(COALESCE(un.handle, '')), sqlite_unicode_lower(sqlc.arg(query))) > 0)))
ORDER BY cp.user_id
LIMIT sqlc.arg(page_limit) OFFSET sqlc.arg(page_offset);
