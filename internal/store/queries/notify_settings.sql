-- name: NotifySettingsForKey :one
SELECT show_previews, silent, mute_until, sound, changed_at
FROM user_notify_settings
WHERE owner_id = sqlc.arg(owner_id)
  AND scope = sqlc.arg(scope)
  AND peer_type = sqlc.arg(peer_type)
  AND peer_id = sqlc.arg(peer_id);

-- NotifySettingsForVisibleKey checks peer visibility without the mutation locks,
-- in the same statement as the owner-private setting read.
-- name: NotifySettingsForVisibleKey :one
WITH requested AS (
    SELECT sqlc.arg(owner_id)::bigint AS owner_id,
           sqlc.arg(scope)::smallint AS scope,
           sqlc.arg(peer_type)::smallint AS peer_type,
           sqlc.arg(peer_id)::bigint AS peer_id
), visibility AS (
    SELECT requested.*,
           requested.scope <> 1 OR (
               (requested.peer_type = 1 AND EXISTS (
                   SELECT 1 FROM dialogs AS dialog
                   WHERE dialog.owner_id = requested.owner_id
                     AND dialog.peer_type = requested.peer_type
                     AND dialog.peer_id = requested.peer_id
               ))
               OR (requested.peer_type = 2 AND EXISTS (
                   SELECT 1 FROM chat_participants AS participant
                   WHERE participant.chat_id = requested.peer_id
                     AND participant.user_id = requested.owner_id
               ))
               OR (requested.peer_type = 3 AND EXISTS (
                   SELECT 1 FROM channel_participants AS participant
                   JOIN users AS viewer ON viewer.id = participant.user_id AND viewer.deleted_at IS NULL
                   WHERE participant.channel_id = requested.peer_id
                     AND participant.user_id = requested.owner_id
                     AND (participant.banned_until IS NULL OR participant.banned_until <= now())
               ))
           ) AS peer_visible
    FROM requested
)
SELECT COALESCE(visibility.peer_visible, false)::boolean AS peer_visible,
       (setting.owner_id IS NOT NULL)::boolean AS found,
       setting.show_previews,
       setting.silent,
       setting.mute_until,
       setting.sound
FROM visibility
LEFT JOIN user_notify_settings AS setting
  ON setting.owner_id = visibility.owner_id
 AND setting.scope = visibility.scope
 AND setting.peer_type = visibility.peer_type
 AND setting.peer_id = visibility.peer_id
 AND visibility.peer_visible;

-- NotifySettingsForVisiblePeers returns the current non-empty settings for
-- peers that remain visible to the owner.
-- name: NotifySettingsForVisiblePeers :many
SELECT setting.peer_type,
       setting.peer_id,
       setting.show_previews,
       setting.silent,
       setting.mute_until,
       setting.sound
FROM user_notify_settings AS setting
WHERE setting.owner_id = sqlc.arg(owner_id)
  AND setting.scope = 1
  AND (
      setting.show_previews IS NOT NULL
      OR setting.silent IS NOT NULL
      OR setting.mute_until IS NOT NULL
      OR setting.sound IS NOT NULL
  )
  AND (
      (setting.peer_type = 1 AND EXISTS (
          SELECT 1 FROM dialogs AS dialog
          WHERE dialog.owner_id = setting.owner_id
            AND dialog.peer_type = setting.peer_type
            AND dialog.peer_id = setting.peer_id
      ))
      OR (setting.peer_type = 2 AND EXISTS (
          SELECT 1 FROM chat_participants AS participant
          WHERE participant.chat_id = setting.peer_id
            AND participant.user_id = setting.owner_id
      ))
      OR (setting.peer_type = 3 AND EXISTS (
          SELECT 1 FROM channel_participants AS participant
          JOIN users AS viewer ON viewer.id = participant.user_id AND viewer.deleted_at IS NULL
          WHERE participant.channel_id = setting.peer_id
            AND participant.user_id = setting.owner_id
            AND (participant.banned_until IS NULL OR participant.banned_until <= now())
      ))
  )
ORDER BY setting.peer_type, setting.peer_id;

-- name: NotifySettingsInheritedMutePeers :many
WITH visible_peers AS (
    SELECT 1::smallint AS peer_type, dialog.peer_id
    FROM dialogs AS dialog
    WHERE dialog.owner_id = sqlc.arg(owner_id)
      AND dialog.peer_type = 1
    UNION ALL
    SELECT 2::smallint AS peer_type, participant.chat_id AS peer_id
    FROM chat_participants AS participant
    WHERE participant.user_id = sqlc.arg(owner_id)
    UNION ALL
    SELECT 3::smallint AS peer_type, participant.channel_id AS peer_id
    FROM channel_participants AS participant
    JOIN users AS viewer ON viewer.id = participant.user_id AND viewer.deleted_at IS NULL
    WHERE participant.user_id = sqlc.arg(owner_id)
      AND (participant.banned_until IS NULL OR participant.banned_until <= now())
)
SELECT peer.peer_type,
       peer.peer_id,
       setting.show_previews,
       setting.silent,
       setting.mute_until,
       setting.sound
