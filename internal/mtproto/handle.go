package mtproto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tgerr"
)

// errInternalRPC is the error a timed-out request is answered with. It is
// deliberately indistinguishable from any other transient failure: a deadline
// must not become a new observable outcome class on any path, least of all the
// download path, where an entitled download of an erased file and a download
// of a file that never existed have to stay identical.
var errInternalRPC = tgerr.New(500, "INTERNAL")

var errServerDraining = errors.New("server is draining")

const maxMTProtoMessageIDs = 8192

type requestFailureCause string

const (
	requestFailureHandlerError      requestFailureCause = "handler_error"
	requestFailureResponseEncoding  requestFailureCause = "response_encoding"
	requestFailureResponseWrite     requestFailureCause = "response_write"
	requestFailureDeadline          requestFailureCause = "deadline"
	requestFailureCanceled          requestFailureCause = "canceled"
	requestFailureTransport         requestFailureCause = "transport"
	requestFailureRPCError          requestFailureCause = "rpc_error"
	requestFailureRequestProcessing requestFailureCause = "request_processing"
	requestFailureDecode            requestFailureCause = "request_decode"
	requestFailureDecrypt           requestFailureCause = "request_decrypt"
	requestFailureBeforeDispatch    requestFailureCause = "before_dispatch"
	requestFailureSessionCreated    requestFailureCause = "session_created_write"
	requestFailurePendingLoginStore requestFailureCause = "pending_login_store"
	requestFailureValidation        requestFailureCause = "request_validation"
	requestFailureUnknownMethod     requestFailureCause = "unknown_method"
	requestFailureOther             requestFailureCause = "other"
)

type requestFailureCauseError struct {
	cause requestFailureCause
	err   error
}

func (e *requestFailureCauseError) Error() string { return e.err.Error() }

func (e *requestFailureCauseError) Unwrap() error { return e.err }

func markRequestFailureCause(cause requestFailureCause, err error) error {
	if err == nil {
		return nil
	}
	if cause == requestFailureHandlerError {
		if existing, ok := errors.AsType[*requestFailureCauseError](err); ok && existing != nil {
			return err
		}
	}
	return &requestFailureCauseError{cause: cause, err: err}
}

// A client msg_id carries the time it was created. One older than
// msgIDMaxPast or newer than msgIDMaxFuture against server time is refused
// unexecuted, which bounds how long a captured frame can be replayed.
const (
	msgIDMaxPast   = 300 * time.Second
	msgIDMaxFuture = 30 * time.Second

	// badMsgIDTooHigh is the bad_msg_notification code for a msg_id too far
	// ahead of server time; too old ones get badMsgIDTooLow.
	badMsgIDTooHigh = 17
)

// checkMsgIDTimeByDefault is cleared only by this package's tests, whose
// scripted frames carry fixed msg_ids from 1970.
var checkMsgIDTimeByDefault = true

// msgIDTimeError returns the bad_msg_notification code for a client msg_id
// outside the time window around now, or 0 when it is inside.
func msgIDTimeError(msgID int64, now time.Time) int {
	sent := msgIDTime(msgID)
	switch {
	case sent.Before(now.Add(-msgIDMaxPast)):
		return badMsgIDTooLow
	case sent.After(now.Add(msgIDMaxFuture)):
		return badMsgIDTooHigh
	default:
		return 0
	}
}

// oldestExecutableMsgTime is the earliest msg_id time still executed, or zero
// when msg_id time is not checked.
func (s *Server) oldestExecutableMsgTime() time.Time {
	if !s.checkMsgIDTime {
		return time.Time{}
	}
	return s.clock.Now().Add(-msgIDMaxPast)
}

func msgIDTime(msgID int64) time.Time {
	// The upper 32 bits are Unix seconds and the lower 32 a binary fraction.
	frac := time.Duration((uint64(uint32(msgID)) * uint64(time.Second)) >> 32) //nolint:gosec // bounded by one second
	return time.Unix(msgID>>32, int64(frac))
}

type rpcRequestError struct {
	method        string
	typeID        uint32
	typeIDKnown   bool
	requestID     int64
	errorCategory RPCResultClass
	cause         requestFailureCause
	err           error
}

