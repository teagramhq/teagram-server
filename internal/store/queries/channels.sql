-- InsertChannel takes the id from the caller rather than from channels_id_seq.
-- A new channel's id is a random draw over a sparse range (newChannelID in
-- channels.go): a dense id set discloses, through its gaps, how many private
-- channels exist and where in creation order each one sits. A repeated draw
-- arrives here as a channels_pkey unique violation, which the caller answers by
-- redrawing — never by letting the sequence supply the id.
-- name: InsertChannel :one
INSERT INTO channels (id, title, about, creator_id, megagroup) VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: InsertChannelState :exec
INSERT INTO channel_state (channel_id) VALUES ($1);

-- name: InsertChannelParticipant :exec
INSERT INTO channel_participants (channel_id, user_id, role, join_pts, available_min_id)
VALUES ($1, $2, $3, $4, $5);

-- name: ChannelByID :one
SELECT * FROM channels WHERE id = $1;

-- ChannelsByIDs is used with ChannelMembersByUserChannelIDs and file hydration
-- inside one repeatable-read viewer snapshot.
-- name: ChannelsByIDs :many
SELECT * FROM channels WHERE id = ANY(sqlc.arg(ids)::bigint[]);

-- name: ChannelMembersByUserChannelIDs :many
SELECT * FROM channel_participants
WHERE user_id = sqlc.arg(user_id)::bigint
  AND channel_id = ANY(sqlc.arg(channel_ids)::bigint[])
  AND EXISTS (SELECT 1 FROM users WHERE users.id = channel_participants.user_id AND deleted_at IS NULL);

-- name: SetChannelTitle :one
UPDATE channels SET title = $2, version = version + 1 WHERE id = $1
RETURNING *;

-- SetChannelCurrentPhoto changes the selected avatar and channel version. The
-- caller holds channels then channel_state, and has checked the upload under
-- the terminal files-row lock before allocating the service-message identity.
-- name: SetChannelCurrentPhoto :one
UPDATE channels
SET current_photo_file_id = $2,
    current_photo_uploader_id = $3,
    version = version + 1
WHERE id = $1
RETURNING *;

-- name: SetChannelAbout :one
UPDATE channels SET about = $2, version = version + 1 WHERE id = $1
RETURNING *;

-- ChannelMegagroup reads only the channel kind needed for post authorization.
-- In particular, this check must not fetch slow-mode state before membership
-- and ban authorization has passed.
-- name: ChannelMegagroup :one
SELECT megagroup FROM channels WHERE id = $1;

-- ChannelPostDefaults reads the stored restrictions after post authorization
-- and random_id deduplication. Keep slowmode_seconds out of this projection so
-- a default-rights refusal takes precedence without observing slow-mode state.
-- name: ChannelPostDefaults :one
SELECT megagroup, default_banned_rights, signatures FROM channels WHERE id = $1;

-- SetChannelSignatures writes the broadcast setting after the caller's current
-- membership, role, channel kind and equality have been checked under LockChannel.
-- name: SetChannelSignatures :one
UPDATE channels
SET signatures = $2, version = version + 1
WHERE id = $1
RETURNING *;

-- SetChannelPreHistoryHidden writes the megagroup visibility setting after the
-- caller's current membership, role, channel kind and username have been
-- checked under LockChannel and channel_state.
-- name: SetChannelPreHistoryHidden :one
UPDATE channels
SET pre_history_hidden = $2, version = version + 1
WHERE id = $1
RETURNING *;

-- ClearChannelParticipantHistoryFloors makes all current members see the full
-- history after prehistory hiding is disabled or the group becomes public.
-- Callers hold the channel row and channel_state locks in that order.
-- name: ClearChannelParticipantHistoryFloors :execrows
UPDATE channel_participants
SET available_min_id = 0
WHERE channel_id = $1 AND available_min_id <> 0;

-- ChannelSlowModePostState is called only after membership, ban, post rights,
-- deduplication and default restrictions are decided. clock_timestamp() is
-- sampled after the caller took channel_state FOR UPDATE, so a transaction that
-- waited for another post cannot compare against a stale transaction start. The
-- durable marker survives leave/rejoin; the participant value remains as a
-- fallback for rows written by older binaries during a rolling deploy.
-- name: ChannelSlowModePostState :one
SELECT c.slowmode_seconds,
       GREATEST(cp.last_post_at, cpm.last_post_at)::timestamptz AS last_post_at,
       clock_timestamp()::timestamptz AS checked_at
FROM channels c
JOIN channel_participants cp ON cp.channel_id = c.id
LEFT JOIN channel_post_markers cpm
    ON cpm.channel_id = c.id AND cpm.user_id = cp.user_id
WHERE c.id = sqlc.arg(channel_id)::bigint
  AND cp.user_id = sqlc.arg(user_id)::bigint;

-- ChannelStateForUpdate takes the channel_state row lock that serialises
-- admission to one channel: the pts a joiner records and the participant count
-- the caps are decided on are both read under it. See the lock-order comment at
-- the top of channels.go.
-- name: ChannelStateForUpdate :one
SELECT * FROM channel_state WHERE channel_id = $1 FOR UPDATE;