FROM visible_peers AS peer
LEFT JOIN channels AS channel
  ON peer.peer_type = 3
 AND channel.id = peer.peer_id
LEFT JOIN user_notify_settings AS setting
  ON setting.owner_id = sqlc.arg(owner_id)
 AND setting.scope = 1
 AND setting.peer_type = peer.peer_type
 AND setting.peer_id = peer.peer_id
WHERE setting.mute_until IS NULL
  AND (
      (sqlc.arg(scope)::smallint = 2 AND peer.peer_type = 1)
      OR (sqlc.arg(scope)::smallint = 3 AND (
          peer.peer_type = 2 OR (peer.peer_type = 3 AND channel.megagroup)
      ))
      OR (sqlc.arg(scope)::smallint = 4 AND peer.peer_type = 3 AND NOT channel.megagroup)
  )
ORDER BY peer.peer_type, peer.peer_id;

-- NotifySettingsExceptions returns per-peer settings for the requested
-- Telegram category, filtered through current peer visibility.
-- name: NotifySettingsExceptions :many
SELECT setting.peer_type,
       setting.peer_id,
       setting.show_previews,
       setting.silent,
       setting.mute_until,
       setting.sound
FROM user_notify_settings AS setting
LEFT JOIN channels AS channel
  ON setting.peer_type = 3
 AND channel.id = setting.peer_id
WHERE setting.owner_id = sqlc.arg(owner_id)
  AND setting.scope = 1
  AND (
      setting.show_previews IS NOT NULL
      OR setting.silent IS NOT NULL
      OR setting.mute_until IS NOT NULL
      OR setting.sound IS NOT NULL
  )
  AND (
      (sqlc.arg(exception_scope)::smallint = 2 AND setting.peer_type = 1)
      OR (sqlc.arg(exception_scope)::smallint = 3 AND (
          setting.peer_type = 2 OR (setting.peer_type = 3 AND channel.megagroup)
      ))
      OR (sqlc.arg(exception_scope)::smallint = 4 AND setting.peer_type = 3 AND NOT channel.megagroup)
  )
  AND (
      (setting.peer_type = 1 AND EXISTS (
          SELECT 1 FROM dialogs AS dialog
          WHERE dialog.owner_id = setting.owner_id
            AND dialog.peer_type = setting.peer_type
            AND dialog.peer_id = setting.peer_id
      ))
      OR (setting.peer_type = 2 AND EXISTS (
          SELECT 1 FROM chat_participants AS participant
          WHERE participant.chat_id = setting.peer_id
            AND participant.user_id = setting.owner_id
      ))
      OR (setting.peer_type = 3 AND EXISTS (
          SELECT 1 FROM channel_participants AS participant
          JOIN users AS viewer ON viewer.id = participant.user_id AND viewer.deleted_at IS NULL
          WHERE participant.channel_id = setting.peer_id
            AND participant.user_id = setting.owner_id
            AND (participant.banned_until IS NULL OR participant.banned_until <= now())
      ))
  )
ORDER BY setting.peer_type, setting.peer_id;

-- NotifySettingsChangesForOwnerSince is the guarded non-PTS recovery stream.
-- It reads each key's current value and rechecks visibility at read time so a
-- removed peer's settings are never replayed.
-- name: NotifySettingsChangesForOwnerSince :many
SELECT setting.scope, setting.peer_type, setting.peer_id,
       setting.show_previews, setting.silent, setting.mute_until, setting.sound,
       setting.changed_at
FROM user_notify_settings AS setting
WHERE setting.owner_id = sqlc.arg(owner_id)
  AND setting.changed_at >= sqlc.arg(changed_since)
  AND (
      sqlc.narg(last_changed_at)::timestamptz IS NULL
      OR ROW(setting.changed_at, setting.scope, setting.peer_type, setting.peer_id) >
         ROW(sqlc.narg(last_changed_at)::timestamptz,
             sqlc.narg(last_scope)::smallint,
             sqlc.narg(last_peer_type)::smallint,
             sqlc.narg(last_peer_id)::bigint)
  )
  AND (
      setting.scope <> 1
      OR (setting.peer_type = 1 AND EXISTS (
          SELECT 1 FROM dialogs AS dialog
          WHERE dialog.owner_id = setting.owner_id
            AND dialog.peer_type = setting.peer_type
            AND dialog.peer_id = setting.peer_id
      ))
      OR (setting.peer_type = 2 AND EXISTS (
          SELECT 1 FROM chat_participants AS participant
          WHERE participant.chat_id = setting.peer_id
            AND participant.user_id = setting.owner_id
      ))
      OR (setting.peer_type = 3 AND EXISTS (
          SELECT 1 FROM channel_participants AS participant
          JOIN users AS viewer ON viewer.id = participant.user_id AND viewer.deleted_at IS NULL
          WHERE participant.channel_id = setting.peer_id
            AND participant.user_id = setting.owner_id
            AND (participant.banned_until IS NULL OR participant.banned_until <= now())
      ))
  )
ORDER BY setting.changed_at, setting.scope, setting.peer_type, setting.peer_id
LIMIT 501;

