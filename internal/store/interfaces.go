package store

import (
	"context"
	"net/netip"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// DBTX executes raw SQL statements on the store's database backend.
type DBTX interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

// storePool supplies the store's database operations, transactions, and
// checked-out connections. Open installs the Postgres adapter today; other
// backends can implement the same contract without changing Store methods.
type storePool interface {
	DBTX
	Begin(context.Context) (Tx, error)
	BeginTx(context.Context, pgx.TxOptions) (Tx, error)
	Acquire(context.Context) (PoolConn, error)
	Close()
}

// Tx is a transaction that can execute raw SQL and finish its transaction.
type Tx interface {
	DBTX
	Commit(context.Context) error
	Rollback(context.Context) error
}

// PoolConn is a checked-out backend connection held for session-level work.
type PoolConn interface {
	DBTX
	Begin(context.Context) (Tx, error)
	BeginTx(context.Context, pgx.TxOptions) (Tx, error)
	Conn() *pgx.Conn
	Hijack() *pgx.Conn
	Release()
}

type transactionBeginner interface {
	Begin(context.Context) (Tx, error)
}

type transactionOptionsBeginner interface {
	BeginTx(context.Context, pgx.TxOptions) (Tx, error)
}

func beginWith(ctx context.Context, db transactionBeginner) (Tx, error) {
	return db.Begin(ctx)
}

func beginWithOptions(ctx context.Context, db transactionOptionsBeginner, opts pgx.TxOptions) (Tx, error) {
	return db.BeginTx(ctx, opts)
}

// Querier is the store-owned generated query surface.
type Querier interface {
	AcceptSecretChat(ctx context.Context, arg db.AcceptSecretChatParams) (db.SecretChat, error)
	AcknowledgeChatRemovalEventsForState(ctx context.Context, arg db.AcknowledgeChatRemovalEventsForStateParams) ([]int64, error)
	AccountActivityClock(ctx context.Context, userID int64) (db.AccountActivityClockRow, error)
	ActionOpenUserStickerSetReports(ctx context.Context, setID int64) (int64, error)
	ActiveBotPollGeneration(ctx context.Context, userID int64) (db.ActiveBotPollGenerationRow, error)
	ActiveBotTokenHash(ctx context.Context, userID int64) ([]byte, error)
	ActiveBotTokenState(ctx context.Context, userID int64) (db.ActiveBotTokenStateRow, error)
	ActiveOrdinaryMessageInDialog(ctx context.Context, arg db.ActiveOrdinaryMessageInDialogParams) (db.Message, error)
	AdminLatestUserStickerSetEventAction(ctx context.Context, setID int64) (string, error)
	AdminLockUserStickerSetByID(ctx context.Context, id int64) (db.UserCreatedStickerSet, error)
	AdminLockUserStickerSetByShortName(ctx context.Context, shortName string) (db.UserCreatedStickerSet, error)
	AdminOpenUserStickerSetReportSetIDsPage(ctx context.Context, arg db.AdminOpenUserStickerSetReportSetIDsPageParams) ([]int64, error)
	AdminOpenUserStickerSetReportsForSets(ctx context.Context, arg db.AdminOpenUserStickerSetReportsForSetsParams) ([]db.AdminOpenUserStickerSetReportsForSetsRow, error)
	AdminReadUserStickerSetByID(ctx context.Context, id int64) (db.UserCreatedStickerSet, error)
	AdminReadUserStickerSetByShortName(ctx context.Context, shortName string) (db.UserCreatedStickerSet, error)
	AdminSetUserStickerSetLive(ctx context.Context, arg db.AdminSetUserStickerSetLiveParams) (int64, error)
	AdminStickerSetEventsPage(ctx context.Context, arg db.AdminStickerSetEventsPageParams) ([]db.AdminStickerSetEvent, error)
	AdminUserStickerSetsPage(ctx context.Context, arg db.AdminUserStickerSetsPageParams) ([]db.AdminUserStickerSetsPageRow, error)
	AdminedPublicChannels(ctx context.Context, userID int64) ([]db.AdminedPublicChannelsRow, error)
	AdvanceChannelDeletionCursor(ctx context.Context, arg db.AdvanceChannelDeletionCursorParams) (int64, error)
	AdvanceChannelReadMarker(ctx context.Context, arg db.AdvanceChannelReadMarkerParams) error
	AdvanceChannelReadState(ctx context.Context, arg db.AdvanceChannelReadStateParams) error
	AdvanceChatReadInbox(ctx context.Context, arg db.AdvanceChatReadInboxParams) (db.AdvanceChatReadInboxRow, error)
	AdvanceErasureFlushClaim(ctx context.Context, arg db.AdvanceErasureFlushClaimParams) (int64, error)
	AdvanceReadInbox(ctx context.Context, arg db.AdvanceReadInboxParams) (db.AdvanceReadInboxRow, error)
	AdvanceReadOutbox(ctx context.Context, arg db.AdvanceReadOutboxParams) (int64, error)
	AlbumPhotoFilesForUpload(ctx context.Context, arg db.AlbumPhotoFilesForUploadParams) ([]db.File, error)
	AllocateErasureStreamPosition(ctx context.Context, arg db.AllocateErasureStreamPositionParams) (int64, error)
	AllocatedFileIDCeiling(ctx context.Context) (int64, error)
	ArchiveUserCreatedStickerSetItem(ctx context.Context, arg db.ArchiveUserCreatedStickerSetItemParams) (int64, error)
	AuthKeyByID(ctx context.Context, arg db.AuthKeyByIDParams) (db.AuthKeyByIDRow, error)
	AuthKeyOwner(ctx context.Context, id int64) (int64, error)
	ChannelNewMessagePtsByLocalIDs(ctx context.Context, arg db.ChannelNewMessagePtsByLocalIDsParams) ([]db.ChannelNewMessagePtsByLocalIDsRow, error)
	DeleteBlocksForBlocker(ctx context.Context, blockerID int64) error
	DeleteContactsForOwner(ctx context.Context, ownerID int64) error
	DeleteDialogsForOwner(ctx context.Context, ownerID int64) error
	DeleteEncryptedEventsForOwner(ctx context.Context, ownerID int64) error
	DeleteEncryptedSendAnswersForRecipient(ctx context.Context, recipientID int64) error
	DocumentPreviewChunk(ctx context.Context, arg db.DocumentPreviewChunkParams) ([]byte, error)
	InsertChannelForwardMessages(ctx context.Context, arg db.InsertChannelForwardMessagesParams) error
	ScrubMessagesForOwner(ctx context.Context, ownerID int64) error
	DeletePrivacyRulesForOwner(ctx context.Context, ownerID int64) error
	DeleteSRPChallengesForUser(ctx context.Context, userID int64) error
	DeleteTemporaryAuthKeysForUser(ctx context.Context, userID int64) error
	AccountErasureState(ctx context.Context) (db.AccountErasureStateRow, error)
	AccountErasures(ctx context.Context) ([]db.AccountErasuresRow, error)
	AdvanceAccountErasureBeat(ctx context.Context) (int64, error)
	AdvanceAccountErasureSequence(ctx context.Context, seq int64) error
	AdvanceUserIDSequence(ctx context.Context, userID int64) error
	CountAccountErasuresBySeq(ctx context.Context, seq int64) (int64, error)
	CountAccountErasuresForUser(ctx context.Context, userID int64) (int64, error)
	InsertAccountErasure(ctx context.Context, arg db.InsertAccountErasureParams) error
	InsertUserTombstone(ctx context.Context, arg db.InsertUserTombstoneParams) error
	MarkAccountErasureFlushed(ctx context.Context, seq int64) error
	PendingAccountErasures(ctx context.Context) ([]db.PendingAccountErasuresRow, error)
	RecordAccountErasureRestore(ctx context.Context) error
	RestoreAccountErasure(ctx context.Context, arg db.RestoreAccountErasureParams) error
	RaiseAccountErasureBeat(ctx context.Context, beat int64) error
	EraseSecretChatsForUser(ctx context.Context, userID int64) error
	FrameAuthKeyByID(ctx context.Context, arg db.FrameAuthKeyByIDParams) (db.FrameAuthKeyByIDRow, error)
	AuthKeysByUser(ctx context.Context, userID *int64) ([]db.AuthKey, error)
	AuthorizationTTLDaysByUser(ctx context.Context, userID int64) (int32, error)
	BackfillMessageSearchDialogPostings(ctx context.Context, arg db.BackfillMessageSearchDialogPostingsParams) (db.BackfillMessageSearchDialogPostingsRow, error)
	BasicUnreadCountForOwner(ctx context.Context, ownerID int64) (int64, error)
	BindAuthKeyUser(ctx context.Context, arg db.BindAuthKeyUserParams) (int64, error)
	BindAuthKeyUserWithMetadata(ctx context.Context, arg db.BindAuthKeyUserWithMetadataParams) (int64, error)
	BindTemporaryAuthKey(ctx context.Context, arg db.BindTemporaryAuthKeyParams) (int64, error)
	BlobInventoryReferences(ctx context.Context) ([]db.BlobInventoryReferencesRow, error)
	BlockedUsers(ctx context.Context, arg db.BlockedUsersParams) ([]db.BlockedUsersRow, error)
	BotHasStartedPrivateChat(ctx context.Context, arg db.BotHasStartedPrivateChatParams) (bool, error)
	BotMessageEvents(ctx context.Context, arg db.BotMessageEventsParams) ([]db.BotMessageEventsRow, error)
	BumpChannelPtsOnly(ctx context.Context, channelID int64) (int64, error)
	BumpChannelState(ctx context.Context, channelID int64) (db.BumpChannelStateRow, error)
	BumpChannelStateBy(ctx context.Context, arg db.BumpChannelStateByParams) (db.BumpChannelStateByRow, error)
	BumpChannelVersionForAvailableReactions(ctx context.Context, channelID int64) (int64, error)
	BumpChatVersion(ctx context.Context, id int64) (db.Chat, error)
	BumpPtsOnly(ctx context.Context, userID int64) (int64, error)
	BumpQts(ctx context.Context, userID int64) (int64, error)
	BumpState(ctx context.Context, userID int64) (db.BumpStateRow, error)
	BumpStateBy(ctx context.Context, arg db.BumpStateByParams) (db.BumpStateByRow, error)
	CaptureChatReadReceipts(ctx context.Context, arg db.CaptureChatReadReceiptsParams) (int64, error)
	ChannelActiveInviteByChannel(ctx context.Context, channelID int64) (db.ChannelInvite, error)
	ChannelAvailableReactionsByIDs(ctx context.Context, channelIds []int64) ([]db.ChannelAvailableReaction, error)
	ChannelByID(ctx context.Context, id int64) (db.Channel, error)
	ChannelDeliverySnapshot(ctx context.Context, channelID int64) ([]db.ChannelDeliverySnapshotRow, error)
	ChannelDeliverySnapshotForUsers(ctx context.Context, arg db.ChannelDeliverySnapshotForUsersParams) ([]db.ChannelDeliverySnapshotForUsersRow, error)
	ChannelDialogsForUser(ctx context.Context, arg db.ChannelDialogsForUserParams) ([]db.ChannelDialogsForUserRow, error)
	ChannelEventsWindow(ctx context.Context, arg db.ChannelEventsWindowParams) ([]db.ChannelEvent, error)
	ChannelFullInfoStats(ctx context.Context, channelID int64) (db.ChannelFullInfoStatsRow, error)
	ChannelHistoryPage(ctx context.Context, arg db.ChannelHistoryPageParams) ([]db.ChannelHistoryPageRow, error)
	ChannelHistoryPageAround(ctx context.Context, arg db.ChannelHistoryPageAroundParams) ([]db.ChannelHistoryPageAroundRow, error)
	ChannelHistoryPageAroundUnexpired(ctx context.Context, arg db.ChannelHistoryPageAroundUnexpiredParams) ([]db.ChannelHistoryPageAroundUnexpiredRow, error)
	ChannelHistoryPageByDate(ctx context.Context, arg db.ChannelHistoryPageByDateParams) ([]db.ChannelHistoryPageByDateRow, error)
	ChannelHistoryPageUnexpired(ctx context.Context, arg db.ChannelHistoryPageUnexpiredParams) ([]db.ChannelHistoryPageUnexpiredRow, error)
	ChannelHistoryPageWithOffset(ctx context.Context, arg db.ChannelHistoryPageWithOffsetParams) ([]db.ChannelHistoryPageWithOffsetRow, error)
	ChannelHistoryUsersForViewer(ctx context.Context, arg db.ChannelHistoryUsersForViewerParams) ([]db.ChannelHistoryUsersForViewerRow, error)
	ChannelInviteByHash(ctx context.Context, hash string) (db.ChannelInvite, error)
	ChannelInviteByHashForUpdate(ctx context.Context, hash string) (db.ChannelInvite, error)
	ChannelMegagroup(ctx context.Context, id int64) (bool, error)
	ChannelMembersByUserChannelIDs(ctx context.Context, arg db.ChannelMembersByUserChannelIDsParams) ([]db.ChannelParticipant, error)
	ChannelMessageByLocal(ctx context.Context, arg db.ChannelMessageByLocalParams) (db.ChannelMessageByLocalRow, error)
	ChannelMessageByRandomID(ctx context.Context, arg db.ChannelMessageByRandomIDParams) (db.ChannelMessageByRandomIDRow, error)
	ChannelMessageForEdit(ctx context.Context, arg db.ChannelMessageForEditParams) (db.ChannelMessageForEditRow, error)
	ChannelMessageRandomIDExpired(ctx context.Context, arg db.ChannelMessageRandomIDExpiredParams) (bool, error)
	ChannelMessageReactionListForMember(ctx context.Context, arg db.ChannelMessageReactionListForMemberParams) ([]db.ChannelMessageReactionListForMemberRow, error)
	ChannelMessageTombstonesByLocalIDs(ctx context.Context, arg db.ChannelMessageTombstonesByLocalIDsParams) ([]db.ChannelMessageTombstonesByLocalIDsRow, error)
	ChannelMessageTombstonesForMember(ctx context.Context, arg db.ChannelMessageTombstonesForMemberParams) ([]db.ChannelMessageTombstonesForMemberRow, error)
	ChannelMessagesByLocalIDs(ctx context.Context, arg db.ChannelMessagesByLocalIDsParams) ([]db.ChannelMessagesByLocalIDsRow, error)
	ChannelMessagesByRandomIDs(ctx context.Context, arg db.ChannelMessagesByRandomIDsParams) ([]db.ChannelMessagesByRandomIDsRow, error)
	ChannelMessagesForDelete(ctx context.Context, arg db.ChannelMessagesForDeleteParams) ([]db.ChannelMessagesForDeleteRow, error)
	ChannelMessagesForForward(ctx context.Context, arg db.ChannelMessagesForForwardParams) ([]db.ChannelMessagesForForwardRow, error)
	ChannelMessagesForMember(ctx context.Context, arg db.ChannelMessagesForMemberParams) ([]db.ChannelMessagesForMemberRow, error)
	ChannelOwnReactionsByMessageIDs(ctx context.Context, arg db.ChannelOwnReactionsByMessageIDsParams) ([]db.ChannelOwnReactionsByMessageIDsRow, error)
	ChannelParticipantByUser(ctx context.Context, arg db.ChannelParticipantByUserParams) (db.ChannelParticipant, error)
	ChannelParticipantForDisplay(ctx context.Context, arg db.ChannelParticipantForDisplayParams) (db.ChannelParticipant, error)
	ChannelParticipantForDelete(ctx context.Context, arg db.ChannelParticipantForDeleteParams) (db.ChannelParticipant, error)
	ChannelParticipantForForward(ctx context.Context, arg db.ChannelParticipantForForwardParams) (db.ChannelParticipant, error)
	ChannelParticipantStoredCount(ctx context.Context, channelID int64) (int64, error)
	ChannelParticipants(ctx context.Context, channelID int64) ([]db.ChannelParticipant, error)
	ChannelParticipantsForViewer(ctx context.Context, arg db.ChannelParticipantsForViewerParams) ([]db.ChannelParticipant, error)
	ChannelParticipantsPage(ctx context.Context, arg db.ChannelParticipantsPageParams) ([]db.ChannelParticipant, error)
	ChannelParticipantsPageCount(ctx context.Context, arg db.ChannelParticipantsPageCountParams) (int64, error)
	ChannelParticipantsRecentPage(ctx context.Context, arg db.ChannelParticipantsRecentPageParams) ([]db.ChannelParticipant, error)
	ChannelPinnedMessageForViewer(ctx context.Context, arg db.ChannelPinnedMessageForViewerParams) (*int32, error)
	ChannelPollMessageLocalIDs(ctx context.Context, arg db.ChannelPollMessageLocalIDsParams) ([]int64, error)
	ChannelPollParticipantForUpdate(ctx context.Context, arg db.ChannelPollParticipantForUpdateParams) (db.ChannelParticipant, error)
	ChannelPostDate(ctx context.Context, arg db.ChannelPostDateParams) (pgtype.Timestamptz, error)
	ChannelPostDefaults(ctx context.Context, id int64) (db.ChannelPostDefaultsRow, error)
	ChannelPostExistsActive(ctx context.Context, arg db.ChannelPostExistsActiveParams) (db.ChannelPostExistsActiveRow, error)
	ChannelPostExpiringSummaryPendingChannels(ctx context.Context, batchSize int32) ([]int64, error)
	ChannelPostExpiringSummaryPendingCount(ctx context.Context) (int64, error)
	ChannelPostSummaryReadinessByChannel(ctx context.Context, channelID int64) (db.ChannelPostSummaryReadinessByChannelRow, error)
	ChannelPostSummarySchemaInstalled(ctx context.Context) (*bool, error)
	ChannelPostSummaryUnavailableChannels(ctx context.Context) (int64, error)
	ChannelPostUnreadSuffixCounts(ctx context.Context, arg db.ChannelPostUnreadSuffixCountsParams) (db.ChannelPostUnreadSuffixCountsRow, error)
	ChannelPostsForTombstone(ctx context.Context, arg db.ChannelPostsForTombstoneParams) ([]int64, error)
	ChannelReactionChoicesByReactors(ctx context.Context, arg db.ChannelReactionChoicesByReactorsParams) ([]db.ChannelReactionChoicesByReactorsRow, error)
	ChannelReactionCountsByMessageIDs(ctx context.Context, arg db.ChannelReactionCountsByMessageIDsParams) ([]db.ChannelReactionCountsByMessageIDsRow, error)
	ChannelReactionsByPosts(ctx context.Context, arg db.ChannelReactionsByPostsParams) ([]db.ChannelReactionsByPostsRow, error)
	ChannelReactionMessageForShare(ctx context.Context, arg db.ChannelReactionMessageForShareParams) (int64, error)
	ChannelReactionParticipantForShare(ctx context.Context, arg db.ChannelReactionParticipantForShareParams) (db.ChannelParticipant, error)
	ChannelReadMarkerForMember(ctx context.Context, arg db.ChannelReadMarkerForMemberParams) (int64, error)
	ChannelReadStateForViewer(ctx context.Context, arg db.ChannelReadStateForViewerParams) (db.ChannelReadStateForViewerRow, error)
	ChannelRepliesPage(ctx context.Context, arg db.ChannelRepliesPageParams) ([]db.ChannelRepliesPageRow, error)
	ChannelSlowModePostState(ctx context.Context, arg db.ChannelSlowModePostStateParams) (db.ChannelSlowModePostStateRow, error)
	ChannelStateForUpdate(ctx context.Context, channelID int64) (db.ChannelState, error)
	ChannelsByIDs(ctx context.Context, ids []int64) ([]db.Channel, error)
	ChannelsForUser(ctx context.Context, userID int64) ([]db.Channel, error)
	ChargePublicSignInFailCall(ctx context.Context, arg db.ChargePublicSignInFailCallParams) (int64, error)
	ChargeRateLimit(ctx context.Context, arg db.ChargeRateLimitParams) error
	ChargeSignInFailCall(ctx context.Context, arg db.ChargeSignInFailCallParams) (int64, error)
	ChatAboutByID(ctx context.Context, chatID int64) (string, error)
	ChatAboutsByIDsForMember(ctx context.Context, arg db.ChatAboutsByIDsForMemberParams) ([]db.ChatAboutsByIDsForMemberRow, error)
	ChatAdminEventRecipientsByEvent(ctx context.Context, eventID int64) ([]int64, error)
	ChatAdminEventsByIDs(ctx context.Context, eventIds []int64) ([]db.ChatAdminEvent, error)
	ChatAdminSnapshotsForMember(ctx context.Context, arg db.ChatAdminSnapshotsForMemberParams) ([]db.ChatAdminSnapshotsForMemberRow, error)
	ChatAvailableReactionsByIDs(ctx context.Context, chatIds []int64) ([]db.ChatAvailableReaction, error)
	ChatByID(ctx context.Context, id int64) (db.Chat, error)
	ChatByIDForUpdate(ctx context.Context, id int64) (db.Chat, error)
	ChatMessageCopiesForDeletion(ctx context.Context, arg db.ChatMessageCopiesForDeletionParams) ([]db.Message, error)
	ChatMarkedParticipantsByChatUsers(ctx context.Context, arg db.ChatMarkedParticipantsByChatUsersParams) ([]db.ChatParticipant, error)
	ChatParticipantCountsByChatIDs(ctx context.Context, chatIds []int64) ([]db.ChatParticipantCountsByChatIDsRow, error)
	ChatParticipants(ctx context.Context, chatID int64) ([]db.ChatParticipant, error)
	ChatParticipantsByChatIDs(ctx context.Context, chatIds []int64) ([]db.ChatParticipant, error)
	ChatPinEventCopies(ctx context.Context, arg db.ChatPinEventCopiesParams) ([]db.ChatPinEventCopiesRow, error)
	ChatPinSnapshot(ctx context.Context, arg db.ChatPinSnapshotParams) ([]db.ChatPinSnapshotRow, error)
	ChatPinnedMessageForOwner(ctx context.Context, arg db.ChatPinnedMessageForOwnerParams) (int64, error)
	ChatReadParticipantsForMessage(ctx context.Context, arg db.ChatReadParticipantsForMessageParams) ([]db.ChatReadParticipantsForMessageRow, error)
	ChatReadReceiptTargets(ctx context.Context, arg db.ChatReadReceiptTargetsParams) ([]db.ChatReadReceiptTargetsRow, error)
	ChatRemovalEventForOwnerChat(ctx context.Context, arg db.ChatRemovalEventForOwnerChatParams) (db.ChatRemovalEvent, error)
	ChatRemovalResumeDatesForState(ctx context.Context, arg db.ChatRemovalResumeDatesForStateParams) ([]int64, error)
	ChatRemovalSnapshotsForAuthKey(ctx context.Context, arg db.ChatRemovalSnapshotsForAuthKeyParams) ([]db.ChatRemovalEvent, error)
	ChatsByIDs(ctx context.Context, chatIds []int64) ([]db.Chat, error)
	ChatsByIDsForMember(ctx context.Context, arg db.ChatsByIDsForMemberParams) ([]db.Chat, error)
	ChatsForUser(ctx context.Context, userID int64) ([]db.Chat, error)
	CheckPublicSignInFailBudget(ctx context.Context, ipKey netip.Prefix) (db.CheckPublicSignInFailBudgetRow, error)
	CheckRateLimitBudget(ctx context.Context, arg db.CheckRateLimitBudgetParams) (db.CheckRateLimitBudgetRow, error)
	CheckSignInFailBudget(ctx context.Context, ipKey netip.Prefix) (db.CheckSignInFailBudgetRow, error)
	ClaimExpiredUploadParts(ctx context.Context, arg db.ClaimExpiredUploadPartsParams) ([]db.ClaimExpiredUploadPartsRow, error)
	ClaimHeldChannelUsername(ctx context.Context, arg db.ClaimHeldChannelUsernameParams) (int64, error)
	ClaimUsername(ctx context.Context, arg db.ClaimUsernameParams) (db.ClaimUsernameRow, error)
	ClearChannelParticipantHistoryFloors(ctx context.Context, channelID int64) (int64, error)
	ClearChatCurrentPhoto(ctx context.Context, id int64) (int64, error)
	ClearCodeValue(ctx context.Context, arg db.ClearCodeValueParams) (int64, error)
	ClearDeletedChannelFileRefs(ctx context.Context, fileID *int64) (int64, error)
	ClearExpiredPendingUser(ctx context.Context, arg db.ClearExpiredPendingUserParams) (int64, error)
	ClearRemovedUserStickerSetThumbDocument(ctx context.Context, arg db.ClearRemovedUserStickerSetThumbDocumentParams) (int64, error)
	CloseErasureFlushStream(ctx context.Context, arg db.CloseErasureFlushStreamParams) (int64, error)
	ClosePoll(ctx context.Context, id int64) (int64, error)
	CloseServerAdministratorElection(ctx context.Context) (db.ServerAdministration, error)
	CloudDraftChangesForOwnerSince(ctx context.Context, arg db.CloudDraftChangesForOwnerSinceParams) ([]db.CloudDraftChangesForOwnerSinceRow, error)
	CloudDraftStateForPeer(ctx context.Context, arg db.CloudDraftStateForPeerParams) (db.CloudDraftStateForPeerRow, error)
	CloudDraftTimestamp(ctx context.Context) (pgtype.Timestamptz, error)
	CloudDraftUserDialogExists(ctx context.Context, arg db.CloudDraftUserDialogExistsParams) (bool, error)
	CloudDraftsForOwner(ctx context.Context, ownerID int64) ([]db.CloudDraftsForOwnerRow, error)
	CloudDraftsForPeers(ctx context.Context, arg db.CloudDraftsForPeersParams) ([]db.CloudDraftsForPeersRow, error)
	CommitDialogFilterMutation(ctx context.Context, arg db.CommitDialogFilterMutationParams) error
	CommonChatsForUsers(ctx context.Context, arg db.CommonChatsForUsersParams) ([]db.CommonChatsForUsersRow, error)
	CompleteChannelDeletionPosts(ctx context.Context, channelID int64) (int64, error)
	CompleteProfileUploadReceipt(ctx context.Context, arg db.CompleteProfileUploadReceiptParams) (int64, error)
	ConfirmErasureFlushPosition(ctx context.Context, arg db.ConfirmErasureFlushPositionParams) (int64, error)
	ConsumeCode(ctx context.Context, arg db.ConsumeCodeParams) (int64, error)
	ConsumeCodeForUsername(ctx context.Context, arg db.ConsumeCodeForUsernameParams) (int64, error)
	ConsumeRegistrationInvite(ctx context.Context, arg db.ConsumeRegistrationInviteParams) (int64, error)
	ConsumeSRPChallenge(ctx context.Context, arg db.ConsumeSRPChallengeParams) (db.ConsumeSRPChallengeRow, error)
	ConsumeSignupTurnstileCodeForUsername(ctx context.Context, arg db.ConsumeSignupTurnstileCodeForUsernameParams) (int64, error)
	ConsumeUploadGrants(ctx context.Context, arg db.ConsumeUploadGrantsParams) ([]db.ConsumeUploadGrantsRow, error)
	ContactExists(ctx context.Context, arg db.ContactExistsParams) (bool, error)
	ContactStates(ctx context.Context, arg db.ContactStatesParams) ([]db.ContactStatesRow, error)
	ContactsWithUsers(ctx context.Context, ownerID int64) ([]db.ContactsWithUsersRow, error)
	CountActivePeerNotifySettings(ctx context.Context, ownerID int64) (int64, error)
	CountActiveServerLimitLeases(ctx context.Context, arg db.CountActiveServerLimitLeasesParams) (int64, error)
	CountAllFilteredChannelPosts(ctx context.Context, arg db.CountAllFilteredChannelPostsParams) ([]db.CountAllFilteredChannelPostsRow, error)
	CountAllFilteredMessages(ctx context.Context, arg db.CountAllFilteredMessagesParams) ([]db.CountAllFilteredMessagesRow, error)
	CountBlockedUsers(ctx context.Context, blockerID int64) (int64, error)
	CountChannelHistory(ctx context.Context, arg db.CountChannelHistoryParams) (db.CountChannelHistoryRow, error)
	CountChannelParticipants(ctx context.Context, channelID int64) (int64, error)
	CountChannelSeats(ctx context.Context, channelID int64) (int64, error)
	CountChannelUsernameChanges(ctx context.Context, arg db.CountChannelUsernameChangesParams) (int64, error)
	CountChannelsForUser(ctx context.Context, userID int64) (int64, error)
	CountContacts(ctx context.Context, ownerID int64) (int64, error)
	CountDialogsExcludingPinned(ctx context.Context, ownerID int64) (int32, error)
	CountDialogsForOwner(ctx context.Context, ownerID int64) (int32, error)
	CountFilteredChannelPosts(ctx context.Context, arg db.CountFilteredChannelPostsParams) (int64, error)
	CountFilteredMessages(ctx context.Context, arg db.CountFilteredMessagesParams) (int64, error)
	CountGroupedChannelMessagesInRange(ctx context.Context, arg db.CountGroupedChannelMessagesInRangeParams) (int64, error)
	CountGroupedMessagesInRange(ctx context.Context, arg db.CountGroupedMessagesInRangeParams) (int64, error)
	CountPhoneLookups(ctx context.Context, arg db.CountPhoneLookupsParams) (int64, error)
	CountRecentUserStickerSetReports(ctx context.Context, reporterID int64) (int64, error)
	CountRequestedSecretChats(ctx context.Context, adminID int64) (int64, error)
	CountUserPhotos(ctx context.Context, userID int64) (int64, error)
	CountUsernameChanges(ctx context.Context, arg db.CountUsernameChangesParams) (int64, error)
	CountUsernameLookups(ctx context.Context, arg db.CountUsernameLookupsParams) (int64, error)
	CreateBotUser(ctx context.Context, firstName string) (int64, error)
	CreateUserCreatedStickerSet(ctx context.Context, arg db.CreateUserCreatedStickerSetParams) (db.UserCreatedStickerSet, error)
	CreateUsernameUser(ctx context.Context, arg db.CreateUsernameUserParams) (db.CreateUsernameUserRow, error)
	CurrentChannelPeerPhotoForDownload(ctx context.Context, arg db.CurrentChannelPeerPhotoForDownloadParams) (db.File, error)
	CurrentChannelPhotoForDownload(ctx context.Context, arg db.CurrentChannelPhotoForDownloadParams) (db.File, error)
	CurrentChatPeerPhotoForDownload(ctx context.Context, arg db.CurrentChatPeerPhotoForDownloadParams) (db.File, error)
	CurrentChatPhotoForDownload(ctx context.Context, arg db.CurrentChatPhotoForDownloadParams) (db.File, error)
	CurrentProfilePhotoForDownload(ctx context.Context, arg db.CurrentProfilePhotoForDownloadParams) (db.File, error)
	CurrentProfilePhotoIDsForViewer(ctx context.Context, arg db.CurrentProfilePhotoIDsForViewerParams) ([]db.CurrentProfilePhotoIDsForViewerRow, error)
	DeleteAdminSession(ctx context.Context, sessionHash []byte) (int64, error)
	DeleteAllChannelParticipants(ctx context.Context, channelID int64) (int64, error)
	DeleteAuthKey(ctx context.Context, id int64) error
	DeleteBlockedUser(ctx context.Context, arg db.DeleteBlockedUserParams) (int64, error)
	DeleteChannelDialogs(ctx context.Context, peerID int64) (int64, error)
	DeleteChannelFilterPeers(ctx context.Context, peerID int64) (int64, error)
	DeleteChannelMessageReaction(ctx context.Context, arg db.DeleteChannelMessageReactionParams) error
	DeleteChannelMessageReactions(ctx context.Context, arg db.DeleteChannelMessageReactionsParams) error
	DeleteChannelParticipant(ctx context.Context, arg db.DeleteChannelParticipantParams) (int64, error)
	DeleteChannelPins(ctx context.Context, peerID int64) (int64, error)
	DeleteChannelUnreadMarks(ctx context.Context, peerID int64) (int64, error)
	DeleteChatAbout(ctx context.Context, chatID int64) (int64, error)
	DeleteChatAdminStateMarkersByEventIDs(ctx context.Context, arg db.DeleteChatAdminStateMarkersByEventIDsParams) error
	DeleteChatParticipant(ctx context.Context, arg db.DeleteChatParticipantParams) (int64, error)
	DeleteCloudDraft(ctx context.Context, arg db.DeleteCloudDraftParams) (int64, error)
	DeleteContact(ctx context.Context, arg db.DeleteContactParams) (int64, error)
	DeleteContacts(ctx context.Context, arg db.DeleteContactsParams) (int64, error)
	DeleteDialogFilter(ctx context.Context, arg db.DeleteDialogFilterParams) (int64, error)
	DeleteDialogFilterEntities(ctx context.Context, arg db.DeleteDialogFilterEntitiesParams) error
	DeleteDialogFilterPeers(ctx context.Context, arg db.DeleteDialogFilterPeersParams) error
	DeleteDialogForPeer(ctx context.Context, arg db.DeleteDialogForPeerParams) error
	DeleteDialogPinsForOwner(ctx context.Context, ownerID int64) error
	DeleteEmptySelfDialogForOwner(ctx context.Context, ownerID int64) error
	DeleteEncryptedEventsByQts(ctx context.Context, arg db.DeleteEncryptedEventsByQtsParams) ([]int64, error)
	DeleteExpiredChannelUsernameChanges(ctx context.Context, arg db.DeleteExpiredChannelUsernameChangesParams) error
	DeleteExpiredChatReadReceipts(ctx context.Context, lim int32) (int64, error)
	DeleteExpiredCodes(ctx context.Context) (int64, error)
	DeleteExpiredFileUploadGrants(ctx context.Context, arg db.DeleteExpiredFileUploadGrantsParams) error
	DeleteExpiredPhoneLookups(ctx context.Context, arg db.DeleteExpiredPhoneLookupsParams) error
	DeleteExpiredProfilePhotoDeleteOperations(ctx context.Context, userID int64) (int64, error)
	DeleteExpiredPublicSendCodeIPPhones(ctx context.Context, ipKey netip.Prefix) error
	DeleteExpiredSendCodeIPPhones(ctx context.Context, ipKey netip.Prefix) error
	DeleteExpiredServerLimitLeasesForSubject(ctx context.Context, arg db.DeleteExpiredServerLimitLeasesForSubjectParams) error
	DeleteExpiredUserStickerSetReports(ctx context.Context, batchSize int32) (int64, error)
	DeleteExpiredUsernameChanges(ctx context.Context, arg db.DeleteExpiredUsernameChangesParams) error
	DeleteExpiredUsernameLookups(ctx context.Context, arg db.DeleteExpiredUsernameLookupsParams) error
	DeleteHistoryBatch(ctx context.Context, arg db.DeleteHistoryBatchParams) ([]db.Message, error)
	DeleteHistoryRemaining(ctx context.Context, arg db.DeleteHistoryRemainingParams) (int64, error)
	DeleteInstalledUserStickerSet(ctx context.Context, setID int64) (int64, error)
	DeleteLastSeenPrivacyRuleUsers(ctx context.Context, ownerID int64) error
	DeleteNotifySettingsDifferenceCursor(ctx context.Context, authKeyID int64) error
	DeletePassword(ctx context.Context, userID int64) (int64, error)
	DeletePollVote(ctx context.Context, arg db.DeletePollVoteParams) error
	DeletePollVoteOptionsByVoter(ctx context.Context, arg db.DeletePollVoteOptionsByVoterParams) error
	DeleteReaction(ctx context.Context, arg db.DeleteReactionParams) error
	DeleteSRPChallengesForAuthKeys(ctx context.Context, authKeyIds []int64) (int64, error)
	DeleteServerLimitLease(ctx context.Context, arg db.DeleteServerLimitLeaseParams) (int64, error)
	DeleteUnassembledFile(ctx context.Context, arg db.DeleteUnassembledFileParams) (int64, error)
	DeleteUnreferencedFile(ctx context.Context, arg db.DeleteUnreferencedFileParams) (int64, error)
	DeleteUploadPartByKey(ctx context.Context, arg db.DeleteUploadPartByKeyParams) (int64, error)
	DeleteUserCreatedStickerSet(ctx context.Context, id int64) (int64, error)
	DeleteUserPhotosByIDs(ctx context.Context, arg db.DeleteUserPhotosByIDsParams) ([]int64, error)
	DialogFilterChangeAt(ctx context.Context, ownerID int64) (pgtype.Timestamptz, error)
	DialogFilterChannelMemberships(ctx context.Context, arg db.DialogFilterChannelMembershipsParams) ([]db.ChannelParticipant, error)
	DialogFilterChatMemberships(ctx context.Context, arg db.DialogFilterChatMembershipsParams) ([]int64, error)
	DialogFilterDefaultsSeeded(ctx context.Context, ownerID int64) (bool, error)
	DialogFilterExists(ctx context.Context, arg db.DialogFilterExistsParams) (bool, error)
	DialogFilterFolderCount(ctx context.Context, ownerID int64) (int32, error)
	DialogFilterState(ctx context.Context, ownerID int64) (db.UserDialogFilterState, error)
	DialogFilterStateForUpdate(ctx context.Context, ownerID int64) (db.UserDialogFilterState, error)
	DialogPinChangeAt(ctx context.Context, ownerID int64) (pgtype.Timestamptz, error)
	DialogPinDialogsForOwner(ctx context.Context, arg db.DialogPinDialogsForOwnerParams) ([]db.DialogPinDialogsForOwnerRow, error)
	DialogUnreadMarkChangesForOwnerSince(ctx context.Context, arg db.DialogUnreadMarkChangesForOwnerSinceParams) ([]db.DialogUnreadMarkChangesForOwnerSinceRow, error)
	DialogUnreadMarkChannelMember(ctx context.Context, arg db.DialogUnreadMarkChannelMemberParams) (bool, error)
	DialogUnreadMarkChatMember(ctx context.Context, arg db.DialogUnreadMarkChatMemberParams) (bool, error)
	DialogUnreadMarkCurrent(ctx context.Context, arg db.DialogUnreadMarkCurrentParams) (db.DialogUnreadMarkCurrentRow, error)
	DialogUnreadMarkStateForPeer(ctx context.Context, arg db.DialogUnreadMarkStateForPeerParams) (db.DialogUnreadMarkStateForPeerRow, error)
	DialogUnreadMarkTimestamp(ctx context.Context) (pgtype.Timestamptz, error)
	DialogUnreadMarkUserDialogExists(ctx context.Context, arg db.DialogUnreadMarkUserDialogExistsParams) (bool, error)
	DialogUnreadMarksForPeers(ctx context.Context, arg db.DialogUnreadMarksForPeersParams) ([]db.DialogUnreadMarksForPeersRow, error)
	DialogsCursorPageWithPins(ctx context.Context, arg db.DialogsCursorPageWithPinsParams) ([]db.DialogsCursorPageWithPinsRow, error)
	DialogsFirstPageWithPins(ctx context.Context, arg db.DialogsFirstPageWithPinsParams) ([]db.DialogsFirstPageWithPinsRow, error)
	DialogsForOwner(ctx context.Context, arg db.DialogsForOwnerParams) ([]db.Dialog, error)
	DiscardSecretChat(ctx context.Context, id int32) (db.SecretChat, error)
	DismissPeerSettingsBar(ctx context.Context, arg db.DismissPeerSettingsBarParams) (int64, error)
	DismissUserStickerSetReport(ctx context.Context, reportID int64) (int64, error)
	ElectServerAdministrator(ctx context.Context, userID *int64) (db.ServerAdministration, error)
	EncryptedEventsWindow(ctx context.Context, arg db.EncryptedEventsWindowParams) ([]db.EncryptedEvent, error)
	EnsureChannelState(ctx context.Context, channelID int64) error
	EnsureDialogFilterState(ctx context.Context, ownerID int64) error
	EnsureProfilePhotoState(ctx context.Context, userID int64) error
	EnsureSelfDialogForOwner(ctx context.Context, ownerID int64) error
	EnsureUpdateState(ctx context.Context, userID int64) error
	EntitledUserIDs(ctx context.Context, arg db.EntitledUserIDsParams) ([]any, error)
	ErasureEpochCompletionTotal(ctx context.Context) (int64, error)
	ErasureEpochLineageState(ctx context.Context, arg db.ErasureEpochLineageStateParams) (db.ErasureEpochLineageStateRow, error)
	ErasureEpochLineagesForEpoch(ctx context.Context, epoch int64) ([]db.ErasureEpoch, error)
	ErasureEpochMarkerTotal(ctx context.Context) (int64, error)
	ErasureFlushClaimByStream(ctx context.Context, arg db.ErasureFlushClaimByStreamParams) (db.ErasureFlushClaim, error)
	ErasureFlushClosedStreamByStream(ctx context.Context, arg db.ErasureFlushClosedStreamByStreamParams) (db.ErasureFlushClosedStream, error)
	ErasureFlushStreamConfirmations(ctx context.Context, arg db.ErasureFlushStreamConfirmationsParams) ([]db.ErasureFlushConfirmation, error)
	ErasureOutboxByOperationKey(ctx context.Context, operationKey []byte) (db.ErasureOutbox, error)
	ErasureOutboxStreamRecords(ctx context.Context, arg db.ErasureOutboxStreamRecordsParams) ([]db.ErasureOutbox, error)
	ErasureOutboxTotal(ctx context.Context) (int64, error)
	ErasureStreamCounterTotal(ctx context.Context) (int64, error)
	EvaluateLastSeenPrivacy(ctx context.Context, arg db.EvaluateLastSeenPrivacyParams) ([]db.EvaluateLastSeenPrivacyRow, error)
	EvaluateLastSeenPrivacyForViewer(ctx context.Context, arg db.EvaluateLastSeenPrivacyForViewerParams) ([]db.EvaluateLastSeenPrivacyForViewerRow, error)
	EventsSince(ctx context.Context, arg db.EventsSinceParams) ([]db.MessageEvent, error)
	EventsWindow(ctx context.Context, arg db.EventsWindowParams) ([]db.MessageEvent, error)
	ExistingFileIDs(ctx context.Context, ids []int64) ([]int64, error)
	ExistingOpenUserStickerSetReportTargets(ctx context.Context, arg db.ExistingOpenUserStickerSetReportTargetsParams) ([]db.ExistingOpenUserStickerSetReportTargetsRow, error)
	ExpireRegistrationInvite(ctx context.Context, handle string) (int64, error)
	ExpiredChannelMessageRandomIDs(ctx context.Context, arg db.ExpiredChannelMessageRandomIDsParams) ([]int64, error)
	ExpiredChannelPostCandidates(ctx context.Context, lim int32) ([]db.ExpiredChannelPostCandidatesRow, error)
	ExpiredChannelPostsForDelete(ctx context.Context, arg db.ExpiredChannelPostsForDeleteParams) ([]int64, error)
	ExpiredMessageCopyCandidates(ctx context.Context, lim int32) ([]db.ExpiredMessageCopyCandidatesRow, error)
	ExpiredMessageCopyRowsForDelete(ctx context.Context, arg db.ExpiredMessageCopyRowsForDeleteParams) ([]db.ExpiredMessageCopyRowsForDeleteRow, error)
	ExpiredMessageRandomIDs(ctx context.Context, arg db.ExpiredMessageRandomIDsParams) ([]int64, error)
	ExtendMessageDeleteReceiptRetention(ctx context.Context, arg db.ExtendMessageDeleteReceiptRetentionParams) (db.ExtendMessageDeleteReceiptRetentionRow, error)
	FileExistsForBlob(ctx context.Context, id int64) (bool, error)
	FileForDownload(ctx context.Context, arg db.FileForDownloadParams) (db.File, error)
	FileMediaRightsForPost(ctx context.Context, id int64) (db.FileMediaRightsForPostRow, error)
	FileOutstandingBytes(ctx context.Context, arg db.FileOutstandingBytesParams) (int64, error)
	FileUploadGrantCount(ctx context.Context, arg db.FileUploadGrantCountParams) (int64, error)
	FilesByIDs(ctx context.Context, ids []int64) ([]db.File, error)
	FinishBotUpdatePoll(ctx context.Context, arg db.FinishBotUpdatePollParams) (int64, error)
	FreshPhotoFileForAttach(ctx context.Context, arg db.FreshPhotoFileForAttachParams) (int64, error)
	GetAdminSession(ctx context.Context, sessionHash []byte) (db.GetAdminSessionRow, error)
	GetChannelByUsername(ctx context.Context, handle string) (db.Channel, error)
	GetChannelPinnedMessage(ctx context.Context, id int64) (*int32, error)
	GetChannelState(ctx context.Context, channelID int64) (db.ChannelState, error)
	GetChatPinnedMessage(ctx context.Context, id int64) (*int32, error)
	GetCodeByHash(ctx context.Context, codeHash string) (db.PhoneCode, error)
	GetCodeByHashAndPhone(ctx context.Context, arg db.GetCodeByHashAndPhoneParams) (db.GetCodeByHashAndPhoneRow, error)
	GetEarliestServerLimitLeaseExpiry(ctx context.Context, arg db.GetEarliestServerLimitLeaseExpiryParams) (pgtype.Timestamptz, error)
	GetEncryptedEvent(ctx context.Context, arg db.GetEncryptedEventParams) (db.EncryptedEvent, error)
	GetEncryptedEventByRandomID(ctx context.Context, arg db.GetEncryptedEventByRandomIDParams) (db.EncryptedEvent, error)
	GetEncryptedSendAnswer(ctx context.Context, arg db.GetEncryptedSendAnswerParams) (db.EncryptedSendAnswer, error)
	GetLastSeenPrivacyRule(ctx context.Context, ownerID int64) (string, error)
	GetLastSeenPrivacyRuleUsers(ctx context.Context, ownerID int64) ([]db.GetLastSeenPrivacyRuleUsersRow, error)
	GetLatestCode(ctx context.Context, phone string) (db.PhoneCode, error)
	GetProfilePhotoState(ctx context.Context, userID int64) (db.ProfilePhotoState, error)
	GetPublicSendCodeIPCallExpiry(ctx context.Context, ipKey netip.Prefix) (pgtype.Timestamptz, error)
	GetPublicSendCodeIPPhoneNextExpiry(ctx context.Context, ipKey netip.Prefix) (pgtype.Timestamptz, error)
	GetPublicSendCodeIPPhoneUsage(ctx context.Context, arg db.GetPublicSendCodeIPPhoneUsageParams) (db.GetPublicSendCodeIPPhoneUsageRow, error)
	GetRateLimitExpiresAt(ctx context.Context, arg db.GetRateLimitExpiresAtParams) (pgtype.Timestamptz, error)
	GetRateLimitState(ctx context.Context, arg db.GetRateLimitStateParams) (db.GetRateLimitStateRow, error)
	GetSecretChatByAdminRandomID(ctx context.Context, arg db.GetSecretChatByAdminRandomIDParams) (db.SecretChat, error)
	GetSendCodeIPCallExpiry(ctx context.Context, ipKey netip.Prefix) (pgtype.Timestamptz, error)
	GetSendCodeIPPhoneNextExpiry(ctx context.Context, ipKey netip.Prefix) (pgtype.Timestamptz, error)
	GetSendCodeIPPhoneUsage(ctx context.Context, arg db.GetSendCodeIPPhoneUsageParams) (db.GetSendCodeIPPhoneUsageRow, error)
	GetState(ctx context.Context, userID int64) (db.UpdateState, error)
	GetUserByUsername(ctx context.Context, handle string) (db.GetUserByUsernameRow, error)
	GetUserByUsernameWithLoginMode(ctx context.Context, handle string) (db.GetUserByUsernameWithLoginModeRow, error)
	GetUserLoginMode(ctx context.Context, id int64) (string, error)
	GetUsernameByHandle(ctx context.Context, handle string) (db.GetUsernameByHandleRow, error)
	GrantErasureFlushClaim(ctx context.Context, arg db.GrantErasureFlushClaimParams) (int64, error)
	HistoryPage(ctx context.Context, arg db.HistoryPageParams) ([]db.Message, error)
	HistoryPageAround(ctx context.Context, arg db.HistoryPageAroundParams) ([]db.Message, error)
	HistoryPageByDate(ctx context.Context, arg db.HistoryPageByDateParams) ([]db.Message, error)
	HistoryPageByDateAround(ctx context.Context, arg db.HistoryPageByDateAroundParams) ([]db.HistoryPageByDateAroundRow, error)
	HoldChannelUsername(ctx context.Context, arg db.HoldChannelUsernameParams) (string, error)
	HoldUserHandle(ctx context.Context, arg db.HoldUserHandleParams) ([]string, error)
	IncrementCodeAttempts(ctx context.Context, codeHash string) error
	IncrementMessageDeleteCapacityRefusal(ctx context.Context, ownerID int64) (int64, error)
	InitializeChannelPostExpiringSummaries(ctx context.Context, pChannelID int64) (bool, error)
	InitializeChannelPostSummaries(ctx context.Context, pChannelID int64) error
	InsertAdminSession(ctx context.Context, arg db.InsertAdminSessionParams) error
	InsertAdminStickerSetEvent(ctx context.Context, arg db.InsertAdminStickerSetEventParams) error
	InsertAlbumMessages(ctx context.Context, arg db.InsertAlbumMessagesParams) error
	InsertBlockedUser(ctx context.Context, arg db.InsertBlockedUserParams) (int64, error)
	InsertBotToken(ctx context.Context, arg db.InsertBotTokenParams) error
	InsertChannel(ctx context.Context, arg db.InsertChannelParams) (db.Channel, error)
	InsertChannelAlbumMessages(ctx context.Context, arg db.InsertChannelAlbumMessagesParams) error
	InsertChannelCreateMessage(ctx context.Context, arg db.InsertChannelCreateMessageParams) error
	InsertChannelDeletionJob(ctx context.Context, channelID int64) error
	InsertChannelEvent(ctx context.Context, arg db.InsertChannelEventParams) error
	InsertChannelHistoryTTLChangeMessage(ctx context.Context, arg db.InsertChannelHistoryTTLChangeMessageParams) error
	InsertChannelInvite(ctx context.Context, arg db.InsertChannelInviteParams) error
	InsertChannelMessage(ctx context.Context, arg db.InsertChannelMessageParams) error
	InsertChannelNewMessageEvents(ctx context.Context, arg db.InsertChannelNewMessageEventsParams) error
	InsertChannelParticipant(ctx context.Context, arg db.InsertChannelParticipantParams) error
	InsertChannelParticipantIfAbsent(ctx context.Context, arg db.InsertChannelParticipantIfAbsentParams) (int64, error)
	InsertChannelPhotoChangeMessage(ctx context.Context, arg db.InsertChannelPhotoChangeMessageParams) error
	InsertChannelPollMessage(ctx context.Context, arg db.InsertChannelPollMessageParams) (int64, error)
	InsertChannelReadStateForNewMember(ctx context.Context, arg db.InsertChannelReadStateForNewMemberParams) error
	InsertChannelState(ctx context.Context, channelID int64) error
	InsertChannelTitleChangeMessage(ctx context.Context, arg db.InsertChannelTitleChangeMessageParams) error
	InsertChannelUsernameChange(ctx context.Context, channelID int64) error
	InsertChat(ctx context.Context, arg db.InsertChatParams) (db.Chat, error)
	InsertChatAdminEvent(ctx context.Context, arg db.InsertChatAdminEventParams) (db.ChatAdminEvent, error)
	InsertChatParticipant(ctx context.Context, arg db.InsertChatParticipantParams) error
	InsertChatParticipantIfAbsent(ctx context.Context, arg db.InsertChatParticipantIfAbsentParams) (int64, error)
	InsertChatRemovalEvent(ctx context.Context, arg db.InsertChatRemovalEventParams) (db.ChatRemovalEvent, error)
	InsertCode(ctx context.Context, arg db.InsertCodeParams) error
	InsertContact(ctx context.Context, arg db.InsertContactParams) (int64, error)
	InsertDialogFilter(ctx context.Context, arg db.InsertDialogFilterParams) error
	InsertDialogFilterEntity(ctx context.Context, arg db.InsertDialogFilterEntityParams) error
	InsertDialogFilterPeer(ctx context.Context, arg db.InsertDialogFilterPeerParams) error
	InsertDialogPin(ctx context.Context, arg db.InsertDialogPinParams) error
	InsertEncryptedEvent(ctx context.Context, arg db.InsertEncryptedEventParams) (db.EncryptedEvent, error)
	InsertEncryptedSendAnswer(ctx context.Context, arg db.InsertEncryptedSendAnswerParams) (db.EncryptedSendAnswer, error)
	InsertErasureEpochCompletion(ctx context.Context, arg db.InsertErasureEpochCompletionParams) error
	InsertErasureEpochMarker(ctx context.Context, arg db.InsertErasureEpochMarkerParams) error
	InsertErasureOutboxRecord(ctx context.Context, arg db.InsertErasureOutboxRecordParams) error
	InsertEvent(ctx context.Context, arg db.InsertEventParams) error
	InsertFile(ctx context.Context, arg db.InsertFileParams) (db.File, error)
	InsertFileUploadGrant(ctx context.Context, arg db.InsertFileUploadGrantParams) error
	InsertLastSeenPrivacyAllowedUsers(ctx context.Context, arg db.InsertLastSeenPrivacyAllowedUsersParams) error
	InsertLastSeenPrivacyDisallowedUsers(ctx context.Context, arg db.InsertLastSeenPrivacyDisallowedUsersParams) error
	InsertMessage(ctx context.Context, arg db.InsertMessageParams) error
	InsertMessageDeleteNoChangeReceipt(ctx context.Context, arg db.InsertMessageDeleteNoChangeReceiptParams) (db.MessageDeleteReceipt, error)
	InsertMessageDeletePendingReceipt(ctx context.Context, arg db.InsertMessageDeletePendingReceiptParams) (db.MessageDeleteReceipt, error)
	InsertNewMessageEvents(ctx context.Context, arg db.InsertNewMessageEventsParams) error
	InsertPasswordIfAbsent(ctx context.Context, arg db.InsertPasswordIfAbsentParams) (int64, error)
	InsertPhoneLookup(ctx context.Context, arg db.InsertPhoneLookupParams) error
	InsertPhotoDerivative(ctx context.Context, arg db.InsertPhotoDerivativeParams) error
	InsertPoll(ctx context.Context, arg db.InsertPollParams) (db.Poll, error)
	InsertPollMessageCopy(ctx context.Context, arg db.InsertPollMessageCopyParams) (int64, error)
	InsertPollOption(ctx context.Context, arg db.InsertPollOptionParams) error
	InsertPollVote(ctx context.Context, arg db.InsertPollVoteParams) error
	InsertPollVoteOption(ctx context.Context, arg db.InsertPollVoteOptionParams) error
	InsertProfilePhotoDeleteOperation(ctx context.Context, arg db.InsertProfilePhotoDeleteOperationParams) (int64, error)
	InsertProfileUploadReceipt(ctx context.Context, arg db.InsertProfileUploadReceiptParams) (db.ProfileUploadReceipt, error)
	InsertPublicSendCodeIPPhone(ctx context.Context, arg db.InsertPublicSendCodeIPPhoneParams) error
	InsertRegistrationInvite(ctx context.Context, arg db.InsertRegistrationInviteParams) (db.InsertRegistrationInviteRow, error)
	InsertSavedGIF(ctx context.Context, arg db.InsertSavedGIFParams) (int64, error)
	InsertSecretChat(ctx context.Context, arg db.InsertSecretChatParams) (db.SecretChat, error)
	InsertSendCodeIPPhone(ctx context.Context, arg db.InsertSendCodeIPPhoneParams) error
	InsertServerLimitLease(ctx context.Context, arg db.InsertServerLimitLeaseParams) (int64, error)
	InsertUser(ctx context.Context, phone *string) (int64, error)
	InsertUserCreatedStickerSetItem(ctx context.Context, arg db.InsertUserCreatedStickerSetItemParams) (int64, error)
	InsertUserPhoto(ctx context.Context, arg db.InsertUserPhotoParams) (db.UserPhoto, error)
	InsertUserRegistrationInvite(ctx context.Context, arg db.InsertUserRegistrationInviteParams) (db.InsertUserRegistrationInviteRow, error)
	InsertUserStickerSetReport(ctx context.Context, arg db.InsertUserStickerSetReportParams) error
	InsertUsernameChange(ctx context.Context, userID int64) error
	InsertUsernameLookup(ctx context.Context, arg db.InsertUsernameLookupParams) error
	InstallStickerSet(ctx context.Context, arg db.InstallStickerSetParams) (int64, error)
	InstalledStickerSetCount(ctx context.Context, userID int64) (int64, error)
	IsBlocked(ctx context.Context, arg db.IsBlockedParams) (bool, error)
	IsChannelMember(ctx context.Context, arg db.IsChannelMemberParams) (bool, error)
	IsChatMember(ctx context.Context, arg db.IsChatMemberParams) (bool, error)
	IsPublicChannelReader(ctx context.Context, arg db.IsPublicChannelReaderParams) (bool, error)
	IsServerAdministrator(ctx context.Context, userID *int64) (bool, error)
	ListContacts(ctx context.Context, ownerID int64) ([]db.ListContactsRow, error)
	ListDialogFilterEntities(ctx context.Context, ownerID int64) ([]db.UserDialogFilterEntity, error)
	ListDialogFilterPeers(ctx context.Context, ownerID int64) ([]db.UserDialogFilterPeer, error)
	ListDialogFilters(ctx context.Context, ownerID int64) ([]db.UserDialogFilter, error)
	ListDialogPins(ctx context.Context, ownerID int64) ([]db.ListDialogPinsRow, error)
	ListRegistrationInvitees(ctx context.Context, inviterUserID int64) ([]db.ListRegistrationInviteesRow, error)
	ListRegistrationInvites(ctx context.Context) ([]db.ListRegistrationInvitesRow, error)
	ListUserRegistrationInvitesAt(ctx context.Context, arg db.ListUserRegistrationInvitesAtParams) ([]db.ListUserRegistrationInvitesAtRow, error)
	MessageLocalIDsForOwner(ctx context.Context, ownerID int64) ([]int64, error)
	LiveUserIDs(ctx context.Context, ids []int64) ([]int64, error)
	LivePartKeys(ctx context.Context, keys []string) ([]string, error)
	LiveProfilePhotosForDeletion(ctx context.Context, arg db.LiveProfilePhotosForDeletionParams) ([]int64, error)
	LockAuthKeyForPromotion(ctx context.Context, id int64) (int64, error)
	LockAuthKeyForResetAuthorization(ctx context.Context, arg db.LockAuthKeyForResetAuthorizationParams) (int64, error)
	LockChannel(ctx context.Context, id int64) (db.Channel, error)
	LockChannelForReaction(ctx context.Context, channelID int64) (int64, error)
	LockFilesForReference(ctx context.Context, ids []int64) ([]int64, error)
	LockLiveUsers(ctx context.Context, ids []int64) ([]int64, error)
	LockChannelInvites(ctx context.Context, channelID int64) ([]string, error)
	LockChannelState(ctx context.Context, channelID int64) (db.ChannelState, error)
	LockChannelStateForPostSummaryInitialization(ctx context.Context, channelID int64) (int64, error)
	LockFileForErase(ctx context.Context, id int64) (db.LockFileForEraseRow, error)
	LockFileForUploadGrantCleanup(ctx context.Context, id int64) (int64, error)
	LockLiveUserStickerSet(ctx context.Context, id int64) (int64, error)
	LockLiveUserStickerSetReportTargets(ctx context.Context, setIds []int64) ([]int64, error)
	LockMessageCopiesForSearchPostings(ctx context.Context, arg db.LockMessageCopiesForSearchPostingsParams) ([]db.LockMessageCopiesForSearchPostingsRow, error)
	LockMessageSearchPostingDialogBuckets(ctx context.Context, arg db.LockMessageSearchPostingDialogBucketsParams) (bool, error)
	LockMessageSearchUnreadyDialog(ctx context.Context, arg db.LockMessageSearchUnreadyDialogParams) (int64, error)
	LockOwnedLiveUserStickerSet(ctx context.Context, arg db.LockOwnedLiveUserStickerSetParams) (db.UserCreatedStickerSet, error)
	LockOwnedLiveUserStickerSetBySticker(ctx context.Context, arg db.LockOwnedLiveUserStickerSetByStickerParams) (db.UserCreatedStickerSet, error)
	LockPhotoFileForAttach(ctx context.Context, arg db.LockPhotoFileForAttachParams) (int64, error)
	LockProfilePhotoState(ctx context.Context, userID int64) (db.ProfilePhotoState, error)
	LockProfileUploadReceipt(ctx context.Context, arg db.LockProfileUploadReceiptParams) (db.ProfileUploadReceipt, error)
	LockProfileUploadReceiptsForDeletion(ctx context.Context, arg db.LockProfileUploadReceiptsForDeletionParams) ([]db.LockProfileUploadReceiptsForDeletionRow, error)
	LockRegistrationInvite(ctx context.Context, id int64) (int64, error)
	LockServerAdministration(ctx context.Context) ([]db.ServerAdministration, error)
	LockUnboundAuthKey(ctx context.Context, id int64) (int64, error)
	LockUpdateState(ctx context.Context, userID int64) (int64, error)
	LockUploadGrants(ctx context.Context, arg db.LockUploadGrantsParams) ([]int64, error)
	LockUserStickerSetOwner(ctx context.Context, id int64) (int64, error)
	MarkChannelDeleted(ctx context.Context, id int64) (int64, error)
	MarkChannelPostSummariesNotReady(ctx context.Context, channelID int64) error
	MarkChatRemovalEventsDeliveredForAuthKey(ctx context.Context, arg db.MarkChatRemovalEventsDeliveredForAuthKeyParams) error
	MarkChatRemovalEventsIssuedForAuthKey(ctx context.Context, arg db.MarkChatRemovalEventsIssuedForAuthKeyParams) error
	MarkCloudDraftChanged(ctx context.Context, arg db.MarkCloudDraftChangedParams) error
	MarkDialogFilterDefaultsSeeded(ctx context.Context, ownerID int64) error
	MarkDialogPinsChanged(ctx context.Context, ownerID int64) error
	MarkFileStored(ctx context.Context, id int64) (int64, error)
	MarkMessageSearchDialogReady(ctx context.Context, arg db.MarkMessageSearchDialogReadyParams) error
	MarkPhotoFileStored(ctx context.Context, arg db.MarkPhotoFileStoredParams) (int64, error)
	MaxChatReadMessageID(ctx context.Context, arg db.MaxChatReadMessageIDParams) (int64, error)
	MaxFileID(ctx context.Context) (int64, error)
	MediaErasureScan(ctx context.Context, arg db.MediaErasureScanParams) ([]db.MediaErasureScanRow, error)
	MemberChannelIDs(ctx context.Context, userID int64) ([]int64, error)
	MessageByOwnerLocal(ctx context.Context, arg db.MessageByOwnerLocalParams) (db.Message, error)
	MessageByRandomID(ctx context.Context, arg db.MessageByRandomIDParams) (db.Message, error)
	MessageDeleteCapacityRefusalByOwner(ctx context.Context, ownerID int64) (int64, error)
	MessageDeleteReceiptByOwnerIdentity(ctx context.Context, arg db.MessageDeleteReceiptByOwnerIdentityParams) (db.MessageDeleteReceipt, error)
	MessageDeleteReceiptForLookup(ctx context.Context, arg db.MessageDeleteReceiptForLookupParams) (db.MessageDeleteReceiptForLookupRow, error)
	MessageDeleteReceiptOwnerCount(ctx context.Context, ownerID int64) (int64, error)
	MessageDeleteReceiptRetentionEligible(ctx context.Context, arg db.MessageDeleteReceiptRetentionEligibleParams) (bool, error)
	MessageRandomIDExpired(ctx context.Context, arg db.MessageRandomIDExpiredParams) (bool, error)
	MessageReactionListForOwner(ctx context.Context, arg db.MessageReactionListForOwnerParams) ([]db.MessageReactionListForOwnerRow, error)
	MessageSearchDialogReady(ctx context.Context, arg db.MessageSearchDialogReadyParams) (bool, error)
	MessageSearchUnreadyDialogs(ctx context.Context, batchSize int32) ([]db.MessageSearchUnreadyDialogsRow, error)
	MessagesByFanout(ctx context.Context, fanoutID int64) ([]db.Message, error)
	MessagesByOwnerLocalIDs(ctx context.Context, arg db.MessagesByOwnerLocalIDsParams) ([]db.Message, error)
	MessagesByOwnerLocals(ctx context.Context, arg db.MessagesByOwnerLocalsParams) ([]db.Message, error)
	MessagesByRandomIDs(ctx context.Context, arg db.MessagesByRandomIDsParams) ([]db.Message, error)
	NewChannelPostPts(ctx context.Context, arg db.NewChannelPostPtsParams) (int64, error)
	NewMessagePts(ctx context.Context, arg db.NewMessagePtsParams) (int64, error)
	NextChannelDeletionJob(ctx context.Context) (db.NextChannelDeletionJobRow, error)
	NextFanoutID(ctx context.Context) (int64, error)
	NextSecretChatID(ctx context.Context) (int64, error)
	NotifySettingsChangesForOwnerSince(ctx context.Context, arg db.NotifySettingsChangesForOwnerSinceParams) ([]db.NotifySettingsChangesForOwnerSinceRow, error)
	NotifySettingsDifferenceCursorByAuthKey(ctx context.Context, authKeyID int64) (db.NotifySettingsDifferenceCursorByAuthKeyRow, error)
	NotifySettingsExceptions(ctx context.Context, arg db.NotifySettingsExceptionsParams) ([]db.NotifySettingsExceptionsRow, error)
	NotifySettingsForKey(ctx context.Context, arg db.NotifySettingsForKeyParams) (db.NotifySettingsForKeyRow, error)
	NotifySettingsForVisibleKey(ctx context.Context, arg db.NotifySettingsForVisibleKeyParams) (db.NotifySettingsForVisibleKeyRow, error)
	NotifySettingsForVisiblePeers(ctx context.Context, ownerID int64) ([]db.NotifySettingsForVisiblePeersRow, error)
	NotifySettingsInheritedMutePeers(ctx context.Context, arg db.NotifySettingsInheritedMutePeersParams) ([]db.NotifySettingsInheritedMutePeersRow, error)
	NotifySettingsTimestamp(ctx context.Context) (pgtype.Timestamptz, error)
	OwnedMessageDate(ctx context.Context, arg db.OwnedMessageDateParams) (pgtype.Timestamptz, error)
	OwnedMessagesByLocalIDs(ctx context.Context, arg db.OwnedMessagesByLocalIDsParams) ([]db.Message, error)
	OwnedUploadGrantFileIDs(ctx context.Context, arg db.OwnedUploadGrantFileIDsParams) ([]int64, error)
	PasswordByUser(ctx context.Context, userID int64) (db.UserPassword, error)
	PasswordForAuthenticationByUser(ctx context.Context, userID int64) (db.PasswordForAuthenticationByUserRow, error)
	PeerChannelDialogsForOwner(ctx context.Context, arg db.PeerChannelDialogsForOwnerParams) ([]db.PeerChannelDialogsForOwnerRow, error)
	PeerDialogExists(ctx context.Context, arg db.PeerDialogExistsParams) (bool, error)
	PeerDialogsForOwner(ctx context.Context, arg db.PeerDialogsForOwnerParams) ([]db.Dialog, error)
	PeerSettingsBarDismissed(ctx context.Context, arg db.PeerSettingsBarDismissedParams) (bool, error)
	PendingLoginByID(ctx context.Context, arg db.PendingLoginByIDParams) (db.PendingLoginByIDRow, error)
	PermanentAuthKeyValue(ctx context.Context, id int64) ([]byte, error)
	PhotoDerivativeChunkForDownload(ctx context.Context, arg db.PhotoDerivativeChunkForDownloadParams) ([]byte, error)
	PhotoDerivativeForDownload(ctx context.Context, arg db.PhotoDerivativeForDownloadParams) (db.PhotoDerivativeForDownloadRow, error)
	PhotoDerivativesByFileIDs(ctx context.Context, ids []int64) ([]db.PhotoDerivativesByFileIDsRow, error)
	PollByChannelMessage(ctx context.Context, arg db.PollByChannelMessageParams) (db.Poll, error)
	PollByCreatorRandomID(ctx context.Context, arg db.PollByCreatorRandomIDParams) (db.Poll, error)
	PollByIDForUpdate(ctx context.Context, id int64) (db.Poll, error)
	PollsByIDsForUpdate(ctx context.Context, ids []int64) ([]int64, error)
	PollByMessage(ctx context.Context, arg db.PollByMessageParams) (db.Poll, error)
	PollChannelMessageForViewer(ctx context.Context, arg db.PollChannelMessageForViewerParams) (db.PollChannelMessageForViewerRow, error)
	PollIDsForMessageCopies(ctx context.Context, arg db.PollIDsForMessageCopiesParams) ([]int64, error)
	PollIsClosed(ctx context.Context, id int64) (bool, error)
	PollMessageCopiesByOwnerLocalIDs(ctx context.Context, arg db.PollMessageCopiesByOwnerLocalIDsParams) ([]int64, error)
	PollMessageForOwner(ctx context.Context, arg db.PollMessageForOwnerParams) (db.PollMessageForOwnerRow, error)
	PollOptionExists(ctx context.Context, arg db.PollOptionExistsParams) (bool, error)
	PollOptionResults(ctx context.Context, arg db.PollOptionResultsParams) ([]db.PollOptionResultsRow, error)
	PollOptionResultsByPolls(ctx context.Context, arg db.PollOptionResultsByPollsParams) ([]db.PollOptionResultsByPollsRow, error)
	PollVoteByVoter(ctx context.Context, arg db.PollVoteByVoterParams) (db.PollVote, error)
	PollVoteOptionsByVoter(ctx context.Context, arg db.PollVoteOptionsByVoterParams) ([][]byte, error)
	PollVoterCount(ctx context.Context, pollID int64) (int64, error)
	PollVoterCountForOption(ctx context.Context, arg db.PollVoterCountForOptionParams) (int64, error)
	PollVotersPage(ctx context.Context, arg db.PollVotersPageParams) ([]db.PollVotersPageRow, error)
	PollsByChannelMessages(ctx context.Context, arg db.PollsByChannelMessagesParams) ([]db.PollsByChannelMessagesRow, error)
	ProfileFileForOwner(ctx context.Context, arg db.ProfileFileForOwnerParams) (db.ProfileFileForOwnerRow, error)
	ProfilePhotoDeleteOperation(ctx context.Context, arg db.ProfilePhotoDeleteOperationParams) (int64, error)
	ProfilePhotoDerivativeChunkForDownload(ctx context.Context, arg db.ProfilePhotoDerivativeChunkForDownloadParams) ([]byte, error)
	ProfilePhotoDerivativeForDownload(ctx context.Context, arg db.ProfilePhotoDerivativeForDownloadParams) (db.ProfilePhotoDerivativeForDownloadRow, error)
	ProfilePhotoForDownload(ctx context.Context, arg db.ProfilePhotoForDownloadParams) (db.File, error)
	ProfilePhotosByOwner(ctx context.Context, arg db.ProfilePhotosByOwnerParams) ([]db.ProfilePhotosByOwnerRow, error)
	ProfileUploadReceipt(ctx context.Context, arg db.ProfileUploadReceiptParams) (db.ProfileUploadReceipt, error)
	PromotePendingUser(ctx context.Context, arg db.PromotePendingUserParams) (int64, error)
	PublicChannelForReader(ctx context.Context, arg db.PublicChannelForReaderParams) (db.PublicChannelForReaderRow, error)
	PruneChatRemovalClientStateHistoryForAuthKey(ctx context.Context, arg db.PruneChatRemovalClientStateHistoryForAuthKeyParams) error
	PruneNotifySettingsForOwner(ctx context.Context, ownerID int64) error
	ReactionsByMessage(ctx context.Context, arg db.ReactionsByMessageParams) ([]db.MessageReaction, error)
	ReactionsByMessages(ctx context.Context, arg db.ReactionsByMessagesParams) ([]db.MessageReaction, error)
	ReactivateUserCreatedStickerSetItem(ctx context.Context, arg db.ReactivateUserCreatedStickerSetItemParams) (int64, error)
	ReadMarkers(ctx context.Context, arg db.ReadMarkersParams) (db.ReadMarkersRow, error)
	RefreshDialogSummaryAfterDelete(ctx context.Context, arg db.RefreshDialogSummaryAfterDeleteParams) error
	RefundRateLimit(ctx context.Context, arg db.RefundRateLimitParams) error
	RegistrationInviteBySecretDigestForUpdate(ctx context.Context, arg db.RegistrationInviteBySecretDigestForUpdateParams) (db.RegistrationInviteBySecretDigestForUpdateRow, error)
	RegistrationInviteForRedeemer(ctx context.Context, redeemerUserID int64) (*int64, error)
	ReleaseUsername(ctx context.Context, arg db.ReleaseUsernameParams) (int64, error)
	ReleaseUsernameByOwner(ctx context.Context, arg db.ReleaseUsernameByOwnerParams) (int64, error)
	RemoveEligibleMessageDeleteReceipt(ctx context.Context, arg db.RemoveEligibleMessageDeleteReceiptParams) (int64, error)
	RemoveProfilePhotoStateEntries(ctx context.Context, arg db.RemoveProfilePhotoStateEntriesParams) (db.ProfilePhotoState, error)
	RenameUserCreatedStickerSet(ctx context.Context, arg db.RenameUserCreatedStickerSetParams) (int64, error)
	RenewServerLimitLease(ctx context.Context, arg db.RenewServerLimitLeaseParams) (int64, error)
	ReserveChatRemovalDifferenceStateDateForAuthKey(ctx context.Context, arg db.ReserveChatRemovalDifferenceStateDateForAuthKeyParams) (int64, error)
	ResetAuthorization(ctx context.Context, arg db.ResetAuthorizationParams) (int64, error)
	RevokeAllChannelInvites(ctx context.Context, channelID int64) (int64, error)
	RevokeBotToken(ctx context.Context, userID int64) (int64, error)
	RevokeChannelInvite(ctx context.Context, arg db.RevokeChannelInviteParams) (int64, error)
	RevokeErasedUserRegistrationInvites(ctx context.Context, inviterUserID int64) error
	RevokeHandleRegistrationInvites(ctx context.Context, handle string) error
	RevokeRegistrationInvite(ctx context.Context, id int64) (int64, error)
	RevokeUserRegistrationInvite(ctx context.Context, arg db.RevokeUserRegistrationInviteParams) (int64, error)
	RevokeUserRegistrationInvites(ctx context.Context, inviterUserID int64) (int64, error)
	ReplaceRateLimitState(ctx context.Context, arg db.ReplaceRateLimitStateParams) error
	RotateBotToken(ctx context.Context, arg db.RotateBotTokenParams) (int64, error)
	SaveAuthKey(ctx context.Context, arg db.SaveAuthKeyParams) error
	SaveTemporaryAuthKey(ctx context.Context, arg db.SaveTemporaryAuthKeyParams) error
	SavedGIFs(ctx context.Context, arg db.SavedGIFsParams) ([]db.File, error)
	SearchChannelPostsPage(ctx context.Context, arg db.SearchChannelPostsPageParams) ([]db.SearchChannelPostsPageRow, error)
	SearchContactsByName(ctx context.Context, arg db.SearchContactsByNameParams) ([]db.SearchContactsByNameRow, error)
	SearchFilteredChannelPostsPage(ctx context.Context, arg db.SearchFilteredChannelPostsPageParams) ([]db.SearchFilteredChannelPostsPageRow, error)
	SearchFilteredMessagesPage(ctx context.Context, arg db.SearchFilteredMessagesPageParams) ([]db.Message, error)
	SearchFilteredMessagesPageAround(ctx context.Context, arg db.SearchFilteredMessagesPageAroundParams) ([]db.Message, error)
	SearchGlobalDocuments(ctx context.Context, arg db.SearchGlobalDocumentsParams) ([]db.SearchGlobalDocumentsRow, error)
	SearchGlobalGifs(ctx context.Context, arg db.SearchGlobalGifsParams) ([]db.SearchGlobalGifsRow, error)
	SearchGlobalLinks(ctx context.Context, arg db.SearchGlobalLinksParams) ([]db.SearchGlobalLinksRow, error)
	SearchGlobalMediaMessages(ctx context.Context, arg db.SearchGlobalMediaMessagesParams) ([]db.Message, error)
	SearchGlobalMediaPosts(ctx context.Context, arg db.SearchGlobalMediaPostsParams) ([]db.SearchGlobalMediaPostsRow, error)
	SearchGlobalMediaText(ctx context.Context, arg db.SearchGlobalMediaTextParams) ([]db.SearchGlobalMediaTextRow, error)
	SearchGlobalMusic(ctx context.Context, arg db.SearchGlobalMusicParams) ([]db.SearchGlobalMusicRow, error)
	SearchGlobalPage(ctx context.Context, arg db.SearchGlobalPageParams) ([]db.SearchGlobalPageRow, error)
	SearchGlobalPhotoVideos(ctx context.Context, arg db.SearchGlobalPhotoVideosParams) ([]db.SearchGlobalPhotoVideosRow, error)
	SearchGlobalVoices(ctx context.Context, arg db.SearchGlobalVoicesParams) ([]db.SearchGlobalVoicesRow, error)
	SearchMemberChannels(ctx context.Context, arg db.SearchMemberChannelsParams) ([]db.SearchMemberChannelsRow, error)
	SearchMessages(ctx context.Context, arg db.SearchMessagesParams) ([]db.Message, error)
	SearchMessagesByPostings(ctx context.Context, arg db.SearchMessagesByPostingsParams) ([]db.Message, error)
	SearchPinnedChannelPostForMember(ctx context.Context, arg db.SearchPinnedChannelPostForMemberParams) ([]db.SearchPinnedChannelPostForMemberRow, error)
	SearchPinnedChatMessageForOwner(ctx context.Context, arg db.SearchPinnedChatMessageForOwnerParams) ([]db.Message, error)
	SearchPublicChannels(ctx context.Context, arg db.SearchPublicChannelsParams) ([]db.SearchPublicChannelsRow, error)
	SearchResultsCalendarCount(ctx context.Context, arg db.SearchResultsCalendarCountParams) (int64, error)
	SearchResultsCalendarPage(ctx context.Context, arg db.SearchResultsCalendarPageParams) ([]db.Message, error)
	SearchResultsCalendarPeriods(ctx context.Context, arg db.SearchResultsCalendarPeriodsParams) ([]db.SearchResultsCalendarPeriodsRow, error)
	SecretChatByID(ctx context.Context, id int32) (db.SecretChat, error)
	SecretChatsAfterPosition(ctx context.Context, arg db.SecretChatsAfterPositionParams) ([]db.SecretChat, error)
	SecretChatsFromDate(ctx context.Context, arg db.SecretChatsFromDateParams) ([]db.SecretChat, error)
	SelectProfilePhoto(ctx context.Context, arg db.SelectProfilePhotoParams) (db.ProfilePhotoState, error)
	SetAuthorizationTTLDays(ctx context.Context, arg db.SetAuthorizationTTLDaysParams) (int64, error)
	SetChannelAbout(ctx context.Context, arg db.SetChannelAboutParams) (db.Channel, error)
	SetChannelAvailableReactions(ctx context.Context, arg db.SetChannelAvailableReactionsParams) error
	SetChannelCurrentPhoto(ctx context.Context, arg db.SetChannelCurrentPhotoParams) (db.Channel, error)
	SetChannelDefaultBannedRights(ctx context.Context, arg db.SetChannelDefaultBannedRightsParams) (db.Channel, error)
	SetChannelHistoryTTL(ctx context.Context, arg db.SetChannelHistoryTTLParams) (db.Channel, error)
	SetChannelMessageEditDate(ctx context.Context, arg db.SetChannelMessageEditDateParams) (int64, error)
	SetChannelPinnedMessage(ctx context.Context, arg db.SetChannelPinnedMessageParams) (db.Channel, error)
	SetChannelPreHistoryHidden(ctx context.Context, arg db.SetChannelPreHistoryHiddenParams) (db.Channel, error)
	SetChannelSignatures(ctx context.Context, arg db.SetChannelSignaturesParams) (db.Channel, error)
	SetChannelSlowMode(ctx context.Context, arg db.SetChannelSlowModeParams) (db.Channel, error)
	SetChannelTitle(ctx context.Context, arg db.SetChannelTitleParams) (db.Channel, error)
	SetChannelUsername(ctx context.Context, arg db.SetChannelUsernameParams) (int64, error)
	SetChatAbout(ctx context.Context, arg db.SetChatAboutParams) error
	SetChatAvailableReactions(ctx context.Context, arg db.SetChatAvailableReactionsParams) error
	SetChatCurrentPhoto(ctx context.Context, arg db.SetChatCurrentPhotoParams) (db.Chat, error)
	SetChatDefaultBannedRights(ctx context.Context, arg db.SetChatDefaultBannedRightsParams) (db.Chat, error)
	SetChatHistoryTTL(ctx context.Context, arg db.SetChatHistoryTTLParams) (db.Chat, error)
	SetChatParticipantAdmin(ctx context.Context, arg db.SetChatParticipantAdminParams) (int64, error)
	SetChatPinnedMessage(ctx context.Context, arg db.SetChatPinnedMessageParams) (db.Chat, error)
	SetChatTitle(ctx context.Context, arg db.SetChatTitleParams) (db.Chat, error)
	SetCodeByHashAndPhone(ctx context.Context, arg db.SetCodeByHashAndPhoneParams) (int64, error)
	SetDeleted(ctx context.Context, arg db.SetDeletedParams) (int64, error)
	SetEditedText(ctx context.Context, arg db.SetEditedTextParams) error
	SetEditedTextWithEntities(ctx context.Context, arg db.SetEditedTextWithEntitiesParams) error
	SetFileContentSHA256(ctx context.Context, arg db.SetFileContentSHA256Params) error
	SetInstalledStickerSetPositions(ctx context.Context, arg db.SetInstalledStickerSetPositionsParams) (int64, error)
	SetPendingUser(ctx context.Context, arg db.SetPendingUserParams) (db.SetPendingUserRow, error)
	SetProfileUploadReceiptFile(ctx context.Context, arg db.SetProfileUploadReceiptFileParams) (int64, error)
	SetUserCreatedStickerSetItemPosition(ctx context.Context, arg db.SetUserCreatedStickerSetItemPositionParams) (int64, error)
	SetUserEmojiStatus(ctx context.Context, arg db.SetUserEmojiStatusParams) (int64, error)
	SetUserHistoryTTL(ctx context.Context, arg db.SetUserHistoryTTLParams) error
	SetUserStatus(ctx context.Context, arg db.SetUserStatusParams) (int64, error)
	SetUserStatusAt(ctx context.Context, arg db.SetUserStatusAtParams) (int64, error)
	SetUsername(ctx context.Context, arg db.SetUsernameParams) (int64, error)
	ShiftUserCreatedStickerSetItemPositions(ctx context.Context, arg db.ShiftUserCreatedStickerSetItemPositionsParams) (int64, error)
	StartBotUpdatePoll(ctx context.Context, arg db.StartBotUpdatePollParams) (db.StartBotUpdatePollRow, error)
	StickerFilesForOwner(ctx context.Context, arg db.StickerFilesForOwnerParams) ([]db.StickerFilesForOwnerRow, error)
	StickerFilesForUserSet(ctx context.Context, arg db.StickerFilesForUserSetParams) ([]db.StickerFilesForUserSetRow, error)
	StickerSetsByOwner(ctx context.Context, userID int64) ([]db.StickerSetsByOwnerRow, error)
	SweepExpiredAdminSessions(ctx context.Context) (int64, error)
	SweepExpiredAuthorizationBatch(ctx context.Context, batch int32) ([]db.SweepExpiredAuthorizationBatchRow, error)
	SweepExpiredPublicSendCodeIPCalls(ctx context.Context) (int64, error)
	SweepExpiredPublicSendCodeIPPhones(ctx context.Context) (int64, error)
	SweepExpiredPublicSignInFailCalls(ctx context.Context) (int64, error)
	SweepExpiredRateLimits(ctx context.Context) (int64, error)
	SweepExpiredSRPChallenges(ctx context.Context, lim int32) (int64, error)
	SweepExpiredSendCodeIPCalls(ctx context.Context) (int64, error)
	SweepExpiredSendCodeIPPhones(ctx context.Context) (int64, error)
	SweepExpiredServerLimitLeases(ctx context.Context) (int64, error)
	SweepExpiredSignInFailCalls(ctx context.Context) (int64, error)
	SweepExpiredTemporaryAuthKeyBatch(ctx context.Context, batch int32) (int64, error)
	SweepNeverBoundAuthKeyBatch(ctx context.Context, arg db.SweepNeverBoundAuthKeyBatchParams) (int64, error)
	TakeOverErasureFlushClaim(ctx context.Context, arg db.TakeOverErasureFlushClaimParams) (db.TakeOverErasureFlushClaimRow, error)
	TakedownUserStickerSetFiles(ctx context.Context, setID int64) ([]db.TakedownUserStickerSetFilesRow, error)
	TerminalizeProfileUploadReceiptsForDeletion(ctx context.Context, arg db.TerminalizeProfileUploadReceiptsForDeletionParams) (int64, error)
	TombstoneChannelMessage(ctx context.Context, arg db.TombstoneChannelMessageParams) (int64, error)
	TombstoneDeletedChannelPosts(ctx context.Context, arg db.TombstoneDeletedChannelPostsParams) (int64, error)
	TombstoneUser(ctx context.Context, arg db.TombstoneUserParams) (int64, error)
	TouchAccountActivity(ctx context.Context, userID int64) (int64, error)
	TouchAuthKey(ctx context.Context, arg db.TouchAuthKeyParams) error
	TouchAuthKeyWithIP(ctx context.Context, arg db.TouchAuthKeyWithIPParams) error
	TouchBoundAuthKey(ctx context.Context, arg db.TouchBoundAuthKeyParams) (int64, error)
	TemporaryAuthKeyPermanentLink(ctx context.Context, id int64) (*int64, error)
	TrimSavedGIFs(ctx context.Context, arg db.TrimSavedGIFsParams) (int64, error)
	TryConsumePublicSendCodeIPCall(ctx context.Context, arg db.TryConsumePublicSendCodeIPCallParams) (db.TryConsumePublicSendCodeIPCallRow, error)
	TryConsumeRateLimit(ctx context.Context, arg db.TryConsumeRateLimitParams) (db.TryConsumeRateLimitRow, error)
	TryConsumeRateLimitCost(ctx context.Context, arg db.TryConsumeRateLimitCostParams) (db.TryConsumeRateLimitCostRow, error)
	TryConsumeSendCodeIPCall(ctx context.Context, arg db.TryConsumeSendCodeIPCallParams) (db.TryConsumeSendCodeIPCallRow, error)
	UnbindAuthKeyForLogout(ctx context.Context, id int64) (int64, error)
	UnbindOtherAuthKeysForOwner(ctx context.Context, arg db.UnbindOtherAuthKeysForOwnerParams) ([]db.UnbindOtherAuthKeysForOwnerRow, error)
	UninstallStickerSet(ctx context.Context, arg db.UninstallStickerSetParams) (int64, error)
	UnreadCountForOwner(ctx context.Context, ownerID int64) (db.UnreadCountForOwnerRow, error)
	UnsaveSavedGIF(ctx context.Context, arg db.UnsaveSavedGIFParams) (int64, error)
	UpdateAdminSessionActivity(ctx context.Context, arg db.UpdateAdminSessionActivityParams) (int64, error)
	UpdateChannelMessageText(ctx context.Context, arg db.UpdateChannelMessageTextParams) (db.UpdateChannelMessageTextRow, error)
	UpdateChannelParticipantBan(ctx context.Context, arg db.UpdateChannelParticipantBanParams) (int64, error)
	UpdateChannelParticipantRole(ctx context.Context, arg db.UpdateChannelParticipantRoleParams) (int64, error)
	UpdateChannelPostMarker(ctx context.Context, arg db.UpdateChannelPostMarkerParams) (int64, error)
	UpdateMessageSearchUnreadyDialogProgress(ctx context.Context, arg db.UpdateMessageSearchUnreadyDialogProgressParams) error
	UpdateUserAbout(ctx context.Context, arg db.UpdateUserAboutParams) (int64, error)
	UpdateUserCreatedStickerSetCountAndHash(ctx context.Context, arg db.UpdateUserCreatedStickerSetCountAndHashParams) (int64, error)
	UpdateUserCreatedStickerSetHash(ctx context.Context, arg db.UpdateUserCreatedStickerSetHashParams) (int64, error)
	UpdateUserCreatedStickerSetItemDetails(ctx context.Context, arg db.UpdateUserCreatedStickerSetItemDetailsParams) (int64, error)
	UpdateUserCreatedStickerSetThumb(ctx context.Context, arg db.UpdateUserCreatedStickerSetThumbParams) (int64, error)
	UpdateUserProfile(ctx context.Context, arg db.UpdateUserProfileParams) (int64, error)
	UpdateUserStickerSetItemContentSHA256(ctx context.Context, arg db.UpdateUserStickerSetItemContentSHA256Params) (int64, error)
	UploadPartKey(ctx context.Context, arg db.UploadPartKeyParams) (db.UploadPartKeyRow, error)
	UploadPartRefs(ctx context.Context, arg db.UploadPartRefsParams) ([]db.UploadPartRefsRow, error)
	UploadPartsSummary(ctx context.Context, arg db.UploadPartsSummaryParams) (db.UploadPartsSummaryRow, error)
	UpsertChannelMessageReaction(ctx context.Context, arg db.UpsertChannelMessageReactionParams) error
	UpsertChatAdminEventRecipients(ctx context.Context, arg db.UpsertChatAdminEventRecipientsParams) error
	UpsertChatAdminStateMarkers(ctx context.Context, arg db.UpsertChatAdminStateMarkersParams) error
	UpsertCloudDraft(ctx context.Context, arg db.UpsertCloudDraftParams) error
	UpsertDialog(ctx context.Context, arg db.UpsertDialogParams) error
	UpsertDialogFilter(ctx context.Context, arg db.UpsertDialogFilterParams) error
	UpsertDialogUnreadMark(ctx context.Context, arg db.UpsertDialogUnreadMarkParams) error
	UpsertDialogs(ctx context.Context, arg db.UpsertDialogsParams) error
	UpsertLastSeenPrivacyRule(ctx context.Context, arg db.UpsertLastSeenPrivacyRuleParams) error
	UpsertNotifySettings(ctx context.Context, arg db.UpsertNotifySettingsParams) error
	UpsertNotifySettingsDifferenceCursor(ctx context.Context, arg db.UpsertNotifySettingsDifferenceCursorParams) error
	UpsertPassword(ctx context.Context, arg db.UpsertPasswordParams) error
	UpsertReaction(ctx context.Context, arg db.UpsertReactionParams) error
	UpsertSRPChallenge(ctx context.Context, arg db.UpsertSRPChallengeParams) error
	UpsertUploadPart(ctx context.Context, arg db.UpsertUploadPartParams) (string, error)
	UserAboutByID(ctx context.Context, id int64) (string, error)
	UserByID(ctx context.Context, id int64) (db.UserByIDRow, error)
	UserByPhone(ctx context.Context, phone *string) (db.UserByPhoneRow, error)
	UserCreatedLiveStickerSetCount(ctx context.Context, creatorID int64) (int64, error)
	UserCreatedStickerSetArchivedItemsInPositionRange(ctx context.Context, arg db.UserCreatedStickerSetArchivedItemsInPositionRangeParams) ([]int64, error)
	UserCreatedStickerSetByID(ctx context.Context, arg db.UserCreatedStickerSetByIDParams) (db.UserCreatedStickerSet, error)
	UserCreatedStickerSetByInstalledID(ctx context.Context, id int64) (db.UserCreatedStickerSet, error)
	UserCreatedStickerSetByOwnedSticker(ctx context.Context, arg db.UserCreatedStickerSetByOwnedStickerParams) (db.UserCreatedStickerSet, error)
	UserCreatedStickerSetByShortName(ctx context.Context, lower string) (db.UserCreatedStickerSet, error)
	UserCreatedStickerSetCount(ctx context.Context, creatorID int64) (int64, error)
	UserCreatedStickerSetCovers(ctx context.Context, dollar_1 []int64) ([]db.UserCreatedStickerSetCoversRow, error)
	UserCreatedStickerSetItemExists(ctx context.Context, arg db.UserCreatedStickerSetItemExistsParams) (bool, error)
	UserCreatedStickerSetItemExistsInSet(ctx context.Context, arg db.UserCreatedStickerSetItemExistsInSetParams) (bool, error)
	UserCreatedStickerSetItems(ctx context.Context, setID int64) ([]db.UserCreatedStickerSetItemsRow, error)
	UserCreatedStickerSetItemsByFileIDs(ctx context.Context, dollar_1 []int64) ([]db.UserCreatedStickerSetItemsByFileIDsRow, error)
	UserCreatedStickerSetItemsBySetIDs(ctx context.Context, dollar_1 []int64) ([]db.UserCreatedStickerSetItemsBySetIDsRow, error)
	UserCreatedStickerSetItemsForMutation(ctx context.Context, setID int64) ([]db.UserCreatedStickerSetItemsForMutationRow, error)
	UserCreatedStickerSetMaxPosition(ctx context.Context, setID int64) (int64, error)
	UserCreatedStickerSetSearchCandidates(ctx context.Context, lower string) ([]db.UserCreatedStickerSetSearchCandidatesRow, error)
	UserCreatedStickerSetSearchCandidatesByEncodedSubstring(ctx context.Context, lower string) ([]db.UserCreatedStickerSetSearchCandidatesByEncodedSubstringRow, error)
	UserCreatedStickerSetThumbnailForDownload(ctx context.Context, arg db.UserCreatedStickerSetThumbnailForDownloadParams) (db.File, error)
	UserCreatedStickerSetsByCreator(ctx context.Context, arg db.UserCreatedStickerSetsByCreatorParams) ([]db.UserCreatedStickerSet, error)
	UserCreatedStickerSetsByInstalledIDs(ctx context.Context, dollar_1 []int64) ([]db.UserCreatedStickerSet, error)
	UserCreatedStickerSetsBySearchCandidates(ctx context.Context, arg db.UserCreatedStickerSetsBySearchCandidatesParams) ([]db.UserCreatedStickerSetsBySearchCandidatesRow, error)
	UserHistoryTTL(ctx context.Context, arg db.UserHistoryTTLParams) (int32, error)
	UserIDByPhoneIncludingDeleted(ctx context.Context, phone *string) (int64, error)
	UserInviteAccountAge(ctx context.Context, userID int64) (db.UserInviteAccountAgeRow, error)
	UserInviteUsage(ctx context.Context, inviterUserID int64) (db.UserInviteUsageRow, error)
	UserKindByID(ctx context.Context, userID int64) (string, error)
	UserOutstanding(ctx context.Context, userID int64) (db.UserOutstandingRow, error)
	UserPhotoByClientFileID(ctx context.Context, arg db.UserPhotoByClientFileIDParams) (db.UserPhoto, error)
	UserStickerBlockedContentExists(ctx context.Context, contentSha256 [][]byte) (bool, error)
	UserStickerDocumentExists(ctx context.Context, arg db.UserStickerDocumentExistsParams) (bool, error)
	UserStickerDocumentSetIDs(ctx context.Context, dollar_1 []int64) ([]db.UserStickerDocumentSetIDsRow, error)
	UserStickerSetAlreadyInstalled(ctx context.Context, arg db.UserStickerSetAlreadyInstalledParams) (bool, error)
	UserStickerSetMessageReferencedFileIDs(ctx context.Context, arg db.UserStickerSetMessageReferencedFileIDsParams) ([]int64, error)
	UserStickerSetOccupiedShortNames(ctx context.Context, dollar_1 []string) ([]string, error)
	UserStickerSetShortNameExists(ctx context.Context, lower string) (bool, error)
	UserStickerSetsInOwnMessagesForReport(ctx context.Context, arg db.UserStickerSetsInOwnMessagesForReportParams) ([]db.UserStickerSetsInOwnMessagesForReportRow, error)
	UserStickerSetsInReadableChannelMessagesForReport(ctx context.Context, arg db.UserStickerSetsInReadableChannelMessagesForReportParams) ([]db.UserStickerSetsInReadableChannelMessagesForReportRow, error)
	UserStoredBytes(ctx context.Context, uploaderID int64) (int64, error)
	UsernameHandleTaken(ctx context.Context, handle string) (bool, error)
	UsersByID(ctx context.Context, ids []int64) ([]db.UsersByIDRow, error)
	UsersByIDForViewer(ctx context.Context, arg db.UsersByIDForViewerParams) ([]db.UsersByIDForViewerRow, error)
}
