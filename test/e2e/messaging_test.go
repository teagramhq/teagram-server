package e2e_test

import (
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/exchange"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/photothumb"
	"github.com/teagramhq/teagram-server/internal/rsakey"
	"github.com/teagramhq/teagram-server/internal/store"
)

// --- per-phone code sink (two clients log in at once) ---

type multiCodeSink struct {
	mu                  sync.Mutex
	chans               map[string]chan string
	internalAckFailures []string
	successfulAckEvents chan []uint32
}

func newMultiCodeSink() *multiCodeSink {
	return &multiCodeSink{
		chans:               map[string]chan string{},
		successfulAckEvents: make(chan []uint32, 32),
	}
}

func (m *multiCodeSink) chFor(phone string) chan string {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch, ok := m.chans[phone]
	if !ok {
		ch = make(chan string, 1)
		m.chans[phone] = ch
	}
	return ch
}

func (m *multiCodeSink) wait(ctx context.Context, phone string) (string, error) {
	select {
	case code := <-m.chFor(phone):
		return code, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (m *multiCodeSink) Logger() *slog.Logger                     { return slog.New(m) }
func (m *multiCodeSink) Enabled(context.Context, slog.Level) bool { return true }
func (m *multiCodeSink) WithAttrs([]slog.Attr) slog.Handler       { return m }
func (m *multiCodeSink) WithGroup(string) slog.Handler            { return m }

func (m *multiCodeSink) Handle(_ context.Context, r slog.Record) error {
	var identity, code, operation, errorName string
	var rpcTypeIDs []uint32
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "phone":
			identity = a.Value.String()
		case "code":
			code = a.Value.String()
		case "operation":
			operation = a.Value.String()
		case "error":
			errorName = a.Value.String()
		case "rpc_type_id", "rpc_type_ids":
			rpcTypeIDs = appendRPCTypeIDs(rpcTypeIDs, a.Value)
		}
		return true
	})
	if r.Message == "server operation succeeded" && operation == "msgs_ack" && len(rpcTypeIDs) > 0 {
		select {
		case m.successfulAckEvents <- append([]uint32(nil), rpcTypeIDs...):
		default:
		}
	}
	if r.Message == "server operation failed" && operation == "msgs_ack" && errorName == "internal" {
		m.mu.Lock()
		m.internalAckFailures = append(m.internalAckFailures, "msgs_ack error=internal")
		m.mu.Unlock()
	}
	if identity != "" && code != "" {
		keys := []string{identity}
		if phone, ok := smokePhoneForUsername(identity); ok {
			keys = append(keys, phone)
		}
		for _, key := range keys {
			select {
			case m.chFor(key) <- code:
			default:
			}
		}
	}
	return nil
}

func appendRPCTypeIDs(dst []uint32, value slog.Value) []uint32 {
	appendID := func(id uint64) []uint32 {
		if id > uint64(^uint32(0)) {
			return dst
		}
		return append(dst, uint32(id))
	}
	switch value.Kind() {
	case slog.KindUint64:
		return appendID(value.Uint64())
	case slog.KindAny:
		switch ids := value.Any().(type) {
		case uint32:
			return append(dst, ids)
		case uint64:
			return appendID(ids)
		case []uint32:
			return append(dst, ids...)
		}
	}
	return dst
}

func (m *multiCodeSink) internalAckFailureRecords() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.internalAckFailures...)
}

func (m *multiCodeSink) drainSuccessfulAckEvents() {
	for {
		select {
		case <-m.successfulAckEvents:
		default:
			return
		}
	}
}

