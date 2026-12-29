package mtproto

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/clock"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/mtproto"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/transport"

	"github.com/teagramhq/teagram-server/internal/layercompat"
)

const maxDeclaredLayerEncodeAttempts = 2

var errDeclaredLayerChangedDuringEncode = errors.New("declared layer kept changing during response encoding")

// pushEncodeError marks an encoder failure so delivery telemetry can
// distinguish it from a failure after encoding. It carries no additional
// message, preserving the existing error text and unwrap chain.
type pushEncodeError struct {
	err error
}

func (e *pushEncodeError) Error() string { return e.err.Error() }

func (e *pushEncodeError) Unwrap() error { return e.err }

// MarkPushEncodeError marks an error returned while encoding a server push.
// It is useful to in-process delivery adapters that need the same fixed failure
// classification as Conn.PushTo.
func MarkPushEncodeError(err error) error {
	if err == nil {
		return nil
	}
	return &pushEncodeError{err: err}
}

// IsPushEncodeError reports whether err originated while encoding a server
// push. Other PushTo errors are write failures for delivery telemetry.
func IsPushEncodeError(err error) bool {
	var target *pushEncodeError
	return errors.As(err, &target)
}

type pushNotAttemptedError struct {
	err error
}

func (e *pushNotAttemptedError) Error() string { return e.err.Error() }

func (e *pushNotAttemptedError) Unwrap() error { return e.err }

// IsPushNotAttempted reports that a push was canceled after waiting for the
// connection's write serialization and before its transport was attempted.
// The connection remains usable because no transport failure occurred.
func IsPushNotAttempted(err error) bool {
	var target *pushNotAttemptedError
	return errors.As(err, &target)
}

type classifiedSendError struct {
	classification error
	err            error
}

func (e *classifiedSendError) Error() string { return e.err.Error() }

func (e *classifiedSendError) Unwrap() []error { return []error{e.classification, e.err} }

func classifySendError(classification, err error) error {
	return &classifiedSendError{classification: classification, err: err}
}

// Conn is a single served MTProto connection: the transport plus the crypto and
// message-ID state needed to encrypt and send responses on the active session.
type Conn struct {
	transport    transport.Conn
	shutdown     *serverShutdown
	peerCancels  *peerCancelBudget
	cipher       crypto.Cipher
	msgID        mtproto.MessageIDSource
	clock        clock.Clock
	writeTimeout time.Duration
	log          *slog.Logger
	connectionID string
	openedAt     time.Time
	listenerPath ListenerPath
	// signUpClosed records that the listener refuses every auth.signUp. Set
	// before the peer reader starts.
	signUpClosed         bool
	registry             atomic.Pointer[SessionRegistry]
	accountActivityTouch atomic.Pointer[accountActivityTouchState]
	// declaredLayer and declaredLayerSet store the most recent invokeWithLayer
	// value. Updates are serialized with socket writes by writeMu; metrics may
	// sample these atomics while the serving goroutine handles a request.
	declaredLayer    atomic.Int64
	declaredLayerSet atomic.Bool

	// pushDeliveryMu forms a barrier between update delivery and state snapshots.
	// Pushes take its read lock before writeMu; updates.getState holds its write
	// lock from before the snapshot through the reply and watermark update.
	pushDeliveryMu sync.RWMutex
	// writeMu serializes socket writes and guards the mutable session state
	// (authKey, sessionID, owner) it reads, so a server-initiated push from the
	// delivery goroutine cannot interleave with a reply write on the serve
	// goroutine, nor write an update for a user this conn has stopped belonging
	// to. Never acquire pushDeliveryMu while holding writeMu.
	writeMu   sync.Mutex
	authKey   crypto.AuthKey
	sessionID int64
	// sessionCreated is published atomically and keeps server pushes behind the
	// new_session_created write for the current admitted frame. Writers still
	// hold writeMu while replacing it.
	sessionCreated atomic.Pointer[sessionCreatedBarrier]
	// Pushes queued behind a session notice keep their order through the write,
	// even if the serve loop has already moved on to the next frame.
	sessionPushTail atomic.Pointer[sessionPushWaiter]
	// owner is the user this conn's auth key is currently bound to, 0 for none.
	// Delivery addresses every push to an owner, so a push built for the user
	// who held the key a moment ago is dropped instead of written.
	owner int64
	// recoveryBinding is an immutable owner/session pair for listener callbacks.
	// It avoids taking writeMu, which may be held while a slow socket write runs.
	recoveryBinding atomic.Pointer[recoveryBinding]

	// authenticatedReadDeadline is the rolling inactivity deadline before a
	// ping_delay_disconnect request arms deferred closure. Only the serving
	// goroutine reads and writes it.
	authenticatedReadDeadline time.Time
	// pingDelayDisconnectDeadline is the absolute deadline armed by the latest
	// ping_delay_disconnect. Ordinary traffic does not move it; only another
	// ping_delay_disconnect renews it.
	pingDelayDisconnectDeadline time.Time
	// systemLangCodeHint is captured from initConnection and read by that same
	// serve goroutine for help.getConfig. It is bounded and connection-local.
	systemLangCodeHint string
	// authorizationMetadata is captured from initConnection and read by the same
	// serve goroutine for login handlers and the throttled session touch.
	authorizationMetadata AuthorizationMetadata
	// authorizationBindingRecorded is set by a committed binding handler and
	// reset before each frame is dispatched. It gates the post-dispatch key read.
	authorizationBindingRecorded bool
	// bindResultMsgID is the latest answered bind whose stored result has no
	// owner yet. Owned by the serve loop.
	bindResultMsgID int64
	// bindAdmission applies the limits a frame on the permanent key it resolved
	// to must meet before a later container entry dispatches. The frame sets it
	// before dispatch, because the connection's cap and pending-login hold live
	// in that frame's scope.
	bindAdmission func(context.Context, AuthKeyResolution) error
	// authorizationMetadataSet distinguishes absent initConnection data from an
	// explicit empty device description on an already-bound key.
	authorizationMetadataSet bool
	// authorizationMetadataOwner is the first bound user observed by this
	// connection. Once the key is seen unbound or under another user, its cached
	// metadata and peer IP can no longer refresh the auth-key row.
	authorizationMetadataOwner        int64
	authorizationMetadataOwnerSet     bool
	authorizationMetadataOwnerChanged bool

	// unimplemented bounds what this connection may spend on methods this
	// server does not implement, and thins the line they produce. Touched only
	// by the same serve goroutine as created, which is the only one that
	// dispatches this connection's frames.
	unimplemented unimplementedBudget
	// langpack counts calls to the catalog-backed Langpack RPC surface. It is
	// separate from unimplemented so alternating the two cannot spend one
	// shared allowance twice or allow one surface to starve the other.
	langpack langpackBudget

	// lastPushedPts is the highest owner pts delivered to this conn by a push or
	// accounted for by its send RPC result, so a notification never re-delivers
	// events. Delivery writes it and the bounded admin sampler reads it; atomic
	// access keeps the registry hand-off safe.
	lastPushedPts atomic.Int64

	// pendingRPCUpdate holds sender-result barriers from commit through keyed
	// notification accounting. A zero pts is a barrier before the store commit
	// returns; a known pts remains unready until the RPC result reaches the
	// connection. The slice is ordered by request, so back-to-back sends cannot
	// replace an unresolved earlier result.
	// It is guarded by writeMu with the socket state so a generic notification
	// cannot pass the result write between its check and push.
	pendingRPCOwner   int64
	pendingRPCAuthKey int64
	pendingRPCPts     []int
	pendingRPCIDs     []uint64
	pendingRPCReady   []bool
	nextPendingRPCID  uint64
	// pendingRPCOverflow holds sender-result barriers that arrive after the
	// regular queue reaches its cap. The slice is bounded separately because a
	// burst can have several concurrent cap-refused attempts; each entry keeps
	// its own reservation so an aborted attempt cannot release another one.
	pendingRPCOverflow          []pendingRPCOverflowEntry
	pendingRPCOverflowSaturated bool
	// pushState closes push admission at retirement and counts existing calls,
	// including ones waiting for pushDeliveryMu or writeMu. The channel closes
	// when those calls finish, so ownership is not revoked underneath a queued write.
	pushState   atomic.Uint64
	pushDrained chan struct{}
	// transportClosed lets retirement skip staggering after a push closes it.
	transportClosed atomic.Bool

	// authKeyID is the permanent authorization id for readers that must not take
	// writeMu. Eviction runs on the single LISTEN goroutine and matches conns by key id,
	// so reading it under writeMu would let one blackholed socket — a push
	// parked in the write timeout — stall every user's delivery.
	authKeyID       atomic.Int64
	cipherAuthKeyID atomic.Int64
	temporaryKey    atomic.Bool
	// temporaryExpiresAt is the Unix-nanosecond instant the bound temporary
	// key stops answering, 0 for no deadline. Pushes check it on every write,
	// since an idle socket has no frame to refuse with -404.
	temporaryExpiresAt atomic.Int64
	ackBinding         atomic.Pointer[readAheadAckBinding]

	// pendingLogin is set when auth.signIn stages a user for the password
	// challenge. It belongs to this connection rather than the shared auth-key
	// store, so the serve loop can apply connection-local limits to the socket
	// that received SESSION_PASSWORD_NEEDED.
	pendingLogin atomic.Bool
	// pendingLoginAt and pendingLoginRemaining are written with the marker and
	// read by the serving goroutine after rpcHandle returns. The timestamp
	// identifies the generation; the local duration comes from PostgreSQL's
	// clock and avoids comparing replica wall clocks.
	pendingLoginAt             atomic.Int64
	pendingLoginLeaseRemaining atomic.Int64
	closeSource                atomic.Uint32
	peerLost                   atomic.Bool
	activeRPCMu                sync.Mutex
	activeRPCs                 map[*activePeerRPC]struct{}
	// activeWriteDeadline and writeDeadlineGeneration are guarded by activeRPCMu
	// so the peer reader can distinguish an expired local write from peer loss.
	activeWriteDeadline     time.Time
	writeDeadlineGeneration uint64
	onFrameAdmitted         func(hold *frameHold)
	frameHold               *frameHold // the latest admitted frame's; guarded by writeMu
	// answerSignal wakes the peer reader after a request is answered.
	answerSignal    chan struct{}
	frameReceivedAt time.Time
	concurrentRPCs  concurrentRPCSet

	// dialogFilterRecovery is connection-local coverage state for content-free
	// folder invalidations. Its immutable snapshots are replaced with CAS so a
	// listener callback never waits behind a socket write.
	dialogFilterRecovery      atomic.Pointer[dialogFilterRecovery]
	dialogFilterRecoveryClaim atomic.Uint64
	// rpcOutcomes is a 64-entry dependency ring guarded by rpcOutcomeMu. A
	// session change clears the ring.
	rpcOutcomeMu   sync.RWMutex
	rpcOutcomes    [64]rpcOutcome
	rpcOutcomeNext int
	rpcOutcomeSize int
	// lastUserRemovedResultAt is when the last byte was written of the answer to
	// the request that took the key's user away: a self-revocation or a staged
	// password login. Other RPC results cannot move this boundary.
	lastUserRemovedResultAt atomic.Int64
	// serveReplyAt is when the last byte was written of the latest answer the serve
	// loop gave. A frame received before it waited behind the request it answers.
	serveReplyAt atomic.Int64

	// pendingAcks holds the client content messages still owed an
	// acknowledgement, with their RPC constructor for failure diagnostics, and
	// ackTimer the flush armed for them. Both are guarded by writeMu, which every
	// response write already holds when it answers one.
	pendingAcks []queuedAck
	ackTimer    *time.Timer
	// acksStopped is set once the connection stops serving, so a flush that
	// fires afterwards writes nothing.
	acksStopped atomic.Bool
	// ackFailed reports a msgs_ack write that failed and the RPC constructors
	// whose messages were awaiting acknowledgement; nil reports nothing.
	ackFailed func(error, []uint32)
	// rpcReplay answers retransmitted requests without running them again.
	// It is guarded by writeMu and, unlike rpcOutcomes, survives owner changes.
	rpcReplay rpcReplayCache
	// rpcOwners is guarded by writeMu and never reset.
	rpcOwners rpcOwnerLedger
	// Each replay rejection line has its own sampler, so a flood of one cannot
	// hide another.
	otherAuthorizationLog logSampler
	otherUserResultLog    logSampler
	forgottenRequestLog   logSampler
	duplicateRequestLog   logSampler
}

