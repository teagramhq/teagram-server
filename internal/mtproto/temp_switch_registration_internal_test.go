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

// revokedAfterBindLookupStore serves a permanent key A for user 7 and a
// temporary key bound to a second permanent key B of the same user. B is
// revoked right after the bound temporary key's first lookup, as a logout
// committed between that lookup and the socket's registration would leave it.
type revokedAfterBindLookupStore struct {
	permA, permB, temp crypto.AuthKey
	tempLookups        atomic.Int32
	revoked            atomic.Bool
}

func (s *revokedAfterBindLookupStore) Save(context.Context, crypto.AuthKey) error { return nil }

func (s *revokedAfterBindLookupStore) Get(context.Context, [8]byte, time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	return crypto.AuthKey{}, 0, false, PendingLogin{}, false, nil
}

func (s *revokedAfterBindLookupStore) Touch(context.Context, [8]byte) error { return nil }

func (s *revokedAfterBindLookupStore) Resolve(_ context.Context, id [8]byte, _ time.Duration) (AuthKeyResolution, bool, error) {
	expires := time.Now().Add(time.Hour)
	switch id {
	case s.permA.ID:
		return NewPermanentAuthKeyResolution(s.permA, 7, false, PendingLogin{}), true, nil
	case s.temp.ID:
		if s.tempLookups.Add(1) == 1 {
			defer s.revoked.Store(true)
			return NewTemporaryAuthKeyResolution(s.temp, AuthKeyIDInt64(s.permB.ID), 7, false, PendingLogin{}, expires), true, nil
		}
		if s.revoked.Load() {
			return AuthKeyResolution{}, false, nil
		}
		return NewTemporaryAuthKeyResolution(s.temp, AuthKeyIDInt64(s.permB.ID), 7, false, PendingLogin{}, expires), true, nil
	}
	return AuthKeyResolution{}, false, nil
}

// TestSwitchToTemporaryKeyOfSameUserRevalidatesRegistration covers a socket
// registered under permanent key A that moves to a temporary key bound to
// permanent key B of the same user. The registration is for A, so B's
// revocation must be checked before the socket serves another frame.
func TestSwitchToTemporaryKeyOfSameUserRevalidatesRegistration(t *testing.T) {
	t.Parallel()

	permA := authorizationRebindTestKey()
	permB := switchTestKey(0x40)
	temp := switchTestKey(0x80)
	store := &revokedAfterBindLookupStore{permA: permA, permB: permB, temp: temp}
	handler := UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		return c.SendResult(req, &tg.BoolTrue{})
	}))
	server := New(exchange.PrivateKey{}, 2, store, handler, nil)
	server.clock = &advancingAuthorizationClock{nanos: atomic.Int64{}}

	frames := [][]byte{
		authorizationFrame(t, permA, 42, 1<<32, &mt.PingRequest{PingID: 1}),
		authorizationFrame(t, temp, 42, 2<<32, &tg.HelpGetConfigRequest{}),
		authorizationFrame(t, temp, 42, 3<<32, &mt.PingRequest{PingID: 3}),
	}
	conn := &authorizationFrameConn{frames: frames}
	err := server.serveConn(context.Background(), conn, netip.MustParseAddr("203.0.113.7"), nil)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("serveConn error = %v, want nil or scripted EOF", err)
	}
	if conn.i != 2 {
		t.Fatalf("socket read %d frames, want 2: it kept serving after B was revoked during its switch", conn.i)
	}
}

func switchTestKey(seed byte) crypto.AuthKey {
	var raw crypto.Key
	for i := range raw {
		raw[i] = byte(i) + seed
	}
	return raw.WithID()
}
