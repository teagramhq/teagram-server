package mtproto

import (
	"cmp"
	"context"
	"slices"
	"sync/atomic"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
)

// ackDelay is how long a received content message may wait for its response
// before the server acknowledges it on its own. A response written within the
// delay is the acknowledgement, so fast requests cost no extra frame. It stays
// well under the 5s gotd waits before resending an unacknowledged request.
const ackDelay = time.Second

// needsAck reports whether a client message with seqNo and body type typeID
// is content-related and so must be acknowledged. Clients mark content
// messages with an odd seqno; the type check keeps a misnumbered
// acknowledgement, container or status notification from being acked back.
func needsAck(seqNo int, typeID uint32) bool {
	if seqNo%2 == 0 {
		return false
	}
	switch typeID {
	case mt.MsgsAckTypeID, proto.MessageContainerTypeID, mt.MsgCopyTypeID, mt.MsgsAllInfoTypeID:
		return false
	}
	return true
}

type queuedAck struct {
	// readAhead is marked acknowledged once this entry is written. While
	// early is set the entry is still a prefetched receipt, which needs a
	// fresh key check first.
	readAhead           *readAheadReceipt
	early               bool
	messageID           int64
	rpcTypeID           uint32
	typeIDKnown         bool
	typeIDAuthoritative bool
}

// A prefetched frame can earn a receipt only under the admission that
// verified its MAC. Dispatch takes over from the timer under writeMu.
type readAheadAckAdmission struct {
	binding        *readAheadAckBinding
	messageID      int64
	authBinding    bool
	missingBinding bool
	// held is owned by the peer reader until the preceding hold clears, or, when
	// authBinding, until the frame's own wait ends.
	held []queuedAck
	// One per held entry. Owned by the peer reader until dispatch takes the frame.
	receipts []*readAheadReceipt
	// lapses is the newest msg_id of the changes behind authBinding, 0 when
	// age alone cannot end that hold.
	lapses int64
	// changes is what authBinding was judged from, kept so the reader can judge
	// it again once dispatch has the frame.
	changes *bodyChanges
	// inspection passes to dispatch what has been read out of the frame, and
	// with it the memory that holds.
	inspection *frameInspection
	// byID indexes receipts by msg_id. Built under writeMu once dispatch has
	// the frame, when receipts no longer change.
	byID map[int64]*readAheadReceipt
}

// receipt returns the frame's receipt for msgID, the first where a msg_id
// repeats, or nil.
func (a *readAheadAckAdmission) receipt(msgID int64) *readAheadReceipt {
	if a.byID == nil && len(a.receipts) > 0 {
		a.byID = make(map[int64]*readAheadReceipt, len(a.receipts))
		for _, r := range a.receipts {
			if _, ok := a.byID[r.messageID]; !ok {
				a.byID[r.messageID] = r
			}
		}
	}
	return a.byID[msgID]
}

// readAheadReceipt is the early acknowledgement of one msg_id under one
// admission, shared by every copy of that msg_id in flight.
type readAheadReceipt struct {
	binding      *readAheadAckBinding
	messageID    int64
	dispatching  bool        // guarded by writeMu
	due          bool        // guarded by writeMu
	acknowledged atomic.Bool // also read by the peer reader after a binding change
}

func (a *readAheadAckAdmission) acknowledged() bool {
	return slices.ContainsFunc(a.receipts, func(r *readAheadReceipt) bool {
		return r.acknowledged.Load()
	})
}

// containerAcks returns the ids of the content messages among a container's
// entries, so they are owed acknowledgement before the first one runs. An
// entry queued behind a slow one would otherwise go unacknowledged until its
// own turn.
func containerAcks(messages []proto.Message) []queuedAck {
	var acks []queuedAck
	for _, m := range messages {
		typeID, err := (&bin.Buffer{Buf: m.Body}).PeekID()
		if err != nil {
			continue
		}
		if needsAck(m.SeqNo, typeID) {
			acks = append(acks, queuedAck{messageID: m.ID, rpcTypeID: typeID, typeIDKnown: true})
		}
	}
	return acks
}