-- LockChannel serialises rights mutations while allowing FK key-share checks on
-- channels to proceed. In particular, an invite can hold channel_state while a
-- concurrent post inserts its channel_messages row without forming a lock cycle.
-- The caller's and target's participant rows are read under this lock, so a
-- demotion cannot interleave with the promotion it revokes. See channels.go.
-- name: LockChannel :one
SELECT * FROM channels WHERE id = $1 FOR NO KEY UPDATE;

-- LockChannelInvites follows LockChannel and precedes LockChannelState during
-- deletion, matching JoinChannelByInvite's channel/invite/state order.
-- name: LockChannelInvites :many
SELECT hash FROM channel_invites
WHERE channel_id = $1
ORDER BY hash
FOR UPDATE;

-- name: ChannelParticipants :many
SELECT * FROM channel_participants WHERE channel_id = $1 ORDER BY user_id;

-- ChannelDeliverySnapshot binds the member authorization rows and the event
-- ceiling to one statement snapshot. Live delivery must not authorize from an
-- older member read and then include events committed after a later state read.
-- name: ChannelDeliverySnapshot :many
SELECT participant.*, state.pts
FROM channel_participants AS participant
JOIN channel_state AS state ON state.channel_id = participant.channel_id
JOIN users AS u ON u.id = participant.user_id AND u.deleted_at IS NULL
WHERE participant.channel_id = $1
ORDER BY participant.user_id;

-- ChannelDeliverySnapshotForUsers keeps the membership and event ceiling in
-- one statement snapshot while restricting work to accounts connected here.
-- Membership and live account state are authorization sources; the user IDs
-- bound work to accounts that can receive a live push on this replica.
-- name: ChannelDeliverySnapshotForUsers :many
SELECT participant.*, state.pts
FROM channel_participants AS participant
JOIN channel_state AS state ON state.channel_id = participant.channel_id
JOIN users AS u ON u.id = participant.user_id AND u.deleted_at IS NULL
WHERE participant.channel_id = sqlc.arg(channel_id)::bigint
  AND participant.user_id = ANY(sqlc.arg(user_ids)::bigint[])
ORDER BY participant.user_id;

-- A roster can still identify a deleted participant. Authority checks use
-- ChannelParticipantByUser, which must never return that participant.
-- name: ChannelParticipantForDisplay :one
SELECT * FROM channel_participants WHERE channel_id = $1 AND user_id = $2;

-- name: ChannelParticipantByUser :one
SELECT * FROM channel_participants
WHERE channel_id = $1 AND user_id = $2
  AND EXISTS (SELECT 1 FROM users WHERE users.id = channel_participants.user_id AND deleted_at IS NULL);

-- IsPublicChannelReader reports whether this account may read the channel
-- without having joined it.
-- name: IsPublicChannelReader :one
SELECT EXISTS (
    SELECT 1 FROM channel_public_readers
    WHERE channel_id = sqlc.arg(channel_id)::bigint AND user_id = sqlc.arg(user_id)::bigint
)::boolean AS may_read;

-- PublicChannelForReader opens a non-member read: no row means the account may
-- not read the channel. The pts and participant count come with that decision.
-- name: PublicChannelForReader :one
SELECT state.pts, counts.participant_count
FROM channel_public_readers reader
JOIN channel_state state ON state.channel_id = reader.channel_id
JOIN channel_participant_counts counts ON counts.channel_id = reader.channel_id
WHERE reader.channel_id = sqlc.arg(channel_id)::bigint AND reader.user_id = sqlc.arg(user_id)::bigint;

-- ChannelParticipantForForward linearizes channel-source authorization against
-- bans, leaves, and role changes before any source post or file is locked.
-- name: ChannelParticipantForForward :one
SELECT * FROM channel_participants
WHERE channel_id = $1 AND user_id = $2
  AND (banned_until IS NULL OR banned_until <= now())
  AND EXISTS (SELECT 1 FROM users WHERE users.id = channel_participants.user_id AND deleted_at IS NULL)
FOR SHARE;

-- ChannelParticipantForDelete linearizes takedown authorization against a
-- concurrent ban, leave, or role change after the caller holds channel_state.
-- name: ChannelParticipantForDelete :one
SELECT * FROM channel_participants
WHERE channel_id = $1 AND user_id = $2
  AND (banned_until IS NULL OR banned_until <= now())
  AND EXISTS (SELECT 1 FROM users WHERE users.id = channel_participants.user_id AND deleted_at IS NULL)
FOR SHARE;

-- ChannelPollParticipantForUpdate serializes poll authorization with a ban,
-- leave, or role change before a channel poll is mutated.
-- name: ChannelPollParticipantForUpdate :one
SELECT * FROM channel_participants
WHERE channel_id = $1 AND user_id = $2
  AND EXISTS (SELECT 1 FROM users WHERE users.id = channel_participants.user_id AND deleted_at IS NULL)
FOR UPDATE;

-- InsertChannelReadStateForNewMember starts a membership at the committed
-- channel top captured while the caller holds channel_state FOR UPDATE. A
-- repeated admission never rewrites an existing marker.
-- name: InsertChannelReadStateForNewMember :exec
INSERT INTO channel_read_state (channel_id, user_id, read_max_id)
VALUES (sqlc.arg(channel_id)::bigint, sqlc.arg(user_id)::bigint,
        GREATEST(sqlc.arg(top_id)::bigint, 0))
ON CONFLICT (channel_id, user_id) DO NOTHING;

