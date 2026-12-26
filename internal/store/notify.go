package store

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Postgres LISTEN/NOTIFY channels used for cross-replica update delivery.
const (
	// ChannelUpdates carries user update nudges and persisted transient updates.
	// Payloads are a user id, a sender-suppression tuple, a channel-membership
	// update, a channel-removal refresh, a chat-admin event, a chat-about refresh,
	// or a channel-scoped poll-vote update.
	ChannelUpdates = "tg_updates"
	ChannelTyping  = "tg_typing"       // payload: legacy user pair or peer id, sender id, peer type, and action
	ChannelEvict   = "tg_evict"        // payload: "<userID>|<authKeyID>"
	ChannelPost    = "tg_channel_post" // payload: "<channelID>[:<afterPts>[:<throughPts>]]"
	// ChannelEncryption carries a secret-chat state change to one party.
	// payload: "<userID>|<chatID>". It is transient like ChannelTyping: no pts
	// is spent on key exchange, so nothing backfills a missed one until the qts
	// stream lands (MAIN-140).
	ChannelEncryption = "tg_encryption" // payload: "<userID>|<chatID>"
	ChannelStatus     = "tg_status"     // payload: "<userID>|<1 or 0>"; "<userID>|2|<viewerID>[,<viewerID>...]" reconciles viewers
	// ChannelEncryptedMsg carries one encrypted message event to its recipient.
	// payload: "<recipientID>|<qts>". The handler fetches the full event from
	// encrypted_events and pushes updateNewEncryptedMessage.
	ChannelEncryptedMsg = "tg_encrypted_msg" // payload: "<recipientID>|<qts>"
	// ChannelReactions carries a reaction change to all parties holding a message.
	// payload: "<ownerID>|<localID>|<userID>". The handler pushes
	// updateMessageReactions (transient, no pts, same model as updateUserStatus).
	ChannelReactions = "tg_reactions"
	// ChannelPinned carries a pin/unpin change to all members of a chat or channel.
	// payload: "c<peerID>[|<msgID>]" for chat, "h<peerID>[|<msgID>]" for channel.
	// msgID is present on pin (nonzero), absent on unpin. The handler pushes
	// updatePinnedMessages (transient, no pts). Pins are now pts events
	// delivered through ChannelUpdates and ChannelPost, so nothing on this
	// version emits it; the listener serves replicas of the previous release
	// during a rolling upgrade.
	ChannelPinned = "tg_pinned"
	// ChannelDialogFilters carries only a folder owner's user id.
	ChannelDialogFilters = "tg_dialog_filters"
	// ChannelDialogPins carries only a default-folder pin owner's user id.
	ChannelDialogPins = "tg_dialog_pins"
	// ChannelStickerSets carries the owner and the originating protocol session.
	// Its update is transient, has no pts, and is never replayed by getDifference.
	ChannelStickerSets = "tg_sticker_sets"
)

const channelMembershipPayloadPrefix = "channel_membership|"
const channelRemovalPayloadPrefix = "channel_removal|"
const chatAdminPayloadPrefix = "chat_admin|"
const chatRemovalPayloadPrefix = "chat_removal|"
const chatAboutPayloadPrefix = "chat_about|"
const channelPollVotePayloadPrefix = "channel_poll_vote|"
const cloudDraftPayloadPrefix = "cloud_draft|"
const dialogUnreadMarkPayloadPrefix = "dialog_unread_mark|"
const notifySettingsPayloadPrefix = "notify_settings|"

type notificationAcceptedAtKey struct{}

type suppressedUpdateKey struct{}

type channelMembershipUpdateKey struct{}
type channelRemovalUpdateKey struct{}
type chatAdminUpdateKey struct{}
type chatRemovalUpdateKey struct{}
type chatAboutUpdateKey struct{}
type channelPollVoteUpdateKey struct{}
type cloudDraftUpdateKey struct{}
type dialogUnreadMarkUpdateKey struct{}
type notifySettingsUpdateKey struct{}
type typingEventContextKey struct{}
type statusReconcileContextKey struct{}
type statusReconcileViewersContextKey struct{}

// TypingEvent identifies the peer and TL action carried by a typing
// notification. Action is the encoded SendMessageAction constructor and body.
type TypingEvent struct {
	PeerType PeerType
	PeerID   int64
	Action   []byte
}

// WithTypingEvent attaches the decoded transient typing event to a listener
// callback context without expanding the listener callback signature.
func WithTypingEvent(ctx context.Context, event TypingEvent) context.Context {
	event.Action = append([]byte(nil), event.Action...)
	return context.WithValue(ctx, typingEventContextKey{}, event)
}

// TypingEventFromContext returns the event carried by a listener callback.
func TypingEventFromContext(ctx context.Context) (TypingEvent, bool) {
	if ctx == nil {
		return TypingEvent{}, false
	}
	event, ok := ctx.Value(typingEventContextKey{}).(TypingEvent)
	if !ok {
		return TypingEvent{}, false
	}
	event.Action = append([]byte(nil), event.Action...)
	return event, true
}

type chatAdminUpdate struct {
	chatID  int64
	eventID int64
}

type channelPollVoteUpdate struct {
	channelID int64
	pollID    int64
}

// WithCloudDraftUpdate marks an owner-scoped cloud draft notification. The
// payload carries only this peer key; delivery resolves the current value from
// storage after coalescing.
func WithCloudDraftUpdate(ctx context.Context, peer PeerDialogKey) context.Context {
	return context.WithValue(ctx, cloudDraftUpdateKey{}, peer)
}

// CloudDraftUpdateFromContext returns the peer key carried by a cloud draft
// notification.
func CloudDraftUpdateFromContext(ctx context.Context) (PeerDialogKey, bool) {
	if ctx == nil {
		return PeerDialogKey{}, false
	}
	peer, ok := ctx.Value(cloudDraftUpdateKey{}).(PeerDialogKey)
	if !ok || peer.PeerID <= 0 || peer.PeerType < PeerTypeUser || peer.PeerType > PeerTypeChannel {
		return PeerDialogKey{}, false
	}
	return peer, true
}

// CloudDraftNotificationPayload encodes an owner and peer key without private
// draft content for PostgreSQL NOTIFY.
func CloudDraftNotificationPayload(ownerID int64, peer PeerDialogKey) string {
	return cloudDraftPayloadPrefix + pairPayload(ownerID, int64(peer.PeerType)) + "|" + strconv.FormatInt(peer.PeerID, 10)
}

// WithDialogUnreadMarkUpdate marks an owner-scoped unread mark notification.
// Its payload carries only the peer key; delivery reloads the current value.
func WithDialogUnreadMarkUpdate(ctx context.Context, peer PeerDialogKey) context.Context {
	return context.WithValue(ctx, dialogUnreadMarkUpdateKey{}, peer)
}

// DialogUnreadMarkUpdateFromContext returns the peer key carried by an unread
// mark notification.
func DialogUnreadMarkUpdateFromContext(ctx context.Context) (PeerDialogKey, bool) {
	if ctx == nil {
		return PeerDialogKey{}, false
	}
	peer, ok := ctx.Value(dialogUnreadMarkUpdateKey{}).(PeerDialogKey)
	if !ok || peer.PeerID <= 0 || peer.PeerType < PeerTypeUser || peer.PeerType > PeerTypeChannel {
		return PeerDialogKey{}, false
	}
	return peer, true
}

// DialogUnreadMarkNotificationPayload encodes the owner and peer key without
// publishing the private unread value.
func DialogUnreadMarkNotificationPayload(ownerID int64, peer PeerDialogKey) string {
	return dialogUnreadMarkPayloadPrefix + pairPayload(ownerID, int64(peer.PeerType)) + "|" + strconv.FormatInt(peer.PeerID, 10)
}

// WithNotifySettingsUpdate marks an owner-scoped settings notification. Its
// payload carries only the setting key; delivery reloads the current value.
func WithNotifySettingsUpdate(ctx context.Context, key NotifySettingsKey) context.Context {
	return context.WithValue(ctx, notifySettingsUpdateKey{}, key)
}

// NotifySettingsUpdateFromContext returns the key carried by a notification.
func NotifySettingsUpdateFromContext(ctx context.Context) (NotifySettingsKey, bool) {
	if ctx == nil {
		return NotifySettingsKey{}, false
	}
	key, ok := ctx.Value(notifySettingsUpdateKey{}).(NotifySettingsKey)
	return key, ok && validNotifySettingsKey(key)
}

// NotifySettingsNotificationPayload encodes the owner and setting key without
// publishing any private setting values.
func NotifySettingsNotificationPayload(ownerID int64, key NotifySettingsKey) string {
	return notifySettingsPayloadPrefix + strconv.FormatInt(ownerID, 10) + "|" +
		strconv.FormatInt(int64(key.Scope), 10) + "|" + strconv.FormatInt(int64(key.PeerType), 10) + "|" +
		strconv.FormatInt(key.PeerID, 10)
}

// WithChannelPollVoteUpdate marks a channel-scoped transient poll result.
func WithChannelPollVoteUpdate(ctx context.Context, channelID, pollID int64) context.Context {
	return context.WithValue(ctx, channelPollVoteUpdateKey{}, channelPollVoteUpdate{
		channelID: channelID,
		pollID:    pollID,
	})
}

