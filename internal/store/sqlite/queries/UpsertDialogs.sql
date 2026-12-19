-- name: UpsertDialogs :exec
WITH args AS MATERIALIZED (
    SELECT CAST(sqlc.arg(owner_ids) AS TEXT) AS rows,
           sqlc.arg(peer_type) AS peer_type,
           sqlc.arg(peer_ids) AS peer_ids,
           sqlc.arg(top_messages) AS top_messages,
           sqlc.arg(unread_counts) AS unread_counts
)
INSERT INTO dialogs (owner_id, peer_type, peer_id, top_message, unread_count)
SELECT CAST(json_extract(batch_rows.value, '$[0]') AS INTEGER),
       args.peer_type,
       CAST(json_extract(batch_rows.value, '$[1]') AS INTEGER),
       CAST(json_extract(batch_rows.value, '$[2]') AS INTEGER),
       CAST(json_extract(batch_rows.value, '$[3]') AS INTEGER)
FROM args, json_each(args.rows) AS batch_rows
WHERE 1
ON CONFLICT (owner_id, peer_type, peer_id) DO UPDATE
  SET top_message = excluded.top_message,
      unread_count = dialogs.unread_count + excluded.unread_count;
