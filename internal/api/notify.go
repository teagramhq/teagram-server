package api

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/layercompat"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/peerhash"
	"github.com/teagramhq/teagram-server/internal/store"
)

// Updater turns LISTEN/NOTIFY nudges into server-initiated pushes. It is the
// consumer end of the delivery path: given a userID it computes that user's
// pending updates once (shared with getDifference) and writes them to each of
// the user's live connections in this process.
type Updater struct {
	h                *handlers
	registry         *mtproto.SessionRegistry
	dialogFilterSync *DialogFilterSync
	log              *slog.Logger
	pushMetrics      *store.NotificationMetrics
	// pushRecorder is a test-only failure injection seam. Production uses the
	// fixed recorder method through pushMetrics.
	pushRecorder func(store.PushOutcome, time.Time) error
	// pinSnapshotHook lets tests deterministically commit a repin or unpin after
	// resolution and before delivery. Production leaves it nil.
	pinSnapshotHook func()
	// channelPostSnapshotHook lets tests commit a ban and post after the delivery
	// snapshot but before its bounded event read. Production leaves it nil.
	channelPostSnapshotHook func()
	// channelPollVoteBeforePushHook lets tests commit a ban after poll results
	// are prepared but before the transient push. Production leaves it nil.
	channelPollVoteBeforePushHook func()
	// channelPushed holds where recent channel post deliveries on this replica
	// ran to. It is nil until the first one.
	channelPushed         atomic.Pointer[channelPushMarks]
	recoverySlots         chan struct{}
	recoveryWG            sync.WaitGroup
	recoveryScanEpoch     uint64
	recoveryScanRemaining int
	// recoveryClaimHook pauses a claimed attempt in deterministic concurrency tests.
	recoveryClaimHook func(*mtproto.Conn)
}

// channelPushedGeneration is how many channels one generation of delivery marks
// takes. Two generations are kept, so a channel is forgotten only after at least
// that many others were delivered since its own last delivery.
const channelPushedGeneration = 1 << 13

// channelPushMarks maps a channel id to the pts its deliveries ran to. A
// channel's deliveries never run concurrently; different channels' do.
type channelPushMarks struct {
	recent, previous *sync.Map
	added            atomic.Int64
}

func (u *Updater) channelPushedPts(channelID int64) (int, bool) {
	marks := u.channelPushed.Load()
	if marks == nil {
		return 0, false
	}
	value, ok := marks.recent.Load(channelID)
	if !ok && marks.previous != nil {
		value, ok = marks.previous.Load(channelID)
	}
	pts, isPts := value.(int)
	return pts, ok && isPts
}

func (u *Updater) rememberChannelPushed(channelID int64, pts int) {
	marks := u.channelPushed.Load()
	if marks == nil {
		u.channelPushed.CompareAndSwap(nil, &channelPushMarks{recent: &sync.Map{}})
		marks = u.channelPushed.Load()
	}
	if _, known := marks.recent.Swap(channelID, pts); !known && marks.added.Add(1) == channelPushedGeneration {
		u.channelPushed.CompareAndSwap(marks, &channelPushMarks{recent: &sync.Map{}, previous: marks.recent})
	}
}

// NewUpdater builds an Updater over the store and the server's session registry.
func NewUpdater(s *store.Store, dcID int, registry *mtproto.SessionRegistry, log *slog.Logger, peers *peerhash.Deriver, pushMetrics ...*store.NotificationMetrics) *Updater {
	return NewUpdaterWithDialogFilterSync(s, dcID, registry, log, peers, NewDialogFilterSync(), pushMetrics...)
}

// NewUpdaterWithDialogFilterSync shares folder recovery state with the RPC
// handlers on this replica and renders media with the configured server DC.
func NewUpdaterWithDialogFilterSync(s *store.Store, dcID int, registry *mtproto.SessionRegistry, log *slog.Logger, peers *peerhash.Deriver, dialogFilterSync *DialogFilterSync, pushMetrics ...*store.NotificationMetrics) *Updater {
	return NewUpdaterWithDialogFilterSyncAndStickerCatalog(s, dcID, registry, log, peers, dialogFilterSync, nil, pushMetrics...)
}

// NewUpdaterWithDialogFilterSyncAndStickerCatalog shares folder recovery state
// with the RPC handlers and renders sticker media with the validated catalogue.
func NewUpdaterWithDialogFilterSyncAndStickerCatalog(s *store.Store, dcID int, registry *mtproto.SessionRegistry, log *slog.Logger, peers *peerhash.Deriver, dialogFilterSync *DialogFilterSync, stickerSets *StickerSetCatalog, pushMetrics ...*store.NotificationMetrics) *Updater {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if dialogFilterSync == nil {
		dialogFilterSync = NewDialogFilterSync()
	}
	var metrics *store.NotificationMetrics
	if len(pushMetrics) > 0 {
		metrics = pushMetrics[0]
	}
	return &Updater{
		h:                &handlers{store: s, dcID: dcID, log: log, peers: peers, dialogFilterSync: dialogFilterSync, stickerSets: stickerSets},
		registry:         registry,
		dialogFilterSync: dialogFilterSync,
		log:              log,
		pushMetrics:      metrics,
		recoverySlots:    make(chan struct{}, dialogFilterRecoveryConcurrent),
	}
}

const (
	dialogFilterRecoveryTick       = time.Second
	dialogFilterRecoveryBatch      = 64
	dialogFilterRecoveryConcurrent = 16
)

// StartDialogFilterRecovery runs the bounded best-effort invalidation sweeper.
// The returned stop function cancels it and waits for its loop to exit.
func (u *Updater) StartDialogFilterRecovery(ctx context.Context) func() {
	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(dialogFilterRecoveryTick)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case now := <-ticker.C:
				u.recoverDialogFilters(loopCtx, now)
			}
		}
	}()
	return func() {
		cancel()
		<-done
		u.recoveryWG.Wait()
	}
}

// MarkDialogFilters advances local recovery coverage after a committed
// cross-replica folder notification.
func (u *Updater) MarkDialogFilters(_ context.Context, ownerID int64) {
	u.dialogFilterSync.OwnerInvalidation(u.registry, ownerID)
}

// DeliverDialogPins sends a peer-free refresh to the owner's live sessions.
// The client reads the current list from messages.getPinnedDialogs; neither the
// notification payload nor this transient update carries private peer values.
func (u *Updater) DeliverDialogPins(ctx context.Context, ownerID int64) {
	if ownerID <= 0 || u.registry == nil {
		return
	}
	update := &tg.UpdatePinnedDialogs{}
	short := &tg.UpdateShort{Update: update, Date: int(time.Now().Unix())}
	pushes := make([]transientPush, 0)
	for _, conn := range u.registry.Conns(ownerID) {
		pushes = append(pushes, transientPush{
			owner: ownerID,
			conn:  conn,
			enc:   short,
			onError: func(err error) {
				u.log.Info("deliver dialog pins refresh", "user_id", ownerID, "err", err)
			},
		})
	}
	u.pushTransientFanout(ctx, pushes)
}

const stickerSetOrderLookupTimeout = time.Second

// DeliverStickerSets fans out account sticker-set changes to live sessions on
// this replica. A nil order sends updateStickerSets, omitting the session that
// made the RPC; otherwise it sends the kind's new order as
// updateStickerSetsOrder to all sessions, including the origin so it can
// reconcile after any older order push already in flight. If resolving an
// order fails, it sends updateStickerSets to every session to trigger refresh.
// The snapshotted binding is checked again under the conn's write lock.
func (u *Updater) DeliverStickerSets(ctx context.Context, ownerID, authKeyID, sessionID int64, order *store.StickerSetOrder) {
	if ownerID <= 0 || authKeyID == 0 || u.registry == nil {
		return
	}
	includeOrigin := order != nil
	refresh := &tg.UpdateStickerSets{}
	if order != nil {
		refresh.Masks = order.Kind == "mask"
		refresh.Emojis = order.Kind == "emojis"
		refresh.SetFlags()
	}
	var change tg.UpdateClass = refresh
	if order != nil {
		if u.h == nil || u.h.store == nil {
			u.log.Warn("resolve current sticker-set order", "user_id", ownerID, "kind", order.Kind, "reason", "store is unavailable")
			order = nil
		} else if catalog, err := u.h.stickerSetCatalog(); err != nil {
			u.log.Warn("load sticker-set catalogue for order update", "user_id", ownerID, "err", err)
			order = nil
		} else {
			lookupCtx, cancel := context.WithTimeout(ctx, stickerSetOrderLookupTimeout)
			currentOrder, err := u.h.store.InstalledStickerSetOrder(lookupCtx, ownerID, order.Kind, stickerSetCatalogKinds(catalog))
			cancel()
			if err != nil {
				u.log.Info("resolve current sticker-set order", "user_id", ownerID, "kind", order.Kind, "err", err)
				order = nil
			} else {
				order = &store.StickerSetOrder{Kind: order.Kind, IDs: currentOrder}
				orderUpdate := &tg.UpdateStickerSetsOrder{
					Masks:  order.Kind == "mask",
					Emojis: order.Kind == "emojis",
					Order:  order.IDs,
				}
				orderUpdate.SetFlags()
				change = orderUpdate
			}
		}
	}
	update := &tg.Updates{
		Updates: []tg.UpdateClass{change},
		Date:    int(time.Now().Unix()),
		Seq:     0,
	}
	pushes := make([]transientPush, 0)
	for _, conn := range u.registry.Conns(ownerID) {
		connAuthKeyID, connSessionID := conn.SessionIdentity()
		if order == nil && !includeOrigin && connAuthKeyID == authKeyID && connSessionID == sessionID {
			continue
		}
		pushes = append(pushes, transientPush{
			owner:   ownerID,
			conn:    conn,
			enc:     update,
			binding: &transientSessionBinding{authKeyID: connAuthKeyID, sessionID: connSessionID},
			onError: func(err error) {
				u.log.Info("deliver sticker-set refresh", "user_id", ownerID, "err", err)
			},
		})
	}
	u.pushTransientFanout(ctx, pushes)
}

