package mtproto

import (
	"context"
	"fmt"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/clock"
	"github.com/gotd/td/transport"
)

const (
	peerQueueFrames = 8
	peerQueueBytes  = 1 << 20
)

type peerFrameResult struct {
	frame        *bin.Buffer
	receivedAt   time.Time
	ackAdmission *readAheadAckAdmission
	err          error
}

// peerFrameReader owns all receives after RPC admission. Its queue and byte
// accounting belong to run; channels transfer frames without another lock.
// One receive may cross the byte threshold, but never the frame threshold.
type peerFrameReader struct {
	server *Server
	// handler is the listener's handler, whose wrapper policy classifies receipts.
	handler      Handler
	requestCtx   context.Context
	transport    transport.Conn
	conn         *Conn
	frames       chan peerFrameResult
	demand       chan struct{}
	prefetchMode chan *frameHold
	stop         chan struct{}
	done         chan struct{}
	enabled      bool
	// taken is the admission of the frame last handed out, which dispatch may
	// still be running. Owned by run.
	taken *readAheadAckAdmission
	// queuedLapse is the msg_id whose expiry ends the wait on a queued frame,
	// 0 if none does. Owned by run.
	queuedLapse int64
}

func (r *peerFrameReader) start() {
	if r.done != nil {
		return
	}
	r.frames = make(chan peerFrameResult)
	r.demand = make(chan struct{})
	r.prefetchMode = make(chan *frameHold)
	r.stop = make(chan struct{})
	r.done = make(chan struct{})
	go r.run()
}

// Start read-ahead on the first admitted frame, then resume receipts
// whenever the serve loop resolves the frame that held them.
func (r *peerFrameReader) prefetch(hold *frameHold) {
	r.start()
	r.enabled = true
	r.prefetchMode <- hold
}

