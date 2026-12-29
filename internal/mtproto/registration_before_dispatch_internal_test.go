package mtproto

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/store"
)

type delayedRegistrationKeyStore struct {
	key              crypto.AuthKey
	lookups          atomic.Int32
	touches          atomic.Int32
	registrationRead chan struct{}
	releaseRead      chan struct{}
	registrationErr  error // returned by the registration-time read
}

func (s *delayedRegistrationKeyStore) Save(context.Context, crypto.AuthKey) error { return nil }

func (s *delayedRegistrationKeyStore) Get(_ context.Context, _ [8]byte, _ time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	if s.lookups.Add(1) == 2 {
		close(s.registrationRead)
		<-s.releaseRead
		if s.registrationErr != nil {
			return crypto.AuthKey{}, 0, false, PendingLogin{}, false, s.registrationErr
		}
	}
	return s.key, 7, false, PendingLogin{}, true, nil
}

func (s *delayedRegistrationKeyStore) Touch(context.Context, [8]byte) error {
	s.touches.Add(1)
	return nil
}

type sameUserRevalidationRefusalStore struct {
	initialKey       crypto.AuthKey
	switchedKey      crypto.AuthKey
	switchedKeyReads atomic.Int32
	registrationRead chan struct{}
	releaseRead      chan struct{}
	releaseOnce      sync.Once
}

func (s *sameUserRevalidationRefusalStore) Save(context.Context, crypto.AuthKey) error {
	return nil
}

func (s *sameUserRevalidationRefusalStore) Get(_ context.Context, id [8]byte, _ time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	switch id {
	case s.initialKey.ID:
		return s.initialKey, 7, false, PendingLogin{}, true, nil
	case s.switchedKey.ID:
		if s.switchedKeyReads.Add(1) == 1 {
			return s.switchedKey, 7, false, PendingLogin{}, true, nil
		}
		close(s.registrationRead)
		<-s.releaseRead
		return crypto.AuthKey{}, 0, false, PendingLogin{}, false, nil
	default:
		return crypto.AuthKey{}, 0, false, PendingLogin{}, false, nil
	}
}

func (s *sameUserRevalidationRefusalStore) Touch(context.Context, [8]byte) error { return nil }

func (s *sameUserRevalidationRefusalStore) releaseRegistrationRead() {
	s.releaseOnce.Do(func() { close(s.releaseRead) })
}

type registrationTestFrameConn struct {
	*authorizationFrameConn

	mu      sync.Mutex
	sent    [][]byte
	sendErr error
	closed  atomic.Bool
}

type heldEOFRegistrationFrameConn struct {
	*registrationTestFrameConn

	eof     chan struct{}
	eofOnce sync.Once
}

func newHeldEOFRegistrationFrameConn(frames ...[]byte) *heldEOFRegistrationFrameConn {
	return &heldEOFRegistrationFrameConn{
		registrationTestFrameConn: newRegistrationTestFrameConn(frames...),
		eof:                       make(chan struct{}),
	}
}

func (c *heldEOFRegistrationFrameConn) Recv(ctx context.Context, b *bin.Buffer) error {
	if c.i >= len(c.frames) {
		select {
		case <-c.eof:
			return io.EOF
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return c.authorizationFrameConn.Recv(ctx, b)
}

func (c *heldEOFRegistrationFrameConn) releaseEOF() {
	c.eofOnce.Do(func() { close(c.eof) })
}

func (c *heldEOFRegistrationFrameConn) Close() error {
	c.releaseEOF()
	return c.registrationTestFrameConn.Close()
}

func newRegistrationTestFrameConn(frames ...[]byte) *registrationTestFrameConn {
	return &registrationTestFrameConn{authorizationFrameConn: &authorizationFrameConn{frames: frames}}
}

func (c *registrationTestFrameConn) Send(_ context.Context, b *bin.Buffer) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sendErr != nil {
		return c.sendErr
	}
	c.sent = append(c.sent, b.Copy())
	return nil
}

func (c *registrationTestFrameConn) Close() error {
	c.closed.Store(true)
	return nil
}

func (c *registrationTestFrameConn) sentCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.sent)
}

type sessionBarrierObservedFrameConn struct {
	*registrationTestFrameConn

	barrier           *sessionCreatedBarrier
	sentBeforeBarrier atomic.Bool
}

func (c *sessionBarrierObservedFrameConn) Send(ctx context.Context, b *bin.Buffer) error {
	select {
	case <-c.barrier.done:
	default:
		c.sentBeforeBarrier.Store(true)
	}
	return c.registrationTestFrameConn.Send(ctx, b)
}

type sessionBarrierBlockingEncoder struct {
	entered     chan struct{}
	release     chan struct{}
	once        sync.Once
	releaseOnce sync.Once
}

func (e *sessionBarrierBlockingEncoder) ForLayer(int64, bool) bin.Encoder { return e }

func (e *sessionBarrierBlockingEncoder) Encode(b *bin.Buffer) error {
	e.once.Do(func() { close(e.entered) })
	<-e.release
	return (&mt.Pong{PingID: 2}).Encode(b)
}

func (e *sessionBarrierBlockingEncoder) releaseEncoding() {
	e.releaseOnce.Do(func() { close(e.release) })
}

func (c *registrationTestFrameConn) sentBodies(t *testing.T, key crypto.AuthKey) [][]byte {
	t.Helper()
	c.mu.Lock()
	frames := make([][]byte, len(c.sent))
	for i := range c.sent {
		frames[i] = append([]byte(nil), c.sent[i]...)
	}
	c.mu.Unlock()

	cipher := crypto.NewClientCipher(crypto.DefaultRand())
	bodies := make([][]byte, 0, len(frames))
	for _, frame := range frames {
		message := &crypto.EncryptedMessage{}
		if err := message.DecodeWithoutCopy(&bin.Buffer{Buf: frame}); err != nil {
			t.Fatalf("decode server frame: %v", err)
		}
		decrypted, err := cipher.Decrypt(key, message)
		if err != nil {
			t.Fatalf("decrypt server frame: %v", err)
		}
		bodies = append(bodies, append([]byte(nil), decrypted.Data()...))
	}
	return bodies
}

func registrationWatchCount(server *Server) int {
	server.registry.mu.Lock()
	defer server.registry.mu.Unlock()
	return len(server.registry.registering)
}

