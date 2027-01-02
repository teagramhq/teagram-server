package mtproto

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/transport"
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
			if record.level != slog.LevelWarn || record.attrs["error"] != "internal" || record.attrs["cause"] != "*errors.errorString" {
				t.Errorf("auth key lookup failure log = %s %v, want a warning with the error's type and without its text", record.level, record.attrs)
			}
		}
	}
	if found != want {
		t.Errorf("auth key lookup failure logged = %t, want %t", found, want)
	}
}

// lateReceiptStore answers only once the lookup's deadline has passed, and
// reports no error.
type lateReceiptStore struct {
	*logoutReadAheadAckStore
}

func (s lateReceiptStore) Resolve(ctx context.Context, _ [8]byte, _ time.Duration) (AuthKeyResolution, bool, error) {
	<-ctx.Done()
	return NewPermanentAuthKeyResolution(s.key, 0, false, PendingLogin{}), true, nil
}

func TestLateReceiptLookupWarns(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := ackTestKey()
		wire := newRegistrationTestFrameConn()
		store := lateReceiptStore{&logoutReadAheadAckStore{key: key}}
		sink := &serverErrorLogSink{}
		server := New(exchange.PrivateKey{}, 2, store, nil, slog.New(sink))
		c := NewTestConn(wire, key)
		c.SetLog(server.log)
		c.setSession(42)
		c.admitAckBinding(server)
		const queuedID = 1 << 32
		reader := peerFrameReader{conn: c}
		reader.resumeHeldAcks([]peerFrameResult{readAheadTestFrame(c, ackTestFrame(t, key, queuedID, &tg.HelpGetConfigRequest{}))})
		time.Sleep(ackDelay + c.writeTimeout)
		synctest.Wait()
		if hasAckMessageID(t, wire, key, queuedID) {
			t.Error("acknowledged a frame after a late lookup")
		}
		var warned bool
		for _, record := range sink.snapshot() {
			warned = warned || record.level == slog.LevelWarn && strings.Contains(record.message, "auth key lookup failed")
		}
		if !warned {
			t.Errorf("no warning for a lookup past its deadline: %v", sink.snapshot())
		}
	})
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
				reader.prefetch(nil)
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

// A permanent key's bind is always refused, so it changes no authorization and
// must not hold the receipts of the requests queued behind it.
func TestPermanentKeyBindDoesNotHoldQueuedReceipts(t *testing.T) {
	t.Parallel()
	for _, container := range []bool{false, true} {
		t.Run(fmt.Sprintf("container=%t", container), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				const slowID, bindID, nextID = 1 << 32, 2 << 32, 4 << 32
				var bind bin.Encoder = &tg.AuthBindTempAuthKeyRequest{}
				if container {
					body := encodeDispatchTestBody(t, bind)
					bind = &proto.MessageContainer{Messages: []proto.Message{{ID: bindID - 4, SeqNo: 1, Bytes: len(body), Body: body}}}
				}
				frames := newHeldEOFRegistrationFrameConn(
					ackTestFrame(t, key, slowID, &tg.HelpGetConfigRequest{}),
					ackTestFrame(t, key, bindID, bind),
					ackTestFrame(t, key, nextID, &tg.HelpGetConfigRequest{}),
				)
				release := make(chan struct{})
				server := New(exchange.PrivateKey{}, 2, &logoutReadAheadAckStore{key: key}, HandlerFunc(func(c *Conn, req *Request) error {
					if req.MsgID == slowID {
						<-release
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}), nil)
				served := make(chan error, 1)
				go func() {
					served <- server.serveConnWithContexts(t.Context(), t.Context(), frames, netip.Addr{}, nil, nil)
				}()
				synctest.Wait()
				time.Sleep(ackDelay)
				synctest.Wait()
				if !hasAckMessageID(t, frames.registrationTestFrameConn, key, nextID) {
					t.Error("request behind a permanent key's bind was not acknowledged by ackDelay")
				}
				close(release)
				synctest.Wait()
				frames.releaseEOF()
				if err := <-served; !isClientCloseError(err) {
					t.Errorf("serve = %v, want EOF", err)
				}
			})
		})
	}
}