// ChannelPollVoteUpdateFromContext returns the channel and poll ids carried by
// a channel-scoped transient vote notification.
func ChannelPollVoteUpdateFromContext(ctx context.Context) (channelID, pollID int64, ok bool) {
	if ctx == nil {
		return 0, 0, false
	}
	update, ok := ctx.Value(channelPollVoteUpdateKey{}).(channelPollVoteUpdate)
	if !ok || update.channelID <= 0 || update.pollID <= 0 {
		return 0, 0, false
	}
	return update.channelID, update.pollID, true
}

// SuppressedUpdate identifies the sendMessage update that will be returned by
// an RPC result to one authenticated key. It is carried only to the in-process
// delivery callback; the event remains in the owner's event log.
type SuppressedUpdate struct {
	AuthKeyID int64
	Pts       int
}

// WithSuppressedUpdate carries the RPC-result update identity to the delivery
// callback for this notification.
func WithSuppressedUpdate(ctx context.Context, update SuppressedUpdate) context.Context {
	return context.WithValue(ctx, suppressedUpdateKey{}, update)
}

// SuppressedUpdateFromContext returns the optional RPC-result update identity.
func SuppressedUpdateFromContext(ctx context.Context) (SuppressedUpdate, bool) {
	if ctx == nil {
		return SuppressedUpdate{}, false
	}
	update, ok := ctx.Value(suppressedUpdateKey{}).(SuppressedUpdate)
	if !ok || update.AuthKeyID == 0 || update.Pts <= 0 {
		return SuppressedUpdate{}, false
	}
	return update, true
}

// WithChannelMembershipUpdate marks a user-update notification as a prompt to
// push the named channel's membership view to that user.
func WithChannelMembershipUpdate(ctx context.Context, channelID int64) context.Context {
	return context.WithValue(ctx, channelMembershipUpdateKey{}, channelID)
}

// ChannelMembershipUpdateFromContext returns the channel id carried by a
// membership notification, if this delivery is one.
func ChannelMembershipUpdateFromContext(ctx context.Context) (int64, bool) {
	if ctx == nil {
		return 0, false
	}
	channelID, ok := ctx.Value(channelMembershipUpdateKey{}).(int64)
	return channelID, ok && channelID > 0
}

// WithChannelRemovalUpdate marks a user-update notification as a prompt to
// push the named channel's current membership view after a removal.
func WithChannelRemovalUpdate(ctx context.Context, channelID int64) context.Context {
	return context.WithValue(ctx, channelRemovalUpdateKey{}, channelID)
}

// ChannelRemovalUpdateFromContext returns the channel id carried by a removal
// notification, if this delivery is one.
func ChannelRemovalUpdateFromContext(ctx context.Context) (int64, bool) {
	if ctx == nil {
		return 0, false
	}
	channelID, ok := ctx.Value(channelRemovalUpdateKey{}).(int64)
	return channelID, ok && channelID > 0
}

// WithChatAdminUpdate marks an updates notification as a prompt to push one
// persisted, transient basic-chat administrator update.
func WithChatAdminUpdate(ctx context.Context, chatID, eventID int64) context.Context {
	return context.WithValue(ctx, chatAdminUpdateKey{}, chatAdminUpdate{
		chatID: chatID, eventID: eventID,
	})
}

// ChatAdminUpdateFromContext returns the chat and event ids carried by a
// transient update notification, if this delivery is one.
func ChatAdminUpdateFromContext(ctx context.Context) (chatID, eventID int64, ok bool) {
	if ctx == nil {
		return 0, 0, false
	}
	update, ok := ctx.Value(chatAdminUpdateKey{}).(chatAdminUpdate)
	return update.chatID, update.eventID, ok && update.chatID > 0 && update.eventID > 0
}

// WithChatRemovalUpdate marks an owner-scoped notification as a prompt to push
// one persisted PTS-neutral removal for chatID.
func WithChatRemovalUpdate(ctx context.Context, chatID int64) context.Context {
	return context.WithValue(ctx, chatRemovalUpdateKey{}, chatID)
}

// ChatRemovalUpdateFromContext returns the chat id carried by a removal
// notification.
func ChatRemovalUpdateFromContext(ctx context.Context) (int64, bool) {
	if ctx == nil {
		return 0, false
	}
	chatID, ok := ctx.Value(chatRemovalUpdateKey{}).(int64)
	return chatID, ok && chatID > 0
}

// WithChatAboutUpdate marks an owner-scoped notification to refresh a basic
// group's cached chat info.
func WithChatAboutUpdate(ctx context.Context, chatID int64) context.Context {
	return context.WithValue(ctx, chatAboutUpdateKey{}, chatID)
}

// ChatAboutUpdateFromContext returns the basic-chat id carried by a refresh
// notification.
func ChatAboutUpdateFromContext(ctx context.Context) (int64, bool) {
	if ctx == nil {
		return 0, false
	}
	chatID, ok := ctx.Value(chatAboutUpdateKey{}).(int64)
	return chatID, ok && chatID > 0
}

// WithNotificationAcceptedAt carries a valid tg_updates acceptance timestamp
// to the in-process delivery callback. It never leaves the process or enters a
// database, update payload, log, or protocol response.
func WithNotificationAcceptedAt(ctx context.Context, acceptedAt time.Time) context.Context {
	return context.WithValue(ctx, notificationAcceptedAtKey{}, acceptedAt)
}

// NotificationAcceptedAt returns the acceptance timestamp carried by a valid
// tg_updates callback context.
func NotificationAcceptedAt(ctx context.Context) (time.Time, bool) {
	if ctx == nil {
		return time.Time{}, false
	}
	acceptedAt, ok := ctx.Value(notificationAcceptedAtKey{}).(time.Time)
	if !ok || acceptedAt.IsZero() {
		return time.Time{}, false
	}
	return acceptedAt, true
}

// WithStatusReconcile marks a status notification as a request to push the
// owner's current status to the listed viewers under the current privacy rules.
func WithStatusReconcile(ctx context.Context, viewerIDs ...int64) context.Context {
	ctx = context.WithValue(ctx, statusReconcileContextKey{}, true)
	return context.WithValue(ctx, statusReconcileViewersContextKey{}, append([]int64(nil), viewerIDs...))
}

// StatusReconcileFromContext reports whether a status callback should
// reconcile viewers against the owner's current status privacy.
func StatusReconcileFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	reconcile, ok := ctx.Value(statusReconcileContextKey{}).(bool)
	return ok && reconcile
}

// StatusReconcileViewerIDsFromContext returns the viewers targeted by a
// privacy reconciliation callback. An empty result means the callback is not
// a valid targeted reconciliation.
func StatusReconcileViewerIDsFromContext(ctx context.Context) []int64 {
	if ctx == nil {
		return nil
	}
	viewerIDs, ok := ctx.Value(statusReconcileViewersContextKey{}).([]int64)
	if !ok {
		return nil
	}
	return append([]int64(nil), viewerIDs...)
}

// Notify emits a Postgres NOTIFY on channel with payload. It is the cross-replica
// nudge that wakes each process's Listener after an event transaction commits.
func (s *Store) Notify(ctx context.Context, channel, payload string) error {
	// Bound pool acquisition and NOTIFY execution for this attempt. Post-commit
	// callers detach once around the whole fan-out, so every recipient shares the
	// same deadline instead of extending it by five seconds per recipient.
	notifyCtx, cancel := context.WithTimeout(ctx, notificationTimeout)
	defer cancel()
	return s.notifierForUse().Notify(notifyCtx, channel, payload)
}

const notificationTimeout = 5 * time.Second

// NotificationContext detaches a committed notification operation from its RPC
// while bounding it to one shared five-second budget.
func NotificationContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(parent), notificationTimeout)
}

// Reconnect pacing for the listener loop. A database that stays down, or one
// that flaps, is retried on a growing delay and never in a tight loop.
const (
	listenerBackoffMin = 100 * time.Millisecond
	listenerBackoffMax = 30 * time.Second
	// listenerStableFor is how long a connection must survive for its failure
	// to count as a fresh one. Below it the database is still unhealthy, so the
	// delay keeps growing; above it the loop starts over at the floor, whether
	// or not that connection ever carried a notification.
	listenerStableFor = 30 * time.Second
)

// nextBackoff returns the delay before the next reconnect attempt: the floor
// when the connection that just failed had been up long enough to count as
// healthy, otherwise the previous delay doubled up to the cap. uptime is zero
// for an attempt that never connected.
func nextBackoff(prev, uptime time.Duration) time.Duration {
	if uptime >= listenerStableFor {
		return listenerBackoffMin
	}
	return min(2*prev, listenerBackoffMax)
}

// Listener runs LISTEN on a dedicated pgx connection and dispatches each
// notification to the delivery callbacks, reconnecting when that connection
// breaks.
type Listener struct {
	log       *slog.Logger
	scheduler *notificationScheduler
	// metrics is the only recorder accepted by StartListener. Its fixed
	// in-process operation runs before the delivery callback.
	metrics *NotificationMetrics
	// These overrides exist only in package tests to inject recorder outcomes;
	// production leaves them nil and uses the fixed metrics recorder above.
	validNotificationRecorder   func(channel string) error
	invalidNotificationRecorder func() error

	// closeErr is the loop's final connection close error. The loop goroutine
	// writes it before returning and stop reads it after wg.Wait, so the
	// WaitGroup orders the two accesses: the connection needs no lock because
	// only the loop goroutine ever touches it.
	closeErr error
}

