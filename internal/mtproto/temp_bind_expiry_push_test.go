package mtproto_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/clock"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
)

// manualClock reads a time that moves only when a test sets it. When reads is
// set, each Now call also signals it, so a test can wait for a push to read the
// clock before it moves the clock.
type manualClock struct {
	mu    sync.Mutex
	now   time.Time
	reads chan struct{}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reads != nil {
		select {
		case c.reads <- struct{}{}:
		default:
		}
	}
	return c.now
}

func (c *manualClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func (*manualClock) Timer(d time.Duration) clock.Timer { return clock.System.Timer(d) }

func (*manualClock) Ticker(d time.Duration) clock.Ticker { return clock.System.Ticker(d) }

// TestBoundTemporaryKeyIdleExpirySuppressesPushes proves a bound temporary
// socket that sits idle past its key's expiry gets no more pushes, while its
// next frame still gets -404. Expiry is only enforced when a frame arrives
// unless the connection carries the deadline and checks it on every push.
func TestBoundTemporaryKeyIdleExpirySuppressesPushes(t *testing.T) {
	t.Parallel()
	const user int64 = 7
	temp := distinctTempKey(t)
	perm := rebindTestKey()
	clk := &manualClock{now: time.Unix(1_800_000_000, 0)}
	expiry := clk.Now().Add(time.Minute)
	store := newTempBindKeyStore(perm.IntID(), user, temp)
	store.now = clk.Now
	store.expiresAt = expiry
	srv := mtproto.New(exchange.PrivateKey{}, 2, store, bindHandler{store: store, user: user}, nil)
	mtproto.SetClockForTest(srv, clk)

	frames := [][]byte{
		clientFrame(t, temp, 42, 1<<32, &tg.HelpGetConfigRequest{}),
		clientFrame(t, temp, 42, 2<<32, &tg.HelpGetConfigRequest{}),
	}
	registered := make(chan struct{}, 1)
	release := make(chan struct{})
	conn := newHoldConn(frames, registered, release)
	served := make(chan error, 1)
	go func() { served <- srv.ServeConn(context.Background(), conn) }()

	awaitSignal(t, registered, "the bind frame to register")
	bucket := srv.Registry().Conns(user)
	if len(bucket) != 1 {
		t.Fatalf("bound temporary socket in the permanent user's bucket = %d, want 1", len(bucket))
	}

	ctx := context.Background()
	pushed, err := bucket[0].PushTo(ctx, user, &mt.Pong{PingID: 3}, 0)
	if err != nil || !pushed {
		t.Fatalf("push before expiry: pushed=%v err=%v, want written", pushed, err)
	}

	// The socket goes idle: no frame arrives, and the clock passes the expiry.
	clk.set(expiry.Add(time.Second))
	pushed, err = bucket[0].PushTo(ctx, user, &mt.Pong{PingID: 4}, 0)
	if err != nil {
		t.Fatalf("push after expiry: %v", err)
	}
	if pushed {
		t.Fatal("update pushed to an idle socket after its temporary key expired")
	}

	// The next frame on the expired key is refused with -404, not answered.
	close(release)
	if err := <-served; err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("serve loop after expired temporary key: %v", err)
	}
	if conn.i != 2 {
		t.Fatalf("serve loop read %d frames, want 2", conn.i)
	}
	if !sentAuthKeyNotFound(conn) {
		t.Fatal("next frame on the expired temporary key did not get -404")
	}
}

// sentAuthKeyNotFound reports whether a -404 (AUTH_KEY_UNREGISTERED's transport
// code) was written on conn.
func sentAuthKeyNotFound(conn *holdConn) bool {
	conn.sentMu.Lock()
	defer conn.sentMu.Unlock()
	// -404 as a little-endian int32.
	want := []byte{0x6c, 0xfe, 0xff, 0xff}
	for _, sent := range conn.sent {
		if bytes.Contains(sent, want) {
			return true
		}
	}
	return false
}

// expiringPushConn is a test connection on fc, owned by user 7, whose bound
// temporary key stops answering at expiry. clk drives the connection clock.
func expiringPushConn(t *testing.T, fc *fakeConn, clk *manualClock, expiry time.Time) *mtproto.Conn {
	t.Helper()
	c := mtproto.NewTestConn(fc, testKey(t))
	c.SetOwner(7)
	c.SetClock(clk)
	mtproto.SetTemporaryExpiryForTest(c, expiry)
	return c
}

