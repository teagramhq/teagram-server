package mtproto

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/tg"
)

type delayedRegistrationKeyStore struct {
	key              crypto.AuthKey
	lookups          atomic.Int32
	touches          atomic.Int32
	registrationRead chan struct{}
	releaseRead      chan struct{}
}

func (s *delayedRegistrationKeyStore) Save(context.Context, crypto.AuthKey) error { return nil }

func (s *delayedRegistrationKeyStore) Get(_ context.Context, _ [8]byte, _ time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	if s.lookups.Add(1) == 2 {
		close(s.registrationRead)
		<-s.releaseRead
	}
	return s.key, 7, false, PendingLogin{}, true, nil
}

func (s *delayedRegistrationKeyStore) Touch(context.Context, [8]byte) error {
	s.touches.Add(1)
	return nil
}

type registrationTestFrameConn struct {
	*authorizationFrameConn

	mu     sync.Mutex
	sent   [][]byte
	closed atomic.Bool
}

func newRegistrationTestFrameConn(frames ...[]byte) *registrationTestFrameConn {
	return &registrationTestFrameConn{authorizationFrameConn: &authorizationFrameConn{frames: frames}}
}

func (c *registrationTestFrameConn) Send(_ context.Context, b *bin.Buffer) error {
	c.mu.Lock()
	defer c.mu.Unlock()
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
			conn := newRegistrationTestFrameConn(authorizationFrame(t, key, 42, 1<<32, tt.request))
			server := New(exchange.PrivateKey{}, 2, store, nil, nil)
			var handlerEntered atomic.Bool
			handlerObserved := make(chan struct {
				registered bool
				pushed     bool
				pushWrote  bool
			}, 1)
			handler := HandlerFunc(func(c *Conn, req *Request) error {
				handlerEntered.Store(true)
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
					registered bool
					pushed     bool
					pushWrote  bool
				}{registered, pushed, conn.sentCount() > writesBefore}
				return c.SendResult(req, &tg.BoolTrue{})
			})
			var dispatch Handler = handler
			if tt.concurrent {
				dispatch = ConcurrentRPCs(dispatch, tg.MessagesGetSearchCountersRequestTypeID)
			}
			server.handler = UnpackInvoke(dispatch)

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
				registered bool
				pushed     bool
				pushWrote  bool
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

			if err := <-served; !errors.Is(err, io.EOF) {
				t.Fatalf("serveConn = %v, want scripted EOF", err)
			}
		})
	}
}

func TestSocketAtUserCapIsRefusedBeforeRequestDispatch(t *testing.T) {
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
	conn := newRegistrationTestFrameConn(authorizationFrame(t, key, 42, 1<<32, &tg.HelpGetConfigRequest{}))

	if err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil); err != nil {
		t.Fatalf("serveConn = %v, want clean refusal", err)
	}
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
}

func TestWrongMACDoesNotRegisterSocketOrOpenRevocationWatch(t *testing.T) {
	t.Parallel()

	key := authorizationRebindTestKey()
	store := &delayedRegistrationKeyStore{
		key: key, registrationRead: make(chan struct{}), releaseRead: make(chan struct{}),
	}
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
