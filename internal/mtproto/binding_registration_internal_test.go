package mtproto

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/tg"
)

// movedBeforeRegistrationKeyStore resolves its key to user 7 on the frame's
// lookup and to user 8 on every later read. That is a rebind that commits after
// a frame's lookup and before the socket is registered under user 7.
type movedBeforeRegistrationKeyStore struct {
	key     crypto.AuthKey
	lookups int
}

func (s *movedBeforeRegistrationKeyStore) Save(context.Context, crypto.AuthKey) error { return nil }

func (s *movedBeforeRegistrationKeyStore) Get(context.Context, [8]byte, time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	s.lookups++
	userID := int64(8)
	if s.lookups == 1 {
		userID = 7
	}
	return s.key, userID, false, PendingLogin{}, true, nil
}

func (s *movedBeforeRegistrationKeyStore) Touch(context.Context, [8]byte) error { return nil }

// TestSocketBindingMovedBeforeRegistrationRegistersOnNextFrame covers the
// binding that moves after a frame's lookup. The socket stays open but is not
// registered under either user, and its next frame registers it under the new
// user.
func TestSocketBindingMovedBeforeRegistrationRegistersOnNextFrame(t *testing.T) {
	t.Parallel()

	key := authorizationRebindTestKey()
	store := &movedBeforeRegistrationKeyStore{key: key}
	handler := UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		return c.SendResult(req, &tg.BoolTrue{})
	}))
	server := New(exchange.PrivateKey{}, 2, store, handler, nil)
	server.clock = &advancingAuthorizationClock{nanos: atomic.Int64{}}
	sink := &serverErrorLogSink{}
	server.log = slog.New(sink)

	frames := [][]byte{
		authorizationFrame(t, key, 42, 1<<32, &mt.PingRequest{PingID: 1}),
		authorizationFrame(t, key, 42, 2<<32, &mt.PingRequest{PingID: 2}),
	}
	conn := &authorizationFrameConn{
		frames: frames,
		before: func(served int) {
			switch served {
			case 1:
				// The registration read ran and found the binding moved.
				if store.lookups != 2 {
					t.Errorf("key reads after the first frame = %d, want 2: the registration read did not run", store.lookups)
				}
				if n := len(server.Registry().Conns(7)) + len(server.Registry().Conns(8)); n != 0 {
					t.Errorf("socket is registered after its binding moved: %d registrations, want none", n)
				}
			case 2:
				if n := len(server.Registry().Conns(8)); n != 1 {
					t.Errorf("registrations under the new user after the second frame = %d, want 1", n)
				}
			}
		},
	}
	err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("serveConn error = %v, want scripted EOF: the socket must stay open after its binding moved", err)
	}
	if conn.i != len(frames) {
		t.Fatalf("socket read %d frames, want %d", conn.i, len(frames))
	}
	logged := false
	for _, record := range sink.snapshot() {
		if record.message == "connection kept unregistered: auth key binding moved before registration" {
			logged = true
		}
	}
	if !logged {
		t.Fatalf("no log line for the socket left unregistered after its binding moved: %+v", sink.snapshot())
	}
}

// vanishedBeforeRefreshKeyStore resolves an unbound temporary key on the frame's
// lookup and reports it gone on every later read. That is a revocation that
// commits after the frame's lookup and before the post-dispatch refresh.
type vanishedBeforeRefreshKeyStore struct {
	key     crypto.AuthKey
	lookups int
}

func (s *vanishedBeforeRefreshKeyStore) Save(context.Context, crypto.AuthKey) error { return nil }

func (s *vanishedBeforeRefreshKeyStore) Get(context.Context, [8]byte, time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	s.lookups++
	if s.lookups > 1 {
		return crypto.AuthKey{}, 0, false, PendingLogin{}, false, nil
	}
	return s.key, 0, false, PendingLogin{}, true, nil
}

func (s *vanishedBeforeRefreshKeyStore) Touch(context.Context, [8]byte) error { return nil }

// TestSocketVanishedBeforeRefreshIsNotRegistered covers an unbound frame whose
// handler records a binding and whose key is revoked before the refresh reads
// it back. The socket must never be registered under a user, and its next frame
// must not reach the handler.
func TestSocketVanishedBeforeRefreshIsNotRegistered(t *testing.T) {
	t.Parallel()

	key := authorizationRebindTestKey()
	store := &vanishedBeforeRefreshKeyStore{key: key}
	handled := 0
	handler := UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		handled++
		c.MarkAuthorizationBinding()
		return c.SendResult(req, &tg.BoolTrue{})
	}))
	server := New(exchange.PrivateKey{}, 2, store, handler, nil)
	server.clock = &advancingAuthorizationClock{nanos: atomic.Int64{}}

	// Ping is answered below the handler, so the frames carry a request the
	// handler sees: only a dispatched frame records the binding the refresh reads.
	frames := [][]byte{
		authorizationFrame(t, key, 42, 1<<32, &tg.HelpGetConfigRequest{}),
		authorizationFrame(t, key, 42, 2<<32, &tg.HelpGetConfigRequest{}),
	}
	conn := &authorizationFrameConn{
		frames: frames,
		before: func(served int) {
			if served == 1 {
				// The refresh read ran and found the key gone.
				if store.lookups != 2 {
					t.Errorf("key reads after the first frame = %d, want 2: the refresh did not run", store.lookups)
				}
				if n := len(server.Registry().Conns(7)); n != 0 {
					t.Errorf("socket is registered after its key vanished: %d registrations, want none", n)
				}
			}
		},
	}
	err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("serveConn error = %v, want nil or scripted EOF", err)
	}
	if handled != 1 {
		t.Fatalf("handler ran %d times, want 1: the second frame must not run under the revoked key", handled)
	}
}