-- AdvanceChannelReadState changes only a strictly higher marker. Lower and
-- repeated positions are no-ops, and the store clamps max_id under the same
-- channel_state lock used by post allocation.
-- name: AdvanceChannelReadState :exec
INSERT INTO channel_read_state (channel_id, user_id, read_max_id)
VALUES (sqlc.arg(channel_id)::bigint, sqlc.arg(user_id)::bigint,
        GREATEST(sqlc.arg(read_max_id)::bigint, 0))
ON CONFLICT (channel_id, user_id) DO UPDATE
SET read_max_id = EXCLUDED.read_max_id
WHERE channel_read_state.read_max_id < EXCLUDED.read_max_id;

-- ChannelReadStateForViewer returns only the entitled member's read state and
-- exact unread count from the bounded summary suffix lookup.
-- name: ChannelReadStateForViewer :one
SELECT GREATEST(COALESCE(read_state.read_max_id, 0), participant.available_min_id)::bigint AS read_max_id,
       LEAST(GREATEST(unread.total_live - unread.author_live, 0), 1000)::int AS unread_count,
       unread.entitled::boolean AS summary_entitled,
       unread.status_exists::boolean AS summary_status_exists,
       unread.summary_version::smallint,
       unread.summary_ready::boolean,
       unread.total_live::bigint AS summary_total_live,
       unread.author_live::bigint AS summary_author_live
FROM channel_participants participant
LEFT JOIN channel_read_state read_state
  ON read_state.channel_id = participant.channel_id
 AND read_state.user_id = participant.user_id
CROSS JOIN LATERAL channel_post_unread_suffix_counts(
    participant.channel_id,
    participant.user_id,
    GREATEST(COALESCE(read_state.read_max_id, 0), participant.available_min_id)
) AS unread(entitled, status_exists, summary_version, summary_ready, total_live, author_live)
WHERE participant.channel_id = sqlc.arg(channel_id)::bigint
  AND participant.user_id = sqlc.arg(user_id)::bigint
  AND (participant.banned_until IS NULL OR participant.banned_until <= now());

-- Participant list reads run in one repeatable-read transaction with the
-- viewer's membership check. The handler chooses only filters it can serve;
-- both the count and page use the same filter so offsets cannot disclose rows
-- outside the selected set.
-- name: ChannelParticipantsPageCount :one
SELECT count(*)::bigint
FROM channel_participants cp
JOIN users u ON u.id = cp.user_id
LEFT JOIN usernames un ON un.owner_type = 'user' AND un.owner_id = cp.user_id
WHERE cp.channel_id = sqlc.arg(channel_id)::bigint
  AND (
      (sqlc.arg(filter)::int = 0 AND (cp.banned_until IS NULL OR cp.banned_until <= now()))
      OR (
          sqlc.arg(filter)::int = 1
          AND u.deleted_at IS NULL
          AND cp.role >= 1
          AND (cp.banned_until IS NULL OR cp.banned_until <= now())
      )
      OR (sqlc.arg(filter)::int IN (2, 3) AND cp.banned_until > now())
      OR (sqlc.arg(filter)::int = 4 AND u.deleted_at IS NULL AND (cp.banned_until IS NULL OR cp.banned_until <= now())
          AND (u.name_tsv @@ plainto_tsquery('simple', sqlc.arg(query)::text)
               OR strpos(lower(COALESCE(un.handle, '')), lower(sqlc.arg(query)::text)) > 0))
      OR (sqlc.arg(filter)::int = 5 AND (cp.banned_until IS NULL OR cp.banned_until <= now())
          AND EXISTS (
              SELECT 1 FROM user_contacts uc
              WHERE uc.owner_id = sqlc.arg(viewer_id)::bigint
                AND uc.contact_id = cp.user_id
          ))
  )
  AND (sqlc.arg(filter)::int NOT IN (2, 3) OR sqlc.arg(query)::text = ''
       OR (u.deleted_at IS NULL
           AND (u.name_tsv @@ plainto_tsquery('simple', sqlc.arg(query)::text)
                OR strpos(lower(COALESCE(un.handle, '')), lower(sqlc.arg(query)::text)) > 0)));

-- Recent participant responses report the exact stored channel row count.
-- Unlike the filtered count below, this is constant-cost as a channel grows.
-- name: ChannelParticipantStoredCount :one
SELECT participant_count
FROM channel_participant_counts
WHERE channel_id = $1;

-- Recent rows need no user profile data. Keep this page on the membership
-- index instead of scanning unrelated users for the user-id ordering.
-- name: ChannelParticipantsRecentPage :many
SELECT * FROM channel_participants
WHERE channel_id = sqlc.arg(channel_id)::bigint
  AND (banned_until IS NULL OR banned_until <= now())
ORDER BY user_id
LIMIT sqlc.arg(page_limit)::int OFFSET sqlc.arg(page_offset)::int;