func (e *rpcRequestError) Error() string { return "RPC request failed: " + e.err.Error() }

func (e *rpcRequestError) Unwrap() error { return e.err }

func requestFailureContext(req *Request, err error) *rpcRequestError {
	method := UnknownRPCMethod
	var typeID uint32
	typeIDKnown := false
	var requestID int64
	if req != nil {
		method = sanitizeRPCMethod(requestRPCMethod(req))
		typeID = req.rpcTypeID
		typeIDKnown = req.rpcTypeIDSet
		if method == UnknownRPCMethod && req.rpcLogMethod != "" {
			method = sanitizeRPCMethod(req.rpcLogMethod)
		}
		requestID = req.MsgID
	}
	return &rpcRequestError{
		method:        method,
		typeID:        typeID,
		typeIDKnown:   typeIDKnown,
		requestID:     requestID,
		errorCategory: requestRPCResult(req, err),
		cause:         classifyRequestFailure(req, err),
		err:           err,
	}
}

func classifyRequestFailure(req *Request, err error) requestFailureCause {
	if cause, ok := errors.AsType[*requestFailureCauseError](err); ok && cause != nil {
		return cause.cause
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return requestFailureDeadline
	case errors.Is(err, context.Canceled):
		return requestFailureCanceled
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrClosedPipe), errors.Is(err, net.ErrClosed):
		return requestFailureTransport
	case errors.Is(err, errRequestHandlingFailure):
		return requestFailureRequestProcessing
	}
	if rpcErr, ok := errors.AsType[*tgerr.Error](err); ok && rpcErr != nil {
		return requestFailureRPCError
	}
	if req != nil && requestRPCMethod(req) != UnknownRPCMethod {
		return requestFailureHandlerError
	}
	if req != nil {
		return requestFailureRequestProcessing
	}
	return requestFailureOther
}

func (e *rpcRequestError) logAttrs() []any {
	attrs := []any{
		"rpc_method", e.method,
		"request_id", e.requestID,
		"error_category", string(e.errorCategory),
		"cause", string(e.cause),
		"error", safeRPCErrorName(e.err),
	}
	if e.method == UnknownRPCMethod && e.typeIDKnown {
		attrs = append(attrs, "rpc_type_id", e.typeID)
	}
	return withSafeRPCErrorCode(attrs, e.err)
}

func safeRPCErrorName(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrClosedPipe), errors.Is(err, net.ErrClosed):
		return "transport"
	}
	if cause, ok := errors.AsType[*requestFailureCauseError](err); ok && cause != nil && cause.cause == requestFailureTransport {
		return "transport"
	}
	if rpcErr, ok := errors.AsType[*tgerr.Error](err); ok && rpcErr != nil {
		return "rpc"
	}
	return "internal"
}

func withSafeRPCErrorCode(attrs []any, err error) []any {
	if rpcErr, ok := errors.AsType[*tgerr.Error](err); ok {
		return append(attrs, "rpc_error_code", rpcErr.Code)
	}
	return attrs
}

func wrapRPCRequestFailure(req *Request, err error) error {
	if err == nil {
		return nil
	}
	if existing, ok := errors.AsType[*rpcRequestError](err); ok && existing != nil {
		return err
	}
	return requestFailureContext(req, err)
}

type rpcAdmission struct {
	ctx     context.Context
	release func()
	cancel  context.CancelFunc
	refs    atomic.Int32
}

func (a *rpcAdmission) retain() func() {
	for refs := a.refs.Load(); refs > 0; refs = a.refs.Load() {
		if a.refs.CompareAndSwap(refs, refs+1) {
			var once sync.Once
			return func() { once.Do(a.finish) }
		}
	}
	return nil
}

func (a *rpcAdmission) finish() {
	refs := a.refs.Add(-1)
	if refs < 0 {
		panic("rpc admission reference count underflow")
	}
	if refs != 0 {
		return
	}
	if a.cancel != nil {
		a.cancel()
	}
	if a.release != nil {
		a.release()
	}
}

