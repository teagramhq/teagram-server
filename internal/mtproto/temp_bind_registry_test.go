package mtproto_test

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/mtproto"
)

// tempBindKeyStore resolves temporary keys the way the store does after a bind:
// an unbound temporary key has no user, and a bound one answers with its
// permanent key's ID and user. bindHandler flips a key to bound.
type tempBindKeyStore struct {
	mu    sync.Mutex
	perm  int64
	user  int64
	keys  map[int64]crypto.AuthKey
	bound map[int64]bool
	// expiresAt, when set, is the lifetime of every key: a lookup at or after
	// it finds nothing, and a found key carries it. now reads the test's clock.
	expiresAt time.Time
	now       func() time.Time
}

func newTempBindKeyStore(perm, user int64, keys ...crypto.AuthKey) *tempBindKeyStore {
	s := &tempBindKeyStore{perm: perm, user: user, keys: map[int64]crypto.AuthKey{}, bound: map[int64]bool{}}
	for _, key := range keys {
		s.keys[key.IntID()] = key
	}
	return s
}

func (s *tempBindKeyStore) Save(context.Context, crypto.AuthKey) error { return nil }
func (s *tempBindKeyStore) Touch(context.Context, [8]byte) error       { return nil }

func (s *tempBindKeyStore) Get(ctx context.Context, id [8]byte, lifetime time.Duration) (crypto.AuthKey, int64, bool, mtproto.PendingLogin, bool, error) {
	resolved, ok, err := s.Resolve(ctx, id, lifetime)
	return resolved.Key(), resolved.UserID(), resolved.Provisional(), resolved.Pending(), ok, err
}

func (s *tempBindKeyStore) Resolve(_ context.Context, id [8]byte, _ time.Duration) (mtproto.AuthKeyResolution, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cipherID := mtproto.AuthKeyIDInt64(id)
	key, ok := s.keys[cipherID]
	if !ok {
		return mtproto.AuthKeyResolution{}, false, nil
	}
	if !s.expiresAt.IsZero() && !s.now().Before(s.expiresAt) {
		return mtproto.AuthKeyResolution{}, false, nil
	}
	resolved := mtproto.NewTemporaryAuthKeyResolution(key, cipherID, 0, false, mtproto.PendingLogin{}, s.expiresAt)
	if s.bound[cipherID] {
		resolved = mtproto.NewTemporaryAuthKeyResolution(key, s.perm, s.user, false, mtproto.PendingLogin{}, s.expiresAt)
	}
	return resolved, true, nil
}

func (s *tempBindKeyStore) bind(cipherID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bound[cipherID] = true
}

// signIn puts user on the permanent key.
func (s *tempBindKeyStore) signIn(user int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.user = user
}

// bindHandler commits the bind on the first RPC of a temporary key and records
// it, as the API layer does after its conditional write succeeds.
type bindHandler struct {
	store *tempBindKeyStore
	user  int64
}

func (h bindHandler) OnMessage(c *mtproto.Conn, _ *mtproto.Request) error {
	h.store.bind(c.CipherAuthKeyID())
	c.RecordAuthorizationBinding(h.user)
	return nil
}

// holdConn replays frames like frameConn, but after the first frame it reports
// on registered and parks the serve loop until release or Close, so a test can
// act between a bind and the connection's next frame.
type holdConn struct {
	frames     [][]byte
	i          int
	registered chan<- struct{}
	release    <-chan struct{}
	closed     chan struct{}
	closeOnce  sync.Once
	sentMu     sync.Mutex
	sent       [][]byte
}

func newHoldConn(frames [][]byte, registered chan<- struct{}, release <-chan struct{}) *holdConn {
	return &holdConn{frames: frames, registered: registered, release: release, closed: make(chan struct{})}
}