-- name: ChannelParticipantsPage :many
SELECT cp.*
FROM channel_participants cp
JOIN users u ON u.id = cp.user_id
LEFT JOIN usernames un ON un.owner_type = 'user' AND un.owner_id = cp.user_id
WHERE cp.channel_id = sqlc.arg(channel_id)::bigint
  AND (
      (sqlc.arg(filter)::int = 0 AND (cp.banned_until IS NULL OR cp.banned_until <= now()))
      OR (
          sqlc.arg(filter)::int = 1
          AND u.deleted_at IS NULL
          AND cp.role >= 1
          AND (cp.banned_until IS NULL OR cp.banned_until <= now())
      )
      OR (sqlc.arg(filter)::int IN (2, 3) AND cp.banned_until > now())
      OR (sqlc.arg(filter)::int = 4 AND u.deleted_at IS NULL AND (cp.banned_until IS NULL OR cp.banned_until <= now())
          AND (u.name_tsv @@ plainto_tsquery('simple', sqlc.arg(query)::text)
               OR strpos(lower(COALESCE(un.handle, '')), lower(sqlc.arg(query)::text)) > 0))
      OR (sqlc.arg(filter)::int = 5 AND (cp.banned_until IS NULL OR cp.banned_until <= now())
          AND EXISTS (
              SELECT 1 FROM user_contacts uc
              WHERE uc.owner_id = sqlc.arg(viewer_id)::bigint
                AND uc.contact_id = cp.user_id
          ))
  )
  AND (sqlc.arg(filter)::int NOT IN (2, 3) OR sqlc.arg(query)::text = ''
       OR (u.deleted_at IS NULL
           AND (u.name_tsv @@ plainto_tsquery('simple', sqlc.arg(query)::text)
                OR strpos(lower(COALESCE(un.handle, '')), lower(sqlc.arg(query)::text)) > 0)))
ORDER BY cp.user_id
LIMIT sqlc.arg(page_limit)::int OFFSET sqlc.arg(page_offset)::int;

-- ChannelFullInfoStats is read in the same repeatable-read transaction as the
-- channel and viewer membership. The public participant count keeps the
-- existing row-count meaning used by the public channel renderer; administrative
-- counts include only current admins and bans.
-- name: ChannelFullInfoStats :one
SELECT
    count(*)::bigint AS participants_count,
    count(*) FILTER (WHERE role >= 1 AND (banned_until IS NULL OR banned_until <= now())
                     AND EXISTS (
                         SELECT 1 FROM users WHERE users.id = channel_participants.user_id AND deleted_at IS NULL
                     )
                     )::bigint AS admins_count,
    count(*) FILTER (WHERE banned_until > now())::bigint AS banned_count
FROM channel_participants
WHERE channel_id = $1;

-- ChannelActiveInviteByChannel returns one existing active invite for a full
-- info response. It is read-only; getFullChannel never creates or rotates one.
-- name: ChannelActiveInviteByChannel :one
SELECT * FROM channel_invites
WHERE channel_id = $1 AND revoked_at IS NULL
ORDER BY date DESC, hash DESC
LIMIT 1;

-- ChannelParticipantsForViewer answers "which of these channels is this caller
-- in" in one query, for a caller-supplied set bounded by a page. It returns the
-- whole participant row rather than a boolean so the ban stays ChannelMember's
-- decision: this feeds a rendering choice, not a row set that a LIMIT then cuts,
-- so there is no reason to spell the predicate a second time here.
-- name: ChannelParticipantsForViewer :many
SELECT * FROM channel_participants
WHERE user_id = sqlc.arg(viewer_id)::bigint
  AND channel_id = ANY(sqlc.arg(channel_ids)::bigint[])
  AND EXISTS (SELECT 1 FROM users WHERE users.id = channel_participants.user_id AND deleted_at IS NULL);

-- name: IsChannelMember :one
SELECT EXISTS(SELECT 1 FROM channel_participants WHERE channel_id = $1 AND user_id = $2);

-- name: CountChannelParticipants :one
SELECT count(*) FROM channel_participants WHERE channel_id = $1;

-- A deleted creator retains a roster row but frees a seat just like a
-- creator who left. Only subtract a creator row that is still present.
-- name: CountChannelSeats :one
SELECT (cc.participant_count - CASE WHEN cp.role = 2 AND u.deleted_at IS NOT NULL THEN 1 ELSE 0 END)::bigint AS seats
FROM channel_participant_counts cc
JOIN channels c ON c.id = cc.channel_id
LEFT JOIN channel_participants cp ON cp.channel_id = c.id AND cp.user_id = c.creator_id
LEFT JOIN users u ON u.id = cp.user_id
WHERE cc.channel_id = $1;

-- CountChannelsForUser backs the per-account cap. It counts memberships, so a
-- channel the account was removed from stops counting against it.
-- name: CountChannelsForUser :one
SELECT count(*) FROM channel_participants WHERE user_id = $1;

-- InsertChannelParticipantIfAbsent reports 0 rows when the user already holds a
-- row, which is what makes a repeated join a no-op instead of an error — and in
-- particular never lowers an existing join_pts or history floor or clears an
-- existing ban.
-- name: InsertChannelParticipantIfAbsent :execrows
INSERT INTO channel_participants (channel_id, user_id, role, join_pts, available_min_id)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (channel_id, user_id) DO NOTHING;

-- UpdateChannelParticipantRole and UpdateChannelParticipantBan only ever update:
-- neither may create a participant row, so 0 rows affected means the target is
-- not a member and the caller rejects.
-- name: UpdateChannelParticipantRole :execrows
UPDATE channel_participants
SET role = $3, admin_change_info = $4
WHERE channel_id = $1 AND user_id = $2;