func TestSignedInSocketRegistersBeforeRequestDispatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		request    bin.Encoder
		concurrent bool
	}{
		{name: "regular request", request: &tg.HelpGetConfigRequest{}},
		{name: "concurrent request", request: &tg.MessagesGetSearchCountersRequest{Peer: &tg.InputPeerEmpty{}}, concurrent: true},
		{name: "first-frame logout", request: &tg.AuthLogOutRequest{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			key := authorizationRebindTestKey()
			store := &delayedRegistrationKeyStore{
				key: key, registrationRead: make(chan struct{}), releaseRead: make(chan struct{}),
			}
			conn := newHeldEOFRegistrationFrameConn(authorizationFrame(t, key, 42, 1<<32, tt.request))
			t.Cleanup(conn.releaseEOF)
			server := New(exchange.PrivateKey{}, 2, store, nil, nil)
			var handlerEntered atomic.Bool
			handlerObserved := make(chan struct {
				registered        bool
				pushed            bool
				pushWrote         bool
				concurrentPending bool
			}, 1)
			handler := HandlerFunc(func(c *Conn, req *Request) error {
				handlerEntered.Store(true)
				concurrentPending := c.concurrentRPCs.pending()
				registered := false
				for _, registeredConn := range server.Registry().Conns(7) {
					registered = registered || registeredConn == c
				}
				writesBefore := conn.sentCount()
				pushed, err := c.PushTo(req.Ctx, 7, &mt.Pong{PingID: 1}, 0)
				if err != nil {
					return err
				}
				handlerObserved <- struct {
					registered        bool
					pushed            bool
					pushWrote         bool
					concurrentPending bool
				}{registered, pushed, conn.sentCount() > writesBefore, concurrentPending}
				return c.SendResult(req, &tg.BoolTrue{})
			})
			dispatch := UnpackInvoke(handler)
			if tt.concurrent {
				dispatch = ConcurrentRPCs(dispatch, tg.MessagesGetSearchCountersRequestTypeID)
			}
			server.handler = dispatch

			served := make(chan error, 1)
			go func() {
				served <- server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
			}()

			select {
			case <-store.registrationRead:
			case <-time.After(5 * time.Second):
				close(store.releaseRead)
				t.Fatal("registration-time key read did not start")
			}

			if got := conn.sentCount(); got != 0 {
				t.Errorf("writes before registration completed = %d, want none", got)
			}
			if got := len(server.Registry().Conns(7)); got != 0 {
				t.Errorf("registered sockets while the admission read is delayed = %d, want none", got)
			}
			if handlerEntered.Load() {
				t.Error("handler ran before the registration-time key read completed")
			}

			close(store.releaseRead)
			var observed struct {
				registered        bool
				pushed            bool
				pushWrote         bool
				concurrentPending bool
			}
			select {
			case observed = <-handlerObserved:
			case <-time.After(5 * time.Second):
				t.Fatal("handler did not receive the request after registration")
			}
			if !observed.registered {
				t.Error("handler received the request before its socket was registered")
			}
			if !observed.pushed || !observed.pushWrote {
				t.Errorf("push at handler entry: accepted=%t wrote=%t, want accepted and written", observed.pushed, observed.pushWrote)
			}
			if observed.concurrentPending != tt.concurrent {
				t.Errorf("concurrent RPCs pending at handler entry = %t, want %t", observed.concurrentPending, tt.concurrent)
			}

			conn.releaseEOF()
			if err := <-served; !errors.Is(err, io.EOF) {
				t.Fatalf("serveConn = %v, want scripted EOF", err)
			}
		})
	}
}

func TestFailedRegistrationKeyReadIsRefusedBeforeRequestDispatch(t *testing.T) {
	t.Parallel()
	onBothDispatchPaths(t, func(t *testing.T, request bin.Encoder, wrap func(Handler) Handler) {
		t.Helper()
		key := authorizationRebindTestKey()
		readErr := errors.New("key store unavailable")
		store := &delayedRegistrationKeyStore{
			key: key, registrationRead: make(chan struct{}), releaseRead: make(chan struct{}),
			registrationErr: readErr,
		}
		close(store.releaseRead)
		var handled atomic.Int32
		server := New(exchange.PrivateKey{}, 2, store, wrap(UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
			handled.Add(1)
			return c.SendResult(req, &tg.BoolTrue{})
		}))), nil)
		recorder := &statusRecorder{}
		server.OnStatusChange(recorder.record)
		conn := newRegistrationTestFrameConn(authorizationFrame(t, key, 42, 1<<32, request))

		err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
		if !errors.Is(err, errAuthKeyLookupFailure) || !errors.Is(err, readErr) {
			t.Fatalf("serveConn = %v, want the failed key read", err)
		}
		if got := store.lookups.Load(); got != 2 {
			t.Errorf("key reads = %d, want the frame lookup and the failed registration read", got)
		}
		if got := handled.Load(); got != 0 {
			t.Errorf("handler calls = %d, want none", got)
		}
		if got := conn.sentCount(); got != 0 {
			t.Errorf("writes for refused frame = %d, want none", got)
		}
		if !conn.closed.Load() {
			t.Error("socket stayed open after the failed key read")
		}
		if got := server.Registry().TotalConns(); got != 0 {
			t.Errorf("registered sockets = %d, want none", got)
		}
		if got := registrationWatchCount(server); got != 0 {
			t.Errorf("registration watches = %d, want none", got)
		}
		if got := recorder.snapshot(); len(got) != 0 {
			t.Errorf("presence changes = %v, want none", got)
		}
	})
}

func TestPushDuringContainerRPCBeforeLayerDeclaration(t *testing.T) {
	t.Parallel()
	assertPushBeforeContainerLayer(t, false)
}

func TestQueuedIndependentPushWakesBeforeContainerLayer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertPushBeforeContainerLayer(t, true)
	})
}

