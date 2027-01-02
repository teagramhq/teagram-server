package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/catalog"
	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/peerhash"
	"github.com/teagramhq/teagram-server/internal/photohash"
	"github.com/teagramhq/teagram-server/internal/photothumb"
	"github.com/teagramhq/teagram-server/internal/store"
)

type handlers struct {
	store *store.Store
	// stickerSets is the immutable built-in plus configured bundle catalogue.
	stickerSets *stickerSetCatalog
	// langpack is the precomputed, immutable RPC view of the latest validated
	// catalog snapshot. Langpack handlers never query the store.
	langpack *langpackService
	// peers derives the per-viewer peer access_hash. Every emission and
	// verification site in this package goes through it. Nothing constructs
	// a peer access hash anywhere else.
	peers *peerhash.Deriver
	// photos derives and verifies the viewer-bound profile-photo access_hash,
	// the gallery lane's download credential. It is a separate capability
	// domain from peers: a peer hash and a message's raw files.access_hash
	// verify nowhere in it, and it is the only place a gallery credential is
	// checked.
	photos *photohash.Deriver
	// photoThumbs captures and supervises best-effort JPEG derivative work.
	photoThumbs                *photothumb.Supervisor
	demoGeneralChatEnabled     bool
	demoGeneralChatTarget      atomic.Pointer[demoGeneralChatCache]
	demoGeneralChatCacheMu     sync.Mutex
	demoGeneralChatLookup      func(context.Context, string) (store.UsernameResolution, bool, error)
	demoGeneralChatPolicy      demoGeneralChatPolicy
	cfg                        *tg.Config
	previousPublicLinkPrefixes []string
	fragmentLinkHost           string
	dcID                       int
	log                        *slog.Logger
	// now reads the server clock. help.getConfig stamps its time fields from it
	// per response, so a long-lived process never serves a config dated at boot.
	now func() time.Time
	// chatRemovalIssueHook pauses getDifference after it builds the response
	// cursor and before it atomically reserves the removal token.
	chatRemovalIssueHook func()
	// getDialogsBeforeLoadChatsHook is a test-only pause after dialog assembly and
	// before the page's chat snapshot is read.
	getDialogsBeforeLoadChatsHook func()
	// buildUpdateBatchAfterEventsHook is a test-only pause after a batch's events
	// are rendered and before its basic chats are rendered.
	buildUpdateBatchAfterEventsHook func()
	// channelDifferenceAfterSnapshotHook pauses after the difference request's
	// membership and event ceiling are read together.
	channelDifferenceAfterSnapshotHook func()
	// channelEditAfterCommitHook pauses a channel edit after it commits and
	// before its reply is built.
	channelEditAfterCommitHook func()
	// publicChannelReadHook pauses a non-member's read after its access check
	// and before the read's own snapshot.
	publicChannelReadHook func()
	// createChatBeforeAnnouncementHook is a test-only pause after the initial
	// roster read and before the create announcement locks the chat.
	createChatBeforeAnnouncementHook func(context.Context, int64)
	// searchGlobalAfterRostersHook is a test-only pause after a global page's
	// create-row rosters are read and before its chats are rendered.
	searchGlobalAfterRostersHook func()
	// searchAfterMembershipHook is a test-only pause after a chat peer's
	// membership check and before the search reads its rows.
	searchAfterMembershipHook func()
	// logLoginCodes gates the one log call that carries credential material.
	logLoginCodes bool
	// maxFileBytes is the per-file upload cap the save handlers enforce.
	maxFileBytes int64
	// uploadGrantTTL bounds how long an unconsumed uploadMedia grant is valid.
	uploadGrantTTL time.Duration
	// uploadsDisabled prevents client RPC paths from accepting uploaded bytes.
	uploadsDisabled bool
	// blobs holds assembled file bodies; the files table holds their metadata.
	blobs blob.Store
	// maxUserStorageBytes is the account-lifetime stored-bytes cap assembly
	// checks before it allocates a file row.
	maxUserStorageBytes int64
	// rateLimitMessageSend limits all client-visible message sends (1:1, chat,
	// channel post, media send, forward, encrypted) to one shared budget.
	rateLimitMessageSend store.RateLimitConfig
	// rateLimitSetTyping bounds transient typing notifications per account.
	rateLimitSetTyping store.RateLimitConfig
	// rateLimitPollVote limits messages.sendVote per account.
	rateLimitPollVote store.RateLimitConfig
	// rateLimitCreateStickerSet bounds expensive sticker-byte reads and parsing.
	rateLimitCreateStickerSet store.RateLimitConfig
	// rateLimitCreateChat limits messages.createChat per account.
	rateLimitCreateChat store.RateLimitConfig
	// rateLimitAddChatUser limits messages.addChatUser per account.
	rateLimitAddChatUser store.RateLimitConfig
	// rateLimitCreateChannel limits channels.createChannel per account.
	rateLimitCreateChannel store.RateLimitConfig
	// rateLimitSearchMessages limits messages.search per account.
	rateLimitSearchMessages store.RateLimitConfig
	// rateLimitGetMessages limits messages.getMessages per account. Exhaustion
	// answers its whole window, not whatever is left of it.
	rateLimitGetMessages store.RateLimitConfig
	// rateLimitSearchContacts limits contacts.search per account.
	rateLimitSearchContacts store.RateLimitConfig
	// rateLimitSearchGlobal limits messages.searchGlobal per account. It is a
	// budget of its own rather than a share of the messages.search one: a global
	// search reads every dialog the caller is in, so one call is not the same
	// unit of work as a search inside a named peer.
	rateLimitSearchGlobal store.RateLimitConfig
	// rateLimitChannelUnreadCounts bounds repeated explicit summary aggregation
	// across all sessions for one account. Live push hydration does not use it.
	rateLimitChannelUnreadCounts store.RateLimitConfig
	// rateLimitSaveFilePart limits upload.saveFilePart and upload.saveBigFilePart
	// to one shared budget per account: both write the same parts table.
	rateLimitSaveFilePart store.RateLimitConfig
	// rateLimitUploadBytes bounds part bytes received per account on one shared
	// budget for both upload save methods.
	rateLimitUploadBytes store.RateLimitConfig
	// rateLimitGetFile limits upload.getFile per account through the shared
	// Postgres-backed rate limiter.
	rateLimitGetFile store.RateLimitConfig
	// rateLimitGetFileReplica limits aggregate upload.getFile calls through the
	// shared Postgres rate-limit table, keyed by the reserved global subject 0.
	rateLimitGetFileReplica store.RateLimitConfig
	// rateLimitSendCodeIP limits auth.sendCode per client network. It is the
	// one limit here that is not keyed on an account: sendCode is
	// unauthenticated, so the connection's address is the only subject there is.
	rateLimitSendCodeIP store.SendCodeIPLimits
	// rateLimitSignInFailIP limits failed auth.signIn attempts per client
	// network. Keyed on the connection's address, not the identifier.
	rateLimitSignInFailIP store.RateLimitConfig
	// rateLimitCheckPassword limits failed auth.checkPassword attempts per
	// account. Charged only on failed SRP proofs.
	rateLimitCheckPassword store.RateLimitConfig
	// rateLimitCheckPasswordIP limits failed auth.checkPassword attempts per
	// client network. Keyed on the connection's address. Charged only on failures.
	rateLimitCheckPasswordIP store.RateLimitConfig
	// rateLimitGetPasswordIP limits account.getPassword calls per client network,
	// but only for unauthenticated callers (pending state).
	rateLimitGetPasswordIP store.RateLimitConfig
	// rateLimitSignUpIP limits auth.signUp calls per client network.
	rateLimitSignUpIP store.RateLimitConfig
	// rateLimitCheckUsernameIP limits unauthenticated account.checkUsername
	// calls per client network.
	rateLimitCheckUsernameIP store.RateLimitConfig
	// rateLimitPasswordProof limits account.getPasswordSettings and
	// account.updatePasswordSettings (proof-required path) per account, on one
	// shared budget. Both call consumeAndVerify against the same secret.
	rateLimitPasswordProof store.RateLimitConfig
	// rateLimitGetPassword limits account.getPassword per account for fully
	// authorized callers (r.UserID != 0 && hasPw). Provisional accounts are
	// not subject to this limit.
	rateLimitGetPassword store.RateLimitConfig
	// rateLimitUpdateProfile limits account.updateProfile per account.
	rateLimitUpdateProfile store.RateLimitConfig
	// rateLimitRequestEncryption bounds new secret-chat request rows per account.
	// It is charged inside the insert transaction, not here, so the handler only
	// carries the config down to the store.
	rateLimitRequestEncryption store.RateLimitConfig
	// rateLimitDiscardEncryption bounds state-changing secret-chat discards per
	// account, on its own allowance. Charged inside the transition transaction.
	rateLimitDiscardEncryption store.RateLimitConfig
	// registrationMode controls whether auth.signUp is available.
	registrationMode config.RegistrationMode
	// userInviteQuota enables creation and redemption of user-issued registration
	// invites when positive. The listener mode is checked independently.
	userInviteQuota int
	// userInviteMinAccountAge is the minimum age required before an account can
	// issue a registration invite.
	userInviteMinAccountAge time.Duration
	// signUpTermsOfService is shown to new accounts before auth.signUp.
	signUpTermsOfService string
	// stickerImportMode controls whether accounts may create or add to sticker sets.
	stickerImportMode config.StickerImportMode
	// recoveryEmailMode controls whether proved password settings may expose a contact email.
	recoveryEmailMode config.RecoveryEmailMode
	// welcomeChannel is the operator-configured public broadcast channel new users may join.
	welcomeChannel         string
	welcomeChannelWarning  atomic.Bool
	demoGeneralChatWarning atomic.Bool
	// turnstileSiteKey is public, advertised as signup capability, and included
	// in action-specific challenge errors. The verifier secret stays private.
	turnstileSiteKey       string
	turnstileVerifier      SignUpTurnstileVerifier
	turnstileSignInEnabled bool
	// Sign-up rejection records are sampled independently by fixed reason class.
	signUpRejectionLogs signUpRejectionSampler
	// Bind refusal records are sampled independently by fixed reason class.
	bindRefusalLogs bindRefusalSampler
	// dialogFilterSync coordinates connection-local folder recovery with the
	// replica's committed owner marker.
	dialogFilterSync *DialogFilterSync
	// rateLimitMetrics records only client-visible fixed-surface FLOOD_WAITs.
	// It is process-local and optional so tests and embedders without admin
	// telemetry retain the same enforcement behaviour.
	rateLimitMetrics *store.NotificationMetrics
	// rateLimitRecorder is a test-only failure injection seam. Production uses
	// the fixed recorder method through rateLimitMetrics.
	rateLimitRecorder func(surface string) error
	// afterSenderCommit is a test-only pause point immediately after a sender
	// message commits and its origin barrier is installed.
	afterSenderCommit func()
}