// frameAcks is containerAcks for a whole frame: it goes through the nested
// containers too, as far down as a frame is listed. A frame that nests deeper
// is held whole, so no copy behind it is acknowledged ahead of it. depth is
// that of messages.
func frameAcks(messages []proto.Message, depth int) []queuedAck {
	var acks []queuedAck
	for i, m := range messages {
		if !isContainer(m) {
			acks = append(acks, containerAcks(messages[i:i+1])...)
			continue
		}
		var nested proto.MessageContainer
		if depth >= listedContainerDepth || nested.Decode(&bin.Buffer{Buf: m.Body}) != nil {
			continue
		}
		acks = append(acks, frameAcks(nested.Messages, depth+1)...)
	}
	return acks
}

// queueAcks records msgIDs as owed an acknowledgement and arms the delayed
// flush if none is pending.
func (c *Conn) queueAcks(msgIDs ...int64) {
	acks := make([]queuedAck, 0, len(msgIDs))
	for _, id := range msgIDs {
		acks = append(acks, queuedAck{messageID: id})
	}
	c.queueAckRecords(nil, acks...)
}

func (c *Conn) queueRPCAck(req *Request, rpcTypeID uint32) {
	c.queueAckRecords(req.ackAdmission, queuedAck{
		messageID:           req.MsgID,
		rpcTypeID:           rpcTypeID,
		typeIDKnown:         true,
		typeIDAuthoritative: true,
	})
}

// queueInitialRPCAck records the top-level constructor before wrapper decoding.
// Dispatch replaces it with the authoritative leaf RPC constructor.
func (c *Conn) queueInitialRPCAck(req *Request, rpcTypeID uint32) {
	c.queueAckRecords(req.ackAdmission, queuedAck{messageID: req.MsgID, rpcTypeID: rpcTypeID, typeIDKnown: true})
}

func (c *Conn) queueAckRecords(admission *readAheadAckAdmission, acks ...queuedAck) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.queueAckRecordsLocked(admission, acks...)
}

func (c *Conn) queueAckRecordsLocked(admission *readAheadAckAdmission, acks ...queuedAck) {
	// The ordinary ACK of a prefetched request binds its queued copies too.
	if admission != nil {
		for i := range acks {
			if receipt := admission.receipt(acks[i].messageID); receipt != nil {
				acks[i].readAhead = receipt
			}
		}
	}
	c.queueAcksLocked(acks...)
	// Dispatch can claim a receipt while its flush is reading the key.
	// Once admitted, the ordinary ACK inherits that expired deadline.
	expired := false
	for _, ack := range acks {
		if receipt := ack.readAhead; receipt != nil && receipt.due && receipt.binding == c.ackBinding.Load() {
			receipt.due = false
			expired = true
		}
	}
	if expired && c.ackTimer != nil && c.ackTimer.Stop() {
		c.ackTimer.Reset(0)
	}
}

// The peer reader must not wait behind a stalled write. Check the binding
// again when its deferred enqueue gets the writer lock.
func (c *Conn) queueBoundAckRecords(keyID [8]byte, session int64, acks ...queuedAck) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.authKey.ID != keyID || c.sessionID != session {
		return
	}
	c.queueAcksLocked(acks...)
}