func assertPushBeforeContainerLayer(t *testing.T, queueAtRegistration bool) {
	t.Helper()

	first := encodeDispatchTestBody(t, &tg.HelpGetConfigRequest{})
	layer := encodeDispatchTestBody(t, &tg.InvokeWithLayerRequest{Layer: 230, Query: &tg.HelpGetConfigRequest{}})
	container := &proto.MessageContainer{Messages: []proto.Message{
		{ID: 2 << 32, SeqNo: 1, Bytes: len(first), Body: first},
		{ID: 3 << 32, SeqNo: 3, Bytes: len(layer), Body: layer},
	}}
	key := authorizationRebindTestKey()
	store := &delayedRegistrationKeyStore{
		key: key, registrationRead: make(chan struct{}), releaseRead: make(chan struct{}),
	}
	close(store.releaseRead)
	wire := newRegistrationTestFrameConn(authorizationFrame(t, key, 42, 4<<32, container))
	server := New(exchange.PrivateKey{}, 2, store, nil, nil)
	pushDone := make(chan error, 1)
	push := func(ctx context.Context, conn *Conn) {
		pushCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		pushed, err := conn.PushTo(pushCtx, 7, &tg.UpdatesTooLong{}, 0)
		if err == nil && !pushed {
			err = errors.New("UpdatesTooLong was not written")
		}
		pushDone <- err
	}
	if queueAtRegistration {
		server.OnStatusChange(func(ctx context.Context, userID int64, online bool) {
			if userID != 7 || !online {
				return
			}
			go push(ctx, server.Registry().Conns(userID)[0])
			synctest.Wait()
			if wire.sentCount() != 0 {
				t.Error("push escaped before new_session_created")
			}
		})
	}
	entered := make(chan *Conn, 1)
	release := make(chan struct{})
	server.handler = UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		if req.MsgID == 2<<32 {
			entered <- c
			select {
			case <-release:
			case <-req.Ctx.Done():
				return req.Ctx.Err()
			}
		}
		return c.SendResult(req, &tg.BoolTrue{})
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	served := make(chan error, 1)
	go func() {
		served <- server.serveConn(ctx, wire, netip.MustParseAddr("203.0.113.7"), nil)
	}()
	var conn *Conn
	select {
	case conn = <-entered:
	case err := <-served:
		t.Fatalf("serveConn ended before the first RPC: %v", err)
	case <-ctx.Done():
		t.Fatal("first container RPC did not start")
	}
	if !queueAtRegistration {
		push(ctx, conn)
	}
	select {
	case err := <-pushDone:
		if err != nil {
			t.Fatalf("push before the first container RPC returned: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("push did not finish during the first container RPC")
	}
	bodies := wire.sentBodies(t, key)
	if len(bodies) < 2 {
		t.Fatalf("got %d writes during the first RPC, want new_session_created followed by the push", len(bodies))
	}
	var created mt.NewSessionCreated
	if err := created.Decode(&bin.Buffer{Buf: bodies[0]}); err != nil {
		t.Fatalf("first server frame is not new_session_created: %v", err)
	}
	if !slices.ContainsFunc(bodies[1:], func(body []byte) bool {
		return len(body) >= 4 && binary.LittleEndian.Uint32(body) == tg.UpdatesTooLongTypeID
	}) {
		t.Fatal("no update on the wire while the first RPC was blocked")
	}
	if layer, known := conn.DeclaredLayer(); known {
		t.Fatalf("layer %d was applied before the declaring entry ran", layer)
	}
	close(release)
	if err := <-served; !errors.Is(err, io.EOF) {
		t.Fatalf("serveConn = %v, want scripted EOF", err)
	}
	if layer, known := conn.DeclaredLayer(); !known || layer != 230 {
		t.Fatalf("layer after the second entry = (%d, %t), want (230, true)", layer, known)
	}
}

func TestQueuedIndependentPushesKeepWriteOrderAcrossCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key := authorizationRebindTestKey()
		wire := newRegistrationTestFrameConn()
		conn := NewTestConn(wire, key)
		conn.SetOwner(7)
		barrier := conn.setSessionForDispatch(42)
		queue := func(ctx context.Context, enc bin.Encoder) {
			go func() {
				pushed, err := conn.PushTo(ctx, 7, enc, 0)
				if ctx.Err() != nil && errors.Is(err, ctx.Err()) && !pushed {
					return
				}
				if err != nil || !pushed {
					t.Errorf("push [%T] = (%t, %v)", enc, pushed, err)
				}
			}()
			synctest.Wait()
		}
		first := make(chan struct{})
		queue(t.Context(), queuedKeyChangePushEncoder{ready: first})
		ctx, cancel := context.WithCancel(t.Context())
		queue(ctx, &tg.MessageReplyHeader{ReplyToMsgID: 2})
		queue(t.Context(), &mt.Pong{PingID: 3})
		cancel()
		synctest.Wait()
		barrier.allowIndependentPushes()
		synctest.Wait()
		if got := wire.sentCount(); got != 0 {
			t.Errorf("got %d writes while the first push was encoding", got)
		}
		select {
		case <-first:
		default:
			t.Fatal("first queued push did not start encoding after the session notice")
		}
		synctest.Wait()
		bodies := wire.sentBodies(t, key)
		if len(bodies) != 2 {
			t.Fatalf("got %d writes before the layer declaration, want 2", len(bodies))
		}
		for i, want := range []int64{1, 3} {
			var pong mt.Pong
			if err := pong.Decode(&bin.Buffer{Buf: bodies[i]}); err != nil || pong.PingID != want {
				t.Fatalf("push %d: ping ID = %d, err = %v, want %d", i, pong.PingID, err, want)
			}
		}
	})
}

func TestIndependentPushDoesNotPassQueuedLayerDependentPush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wire := newRegistrationTestFrameConn()
		conn := NewTestConn(wire, authorizationRebindTestKey())
		conn.SetOwner(7)
		barrier := conn.setSessionForDispatch(42)
		barrier.allowIndependentPushes()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for _, enc := range []bin.Encoder{&tg.MessageReplyHeader{ReplyToMsgID: 2}, &tg.UpdatesTooLong{}} {
			go func() {
				if pushed, err := conn.PushTo(ctx, 7, enc, 0); pushed || !errors.Is(err, context.Canceled) {
					t.Errorf("push [%T] = (%t, %v), want a canceled wait", enc, pushed, err)
				}
			}()
			synctest.Wait()
		}
		if got := wire.sentCount(); got != 0 {
			t.Fatalf("got %d writes while the earlier push awaited the layer", got)
		}
		cancel()
		synctest.Wait()
		if pushed, err := conn.PushTo(t.Context(), 7, &tg.UpdatesTooLong{}, 0); !pushed || err != nil {
			t.Fatalf("push after canceled waits = (%t, %v), want a write", pushed, err)
		}
	})
}

