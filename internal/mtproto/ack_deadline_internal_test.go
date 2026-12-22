package mtproto

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/exchange"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestQueuedConcurrentRPCIsAcknowledgedBeforeWorkerStarts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := ackTestKey()
		query := &tg.MessagesGetSearchCountersRequest{Peer: &tg.InputPeerEmpty{}}
		const queuedID = 3 << 32
		frames := newHeldEOFRegistrationFrameConn(
			ackTestFrame(t, key, 1<<32, query),
			ackTestFrame(t, key, 2<<32, query),
			ackTestFrame(t, key, queuedID, query),
		)
		release := make(chan struct{})
		var started atomic.Int32
		handler := ConcurrentRPCs(HandlerFunc(func(c *Conn, req *Request) error {
			started.Add(1)
			<-release
			return c.SendResult(req, &tg.BoolTrue{})
		}), tg.MessagesGetSearchCountersRequestTypeID)
		server := New(exchange.PrivateKey{}, 2, &logoutReadAheadAckStore{key: key}, handler, nil)
		ctx := t.Context()
		served := make(chan error, 1)
		go func() { served <- server.serveConnWithContexts(ctx, ctx, frames, netip.Addr{}, nil, nil) }()
		synctest.Wait()
		time.Sleep(ackDelay)
		synctest.Wait()
		if got := started.Load(); got != 2 || frames.i != 3 {
			t.Errorf("started %d workers after reading %d frames, want two workers and three frames", got, frames.i)
		}
		if !hasAckMessageID(t, frames.registrationTestFrameConn, key, queuedID) {
			t.Error("third request missing from ACK while both workers are busy")
		}
		close(release)
		synctest.Wait()
		frames.releaseEOF()
		if err := <-served; !isClientCloseError(err) || started.Load() != 3 {
			t.Errorf("started %d requests, serve = %v, want three requests and EOF", started.Load(), err)
		}
	})
}

func TestInvokeAfterMsgAcknowledgedWhileDependencyRuns(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := ackTestKey()
		const slowID, dependentID = 1 << 32, 2 << 32
		frames := newHeldEOFRegistrationFrameConn(
			ackTestFrame(t, key, slowID, &tg.MessagesGetSearchCountersRequest{Peer: &tg.InputPeerEmpty{}}),
			ackTestFrame(t, key, dependentID, &tg.InvokeWithLayerRequest{
				Layer: 230, Query: &tg.InvokeAfterMsgRequest{MsgID: slowID, Query: &tg.HelpGetConfigRequest{}},
			}),
		)
		handler := &asyncRPCOrderHandler{
			started:      make(chan struct{}),
			cheapStarted: make(chan struct{}),
			release:      make(chan struct{}),
		}
		store := &logoutReadAheadAckStore{key: key}
		store.user.Store(7)
		server := New(exchange.PrivateKey{}, 2, store, UnpackInvokeWithAfterMsg(handler, nil), nil)
		ctx := t.Context()
		served := make(chan error, 1)
		go func() { served <- server.serveConnWithContexts(ctx, ctx, frames, netip.Addr{}, nil, nil) }()
		synctest.Wait()
		time.Sleep(ackDelay)
		synctest.Wait()
		select {
		case <-handler.started:
		default:
			t.Error("getSearchCounters did not start")
		}
		if !hasAckMessageID(t, frames.registrationTestFrameConn, key, dependentID) {
			t.Error("invokeAfterMsg missed the ACK deadline while waiting for getSearchCounters")
		}
		if conns := server.Registry().Conns(7); len(conns) != 1 {
			t.Errorf("registered sockets = %d, want one", len(conns))
		} else {
			pushCtx, cancel := context.WithTimeout(ctx, time.Second)
			pushed, err := conns[0].PushTo(pushCtx, 7, &tg.UpdatesTooLong{}, 0)
			cancel()
			if !pushed || err != nil {
				t.Errorf("push during dependency wait = (%t, %v), want (true, nil)", pushed, err)
			}
			if layer, known := conns[0].DeclaredLayer(); known {
				t.Errorf("layer %d was applied before the dependency completed", layer)
			}
		}
		if !slices.ContainsFunc(frames.sentBodies(t, key), func(body []byte) bool {
			return len(body) >= 4 && binary.LittleEndian.Uint32(body) == tg.UpdatesTooLongTypeID
		}) {
			t.Error("UpdatesTooLong missing from the wire during the dependency wait")
		}
		select {
		case <-handler.cheapStarted:
			t.Error("getConfig ran before its dependency completed")
		default:
		}
		close(handler.release)
		synctest.Wait()
		select {
		case <-handler.cheapStarted:
		default:
			t.Error("getConfig did not run after its dependency completed")
		}
		frames.releaseEOF()
		if err := <-served; !isClientCloseError(err) {
			t.Errorf("serve = %v, want EOF", err)
		}
	})
}

