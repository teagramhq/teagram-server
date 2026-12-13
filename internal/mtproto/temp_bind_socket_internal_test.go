package mtproto

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/tg"
)

// tempBindStore serves one permanent key and one temporary key. The temporary
// key is unbound until its bind commits, after which it answers for the
// permanent key as boundUser, carrying pending.
type tempBindStore struct {
	perm      crypto.AuthKey
	temp      crypto.AuthKey
	permUser  int64
	boundUser int64
	pending   PendingLogin
	bound     atomic.Bool
}

func (s *tempBindStore) Save(context.Context, crypto.AuthKey) error { return nil }

func (s *tempBindStore) Get(context.Context, [8]byte, time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	return crypto.AuthKey{}, 0, false, PendingLogin{}, false, nil
}

func (s *tempBindStore) Touch(context.Context, [8]byte) error { return nil }

func (s *tempBindStore) Resolve(_ context.Context, id [8]byte, _ time.Duration) (AuthKeyResolution, bool, error) {
	expires := time.Now().Add(time.Hour)
	switch id {
	case s.perm.ID:
		return NewPermanentAuthKeyResolution(s.perm, s.permUser, false, s.pending), true, nil
	case s.temp.ID:
		if !s.bound.Load() {
			return NewTemporaryAuthKeyResolution(s.temp, AuthKeyIDInt64(s.temp.ID), 0, false, PendingLogin{}, expires), true, nil
		}
		return NewTemporaryAuthKeyResolution(s.temp, AuthKeyIDInt64(s.perm.ID), s.boundUser, false, s.pending, expires), true, nil
	}
	return AuthKeyResolution{}, false, nil
}

// commitBindOn records the temporary key's bind the first time a frame arrives
// under it, as the bind handler does after its transaction commits.
func (s *tempBindStore) commitBindOn(c *Conn) {
	if c.CipherAuthKeyID() == s.temp.IntID() && s.bound.CompareAndSwap(false, true) {
		c.MarkAuthorizationBinding()
	}
}

func tempBindTestKeys() (perm, temp crypto.AuthKey) {
	var raw crypto.Key
	for i := range raw {
		raw[i] = byte(0xA0 + i)
	}
	return authorizationRebindTestKey(), raw.WithID()
}

// blockingFrameConn serves its frames, then leaves its next read open until the
// server's read context ends or the connection is closed, as an idle client
// does. maxRemaining fails a blocked read whose deadline is farther away, so a
// missing deadline fails fast rather than after the production timeout.
type blockingFrameConn struct {
	frames       [][]byte
	i            int
	ready        chan<- struct{}
	maxRemaining time.Duration
	readyOnce    atomic.Bool
	done         chan struct{}
	closeOnce    atomic.Bool
}

var errBlockedReadTooLong = errors.New("blocked read deadline is too far away")

func newBlockingFrameConn(frames [][]byte) *blockingFrameConn {
	return &blockingFrameConn{frames: frames, done: make(chan struct{})}
}

func (c *blockingFrameConn) Recv(ctx context.Context, b *bin.Buffer) error {
	if c.i < len(c.frames) {
		b.ResetTo(c.frames[c.i])
		c.i++
		return nil
	}
	if c.ready != nil && c.readyOnce.CompareAndSwap(false, true) {
		c.ready <- struct{}{}
	}
	if deadline, ok := ctx.Deadline(); ok && c.maxRemaining > 0 && time.Until(deadline) > c.maxRemaining {
		return errBlockedReadTooLong
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return io.EOF
	}
}

func (*blockingFrameConn) Send(context.Context, *bin.Buffer) error { return nil }

func (c *blockingFrameConn) Close() error {
	if c.closeOnce.CompareAndSwap(false, true) {
		close(c.done)
	}
	return nil
}

// TestSignedInSocketRegistersAfterCommittedTemporaryBind covers a socket that
// has already served a signed-in user and then proves a fresh temporary key
// whose bind commits in its frame. The socket must register under the bound
// user on that frame, not wait for another one.
func TestSignedInSocketRegistersAfterCommittedTemporaryBind(t *testing.T) {
	t.Parallel()

	perm, temp := tempBindTestKeys()
	store := &tempBindStore{perm: perm, temp: temp, permUser: 7, boundUser: 9}
	handler := UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		store.commitBindOn(c)
		return c.SendResult(req, &tg.BoolTrue{})
	}))
	server := New(exchange.PrivateKey{}, 2, store, handler, nil)
	server.clock = &advancingAuthorizationClock{}

	frames := [][]byte{
		authorizationFrame(t, perm, 42, 1<<32, &mt.PingRequest{PingID: 1}),
		authorizationFrame(t, temp, 42, 2<<32, &tg.HelpGetConfigRequest{}),
	}
	conn := &authorizationFrameConn{
		frames: frames,
		before: func(served int) {
			if served == 2 {
				if n := len(server.Registry().Conns(9)); n != 1 {
					t.Errorf("registrations under the bound user after its bind frame = %d, want 1", n)
				}
			}
		},
	}
	err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("serveConn error = %v, want scripted EOF", err)
	}
}