func (m *multiCodeSink) waitForSuccessfulAck(ctx context.Context, targetRPCTypeIDs ...uint32) error {
	if len(targetRPCTypeIDs) == 0 {
		return errors.New("wait for successful msgs_ack requires target RPC constructor IDs")
	}
	for {
		select {
		case rpcTypeIDs := <-m.successfulAckEvents:
			if hasMatchingRPCTypeID(rpcTypeIDs, targetRPCTypeIDs) {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func hasMatchingRPCTypeID(actual, target []uint32) bool {
	for _, actualID := range actual {
		if slices.Contains(target, actualID) {
			return true
		}
	}
	return false
}

// --- client-side update collector ---

// serviceMsgEnvelope carries a service message from a direct, group, or channel
// update, together with the Chats list of the envelope it arrived in.
type serviceMsgEnvelope struct {
	svc   *tg.MessageService
	chats []tg.ChatClass
}

type chanMsgUpdate struct {
	Msg *tg.Message
	Pts int
}

type chanEditUpdate struct {
	Msg *tg.Message
	Pts int
}

type messagePtsUpdate struct {
	Message  *tg.Message
	Pts      int
	PtsCount int
}

type deletePtsUpdate struct {
	Messages []int
	Pts      int
	PtsCount int
}

type channelUpdateEnvelope struct {
	Update *tg.UpdateChannel
	Chats  []tg.ChatClass
}

type chatUpdateEnvelope struct {
	Update *tg.UpdateChat
	Chats  []tg.ChatClass
}

type chatParticipantDeleteEnvelope struct {
	Update *tg.UpdateChatParticipantDelete
	Chats  []tg.ChatClass
}

type updateCollector struct {
	batches        chan tg.UpdatesClass
	newMsg         chan *tg.Message
	newMsgPts      chan messagePtsUpdate
	editMsg        chan *tg.Message
	delMsg         chan []int
	delMsgPts      chan deletePtsUpdate
	readInbox      chan *tg.UpdateReadHistoryInbox
	readOutbox     chan int
	readOutboxPts  chan int
	typing         chan int64
	userTyping     chan *tg.UpdateUserTyping
	chatTyping     chan *tg.UpdateChatUserTyping
	channelTyping  chan *tg.UpdateChannelUserTyping
	serviceMsg     chan serviceMsgEnvelope
	newChannelMsg  chan chanMsgUpdate
	editChannelMsg chan chanEditUpdate
	delChannelMsg  chan *tg.UpdateDeleteChannelMessages
	channelUpdate  chan channelUpdateEnvelope
	chatUpdate     chan chatUpdateEnvelope
	chatRemoval    chan chatParticipantDeleteEnvelope
	chatAdmin      chan *tg.UpdateChatParticipantAdmin
	userStatus     chan *tg.UpdateUserStatus
	msgReactions   chan *tg.UpdateMessageReactions
	pollResults    chan *tg.UpdateMessagePoll
	pinnedMsg      chan *tg.UpdatePinnedMessages
	pinnedChanMsg  chan *tg.UpdatePinnedChannelMessages
	dialogFilter   chan *tg.UpdateDialogFilter
	dialogFilters  chan *tg.UpdateDialogFilters
	pinnedDialogs  chan *tg.UpdatePinnedDialogs
	dialogUnread   chan *tg.UpdateDialogUnreadMark
	notifySettings chan *tg.UpdateNotifySettings
	stickerSets    chan *tg.UpdateStickerSets
	drafts         chan *tg.UpdateDraftMessage
	points         chan int
}

func newUpdateCollector() *updateCollector {
	return &updateCollector{
		batches:        make(chan tg.UpdatesClass, 64),
		newMsg:         make(chan *tg.Message, 4),
		newMsgPts:      make(chan messagePtsUpdate, 64),
		editMsg:        make(chan *tg.Message, 4),
		delMsg:         make(chan []int, 64),
		delMsgPts:      make(chan deletePtsUpdate, 64),
		readInbox:      make(chan *tg.UpdateReadHistoryInbox, 4),
		readOutbox:     make(chan int, 4),
		readOutboxPts:  make(chan int, 4),
		typing:         make(chan int64, 4),
		userTyping:     make(chan *tg.UpdateUserTyping, 4),
		chatTyping:     make(chan *tg.UpdateChatUserTyping, 8),
		channelTyping:  make(chan *tg.UpdateChannelUserTyping, 8),
		serviceMsg:     make(chan serviceMsgEnvelope, 4),
		newChannelMsg:  make(chan chanMsgUpdate, 4),
		editChannelMsg: make(chan chanEditUpdate, 4),
		delChannelMsg:  make(chan *tg.UpdateDeleteChannelMessages, 4),
		channelUpdate:  make(chan channelUpdateEnvelope, 4),
		chatUpdate:     make(chan chatUpdateEnvelope, 4),
		chatRemoval:    make(chan chatParticipantDeleteEnvelope, 4),
		chatAdmin:      make(chan *tg.UpdateChatParticipantAdmin, 4),
		userStatus:     make(chan *tg.UpdateUserStatus, 8),
		msgReactions:   make(chan *tg.UpdateMessageReactions, 8),
		pollResults:    make(chan *tg.UpdateMessagePoll, 8),
		pinnedMsg:      make(chan *tg.UpdatePinnedMessages, 8),
		pinnedChanMsg:  make(chan *tg.UpdatePinnedChannelMessages, 8),
		dialogFilter:   make(chan *tg.UpdateDialogFilter, 8),
		dialogFilters:  make(chan *tg.UpdateDialogFilters, 8),
		pinnedDialogs:  make(chan *tg.UpdatePinnedDialogs, 8),
		dialogUnread:   make(chan *tg.UpdateDialogUnreadMark, 8),
		notifySettings: make(chan *tg.UpdateNotifySettings, 16),
		stickerSets:    make(chan *tg.UpdateStickerSets, 8),
		drafts:         make(chan *tg.UpdateDraftMessage, 8),
		points:         make(chan int, 8),
	}
}

func (u *updateCollector) Handle(_ context.Context, upd tg.UpdatesClass) error {
	send(u.batches, upd)
	switch t := upd.(type) {
	case *tg.Updates:
		for _, x := range t.Updates {
			u.dispatch(x, t.Chats)
		}
	case *tg.UpdateShort:
		u.dispatch(t.Update, nil)
	}
	return nil
}

func (u *updateCollector) dispatch(x tg.UpdateClass, chats []tg.ChatClass) {
	switch up := x.(type) {
	case *tg.UpdateNewMessage:
		switch m := up.Message.(type) {
		case *tg.Message:
			send(u.newMsg, m)
			send(u.newMsgPts, messagePtsUpdate{Message: m, Pts: up.Pts, PtsCount: up.PtsCount})
			send(u.points, up.Pts)
		case *tg.MessageService:
			send(u.serviceMsg, serviceMsgEnvelope{svc: m, chats: chats})
		}
	case *tg.UpdateEditMessage:
		if m, ok := up.Message.(*tg.Message); ok {
			send(u.editMsg, m)
		}
	case *tg.UpdateDeleteMessages:
		send(u.delMsg, up.Messages)
		send(u.delMsgPts, deletePtsUpdate{Messages: up.Messages, Pts: up.Pts, PtsCount: up.PtsCount})
	case *tg.UpdateReadHistoryInbox:
		send(u.readInbox, up)
	case *tg.UpdateReadHistoryOutbox:
		send(u.readOutbox, up.MaxID)
		send(u.readOutboxPts, up.Pts)
	case *tg.UpdateUserTyping:
		send(u.userTyping, up)
		send(u.typing, up.UserID)
	case *tg.UpdateChatUserTyping:
		send(u.chatTyping, up)
	case *tg.UpdateChannelUserTyping:
		send(u.channelTyping, up)
	case *tg.UpdateNewChannelMessage:
		switch m := up.Message.(type) {
		case *tg.Message:
			send(u.newChannelMsg, chanMsgUpdate{Msg: m, Pts: up.Pts})
		case *tg.MessageService:
			send(u.serviceMsg, serviceMsgEnvelope{svc: m, chats: chats})
		}
	case *tg.UpdateEditChannelMessage:
		if m, ok := up.Message.(*tg.Message); ok {
			send(u.editChannelMsg, chanEditUpdate{Msg: m, Pts: up.Pts})
		}
	case *tg.UpdateDeleteChannelMessages:
		send(u.delChannelMsg, up)
	case *tg.UpdateChannel:
		send(u.channelUpdate, channelUpdateEnvelope{Update: up, Chats: chats})
	case *tg.UpdateChat:
		send(u.chatUpdate, chatUpdateEnvelope{Update: up, Chats: chats})
	case *tg.UpdateChatParticipantDelete:
		send(u.chatRemoval, chatParticipantDeleteEnvelope{Update: up, Chats: chats})
	case *tg.UpdateChatParticipantAdmin:
		send(u.chatAdmin, up)
	case *tg.UpdateUserStatus:
		send(u.userStatus, up)
	case *tg.UpdateMessageReactions:
		send(u.msgReactions, up)
	case *tg.UpdateMessagePoll:
		send(u.pollResults, up)
	case *tg.UpdatePinnedMessages:
		send(u.pinnedMsg, up)
	case *tg.UpdatePinnedChannelMessages:
		send(u.pinnedChanMsg, up)
	case *tg.UpdateDialogFilter:
		send(u.dialogFilter, up)
	case *tg.UpdateDialogFilters:
		send(u.dialogFilters, up)
	case *tg.UpdatePinnedDialogs:
		send(u.pinnedDialogs, up)
	case *tg.UpdateDialogUnreadMark:
		send(u.dialogUnread, up)
	case *tg.UpdateNotifySettings:
		send(u.notifySettings, up)
	case *tg.UpdateStickerSets:
		send(u.stickerSets, up)
	case *tg.UpdateDraftMessage:
		send(u.drafts, up)
	}
}

func tcpPort(t *testing.T, ln net.Listener) int {
	t.Helper()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener addr type = %T", ln.Addr())
	}
	return addr.Port
}

func send[T any](ch chan T, v T) {
	select {
	case ch <- v:
	default:
	}
}

// recvOrCtx receives one value from ch, bounded only by the test's own context,
// and fails naming what it was waiting for. The bound is deliberately the whole
// test budget and never a sub-deadline: under full parallelism a wait can sit
// runnable but unscheduled for tens of seconds (Postgres template lock, CPU
// contention from other packages), and a fixed constant turns that into a
// failure of whichever wait the scheduler starved rather than of the code.
func recvOrCtx[T any](t *testing.T, ctx context.Context, ch chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %s: %s", what, contextFailureDescription(ctx))
		var zero T
		return zero
	}
}

// bootServerWithDelivery boots a server plus its LISTEN/NOTIFY delivery listener,
// wired to the server's session registry, and returns a stop function.
func bootServerWithDelivery(t *testing.T, ctx context.Context, key *rsa.PrivateKey, dcID int, st *store.Store, dsn string, log *slog.Logger, ln net.Listener) func() {
	t.Helper()
	_, stop := bootServerWithRegistry(t, ctx, key, dcID, st, dsn, log, ln)
	return stop
}

// bootServerWithRegistry is bootServerWithDelivery plus the booted server's
// session registry, for tests that assert which sockets a replica still holds.
func bootServerWithRegistry(t *testing.T, ctx context.Context, key *rsa.PrivateKey, dcID int, st *store.Store, dsn string, log *slog.Logger, ln net.Listener) (*mtproto.SessionRegistry, func()) {
	t.Helper()
	return bootServerWithLimits(t, ctx, key, dcID, st, dsn, log, ln, config.RateLimitsConfig{})
}

// bootServerWithLimits is bootServerWithRegistry against a chosen rate-limit
// configuration, for the tests whose subject is what the shipped numbers do to
// an ordinary client.
func bootServerWithLimits(
	t *testing.T, ctx context.Context, key *rsa.PrivateKey, dcID int, st *store.Store,
	dsn string, log *slog.Logger, ln net.Listener, rateLimits config.RateLimitsConfig,
) (*mtproto.SessionRegistry, func()) {
	t.Helper()
	return bootServerWithLimitsAndRegistrationMode(t, ctx, key, dcID, st, dsn, log, ln, rateLimits, config.RegistrationClosed)
}

func bootServerWithLimitsAndRegistrationMode(
	t *testing.T, ctx context.Context, key *rsa.PrivateKey, dcID int, st *store.Store,
	dsn string, log *slog.Logger, ln net.Listener, rateLimits config.RateLimitsConfig, regMode config.RegistrationMode,
) (*mtproto.SessionRegistry, func()) {
	t.Helper()
	return bootServerWithLimitsAndRegistrationModeAndBlobs(t, ctx, key, dcID, st, dsn, log, ln, rateLimits, regMode, testBlobs(t))
}

func bootServerWithLimitsAndRegistrationModeAndBlobs(
	t *testing.T, ctx context.Context, key *rsa.PrivateKey, dcID int, st *store.Store,
	dsn string, log *slog.Logger, ln net.Listener, rateLimits config.RateLimitsConfig,
	regMode config.RegistrationMode, blobs blob.Store, photoThumbs ...*photothumb.Supervisor,
) (*mtproto.SessionRegistry, func()) {
	t.Helper()
	return bootServerWithLimitsAndRegistrationModeAndBlobsAndStatus(t, ctx, key, dcID, st, dsn, log, ln, rateLimits, regMode, blobs, false, photoThumbs...)
}

func bootServerWithLimitsAndRegistrationModeAndBlobsAndStatus(
	t *testing.T, ctx context.Context, key *rsa.PrivateKey, dcID int, st *store.Store,
	dsn string, log *slog.Logger, ln net.Listener, rateLimits config.RateLimitsConfig,
	regMode config.RegistrationMode, blobs blob.Store, persistStatus bool, photoThumbs ...*photothumb.Supervisor,
) (*mtproto.SessionRegistry, func()) {
	t.Helper()
	return bootServerWithLimitsAndRegistrationModeAndBlobsAndStatusWithDeliveryHook(
		t, ctx, key, dcID, st, dsn, log, ln, rateLimits, regMode, blobs, persistStatus, nil, photoThumbs...,
	)
}

func bootServerWithLimitsAndRegistrationModeAndBlobsAndStatusWithDeliveryHook(
	t *testing.T, ctx context.Context, key *rsa.PrivateKey, dcID int, st *store.Store,
	dsn string, log *slog.Logger, ln net.Listener, rateLimits config.RateLimitsConfig,
	regMode config.RegistrationMode, blobs blob.Store, persistStatus bool,
	beforeDelivery func(context.Context, int64), photoThumbs ...*photothumb.Supervisor,
) (*mtproto.SessionRegistry, func()) {
	t.Helper()
	return bootServerWithLimitsAndRegistrationModeAndBlobsAndStatusWithDeliveryHookAndTurnstileAndWelcomeChannel(
		t, ctx, key, dcID, st, dsn, log, ln, rateLimits, regMode, blobs, persistStatus,
		beforeDelivery, "", nil, "", false, config.RecoveryEmailOff, nil, photoThumbs...,
	)
}

func bootServerWithLimitsAndRegistrationModeAndBlobsAndStatusWithDeliveryHookAndTurnstileAndWelcomeChannel(
	t *testing.T, ctx context.Context, key *rsa.PrivateKey, dcID int, st *store.Store,
	dsn string, log *slog.Logger, ln net.Listener, rateLimits config.RateLimitsConfig,
	regMode config.RegistrationMode, blobs blob.Store, persistStatus bool,
	beforeDelivery func(context.Context, int64), turnstileSiteKey string,
	turnstileVerifier api.SignUpTurnstileVerifier, welcomeChannel string, turnstileSignInEnabled bool,
	recoveryEmailMode config.RecoveryEmailMode,
	suppressChannelPostDelivery func(channelID int64) bool,
	photoThumbs ...*photothumb.Supervisor,
) (*mtproto.SessionRegistry, func()) {
	t.Helper()
	return bootServerWithLimitsAndRegistrationModeAndBlobsAndStatusWithDeliveryHookAndTurnstileAndWelcomeChannelAndStickerCatalog(
		t, ctx, key, dcID, st, dsn, log, ln, rateLimits, regMode, blobs, persistStatus,
		beforeDelivery, turnstileSiteKey, turnstileVerifier, welcomeChannel, turnstileSignInEnabled,
		recoveryEmailMode, suppressChannelPostDelivery, config.DefaultSignUpTermsOfService,
		nil, 0, config.StickerImportOn, 0, config.DefaultUserInviteMinAccountAge, false, false, photoThumbs...,
	)
}

func bootServerWithLimitsAndRegistrationModeAndBlobsAndStatusWithDeliveryHookAndTurnstileAndWelcomeChannelAndStickerCatalog(
	t *testing.T, ctx context.Context, key *rsa.PrivateKey, dcID int, st *store.Store,
	dsn string, log *slog.Logger, ln net.Listener, rateLimits config.RateLimitsConfig,
	regMode config.RegistrationMode, blobs blob.Store, persistStatus bool,
	beforeDelivery func(context.Context, int64), turnstileSiteKey string,
	turnstileVerifier api.SignUpTurnstileVerifier, welcomeChannel string, turnstileSignInEnabled bool,
	recoveryEmailMode config.RecoveryEmailMode,
	suppressChannelPostDelivery func(channelID int64) bool,
	signUpTermsOfService string,
	stickerSets *api.StickerSetCatalog,
	uploadMaxFileBytes int64,
	stickerImportMode config.StickerImportMode,
	userInviteQuota int,
	userInviteMinAccountAge time.Duration,
	uploadsDisabled bool,
	demoGeneralChatEnabled bool,
	photoThumbs ...*photothumb.Supervisor,
) (*mtproto.SessionRegistry, func()) {
	t.Helper()
	tgcfg := fixtureConfigForListener(t, dcID, ln)
	// Sign-in here reads the code off the log, so the gated line must be on.
	dialogFilterSync := api.NewDialogFilterSync()
	var photoThumb *photothumb.Supervisor
	if len(photoThumbs) > 0 {
		photoThumb = photoThumbs[0]
	}
	maxFileBytes := int64(100 << 20)
	if uploadMaxFileBytes > 0 {
		maxFileBytes = uploadMaxFileBytes
	}
	handler := api.NewWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstileAndWelcomeChannelAndSignInAndStickerCatalogAndUserInviteQuotaAndDemoGeneralChat(
		st, dcID, tgcfg, log, true, maxFileBytes, blobs, 2<<30,
		pgtest.PeerDeriver(), pgtest.PhotoDeriver(), rateLimits, regMode,
		dialogFilterSync, photoThumb, config.DefaultUploadPartTTL,
		turnstileSiteKey, turnstileVerifier, welcomeChannel, turnstileSignInEnabled, recoveryEmailMode,
		signUpTermsOfService, stickerSets, stickerImportMode, userInviteQuota, userInviteMinAccountAge, uploadsDisabled, nil, "", demoGeneralChatEnabled,
	)
	server := mtproto.New(exchange.PrivateKey{RSA: key}, dcID, mtproto.NewPgAuthKeyStore(st), handler, log)
	if persistStatus {
		server.OnStatusChange(func(ctx context.Context, userID int64, online bool) {
			if err := st.SetUserStatus(ctx, userID, online); err != nil {
				log.Error("set user status", "user_id", userID, "online", online, "err", err)
				return
			}
			if err := st.Notify(ctx, store.ChannelStatus, store.StatusPayload(userID, online)); err != nil {
				log.Error("notify user status", "user_id", userID, "online", online, "err", err)
			}
		})
	}

	updater := api.NewUpdaterWithDialogFilterSyncAndStickerCatalog(st, dcID, server.Registry(), log, pgtest.PeerDeriver(), dialogFilterSync, stickerSets)
	deliverChannelPost := updater.DeliverChannelPost
	if suppressChannelPostDelivery != nil {
		deliverChannelPost = func(ctx context.Context, channelID int64) {
			if suppressChannelPostDelivery(channelID) {
				return
			}
			updater.DeliverChannelPost(ctx, channelID)
		}
	}
	deliver := updater.Deliver
	if beforeDelivery != nil {
		deliver = func(ctx context.Context, userID int64) {
			beforeDelivery(ctx, userID)
			updater.Deliver(ctx, userID)
		}
	}
	_, stopListener, err := store.StartListenerWithDialogPinsAndStickerSets(ctx, dsn, deliver, updater.DeliverTyping, updater.Evict, deliverChannelPost, updater.DeliverEncryption, updater.DeliverStatus, updater.DeliverEncryptedMsg, updater.DeliverReactions, updater.DeliverPinned, updater.MarkDialogFilters, updater.DeliverDialogPins, updater.DeliverStickerSets, updater.DialogFilterListenerReconnected, log)
	if err != nil {
		t.Fatalf("start listener: %v", err)
	}
	stopDialogFilterRecovery := updater.StartDialogFilterRecovery(ctx)

	srvCtx, srvCancel := context.WithCancel(ctx)
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(srvCtx, ln) }()

	var once bool
	return server.Registry(), func() {
		if once {
			return
		}
		once = true
		srvCancel()
		if serr := <-serveErr; serr != nil && !errors.Is(serr, context.Canceled) {
			t.Errorf("server serve: %v", serr)
		}
		if lerr := stopListener(); lerr != nil {
			t.Errorf("listener stop: %v", lerr)
		}
		stopDialogFilterRecovery()
	}
}

// interactiveClient logs in, publishes its self id, then serves commands from
// cmds until the channel closes or ctx ends. Pushed updates reach collector on
// the client's own reader goroutine, independent of the command loop.
type command struct {
	fn   func(ctx context.Context, api *tg.Client) error
	done chan error
}

func runInteractive(ctx context.Context, client *telegram.Client, flow auth.Flow, selfOut chan<- int64, cmds <-chan command) error {
	return client.Run(ctx, func(ctx context.Context) error {
		if err := client.Auth().IfNecessary(ctx, flow); err != nil {
			return err
		}
		self, err := client.Self(ctx)
		if err != nil {
			return err
		}
		selfOut <- self.ID
		for {
			select {
			case <-ctx.Done():
				return nil
			case c, ok := <-cmds:
				if !ok {
					return nil
				}
				c.done <- c.fn(ctx, client.API())
			}
		}
	})
}

func runBoundInteractive(
	ctx context.Context,
	client *telegram.Client,
	storage session.Storage,
	st *store.Store,
	userID int64,
	selfOut chan<- int64,
	cmds <-chan command,
) error {
	return client.Run(ctx, func(ctx context.Context) error {
		// The ready signal can race the initial session save. A read-only RPC
		// round trip waits for connection initialization to finish before we load
		// the new auth key and bind it to this pre-existing user.
		if _, err := client.API().HelpGetConfig(ctx); err != nil {
			return fmt.Errorf("initialize client session: %w", err)
		}
		data, err := (&session.Loader{Storage: storage}).Load(ctx)
		if err != nil {
			return fmt.Errorf("load client auth key: %w", err)
		}
		if len(data.AuthKeyID) != 8 {
			return fmt.Errorf("client auth key id length = %d, want 8", len(data.AuthKeyID))
		}
		var authKeyID [8]byte
		copy(authKeyID[:], data.AuthKeyID)
		if err := st.BindAuthKeyUser(ctx, mtproto.AuthKeyIDInt64(authKeyID), userID); err != nil {
			return fmt.Errorf("bind existing session: %w", err)
		}
		self, err := client.Self(ctx)
		if err != nil {
			return fmt.Errorf("load authenticated self: %w", err)
		}
		selfOut <- self.ID
		for {
			select {
			case <-ctx.Done():
				return nil
			case c, ok := <-cmds:
				if !ok {
					return nil
				}
				c.done <- c.fn(ctx, client.API())
			}
		}
	})
}

func TestMessagingRealtime(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	key, err := rsakey.Bootstrap(t.TempDir() + "/key.pem")
	if err != nil {
		t.Fatal(err)
	}
	dsn := pgtest.DSN(t)
	st, err := store.Open(ctx, dsn, pgtest.EncKey(), store.WithBlobStore(testBlobs(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("store close: %v", cerr)
		}
	})

	const dcID = 2
	codes := newMultiCodeSink()
	ln := mustListen(t, ctx, "127.0.0.1:0")
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener addr type = %T", ln.Addr())
	}
	stop := bootServerWithDelivery(t, ctx, key, dcID, st, dsn, codes.Logger(), ln)
	t.Cleanup(stop)

	newClient := func(collector *updateCollector) *telegram.Client {
		return telegram.NewClient(1, "hash", telegram.Options{
			DC:            dcID,
			DCList:        dcs.List{Options: []tg.DCOption{{ID: dcID, IPAddress: "127.0.0.1", Port: addr.Port}}},
			PublicKeys:    []telegram.PublicKey{{RSA: &key.PublicKey}},
			Resolver:      dcs.Plain(dcs.PlainOptions{}),
			UpdateHandler: collector,
		})
	}
	flowFor := func(phone string) auth.Flow {
		return auth.NewFlow(
			auth.Constant(smokeUsernameForPhone(phone), smokeUsernamePassword, auth.CodeAuthenticatorFunc(
				func(ctx context.Context, _ *tg.AuthSentCode) (string, error) {
					return codes.wait(ctx, phone)
				})),
			auth.SendCodeOptions{},
		)
	}

	collA, collB, collB2 := newUpdateCollector(), newUpdateCollector(), newUpdateCollector()
	clientA, clientB, clientB2 := newClient(collA), newClient(collB), newClient(collB2)
	const phoneA, phoneB = "+15551280001", "+15551280002"
	seedUsernameUsers(t, ctx, st, phoneA, phoneB)

	aCmds, bCmds, b2Cmds := make(chan command), make(chan command), make(chan command)
	aID, bID, b2ID := make(chan int64, 1), make(chan int64, 1), make(chan int64, 1)
	errA, errB, errB2 := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	go func() { errA <- runInteractive(ctx, clientA, flowFor(phoneA), aID, aCmds) }()
	go func() { errB <- runInteractive(ctx, clientB, flowFor(phoneB), bID, bCmds) }()
	go func() { errB2 <- runInteractive(ctx, clientB2, flowFor(phoneB), b2ID, b2Cmds) }()

	var aUserID, bUserID, b2UserID int64
	select {
	case aUserID = <-aID:
	case <-ctx.Done():
		t.Fatalf("client A login timeout: %v", ctx.Err())
	}
	select {
	case bUserID = <-bID:
	case <-ctx.Done():
		t.Fatalf("client B login timeout: %v", ctx.Err())
	}
	select {
	case b2UserID = <-b2ID:
	case <-ctx.Done():
		t.Fatalf("client B second session login timeout: %v", ctx.Err())
	}
	if b2UserID != bUserID {
		t.Fatalf("B second session user id = %d, want %d", b2UserID, bUserID)
	}

	exec := func(cmds chan command, fn func(ctx context.Context, c *tg.Client) error) error {
		d := make(chan error, 1)
		select {
		case cmds <- command{fn: fn, done: d}:
		case <-ctx.Done():
			t.Fatalf("command enqueue timeout: %v", ctx.Err())
		}
		return <-d
	}

	peerB := peerUser(aUserID, bUserID)
	peerA := peerUser(bUserID, aUserID)

	var bDialogsBefore tg.MessagesDialogsClass
	if err := exec(bCmds, func(ctx context.Context, c *tg.Client) error {
		result, err := c.MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
			OffsetPeer: &tg.InputPeerEmpty{},
			Limit:      20,
		})
		if err != nil {
			return err
		}
		bDialogsBefore = result
		return nil
	}); err != nil {
		t.Fatalf("B getDialogs before first message: %v", err)
	}
	assertNoUserDialog(t, bDialogsBefore, aUserID)

	// 1. The first message from A creates B's dialog and reaches both live sessions.
	if err := exec(aCmds, func(ctx context.Context, c *tg.Client) error {
		_, err := c.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
			Peer: peerB, Message: "hello realtime", RandomID: 12345,
		})
		return err
	}); err != nil {
		t.Fatalf("A send: %v", err)
	}
	got := recvOrCtx(t, ctx, collB.newMsg, "B updateNewMessage")
	if got.Message != "hello realtime" {
		t.Fatalf("B received %q, want %q", got.Message, "hello realtime")
	}
	gotB2 := recvOrCtx(t, ctx, collB2.newMsg, "B second session updateNewMessage")
	if gotB2.Message != "hello realtime" {
		t.Fatalf("B second session received %q, want %q", gotB2.Message, "hello realtime")
	}
	assertPushHasUserEntity(t, ctx, collB, "hello realtime", aUserID, "B first-message push")
	assertPushHasUserEntity(t, ctx, collB2, "hello realtime", aUserID, "B second-session first-message push")

	var bDialogsAfter tg.MessagesDialogsClass
	if err := exec(bCmds, func(ctx context.Context, c *tg.Client) error {
		result, err := c.MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
			OffsetPeer: &tg.InputPeerEmpty{},
			Limit:      20,
		})
		if err != nil {
			return err
		}
		bDialogsAfter = result
		return nil
	}); err != nil {
		t.Fatalf("B getDialogs after first message: %v", err)
	}
	assertUserDialog(t, bDialogsAfter, aUserID, "hello realtime")

	// 2. History on both sides shows the message.
	assertHistory := func(cmds chan command, peer tg.InputPeerClass, who string) {
		if err := exec(cmds, func(ctx context.Context, c *tg.Client) error {
			res, err := c.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: peer, Limit: 10})
			if err != nil {
				return err
			}
			m, ok := res.(*tg.MessagesMessages)
			if !ok {
				t.Errorf("%s history type = %T", who, res)
				return nil
			}
			if len(m.Messages) != 1 {
				t.Errorf("%s history len = %d, want 1", who, len(m.Messages))
			}
			return nil
		}); err != nil {
			t.Fatalf("%s getHistory: %v", who, err)
		}
	}
	assertHistory(aCmds, peerB, "A")
	assertHistory(bCmds, peerA, "B")

	// 3. B reads → A receives updateReadHistoryOutbox.
	if err := exec(bCmds, func(ctx context.Context, c *tg.Client) error {
		_, err := c.MessagesReadHistory(ctx, &tg.MessagesReadHistoryRequest{Peer: peerA, MaxID: got.ID})
		return err
	}); err != nil {
		t.Fatalf("B readHistory: %v", err)
	}
	recvOrCtx(t, ctx, collA.readOutbox, "A updateReadHistoryOutbox")

	// 4. A edits → B receives updateEditMessage.
	if err := exec(aCmds, func(ctx context.Context, c *tg.Client) error {
		_, err := c.MessagesEditMessage(ctx, &tg.MessagesEditMessageRequest{Peer: peerB, ID: 1, Message: "edited live"})
		return err
	}); err != nil {
		t.Fatalf("A edit: %v", err)
	}
	edited := recvOrCtx(t, ctx, collB.editMsg, "B updateEditMessage")
	if edited.Message != "edited live" {
		t.Fatalf("B edit text = %q", edited.Message)
	}

	// 5. A typing → B receives updateUserTyping.
	if err := exec(aCmds, func(ctx context.Context, c *tg.Client) error {
		_, err := c.MessagesSetTyping(ctx, &tg.MessagesSetTypingRequest{Peer: peerB, Action: &tg.SendMessageTypingAction{}})
		return err
	}); err != nil {
		t.Fatalf("A setTyping: %v", err)
	}
	if from := recvOrCtx(t, ctx, collB.typing, "B updateUserTyping"); from != aUserID {
		t.Fatalf("typing from = %d, want %d", from, aUserID)
	}

	// 6. A deletes → B receives updateDeleteMessages.
	if err := exec(aCmds, func(ctx context.Context, c *tg.Client) error {
		_, err := c.MessagesDeleteMessages(ctx, &tg.MessagesDeleteMessagesRequest{Revoke: true, ID: []int{1}})
		return err
	}); err != nil {
		t.Fatalf("A delete: %v", err)
	}
	recvOrCtx(t, ctx, collB.delMsg, "B updateDeleteMessages")

	close(aCmds)
	close(bCmds)
	close(b2Cmds)
	for _, result := range []struct {
		name string
		err  error
	}{{"client A", <-errA}, {"client B", <-errB}, {"client B second session", <-errB2}} {
		if result.err != nil && !errors.Is(result.err, context.Canceled) {
			t.Errorf("%s run: %v", result.name, result.err)
		}
	}
}