func TestFailedSignInReleasesQueuedReceiptsInOrder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := ackTestKey()
		const signInID, slowID, queuedID, nextBindID, lastID = 1 << 32, 2 << 32, 3 << 32, 4 << 32, 5 << 32
		frames := newHeldEOFRegistrationFrameConn(
			ackTestFrame(t, key, signInID, &tg.AuthSignInRequest{}),
			ackTestFrame(t, key, slowID, &tg.HelpGetConfigRequest{}),
			ackTestFrame(t, key, queuedID, &tg.HelpGetConfigRequest{}),
			ackTestFrame(t, key, nextBindID, &tg.AuthSignInRequest{}),
			ackTestFrame(t, key, lastID, &tg.HelpGetConfigRequest{}),
		)
		signIn, slow := make(chan struct{}), make(chan struct{})
		var handled []int64
		handler := HandlerFunc(func(c *Conn, req *Request) error {
			handled = append(handled, req.MsgID)
			switch req.MsgID {
			case signInID:
				<-signIn
				return c.SendErr(req, tgerr.New(400, "PHONE_CODE_INVALID"))
			case slowID:
				<-slow
			}
			return c.SendResult(req, &tg.BoolTrue{})
		})
		server := New(exchange.PrivateKey{}, 2, &logoutReadAheadAckStore{key: key}, handler, nil)
		ctx := t.Context()
		served := make(chan error, 1)
		go func() { served <- server.serveConnWithContexts(ctx, ctx, frames, netip.Addr{}, nil, nil) }()
		synctest.Wait()
		time.Sleep(ackDelay)
		synctest.Wait()
		if frames.i != 5 || hasAckMessageID(t, frames.registrationTestFrameConn, key, queuedID) {
			t.Error("expected five frames read and no queued receipt during sign-in")
		}
		close(signIn)
		synctest.Wait()
		time.Sleep(ackDelay)
		synctest.Wait()
		if !slices.Equal(handled, []int64{signInID, slowID}) {
			t.Errorf("handled %v while slow request was blocked", handled)
		}
		if !hasAckMessageID(t, frames.registrationTestFrameConn, key, queuedID) {
			t.Error("missing receipt after failed sign-in while slow request was running")
		}
		for _, id := range []int64{nextBindID, lastID} {
			if hasAckMessageID(t, frames.registrationTestFrameConn, key, id) {
				t.Errorf("receipt %d crossed the next unresolved sign-in", id)
			}
		}
		close(slow)
		synctest.Wait()
		frames.releaseEOF()
		if err := <-served; !isClientCloseError(err) || !slices.Equal(handled, []int64{signInID, slowID, queuedID, nextBindID, lastID}) {
			t.Errorf("handled %v, serve = %v, want all five requests in order and EOF", handled, err)
		}
	})
}

func TestQueuedReceiptsResumeAfterSignInRegistration(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := ackTestKey()
		store := &signInRegistrationAckStore{
			key: key, registrationRead: make(chan struct{}), releaseRead: make(chan struct{}),
		}
		const signInID, slowID, duringID, afterID = 1 << 32, 2 << 32, 3 << 32, 4 << 32
		frames := newHeldEOFRegistrationFrameConn(
			ackTestFrame(t, key, signInID, &tg.AuthSignInRequest{}),
			ackTestFrame(t, key, slowID, &tg.HelpGetConfigRequest{}),
			ackTestFrame(t, key, duringID, &tg.HelpGetConfigRequest{}),
			ackTestFrame(t, key, afterID, &tg.HelpGetConfigRequest{}),
		)
		started, release := make(chan struct{}), make(chan struct{})
		frames.before = func(served int) {
			switch served {
			case 2:
				<-store.registrationRead
			case 3:
				<-started
			}
		}
		var handled []int64
		server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
			handled = append(handled, req.MsgID)
			switch req.MsgID {
			case signInID:
				store.bound.Store(true)
				c.MarkAuthorizationBinding()
			case slowID:
				close(started)
				<-release
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}), nil)
		store.server = server
		ctx := t.Context()
		served := make(chan error, 1)
		go func() { served <- server.serveConnWithContexts(ctx, ctx, frames, netip.Addr{}, nil, nil) }()
		synctest.Wait()
		time.Sleep(ackDelay)
		synctest.Wait()
		if frames.i != 3 || !slices.Equal(handled, []int64{signInID}) || server.Registry().TotalConns() != 0 {
			t.Errorf("read %d frames, handled %v before registration", frames.i, handled)
		}
		if hasAckMessageID(t, frames.registrationTestFrameConn, key, duringID) {
			t.Error("acknowledged a prefetched frame before registration")
		}
		store.releaseRegistrationRead()
		synctest.Wait()
		time.Sleep(ackDelay)
		synctest.Wait()
		if frames.i != 4 || !slices.Equal(handled, []int64{signInID, slowID}) || len(server.Registry().Conns(7)) != 1 {
			t.Errorf("read %d frames, handled %v, want the registered handler blocked", frames.i, handled)
		}
		for _, id := range []int64{duringID, afterID} {
			if !hasAckMessageID(t, frames.registrationTestFrameConn, key, id) {
				t.Errorf("missing ACK for %d at the deadline after registration", id)
			}
		}
		close(release)
		synctest.Wait()
		frames.releaseEOF()
		if err := <-served; !isClientCloseError(err) || !slices.Equal(handled, []int64{signInID, slowID, duringID, afterID}) {
			t.Errorf("handled %v, serve = %v, want all four requests once in order and EOF", handled, err)
		}
	})
}