// TestOrderedPushSkipsExpiredTemporaryKey proves the ordered-update path stops
// writing to a bound temporary socket once its key has expired, while the same
// path still writes before expiry.
func TestOrderedPushSkipsExpiredTemporaryKey(t *testing.T) {
	t.Parallel()
	fc := &fakeConn{}
	clk := &manualClock{now: time.Unix(1_800_000_000, 0)}
	expiry := clk.Now().Add(time.Minute)
	c := expiringPushConn(t, fc, clk, expiry)
	ctx := context.Background()

	pushed, stale, err := c.PushToAtWatermark(ctx, 7, 0, &mt.Pong{PingID: 1}, 1)
	if err != nil || stale || !pushed {
		t.Fatalf("ordered push before expiry: pushed=%v stale=%v err=%v, want written", pushed, stale, err)
	}

	clk.set(expiry.Add(time.Second))
	before := fc.writes()
	pushed, stale, err = c.PushToAtWatermark(ctx, 7, 1, &mt.Pong{PingID: 2}, 2)
	if err != nil {
		t.Fatalf("ordered push after expiry: %v", err)
	}
	if pushed || stale {
		t.Fatalf("ordered push after expiry: pushed=%v stale=%v, want false:false", pushed, stale)
	}
	if got := fc.writes(); got != before {
		t.Fatalf("ordered update reached an expired temporary socket: writes = %d, want %d", got, before)
	}
}

// assertHeldPushDropsAfterExpiry parks a push on the delivery barrier, lets the
// temporary key expire while it waits, then releases it. The push already
// passed its pre-barrier expiry check, so only the check under the write lock
// stops it from reaching the socket.
func assertHeldPushDropsAfterExpiry(t *testing.T, push func(*mtproto.Conn) (bool, error)) {
	t.Helper()
	fc := &fakeConn{}
	clk := &manualClock{now: time.Unix(1_800_000_000, 0)}
	expiry := clk.Now().Add(time.Minute)
	clk.reads = make(chan struct{}, 1)
	c := expiringPushConn(t, fc, clk, expiry)

	release := c.BeginPushDeliveryBarrier()
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(release) }
	defer unlock()

	type outcome struct {
		pushed bool
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		pushed, err := push(c)
		done <- outcome{pushed: pushed, err: err}
	}()
	// The push's first clock read is its pre-barrier expiry check, which passes
	// because the clock has not moved yet. It then waits on the barrier.
	awaitSignal(t, clk.reads, "the held push to run its expiry check")

	clk.set(expiry.Add(time.Second))
	unlock()

	got := awaitSignal(t, done, "the held push to finish")
	if got.err != nil {
		t.Fatalf("held push: %v", got.err)
	}
	if got.pushed {
		t.Fatal("push held across temporary key expiry was written to the socket")
	}
	if n := fc.writes(); n != 0 {
		t.Fatalf("expired temporary socket received %d writes, want 0", n)
	}
}

// TestPushHeldAcrossTemporaryExpiryIsNotSent covers the plain push path: a
// push that waits on the delivery barrier across expiry must not be sent.
func TestPushHeldAcrossTemporaryExpiryIsNotSent(t *testing.T) {
	t.Parallel()
	assertHeldPushDropsAfterExpiry(t, func(c *mtproto.Conn) (bool, error) {
		return c.PushTo(context.Background(), 7, &mt.Pong{PingID: 3}, 1)
	})
}

// TestOrderedPushHeldAcrossTemporaryExpiryIsNotSent covers the ordered path.
func TestOrderedPushHeldAcrossTemporaryExpiryIsNotSent(t *testing.T) {
	t.Parallel()
	assertHeldPushDropsAfterExpiry(t, func(c *mtproto.Conn) (bool, error) {
		pushed, _, err := c.PushToAtWatermark(context.Background(), 7, 0, &mt.Pong{PingID: 4}, 1)
		return pushed, err
	})
}

// TestDialogFilterRecoverySkipsExpiredTemporaryKey proves a recovery nudge held
// across expiry is not written to the expired temporary socket.
func TestDialogFilterRecoverySkipsExpiredTemporaryKey(t *testing.T) {
	t.Parallel()
	fc := &fakeConn{}
	clk := &manualClock{now: time.Unix(1_800_000_000, 0)}
	expiry := clk.Now().Add(time.Minute)
	c := expiringPushConn(t, fc, clk, expiry)
	c.EnsureDialogFilterRecoveryBinding(7, 123, 0)
	if !c.MarkDialogFilterRecovery(7, 123, 1, 0) || !c.AcknowledgeDialogFilterDifference(7, 123, true) {
		t.Fatal("could not prepare a pending recovery push")
	}
	claimID, claimed := c.ClaimDialogFilterRecoveryAttempt(7, 123, 0, clk.Now())
	if !claimed {
		t.Fatal("could not claim recovery push")
	}

	clk.set(expiry.Add(time.Second))
	pushed, err := c.PushDialogFilterRecovery(context.Background(), 7, 123, claimID, &tg.UpdateDialogFilters{})
	if err != nil {
		t.Fatalf("recovery push after expiry: %v", err)
	}
	if pushed {
		t.Fatal("recovery nudge written to an expired temporary socket")
	}
	if n := fc.writes(); n != 0 {
		t.Fatalf("expired temporary socket received %d writes, want 0", n)
	}
}