func assertPushHasUserEntity(t *testing.T, ctx context.Context, coll *updateCollector, message string, userID int64, label string) {
	t.Helper()
	for {
		batch := recvOrCtx(t, ctx, coll.batches, label+" envelope")
		var updates []tg.UpdateClass
		var users []tg.UserClass
		switch envelope := batch.(type) {
		case *tg.Updates:
			updates, users = envelope.Updates, envelope.Users
		case *tg.UpdatesCombined:
			updates, users = envelope.Updates, envelope.Users
		default:
			continue
		}
		for _, raw := range updates {
			newMessage, ok := raw.(*tg.UpdateNewMessage)
			if !ok {
				continue
			}
			got, ok := newMessage.Message.(*tg.Message)
			if ok && got.Message == message {
				assertLiveUserEntity(t, users, userID, label)
				return
			}
		}
	}
}

func assertLiveUserEntity(t *testing.T, users []tg.UserClass, userID int64, label string) {
	t.Helper()
	for _, raw := range users {
		switch user := raw.(type) {
		case *tg.User:
			if user.ID == userID {
				if user.AccessHash == 0 {
					t.Fatalf("%s user %d has no access hash", label, userID)
				}
				return
			}
		case *tg.UserEmpty:
			if user.ID == userID {
				t.Fatalf("%s contains UserEmpty for sender %d", label, userID)
			}
		}
	}
	t.Fatalf("%s omits sender %d from its users", label, userID)
}