func TestQueuedReceiptAcrossOwnerChange(t *testing.T) {
	t.Parallel()
	t.Run("pending", func(t *testing.T) { testQueuedReceiptAcrossOwnerChange(t, false) })
	t.Run("already sent", func(t *testing.T) { testQueuedReceiptAcrossOwnerChange(t, true) })
}

func testQueuedReceiptAcrossOwnerChange(t *testing.T, sent bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		key := ackTestKey()
		store := &logoutReadAheadAckStore{key: key}
		store.user.Store(7)
		const slowID, rebindID, queuedID = 1 << 32, 2 << 32, 3 << 32
		frames := newHeldEOFRegistrationFrameConn(
			ackTestFrame(t, key, slowID, &tg.HelpGetConfigRequest{}),
			// This frame needs no receipt, so it can observe a new owner at dispatch.
			authorizationFrame(t, key, 42, rebindID, &tg.HelpGetConfigRequest{}),
			ackTestFrame(t, key, queuedID, &tg.HelpGetConfigRequest{}),
		)
		release, rebound := make(chan struct{}), make(chan struct{})
		var handled []int64
		server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
			handled = append(handled, req.MsgID)
			switch req.MsgID {
			case slowID:
				<-release
			case rebindID:
				<-rebound
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}), nil)
		ctx := t.Context()
		served := make(chan error, 1)
		go func() { served <- server.serveConnWithContexts(ctx, ctx, frames, netip.Addr{}, nil, nil) }()
		synctest.Wait()
		if sent {
			time.Sleep(ackDelay)
			synctest.Wait()
		}
		if got := hasAckMessageID(t, frames.registrationTestFrameConn, key, queuedID); got != sent {
			t.Errorf("receipt under original user = %t, want %t", got, sent)
		}
		store.user.Store(8)
		close(release)
		synctest.Wait()
		time.Sleep(ackDelay)
		synctest.Wait()
		if !slices.Equal(handled, []int64{slowID, rebindID}) || !hasAckMessageID(t, frames.registrationTestFrameConn, key, queuedID) {
			t.Errorf("handled %v, want receipt by the deadline while the second RPC is blocked", handled)
		}
		close(rebound)
		synctest.Wait()
		frames.releaseEOF()
		err := <-served
		if sent {
			if err != nil || !slices.Equal(handled, []int64{slowID, rebindID}) {
				t.Errorf("handled %v, serve = %v, want close before dispatching the acknowledged request", handled, err)
			}
		} else if !isClientCloseError(err) || !slices.Equal(handled, []int64{slowID, rebindID, queuedID}) {
			t.Errorf("handled %v, serve = %v, want all three requests once in order and EOF", handled, err)
		}
	})
}

type blockedDispatchStore struct {
	*logoutReadAheadAckStore

	blockNext atomic.Bool
	started   chan struct{}
	release   chan struct{}
}

func (s *blockedDispatchStore) Resolve(ctx context.Context, id [8]byte, lifetime time.Duration) (AuthKeyResolution, bool, error) {
	if s.blockNext.CompareAndSwap(true, false) {
		close(s.started)
		select {
		case <-ctx.Done():
			return AuthKeyResolution{}, false, ctx.Err()
		case <-s.release:
		}
	}
	return resolveAuthKey(ctx, s.logoutReadAheadAckStore, id, lifetime)
}