// ErrListenerStopped is the cancellation cause given to callbacks interrupted
// by the listener's returned stop function.
var ErrListenerStopped = errors.New("notification listener stopped")

// StartListener opens a dedicated connection, subscribes to the update, typing,
// evict, channel-post, encryption, status, encrypted-message, reactions, pinned,
// and sticker-set channels, and runs the notification loop until the returned stop
// function is called (which cancels the loop, drains it, and returns the error
// from closing the connection). deliver receives a userID whose events changed;
// typing receives (peerID, fromUserID) with the peer kind and action in the
// callback context;
// evict receives (userID, authKeyID) for a session revoked on any replica;
// channelPost receives a channelID whose post was just committed; encryption
// receives (userID, chatID) for a secret-chat state change; status receives
// (userID, online) for a status change; encryptedMsg receives (recipientID, qts)
// for a secret-chat message; reactions receives (ownerID, localID, userID) for
// a reaction change on a specific message copy; pinned receives (peerType, peerID, pinnedMsgID) for a pin/unpin in a chat or channel; pinnedMsgID is nonzero on pin, zero on unpin. Sticker-set changes are handled by StartListenerWithDialogPinsAndStickerSets.
// An optional built-in metrics recorder receives fixed-channel valid counts and
// aggregate malformed counts inline before delivery callbacks. StartListener
// does not accept arbitrary telemetry sinks: the recorder's operation is fixed
// and process-local, so delivery and shutdown cannot depend on an external
// execution bound.
//
// A broken connection is reconnected with bounded backoff rather than ending
// delivery for the life of the process. Notifications emitted while the
// listener is reconnecting are lost, which push already tolerates: the client's
// next getDifference backfills them.
//
// The LISTEN goroutine only parses and schedules callbacks. A fixed worker pool
// runs them, and notifications for the same routing key remain serial while a
// blocked key cannot occupy notification ingestion or every worker.
func StartListener(
	ctx context.Context,
	dsn string,
	deliver func(ctx context.Context, userID int64),
	typing func(ctx context.Context, peerID, fromID int64),
	evict func(ctx context.Context, userID, authKeyID int64),
	channelPost func(ctx context.Context, channelID int64),
	encryption func(ctx context.Context, userID, chatID int64),
	status func(ctx context.Context, userID int64, online bool),
	encryptedMsg func(ctx context.Context, recipientID int64, qts int),
	reactions func(ctx context.Context, ownerID, localID, userID int64),
	pinned func(ctx context.Context, peerType PeerType, peerID int64, pinnedMsgID int32),
	log *slog.Logger,
	notifyMetrics ...*NotificationMetrics,
) (*Listener, func() error, error) {
	return startListener(ctx, postgresNotifier{}, dsn, deliver, typing, evict, channelPost, encryption, status, encryptedMsg, reactions, pinned, nil, nil, nil, nil, log, notifyMetrics...)
}

// StartListenerWithDialogFilters adds private-folder invalidation and listener
// reconnect callbacks for the server process.
func StartListenerWithDialogFilters(
	ctx context.Context,
	dsn string,
	deliver func(ctx context.Context, userID int64),
	typing func(ctx context.Context, peerID, fromID int64),
	evict func(ctx context.Context, userID, authKeyID int64),
	channelPost func(ctx context.Context, channelID int64),
	encryption func(ctx context.Context, userID, chatID int64),
	status func(ctx context.Context, userID int64, online bool),
	encryptedMsg func(ctx context.Context, recipientID int64, qts int),
	reactions func(ctx context.Context, ownerID, localID, userID int64),
	pinned func(ctx context.Context, peerType PeerType, peerID int64, pinnedMsgID int32),
	dialogFilters func(ctx context.Context, ownerID int64),
	reconnected func(),
	log *slog.Logger,
	notifyMetrics ...*NotificationMetrics,
) (*Listener, func() error, error) {
	return startListener(ctx, postgresNotifier{}, dsn, deliver, typing, evict, channelPost, encryption, status, encryptedMsg, reactions, pinned, dialogFilters, nil, nil, reconnected, log, notifyMetrics...)
}

// StartListenerWithDialogPins adds owner-scoped pin notifications alongside
// private-folder invalidation and listener reconnect callbacks.
func StartListenerWithDialogPins(
	ctx context.Context,
	dsn string,
	deliver func(ctx context.Context, userID int64),
	typing func(ctx context.Context, peerID, fromID int64),
	evict func(ctx context.Context, userID, authKeyID int64),
	channelPost func(ctx context.Context, channelID int64),
	encryption func(ctx context.Context, userID, chatID int64),
	status func(ctx context.Context, userID int64, online bool),
	encryptedMsg func(ctx context.Context, recipientID int64, qts int),
	reactions func(ctx context.Context, ownerID, localID, userID int64),
	pinned func(ctx context.Context, peerType PeerType, peerID int64, pinnedMsgID int32),
	dialogFilters func(ctx context.Context, ownerID int64),
	dialogPins func(ctx context.Context, ownerID int64),
	reconnected func(),
	log *slog.Logger,
	notifyMetrics ...*NotificationMetrics,
) (*Listener, func() error, error) {
	return startListener(ctx, postgresNotifier{}, dsn, deliver, typing, evict, channelPost, encryption, status, encryptedMsg, reactions, pinned, dialogFilters, dialogPins, nil, reconnected, log, notifyMetrics...)
}

// StartListenerWithDialogPinsAndStickerSets adds account-scoped transient
// sticker-set invalidation to the replica listener alongside dialog pins.
func StartListenerWithDialogPinsAndStickerSets(
	ctx context.Context,
	dsn string,
	deliver func(ctx context.Context, userID int64),
	typing func(ctx context.Context, peerID, fromID int64),
	evict func(ctx context.Context, userID, authKeyID int64),
	channelPost func(ctx context.Context, channelID int64),
	encryption func(ctx context.Context, userID, chatID int64),
	status func(ctx context.Context, userID int64, online bool),
	encryptedMsg func(ctx context.Context, recipientID int64, qts int),
	reactions func(ctx context.Context, ownerID, localID, userID int64),
	pinned func(ctx context.Context, peerType PeerType, peerID int64, pinnedMsgID int32),
	dialogFilters func(ctx context.Context, ownerID int64),
	dialogPins func(ctx context.Context, ownerID int64),
	stickerSets func(ctx context.Context, ownerID, authKeyID, sessionID int64, order *StickerSetOrder),
	reconnected func(),
	log *slog.Logger,
	notifyMetrics ...*NotificationMetrics,
) (*Listener, func() error, error) {
	return startListener(ctx, postgresNotifier{}, dsn, deliver, typing, evict, channelPost, encryption, status, encryptedMsg, reactions, pinned, dialogFilters, dialogPins, stickerSets, reconnected, log, notifyMetrics...)
}

func startListener(
	ctx context.Context,
	notifier Notifier,
	dsn string,
	deliver func(ctx context.Context, userID int64),
	typing func(ctx context.Context, peerID, fromID int64),
	evict func(ctx context.Context, userID, authKeyID int64),
	channelPost func(ctx context.Context, channelID int64),
	encryption func(ctx context.Context, userID, chatID int64),
	status func(ctx context.Context, userID int64, online bool),
	encryptedMsg func(ctx context.Context, recipientID int64, qts int),
	reactions func(ctx context.Context, ownerID, localID, userID int64),
	pinned func(ctx context.Context, peerType PeerType, peerID int64, pinnedMsgID int32),
	dialogFilters func(ctx context.Context, ownerID int64),
	dialogPins func(ctx context.Context, ownerID int64),
	stickerSets func(ctx context.Context, ownerID, authKeyID, sessionID int64, order *StickerSetOrder),
	reconnected func(),
	log *slog.Logger,
	notifyMetrics ...*NotificationMetrics,
) (*Listener, func() error, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	conn, err := connectAndListen(ctx, notifier, dsn)
	if err != nil {
		return nil, nil, err
	}

	var metrics *NotificationMetrics
	if len(notifyMetrics) > 0 {
		metrics = notifyMetrics[0]
	}
	loopCtx, cancel := context.WithCancelCause(ctx)
	l := &Listener{log: log, metrics: metrics, scheduler: newNotificationScheduler(loopCtx)}
	var wg sync.WaitGroup
	wg.Go(func() {
		l.run(loopCtx, conn, notifier, dsn, deliver, typing, evict, channelPost, encryption, status, encryptedMsg, reactions, pinned, dialogFilters, dialogPins, stickerSets, reconnected)
	})

	stop := func() error {
		cancel(ErrListenerStopped)
		wg.Wait()
		l.scheduler.stop()
		return l.closeErr
	}
	return l, stop, nil
}

// connectAndListen opens a connection subscribed to every channel. They are
// always subscribed together: a connection carrying only some of them silently
// drops a whole class of delivery.
func connectAndListen(ctx context.Context, notifier Notifier, dsn string) (NotificationTransport, error) {
	return notifier.Listen(ctx, dsn, []string{ChannelUpdates, ChannelTyping, ChannelEvict, ChannelPost, ChannelEncryption, ChannelStatus, ChannelEncryptedMsg, ChannelReactions, ChannelPinned, ChannelDialogFilters, ChannelDialogPins, ChannelStickerSets})
}