type methodFunc func(req *mtproto.Request) (bin.Encoder, error)

type connMethodFunc func(c *mtproto.Conn, req *mtproto.Request) (bin.Encoder, error)

type registeredFunc func(c *mtproto.Conn, req *mtproto.Request) (bin.Encoder, func(), error)

type orderedRegisteredFunc func(c *mtproto.Conn, req *mtproto.Request) (bin.Encoder, *replyUpdate, func(), error)

type replyUpdate struct {
	owner            int64
	authKey          int64
	pts              int
	setPushWatermark bool
	onFailure        func()
}

// revokeFunc is a methodFunc that also returns work to run once the reply is on
// the wire. Exactly one revocation needs it: the one whose eviction closes the
// socket the reply goes out on. Nothing orders a Postgres round trip against a
// local socket write, so emitting first would let a successful logOut or
// self-reset surface to the client as a transport error.
//
// Every other revocation emits inside the handler instead, keeping the
// notification published before the client can observe success — see
// selfRevocation.
type revokeFunc func(req *mtproto.Request) (res bin.Encoder, afterReply func(), err error)

// authenticatedActivityHandler records each authenticated request before
// dispatch while preserving the dispatcher's concurrency classifications.
type authenticatedActivityHandler struct {
	next  mtproto.Handler
	store *store.Store
	log   *slog.Logger
}

func (h *authenticatedActivityHandler) OnMessage(c *mtproto.Conn, req *mtproto.Request) error {
	if userID := req.AuthenticatedAccountID(); userID > 0 {
		if h.store == nil {
			err := errors.New("account activity store is not configured")
			h.log.Error("record authenticated account activity", "user_id", userID, "err", err)
			return errInternal
		}
		err := c.EnsureAccountActivity(req.Ctx, userID, time.Now, func() (time.Time, error) {
			return h.store.TouchAccountActivity(req.Ctx, userID)
		})
		if err != nil {
			if contextErr := req.Ctx.Err(); contextErr != nil {
				return contextErr
			}
			h.log.Error("record authenticated account activity", "user_id", userID, "err", err)
			return errInternal
		}
	}
	return h.next.OnMessage(c, req)
}

func (h *authenticatedActivityHandler) CanRunConcurrently(typeID uint32) bool {
	classifier, ok := h.next.(mtproto.ConcurrentRPCClassifier)
	return ok && classifier.CanRunConcurrently(typeID)
}

func (h *authenticatedActivityHandler) MustWaitForConcurrentRPC(typeID uint32) bool {
	classifier, ok := h.next.(mtproto.ConcurrentRPCBarrierClassifier)
	return ok && classifier.MustWaitForConcurrentRPC(typeID)
}

// selfRevocation reports whether keyID is the key the request arrived on, which
// is what decides when the eviction may be published.
//
// Deferring it is a cost, not a preference: while the notification waits for the
// reply, a client that has already seen success can trigger an update whose own
// NOTIFY commits first, and a replica then delivers that update to the socket
// being revoked before the evict reaches it. Every live socket still holding the
// revoked key is exposed for that window, on this replica and on every other —
// including one held by whoever the revocation is aimed at, which is the whole
// point of revoking. What makes the delay acceptable is not who is exposed but
// that the ceiling does not move: the unbind has already committed, so each of
// those sockets still dies at its next frame or at the read timeout. Evict only
// accelerates that, so a delayed one forfeits the acceleration, never the
// guarantee. Only the request that revokes its own socket pays it.
//
// Publishing first and deferring only this connection's close would need the
// close and the reply write to agree on which of them is in flight. Nothing but
// writeMu can decide that, and the evict path may not take writeMu: it runs on
// the single listener goroutine, where waiting on a write would stall every
// user's delivery.
func selfRevocation(r *mtproto.Request, keyID int64) bool {
	return keyID == mtproto.AuthKeyIDInt64(r.AuthKeyID)
}

// New builds the RPC handler: dispatcher wrapped with UnpackInvoke so
// invokeWithLayer/initConnection wrappers are peeled before dispatch.
//
// peers derives the per-viewer peer access hashes and photos the profile-photo
// access hashes. Both are required, and a nil one is a programming error rather
// than a runtime condition, so each stops the server at startup instead of
// surfacing as a nil dereference on the first hash issued or verified.
func New(s *store.Store, dcID int, cfg *tg.Config, log *slog.Logger, logLoginCodes bool, maxFileBytes int64, blobs blob.Store, maxUserStorageBytes int64, peers *peerhash.Deriver, photos *photohash.Deriver, rateLimits config.RateLimitsConfig, registrationMode config.RegistrationMode, rateLimitMetrics ...*store.NotificationMetrics) mtproto.Handler {
	return NewWithDialogFilterSync(s, dcID, cfg, log, logLoginCodes, maxFileBytes, blobs, maxUserStorageBytes, peers, photos, rateLimits, registrationMode, NewDialogFilterSync(), rateLimitMetrics...)
}

// NewWithDialogFilterSync builds an RPC handler using the same replica-local
// recovery clock as the updater and its LISTEN connection.
func NewWithDialogFilterSync(s *store.Store, dcID int, cfg *tg.Config, log *slog.Logger, logLoginCodes bool, maxFileBytes int64, blobs blob.Store, maxUserStorageBytes int64, peers *peerhash.Deriver, photos *photohash.Deriver, rateLimits config.RateLimitsConfig, registrationMode config.RegistrationMode, dialogFilterSync *DialogFilterSync, rateLimitMetrics ...*store.NotificationMetrics) mtproto.Handler {
	return NewWithPhotoThumbsAndDialogFilterSync(s, dcID, cfg, log, logLoginCodes, maxFileBytes, blobs, maxUserStorageBytes, peers, photos, rateLimits, registrationMode, dialogFilterSync, nil, rateLimitMetrics...)
}

// NewWithPhotoThumbsAndDialogFilterSync builds an RPC handler with the replica's
// bounded derivative supervisor and the updater's recovery clock.
func NewWithPhotoThumbsAndDialogFilterSync(s *store.Store, dcID int, cfg *tg.Config, log *slog.Logger, logLoginCodes bool, maxFileBytes int64, blobs blob.Store, maxUserStorageBytes int64, peers *peerhash.Deriver, photos *photohash.Deriver, rateLimits config.RateLimitsConfig, registrationMode config.RegistrationMode, dialogFilterSync *DialogFilterSync, photoThumbs *photothumb.Supervisor, rateLimitMetrics ...*store.NotificationMetrics) mtproto.Handler {
	return NewWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTL(
		s, dcID, cfg, log, logLoginCodes, maxFileBytes, blobs, maxUserStorageBytes,
		peers, photos, rateLimits, registrationMode, dialogFilterSync, photoThumbs,
		config.DefaultUploadPartTTL, rateLimitMetrics...,
	)
}

// NewWithPhotoThumbsAndDialogFilterSyncAndWelcomeChannel builds an RPC handler
// with the configured public broadcast channel for newly admitted accounts.
func NewWithPhotoThumbsAndDialogFilterSyncAndWelcomeChannel(s *store.Store, dcID int, cfg *tg.Config, log *slog.Logger, logLoginCodes bool, maxFileBytes int64, blobs blob.Store, maxUserStorageBytes int64, peers *peerhash.Deriver, photos *photohash.Deriver, rateLimits config.RateLimitsConfig, registrationMode config.RegistrationMode, dialogFilterSync *DialogFilterSync, photoThumbs *photothumb.Supervisor, welcomeChannel string, rateLimitMetrics ...*store.NotificationMetrics) mtproto.Handler {
	return newWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstile(
		s, dcID, cfg, log, logLoginCodes, maxFileBytes, blobs, maxUserStorageBytes,
		peers, photos, rateLimits, registrationMode, dialogFilterSync, photoThumbs,
		config.DefaultUploadPartTTL, welcomeChannel, "", nil, false, config.RecoveryEmailOff,
		config.DefaultSignUpTermsOfService, nil, config.StickerImportOn, 0, config.DefaultUserInviteMinAccountAge, false, nil, "", false, rateLimitMetrics...,
	)
}

// NewWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTL builds an RPC handler
// with the configured lifetime for uploadMedia grants.
func NewWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTL(s *store.Store, dcID int, cfg *tg.Config, log *slog.Logger, logLoginCodes bool, maxFileBytes int64, blobs blob.Store, maxUserStorageBytes int64, peers *peerhash.Deriver, photos *photohash.Deriver, rateLimits config.RateLimitsConfig, registrationMode config.RegistrationMode, dialogFilterSync *DialogFilterSync, photoThumbs *photothumb.Supervisor, uploadPartTTL time.Duration, rateLimitMetrics ...*store.NotificationMetrics) mtproto.Handler {
	return newWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstile(
		s, dcID, cfg, log, logLoginCodes, maxFileBytes, blobs, maxUserStorageBytes,
		peers, photos, rateLimits, registrationMode, dialogFilterSync, photoThumbs,
		uploadPartTTL, "", "", nil, false, config.RecoveryEmailOff,
		config.DefaultSignUpTermsOfService, nil, config.StickerImportOn, 0, config.DefaultUserInviteMinAccountAge, false, nil, "", false, rateLimitMetrics...,
	)
}

// NewWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstile builds an
// RPC handler with the configured sign-up verifier.
func NewWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstile(s *store.Store, dcID int, cfg *tg.Config, log *slog.Logger, logLoginCodes bool, maxFileBytes int64, blobs blob.Store, maxUserStorageBytes int64, peers *peerhash.Deriver, photos *photohash.Deriver, rateLimits config.RateLimitsConfig, registrationMode config.RegistrationMode, dialogFilterSync *DialogFilterSync, photoThumbs *photothumb.Supervisor, uploadPartTTL time.Duration, turnstileSiteKey string, turnstileVerifier SignUpTurnstileVerifier, rateLimitMetrics ...*store.NotificationMetrics) mtproto.Handler {
	return newWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstile(
		s, dcID, cfg, log, logLoginCodes, maxFileBytes, blobs, maxUserStorageBytes,
		peers, photos, rateLimits, registrationMode, dialogFilterSync, photoThumbs,
		uploadPartTTL, "", turnstileSiteKey, turnstileVerifier, false, config.RecoveryEmailOff,
		config.DefaultSignUpTermsOfService, nil, config.StickerImportOn, 0, config.DefaultUserInviteMinAccountAge, false, nil, "", false, rateLimitMetrics...,
	)
}

// NewWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstileAndWelcomeChannel
// builds an RPC handler with sign-up verification and a welcome channel.
// Sign-in enforcement remains disabled for compatibility.
func NewWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstileAndWelcomeChannel(s *store.Store, dcID int, cfg *tg.Config, log *slog.Logger, logLoginCodes bool, maxFileBytes int64, blobs blob.Store, maxUserStorageBytes int64, peers *peerhash.Deriver, photos *photohash.Deriver, rateLimits config.RateLimitsConfig, registrationMode config.RegistrationMode, dialogFilterSync *DialogFilterSync, photoThumbs *photothumb.Supervisor, uploadPartTTL time.Duration, turnstileSiteKey string, turnstileVerifier SignUpTurnstileVerifier, welcomeChannel string, rateLimitMetrics ...*store.NotificationMetrics) mtproto.Handler {
	return newWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstile(
		s, dcID, cfg, log, logLoginCodes, maxFileBytes, blobs, maxUserStorageBytes,
		peers, photos, rateLimits, registrationMode, dialogFilterSync, photoThumbs,
		uploadPartTTL, welcomeChannel, turnstileSiteKey, turnstileVerifier, false, config.RecoveryEmailOff,
		config.DefaultSignUpTermsOfService, nil, config.StickerImportOn, 0, config.DefaultUserInviteMinAccountAge, false, nil, "", false, rateLimitMetrics...,
	)
}

// NewWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstileAndWelcomeChannelAndSignIn
// builds an RPC handler with signup verification and the configured sign-in gate.
func NewWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstileAndWelcomeChannelAndSignIn(s *store.Store, dcID int, cfg *tg.Config, log *slog.Logger, logLoginCodes bool, maxFileBytes int64, blobs blob.Store, maxUserStorageBytes int64, peers *peerhash.Deriver, photos *photohash.Deriver, rateLimits config.RateLimitsConfig, registrationMode config.RegistrationMode, dialogFilterSync *DialogFilterSync, photoThumbs *photothumb.Supervisor, uploadPartTTL time.Duration, turnstileSiteKey string, turnstileVerifier SignUpTurnstileVerifier, welcomeChannel string, turnstileSignInEnabled bool, recoveryEmailMode config.RecoveryEmailMode, rateLimitMetrics ...*store.NotificationMetrics) mtproto.Handler {
	return newWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstile(
		s, dcID, cfg, log, logLoginCodes, maxFileBytes, blobs, maxUserStorageBytes,
		peers, photos, rateLimits, registrationMode, dialogFilterSync, photoThumbs,
		uploadPartTTL, welcomeChannel, turnstileSiteKey, turnstileVerifier, turnstileSignInEnabled, recoveryEmailMode,
		config.DefaultSignUpTermsOfService, nil, config.StickerImportOn, 0, config.DefaultUserInviteMinAccountAge, false, nil, "", false, rateLimitMetrics...,
	)
}

// NewWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstileAndWelcomeChannelAndSignInAndStickerCatalog
// builds an RPC handler with the server's validated sticker catalogue and
// configured sign-up terms.
func NewWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstileAndWelcomeChannelAndSignInAndStickerCatalog(s *store.Store, dcID int, cfg *tg.Config, log *slog.Logger, logLoginCodes bool, maxFileBytes int64, blobs blob.Store, maxUserStorageBytes int64, peers *peerhash.Deriver, photos *photohash.Deriver, rateLimits config.RateLimitsConfig, registrationMode config.RegistrationMode, dialogFilterSync *DialogFilterSync, photoThumbs *photothumb.Supervisor, uploadPartTTL time.Duration, turnstileSiteKey string, turnstileVerifier SignUpTurnstileVerifier, welcomeChannel string, turnstileSignInEnabled bool, recoveryEmailMode config.RecoveryEmailMode, signUpTermsOfService string, stickerSets *StickerSetCatalog, stickerImportMode config.StickerImportMode, rateLimitMetrics ...*store.NotificationMetrics) mtproto.Handler {
	return NewWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstileAndWelcomeChannelAndSignInAndStickerCatalogAndUserInviteQuotaAndDemoGeneralChat(
		s, dcID, cfg, log, logLoginCodes, maxFileBytes, blobs,
		maxUserStorageBytes, peers, photos, rateLimits, registrationMode, dialogFilterSync,
		photoThumbs, uploadPartTTL, turnstileSiteKey, turnstileVerifier, welcomeChannel,
		turnstileSignInEnabled, recoveryEmailMode, signUpTermsOfService, stickerSets,
		stickerImportMode, 0, config.DefaultUserInviteMinAccountAge, false, nil, "", false, rateLimitMetrics...,
	)
}

// NewWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstileAndWelcomeChannelAndSignInAndStickerCatalogAndUserInviteQuotaAndDemoGeneralChat
// builds the server handler with explicit invite settings and demo General auto-join.
func NewWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstileAndWelcomeChannelAndSignInAndStickerCatalogAndUserInviteQuotaAndDemoGeneralChat(s *store.Store, dcID int, cfg *tg.Config, log *slog.Logger, logLoginCodes bool, maxFileBytes int64, blobs blob.Store, maxUserStorageBytes int64, peers *peerhash.Deriver, photos *photohash.Deriver, rateLimits config.RateLimitsConfig, registrationMode config.RegistrationMode, dialogFilterSync *DialogFilterSync, photoThumbs *photothumb.Supervisor, uploadPartTTL time.Duration, turnstileSiteKey string, turnstileVerifier SignUpTurnstileVerifier, welcomeChannel string, turnstileSignInEnabled bool, recoveryEmailMode config.RecoveryEmailMode, signUpTermsOfService string, stickerSets *StickerSetCatalog, stickerImportMode config.StickerImportMode, userInviteQuota int, userInviteMinAccountAge time.Duration, uploadsDisabled bool, previousPublicLinkPrefixes []string, fragmentLinkHost string, demoGeneralChatEnabled bool, rateLimitMetrics ...*store.NotificationMetrics) mtproto.Handler {
	return newWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstile(
		s, dcID, cfg, log, logLoginCodes, maxFileBytes, blobs, maxUserStorageBytes,
		peers, photos, rateLimits, registrationMode, dialogFilterSync, photoThumbs,
		uploadPartTTL, welcomeChannel, turnstileSiteKey, turnstileVerifier, turnstileSignInEnabled, recoveryEmailMode,
		signUpTermsOfService, stickerSets, stickerImportMode, userInviteQuota, userInviteMinAccountAge, uploadsDisabled, previousPublicLinkPrefixes, fragmentLinkHost, demoGeneralChatEnabled, rateLimitMetrics...,
	)
}

func newWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstile(s *store.Store, dcID int, cfg *tg.Config, log *slog.Logger, logLoginCodes bool, maxFileBytes int64, blobs blob.Store, maxUserStorageBytes int64, peers *peerhash.Deriver, photos *photohash.Deriver, rateLimits config.RateLimitsConfig, registrationMode config.RegistrationMode, dialogFilterSync *DialogFilterSync, photoThumbs *photothumb.Supervisor, uploadPartTTL time.Duration, welcomeChannel, turnstileSiteKey string, turnstileVerifier SignUpTurnstileVerifier, turnstileSignInEnabled bool, recoveryEmailMode config.RecoveryEmailMode, signUpTermsOfService string, stickerSets *stickerSetCatalog, stickerImportMode config.StickerImportMode, userInviteQuota int, userInviteMinAccountAge time.Duration, uploadsDisabled bool, previousPublicLinkPrefixes []string, fragmentLinkHost string, demoGeneralChatEnabled bool, rateLimitMetrics ...*store.NotificationMetrics) mtproto.Handler {
	if peers == nil {
		panic("api: nil peer hash deriver")
	}
	if photos == nil {
		panic("api: nil profile photo hash deriver")
	}
	if dialogFilterSync == nil {
		dialogFilterSync = NewDialogFilterSync()
	}
	var denialMetrics *store.NotificationMetrics
	if len(rateLimitMetrics) > 0 {
		denialMetrics = rateLimitMetrics[0]
	}
	var langpackSnapshot *catalog.Snapshot
	if s != nil {
		langpackSnapshot = s.CatalogSnapshot()
	}
	h := &handlers{
		peers:                        peers,
		photos:                       photos,
		photoThumbs:                  photoThumbs,
		demoGeneralChatEnabled:       demoGeneralChatEnabled,
		demoGeneralChatPolicy:        defaultDemoGeneralChatPolicy(),
		store:                        s,
		stickerSets:                  stickerSets,
		stickerImportMode:            stickerImportMode,
		uploadsDisabled:              uploadsDisabled,
		langpack:                     newLangpackService(langpackSnapshot, dcID),
		cfg:                          cfg,
		previousPublicLinkPrefixes:   previousPublicLinkPrefixes,
		fragmentLinkHost:             fragmentLinkHost,
		dcID:                         dcID,
		log:                          log,
		now:                          time.Now,
		logLoginCodes:                logLoginCodes,
		maxFileBytes:                 maxFileBytes,
		uploadGrantTTL:               uploadPartTTL,
		blobs:                        blobs,
		maxUserStorageBytes:          maxUserStorageBytes,
		rateLimitMessageSend:         rateLimits.MessageSend,
		rateLimitSetTyping:           defaultSetTypingRateLimit,
		rateLimitPollVote:            rateLimits.PollVote,
		rateLimitCreateStickerSet:    rateLimits.CreateStickerSet,
		rateLimitCreateChat:          rateLimits.CreateChat,
		rateLimitAddChatUser:         rateLimits.AddChatUser,
		rateLimitCreateChannel:       rateLimits.CreateChannel,
		rateLimitSearchMessages:      rateLimits.SearchMessages,
		rateLimitGetMessages:         rateLimits.GetMessages,
		rateLimitSearchContacts:      rateLimits.SearchContacts,
		rateLimitSearchGlobal:        rateLimits.SearchGlobal,
		rateLimitChannelUnreadCounts: rateLimits.ChannelUnreadCount,
		rateLimitSaveFilePart:        rateLimits.SaveFilePart,
		rateLimitUploadBytes:         rateLimits.UploadBytes,
		rateLimitGetFile:             rateLimits.GetFile,
		rateLimitGetFileReplica:      rateLimits.GetFileReplica,
		rateLimitSendCodeIP:          rateLimits.SendCodeIP,
		rateLimitSignInFailIP:        rateLimits.SignInFailIP,
		rateLimitCheckPassword:       rateLimits.CheckPassword,
		rateLimitCheckPasswordIP:     rateLimits.CheckPasswordIP,
		rateLimitGetPasswordIP:       rateLimits.GetPasswordIP,
		rateLimitSignUpIP:            rateLimits.SignUpIP,
		rateLimitCheckUsernameIP:     rateLimits.CheckUsernameIP,
		rateLimitPasswordProof:       rateLimits.PasswordProof,
		rateLimitGetPassword:         rateLimits.GetPassword,
		rateLimitUpdateProfile:       rateLimits.UpdateProfile,
		rateLimitRequestEncryption:   rateLimits.RequestEncryption,
		rateLimitDiscardEncryption:   rateLimits.DiscardEncryption,
		registrationMode:             registrationMode,
		userInviteQuota:              userInviteQuota,
		userInviteMinAccountAge:      userInviteMinAccountAge,
		signUpTermsOfService:         signUpTermsOfService,
		recoveryEmailMode:            recoveryEmailMode,
		welcomeChannel:               welcomeChannel,
		turnstileSiteKey:             turnstileSiteKey,
		turnstileVerifier:            turnstileVerifier,
		turnstileSignInEnabled:       turnstileSignInEnabled,
		rateLimitMetrics:             denialMetrics,
		dialogFilterSync:             dialogFilterSync,
	}
	d := mtproto.NewDispatcher()
	registerWithConn(d, tg.HelpGetConfigRequestTypeID, func(c *mtproto.Conn, req *mtproto.Request) (bin.Encoder, error) {
		return h.handleGetConfigWithSystemLangCode(req, c.SystemLangCodeHint())
	})
	register(d, tg.HelpGetAppConfigRequestTypeID, h.handleGetAppConfig)
	register(d, tg.HelpGetTimezonesListRequestTypeID, h.handleGetTimezonesList)
	register(d, tg.HelpGetPeerColorsRequestTypeID, h.handleGetPeerColors)
	register(d, tg.HelpGetPeerProfileColorsRequestTypeID, h.handleGetPeerProfileColors)
	registerNamed(d, createUserInviteRequestTypeID, "teagram.createUserInvite", h.handleCreateUserInvite)
	registerNamed(d, listUserInvitesRequestTypeID, "teagram.listUserInvites", h.handleListUserInvites)
	registerNamed(d, revokeUserInviteRequestTypeID, "teagram.revokeUserInvite", h.handleRevokeUserInvite)
	registerLangpackMethods(d, h)
	h.registerHelpPolling(d)
	register(d, tg.AuthSendCodeRequestTypeID, h.handleSendCode)
	registerWithConn(d, tg.AuthSignInRequestTypeID, h.handleSignIn)
	registerWithConn(d, tg.AuthSignUpRequestTypeID, h.handleSignUpWithConn)
	registerRevoke(d, tg.AuthLogOutRequestTypeID, h.handleLogOut)
	register(d, tg.AuthResetAuthorizationsRequestTypeID, h.handleResetAuthorizations)
	register(d, tg.UsersGetUsersRequestTypeID, h.handleGetUsers)
	register(d, tg.UsersGetFullUserRequestTypeID, h.handleGetFullUser)
	register(d, tg.PhotosGetUserPhotosRequestTypeID, h.handleGetUserPhotos)
	register(d, tg.PhotosUploadProfilePhotoRequestTypeID, h.handleUploadProfilePhoto)
	register(d, tg.PhotosUpdateProfilePhotoRequestTypeID, h.handleUpdateProfilePhoto)
	register(d, tg.PhotosDeletePhotosRequestTypeID, h.handleDeleteProfilePhotos)
	register(d, tg.UsersGetSavedMusicRequestTypeID, h.handleGetSavedMusic)
	register(d, tg.AccountGetSavedMusicIDsRequestTypeID, h.handleGetSavedMusicIDs)
	register(d, tg.AccountGetAuthorizationsRequestTypeID, h.handleGetAuthorizations)
	register(d, tg.AccountSetAuthorizationTTLRequestTypeID, h.handleSetAuthorizationTTL)
	registerRevoke(d, tg.AccountResetAuthorizationRequestTypeID, h.handleResetAuthorization)
	register(d, tg.AccountGetContentSettingsRequestTypeID, h.handleGetContentSettings)
	register(d, tg.AccountGetGlobalPrivacySettingsRequestTypeID, h.handleGetGlobalPrivacySettings)
	register(d, tg.AccountGetPrivacyRequestTypeID, h.handleGetPrivacy)
	register(d, tg.AccountSetPrivacyRequestTypeID, h.handleSetPrivacy)
	register(d, tg.AccountGetThemesRequestTypeID, h.handleGetThemes)
	register(d, tg.AccountGetWallPapersRequestTypeID, h.handleGetWallPapers)
	register(d, tg.AccountGetChatThemesRequestTypeID, h.handleGetChatThemes)
	register(d, tg.AccountGetAccountTTLRequestTypeID, h.handleGetAccountTTL)
	register(d, tg.AccountGetReactionsNotifySettingsRequestTypeID, h.handleGetReactionsNotifySettings)
	register(d, tg.AccountGetContactSignUpNotificationRequestTypeID, h.handleGetContactSignUpNotification)
	register(d, tg.AccountGetNotifySettingsRequestTypeID, h.handleGetNotifySettings)
	register(d, tg.AccountGetNotifyExceptionsRequestTypeID, h.handleGetNotifyExceptions)
	register(d, tg.AccountGetDefaultEmojiStatusesRequestTypeID, h.handleGetDefaultEmojiStatuses)
	register(d, tg.AccountGetCollectibleEmojiStatusesRequestTypeID, h.handleGetCollectibleEmojiStatuses)
	register(d, tg.AccountGetRecentEmojiStatusesRequestTypeID, h.handleGetRecentEmojiStatuses)
	register(d, tg.AccountGetConnectedBotsRequestTypeID, h.handleGetConnectedBots)
	register(d, tg.AccountGetPasskeysRequestTypeID, h.handleGetPasskeys)
	register(d, tg.AccountGetWebAuthorizationsRequestTypeID, h.handleGetWebAuthorizations)
	register(d, tg.AccountGetPasswordRequestTypeID, h.handleGetPassword)
	register(d, tg.AccountUpdateStatusRequestTypeID, h.handleUpdateStatus)
	register(d, tg.AccountUpdateEmojiStatusRequestTypeID, h.handleUpdateEmojiStatus)
	register(d, tg.AccountUpdateNotifySettingsRequestTypeID, h.handleUpdateNotifySettings)
	register(d, tg.AccountCheckUsernameRequestTypeID, h.handleCheckUsername)
	register(d, tg.AccountUpdateUsernameRequestTypeID, h.handleUpdateUsername)
	register(d, tg.AccountUpdateProfileRequestTypeID, h.handleUpdateProfile)
	registerWithConn(d, tg.AuthCheckPasswordRequestTypeID, h.handleCheckPasswordWithConn)
	registerWithConn(d, tg.AuthBindTempAuthKeyRequestTypeID, h.handleBindTempAuthKey)
	register(d, tg.AuthRequestPasswordRecoveryRequestTypeID, h.handleRequestPasswordRecovery)
	register(d, tg.AuthCheckRecoveryPasswordRequestTypeID, h.handleRecoveryCodeInvalid)
	register(d, tg.AuthRecoverPasswordRequestTypeID, h.handleRecoveryCodeInvalid)
	register(d, tg.AccountUpdatePasswordSettingsRequestTypeID, h.handleUpdatePasswordSettings)
	register(d, tg.AccountGetPasswordSettingsRequestTypeID, h.handleGetPasswordSettings)
	registerReplyAfterSuccess(d, tg.UpdatesGetStateRequestTypeID, func(c *mtproto.Conn, req *mtproto.Request) (bin.Encoder, *replyUpdate, func(), error) {
		releaseDeliveryBarrier := c.BeginPushDeliveryBarrier()
		result, err := h.handleGetState(req)
		if err != nil {
			releaseDeliveryBarrier()
			return nil, nil, nil, err
		}
		state, ok := result.(*tg.UpdatesState)
		if !ok {
			releaseDeliveryBarrier()
			return nil, nil, nil, fmt.Errorf("updates.getState returned %T", result)
		}
		return result, &replyUpdate{
			owner:            req.UserID,
			authKey:          mtproto.AuthKeyIDInt64(req.AuthKeyID),
			pts:              state.Pts,
			setPushWatermark: true,
			onFailure:        releaseDeliveryBarrier,
		}, releaseDeliveryBarrier, nil
	})
	registerReplyAfterSuccess(d, tg.UpdatesGetDifferenceRequestTypeID, func(c *mtproto.Conn, req *mtproto.Request) (bin.Encoder, *replyUpdate, func(), error) {
		result, afterReply, err := h.handleGetDifferenceForConn(c, req)
		return result, nil, afterReply, err
	})
	register(d, tg.UpdatesGetChannelDifferenceRequestTypeID, h.handleGetChannelDifference)
	registerReplyAfterSuccess(d, tg.MessagesSendMessageRequestTypeID, func(c *mtproto.Conn, req *mtproto.Request) (bin.Encoder, *replyUpdate, func(), error) {
		return h.handleSendMessageAfterReplyOnConn(c, req)
	})
	registerReplyAfterSuccess(d, tg.MessagesSaveDraftRequestTypeID, func(c *mtproto.Conn, req *mtproto.Request) (bin.Encoder, *replyUpdate, func(), error) {
		return h.handleSaveDraftAfterReplyOnConn(c, req)
	})
	register(d, tg.MessagesGetDialogsRequestTypeID, h.handleGetDialogs)
	register(d, tg.MessagesGetCommonChatsRequestTypeID, h.handleGetCommonChats)
	register(d, tg.MessagesGetSavedDialogsRequestTypeID, h.handleGetSavedDialogs)
	register(d, tg.MessagesGetPinnedSavedDialogsRequestTypeID, h.handleGetPinnedSavedDialogs)
	register(d, tg.MessagesGetDefaultHistoryTTLRequestTypeID, h.handleGetDefaultHistoryTTL)
	registerReplyAfterSuccess(d, tg.MessagesSetHistoryTTLRequestTypeID, func(c *mtproto.Conn, req *mtproto.Request) (bin.Encoder, *replyUpdate, func(), error) {
		return h.handleSetHistoryTTLAfterReplyOnConn(c, req)
	})
	registerReplyAfterSuccess(d, tg.MessagesGetDialogFiltersRequestTypeID, func(c *mtproto.Conn, req *mtproto.Request) (bin.Encoder, *replyUpdate, func(), error) {
		res, afterReply, err := h.handleGetDialogFilters(c, req)
		return res, nil, afterReply, err
	})
	register(d, tg.MessagesGetPinnedDialogsRequestTypeID, h.handleGetPinnedDialogs)
	h.registerDialogPinMutation(d, tg.MessagesToggleDialogPinRequestTypeID, h.handleToggleDialogPin)
	h.registerDialogPinMutation(d, tg.MessagesReorderPinnedDialogsRequestTypeID, h.handleReorderPinnedDialogs)
	h.registerDialogFilterMutation(d, tg.MessagesUpdateDialogFilterRequestTypeID, h.handleUpdateDialogFilter)
	h.registerDialogFilterMutation(d, tg.MessagesUpdateDialogFiltersOrderRequestTypeID, h.handleUpdateDialogFiltersOrder)
	register(d, tg.MessagesGetSuggestedDialogFiltersRequestTypeID, h.handleGetSuggestedDialogFilters)
	register(d, tg.MessagesGetPeerDialogsRequestTypeID, h.handleGetPeerDialogs)
	register(d, tg.MessagesGetPeerSettingsRequestTypeID, h.handleGetPeerSettings)
	register(d, tg.MessagesHidePeerSettingsBarRequestTypeID, h.handleHidePeerSettingsBar)
	h.registerDialogUnreadMarkMutation(d, tg.MessagesMarkDialogUnreadRequestTypeID, h.handleMarkDialogUnread)
	register(d, tg.MessagesGetMessagesRequestTypeID, h.handleGetMessages)
	register(d, tg.MessagesReportRequestTypeID, h.handleReportMessage)
	register(d, tg.MessagesGetMessagesViewsRequestTypeID, h.handleGetMessagesViews)
	register(d, tg.MessagesGetHistoryRequestTypeID, h.handleGetHistory)
	register(d, tg.MessagesGetSearchResultsCalendarRequestTypeID, h.handleGetSearchResultsCalendar)
	register(d, tg.MessagesGetRepliesRequestTypeID, h.handleGetReplies)
	register(d, tg.MessagesGetWebPageRequestTypeID, h.handleGetWebPage)
	register(d, tg.MessagesGetWebPagePreviewRequestTypeID, h.handleGetWebPagePreview)
	register(d, tg.MessagesGetMessageReadParticipantsRequestTypeID, h.handleGetMessageReadParticipants)
	register(d, tg.MessagesReportReadMetricsRequestTypeID, h.handleReportReadMetrics)
	register(d, tg.MessagesReadHistoryRequestTypeID, h.handleReadHistory)
	register(d, tg.MessagesReadMessageContentsRequestTypeID, h.handleReadMessageContents)
	register(d, tg.MessagesReadMentionsRequestTypeID, h.handleReadMentions)
	register(d, tg.MessagesGetUnreadMentionsRequestTypeID, h.handleGetUnreadMentions)
	register(d, tg.MessagesReadReactionsRequestTypeID, h.handleReadReactions)
	registerReplyAfterSuccess(d, tg.MessagesEditMessageRequestTypeID, func(c *mtproto.Conn, req *mtproto.Request) (bin.Encoder, *replyUpdate, func(), error) {
		return h.handleEditMessageAfterReplyOnConn(c, req)
	})
	register(d, tg.MessagesDeleteMessagesRequestTypeID, h.handleDeleteMessages)
	register(d, tg.MessagesDeleteHistoryRequestTypeID, h.handleDeleteHistory)
	register(d, tg.MessagesSetTypingRequestTypeID, h.handleSetTyping)
	register(d, tg.MessagesSendReactionRequestTypeID, h.handleSendReaction)
	register(d, tg.MessagesSendVoteRequestTypeID, h.handleSendVote)
	register(d, tg.MessagesGetPollResultsRequestTypeID, h.handleGetPollResults)
	register(d, tg.MessagesGetPollVotesRequestTypeID, h.handleGetPollVotes)
	register(d, tg.MessagesGetMessagesReactionsRequestTypeID, h.handleGetMessagesReactions)
	register(d, tg.MessagesGetMessageReactionsListRequestTypeID, h.handleGetMessageReactionsList)
	register(d, tg.MessagesGetSavedReactionTagsRequestTypeID, h.handleGetSavedReactionTags)
	register(d, tg.MessagesGetTopReactionsRequestTypeID, h.handleGetTopReactions)
	register(d, tg.MessagesGetRecentReactionsRequestTypeID, h.handleGetRecentReactions)
	register(d, tg.MessagesGetDefaultTagReactionsRequestTypeID, h.handleGetDefaultTagReactions)
	register(d, tg.MessagesGetAvailableEffectsRequestTypeID, h.handleGetAvailableEffects)
	register(d, tg.MessagesGetEmojiStickerGroupsRequestTypeID, h.handleGetEmojiStickerGroups)
	register(d, tg.MessagesGetAttachMenuBotsRequestTypeID, h.handleGetAttachMenuBots)
	register(d, tg.MessagesGetStickerSetRequestTypeID, h.handleGetStickerSet)
	register(d, tg.MessagesGetCustomEmojiDocumentsRequestTypeID, h.handleGetCustomEmojiDocuments)
	registerReply(d, tg.StickersCreateStickerSetRequestTypeID, h.handleCreateStickerSet)
	registerReply(d, tg.StickersAddStickerToSetRequestTypeID, h.handleAddStickerToSet)
	registerReply(d, tg.StickersRemoveStickerFromSetRequestTypeID, h.handleRemoveStickerFromSet)
	registerReply(d, tg.StickersChangeStickerPositionRequestTypeID, h.handleChangeStickerPosition)
	registerReply(d, tg.StickersChangeStickerRequestTypeID, h.handleChangeSticker)
	registerReply(d, tg.StickersSetStickerSetThumbRequestTypeID, h.handleSetStickerSetThumb)
	registerReply(d, tg.StickersRenameStickerSetRequestTypeID, h.handleRenameStickerSet)
	registerReply(d, tg.StickersDeleteStickerSetRequestTypeID, h.handleDeleteStickerSet)
	registerReply(d, tg.StickersCheckShortNameRequestTypeID, h.handleCheckStickerSetShortName)
	registerReply(d, tg.StickersSuggestShortNameRequestTypeID, h.handleSuggestStickerSetShortName)
	registerReply(d, tg.MessagesInstallStickerSetRequestTypeID, h.handleInstallStickerSet)
	registerReply(d, tg.MessagesUninstallStickerSetRequestTypeID, h.handleUninstallStickerSet)
	registerReply(d, tg.MessagesReorderStickerSetsRequestTypeID, h.handleReorderStickerSets)
	register(d, tg.MessagesGetStickersRequestTypeID, h.handleGetStickers)
	register(d, tg.MessagesGetArchivedStickersRequestTypeID, h.handleGetArchivedStickers)
	register(d, tg.MessagesSearchStickersRequestTypeID, h.handleSearchStickers)
	register(d, tg.MessagesSearchEmojiStickerSetsRequestTypeID, h.handleSearchEmojiStickerSets)
	register(d, tg.MessagesGetAllStickersRequestTypeID, h.handleGetAllStickers)
	register(d, tg.MessagesGetMyStickersRequestTypeID, h.handleGetMyStickers)
	register(d, tg.MessagesGetRecentStickersRequestTypeID, h.handleGetRecentStickers)
	register(d, tg.MessagesGetFavedStickersRequestTypeID, h.handleGetFavedStickers)
	register(d, tg.MessagesGetFeaturedStickersRequestTypeID, h.handleGetFeaturedStickers)
	register(d, tg.MessagesGetOldFeaturedStickersRequestTypeID, h.handleGetOldFeaturedStickers)
	register(d, tg.MessagesSearchStickerSetsRequestTypeID, h.handleSearchStickerSets)
	register(d, tg.MessagesGetEmojiStickersRequestTypeID, h.handleGetEmojiStickers)
	register(d, tg.MessagesGetFeaturedEmojiStickersRequestTypeID, h.handleGetFeaturedEmojiStickers)
	register(d, tg.MessagesSaveGifRequestTypeID, h.handleSaveGif)
	register(d, tg.MessagesGetSavedGifsRequestTypeID, h.handleGetSavedGifs)
	register(d, tg.MessagesGetEmojiGroupsRequestTypeID, h.handleGetEmojiGroups)
	register(d, tg.MessagesGetEmojiKeywordsDifferenceRequestTypeID, h.handleGetEmojiKeywordsDifference)
	register(d, tg.MessagesGetEmojiKeywordsLanguagesRequestTypeID, h.handleGetEmojiKeywordsLanguages)
	register(d, tg.MessagesGetAvailableReactionsRequestTypeID, h.handleGetAvailableReactions)
	register(d, tg.MessagesGetQuickRepliesRequestTypeID, h.handleGetQuickReplies)
	register(d, tg.MessagesGetScheduledHistoryRequestTypeID, h.handleGetScheduledHistory)
	register(d, tg.MessagesDeleteScheduledMessagesRequestTypeID, h.handleDeleteScheduledMessages)
	register(d, tg.MessagesSendScheduledMessagesRequestTypeID, h.handleSendScheduledMessages)
	register(d, tg.MessagesGetSearchCountersRequestTypeID, h.handleGetSearchCounters)
	register(d, tg.MessagesGetSavedHistoryRequestTypeID, h.handleGetSavedHistory)
	register(d, tg.MessagesGetPaidReactionPrivacyRequestTypeID, h.handleGetPaidReactionPrivacy)
	register(d, tg.MessagesGetSponsoredMessagesRequestTypeID, h.handleGetSponsoredMessages)
	register(d, tg.MessagesGetAllDraftsRequestTypeID, h.handleGetAllDrafts)
	register(d, tg.MessagesReceivedMessagesRequestTypeID, h.handleReceivedMessages)
	registerReplyAfterSuccess(d, tg.MessagesForwardMessagesRequestTypeID, func(c *mtproto.Conn, req *mtproto.Request) (bin.Encoder, *replyUpdate, func(), error) {
		return h.handleForwardMessagesAfterReplyOnConn(c, req)
	})
	register(d, tg.MessagesUpdatePinnedMessageRequestTypeID, h.handleUpdatePinnedMessage)
	register(d, tg.MessagesUnpinAllMessagesRequestTypeID, h.handleUnpinAllMessages)
	register(d, tg.MessagesCreateChatRequestTypeID, h.handleCreateChat)
	register(d, tg.MessagesDeleteChatRequestTypeID, h.handleDeleteChat)
	register(d, tg.MessagesGetFullChatRequestTypeID, h.handleGetFullChat)
	register(d, tg.MessagesSetChatAvailableReactionsRequestTypeID, h.handleSetChatAvailableReactions)
	register(d, tg.MessagesGetChatsRequestTypeID, h.handleGetChats)
	register(d, tg.MessagesEditChatTitleRequestTypeID, h.handleEditChatTitle)
	register(d, tg.MessagesEditChatPhotoRequestTypeID, h.handleEditChatPhoto)
	register(d, tg.MessagesEditChatAboutRequestTypeID, h.handleEditChatAbout)
	register(d, tg.MessagesEditChatAdminRequestTypeID, h.handleEditChatAdmin)
	register(d, tg.MessagesEditChatDefaultBannedRightsRequestTypeID, h.handleEditChatDefaultBannedRights)
	register(d, tg.MessagesAddChatUserRequestTypeID, h.handleAddChatUser)
	register(d, tg.MessagesDeleteChatUserRequestTypeID, h.handleDeleteChatUser)
	register(d, tg.ChannelsGetMessagesRequestTypeID, h.handleGetChannelMessages)
	register(d, tg.ChannelsDeleteMessagesRequestTypeID, h.handleDeleteChannelMessages)
	register(d, tg.ChannelsExportMessageLinkRequestTypeID, h.handleExportMessageLink)
	register(d, tg.MessagesExportChatInviteRequestTypeID, h.handleExportChatInvite)
	register(d, tg.MessagesCheckChatInviteRequestTypeID, h.handleCheckChatInvite)
	register(d, tg.MessagesImportChatInviteRequestTypeID, h.handleImportChatInvite)
	register(d, tg.MessagesGetExportedChatInvitesRequestTypeID, h.handleGetExportedChatInvites)
	registerNamed(d, revokeExportedChatInviteTypeID, "messages.revokeExportedChatInvite", h.handleRevokeExportedChatInvite)
	registerReplyAfterSuccess(d, tg.MessagesSendMediaRequestTypeID, func(c *mtproto.Conn, req *mtproto.Request) (bin.Encoder, *replyUpdate, func(), error) {
		return h.handleSendMediaAfterReplyOnConn(c, req)
	})
	register(d, tg.MessagesUploadMediaRequestTypeID, h.handleUploadMedia)
	registerReplyAfterSuccess(d, tg.MessagesSendMultiMediaRequestTypeID, func(c *mtproto.Conn, req *mtproto.Request) (bin.Encoder, *replyUpdate, func(), error) {
		return h.handleSendMultiMediaAfterReplyOnConn(c, req)
	})
	register(d, tg.ChannelsCreateChannelRequestTypeID, h.handleCreateChannel)
	register(d, tg.ChannelsDeleteChannelRequestTypeID, h.handleDeleteChannel)
	register(d, tg.ChannelsEditTitleRequestTypeID, h.handleEditChannelTitle)
	register(d, tg.ChannelsEditPhotoRequestTypeID, h.handleEditChannelPhoto)
	register(d, tg.ChannelsGetFullChannelRequestTypeID, h.handleGetFullChannel)
	register(d, tg.ChannelsReadHistoryRequestTypeID, h.handleChannelReadHistory)
	register(d, tg.ChannelsReadMessageContentsRequestTypeID, h.handleChannelReadMessageContents)
	register(d, tg.ChannelsTogglePreHistoryHiddenRequestTypeID, h.handleTogglePreHistoryHidden)
	register(d, tg.ChannelsToggleSignaturesRequestTypeID, h.handleToggleSignatures)
	register(d, tg.ChannelsToggleSlowModeRequestTypeID, h.handleToggleSlowMode)
	register(d, tg.ChannelsGetParticipantsRequestTypeID, h.handleGetParticipants)
	register(d, tg.ChannelsGetParticipantRequestTypeID, h.handleGetParticipant)
	register(d, tg.ChannelsGetChannelsRequestTypeID, h.handleGetChannels)
	register(d, tg.ChannelsInviteToChannelRequestTypeID, h.handleInviteToChannel)
	register(d, tg.ChannelsJoinChannelRequestTypeID, h.handleJoinChannel)
	registerNamed(d, joinChannelLayer234TypeID, "channels.joinChannel", h.handleJoinChannel)
	register(d, tg.ChannelsLeaveChannelRequestTypeID, h.handleLeaveChannel)
	register(d, tg.ChannelsEditAdminRequestTypeID, h.handleEditAdmin)
	register(d, tg.ChannelsEditBannedRequestTypeID, h.handleEditBanned)
	register(d, tg.ChannelsCheckUsernameRequestTypeID, h.handleCheckChannelUsername)
	register(d, tg.ChannelsGetAdminedPublicChannelsRequestTypeID, h.handleGetAdminedPublicChannels)
	register(d, tg.ChannelsGetChannelRecommendationsRequestTypeID, h.handleGetChannelRecommendations)
	register(d, tg.ChannelsGetSendAsRequestTypeID, h.handleGetSendAs)
	register(d, tg.ChannelsUpdateUsernameRequestTypeID, h.handleEditChannelUsername)
	register(d, tg.UploadSaveFilePartRequestTypeID, h.handleSaveFilePart)
	register(d, tg.UploadSaveBigFilePartRequestTypeID, h.handleSaveBigFilePart)
	register(d, tg.UploadGetFileRequestTypeID, h.handleGetFile)
	register(d, tg.ContactsResolvePhoneRequestTypeID, h.handleResolvePhone)
	register(d, tg.ContactsResolveUsernameRequestTypeID, h.handleResolveUsername)
	register(d, tg.ContactsSearchRequestTypeID, h.handleContactsSearch)
	register(d, tg.ContactsAddContactRequestTypeID, h.handleAddContact)
	register(d, tg.ContactsDeleteContactsRequestTypeID, h.handleDeleteContacts)
	register(d, tg.ContactsGetContactsRequestTypeID, h.handleGetContacts)
	register(d, tg.ContactsGetStatusesRequestTypeID, h.handleGetContactStatuses)
	register(d, tg.ContactsGetContactIDsRequestTypeID, h.handleGetContactIDs)
	register(d, tg.ContactsGetBirthdaysRequestTypeID, h.handleGetBirthdays)
	register(d, tg.ContactsGetSponsoredPeersRequestTypeID, h.handleGetSponsoredPeers)
	register(d, tg.ContactsGetTopPeersRequestTypeID, h.handleGetTopPeers)
	register(d, tg.ContactsBlockRequestTypeID, h.handleContactsBlock)
	register(d, tg.ContactsUnblockRequestTypeID, h.handleContactsUnblock)
	register(d, tg.ContactsGetBlockedRequestTypeID, h.handleContactsGetBlocked)
	register(d, tg.MessagesGetDhConfigRequestTypeID, h.handleGetDhConfig)
	register(d, tg.MessagesRequestEncryptionRequestTypeID, h.handleRequestEncryption)
	register(d, tg.MessagesAcceptEncryptionRequestTypeID, h.handleAcceptEncryption)
	register(d, tg.MessagesDiscardEncryptionRequestTypeID, h.handleDiscardEncryption)
	register(d, tg.MessagesSendEncryptedRequestTypeID, h.handleSendEncryptedMessage)
	register(d, tg.MessagesReceivedQueueRequestTypeID, h.handleReceivedQueue)
	register(d, tg.MessagesSearchRequestTypeID, h.handleSearch)
	register(d, tg.MessagesSearchGlobalRequestTypeID, h.handleSearchGlobal)
	register(d, tg.HelpGetPremiumPromoRequestTypeID, h.handleGetPremiumPromo)
	register(d, tg.AicomposeGetTonesRequestTypeID, h.handleGetTones)
	register(d, tg.StoriesGetAllStoriesRequestTypeID, h.handleGetAllStories)
	register(d, tg.EphemeralGetWelcomeMessagesRequestTypeID, h.handleGetWelcomeMessages)
	register(d, tg.StoriesGetPeerStoriesRequestTypeID, h.handleGetPeerStories)
	register(d, tg.StoriesGetPinnedStoriesRequestTypeID, h.handleGetPinnedStories)
	register(d, tg.StoriesGetStoriesArchiveRequestTypeID, h.handleGetStoriesArchive)
	register(d, tg.PaymentsGetStarsStatusRequestTypeID, h.handleGetStarsStatus)
	register(d, tg.PaymentsGetStarGiftActiveAuctionsRequestTypeID, h.handleGetStarGiftActiveAuctions)
	register(d, tg.PaymentsGetSavedStarGiftsRequestTypeID, h.handleGetSavedStarGifts)
	register(d, tg.PaymentsGetPremiumGiftCodeOptionsRequestTypeID, h.handleGetPremiumGiftCodeOptions)
	register(d, tg.CommunitiesGetJoinedCommunitiesRequestTypeID, h.handleGetJoinedCommunities)
	register(d, tg.MessagesReportFeedEventsRequestTypeID, h.handleReportFeedEvents)
	register(d, tg.MessagesGetTranscriptionModelsRequestTypeID, h.handleGetTranscriptionModels)
	register(d, tg.MessagesGetVoipModelsRequestTypeID, h.handleGetVoipModels)
	d.Fallback(mtproto.HandlerFunc(h.handleUnknownGated))
	var handler mtproto.Handler
	dispatcher := temporaryAuthKeyGate(d)
	if h.turnstileVerifier != nil {
		handler = mtproto.UnpackInvokeWithAfterMsgAndReCaptcha(dispatcher, h.handleInvokeAfterMsgRefusal)
	} else {
		handler = mtproto.UnpackInvokeWithAfterMsg(dispatcher, h.handleInvokeAfterMsgRefusal)
	}
	handler = mtproto.ConcurrentRPCs(handler, tg.MessagesGetSearchCountersRequestTypeID)
	// Do not let a session revocation overtake earlier concurrent reads on its connection.
	return &authenticatedActivityHandler{
		next: mtproto.ConcurrentRPCBarriers(handler,
			tg.AuthLogOutRequestTypeID,
			tg.AuthResetAuthorizationsRequestTypeID,
			tg.AccountResetAuthorizationRequestTypeID,
		),
		store: s,
		log:   log,
	}
}