// DialogFilterListenerReconnected advances the replica-wide recovery epoch.
func (u *Updater) DialogFilterListenerReconnected() {
	u.dialogFilterSync.ListenerReconnected()
}

func (u *Updater) recoverDialogFilters(ctx context.Context, now time.Time) {
	if u.registry == nil || u.dialogFilterSync == nil {
		return
	}
	_, epoch := u.dialogFilterSync.Snapshot()
	if epoch != u.recoveryScanEpoch {
		u.recoveryScanEpoch = epoch
		u.recoveryScanRemaining = u.registry.TotalConns()
	}
	if u.recoveryScanRemaining > 0 {
		limit := min(dialogFilterRecoveryBatch, u.recoveryScanRemaining)
		candidates := u.registry.DialogFilterRecoveryCandidates(limit)
		u.dialogFilterSync.enqueueRecoveryBatch(candidates)
		if len(candidates) < limit {
			u.recoveryScanRemaining = 0
		} else {
			u.recoveryScanRemaining -= len(candidates)
		}
	}
	candidates := u.dialogFilterSync.takeRecoveryCandidates(dialogFilterRecoveryBatch)
	for index, conn := range candidates {
		owner, session := conn.DialogFilterRecoveryBinding()
		if owner <= 0 {
			continue
		}
		select {
		case u.recoverySlots <- struct{}{}:
		default:
			u.dialogFilterSync.enqueueRecoveryBatch(candidates[index:])
			return
		}
		claimID, ok := conn.ClaimDialogFilterRecoveryAttempt(owner, session, epoch, now)
		if !ok {
			<-u.recoverySlots
			if conn.DialogFilterRecoveryAttemptPending(owner, session, epoch) {
				u.dialogFilterSync.enqueueRecovery(conn)
			}
			continue
		}
		if u.recoveryClaimHook != nil {
			u.recoveryClaimHook(conn)
		}
		u.recoveryWG.Add(1)
		go func(conn *mtproto.Conn, owner, session int64, claimID uint64) {
			defer func() {
				conn.FinishDialogFilterRecoveryAttempt(owner, session, claimID)
				_, currentEpoch := u.dialogFilterSync.Snapshot()
				if conn.DialogFilterRecoveryAttemptPending(owner, session, currentEpoch) {
					u.dialogFilterSync.enqueueRecovery(conn)
				}
				<-u.recoverySlots
				u.recoveryWG.Done()
			}()
			pushCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			env := &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateDialogFilters{}},
				Date:    int(time.Now().Unix()),
				Seq:     0,
			}
			if _, err := conn.PushDialogFilterRecovery(pushCtx, owner, session, claimID, env); err != nil {
				u.log.Info("dialog filter recovery push", "user_id", owner, "err", err)
			}
		}(conn, owner, session, claimID)
	}
}

// pushConn is the part of *mtproto.Conn the fan-out uses: its push watermark
// and the owner-checked write.
type pushConn interface {
	LastPushedPts() int
	PushTo(ctx context.Context, owner int64, enc bin.Encoder, pts int) (bool, error)
}

type orderedPushConn interface {
	PushToAtWatermark(ctx context.Context, owner int64, expectedPts int, enc bin.Encoder, pts int) (pushed, stale bool, err error)
}

type sessionBindingPushConn interface {
	PushToBinding(ctx context.Context, owner, authKeyID, sessionID int64, enc bin.Encoder, pts int) (bool, error)
}

type rpcUpdatePushConn interface {
	pushConn
	AuthKeyID() int64
	MarkRPCUpdate(owner, authKeyID int64, pts int) bool
}

type pendingRPCUpdateConn interface {
	PendingRPCUpdate(owner int64) (pts int, pending bool)
}

type pendingRPCReadyConn interface {
	PendingRPCUpdateReady(owner int64) bool
}

// Deliver pushes userID's not-yet-delivered events to each of its live conns,
// advancing each conn's last-pushed pts. It is best-effort: a push failure is
// logged and the client's next getDifference backfills.
func (u *Updater) Deliver(ctx context.Context, userID int64) {
	if key, ok := store.NotifySettingsUpdateFromContext(ctx); ok {
		u.DeliverNotifySettings(ctx, userID, key)
		return
	}
	if peer, ok := store.DialogUnreadMarkUpdateFromContext(ctx); ok {
		u.DeliverDialogUnreadMark(ctx, userID, peer)
		return
	}
	if peer, ok := store.CloudDraftUpdateFromContext(ctx); ok {
		u.DeliverCloudDraft(ctx, userID, peer)
		return
	}
	if channelID, pollID, ok := store.ChannelPollVoteUpdateFromContext(ctx); ok {
		u.DeliverChannelPollVote(ctx, channelID, pollID)
		return
	}
	if chatID, eventID, ok := store.ChatAdminUpdateFromContext(ctx); ok {
		u.DeliverChatAdmin(ctx, chatID, eventID)
		return
	}
	if chatID, ok := store.ChatRemovalUpdateFromContext(ctx); ok {
		u.DeliverChatRemoval(ctx, userID, chatID)
		return
	}
	if chatID, ok := store.ChatAboutUpdateFromContext(ctx); ok {
		u.DeliverChatAbout(ctx, userID, chatID)
		return
	}
	conns := u.registry.Conns(userID)
	if len(conns) > 0 {
		suppressed, _ := store.SuppressedUpdateFromContext(ctx)
		targets := make([]pushConn, len(conns))
		for i, c := range conns {
			targets[i] = c
		}
		acceptedAt, _ := store.NotificationAcceptedAt(ctx)
		u.deliverAtSuppressed(ctx, userID, targets, func(fromPts int) (updateBatch, error) {
			return u.h.buildUpdates(ctx, userID, fromPts, false)
		}, acceptedAt, suppressed)
	}
	if channelID, ok := store.ChannelMembershipUpdateFromContext(ctx); ok {
		u.deliverChannelMembership(ctx, userID, channelID)
	}
	if channelID, ok := store.ChannelRemovalUpdateFromContext(ctx); ok {
		u.deliverChannelRemoval(ctx, userID, channelID)
	}
}

// DeliverNotifySettings reloads the current owner-private value before pushing
// it to that owner's live sessions. The notification carries no setting data.
func (u *Updater) DeliverNotifySettings(ctx context.Context, ownerID int64, key store.NotifySettingsKey) {
	if ownerID <= 0 || u.registry == nil {
		return
	}
	conns := u.registry.Conns(ownerID)
	if len(conns) == 0 {
		return
	}
	value, found, err := u.h.store.GetNotifySettings(ctx, ownerID, key)
	if err != nil {
		if !errors.Is(err, store.ErrNotifySettingsPeerInvalid) {
			u.log.Error("deliver notification settings", "user_id", ownerID, "scope", key.Scope, "peer_type", key.PeerType, "peer_id", key.PeerID, "err", err)
		}
		return
	}
	if !found {
		return
	}
	update := &tg.UpdateNotifySettings{
		Peer: notifySettingsUpdatePeer(key),
	}
	updates := []tg.UpdateClass{update}
	if key.Scope == store.NotifySettingsScopePeer {
		scope, scopeErr := u.h.notifySettingsScopeForPeer(ctx, ownerID, key)
		if scopeErr != nil {
			u.log.Error("resolve notification settings scope", "user_id", ownerID, "peer_type", key.PeerType, "peer_id", key.PeerID, "err", scopeErr)
			return
		}
		inherited, _, readErr := u.h.store.GetNotifySettings(ctx, ownerID, store.NotifySettingsKey{Scope: scope})
		if readErr != nil {
			u.log.Error("read inherited notification settings", "user_id", ownerID, "scope", scope, "err", readErr)
			return
		}
		update.NotifySettings = *notifySettingsToTLWithMuteFallback(value, inherited.MuteUntil)
	} else {
		peers, readErr := u.h.store.NotifySettingsPeersInheritingMute(ctx, ownerID, key.Scope)
		if readErr != nil {
			u.log.Error("read inherited notification settings peers", "user_id", ownerID, "scope", key.Scope, "err", readErr)
			return
		}
		update.NotifySettings = *notifySettingsToTLWithDefaultMute(value)
		for _, peer := range peers {
			updates = append(updates, &tg.UpdateNotifySettings{
				Peer:           &tg.NotifyPeer{Peer: peerToTL(peer.PeerType, peer.PeerID)},
				NotifySettings: *notifySettingsToTLWithMuteFallback(peer.Value, value.MuteUntil),
			})
		}
	}
	batch := &tg.Updates{Updates: updates, Date: int(time.Now().Unix())}
	var pushes []transientPush
	for _, conn := range conns {
		pushes = append(pushes, transientPush{
			owner: ownerID,
			conn:  conn,
			enc:   batch,
			onError: func(err error) {
				u.log.Info("deliver notification settings push", "user_id", ownerID, "scope", key.Scope, "peer_type", key.PeerType, "peer_id", key.PeerID, "err", err)
			},
		})
	}
	u.pushTransientFanout(ctx, pushes)
}