// run dispatches notifications until ctx is canceled, reconnecting whenever the
// connection breaks. The loop goroutine owns conn exclusively — it is the only
// thing that replaces or closes it — so a reconnect needs no lock and no lock
// ordering against writeMu or the session registry.
func (l *Listener) run(
	ctx context.Context,
	conn NotificationTransport,
	notifier Notifier,
	dsn string,
	deliver func(ctx context.Context, userID int64),
	typing func(ctx context.Context, peerID, fromID int64),
	evict func(ctx context.Context, userID, authKeyID int64),
	channelPost func(ctx context.Context, channelID int64),
	encryption func(ctx context.Context, userID, chatID int64),
	status func(ctx context.Context, userID int64, online bool),
	encryptedMsg func(ctx context.Context, recipientID int64, qts int),
	reactions func(ctx context.Context, ownerID, localID, userID int64),
	pinned func(ctx context.Context, peerType PeerType, peerID int64, pinnedMsgID int32),
	dialogFilters func(ctx context.Context, ownerID int64),
	dialogPins func(ctx context.Context, ownerID int64),
	stickerSets func(ctx context.Context, ownerID, authKeyID, sessionID int64, order *StickerSetOrder),
	reconnected func(),
) {
	backoff := listenerBackoffMin
	for {
		if conn == nil {
			if !sleepCtx(ctx, backoff) {
				return // canceled mid-backoff: nothing open to close
			}
			c, err := connectAndListen(ctx, notifier, dsn)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				backoff = nextBackoff(backoff, 0)
				l.log.Error("listener reconnect", "err", err, "retry_in", backoff)
				continue
			}
			l.log.Info("listener reconnected")
			if reconnected != nil {
				reconnected()
			}
			conn = c
		}

		up := time.Now()
		err := l.dispatch(ctx, conn, deliver, typing, evict, channelPost, encryption, status, encryptedMsg, reactions, pinned, dialogFilters, dialogPins, stickerSets)
		closeErr := conn.Close(context.Background())
		conn = nil
		if ctx.Err() != nil {
			l.closeErr = closeErr
			return // canceled: clean shutdown
		}
		backoff = nextBackoff(backoff, time.Since(up))
		l.log.Error("listener connection lost", "err", err, "retry_in", backoff)
	}
}