// claimReadAhead runs after the dispatch lookup so the timer can independently
// validate and send a receipt during the read. Under writeMu we either stop the
// send or return the binding it acknowledged for comparison before dispatch.
func (c *Conn) claimReadAhead(a *readAheadAckAdmission) *readAheadAckBinding {
	if a == nil {
		return nil
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	var acknowledged *readAheadAckBinding
	for _, receipt := range a.receipts {
		receipt.dispatching = true
		if receipt.acknowledged.Load() {
			acknowledged = receipt.binding
		}
	}
	return acknowledged
}

// queueAcksLocked updates the queue and its timer while writeMu is held.
func (c *Conn) queueAcksLocked(acks ...queuedAck) {
	if len(acks) == 0 || c.acksStopped.Load() {
		return
	}
	// A frame read ahead during an active RPC is queued on arrival and again
	// when it is dispatched; one entry is enough.
	for _, ack := range acks {
		if a := ack.readAhead; ack.early && (a.dispatching || a.binding != c.ackBinding.Load()) {
			continue
		}
		found := false
		for i := range c.pendingAcks {
			if c.pendingAcks[i].messageID == ack.messageID {
				// Read-ahead sees an outer wrapper, while dispatch resolves it to
				// the leaf RPC. A late read-ahead enqueue must not replace that ID.
				// Either record may carry the receipt, so the merged one keeps it.
				receipt := cmp.Or(c.pendingAcks[i].readAhead, ack.readAhead)
				early := c.pendingAcks[i].early && ack.early
				if !ack.early && c.pendingAcks[i].early ||
					ack.typeIDKnown && (!c.pendingAcks[i].typeIDKnown || ack.typeIDAuthoritative) {
					c.pendingAcks[i] = ack
				}
				c.pendingAcks[i].readAhead, c.pendingAcks[i].early = receipt, early
				found = true
				break
			}
		}
		if found {
			continue
		}
		if len(c.pendingAcks) >= maxMTProtoMessageIDs {
			break
		}
		c.pendingAcks = append(c.pendingAcks, ack)
	}
	if len(c.pendingAcks) > 0 && c.ackTimer == nil {
		c.ackTimer = time.AfterFunc(ackDelay, c.flushAcks)
	}
}

// answeredLocked drops msgID from the owed acknowledgements: the response
// being written for it acknowledges it. writeMu must be held.
func (c *Conn) answeredLocked(msgID int64) {
	for i, ack := range c.pendingAcks {
		if ack.messageID == msgID {
			c.pendingAcks = append(c.pendingAcks[:i], c.pendingAcks[i+1:]...)
			return
		}
	}
}

// flushAcks detaches one batch. Dispatched requests must be acknowledged
// before a potentially slow key read for the prefetched requests. Retirement
// waits for both writes as it would for a push.
func (c *Conn) flushAcks() {
	if !c.beginPush() {
		return
	}
	defer c.finishPush()
	ctx, cancel := c.boundedWriteContext(context.Background())
	defer cancel()

	c.writeMu.Lock()
	acks := c.pendingAcks
	c.pendingAcks = nil
	c.ackTimer = nil
	binding := c.ackBinding.Load()
	ordinary := acks[:0]
	var receipts []queuedAck
	for _, ack := range acks {
		if a := ack.readAhead; !ack.early {
			ordinary = append(ordinary, ack)
		} else if a.binding == binding {
			a.due = true
			if !a.dispatching {
				receipts = append(receipts, ack)
			}
		}
	}
	if !c.sendAcksAndUnlock(ctx, ordinary) || len(receipts) == 0 {
		return
	}

	// All candidates belong to the same admitted session. Dispatch may
	// claim any of them or replace the binding while the store is reading.
	checkCtx, stop := context.WithTimeout(ctx, c.writeTimeout)
	current, found, err := resolveAuthKey(checkCtx, binding.keys, binding.key.ID, binding.pendingLifetime)
	// A store can come back past the deadline and report no error.
	lookupErr := cmp.Or(err, checkCtx.Err())
	var failed string
	switch {
	case lookupErr != nil:
		failed = "auth key lookup failed"
	case !found:
		failed = "auth key missing"
	case !binding.matches(current):
		failed = "auth key changed"
	}
	stop()
	if lookupErr != nil && ctx.Err() == nil {
		c.log.Warn("read-ahead ACK auth key lookup failed", "error", safeRPCErrorName(lookupErr))
	}
	suppressed := func(reason string) {
		c.log.Debug("suppressed read-ahead ACK", "reason", reason,
			"msg_id", receipts[0].messageID, "receipts", len(receipts))
	}
	if failed != "" {
		suppressed(failed)
		return
	}

	c.writeMu.Lock()
	if binding != c.ackBinding.Load() {
		c.writeMu.Unlock()
		suppressed("binding moved")
		return
	}
	if c.temporaryKeyExpired() {
		c.writeMu.Unlock()
		suppressed("temporary key expired")
		return
	}
	ready := receipts[:0]
	for _, ack := range receipts {
		if !ack.readAhead.dispatching {
			ready = append(ready, ack)
		}
	}
	c.sendAcksAndUnlock(ctx, ready)
}

// sendAcksAndUnlock consumes writeMu and reports whether the flush can continue.
func (c *Conn) sendAcksAndUnlock(ctx context.Context, acks []queuedAck) bool {
	if c.acksStopped.Load() || c.closeSource.Load() != closeSourceUnknown || ctx.Err() != nil {
		c.writeMu.Unlock()
		return false
	}
	if len(acks) == 0 {
		c.writeMu.Unlock()
		return true
	}
	ids := make([]int64, len(acks))
	typeIDs := make([]uint32, 0, len(acks))
	seenTypeIDs := make(map[uint32]struct{}, len(acks))
	for i, ack := range acks {
		ids[i] = ack.messageID
		if !ack.typeIDKnown {
			continue
		}
		if _, exists := seenTypeIDs[ack.rpcTypeID]; exists {
			continue
		}
		seenTypeIDs[ack.rpcTypeID] = struct{}{}
		typeIDs = append(typeIDs, ack.rpcTypeID)
	}
	var b bin.Buffer
	if err := (&mt.MsgsAck{MsgIDs: ids}).Encode(&b); err != nil {
		c.writeMu.Unlock()
		c.log.Error("encode msgs_ack", "err", err)
		return false
	}
	err := c.sendLocked(ctx, proto.MessageFromServer, &b)
	if err == nil {
		for _, ack := range acks {
			if ack.readAhead != nil {
				ack.readAhead.due = false
				ack.readAhead.acknowledged.Store(true)
			}
		}
	}
	c.writeMu.Unlock()
	if err == nil {
		attrs := []any{"operation", "msgs_ack"}
		if len(typeIDs) == 1 {
			attrs = append(attrs, "rpc_type_id", typeIDs[0])
		} else if len(typeIDs) > 1 {
			attrs = append(attrs, "rpc_type_ids", typeIDs)
		}
		c.log.Debug("server operation succeeded", attrs...)
		return true
	}
	if c.ackFailed != nil {
		c.ackFailed(err, typeIDs)
	}
	if closeErr := c.closeAfterSendFailure(err); closeErr != nil && !isDisconnect(closeErr) {
		c.log.Info("close connection after failed msgs_ack", "err", closeErr)
	}
	return false
}

// Published only after admission. Owner, key and session changes invalidate
// the pointer, even if a later frame restores the same values.
type readAheadAckBinding struct {
	key             crypto.AuthKey
	authorizationID int64
	userID          int64
	session         int64
	keyKind         AuthKeyKind
	oldestMsgTime   func() time.Time
	keys            AuthKeyStore
	pendingLifetime time.Duration
	// answered outlives this admission: registering the socket replaces the
	// binding but not the replay cache.
	answered *answeredRequests
}

func (b *readAheadAckBinding) matches(r AuthKeyResolution) bool {
	return b.key == r.key && b.authorizationID == AuthKeyIDInt64(r.AuthorizationKeyID()) && b.userID == r.userID
}

// admitAckBinding publishes the reader's admission unless one is current.
func (c *Conn) admitAckBinding(s *Server) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.ackBinding.Load() != nil {
		return
	}
	// The reader reclassifies queued frames under the new admission. An
	// obsolete receipt for the same ID would mask its replacement.
	c.pendingAcks = slices.DeleteFunc(c.pendingAcks, func(ack queuedAck) bool {
		return ack.early
	})
	c.ackBinding.Store(&readAheadAckBinding{
		key: c.authKey, authorizationID: c.AuthKeyID(), userID: c.owner, session: c.sessionID,
		keyKind: c.keyKind(), oldestMsgTime: s.oldestExecutableMsgTime,
		keys: s.keys, pendingLifetime: s.pendingLoginLifetime,
		answered: c.rpcReplay.answeredIn(c.authKey.IntID(), c.sessionID),
	})
}