func (c *holdConn) Recv(ctx context.Context, b *bin.Buffer) error {
	if c.i == 1 {
		c.registered <- struct{}{}
		select {
		case <-c.release:
		case <-c.closed:
			return io.EOF
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if c.i >= len(c.frames) {
		return io.EOF
	}
	b.ResetTo(append([]byte(nil), c.frames[c.i]...))
	c.i++
	return nil
}

func (c *holdConn) Send(_ context.Context, b *bin.Buffer) error {
	c.sentMu.Lock()
	defer c.sentMu.Unlock()
	c.sent = append(c.sent, b.Copy())
	return nil
}

func (c *holdConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

// awaitSignal fails the test instead of hanging when the serve loop never
// reaches the point a test waits on.
func awaitSignal[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

func distinctTempKey(t *testing.T) crypto.AuthKey {
	t.Helper()
	var raw crypto.Key
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return raw.WithID()
}

// TestBoundTemporaryKeyIsEvictedByPermanentLogoutBeforeNextFrame proves a bound
// temporary socket is in its permanent user's bucket before its next frame, so
// a logout of the permanent key evicts it there rather than only on that frame.
func TestBoundTemporaryKeyIsEvictedByPermanentLogoutBeforeNextFrame(t *testing.T) {
	t.Parallel()
	const user int64 = 7
	temp := distinctTempKey(t)
	perm := rebindTestKey()
	store := newTempBindKeyStore(perm.IntID(), user, temp)
	srv := mtproto.New(exchange.PrivateKey{}, 2, store, bindHandler{store: store, user: user}, nil)

	frames := [][]byte{
		clientFrame(t, temp, 42, 1<<32, &tg.HelpGetConfigRequest{}),
		clientFrame(t, temp, 42, 2<<32, &mt.PingRequest{PingID: 2}),
	}
	registered := make(chan struct{}, 1)
	release := make(chan struct{})
	conn := newHoldConn(frames, registered, release)
	served := make(chan error, 1)
	go func() { served <- srv.ServeConn(context.Background(), conn) }()

	awaitSignal(t, registered, "the bind frame to register")
	bucket := srv.Registry().Conns(user)
	if len(bucket) != 1 {
		t.Fatalf("bound temporary socket in the permanent user's bucket = %d, want 1 before its next frame", len(bucket))
	}
	if got := bucket[0].AuthKeyID(); got != mtproto.AuthKeyIDInt64(perm.ID) {
		t.Fatalf("socket authorization key = %d, want the permanent key %d", got, perm.IntID())
	}

	// An unrelated session of the same user, on its own key, must survive the
	// eviction of the permanent key.
	otherFake := &fakeConn{}
	unrelated := mtproto.NewTestConn(otherFake, distinctTempKey(t))
	unrelated.SetOwner(user)
	srv.Registry().Add(user, unrelated)

	// A logout of the permanent key goes through the API updater's eviction,
	// which closes each socket of the user whose authorization key matches.
	updater := api.NewUpdater(nil, 2, srv.Registry(), slog.New(slog.DiscardHandler), nil)
	updater.Evict(context.Background(), user, perm.IntID())
	if err := <-served; err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("serve after eviction: %v", err)
	}
	if conn.i != 1 {
		t.Fatalf("serve loop read %d frames after eviction, want 1: the bound socket closed before its next frame", conn.i)
	}
	if otherFake.closed() {
		t.Fatal("eviction of the permanent key closed an unrelated session of the same user")
	}
	left := srv.Registry().Conns(user)
	if len(left) != 1 || left[0] != unrelated {
		t.Fatalf("registered sockets after eviction = %d, want only the unrelated session", len(left))
	}
	close(release)
}

// TestBoundTemporaryKeysCountAgainstPermanentUserCap proves N temporary keys
// bound to one permanent key share its per-user connection cap. Each bound key
// is one socket for the same user, so the cap+1st is refused.
func TestBoundTemporaryKeysCountAgainstPermanentUserCap(t *testing.T) {
	t.Parallel()
	const user int64 = 9
	perm := rebindTestKey()
	temps := make([]crypto.AuthKey, mtproto.MaxUserConns+1)
	for i := range temps {
		temps[i] = distinctTempKey(t)
	}
	store := newTempBindKeyStore(perm.IntID(), user, temps...)
	srv := mtproto.New(exchange.PrivateKey{}, 2, store, bindHandler{store: store, user: user}, nil)

	registered := make(chan struct{}, len(temps))
	release := make(chan struct{})
	served := make(chan error, len(temps))
	for i, temp := range temps {
		frames := [][]byte{
			clientFrame(t, temp, 42, int64(i+1)<<32, &tg.HelpGetConfigRequest{}),
			clientFrame(t, temp, 42, int64(i+1)<<32|1, &mt.PingRequest{PingID: int64(i + 1)}),
		}
		conn := newHoldConn(frames, registered, release)
		go func() { served <- srv.ServeConn(context.Background(), conn) }()
	}

	// Each registered socket signals once it is past its bind. The refused one
	// never gets to its next frame, so it is the first to finish.
	for range mtproto.MaxUserConns {
		awaitSignal(t, registered, "a bound temporary socket to register")
	}
	refused := awaitSignal(t, served, "the refused temporary socket to end")
	if refused != nil && !errors.Is(refused, io.EOF) {
		t.Fatalf("refused socket serve error: %v", refused)
	}
	if got := len(srv.Registry().Conns(user)); got != mtproto.MaxUserConns {
		t.Fatalf("sockets for the permanent user = %d, want the cap %d", got, mtproto.MaxUserConns)
	}
	close(release)
	for range mtproto.MaxUserConns {
		if err := awaitSignal(t, served, "a registered temporary socket to end"); err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("registered socket serve error: %v", err)
		}
	}
}

// TestTemporaryKeysBoundToUserlessPermanentKeyShareUnboundKeyCap proves temp
// keys bound to one permanent key with no user share its pre-auth connection
// cap. Each socket's hold must move to the permanent key on the bind, or every
// temporary key would get a slot of its own.
func TestTemporaryKeysBoundToUserlessPermanentKeyShareUnboundKeyCap(t *testing.T) {
	t.Parallel()
	perm := rebindTestKey()
	first := distinctTempKey(t)
	second := distinctTempKey(t)
	store := newTempBindKeyStore(perm.IntID(), 0, first, second)
	srv := mtproto.New(exchange.PrivateKey{}, 2, store, bindHandler{store: store, user: 0}, nil)
	if err := srv.SetMaxConnsPerUnboundKey(1); err != nil {
		t.Fatalf("set unbound-key cap: %v", err)
	}

	registered := make(chan struct{}, 2)
	release := make(chan struct{})
	holding := make(chan error, 1)
	holder := newHoldConn([][]byte{
		clientFrame(t, first, 42, 1<<32, &tg.HelpGetConfigRequest{}),
		clientFrame(t, first, 42, 2<<32, &mt.PingRequest{PingID: 2}),
	}, registered, release)
	go func() { holding <- srv.ServeConn(context.Background(), holder) }()
	awaitSignal(t, registered, "the first bound temporary socket to register")

	refused := newHoldConn([][]byte{
		clientFrame(t, second, 43, 1<<32, &tg.HelpGetConfigRequest{}),
		clientFrame(t, second, 43, 2<<32, &mt.PingRequest{PingID: 2}),
	}, registered, release)
	served := make(chan error, 1)
	go func() { served <- srv.ServeConn(context.Background(), refused) }()
	if err := awaitSignal(t, served, "the second temporary socket to be refused"); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("refused socket serve error: %v", err)
	}
	if refused.i != 1 {
		t.Fatalf("refused socket read %d frames, want 1: its bind frame should end the connection at the cap", refused.i)
	}

	close(release)
	if err := awaitSignal(t, holding, "the first temporary socket to end"); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("holding socket serve error: %v", err)
	}
}