func (s *Server) admitRPC(ctx context.Context) (*rpcAdmission, bool) {
	release, admitted := s.shutdown.admitRPC()
	if !admitted {
		return nil, false
	}
	rpcCtx := ctx
	var cancel context.CancelFunc
	if s.rpcDeadline > 0 {
		rpcCtx, cancel = context.WithTimeout(ctx, s.rpcDeadline)
	}
	admission := &rpcAdmission{ctx: rpcCtx, release: release, cancel: cancel}
	admission.refs.Store(1)
	return admission, true
}

// rpcHandle decrypts an encrypted MTProto frame on an established session and
// dispatches its contents. The connection's auth key must already be set to the
// key matching the frame's auth key ID, and userID is the user bound to that key
// (0 when unbound), resolved by the caller in the same lookup as the key.
// provisional is true when the session is username-mode with no verifier.
// clientAddr is the peer address of the socket the frame arrived on.
//
// slot is the connection's place in the pre-auth bounds, cleared here and
// nowhere else. Clearing is idempotent, so every frame after the first passes a
// slot already given back; it is nil for a connection that was never accepted
// through a listener.
// beforeDispatch runs after the frame's MAC verifies but before any response or
// handler side effect. The serving loop uses it to reserve the unbound-key hold
// before auth.signIn can mark the connection pending, and to admit a signed-in
// socket before its request is executed or answered.
func (s *Server) rpcHandle(ctx context.Context, c *Conn, b *bin.Buffer, userID int64, provisional bool, clientAddr netip.Addr, slot *preAuthSlot, ackAdmission *readAheadAckAdmission, handler Handler, beforeDispatch func(msgID int64) error) error {
	m := &crypto.EncryptedMessage{}
	if err := m.DecodeWithoutCopy(b); err != nil {
		return markRequestFailureCause(requestFailureDecode, fmt.Errorf("decode encrypted message: %w", err))
	}

	msg, err := s.cipher.Decrypt(c.authKey, m)
	if err != nil {
		return markRequestFailureCause(requestFailureDecrypt, fmt.Errorf("decrypt message: %w", err))
	}
	if ackAdmission != nil && ackAdmission.binding != nil && ackAdmission.messageID != msg.MessageID {
		c.log.Warn("read-ahead acknowledgement frame mismatch",
			"msg_id", msg.MessageID, "admitted_msg_id", ackAdmission.messageID)
		return errors.New("read-ahead acknowledgement frame mismatch")
	}
	if err := c.concurrentRPCs.failure(); err != nil {
		return err
	}
	if c.sessionID != msg.SessionID {
		if err := c.concurrentRPCs.wait(); err != nil {
			return err
		}
	}
	// The moment the connection stops being one of the anonymous ones the
	// pre-auth bounds hold back: the frame's MAC verified under a key this
	// server issued. Here rather than after the dispatch below, because
	// everything after this line is work done on behalf of a proven key —
	// including a handler slow enough to cross what remains of the ceiling,
	// which would otherwise close a connection that had already authenticated.
	slot.clear()
	sessionCreatedBarrier := c.setSessionForDispatch(msg.SessionID)
	if c.pingDelayDisconnectDeadline.IsZero() {
		c.authenticatedReadDeadline = time.Now().Add(s.authenticatedReadTimeout)
	}
	if beforeDispatch != nil {
		if err := beforeDispatch(msg.MessageID); err != nil {
			if completeErr := c.completeSessionCreated(sessionCreatedBarrier, err); completeErr != nil {
				// A refusal closes without a failure log, so report this here.
				c.log.Error("complete session-created barrier after refusal", "err", completeErr)
				err = errors.Join(err, completeErr)
			}
			return markRequestFailureCause(requestFailureBeforeDispatch, err)
		}
	}

	sessionCreatedErr := s.registry.sendSessionCreatedOnce(ctx, c.authKey.ID, msg.SessionID, s.clock.Now, func() error {
		firstMsgID := firstClientMsgID(s.log, msg.MessageID, msg.Data())
		return c.sendSessionCreated(ctx, saltFromKeyID(c.authKey.ID), firstMsgID)
	})
	if sessionCreatedErr != nil {
		if completeErr := c.completeSessionCreated(sessionCreatedBarrier, sessionCreatedErr); completeErr != nil {
			sessionCreatedErr = errors.Join(sessionCreatedErr, completeErr)
		}
		return markRequestFailureCause(requestFailureSessionCreated, sessionCreatedErr)
	}

	// RPC deadlines start when work is admitted. Entries in one container share
	// the admission deadline so waiting behind an earlier entry cannot renew the
	// budget. Past the ceiling, pgx cancels the in-flight statement server-side,
	// and the frame context stays clean for the post-dispatch touch and re-reads.

	// Buffer now holds the plaintext message body.
	b.ResetTo(msg.Data())
	req := &Request{
		AuthKeyID:             authKeyIDFromInt64(c.AuthKeyID()),
		UserID:                userID,
		Provisional:           provisional,
		KeyKind:               c.keyKind(),
		ClientAddr:            clientAddr,
		RateLimitListener:     slot.rateLimitListener(),
		conn:                  c,
		cipherAuthKeyID:       c.CipherAuthKeyID(),
		ClientAddrFromProxyV2: s.proxyV2 != nil,
		SessionID:             msg.SessionID,
		MsgID:                 msg.MessageID,
		ReceivedAt:            c.frameReceivedAt,
		ackAdmission:          ackAdmission,
		seqNo:                 int(msg.SeqNo),
		Buf:                   b,
		Ctx:                   ctx,
	}
	if ackAdmission != nil {
		req.frame = ackAdmission.inspection
	}
	if requestBodyHasDeclaredLayer(req) {
		req.sessionCreatedBarrier = sessionCreatedBarrier
	} else if completeErr := c.completeSessionCreated(sessionCreatedBarrier, nil); completeErr != nil {
		return markRequestFailureCause(requestFailureSessionCreated, completeErr)
	}
	if handler == nil {
		handler = s.handler
	}
	if c.onFrameAdmitted != nil {
		c.onFrameAdmitted(c.holdFrameAcks(req, handlerAllowsInvokeWithReCaptcha(handler), s.oldestExecutableMsgTime))
	}
	if scheduled, err := s.dispatchConcurrentRPC(c, req, handler); scheduled {
		if completeErr := req.completeSessionCreatedBarrier(c, err); completeErr != nil {
			err = errors.Join(err, completeErr)
		}
		return err
	}
	return s.handleWithHandler(c, req, handler)
}

