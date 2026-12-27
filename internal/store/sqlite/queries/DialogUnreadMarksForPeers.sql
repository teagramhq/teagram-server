-- name: DialogUnreadMarksForPeers :many
-- Channel bans use transaction time, as PostgreSQL now() does.
WITH clock AS MATERIALIZED (
    SELECT COALESCE(sqlc.narg(test_transaction_at_unix_micros), sqlite_now_unix_micros()) AS transaction_at
), selected AS MATERIALIZED (
    -- One grouping pass pairs the arrays by position. Joining two json_each
    -- scans is quadratic because their keys are not indexed.
    SELECT max(CASE WHEN field = 1 THEN value END) AS peer_type,
           max(CASE WHEN field = 2 THEN value END) AS peer_id
    FROM (
        SELECT key AS position, 1 AS field, CAST(value AS INTEGER) AS value
        FROM json_each(sqlc.arg(peer_types))
        UNION ALL
        SELECT key AS position, 2 AS field, CAST(value AS INTEGER) AS value
        FROM json_each(sqlc.arg(peer_ids))
    )
    GROUP BY position
)
SELECT mark.peer_type, mark.peer_id
FROM selected
CROSS JOIN user_dialog_unread_marks AS mark
  ON mark.owner_id = sqlc.arg(owner_id)
 AND mark.peer_type = selected.peer_type
 AND mark.peer_id = selected.peer_id
WHERE mark.unread = true
  AND (
      (mark.peer_type = 1 AND EXISTS (
          SELECT 1 FROM dialogs AS dialog
          WHERE dialog.owner_id = mark.owner_id
            AND dialog.peer_type = mark.peer_type
            AND dialog.peer_id = mark.peer_id
      ))
      OR (mark.peer_type = 2 AND EXISTS (
          SELECT 1 FROM chat_participants AS participant
          WHERE participant.chat_id = mark.peer_id AND participant.user_id = mark.owner_id
      ))
      OR (mark.peer_type = 3 AND EXISTS (
          SELECT 1 FROM channel_participants AS participant
          JOIN users AS viewer ON viewer.id = participant.user_id AND viewer.deleted_at IS NULL
          WHERE participant.channel_id = mark.peer_id
            AND participant.user_id = mark.owner_id
            AND (participant.banned_until IS NULL OR participant.banned_until <= (SELECT transaction_at FROM clock))
      ))
  )
ORDER BY mark.peer_type, mark.peer_id;