func TestQueuedPushUsesFirstDeclaredLayerBeforeSessionRelease(t *testing.T) {
	t.Parallel()

	var layerBody bin.Buffer
	if err := (&tg.InvokeWithLayerRequest{Layer: 230, Query: &tg.HelpGetConfigRequest{}}).Encode(&layerBody); err != nil {
		t.Fatal(err)
	}
	wrapContainer := func(messageID int64, body []byte) []byte {
		t.Helper()
		var encoded bin.Buffer
		container := &proto.MessageContainer{Messages: []proto.Message{{
			ID: messageID, SeqNo: 1, Bytes: len(body), Body: body,
		}}}
		if err := container.Encode(&encoded); err != nil {
			t.Fatal(err)
		}
		return encoded.Copy()
	}
	deepLayerBody := layerBody.Copy()
	for _, messageID := range []int64{6 << 32, 5 << 32, 4 << 32} {
		deepLayerBody = wrapContainer(messageID, deepLayerBody)
	}
	tests := []struct {
		name             string
		body             bin.Encoder
		blockBeforeLayer bool
	}{
		{name: "direct", body: &tg.InvokeWithLayerRequest{Layer: 230, Query: &tg.HelpGetConfigRequest{}}},
		{name: "gzip", body: &proto.GZIP{Data: layerBody.Copy()}},
		{
			name:             "container",
			blockBeforeLayer: true,
			body: func() bin.Encoder {
				var priorRequest bin.Buffer
				if err := (&tg.HelpGetConfigRequest{}).Encode(&priorRequest); err != nil {
					t.Fatal(err)
				}
				return &proto.MessageContainer{Messages: []proto.Message{
					{ID: 2 << 32, SeqNo: 1, Bytes: priorRequest.Len(), Body: priorRequest.Copy()},
					{ID: 3 << 32, SeqNo: 3, Bytes: layerBody.Len(), Body: layerBody.Copy()},
				}}
			}(),
		},
		{
			name:             "four nested containers",
			blockBeforeLayer: true,
			body: func() bin.Encoder {
				var priorRequest bin.Buffer
				if err := (&tg.HelpGetConfigRequest{}).Encode(&priorRequest); err != nil {
					t.Fatal(err)
				}
				return &proto.MessageContainer{Messages: []proto.Message{
					{ID: 2 << 32, SeqNo: 1, Bytes: priorRequest.Len(), Body: priorRequest.Copy()},
					{ID: 3 << 32, SeqNo: 3, Bytes: len(deepLayerBody), Body: deepLayerBody},
				}}
			}(),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			key := authorizationRebindTestKey()
			store := &delayedRegistrationKeyStore{
				key: key, registrationRead: make(chan struct{}), releaseRead: make(chan struct{}),
			}
			close(store.releaseRead)
			frame := authorizationFrame(t, key, 42, 12<<32, test.body)
			conn := newRegistrationTestFrameConn(frame)
			server := New(exchange.PrivateKey{}, 2, store, nil, nil)
			pushDone := make(chan error, 1)
			firstEntered := make(chan struct{})
			releaseFirst := make(chan struct{})
			var releaseFirstOnce sync.Once
			releaseFirstFrame := func() { releaseFirstOnce.Do(func() { close(releaseFirst) }) }
			t.Cleanup(releaseFirstFrame)
			update := &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{
				Message: &tg.Message{
					ID:      5,
					PeerID:  &tg.PeerUser{UserID: 8},
					Message: "reply",
					ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 3},
				},
				Pts: 1, PtsCount: 1,
			}}, Date: 1, Seq: 1}
			server.OnStatusChange(func(ctx context.Context, userID int64, online bool) {
				if userID != 7 || !online {
					return
				}
				conns := server.Registry().Conns(userID)
				if len(conns) != 1 {
					pushDone <- errors.New("online callback did not find the admitted socket")
					return
				}
				go func() {
					pushed, err := conns[0].PushTo(ctx, userID, update, 0)
					if err == nil && !pushed {
						err = errors.New("queued layer compatibility push was not written")
					}
					pushDone <- err
				}()
				deadline := time.NewTimer(5 * time.Second)
				defer deadline.Stop()
				for conns[0].pushState.Load()&pushAdmissionCount == 0 {
					select {
					case <-deadline.C:
						pushDone <- errors.New("push did not queue behind session-created")
						return
					default:
						runtime.Gosched()
					}
				}
			})
			unpack := UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
				return c.SendResult(req, &tg.BoolTrue{})
			}))
			server.handler = HandlerFunc(func(c *Conn, req *Request) error {
				if test.blockBeforeLayer && req.MsgID == 2<<32 {
					close(firstEntered)
					select {
					case <-releaseFirst:
					case <-req.Ctx.Done():
						return req.Ctx.Err()
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}
				select {
				case err := <-pushDone:
					if err != nil {
						return err
					}
				case <-req.Ctx.Done():
					return req.Ctx.Err()
				}
				return unpack.OnMessage(c, req)
			})
			server.clock = &advancingAuthorizationClock{nanos: atomic.Int64{}}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			served := make(chan error, 1)
			go func() {
				served <- server.serveConn(ctx, conn, netip.MustParseAddr("203.0.113.7"), nil)
			}()
			if test.blockBeforeLayer {
				select {
				case <-firstEntered:
				case <-ctx.Done():
					t.Fatal("container did not reach the request before InvokeWithLayer")
				}
				select {
				case err := <-pushDone:
					t.Fatalf("queued push completed before the container's InvokeWithLayer was accepted: %v", err)
				case <-time.After(ackDelay):
				}
				releaseFirstFrame()
			}
			select {
			case err := <-served:
				if !errors.Is(err, io.EOF) {
					t.Fatalf("serveConn = %v, want scripted EOF", err)
				}
			case <-ctx.Done():
				t.Fatal("serveConn did not finish")
			}
			bodies := conn.sentBodies(t, key)
			var pushedBody []byte
			for _, body := range bodies {
				if len(body) >= 4 && binary.LittleEndian.Uint32(body[:4]) == tg.UpdatesTypeID {
					pushedBody = body
					break
				}
			}
			if pushedBody == nil {
				t.Fatalf("no pushed updates in server bodies: %x", bodies)
			}
			legacyReplyHeader := []byte{0x66, 0xdd, 0x97, 0x1b}
			currentReplyHeader := []byte{0x75, 0xab, 0xb5, 0xdd}
			if !bytes.Contains(pushedBody, legacyReplyHeader) {
				t.Fatalf("layer 230 push lacks the legacy reply header: %x", pushedBody)
			}
			if bytes.Contains(pushedBody, currentReplyHeader) {
				t.Fatalf("layer 230 push contains the current reply header: %x", pushedBody)
			}
		})
	}
}

func TestRequestBodyHasDeclaredLayerThroughGZIPAndContainer(t *testing.T) {
	t.Parallel()

	var layerBody bin.Buffer
	if err := (&tg.InvokeWithLayerRequest{Layer: 230, Query: &tg.HelpGetConfigRequest{}}).Encode(&layerBody); err != nil {
		t.Fatal(err)
	}
	deepContainer := layerBody.Copy()
	for _, messageID := range []int64{5 << 32, 4 << 32, 3 << 32, 2 << 32} {
		var encoded bin.Buffer
		container := &proto.MessageContainer{Messages: []proto.Message{{
			ID: messageID, SeqNo: 1, Bytes: len(deepContainer), Body: deepContainer,
		}}}
		if err := container.Encode(&encoded); err != nil {
			t.Fatal(err)
		}
		deepContainer = encoded.Copy()
	}
	tests := []struct {
		name string
		body bin.Encoder
		buf  []byte
	}{
		{name: "direct", body: &tg.InvokeWithLayerRequest{Layer: 230, Query: &tg.HelpGetConfigRequest{}}},
		{name: "gzip", body: &proto.GZIP{Data: layerBody.Copy()}},
		{name: "container", body: &proto.MessageContainer{Messages: []proto.Message{{
			ID: 2 << 32, SeqNo: 1, Bytes: layerBody.Len(), Body: layerBody.Copy(),
		}}}},
		{name: "four nested containers", buf: deepContainer},
		{name: "ordinary", body: &tg.HelpGetConfigRequest{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var body bin.Buffer
			if test.buf != nil {
				body.Buf = test.buf
			} else if err := test.body.Encode(&body); err != nil {
				t.Fatal(err)
			}
			req := &Request{Buf: &bin.Buffer{Buf: body.Copy()}}
			got := requestBodyHasDeclaredLayer(req)
			want := test.name != "ordinary"
			if got != want {
				t.Fatalf("bodyHasDeclaredLayer = %t, want %t", got, want)
			}
		})
	}
}

func TestPushFromOnlineStatusWaitsForSessionCreated(t *testing.T) {
	t.Parallel()
	assertPushFromOnlineStatusWaitsForSessionCreated(t, false)
}

func TestOrderedPushFromOnlineStatusWaitsForSessionCreated(t *testing.T) {
	t.Parallel()
	assertPushFromOnlineStatusWaitsForSessionCreated(t, true)
}