func (r *peerFrameReader) run() {
	defer close(r.done)
	parent := r.requestCtx
	if parent == nil {
		parent = context.Background()
	}
	lookupCtx, cancelLookups := context.WithCancel(parent)
	defer cancelLookups()
	var queue []peerFrameResult
	var buffered int
	var receiving <-chan peerFrameResult
	// Receipts wait on the frame the serve loop has taken, or on a queued one.
	// taken is the former's hold, under which its container entries wait too.
	var loopHold, taken *frameHold
	// unadmitted is the taken frame until dispatch admits it with its own hold.
	var unadmitted *readAheadAckAdmission
	// Recheck the queued frames unless the taken one still holds them: a request
	// may have been answered, or have grown too old to execute.
	recheck := func() {
		var own []queuedAck
		if unadmitted != nil && loopHold != nil {
			if held, lapses := r.conn.stillHeld(unadmitted); held {
				loopHold.lapses.Store(lapses)
			} else {
				loopHold = nil
				// Dispatch may be long in admitting the frame, and its receipts
				// wait on nothing now. Those it has claimed are not sent early.
				own, unadmitted.held = unadmitted.held, nil
			}
		}
		if loopHold = loopHold.active(); loopHold == nil {
			r.resumeHeldAcks(queue, own...)
		}
	}
	enabled, requested, ended := false, false, false
	// Nothing need arrive or be answered when a change grows too old to
	// execute, so its expiry is scheduled.
	var lapseTimer clock.Timer
	stopLapseTimer := func() {
		if lapseTimer != nil {
			lapseTimer.Stop()
			lapseTimer = nil
		}
	}
	defer stopLapseTimer()
	for {
		// Whatever last classified a queued frame may have inflated it.
		boundInflated(queue)
		if receiving == nil && !ended && (enabled || requested) && len(queue) < peerQueueFrames && buffered < peerQueueBytes {
			result := make(chan peerFrameResult, 1)
			receiving = result
			requested = false
			readAhead := enabled
			go func() {
				frame := new(bin.Buffer)
				err := r.transport.Recv(context.Background(), frame)
				receivedAt := time.Now()
				var ackAdmission *readAheadAckAdmission
				if err == nil && readAhead {
					ackAdmission = r.conn.classifyReadAheadAcks(frame.Buf, r.conn.ackBinding.Load(), handlerAllowsInvokeWithReCaptcha(r.handler), nil)
					if ackAdmission.authBinding && ackAdmission.binding != nil {
						// Only a definite miss can reject a bind early and unblock
						// later receipts. A hit never authorizes dispatch.
						_, found, err := resolveAuthKey(lookupCtx, r.server.keys, ackAdmission.binding.key.ID, r.server.pendingLoginLifetime)
						if err != nil {
							if lookupCtx.Err() == nil {
								r.conn.log.Warn("binding prefetch auth key lookup failed", "error", safeRPCErrorName(err))
							}
						} else if !found {
							ackAdmission.missingBinding = true
						}
					}
				} else if err != nil {
					r.conn.observePeerDisconnect()
					if r.conn.closeSource.Load() == closeSourcePeer {
						if closeErr := r.conn.closeUnderlying(); closeErr != nil && !isDisconnect(closeErr) {
							r.conn.log.Info("close transport after peer disconnect", "err", closeErr)
						}
					}
				}
				result <- peerFrameResult{frame: frame, receivedAt: receivedAt, ackAdmission: ackAdmission, err: err}
			}()
		}
		var output chan peerFrameResult
		var first peerFrameResult
		if len(queue) > 0 {
			output, first = r.frames, queue[0]
		}
		stopLapseTimer()
		var lapsed <-chan time.Time
		lapses := r.queuedLapse
		if loopHold != nil {
			lapses = loopHold.lapses.Load()
		}
		var waiting int64
		if taken != nil {
			waiting = taken.waitingLapse.Load()
		}
		if waiting != 0 && (lapses == 0 || waiting < lapses) {
			lapses = waiting
		}
		if lapses != 0 && r.server.checkMsgIDTime {
			// One tick past the window: a msg_id exactly that old still runs.
			lapseTimer = r.server.clock.Timer(msgIDTime(lapses).Add(msgIDMaxPast).Sub(r.server.clock.Now()) + time.Nanosecond)
			lapsed = lapseTimer.C()
		}
		select {
		case <-lapsed:
			if waiting != 0 && msgIDTime(waiting).Before(r.server.oldestExecutableMsgTime()) &&
				taken.waitingLapse.CompareAndSwap(waiting, 0) {
				// The reader must not wait behind a stalled write.
				go r.conn.releaseLapsed(taken)
			}
			recheck()
		case <-r.stop:
			cancelLookups()
			if receiving != nil {
				<-receiving
			}
			return
		case loopHold = <-r.prefetchMode:
			unadmitted = nil
			taken = loopHold
			enabled = true
			// Every request in it may already have been refused.
			recheck()
		case <-r.conn.answerSignal:
			// A concurrent answer can end a queued frame's wait, or refuse what
			// the taken frame held for, while no frame is due to arrive or be
			// admitted.
			recheck()
		case <-r.demand:
			requested = true
		case result := <-receiving:
			receiving = nil
			ended = result.err != nil
			// Link a copy on arrival: by the time a hold releases it, dispatch
			// may have moved on from the frame it repeats.
			r.adoptReceipts(result.ackAdmission, queue)
			queue = append(queue, result)
			buffered += result.frame.Len()
			recheck()
		case output <- first:
			r.taken = first.ackAdmission
			taken = nil
			// The hold leaves the queue with its frame: no answer may lift it
			// before the serve loop's next prefetch.
			if a := first.ackAdmission; a != nil && a.authBinding && !a.missingBinding {
				// Admission replaces this with the frame's own hold. Until then
				// its changes still lapse, however long the key lookup stalls.
				loopHold = &frameHold{oldestMsgTime: r.server.oldestExecutableMsgTime}
				loopHold.lapses.Store(a.lapses)
			}
			buffered -= first.frame.Len()
			queue[0] = peerFrameResult{}
			queue = queue[1:]
			if a := first.ackAdmission; a != nil && a.changes != nil && !a.missingBinding {
				// A dependency may have failed before the frame left the queue.
				unadmitted = a
				recheck()
			}
		}
	}
}

// boundInflated keeps the inflated bodies of queued frames within
// peerQueueBytes, apart from the bytes read, so that a small frame that inflates
// far never stops the reader. A frame whose bodies do not fit gives them up and
// keeps what was listed from them: no recheck inflates again, only dispatch.
func boundInflated(queue []peerFrameResult) {
	kept := 0
	for _, frame := range queue {
		a := frame.ackAdmission
		if a == nil || a.inspection == nil {
			continue
		}
		if kept+a.inspection.retained > peerQueueBytes {
			a.inspection.release()
		}
		kept += a.inspection.retained
	}
}