// DeliverDialogUnreadMark reloads the current owner-visible mark before
// pushing it to the owner's live sessions. The notification carries no value,
// so coalesced or delayed deliveries cannot restore stale state.
func (u *Updater) DeliverDialogUnreadMark(ctx context.Context, ownerID int64, peer store.PeerDialogKey) {
	if ownerID <= 0 || u.registry == nil {
		return
	}
	change, found, err := u.h.store.DialogUnreadMarkStateForPeer(ctx, ownerID, peer)
	if err != nil {
		u.log.Error("deliver dialog unread mark state", "user_id", ownerID, "peer_type", peer.PeerType, "peer_id", peer.PeerID, "err", err)
		return
	}
	if !found {
		return
	}
	update := &tg.UpdateDialogUnreadMark{Peer: &tg.DialogPeer{Peer: peerToTL(peer.PeerType, peer.PeerID)}}
	update.SetUnread(change.Unread)
	short := &tg.UpdateShort{Update: update, Date: int(time.Now().Unix())}
	var pushes []transientPush
	for _, conn := range u.registry.Conns(ownerID) {
		pushes = append(pushes, transientPush{
			owner: ownerID,
			conn:  conn,
			enc:   short,
			onError: func(err error) {
				u.log.Info("deliver dialog unread mark push", "user_id", ownerID, "peer_type", peer.PeerType, "peer_id", peer.PeerID, "err", err)
			},
		})
	}
	u.pushTransientFanout(ctx, pushes)
}

// DeliverCloudDraft resolves and pushes the current owner-private value or
// clear marker. The notification carries only the peer key, and the store
// rechecks current access together with the draft read.
func (u *Updater) DeliverCloudDraft(ctx context.Context, ownerID int64, peer store.PeerDialogKey) {
	if ownerID <= 0 || u.registry == nil {
		return
	}
	change, found, err := u.h.store.CloudDraftStateForPeer(ctx, ownerID, peer)
	if err != nil {
		u.log.Error("deliver cloud draft state", "user_id", ownerID, "peer_type", peer.PeerType, "peer_id", peer.PeerID, "err", err)
		return
	}
	if !found {
		return
	}
	date := change.Draft.UpdatedAt
	if !change.HasDraft {
		date = change.ChangedAt
	}
	update := &tg.UpdateDraftMessage{
		Peer:  peerToTL(peer.PeerType, peer.PeerID),
		Draft: cloudDraftToTL(change.Draft, change.HasDraft, date),
	}
	short := &tg.UpdateShort{Update: update, Date: int(time.Now().Unix())}
	var pushes []transientPush
	for _, conn := range u.registry.Conns(ownerID) {
		pushes = append(pushes, transientPush{
			owner: ownerID,
			conn:  conn,
			enc:   short,
			onError: func(err error) {
				u.log.Info("deliver cloud draft push", "user_id", ownerID, "peer_type", peer.PeerType, "peer_id", peer.PeerID, "err", err)
			},
		})
	}
	u.pushTransientFanout(ctx, pushes)
}

// DeliverChannelPollVote fans one channel-scoped poll change out to locally
// connected members. Membership and each viewer's poll results are checked
// again immediately before a transient push; the channel event log and pts are
// untouched.
func (u *Updater) DeliverChannelPollVote(ctx context.Context, channelID, pollID int64) {
	members, _, err := u.h.store.ChannelDeliverySnapshot(ctx, channelID)
	if err != nil {
		u.log.Error("deliver channel poll vote snapshot", "channel_id", channelID, "poll_id", pollID, "err", err)
		return
	}

	now := time.Now()
	var pushes []transientPush
	pollLocalIDs := make(map[int64]int64)
	for _, member := range members {
		if member.Banned(now) {
			continue
		}
		conns := u.registry.Conns(member.UserID)
		if len(conns) == 0 {
			continue
		}
		poll, ref, err := u.h.store.PollForViewerByID(ctx, member.UserID, pollID)
		if err != nil {
			if !errors.Is(err, store.ErrMessageInvalid) && !errors.Is(err, store.ErrNotMember) {
				u.log.Error("deliver channel poll vote results", "channel_id", channelID, "user_id", member.UserID, "poll_id", pollID, "err", err)
			}
			continue
		}
		if ref.PeerType != store.PeerTypeChannel || ref.PeerID != channelID {
			continue
		}
		pollLocalIDs[member.UserID] = ref.LocalID
		update := &tg.UpdateShort{
			Update: &tg.UpdateMessagePoll{PollID: poll.ID, Results: pollResultsToTL(poll)},
			Date:   int(now.Unix()),
		}
		memberID := member.UserID
		for _, conn := range conns {
			pushes = append(pushes, transientPush{
				owner: memberID,
				conn:  conn,
				enc:   update,
				onError: func(err error) {
					u.log.Info("deliver channel poll vote push", "channel_id", channelID, "user_id", memberID, "poll_id", pollID, "err", err)
				},
			})
		}
	}
	if u.channelPollVoteBeforePushHook != nil {
		u.channelPollVoteBeforePushHook()
	}
	if len(pushes) == 0 {
		return
	}

	currentMembers, _, err := u.h.store.ChannelDeliverySnapshot(ctx, channelID)
	if err != nil {
		u.log.Error("recheck channel poll vote membership", "channel_id", channelID, "poll_id", pollID, "err", err)
		return
	}
	now = time.Now()
	active := make(map[int64]store.ChannelMember, len(currentMembers))
	for _, member := range currentMembers {
		if !member.Banned(now) {
			active[member.UserID] = member
		}
	}
	authorizedPushes := make([]transientPush, 0, len(pushes))
	for _, push := range pushes {
		if member, ok := active[push.owner]; ok && pollLocalIDs[push.owner] > member.AvailableMinID {
			authorizedPushes = append(authorizedPushes, push)
		}
	}
	u.pushTransientFanout(ctx, authorizedPushes)
}

// DeliverChatAdmin pushes one persisted chat-admin event to its currently
// pending recipients who remain members. Separate durable pull markers let a
// difference response recover missed pushes without suppressing other sessions.
func (u *Updater) DeliverChatAdmin(ctx context.Context, chatID, eventID int64) {
	events, err := u.h.store.ChatAdminEventsByIDs(ctx, []int64{eventID})
	if err != nil {
		u.log.Error("deliver chat admin event", "event_id", eventID, "err", err)
		return
	}
	if len(events) != 1 {
		u.log.Warn("deliver missing chat admin event", "event_id", eventID)
		return
	}
	event := events[0]
	if event.ChatID != chatID {
		u.log.Warn("deliver mismatched chat admin event", "event_id", eventID, "chat_id", chatID)
		return
	}
	recipients, err := u.h.store.ChatAdminEventRecipientsByEvent(ctx, eventID)
	if err != nil {
		u.log.Error("deliver chat admin recipients", "event_id", eventID, "chat_id", event.ChatID, "err", err)
		return
	}
	update := &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateChatParticipantAdmin{
			ChatID:  event.ChatID,
			UserID:  event.UserID,
			IsAdmin: event.IsAdmin,
			Version: event.Version,
		}},
		Date: int(time.Now().Unix()),
		Seq:  0,
	}
	var pushes []transientPush
	for _, owner := range recipients {
		for _, conn := range u.registry.Conns(owner) {
			pushes = append(pushes, transientPush{
				owner: owner,
				conn:  conn,
				enc:   update,
				onError: func(err error) {
					u.log.Info("deliver chat admin push", "event_id", eventID, "user_id", owner, "err", err)
				},
			})
		}
	}
	u.pushTransientFanout(ctx, pushes)
}

// DeliverChatRemoval pushes one persisted PTS-neutral chat removal to every
// live session for its owner. A successful push is recorded per authorization,
// but remains replayable until that client later requests updates.getState.
func (u *Updater) DeliverChatRemoval(ctx context.Context, ownerID, chatID int64) {
	if ownerID <= 0 || chatID <= 0 || u.registry == nil {
		return
	}
	event, found, err := u.h.store.ChatRemovalEventForOwnerChat(ctx, ownerID, chatID)
	if err != nil {
		u.log.Error("deliver chat removal event", "chat_id", chatID, "owner_id", ownerID, "err", err)
		return
	}
	if !found {
		u.log.Warn("deliver missing chat removal event", "chat_id", chatID, "owner_id", ownerID)
		return
	}
	chats, err := u.h.loadChats(ctx, map[int64]bool{event.ChatID: true}, ownerID)
	if err != nil {
		u.log.Error("deliver chat removal chat", "chat_id", event.ChatID, "owner_id", ownerID, "err", err)
		return
	}
	update := &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateChatParticipantDelete{
			ChatID:  event.ChatID,
			UserID:  ownerID,
			Version: event.Version,
		}},
		Chats: chats,
		Date:  int(time.Now().Unix()),
		Seq:   0,
	}
	var pushes []transientPush
	for _, conn := range u.registry.Conns(ownerID) {
		push := transientPush{
			owner: ownerID,
			conn:  conn,
			enc:   update,
			onError: func(err error) {
				u.log.Info("deliver chat removal push", "chat_id", event.ChatID, "owner_id", ownerID, "err", err)
			},
		}
		authKeyID := conn.AuthKeyID()
		push.onSuccess = func() {
			if err := u.h.store.MarkChatRemovalEventsDeliveredForAuthKey(ctx, ownerID, authKeyID, []int64{event.ChatID}); err != nil {
				u.log.Error("mark live chat removal delivered", "chat_id", event.ChatID, "owner_id", ownerID, "err", err)
			}
		}
		pushes = append(pushes, push)
	}
	u.pushTransientFanout(ctx, pushes)
}