func assertPushFromOnlineStatusWaitsForSessionCreated(t *testing.T, ordered bool) {
	t.Helper()

	key := authorizationRebindTestKey()
	store := &delayedRegistrationKeyStore{
		key: key, registrationRead: make(chan struct{}), releaseRead: make(chan struct{}),
	}
	close(store.releaseRead)
	conn := newRegistrationTestFrameConn(authorizationFrame(t, key, 42, 1<<32, &tg.HelpGetConfigRequest{}))
	server := New(exchange.PrivateKey{}, 2, store, nil, nil)
	pushResult := make(chan error, 1)
	pushCompleted := make(chan struct{})
	orderedCompletedBeforeAnnouncement := false
	server.OnStatusChange(func(ctx context.Context, userID int64, online bool) {
		if userID != 7 || !online {
			return
		}
		conns := server.Registry().Conns(userID)
		if len(conns) != 1 {
			pushResult <- errors.New("online callback did not find the admitted socket")
			return
		}
		go func() {
			pushCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			var pushed bool
			var err error
			if ordered {
				var stale bool
				pushed, stale, err = conns[0].PushToAtWatermark(pushCtx, userID, 0, &mt.Pong{PingID: 1}, 0)
				if stale && err == nil {
					err = errors.New("online callback ordered push was stale")
				}
			} else {
				pushed, err = conns[0].PushTo(pushCtx, userID, &mt.Pong{PingID: 1}, 0)
			}
			if err == nil && !pushed {
				err = errors.New("online callback push was not written")
			}
			pushResult <- err
			close(pushCompleted)
		}()
		// Run the delivery goroutine while registration's synchronous callback
		// is still on the serve loop, before it can write new_session_created.
		runtime.Gosched()
		if ordered {
			select {
			case <-pushCompleted:
				orderedCompletedBeforeAnnouncement = true
			case <-time.After(100 * time.Millisecond):
			}
		}
	})
	server.handler = UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		select {
		case err := <-pushResult:
			if err != nil {
				return err
			}
		case <-req.Ctx.Done():
			return req.Ctx.Err()
		}
		return c.SendResult(req, &tg.BoolTrue{})
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.serveConn(ctx, conn, netip.MustParseAddr("203.0.113.7"), nil); !errors.Is(err, io.EOF) {
		t.Fatalf("serveConn = %v, want scripted EOF", err)
	}
	if orderedCompletedBeforeAnnouncement {
		t.Fatal("ordered push completed before new_session_created")
	}
	bodies := conn.sentBodies(t, key)
	if len(bodies) == 0 {
		t.Fatal("server wrote no frames")
	}
	var created mt.NewSessionCreated
	if err := created.Decode(&bin.Buffer{Buf: bodies[0]}); err != nil {
		t.Fatalf("first server frame is not new_session_created: %v", err)
	}
}

func TestPushWaitForSessionCreatedHonorsContext(t *testing.T) {
	t.Parallel()

	key := authorizationRebindTestKey()
	transport := newRegistrationTestFrameConn()
	conn := NewTestConn(transport, key)
	conn.SetOwner(7)
	conn.sessionCreated.Store(pendingSessionCreatedBarrier())

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		close(started)
		_, err := conn.PushTo(ctx, 7, &mt.Pong{PingID: 2}, 0)
		result <- err
	}()
	<-started
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for conn.pushState.Load()&pushAdmissionCount == 0 {
		select {
		case <-deadline.C:
			t.Fatal("push did not enter admission before cancellation")
		default:
			runtime.Gosched()
		}
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("PushTo error = %v, want context cancellation", err)
		}
		if !IsPushNotAttempted(err) {
			t.Fatalf("PushTo error = %v, want an unattempted push", err)
		}
	case <-deadline.C:
		t.Fatal("PushTo did not stop after its context was canceled")
	}
	if got := transport.sentCount(); got != 0 {
		t.Errorf("writes while waiting for session-created = %d, want none", got)
	}
}

func TestPushRetriesAfterSessionBarrierReplacementDuringEncode(t *testing.T) {
	t.Parallel()

	key := authorizationRebindTestKey()
	barrierB2 := pendingSessionCreatedBarrier()
	transport := &sessionBarrierObservedFrameConn{
		registrationTestFrameConn: newRegistrationTestFrameConn(),
		barrier:                   barrierB2,
	}
	conn := NewTestConn(transport, key)
	conn.SetOwner(7)
	barrierB1 := readySessionCreatedBarrier()
	conn.sessionCreated.Store(barrierB1)
	encoder := &sessionBarrierBlockingEncoder{entered: make(chan struct{}), release: make(chan struct{})}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(func() {
		conn.sessionCreated.Store(barrierB2)
		encoder.releaseEncoding()
		if err := conn.completeSessionCreated(barrierB2, nil); err != nil {
			t.Errorf("complete replacement barrier during cleanup: %v", err)
		}
		cancel()
	})
	type pushResult struct {
		pushed bool
		err    error
	}
	pushDone := make(chan pushResult, 1)
	go func() {
		pushed, err := conn.PushTo(ctx, 7, encoder, 0)
		pushDone <- pushResult{pushed: pushed, err: err}
	}()

	select {
	case <-encoder.entered:
	case <-ctx.Done():
		t.Fatal("push did not pass barrier B1 and start encoding")
	}
	conn.sessionCreated.Store(barrierB2)
	encoder.releaseEncoding()
	select {
	case result := <-pushDone:
		t.Fatalf("push completed while replacement barrier B2 was pending: pushed=%t err=%v", result.pushed, result.err)
	case <-time.After(100 * time.Millisecond):
	}
	if got := transport.sentCount(); got != 0 {
		t.Fatalf("push writes before barrier B2 completed = %d, want none", got)
	}
	if transport.sentBeforeBarrier.Load() {
		t.Fatal("push transport observed a write before barrier B2 completed")
	}

	if err := conn.completeSessionCreated(barrierB2, nil); err != nil {
		t.Fatalf("complete replacement barrier: %v", err)
	}
	select {
	case result := <-pushDone:
		if result.err != nil {
			t.Fatalf("PushTo error = %v, want nil", result.err)
		}
		if !result.pushed {
			t.Fatal("PushTo returned without writing after barrier B2 completed")
		}
	case <-ctx.Done():
		t.Fatalf("PushTo did not resume after barrier B2 completed: %v", ctx.Err())
	}
	if got := transport.sentCount(); got != 1 {
		t.Errorf("push writes after barrier B2 completed = %d, want exactly one", got)
	}
	if transport.sentBeforeBarrier.Load() {
		t.Error("push transport observed a write before barrier B2 completed")
	}
}

func TestRPCHandleReportsReplacedSessionCreatedBarrier(t *testing.T) {
	t.Parallel()
	for name, refusal := range map[string]error{
		"admitted": nil,
		"refused":  errRegistrationRevoked,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testReplacedSessionCreatedBarrier(t, refusal)
		})
	}
}