func TestQueuedReceiptDuringDispatchLookup(t *testing.T) {
	for _, tt := range []struct {
		name     string
		reassign bool
	}{
		{name: "unchanged"},
		{name: "reassigned after receipt", reassign: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				store := &blockedDispatchStore{
					logoutReadAheadAckStore: &logoutReadAheadAckStore{key: key},
					started:                 make(chan struct{}),
					release:                 make(chan struct{}),
				}
				store.user.Store(7)
				const firstID, queuedID = 1 << 32, 2 << 32
				frames := newHeldEOFRegistrationFrameConn(
					ackTestFrame(t, key, firstID, &tg.HelpGetConfigRequest{}),
					ackTestFrame(t, key, queuedID, &tg.HelpGetConfigRequest{}),
				)
				first := make(chan struct{})
				var handled []int64
				server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
					handled = append(handled, req.MsgID)
					if req.MsgID == firstID {
						<-first
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}), nil)
				ctx := t.Context()
				served := make(chan error, 1)
				go func() { served <- server.serveConnWithContexts(ctx, ctx, frames, netip.Addr{}, nil, nil) }()
				synctest.Wait()
				// Finish the first RPC after prefetch but just before the timer.
				// Only the next dispatch read stalls. The flush can still revalidate.
				time.Sleep(ackDelay - time.Millisecond)
				store.blockNext.Store(true)
				close(first)
				synctest.Wait()
				select {
				case <-store.started:
				default:
					t.Error("dispatch lookup did not start before the ACK deadline")
				}
				time.Sleep(time.Millisecond)
				synctest.Wait()
				if !hasAckMessageID(t, frames.registrationTestFrameConn, key, queuedID) {
					t.Error("missing receipt at the ACK deadline while dispatch lookup was blocked")
				}
				if !slices.Equal(handled, []int64{firstID}) {
					t.Errorf("handled %v before dispatch lookup finished", handled)
				}
				if tt.reassign {
					store.user.Store(8)
				}
				close(store.release)
				synctest.Wait()
				frames.releaseEOF()
				err := <-served
				if tt.reassign {
					if err != nil || !slices.Equal(handled, []int64{firstID}) {
						t.Errorf("handled %v, serve = %v, want clean close without dispatching the reassigned frame", handled, err)
					}
				} else if !isClientCloseError(err) || !slices.Equal(handled, []int64{firstID, queuedID}) {
					t.Errorf("handled %v, serve = %v, want both requests once in order and EOF", handled, err)
				}
			})
		})
	}
}

func TestDispatchPreservesDueAckDuringReceiptLookup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := ackTestKey()
		store := &blockedDispatchStore{
			logoutReadAheadAckStore: &logoutReadAheadAckStore{key: key},
			started:                 make(chan struct{}),
			release:                 make(chan struct{}),
		}
		store.user.Store(7)
		const firstID, secondID = 1 << 32, 2 << 32
		frames := newHeldEOFRegistrationFrameConn(
			ackTestFrame(t, key, firstID, &tg.HelpGetConfigRequest{}),
			ackTestFrame(t, key, secondID, &tg.HelpGetConfigRequest{}),
		)
		first, second := make(chan struct{}), make(chan struct{})
		var handled []int64
		// Exercise the real dispatch ACK enqueue after claimReadAhead marks the
		// second frame as dispatching.
		handler := NewDispatcher().HandleFunc(tg.HelpGetConfigRequestTypeID, func(c *Conn, req *Request) error {
			handled = append(handled, req.MsgID)
			if req.MsgID == firstID {
				<-first
			} else {
				<-second
			}
			return c.SendResult(req, &tg.BoolTrue{})
		})
		server := New(exchange.PrivateKey{}, 2, store, handler, nil)
		ctx := t.Context()
		served := make(chan error, 1)
		go func() { served <- server.serveConnWithContexts(ctx, ctx, frames, netip.Addr{}, nil, nil) }()
		synctest.Wait()
		store.blockNext.Store(true)
		time.Sleep(ackDelay)
		synctest.Wait()
		select {
		case <-store.started:
		default:
			t.Error("receipt lookup did not start at the ACK deadline")
		}
		if hasAckMessageID(t, frames.registrationTestFrameConn, key, secondID) {
			t.Error("second frame acknowledged before either lookup completed")
		}
		// The receipt validation is still blocked. Dispatch takes ownership of
		// the frame and must preserve its expired ACK deadline independently.
		close(first)
		synctest.Wait()
		if !slices.Equal(handled, []int64{firstID, secondID}) {
			t.Errorf("handled %v, want the second RPC running during the receipt lookup", handled)
		}
		if !hasAckMessageID(t, frames.registrationTestFrameConn, key, secondID) {
			t.Error("dispatch dropped the due ACK while receipt revalidation remained blocked")
		}
		close(store.release)
		synctest.Wait()
		if !hasAckMessageID(t, frames.registrationTestFrameConn, key, secondID) {
			t.Error("dispatch restarted the ACK delay while the second RPC was blocked")
		}
		close(second)
		synctest.Wait()
		frames.releaseEOF()
		if err := <-served; !isClientCloseError(err) {
			t.Errorf("serve = %v, want EOF", err)
		}
	})
}

