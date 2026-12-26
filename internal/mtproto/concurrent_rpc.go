package mtproto

import (
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/proto"
)

const (
	maxConcurrentRPCsPerConn       = 2
	maxQueuedConcurrentRPCsPerConn = 16
	maxConcurrentRPCBodyBytes      = 4 << 10
)

type concurrentRPCWork struct {
	msgID   int64
	run     func()
	release func()
}

// concurrentRPCSet owns the in-flight and queued work for one connection.
// Entries remain present exactly while their work is running or queued.
type concurrentRPCSet struct {
	mu      sync.Mutex
	entries map[int64]chan struct{}
	active  int
	queue   []concurrentRPCWork
	err     error
}

func (s *concurrentRPCSet) start(msgID int64, work concurrentRPCWork, unbounded bool) (started, duplicate bool) {
	s.mu.Lock()
	if _, exists := s.entries[msgID]; exists {
		s.mu.Unlock()
		return true, true
	}
	if !unbounded && len(s.entries) >= maxConcurrentRPCsPerConn+maxQueuedConcurrentRPCsPerConn {
		s.mu.Unlock()
		return false, false
	}
	if s.entries == nil {
		s.entries = make(map[int64]chan struct{})
	}
	s.entries[msgID] = make(chan struct{})
	if s.active < maxConcurrentRPCsPerConn {
		s.active++
		s.mu.Unlock()
		go work.run()
		return true, false
	}
	s.queue = append(s.queue, work)
	s.mu.Unlock()
	return true, false
}

// finish removes one completed entry and returns the number of queued entries
// discarded after an error. Retained admissions are released outside the set
// lock so shutdown accounting cannot run arbitrary cleanup under it.
func (s *concurrentRPCSet) finish(msgID int64, err error) int {
	s.mu.Lock()
	if err != nil && s.err == nil {
		s.err = err
	}
	if done, ok := s.entries[msgID]; ok {
		delete(s.entries, msgID)
		close(done)
	}
	s.active--
	var next func()
	var discarded []func()
	discardedCount := 0
	if err != nil {
		for _, work := range s.queue {
			discardedCount++
			if done, ok := s.entries[work.msgID]; ok {
				delete(s.entries, work.msgID)
				close(done)
			}
			if work.release != nil {
				discarded = append(discarded, work.release)
			}
		}
		s.queue = nil
	} else if len(s.queue) > 0 {
		work := s.queue[0]
		s.queue[0] = concurrentRPCWork{}
		s.queue = s.queue[1:]
		s.active++
		next = work.run
	}
	s.mu.Unlock()
	for _, release := range discarded {
		release()
	}
	if next != nil {
		go next()
	}
	return discardedCount
}

func (s *concurrentRPCSet) pending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries) != 0
}

func (s *concurrentRPCSet) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *concurrentRPCSet) wait() error {
	for {
		s.mu.Lock()
		if len(s.entries) == 0 {
			err := s.err
			s.mu.Unlock()
			return err
		}
		done := make([]chan struct{}, 0, len(s.entries))
		for _, ch := range s.entries {
			done = append(done, ch)
		}
		s.mu.Unlock()
		for _, ch := range done {
			<-ch
		}
	}
}

func concurrentRPCBarrier(req *Request) bool {
	if req == nil {
		return false
	}
	body := req.BodyBuffer()
	if body == nil {
		return false
	}
	id, err := body.PeekID()
	if err != nil {
		return false
	}
	if id == proto.GZIPTypeID {
		return true
	}
	if !isInvokeWrapper(id) {
		return false
	}
	return !concurrentRPCMethodID(body).valid
}

func concurrentRPCRequestView(req *Request) (*Request, bool) {
	if req == nil || req.Buf == nil {
		return nil, false
	}
	body := req.BodyBuffer()
	if body == nil {
		return nil, false
	}
	id, err := body.PeekID()
	if err != nil {
		return nil, false
	}
	if id != proto.GZIPTypeID {
		return req, true
	}
	if req.gzipBody == nil {
		inflated, err := req.inspection().inflate(body)
		if err != nil {
			return nil, false
		}
		req.gzipBody = inflated
	}
	view := *req
	view.Body = req.gzipBody
	return &view, true
}

func concurrentRPCMethodName(req *Request) string {
	if req != nil && req.rpcTypeIDSet {
		if method := compiledMethodName(req.rpcTypeID); method != "" {
			return method
		}
	}
	return requestRPCMethod(req)
}

func (s *Server) runConcurrentRPC(c *Conn, req *Request, handler Handler, release func()) {
	req.offServeLoop = true
	err := s.handleWithHandler(c, req, handler)
	if req.contextCanceled || errors.Is(err, errServerDraining) || errors.Is(err, errPeerDisconnected) {
		err = nil
	}
	if err != nil {
		if closeErr := c.closeServer(); closeErr != nil && !isDisconnect(closeErr) {
			c.log.Info("close connection after concurrent RPC failure", "err", closeErr)
		}
	}
	if release != nil {
		release()
	}
	discarded := c.concurrentRPCs.finish(req.MsgID, err)
	if err != nil {
		if dropped, ok := s.concurrentRPCFailureLog.allow(time.Now(), preAuthLogInterval); ok {
			c.log.Info("concurrent RPC failed",
				"method", concurrentRPCMethodName(req),
				"auth_key_id", requestAuthKeyID(req),
				"discarded_queued_rpcs", discarded,
				"error", safeRPCErrorName(err),
				"suppressed", dropped)
		}
		s.logConnectionFailure(err, newTransportCloseDiagnostics(transportTCP, c.connectionID, c.openedAt))
	}
}