// dispatch consumes notifications on conn until ctx is canceled or the
// connection fails, returning the error that ended it.
func (l *Listener) dispatch(
	ctx context.Context,
	conn NotificationTransport,
	deliver func(ctx context.Context, userID int64),
	typing func(ctx context.Context, peerID, fromID int64),
	evict func(ctx context.Context, userID, authKeyID int64),
	channelPost func(ctx context.Context, channelID int64),
	encryption func(ctx context.Context, userID, chatID int64),
	status func(ctx context.Context, userID int64, online bool),
	encryptedMsg func(ctx context.Context, recipientID int64, qts int),
	reactions func(ctx context.Context, ownerID, localID, userID int64),
	pinned func(ctx context.Context, peerType PeerType, peerID int64, pinnedMsgID int32),
	dialogFilters func(ctx context.Context, ownerID int64),
	dialogPins func(ctx context.Context, ownerID int64),
	stickerSets func(ctx context.Context, ownerID, authKeyID, sessionID int64, order *StickerSetOrder),
) error {
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		switch n.Channel {
		case ChannelUpdates:
			if strings.HasPrefix(n.Payload, notifySettingsPayloadPrefix) {
				ownerID, key, perr := parseNotifySettingsPayload(n.Payload)
				if perr != nil {
					l.recordInvalidNotification()
					l.log.Warn("bad tg_updates notification settings payload")
					continue
				}
				l.recordValidNotification(ChannelUpdates)
				routeKey := "notify-settings:" + strconv.FormatInt(ownerID, 10) + ":" + strconv.Itoa(int(key.Scope)) + ":" +
					strconv.Itoa(int(key.PeerType)) + ":" + strconv.FormatInt(key.PeerID, 10)
				l.schedule(routeKey, notificationTask{
					ctx:      WithNotifySettingsUpdate(ctx, key),
					coalesce: true,
					run: func(ctx context.Context) {
						deliver(ctx, ownerID)
					},
				})
				continue
			}
			if strings.HasPrefix(n.Payload, dialogUnreadMarkPayloadPrefix) {
				ownerID, peer, perr := parseDialogUnreadMarkPayload(n.Payload)
				if perr != nil {
					l.recordInvalidNotification()
					l.log.Warn("bad tg_updates dialog unread mark payload")
					continue
				}
				l.recordValidNotification(ChannelUpdates)
				routeKey := "dialog-unread-mark:" + strconv.FormatInt(ownerID, 10) + ":" + strconv.Itoa(int(peer.PeerType)) + ":" + strconv.FormatInt(peer.PeerID, 10)
				l.schedule(routeKey, notificationTask{
					ctx:      WithDialogUnreadMarkUpdate(ctx, peer),
					coalesce: true,
					run: func(ctx context.Context) {
						deliver(ctx, ownerID)
					},
				})
				continue
			}
			if strings.HasPrefix(n.Payload, cloudDraftPayloadPrefix) {
				ownerID, peer, perr := parseCloudDraftPayload(n.Payload)
				if perr != nil {
					l.recordInvalidNotification()
					l.log.Warn("bad tg_updates cloud draft payload")
					continue
				}
				l.recordValidNotification(ChannelUpdates)
				routeKey := "cloud-draft:" + strconv.FormatInt(ownerID, 10) + ":" + strconv.Itoa(int(peer.PeerType)) + ":" + strconv.FormatInt(peer.PeerID, 10)
				l.schedule(routeKey, notificationTask{
					ctx:      WithCloudDraftUpdate(ctx, peer),
					coalesce: true,
					run: func(ctx context.Context) {
						deliver(ctx, ownerID)
					},
				})
				continue
			}
			if strings.HasPrefix(n.Payload, channelPollVotePayloadPrefix) {
				channelID, pollID, perr := parseChannelPollVotePayload(n.Payload)
				if perr != nil {
					l.recordInvalidNotification()
					l.log.Warn("bad tg_updates channel poll vote payload")
					continue
				}
				l.recordValidNotification(ChannelUpdates)
				l.schedule("channel-poll-vote:"+strconv.FormatInt(channelID, 10)+":"+strconv.FormatInt(pollID, 10), notificationTask{
					ctx:      ctx,
					coalesce: true,
					run: func(ctx context.Context) {
						deliver(WithChannelPollVoteUpdate(ctx, channelID, pollID), 0)
					},
				})
				continue
			}
			if strings.HasPrefix(n.Payload, channelMembershipPayloadPrefix) {
				userID, channelID, perr := parseChannelMembershipPayload(n.Payload)
				if perr != nil {
					l.recordInvalidNotification()
					l.log.Warn("bad tg_updates membership payload")
					continue
				}
				l.recordValidNotification(ChannelUpdates)
				l.schedule("channel-membership:"+strconv.FormatInt(userID, 10)+":"+strconv.FormatInt(channelID, 10), notificationTask{
					ctx: WithChannelMembershipUpdate(ctx, channelID),
					run: func(ctx context.Context) {
						deliver(ctx, userID)
					},
				})
				continue
			}
			if strings.HasPrefix(n.Payload, channelRemovalPayloadPrefix) {
				userID, channelID, perr := parseChannelRemovalPayload(n.Payload)
				if perr != nil {
					l.recordInvalidNotification()
					l.log.Warn("bad tg_updates channel removal payload")
					continue
				}
				l.recordValidNotification(ChannelUpdates)
				l.schedule("channel-removal:"+strconv.FormatInt(userID, 10)+":"+strconv.FormatInt(channelID, 10), notificationTask{
					ctx: WithChannelRemovalUpdate(ctx, channelID),
					run: func(ctx context.Context) {
						deliver(ctx, userID)
					},
				})
				continue
			}
			if strings.HasPrefix(n.Payload, chatAdminPayloadPrefix) {
				chatID, eventID, perr := parseChatAdminPayload(n.Payload)
				if perr != nil {
					l.recordInvalidNotification()
					l.log.Warn("bad tg_updates chat admin payload")
					continue
				}
				l.recordValidNotification(ChannelUpdates)
				l.schedule("chat-admin:"+strconv.FormatInt(chatID, 10), notificationTask{
					ctx: WithChatAdminUpdate(ctx, chatID, eventID),
					run: func(ctx context.Context) {
						deliver(ctx, 0)
					},
				})
				continue
			}
			if strings.HasPrefix(n.Payload, chatRemovalPayloadPrefix) {
				ownerID, chatID, perr := parseChatRemovalPayload(n.Payload)
				if perr != nil {
					l.recordInvalidNotification()
					l.log.Warn("bad tg_updates chat removal payload")
					continue
				}
				l.recordValidNotification(ChannelUpdates)
				l.schedule("chat-removal:"+strconv.FormatInt(ownerID, 10)+":"+strconv.FormatInt(chatID, 10), notificationTask{
					ctx: WithChatRemovalUpdate(ctx, chatID),
					run: func(ctx context.Context) {
						deliver(ctx, ownerID)
					},
				})
				continue
			}
			if strings.HasPrefix(n.Payload, chatAboutPayloadPrefix) {
				userID, chatID, perr := parseChatAboutPayload(n.Payload)
				if perr != nil {
					l.recordInvalidNotification()
					l.log.Warn("bad tg_updates chat-about payload")
					continue
				}
				l.recordValidNotification(ChannelUpdates)
				routeKey := "chat-about:" + strconv.FormatInt(userID, 10) + ":" + strconv.FormatInt(chatID, 10)
				l.schedule(routeKey, notificationTask{
					ctx:      WithChatAboutUpdate(ctx, chatID),
					coalesce: true,
					run: func(ctx context.Context) {
						deliver(ctx, userID)
					},
				})
				continue
			}
			userID, update, perr := parseUpdatesPayload(n.Payload)
			if perr != nil {
				l.recordInvalidNotification()
				l.log.Warn("bad tg_updates payload", "payload", n.Payload)
				continue
			}
			acceptedAt := time.Now()
			l.recordValidNotification(ChannelUpdates)
			deliveryCtx := WithNotificationAcceptedAt(ctx, acceptedAt)
			if update.AuthKeyID != 0 {
				deliveryCtx = WithSuppressedUpdate(deliveryCtx, update)
			}
			l.schedule("updates:"+strconv.FormatInt(userID, 10), notificationTask{
				ctx:      deliveryCtx,
				coalesce: update.AuthKeyID == 0,
				run: func(ctx context.Context) {
					deliver(ctx, userID)
				},
			})
		case ChannelTyping:
			peerID, fromID, event, perr := parseTypingPayload(n.Payload)
			if perr != nil {
				l.recordInvalidNotification()
				l.log.Warn("bad tg_typing payload", "err", perr)
				continue
			}
			l.recordValidNotification(ChannelTyping)
			l.schedule("typing:"+strconv.Itoa(int(event.PeerType))+":"+strconv.FormatInt(peerID, 10)+":"+strconv.FormatInt(fromID, 10), notificationTask{
				ctx:      WithTypingEvent(ctx, event),
				coalesce: true,
				run: func(ctx context.Context) {
					typing(ctx, peerID, fromID)
				},
			})
		case ChannelEvict:
			userID, authKeyID, perr := parsePairPayload(n.Payload)
			if perr != nil {
				l.recordInvalidNotification()
				// Dropped, never widened: an evict that cannot be read must not
				// escalate into closing every connection of some user.
				l.log.Warn("bad tg_evict payload", "payload", n.Payload)
				continue
			}
			l.recordValidNotification(ChannelEvict)
			// Eviction closes a matching transport without taking writeMu. Keep it
			// on the listener goroutine so revocation cannot wait behind saturated
			// push workers or be dropped by their bounded queue.
			evict(ctx, userID, authKeyID)
		case ChannelPost:
			postCtx, channelID, perr := parseChannelPostPayload(ctx, n.Payload)
			if perr != nil {
				l.recordInvalidNotification()
				l.log.Warn("bad tg_channel_post payload", "payload", n.Payload)
				continue
			}
			l.recordValidNotification(ChannelPost)
			l.schedule("post:"+strconv.FormatInt(channelID, 10), notificationTask{
				ctx:      postCtx,
				coalesce: true,
				run: func(ctx context.Context) {
					channelPost(ctx, channelID)
				},
			})
		case ChannelEncryption:
			userID, chatID, perr := parsePairPayload(n.Payload)
			if perr != nil {
				l.recordInvalidNotification()
				l.log.Warn("bad tg_encryption payload", "payload", n.Payload)
				continue
			}
			l.recordValidNotification(ChannelEncryption)
			l.schedule("encryption:"+strconv.FormatInt(userID, 10), notificationTask{
				ctx: ctx,
				run: func(ctx context.Context) {
					encryption(ctx, userID, chatID)
				},
			})
		case ChannelStatus:
			userID, online, reconcile, viewerIDs, perr := parseStatusPayload(n.Payload)
			if perr != nil {
				l.recordInvalidNotification()
				l.log.Warn("bad tg_status payload", "payload", n.Payload)
				continue
			}
			l.recordValidNotification(ChannelStatus)
			deliveryCtx := ctx
			if reconcile {
				deliveryCtx = WithStatusReconcile(ctx, viewerIDs...)
			}
			l.schedule("status:"+strconv.FormatInt(userID, 10), notificationTask{
				ctx:      deliveryCtx,
				coalesce: true,
				run: func(ctx context.Context) {
					status(ctx, userID, online)
				},
			})
		case ChannelEncryptedMsg:
			recipientID, qts64, perr := parsePairPayload(n.Payload)
			if perr != nil {
				l.recordInvalidNotification()
				l.log.Warn("bad tg_encrypted_msg payload", "payload", n.Payload)
				continue
			}
			l.recordValidNotification(ChannelEncryptedMsg)
			l.schedule("encrypted-msg:"+strconv.FormatInt(recipientID, 10), notificationTask{
				ctx: ctx,
				run: func(ctx context.Context) {
					encryptedMsg(ctx, recipientID, int(qts64))
				},
			})
		case ChannelReactions:
			opts, perr := parseReactionPayload(n.Payload)
			if perr != nil {
				l.recordInvalidNotification()
				l.log.Warn("bad tg_reactions payload", "payload", n.Payload)
				continue
			}
			l.recordValidNotification(ChannelReactions)
			l.schedule("reactions:"+strconv.FormatInt(opts.userID, 10)+":"+strconv.FormatInt(opts.localID, 10), notificationTask{
				ctx:      ctx,
				coalesce: true,
				run: func(ctx context.Context) {
					reactions(ctx, opts.ownerID, opts.localID, opts.userID)
				},
			})
		case ChannelPinned:
			payload := n.Payload
			if len(payload) < 2 {
				l.recordInvalidNotification()
				l.log.Warn("bad tg_pinned payload", "payload", n.Payload)
				continue
			}
			var peerType PeerType
			switch payload[0] {
			case 'c':
				peerType = PeerTypeChat
			case 'h':
				peerType = PeerTypeChannel
			default:
				l.recordInvalidNotification()
				l.log.Warn("bad tg_pinned peer type", "payload", n.Payload)
				continue
			}
			payload = payload[1:]
			var pinnedMsgID int32
			if strings.HasPrefix(payload, "-") {
				// Unpin: "-<peerID>"
				payload = payload[1:]
			} else {
				// Pin: "<peerID>|<msgID>"
				parts := strings.SplitN(payload, "|", 2)
				if len(parts) != 2 {
					l.recordInvalidNotification()
					l.log.Warn("bad tg_pinned payload", "payload", n.Payload)
					continue
				}
				msgID, perr := strconv.ParseInt(parts[1], 10, 32)
				if perr != nil {
					l.recordInvalidNotification()
					l.log.Warn("bad tg_pinned msgID", "payload", n.Payload)
					continue
				}
				pinnedMsgID = int32(msgID)
				payload = parts[0]
			}
			peerID, perr := strconv.ParseInt(payload, 10, 64)
			if perr != nil {
				l.recordInvalidNotification()
				l.log.Warn("bad tg_pinned payload", "payload", n.Payload)
				continue
			}
			l.recordValidNotification(ChannelPinned)
			l.schedule("pinned:"+strconv.FormatInt(int64(peerType), 10)+":"+strconv.FormatInt(peerID, 10), notificationTask{
				ctx:      ctx,
				coalesce: true,
				run: func(ctx context.Context) {
					pinned(ctx, peerType, peerID, pinnedMsgID)
				},
			})
		case ChannelDialogFilters:
			ownerID, perr := strconv.ParseInt(n.Payload, 10, 64)
			if perr != nil || ownerID <= 0 {
				l.recordInvalidNotification()
				l.log.Warn("bad tg_dialog_filters payload")
				continue
			}
			l.recordValidNotification(ChannelDialogFilters)
			if dialogFilters != nil {
				// The callback only advances in-memory recovery state and never
				// waits for the worker pool or a socket write.
				dialogFilters(ctx, ownerID)
			}
		case ChannelDialogPins:
			ownerID, perr := strconv.ParseInt(n.Payload, 10, 64)
			if perr != nil || ownerID <= 0 {
				l.recordInvalidNotification()
				l.log.Warn("bad tg_dialog_pins payload")
				continue
			}
			l.recordValidNotification(ChannelDialogPins)
			if dialogPins != nil {
				l.schedule("dialog-pins:"+strconv.FormatInt(ownerID, 10), notificationTask{
					ctx:      ctx,
					coalesce: true,
					run: func(ctx context.Context) {
						dialogPins(ctx, ownerID)
					},
				})
			}
		case ChannelStickerSets:
			payload, perr := parseStickerSetChangedPayload(n.Payload)
			if perr != nil {
				l.recordInvalidNotification()
				l.log.Warn("bad tg_sticker_sets payload")
				continue
			}
			l.recordValidNotification(ChannelStickerSets)
			if stickerSets != nil {
				session := strconv.FormatInt(payload.ownerID, 10) + ":" +
					strconv.FormatInt(payload.authKeyID, 10) + ":" + strconv.FormatInt(payload.sessionID, 10)
				routeKey := "sticker-sets:" + session
				if payload.order != nil {
					// Keep one owner's same-kind order fan-outs in sequence across sessions.
					routeKey = "sticker-set-order:" + strconv.FormatInt(payload.ownerID, 10) + ":" + payload.order.Kind
				}
				l.schedule(routeKey, notificationTask{
					ctx:      ctx,
					coalesce: true,
					run: func(ctx context.Context) {
						stickerSets(ctx, payload.ownerID, payload.authKeyID, payload.sessionID, payload.order)
					},
				})
			}
		default:
			l.recordInvalidNotification()
		}
	}
}

