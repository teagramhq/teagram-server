-- name: ChannelReadStateForViewer :one
SELECT max(COALESCE(read_state.read_max_id, 0), participant.available_min_id) AS read_max_id,
       min(max(unread.total_live - unread.author_live, 0), 1000) AS unread_count,
       true AS summary_entitled,
       true AS summary_status_exists,
       1 AS unread_summary_version,
       true AS unread_summary_ready,
       unread.total_live AS summary_total_live,
       unread.author_live AS summary_author_live
FROM channel_participants participant
LEFT JOIN channel_read_state read_state
  ON read_state.channel_id = participant.channel_id
 AND read_state.user_id = participant.user_id
JOIN (
    SELECT participant.channel_id, participant.user_id,
           (SELECT count(*) FROM channel_messages cm
            WHERE cm.channel_id = participant.channel_id
              AND cm.local_id > max(COALESCE(read_state.read_max_id, 0), participant.available_min_id)
              AND cm.deleted = false AND cm.action_type = 0) AS total_live,
           (SELECT count(*) FROM channel_messages cm
            WHERE cm.channel_id = participant.channel_id
              AND cm.local_id > max(COALESCE(read_state.read_max_id, 0), participant.available_min_id)
              AND cm.from_id = participant.user_id
              AND cm.deleted = false AND cm.action_type = 0) AS author_live
    FROM channel_participants participant
    LEFT JOIN channel_read_state read_state
      ON read_state.channel_id = participant.channel_id
     AND read_state.user_id = participant.user_id
) AS unread
  ON unread.channel_id = participant.channel_id AND unread.user_id = participant.user_id
WHERE participant.channel_id = sqlc.arg(channel_id)
  AND participant.user_id = sqlc.arg(user_id)
  AND (participant.banned_until IS NULL OR participant.banned_until <= sqlite_now_unix_micros());