func (c *Conn) setDeclaredLayer(layer int) {
	if c == nil {
		return
	}
	// Constructor-family changes take effect at the same boundary as writes.
	// A response encoded before this lock either finishes before the declaration
	// or observes the new layer and is encoded again before it is sent.
	c.writeMu.Lock()
	c.declaredLayer.Store(int64(layer))
	c.declaredLayerSet.Store(true)
	c.writeMu.Unlock()
	if registry := c.registry.Load(); registry != nil {
		registry.updateDeclaredLayer(c)
	}
}

// DeclaredLayer reports the layer most recently declared on this connection.
// Its boolean is false until invokeWithLayer has been received.
func (c *Conn) DeclaredLayer() (int64, bool) {
	if c == nil {
		return 0, false
	}
	if !c.declaredLayerSet.Load() {
		return 0, false
	}
	return c.declaredLayer.Load(), true
}

// declaredLayerMatches reports whether a layer snapshot is still current.
// Callers that make a write decision must hold writeMu, which serializes this
// check with both layer declarations and the resulting socket write.
func (c *Conn) declaredLayerMatches(layer int64, known bool) bool {
	if c.declaredLayerSet.Load() != known {
		return false
	}
	return !known || c.declaredLayer.Load() == layer
}

// withDeclaredLayerWrite keeps the layer snapshot current through the write
// decision. The callback runs under writeMu and must not acquire it again.
func (c *Conn) withDeclaredLayerWrite(layer int64, known bool, write func()) (retry bool) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if !c.declaredLayerMatches(layer, known) {
		return true
	}
	write()
	return false
}

type dialogFilterRecovery struct {
	owner           int64
	session         int64
	generation      uint64
	covered         uint64
	initialized     bool
	firstDifference bool
	pushEligible    bool
	cycle           bool
	attempts        int
	nextAttempt     time.Time
	inFlight        bool
	claimID         uint64
}

type recoveryBinding struct {
	Owner     int64
	AuthKeyID int64
	Session   int64
}

// sessionCreatedBarrier covers the new_session_created decision and any
// pending layer declaration in the frame.
type sessionCreatedBarrier struct {
	done      chan struct{}
	completed atomic.Bool
	err       error
	layerOnly chan struct{}
}

var (
	errSessionCreatedBarrierUnavailable = errors.New("session-created barrier unavailable")
	errSessionCreatedBarrierReplaced    = errors.New("session-created barrier replaced before completion")
)

func (b *sessionCreatedBarrier) complete(err error) {
	if !b.completed.CompareAndSwap(false, true) {
		return
	}
	b.err = err
	close(b.done)
}