func registerLangpackMethods(d *mtproto.Dispatcher, h *handlers) {
	registerLangpack(d, tg.HelpGetNearestDCRequestTypeID, "help.getNearestDc", h.handleHelpGetNearestDC)
	registerLangpack(d, tg.LangpackGetLanguagesRequestTypeID, "langpack.getLanguages", h.handleLangpackGetLanguages)
	registerLangpack(d, tg.LangpackGetLangPackRequestTypeID, "langpack.getLangPack", h.handleLangpackGetLangPack)
	registerLangpack(d, tg.LangpackGetLanguageRequestTypeID, "langpack.getLanguage", h.handleLangpackGetLanguage)
	registerLangpack(d, tg.LangpackGetStringsRequestTypeID, "langpack.getStrings", h.handleLangpackGetStrings)
	registerLangpack(d, tg.LangpackGetDifferenceRequestTypeID, "langpack.getDifference", h.handleLangpackGetDifference)
}

// checkRateLimit checks the per-account rate limit for the given surface.
// Returns nil when allowed, or a FLOOD_WAIT error when denied.
func (h *handlers) checkRateLimit(r *mtproto.Request, surface string, cfg store.RateLimitConfig) error {
	return h.checkRateLimitCost(r, surface, cfg, 1)
}

func callerRateLimitForRequest(r *mtproto.Request, cfg store.RateLimitConfig) store.RateLimitConfig {
	if r.Tailnet() {
		return store.RateLimitConfig{}
	}
	return cfg
}

