-- name: UpsertDialogs :exec
INSERT INTO dialogs (owner_id, peer_type, peer_id, top_message, unread_count)
SELECT CAST(owner.value AS INTEGER),
       sqlc.arg(peer_type),
       CAST(peer.value AS INTEGER),
       CAST(top_message.value AS INTEGER),
       CAST(unread.value AS INTEGER)
FROM json_each(sqlc.arg(owner_ids)) AS owner
LEFT JOIN json_each(sqlc.arg(peer_ids)) AS peer ON peer.key = owner.key
LEFT JOIN json_each(sqlc.arg(top_messages)) AS top_message ON top_message.key = owner.key
LEFT JOIN json_each(sqlc.arg(unread_counts)) AS unread ON unread.key = owner.key
WHERE 1
ON CONFLICT (owner_id, peer_type, peer_id) DO UPDATE
  SET top_message = excluded.top_message,
      unread_count = dialogs.unread_count + excluded.unread_count;