func assertNoUserDialog(t *testing.T, result tg.MessagesDialogsClass, userID int64) {
	t.Helper()
	for _, raw := range dialogRows(t, result) {
		dialog, ok := raw.(*tg.Dialog)
		if !ok {
			continue
		}
		peer, ok := dialog.Peer.(*tg.PeerUser)
		if ok && peer.UserID == userID {
			t.Fatalf("B getDialogs already contains a conversation with user %d", userID)
		}
	}
}

func assertUserDialog(t *testing.T, result tg.MessagesDialogsClass, userID int64, message string) {
	t.Helper()
	for _, raw := range dialogRows(t, result) {
		dialog, ok := raw.(*tg.Dialog)
		if !ok {
			continue
		}
		peer, ok := dialog.Peer.(*tg.PeerUser)
		if !ok || peer.UserID != userID {
			continue
		}
		if dialog.TopMessage != 1 {
			t.Fatalf("first-message dialog top_message = %d, want 1", dialog.TopMessage)
		}
		modified, ok := result.AsModified()
		if !ok {
			t.Fatalf("getDialogs result %T has no user/message vectors", result)
		}
		for _, rawMessage := range modified.GetMessages() {
			got, ok := rawMessage.(*tg.Message)
			if ok && got.ID == 1 && got.Message == message {
				assertLiveUserEntity(t, modified.GetUsers(), userID, "B getDialogs")
				return
			}
		}
		t.Fatalf("first-message dialog omits top message %q", message)
	}
	t.Fatalf("B getDialogs omits first-message dialog with user %d", userID)
}