// frameHold keeps later acknowledgements back while a request in the admitted
// frame can still change the authorization.
type frameHold struct {
	session int64
	pending heldChanges // guarded by writeMu
	// nested lists, per nested container by the first byte of its body, the
	// changes inside it that may still run. Guarded by writeMu.
	nested map[*byte][]int64
	// kept is set once a change may have taken effect, or when the frame's
	// changes cannot be listed. Guarded by writeMu.
	kept bool
	// unlisted is set when the frame's changes cannot all be listed, so any of
	// its requests may be one.
	unlisted bool
	released atomic.Bool // read by the peer reader, which must not take writeMu
	// lapses is the newest pending msg_id while no pending change runs, else 0.
	// Once it is too old to execute, so are the others. Read by the peer reader.
	lapses        atomic.Int64
	oldestMsgTime func() time.Time
	// waiting is the container entries dispatch has not taken up that are still
	// unacknowledged, one level per open container with the innermost last, so
	// that reading from the last level back follows socket order. admission is
	// what they are acknowledged under. Guarded by writeMu.
	waiting   [][]proto.Message
	admission *readAheadAckAdmission
	// waitingLapse is the msg_id of the oldest change that waiting or blocked
	// acknowledgements stop at until it grows too old, else 0. Read by the peer
	// reader.
	waitingLapse atomic.Int64
	// blocked is the acknowledgement of the change dispatch holds behind
	// concurrent requests, owed once it can no longer run. Guarded by writeMu.
	blocked *queuedAck
}

