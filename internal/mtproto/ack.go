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
	held           []queuedAck // owned by the peer reader until the preceding hold clears
	// One per held entry. Owned by the peer reader until dispatch takes the frame.
	receipts []*readAheadReceipt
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

// containerAcks returns the ids of the content messages in container, so a
// whole container is owed acknowledgement before its first entry runs. An
// entry queued behind a slow one would otherwise go unacknowledged until its
// own turn.
func containerAcks(container *proto.MessageContainer) []queuedAck {
	var acks []queuedAck
	for _, m := range container.Messages {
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
	// The ordinary ACK of a prefetched request binds its queued copies too.
	if admission != nil {
		for i := range acks {
			if j := slices.IndexFunc(admission.receipts, func(r *readAheadReceipt) bool {
				return r.messageID == acks[i].messageID
			}); j >= 0 {
				acks[i].readAhead = admission.receipts[j]
			}
		}
	}
	c.queueAcksLocked(acks...)
	// Dispatch can claim a receipt while its flush is reading the key.
	// Once admitted, the ordinary ACK inherits that expired deadline.
	if admission == nil {
		return
	}
	expired := false
	for _, receipt := range admission.receipts {
		if receipt.due && receipt.binding == c.ackBinding.Load() {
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
// being written for it acknowledges it, so its queued copies are bound as by a
// sent ACK. writeMu must be held.
func (c *Conn) answeredLocked(msgID int64) {
	for i, ack := range c.pendingAcks {
		if ack.messageID == msgID {
			if ack.readAhead != nil {
				ack.readAhead.acknowledged.Store(true)
			}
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
	valid := err == nil && checkCtx.Err() == nil && found && binding.matches(current)
	stop()
	if err != nil && ctx.Err() == nil {
		c.log.Info("read-ahead ACK auth key lookup failed", "error", safeRPCErrorName(err))
	}
	if !valid {
		return
	}

	c.writeMu.Lock()
	if binding != c.ackBinding.Load() || c.temporaryKeyExpired() {
		c.writeMu.Unlock()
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
}

func (b *readAheadAckBinding) matches(r AuthKeyResolution) bool {
	return b.key == r.key && b.authorizationID == AuthKeyIDInt64(r.AuthorizationKeyID()) && b.userID == r.userID
}

// admitAckBinding reports whether the reader has a new admission to use.
func (c *Conn) admitAckBinding(s *Server) bool {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.ackBinding.Load() != nil {
		return false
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
	})
	return true
}

// Only the reader can release these receipts, in socket order. Keep the
// binding even for non-content frames: they can switch sessions too.
func (c *Conn) classifyReadAheadAcks(frame []byte, binding *readAheadAckBinding, allowReCaptcha bool) *readAheadAckAdmission {
	if binding == nil {
		return &readAheadAckAdmission{authBinding: true}
	}
	encrypted := &crypto.EncryptedMessage{}
	if err := encrypted.DecodeWithoutCopy(&bin.Buffer{Buf: frame}); err != nil || binding.key.ID != encrypted.AuthKeyID {
		return &readAheadAckAdmission{authBinding: true}
	}
	msg, err := c.cipher.Decrypt(binding.key, encrypted)
	if err != nil || msg.SessionID != binding.session {
		return &readAheadAckAdmission{authBinding: true}
	}
	admission := &readAheadAckAdmission{binding: binding, messageID: msg.MessageID}
	body := &bin.Buffer{Buf: msg.Data()}
	if _, err := body.PeekID(); err != nil {
		return admission
	}
	if requestBindsAuthorizationAtMessage(body, binding.authorizationID, msg.MessageID, 0, allowReCaptcha,
		c.signUpClosed, binding.keyKind, binding.oldestMsgTime()) {
		admission.authBinding = true
		return admission
	}
	admission.held = frameAcks(msg.MessageID, int(msg.SeqNo), body)
	for i := range admission.held {
		receipt := &readAheadReceipt{binding: binding, messageID: admission.held[i].messageID}
		admission.held[i].readAhead, admission.held[i].early = receipt, true
		admission.receipts = append(admission.receipts, receipt)
	}
	return admission
}

// frameAcks returns the content messages a frame carries without consuming body.
func frameAcks(messageID int64, seqNo int, body *bin.Buffer) []queuedAck {
	b := &bin.Buffer{Buf: body.Buf}
	typeID, err := b.PeekID()
	if err != nil {
		return nil
	}
	if typeID == proto.MessageContainerTypeID {
		var container proto.MessageContainer
		if err := container.Decode(b); err != nil {
			return nil
		}
		return containerAcks(&container)
	}
	if !needsAck(seqNo, typeID) {
		return nil
	}
	return []queuedAck{{messageID: messageID, rpcTypeID: typeID, typeIDKnown: true}}
}

// dispatchAckAdmission gives a frame the reader did not admit under binding,
// such as the first on a socket or the first of a session, the receipts that
// bind its later copies. Dispatch already owns them, so none is sent early.
func dispatchAckAdmission(binding *readAheadAckBinding, req *Request) *readAheadAckAdmission {
	admission := &readAheadAckAdmission{binding: binding, messageID: req.MsgID}
	for _, ack := range frameAcks(req.MsgID, req.seqNo, req.Buf) {
		admission.receipts = append(admission.receipts, &readAheadReceipt{
			binding: binding, messageID: ack.messageID, dispatching: true,
		})
	}
	return admission
}

// stopAcks ends acknowledgement for a connection that has stopped serving, so
// a flush still armed writes nothing to the closed socket.
func (c *Conn) stopAcks() {
	c.acksStopped.Store(true)
}