// deliverChannelMembership pushes a newly invited user their own channel peer
// hash. Membership is re-read so a ban or removal committed before delivery
// suppresses the update.
func (u *Updater) deliverChannelMembership(ctx context.Context, userID, channelID int64) {
	u.deliverChannelView(ctx, userID, channelID, false)
}

// deliverChannelRemoval refreshes the removed user's channel peer. It re-reads
// membership at delivery so a user re-added in the meantime gets the member
// view instead of a forbidden one.
func (u *Updater) deliverChannelRemoval(ctx context.Context, userID, channelID int64) {
	u.deliverChannelView(ctx, userID, channelID, true)
}

func (u *Updater) deliverChannelView(ctx context.Context, userID, channelID int64, sendForbidden bool) {
	conns := u.registry.Conns(userID)
	if len(conns) == 0 {
		return
	}
	snapshots, err := u.h.store.ChannelsForViewer(ctx, []int64{channelID}, userID)
	if err != nil {
		u.log.Error("deliver channel membership snapshot", "channel_id", channelID, "user_id", userID, "err", err)
		return
	}
	if len(snapshots) == 0 {
		return
	}
	snapshot := snapshots[0]
	isMember := snapshot.HasMember && !snapshot.Member.Banned(time.Now())
	if !isMember && !sendForbidden {
		return
	}
	chat := u.h.channelToTL(snapshot.Channel, snapshot.Member, isMember, userID)
	if isMember {
		if _, ok := chat.(*tg.Channel); !ok {
			return
		}
	} else if _, ok := chat.(*tg.ChannelForbidden); !ok {
		return
	}
	env := &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: channelID}},
		Chats:   []tg.ChatClass{chat},
		Date:    int(time.Now().Unix()),
		Seq:     0,
	}
	pushes := make([]transientPush, 0, len(conns))
	for _, conn := range conns {
		pushes = append(pushes, transientPush{
			owner: userID,
			conn:  conn,
			enc:   env,
			onError: func(err error) {
				u.log.Info("deliver channel membership", "channel_id", channelID, "user_id", userID, "err", err)
			},
		})
	}
	u.pushTransientFanout(ctx, pushes)
}

// DeliverChatAbout pushes one basic-group cache refresh to the named member's
// live sessions. The member and chat metadata are re-read together so a removed
// member does not receive the update.
func (u *Updater) DeliverChatAbout(ctx context.Context, userID, chatID int64) {
	if userID <= 0 || u.registry == nil {
		return
	}
	conns := u.registry.Conns(userID)
	if len(conns) == 0 {
		return
	}
	snapshot, err := u.h.store.ChatListInfoForMemberSnapshot(ctx, userID, []int64{chatID})
	if err != nil {
		u.log.Error("deliver chat about snapshot", "chat_id", chatID, "user_id", userID, "err", err)
		return
	}
	member, found := snapshot.Member(chatID)
	if !found {
		return
	}
	wireChat, err := u.h.chatToTL(ctx, member.Chat, int(member.ParticipantCount), userID)
	if err != nil {
		u.log.Error("deliver chat about photo", "chat_id", chatID, "user_id", userID, "err", err)
		return
	}
	update := &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateChat{ChatID: chatID}},
		Chats:   []tg.ChatClass{wireChat},
		Date:    int(time.Now().Unix()),
		Seq:     0,
	}
	pushes := make([]transientPush, 0, len(conns))
	for _, conn := range conns {
		pushes = append(pushes, transientPush{
			owner: userID,
			conn:  conn,
			enc:   update,
			onError: func(err error) {
				u.log.Info("deliver chat about push", "chat_id", chatID, "user_id", userID, "err", err)
			},
		})
	}
	u.pushTransientFanout(ctx, pushes)
}

// maxDeliveryRounds caps the store round trips one notification may cost. Two
// windows cover the case that matters — a socket that just registered sits at
// watermark 0 while the account's other sockets sit at the head, and a backlog
// past maxDiffEvents puts them a batch apart — without letting watermarks
// spread across many batches turn into one window per socket, which is the
// amplification this path exists to avoid.
const maxDeliveryRounds = 2

const maxDeliveryRetries = 4

// deliver builds one batch from the lowest watermark among conns and gives each
// conn the suffix above its own, so the store work one notification costs does
// not multiply with the number of sockets a user holds. The window is
// contiguous from that lowest watermark, so every conn's events are inside it.
//
// Each conn is told the batch's own pts, and receives every update the batch
// holds above its watermark, so the advertised pts still never runs past an
// update the conn was not given — the invariant a push shares with a poll. A
// conn whose watermark sits below the window start is left alone rather than
// pushed a batch with a hole in front of it.
//
// A batch truncated at maxDiffEvents ends below the watermark of any conn that
// was already further ahead, so those take a second window. That one is
// anchored at the head, not at a conn: a window reaches the head only if it
// starts within maxDiffEvents of it and may not start past a conn it serves, so
// starting at head-maxDiffEvents brings every conn within one batch of the head
// — every socket a live push is for — up to date in one go. Past
// maxDeliveryRounds the fan-out stops, and a conn deeper than that is picked up
// by a later notification, whose window has advanced, or by its own
// getDifference — push is the optimisation, not the guarantee.
func (u *Updater) deliver(ctx context.Context, userID int64, conns []pushConn, build func(fromPts int) (updateBatch, error)) {
	u.deliverAt(ctx, userID, conns, build, time.Time{})
}

func (u *Updater) deliverAt(ctx context.Context, userID int64, conns []pushConn, build func(fromPts int) (updateBatch, error), acceptedAt time.Time) {
	u.deliverAtSuppressed(ctx, userID, conns, build, acceptedAt, store.SuppressedUpdate{})
}

func (u *Updater) deliverAtSuppressed(ctx context.Context, userID int64, conns []pushConn, build func(fromPts int) (updateBatch, error), acceptedAt time.Time, suppressed store.SuppressedUpdate) {
	var head int
	retries := 0
	for round := 0; round < maxDeliveryRounds && len(conns) > 0; {
		lo, hi := conns[0].LastPushedPts(), conns[0].LastPushedPts()
		for _, c := range conns[1:] {
			w := c.LastPushedPts()
			lo, hi = min(lo, w), max(hi, w)
		}
		from := lo
		if round > 0 {
			tail := head - maxDiffEvents
			from = max(lo, tail)
			if hi < tail {
				// Not even the furthest-along conn is within a batch of the
				// head, so no window can both reach the head and start below
				// one of these conns: they are all still catching up. Spend the
				// round on the one nearest the head rather than on a window
				// that would serve nobody.
				from = hi
			}
		}
		b, err := build(from)
		if err != nil {
			u.log.Error("deliver build updates", "user_id", userID, "err", err)
			return
		}
		head = b.head
		// Nothing pending for the furthest-behind conn means nothing pending
		// for any of them.
		if len(b.ups) == 0 && !b.more {
			return
		}

		results := make([]deliveryConnResult, len(conns))
		encoders := &deliveryEncoder{}
		var fanout sync.WaitGroup
		for i, c := range conns {
			fanout.Add(1)
			go func(i int, c pushConn) {
				defer fanout.Done()
				results[i] = u.deliverConn(ctx, userID, c, from, b, acceptedAt, suppressed, encoders)
			}(i, c)
		}
		fanout.Wait()

		var ahead []pushConn
		retry := false
		for _, result := range results {
			if result.retry {
				retry = true
			}
			if result.ahead {
				ahead = append(ahead, result.conn)
			}
		}
		if retry {
			retries++
			if retries > maxDeliveryRetries {
				u.log.Error("deliver retries exhausted", "user_id", userID, "retries", retries)
				return
			}
			continue
		}
		retries = 0
		conns = ahead
		round++
	}
}

type deliveryConnResult struct {
	conn  pushConn
	ahead bool
	retry bool
}

type deliveryEncoder struct {
	mu sync.Mutex
}

type synchronizedEncoder struct {
	mu  *sync.Mutex
	enc bin.Encoder
}

func (e synchronizedEncoder) Encode(b *bin.Buffer) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.enc.Encode(b)
}

func (e synchronizedEncoder) ForLayer(layer int64, known bool) bin.Encoder {
	return synchronizedEncoder{mu: e.mu, enc: layercompat.ForLayer(e.enc, layer, known)}
}

// LayerDependent reports whether the wrapped update changes across layers.
func (e synchronizedEncoder) LayerDependent() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return layercompat.DependsOnLayer(e.enc)
}

// Transient fan-out uses a fixed worker set so one callback cannot create a
// goroutine per socket or partner. The callback deadline is one socket write
// timeout; sockets still waiting in the bounded queue are left untouched.
const (
	transientFanoutWorkerCount    = 8
	transientFallbackWriteTimeout = 30 * time.Second
)

type transientPush struct {
	owner     int64
	conn      pushConn
	enc       bin.Encoder
	binding   *transientSessionBinding
	onSuccess func()
	onError   func(error)
}

type transientSessionBinding struct {
	authKeyID int64
	sessionID int64
}

type transientWriteTimeoutConn interface {
	WriteTimeout() time.Duration
}

func transientFanoutTimeout(pushes []transientPush) time.Duration {
	timeout := transientFallbackWriteTimeout
	found := false
	for _, push := range pushes {
		conn, ok := push.conn.(transientWriteTimeoutConn)
		if !ok {
			continue
		}
		writeTimeout := conn.WriteTimeout()
		if writeTimeout <= 0 {
			continue
		}
		if !found || writeTimeout < timeout {
			timeout = writeTimeout
			found = true
		}
	}
	return timeout
}

