-- PeerDialogsForOwner selects only owner-scoped basic dialogs named by the
-- caller. The peer-type predicates stay separate so a user id and a chat id
-- with the same numeric value cannot cross-match.
-- name: PeerDialogsForOwner :many
SELECT * FROM dialogs
WHERE owner_id = sqlc.arg(owner_id)::bigint
  AND (
    (peer_type = 1 AND peer_id = ANY(sqlc.arg(user_ids)::bigint[]))
    OR (peer_type = 2 AND peer_id = ANY(sqlc.arg(chat_ids)::bigint[]))
  );

-- name: MessagesByOwnerLocals :many
SELECT * FROM messages
WHERE owner_id = sqlc.arg(owner_id)::bigint
  AND local_id = ANY(sqlc.arg(local_ids)::bigint[])
  AND deleted = false
  AND (expires_at IS NULL OR expires_at > statement_timestamp());

-- name: ChatsByIDs :many
SELECT * FROM chats
WHERE id = ANY(sqlc.arg(chat_ids)::bigint[]);

-- name: ChatParticipantsByChatIDs :many
SELECT * FROM chat_participants
WHERE chat_id = ANY(sqlc.arg(chat_ids)::bigint[])
ORDER BY chat_id, user_id;

-- PeerChannelDialogsForOwner is the channel counterpart of
-- PeerDialogsForOwner. A channel has no dialogs row; its current, unbanned
-- membership selects the dialog, and its newest visible message is optional.
-- The membership, floor and top-message lookup are in this one statement so
-- the selected post cannot come from a channel history the viewer cannot read.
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
    p.admin_change_info AS member_admin_change_info,
    p.banned_until AS member_banned_until,
    p.join_pts AS member_join_pts,
    GREATEST(COALESCE(read_state.read_max_id, 0), p.available_min_id)::bigint AS read_inbox_max_id,
    unread.unread_count,
    unread.entitled::boolean AS summary_entitled,
    unread.status_exists::boolean AS summary_status_exists,
    unread.summary_version::smallint AS summary_version,
    unread.summary_ready::boolean AS summary_ready,
    unread.total_live::bigint AS summary_total_live,
    unread.author_live::bigint AS summary_author_live,
    cs.pts AS channel_pts,
    COALESCE(top.local_id, 0)::bigint AS top_local_id,
    COALESCE(top.from_id, 0)::bigint AS top_from_id,
    COALESCE(top.date, c.date) AS top_date,
    COALESCE(top.message, '') AS top_message,
    top.edit_date AS top_edit_date,
    COALESCE(top.random_id, 0)::bigint AS top_random_id,
    top.grouped_id AS top_grouped_id,
    top.file_id AS top_file_id,
    top.sticker_document_id AS top_sticker_document_id,
    top.reply_to_msg_id AS top_reply_to_msg_id,
    COALESCE(top.action_type, 0)::smallint AS top_action_type,
    COALESCE(top.ttl_period, 0)::integer AS top_ttl_period,
    top.post_author AS top_post_author,
    top.quote_text AS top_quote_text,
    top.quote_entities AS top_quote_entities,
    top.quote_offset AS top_quote_offset,
    top.fwd_from_id AS top_fwd_from_id,
    top.fwd_date AS top_fwd_date,
    top.fwd_channel_id AS top_fwd_channel_id,
    top.fwd_channel_post AS top_fwd_channel_post,
    top.fwd_post_author AS top_fwd_post_author
FROM channels c
JOIN channel_participants p ON p.channel_id = c.id
JOIN users AS viewer ON viewer.id = p.user_id AND viewer.deleted_at IS NULL
JOIN channel_state cs ON cs.channel_id = c.id
LEFT JOIN channel_read_state read_state
  ON read_state.channel_id = c.id AND read_state.user_id = p.user_id