// active returns h while it still holds acknowledgements, else nil.
func (h *frameHold) active() *frameHold {
	if h == nil || h.released.Load() {
		return nil
	}
	// Reload after sampling the clock: dispatch may have taken up a change in
	// between, before it grew too old.
	if msgID := h.lapses.Load(); msgID != 0 && msgIDTime(msgID).Before(h.oldestMsgTime()) && h.lapses.Load() == msgID {
		return nil
	}
	return h
}

// updateLapseLocked publishes lapses after pending or kept changed.
func (h *frameHold) updateLapseLocked() {
	var newest int64
	if !h.kept && h.pending.running == 0 {
		newest = h.pending.newest()
	}
	h.lapses.Store(newest)
}

// holdFrameAcks returns the hold of an admitted frame, nil when nothing in it
// can change the authorization. It judges them under writeMu so that no answer
// falls between reading the answered requests and publishing the hold.
func (c *Conn) holdFrameAcks(req *Request, allowReCaptcha bool, oldestMsgTime func() time.Time) *frameHold {
	// Listing inflates, so it stays outside writeMu.
	changes := req.inspection().list(req.Buf, req.MsgID, 0, allowReCaptcha)
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	hold := &frameHold{session: c.sessionID, oldestMsgTime: oldestMsgTime, admission: req.ackAdmission}
	hold.unlisted = changes.judge(c.AuthKeyID(), req.KeyKind, c.signUpClosed, oldestMsgTime(),
		c.rpcReplay.answeredIn(c.authKey.IntID(), c.sessionID),
		hold.pending.add)
	hold.kept = hold.unlisted
	hold.updateLapseLocked()
	if !hold.kept && len(hold.pending.byID) == 0 {
		hold = nil
	}
	c.frameHold = hold
	return hold
}

// mayChangeLocked reports whether request msgID can still change the
// authorization. writeMu must be held.
func (h *frameHold) mayChangeLocked(msgID int64) bool {
	return h.unlisted || h.pending.byID[msgID] != nil
}

// eligibleLocked returns how many leading entries of a container are ahead of
// any request that can still change the authorization. When that stops at one
// whose age can end the wait, lapses is its msg_id, else 0. writeMu must be held.
func (h *frameHold) eligibleLocked(messages []proto.Message) (n int, lapses int64) {
	if h.released.Load() {
		return len(messages), 0
	}
	oldest := h.oldestMsgTime()
	for i, m := range messages {
		if blocks, lapses := h.blocksLocked(m, oldest); blocks {
			return i, lapses
		}
	}
	return len(messages), 0
}

// blocksLocked reports whether entry m is, or as a nested container carries, a
// request that can still change the authorization.
func (h *frameHold) blocksLocked(m proto.Message, oldest time.Time) (bool, int64) {
	if h.unlisted {
		return true, 0
	}
	if !isContainer(m) {
		return h.runnableLocked(m.ID, oldest)
	}
	// Every answer ahead of the container asks again, so it is opened once.
	key := &m.Body[0]
	changes, ok := h.nested[key]
	if !ok {
		if changes, ok = h.changesWithin(m, nil); !ok {
			return true, 0
		}
		if h.nested == nil {
			h.nested = make(map[*byte][]int64)
		}
	}
	// One that can no longer run never can again.
	for ; len(changes) > 0; changes = changes[1:] {
		if runnable, lapses := h.runnableLocked(changes[0], oldest); runnable {
			h.nested[key] = changes
			return true, lapses
		}
	}
	// The walk passes it now, so it is not asked about again.
	delete(h.nested, key)
	return false, 0
}

