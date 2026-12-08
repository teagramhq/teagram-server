-- name: SearchPinnedChatMessageForOwner :many
SELECT viewer_copy.*
FROM chats c
JOIN chat_participants p
  ON p.chat_id = c.id AND p.user_id = sqlc.arg(owner_id)
JOIN messages creator_copy
  ON creator_copy.owner_id = c.creator_id
 AND creator_copy.local_id = c.pinned_message_id
 AND creator_copy.peer_type = sqlc.arg(peer_type)
 AND creator_copy.peer_id = c.id
 AND creator_copy.fanout_id <> 0
 AND creator_copy.deleted = false
 AND (creator_copy.expires_at IS NULL OR creator_copy.expires_at > sqlite_now_unix_micros())
JOIN messages viewer_copy
  ON viewer_copy.owner_id = p.user_id
 AND viewer_copy.fanout_id = creator_copy.fanout_id
 AND viewer_copy.peer_type = sqlc.arg(peer_type)
 AND viewer_copy.peer_id = c.id
 AND viewer_copy.deleted = false
 AND (viewer_copy.expires_at IS NULL OR viewer_copy.expires_at > sqlite_now_unix_micros())
WHERE c.id = sqlc.arg(chat_id)
  AND c.pinned_message_id IS NOT NULL
  AND (sqlc.arg(query) = '' OR EXISTS (
      SELECT 1 FROM messages_search_fts
      WHERE messages_search_fts.rowid = viewer_copy.rowid
        AND messages_search_fts MATCH sqlite_fts5_query(sqlc.arg(query))
  ))
  AND (sqlc.arg(offset_id) = 0 OR viewer_copy.local_id < sqlc.arg(offset_id))
ORDER BY viewer_copy.local_id DESC
LIMIT sqlc.arg(lim);
