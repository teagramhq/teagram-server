-- name: SearchMemberChannels :many
SELECT c.id, c.title, c.about, c.creator_id, c.megagroup, c.version, c.date,
       c.pinned_message_id, c.signatures, un.handle, p.role, p.admin_change_info
FROM channels c
JOIN channel_participants p ON p.channel_id = c.id AND p.user_id = sqlc.arg(viewer_id)
JOIN users u ON u.id = p.user_id AND u.deleted_at IS NULL
LEFT JOIN usernames un ON un.owner_type = 'channel' AND un.owner_id = c.id
WHERE c.id IN (
    SELECT tc.id FROM channels tc
    WHERE tc.id IN (SELECT CAST(value AS INTEGER) FROM json_each(sqlc.arg(channel_ids)))
      AND tc.deleted_at IS NULL
      AND EXISTS (
          SELECT 1 FROM channels_search_fts
          WHERE channels_search_fts.rowid = tc.rowid
            AND channels_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))
      )
    UNION
    SELECT hu.owner_id FROM usernames hu WHERE hu.owner_type = 'channel' AND hu.handle = sqlc.arg(handle)
)
  AND c.deleted_at IS NULL
  AND (p.banned_until IS NULL OR p.banned_until <= sqlite_now_unix_micros())
ORDER BY c.id
LIMIT sqlc.arg(lim);