-- banned_until takes SQL NULL to unban and 'infinity' for a permanent ban, so
-- the parameter is a pgtype.Timestamptz — the same type the column decodes into.
-- name: UpdateChannelParticipantBan :execrows
UPDATE channel_participants SET banned_until = $3 WHERE channel_id = $1 AND user_id = $2;

-- Posts already hold channel_state FOR UPDATE. Update both the membership-scoped
-- compatibility value and the durable marker from one database timestamp.
-- name: UpdateChannelPostMarker :execrows
WITH updated_participant AS (
    UPDATE channel_participants AS participant
    SET last_post_at = clock_timestamp()
    WHERE participant.channel_id = $1 AND participant.user_id = $2
    RETURNING participant.channel_id, participant.user_id, participant.last_post_at
)
INSERT INTO channel_post_markers (channel_id, user_id, last_post_at)
SELECT updated_participant.channel_id, updated_participant.user_id, updated_participant.last_post_at
FROM updated_participant
ON CONFLICT (channel_id, user_id) DO UPDATE
SET last_post_at = EXCLUDED.last_post_at;

-- name: DeleteChannelParticipant :execrows
DELETE FROM channel_participants WHERE channel_id = $1 AND user_id = $2;

-- name: DeleteAllChannelParticipants :execrows
DELETE FROM channel_participants WHERE channel_id = $1;

-- name: RevokeAllChannelInvites :execrows
UPDATE channel_invites
SET revoked_at = COALESCE(revoked_at, clock_timestamp())
WHERE channel_id = $1;

-- name: MarkChannelDeleted :execrows
UPDATE channels
SET deleted_at = clock_timestamp(), username = NULL, publicly_discoverable = false,
    current_photo_file_id = NULL, current_photo_uploader_id = NULL
WHERE id = $1 AND deleted_at IS NULL;

-- name: InsertChannelDeletionJob :exec
INSERT INTO channel_deletion_jobs (channel_id) VALUES ($1)
ON CONFLICT (channel_id) DO NOTHING;

-- name: DeleteChannelDialogs :execrows
DELETE FROM dialogs WHERE peer_type = 3 AND peer_id = $1;

-- name: DeleteChannelPins :execrows
DELETE FROM user_dialog_pins WHERE peer_type = 3 AND peer_id = $1;

-- name: DeleteChannelUnreadMarks :execrows
DELETE FROM user_dialog_unread_marks WHERE peer_type = 3 AND peer_id = $1;

-- name: DeleteChannelFilterPeers :execrows
DELETE FROM user_dialog_filter_peers WHERE peer_type = 3 AND peer_id = $1;

-- NextChannelDeletionJob locks one durable tombstoning cursor. SKIP LOCKED
-- lets multiple replicas drain separate channels without duplicating work.
-- name: NextChannelDeletionJob :one
SELECT job.channel_id, job.post_cursor
FROM channel_deletion_jobs AS job
JOIN channels AS channel ON channel.id = job.channel_id
WHERE channel.deleted_at IS NOT NULL AND job.posts_tombstoned_at IS NULL
ORDER BY job.channel_id
LIMIT 1
FOR UPDATE OF job SKIP LOCKED;

-- name: ChannelPostsForTombstone :many
SELECT local_id
FROM channel_messages
WHERE channel_id = sqlc.arg(channel_id)::bigint
  AND local_id > sqlc.arg(post_cursor)::bigint
ORDER BY local_id
LIMIT sqlc.arg(lim)::int
FOR UPDATE;

-- name: TombstoneDeletedChannelPosts :execrows
UPDATE channel_messages
SET deleted = true
WHERE channel_id = sqlc.arg(channel_id)::bigint
  AND local_id = ANY(sqlc.arg(local_ids)::bigint[])
  AND deleted = false;

-- name: AdvanceChannelDeletionCursor :execrows
UPDATE channel_deletion_jobs
SET post_cursor = sqlc.arg(post_cursor)::bigint
WHERE channel_id = sqlc.arg(channel_id)::bigint
  AND posts_tombstoned_at IS NULL;

-- name: CompleteChannelDeletionPosts :execrows
UPDATE channel_deletion_jobs
SET posts_tombstoned_at = clock_timestamp()
WHERE channel_id = sqlc.arg(channel_id)::bigint
  AND posts_tombstoned_at IS NULL;

-- name: InsertChannelInvite :exec
INSERT INTO channel_invites (hash, channel_id, creator_id) VALUES ($1, $2, $3);

-- ChannelInviteByHash is the ONLY way into a channel. It is keyed on the hash
-- alone and takes no channel id, so a channel id is not an admission input. An
-- unknown hash and an unusable one are one rejection upstream — see
-- JoinChannelByInvite. Revoked invites are excluded: a revoked hash must refuse
-- admission the same way an unknown one does.
-- name: ChannelInviteByHash :one
SELECT * FROM channel_invites WHERE hash = $1 AND revoked_at IS NULL;

-- ChannelInviteByHashForUpdate is used after JoinChannelByInvite locks the
-- channel row, keeping admission and deletion in the same lock order. The row
-- lock serialises admission against revocation; ChannelByInvite uses the
-- unlocked ChannelInviteByHash for preview.
-- name: ChannelInviteByHashForUpdate :one
SELECT * FROM channel_invites WHERE hash = $1 AND revoked_at IS NULL FOR UPDATE;