// A receive can overlap admission. Recheck frames classified under another
// session, and held ones, whose wait may have ended. Stop at the first switch
// or unresolved authorization change, and report whether one keeps later frames
// on hold. taken is what the frame dispatch has releases ahead of them.
func (r *peerFrameReader) resumeHeldAcks(queue []peerFrameResult, taken ...queuedAck) bool {
	binding := r.conn.ackBinding.Load()
	var ready []queuedAck
	if len(taken) > 0 && taken[0].readAhead.binding == binding {
		ready = taken
	}
	hold := false
	r.queuedLapse = 0
	for i := range queue {
		frame := &queue[i]
		a := frame.ackAdmission
		if a == nil || a.missingBinding {
			continue
		}
		if a.binding != binding || a.authBinding {
			// Dispatch must see the original receipt and refuse the
			// frame if its acknowledged identity has changed.
			if a.acknowledged() {
				hold = true
				break
			}
			a = r.conn.classifyReadAheadAcks(frame.frame.Buf, binding, handlerAllowsInvokeWithReCaptcha(r.handler), a.inspection)
			frame.ackAdmission = a
			// One pass can open every queued frame, so trim as it goes.
			boundInflated(queue)
		}
		if a.authBinding {
			hold, r.queuedLapse = true, a.lapses
			break
		}
		r.adoptReceipts(a, queue[:i])
		ready = append(ready, a.held...)
		a.held = nil
	}
	if len(ready) != 0 {
		// Deferred enqueue and flush both recheck the original admission.
		go r.conn.queueBoundAckRecords(binding.key.ID, binding.session, ready...)
	}
	return hold
}

// adoptReceipts gives each content ID not yet released the receipt of an
// earlier copy under the same admission, so acknowledging or dispatching
// either copy counts for both.
func (r *peerFrameReader) adoptReceipts(a *readAheadAckAdmission, ahead []peerFrameResult) {
	// A frame that holds its own shares its receipts with no earlier copy: they
	// are listed once for every time it is judged.
	if a == nil || a.authBinding || len(a.held) == 0 {
		return
	}
	earlier := make(map[int64]*readAheadReceipt)
	add := func(other *readAheadAckAdmission) {
		if other == nil || other.binding != a.binding {
			return
		}
		for _, receipt := range other.receipts {
			earlier[receipt.messageID] = receipt
		}
	}
	add(r.taken)
	for _, frame := range ahead {
		add(frame.ackAdmission)
	}
	for i, ack := range a.held {
		if receipt := earlier[ack.messageID]; receipt != nil {
			a.held[i].readAhead = receipt
			a.receipts[i] = receipt
		}
	}
}

func (r *peerFrameReader) next(drainCtx context.Context, readDeadline time.Time, idleDeadline bool) (*bin.Buffer, time.Time, *readAheadAckAdmission, error) {
	if err := drainCtx.Err(); err != nil {
		return nil, time.Time{}, nil, errServerDraining
	}
	r.start()
	if !r.enabled {
		select {
		case r.demand <- struct{}{}:
		case <-drainCtx.Done():
			return nil, time.Time{}, nil, errServerDraining
		}
	}
	timeout := r.server.readTimeout
	if !readDeadline.IsZero() {
		timeout = time.Until(readDeadline)
	}
	if timeout < 0 {
		timeout = 0
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case result := <-r.frames:
		return result.frame, result.receivedAt, result.ackAdmission, result.err
	case <-drainCtx.Done():
		r.server.preserveDrainReadDeadline(r.transport)
		return nil, time.Time{}, nil, errServerDraining
	case <-timer.C:
		if err := r.conn.closeServer(); err != nil && !isDisconnect(err) {
			r.conn.log.Info("close connection at read deadline", "err", err)
		}
		r.join()
		if idleDeadline {
			return nil, time.Time{}, nil, fmt.Errorf("%w: %w", errIdleReadTimeout, context.DeadlineExceeded)
		}
		return nil, time.Time{}, nil, context.DeadlineExceeded
	}
}

// join follows transport close, which releases any outstanding receive.
func (r *peerFrameReader) join() {
	if r.done != nil {
		close(r.stop)
		<-r.done
		r.done = nil
	}
}

// peerQueueConn keeps exchanges on the same reader after read-ahead begins.
// The exchanger still owns its contexts and protocol admission.
type peerQueueConn struct {
	transport.Conn

	reader *peerFrameReader
}

func (c peerQueueConn) Recv(ctx context.Context, b *bin.Buffer) error {
	r := c.reader
	r.start()
	if !r.enabled {
		select {
		case r.demand <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select {
	case result := <-r.frames:
		b.ResetTo(result.frame.Buf)
		return result.err
	case <-ctx.Done():
		return ctx.Err()
	}
}
