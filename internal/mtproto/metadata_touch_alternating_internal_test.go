package mtproto

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"testing"
	"time"

	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/tg"
)

// TestAlternatingDeviceDetailsWaitForTheThrottleInterval covers initConnection
// frames whose device fields keep changing on one socket inside one throttle
// window. The first description is written at once; the changes after it are
// coalesced until the interval has passed.
func TestAlternatingDeviceDetailsWaitForTheThrottleInterval(t *testing.T) {
	t.Parallel()

	key := authorizationRebindTestKey()
	store := &authorizationRebindKeyStore{
		key:   key,
		users: []int64{0, 7, 7, 7, 7, 7, 7, 7},
	}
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

	initConnection := func(msgID int64, model string) []byte {
		return authorizationFrame(t, key, 42, msgID, &tg.InitConnectionRequest{
			APIID: 1, DeviceModel: model, SystemVersion: "OS", AppVersion: "1.0",
			LangPack: "platform", Query: &mt.PingRequest{PingID: msgID >> 32},
		})
	}
	frames := [][]byte{
		authorizationFrame(t, key, 42, 1<<32, &mt.PingRequest{PingID: 1}),
		initConnection(2, "device A"),
		initConnection(3, "device B"),
		initConnection(4, "device A"),
		initConnection(5, "device B"),
		authorizationFrame(t, key, 42, 6<<32, &mt.PingRequest{PingID: 6}),
	}
	baseline := 0
	conn := &authorizationFrameConn{
		frames: frames,
		before: func(served int) {
			switch served {
			case 1:
				baseline = store.metadataTouches
			case 5:
				// Four device changes after the first write, all inside the window.
				if got := store.metadataTouches - baseline; got != 1 {
					t.Errorf("metadata writes after alternating device details = %d, want 1: changes inside the throttle window were written", got)
				}
				ticks.now = ticks.now.Add(touchInterval)
			}
		},
	}
	err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("serveConn error = %v, want scripted EOF", err)
	}
	// Once the interval has passed, the next frame writes the latest description.
	if got := store.metadataTouches - baseline; got != 2 {
		t.Fatalf("metadata writes after the interval = %d, want 2", got)
	}
	if got, want := store.metadata.DeviceModel, "device B"; got != want {
		t.Fatalf("written device model = %q, want the latest %q", got, want)
	}
}