// checkRateLimitCost checks the per-account rate limit for a request with the
// given token cost. Returns nil when allowed, or a FLOOD_WAIT error when denied.
func (h *handlers) checkRateLimitCost(r *mtproto.Request, surface string, cfg store.RateLimitConfig, cost int) error {
	if r.Tailnet() {
		return nil
	}
	result, err := h.store.CheckRateLimitCost(r.Ctx, r.UserID, surface, cfg, cost)
	return h.finishRateLimitCost(r, surface, result, err)
}

// checkRateLimitCostWithDeadline maps expiry of a request-local admission
// deadline to the retry response for a bounded operation. Caller cancellation
// keeps the regular storage-error behavior.
func (h *handlers) checkRateLimitCostWithDeadline(
	r *mtproto.Request, ctx context.Context, surface string, cfg store.RateLimitConfig, cost int,
) error {
	if r.Tailnet() {
		return nil
	}
	result, err := h.store.CheckRateLimitCost(ctx, r.UserID, surface, cfg, cost)
	if err != nil && r.Ctx.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return FloodWaitError(1)
	}
	return h.finishRateLimitCost(r, surface, result, err)
}

func (h *handlers) finishRateLimitCost(r *mtproto.Request, surface string, result *store.RateLimitResult, err error) error {
	if err != nil {
		h.log.Error("rate limit check", "user_id", r.UserID, "surface", surface, "err", err)
		return errInternal
	}
	if result != nil {
		h.recordRateLimitDenial(surface)
		return FloodWaitError(int(result.Wait / time.Second))
	}
	return nil
}