// One server can accept invokeWithReCaptcha on one listener and refuse it on
// another, so receipts follow the handler of the connection that holds them.
func TestReadAheadReceiptsFollowListenerReCaptchaPolicy(t *testing.T) {
	t.Parallel()

	key := ackTestKey()
	keys := NewMemoryAuthKeyStore()
	if err := keys.Save(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	const slowID, passwordID, nextID = 1 << 32, 2 << 32, 3 << 32
	release := make(chan struct{})
	inner := HandlerFunc(func(c *Conn, req *Request) error {
		if req.MsgID == slowID {
			select {
			case <-release:
			case <-req.Ctx.Done():
				return req.Ctx.Err()
			}
		}
		return c.SendResult(req, &tg.BoolTrue{})
	})
	server := New(exchange.PrivateKey{}, 2, keys, UnpackInvokeWithAfterMsg(inner, nil), nil)
	ctx, cancel := context.WithCancel(t.Context())
	var serving sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		serving.Wait()
	})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)

	listen := func(serve func(net.Listener) error) string {
		l, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		serving.Go(func() {
			if err := serve(l); err != nil {
				t.Errorf("serve WebSocket: %v", err)
			}
		})
		return "ws://" + l.Addr().String() + "/apiws"
	}
	defaultURL := listen(func(l net.Listener) error { return server.ServeWebSocket(ctx, l) })
	publicURL := listen(func(l net.Listener) error {
		return server.ServeWebSocketWithHandler(ctx, l, UnpackInvokeWithAfterMsgAndReCaptcha(inner, nil), nil)
	})

	for _, test := range []struct {
		name     string
		url      string
		wantNext bool
	}{
		{name: "refusing listener", url: defaultURL, wantNext: true},
		{name: "accepting listener", url: publicURL},
	} {
		t.Run(test.name, func(t *testing.T) {
			dialCtx, stop := context.WithTimeout(ctx, 10*time.Second)
			defer stop()
			ws, response, err := websocket.Dial(dialCtx, test.url, nil)
			if response != nil && response.Body != nil {
				defer func() {
					if err := response.Body.Close(); err != nil {
						t.Errorf("close WebSocket response body: %v", err)
					}
				}()
			}
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				// A receive that reached its deadline has already closed the socket.
				if err := ws.CloseNow(); err != nil && !errors.Is(err, net.ErrClosed) {
					t.Logf("close WebSocket: %v", err)
				}
			}()
			client, err := transport.Intermediate.Handshake(websocket.NetConn(ctx, ws, websocket.MessageBinary))
			if err != nil {
				t.Fatal(err)
			}
			for _, frame := range [][]byte{
				ackTestFrame(t, key, slowID, &tg.HelpGetConfigRequest{}),
				ackTestFrame(t, key, passwordID, &tg.InvokeWithReCaptchaRequest{
					Query: &tg.AuthCheckPasswordRequest{Password: &tg.InputCheckPasswordSRP{}},
				}),
				ackTestFrame(t, key, nextID, &tg.HelpGetConfigRequest{}),
			} {
				if err := client.Send(dialCtx, &bin.Buffer{Buf: frame}); err != nil {
					t.Fatal(err)
				}
			}

			// The blocked request's own receipt arrives at ackDelay. Allow the
			// read-ahead receipts, which follow a key read, a second to arrive.
			recvCtx, stopRecv := context.WithTimeout(ctx, 2*ackDelay)
			defer stopRecv()
			var acked []int64
			for !slices.Contains(acked, nextID) {
				var b bin.Buffer
				if err := client.Recv(recvCtx, &b); err != nil {
					break
				}
				message := &crypto.EncryptedMessage{}
				if err := message.DecodeWithoutCopy(&b); err != nil {
					t.Fatal(err)
				}
				data, err := crypto.NewClientCipher(crypto.DefaultRand()).Decrypt(key, message)
				if err != nil {
					t.Fatal(err)
				}
				var ack mt.MsgsAck
				if ack.Decode(&bin.Buffer{Buf: data.Data()}) == nil {
					acked = append(acked, ack.MsgIDs...)
				}
			}
			if !slices.Contains(acked, slowID) {
				t.Fatalf("acknowledged %v, want the blocked request", acked)
			}
			if got := slices.Contains(acked, nextID); got != test.wantNext {
				t.Errorf("request behind invokeWithReCaptcha acknowledged = %t, want %t (acknowledged %v)", got, test.wantNext, acked)
			}
		})
	}
	releaseOnce()
}

type resolvedKeyStore struct {
	*logoutReadAheadAckStore

	resolution AuthKeyResolution
}

func (s resolvedKeyStore) Resolve(_ context.Context, id [8]byte, _ time.Duration) (AuthKeyResolution, bool, error) {
	if id != s.key.ID {
		return AuthKeyResolution{}, false, nil
	}
	return s.resolution, true, nil
}