func parseUpdatesPayload(payload string) (int64, SuppressedUpdate, error) {
	parts := strings.Split(payload, "|")
	if len(parts) != 1 && len(parts) != 3 {
		return 0, SuppressedUpdate{}, errors.New("invalid update payload fields")
	}
	userID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || userID <= 0 {
		return 0, SuppressedUpdate{}, errors.New("invalid update owner")
	}
	if len(parts) == 1 {
		return userID, SuppressedUpdate{}, nil
	}
	authKeyID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || authKeyID == 0 {
		return 0, SuppressedUpdate{}, errors.New("invalid update auth key")
	}
	pts, err := strconv.Atoi(parts[2])
	if err != nil || pts <= 0 {
		return 0, SuppressedUpdate{}, errors.New("invalid update pts")
	}
	return userID, SuppressedUpdate{AuthKeyID: authKeyID, Pts: pts}, nil
}

func parseCloudDraftPayload(payload string) (int64, PeerDialogKey, error) {
	if !strings.HasPrefix(payload, cloudDraftPayloadPrefix) {
		return 0, PeerDialogKey{}, errors.New("invalid cloud draft payload prefix")
	}
	parts := strings.Split(strings.TrimPrefix(payload, cloudDraftPayloadPrefix), "|")
	if len(parts) != 3 {
		return 0, PeerDialogKey{}, errors.New("invalid cloud draft payload fields")
	}
	ownerID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || ownerID <= 0 {
		return 0, PeerDialogKey{}, errors.New("invalid cloud draft owner")
	}
	peerType, err := strconv.ParseInt(parts[1], 10, 16)
	if err != nil || peerType < int64(PeerTypeUser) || peerType > int64(PeerTypeChannel) {
		return 0, PeerDialogKey{}, errors.New("invalid cloud draft peer type")
	}
	peerID, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || peerID <= 0 {
		return 0, PeerDialogKey{}, errors.New("invalid cloud draft peer id")
	}
	return ownerID, PeerDialogKey{PeerType: PeerType(peerType), PeerID: peerID}, nil
}

func parseDialogUnreadMarkPayload(payload string) (int64, PeerDialogKey, error) {
	if !strings.HasPrefix(payload, dialogUnreadMarkPayloadPrefix) {
		return 0, PeerDialogKey{}, errors.New("invalid dialog unread mark payload prefix")
	}
	parts := strings.Split(strings.TrimPrefix(payload, dialogUnreadMarkPayloadPrefix), "|")
	if len(parts) != 3 {
		return 0, PeerDialogKey{}, errors.New("invalid dialog unread mark payload fields")
	}
	ownerID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || ownerID <= 0 {
		return 0, PeerDialogKey{}, errors.New("invalid dialog unread mark owner")
	}
	peerType, err := strconv.ParseInt(parts[1], 10, 16)
	if err != nil || peerType < int64(PeerTypeUser) || peerType > int64(PeerTypeChannel) {
		return 0, PeerDialogKey{}, errors.New("invalid dialog unread mark peer type")
	}
	peerID, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || peerID <= 0 {
		return 0, PeerDialogKey{}, errors.New("invalid dialog unread mark peer id")
	}
	return ownerID, PeerDialogKey{PeerType: PeerType(peerType), PeerID: peerID}, nil
}

func parseNotifySettingsPayload(payload string) (int64, NotifySettingsKey, error) {
	if !strings.HasPrefix(payload, notifySettingsPayloadPrefix) {
		return 0, NotifySettingsKey{}, errors.New("invalid notification settings payload prefix")
	}
	parts := strings.Split(strings.TrimPrefix(payload, notifySettingsPayloadPrefix), "|")
	if len(parts) != 4 {
		return 0, NotifySettingsKey{}, errors.New("invalid notification settings payload fields")
	}
	ownerID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || ownerID <= 0 {
		return 0, NotifySettingsKey{}, errors.New("invalid notification settings owner")
	}
	scope, err := strconv.ParseInt(parts[1], 10, 16)
	if err != nil {
		return 0, NotifySettingsKey{}, errors.New("invalid notification settings scope")
	}
	peerType, err := strconv.ParseInt(parts[2], 10, 16)
	if err != nil {
		return 0, NotifySettingsKey{}, errors.New("invalid notification settings peer type")
	}
	peerID, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil {
		return 0, NotifySettingsKey{}, errors.New("invalid notification settings peer id")
	}
	key := NotifySettingsKey{Scope: NotifySettingsScope(scope), PeerType: PeerType(peerType), PeerID: peerID}
	if !validNotifySettingsKey(key) {
		return 0, NotifySettingsKey{}, errors.New("invalid notification settings key")
	}
	return ownerID, key, nil
}

func parseChannelMembershipPayload(payload string) (int64, int64, error) {
	if !strings.HasPrefix(payload, channelMembershipPayloadPrefix) {
		return 0, 0, errors.New("invalid channel membership payload prefix")
	}
	userID, channelID, err := parsePairPayload(strings.TrimPrefix(payload, channelMembershipPayloadPrefix))
	if err != nil || userID <= 0 || channelID <= 0 {
		return 0, 0, errors.New("invalid channel membership payload")
	}
	return userID, channelID, nil
}

func parseChannelRemovalPayload(payload string) (int64, int64, error) {
	if !strings.HasPrefix(payload, channelRemovalPayloadPrefix) {
		return 0, 0, errors.New("invalid channel removal payload prefix")
	}
	userID, channelID, err := parsePairPayload(strings.TrimPrefix(payload, channelRemovalPayloadPrefix))
	if err != nil || userID <= 0 || channelID <= 0 {
		return 0, 0, errors.New("invalid channel removal payload")
	}
	return userID, channelID, nil
}

func parseChatAdminPayload(payload string) (int64, int64, error) {
	if !strings.HasPrefix(payload, chatAdminPayloadPrefix) {
		return 0, 0, errors.New("invalid chat admin payload prefix")
	}
	chatID, eventID, err := parsePairPayload(strings.TrimPrefix(payload, chatAdminPayloadPrefix))
	if err != nil || chatID <= 0 || eventID <= 0 {
		return 0, 0, errors.New("invalid chat admin payload")
	}
	return chatID, eventID, nil
}

func parseChatRemovalPayload(payload string) (int64, int64, error) {
	if !strings.HasPrefix(payload, chatRemovalPayloadPrefix) {
		return 0, 0, errors.New("invalid chat removal payload prefix")
	}
	ownerID, chatID, err := parsePairPayload(strings.TrimPrefix(payload, chatRemovalPayloadPrefix))
	if err != nil || ownerID <= 0 || chatID <= 0 {
		return 0, 0, errors.New("invalid chat removal payload")
	}
	return ownerID, chatID, nil
}

func parseChatAboutPayload(payload string) (int64, int64, error) {
	if !strings.HasPrefix(payload, chatAboutPayloadPrefix) {
		return 0, 0, errors.New("invalid chat-about payload prefix")
	}
	userID, chatID, err := parsePairPayload(strings.TrimPrefix(payload, chatAboutPayloadPrefix))
	if err != nil || userID <= 0 || chatID <= 0 {
		return 0, 0, errors.New("invalid chat-about payload")
	}
	return userID, chatID, nil
}

func parseChannelPollVotePayload(payload string) (int64, int64, error) {
	if !strings.HasPrefix(payload, channelPollVotePayloadPrefix) {
		return 0, 0, errors.New("invalid channel poll vote payload prefix")
	}
	channelID, pollID, err := parsePairPayload(strings.TrimPrefix(payload, channelPollVotePayloadPrefix))
	if err != nil || channelID <= 0 || pollID <= 0 {
		return 0, 0, errors.New("invalid channel poll vote payload")
	}
	return channelID, pollID, nil
}

// recordValidNotification isolates the listener from recorder failures. A
// recorder is telemetry only: an error or panic must not alter delivery.
func (l *Listener) recordValidNotification(channel string) {
	if l.metrics == nil && l.validNotificationRecorder == nil {
		return
	}
	var failed bool
	if l.validNotificationRecorder != nil {
		failed = InvokeRecorder(func() error { return l.validNotificationRecorder(channel) })
	} else {
		failed = InvokeRecorder(func() error {
			return l.metrics.RecordValidNotification(channel)
		})
	}
	if failed {
		ReportRecorderFailure(l.log, l.metrics, RecorderFailureNotification)
	}
}

// recordInvalidNotification isolates malformed-input accounting from the
// listener. Invalid notifications carry no channel or payload to telemetry.
func (l *Listener) recordInvalidNotification() {
	if l.metrics == nil && l.invalidNotificationRecorder == nil {
		return
	}
	var failed bool
	if l.invalidNotificationRecorder != nil {
		failed = InvokeRecorder(func() error { return l.invalidNotificationRecorder() })
	} else {
		failed = InvokeRecorder(func() error {
			return l.metrics.RecordInvalidNotification()
		})
	}
	if failed {
		ReportRecorderFailure(l.log, l.metrics, RecorderFailureNotification)
	}
}