CROSS JOIN LATERAL (
    SELECT LEAST(GREATEST(summary.total_live - summary.author_live, 0), 1000)::int AS unread_count,
           summary.entitled::boolean AS entitled,
           summary.status_exists::boolean AS status_exists,
           summary.summary_version::smallint AS summary_version,
           summary.summary_ready::boolean AS summary_ready,
           summary.total_live::bigint AS total_live,
           summary.author_live::bigint AS author_live
    FROM channel_post_unread_suffix_counts(
        c.id,
        p.user_id,
        GREATEST(COALESCE(read_state.read_max_id, 0), p.available_min_id)
    ) AS summary(entitled, status_exists, summary_version, summary_ready, total_live, author_live)
) AS unread
LEFT JOIN LATERAL (
    SELECT cm.local_id, cm.from_id, cm.date, cm.message, cm.edit_date,
           cm.random_id, cm.grouped_id, cm.file_id, cm.sticker_document_id, cm.reply_to_msg_id, cm.action_type,
           cm.ttl_period, cm.post_author, cm.quote_text, cm.quote_entities, cm.quote_offset,
           cm.fwd_from_id,
           cm.fwd_date,
           cm.fwd_channel_id,
           cm.fwd_channel_post,
           cm.fwd_post_author
    FROM channel_messages cm
    WHERE cm.channel_id = c.id AND cm.deleted = false
      AND cm.local_id > p.available_min_id
      AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
    ORDER BY cm.local_id DESC
    LIMIT 1
) top ON true
WHERE c.id = ANY(sqlc.arg(channel_ids)::bigint[])
  AND p.user_id = sqlc.arg(owner_id)::bigint
  AND (p.banned_until IS NULL OR p.banned_until <= now());

-- name: UnreadCountForOwner :one
WITH channel_unread AS MATERIALIZED (
    SELECT summary.entitled::boolean AS entitled,
           summary.status_exists::boolean AS status_exists,
           summary.summary_version::smallint AS summary_version,
           summary.summary_ready::boolean AS summary_ready,
           summary.total_live::bigint AS total_live,
           summary.author_live::bigint AS author_live,
           LEAST(GREATEST(summary.total_live - summary.author_live, 0), 1000)::bigint AS unread_count
    FROM channel_participants AS participant
    JOIN users AS viewer ON viewer.id = participant.user_id AND viewer.deleted_at IS NULL
    LEFT JOIN channel_read_state AS read_state
      ON read_state.channel_id = participant.channel_id
     AND read_state.user_id = participant.user_id
    CROSS JOIN LATERAL channel_post_unread_suffix_counts(
        participant.channel_id,
        participant.user_id,
        COALESCE(read_state.read_max_id, 0)
    ) AS summary(entitled, status_exists, summary_version, summary_ready, total_live, author_live)
    WHERE participant.user_id = sqlc.arg(owner_id)::bigint
      AND (participant.banned_until IS NULL OR participant.banned_until <= now())
)
SELECT ((
           SELECT COALESCE(SUM(dialog.unread_count), 0)
           FROM dialogs AS dialog
           WHERE dialog.owner_id = sqlc.arg(owner_id)::bigint
       ) + COALESCE((SELECT SUM(channel_unread.unread_count) FROM channel_unread), 0)::bigint)::bigint AS unread_count,
       (SELECT COUNT(*)::bigint
        FROM channel_unread
        WHERE NOT channel_unread.entitled
           OR NOT channel_unread.status_exists
           OR channel_unread.summary_version <> 1
           OR NOT channel_unread.summary_ready) AS unavailable_channel_count,
       (SELECT COUNT(*)::bigint
        FROM channel_unread
        WHERE channel_unread.total_live < channel_unread.author_live) AS corrupt_channel_count;

-- BasicUnreadCountForOwner is used by getDifference, which must preserve
-- ordinary dialog unread state without depending on channel summary readiness.
-- name: BasicUnreadCountForOwner :one
SELECT COALESCE((
    SELECT counts.dialog_unread_total
    FROM owner_dialog_counts AS counts
    WHERE counts.owner_id = sqlc.arg(owner_id)::bigint
      AND counts.dialog_unread_initialized
), 0)::bigint AS unread_count;
