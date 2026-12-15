package mtproto

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/store"
)

// bindAdmissionBase is the msg_id of a container's first entry, the bind in
// these tests. Later entries follow it by one.
const bindAdmissionBase int64 = 1 << 32

// bindAdmissionStore resolves one temporary key. Before the bind it is unbound.
// After the bind it answers for perm and user, carrying pending as its pending
// login. With expireOnBind set, the bound key no longer resolves at all.
type bindAdmissionStore struct {
	mu           sync.Mutex
	temp         crypto.AuthKey
	perm         crypto.AuthKey
	user         int64
	pending      PendingLogin
	expireOnBind bool
	bound        bool
	expired      bool
	lookups      int
}

func (s *bindAdmissionStore) Save(context.Context, crypto.AuthKey) error { return nil }
func (s *bindAdmissionStore) Touch(context.Context, [8]byte) error       { return nil }

func (s *bindAdmissionStore) Get(ctx context.Context, id [8]byte, lifetime time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	resolved, ok, err := s.Resolve(ctx, id, lifetime)
	return resolved.Key(), resolved.UserID(), resolved.Provisional(), resolved.Pending(), ok, err
}

func (s *bindAdmissionStore) Resolve(_ context.Context, id [8]byte, _ time.Duration) (AuthKeyResolution, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lookups++
	if AuthKeyIDInt64(id) != s.temp.IntID() {
		return AuthKeyResolution{}, false, nil
	}
	if !s.bound {
		return NewTemporaryAuthKeyResolution(s.temp, s.temp.IntID(), 0, false, PendingLogin{}, time.Time{}), true, nil
	}
	if s.expired {
		return AuthKeyResolution{}, false, nil
	}
	return NewTemporaryAuthKeyResolution(s.temp, s.perm.IntID(), s.user, false, s.pending, time.Time{}), true, nil
}

func (s *bindAdmissionStore) bind() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bound = true
	s.expired = s.expireOnBind
}

func (s *bindAdmissionStore) lookupCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lookups
}

// bindAdmissionRun serves frames through a server whose handler commits the
// bind when it runs the entry at bindAdmissionBase, and counts every entry run.
type bindAdmissionRun struct {
	server *Server
	store  *bindAdmissionStore
	ran    map[int64]int
}

func newBindAdmissionRun(store *bindAdmissionStore) *bindAdmissionRun {
	return newBindAdmissionRunOn(store, store)
}

// newBindAdmissionRunOn serves through keys, which wraps store, so a test can
// give the server a key store with extra behavior such as a lease store.
func newBindAdmissionRunOn(store *bindAdmissionStore, keys AuthKeyStore) *bindAdmissionRun {
	run := &bindAdmissionRun{store: store, ran: map[int64]int{}}
	handler := HandlerFunc(func(c *Conn, req *Request) error {
		run.ran[req.MsgID]++
		if req.MsgID == bindAdmissionBase {
			store.bind()
			c.RecordAuthorizationBinding(store.user)
		}
		return c.SendResult(req, &tg.BoolTrue{})
	})
	run.server = New(exchange.PrivateKey{}, 2, keys, handler, nil)
	return run
}

// serve runs the frames on one connection and returns how many of them the
// connection read before it ended.
func (r *bindAdmissionRun) serve(t *testing.T, frames ...[]byte) int {
	t.Helper()
	conn := &authorizationFrameConn{frames: frames}
	err := r.server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("serveConn error = %v, want nil or scripted EOF", err)
	}
	return conn.i
}

func bindAdmissionKey(t *testing.T) crypto.AuthKey {
	t.Helper()
	var raw crypto.Key
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return raw.WithID()
}

