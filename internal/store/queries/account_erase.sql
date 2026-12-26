-- The queries EraseAccount runs, all in one transaction under the account's
-- owner lock.

-- name: HoldUserHandle :many
UPDATE usernames
SET owner_type = 'user_hold',
    hold_until = sqlc.arg(hold_until)::timestamptz
WHERE owner_type = 'user' AND owner_id = sqlc.arg(user_id)::bigint
RETURNING handle;

-- TombstoneUser is the write every admission conflicts with: it takes the row
-- lock that initial basic-chat membership shares.
-- name: TombstoneUser :execrows
UPDATE users
SET deleted_at = sqlc.arg(deleted_at)::timestamptz,
    phone = NULL, first_name = '', last_name = '', about = '', username = NULL
WHERE id = sqlc.arg(user_id)::bigint AND deleted_at IS NULL;

-- name: DeleteTemporaryAuthKeysForUser :exec
DELETE FROM temporary_auth_keys
WHERE permanent_auth_key_id IN (
    SELECT auth_keys.id FROM auth_keys
    WHERE auth_keys.user_id = sqlc.arg(user_id)::bigint
       OR auth_keys.pending_user_id = sqlc.arg(user_id)::bigint
);

-- name: DeleteSRPChallengesForUser :exec
DELETE FROM srp_challenges WHERE user_id = sqlc.arg(user_id)::bigint;

-- A discarded chat keeps its row, which the other party's copies reference and
-- its client learns of through getDifference. The key exchange material goes.
-- name: EraseSecretChatsForUser :exec
UPDATE secret_chats
SET state = 'discarded',
    date = CASE WHEN state = 'discarded' THEN date ELSE now() END,
    g_a_hash = NULL, g_a = NULL, g_a_or_b = NULL, key_fingerprint = NULL
WHERE admin_id = sqlc.arg(user_id)::bigint OR participant_id = sqlc.arg(user_id)::bigint;

-- name: DeleteEncryptedEventsForOwner :exec
DELETE FROM encrypted_events WHERE owner_id = sqlc.arg(owner_id)::bigint;

-- name: DeleteEncryptedSendAnswersForRecipient :exec
DELETE FROM encrypted_send_answers WHERE recipient_id = sqlc.arg(recipient_id)::bigint;

-- name: MessageLocalIDsForOwner :many
SELECT local_id FROM messages
WHERE owner_id = sqlc.arg(owner_id)::bigint
ORDER BY local_id;

-- A deleted row keeps its content, so copies deleted earlier are emptied too.
-- Ids, peers and dates stay for the rows and events that refer to them.
-- name: ScrubMessagesForOwner :exec
UPDATE messages
SET deleted = true, message = '', entities = NULL, fwd_post_author = NULL,
    file_id = 0, sticker_document_id = NULL,
    quote_text = NULL, quote_entities = NULL, quote_offset = NULL
WHERE owner_id = sqlc.arg(owner_id)::bigint;

-- name: DeleteDialogsForOwner :exec
DELETE FROM dialogs WHERE owner_id = sqlc.arg(owner_id)::bigint;

-- name: DeleteContactsForOwner :exec
DELETE FROM user_contacts WHERE owner_id = sqlc.arg(owner_id)::bigint;

-- name: DeleteBlocksForBlocker :exec
DELETE FROM blocked_users WHERE blocker_id = sqlc.arg(blocker_id)::bigint;

-- The per-viewer exceptions cascade with their rule.
-- name: DeletePrivacyRulesForOwner :exec
DELETE FROM user_privacy_rules WHERE owner_id = sqlc.arg(owner_id)::bigint;

-- Erase revokes every issued row, past its expiry or not.
-- name: RevokeErasedUserRegistrationInvites :exec
UPDATE registration_invites
SET state = 'revoked', revoked_at = clock_timestamp()
WHERE inviter_user_id = sqlc.arg(inviter_user_id)::bigint
  AND state = 'issued';

-- name: RevokeHandleRegistrationInvites :exec
UPDATE registration_invites
SET state = 'revoked', revoked_at = clock_timestamp()
WHERE handle = lower(sqlc.arg(handle))
  AND state = 'issued';