// checkRateLimitWindow checks the per-account rate limit for a surface whose
// accepted contract names a fixed backoff. Admission still comes from the shared
// account counter; only the pause a denied client is told about differs from
// checkRateLimit: it is the surface's whole window, so a denial halfway through
// asks for the same backoff as one at its start.
func (h *handlers) checkRateLimitWindow(r *mtproto.Request, surface string, cfg store.RateLimitConfig) error {
	if r.Tailnet() {
		return nil
	}
	if !cfg.Enabled() {
		return nil
	}
	result, err := h.store.CheckRateLimitCost(r.Ctx, r.UserID, surface, cfg, 1)
	if err != nil {
		h.log.Error("rate limit check", "user_id", r.UserID, "surface", surface, "err", err)
		return errInternal
	}
	if result != nil {
		h.recordRateLimitDenial(surface)
		return FloodWaitError(int(cfg.Window / time.Second))
	}
	return nil
}

// checkAndChargeRateLimitIP atomically checks and charges the per-IP rate limit
// for the given surface. Single atomic INSERT-ON-CONFLICT, so concurrent
// bursts cannot all pass before any charge. Returns nil when allowed, or a
// FLOOD_WAIT error when denied.
func (h *handlers) checkAndChargeRateLimitIP(r *mtproto.Request, surface string, cfg store.RateLimitConfig) error {
	if r.Tailnet() {
		return nil
	}
	if !cfg.Enabled() {
		return nil
	}
	key, ok := store.IPBucketKey(r.ClientAddr)
	if !ok {
		h.recordRateLimitDenial(surface)
		return FloodWaitError(int(cfg.Window / time.Second))
	}
	subjectID, err := keyToSubjectIDForListener(key, r.RateLimitListener)
	if err != nil {
		h.log.Error("rate limit: convert IP to subject", "err", err)
		return errInternal
	}
	result, err := h.store.CheckRateLimit(r.Ctx, subjectID, surface, cfg)
	if err != nil {
		h.log.Error("rate limit: IP check-and-charge", "err", err)
		return errInternal
	}
	if result != nil {
		h.recordRateLimitDenial(surface)
		return FloodWaitError(int(result.Wait / time.Second))
	}
	return nil
}