// firstClientMsgID reports the earliest client message represented by a frame.
// A container's inner messages carry the IDs of pending RPCs the client may
// resend after new_session_created, so its threshold must be their minimum ID
// rather than the later ID of the outer container.
func firstClientMsgID(log *slog.Logger, messageID int64, body []byte) int64 {
	buffer := &bin.Buffer{Buf: body}
	id, err := buffer.PeekID()
	if err != nil || id != proto.MessageContainerTypeID {
		return messageID
	}
	var container proto.MessageContainer
	if err := container.Decode(buffer); err != nil {
		log.Warn("failed to decode client message container for session threshold", "msg_id", messageID, "err", err)
		return messageID
	}
	if len(container.Messages) == 0 {
		return messageID
	}
	first := container.Messages[0].ID
	for _, message := range container.Messages[1:] {
		if message.ID < first {
			first = message.ID
		}
	}
	return first
}

func pingDelayDisconnectReadTimeout(disconnectDelay int, fallback time.Duration) time.Duration {
	if fallback <= 0 {
		fallback = defaultAuthenticatedReadTimeout
	}
	if disconnectDelay <= 0 {
		return fallback
	}
	maxSeconds := int(maxPingDelayDisconnectReadTimeout / time.Second)
	if disconnectDelay >= maxSeconds {
		return maxPingDelayDisconnectReadTimeout
	}
	return time.Duration(disconnectDelay) * time.Second
}

// handle processes a single plaintext message: service messages are answered
// directly, containers and gzip are unwrapped, and everything else is passed to
// the RPC handler. Mirrors gotd tgtest/handle.go.
func (s *Server) handle(c *Conn, req *Request) (err error) {
	return s.handleWithHandler(c, req, s.handler)
}