// sleepCtx waits d, reporting false if ctx ended first. Shutdown must not have
// to wait out a backoff.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// ChannelPostPayload formats a tg_channel_post NOTIFY payload from channelID.
func ChannelPostPayload(channelID int64) string {
	return strconv.FormatInt(channelID, 10)
}

// ChannelPostBatchPayload formats the one tg_channel_post payload for changes
// committed together, which hold every channel pts after afterPts.
func ChannelPostBatchPayload(channelID int64, afterPts int) string {
	return ChannelPostPayload(channelID) + ":" + strconv.Itoa(afterPts)
}

// channelPostRangePayload is ChannelPostBatchPayload for changes whose delivery
// also stops at throughPts, the last of them.
func channelPostRangePayload(channelID int64, afterPts, throughPts int) string {
	return ChannelPostBatchPayload(channelID, afterPts) + ":" + strconv.Itoa(throughPts)
}

// parseChannelPostPayload returns the channel a tg_channel_post payload names
// and the context its delivery runs with.
func parseChannelPostPayload(ctx context.Context, payload string) (context.Context, int64, error) {
	channel, bounds, batch := strings.Cut(payload, ":")
	channelID, err := strconv.ParseInt(channel, 10, 64)
	if err != nil || !batch {
		return ctx, channelID, err
	}
	after, through, ranged := strings.Cut(bounds, ":")
	afterPts, err := strconv.Atoi(after)
	if err != nil {
		return ctx, channelID, err
	}
	ctx = WithChannelPostBatch(ctx, afterPts)
	if !ranged {
		return ctx, channelID, nil
	}
	throughPts, err := strconv.Atoi(through)
	return WithChannelPostThrough(ctx, throughPts), channelID, err
}

type channelPostBatchContextKey struct{}
type channelPostThroughContextKey struct{}

// WithChannelPostBatch marks a channel post delivery as covering every post
// after afterPts, not only the newest.
func WithChannelPostBatch(ctx context.Context, afterPts int) context.Context {
	return context.WithValue(ctx, channelPostBatchContextKey{}, afterPts)
}

// ChannelPostBatchFromContext returns the pts a batched delivery starts after.
func ChannelPostBatchFromContext(ctx context.Context) (int, bool) {
	if ctx == nil {
		return 0, false
	}
	afterPts, ok := ctx.Value(channelPostBatchContextKey{}).(int)
	return afterPts, ok
}

// WithChannelPostThrough stops a channel post delivery at throughPts. Zero means
// it runs to the channel's current pts.
func WithChannelPostThrough(ctx context.Context, throughPts int) context.Context {
	return context.WithValue(ctx, channelPostThroughContextKey{}, throughPts)
}

// ChannelPostThroughFromContext returns the pts a delivery stops at, or zero.
func ChannelPostThroughFromContext(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	throughPts, _ := ctx.Value(channelPostThroughContextKey{}).(int) //nolint:errcheck // absent means unbounded
	return throughPts
}

// ChannelMembershipPayload formats a tg_updates notification that pushes
// channelID's viewer-specific membership view to userID.
func ChannelMembershipPayload(userID, channelID int64) string {
	return channelMembershipPayloadPrefix + pairPayload(userID, channelID)
}

// ChannelRemovalPayload formats a tg_updates notification to refresh the
// removed user's view of channelID after membership has ended.
func ChannelRemovalPayload(userID, channelID int64) string {
	return channelRemovalPayloadPrefix + pairPayload(userID, channelID)
}

// ChatAdminPayload formats a tg_updates notification naming one persisted,
// transient chat-admin update event.
func ChatAdminPayload(chatID, eventID int64) string {
	return chatAdminPayloadPrefix + pairPayload(chatID, eventID)
}

// ChatRemovalPayload formats a tg_updates notification naming one persisted
// PTS-neutral removal and its owner.
func ChatRemovalPayload(ownerID, chatID int64) string {
	return chatRemovalPayloadPrefix + pairPayload(ownerID, chatID)
}

// ChatAboutPayload formats a tg_updates notification for one member's basic-
// group metadata refresh.
func ChatAboutPayload(userID, chatID int64) string {
	return chatAboutPayloadPrefix + pairPayload(userID, chatID)
}

// ChannelPollVotePayload formats a tg_updates notification for one channel's
// poll results. Each replica fans it out only to connected, unbanned members.
func ChannelPollVotePayload(channelID, pollID int64) string {
	return channelPollVotePayloadPrefix + pairPayload(channelID, pollID)
}

// EncryptionPayload formats a tg_encryption NOTIFY payload naming the party to
// notify and the secret chat whose state changed.
func EncryptionPayload(userID, chatID int64) string {
	return pairPayload(userID, chatID)
}

// EncryptedMsgPayload formats a tg_encrypted_msg NOTIFY payload naming the
// recipient and the qts of the event they must push.
func EncryptedMsgPayload(recipientID int64, qts int) string {
	return pairPayload(recipientID, int64(qts))
}

// TypingPayload formats the legacy two-id user typing notification.
func TypingPayload(peerID, fromID int64) string {
	return pairPayload(peerID, fromID)
}

// TypingEventPayload formats a transient typing notification for a user, chat,
// or channel peer and preserves the encoded SendMessageAction.
func TypingEventPayload(peerType PeerType, peerID, fromID int64, action []byte) string {
	return strconv.FormatInt(peerID, 10) + "|" + strconv.FormatInt(fromID, 10) + "|" +
		strconv.Itoa(int(peerType)) + "|" + base64.RawURLEncoding.EncodeToString(action)
}

// EvictPayload formats a tg_evict NOTIFY payload naming the revoked session: the
// user the unbound auth key was associated with, and the auth key id itself.
func EvictPayload(userID, authKeyID int64) string {
	return pairPayload(userID, authKeyID)
}

// StatusPayload formats a tg_status NOTIFY payload. The second id is 1 for
// online, 0 for offline.
func StatusPayload(userID int64, online bool) string {
	second := "0"
	if online {
		second = "1"
	}
	return strconv.FormatInt(userID, 10) + "|" + second
}

const statusReconcilePayloadValue int64 = 2

// 380 int64 ids plus separators and the longest possible owner id fit below
// Postgres' 8000-byte NOTIFY payload limit (at most 7621 bytes).
const maxStatusReconcileViewersPerPayload = 380

func statusReconcilePayload(userID int64, viewerIDs []int64) string {
	var payload strings.Builder
	payload.WriteString(strconv.FormatInt(userID, 10))
	payload.WriteByte('|')
	payload.WriteString(strconv.FormatInt(statusReconcilePayloadValue, 10))
	payload.WriteByte('|')
	for i, viewerID := range viewerIDs {
		if i > 0 {
			payload.WriteByte(',')
		}
		payload.WriteString(strconv.FormatInt(viewerID, 10))
	}
	return payload.String()
}

func statusReconcilePayloads(userID int64, viewerIDs []int64) []string {
	payloads := make([]string, 0, (len(viewerIDs)+maxStatusReconcileViewersPerPayload-1)/maxStatusReconcileViewersPerPayload)
	for start := 0; start < len(viewerIDs); start += maxStatusReconcileViewersPerPayload {
		end := min(start+maxStatusReconcileViewersPerPayload, len(viewerIDs))
		payloads = append(payloads, statusReconcilePayload(userID, viewerIDs[start:end]))
	}
	return payloads
}

func (s *Store) notifyStatusReconcile(ctx context.Context, tx NotifyingTx, userID int64, viewerIDs ...int64) error {
	if userID <= 0 {
		return fmt.Errorf("notify status reconciliation: invalid owner %d", userID)
	}
	viewerIDs = ascendingUnique(viewerIDs)
	for _, viewerID := range viewerIDs {
		if viewerID <= 0 || viewerID == userID {
			return fmt.Errorf("notify status reconciliation: invalid owner/viewer pair %d/%d", userID, viewerID)
		}
	}
	for i, payload := range statusReconcilePayloads(userID, viewerIDs) {
		if err := s.notifyTx(ctx, tx, ChannelStatus, payload); err != nil {
			return fmt.Errorf("notify status reconciliation chunk %d: %w", i+1, err)
		}
	}
	return nil
}

// ReactionPayload formats a tg_reactions NOTIFY payload carrying the
// owner, local message id, and the target user to push to.
// Payload: "ownerID|localID|userID".
func ReactionPayload(ownerID, localID, userID int64) string {
	return strconv.FormatInt(ownerID, 10) + "|" +
		strconv.FormatInt(localID, 10) + "|" +
		strconv.FormatInt(userID, 10)
}

// StickerSetChangedPayload carries the account and originating MTProto session
// for a transient updateStickerSets fan-out. Payload: "ownerID|authKeyID|sessionID".
func StickerSetChangedPayload(ownerID, authKeyID, sessionID int64) string {
	return strconv.FormatInt(ownerID, 10) + "|" +
		strconv.FormatInt(authKeyID, 10) + "|" +
		strconv.FormatInt(sessionID, 10)
}

// StickerSetOrder is the order a reorder broadcasts: the kind it applies to
// ("regular", "mask" or "emojis") and that kind's installed set ids in their
// new order.
type StickerSetOrder struct {
	Kind string
	IDs  []int64
}