func testReplacedSessionCreatedBarrier(t *testing.T, refusal error) {
	t.Helper()
	key := authorizationRebindTestKey()
	transport := newRegistrationTestFrameConn()
	conn := NewTestConn(transport, key)
	server := New(exchange.PrivateKey{}, 2, nil, nil, nil)
	replacement := pendingSessionCreatedBarrier()
	frame := authorizationFrame(t, key, 42, 1<<32, &mt.PingRequest{PingID: 1})
	b := &bin.Buffer{Buf: frame}
	var handled atomic.Bool
	var original *sessionCreatedBarrier
	err := server.rpcHandle(
		context.Background(), conn, b, 7, false, netip.Addr{}, nil,
		nil,
		HandlerFunc(func(*Conn, *Request) error {
			handled.Store(true)
			return nil
		}),
		func(int64) error {
			original = conn.sessionCreated.Load()
			conn.sessionCreated.Store(replacement)
			return refusal
		},
	)
	if !errors.Is(err, errSessionCreatedBarrierReplaced) {
		t.Fatalf("rpcHandle error = %v, want replaced session-created barrier", err)
	}
	if refusal != nil && !errors.Is(err, refusal) {
		t.Errorf("rpcHandle error = %v, want it to keep the refusal %v", err, refusal)
	}
	if handled.Load() {
		t.Error("handler ran after the session-created barrier was replaced")
	}
	if original == nil {
		t.Fatal("rpcHandle did not publish its session-created barrier")
	}
	waitCtx, cancelWait := context.WithTimeout(context.Background(), time.Second)
	defer cancelWait()
	if err := original.wait(waitCtx); !errors.Is(err, refusal) {
		t.Fatalf("wait for replaced barrier = %v, want completion with %v", err, refusal)
	}
	if err := conn.completeSessionCreated(replacement, nil); err != nil {
		t.Fatalf("complete replacement barrier: %v", err)
	}
}

func TestSessionCreatedWriteFailureRemovesAdmittedSocket(t *testing.T) {
	t.Parallel()

	key := authorizationRebindTestKey()
	store := &delayedRegistrationKeyStore{
		key: key, registrationRead: make(chan struct{}), releaseRead: make(chan struct{}),
	}
	close(store.releaseRead)
	conn := newRegistrationTestFrameConn(authorizationFrame(t, key, 42, 1<<32, &tg.HelpGetConfigRequest{}))
	conn.sendErr = errors.New("scripted send failure")
	var handled atomic.Int32
	server := New(exchange.PrivateKey{}, 2, store, UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		handled.Add(1)
		return c.SendResult(req, &tg.BoolTrue{})
	})), nil)
	recorder := &statusRecorder{}
	server.OnStatusChange(recorder.record)

	if err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil); err == nil {
		t.Fatal("serveConn succeeded after new_session_created failed to write")
	}
	if got := handled.Load(); got != 0 {
		t.Errorf("handler calls after session-created write failure = %d, want none", got)
	}
	if got := server.Registry().Conns(7); len(got) != 0 {
		t.Errorf("registered sockets after session-created write failure = %d, want none", len(got))
	}
	if got := server.Registry().TotalConns(); got != 0 {
		t.Errorf("registered connection count after session-created write failure = %d, want 0", got)
	}
	if !conn.closed.Load() {
		t.Error("socket stayed open after session-created write failure")
	}
	if got := recorder.snapshot(); len(got) != 2 || !got[0] || got[1] {
		t.Errorf("presence changes after session-created write failure = %v, want online then offline", got)
	}
}

// onBothDispatchPaths runs a refusal case with the refused request answered on
// the serve loop and, marked concurrent, off it.
func onBothDispatchPaths(t *testing.T, run func(t *testing.T, request bin.Encoder, wrap func(Handler) Handler)) {
	t.Helper()
	t.Run("serve loop", func(t *testing.T) {
		t.Parallel()
		run(t, &tg.HelpGetConfigRequest{}, func(h Handler) Handler { return h })
	})
	t.Run("concurrent", func(t *testing.T) {
		t.Parallel()
		run(t, &tg.MessagesGetSearchCountersRequest{Peer: &tg.InputPeerEmpty{}}, func(h Handler) Handler {
			return ConcurrentRPCs(h, tg.MessagesGetSearchCountersRequestTypeID)
		})
	})
}

func TestSocketAtUserCapIsRefusedBeforeRequestDispatch(t *testing.T) {
	t.Parallel()
	onBothDispatchPaths(t, func(t *testing.T, request bin.Encoder, wrap func(Handler) Handler) {
		t.Helper()
		key := authorizationRebindTestKey()
		store := &delayedRegistrationKeyStore{
			key: key, registrationRead: make(chan struct{}), releaseRead: make(chan struct{}),
		}
		close(store.releaseRead)
		var handled atomic.Int32
		sink := &serverErrorLogSink{}
		server := New(exchange.PrivateKey{}, 2, store, wrap(UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
			handled.Add(1)
			return c.SendResult(req, &tg.BoolTrue{})
		}))), slog.New(sink))
		if err := server.Registry().setMaxUserConns(1); err != nil {
			t.Fatalf("set user connection cap: %v", err)
		}
		existing := NewTestConn(&keyBindingTestTransport{}, switchTestKey(0x40))
		if !server.Registry().Add(7, existing) {
			t.Fatal("could not occupy user's only socket slot")
		}
		defer server.Registry().Remove(7, existing)
		recorder := &statusRecorder{}
		server.OnStatusChange(recorder.record)
		conn := newRegistrationTestFrameConn(authorizationFrame(t, key, 42, 1<<32, request))

		if err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil); err != nil {
			t.Fatalf("serveConn = %v, want clean refusal", err)
		}
		requireLogAttrs(t, sink, "at user cap", map[string]any{
			"msg_id": int64(1 << 32), "user_id": int64(7), "auth_key_id": hex.EncodeToString(key.ID[:]),
		})
		if conn.i != 1 {
			t.Errorf("socket read %d frames, want only the refused frame", conn.i)
		}
		if got := handled.Load(); got != 0 {
			t.Errorf("handler calls = %d, want none at the user cap", got)
		}
		if got := conn.sentCount(); got != 0 {
			t.Errorf("writes for refused frame = %d, want none", got)
		}
		if !conn.closed.Load() {
			t.Error("socket stayed open after user-cap refusal")
		}
		if got := server.Registry().Conns(7); len(got) != 1 || got[0] != existing {
			t.Errorf("user's sockets after refusal = %v, want only the existing socket", got)
		}
		if got := registrationWatchCount(server); got != 0 {
			t.Errorf("registration watches after refusal = %d, want none", got)
		}
		if got := recorder.snapshot(); len(got) != 0 {
			t.Errorf("presence changes after refusal = %v, want none", got)
		}
	})
}

