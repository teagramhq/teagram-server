-- name: UnreadCountForOwner :one
WITH channel_unread AS (
    SELECT participant.channel_id,
           min(max(
               (SELECT count(*) FROM channel_messages cm
                WHERE cm.channel_id = participant.channel_id
                  AND cm.local_id > COALESCE(read_state.read_max_id, 0)
                  AND cm.deleted = false AND cm.action_type = 0)
               -
               (SELECT count(*) FROM channel_messages cm
                WHERE cm.channel_id = participant.channel_id
                  AND cm.local_id > COALESCE(read_state.read_max_id, 0)
                  AND cm.from_id = participant.user_id
                  AND cm.deleted = false AND cm.action_type = 0),
               0
           ), 1000) AS unread_count
    FROM channel_participants AS participant
    LEFT JOIN channel_read_state AS read_state
      ON read_state.channel_id = participant.channel_id
     AND read_state.user_id = participant.user_id
    WHERE participant.user_id = sqlc.arg(owner_id)
      AND (participant.banned_until IS NULL OR participant.banned_until <= sqlite_now_unix_micros())
)
SELECT (
           SELECT COALESCE(SUM(dialog.unread_count), 0)
           FROM dialogs AS dialog
           WHERE dialog.owner_id = sqlc.arg(owner_id)
       ) + COALESCE((SELECT SUM(channel_unread.unread_count) FROM channel_unread), 0) AS unread_count,
       0 AS unavailable_channel_count,
       0 AS corrupt_channel_count;
