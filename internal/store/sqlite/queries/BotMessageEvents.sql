-- name: BotMessageEvents :many
WITH clock AS MATERIALIZED (
    SELECT sqlite_now_unix_micros() AS now
), event_window AS MATERIALIZED (
    SELECT e.owner_id, e.pts, e.type, e.local_id
    FROM message_events AS e
    WHERE e.owner_id = sqlc.arg(owner_id)
      AND e.pts >= sqlc.arg(from_pts)
    ORDER BY e.pts
    LIMIT sqlc.arg(lim)
), bounded_events AS (
    SELECT e.owner_id,
           e.pts,
           e.type,
           e.local_id,
           MAX(e.pts) OVER () + 1 AS next_offset
    FROM event_window AS e
)
SELECT e.pts,
       e.type,
       e.local_id,
       e.next_offset,
       COALESCE(sender.id, 0) > 0 AS has_human_sender,
       COALESCE(m.owner_id, 0) AS message_owner_id,
       COALESCE(m.local_id, 0) AS message_local_id,
       COALESCE(m.peer_type, 0) AS message_peer_type,
       COALESCE(m.peer_id, 0) AS message_peer_id,
       COALESCE(m.from_id, 0) AS message_from_id,
       COALESCE(m.date, 0) AS message_date,
       COALESCE(m.message, '') AS message_text,
       COALESCE(m.out, 0) AS message_out,
       COALESCE(m.deleted, 0) AS message_deleted,
       COALESCE(m.action_type, 0) AS message_action_type,
       COALESCE(m.file_id, 0) AS message_file_id,
       m.sticker_document_id AS message_sticker_document_id,
       COALESCE(sender.id, 0) AS sender_id,
       sender.deleted_at IS NOT NULL AS sender_deleted,
       COALESCE(sender.kind, 'human') AS sender_kind,
       COALESCE(CASE WHEN sender.deleted_at IS NULL THEN sender.first_name END, '') AS sender_first_name,
       COALESCE(CASE WHEN sender.deleted_at IS NULL THEN sender.last_name END, '') AS sender_last_name,
       sender_username.handle AS sender_username
FROM bounded_events AS e
CROSS JOIN clock
LEFT JOIN messages AS m
  ON m.owner_id = e.owner_id
 AND m.local_id = e.local_id
 AND e.type = 1
 AND m.peer_type = 1
 AND m.peer_id = m.from_id
 AND m.out = 0
 AND m.deleted = 0
 AND (m.expires_at IS NULL OR m.expires_at > clock.now)
 AND m.action_type = 0
 AND m.message <> ''
 AND m.file_id = 0
 AND m.sticker_document_id IS NULL
 AND NOT EXISTS (
     SELECT 1 FROM poll_message_copies AS p
     WHERE p.owner_id = m.owner_id AND p.local_id = m.local_id
 )
LEFT JOIN users AS sender
  ON sender.id = m.from_id
 AND sender.kind = 'human'
LEFT JOIN usernames AS sender_username
  ON sender_username.owner_type = 'user'
 AND sender_username.owner_id = sender.id
 AND sender.deleted_at IS NULL
ORDER BY e.pts;
