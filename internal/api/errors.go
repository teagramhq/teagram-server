// Package api implements the MTProto RPC method handlers.
package api

import (
	"errors"
	"fmt"

	"github.com/gotd/td/tgerr"

	"github.com/teagramhq/teagram-server/internal/store"
)

func rpcErr(code int, msg string) *tgerr.Error {
	return tgerr.New(code, msg)
}

// FloodWaitError returns a 420 error with a dynamic FLOOD_WAIT_<n> message,
// where n is the number of seconds the client must wait (minimum 1).
func FloodWaitError(seconds int) *tgerr.Error {
	if seconds < 1 {
		seconds = 1
	}
	return rpcErr(420, fmt.Sprintf("FLOOD_WAIT_%d", seconds))
}

func storeReadRPCError(err error) error {
	if errors.Is(err, store.ErrUserStatusSnapshotRetry) {
		return FloodWaitError(1)
	}
	return errInternal
}

var (
	// errInputRequestInvalid rejects a request that cannot be handled as sent.
	errInputRequestInvalid = rpcErr(400, "INPUT_REQUEST_INVALID")
	errUploadsDisabled     = rpcErr(400, "UPLOADS_DISABLED")
	// User invite errors are stable custom RPC errors documented with the
	// teagram.* methods in docs/clients.md.
	errUserInviteRegistrationClosed = rpcErr(400, "USER_INVITE_REGISTRATION_CLOSED")
	errUserInvitesDisabled          = rpcErr(400, "USER_INVITES_DISABLED")
	errUserInviteWeeklyLimitReached = rpcErr(400, "USER_INVITE_WEEKLY_LIMIT_REACHED")
	// errAboutTooLong rejects a profile biography the server cannot store.
	errAboutTooLong         = rpcErr(400, "ABOUT_TOO_LONG")
	errProfilePhotosTooMuch = rpcErr(400, "PHOTOS_TOO_MUCH")
	errPhoneInvalid         = rpcErr(400, "PHONE_NUMBER_INVALID")
	errCodeInvalid          = rpcErr(400, "PHONE_CODE_INVALID")
	errCodeExpired          = rpcErr(400, "PHONE_CODE_EXPIRED")
	errBotAccount           = rpcErr(400, "BOT_ACCOUNT")
	errBotGroupsBlocked     = rpcErr(400, "BOT_GROUPS_BLOCKED")
	errInternal             = rpcErr(500, "INTERNAL")
	errMethodNotImpl        = rpcErr(400, "INPUT_METHOD_INVALID")
	errLangPackInvalid      = rpcErr(400, "LANG_PACK_INVALID")
	errLangCodeNotSupported = rpcErr(400, "LANG_CODE_NOT_SUPPORTED")
	errLanguageInvalid      = rpcErr(400, "LANGUAGE_INVALID")
	// errMethodNotImplFlood answers a call to an unimplemented method past what
	// one connection may spend on them in a window. FLOOD_WAIT is the signal a
	// client already backs off on, and it says what is true: the condition
	// clears on its own as the window rolls. It replaces errMethodNotImpl only
	// past the budget, never inside it.
	errMethodNotImplFlood = rpcErr(420, "FLOOD_WAIT_30")
	errAuthKeyUnreg       = rpcErr(401, "AUTH_KEY_UNREGISTERED")
	// errEncryptedMessageInvalid answers every failed check on
	// auth.bindTempAuthKey alike, so a caller learns nothing about which field
	// was wrong.
	errEncryptedMessageInvalid = rpcErr(400, "ENCRYPTED_MESSAGE_INVALID")
	// errTempAuthKeyAlreadyBound rejects a second bind of a temporary key that
	// already has a permanent key. A bound key never rebinds.
	errTempAuthKeyAlreadyBound = rpcErr(400, "TEMP_AUTH_KEY_ALREADY_BOUND")
	errAuthKeyPermEmpty        = rpcErr(401, "AUTH_KEY_PERM_EMPTY")
	errAuthorizationTTLInvalid = rpcErr(400, "TTL_DAYS_INVALID")
	// errInputPeersEmpty rejects messages.getPeerDialogs without any peers.
	errInputPeersEmpty = rpcErr(400, "INPUT_PEERS_EMPTY")
	// errHashInvalid rejects account.resetAuthorization for a session hash that is
	// not one of the caller's own auth keys, so a user cannot revoke another's.
	errHashInvalid = rpcErr(400, "HASH_INVALID")
	// errSessionPasswordNeeded is returned by signIn when the account has 2FA:
	// the client must complete the SRP password step via checkPassword.
	errSessionPasswordNeeded = rpcErr(401, "SESSION_PASSWORD_NEEDED")
	// errPasswordHashInvalid rejects a bad SRP proof (wrong password) on
	// checkPassword, updatePasswordSettings, and getPasswordSettings.
	errPasswordHashInvalid = rpcErr(400, "PASSWORD_HASH_INVALID")
	// errPasswordRecoveryNotAvailable tells clients that automated email recovery
	// is not available, without disclosing whether the account has a stored email.
	errPasswordRecoveryNotAvailable = rpcErr(400, "PASSWORD_RECOVERY_NA")
	// errRecoveryCodeInvalid rejects recovery-code validation and password reset;
	// this server never issues a recovery code.
	errRecoveryCodeInvalid = rpcErr(400, "CODE_INVALID")
	// errSRPIDInvalid rejects an unknown, expired, or already-consumed SRP
	// challenge id.
	errSRPIDInvalid = rpcErr(400, "SRP_ID_INVALID")
	// errNewSaltInvalid rejects malformed salts in a new-password set/change.
	errNewSaltInvalid = rpcErr(400, "NEW_SALT_INVALID")
	// errNewPasswordBad rejects a missing/malformed new verifier on set/change.
	errNewPasswordBad = rpcErr(400, "NEW_PASSWORD_BAD")
	// errMessageIDInvalid rejects edit/delete of an absent or non-owned message.
	errMessageIDInvalid = rpcErr(400, "MESSAGE_ID_INVALID")
	// errMessageNotModified is the answer clients expect to a channel edit that
	// changes nothing.
	errMessageNotModified = rpcErr(400, "MESSAGE_NOT_MODIFIED")
	// errQuoteTextInvalid rejects a reply quoting text that the message it
	// replies to, which the sender can read, does not hold.
	errQuoteTextInvalid = rpcErr(400, "QUOTE_TEXT_INVALID")
	// errPhotoIDInvalid is uniform for every profile-photo input that is not
	// the caller's own live gallery entry with its self-bound access hash.
	errPhotoIDInvalid = rpcErr(400, "PHOTO_ID_INVALID")
	// errMsgIDInvalid rejects an absent, deleted or unsupported channel reply root.
	errMsgIDInvalid = rpcErr(400, "MSG_ID_INVALID")
	// errMessageDeleteForbidden rejects a channel-delete batch containing a live
	// post the caller's current role may not remove.
	errMessageDeleteForbidden = rpcErr(403, "MESSAGE_DELETE_FORBIDDEN")
	// errPeerIDInvalid rejects an unresolvable or unauthorized input peer.
	errPeerIDInvalid         = rpcErr(400, "PEER_ID_INVALID")
	errBroadcastForbidden    = rpcErr(403, "BROADCAST_FORBIDDEN")
	errPrivacyKeyInvalid     = rpcErr(400, "PRIVACY_KEY_INVALID")
	errPrivacyValueInvalid   = rpcErr(400, "PRIVACY_VALUE_INVALID")
	errPrivacyTooLong        = rpcErr(400, "PRIVACY_TOO_LONG")
	errNotifySettingsInvalid = rpcErr(400, "NOTIFY_SETTINGS_INVALID")
	errNotifySettingsTooMuch = rpcErr(400, "NOTIFY_SETTINGS_TOO_MUCH")
	errFolderIDInvalid       = rpcErr(400, "FOLDER_ID_INVALID")
	errPinnedDialogsTooMuch  = rpcErr(400, "PINNED_DIALOGS_TOO_MUCH")
	errFilterIDInvalid       = rpcErr(400, "FILTER_ID_INVALID")
	errFilterTitleEmpty      = rpcErr(400, "FILTER_TITLE_EMPTY")
	errFilterIncludeEmpty    = rpcErr(400, "FILTER_INCLUDE_EMPTY")
	errEntityBoundsInvalid   = rpcErr(400, "ENTITY_BOUNDS_INVALID")
	errEntitiesTooLong       = rpcErr(400, "ENTITIES_TOO_LONG")
	errMsgWaitTimeout        = rpcErr(400, "MSG_WAIT_TIMEOUT")
	errMsgWaitFailed         = rpcErr(400, "MSG_WAIT_FAILED")
	// errSecondsInvalid rejects a slow-mode interval the channel schema cannot store.
	errSecondsInvalid = rpcErr(400, "SECONDS_INVALID")
	// errChatNotModified answers an authorized setting save whose value already
	// matches the stored setting.
	errChatNotModified = rpcErr(400, "CHAT_NOT_MODIFIED")
	// errReactionInvalid rejects reactions outside the server's standard set or
	// a basic group's allowed reaction set.
	errReactionInvalid = rpcErr(400, "REACTION_INVALID")
	// errStickerSetInvalid rejects every input set reference that does not match
	// the built-in catalogue exactly, including special and partially valid IDs.
	errStickerSetInvalid           = rpcErr(400, "STICKERSET_INVALID")
	errStickersEmpty               = rpcErr(400, "STICKERS_EMPTY")
	errStickersTooMuch             = rpcErr(400, "STICKERS_TOO_MUCH")
	errShortNameInvalid            = rpcErr(400, "SHORT_NAME_INVALID")
	errShortNameOccupied           = rpcErr(400, "SHORT_NAME_OCCUPIED")
	errStickerDocumentInvalid      = rpcErr(400, "STICKER_DOCUMENT_INVALID")
	errStickerEmojiInvalid         = rpcErr(400, "STICKER_EMOJI_INVALID")
	errStickerSetTitleInvalid      = rpcErr(400, "TITLE_INVALID")
	errStickerImportDisabled       = rpcErr(400, "STICKER_IMPORT_DISABLED")
	errCustomEmojiDocumentsTooMuch = rpcErr(400, "CUSTOM_EMOJI_DOCUMENTS_TOO_MUCH")
	// errChatLinkExists rejects hiding history while a channel has a public link.
	errChatLinkExists = rpcErr(400, "CHAT_LINK_EXISTS")
	// errChatAboutNotModified answers an editChatAbout request whose description
	// already matches the stored value.
	errChatAboutNotModified = rpcErr(400, "CHAT_ABOUT_NOT_MODIFIED")
	// errChatAboutTooLong rejects a description over its 255-character limit.
	errChatAboutTooLong = rpcErr(400, "CHAT_ABOUT_TOO_LONG")
	// errChatTitleInvalid rejects an empty, whitespace-only or over-length chat
	// title on createChat and editChatTitle.
	errChatTitleInvalid = rpcErr(400, "CHAT_TITLE_EMPTY")
	// errMessageEmpty rejects message text the server cannot store — a NUL byte or
	// an invalid UTF-8 sequence.
	errMessageEmpty = rpcErr(400, "MESSAGE_EMPTY")
	// errUsersTooMuch rejects a chat that would exceed the participant limit.
	errUsersTooMuch = rpcErr(400, "USERS_TOO_MUCH")
	// errContactsTooMuch rejects adding a contact after reaching the account cap.
	errContactsTooMuch = rpcErr(400, "CONTACTS_TOO_MUCH")
	// errChannelsTooMuch rejects a join that would exceed the per-account
	// channel cap. Distinct from USERS_TOO_MUCH because both are only reachable
	// with a hash the caller already holds.
	errChannelsTooMuch = rpcErr(400, "CHANNELS_TOO_MUCH")
	// errFilePartInvalid rejects a part index that is negative or past the
	// per-file maximum, and a zero file id.
	errFilePartInvalid = rpcErr(400, "FILE_PART_INVALID")
	// errFilePartTooBig rejects a part over the protocol maximum, and a file
	// whose parts would exceed the configured upload limit.
	errFilePartTooBig = rpcErr(400, "FILE_PART_TOO_BIG")
	// errStorageQuota rejects an upload that would take the account past its
	// outstanding-bytes cap. FLOOD_WAIT is the closest Telegram signal: the
	// condition clears on its own once the account assembles or its parts expire.
	errStorageQuota = rpcErr(420, "FLOOD_WAIT_60")
	// errMediaInvalid rejects a media type M5 does not serve, an input file
	// whose parts are missing or inconsistent, and a send whose file row is no
	// longer there to reference. The last of those answers nothing about
	// another account's files: the id it names came from this caller's own
	// upload, so it is not the download path's enumeration concern.
	errMediaInvalid           = rpcErr(400, "MEDIA_INVALID")
	errPhotoInvalidDimensions = rpcErr(400, "PHOTO_INVALID_DIMENSIONS")
	// errMultiMediaTooLong refuses an album of more than store.MaxAlbumItems.
	errMultiMediaTooLong = rpcErr(400, "MULTI_MEDIA_TOO_LONG")
	// errPollInvalid rejects an unsupported or malformed fixed-answer poll.
	errPollInvalid                    = rpcErr(400, "POLL_ANSWERS_INVALID")
	errBroadcastPublicVotersForbidden = rpcErr(400, "BROADCAST_PUBLIC_VOTERS_FORBIDDEN")
	errPollClosed                     = rpcErr(400, "MESSAGE_POLL_CLOSED")
	errPollRevote                     = rpcErr(400, "REVOTE_NOT_ALLOWED")
	errPollEdit                       = rpcErr(400, "MESSAGE_EDIT_FORBIDDEN")
	errPollVoteRequired               = rpcErr(403, "POLL_VOTE_REQUIRED")
	// errFileQuota rejects an upload that would take the account past its total
	// stored-bytes cap.
	errFileQuota = rpcErr(400, "STORAGE_CHECK_FAILED")
	// errRandomIDDuplicate rejects a channel retry whose random id belongs to a
	// tombstoned post, another author, a service message or another media kind.
	errRandomIDDuplicate = rpcErr(400, "RANDOM_ID_DUPLICATE")
	// errLocationInvalid rejects every upload.getFile the server will not serve:
	// an unknown file id, a wrong access hash, a file whose bytes were never
	// stored, a caller who owns no live message referencing it, a location type
	// M5 does not serve, and a range outside the file. They are ONE error on
	// purpose. files.id is dense BIGSERIAL, so two distinguishable errors would
	// turn the download path into an existence-and-enumeration oracle over every
	// file on the server.
	errLocationInvalid = rpcErr(400, "LOCATION_INVALID")
	// errBannedRightsInvalid rejects rights outside the relevant write path's
	// allowlist: channels.editBanned accepts only view_messages, while basic-chat
	// defaults accept only the restrictions stored by the group permission model.
	errBannedRightsInvalid = rpcErr(400, "BANNED_RIGHTS_INVALID")
	// errUntilDateInvalid rejects a channels.editBanned whose until_date has
	// already passed. It is decided entirely on the client's own input, before
	// any channel or participant is read, so it tells a caller nothing about the
	// channel and may be distinct from errPeerIDInvalid.
	errUntilDateInvalid = rpcErr(400, "UNTIL_DATE_INVALID")
	// errUserNotParticipant rejects an admin change targeting someone outside
	// the basic group's current member set.
	errUserNotParticipant = rpcErr(400, "USER_NOT_PARTICIPANT")
	// errDownloadBusy rejects a second concurrent download from one account.
	// FLOOD_WAIT is the right signal: the condition clears on its own as soon as
	// the in-flight request finishes.
	errDownloadBusy = rpcErr(420, "FLOOD_WAIT_1")
	// errSearchRetry rejects a searchGlobal page that kept losing every row it
	// selected to a concurrent delete or ban. FLOOD_WAIT for the same reason
	// errDownloadBusy uses it: the condition is transient and clears on its own.
	// It must not be an empty page — a client reads that as exhaustion and stops,
	// abandoning the authorized matches still behind the cursor.
	errSearchRetry = rpcErr(420, "FLOOD_WAIT_1")
	// errLookupFloodWait rejects a contacts.resolvePhone that would take the
	// caller past their per-account lookup quota.
	errLookupFloodWait = rpcErr(420, "FLOOD_WAIT_86400")
	// errRandomLengthInvalid rejects a getDhConfig random_length outside
	// [0, maxDhRandomLength], before any allocation is made for it.
	errRandomLengthInvalid = rpcErr(400, "RANDOM_LENGTH_INVALID")
	// errDHValueInvalid rejects a g_a or g_b that is the wrong length or outside
	// the safe range for the group. Telegram signals both as DH_G_A_INVALID, on
	// requestEncryption and acceptEncryption alike.
	errDHValueInvalid = rpcErr(400, "DH_G_A_INVALID")
	// errEncryptionIDInvalid is every rejection that depends on naming a secret
	// chat: an id with no row, an access hash not derived for the caller, a chat
	// the caller is not a party to, and an accept attempted by the initiator.
	// They are ONE error on purpose — secret chat ids are a dense sequence, so a
	// distinguishable set would make the id space enumerable.
	errEncryptionIDInvalid = rpcErr(400, "ENCRYPTION_ID_INVALID")
	// errEncryptionAlreadyAccepted rejects a replayed acceptEncryption. The
	// caller is a party to the chat and already knows it exists, so unlike the
	// rejections above this one may be distinct.
	errEncryptionAlreadyAccepted = rpcErr(400, "ENCRYPTION_ALREADY_ACCEPTED")
	// errEncryptionAlreadyDeclined rejects an accept of a discarded chat.
	errEncryptionAlreadyDeclined = rpcErr(400, "ENCRYPTION_ALREADY_DECLINED")
	// errUserIDInvalid rejects a requestEncryption whose target is the caller
	// themselves, and one whose target has no account.
	errUserIDInvalid = rpcErr(400, "USER_ID_INVALID")
	// errPeerFlood rejects a requestEncryption that would take the caller past
	// their outstanding-request cap. The condition clears as the responder
	// answers or the caller discards, so it is a flood signal, not a hard limit.
	errPeerFlood = rpcErr(400, "PEER_FLOOD")
	// errPhoneNotOccupied is the byte-identical response for a phone lookup that
	// finds no account and any target-side refusal — indistinguishable by design.
	errPhoneNotOccupied = rpcErr(400, "PHONE_NOT_OCCUPIED")
	// errMessageTooLong rejects message text, an encrypted payload, or a search
	// query over the server-side limit.
	errMessageTooLong = rpcErr(400, "MESSAGE_TOO_LONG")
	// errMediaCaptionTooLong rejects a media caption over its server-side limit.
	errMediaCaptionTooLong = rpcErr(400, "MEDIA_CAPTION_TOO_LONG")
	// errEncryptionDeclined rejects a send to a secret chat that is not active —
	// either still in the 'requested' state or already 'discarded'.
	errEncryptionDeclined = rpcErr(400, "ENCRYPTION_DECLINED")
	// errChatForbidden rejects a send from an account that is not a party to the
	// named secret chat.
	errChatForbidden = rpcErr(403, "CHAT_FORBIDDEN")
	// errChatAdminRequired rejects a pin/unpin by a non-admin in a group chat or
	// channel.
	errChatAdminRequired = rpcErr(400, "CHAT_ADMIN_REQUIRED")
	// errChatWriteForbidden rejects a message or invitation denied by stored
	// group or channel default restrictions.
	errChatWriteForbidden = rpcErr(403, "CHAT_WRITE_FORBIDDEN")
	// errYouBlockedUser rejects a 1:1 send to a user the caller has blocked.
	errYouBlockedUser = rpcErr(400, "YOU_BLOCKED_USER")
	// errUserIsBlocked rejects a history-TTL change when the other party has
	// blocked the caller.
	errUserIsBlocked = rpcErr(400, "USER_IS_BLOCKED")
	// errTTLPeriodInvalid rejects a setHistoryTTL period outside the server
	// allow-list.
	errTTLPeriodInvalid = rpcErr(400, "TTL_PERIOD_INVALID")
	// errUsernameInvalid rejects a username that fails validation: wrong length,
	// invalid characters, digit/underscore leading, or a reserved handle.
	errUsernameInvalid = rpcErr(400, "USERNAME_INVALID")
	// errFirstNameInvalid rejects a display name that is not valid UTF-8, carries
	// a NUL byte, or exceeds the signup code-point limit.
	errFirstNameInvalid = rpcErr(400, "FIRSTNAME_INVALID")
	// errLastNameInvalid rejects a display name that is not valid UTF-8, carries
	// a NUL byte, or exceeds the signup code-point limit.
	errLastNameInvalid = rpcErr(400, "LASTNAME_INVALID")
	// errUsernameOccupied rejects a username already claimed by another account.
	errUsernameOccupied = rpcErr(400, "USERNAME_OCCUPIED")
	// errInviteHashInvalid is the settled error for every registration-invite
	// rejection, including an absent, expired, revoked, consumed, or mismatched
	// invite.
	errInviteHashInvalid = rpcErr(400, "INVITE_HASH_INVALID")
	// errSessionStateInvalid rejects a missing or already-bound signup key.
	errSessionStateInvalid = rpcErr(400, "SESSION_STATE_INVALID")
	// errUsernameFloodWait rejects a username change that would exceed the
	// per-account rate limit.
	errUsernameFloodWait = rpcErr(420, "FLOOD_WAIT_86400")
	// errUsernameNotOccupied is the response for a username lookup that finds
	// no account — indistinguishable from a private channel or a handle that
	// was cleared, by the non-oracle invariant.
	errUsernameNotOccupied = rpcErr(400, "USERNAME_NOT_OCCUPIED")
	// errUsernameLookupFloodWait rejects a username lookup or occupied claim
	// that would take the caller past their per-account lookup quota.
	errUsernameLookupFloodWait = rpcErr(420, "FLOOD_WAIT_86400")
	// errUsernameNotModified rejects a username change whose input is
	// byte-identical to the caller's stored handle: there is nothing to change.
	errUsernameNotModified = rpcErr(400, "USERNAME_NOT_MODIFIED")
	// errUsernameImmutable rejects any change to, or clearing of, the handle of a
	// login_mode='username' account: that handle is the account's login
	// credential, so it is neither changeable nor releasable. It is decided from
	// the caller's own stored handle, before any occupancy lookup or quota
	// charge, so it answers identically for a free target, one held by another
	// account, and one held by a channel.
	errUsernameImmutable = rpcErr(400, "USERNAME_IMMUTABLE")
	// errSearchQueryEmpty rejects a search RPC with an empty query string.
	errSearchQueryEmpty = rpcErr(400, "SEARCH_QUERY_EMPTY")
	// errSearchQueryTooLong rejects a contacts.search query over 256 bytes.
	errSearchQueryTooLong = rpcErr(400, "SEARCH_QUERY_TOO_LONG")
	// errSearchQueryInvalid rejects search text that cannot be safely passed to
	// PostgreSQL as a text value.
	errSearchQueryInvalid = rpcErr(400, "SEARCH_QUERY_INVALID")
	// errPasswordCannotBeRemoved rejects removing the verifier of a username-mode
	// account: doing so is irreversible lockout with no recovery path.
	errPasswordCannotBeRemoved = rpcErr(400, "PASSWORD_HASH_INVALID")
	// errInputFilterInvalid rejects messages.search with an unsupported filter type.
	errInputFilterInvalid = rpcErr(400, "INPUT_FILTER_INVALID")
	// errFilterNotSupported rejects a search-results calendar filter the server cannot serve.
	errFilterNotSupported = rpcErr(400, "FILTER_NOT_SUPPORTED")
	// errLimitInvalid rejects a client-supplied id list past its per-call cap. It
	// is decided on the client's own input, before the peer is resolved and
	// before any entitlement is checked, so it tells the caller nothing about the
	// peer they named — an oversized list must not be a membership probe.
	errLimitInvalid = rpcErr(400, "LIMIT_INVALID")
	// errOffsetInvalid rejects a photos.getUserPhotos cursor that cannot be
	// interpreted as a normal page or an exact max_id refresh.
	errOffsetInvalid = rpcErr(400, "OFFSET_INVALID")
)

func userInviteAccountTooNewError(seconds int64) *tgerr.Error {
	if seconds < 1 {
		seconds = 1
	}
	return rpcErr(420, fmt.Sprintf("USER_INVITE_ACCOUNT_TOO_NEW_WAIT_%d", seconds))
}
