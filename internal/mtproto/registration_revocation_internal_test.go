package mtproto

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/tg"
)

// revokedAfterFirstLookupKeyStore resolves its key to user 7 on the first
// lookup and reports it gone from the second on. That is a logOut that commits
// after a frame's lookup and before the socket is registered under the user.
type revokedAfterFirstLookupKeyStore struct {
	key     crypto.AuthKey
	lookups int
}

func (s *revokedAfterFirstLookupKeyStore) Save(context.Context, crypto.AuthKey) error { return nil }

func (s *revokedAfterFirstLookupKeyStore) Get(context.Context, [8]byte, time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	s.lookups++
	if s.lookups > 1 {
		return crypto.AuthKey{}, 0, false, PendingLogin{}, false, nil
	}
	return s.key, 7, false, PendingLogin{}, true, nil
}

func (s *revokedAfterFirstLookupKeyStore) Touch(context.Context, [8]byte) error { return nil }

func TestSocketRevokedBeforeRegistrationIsNotRegistered(t *testing.T) {
	t.Parallel()

	key := authorizationRebindTestKey()
	store := &revokedAfterFirstLookupKeyStore{key: key}
	handler := UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		return c.SendResult(req, &tg.BoolTrue{})
	}))
	server := New(exchange.PrivateKey{}, 2, store, handler, nil)
	server.clock = &advancingAuthorizationClock{nanos: atomic.Int64{}}

	frames := [][]byte{
		authorizationFrame(t, key, 42, 1<<32, &mt.PingRequest{PingID: 1}),
		authorizationFrame(t, key, 42, 2<<32, &mt.PingRequest{PingID: 2}),
	}
	conn := &authorizationFrameConn{
		frames: frames,
		before: func(served int) {
			// Before the second frame is read. A registration that survived the
			// revocation would let the socket take pushes for user 7 from here on.
			if served == 1 && len(server.Registry().Conns(7)) != 0 {
				t.Error("socket is registered under user 7 although its key was revoked before registration")
			}
		},
	}
	err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("serveConn error = %v, want nil or scripted EOF", err)
	}
}

// evictedDuringReadKeyStore reads its key as still bound, and the eviction for
// the revocation committed right after that read reaches the server before the
// socket is registered: the notification finds nothing in the bucket to close.
type evictedDuringReadKeyStore struct {
	key          crypto.AuthKey
	server       *Server
	evictedKeyID int64
	lookups      int
}

func (s *evictedDuringReadKeyStore) Save(context.Context, crypto.AuthKey) error { return nil }

func (s *evictedDuringReadKeyStore) Get(context.Context, [8]byte, time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	s.lookups++
	if s.lookups == 2 {
		s.server.Registry().NoteEviction(7, s.evictedKeyID)
	}
	return s.key, 7, false, PendingLogin{}, true, nil
}

func (s *evictedDuringReadKeyStore) Touch(context.Context, [8]byte) error { return nil }

func TestSocketEvictedBeforeRegistrationIsNotRegistered(t *testing.T) {
	t.Parallel()

	key := authorizationRebindTestKey()
	store := &evictedDuringReadKeyStore{key: key, evictedKeyID: key.IntID()}
	handler := UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		return c.SendResult(req, &tg.BoolTrue{})
	}))
	server := New(exchange.PrivateKey{}, 2, store, handler, nil)
	store.server = server
	server.clock = &advancingAuthorizationClock{nanos: atomic.Int64{}}

	frames := [][]byte{
		authorizationFrame(t, key, 42, 1<<32, &mt.PingRequest{PingID: 1}),
		authorizationFrame(t, key, 42, 2<<32, &mt.PingRequest{PingID: 2}),
	}
	conn := &authorizationFrameConn{frames: frames}
	err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
	if err != nil {
		t.Fatalf("serveConn error = %v, want nil: the refused socket closes after its first frame", err)
	}
	if conn.i != 1 {
		t.Fatalf("socket read %d frames, want 1: it was registered although its key was evicted before registration", conn.i)
	}
}

// TestSocketEvictedForAnotherKeyIsRegistered covers a logout of a different
// permanent key on the same user while this key's socket is registering. That
// eviction cannot close this socket, so the socket keeps serving its next frame.
func TestSocketEvictedForAnotherKeyIsRegistered(t *testing.T) {
	t.Parallel()

	key := authorizationRebindTestKey()
	store := &evictedDuringReadKeyStore{key: key, evictedKeyID: key.IntID() + 1}
	handler := UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		return c.SendResult(req, &tg.BoolTrue{})
	}))
	server := New(exchange.PrivateKey{}, 2, store, handler, nil)
	store.server = server
	server.clock = &advancingAuthorizationClock{nanos: atomic.Int64{}}

	frames := [][]byte{
		authorizationFrame(t, key, 42, 1<<32, &mt.PingRequest{PingID: 1}),
		authorizationFrame(t, key, 42, 2<<32, &mt.PingRequest{PingID: 2}),
	}
	conn := &authorizationFrameConn{frames: frames}
	err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("serveConn error = %v, want scripted EOF", err)
	}
	// A refused socket returns after its first frame and never reads the second;
	// a registered socket keeps reading until the script ends.
	if conn.i != len(frames) {
		t.Fatalf("socket read %d frames, want %d: it was closed by an eviction for another key", conn.i, len(frames))
	}
}