-- The cursor is tied to one authorization so retries from stale client state
-- can replay the same page instead of skipping ahead.
-- name: NotifySettingsDifferenceCursorByAuthKey :one
SELECT auth_key_id, user_id, cutoff, last_changed_at, last_scope,
       resume_date, secret_chat_resume_at, secret_chat_resume_id,
       secret_chat_acknowledged, secret_chat_issued,
       last_peer_type, last_peer_id, state_pts, state_qts, state_date, state_seq
FROM notify_settings_difference_cursors
WHERE auth_key_id = sqlc.arg(auth_key_id);

-- name: UpsertNotifySettingsDifferenceCursor :exec
INSERT INTO notify_settings_difference_cursors (
    auth_key_id, user_id, cutoff, last_changed_at, last_scope, last_peer_type,
    last_peer_id, state_pts, state_qts, state_date, state_seq, resume_date,
    secret_chat_resume_at, secret_chat_resume_id, secret_chat_acknowledged,
    secret_chat_issued
)
VALUES (
    sqlc.arg(auth_key_id), sqlc.arg(user_id), sqlc.arg(cutoff),
    sqlc.arg(last_changed_at), sqlc.arg(last_scope), sqlc.arg(last_peer_type),
    sqlc.arg(last_peer_id), sqlc.arg(state_pts), sqlc.arg(state_qts),
    sqlc.arg(state_date), sqlc.arg(state_seq), sqlc.arg(resume_date),
    sqlc.arg(secret_chat_resume_at), sqlc.narg(secret_chat_resume_id),
    sqlc.arg(secret_chat_acknowledged)::jsonb, sqlc.arg(secret_chat_issued)::jsonb
)
ON CONFLICT (auth_key_id) DO UPDATE
SET user_id = EXCLUDED.user_id,
    cutoff = EXCLUDED.cutoff,
    last_changed_at = EXCLUDED.last_changed_at,
    last_scope = EXCLUDED.last_scope,
    last_peer_type = EXCLUDED.last_peer_type,
    last_peer_id = EXCLUDED.last_peer_id,
    state_pts = EXCLUDED.state_pts,
    state_qts = EXCLUDED.state_qts,
    state_date = EXCLUDED.state_date,
    state_seq = EXCLUDED.state_seq,
    resume_date = EXCLUDED.resume_date,
    secret_chat_resume_at = EXCLUDED.secret_chat_resume_at,
    secret_chat_resume_id = EXCLUDED.secret_chat_resume_id,
    secret_chat_acknowledged = EXCLUDED.secret_chat_acknowledged,
    secret_chat_issued = EXCLUDED.secret_chat_issued;

-- name: DeleteNotifySettingsDifferenceCursor :exec
DELETE FROM notify_settings_difference_cursors
WHERE auth_key_id = sqlc.arg(auth_key_id);

-- name: UpsertNotifySettings :exec
INSERT INTO user_notify_settings (
    owner_id, scope, peer_type, peer_id, show_previews, silent, mute_until, sound, changed_at
)
VALUES (
    sqlc.arg(owner_id), sqlc.arg(scope), sqlc.arg(peer_type), sqlc.arg(peer_id),
    sqlc.narg(show_previews), sqlc.narg(silent), sqlc.narg(mute_until), sqlc.narg(sound), sqlc.arg(changed_at)
)
ON CONFLICT (owner_id, scope, peer_type, peer_id) DO UPDATE
SET show_previews = EXCLUDED.show_previews,
    silent = EXCLUDED.silent,
    mute_until = EXCLUDED.mute_until,
    sound = EXCLUDED.sound,
    changed_at = EXCLUDED.changed_at;

-- name: NotifySettingsTimestamp :one
SELECT clock_timestamp()::timestamptz AS changed_at;

-- name: PruneNotifySettingsForOwner :exec
DELETE FROM user_notify_settings AS setting
WHERE setting.owner_id = sqlc.arg(owner_id)
  AND setting.scope = 1
  AND NOT (
      (setting.peer_type = 1 AND EXISTS (
          SELECT 1 FROM dialogs AS dialog
          WHERE dialog.owner_id = setting.owner_id
            AND dialog.peer_type = setting.peer_type
            AND dialog.peer_id = setting.peer_id
      ))
      OR (setting.peer_type = 2 AND EXISTS (
          SELECT 1 FROM chat_participants AS participant
          WHERE participant.chat_id = setting.peer_id
            AND participant.user_id = setting.owner_id
      ))
      OR (setting.peer_type = 3 AND EXISTS (
          SELECT 1 FROM channel_participants AS participant
          JOIN users AS viewer ON viewer.id = participant.user_id AND viewer.deleted_at IS NULL
          WHERE participant.channel_id = setting.peer_id
            AND participant.user_id = setting.owner_id
            AND (participant.banned_until IS NULL OR participant.banned_until <= now())
      ))
  );

-- name: CountActivePeerNotifySettings :one
SELECT count(*)
FROM user_notify_settings
WHERE owner_id = sqlc.arg(owner_id)
  AND scope = 1
  AND (show_previews IS NOT NULL OR silent IS NOT NULL OR mute_until IS NOT NULL OR sound IS NOT NULL);