// TestBoundAdmissionStopsNextEntryAtFullUnboundKeyCap proves the entry after a
// bind does not run when the permanent key it bound to has no connection left.
func TestBoundAdmissionStopsNextEntryAtFullUnboundKeyCap(t *testing.T) {
	t.Parallel()
	temp, perm := bindAdmissionKey(t), bindAdmissionKey(t)
	run := newBindAdmissionRun(&bindAdmissionStore{temp: temp, perm: perm})
	if err := run.server.SetMaxConnsPerUnboundKey(1); err != nil {
		t.Fatalf("set unbound-key cap: %v", err)
	}
	if !run.server.unboundKeys.acquire(perm.ID) {
		t.Fatal("fill the permanent key's cap")
	}

	run.serve(t, authorizationContainerFrame(t, temp, 42, bindAdmissionBase,
		&tg.HelpGetConfigRequest{},
		&tg.AccountGetPasswordRequest{},
		&tg.AccountGetPasswordRequest{},
	))

	if got := run.ran[bindAdmissionBase]; got != 1 {
		t.Fatalf("bind ran %d times, want 1", got)
	}
	if got := run.ran[bindAdmissionBase+1] + run.ran[bindAdmissionBase+2]; got != 0 {
		t.Fatalf("entries after the bind ran %d times with the permanent key's cap full, want 0", got)
	}
}

// TestBoundAdmissionStopsNextEntryAtFullPendingLoginLease proves the entry after
// a bind does not run when the permanent key is awaiting its password and the
// pending-login cap is full. A check that clears the pending state cannot run
// ahead of the lease check either, because it is an entry after the first one.
func TestBoundAdmissionStopsNextEntryAtFullPendingLoginLease(t *testing.T) {
	t.Parallel()
	temp, perm := bindAdmissionKey(t), bindAdmissionKey(t)
	pending := PendingLogin{UserID: 7, StartedAt: time.Now(), Remaining: time.Minute}
	run := newBindAdmissionRun(&bindAdmissionStore{temp: temp, perm: perm, user: 0, pending: pending})
	if err := run.server.SetMaxPendingLoginConns(1); err != nil {
		t.Fatalf("set pending-login cap: %v", err)
	}
	if !run.server.pendingLogins.acquire() {
		t.Fatal("fill the pending-login cap")
	}

	run.serve(t, authorizationContainerFrame(t, temp, 42, bindAdmissionBase,
		&tg.HelpGetConfigRequest{},
		&tg.AccountGetPasswordRequest{},
		&tg.AccountGetPasswordRequest{},
	))

	if got := run.ran[bindAdmissionBase]; got != 1 {
		t.Fatalf("bind ran %d times, want 1", got)
	}
	if got := run.ran[bindAdmissionBase+1] + run.ran[bindAdmissionBase+2]; got != 0 {
		t.Fatalf("entries after the bind ran %d times with the pending-login cap full, want 0", got)
	}
}

// TestBoundAdmissionReadsExpiredKeyOncePerBind proves a bind whose key no longer
// resolves costs one lookup however many entries follow it, so the lookup count
// does not grow with the container.
func TestBoundAdmissionReadsExpiredKeyOncePerBind(t *testing.T) {
	t.Parallel()
	lookups := func(children int) int {
		temp, perm := bindAdmissionKey(t), bindAdmissionKey(t)
		store := &bindAdmissionStore{temp: temp, perm: perm, user: 7, expireOnBind: true}
		run := newBindAdmissionRun(store)
		entries := make([]bin.Encoder, 0, children+1)
		for range children + 1 {
			entries = append(entries, &tg.HelpGetConfigRequest{})
		}
		run.serve(t, authorizationContainerFrame(t, temp, 42, bindAdmissionBase, entries...))
		for i := range children + 1 {
			if got := run.ran[bindAdmissionBase+int64(i)]; got != 1 {
				t.Fatalf("entry %d ran %d times, want 1: an unbound entry still runs", i, got)
			}
		}
		return store.lookupCount()
	}
	if few, many := lookups(1), lookups(6); few != many {
		t.Fatalf("auth-key lookups = %d for 2 entries and %d for 7, want the same: the lookup repeats per entry", few, many)
	}
}