func (u *Updater) pushTransientFanout(ctx context.Context, pushes []transientPush) {
	if len(pushes) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, transientFanoutTimeout(pushes))
	defer cancel()

	jobs := make(chan transientPush)
	encoders := &deliveryEncoder{}
	workers := min(transientFanoutWorkerCount, len(pushes))
	var fanout sync.WaitGroup
	for range workers {
		fanout.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case push, ok := <-jobs:
					if !ok || ctx.Err() != nil {
						return
					}
					pushed, err := u.pushTransientEncoded(ctx, push.owner, push.conn, push.enc, encoders, push.binding)
					if err != nil {
						if push.onError != nil {
							push.onError(err)
						}
					} else if pushed && push.onSuccess != nil {
						push.onSuccess()
					}
				}
			}
		})
	}

producer:
	for _, push := range pushes {
		select {
		case <-ctx.Done():
			break producer
		case jobs <- push:
		}
	}
	close(jobs)
	fanout.Wait()
}

// deliverConn handles one socket in a delivery window. Sockets for one owner
// are independent write streams, so the caller runs these bounded by the
// registry's per-owner connection cap. The sender barrier and per-connection
// watermark still serialize the ordered work on each individual socket.
func (u *Updater) deliverConn(ctx context.Context, userID int64, conn pushConn, from int, b updateBatch, acceptedAt time.Time, suppressed store.SuppressedUpdate, encoders *deliveryEncoder) deliveryConnResult {
	result := deliveryConnResult{conn: conn}
	watermark := conn.LastPushedPts()
	if watermark < from {
		// This window starts past the conn: the batch is missing the events
		// between the two, so it is not this round's to serve.
		return result
	}
	if watermark >= b.state.Pts {
		result.ahead = b.more
		return result
	}
	ups := b.above(watermark)
	if pendingConn, ok := conn.(pendingRPCUpdateConn); ok {
		pendingPts, pending := pendingConn.PendingRPCUpdate(userID)
		if pending {
			pendingReady := true
			if readyConn, ok := conn.(pendingRPCReadyConn); ok {
				pendingReady = readyConn.PendingRPCUpdateReady(userID)
			}
			pendingRetry := false
			for pending {
				keyedPending := false
				if rpcConn, ok := conn.(rpcUpdatePushConn); ok && pendingPts > 0 && suppressed.AuthKeyID != 0 && suppressed.Pts == pendingPts && suppressed.Pts > watermark && rpcConn.AuthKeyID() == suppressed.AuthKeyID {
					// Let the keyed notification account the sender event after
					// its prefix has been delivered. A non-contiguous RPC result
					// deliberately keeps this barrier active.
					keyedPending = true
				}
				if keyedPending || !pendingReady || pendingPts == 0 || pendingPts > b.state.Pts {
					break
				}

				if rpcConn, ok := conn.(rpcUpdatePushConn); ok {
					if nextWatermark, accounted := accountPendingRPCUpdate(userID, rpcConn, b, watermark, pendingPts); accounted {
						watermark = nextWatermark
						ups = b.above(watermark)
						pendingPts, pending = pendingConn.PendingRPCUpdate(userID)
						if pending {
							if readyConn, ok := conn.(pendingRPCReadyConn); ok {
								pendingReady = readyConn.PendingRPCUpdateReady(userID)
							}
						}
						continue
					}
				}

				if pendingPts > watermark {
					target := sort.SearchInts(b.pts, pendingPts)
					if target < len(b.pts) && b.pts[target] == pendingPts {
						if isRPCResultUpdate(b.ups[target]) {
							if u.deliverBeforePendingRPC(ctx, userID, conn, b, watermark, target, acceptedAt, encoders) {
								pendingRetry = true
								break
							}
							if nextWatermark := conn.LastPushedPts(); nextWatermark > watermark {
								watermark = nextWatermark
								ups = b.above(watermark)
								pendingPts, pending = pendingConn.PendingRPCUpdate(userID)
								if pending {
									if readyConn, ok := conn.(pendingRPCReadyConn); ok {
										pendingReady = readyConn.PendingRPCUpdateReady(userID)
									}
								}
								continue
							}
						}
					}
				}
				break
			}
			if pendingRetry {
				result.retry = true
				return result
			}
			keyedPending := false
			if rpcConn, ok := conn.(rpcUpdatePushConn); ok && pending && pendingPts > 0 && suppressed.AuthKeyID != 0 && suppressed.Pts == pendingPts && suppressed.Pts > watermark && rpcConn.AuthKeyID() == suppressed.AuthKeyID {
				keyedPending = true
			}
			if pending && !keyedPending && (pendingPts == 0 || pendingPts <= b.state.Pts) {
				// Do not put this origin in the next delivery window while
				// its result barrier is active. Advancing past the skipped
				// event would create a pts gap on the wire.
				return result
			}
		}
	}
	if len(ups) == 0 {
		result.ahead = b.more && conn.LastPushedPts() < b.state.Pts
		return result
	}
	if rpcConn, ok := conn.(rpcUpdatePushConn); ok && suppressed.AuthKeyID != 0 && suppressed.Pts > watermark && rpcConn.AuthKeyID() == suppressed.AuthKeyID {
		start := sort.SearchInts(b.pts, watermark+1)
		target := sort.SearchInts(b.pts, suppressed.Pts)
		if target < len(b.pts) && b.pts[target] == suppressed.Pts && target >= start {
			if isRPCResultUpdate(b.ups[target]) {
				if u.deliverWithSuppression(ctx, userID, rpcConn, b, watermark, start, target, suppressed, acceptedAt, encoders) {
					result.retry = true
					return result
				}
				result.ahead = b.more && rpcConn.LastPushedPts() < b.state.Pts
				return result
			}
		}
	}
	// Addressed to userID: this snapshot was taken before the batch was
	// built, and the conn's auth key can rebind to another user in between.
	// A push dropped for that reason costs nothing — the user's next poll
	// backfills it.
	//
	// users covers the whole batch, so a conn taking a suffix gets a
	// superset of the users it needs, which a client ignores.
	pushed, stale, err := u.pushOrdered(ctx, conn, userID, watermark, wrapUpdates(ups, b.users, b.chats, b.state), b.state.Pts, encoders)
	if stale {
		result.retry = true
		return result
	}
	u.recordPushOutcome(acceptedAt, pushed, err)
	if err != nil {
		u.log.Info("deliver push", "user_id", userID, "err", err)
	}
	return result
}

// accountPendingRPCUpdate releases a known sender-result barrier when generic
// delivery has reached the event's immediate prefix. The RPC result already
// delivered that event to this conn, so accounting it advances the watermark
// without writing a duplicate update; the caller then pushes the remaining
// suffix. A barrier farther ahead still needs its prefix pushed first.
func accountPendingRPCUpdate(owner int64, conn rpcUpdatePushConn, b updateBatch, watermark, pendingPts int) (int, bool) {
	if pendingPts <= 0 {
		return watermark, false
	}
	if pendingPts <= watermark {
		if !conn.MarkRPCUpdate(owner, conn.AuthKeyID(), pendingPts) {
			return watermark, false
		}
		return conn.LastPushedPts(), true
	}
	if pendingPts != watermark+1 {
		return watermark, false
	}
	target := sort.SearchInts(b.pts, pendingPts)
	start := sort.SearchInts(b.pts, watermark+1)
	if target >= len(b.pts) || b.pts[target] != pendingPts || target < start {
		return watermark, false
	}
	if !isRPCResultUpdate(b.ups[target]) {
		return watermark, false
	}
	if !conn.MarkRPCUpdate(owner, conn.AuthKeyID(), pendingPts) {
		return watermark, false
	}
	return conn.LastPushedPts(), true
}

func isRPCResultUpdate(up tg.UpdateClass) bool {
	switch up.(type) {
	case *tg.UpdateNewMessage, *tg.UpdateEditMessage:
		return true
	default:
		return false
	}
}

func (u *Updater) pushOrdered(ctx context.Context, conn pushConn, owner int64, expectedPts int, enc bin.Encoder, pts int, encoders *deliveryEncoder) (pushed, stale bool, err error) {
	if _, ok := conn.(*mtproto.Conn); ok && encoders != nil {
		enc = synchronizedEncoder{mu: &encoders.mu, enc: enc}
	}
	if guarded, ok := conn.(orderedPushConn); ok {
		pushed, stale, err = guarded.PushToAtWatermark(ctx, owner, expectedPts, enc, pts)
	} else {
		pushed, err = conn.PushTo(ctx, owner, enc, pts)
	}
	u.handlePushFailure(ctx, owner, conn, err)
	return pushed, stale, err
}

func (u *Updater) handlePushFailure(ctx context.Context, owner int64, conn pushConn, err error) {
	if err == nil || mtproto.IsPushEncodeError(err) || mtproto.IsPushNotAttempted(err) || u.registry == nil {
		return
	}
	c, ok := conn.(*mtproto.Conn)
	if !ok {
		return
	}
	// Remove before closing so a queued notification cannot take another
	// write-deadline hold while the serve goroutine is unwinding the socket.
	last, change := u.registry.RemoveWithStatus(owner, c)
	if closeErr := c.CloseAfterPushFailure(); closeErr != nil {
		u.log.Info("close failed push connection", "user_id", owner, "err", closeErr)
	}
	if last {
		u.registry.NotifyStatusChangeWithContext(ctx, change, store.NotificationContext)
	}
}