// changesWithin appends the held changes inside nested container m to ids, and
// reports false when it cannot be opened.
func (h *frameHold) changesWithin(m proto.Message, ids []int64) ([]int64, bool) {
	var container proto.MessageContainer
	if err := container.Decode(&bin.Buffer{Buf: m.Body}); err != nil {
		return ids, false
	}
	for _, inner := range container.Messages {
		if isContainer(inner) {
			var ok bool
			if ids, ok = h.changesWithin(inner, ids); !ok {
				return ids, false
			}
		} else if h.pending.byID[inner.ID] != nil {
			ids = append(ids, inner.ID)
		}
	}
	return ids, true
}

func isContainer(m proto.Message) bool {
	typeID, err := (&bin.Buffer{Buf: m.Body}).PeekID()
	return err == nil && typeID == proto.MessageContainerTypeID
}

// runnableLocked reports whether request msgID can still change the
// authorization: one older than oldest is refused unexecuted, unless dispatch
// has already started it. lapses is msgID when its age can end that, else 0.
func (h *frameHold) runnableLocked(msgID int64, oldest time.Time) (runnable bool, lapses int64) {
	if h.unlisted {
		return true, 0
	}
	switch change, ok := h.pending.byID[msgID]; {
	case !ok:
		return false, 0
	case change.running || oldest.IsZero():
		return true, 0
	case !msgIDTime(msgID).Before(oldest):
		return true, msgID
	default:
		return false, 0
	}
}

// earlierLapse returns the lapse that comes first, where 0 is none.
func earlierLapse(a, b int64) int64 {
	if a == 0 || (b != 0 && b < a) {
		return b
	}
	return a
}

// queueContainerAcks acknowledges ahead of their turn the entries of the
// container sent as wrapperID that no change holds back. A hold keeps the rest,
// to acknowledge them once the changes ahead are refused.
func (c *Conn) queueContainerAcks(admission *readAheadAckAdmission, wrapperID int64, messages []proto.Message) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	hold := c.frameHold
	if hold == nil {
		c.queueAckRecordsLocked(admission, containerAcks(messages)...)
		return
	}
	// A nested container gives up its place to its entries in one step, so
	// nothing behind it is released in between.
	hold.takeFrontLocked(wrapperID)
	if len(messages) > 0 {
		hold.waiting = append(hold.waiting, messages)
	}
	c.releaseWaitingLocked(hold)
}

// takeFrontLocked removes entry msgID from the waiting ones if it is next, and
// reports whether it was.
func (h *frameHold) takeFrontLocked(msgID int64) bool {
	if len(h.waiting) == 0 {
		return false
	}
	level := &h.waiting[len(h.waiting)-1]
	if (*level)[0].ID != msgID {
		return false
	}
	if *level = (*level)[1:]; len(*level) == 0 {
		h.waiting = h.waiting[:len(h.waiting)-1]
	}
	return true
}

// releaseWaitingLocked acknowledges what waits on the hold and nothing holds
// back any more. writeMu must be held.
func (c *Conn) releaseWaitingLocked(h *frameHold) {
	var acks []queuedAck
	var lapses int64
	oldest := h.oldestMsgTime()
	// Dispatch has taken this one up, so only whether it can still run matters.
	if h.blocked != nil {
		if runnable, at := h.runnableLocked(h.blocked.messageID, oldest); runnable {
			lapses = at
		} else {
			acks = append(acks, *h.blocked)
			h.blocked = nil
		}
	}
	// A change dispatch has taken up is ahead of every waiting entry.
	ahead := h.pending.running > 0
	for msgID := range h.pending.taken {
		if runnable, at := h.runnableLocked(msgID, oldest); runnable {
			ahead, lapses = true, earlierLapse(lapses, at)
		} else {
			delete(h.pending.taken, msgID)
		}
	}
	for !ahead && len(h.waiting) > 0 {
		level := &h.waiting[len(h.waiting)-1]
		n, at := h.eligibleLocked(*level)
		acks = append(acks, containerAcks((*level)[:n])...)
		if *level = (*level)[n:]; len(*level) > 0 {
			lapses = earlierLapse(lapses, at)
			break
		}
		h.waiting = h.waiting[:len(h.waiting)-1]
	}
	c.queueAckRecordsLocked(h.admission, acks...)
	h.waitingLapse.Store(lapses)
	if lapses != 0 {
		// The reader schedules the expiry.
		c.signalAnswer()
	}
}