func (b *sessionCreatedBarrier) wait(ctx context.Context) error {
	select {
	case <-b.done:
		return b.err
	default:
	}
	select {
	case <-b.done:
		return b.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Only the serve loop advances the barrier. Several entries can precede
// the declaration, including entries inside nested containers.
func (b *sessionCreatedBarrier) allowIndependentPushes() {
	select {
	case <-b.layerOnly:
	default:
		close(b.layerOnly)
	}
}

func (b *sessionCreatedBarrier) waitForPush(ctx context.Context, enc bin.Encoder) error {
	if b.completed.Load() {
		return b.wait(ctx)
	}
	select {
	case <-b.done:
		return b.err
	case <-b.layerOnly:
		if layercompat.DependsOnLayer(enc) {
			return b.wait(ctx)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type rpcOutcome struct {
	msgID   int64
	session int64
	success bool
}

// RPCUpdateReservation identifies the sender-result barrier registered by one
// request attempt. A deduplicated retry receives a valid reservation without
// owning a queue entry, so its failure cannot clear the original attempt. An
// overflow reservation owns one entry in the bounded origin-suppression hold
// established at reservation time; it does not consume another queue entry.
type RPCUpdateReservation struct {
	owner    int64
	authKey  int64
	id       uint64
	owned    bool
	overflow bool
}

type pendingRPCOverflowEntry struct {
	id    uint64
	pts   int
	ready bool
}

// maxPendingRPCUpdates bounds the regular unresolved sender-result queue. Once
// the bound is reached, BeginRPCUpdate records the attempt in the separately
// bounded overflow hold. The persisted event remains recoverable through
// getDifference instead of growing this connection-local queue without limit.
const maxPendingRPCUpdates = 64

// maxPendingRPCOverflowUpdates keeps the fallback bookkeeping bounded even if
// callers keep starting sends while the regular barrier queue is full. Once
// this cap is reached, a conservative saturated hold remains until rebind;
// getDifference still recovers the durable events.
const maxPendingRPCOverflowUpdates = maxPendingRPCUpdates

// LastPushedPts returns the highest contiguous owner pts already pushed to this
// connection or accounted for by a successful RPC result.
func (c *Conn) LastPushedPts() int {
	return int(c.lastPushedPts.Load())
}

// BeginPushDeliveryBarrier prevents pushes from being written until the
// returned release function is called. Updates.getState uses it before reading
// state and releases it only after replying and publishing the state watermark.
func (c *Conn) BeginPushDeliveryBarrier() func() {
	c.pushDeliveryMu.Lock()
	return c.pushDeliveryMu.Unlock
}

// AuthKeyID returns the id of the auth key this connection last set, 0 before
// the first encrypted frame. Safe to call from another goroutine, and lock-free
// on purpose: it is read while matching an eviction against live conns.
func (c *Conn) AuthKeyID() int64 {
	return c.authKeyID.Load()
}

// CipherAuthKeyID returns the key id currently used to encrypt this
// connection's frames. A temporary key can differ from its permanent
// authorization id.
func (c *Conn) CipherAuthKeyID() int64 {
	return c.cipherAuthKeyID.Load()
}

// SessionIdentity returns a consistent lock-free snapshot of the connection's
// current auth key and MTProto session. Listener callbacks use it to omit the
// originating session from a transient cross-replica push.
func (c *Conn) SessionIdentity() (authKeyID, sessionID int64) {
	if binding := c.recoveryBinding.Load(); binding != nil {
		return binding.AuthKeyID, binding.Session
	}
	return 0, 0
}

// WriteTimeout returns the deadline applied to each transport write. Delivery
// fan-out uses it to bound one transient callback without multiplying the
// deadline by the number of sockets it addresses.
func (c *Conn) WriteTimeout() time.Duration {
	return c.writeTimeout
}

// MarkRPCUpdate accounts for the message update identified in the send RPC
// result for this auth key. If that reply is lost, getDifference still replays
// the event because only this connection's push watermark advances. The owner,
// key check and watermark advance share writeMu with pushes and rebinds.
func (c *Conn) MarkRPCUpdate(owner, authKeyID int64, pts int) bool {
	if authKeyID == 0 || pts <= 0 {
		return false
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.markRPCUpdateLocked(owner, authKeyID, pts)
}

// BeginRPCUpdate blocks generic delivery to the originating connection while
// a sender result is being prepared. Pass pts=0 before the store commit and
// set it with SetRPCUpdatePts as soon as the commit returns.
func (c *Conn) BeginRPCUpdate(owner, authKeyID int64, pts int) bool {
	_, ok := c.BeginRPCUpdateAttempt(owner, authKeyID, pts)
	return ok
}

// BeginRPCUpdateAttempt blocks generic delivery to the originating connection
// while one sender result is being prepared and returns ownership for that
// request attempt. A known pts retry deduplicates against the existing barrier;
// it does not own that barrier. Pass pts=0 before the store commit and set it
// with SetRPCUpdatePtsAttempt as soon as the commit returns.
func (c *Conn) BeginRPCUpdateAttempt(owner, authKeyID int64, pts int) (RPCUpdateReservation, bool) {
	if owner <= 0 || authKeyID == 0 || pts < 0 {
		return RPCUpdateReservation{}, false
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.owner != owner || c.authKeyID.Load() != authKeyID {
		return RPCUpdateReservation{}, false
	}
	if pts > 0 {
		if i := slices.Index(c.pendingRPCPts, pts); i >= 0 {
			return RPCUpdateReservation{
				owner:   owner,
				authKey: authKeyID,
				id:      c.pendingRPCIDs[i],
			}, true
		}
		for _, entry := range c.pendingRPCOverflow {
			if entry.pts == pts {
				return RPCUpdateReservation{
					owner:    owner,
					authKey:  authKeyID,
					id:       entry.id,
					overflow: true,
				}, true
			}
		}
	}
	if len(c.pendingRPCOverflow) > 0 || c.pendingRPCOverflowSaturated {
		if c.pendingRPCOverflowSaturated {
			return RPCUpdateReservation{owner: owner, authKey: authKeyID, overflow: true}, false
		}
		if len(c.pendingRPCOverflow) >= maxPendingRPCOverflowUpdates {
			c.pendingRPCOverflowSaturated = true
			return RPCUpdateReservation{owner: owner, authKey: authKeyID, overflow: true}, false
		}
		c.nextPendingRPCID++
		if c.nextPendingRPCID == 0 {
			c.nextPendingRPCID = 1
		}
		c.pendingRPCOverflow = append(c.pendingRPCOverflow, pendingRPCOverflowEntry{id: c.nextPendingRPCID})
		return RPCUpdateReservation{owner: owner, authKey: authKeyID, id: c.nextPendingRPCID, owned: true, overflow: true}, false
	}
	if len(c.pendingRPCPts) >= maxPendingRPCUpdates {
		c.nextPendingRPCID++
		if c.nextPendingRPCID == 0 {
			c.nextPendingRPCID = 1
		}
		c.pendingRPCOverflow = append(c.pendingRPCOverflow, pendingRPCOverflowEntry{id: c.nextPendingRPCID})
		return RPCUpdateReservation{owner: owner, authKey: authKeyID, id: c.nextPendingRPCID, owned: true, overflow: true}, false
	}
	c.nextPendingRPCID++
	if c.nextPendingRPCID == 0 {
		c.nextPendingRPCID = 1
	}
	c.pendingRPCOwner = owner
	c.pendingRPCAuthKey = authKeyID
	c.pendingRPCPts = append(c.pendingRPCPts, pts)
	c.pendingRPCIDs = append(c.pendingRPCIDs, c.nextPendingRPCID)
	c.pendingRPCReady = append(c.pendingRPCReady, false)
	return RPCUpdateReservation{
		owner:   owner,
		authKey: authKeyID,
		id:      c.nextPendingRPCID,
		owned:   true,
	}, true
}

// SetRPCUpdatePts records the committed sender event's pts on an in-flight
// result barrier. It is separate from BeginRPCUpdate because the pts is
// allocated by the store transaction.
func (c *Conn) SetRPCUpdatePts(owner, authKeyID int64, pts int) bool {
	if owner <= 0 || authKeyID == 0 || pts <= 0 {
		return false
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.pendingRPCOwner != owner || c.pendingRPCAuthKey != authKeyID || c.owner != owner || c.authKeyID.Load() != authKeyID {
		return false
	}
	for i := range slices.Backward(c.pendingRPCPts) {
		if c.pendingRPCPts[i] == 0 {
			c.pendingRPCPts[i] = pts
			return true
		}
	}
	return false
}

// SetRPCUpdatePtsAttempt records the committed sender event's pts on the
// barrier owned by one request attempt. An overflow reservation keeps its own
// pts so the result write and keyed delivery can release only that hold.
func (c *Conn) SetRPCUpdatePtsAttempt(reservation RPCUpdateReservation, pts int) bool {
	if pts <= 0 {
		return false
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.owner != reservation.owner || c.authKeyID.Load() != reservation.authKey {
		return false
	}
	if reservation.overflow {
		if reservation.id == 0 {
			return c.pendingRPCOverflowSaturated
		}
		for i := range c.pendingRPCOverflow {
			if c.pendingRPCOverflow[i].id != reservation.id {
				continue
			}
			if !reservation.owned {
				return c.pendingRPCOverflow[i].pts == pts
			}
			if c.pendingRPCOverflow[i].pts == 0 {
				c.pendingRPCOverflow[i].pts = pts
				return true
			}
			return c.pendingRPCOverflow[i].pts == pts
		}
		return false
	}
	if !reservation.owned {
		return false
	}
	if c.pendingRPCOwner != reservation.owner || c.pendingRPCAuthKey != reservation.authKey {
		return false
	}
	for i, id := range c.pendingRPCIDs {
		if id != reservation.id {
			continue
		}
		if c.pendingRPCPts[i] == 0 {
			c.pendingRPCPts[i] = pts
			return true
		}
		return c.pendingRPCPts[i] == pts
	}
	return false
}

// ClearRPCUpdate releases a result barrier after the result write or an
// aborted post-commit path. A failed result can then use a generic nudge to
// recover the event for every live sender session.
func (c *Conn) ClearRPCUpdate(owner, authKeyID int64) bool {
	if owner <= 0 || authKeyID == 0 {
		return false
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.clearRPCUpdateLocked(owner, authKeyID)
}

// ClearRPCUpdateAttempt releases only the barrier registered by the given
// request attempt. Deduplicated attempts own nothing. A committed overflow
// attempt is cleared here when its result write fails, allowing the generic
// notification to deliver the durable event instead.
func (c *Conn) ClearRPCUpdateAttempt(reservation RPCUpdateReservation) bool {
	if reservation.overflow {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		if reservation.id == 0 || !reservation.owned || c.owner != reservation.owner || c.authKeyID.Load() != reservation.authKey {
			return false
		}
		for i, entry := range c.pendingRPCOverflow {
			if entry.id != reservation.id {
				continue
			}
			c.removePendingRPCOverflowAtLocked(i)
			return true
		}
		return false
	}
	if !reservation.owned {
		return false
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.pendingRPCOwner != reservation.owner || c.pendingRPCAuthKey != reservation.authKey || c.owner != reservation.owner || c.authKeyID.Load() != reservation.authKey {
		return false
	}
	for i, id := range c.pendingRPCIDs {
		if id == reservation.id {
			c.removePendingRPCAtLocked(i)
			return true
		}
	}
	return false
}

func (c *Conn) clearRPCUpdateLocked(owner, authKeyID int64) bool {
	if c.pendingRPCOwner != owner || c.pendingRPCAuthKey != authKeyID || len(c.pendingRPCPts) == 0 {
		return false
	}
	c.removePendingRPCAtLocked(len(c.pendingRPCPts) - 1)
	return true
}

func (c *Conn) removePendingRPCAtLocked(index int) {
	copy(c.pendingRPCPts[index:], c.pendingRPCPts[index+1:])
	copy(c.pendingRPCIDs[index:], c.pendingRPCIDs[index+1:])
	copy(c.pendingRPCReady[index:], c.pendingRPCReady[index+1:])
	c.pendingRPCPts = c.pendingRPCPts[:len(c.pendingRPCPts)-1]
	c.pendingRPCIDs = c.pendingRPCIDs[:len(c.pendingRPCIDs)-1]
	c.pendingRPCReady = c.pendingRPCReady[:len(c.pendingRPCReady)-1]
	if len(c.pendingRPCPts) == 0 {
		c.pendingRPCOwner = 0
		c.pendingRPCAuthKey = 0
		c.pendingRPCIDs = nil
		c.pendingRPCReady = nil
	}
}

func (c *Conn) removePendingRPCOverflowAtLocked(index int) {
	copy(c.pendingRPCOverflow[index:], c.pendingRPCOverflow[index+1:])
	c.pendingRPCOverflow = c.pendingRPCOverflow[:len(c.pendingRPCOverflow)-1]
}

// PendingRPCUpdate reports the sender-result barrier for owner. A true result
// with pts=0 means the send is committed-or-in-flight but its event pts is not
// known yet, so generic delivery must wait rather than risk crossing it.
func (c *Conn) PendingRPCUpdate(owner int64) (pts int, pending bool) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.pendingRPCOwner == owner && len(c.pendingRPCPts) > 0 {
		return c.pendingRPCPts[0], true
	}
	if c.owner == owner {
		if len(c.pendingRPCOverflow) > 0 {
			return c.pendingRPCOverflow[0].pts, true
		}
		if c.pendingRPCOverflowSaturated {
			return 0, true
		}
	}
	return 0, false
}

// PendingRPCUpdateReady reports whether the first sender-result barrier has
// reached the wire. Delivery must hold a known-pts barrier until this becomes
// true: the handler records the committed pts before the RPC result write, so
// a generic notification can otherwise push its prefix while the result is
// still paused or fails.
func (c *Conn) PendingRPCUpdateReady(owner int64) bool {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.pendingRPCOwner == owner && len(c.pendingRPCPts) > 0 {
		return len(c.pendingRPCReady) > 0 && c.pendingRPCReady[0]
	}
	if c.owner == owner && len(c.pendingRPCOverflow) > 0 {
		return c.pendingRPCOverflow[0].ready
	}
	return false
}

func (c *Conn) markRPCUpdateLocked(owner, authKeyID int64, pts int) bool {
	if authKeyID == 0 || pts <= 0 {
		return false
	}
	if c.owner != owner || c.authKeyID.Load() != authKeyID {
		return false
	}
	current := c.lastPushedPts.Load()
	if len(c.pendingRPCPts) > 0 {
		pendingPts := c.pendingRPCPts[0]
		if pendingPts == 0 {
			return false
		}
		if pendingPts != pts {
			return int64(pts) <= current
		}
		if int64(pts) > current {
			c.lastPushedPts.Store(int64(pts))
		}
		c.removePendingRPCAtLocked(0)
		return true
	}
	if len(c.pendingRPCOverflow) > 0 {
		pendingPts := c.pendingRPCOverflow[0].pts
		if pendingPts == 0 {
			return false
		}
		if pendingPts != pts {
			return int64(pts) <= current
		}
		if int64(pts) > current {
			c.lastPushedPts.Store(int64(pts))
		}
		c.removePendingRPCOverflowAtLocked(0)
		return true
	}
	if int64(pts) > current {
		c.lastPushedPts.Store(int64(pts))
	}
	return true
}

// PendingLogin reports whether auth.signIn has staged a password challenge on
// this connection.
func (c *Conn) PendingLogin() bool {
	return c.pendingLogin.Load()
}

// MarkPendingLogin marks this connection as waiting for auth.checkPassword
// and records the start time and remaining database lease for the generation.
func (c *Conn) MarkPendingLogin(startedAt time.Time, remaining time.Duration) {
	var stamp int64
	if !startedAt.IsZero() {
		stamp = startedAt.UnixNano()
	}
	if remaining < 0 {
		remaining = 0
	}
	c.pendingLoginLeaseRemaining.Store(int64(remaining))
	c.pendingLoginAt.Store(stamp)
	c.pendingLogin.Store(true)
}

func (c *Conn) pendingLoginSince() time.Time {
	n := c.pendingLoginAt.Load()
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

func (c *Conn) pendingLoginRemaining() time.Duration {
	return time.Duration(c.pendingLoginLeaseRemaining.Load())
}

// Close shuts the underlying transport down, unblocking the serve goroutine's
// pending Recv so it deregisters the conn and exits. It deliberately does not
// take writeMu: a revoked session must not wait on a write already in flight.
// A second close from the serve loop's own defer is a no-op the caller ignores.
func (c *Conn) Close() error {
	return c.closeServer()
}

// CloseAfterPushFailure finishes push cleanup without changing an already
// established peer-close classification. If the send path did not classify
// the failure, cleanup owns the close and cancels active work as a server
// close.
func (c *Conn) CloseAfterPushFailure() error {
	c.markServerCloseUnlessPeer()
	return c.closeUnderlying()
}

func (c *Conn) closeTransport() error {
	return c.closeServer()
}

func (c *Conn) closeServer() error {
	c.markServerClose()
	return c.closeUnderlying()
}

func (c *Conn) closeAtHardCutoff() error {
	c.markServerCloseState(false)
	return c.closeUnderlying()
}

func (c *Conn) closePeer() error {
	c.observePeerDisconnect()
	return c.closeUnderlying()
}

func (c *Conn) closeUnderlying() error {
	err := c.transport.Close()
	if err == nil || isDisconnect(err) {
		c.transportClosed.Store(true)
	}
	return err
}

// setOwner records the user this conn's auth key is now bound to. Changing
// owner clears the push watermark, since the previous owner's pts means nothing
// in the new owner's space and delivery must treat the conn as freshly
// registered. It blocks until any push already on the wire finishes, which is
// what makes the hand-off atomic against delivery.
func (c *Conn) setOwner(userID int64) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.setOwnerLocked(userID)
}

// setOwnerLocked is setOwner for a caller that already holds writeMu.
func (c *Conn) setOwnerLocked(userID int64) {
	if c.owner == userID {
		return
	}
	previous := c.owner
	c.owner = userID
	c.ackBinding.Store(nil)
	c.recoveryBinding.Store(&recoveryBinding{Owner: userID, AuthKeyID: c.authKeyID.Load(), Session: c.sessionID})
	c.lastPushedPts.Store(0)
	c.pendingRPCOwner = 0
	c.pendingRPCAuthKey = 0
	c.pendingRPCPts = nil
	c.pendingRPCIDs = nil
	c.pendingRPCReady = nil
	c.pendingRPCOverflow = nil
	c.pendingRPCOverflowSaturated = false
	c.resetDialogFilterRecoveryLocked(userID, c.sessionID)
	// Results made under an owner that is replaced or dropped do not answer
	// invokeAfterMsg for the next one. Gaining the first owner keeps them, so a
	// committed bind still answers its dependents after the socket registers.
	if previous != 0 {
		c.resetRPCOutcomesLocked()
	}
}

func newConn(
	tconn transport.Conn,
	cipher crypto.Cipher,
	msgID mtproto.MessageIDSource,
	c clock.Clock,
	writeTimeout time.Duration,
	log *slog.Logger,
) *Conn {
	conn := &Conn{
		transport:    tconn,
		cipher:       cipher,
		msgID:        msgID,
		clock:        c,
		writeTimeout: writeTimeout,
		log:          log,
		pushDrained:  make(chan struct{}),
		answerSignal: make(chan struct{}, 1),
	}
	conn.sessionCreated.Store(readySessionCreatedBarrier())
	conn.dialogFilterRecovery.Store(&dialogFilterRecovery{firstDifference: true})
	conn.recoveryBinding.Store(&recoveryBinding{})
	return conn
}

func pendingSessionCreatedBarrier() *sessionCreatedBarrier {
	return &sessionCreatedBarrier{done: make(chan struct{}), layerOnly: make(chan struct{})}
}

func readySessionCreatedBarrier() *sessionCreatedBarrier {
	barrier := pendingSessionCreatedBarrier()
	barrier.complete(nil)
	return barrier
}

// setKey binds the connection to the auth key for the frame being handled.
func (c *Conn) setKey(key crypto.AuthKey) {
	c.setKeyWithIdentity(NewPermanentAuthKeyResolution(key, 0, false, PendingLogin{}))
}

// setKeyWithIdentity publishes the key for the frame being handled. When the
// key resolves to another user, or to none, or changes its authorization key,
// the previous owner is cleared in the same writer-lock section that installs
// the cipher. A push for that owner checks the owner under writeMu, so none can
// be encrypted with the new key. A same-user switch is admitted again after the
// frame, which takes the owner back only once the new registration is checked.
func (c *Conn) setKeyWithIdentity(resolution AuthKeyResolution) {
	key := resolution.key
	cipherKeyID := key.IntID()
	authorizationID := AuthKeyIDInt64(resolution.authorizationKeyID)
	c.writeMu.Lock()
	cipherChanged := c.authKey.IntID() != cipherKeyID
	authChanged := c.authKeyID.Load() != authorizationID
	keyChanged := cipherChanged || authChanged
	c.authKey = key
	c.authKeyID.Store(authorizationID)
	c.cipherAuthKeyID.Store(cipherKeyID)
	c.temporaryKey.Store(resolution.temporary)
	var expiresAt int64
	if !resolution.expiresAt.IsZero() {
		expiresAt = resolution.expiresAt.UnixNano()
	}
	c.temporaryExpiresAt.Store(expiresAt)
	if b := c.ackBinding.Load(); b != nil && !b.matches(resolution) {
		c.ackBinding.Store(nil)
	}
	c.recoveryBinding.Store(&recoveryBinding{Owner: c.owner, AuthKeyID: authorizationID, Session: c.sessionID})
	if c.owner != 0 && (c.owner != resolution.userID || authChanged) {
		c.setOwnerLocked(0)
	}
	if keyChanged {
		c.pendingRPCOwner = 0
		c.pendingRPCAuthKey = 0
		c.pendingRPCPts = nil
		c.pendingRPCIDs = nil
		c.pendingRPCReady = nil
		c.pendingRPCOverflow = nil
		c.pendingRPCOverflowSaturated = false
		c.resetDialogFilterRecoveryLocked(c.owner, c.sessionID)
	}
	// The replay cache, the dependency ring and the owed acknowledgements are
	// keyed by cipher key and session. Binding a temporary key changes only its
	// authorization identity, so its dispatched msg_ids stay answerable from
	// their first execution, a committed bind still answers invokeAfterMsg in the
	// next frame, and a queued RPC is still acknowledged during a slow one.
	if cipherChanged {
		c.switchReplayLocked(cipherKeyID, c.sessionID)
		c.resetRPCOutcomesLocked()
		c.pendingAcks = nil
	}
	c.writeMu.Unlock()
}

// setSession records the client session id for subsequent server writes.
func (c *Conn) setSession(id int64) {
	c.writeMu.Lock()
	c.setSessionLocked(id)
	c.writeMu.Unlock()
}

// setSessionForDispatch updates the session and closes the window in which a
// push could precede this frame's new_session_created decision. It runs only
// after the frame's MAC has verified.
func (c *Conn) setSessionForDispatch(id int64) *sessionCreatedBarrier {
	c.writeMu.Lock()
	c.setSessionLocked(id)
	barrier := pendingSessionCreatedBarrier()
	c.sessionCreated.Store(barrier)
	c.writeMu.Unlock()
	return barrier
}

func (c *Conn) setSessionLocked(id int64) {
	changed := c.sessionID != id
	c.sessionID = id
	c.recoveryBinding.Store(&recoveryBinding{Owner: c.owner, AuthKeyID: c.authKeyID.Load(), Session: id})
	if changed {
		c.ackBinding.Store(nil)
		c.resetDialogFilterRecoveryLocked(c.owner, id)
		c.resetRPCOutcomesLocked()
		c.pendingAcks = nil
		c.switchReplayLocked(c.authKey.IntID(), id)
	}
}

// completeSessionCreated wakes waiters on the frame's barrier. If a later
// frame replaced it, the old barrier still completes so its waiters can retry;
// the caller receives an error for the violated serve-loop invariant.
func (c *Conn) completeSessionCreated(barrier *sessionCreatedBarrier, err error) error {
	if barrier == nil {
		return nil
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.sessionCreated.Load() != barrier {
		barrier.complete(err)
		return errSessionCreatedBarrierReplaced
	}
	barrier.complete(err)
	return nil
}

func (c *Conn) resetDialogFilterRecoveryLocked(owner, session int64) {
	c.dialogFilterRecovery.Store(&dialogFilterRecovery{
		owner:           owner,
		session:         session,
		firstDifference: true,
	})
}

func (c *Conn) resetRPCOutcomesLocked() {
	c.rpcOutcomeMu.Lock()
	defer c.rpcOutcomeMu.Unlock()
	c.rpcOutcomes = [64]rpcOutcome{}
	c.rpcOutcomeNext = 0
	c.rpcOutcomeSize = 0
}

// EnsureDialogFilterRecoveryBinding starts fresh recovery state when this
// connection is first used by an owner/session binding. initialCoverage skips
// historical replica epochs for a new binding; its first difference still
// carries one unconditional refetch signal.
func (c *Conn) EnsureDialogFilterRecoveryBinding(owner, session int64, initialCoverage uint64) {
	for {
		state := c.dialogFilterRecovery.Load()
		if state == nil {
			state = &dialogFilterRecovery{firstDifference: true}
		}
		if state.owner == owner && state.session == session && state.initialized {
			return
		}
		next := &dialogFilterRecovery{
			owner:           owner,
			session:         session,
			covered:         initialCoverage,
			initialized:     true,
			firstDifference: true,
		}
		if c.dialogFilterRecovery.CompareAndSwap(state, next) {
			return
		}
	}
}

// MarkDialogFilterRecovery advances only this connection's pending coverage.
func (c *Conn) MarkDialogFilterRecovery(owner, session int64, generation, globalEpoch uint64) bool {
	for {
		current := c.dialogFilterRecovery.Load()
		if current == nil || current.owner != owner || current.session != session {
			return false
		}
		next := *current
		if !current.initialized {
			next = dialogFilterRecovery{
				owner:           owner,
				session:         session,
				covered:         max(generation-1, globalEpoch),
				initialized:     true,
				firstDifference: true,
			}
		}
		before := max(next.generation, globalEpoch) > next.covered
		if generation > next.generation {
			next.generation = generation
		}
		after := max(next.generation, globalEpoch) > next.covered
		if !before && after {
			next.cycle = false
			next.attempts = 0
			next.nextAttempt = time.Time{}
		}
		if c.dialogFilterRecovery.CompareAndSwap(current, &next) {
			return true
		}
	}
}

// DialogFilterRecoveryBinding is a lock-free snapshot used by listener
// callbacks to route an owner invalidation to the connection's current session.
func (c *Conn) DialogFilterRecoveryBinding() (owner, session int64) {
	if binding := c.recoveryBinding.Load(); binding != nil {
		return binding.Owner, binding.Session
	}
	return 0, 0
}

// DialogFilterRecoverySnapshot returns the connection's current generations
// and whether it has not yet written its first authorized difference.
func (c *Conn) DialogFilterRecoverySnapshot(owner, session int64, globalEpoch uint64) (generation, covered uint64, firstDifference, pending, ok bool) {
	state := c.dialogFilterRecovery.Load()
	if state == nil || state.owner != owner || state.session != session || !state.initialized {
		return 0, 0, false, false, false
	}
	target := max(state.generation, globalEpoch)
	return state.generation, state.covered, state.firstDifference, target > state.covered, true
}

// DialogFilterRecoveryAttemptPending reports whether this binding can still
// spend one of its bounded recovery attempts for an uncovered invalidation.
func (c *Conn) DialogFilterRecoveryAttemptPending(owner, session int64, globalEpoch uint64) bool {
	state := c.dialogFilterRecovery.Load()
	return state != nil && state.owner == owner && state.session == session && state.initialized &&
		state.pushEligible && state.attempts < 3 && max(state.generation, globalEpoch) > state.covered
}

// AcknowledgeDialogFilterFetch covers only invalidations captured before the
// authoritative read. It deliberately leaves firstDifference untouched.
func (c *Conn) AcknowledgeDialogFilterFetch(owner, session int64, captured, globalEpoch uint64) bool {
	for {
		state := c.dialogFilterRecovery.Load()
		if state == nil || state.owner != owner || state.session != session || !state.initialized {
			return false
		}
		next := *state
		if captured > next.covered {
			next.covered = captured
		}
		if max(next.generation, globalEpoch) <= next.covered {
			next.cycle = false
			next.attempts = 0
			next.nextAttempt = time.Time{}
			next.inFlight = false
			next.claimID = 0
		}
		next.pushEligible = true
		if c.dialogFilterRecovery.CompareAndSwap(state, &next) {
			return true
		}
	}
}

// AcknowledgeDialogFilterDifference consumes only the one-time new-binding
// signal after that difference was written. It never advances coverage.
func (c *Conn) AcknowledgeDialogFilterDifference(owner, session int64, consumeFirst bool) bool {
	if !consumeFirst {
		return false
	}
	for {
		state := c.dialogFilterRecovery.Load()
		if state == nil || state.owner != owner || state.session != session || !state.initialized || !state.firstDifference {
			return false
		}
		next := *state
		next.firstDifference = false
		next.pushEligible = true
		if c.dialogFilterRecovery.CompareAndSwap(state, &next) {
			return true
		}
	}
}

// ClaimDialogFilterRecoveryAttempt reserves one bounded push attempt. Attempts
// start at 0, then wait about 20 and 40 additional seconds; the state remains
// pending after the third write until a successful folder fetch covers it.
func (c *Conn) ClaimDialogFilterRecoveryAttempt(owner, session int64, globalEpoch uint64, now time.Time) (uint64, bool) {
	for {
		state := c.dialogFilterRecovery.Load()
		if state == nil || state.owner != owner || state.session != session || !state.initialized || !state.pushEligible || state.inFlight {
			return 0, false
		}
		if max(state.generation, globalEpoch) <= state.covered || state.attempts >= 3 {
			return 0, false
		}
		if state.attempts > 0 && now.Before(state.nextAttempt) {
			return 0, false
		}
		next := *state
		next.cycle = true
		next.attempts++
		next.inFlight = true
		claimID := c.dialogFilterRecoveryClaim.Add(1)
		next.claimID = claimID
		switch next.attempts {
		case 1:
			next.nextAttempt = now.Add(20 * time.Second)
		case 2:
			next.nextAttempt = now.Add(40 * time.Second)
		default:
			next.nextAttempt = time.Time{}
		}
		if c.dialogFilterRecovery.CompareAndSwap(state, &next) {
			return claimID, true
		}
	}
}

// FinishDialogFilterRecoveryAttempt releases this connection's one outstanding
// push slot, without changing coverage or the retry budget.
func (c *Conn) FinishDialogFilterRecoveryAttempt(owner, session int64, claimID uint64) {
	for {
		state := c.dialogFilterRecovery.Load()
		if state == nil || state.owner != owner || state.session != session || !state.inFlight || state.claimID != claimID {
			return
		}
		next := *state
		next.inFlight = false
		next.claimID = 0
		if c.dialogFilterRecovery.CompareAndSwap(state, &next) {
			return
		}
	}
}

// RPCDependencyOutcome returns a recent result only when the dependency is an
// earlier message in this same connection and session.
func (c *Conn) RPCDependencyOutcome(session, dependency, current int64) (found, success bool) {
	if dependency <= 0 || dependency >= current {
		return false, false
	}
	binding := c.recoveryBinding.Load()
	if binding == nil || session != binding.Session {
		return false, false
	}
	c.rpcOutcomeMu.RLock()
	defer c.rpcOutcomeMu.RUnlock()
	for i := range c.rpcOutcomeSize {
		index := (c.rpcOutcomeNext - 1 - i + len(c.rpcOutcomes)) % len(c.rpcOutcomes)
		outcome := c.rpcOutcomes[index]
		if outcome.msgID == dependency && outcome.session == session {
			return true, outcome.success
		}
	}
	return false, false
}

// send encrypts message under the session key and writes it to the transport.
// The encrypt+write and the session-state reads it depends on are serialized by
// writeMu so reply and Push writes never interleave on one socket.
func (c *Conn) send(ctx context.Context, t proto.MessageType, message bin.Encoder) error {
	return c.sendAnswer(ctx, t, message, 0, nil)
}

// sendAnswer is send for a response to the client message answered, which the
// response acknowledges; 0 answers nothing. onWrite is as for
// sendLockedWithWriteTime.
func (c *Conn) sendAnswer(ctx context.Context, t proto.MessageType, message bin.Encoder, answered int64, onWrite func(time.Time)) error {
	ctx, cancel := c.boundedWriteContext(ctx)
	defer cancel()

	var b bin.Buffer
	if err := message.Encode(&b); err != nil {
		return fmt.Errorf("encode: %w", err)
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if answered != 0 {
		c.answeredLocked(answered)
	}
	return c.sendLockedWithWriteTime(ctx, t, &b, onWrite, onWrite != nil)
}

// replyStamp records when the last byte of an answer the serve loop gives req
// was written. It
// is nil for one written off the loop, which no frame waits behind.
func (c *Conn) replyStamp(req *Request) func(time.Time) {
	if req.offServeLoop {
		return nil
	}
	return func(startedAt time.Time) { c.serveReplyAt.Store(startedAt.UnixNano()) }
}

// sendLocked encrypts an already-encoded body under the session key and writes
// it to the transport. writeMu must be held: it guards both the session state
// read here and the write itself.
func (c *Conn) sendLocked(ctx context.Context, t proto.MessageType, b *bin.Buffer) error {
	return c.sendLockedWithWriteTime(ctx, t, b, nil, false)
}

// onWrite, when set, runs once Send succeeds and gets the time the last socket
// write of the message started. A transport that cannot tell gives the time Send
// was called. beforeLastByte, for a message whose time bars later frames, moves
// that time to the write of its last byte: the client can have the message, and
// send its next frame, only from then on, even before Send returns, so a frame
// received while the message waits or is stalled partway counts as earlier.
func (c *Conn) sendLockedWithWriteTime(ctx context.Context, t proto.MessageType, b *bin.Buffer, onWrite func(time.Time), beforeLastByte bool) error {
	if err := c.writeContextError(ctx); err != nil {
		return fmt.Errorf("send: %w", err)
	}
	if b.Len() > math.MaxInt32 {
		return classifySendError(errServerSendFailure, fmt.Errorf("message too large: %d bytes", b.Len()))
	}

	data := crypto.EncryptedMessageData{
		SessionID:              c.sessionID,
		MessageID:              c.msgID.New(t),
		MessageDataLen:         int32(b.Len()), //nolint:gosec // bounded above by MaxInt32
		MessageDataWithPadding: b.Copy(),
	}
	if err := c.cipher.Encrypt(c.authKey, data, b); err != nil {
		return classifySendError(errServerSendFailure, fmt.Errorf("encrypt: %w", err))
	}

	writeDeadline := time.Now().Add(c.writeTimeout)
	serverWriteDeadline := writeDeadline
	if c.shutdown != nil {
		if deadline := c.shutdown.writeDeadline.Load(); deadline != 0 {
			sharedDeadline := time.Unix(0, deadline)
			if sharedDeadline.Before(writeDeadline) {
				writeDeadline = sharedDeadline
				serverWriteDeadline = sharedDeadline
			}
		}
	}
	if parentDeadline, ok := ctx.Deadline(); ok && parentDeadline.Before(writeDeadline) {
		writeDeadline = parentDeadline
	}
	ctx, cancel := context.WithDeadline(ctx, writeDeadline)
	defer cancel()
	if err := c.writeContextError(ctx); err != nil {
		return fmt.Errorf("send: %w", err)
	}
	// Some transports close themselves as soon as their write deadline fires.
	// Establish server ownership first so their concurrent read-side close
	// observation cannot spend peer-cancellation allowance before Send returns.
	writeGeneration := c.beginWriteDeadline(writeDeadline)
	writeDeadlineTimer := time.AfterFunc(time.Until(writeDeadline), func() {
		c.markWriteDeadlineExpired(writeGeneration)
	})
	defer writeDeadlineTimer.Stop()
	// Atomic: a write outside writeMu can run the hook while this send waits.
	var startedAt atomic.Pointer[time.Time]
	if onWrite != nil {
		markStart := func() {
			now := time.Now()
			startedAt.Store(&now)
		}
		markStart()
		if starter, ok := c.transport.(writeStarter); ok && starter.watchWrites(markStart, beforeLastByte) {
			defer starter.watchWrites(nil, false)
		}
	}
	err := c.transport.Send(ctx, b)
	writeDeadlineExpired := !time.Now().Before(writeDeadline)
	if err == nil && onWrite != nil {
		onWrite(*startedAt.Load())
	}
	c.finishWriteDeadline(writeGeneration, err != nil && writeDeadlineExpired)
	if err != nil {
		wrapped := markRequestFailureCause(requestFailureTransport, fmt.Errorf("send: %w", err))
		if (c.shutdown != nil && c.shutdown.outputExpired()) || writeDeadlineExpired || !time.Now().Before(serverWriteDeadline) {
			return classifySendError(errServerWriteDeadline, wrapped)
		}
		if isPeerWriteDisconnect(err) {
			return classifySendError(errPeerWriteFailure, wrapped)
		}
		return classifySendError(errServerSendFailure, wrapped)
	}
	return nil
}

func (c *Conn) closeAfterSendFailure(err error) error {
	if c.shutdown != nil && c.shutdown.outputExpired() {
		return c.closeServer()
	}
	if errors.Is(err, errServerWriteDeadline) {
		// A peer can hold its receive window closed until the write deadline.
		// Keep the close server-owned so the read side does not charge peer
		// allowance, but leave active RPC cancellation to its own deadline.
		c.markServerCloseState(false)
		return c.closeUnderlying()
	}
	if errors.Is(err, errServerSendFailure) {
		return c.closeServer()
	}
	if errors.Is(err, errPeerWriteFailure) {
		return c.closePeer()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return c.closeServer()
}

func isPeerWriteDisconnect(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) {
		return true
	}
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.ENOTCONN)
}

func (c *Conn) writeContextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	if c.shutdown != nil && c.shutdown.outputExpired() {
		return context.DeadlineExceeded
	}
	return nil
}

const (
	pushAdmissionClosed = uint64(1) << 63
	pushAdmissionCount  = pushAdmissionClosed - 1
)

func (c *Conn) boundedWriteContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.shutdown == nil {
		return ctx, func() {}
	}
	return c.shutdown.boundedWriteContext(ctx)
}

// keyKind classifies the key the current frame was encrypted with.
func (c *Conn) keyKind() AuthKeyKind {
	switch {
	case !c.temporaryKey.Load():
		return AuthKeyPermanent
	case c.AuthKeyID() == c.CipherAuthKeyID():
		return AuthKeyTemporaryUnbound
	default:
		return AuthKeyTemporaryBound
	}
}

// temporaryKeyExpired reports whether the connection's bound temporary key has
// reached its expiry on the connection clock. Such a socket receives no updates;
// its next frame is refused with -404 by the key lookup.
func (c *Conn) temporaryKeyExpired() bool {
	expiresAt := c.temporaryExpiresAt.Load()
	return expiresAt != 0 && !c.clock.Now().Before(time.Unix(0, expiresAt))
}

func (c *Conn) beginPush() bool {
	for {
		state := c.pushState.Load()
		if state&pushAdmissionClosed != 0 || state&pushAdmissionCount == pushAdmissionCount {
			return false
		}
		if c.pushState.CompareAndSwap(state, state+1) {
			return true
		}
	}
}

func (c *Conn) finishPush() {
	for {
		state := c.pushState.Load()
		if state&pushAdmissionCount == 0 {
			panic("push accounting underflow")
		}
		remaining := state - 1
		if c.pushState.CompareAndSwap(state, remaining) {
			if remaining == pushAdmissionClosed {
				close(c.pushDrained)
			}
			return
		}
	}
}

func (c *Conn) stopPushAdmission() <-chan struct{} {
	for {
		state := c.pushState.Load()
		if state&pushAdmissionClosed != 0 {
			return c.pushDrained
		}
		closed := state | pushAdmissionClosed
		if c.pushState.CompareAndSwap(state, closed) {
			if closed == pushAdmissionClosed {
				close(c.pushDrained)
			}
			return c.pushDrained
		}
	}
}

func (c *Conn) notAttemptedPushError(enc bin.Encoder, err error) error {
	pushErr := fmt.Errorf("push [%T] not attempted: %w", enc, &pushNotAttemptedError{err: err})
	if c.shutdown == nil || !c.shutdown.outputExpired() {
		return pushErr
	}
	if closeErr := c.closeTransport(); closeErr != nil && !isDisconnect(closeErr) {
		return errors.Join(pushErr, fmt.Errorf("close stalled push transport: %w", closeErr))
	}
	return pushErr
}

// PushTo encrypts enc under the conn's auth key and writes it as an unsolicited
// server message (fresh msg_id + server seqno), but only while the conn still
// belongs to owner; it reports whether the write happened. The ownership check,
// the write and the watermark advance share one critical section, so a rebind
// cannot land between them and let an update built from an already-stale
// registry snapshot reach the user who has taken the key over.
//
// pts is the pts the batch advertises and is recorded only on a successful
// write; pass 0 for a transient update that carries none, since a persisted
// batch always advertises at least 1. Safe to call from another goroutine.
func (c *Conn) PushTo(ctx context.Context, owner int64, enc bin.Encoder, pts int) (bool, error) {
	return c.pushTo(ctx, owner, 0, 0, false, enc, pts)
}

// PushToBinding writes only if the connection still has the owner, auth key
// and session captured when the push was queued. The binding check and write
// share writeMu with rebinds, so a stale snapshot cannot reach a new session.
func (c *Conn) PushToBinding(ctx context.Context, owner, authKeyID, sessionID int64, enc bin.Encoder, pts int) (bool, error) {
	if authKeyID == 0 {
		return false, nil
	}
	return c.pushTo(ctx, owner, authKeyID, sessionID, true, enc, pts)
}

func (c *Conn) pushTo(ctx context.Context, owner, authKeyID, sessionID int64, checkBinding bool, enc bin.Encoder, pts int) (bool, error) {
	if !c.beginPush() {
		return false, nil
	}
	defer c.finishPush()
	if c.temporaryKeyExpired() {
		return false, nil
	}
	ctx, cancel := c.boundedWriteContext(ctx)
	defer cancel()

	push := sessionPush{conn: c}
	defer push.finish()
	if err := push.wait(ctx, enc); err != nil {
		return false, fmt.Errorf("push [%T]: %w", enc, c.notAttemptedPushError(enc, err))
	}
	if c.temporaryKeyExpired() {
		return false, nil
	}
	pushed, _, err := c.pushToReadySession(ctx, owner, authKeyID, sessionID, checkBinding, enc, pts, &push, nil)
	return pushed, err
}

// A waiter publishes its predecessor by closing done. Normally the
// predecessor has already finished and is nil. Cancellation while queued
// passes the unfinished predecessor on to the next push.
type sessionPushWaiter struct {
	done     chan struct{}
	previous *sessionPushWaiter
}

type sessionPush struct {
	conn    *Conn
	waiter  *sessionPushWaiter
	barrier *sessionCreatedBarrier
}

func (p *sessionPush) finish() {
	w := p.waiter
	if w == nil {
		return
	}
	close(w.done)
	// Remove a canceled tail without losing a predecessor still writing.
	for p.conn.sessionPushTail.CompareAndSwap(w, w.previous) && w.previous != nil {
		w = w.previous
		select {
		case <-w.done:
		default:
			return
		}
	}
}

func (p *sessionPush) wait(ctx context.Context, enc bin.Encoder) error {
	c := p.conn
	for {
		barrier := c.sessionCreated.Load()
		if barrier == nil {
			return errSessionCreatedBarrierUnavailable
		}
		// Avoid queueing on an established session. A push retrying after
		// session replacement keeps its original place in the queue.
		if p.waiter == nil && (!barrier.completed.Load() || c.sessionPushTail.Load() != nil) {
			w := &sessionPushWaiter{done: make(chan struct{})}
			p.waiter = w
			w.previous = c.sessionPushTail.Swap(w)
			for w.previous != nil {
				select {
				case <-w.previous.done:
					w.previous = w.previous.previous
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			continue
		}
		err := barrier.waitForPush(ctx, enc)
		if err != nil && ctx.Err() != nil {
			return err
		}
		if c.sessionCreated.Load() != barrier {
			continue
		}
		p.barrier = barrier
		return err
	}
}

// pushToReadySession rechecks the current session barrier under writeMu before
// sending. expectedPts is non-nil for ordered updates and guards their watermark.
func (c *Conn) pushToReadySession(
	ctx context.Context,
	owner, authKeyID, sessionID int64,
	checkBinding bool,
	enc bin.Encoder,
	pts int,
	push *sessionPush,
	expectedPts *int,
) (pushed, stale bool, retErr error) {
	var sendErr error
	var attempted bool
	for attempt := range maxDeclaredLayerEncodeAttempts {
		c.pushDeliveryMu.RLock()
		lockHeld := true
		if err := c.writeContextError(ctx); err != nil {
			sendErr = c.notAttemptedPushError(enc, err)
			c.pushDeliveryMu.RUnlock()
			break
		}
		layer, known := c.DeclaredLayer()
		layered := layercompat.ForLayer(enc, layer, known)
		var b bin.Buffer
		encodeErr := layered.Encode(&b)
		var encodeFailure error
		var retryLayer bool
		for {
			retrySession := false
			retryLayer = c.withDeclaredLayerWrite(layer, known, func() {
				if encodeErr != nil {
					encodeFailure = fmt.Errorf("push encode [%T]: %w", layered, MarkPushEncodeError(encodeErr))
					return
				}
				if err := c.writeContextError(ctx); err != nil {
					sendErr = c.notAttemptedPushError(layered, err)
					return
				}
				barrier := push.barrier
				if c.sessionCreated.Load() != barrier {
					retrySession = true
					return
				}
				if barrier != nil && barrier.completed.Load() {
					if barrierErr := barrier.wait(ctx); barrierErr != nil {
						sendErr = c.notAttemptedPushError(layered, barrierErr)
						return
					}
				}
				if c.owner != owner || (checkBinding && (c.authKeyID.Load() != authKeyID || c.sessionID != sessionID)) {
					return
				}
				// The expiry check above ran before pushDeliveryMu and writeMu, so a
				// push that waited behind them may have crossed the expiry since.
				if c.temporaryKeyExpired() {
					return
				}
				if expectedPts != nil && int(c.lastPushedPts.Load()) != *expectedPts {
					stale = true
					return
				}
				attempted = true
				sendErr = c.sendLocked(ctx, proto.MessageFromServer, &b)
				if sendErr == nil {
					if pts > 0 && (expectedPts == nil || int64(pts) > c.lastPushedPts.Load()) {
						c.lastPushedPts.Store(int64(pts))
					}
					pushed = true
				}
			})
			if retryLayer || encodeFailure != nil || sendErr != nil || !retrySession {
				break
			}
			// An inline updates.getState child may need the write side to finish
			// the session barrier, so wait only after releasing the read lock.
			c.pushDeliveryMu.RUnlock()
			lockHeld = false
			if waitErr := push.wait(ctx, enc); waitErr != nil {
				sendErr = c.notAttemptedPushError(enc, waitErr)
				break
			}
			c.pushDeliveryMu.RLock()
			lockHeld = true
		}
		if lockHeld {
			c.pushDeliveryMu.RUnlock()
		}
		if retryLayer {
			if attempt == maxDeclaredLayerEncodeAttempts-1 {
				return false, false, fmt.Errorf("push encode [%T]: %w", layered, MarkPushEncodeError(errDeclaredLayerChangedDuringEncode))
			}
			continue
		}
		if encodeFailure != nil {
			return false, false, encodeFailure
		}
		break
	}
	if sendErr != nil {
		if attempted {
			if closeErr := c.closeAfterSendFailure(sendErr); closeErr != nil {
				sendErr = errors.Join(sendErr, fmt.Errorf("close failed push transport: %w", closeErr))
			}
		}
		return false, false, fmt.Errorf("push [%T]: %w", enc, sendErr)
	}
	return pushed, stale, nil
}

// PushDialogFilterRecovery writes a claimed recovery nudge only while the
// connection still has the owner, session and claim that were captured before
// the asynchronous write was scheduled. It waits for the current session's
// new_session_created decision and rechecks its barrier under writeMu, so the
// push cannot precede that decision or reach a replaced session.
func (c *Conn) PushDialogFilterRecovery(ctx context.Context, owner, session int64, claimID uint64, enc bin.Encoder) (bool, error) {
	if !c.beginPush() {
		return false, nil
	}
	defer c.finishPush()
	ctx, cancel := c.boundedWriteContext(ctx)
	defer cancel()

	push := sessionPush{conn: c}
	defer push.finish()
	if err := push.wait(ctx, enc); err != nil {
		return false, fmt.Errorf("push [%T]: %w", enc, c.notAttemptedPushError(enc, err))
	}
	if c.temporaryKeyExpired() {
		return false, nil
	}

	var sendErr error
	var attempted, pushed bool
	for attempt := range maxDeclaredLayerEncodeAttempts {
		if err := c.writeContextError(ctx); err != nil {
			sendErr = c.notAttemptedPushError(enc, err)
			break
		}
		layer, known := c.DeclaredLayer()
		layered := layercompat.ForLayer(enc, layer, known)
		var b bin.Buffer
		encodeErr := layered.Encode(&b)
		var encodeFailure error
		var retryLayer, retrySession bool
		for {
			retrySession = false
			retryLayer = c.withDeclaredLayerWrite(layer, known, func() {
				if encodeErr != nil {
					encodeFailure = fmt.Errorf("push encode [%T]: %w", layered, MarkPushEncodeError(encodeErr))
					return
				}
				if err := c.writeContextError(ctx); err != nil {
					sendErr = c.notAttemptedPushError(layered, err)
					return
				}
				barrier := push.barrier
				if c.sessionCreated.Load() != barrier {
					retrySession = true
					return
				}
				if barrier != nil && barrier.completed.Load() {
					if barrierErr := barrier.wait(ctx); barrierErr != nil {
						sendErr = c.notAttemptedPushError(layered, barrierErr)
						return
					}
				}
				state := c.dialogFilterRecovery.Load()
				if c.owner != owner || c.sessionID != session || state == nil || state.owner != owner || state.session != session || !state.initialized || !state.inFlight || state.claimID != claimID {
					return
				}
				if c.temporaryKeyExpired() {
					return
				}
				attempted = true
				sendErr = c.sendLocked(ctx, proto.MessageFromServer, &b)
				pushed = sendErr == nil
			})
			if retryLayer || encodeFailure != nil || sendErr != nil || !retrySession {
				break
			}
			if waitErr := push.wait(ctx, enc); waitErr != nil {
				sendErr = c.notAttemptedPushError(enc, waitErr)
				break
			}
		}
		if retryLayer {
			if attempt == maxDeclaredLayerEncodeAttempts-1 {
				return false, fmt.Errorf("push encode [%T]: %w", layered, MarkPushEncodeError(errDeclaredLayerChangedDuringEncode))
			}
			continue
		}
		if encodeFailure != nil {
			return false, encodeFailure
		}
		if sendErr != nil {
			break
		}
		break
	}
	if sendErr != nil {
		if attempted {
			if closeErr := c.closeAfterSendFailure(sendErr); closeErr != nil {
				sendErr = errors.Join(sendErr, fmt.Errorf("close failed push transport: %w", closeErr))
			}
		}
		return false, fmt.Errorf("push [%T]: %w", enc, sendErr)
	}
	return pushed, nil
}

// SendResult sends msg as the RPC result for req.
//
// The write runs detached from the request context on purpose. The request
// deadline bounds the work behind a reply, not the reply itself: a result that
// finished just as the deadline fired must still reach the client, and a
// deadline that kills the reply would turn finished work into a dropped
// connection. What bounds a socket write is conn.writeTimeout, applied below.
func (c *Conn) SendResult(req *Request, msg bin.Encoder) error {
	return c.sendResult(req, msg, nil)
}

// SendResultAndMarkRPCUpdate writes msg and advances the originating session's
// contiguous push watermark while the result write still holds writeMu. A
// concurrent push therefore cannot land between the result and its watermark,
// which would expose a later pts before the client has received the result
// update.
func (c *Conn) SendResultAndMarkRPCUpdate(req *Request, msg bin.Encoder, owner, authKeyID int64, pts int) error {
	return c.sendResult(req, msg, func() {
		c.markRPCResultLocked(owner, authKeyID, pts)
	})
}

// SendResultAndSetPushWatermark writes a state result and advances the
// connection's push watermark to at least the state pts while the result write
// still holds writeMu. A concurrent delivery built from the previous watermark
// therefore either finishes before this state response or is rejected as stale.
func (c *Conn) SendResultAndSetPushWatermark(req *Request, msg bin.Encoder, owner, authKeyID int64, pts int) error {
	return c.sendResult(req, msg, func() {
		if owner <= 0 || authKeyID == 0 || pts <= 0 || c.owner != owner || c.authKeyID.Load() != authKeyID {
			return
		}
		if int64(pts) > c.lastPushedPts.Load() {
			c.lastPushedPts.Store(int64(pts))
		}
	})
}

// markRPCResultLocked advances the contiguous push watermark for an RPC result.
// A result can carry a later pts while this connection still lacks an earlier
// event. Keep the barrier active across that gap so a generic notification
// cannot push the result event before its keyed notification accounts it.
func (c *Conn) markRPCResultLocked(owner, authKeyID int64, pts int) bool {
	if authKeyID == 0 || pts <= 0 {
		return false
	}
	if c.owner != owner || c.authKeyID.Load() != authKeyID {
		return false
	}
	pendingIndex := -1
	if c.pendingRPCOwner == owner && c.pendingRPCAuthKey == authKeyID {
		for i := range slices.Backward(c.pendingRPCPts) {
			if c.pendingRPCPts[i] == pts {
				pendingIndex = i
				break
			}
		}
	}
	overflowIndex := -1
	for i := range slices.Backward(c.pendingRPCOverflow) {
		if c.pendingRPCOverflow[i].pts == pts {
			overflowIndex = i
			break
		}
	}
	current := c.lastPushedPts.Load()
	if pendingIndex >= 0 && pendingIndex < len(c.pendingRPCReady) {
		c.pendingRPCReady[pendingIndex] = true
	}
	if overflowIndex >= 0 {
		c.pendingRPCOverflow[overflowIndex].ready = true
	}
	switch {
	case int64(pts) <= current:
		if pendingIndex >= 0 {
			c.removePendingRPCAtLocked(pendingIndex)
		} else if overflowIndex >= 0 {
			c.removePendingRPCOverflowAtLocked(overflowIndex)
		}
	case int64(pts) == current+1:
		c.lastPushedPts.Store(int64(pts))
		if pendingIndex >= 0 {
			c.removePendingRPCAtLocked(pendingIndex)
		} else if overflowIndex >= 0 {
			c.removePendingRPCOverflowAtLocked(overflowIndex)
		}
	}
	return true
}

// PushToAtWatermark is the ordered-update variant of PushTo. It drops a batch
// that was built from a stale watermark so the delivery loop can rebuild it
// after a concurrent RPC result or push changes the connection state.
func (c *Conn) PushToAtWatermark(ctx context.Context, owner int64, expectedPts int, enc bin.Encoder, pts int) (bool, bool, error) {
	if !c.beginPush() {
		return false, false, nil
	}
	defer c.finishPush()
	if c.temporaryKeyExpired() {
		return false, false, nil
	}
	ctx, cancel := c.boundedWriteContext(ctx)
	defer cancel()

	push := sessionPush{conn: c}
	defer push.finish()
	if err := push.wait(ctx, enc); err != nil {
		return false, false, fmt.Errorf("push [%T]: %w", enc, c.notAttemptedPushError(enc, err))
	}
	if c.temporaryKeyExpired() {
		return false, false, nil
	}
	return c.pushToReadySession(ctx, owner, 0, 0, false, enc, pts, &push, &expectedPts)
}

func (c *Conn) sendResult(req *Request, msg bin.Encoder, onSuccess func()) error {
	writeCtx, cancel := c.boundedWriteContext(context.WithoutCancel(req.Ctx))
	defer cancel()

	source := msg
	var sendErr error
	var resultEncoder bin.Encoder
	var layer int64
	var known bool
	for attempt := range maxDeclaredLayerEncodeAttempts {
		if err := c.writeContextError(writeCtx); err != nil {
			req.rpcResult = RPCResultTransportFailure
			sendErr = err
			break
		}
		layer, known = c.DeclaredLayer()
		resultEncoder = layercompat.ForLayer(source, layer, known)
		var buf bin.Buffer
		encodeErr := resultEncoder.Encode(&buf)
		var wire bin.Buffer
		var envelopeErr error
		if encodeErr == nil {
			envelopeErr = (&proto.Result{
				RequestMessageID: req.MsgID,
				Result:           buf.Raw(),
			}).Encode(&wire)
		}
		var encodeFailure error
		retry := c.withDeclaredLayerWrite(layer, known, func() {
			if encodeErr != nil {
				req.rpcResult = RPCResultInternal
				encodeFailure = markRequestFailureCause(requestFailureResponseEncoding, fmt.Errorf("encode result: %w", encodeErr))
				return
			}
			if envelopeErr != nil {
				req.rpcResult = RPCResultInternal
				encodeFailure = markRequestFailureCause(requestFailureResponseEncoding, fmt.Errorf("encode result envelope: %w", envelopeErr))
				return
			}
			c.answeredLocked(req.MsgID)
			// sendLocked encrypts wire in place, so the copy kept for answering a
			// resend is taken first.
			var replay []byte
			authKeyID := requestCipherKeyID(req)
			if wire.Len() <= rpcReplayMaxEntryBytes && c.rpcReplay.awaiting(authKeyID, req.SessionID, req.MsgID) {
				replay = slices.Clone(wire.Buf)
			}
			// A result still unclassified here is a success once written.
			removedUser := !req.RemovedNoUser() && (req.rpcResult == RPCResultPasswordRequired ||
				((req.rpcResult == "" || req.rpcResult == RPCResultSuccess) && requestIsSelfRevocation(req)))
			sendErr = c.sendLockedWithWriteTime(writeCtx, proto.MessageServerResponse, &wire, func(startedAt time.Time) {
				if removedUser {
					c.lastUserRemovedResultAt.CompareAndSwap(0, startedAt.UnixNano())
				}
				if req.rpcResult == "" {
					req.rpcResult = RPCResultSuccess
				}
				if stamp := c.replyStamp(req); stamp != nil {
					stamp(startedAt)
				}
			}, removedUser || !req.offServeLoop)
			if sendErr != nil {
				req.rpcResult = RPCResultTransportFailure
				return
			}
			if req.rpcResult == "" {
				req.rpcResult = RPCResultSuccess
			}
			answeredUser := cmp.Or(req.SignedInUser(), req.UserID)
			c.rpcReplay.record(authKeyID, req.SessionID, req.MsgID, rpcReplayResult{
				wire:        replay,
				message:     source,
				legacyLayer: layercompat.NeedsLegacyConstructors(layer, known),
				userID:      answeredUser,
				removedUser: removedUser,
				failed:      req.rpcResult != RPCResultSuccess,
			})
			c.recordRPCOutcome(req.MsgID, req.SessionID, req.rpcResult == RPCResultSuccess)
			// A bind does not learn the owner it brings, so its result waits for
			// the frame to adopt it. Only the serve loop runs one.
			if !req.offServeLoop && req.KeyKind == AuthKeyTemporaryUnbound &&
				req.rpcResult == RPCResultSuccess && c.authorizationBindingRecorded {
				c.bindResultMsgID = req.MsgID
			}
			held := req.rpcResult
			if _, ok := source.(*tg.AuthAuthorizationSignUpRequired); ok && held == RPCResultSuccess {
				held = "" // the sign-in bound no user to the key
			}
			if held == RPCResultSuccess && (req.RemovedNoUser() || req.UserID != 0 && req.SignedInUser() == req.UserID) {
				held = "" // the key had no user to lose, or already had this one
			}
			c.settleHeldLocked(req.SessionID, req.MsgID, held)
			c.signalAnswer()
			if onSuccess != nil {
				onSuccess()
			}
		})
		if retry {
			if attempt == maxDeclaredLayerEncodeAttempts-1 {
				req.rpcResult = RPCResultInternal
				return markRequestFailureCause(requestFailureResponseEncoding, fmt.Errorf("encode result: %w", errDeclaredLayerChangedDuringEncode))
			}
			continue
		}
		if encodeFailure != nil {
			return encodeFailure
		}
		break
	}
	if sendErr != nil {
		if closeErr := c.closeAfterSendFailure(sendErr); closeErr != nil {
			sendErr = errors.Join(sendErr, fmt.Errorf("close failed RPC transport: %w", closeErr))
		}
		return markRequestFailureCause(requestFailureResponseWrite, fmt.Errorf("send result [%T]: %w", resultEncoder, sendErr))
	}
	return nil
}

func (c *Conn) recordRPCOutcome(msgID, session int64, success bool) {
	if msgID <= 0 || session != c.sessionID {
		return
	}
	c.rpcOutcomeMu.Lock()
	defer c.rpcOutcomeMu.Unlock()
	c.rpcOutcomes[c.rpcOutcomeNext] = rpcOutcome{msgID: msgID, session: session, success: success}
	c.rpcOutcomeNext = (c.rpcOutcomeNext + 1) % len(c.rpcOutcomes)
	if c.rpcOutcomeSize < len(c.rpcOutcomes) {
		c.rpcOutcomeSize++
	}
}

// SendErr sends e as the RPC error result for req.
func (c *Conn) SendErr(req *Request, e *tgerr.Error) error {
	req.rpcResult = ClassifyRPCError(e)
	return c.SendResult(req, &mt.RPCError{
		ErrorCode:    e.Code,
		ErrorMessage: e.Message,
	})
}

// sendSessionCreated sends the new_session_created notification.
func (c *Conn) sendSessionCreated(ctx context.Context, serverSalt, firstMsgID int64) error {
	if err := c.send(ctx, proto.MessageFromServer, &mt.NewSessionCreated{
		FirstMsgID: firstMsgID,
		ServerSalt: serverSalt,
	}); err != nil {
		return fmt.Errorf("send session created: %w", err)
	}
	return nil
}

// sendPong responds to a ping request.
func (c *Conn) sendPong(req *Request, pingID int64) error {
	if err := c.sendAnswer(context.WithoutCancel(req.Ctx), proto.MessageServerResponse, &mt.Pong{
		MsgID:  req.MsgID,
		PingID: pingID,
	}, req.MsgID, c.replyStamp(req)); err != nil {
		return fmt.Errorf("send pong: %w", err)
	}
	return nil
}

// sendEternalSalt responds to get_future_salts with a single salt valid until
// the maximum representable date.
func (c *Conn) sendEternalSalt(req *Request) error {
	if err := c.sendAnswer(context.WithoutCancel(req.Ctx), proto.MessageServerResponse, &mt.FutureSalts{
		ReqMsgID: req.MsgID,
		Now:      int(c.clock.Now().Unix()),
		Salts: []mt.FutureSalt{{
			ValidSince: 1,
			ValidUntil: math.MaxInt32,
			Salt:       10,
		}},
	}, req.MsgID, c.replyStamp(req)); err != nil {
		return fmt.Errorf("send future salts: %w", err)
	}
	return nil
}

// sendMsgsStateInfo reports one state byte for every requested message id.
// Recent RPC results are remembered for invokeAfterMsg, so those ids can be
// reported as received and answered. Uncached ids above req.MsgID get state 3;
// uncached ids at or below it are unknown and get state 1.
func (c *Conn) sendMsgsStateInfo(req *Request, msgIDs []int64) error {
	info := make([]byte, len(msgIDs))
	for i, msgID := range msgIDs {
		if found, _ := c.RPCDependencyOutcome(req.SessionID, msgID, req.MsgID); found {
			info[i] = 4 | 8 | 32 | 64 | 128
			continue
		}
		if msgID > req.MsgID {
			info[i] = 3
			continue
		}
		info[i] = 1
	}
	if err := c.sendAnswer(context.WithoutCancel(req.Ctx), proto.MessageServerResponse, &mt.MsgsStateInfo{
		ReqMsgID: req.MsgID,
		Info:     info,
	}, req.MsgID, c.replyStamp(req)); err != nil {
		return fmt.Errorf("send msgs_state_info: %w", err)
	}
	return nil
}

// sendBadMsgNotification refuses req unexecuted with the given error code.
// Its envelope msg_id comes from the server clock, which lets a client correct
// its own clock from it.
func (c *Conn) sendBadMsgNotification(req *Request, code int) error {
	if err := c.sendAnswer(context.WithoutCancel(req.Ctx), proto.MessageServerResponse, &mt.BadMsgNotification{
		BadMsgID:    req.MsgID,
		BadMsgSeqno: req.seqNo,
		ErrorCode:   code,
	}, 0, c.replyStamp(req)); err != nil {
		return fmt.Errorf("send bad_msg_notification: %w", err)
	}
	return nil
}

// saltFromKeyID derives the server salt advertised in new_session_created from
// the auth key ID, mirroring gotd tgtest.
func saltFromKeyID(id [8]byte) int64 {
	return int64(binary.LittleEndian.Uint64(id[:])) //nolint:gosec // opaque 64-bit reinterpretation of key id bytes
}
