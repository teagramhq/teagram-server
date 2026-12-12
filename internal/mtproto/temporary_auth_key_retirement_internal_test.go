package mtproto

import (
	"context"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto/codec"
)

func TestExpiredTemporaryKeyDisownsBeforeNotFoundWrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	key := shutdownTestAuthKey()
	var parentRaw crypto.Key
	for i := range parentRaw {
		parentRaw[i] = byte(i + 1)
	}
	parentKey := parentRaw.WithID()
	store := &expireTemporaryKeyOnThirdLookup{
		key: key, authorizationKeyID: parentKey.IntID(), userID: 7,
	}
	transport := newBlockedAuthKeyNotFoundTransport()
	server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
		return c.SendResult(req, &mt.Pong{PingID: 1})
	}), nil)
	registered := make(chan struct{}, 1)
	server.OnStatusChange(func(_ context.Context, userID int64, online bool) {
		if userID == 7 && online {
			registered <- struct{}{}
		}
	})

	transport.frames <- shutdownClientFrame(t, key, 42, 1<<32, &mt.PingRequest{PingID: 1})
	served := make(chan error, 1)
	go func() {
		served <- server.serveConnModeWithDiagnostics(
			ctx, ctx, transport, netip.Addr{}, nil, nil, false, server.handler, nil,
		)
	}()
	finished := false
	t.Cleanup(func() {
		transport.unblockNotFoundWrite()
		if !finished {
			select {
			case err := <-served:
				if err != nil {
					t.Errorf("serve loop during test cleanup: %v", err)
				}
			case <-time.After(time.Second):
				t.Error("serve loop did not finish during cleanup")
			}
		}
	})

	select {
	case <-registered:
	case <-ctx.Done():
		t.Fatal("temporary key connection was not registered")
	}
	conns := server.registry.Conns(7)
	if len(conns) != 1 {
		t.Fatalf("registered connections = %d, want 1", len(conns))
	}
	queuedConn := conns[0]
	transport.frames <- shutdownClientFrame(t, key, 42, 2<<32, &mt.PingRequest{PingID: 2})
	select {
	case <-transport.notFoundWriteEntered:
	case <-ctx.Done():
		t.Fatal("server did not start writing -404 for the expired temporary key")
	}

	pushed, err := queuedConn.PushTo(ctx, 7, &mt.Pong{PingID: 2}, 0)
	if err != nil {
		t.Fatalf("queued push during -404 write: %v", err)
	}
	if pushed {
		t.Fatal("queued update was written after the expired key's -404 began")
	}
	if got := len(server.registry.Conns(7)); got != 0 {
		t.Fatalf("registered connections during -404 write = %d, want 0", got)
	}

	transport.unblockNotFoundWrite()
	select {
	case err := <-served:
		finished = true
		if err != nil {
			t.Fatalf("serve loop after expired temporary key: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("serve loop did not finish after the -404 write")
	}
}

// expireTemporaryKeyOnThirdLookup serves the key for the first frame and its
// registration re-read, then reports it expired for the next frame.
type expireTemporaryKeyOnThirdLookup struct {
	key                crypto.AuthKey
	authorizationKeyID int64
	userID             int64
	lookups            atomic.Int32
}

func (s *expireTemporaryKeyOnThirdLookup) Save(context.Context, crypto.AuthKey) error {
	return nil
}

func (s *expireTemporaryKeyOnThirdLookup) Get(ctx context.Context, id [8]byte, pendingLifetime time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	resolution, ok, err := s.Resolve(ctx, id, pendingLifetime)
	return resolution.Key(), resolution.UserID(), resolution.Provisional(), resolution.Pending(), ok, err
}

func (s *expireTemporaryKeyOnThirdLookup) Touch(context.Context, [8]byte) error { return nil }

func (s *expireTemporaryKeyOnThirdLookup) Resolve(context.Context, [8]byte, time.Duration) (AuthKeyResolution, bool, error) {
	if s.lookups.Add(1) > 2 {
		return AuthKeyResolution{}, false, nil
	}
	return NewTemporaryAuthKeyResolution(s.key, s.authorizationKeyID, s.userID, false, PendingLogin{}, time.Time{}), true, nil
}

type blockedAuthKeyNotFoundTransport struct {
	frames                   chan []byte
	notFoundWriteEntered     chan struct{}
	releaseNotFoundWrite     chan struct{}
	notFoundWriteOnce        sync.Once
	releaseNotFoundWriteOnce sync.Once
}

func newBlockedAuthKeyNotFoundTransport() *blockedAuthKeyNotFoundTransport {
	return &blockedAuthKeyNotFoundTransport{
		frames:               make(chan []byte, 2),
		notFoundWriteEntered: make(chan struct{}),
		releaseNotFoundWrite: make(chan struct{}),
	}
}

func (c *blockedAuthKeyNotFoundTransport) Send(ctx context.Context, b *bin.Buffer) error {
	if b.Len() == 4 {
		code, err := b.Int32()
		if err == nil && code == -codec.CodeAuthKeyNotFound {
			c.notFoundWriteOnce.Do(func() { close(c.notFoundWriteEntered) })
			select {
			case <-c.releaseNotFoundWrite:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}

func (c *blockedAuthKeyNotFoundTransport) Recv(ctx context.Context, b *bin.Buffer) error {
	select {
	case frame := <-c.frames:
		b.ResetTo(frame)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (*blockedAuthKeyNotFoundTransport) Close() error { return nil }

func (c *blockedAuthKeyNotFoundTransport) unblockNotFoundWrite() {
	c.releaseNotFoundWriteOnce.Do(func() { close(c.releaseNotFoundWrite) })
}