func (u *Updater) pushTransientEncoded(ctx context.Context, owner int64, conn pushConn, enc bin.Encoder, encoders *deliveryEncoder, binding *transientSessionBinding) (bool, error) {
	if _, ok := conn.(*mtproto.Conn); ok && encoders != nil {
		enc = synchronizedEncoder{mu: &encoders.mu, enc: enc}
	}
	var pushed bool
	var err error
	if binding != nil {
		guarded, ok := conn.(sessionBindingPushConn)
		if !ok {
			return false, errors.New("transient connection does not support binding-checked pushes")
		}
		pushed, err = guarded.PushToBinding(ctx, owner, binding.authKeyID, binding.sessionID, enc, 0)
	} else {
		pushed, err = conn.PushTo(ctx, owner, enc, 0)
	}
	u.handlePushFailure(ctx, owner, conn, err)
	return pushed, err
}

func (u *Updater) deliverBeforePendingRPC(ctx context.Context, userID int64, conn pushConn, b updateBatch, watermark, target int, acceptedAt time.Time, encoders *deliveryEncoder) bool {
	start := sort.SearchInts(b.pts, watermark+1)
	if target <= start {
		return false
	}
	prefixPts := b.pts[target-1]
	pushed, stale, err := u.pushOrdered(ctx, conn, userID, watermark, wrapUpdates(b.ups[start:target], b.users, b.chats, b.state), prefixPts, encoders)
	if stale {
		return true
	}
	u.recordPushOutcome(acceptedAt, pushed, err)
	if err != nil {
		u.log.Info("deliver push before pending RPC update", "user_id", userID, "err", err)
	}
	return false
}

func (u *Updater) deliverWithSuppression(ctx context.Context, userID int64, conn rpcUpdatePushConn, b updateBatch, watermark, start, target int, suppressed store.SuppressedUpdate, acceptedAt time.Time, encoders *deliveryEncoder) bool {
	if target > start {
		prefixPts := b.pts[target-1]
		pushed, stale, err := u.pushOrdered(ctx, conn, userID, watermark, wrapUpdates(b.ups[start:target], b.users, b.chats, b.state), prefixPts, encoders)
		if stale {
			return true
		}
		u.recordPushOutcome(acceptedAt, pushed, err)
		if err != nil {
			u.log.Info("deliver push before RPC update", "user_id", userID, "err", err)
			return true
		}
		if !pushed {
			return false
		}
	}
	if !conn.MarkRPCUpdate(userID, suppressed.AuthKeyID, suppressed.Pts) {
		return false
	}
	suffixStart := target + 1
	suffixEnd := len(b.ups)
	if pendingConn, ok := conn.(pendingRPCUpdateConn); ok {
		if nextPts, pending := pendingConn.PendingRPCUpdate(userID); pending && nextPts > suppressed.Pts {
			nextTarget := sort.SearchInts(b.pts, nextPts)
			if nextTarget < suffixEnd && nextTarget >= suffixStart {
				suffixEnd = nextTarget
			}
		}
	}
	if suffixStart >= suffixEnd {
		return false
	}
	pushed, stale, err := u.pushOrdered(ctx, conn, userID, suppressed.Pts, wrapUpdates(b.ups[suffixStart:suffixEnd], b.users, b.chats, b.state), b.pts[suffixEnd-1], encoders)
	if stale {
		return true
	}
	u.recordPushOutcome(acceptedAt, pushed, err)
	if err != nil {
		u.log.Info("deliver push after RPC update", "user_id", userID, "err", err)
	}
	return false
}

func (u *Updater) recordPushOutcome(acceptedAt time.Time, pushed bool, err error) {
	if (u.pushMetrics == nil && u.pushRecorder == nil) || acceptedAt.IsZero() {
		return
	}
	var outcome store.PushOutcome
	switch {
	case err != nil && mtproto.IsPushEncodeError(err):
		outcome = store.PushOutcomeEncodeFailure
	case err != nil:
		outcome = store.PushOutcomeWriteFailure
	case !pushed:
		outcome = store.PushOutcomeOwnerMismatch
	default:
		outcome = store.PushOutcomeSuccess
	}
	var failed bool
	if u.pushRecorder != nil {
		failed = store.InvokeRecorder(func() error { return u.pushRecorder(outcome, acceptedAt) })
	} else {
		failed = store.InvokeRecorder(func() error {
			return u.pushMetrics.RecordPushOutcomeResult(outcome, acceptedAt)
		})
	}
	if failed {
		store.ReportRecorderFailure(u.log, u.pushMetrics, store.RecorderFailurePushOutcome)
	}
}

// DeliverTyping pushes a transient typing update to the authorized peer's live
// conns. It is never persisted and never appears in getDifference.
func (u *Updater) DeliverTyping(ctx context.Context, peerID, fromID int64) {
	event, ok := store.TypingEventFromContext(ctx)
	if !ok {
		event = store.TypingEvent{PeerType: store.PeerTypeUser, PeerID: peerID}
	}
	if event.PeerID != peerID {
		u.log.Warn("typing event peer mismatch", "peer_id", peerID, "event_peer_id", event.PeerID)
		return
	}
	action, err := decodeTypingAction(event.Action)
	if err != nil {
		u.log.Warn("decode typing action", "peer_type", event.PeerType, "peer_id", peerID, "err", err)
		return
	}
	switch event.PeerType {
	case store.PeerTypeUser:
		update := &tg.UpdateUserTyping{UserID: fromID, Action: action}
		u.pushTypingFromLiveUser(ctx, []int64{peerID}, fromID, update)
	case store.PeerTypeChat:
		participants, err := u.h.store.Participants(ctx, peerID)
		if err != nil {
			u.log.Error("load typing chat members", "chat_id", peerID, "err", err)
			return
		}
		members := make([]int64, 0, len(participants))
		senderIsMember := false
		for _, participant := range participants {
			if participant.UserID == fromID {
				senderIsMember = true
				continue
			}
			members = append(members, participant.UserID)
		}
		if !senderIsMember {
			return
		}
		update := &tg.UpdateChatUserTyping{
			ChatID: peerID,
			FromID: &tg.PeerUser{UserID: fromID},
			Action: action,
		}
		u.pushTypingFromLiveUser(ctx, members, fromID, update)
	case store.PeerTypeChannel:
		channel, found, err := u.h.store.ChannelByID(ctx, peerID)
		if err != nil {
			u.log.Error("load typing channel", "channel_id", peerID, "err", err)
			return
		}
		if !found {
			return
		}
		participants, _, err := u.h.store.ChannelDeliverySnapshot(ctx, peerID)
		if err != nil {
			u.log.Error("load typing channel members", "channel_id", peerID, "err", err)
			return
		}
		now := time.Now()
		members := make([]int64, 0, len(participants))
		senderIsMember := false
		for _, participant := range participants {
			if participant.Banned(now) {
				continue
			}
			if participant.UserID == fromID {
				if !channel.Megagroup && participant.Role < channelRoleAdmin {
					return
				}
				senderIsMember = true
				continue
			}
			members = append(members, participant.UserID)
		}
		if !senderIsMember {
			return
		}
		update := &tg.UpdateChannelUserTyping{
			ChannelID: peerID,
			FromID:    &tg.PeerUser{UserID: fromID},
			Action:    action,
		}
		u.pushTypingToUsers(ctx, members, fromID, update)
	default:
		u.log.Warn("unsupported typing peer type", "peer_type", event.PeerType, "peer_id", peerID)
	}
}

func decodeTypingAction(encoded []byte) (tg.SendMessageActionClass, error) {
	if len(encoded) == 0 {
		return &tg.SendMessageTypingAction{}, nil
	}
	var buf bin.Buffer
	buf.ResetTo(encoded)
	action, err := tg.DecodeSendMessageAction(&buf)
	if err != nil {
		return nil, err
	}
	if buf.Len() != 0 {
		return nil, errors.New("trailing bytes after typing action")
	}
	return action, nil
}

// Direct and basic-chat events lack the live membership snapshot used by channels.
func (u *Updater) pushTypingFromLiveUser(ctx context.Context, candidates []int64, fromID int64, update tg.UpdateClass) {
	recipients, err := u.h.store.LiveDeliveryRecipients(ctx, fromID, candidates)
	if err != nil {
		u.log.Error("load typing recipients", "from_id", fromID, "err", err)
		return
	}
	u.pushTypingToUsers(ctx, recipients, fromID, update)
}

func (u *Updater) pushTypingToUsers(ctx context.Context, userIDs []int64, fromID int64, update tg.UpdateClass) {
	if u.registry == nil {
		return
	}
	short := &tg.UpdateShort{Update: update, Date: int(time.Now().Unix())}
	pushes := make([]transientPush, 0, len(userIDs))
	for _, userID := range userIDs {
		for _, conn := range u.registry.Conns(userID) {
			pushes = append(pushes, transientPush{
				owner: userID,
				conn:  conn,
				enc:   short,
				onError: func(err error) {
					u.log.Info("deliver typing", "user_id", userID, "from_id", fromID, "err", err)
				},
			})
		}
	}
	u.pushTransientFanout(ctx, pushes)
}