-- name: RevokeChannelInvite :execrows
UPDATE channel_invites SET revoked_at = COALESCE(revoked_at, now()) WHERE hash = $1 AND channel_id = $2;

-- name: ChannelsForUser :many
SELECT c.* FROM channels c
JOIN channel_participants p ON p.channel_id = c.id
WHERE p.user_id = $1 AND c.deleted_at IS NULL
ORDER BY c.id;

-- AdminedPublicChannels is scoped to the caller's own current admin rows. The
-- usernames row is the authority for publicness and for the handle we return;
-- channels.username is only a denormalized copy.
-- name: AdminedPublicChannels :many
SELECT c.id, c.title, c.about, c.creator_id, c.megagroup, c.version, c.date,
       c.pinned_message_id, c.signatures, un.handle, p.role, p.admin_change_info
FROM channel_participants p
JOIN channels c ON c.id = p.channel_id
JOIN users u ON u.id = p.user_id AND u.deleted_at IS NULL
JOIN usernames un ON un.owner_type = 'channel' AND un.owner_id = c.id
WHERE p.user_id = $1
  AND p.role >= 1
  AND (p.banned_until IS NULL OR p.banned_until <= now())
ORDER BY c.id;

-- SetChannelPinnedMessage sets or clears the pinned message id on a channel.
-- The pinned_message_id is the local_id of the pinned channel post. NULL clears
-- the pin.
-- name: SetChannelPinnedMessage :one
UPDATE channels SET pinned_message_id = $2, version = version + 1 WHERE id = $1 RETURNING *;

-- GetChannelPinnedMessage reads the current pinned message id for a channel.
-- name: GetChannelPinnedMessage :one
SELECT pinned_message_id FROM channels WHERE id = $1;

-- ChannelPinnedMessageForViewer only returns an active pin when it is above
-- the viewer's history floor. The participant row supplies membership, ban
-- state and floor in the same statement as the pin decision.
-- name: ChannelPinnedMessageForViewer :one
SELECT c.pinned_message_id
FROM channels c
LEFT JOIN channel_participants participant
  ON participant.channel_id = c.id
 AND participant.user_id = sqlc.arg(owner_id)::bigint
JOIN channel_messages cm
  ON cm.channel_id = c.id
 AND cm.local_id = c.pinned_message_id
 AND cm.deleted = false
 AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
 AND cm.action_type = 0
WHERE c.id = sqlc.arg(channel_id)::bigint
  AND c.pinned_message_id IS NOT NULL
  AND (
      participant.user_id IS NULL
      OR (
          (participant.banned_until IS NULL OR participant.banned_until <= now())
          AND c.pinned_message_id > participant.available_min_id
      )
  );

-- ChannelDialogsForUser returns every unbanned channel the user belongs to,
-- including empty or fully floored channels, alongside the member row, channel
-- pts, and newest visible post (the dialog's top message). Empty channels have
-- top_local_id 0 and still produce a dialog. LEFT JOIN ensures they count toward
-- the bounded 500-channel account cap.
-- COALESCE guards against NULL from the lateral join; local_id >= 1 so 0 is
-- a safe sentinel for "no row".
-- name: ChannelDialogsForUser :many
SELECT
    c.id AS channel_id,
    c.title,
    c.about,
    c.creator_id,
    c.megagroup,
    c.signatures,
    c.version,
    c.username,
    c.default_banned_rights,
    c.ttl_period AS channel_ttl_period,
    c.date AS channel_date,
    p.role AS member_role,
    p.admin_change_info AS member_admin_change_info,
    p.banned_until AS member_banned_until,
    p.join_pts AS member_join_pts,
    GREATEST(COALESCE(read_state.read_max_id, 0), p.available_min_id)::bigint AS read_inbox_max_id,
    unread.unread_count,
    unread.entitled AS summary_entitled,
    unread.status_exists AS summary_status_exists,
    unread.summary_version,
    unread.summary_ready,
    unread.total_live AS summary_total_live,
    unread.author_live AS summary_author_live,
    cs.pts,
    cs.next_local_id,
    cs.date AS state_date,
    COALESCE(top.local_id, 0)  AS top_local_id,
    COALESCE(top.from_id, 0)   AS top_from_id,
    top.date                   AS top_date,
    COALESCE(top.message, '')  AS top_message,
    top.edit_date              AS top_edit_date,
    COALESCE(top.deleted, false) AS top_deleted,
    COALESCE(top.random_id, 0) AS top_random_id,
    top.grouped_id AS top_grouped_id,
    top.file_id                AS top_file_id,
    top.sticker_document_id    AS top_sticker_document_id,
    top.reply_to_msg_id        AS top_reply_to_msg_id,
    COALESCE(top.action_type, 0)::smallint AS top_action_type,
    COALESCE(top.ttl_period, 0)::integer AS top_ttl_period,
    top.post_author AS top_post_author,
    top.entities AS top_entities,
    top.quote_text AS top_quote_text,
    top.quote_entities AS top_quote_entities,
    top.quote_offset AS top_quote_offset,
    top.fwd_from_id AS top_fwd_from_id,
    top.fwd_date AS top_fwd_date,
    top.fwd_channel_id AS top_fwd_channel_id,
    top.fwd_channel_post AS top_fwd_channel_post,
    top.fwd_post_author AS top_fwd_post_author,
    EXISTS (
        SELECT 1 FROM user_dialog_pins pin
        WHERE pin.owner_id = p.user_id AND pin.peer_type = 3
          AND pin.peer_id = c.id AND pin.position IS NOT NULL
    ) AS pinned
FROM channels c
JOIN channel_participants p ON p.channel_id = c.id
JOIN users u ON u.id = p.user_id AND u.deleted_at IS NULL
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
    SELECT cm.channel_id, cm.local_id, cm.from_id, cm.date, cm.message, cm.edit_date,
           cm.deleted, cm.random_id, cm.grouped_id, cm.file_id, cm.sticker_document_id,
           cm.reply_to_msg_id, cm.action_type,
           cm.ttl_period, cm.post_author, cm.entities, cm.quote_text, cm.quote_entities, cm.quote_offset,
       cm.fwd_from_id, cm.fwd_date, cm.fwd_channel_id, cm.fwd_channel_post, cm.fwd_post_author
    FROM channel_messages cm
    WHERE cm.channel_id = c.id AND cm.deleted = false
      AND cm.local_id > p.available_min_id
      AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
    ORDER BY cm.local_id DESC
    LIMIT 1
) top ON true
WHERE p.user_id = $1
  AND c.deleted_at IS NULL
  AND (p.banned_until IS NULL OR p.banned_until <= now())
  AND (NOT sqlc.arg(exclude_pinned)::boolean OR NOT EXISTS (
        SELECT 1 FROM user_dialog_pins pin
        WHERE pin.owner_id = p.user_id AND pin.peer_type = 3
          AND pin.peer_id = c.id AND pin.position IS NOT NULL
  ))