// TestTemporaryBindToPendingKeyTakesLeaseAtTheCap covers a temporary key bound
// to a permanent key that already awaits its password. The bind frame must take
// a pending-login slot; with the cap full, the socket closes on that frame and
// serves nothing after it.
func TestTemporaryBindToPendingKeyTakesLeaseAtTheCap(t *testing.T) {
	t.Parallel()

	perm, temp := tempBindTestKeys()
	store := &tempBindStore{
		perm: perm, temp: temp,
		pending: PendingLogin{UserID: 7, StartedAt: time.Now(), Remaining: time.Minute},
	}
	var calls atomic.Int32
	handler := UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		calls.Add(1)
		store.commitBindOn(c)
		return c.SendResult(req, &tg.BoolTrue{})
	}))
	server := New(exchange.PrivateKey{}, 2, store, handler, nil)
	server.clock = &advancingAuthorizationClock{}
	if err := server.SetMaxPendingLoginConns(1); err != nil {
		t.Fatalf("set pending-login cap: %v", err)
	}

	// The permanent key's own pending connection holds the only slot.
	firstReady := make(chan struct{}, 1)
	first := newBlockingFrameConn([][]byte{authorizationFrame(t, perm, 42, 1<<32, &mt.PingRequest{PingID: 1})})
	first.ready = firstReady
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- server.serveConn(firstCtx, first, netip.MustParseAddr("203.0.113.7"), nil)
	}()
	defer func() {
		cancelFirst()
		// The test cancels this socket, and the server's hard cutoff may close it
		// first, so the read can end as a disconnect instead of the cancellation.
		if err := <-firstDone; err != nil && !errors.Is(err, context.Canceled) && !isDisconnect(err) {
			t.Errorf("first pending connection: serveConn = %v", err)
		}
	}()
	select {
	case <-firstReady:
	case <-time.After(5 * time.Second):
		t.Fatal("first pending connection did not claim the slot")
	}

	// The socket sends only the bind frame and then goes idle. A pending-login
	// check on a later frame would not be reached, so the bind frame itself must
	// close it at the full cap; a read left open here would fail as too long.
	before := calls.Load()
	bindConn := newBlockingFrameConn([][]byte{authorizationFrame(t, temp, 42, 2<<32, &tg.HelpGetConfigRequest{})})
	bindConn.maxRemaining = time.Second
	err := server.serveConn(context.Background(), bindConn, netip.MustParseAddr("203.0.113.8"), nil)
	if errors.Is(err, errBlockedReadTooLong) {
		t.Fatal("idle bound socket kept reading at the full pending-login cap: the bind frame took no slot")
	}
	if err != nil {
		t.Fatalf("bound socket at the pending-login cap: serveConn = %v, want a close with no error", err)
	}
	if served := calls.Load() - before; served != 1 {
		t.Fatalf("frames served after the bind at a full cap = %d, want 1 (the bind itself)", served)
	}
}

// TestTemporaryBindToPendingKeyHoldsTheRemainingLeaseWithoutAnotherFrame covers
// the same bind with a free slot. The bound socket must arm the permanent key's
// remaining lease on the bind frame, so its idle read ends at that lease rather
// than at the default read timeout.
func TestTemporaryBindToPendingKeyHoldsTheRemainingLeaseWithoutAnotherFrame(t *testing.T) {
	t.Parallel()

	const remaining = 300 * time.Millisecond
	perm, temp := tempBindTestKeys()
	store := &tempBindStore{
		perm: perm, temp: temp,
		pending: PendingLogin{UserID: 7, StartedAt: time.Now(), Remaining: remaining},
	}
	var calls atomic.Int32
	handler := UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		calls.Add(1)
		store.commitBindOn(c)
		return c.SendResult(req, &tg.BoolTrue{})
	}))
	server := New(exchange.PrivateKey{}, 2, store, handler, nil)
	server.clock = &advancingAuthorizationClock{}

	conn := newBlockingFrameConn([][]byte{authorizationFrame(t, temp, 42, 1<<32, &tg.HelpGetConfigRequest{})})
	conn.maxRemaining = 2 * remaining
	start := time.Now()
	err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
	elapsed := time.Since(start)

	if errors.Is(err, errBlockedReadTooLong) {
		t.Fatal("idle read after the bind had no pending-login deadline")
	}
	if elapsed < remaining/2 {
		t.Fatalf("socket closed %s after the bind, want it held to the %s remaining lease", elapsed, remaining)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("handler calls = %d, want the bind frame only", got)
	}
}