// A sign-in frame has no user to register under until its handler has run, so
// the socket is registered ahead of the frame that follows it.
func TestSignInFrameStaysUnregisteredInItsHandler(t *testing.T) {
	t.Parallel()
	const signInID, nextID = 1 << 32, 2 << 32
	key := authorizationRebindTestKey()
	store := &logoutReadAheadAckStore{key: key}
	var handled []int64
	var server *Server
	server = New(exchange.PrivateKey{}, 2, store, UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		handled = append(handled, req.MsgID)
		registered := len(server.Registry().Conns(7))
		switch req.MsgID {
		case signInID:
			if watches := registrationWatchCount(server); registered != 0 || watches != 0 {
				t.Errorf("in the sign-in handler: %d registered sockets and %d registration watches, want none", registered, watches)
			}
			store.user.Store(7)
		case nextID:
			if registered != 1 {
				t.Errorf("registered sockets for the next request = %d, want 1", registered)
			}
		}
		return c.SendResult(req, &tg.BoolTrue{})
	})), nil)

	signIn := &tg.AuthSignInRequest{PhoneNumber: "15550000000", PhoneCodeHash: "hash"}
	signIn.SetPhoneCode("12345")
	conn := &authorizationFrameConn{frames: [][]byte{
		authorizationFrame(t, key, 42, signInID, signIn),
		authorizationFrame(t, key, 42, nextID, &tg.HelpGetConfigRequest{}),
	}}
	err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("serveConn = %v", err)
	}
	if !slices.Equal(handled, []int64{signInID, nextID}) {
		t.Errorf("handled = %v, want the sign-in and then the next request", handled)
	}
}

func TestPushFromSameUserSnapshotReturnsWhenKeyRevalidationIsRefused(t *testing.T) {
	t.Parallel()

	initialKey := authorizationRebindTestKey()
	switchedKey := switchTestKey(0x40)
	store := &sameUserRevalidationRefusalStore{
		initialKey: initialKey, switchedKey: switchedKey,
		registrationRead: make(chan struct{}), releaseRead: make(chan struct{}),
	}
	server := New(exchange.PrivateKey{}, 2, store, UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		return c.SendResult(req, &tg.BoolTrue{})
	})), nil)
	conn := newRegistrationTestFrameConn(
		authorizationFrame(t, initialKey, 42, 1<<32, &tg.HelpGetConfigRequest{}),
		authorizationFrame(t, switchedKey, 42, 2<<32, &tg.HelpGetConfigRequest{}),
	)
	served := make(chan error, 1)
	go func() {
		served <- server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
	}()
	defer store.releaseRegistrationRead()

	select {
	case <-store.registrationRead:
	case <-time.After(5 * time.Second):
		t.Fatal("same-user key revalidation did not start")
	}
	registered := server.Registry().Conns(7)
	if len(registered) != 1 {
		t.Fatalf("same-user sockets during key revalidation = %d, want the existing socket", len(registered))
	}
	connection := registered[0]
	writesBeforePush := conn.sentCount()

	pushCtx, cancelPush := context.WithCancel(context.Background())
	defer cancelPush()
	pushDone := make(chan struct {
		pushed bool
		err    error
	}, 1)
	go func() {
		pushed, err := connection.PushTo(pushCtx, 7, &mt.Pong{PingID: 1}, 0)
		pushDone <- struct {
			pushed bool
			err    error
		}{pushed, err}
	}()
	pushDeadline := time.NewTimer(5 * time.Second)
	defer pushDeadline.Stop()
	for connection.pushState.Load()&pushAdmissionCount == 0 {
		select {
		case <-pushDeadline.C:
			t.Fatal("push did not enter admission during same-user key revalidation")
		default:
			runtime.Gosched()
		}
	}
	select {
	case result := <-pushDone:
		t.Fatalf("push completed before the refused revalidation ended: pushed=%t err=%v", result.pushed, result.err)
	default:
	}

	store.releaseRegistrationRead()
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serveConn = %v, want clean refusal", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveConn did not finish after key revalidation was refused")
	}
	select {
	case result := <-pushDone:
		if result.pushed {
			t.Fatal("push from the stale same-user snapshot was written")
		}
		if !errors.Is(result.err, errRegistrationRevoked) {
			t.Fatalf("push error = %v, want the key-revalidation refusal", result.err)
		}
		if !IsPushNotAttempted(result.err) {
			t.Fatalf("push error = %v, want an unattempted push", result.err)
		}
	case <-time.After(time.Second):
		cancelPush()
		<-pushDone
		t.Fatal("push remained blocked after same-user key revalidation was refused")
	}
	if got := conn.sentCount(); got != writesBeforePush {
		t.Errorf("writes during refused revalidation = %d, want unchanged at %d", got, writesBeforePush)
	}
}

// The pending-login lease survives sign-in. Its release lets the test inspect
// the rejected frame's effects just before the serve loop removes the socket.
type registrationSwitchStore struct {
	first, second crypto.AuthKey
	signedIn      bool
	secondReads   int
	onRelease     func()
}

func (*registrationSwitchStore) Save(context.Context, crypto.AuthKey) error { return nil }
func (*registrationSwitchStore) Touch(context.Context, [8]byte) error       { return nil }

func (s *registrationSwitchStore) Get(_ context.Context, id [8]byte, _ time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	switch id {
	case s.first.ID:
		if !s.signedIn {
			pending := PendingLogin{UserID: 7, StartedAt: time.Now(), Remaining: time.Minute}
			return s.first, 0, false, pending, true, nil
		}
		return s.first, 7, false, PendingLogin{}, true, nil
	case s.second.ID:
		s.secondReads++
		return s.second, 8, false, PendingLogin{}, true, nil
	default:
		return crypto.AuthKey{}, 0, false, PendingLogin{}, false, nil
	}
}

func (*registrationSwitchStore) TryAcquireLimitLease(context.Context, int64, string, int, time.Duration) (*store.LimitLease, *store.RateLimitResult, error) {
	return &store.LimitLease{}, nil, nil
}

func (*registrationSwitchStore) RenewLimitLease(context.Context, *store.LimitLease, time.Duration) error {
	return nil
}

func (s *registrationSwitchStore) ReleaseLimitLease(context.Context, *store.LimitLease) error {
	s.onRelease()
	return nil
}

func TestWrongMACPreservesRegisteredSocketUntilTeardown(t *testing.T) {
	t.Parallel()

	keys := &registrationSwitchStore{first: authorizationRebindTestKey(), second: switchTestKey(0x40)}
	var socket *Conn
	server := New(exchange.PrivateKey{}, 2, keys, HandlerFunc(func(c *Conn, req *Request) error {
		if keys.signedIn {
			t.Error("rejected frame reached the handler")
		}
		socket = c
		keys.signedIn = true
		c.RecordAuthorizationBinding(7)
		return c.SendResult(req, &tg.BoolTrue{})
	}), nil)
	recorder := &statusRecorder{}
	server.OnStatusChange(recorder.record)
	checked := false
	keys.onRelease = func() {
		checked = true
		if got := server.Registry().Conns(7); len(got) != 1 || got[0] != socket {
			t.Errorf("user 7 has %d sockets, want the original socket", len(got))
		}
		if server.Registry().TotalConns() != 1 || len(server.Registry().Conns(8)) != 0 {
			t.Errorf("registered users = %v, want only user 7", server.Registry().Users())
		}
		if got := recorder.snapshot(); !slices.Equal(got, []bool{true}) {
			t.Errorf("presence before teardown = %v, want only online", got)
		}
		if got := registrationWatchCount(server); got != 0 || keys.secondReads != 1 {
			t.Errorf("registration watches = %d, second key reads = %d, want no watch and only the frame lookup", got, keys.secondReads)
		}
	}
	signIn := authorizationFrame(t, keys.first, 42, 1<<32, &tg.AuthCheckPasswordRequest{Password: &tg.InputCheckPasswordEmpty{}})
	registered := authorizationFrame(t, keys.first, 42, 2<<32, &mt.PingRequest{PingID: 1})
	rejected := authorizationFrame(t, keys.second, 42, 3<<32, &tg.HelpGetConfigRequest{})
	rejected[len(rejected)-1] ^= 1
	wire := newRegistrationTestFrameConn(signIn, registered, rejected)
	wire.before = func(served int) {
		if served == 2 && !slices.Equal(server.Registry().Conns(7), []*Conn{socket}) {
			t.Error("original socket was not registered before the rejected frame")
		}
	}
	err := server.serveConn(t.Context(), wire, netip.MustParseAddr("203.0.113.7"), nil)
	if err == nil || classifyRequestFailure(nil, err) != requestFailureDecrypt {
		t.Fatalf("serveConn = %v, want decryption failure", err)
	}
	if !checked {
		t.Fatal("lease release did not observe the registration before teardown")
	}
	if got := recorder.snapshot(); !slices.Equal(got, []bool{true, false}) || server.Registry().TotalConns() != 0 {
		t.Errorf("presence after teardown = %v, want online then offline and no registered sockets", got)
	}
}

