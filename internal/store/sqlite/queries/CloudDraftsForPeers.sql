-- name: CloudDraftsForPeers :many
-- Message expiry uses statement time; channel bans use transaction time.
WITH statement AS MATERIALIZED (
    SELECT sqlite_now_unix_micros() AS now
), clock AS MATERIALIZED (
    -- Outside a transaction both times are one instant, so one clock read.
    SELECT now, COALESCE(sqlc.narg(test_transaction_at_unix_micros), now) AS transaction_at
    FROM statement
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
SELECT draft.peer_type,
       draft.peer_id,
       draft.message,
       draft.no_webpage,
       CASE
           WHEN draft.reply_to_msg_id IS NULL THEN 0
           WHEN draft.peer_type = 3 AND EXISTS (
               SELECT 1 FROM channel_messages AS target
               WHERE target.channel_id = draft.peer_id
                 AND target.local_id = draft.reply_to_msg_id
                 AND target.deleted = false
                 AND (target.expires_at IS NULL OR target.expires_at > (SELECT now FROM clock))
                 AND target.action_type = 0
           ) THEN draft.reply_to_msg_id
           WHEN draft.peer_type <> 3 AND EXISTS (
               SELECT 1 FROM messages AS target
               WHERE target.owner_id = draft.owner_id
                 AND target.local_id = draft.reply_to_msg_id
                 AND target.peer_type = draft.peer_type
                 AND target.peer_id = draft.peer_id
                 AND target.deleted = false
                 AND (target.expires_at IS NULL OR target.expires_at > (SELECT now FROM clock))
                 AND target.action_type = 0
           ) THEN draft.reply_to_msg_id
           ELSE 0
       END AS reply_to_msg_id,
       draft.updated_at
FROM selected
CROSS JOIN cloud_drafts AS draft
  ON draft.owner_id = sqlc.arg(owner_id)
 AND draft.peer_type = selected.peer_type
 AND draft.peer_id = selected.peer_id
WHERE (draft.peer_type = 1 AND EXISTS (
          SELECT 1 FROM dialogs AS dialog
          WHERE dialog.owner_id = draft.owner_id
            AND dialog.peer_type = draft.peer_type
            AND dialog.peer_id = draft.peer_id
      ))
   OR (draft.peer_type = 2 AND EXISTS (
          SELECT 1 FROM chat_participants AS participant
          WHERE participant.chat_id = draft.peer_id AND participant.user_id = draft.owner_id
      ))
   OR (draft.peer_type = 3 AND EXISTS (
          SELECT 1 FROM channel_participants AS participant
          WHERE participant.channel_id = draft.peer_id
            AND participant.user_id = draft.owner_id
            AND (participant.banned_until IS NULL OR participant.banned_until <= (SELECT transaction_at FROM clock))
      ))
ORDER BY draft.peer_type, draft.peer_id;