// TestBoundAdmissionDenialEndsConnectionBeforeFollowUpFrame proves a pending-login
// refusal of the entry after a bind ends the connection. A frame sent after the
// refusal is not read, so it cannot pass the lease check as if the connection
// held the lease.
func TestBoundAdmissionDenialEndsConnectionBeforeFollowUpFrame(t *testing.T) {
	t.Parallel()
	temp, perm := bindAdmissionKey(t), bindAdmissionKey(t)
	pending := PendingLogin{UserID: 7, StartedAt: time.Now(), Remaining: time.Minute}
	run := newBindAdmissionRun(&bindAdmissionStore{temp: temp, perm: perm, pending: pending})
	if err := run.server.SetMaxPendingLoginConns(1); err != nil {
		t.Fatalf("set pending-login cap: %v", err)
	}
	if !run.server.pendingLogins.acquire() {
		t.Fatal("fill the pending-login cap")
	}
	const followUpID = bindAdmissionBase + 100

	read := run.serve(t,
		authorizationContainerFrame(t, temp, 42, bindAdmissionBase,
			&tg.HelpGetConfigRequest{},
			&tg.AccountGetPasswordRequest{},
		),
		authorizationFrame(t, temp, 42, followUpID, &tg.HelpGetConfigRequest{}),
	)

	if got := run.ran[bindAdmissionBase+1]; got != 0 {
		t.Fatalf("refused entry ran %d times, want 0", got)
	}
	if read != 1 {
		t.Fatalf("connection read %d frames after a pending-login refusal, want 1: the follow-up frame was not refused", read)
	}
	if got := run.ran[followUpID]; got != 0 {
		t.Fatalf("follow-up frame ran %d times after a pending-login refusal, want 0", got)
	}
}

// blockingLeaseStore is a bind store whose pending-login lease calls block until
// their context ends. Past blockingLeaseSafetyStop they return on their own and
// mark the store outlived, so a caller that ignores its deadline fails the test
// instead of hanging it.
type blockingLeaseStore struct {
	*bindAdmissionStore

	mu       sync.Mutex
	calls    int
	outlived bool
}

const blockingLeaseSafetyStop = 2 * time.Second

func (s *blockingLeaseStore) TryAcquireLimitLease(ctx context.Context, _ int64, _ string, _ int, _ time.Duration) (*store.LimitLease, *store.RateLimitResult, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-time.After(blockingLeaseSafetyStop):
		s.mu.Lock()
		s.outlived = true
		s.mu.Unlock()
		return nil, nil, errors.New("lease call outlived its context")
	}
}

func (*blockingLeaseStore) RenewLimitLease(context.Context, *store.LimitLease, time.Duration) error {
	return nil
}

func (*blockingLeaseStore) ReleaseLimitLease(context.Context, *store.LimitLease) error {
	return nil
}

// TestBindAdmissionLeaseCallEndsAtRPCDeadline proves the pending-login lease a
// container entry takes after binding a key awaiting its password runs under the
// container's RPC deadline. A stalled lease store must return at that deadline,
// and the entry after the bind must not run.
func TestBindAdmissionLeaseCallEndsAtRPCDeadline(t *testing.T) {
	t.Parallel()
	temp, perm := bindAdmissionKey(t), bindAdmissionKey(t)
	pending := PendingLogin{UserID: 7, StartedAt: time.Now(), Remaining: time.Minute}
	base := &bindAdmissionStore{temp: temp, perm: perm, pending: pending}
	leases := &blockingLeaseStore{bindAdmissionStore: base}
	run := newBindAdmissionRunOn(base, leases)
	if err := run.server.SetRPCDeadline(100 * time.Millisecond); err != nil {
		t.Fatalf("set rpc deadline: %v", err)
	}

	frame := authorizationContainerFrame(t, temp, 42, bindAdmissionBase,
		&tg.HelpGetConfigRequest{},
		&tg.AccountGetPasswordRequest{},
		&tg.AccountGetPasswordRequest{},
	)
	err := run.server.serveConn(context.Background(), &authorizationFrameConn{frames: [][]byte{frame}}, netip.MustParseAddr("203.0.113.7"), nil)
	if !errors.Is(err, errRequestHandlingFailure) {
		t.Fatalf("serveConn error = %v, want the request-handling failure of the stalled lease call", err)
	}

	leases.mu.Lock()
	calls, outlived := leases.calls, leases.outlived
	leases.mu.Unlock()
	if outlived {
		t.Fatal("pending-login lease call outlived the container's RPC deadline: it ran on the connection context")
	}
	if calls != 1 {
		t.Fatalf("lease calls = %d, want 1", calls)
	}
	if got := run.ran[bindAdmissionBase]; got != 1 {
		t.Fatalf("bind ran %d times, want 1", got)
	}
	if got := run.ran[bindAdmissionBase+1] + run.ran[bindAdmissionBase+2]; got != 0 {
		t.Fatalf("entries after the bind ran %d times behind a stalled lease, want 0", got)
	}
}