func (s *Server) handleWithHandler(c *Conn, req *Request, handler Handler) (err error) {
	if c != nil {
		req.AuthorizationMetadata = c.AuthorizationMetadata()
	}
	defer func() {
		if completeErr := req.completeSessionCreatedBarrier(c, err); completeErr != nil {
			err = errors.Join(err, completeErr)
		}
		err = wrapRPCRequestFailure(req, err)
	}()
	if c != nil && c.peerLost.Load() {
		return errPeerDisconnected
	}
	in := req.BodyBuffer()
	if in == nil {
		return markRequestFailureCause(requestFailureDecode, errors.New("missing request body"))
	}
	req.Body = in
	id, err := in.PeekID()
	if err != nil {
		return markRequestFailureCause(requestFailureDecode, fmt.Errorf("peek id: %w", err))
	}
	req.rpcTypeID = id
	req.rpcTypeIDSet = true
	setRPCMethodForHandler(req, id, handler)
	if c != nil && !req.ackQueued && needsAck(req.seqNo, id) {
		c.queueInitialRPCAck(req, id)
	}

	// Containers and acknowledgements are not executed; a container's entries
	// are checked one by one as they come back through here.
	switch id {
	case proto.MessageContainerTypeID, mt.MsgsAckTypeID, mt.MsgsAllInfoTypeID:
	default:
		// Before the time check: a change that passes it must not lapse.
		if c != nil {
			c.startHeldChange(req)
		}
		if !s.checkMsgIDTime || req.msgIDTimeChecked {
			break
		}
		if code := msgIDTimeError(req.MsgID, s.clock.Now()); code != 0 {
			c.releaseUnanswered(req)
			return c.sendBadMsgNotification(req, code)
		}
	}

	switch id {
	case mt.PingRequestTypeID:
		ping := mt.PingRequest{}
		if err := ping.Decode(in); err != nil {
			return markRequestFailureCause(requestFailureDecode, err)
		}
		return c.sendPong(req, ping.PingID)

	case mt.PingDelayDisconnectRequestTypeID:
		ping := mt.PingDelayDisconnectRequest{}
		if err := ping.Decode(in); err != nil {
			return markRequestFailureCause(requestFailureDecode, err)
		}
		c.pingDelayDisconnectDeadline = time.Now().Add(
			pingDelayDisconnectReadTimeout(ping.DisconnectDelay, s.authenticatedReadTimeout),
		)
		return c.sendPong(req, ping.PingID)

	case mt.GetFutureSaltsRequestTypeID:
		salts := mt.GetFutureSaltsRequest{}
		if err := salts.Decode(in); err != nil {
			return markRequestFailureCause(requestFailureDecode, err)
		}
		return c.sendEternalSalt(req)

	case mt.MsgsAckTypeID:
		ack := mt.MsgsAck{}
		if err := ack.Decode(in); err != nil {
			return markRequestFailureCause(requestFailureDecode, err)
		}
		// Acknowledgements need no response.
		return nil

	case mt.MsgsStateReqTypeID:
		state := mt.MsgsStateReq{}
		if err := state.Decode(in); err != nil {
			return markRequestFailureCause(requestFailureDecode, err)
		}
		if len(state.MsgIDs) > maxMTProtoMessageIDs {
			return markRequestFailureCause(requestFailureValidation, fmt.Errorf("msgs_state_req has %d message ids, limit is %d", len(state.MsgIDs), maxMTProtoMessageIDs))
		}
		return c.sendMsgsStateInfo(req, state.MsgIDs)

	case mt.MsgResendReqTypeID:
		resend := mt.MsgResendReq{}
		if err := resend.Decode(in); err != nil {
			return markRequestFailureCause(requestFailureDecode, err)
		}
		if len(resend.MsgIDs) > maxMTProtoMessageIDs {
			return markRequestFailureCause(requestFailureValidation, fmt.Errorf("msg_resend_req has %d message ids, limit is %d", len(resend.MsgIDs), maxMTProtoMessageIDs))
		}
		// This server does not retain a per-session message resend queue. Report
		// the state of every requested id instead, as MTProto requires when at
		// least one requested message cannot be resent.
		return c.sendMsgsStateInfo(req, resend.MsgIDs)

	case mt.MsgsAllInfoTypeID:
		info := mt.MsgsAllInfo{}
		if err := info.Decode(in); err != nil {
			return markRequestFailureCause(requestFailureDecode, err)
		}
		if len(info.MsgIDs) > maxMTProtoMessageIDs {
			return markRequestFailureCause(requestFailureValidation, fmt.Errorf("msgs_all_info has %d message ids, limit is %d", len(info.MsgIDs), maxMTProtoMessageIDs))
		}
		// msgs_all_info is an unacknowledged status notification.
		return nil

	case proto.GZIPTypeID:
		if req.gzipBody != nil {
			req.Body = req.gzipBody
		} else {
			content, err := req.inspection().inflate(in)
			if err != nil {
				return markRequestFailureCause(requestFailureDecode, fmt.Errorf("gzip: %w", err))
			}
			req.Body = content
		}

	case proto.MessageContainerTypeID:
		var container proto.MessageContainer
		if err := container.Decode(in); err != nil {
			return markRequestFailureCause(requestFailureDecode, fmt.Errorf("container: %w", err))
		}
		admission := req.admission
		if admission == nil {
			var admitted bool
			admission, admitted = s.admitRPC(req.Ctx)
			if !admitted {
				return errServerDraining
			}
			defer admission.finish()
		}
		if c != nil {
			c.queueContainerAcks(req.ackAdmission, req.MsgID, container.Messages)
		}
		for i := range container.Messages {
			// An earlier entry may have committed a temporary key's bind. Later
			// entries run as the permanent key it bound, not as the unbound key
			// the container arrived on.
			if err := s.adoptCommittedBinding(c, admission, req); err != nil {
				return err
			}
			m := container.Messages[i]
			ackQueued := c == nil || c.takeContainerEntry(m.ID)
			child := &Request{
				AuthKeyID:             req.AuthKeyID,
				UserID:                req.UserID,
				Provisional:           req.Provisional,
				ClientAddr:            req.ClientAddr,
				RateLimitListener:     req.RateLimitListener,
				conn:                  req.conn,
				cipherAuthKeyID:       req.cipherAuthKeyID,
				ClientAddrFromProxyV2: req.ClientAddrFromProxyV2,
				ReCaptchaToken:        req.ReCaptchaToken,
				AuthorizationMetadata: req.AuthorizationMetadata,
				KeyKind:               req.KeyKind,
				SessionID:             req.SessionID,
				MsgID:                 m.ID,
				ReceivedAt:            req.ReceivedAt,
				ackAdmission:          req.ackAdmission,
				seqNo:                 m.SeqNo,
				Buf:                   &bin.Buffer{Buf: m.Body},
				frame:                 req.inspection(),
				Ctx:                   req.Ctx,
				admission:             admission,
				ackQueued:             ackQueued,
			}
			if barrier := req.sessionCreatedBarrier; barrier != nil {
				if requestBodyHasDeclaredLayer(child) {
					child.sessionCreatedBarrier = barrier
					child.barrierLender = req
					req.sessionCreatedBarrier = nil
				} else {
					// The session notice has been sent. This entry can run for
					// the entire RPC budget before a later layer is accepted.
					barrier.allowIndependentPushes()
				}
			}
			if scheduled, err := s.dispatchConcurrentRPC(c, child, handler); scheduled {
				if err != nil {
					if completeErr := child.completeSessionCreatedBarrier(c, err); completeErr != nil {
						err = errors.Join(err, completeErr)
					}
					return err
				}
				continue
			}
			if err := s.handleWithHandler(c, child, handler); err != nil {
				return err
			}
		}
		return nil
	}

	// Only content requests reach this point, gzip already unwrapped under the
	// outer msg_id. A retransmit of one already dispatched is never run again.
	if c != nil && !req.contentRPCAdmitted {
		execute, err := c.admitContentRPC(req)
		if err != nil || !execute {
			if err == nil {
				c.releaseUnanswered(req)
			}
			return err
		}
		req.contentRPCAdmitted = true
	}
	if c != nil && !req.declaredLayerRecorded {
		if layer, ok := declaredLayerFromBody(req.BodyBuffer()); ok {
			c.setDeclaredLayer(layer)
			req.declaredLayerRecorded = true
		}
	}
	if completeErr := req.completeSessionCreatedBarrier(c, nil); completeErr != nil {
		return completeErr
	}

	// Direct RPCs are admitted here. A container carries its admission through
	// each serial entry, so queued work keeps the budget it had when admitted.
	admission := req.admission
	if admission == nil {
		var admitted bool
		admission, admitted = s.admitRPC(req.Ctx)
		if !admitted {
			return errServerDraining
		}
		defer admission.finish()
	}
	requestCtx, cancel := context.WithCancel(admission.ctx)
	active := &activePeerRPC{userID: req.UserID, ctx: requestCtx, cancel: cancel}
	if c != nil {
		if !c.beginActiveRPC(active) {
			cancel()
			return errPeerDisconnected
		}
		defer c.finishActiveRPC(active)
	}
	defer cancel()
	req.Ctx = requestCtx
	req.CompletionCtx = admission.ctx
	req.contextCanceled = false
	defer func() { req.contextCanceled = requestCtx.Err() != nil }()

	if s.rpcTracer == nil || !s.rpcTracer.Enabled() {
		return s.dispatchRPC(c, req, handler)
	}
	span, restore := s.rpcTracer.traceRequest(req)
	defer restore()
	defer func() {
		s.rpcTracer.Finish(span, requestRPCMethod(req), requestRPCResult(req, err))
	}()
	return s.dispatchRPC(c, req, handler)
}