// releaseLapsed acknowledges the waiting entries of h that a change now too old
// to execute held back.
func (c *Conn) releaseLapsed(h *frameHold) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.frameHold == h {
		c.releaseWaitingLocked(h)
	}
}

// ackBeforeBarrier acknowledges a request dispatch is about to hold behind
// concurrent ones, and reports whether it did. One that can still change the
// authorization is left to the hold, which acknowledges it should that end.
func (c *Conn) ackBeforeBarrier(req *Request, rpcTypeID uint32) bool {
	ack := queuedAck{messageID: req.MsgID, rpcTypeID: rpcTypeID, typeIDKnown: true}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if hold := c.frameHold; hold != nil && hold.mayChangeLocked(req.MsgID) {
		hold.blocked = &ack
		c.releaseWaitingLocked(hold)
		return false
	}
	c.queueAckRecordsLocked(req.ackAdmission, ack)
	return true
}

// leaveBarrier reports whether the hold acknowledged the request it was left
// with while dispatch waited.
func (c *Conn) leaveBarrier() bool {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	hold := c.frameHold
	if hold == nil {
		return false
	}
	acknowledged := hold.blocked == nil
	hold.blocked = nil
	return acknowledged
}

// takeContainerEntry reports whether the entry dispatch is taking up has been
// acknowledged. One still waiting is left for dispatch to acknowledge. A nested
// container stays in place until its entries replace it.
func (c *Conn) takeContainerEntry(msgID int64) bool {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	hold := c.frameHold
	if hold == nil {
		return true
	}
	hold.pending.take(msgID)
	if n := len(hold.waiting); n > 0 && isContainer(hold.waiting[n-1][0]) {
		return true
	}
	return !hold.takeFrontLocked(msgID)
}

// holdAdoptedChanges judges the frame again under the identity a bind of its own
// gave the connection: an unbound temporary key can only bind, while the key it
// adopted can also sign in, sign out and reset.
func (c *Conn) holdAdoptedChanges(req *Request, oldestMsgTime func() time.Time) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	hold := c.frameHold
	if hold == nil || hold.session != req.SessionID {
		return
	}
	// The frame was listed on admission, and whether it could be listed in full
	// does not depend on the key.
	req.inspection().changes.judge(c.AuthKeyID(), c.keyKind(), c.signUpClosed, oldestMsgTime(),
		c.rpcReplay.answeredIn(c.authKey.IntID(), c.sessionID),
		func(change authorizationChange) {
			if !hold.mayChangeLocked(change.msgID) {
				hold.pending.add(change)
			}
		})
	hold.nested = nil
	hold.updateLapseLocked()
}

// startHeldChange keeps the hold past the msg_id window once dispatch takes up
// a change it holds for.
func (c *Conn) startHeldChange(req *Request) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	hold := c.frameHold
	if hold == nil || hold.session != req.SessionID {
		return
	}
	hold.pending.start(req.MsgID)
	hold.updateLapseLocked()
}

// settleHeldLocked applies one request's outcome to the admitted frame's hold.
// An empty result means the request changed no authorization without having
// failed: it got no rpc_result, or one that binds nothing. A refused request
// changes nothing either, nor does one waiting on a request that failed.
// writeMu must be held.
func (c *Conn) settleHeldLocked(session, msgID int64, result RPCResultClass) {
	hold := c.frameHold
	if hold == nil || hold.released.Load() || hold.session != session {
		return
	}
	failed := result != "" && result != RPCResultSuccess
	if failed {
		hold.pending.removeDependents(msgID)
	}
	if hold.pending.byID[msgID] != nil {
		switch result {
		case "", RPCResultInvalidRequest, RPCResultUnauthenticated, RPCResultUnauthorized, RPCResultRateLimited:
			hold.pending.remove(msgID)
		default:
			// It succeeded, asked for the password or may have committed
			// before failing.
			hold.kept = true
		}
	}
	hold.updateLapseLocked()
	if !hold.kept && len(hold.pending.byID) == 0 {
		hold.released.Store(true)
	}
	c.releaseWaitingLocked(hold)
	// Even a hold that stays may now lapse by age, which the reader schedules.
	c.signalAnswer()
}

