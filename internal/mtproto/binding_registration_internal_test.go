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

// reboundBeforeRegistrationKeyStore keeps its temporary key on user 7 and moves
// it to another authorization key after the frame's lookup.
type reboundBeforeRegistrationKeyStore struct {
	movedBeforeRegistrationKeyStore
}

func (s *reboundBeforeRegistrationKeyStore) Resolve(context.Context, [8]byte, time.Duration) (AuthKeyResolution, bool, error) {
	s.lookups++
	authorizationKeyID := int64(100)
	if s.lookups > 1 {
		authorizationKeyID = 101
	}
	return NewTemporaryAuthKeyResolution(s.key, authorizationKeyID, 7, false, PendingLogin{}, time.Now().Add(time.Hour)), true, nil
}

// TestSocketBindingMovedBeforeDispatchIsRefused covers a binding that moves
// after the frame lookup. The frame must not run under the stale user.
func TestSocketBindingMovedBeforeDispatchIsRefused(t *testing.T) {
	t.Parallel()
	for name, newStore := range map[string]func(crypto.AuthKey) (AuthKeyStore, *int){
		"another user": func(key crypto.AuthKey) (AuthKeyStore, *int) {
			store := &movedBeforeRegistrationKeyStore{key: key}
			return store, &store.lookups
		},
		"another authorization key of the same user": func(key crypto.AuthKey) (AuthKeyStore, *int) {
			store := &reboundBeforeRegistrationKeyStore{movedBeforeRegistrationKeyStore{key: key}}
			return store, &store.lookups
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testBindingMovedBeforeDispatch(t, newStore)
		})
	}
}

func testBindingMovedBeforeDispatch(t *testing.T, newStore func(crypto.AuthKey) (AuthKeyStore, *int)) {
	t.Helper()
	onBothDispatchPaths(t, func(t *testing.T, request bin.Encoder, wrap func(Handler) Handler) {
		t.Helper()
		key := authorizationRebindTestKey()
		store, lookups := newStore(key)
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
		if *lookups != 2 {
			t.Errorf("key reads = %d, want the frame lookup and registration re-read", *lookups)
		}
		requireLogAttrs(t, sink, "auth key binding moved", map[string]any{
			"msg_id": int64(1 << 32), "user_id": int64(7), "auth_key_id": hex.EncodeToString(key.ID[:]),
		})
		if conn.i != 1 {
			t.Errorf("socket read %d frames, want only the refused first frame", conn.i)
		}
		if got := handled.Load(); got != 0 {
			t.Errorf("handler calls = %d, want none after the binding moved", got)
		}
		if got := conn.sentCount(); got != 0 {
			t.Errorf("writes for refused frame = %d, want none", got)
		}
		if !conn.closed.Load() {
			t.Error("socket stayed open after registration refusal")
		}
		if users := server.Registry().Users(); len(users) != 0 {
			t.Errorf("registered users after refusal = %v, want none", users)
		}
		if got := registrationWatchCount(server); got != 0 {
			t.Errorf("registration watches after refusal = %d, want none", got)
		}
		if got := recorder.snapshot(); len(got) != 0 {
			t.Errorf("presence changes after refusal = %v, want none", got)
		}
	})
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