ORDER BY c.id;

-- SetChannelDefaultBannedRights writes defaults after the caller's current
-- membership, role, channel kind and equality have been checked under LockChannel.
-- name: SetChannelDefaultBannedRights :one
UPDATE channels
SET default_banned_rights = $2, version = version + 1
WHERE id = $1
RETURNING *;

-- SetChannelSlowMode writes the megagroup interval after current admin authority
-- and equality have been checked under LockChannel.
-- name: SetChannelSlowMode :one
UPDATE channels
SET slowmode_seconds = $2
WHERE id = $1
RETURNING *;

-- SetChannelUsername writes the denormalized handle copy and, with it,
-- recomputes publicly_discoverable from the usernames table.
--
-- The two live in one statement because there is one moment at which both are
-- true: every writer of a channel handle — SetChannelUsername and
-- ClaimChannelUsername, claim path and release path alike — mutates the
-- usernames row and then calls this, inside the transaction that does both. A
-- marker maintained at each of those call sites instead would be four places to
-- keep in step; here there is one, and it reads the authoritative table rather
-- than the argument, so it is a recomputation and not a second copy of the same
-- assertion.
--
-- A future writer that changes usernames without coming through here leaves the
-- marker stale, and that is survivable by construction rather than by luck:
-- publicly_discoverable decides cost only, the pre-LIMIT JOIN usernames in
-- SearchPublicChannels decides disclosure, and a stale marker in the permissive
-- direction costs a wasted candidate row that the join drops. See the migration
-- header for the full asymmetry.
-- name: SetChannelUsername :execrows
UPDATE channels c
SET username = sqlc.arg(username),
    publicly_discoverable = EXISTS (
        SELECT 1 FROM usernames un
        WHERE un.owner_type = 'channel' AND un.owner_id = c.id
    )
WHERE c.id = sqlc.arg(id) AND c.deleted_at IS NULL;

-- name: HoldChannelUsername :one
UPDATE usernames
SET owner_type = 'channel_hold',
    hold_creator_id = sqlc.arg(creator_id)::bigint,
    hold_until = clock_timestamp() + interval '2160 hours'
WHERE owner_type = 'channel' AND owner_id = sqlc.arg(channel_id)::bigint
RETURNING handle;

-- SearchPublicChannels finds the channels any account may discover by title or
-- by handle: exactly those owning a row in usernames.
--
-- The publicness predicate lives in the WHERE and therefore runs before LIMIT.
-- That position is the whole security property. A private channel matching the
-- tsquery must never occupy a row inside LIMIT that is then dropped in Go: the
-- caller reads the shortfall in the returned row count as "a private channel
-- matching my query exists", and probing LIMIT positions turns titles into an
-- enumeration oracle over channels that are supposed to be invisible.
--
-- The query takes no viewer, deliberately. Results is public discovery and is
-- identical for every caller, so nothing in it can vary with the caller's own
-- membership or ban state and be read back as information.
--
-- Publicness is decided by the usernames row rather than the denormalized
-- channels.username column. The two are written in one transaction today
-- (ClaimChannelUsername), but only the usernames row is authoritative, and a
-- future writer that releases a handle without clearing the copy must not leave
-- the channel discoverable. The handle returned to the caller comes from the
-- same row for the same reason: the username shown is the one that admitted the
-- channel to this result, never the copy.
--
-- publicly_discoverable in the title disjunct is not a second publicness test
-- and must never be read as one. The join above stays the only thing deciding
-- what this query returns; the marker decides what it costs. It is there so the
-- candidate set holds public channels only: a private title matching the token
-- was previously scanned, probed against usernames and discarded, so the time
-- an empty answer took counted the private channels sharing a guessed word.
-- With the marker in the predicate the partial index over public titles is the
-- only index that can answer it, so the cost of this arm tracks the public
-- matches — which the response discloses anyway — and nothing else.
--
-- The match is a union of two single-relation subqueries rather than one OR
-- spanning channels and usernames, and that shape is load-bearing rather than
-- stylistic. An OR across two relations cannot be answered from either index:
-- the planner scans every channel, joins every channel handle, and evaluates
-- the disjunction as a join filter, so a query matching nothing costs the whole
-- table (162.8 ms at 200k channels, against 1.99 ms here) and an authenticated
-- account picks that worst case for free by sending a nonsense token. Each
-- disjunct here restricts on its own relation, so the title arm is a bitmap
-- scan of channels_public_title_tsv_idx and the handle arm a lookup on the
-- usernames primary key.
-- name: SearchPublicChannels :many
SELECT c.id, c.title, c.about, c.creator_id, c.megagroup, c.version, c.date,
       c.pinned_message_id, c.signatures, un.handle,
       (SELECT count(*) FROM channel_participants cp WHERE cp.channel_id = c.id) AS participants_count