// DeliverChannelPost pushes a newly-committed channel post to every non-banned
// member that holds a live connection on this replica. It is the channelPost
// callback for StartListener (part 2 of MAIN-96 / MAIN-114).
//
// The registry supplies locally connected candidates; the database still
// checks membership and reads the events, once for all of them, in one snapshot.
// The per-connection channel-pts watermark does not exist on Conn. The window is
// anchored one step below that ceiling, or where a batch notification says its
// posts start (or at JoinPts if that is higher), so the triggering events are
// included when they belong to the snapshot.
//
// Writes publish after their own commit, so notifications can arrive out of
// commit order. While this replica remembers where it delivered a channel to,
// the next window starts there: it carries whatever committed in between, and a
// late notification cannot send an older pts after a newer one. A window never
// reaches further back than maxDiffEvents, so each subscriber gets one push and
// all of them share one fan-out. A duplicate UpdateNewChannelMessage is safe
// (the client dedups on pts); a missed one is backfilled by the next
// getChannelDifference.
func (u *Updater) DeliverChannelPost(ctx context.Context, channelID int64) {
	userIDs := u.registry.LiveUserIDs()
	u.deliverChannelPost(ctx, channelID, userIDs, func(userID int64) []pushConn {
		raw := u.registry.Conns(userID)
		if len(raw) == 0 {
			return nil
		}
		cs := make([]pushConn, len(raw))
		for i, c := range raw {
			cs[i] = c
		}
		return cs
	})
}

func (u *Updater) deliverChannelPost(ctx context.Context, channelID int64, userIDs []int64, connsFor func(int64) []pushConn) {
	// Read once for every recipient: the window's events, posts and reactions.
	now := time.Now()
	read, err := u.h.store.ReadChannelUpdates(ctx, channelID, userIDs, now,
		func(_ []store.ChannelMember, pts int) (int, int) {
			floor := pts - 1
			if afterPts, ok := store.ChannelPostBatchFromContext(ctx); ok {
				floor = min(floor, afterPts)
			}
			if last, ok := u.channelPushedPts(channelID); ok {
				// The newest event is repeated when nothing is new.
				floor = min(last, pts-1)
			}
			// Anything older than one window the client pulls over the pts gap.
			return max(floor, pts-maxDiffEvents), maxDiffEvents + 1
		})
	if err != nil {
		u.log.Error("deliver channel post snapshot", "channel_id", channelID, "err", err)
		return
	}
	members, currentPts := read.Members, read.Pts
	if len(members) == 0 {
		return
	}
	broadcast, err := u.h.channelIsBroadcast(ctx, channelID)
	if err != nil {
		u.log.Error("load channel kind for post delivery", "channel_id", channelID, "err", err)
		return
	}
	if u.channelPostSnapshotHook != nil {
		u.channelPostSnapshotHook()
	}
	availableMinIDs := make(map[int64]int64, len(members))
	for _, member := range members {
		availableMinIDs[member.UserID] = member.AvailableMinID
	}

	u.deliverChannel(ctx, members, now, connsFor,
		func(memberID int64, fromPts int) (channelBatch, error) {
			return u.h.buildChannelUpdates(ctx, channelID, memberID, read.Log.After(fromPts), maxDiffEvents, currentPts, broadcast, availableMinIDs[memberID])
		},
	)
	u.rememberChannelPushed(channelID, currentPts)
}

// deliverChannel is the testable core of DeliverChannelPost. For each
// non-banned member that has live conns it calls build once (with the member's
// JoinPts as the floor hint) and pushes the resulting updates to each conn.
//
// The callback runs on one bounded listener worker; all pushes for this channel
// event are inline. The number of members with live conns on this replica is
// typically small (the replica serves a fraction of all members), and the
// scheduler keeps a blocked channel key from stalling unrelated notifications.
func (u *Updater) deliverChannel(
	ctx context.Context,
	members []store.ChannelMember,
	now time.Time,
	connsFor func(userID int64) []pushConn,
	build func(memberID int64, fromPts int) (channelBatch, error),
) {
	var pushes []transientPush
	for _, m := range members {
		if m.Banned(now) {
			continue
		}
		conns := connsFor(m.UserID)
		if len(conns) == 0 {
			continue
		}
		b, err := build(m.UserID, m.JoinPts)
		if err != nil {
			u.log.Error("deliver channel build", "user_id", m.UserID, "err", err)
			continue
		}
		if len(b.ups) == 0 {
			continue
		}
		env := &tg.Updates{
			Updates: b.ups,
			Users:   b.users,
			Chats:   b.chats,
			Date:    int(now.Unix()),
			Seq:     0,
		}
		memberID := m.UserID
		for _, c := range conns {
			// Pass pts=0: this is a channel update; the conn's lastPushedPts
			// tracks the per-account stream and must not be corrupted by a
			// channel pts value.
			pushes = append(pushes, transientPush{
				owner: memberID,
				conn:  c,
				enc:   env,
				onError: func(err error) {
					u.log.Info("deliver channel push", "user_id", memberID, "err", err)
				},
			})
		}
	}
	u.pushTransientFanout(ctx, pushes)
}

// DeliverEncryption pushes a secret chat's new state to userID's live conns as
// updateEncryption. It is the encryption callback for StartListener.
//
// It carries no pts and is never persisted, exactly like DeliverTyping: key
// exchange spends no pts, so there is nothing for getDifference to replay. That
// makes this the one delivery path where a missed push is a real loss rather
// than a deferred one — until the qts stream lands (MAIN-140), a client that was
// offline for the push learns the new state only by acting on the chat. The
// alternative, spending pts on a secret chat, would put encrypted-chat state
// into the per-account event log the issue explicitly holds unchanged.
//
// The row is read only after a live conn is found, so a replica where neither
// party is connected pays one registry lookup and no query.
func (u *Updater) DeliverEncryption(ctx context.Context, userID, chatID int64) {
	conns := u.registry.Conns(userID)
	if len(conns) == 0 {
		return
	}
	chat, err := u.h.store.SecretChatByID(ctx, int32(chatID)) //nolint:gosec // chat_id is int32 on the wire
	if err != nil {
		u.log.Error("deliver encryption load", "user_id", userID, "chat_id", chatID, "err", err)
		return
	}
	if !chat.Visible(userID) {
		// A payload naming a non-party, or the participant of a withheld
		// request, is either corrupt or forged. Dropping it is what keeps one
		// NOTIFY line from disclosing g_a to someone who must not see it.
		u.log.Warn("deliver encryption to non-party", "user_id", userID, "chat_id", chatID)
		return
	}
	short := &tg.UpdateShort{
		Update: &tg.UpdateEncryption{
			Chat: u.h.encryptedChatFor(chat, userID),
			Date: int(time.Now().Unix()),
		},
		Date: int(time.Now().Unix()),
	}
	pushes := make([]transientPush, 0, len(conns))
	for _, c := range conns {
		pushes = append(pushes, transientPush{
			owner: userID,
			conn:  c,
			enc:   short,
			onError: func(err error) {
				u.log.Info("deliver encryption", "user_id", userID, "err", err)
			},
		})
	}
	u.pushTransientFanout(ctx, pushes)
}

// DeliverStatus pushes updateUserStatus to every dialog partner of userID whose
// live connections exist on this replica. It is the status callback for StartListener.
//
// The changed user's own connections are never pushed to — clients update their
// own display via the account.updateStatus response, not a push.
//
// The notification's online bit is only a hint: a queued callback may run after
// another status write, so the current user row determines the pushed status.
func (u *Updater) DeliverStatus(ctx context.Context, userID int64, _ bool) {
	reconcile := store.StatusReconcileFromContext(ctx)
	reconcileViewerIDs := store.StatusReconcileViewerIDsFromContext(ctx)
	reconcileViewerSet := make(map[int64]struct{}, len(reconcileViewerIDs))
	for _, viewerID := range reconcileViewerIDs {
		if viewerID > 0 && viewerID != userID {
			reconcileViewerSet[viewerID] = struct{}{}
		}
	}
	if reconcile && len(reconcileViewerSet) == 0 {
		return
	}
	partners, err := u.h.store.DialogPartners(ctx, userID)
	if err != nil {
		if !isStatusListenerStopCancellation(ctx, err) {
			u.log.Error("deliver status partners", "user_id", userID, "err", err)
		}
		return
	}
	if len(partners) == 0 {
		return
	}
	partnerConns := make(map[int64][]*mtproto.Conn, len(partners))
	viewerIDs := make([]int64, 0, len(partners))
	for _, partnerID := range partners {
		if partnerID == userID {
			continue
		}
		if _, targeted := reconcileViewerSet[partnerID]; reconcile && !targeted {
			continue
		}
		conns := u.registry.Conns(partnerID)
		if len(conns) == 0 {
			continue
		}
		partnerConns[partnerID] = conns
		viewerIDs = append(viewerIDs, partnerID)
	}
	user, ok, err := u.h.store.UserByID(ctx, userID)
	if err != nil {
		if !isStatusListenerStopCancellation(ctx, err) {
			u.log.Error("deliver status user", "user_id", userID, "err", err)
		}
		return
	}
	if !ok {
		u.log.Warn("deliver status user not found", "user_id", userID)
		return
	}
	if len(viewerIDs) == 0 {
		return
	}
	viewerIDs, err = u.h.store.LiveDeliveryRecipients(ctx, userID, viewerIDs)
	if err != nil {
		if !isStatusListenerStopCancellation(ctx, err) {
			u.log.Error("deliver status recipients", "user_id", userID, "err", err)
		}
		return
	}
	if len(viewerIDs) == 0 {
		return
	}
	visibility, err := u.h.store.EvaluateLastSeenPrivacy(ctx, user, viewerIDs)
	if err != nil {
		if !isStatusListenerStopCancellation(ctx, err) {
			u.log.Error("deliver status privacy", "user_id", userID, "err", err)
		}
		return
	}

	var pushes []transientPush
	for _, partnerID := range viewerIDs {
		if !reconcile && visibility[partnerID].Level != store.LastSeenAccessExact {
			continue
		}
		status := userStatusToTL(user, false, visibility[partnerID])
		conns := partnerConns[partnerID]
		short := &tg.UpdateShort{
			Update: &tg.UpdateUserStatus{UserID: userID, Status: status},
			Date:   int(time.Now().Unix()),
		}
		for _, c := range conns {
			partner := partnerID
			pushes = append(pushes, transientPush{
				owner: partner,
				conn:  c,
				enc:   short,
				onError: func(err error) {
					u.log.Info("deliver status push", "partner_id", partner, "err", err)
				},
			})
		}
	}
	u.pushTransientFanout(ctx, pushes)
}