type blockedReceiptStore struct {
	AuthKeyStore

	started chan struct{}
	release chan struct{}
}

func (s *blockedReceiptStore) Resolve(ctx context.Context, _ [8]byte, _ time.Duration) (AuthKeyResolution, bool, error) {
	close(s.started)
	select {
	case <-ctx.Done():
		return AuthKeyResolution{}, false, ctx.Err()
	case <-s.release:
		return AuthKeyResolution{}, false, errors.New("private store detail")
	}
}

func checkReceiptLookupLog(t *testing.T, sink *serverErrorLogSink, want bool) {
	t.Helper()
	found := false
	for _, record := range sink.snapshot() {
		if strings.Contains(record.message, "auth key lookup failed") {
			found = true
		}
	}
	if found != want {
		t.Errorf("auth key lookup failure logged = %t, want %t", found, want)
	}
}

func TestOrdinaryAckDoesNotWaitForReceiptLookup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := ackTestKey()
		wire := newRegistrationTestFrameConn()
		store := &blockedReceiptStore{started: make(chan struct{}), release: make(chan struct{})}
		sink := &serverErrorLogSink{}
		server := New(exchange.PrivateKey{}, 2, store, nil, slog.New(sink))
		c := NewTestConn(wire, key)
		c.SetLog(server.log)
		c.setSession(42)
		c.admitAckBinding(server)
		const runningID, queuedID = 1 << 32, 2 << 32
		c.queueRPCAck(&Request{MsgID: runningID}, tg.HelpGetConfigRequestTypeID)
		reader := peerFrameReader{conn: c}
		frame := ackTestFrame(t, key, queuedID, &tg.HelpGetConfigRequest{})
		reader.resumeHeldAcks([]peerFrameResult{readAheadTestFrame(c, frame)})
		synctest.Wait()
		time.Sleep(ackDelay)
		synctest.Wait()
		select {
		case <-store.started:
		default:
			t.Error("receipt lookup did not start")
		}
		if !hasAckMessageID(t, wire, key, runningID) {
			t.Error("running RPC missed the ACK deadline during the blocked lookup")
		}
		close(store.release)
		synctest.Wait()
		if hasAckMessageID(t, wire, key, queuedID) {
			t.Error("acknowledged a frame after a failed lookup")
		}
		checkReceiptLookupLog(t, sink, true)
	})
}

func TestReaderStopsBindingLookupAtReadDeadline(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "cancel"
		if fail {
			name = "store failure"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				wire := newHeldEOFRegistrationFrameConn(ackTestFrame(t, key, 1<<32, &tg.AuthSignInRequest{}))
				store := &blockedReceiptStore{started: make(chan struct{}), release: make(chan struct{})}
				sink := &serverErrorLogSink{}
				server := New(exchange.PrivateKey{}, 2, store, nil, slog.New(sink))
				c := NewTestConn(wire, key)
				c.SetLog(server.log)
				c.setSession(42)
				c.admitAckBinding(server)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				reader := &peerFrameReader{server: server, requestCtx: ctx, transport: wire, conn: c}
				reader.prefetch(false)
				<-store.started
				if fail {
					close(store.release)
				}
				done := make(chan error, 1)
				go func() {
					_, _, _, err := reader.next(ctx, time.Now().Add(time.Second), true)
					done <- err
				}()
				synctest.Wait()
				time.Sleep(time.Second)
				synctest.Wait()
				select {
				case err := <-done:
					if fail && err != nil || !fail && !errors.Is(err, errIdleReadTimeout) {
						t.Errorf("reader returned %v", err)
					}
				default:
					cancel()
					t.Errorf("read deadline did not release the binding lookup, returned %v after parent cancellation", <-done)
				}
				wire.releaseEOF()
				reader.join()
				checkReceiptLookupLog(t, sink, fail)
			})
		})
	}
}
