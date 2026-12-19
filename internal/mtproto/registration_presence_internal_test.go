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

	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/tg"
)

// presenceSwitchStore serves permanent key A and a temporary key bound to
// permanent key B, both for user 7. beforeAdmit runs on the temporary key's
// second lookup, which is the registration read after the frame's own lookup.
type presenceSwitchStore struct {
	permA, permB, temp crypto.AuthKey
	tempLookups        atomic.Int32
	beforeAdmit        func()
}

func (s *presenceSwitchStore) Save(context.Context, crypto.AuthKey) error { return nil }

func (s *presenceSwitchStore) Get(context.Context, [8]byte, time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	return crypto.AuthKey{}, 0, false, PendingLogin{}, false, nil
}

func (s *presenceSwitchStore) Touch(context.Context, [8]byte) error { return nil }

func (s *presenceSwitchStore) Resolve(_ context.Context, id [8]byte, _ time.Duration) (AuthKeyResolution, bool, error) {
	switch id {
	case s.permA.ID:
		return NewPermanentAuthKeyResolution(s.permA, 7, false, PendingLogin{}), true, nil
	case s.temp.ID:
		if s.tempLookups.Add(1) == 2 && s.beforeAdmit != nil {
			s.beforeAdmit()
		}
		expires := time.Now().Add(time.Hour)
		return NewTemporaryAuthKeyResolution(s.temp, AuthKeyIDInt64(s.permB.ID), 7, false, PendingLogin{}, expires), true, nil
	}
	return AuthKeyResolution{}, false, nil
}

// statusRecorder collects the online and offline transitions a server reports.
type statusRecorder struct {
	mu      sync.Mutex
	changes []bool
}

func (r *statusRecorder) record(_ context.Context, _ int64, online bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.changes = append(r.changes, online)
}

func (r *statusRecorder) snapshot() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]bool(nil), r.changes...)
}

func presenceSwitchServer(t *testing.T, store *presenceSwitchStore) (*Server, *statusRecorder) {
	t.Helper()
	handler := UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		return c.SendResult(req, &tg.BoolTrue{})
	}))
	server := New(exchange.PrivateKey{}, 2, store, handler, nil)
	server.clock = &advancingAuthorizationClock{nanos: atomic.Int64{}}
	recorder := &statusRecorder{}
	server.OnStatusChange(recorder.record)
	return server, recorder
}

// TestSameUserKeySwitchAtCapKeepsSocketAndPresence covers a lone socket that
// moves from permanent key A to a temporary key bound to permanent key B of the
// same user while the user is at the connection cap. The socket keeps its slot
// through the switch, so another socket cannot take it, and the user's presence
// does not flap offline and back online.
func TestSameUserKeySwitchAtCapKeepsSocketAndPresence(t *testing.T) {
	t.Parallel()

	store := &presenceSwitchStore{
		permA: authorizationRebindTestKey(),
		permB: switchTestKey(0x40),
		temp:  switchTestKey(0x80),
	}
	server, recorder := presenceSwitchServer(t, store)
	if err := server.Registry().setMaxUserConns(1); err != nil {
		t.Fatalf("set cap: %v", err)
	}
	var otherAdded atomic.Bool
	store.beforeAdmit = func() {
		other := NewTestConn(&keyBindingTestTransport{}, switchTestKey(0xc0))
		otherAdded.Store(server.Registry().Add(7, other))
	}

	frames := [][]byte{
		authorizationFrame(t, store.permA, 42, 1<<32, &mt.PingRequest{PingID: 1}),
		authorizationFrame(t, store.temp, 42, 2<<32, &mt.PingRequest{PingID: 2}),
		authorizationFrame(t, store.temp, 42, 3<<32, &mt.PingRequest{PingID: 3}),
	}
	conn := &authorizationFrameConn{frames: frames}
	err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("serveConn error = %v, want nil or scripted EOF", err)
	}
	if otherAdded.Load() {
		t.Fatal("a second socket took the slot of a socket switching keys at the cap")
	}
	if conn.i != 3 {
		t.Fatalf("socket read %d frames, want 3: it was closed by its own key switch at the cap", conn.i)
	}
	// The only transitions are the first registration's online and the offline
	// when the connection ends. The switch itself publishes none.
	if got := recorder.snapshot(); len(got) != 2 || !got[0] || got[1] {
		t.Fatalf("status transitions = %v, want online then offline at teardown with no switch transitions", got)
	}
}

// TestEvictionDuringRegistrationEmitsNoPresence covers a socket whose key is
// evicted while the socket is being registered. The refused registration never
// enters the registry, so it must not announce the user online or offline.
func TestEvictionDuringRegistrationEmitsNoPresence(t *testing.T) {
	t.Parallel()

	store := &presenceSwitchStore{
		permA: authorizationRebindTestKey(),
		permB: switchTestKey(0x40),
		temp:  switchTestKey(0x80),
	}
	server, recorder := presenceSwitchServer(t, store)
	var handled atomic.Int32
	server.handler = UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		handled.Add(1)
		return c.SendResult(req, &tg.BoolTrue{})
	}))
	store.beforeAdmit = func() {
		server.Registry().NoteEviction(7, AuthKeyIDInt64(store.permB.ID))
	}

	frames := [][]byte{
		authorizationFrame(t, store.temp, 42, 1<<32, &mt.PingRequest{PingID: 1}),
	}
	conn := newRegistrationTestFrameConn(frames...)
	err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
	if err != nil {
		t.Fatalf("serveConn error = %v, want clean refusal", err)
	}
	if conn.i != 1 {
		t.Fatalf("socket read %d frames, want 1", conn.i)
	}
	if got := handled.Load(); got != 0 {
		t.Errorf("handler calls = %d, want none for the evicted key", got)
	}
	if got := conn.sentCount(); got != 0 {
		t.Errorf("writes for refused frame = %d, want none", got)
	}
	if !conn.closed.Load() {
		t.Error("socket stayed open after registration refusal")
	}
	if users := server.Registry().Users(); len(users) != 0 {
		t.Fatalf("registry users = %v, want none: the evicted socket must not be registered", users)
	}
	if got := registrationWatchCount(server); got != 0 {
		t.Errorf("registration watches after refusal = %d, want none", got)
	}
	if got := recorder.snapshot(); len(got) != 0 {
		t.Fatalf("status transitions = %v, want none for a refused registration", got)
	}
}