// releaseUnanswered records a request refused without an rpc_result.
func (c *Conn) releaseUnanswered(req *Request) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.settleHeldLocked(req.SessionID, req.MsgID, "")
}

// signalAnswer wakes the peer reader without waiting for it.
func (c *Conn) signalAnswer() {
	select {
	case c.answerSignal <- struct{}{}:
	default:
	}
}

// Only the reader can release these receipts, in socket order. Keep the
// binding even for non-content frames: they can switch sessions too. The
// admission carries inspection, what has been read out of the frame so far (nil
// at first), to the next classification and on to dispatch.
func (c *Conn) classifyReadAheadAcks(frame []byte, binding *readAheadAckBinding, allowReCaptcha bool, inspection *frameInspection) *readAheadAckAdmission {
	if inspection == nil {
		inspection = newFrameInspection()
	}
	unclassified := &readAheadAckAdmission{authBinding: true, inspection: inspection}
	if binding == nil {
		return unclassified
	}
	encrypted := &crypto.EncryptedMessage{}
	if err := encrypted.DecodeWithoutCopy(&bin.Buffer{Buf: frame}); err != nil || binding.key.ID != encrypted.AuthKeyID {
		return unclassified
	}
	msg, err := c.cipher.Decrypt(binding.key, encrypted)
	if err != nil || msg.SessionID != binding.session {
		return unclassified
	}
	admission := &readAheadAckAdmission{binding: binding, messageID: msg.MessageID, inspection: inspection}
	body := &bin.Buffer{Buf: msg.Data()}
	typeID, err := body.PeekID()
	if err != nil {
		return admission
	}
	changes := inspection.list(body, msg.MessageID, 0, allowReCaptcha)
	if binds, newest := changes.newest(binding.authorizationID, binding.keyKind, c.signUpClosed,
		binding.oldestMsgTime(), binding.answered); binds {
		// A copy: the listing must not keep the frame's inflated bodies alive.
		listed := *changes
		admission.authBinding, admission.lapses, admission.changes = true, newest, &listed
		// The frame's own receipts are listed too: its wait can end once
		// dispatch has taken it and before dispatch admits it. A queued frame
		// is judged again after every answer, so they are listed once.
		if inspection.own == nil || inspection.own.binding != binding {
			own := &readAheadAckAdmission{binding: binding}
			own.listReceipts(msg.MessageID, msg.SeqNo, typeID, body)
			inspection.own = own
		}
		admission.held, admission.receipts = inspection.own.held, inspection.own.receipts
		return admission
	}
	admission.listReceipts(msg.MessageID, msg.SeqNo, typeID, body)
	return admission
}

// listReceipts gives each content message of a frame the receipt it may be
// acknowledged with ahead of dispatch.
func (a *readAheadAckAdmission) listReceipts(msgID int64, seqNo int32, typeID uint32, body *bin.Buffer) {
	if typeID == proto.MessageContainerTypeID {
		var container proto.MessageContainer
		if err := container.Decode(body); err != nil {
			return
		}
		a.held = frameAcks(container.Messages, 1)
	} else if needsAck(int(seqNo), typeID) {
		a.held = []queuedAck{{messageID: msgID, rpcTypeID: typeID, typeIDKnown: true}}
	}
	for i := range a.held {
		receipt := &readAheadReceipt{binding: a.binding, messageID: a.held[i].messageID}
		a.held[i].readAhead, a.held[i].early = receipt, true
		a.receipts = append(a.receipts, receipt)
	}
}

// stillHeld judges a frame dispatch has taken, but not yet admitted, again: a
// request it waits on may have failed since. It returns what the hold lapses on.
func (c *Conn) stillHeld(a *readAheadAckAdmission) (bool, int64) {
	b := a.binding
	return a.changes.newest(b.authorizationID, b.keyKind, c.signUpClosed, b.oldestMsgTime(), b.answered)
}

// stopAcks ends acknowledgement for a connection that has stopped serving, so
// a flush still armed writes nothing to the closed socket.
func (c *Conn) stopAcks() {
	c.acksStopped.Store(true)
}