// TestMessagingOfflineBackfill proves the getDifference backstop: a message sent
// while the recipient is disconnected is returned by updates.getDifference when
// the recipient reconnects.
func TestMessagingOfflineBackfill(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	key, err := rsakey.Bootstrap(t.TempDir() + "/key.pem")
	if err != nil {
		t.Fatal(err)
	}
	dsn := pgtest.DSN(t)
	st, err := store.Open(ctx, dsn, pgtest.EncKey(), store.WithBlobStore(testBlobs(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("store close: %v", cerr)
		}
	})

	const dcID = 2
	codes := newMultiCodeSink()
	ln := mustListen(t, ctx, "127.0.0.1:0")
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener addr type = %T", ln.Addr())
	}
	stop := bootServerWithDelivery(t, ctx, key, dcID, st, dsn, codes.Logger(), ln)
	t.Cleanup(stop)

	sessA, sessB := &session.StorageMemory{}, &session.StorageMemory{}
	newClient := func(sess *session.StorageMemory) *telegram.Client {
		return telegram.NewClient(1, "hash", telegram.Options{
			DC:             dcID,
			DCList:         dcs.List{Options: []tg.DCOption{{ID: dcID, IPAddress: "127.0.0.1", Port: addr.Port}}},
			PublicKeys:     []telegram.PublicKey{{RSA: &key.PublicKey}},
			Resolver:       dcs.Plain(dcs.PlainOptions{}),
			SessionStorage: sess,
		})
	}
	flowFor := func(phone string) auth.Flow {
		return auth.NewFlow(
			auth.Constant(smokeUsernameForPhone(phone), smokeUsernamePassword, auth.CodeAuthenticatorFunc(
				func(ctx context.Context, _ *tg.AuthSentCode) (string, error) {
					return codes.wait(ctx, phone)
				})),
			auth.SendCodeOptions{},
		)
	}
	const phoneA, phoneB = "+15551282001", "+15551282002"
	seedUsernameUsers(t, ctx, st, phoneA, phoneB)

	// Log in B, capture its id, then disconnect (goes offline).
	var bUserID int64
	bClient := newClient(sessB)
	if err := bClient.Run(ctx, func(ctx context.Context) error {
		if err := bClient.Auth().IfNecessary(ctx, flowFor(phoneB)); err != nil {
			return err
		}
		self, err := bClient.Self(ctx)
		if err != nil {
			return err
		}
		bUserID = self.ID
		return nil
	}); err != nil {
		t.Fatalf("B login: %v", err)
	}

	// A logs in and sends to the now-offline B.
	var aUserID int64
	aClient := newClient(sessA)
	if err := aClient.Run(ctx, func(ctx context.Context) error {
		if err := aClient.Auth().IfNecessary(ctx, flowFor(phoneA)); err != nil {
			return err
		}
		self, err := aClient.Self(ctx)
		if err != nil {
			return err
		}
		aUserID = self.ID
		_, err = aClient.API().MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
			Peer:     peerUser(aUserID, bUserID),
			Message:  "sent while offline",
			RandomID: 55555,
		})
		return err
	}); err != nil {
		t.Fatalf("A login+send: %v", err)
	}

	// B reconnects and backfills via getDifference from pts 0.
	var diff tg.UpdatesDifferenceClass
	bClient2 := newClient(sessB)
	if err := bClient2.Run(ctx, func(ctx context.Context) error {
		d, err := bClient2.API().UpdatesGetDifference(ctx, &tg.UpdatesGetDifferenceRequest{Pts: 0, Date: 0, Qts: 0})
		if err != nil {
			return err
		}
		diff = d
		return nil
	}); err != nil {
		t.Fatalf("B getDifference: %v", err)
	}

	full, ok := diff.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("difference type = %T, want *tg.UpdatesDifference", diff)
	}
	if len(full.NewMessages) != 1 {
		t.Fatalf("backfill new messages = %d, want 1", len(full.NewMessages))
	}
	m, ok := full.NewMessages[0].(*tg.Message)
	if !ok || m.Message != "sent while offline" {
		t.Fatalf("backfilled message = %+v, want text %q", full.NewMessages[0], "sent while offline")
	}
}