func TestWrongMACDoesNotRegisterSocketOrOpenRevocationWatch(t *testing.T) {
	t.Parallel()

	key := authorizationRebindTestKey()
	store := &delayedRegistrationKeyStore{
		key: key, registrationRead: make(chan struct{}), releaseRead: make(chan struct{}),
	}
	close(store.releaseRead)
	var handled atomic.Int32
	server := New(exchange.PrivateKey{}, 2, store, UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		handled.Add(1)
		return c.SendResult(req, &tg.BoolTrue{})
	})), nil)
	recorder := &statusRecorder{}
	server.OnStatusChange(recorder.record)
	frame := authorizationFrame(t, key, 42, 1<<32, &tg.HelpGetConfigRequest{})
	frame[len(frame)-1] ^= 1
	conn := newRegistrationTestFrameConn(frame)

	if err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil); err == nil {
		t.Fatal("serveConn succeeded for a frame with a wrong MAC")
	}
	if got := handled.Load(); got != 0 {
		t.Errorf("handler calls = %d, want none for a wrong MAC", got)
	}
	if got := conn.sentCount(); got != 0 {
		t.Errorf("writes for wrong-MAC frame = %d, want none", got)
	}
	if got := server.Registry().Conns(7); len(got) != 0 {
		t.Errorf("user sockets after wrong MAC = %d, want none", len(got))
	}
	if got := server.Registry().TotalConns(); got != 0 {
		t.Errorf("registered connection count after wrong MAC = %d, want 0", got)
	}
	if got := registrationWatchCount(server); got != 0 {
		t.Errorf("registration watches after wrong MAC = %d, want none", got)
	}
	if got := store.lookups.Load(); got != 1 {
		t.Errorf("auth-key reads after wrong MAC = %d, want only the frame lookup", got)
	}
	if got := recorder.snapshot(); len(got) != 0 {
		t.Errorf("presence changes after wrong MAC = %v, want none", got)
	}
	if got := store.touches.Load(); got != 0 {
		t.Errorf("last-seen writes after wrong MAC = %d, want none", got)
	}
}

func TestRefusedLayerDeclarationKeepsPushBarrierForLaterEntry(t *testing.T) {
	t.Parallel()

	for _, nested := range []bool{false, true} {
		t.Run(fmt.Sprintf("nested=%t", nested), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				declaration := encodeDispatchTestBody(t, &tg.InvokeWithLayerRequest{Layer: 230, Query: &tg.HelpGetConfigRequest{}})
				sibling := encodeDispatchTestBody(t, &tg.HelpGetConfigRequest{})
				now := time.Now().Unix() << 32
				expiredID, slowID, declaringID := now-600<<32, now, now+4<<32
				first := proto.Message{ID: expiredID, SeqNo: 1, Bytes: len(declaration), Body: declaration}
				if nested {
					inner := encodeDispatchTestBody(t, &proto.MessageContainer{Messages: []proto.Message{first}})
					first = proto.Message{ID: now - 4<<32, SeqNo: 0, Bytes: len(inner), Body: inner}
				}
				container := &proto.MessageContainer{Messages: []proto.Message{
					first,
					{ID: slowID, SeqNo: 3, Bytes: len(sibling), Body: sibling},
					{ID: declaringID, SeqNo: 5, Bytes: len(declaration), Body: declaration},
				}}

				key := authorizationRebindTestKey()
				store := &delayedRegistrationKeyStore{
					key: key, registrationRead: make(chan struct{}), releaseRead: make(chan struct{}),
				}
				close(store.releaseRead)
				wire := newHeldEOFRegistrationFrameConn(authorizationFrame(t, key, 42, now+8<<32, container))
				server := New(exchange.PrivateKey{}, 2, store, nil, nil)
				server.checkMsgIDTime = true
				update := &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{
					Message: &tg.Message{
						ID: 5, PeerID: &tg.PeerUser{UserID: 8}, Message: "reply",
						ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 3},
					},
					Pts: 1, PtsCount: 1,
				}}, Date: 1, Seq: 1}
				pushDone := make(chan error, 1)
				server.OnStatusChange(func(ctx context.Context, userID int64, online bool) {
					if userID != 7 || !online {
						return
					}
					conn := server.Registry().Conns(userID)[0]
					go func() {
						pushed, err := conn.PushTo(ctx, userID, update, 0)
						if err == nil && !pushed {
							err = errors.New("queued layer compatibility push was not written")
						}
						pushDone <- err
					}()
					synctest.Wait()
				})
				entered, release := make(chan struct{}), make(chan struct{})
				server.handler = UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
					if req.MsgID == slowID {
						close(entered)
						<-release
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}))
				served := make(chan error, 1)
				go func() {
					served <- server.serveConn(t.Context(), wire, netip.MustParseAddr("203.0.113.7"), nil)
				}()
				<-entered
				synctest.Wait()
				select {
				case err := <-pushDone:
					t.Errorf("push completed before an accepted layer declaration: %v", err)
					pushDone <- err
				default:
				}
				close(release)
				// The push has to finish while the socket still has its owner.
				if err := <-pushDone; err != nil {
					t.Errorf("push: %v", err)
				}
				wire.releaseEOF()
				if err := <-served; !errors.Is(err, io.EOF) {
					t.Fatalf("serveConn = %v, want scripted EOF", err)
				}
				legacyReplyHeader := []byte{0x66, 0xdd, 0x97, 0x1b}
				if !slices.ContainsFunc(wire.sentBodies(t, key), func(body []byte) bool {
					return len(body) >= 4 && binary.LittleEndian.Uint32(body) == tg.UpdatesTypeID && bytes.Contains(body, legacyReplyHeader)
				}) {
					t.Error("push was not encoded for the declared layer 230")
				}
			})
		})
	}
}
