package mtproto

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"testing"
	"time"

	"github.com/gotd/td/clock"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/tg"
)

// failingMetadataTouchKeyStore fails every device-details write and counts the
// attempts, so a test can see how often a connection retries it.
type failingMetadataTouchKeyStore struct {
	authorizationRebindKeyStore
}

func (s *failingMetadataTouchKeyStore) TouchWithMetadata(context.Context, [8]byte, netip.Addr, int64, *AuthorizationMetadata) error {
	s.metadataTouches++
	return errors.New("touch failed")
}

func TestFailedMetadataTouchIsNotRetriedOnEveryFrame(t *testing.T) {
	t.Parallel()

	key := authorizationRebindTestKey()
	base := authorizationRebindKeyStore{key: key, users: []int64{0, 7, 7, 7, 7, 7}}
	store := &failingMetadataTouchKeyStore{authorizationRebindKeyStore: base}
	bound := false
	handler := UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		if !bound {
			store.owner = 7
			c.RecordAuthorizationBinding(7)
			bound = true
		}
		return c.SendResult(req, &tg.BoolTrue{})
	}))
	server := New(exchange.PrivateKey{}, 2, store, handler, nil)
	// The clock never advances, so every frame falls inside one throttle window.
	server.clock = &fixedAuthorizationClock{now: time.Unix(1_700_000_000, 0)}

	frames := [][]byte{
		authorizationFrame(t, key, 42, 1<<32, &mt.PingRequest{PingID: 1}),
		authorizationFrame(t, key, 42, 2<<32, &tg.InitConnectionRequest{
			APIID: 1, DeviceModel: "User A device", SystemVersion: "A OS", AppVersion: "1.0",
			LangPack: "a-platform", Query: &mt.PingRequest{PingID: 2},
		}),
		authorizationFrame(t, key, 42, 3<<32, &mt.PingRequest{PingID: 3}),
		authorizationFrame(t, key, 42, 4<<32, &mt.PingRequest{PingID: 4}),
		authorizationFrame(t, key, 42, 5<<32, &mt.PingRequest{PingID: 5}),
	}
	conn := &authorizationFrameConn{frames: frames}
	err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("serveConn error = %v, want scripted EOF", err)
	}
	// One attempt for the initConnection frame. The failed attempt is throttled
	// like a success, so the frames after it do not write again inside the window.
	if store.metadataTouches != 1 {
		t.Fatalf("metadata touches = %d, want 1: a failed device-details write was retried on every frame", store.metadataTouches)
	}
}

// steppedAuthorizationClock moves only when a test moves it.
type steppedAuthorizationClock struct {
	now time.Time
}

func (c *steppedAuthorizationClock) Now() time.Time { return c.now }

func (*steppedAuthorizationClock) Timer(d time.Duration) clock.Timer {
	return clock.System.Timer(d)
}

func (*steppedAuthorizationClock) Ticker(d time.Duration) clock.Ticker {
	return clock.System.Ticker(d)
}

func TestFailedMetadataTouchIsRetriedOncePerInterval(t *testing.T) {
	t.Parallel()

	key := authorizationRebindTestKey()
	base := authorizationRebindKeyStore{key: key, users: []int64{0, 7, 7, 7, 7, 7}}
	store := &failingMetadataTouchKeyStore{authorizationRebindKeyStore: base}
	bound := false
	handler := UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		if !bound {
			store.owner = 7
			c.RecordAuthorizationBinding(7)
			bound = true
		}
		return c.SendResult(req, &tg.BoolTrue{})
	}))
	server := New(exchange.PrivateKey{}, 2, store, handler, nil)
	ticks := &steppedAuthorizationClock{now: time.Unix(1_700_000_000, 0)}
	server.clock = ticks

	frames := [][]byte{
		authorizationFrame(t, key, 42, 1<<32, &mt.PingRequest{PingID: 1}),
		authorizationFrame(t, key, 42, 2<<32, &tg.InitConnectionRequest{
			APIID: 1, DeviceModel: "User A device", SystemVersion: "A OS", AppVersion: "1.0",
			LangPack: "a-platform", Query: &mt.PingRequest{PingID: 2},
		}),
		authorizationFrame(t, key, 42, 3<<32, &mt.PingRequest{PingID: 3}),
		authorizationFrame(t, key, 42, 4<<32, &mt.PingRequest{PingID: 4}),
		authorizationFrame(t, key, 42, 5<<32, &mt.PingRequest{PingID: 5}),
	}
	conn := &authorizationFrameConn{
		frames: frames,
		before: func(served int) {
			// Before the fourth frame, one full interval after the failed write.
			if served == 3 {
				ticks.now = ticks.now.Add(touchInterval)
			}
		},
	}
	err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("serveConn error = %v, want scripted EOF", err)
	}
	// The failed write for initConnection, then exactly one retry once the
	// interval has passed; the frame after that retry is inside its window.
	if store.metadataTouches != 2 {
		t.Fatalf("metadata touches = %d, want 2: the initConnection attempt and one retry per interval", store.metadataTouches)
	}
}
