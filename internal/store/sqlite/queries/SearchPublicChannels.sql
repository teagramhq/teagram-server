-- name: SearchPublicChannels :many
SELECT c.id, c.title, c.about, c.creator_id, c.megagroup, c.version, c.date,
       c.pinned_message_id, c.signatures, un.handle,
       (SELECT count(*) FROM channel_participants cp WHERE cp.channel_id = c.id) AS participants_count
FROM channels c
JOIN usernames un ON un.owner_type = 'channel' AND un.owner_id = c.id
WHERE c.deleted_at IS NULL
  AND c.id IN (
    SELECT tc.id FROM channels tc
    WHERE tc.deleted_at IS NULL
      AND tc.publicly_discoverable
      AND EXISTS (
          SELECT 1 FROM channels_search_fts
          WHERE channels_search_fts.rowid = tc.rowid
            AND channels_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))
      )
    UNION
    SELECT hu.owner_id FROM usernames hu WHERE hu.owner_type = 'channel' AND hu.handle = sqlc.arg(handle)
  )
ORDER BY c.id
LIMIT sqlc.arg(lim);
