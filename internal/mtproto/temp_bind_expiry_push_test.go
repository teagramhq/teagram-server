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

// manualClock reads a time that moves only when a test sets it.
type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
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
