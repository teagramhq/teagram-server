package mtproto

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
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
	onBothDispatchPaths(t, func(t *testing.T, request bin.Encoder, wrap func(Handler) Handler) {
		t.Helper()
		key := authorizationRebindTestKey()
		store := &revokedAfterFirstLookupKeyStore{key: key}
		var handled atomic.Int32
		handler := wrap(UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
			handled.Add(1)
			return c.SendResult(req, &tg.BoolTrue{})
		})))
		sink := &serverErrorLogSink{}
		server := New(exchange.PrivateKey{}, 2, store, handler, slog.New(sink))
		server.clock = &advancingAuthorizationClock{nanos: atomic.Int64{}}
		recorder := &statusRecorder{}
		server.OnStatusChange(recorder.record)

		frames := [][]byte{
			authorizationFrame(t, key, 42, 1<<32, request),
			authorizationFrame(t, key, 42, 2<<32, &mt.PingRequest{PingID: 2}),
		}
		conn := newRegistrationTestFrameConn(frames...)
		err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
		if err != nil {
			t.Fatalf("serveConn error = %v, want clean refusal", err)
		}
		requireLogAttrs(t, sink, "key revoked before registration", map[string]any{
			"msg_id": int64(1 << 32), "user_id": int64(7), "auth_key_id": hex.EncodeToString(key.ID[:]),
		})
		if conn.i != 1 {
			t.Errorf("socket read %d frames, want only the refused first frame", conn.i)
		}
		if got := handled.Load(); got != 0 {
			t.Errorf("handler calls = %d, want none for a key revoked before registration", got)
		}
		if got := conn.sentCount(); got != 0 {
			t.Errorf("writes for refused frame = %d, want none", got)
		}
		if !conn.closed.Load() {
			t.Error("socket stayed open after registration refusal")
		}
		if got := len(server.Registry().Conns(7)); got != 0 {
			t.Errorf("registered sockets after refusal = %d, want none", got)
		}
		if got := registrationWatchCount(server); got != 0 {
			t.Errorf("registration watches after refusal = %d, want none", got)
		}
		if got := recorder.snapshot(); len(got) != 0 {
			t.Errorf("presence changes after refusal = %v, want none", got)
		}
	})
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
	onBothDispatchPaths(t, func(t *testing.T, request bin.Encoder, wrap func(Handler) Handler) {
		t.Helper()
		key := authorizationRebindTestKey()
		store := &evictedDuringReadKeyStore{key: key, evictedKeyID: key.IntID()}
		var handled atomic.Int32
		handler := wrap(UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
			handled.Add(1)
			return c.SendResult(req, &tg.BoolTrue{})
		})))
		server := New(exchange.PrivateKey{}, 2, store, handler, nil)
		store.server = server
		server.clock = &advancingAuthorizationClock{nanos: atomic.Int64{}}

		frames := [][]byte{
			authorizationFrame(t, key, 42, 1<<32, request),
			authorizationFrame(t, key, 42, 2<<32, &mt.PingRequest{PingID: 2}),
		}
		conn := newRegistrationTestFrameConn(frames...)
		recorder := &statusRecorder{}
		server.OnStatusChange(recorder.record)
		err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
		if err != nil {
			t.Fatalf("serveConn error = %v, want nil: the refused socket closes after its first frame", err)
		}
		if conn.i != 1 {
			t.Fatalf("socket read %d frames, want 1: it was registered although its key was evicted before registration", conn.i)
		}
		if got := handled.Load(); got != 0 {
			t.Errorf("handler calls = %d, want none for an evicted key", got)
		}
		if got := conn.sentCount(); got != 0 {
			t.Errorf("writes for refused frame = %d, want none", got)
		}
		if !conn.closed.Load() {
			t.Error("socket stayed open after registration refusal")
		}
		if got := len(server.Registry().Conns(7)); got != 0 {
			t.Errorf("registered sockets after refusal = %d, want none", got)
		}
		if got := registrationWatchCount(server); got != 0 {
			t.Errorf("registration watches after refusal = %d, want none", got)
		}
		if got := recorder.snapshot(); len(got) != 0 {
			t.Errorf("presence changes after refusal = %v, want none", got)
		}
	})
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
