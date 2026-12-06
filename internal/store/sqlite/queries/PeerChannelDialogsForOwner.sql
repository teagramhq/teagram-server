-- name: PeerChannelDialogsForOwner :many
SELECT
    c.id AS channel_id,
    c.title AS channel_title,
    c.about AS channel_about,
    c.creator_id AS channel_creator_id,
    c.megagroup AS channel_megagroup,
    c.signatures AS channel_signatures,
    c.version AS channel_version,
    c.date AS channel_date,
    c.pinned_message_id AS channel_pinned_message_id,
    c.username AS channel_username,
    c.default_banned_rights AS channel_default_banned_rights,
    c.ttl_period AS channel_ttl_period,
    c.current_photo_file_id AS channel_current_photo_file_id,
    c.current_photo_uploader_id AS channel_current_photo_uploader_id,
    p.role AS member_role,
    p.banned_until AS member_banned_until,
    p.join_pts AS member_join_pts,
    max(COALESCE(read_state.read_max_id, 0), p.available_min_id) AS read_inbox_max_id,
    min(max(unread.total_live - unread.author_live, 0), 1000) AS unread_count,
    true AS summary_entitled,
    true AS summary_status_exists,
    1 AS summary_version,
    true AS summary_ready,
    unread.total_live AS summary_total_live,
    unread.author_live AS summary_author_live,
    cs.pts AS channel_pts,
    COALESCE(top.local_id, 0) AS top_local_id,
    COALESCE(top.from_id, 0) AS top_from_id,
    COALESCE(top.date, c.date) AS top_date,
    COALESCE(top.message, '') AS top_message,
    top.edit_date AS top_edit_date,
    COALESCE(top.random_id, 0) AS top_random_id,
    top.grouped_id AS top_grouped_id,
    top.file_id AS top_file_id,
    top.sticker_document_id AS top_sticker_document_id,
    top.reply_to_msg_id AS top_reply_to_msg_id,
    COALESCE(top.action_type, 0) AS top_action_type,
    COALESCE(top.ttl_period, 0) AS top_ttl_period,
    top.post_author AS top_post_author
FROM channels c
JOIN channel_participants p ON p.channel_id = c.id
JOIN channel_state cs ON cs.channel_id = c.id
LEFT JOIN channel_read_state read_state
  ON read_state.channel_id = c.id AND read_state.user_id = p.user_id
JOIN (
    SELECT participants.channel_id, participants.user_id,
           (SELECT count(*) FROM channel_messages cm
            WHERE cm.channel_id = participants.channel_id
              AND cm.local_id > max(COALESCE(read_state.read_max_id, 0), participants.available_min_id)
              AND cm.deleted = false AND cm.action_type = 0) AS total_live,
           (SELECT count(*) FROM channel_messages cm
            WHERE cm.channel_id = participants.channel_id
              AND cm.local_id > max(COALESCE(read_state.read_max_id, 0), participants.available_min_id)
              AND cm.from_id = participants.user_id
              AND cm.deleted = false AND cm.action_type = 0) AS author_live
    FROM channel_participants participants
    LEFT JOIN channel_read_state read_state
      ON read_state.channel_id = participants.channel_id AND read_state.user_id = participants.user_id
) AS unread ON unread.channel_id = c.id AND unread.user_id = p.user_id
LEFT JOIN channel_messages top
  ON top.channel_id = c.id
 AND top.local_id = (
    SELECT cm.local_id FROM channel_messages cm
    WHERE cm.channel_id = c.id AND cm.deleted = false
      AND cm.local_id > p.available_min_id
      AND (cm.expires_at IS NULL OR cm.expires_at > sqlite_now_unix_micros())
    ORDER BY cm.local_id DESC
    LIMIT 1
 )
WHERE c.id IN (SELECT CAST(value AS INTEGER) FROM json_each(sqlc.arg(channel_ids)))
  AND p.user_id = sqlc.arg(owner_id)
  AND (p.banned_until IS NULL OR p.banned_until <= sqlite_now_unix_micros());