func (s *Server) dispatchRPC(c *Conn, req *Request, handler Handler) error {
	if handler == nil {
		handler = s.handler
	}
	if err := handler.OnMessage(c, req); err != nil {
		if errors.Is(req.Ctx.Err(), context.Canceled) {
			return req.Ctx.Err()
		}
		if rpcErr, ok := errors.AsType[*tgerr.Error](err); ok {
			return c.SendErr(req, rpcErr)
		}
		// A handler still running when its request deadline fired is abandoned,
		// not fatal to the connection: the client gets the same generic INTERNAL
		// any transient failure produces, and the next frame on this socket
		// starts a fresh request with a full budget. The underlying error still
		// is recorded as a sampled request-handling category without exposing its
		// details, and the reply write detaches from the spent request context
		// inside SendResult.
		if errors.Is(req.Ctx.Err(), context.DeadlineExceeded) {
			s.logServerFailure(serverFailureRequest, requestFailureContext(req, req.Ctx.Err()).logAttrs()...)
			return c.SendErr(req, errInternalRPC)
		}
		return markRequestFailureCause(requestFailureHandlerError, err)
	}
	return nil
}

// adoptCommittedBinding gives req and its connection the permanent identity of
// a temporary key that an earlier entry of the same frame bound. The frame's
// post-dispatch refresh runs only after the whole frame, so without this a
// container's later entries keep the unbound identity they were built with.
// The limits a frame on that permanent key meets are applied first, and a
// refusal is returned as the error that ends the connection. Only a frame on an
// unbound temporary key is considered. The key is read once per recorded bind, on the container's
// admission deadline, so a key that no longer resolves is not read again for
// the entries after it.
func (s *Server) adoptCommittedBinding(c *Conn, admission *rpcAdmission, req *Request) error {
	if c == nil || !c.authorizationBindingRecorded || req.KeyKind != AuthKeyTemporaryUnbound {
		return nil
	}
	if err := c.concurrentRPCs.wait(); err != nil {
		return err
	}
	resolved, ok, err := resolveAuthKey(admission.ctx, s.keys, authKeyIDFromInt64(c.CipherAuthKeyID()), s.pendingLoginLifetime)
	if err != nil {
		return errors.Join(errAuthKeyLookupFailure, errors.Join(errors.New("get auth key"), err))
	}
	if !ok || !resolved.temporary || resolved.AuthorizationKeyID() == resolved.key.ID {
		c.authorizationBindingRecorded = false
		return nil
	}
	if c.bindAdmission != nil {
		if err := c.bindAdmission(admission.ctx, resolved); err != nil {
			return err
		}
	}
	c.setKeyWithIdentity(resolved)
	c.observeAuthorizationOwner(resolved.userID)
	req.UserID = resolved.userID
	req.Provisional = resolved.provisional
	req.AuthKeyID = resolved.AuthorizationKeyID()
	req.KeyKind = AuthKeyTemporaryBound
	c.holdAdoptedChanges(req, s.oldestExecutableMsgTime)
	c.claimBindResult(resolved.userID)
	return nil
}