// reserveRateLimitIP atomically reserves a token for the per-IP rate limit.
// Returns a reservation on success, a denial result on rejection, or an error
// on storage failure. Used by checkPassword for the reserve-then-refund pattern.
func (h *handlers) reserveRateLimitIP(r *mtproto.Request, surface string, cfg store.RateLimitConfig) (*store.RateLimitReservation, *store.RateLimitResult, error) {
	if r.Tailnet() {
		return nil, nil, nil
	}
	if !cfg.Enabled() {
		return nil, nil, nil
	}
	key, ok := store.IPBucketKey(r.ClientAddr)
	if !ok {
		h.recordRateLimitDenial(surface)
		return nil, nil, FloodWaitError(int(cfg.Window / time.Second))
	}
	subjectID, err := keyToSubjectIDForListener(key, r.RateLimitListener)
	if err != nil {
		h.log.Error("rate limit: convert IP to subject", "err", err)
		return nil, nil, errInternal
	}
	return h.store.ReserveRateLimit(r.Ctx, subjectID, surface, cfg)
}

// refundRateLimitIP refunds a previously reserved per-IP rate-limit token.
// No-op when the reservation is nil.
func (h *handlers) refundRateLimitIP(r *mtproto.Request, surface string, res *store.RateLimitReservation) error {
	if r.Tailnet() || res == nil {
		return nil
	}
	key, ok := store.IPBucketKey(r.ClientAddr)
	if !ok {
		return nil
	}
	subjectID, err := keyToSubjectIDForListener(key, r.RateLimitListener)
	if err != nil {
		h.log.Error("rate limit: convert IP to subject", "err", err)
		return err
	}
	return h.store.RefundRateLimit(r.Ctx, subjectID, surface, res)
}

// recordRateLimitDenial keeps telemetry observational: a broken recorder must
// never change the rate-limit decision or the RPC response.
func (h *handlers) recordRateLimitDenial(surface string) {
	if h.rateLimitMetrics == nil && h.rateLimitRecorder == nil {
		return
	}
	var failed bool
	if h.rateLimitRecorder != nil {
		failed = store.InvokeRecorder(func() error { return h.rateLimitRecorder(surface) })
	} else {
		failed = store.InvokeRecorder(func() error {
			return h.rateLimitMetrics.RecordRateLimitDenialResult(surface)
		})
	}
	if failed {
		store.ReportRecorderFailure(h.log, h.rateLimitMetrics, store.RecorderFailureRateLimitDenial)
	}
}

// provisionalAllowList holds the method IDs that a provisional session may call.
// A provisional session is a username-mode account with no verifier: it can
// read its dialogs and server configuration, set its password, check password
// state, or log out. auth.bindTempAuthKey passes the gate so its handler can
// answer a second bind with TEMP_AUTH_KEY_ALREADY_BOUND; the handler itself
// verifies the bind and grants nothing to a session it does not validate.
var provisionalAllowList = map[uint32]bool{
	tg.AuthBindTempAuthKeyRequestTypeID:           true,
	tg.HelpGetConfigRequestTypeID:                 true,
	tg.HelpGetAppConfigRequestTypeID:              true,
	tg.HelpGetNearestDCRequestTypeID:              true,
	tg.LangpackGetLanguagesRequestTypeID:          true,
	tg.LangpackGetLangPackRequestTypeID:           true,
	tg.LangpackGetLanguageRequestTypeID:           true,
	tg.LangpackGetStringsRequestTypeID:            true,
	tg.LangpackGetDifferenceRequestTypeID:         true,
	tg.AccountGetPasswordRequestTypeID:            true,
	tg.AccountUpdatePasswordSettingsRequestTypeID: true,
	tg.AuthLogOutRequestTypeID:                    true,
	tg.MessagesGetDialogsRequestTypeID:            true,
}

// provisionalBlocked reports whether req hits the provisional gate for a
// registered method with the given TL constructor id. It is called only by
// registerRevoke; the handleUnknownGated fallback uses its own inline check
// (req.UserID != 0 && req.Provisional).
func provisionalBlocked(id uint32, req *mtproto.Request) bool {
	return req.UserID != 0 && req.Provisional && !provisionalAllowList[id]
}

// keyToSubjectID derives a deterministic int64 subject ID from an IP bucket
// prefix, so per-IP rate limits can use the same CheckRateLimit surface as
// per-account limits.
func keyToSubjectID(key netip.Prefix) (int64, error) {
	h := fnv1a64(key.String())
	return int64(h), nil //nolint:gosec // only used as a rate-limit subject ID
}

func keyToSubjectIDForListener(key netip.Prefix, listener store.RateLimitListener) (int64, error) {
	if listener == store.RateLimitListenerTailnet {
		return keyToSubjectID(key)
	}
	if listener != store.RateLimitListenerPublic {
		return 0, fmt.Errorf("unknown rate-limit listener %d", listener)
	}
	h := fnv1a64("listener:public\x00" + key.String())
	return int64(h), nil //nolint:gosec // only used as a rate-limit subject ID
}

// fnv1a64 computes the FNV-1a 64-bit hash of s.
func fnv1a64(s string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := range len(s) {
		h ^= uint64(s[i])
		h *= prime64
	}
	return h
}

func register(d *mtproto.Dispatcher, id uint32, fn methodFunc) {
	registerNamed(d, id, "", fn)
}

func registerNamed(d *mtproto.Dispatcher, id uint32, name string, fn methodFunc) {
	registerReplyNamed(d, id, name, func(_ *mtproto.Conn, req *mtproto.Request) (bin.Encoder, func(), error) {
		res, err := fn(req)
		return res, nil, err
	})
}

func registerWithConn(d *mtproto.Dispatcher, id uint32, fn connMethodFunc) {
	registerReply(d, id, func(c *mtproto.Conn, req *mtproto.Request) (bin.Encoder, func(), error) {
		res, err := fn(c, req)
		return res, nil, err
	})
}

// registerRevoke registers fn and runs its afterReply hook once the reply write
// has been attempted, whether or not that write succeeded: the revocation it
// announces has already committed, so it must propagate either way.
// The shared registerReply path applies the provisional gate to both register
// and registerRevoke callers (including auth.logOut and
// account.resetAuthorization).
func registerRevoke(d *mtproto.Dispatcher, id uint32, fn revokeFunc) {
	registerReply(d, id, func(_ *mtproto.Conn, req *mtproto.Request) (bin.Encoder, func(), error) {
		return fn(req)
	})
}

// registerReply applies the common provisional gate, RPC error mapping, and
// reply write around a method-specific function.
func registerReply(d *mtproto.Dispatcher, id uint32, fn registeredFunc) {
	registerReplyNamed(d, id, "", fn)
}

func registerReplyNamed(d *mtproto.Dispatcher, id uint32, name string, fn registeredFunc) {
	registerReplyNamedMode(d, id, name, fn)
}

// registerReplyAfterSuccess is the send path's reply ordering boundary: the
// returned hook runs only after the RPC result reached the transport. A sender
// notification emitted before that point can push a later pts to the same
// connection before its RPC result establishes the skipped pts.
func registerReplyAfterSuccess(d *mtproto.Dispatcher, id uint32, fn orderedRegisteredFunc) {
	handler := func(c *mtproto.Conn, req *mtproto.Request) error {
		if provisionalBlocked(id, req) {
			return c.SendErr(req, errAuthKeyUnreg)
		}
		normalizeLegacyInputReplyTo(req.BodyBuffer())
		res, update, afterReply, err := fn(c, req)
		if err != nil {
			var rpc *tgerr.Error
			if !errors.As(err, &rpc) {
				rpc = errInternal
			}
			return c.SendErr(req, rpc)
		}
		var sendErr error
		switch {
		case update == nil:
			sendErr = c.SendResult(req, res)
		case update.setPushWatermark:
			sendErr = c.SendResultAndSetPushWatermark(req, res, update.owner, update.authKey, update.pts)
		default:
			sendErr = c.SendResultAndMarkRPCUpdate(req, res, update.owner, update.authKey, update.pts)
		}
		if sendErr != nil {
			if update != nil && update.onFailure != nil {
				update.onFailure()
			}
			return sendErr
		}
		if afterReply != nil {
			afterReply()
		}
		return nil
	}
	d.HandleFunc(id, handler)
}

func registerReplyNamedMode(d *mtproto.Dispatcher, id uint32, name string, fn registeredFunc) {
	handler := func(c *mtproto.Conn, req *mtproto.Request) error {
		// Provisional gate: blocks all authorized RPCs except the allow-list.
		// Does not apply when UserID == 0 (unauthenticated keys already
		// handled per-method).
		if provisionalBlocked(id, req) {
			return c.SendErr(req, errAuthKeyUnreg)
		}
		normalizeLegacyInputReplyTo(req.BodyBuffer())
		res, afterReply, err := fn(c, req)
		if err != nil {
			var rpc *tgerr.Error
			if !errors.As(err, &rpc) {
				rpc = errInternal
			}
			return c.SendErr(req, rpc)
		}
		sendErr := c.SendResult(req, res)
		if afterReply != nil {
			afterReply()
		}
		return sendErr
	}
	if name == "" {
		d.HandleFunc(id, handler)
		return
	}
	d.HandleFuncNamed(id, name, handler)
}
