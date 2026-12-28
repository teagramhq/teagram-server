-- name: ChannelHistoryUsersForViewer :many
-- Channel bans use transaction time, as PostgreSQL now() does.
WITH clock AS MATERIALIZED (
    SELECT COALESCE(sqlc.narg(test_transaction_at_unix_micros), sqlite_now_unix_micros()) AS transaction_at
), candidate_ids AS MATERIALIZED (
    SELECT key AS position, CAST(value AS INTEGER) AS id
    FROM json_each(sqlc.arg(ids))
), requested AS MATERIALIZED (
    SELECT DISTINCT id FROM candidate_ids
), viewer_chats AS MATERIALIZED (
    SELECT chat_id FROM chat_participants WHERE user_id = sqlc.arg(viewer_id)
), viewer_channels AS MATERIALIZED (
    SELECT channel_id
    FROM channel_participants
    WHERE user_id = sqlc.arg(viewer_id)
      AND (banned_until IS NULL OR banned_until <= (SELECT transaction_at FROM clock))
      AND EXISTS (
          SELECT 1 FROM users AS live_viewer
          WHERE live_viewer.id = sqlc.arg(viewer_id) AND live_viewer.deleted_at IS NULL
      )
), chat_sides AS MATERIALIZED (
    -- Read each author from the smaller side: their own memberships, or one key
    -- lookup per viewer group when they have more memberships than the viewer.
    -- Counting stops there, so the other side's size never shows in the cost.
    SELECT id, EXISTS (
        SELECT 1 FROM chat_participants AS own
        WHERE own.user_id = requested.id
        LIMIT 1 OFFSET (SELECT COUNT(*) FROM viewer_chats)
    ) AS by_viewer
    FROM requested
), channel_sides AS MATERIALIZED (
    SELECT id, EXISTS (
        SELECT 1 FROM channel_participants AS own
        WHERE own.user_id = requested.id
        LIMIT 1 OFFSET (SELECT COUNT(*) FROM viewer_channels)
    ) AS by_viewer
    FROM requested
), chat_peers AS (
    SELECT author.id
    FROM chat_sides AS author
    WHERE author.by_viewer
      AND EXISTS (
          SELECT 1
          FROM viewer_chats AS viewer
          CROSS JOIN chat_participants AS peer
            ON peer.chat_id = viewer.chat_id AND peer.user_id = author.id
      )
    UNION ALL
    -- The + keeps the group ID from driving the primary key.
    SELECT author.id
    FROM chat_sides AS author
    CROSS JOIN chat_participants AS peer ON peer.user_id = author.id
    WHERE NOT author.by_viewer
      AND +peer.chat_id IN (SELECT chat_id FROM viewer_chats)
), channel_peers AS (
    SELECT author.id
    FROM channel_sides AS author
    WHERE author.by_viewer
      AND EXISTS (
          SELECT 1
          FROM viewer_channels AS viewer
          CROSS JOIN channel_participants AS member
            ON member.channel_id = viewer.channel_id AND member.user_id = author.id
          WHERE member.banned_until IS NULL OR member.banned_until <= (SELECT transaction_at FROM clock)
      )
    UNION ALL
    SELECT author.id
    FROM channel_sides AS author
    CROSS JOIN channel_participants AS member ON member.user_id = author.id
    WHERE NOT author.by_viewer
      AND +member.channel_id IN (SELECT channel_id FROM viewer_channels)
      AND (member.banned_until IS NULL OR member.banned_until <= (SELECT transaction_at FROM clock))
), entitled_ids AS MATERIALIZED (
    SELECT id
    FROM requested
    WHERE id = sqlc.arg(viewer_id)
    UNION
    SELECT dialog.peer_id
    FROM requested
    CROSS JOIN dialogs AS dialog
      ON dialog.owner_id = sqlc.arg(viewer_id)
     AND dialog.peer_type = 1
     AND dialog.peer_id = requested.id
    UNION
    SELECT dialog.owner_id
    FROM requested
    CROSS JOIN dialogs AS dialog
      ON dialog.owner_id = requested.id
     AND dialog.peer_type = 1
     AND dialog.peer_id = sqlc.arg(viewer_id)
    UNION
    SELECT id FROM chat_peers
    UNION
    SELECT id FROM channel_peers
)
SELECT u.id,
       u.phone,
       u.first_name,
       u.last_name,
       u.created_at,
       u.is_online,
       u.last_seen_at,
       u.deleted_at,
       un.handle AS username,
       u.kind,
       COALESCE(u.emoji_status_document_id, 0) AS emoji_status_document_id,
       (entitled.id IS NOT NULL) AS entitled,
       (viewer_contact.contact_id IS NOT NULL) AS has_contact,
       COALESCE(reverse_contact.owner_id IS NOT NULL, false) AS mutual_contact,
       COALESCE(owner_rule.base_rule, 'everybody') AS owner_base_rule,
       EXISTS (
           SELECT 1 FROM blocked_users blocked
           WHERE blocked.blocker_id = u.id
             AND blocked.blocked_id = sqlc.arg(viewer_id)
       ) AS owner_blocked,
       EXISTS (
           SELECT 1 FROM user_privacy_rule_users rule_user
           WHERE rule_user.owner_id = u.id
             AND rule_user.privacy_key = 'status_timestamp'
             AND rule_user.user_id = sqlc.arg(viewer_id)
             AND rule_user.entry_type = 'disallow'
       ) AS owner_disallowed,
       EXISTS (
           SELECT 1 FROM user_privacy_rule_users rule_user
           WHERE rule_user.owner_id = u.id
             AND rule_user.privacy_key = 'status_timestamp'
             AND rule_user.user_id = sqlc.arg(viewer_id)
             AND rule_user.entry_type = 'allow'
       ) AS owner_allowed,
       EXISTS (
           SELECT 1 FROM user_contacts contact
           WHERE contact.owner_id = u.id
             AND contact.contact_id = sqlc.arg(viewer_id)
       ) AS owner_contact,
       COALESCE((
           EXISTS (
               SELECT 1 FROM blocked_users blocked
               WHERE blocked.blocker_id = sqlc.arg(viewer_id)
                 AND blocked.blocked_id = u.id
           )
           OR EXISTS (
               SELECT 1 FROM user_privacy_rules viewer_rule
               WHERE viewer_rule.owner_id = sqlc.arg(viewer_id)
                 AND viewer_rule.privacy_key = 'status_timestamp'
                 AND (
                     EXISTS (
                         SELECT 1 FROM user_privacy_rule_users rule_user
                         WHERE rule_user.owner_id = sqlc.arg(viewer_id)
                           AND rule_user.privacy_key = 'status_timestamp'
                           AND rule_user.user_id = u.id
                           AND rule_user.entry_type = 'disallow'
                     )
                     OR (
                         NOT EXISTS (
                             SELECT 1 FROM user_privacy_rule_users rule_user
                             WHERE rule_user.owner_id = sqlc.arg(viewer_id)
                               AND rule_user.privacy_key = 'status_timestamp'
                               AND rule_user.user_id = u.id
                               AND rule_user.entry_type = 'allow'
                         )
                         AND (
                             viewer_rule.base_rule = 'nobody'
                             OR (
                                 viewer_rule.base_rule = 'contacts'
                                 AND NOT EXISTS (
                                     SELECT 1 FROM user_contacts contact
                                     WHERE contact.owner_id = sqlc.arg(viewer_id)
                                       AND contact.contact_id = u.id
                                 )
                             )
                         )
                     )
                 )
           )
       ), false) AS viewer_hides_from_owner
FROM candidate_ids AS candidate
CROSS JOIN users AS u ON u.id = candidate.id
LEFT JOIN usernames AS un
  ON un.owner_type = 'user'
 AND un.owner_id = u.id
LEFT JOIN entitled_ids AS entitled ON entitled.id = u.id
LEFT JOIN user_contacts AS viewer_contact
  ON viewer_contact.owner_id = sqlc.arg(viewer_id)
 AND viewer_contact.contact_id = u.id
LEFT JOIN user_contacts AS reverse_contact
  ON reverse_contact.owner_id = u.id
 AND reverse_contact.contact_id = sqlc.arg(viewer_id)
LEFT JOIN user_privacy_rules AS owner_rule
  ON owner_rule.owner_id = u.id
 AND owner_rule.privacy_key = 'status_timestamp'
ORDER BY candidate.position;