func isStatusListenerStopCancellation(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) && errors.Is(context.Cause(ctx), store.ErrListenerStopped)
}

// DeliverEncryptedMsg pushes updateNewEncryptedMessage to the recipient's live
// connections. It is the encryptedMsg callback for StartListener.
//
// The event row is fetched after finding a live conn, so a replica where the
// recipient is offline pays one registry lookup and no query.
func (u *Updater) DeliverEncryptedMsg(ctx context.Context, recipientID int64, qts int) {
	conns := u.registry.Conns(recipientID)
	if len(conns) == 0 {
		return
	}
	event, err := u.h.store.GetEncryptedEvent(ctx, recipientID, qts)
	if err != nil {
		u.log.Error("deliver encrypted msg load", "recipient_id", recipientID, "qts", qts, "err", err)
		return
	}
	update := &tg.UpdateShort{
		Update: &tg.UpdateNewEncryptedMessage{
			Message: encryptedMessage(event),
			Qts:     qts,
		},
		Date: int(event.Date.Unix()),
	}
	pushes := make([]transientPush, 0, len(conns))
	for _, c := range conns {
		pushes = append(pushes, transientPush{
			owner: recipientID,
			conn:  c,
			enc:   update,
			onError: func(err error) {
				u.log.Info("deliver encrypted msg push", "recipient_id", recipientID, "err", err)
			},
		})
	}
	u.pushTransientFanout(ctx, pushes)
}

// Evict closes the connections of userID that still hold authKeyID, which the
// revoking replica has just unbound from auth_keys. It is the cross-replica half
// of revocation: without it a socket that sends no further frame keeps its
// cached key, and keeps receiving message bodies, until the read timeout.
//
// It is deliberately narrow. Nothing stored is touched, the registry is left to
// the serve goroutine's own cleanup, and a key id matching no live conn is
// ignored: closing every conn of the user instead would turn one forged NOTIFY
// line into a whole-account disconnect.
func (u *Updater) Evict(_ context.Context, userID, authKeyID int64) {
	// Noted before the scan: a socket still being registered for this key of
	// this user is refused, since the scan cannot see it until it is in the bucket.
	u.registry.NoteEviction(userID, authKeyID)
	for _, c := range u.registry.Conns(userID) {
		if c.AuthKeyID() != authKeyID {
			continue
		}
		// Closing the transport unblocks that conn's Recv; the serve goroutine
		// deregisters and disowns it on the way out. Errors are informational:
		// the socket is going away either way.
		if err := c.Close(); err != nil {
			u.log.Info("evict close", "user_id", userID, "err", err)
		}
	}
}

// DeliverReactions pushes updateMessageReactions to userID's live conns for
// the single message identified by (ownerID, localID). It is the reactions
// callback for StartListener.
//
// Reactions carry no pts and are never persisted in the event log, exactly like
// typing and status: they are transient pushes. A client that missed the push
// sees the current reaction state on the next getHistory (via messageReactions
// on the message object), so a missed push is not a loss.
func (u *Updater) DeliverReactions(ctx context.Context, ownerID, localID, userID int64) {
	conns := u.registry.Conns(userID)
	if len(conns) == 0 {
		return
	}

	// Load the message for the peer reference.
	msgs, err := u.h.store.MessagesByOwnerLocalIDs(ctx, ownerID, []int64{localID})
	if err != nil {
		u.log.Error("deliver reactions message", "user_id", userID, "local_id", localID, "err", err)
		return
	}
	msg, ok := msgs[localID]
	// A copy its owner soft-deleted is gone from every read surface they have,
	// so pushing a reaction on it would name a message they cannot open. The
	// reaction row outlives the delete and is deliberately left in place; only
	// this owner's push is dropped, and the other parties still get theirs.
	if !ok || msg.Deleted {
		return
	}

	// Load current reactions for this message copy.
	reactions, err := u.h.store.ReactionsByOwnerLocal(ctx, ownerID, localID)
	if err != nil {
		u.log.Error("deliver reactions load", "user_id", userID, "local_id", localID, "err", err)
		return
	}

	update := &tg.UpdateShort{
		Update: &tg.UpdateMessageReactions{
			Peer:      peerToTL(msg.PeerType, msg.PeerID),
			MsgID:     int(msg.LocalID),
			Reactions: reactionsToTL(reactions, ownerID, msg.PeerType == store.PeerTypeChat),
		},
		Date: int(time.Now().Unix()),
	}
	pushes := make([]transientPush, 0, len(conns))
	for _, c := range conns {
		pushes = append(pushes, transientPush{
			owner: userID,
			conn:  c,
			enc:   update,
			onError: func(err error) {
				u.log.Info("deliver reactions push", "user_id", userID, "err", err)
			},
		})
	}
	u.pushTransientFanout(ctx, pushes)
}

// wrapUpdates envelopes hydrated updates into a tg.Updates for a live push.
func wrapUpdates(ups []tg.UpdateClass, users []tg.UserClass, chats []tg.ChatClass, state store.State) *tg.Updates {
	return &tg.Updates{
		Updates: ups,
		Users:   users,
		Chats:   chats,
		Date:    state.Date,
		Seq:     state.Seq,
	}
}

// DeliverPinned pushes updatePinnedMessages to every member of peerID that
// holds a live connection on this replica. It is the pinned callback for
// StartListener.
//
// The peerID can be a chat id or a channel id. Members are resolved from the
// store, and a tg.UpdatePinnedMessages is pushed to each member with live
// connections. The update carries no pts (transient push, same model as
// reactions).
//
// The pinned state is reloaded from the store rather than trusted from the
// payload. For chats, one statement resolves the committed pin and every
// member's copy together, so a concurrent repin cannot split one fanout.
func (u *Updater) DeliverPinned(ctx context.Context, peerType store.PeerType, peerID int64, _ int32) {
	var members []int64
	var peer tg.PeerClass
	var pinned bool
	messageIDs := make(map[int64]int)

	switch peerType {
	case store.PeerTypeChat:
		snapshot, err := u.h.store.ChatPinSnapshot(ctx, peerID)
		if err != nil {
			u.log.Error("deliver pinned chat snapshot", "peer_id", peerID, "err", err)
			return
		}
		members = make([]int64, len(snapshot.Recipients))
		pinned = snapshot.Pinned
		for i, recipient := range snapshot.Recipients {
			members[i] = recipient.UserID
			if recipient.HasCopy {
				messageIDs[recipient.UserID] = int(recipient.LocalID)
			}
		}
		peer = &tg.PeerChat{ChatID: peerID}
		if u.pinSnapshotHook != nil {
			u.pinSnapshotHook()
		}

	case store.PeerTypeChannel:
		chMembers, err := u.h.store.ChannelMembers(ctx, peerID)
		if err != nil {
			u.log.Error("deliver pinned channel lookup", "peer_id", peerID, "err", err)
			return
		}
		members = make([]int64, len(chMembers))
		for i, m := range chMembers {
			members[i] = m.UserID
		}
		peer = &tg.PeerChannel{ChannelID: peerID}

		// Reload authoritative pinned state to avoid stale payload.
		if id, err := u.h.store.ChannelPinnedMessage(ctx, peerID); err != nil {
			u.log.Error("deliver pinned channel reload", "peer_id", peerID, "err", err)
			return
		} else if id != nil {
			pinned = true
			for _, memberID := range members {
				messageIDs[memberID] = int(*id)
			}
		}

	default:
		u.log.Warn("deliver pinned unknown peer type", "peer_type", peerType)
		return
	}

	u.deliverPinnedToUsers(ctx, peer, members, pinned, messageIDs)
}

// deliverPinnedToUsers pushes the pinned update to each member with live conns.
// A pinned chat may have no live copy for a member if that member deleted it.
func (u *Updater) deliverPinnedToUsers(ctx context.Context, peer tg.PeerClass, members []int64, pinned bool, messageIDs map[int64]int) {
	var pushes []transientPush
	for _, memberID := range members {
		conns := u.registry.Conns(memberID)
		if len(conns) == 0 {
			continue
		}
		var messages []int
		if messageID, ok := messageIDs[memberID]; ok {
			messages = []int{messageID}
		}
		update := &tg.UpdateShort{
			Update: &tg.UpdatePinnedMessages{
				Pinned:   pinned,
				Peer:     peer,
				Messages: messages,
			},
			Date: int(time.Now().Unix()),
		}
		for _, c := range conns {
			member := memberID
			pushes = append(pushes, transientPush{
				owner: member,
				conn:  c,
				enc:   update,
				onError: func(err error) {
					u.log.Info("deliver pinned push", "user_id", member, "err", err)
				},
			})
		}
	}
	u.pushTransientFanout(ctx, pushes)
}