func TestRefusedTemporaryKeyChangeDoesNotHoldQueuedReceipts(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		bound   bool
		request bin.Encoder
	}{
		{name: "bind on a bound key", bound: true, request: &tg.AuthBindTempAuthKeyRequest{}},
		{name: "sign in on an unbound key", request: &tg.AuthSignInRequest{}},
	} {
		for _, container := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/container=%t", tt.name, container), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					key := ackTestKey()
					authorizationID, userID := key.IntID(), int64(0)
					if tt.bound {
						authorizationID, userID = key.IntID()+1, 7
					}
					const slowID, changeID, nextID = 1 << 32, 2 << 32, 4 << 32
					change := tt.request
					if container {
						body := encodeDispatchTestBody(t, change)
						change = &proto.MessageContainer{Messages: []proto.Message{{ID: changeID - 4, SeqNo: 1, Bytes: len(body), Body: body}}}
					}
					frames := newHeldEOFRegistrationFrameConn(
						ackTestFrame(t, key, slowID, &tg.HelpGetConfigRequest{}),
						ackTestFrame(t, key, changeID, change),
						ackTestFrame(t, key, nextID, &tg.HelpGetConfigRequest{}),
					)
					base := &logoutReadAheadAckStore{key: key}
					base.user.Store(userID)
					keys := resolvedKeyStore{
						logoutReadAheadAckStore: base,
						resolution: NewTemporaryAuthKeyResolution(
							key, authorizationID, userID, false, PendingLogin{}, time.Now().Add(time.Hour),
						),
					}
					release := make(chan struct{})
					server := New(exchange.PrivateKey{}, 2, keys, HandlerFunc(func(c *Conn, req *Request) error {
						if req.MsgID == slowID {
							<-release
						}
						return c.SendResult(req, &tg.BoolTrue{})
					}), nil)
					served := make(chan error, 1)
					go func() {
						served <- server.serveConnWithContexts(t.Context(), t.Context(), frames, netip.Addr{}, nil, nil)
					}()
					synctest.Wait()
					time.Sleep(ackDelay)
					synctest.Wait()
					if !hasAckMessageID(t, frames.registrationTestFrameConn, key, nextID) {
						t.Error("request behind a refused change was not acknowledged by ackDelay")
					}
					close(release)
					synctest.Wait()
					frames.releaseEOF()
					if err := <-served; !isClientCloseError(err) {
						t.Errorf("serve = %v, want EOF", err)
					}
				})
			})
		}
	}
}

func TestExpiredLogOutDoesNotHoldQueuedReceipts(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		age       time.Duration
		container bool
		wantAck   bool
	}{
		{name: "expired request", age: msgIDMaxPast + time.Minute, wantAck: true},
		{name: "expired container entry", age: msgIDMaxPast + time.Minute, container: true, wantAck: true},
		{name: "current request"},
		{name: "current container entry", container: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				msgID := func(at time.Time) int64 { return int64(proto.NewMessageID(at, proto.MessageFromClient)) }
				now := time.Now()
				slowID := msgID(now)
				logoutID := msgID(now.Add(time.Second - tt.age))
				containerID := msgID(now.Add(2 * time.Second))
				nextID := msgID(now.Add(3 * time.Second))
				frameID, logout := logoutID, bin.Encoder(&tg.AuthLogOutRequest{})
				if tt.container {
					body := encodeDispatchTestBody(t, logout)
					logout = &proto.MessageContainer{Messages: []proto.Message{{ID: logoutID, SeqNo: 1, Bytes: len(body), Body: body}}}
					frameID = containerID
				}
				frames := newHeldEOFRegistrationFrameConn(
					ackTestFrame(t, key, slowID, &tg.HelpGetConfigRequest{}),
					ackTestFrame(t, key, frameID, logout),
					ackTestFrame(t, key, nextID, &tg.HelpGetConfigRequest{}),
				)
				release := make(chan struct{})
				server := New(exchange.PrivateKey{}, 2, &logoutReadAheadAckStore{key: key}, HandlerFunc(func(c *Conn, req *Request) error {
					if req.MsgID == slowID {
						<-release
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}), nil)
				server.checkMsgIDTime = true
				served := make(chan error, 1)
				go func() {
					served <- server.serveConnWithContexts(t.Context(), t.Context(), frames, netip.Addr{}, nil, nil)
				}()
				synctest.Wait()
				time.Sleep(ackDelay)
				synctest.Wait()
				if got := hasAckMessageID(t, frames.registrationTestFrameConn, key, nextID); got != tt.wantAck {
					t.Errorf("following request acknowledged by ackDelay = %t, want %t", got, tt.wantAck)
				}
				close(release)
				synctest.Wait()
				frames.releaseEOF()
				if err := <-served; !isClientCloseError(err) {
					t.Errorf("serve = %v, want EOF", err)
				}
			})
		})
	}
}