// TestMessagingCrossReplica proves the LISTEN/NOTIFY path crosses processes: two
// servers share one database, A connects to server 1 and B to server 2, and A's
// send reaches B live only because the NOTIFY emitted by server 1 wakes server
// 2's listener, which pushes to B's connection in that process.
func TestMessagingCrossReplica(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	key, err := rsakey.Bootstrap(t.TempDir() + "/key.pem")
	if err != nil {
		t.Fatal(err)
	}
	dsn := pgtest.DSN(t)
	st, err := store.Open(ctx, dsn, pgtest.EncKey(), store.WithBlobStore(testBlobs(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("store close: %v", cerr)
		}
	})

	const dcID = 2
	codes := newMultiCodeSink()
	ln1 := mustListen(t, ctx, "127.0.0.1:0")
	ln2 := mustListen(t, ctx, "127.0.0.1:0")
	port1 := tcpPort(t, ln1)
	port2 := tcpPort(t, ln2)
	t.Cleanup(bootServerWithDelivery(t, ctx, key, dcID, st, dsn, codes.Logger(), ln1))
	t.Cleanup(bootServerWithDelivery(t, ctx, key, dcID, st, dsn, codes.Logger(), ln2))

	newClient := func(port int, collector *updateCollector) *telegram.Client {
		return telegram.NewClient(1, "hash", telegram.Options{
			DC:            dcID,
			DCList:        dcs.List{Options: []tg.DCOption{{ID: dcID, IPAddress: "127.0.0.1", Port: port}}},
			PublicKeys:    []telegram.PublicKey{{RSA: &key.PublicKey}},
			Resolver:      dcs.Plain(dcs.PlainOptions{}),
			UpdateHandler: collector,
		})
	}
	flowFor := func(phone string) auth.Flow {
		return auth.NewFlow(
			auth.Constant(smokeUsernameForPhone(phone), smokeUsernamePassword, auth.CodeAuthenticatorFunc(
				func(ctx context.Context, _ *tg.AuthSentCode) (string, error) {
					return codes.wait(ctx, phone)
				})),
			auth.SendCodeOptions{},
		)
	}
	const phoneA, phoneB = "+15551283001", "+15551283002"
	seedUsernameUsers(t, ctx, st, phoneA, phoneB)

	// B stays connected to server 2, collecting pushes.
	collB := newUpdateCollector()
	bCmds := make(chan command)
	bID := make(chan int64, 1)
	errB := make(chan error, 1)
	go func() {
		errB <- runInteractive(ctx, newClient(port2, collB), flowFor(phoneB), bID, bCmds)
	}()
	var bUserID int64
	select {
	case bUserID = <-bID:
	case <-ctx.Done():
		t.Fatalf("client B login timeout: %v", ctx.Err())
	}

	// A connects to server 1 and sends to B.
	var aUserID int64
	aClient := newClient(port1, newUpdateCollector())
	if err := aClient.Run(ctx, func(ctx context.Context) error {
		if err := aClient.Auth().IfNecessary(ctx, flowFor(phoneA)); err != nil {
			return err
		}
		self, err := aClient.Self(ctx)
		if err != nil {
			return err
		}
		aUserID = self.ID
		_, err = aClient.API().MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
			Peer:     peerUser(aUserID, bUserID),
			Message:  "across replicas",
			RandomID: 77777,
		})
		return err
	}); err != nil {
		t.Fatalf("A login+send: %v", err)
	}

	got := recvOrCtx(t, ctx, collB.newMsg, "B cross-replica updateNewMessage")
	if got.Message != "across replicas" {
		t.Fatalf("B received %q, want %q", got.Message, "across replicas")
	}

	close(bCmds)
	if err := <-errB; err != nil && !errors.Is(err, context.Canceled) {
		t.Errorf("client B run: %v", err)
	}
}