// StickerSetOrderChangedPayload carries the originating session and one kind's
// new order for a transient updateStickerSetsOrder fan-out. Payload:
// "ownerID|authKeyID|sessionID|kind:id,id".
func StickerSetOrderChangedPayload(ownerID, authKeyID, sessionID int64, kind string, ids []int64) string {
	encoded := make([]string, 0, len(ids))
	for _, id := range ids {
		encoded = append(encoded, strconv.FormatInt(id, 10))
	}
	return StickerSetChangedPayload(ownerID, authKeyID, sessionID) + "|" + kind + ":" + strings.Join(encoded, ",")
}

type stickerSetChangedPayload struct {
	ownerID   int64
	authKeyID int64
	sessionID int64
	order     *StickerSetOrder
}

func parseStickerSetChangedPayload(payload string) (stickerSetChangedPayload, error) {
	parts := strings.Split(payload, "|")
	if len(parts) != 3 && len(parts) != 4 {
		return stickerSetChangedPayload{}, errors.New("invalid sticker-set payload fields")
	}
	ownerID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || ownerID <= 0 {
		return stickerSetChangedPayload{}, errors.New("invalid sticker-set owner")
	}
	authKeyID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || authKeyID == 0 {
		return stickerSetChangedPayload{}, errors.New("invalid sticker-set auth key")
	}
	sessionID, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return stickerSetChangedPayload{}, errors.New("invalid sticker-set session")
	}
	result := stickerSetChangedPayload{ownerID: ownerID, authKeyID: authKeyID, sessionID: sessionID}
	if len(parts) == 3 {
		return result, nil
	}
	order, err := parseStickerSetOrder(parts[3])
	if err != nil {
		return stickerSetChangedPayload{}, err
	}
	result.order = &order
	return result, nil
}

func parseStickerSetOrder(field string) (StickerSetOrder, error) {
	kind, list, ok := strings.Cut(field, ":")
	if !ok {
		return StickerSetOrder{}, errors.New("invalid sticker-set order field")
	}
	switch kind {
	case "regular", "mask", "emojis":
	default:
		return StickerSetOrder{}, errors.New("invalid sticker-set order kind")
	}
	if list == "" {
		return StickerSetOrder{Kind: kind}, nil
	}
	encoded := strings.Split(list, ",")
	if len(encoded) > MaxInstalledStickerSets {
		return StickerSetOrder{}, errors.New("sticker-set order exceeds the installed limit")
	}
	ids := make([]int64, 0, len(encoded))
	for _, value := range encoded {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id == 0 {
			return StickerSetOrder{}, errors.New("invalid sticker-set order id")
		}
		ids = append(ids, id)
	}
	return StickerSetOrder{Kind: kind, IDs: ids}, nil
}

// PinnedPayload formats a tg_pinned NOTIFY payload naming the peer whose
// pinned message changed. Payload format: "c<peerID>|<msgID>" for chat pin,
// "c-<peerID>" for chat unpin, "h<peerID>|<msgID>" for channel pin, "h-<peerID>"
// for channel unpin. The leading letter disambiguates chat vs channel so
// DeliverPinned does not need to probe both tables. pinnedMsgID is nonzero
// on pin, zero on unpin.
func PinnedPayload(peerType PeerType, peerID int64, pinnedMsgID int32) string {
	prefix := "c"
	if peerType == PeerTypeChannel {
		prefix = "h"
	}
	if pinnedMsgID != 0 {
		return prefix + strconv.FormatInt(peerID, 10) + "|" + strconv.FormatInt(int64(pinnedMsgID), 10)
	}
	return prefix + "-" + strconv.FormatInt(peerID, 10)
}

// reactionPayload carries the parsed fields of a tg_reactions NOTIFY payload.
type reactionPayload struct {
	ownerID int64
	localID int64
	userID  int64
}

// parseReactionPayload decodes a tg_reactions NOTIFY payload into its three
// components: ownerID, localID, and userID.
func parseReactionPayload(payload string) (reactionPayload, error) {
	parts := strings.Split(payload, "|")
	if len(parts) != 3 {
		return reactionPayload{}, fmt.Errorf("malformed reaction payload %q", payload)
	}
	ownerID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return reactionPayload{}, err
	}
	localID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return reactionPayload{}, err
	}
	userID, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return reactionPayload{}, err
	}
	return reactionPayload{ownerID: ownerID, localID: localID, userID: userID}, nil
}

// pairPayload encodes the two-id payload shape shared by the pair channels.
func pairPayload(first, second int64) string {
	return strconv.FormatInt(first, 10) + "|" + strconv.FormatInt(second, 10)
}

func parsePairPayload(payload string) (first, second int64, err error) {
	firstStr, secondStr, ok := strings.Cut(payload, "|")
	if !ok {
		return 0, 0, fmt.Errorf("malformed pair payload %q", payload)
	}
	first, err = strconv.ParseInt(firstStr, 10, 64)
	if err != nil {
		return 0, 0, err
	}
	second, err = strconv.ParseInt(secondStr, 10, 64)
	if err != nil {
		return 0, 0, err
	}
	return first, second, nil
}

func parseStatusPayload(payload string) (userID int64, online, reconcile bool, viewerIDs []int64, err error) {
	parts := strings.Split(payload, "|")
	if len(parts) == 2 {
		userID, statusID, parseErr := parsePairPayload(payload)
		if parseErr != nil {
			return 0, false, false, nil, parseErr
		}
		if userID <= 0 || (statusID != 0 && statusID != 1) {
			return 0, false, false, nil, errors.New("invalid status payload")
		}
		return userID, statusID == 1, false, nil, nil
	}
	if len(parts) != 3 {
		return 0, false, false, nil, errors.New("malformed status payload")
	}
	userID, err = strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, false, false, nil, err
	}
	statusID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return 0, false, false, nil, err
	}
	if userID <= 0 || statusID != statusReconcilePayloadValue || parts[2] == "" {
		return 0, false, false, nil, errors.New("invalid status reconciliation payload")
	}
	values := strings.Split(parts[2], ",")
	if len(values) > maxStatusReconcileViewersPerPayload {
		return 0, false, false, nil, errors.New("too many viewers in status reconciliation payload")
	}
	seen := make(map[int64]struct{}, len(values))
	for _, value := range values {
		viewerID, parseErr := strconv.ParseInt(value, 10, 64)
		if parseErr != nil {
			return 0, false, false, nil, parseErr
		}
		if viewerID <= 0 || viewerID == userID {
			return 0, false, false, nil, errors.New("invalid status reconciliation payload")
		}
		if _, duplicate := seen[viewerID]; duplicate {
			return 0, false, false, nil, errors.New("duplicate viewer in status reconciliation payload")
		}
		seen[viewerID] = struct{}{}
		viewerIDs = append(viewerIDs, viewerID)
	}
	return userID, false, true, viewerIDs, nil
}

func parseTypingPayload(payload string) (peerID, fromID int64, event TypingEvent, err error) {
	parts := strings.Split(payload, "|")
	if len(parts) == 2 {
		peerID, fromID, err = parsePairPayload(payload)
		if err != nil {
			return 0, 0, TypingEvent{}, err
		}
		return peerID, fromID, TypingEvent{PeerType: PeerTypeUser, PeerID: peerID}, nil
	}
	if len(parts) != 4 {
		return 0, 0, TypingEvent{}, errors.New("malformed typing payload")
	}
	peerID, err = strconv.ParseInt(parts[0], 10, 64)
	if err != nil || peerID <= 0 {
		return 0, 0, TypingEvent{}, errors.New("invalid typing peer id")
	}
	fromID, err = strconv.ParseInt(parts[1], 10, 64)
	if err != nil || fromID <= 0 {
		return 0, 0, TypingEvent{}, errors.New("invalid typing sender id")
	}
	peerType, err := strconv.ParseInt(parts[2], 10, 16)
	if err != nil {
		return 0, 0, TypingEvent{}, errors.New("invalid typing peer type")
	}
	event.PeerType = PeerType(peerType)
	if event.PeerType != PeerTypeUser && event.PeerType != PeerTypeChat && event.PeerType != PeerTypeChannel {
		return 0, 0, TypingEvent{}, errors.New("unsupported typing peer type")
	}
	event.PeerID = peerID
	event.Action, err = base64.RawURLEncoding.DecodeString(parts[3])
	if err != nil || len(event.Action) == 0 {
		return 0, 0, TypingEvent{}, errors.New("invalid typing action")
	}
	return peerID, fromID, event, nil
}

// WaitForNotificationListener blocks until n backends in the current database
// are parked on a ClientRead wait — the pg_stat_activity signature of a
// connection blocked in WaitForNotification. Tests that emit NOTIFY must
// confirm the listener is actually reading first; otherwise the notification
// races the initial WaitForNotification call and is lost.
func WaitForNotificationListener(ctx context.Context, s *Store, n int) error {
	if s.isSQLite() {
		return errors.New("notification listener inspection requires PostgreSQL")
	}
	const timeout = 30 * time.Second
	deadline := time.Now().Add(timeout)
	for {
		var got int
		err := s.rawDB().QueryRow(ctx,
			`SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database()
			   AND wait_event_type = 'Client'
			   AND wait_event = 'ClientRead'`).Scan(&got)
		if err != nil {
			return err
		}
		if got >= n {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("waited %s for %d notification listeners, saw %d", timeout, n, got)
		}
		time.Sleep(2 * time.Millisecond)
	}
}