FROM channels c
JOIN usernames un ON un.owner_type = 'channel' AND un.owner_id = c.id
WHERE c.deleted_at IS NULL
  AND c.id IN (
    SELECT tc.id FROM channels tc
    WHERE tc.deleted_at IS NULL
      AND tc.publicly_discoverable
      AND tc.title_tsv @@ plainto_tsquery('simple', sqlc.arg(query))
    UNION
    SELECT hu.owner_id FROM usernames hu WHERE hu.owner_type = 'channel' AND hu.handle = sqlc.arg(handle)
)
ORDER BY c.id
LIMIT sqlc.arg(lim)::int;

-- SearchMemberChannels finds the channels the caller belongs to by title or by
-- handle, public and private alike. Membership is the join, so a channel the
-- caller never joined can never appear here whatever its title.
--
-- The ban predicate is written here rather than left to ChannelMember.Banned
-- for the reason FileForDownload records: it decides the row set that LIMIT
-- then cuts, so a retained participant row of a banned member would otherwise
-- displace a channel the caller may actually see. It must stay spelled the same
-- way as Banned — NULL is not banned, "may act" is banned_until IS NULL OR
-- banned_until <= now().
--
-- The match is the same union of single-relation subqueries SearchPublicChannels
-- uses, for the same planner reason, but the title disjunct here is scoped by
-- channel_ids instead of by publicness. This arm cannot take the publicness
-- marker — a member has to be able to find their own private channel by title,
-- which is the whole point of the arm — so the bound it gets instead is the
-- caller's own membership, spelled inside the statement.
--
-- channel_ids is a scope, never the authorization, exactly as in
-- SearchGlobalPage: it carries the caller's own unbanned channel ids, read
-- separately off the index on channel_participants (user_id), and the join to
-- channel_participants above is what decides who may see what. A stale or wrong
-- id list can only narrow this arm, never widen it past the membership the join
-- re-checks in the same statement.
--
-- It is written as an explicit id set rather than left to the planner because
-- the bound has to be structural. Without it the candidate set is every channel
-- whose title matches, private ones included, filtered down to the caller's
-- afterwards — so the cost of an empty answer counts the private channels
-- sharing the token, which is the oracle M16 closed. A plan that avoids that by
-- preference rather than by construction is one statistics change away from
-- returning to it, and "index-driven" does not rule it out: a bitmap scan of a
-- whole-table title index followed by a membership filter is index-driven and
-- is precisely the leaking shape. With the id set in the predicate, and no
-- index over every title left to scan, the plan is a primary-key scan over at
-- most the per-account channel cap (channels.go, defaultMaxChannelsPerUser),
-- whatever the corpus behind it looks like.
--
-- The handle disjunct stays unscoped, and needs no scope: it is a primary-key
-- lookup on usernames yielding at most one row, so it costs the same whatever
-- the corpus holds, and a private channel has no row there to find. A channel
-- it names that the caller does not belong to is dropped by the join above.
--
-- No participant count here, unlike the public arm: a member is rendered by
-- channelToTL, which carries no participants_count field, so counting would be
-- a per-row aggregate over channel_participants whose result is discarded.
-- name: SearchMemberChannels :many
SELECT c.id, c.title, c.about, c.creator_id, c.megagroup, c.version, c.date,
       c.pinned_message_id, c.signatures, un.handle, p.role, p.admin_change_info
FROM channels c
JOIN channel_participants p ON p.channel_id = c.id AND p.user_id = sqlc.arg(viewer_id)::bigint
JOIN users u ON u.id = p.user_id AND u.deleted_at IS NULL
LEFT JOIN usernames un ON un.owner_type = 'channel' AND un.owner_id = c.id
WHERE c.id IN (
    SELECT tc.id FROM channels tc
    WHERE tc.id = ANY(sqlc.arg(channel_ids)::bigint[])
      AND tc.deleted_at IS NULL
      AND tc.title_tsv @@ plainto_tsquery('simple', sqlc.arg(query))
    UNION
    SELECT hu.owner_id FROM usernames hu WHERE hu.owner_type = 'channel' AND hu.handle = sqlc.arg(handle)
)
  AND c.deleted_at IS NULL
  AND (p.banned_until IS NULL OR p.banned_until <= now())
ORDER BY c.id
LIMIT sqlc.arg(lim)::int;