// Dispatch has claimed the read-ahead receipt. A dependency can outlast
// the ACK deadline, so acknowledge the admitted request before waiting, or
// once it can no longer change the authorization.
func (c *Conn) waitForConcurrentRPCs(req *Request) error {
	if barrier := req.sessionCreatedBarrier; barrier != nil {
		barrier.allowIndependentPushes()
	}
	left := false
	if !req.ackQueued {
		if id, err := req.BodyBuffer().PeekID(); err == nil && needsAck(req.seqNo, id) {
			req.ackQueued = c.ackBeforeBarrier(req, id)
			left = !req.ackQueued
		}
	}
	err := c.concurrentRPCs.wait()
	if left {
		req.ackQueued = c.leaveBarrier()
	}
	return err
}

func (s *Server) dispatchConcurrentRPC(c *Conn, req *Request, handler Handler) (bool, error) {
	if c == nil {
		return false, nil
	}
	view, valid := concurrentRPCRequestView(req)
	if valid && concurrentRPCBarrier(view) && c.concurrentRPCs.pending() {
		if err := c.waitForConcurrentRPCs(req); err != nil {
			return true, err
		}
	}
	if !valid {
		return false, nil
	}
	method := concurrentRPCMethodID(view.BodyBuffer())
	if !method.valid {
		return false, nil
	}
	typeID := method.typeID
	if barrier, ok := handler.(ConcurrentRPCBarrierClassifier); ok && barrier.MustWaitForConcurrentRPC(typeID) && c.concurrentRPCs.pending() {
		if err := c.waitForConcurrentRPCs(req); err != nil {
			return true, err
		}
	}
	classifier, ok := handler.(ConcurrentRPCClassifier)
	if !ok || !classifier.CanRunConcurrently(typeID) {
		return false, nil
	}
	// The entry cap bounds work count; bound each retained frame too so padded
	// bodies cannot turn the queue into per-connection memory amplification.
	if len(req.Buf.Buf) > maxConcurrentRPCBodyBytes || len(view.BodyBuffer().Buf) > maxConcurrentRPCBodyBytes {
		return false, nil
	}
	if method.hasLayer {
		// Validate before replay admission. A rejected request must remain
		// eligible for a bad_msg_notification when the client retransmits it.
		if s.checkMsgIDTime {
			if msgIDTimeError(req.MsgID, s.clock.Now()) != 0 {
				return false, nil
			}
			req.msgIDTimeChecked = true
		}
		// Replay admission is the receive-order boundary for a declaration. A
		// retransmission must be discarded or answered before it can change the
		// connection's layer, even when its original RPC is queued or complete.
		execute, err := c.admitContentRPC(req)
		if err != nil || !execute {
			if completeErr := req.completeSessionCreatedBarrier(c, err); completeErr != nil {
				return true, errors.Join(err, completeErr)
			}
			return true, err
		}
		req.contentRPCAdmitted = true
		c.setDeclaredLayer(method.declaredLayer)
		req.declaredLayerRecorded = true
		if completeErr := req.completeSessionCreatedBarrier(c, nil); completeErr != nil {
			return true, completeErr
		}
	}
	req.rpcTypeID = typeID
	req.rpcTypeIDSet = true
	var release func()
	if req.admission != nil {
		release = req.admission.retain()
		if release == nil {
			return true, errPeerDisconnected
		}
	}
	// A standalone request can spend its entire ACK window waiting for a
	// worker. Container entries were already queued together at admission.
	if !req.ackQueued && needsAck(req.seqNo, typeID) {
		c.queueRPCAck(req, typeID)
		req.ackQueued = true
	}
	// The worker has its body already; the frame stays with the serve loop.
	req.frame = nil
	packed := req.Buf
	req.Buf = &bin.Buffer{Buf: slices.Clone(packed.Buf)}
	if req.Body == packed {
		req.Body = req.Buf
	} else if req.Body != nil && req.Body != req.gzipBody {
		req.Body = &bin.Buffer{Buf: slices.Clone(req.Body.Buf)}
	}
	work := concurrentRPCWork{
		msgID:   req.MsgID,
		release: release,
		run:     func() { s.runConcurrentRPC(c, req, handler, release) },
	}
	started, duplicate := c.concurrentRPCs.start(req.MsgID, work, req.Tailnet())
	if duplicate {
		if release != nil {
			release()
		}
		return true, nil
	}
	if !started {
		if release != nil {
			release()
		}
		if dropped, allow := s.concurrentRPCOverloadLog.allow(time.Now(), preAuthLogInterval); allow {
			s.log.Info("concurrent RPC queue full",
				"method", concurrentRPCMethodName(req),
				"auth_key_id", requestAuthKeyID(req),
				"suppressed", dropped)
		}
		return true, s.handleWithHandler(c, req, HandlerFunc(func(c *Conn, req *Request) error {
			return c.SendErr(req, errInternalRPC)
		}))
	}
	return true, nil
}
