package api

import (
	"errors"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
)

func TestTemporaryAuthKeyGateRejectsMalformedBody(t *testing.T) {
	called := false
	next := mtproto.HandlerFunc(func(*mtproto.Conn, *mtproto.Request) error {
		called = true
		return nil
	})
	req := &mtproto.Request{
		KeyKind: mtproto.AuthKeyTemporaryUnbound,
		Buf:     &bin.Buffer{},
	}
	if err := temporaryAuthKeyGate(next).OnMessage(nil, req); !errors.Is(err, errAuthKeyPermEmpty) {
		t.Fatalf("gate error = %v, want %v", err, errAuthKeyPermEmpty)
	}
	if called {
		t.Fatal("gate forwarded a temporary-key request with an unreadable method ID")
	}
}

func temporaryGateSignInRequest(t *testing.T, bound bool) *mtproto.Request {
	t.Helper()
	body := &bin.Buffer{}
	if err := (&tg.AuthSignInRequest{}).Encode(body); err != nil {
		t.Fatalf("encode sign-in: %v", err)
	}
	kind := mtproto.AuthKeyTemporaryUnbound
	if bound {
		kind = mtproto.AuthKeyTemporaryBound
	}
	return &mtproto.Request{KeyKind: kind, Buf: body}
}

func TestTemporaryAuthKeyGateRefusesSignInOnUnboundKey(t *testing.T) {
	called := false
	next := mtproto.HandlerFunc(func(*mtproto.Conn, *mtproto.Request) error {
		called = true
		return nil
	})
	req := temporaryGateSignInRequest(t, false)
	if err := temporaryAuthKeyGate(next).OnMessage(nil, req); !errors.Is(err, errAuthKeyPermEmpty) {
		t.Fatalf("gate error = %v, want %v", err, errAuthKeyPermEmpty)
	}
	if called {
		t.Fatal("gate forwarded sign-in on an unbound temporary key")
	}
}

func TestTemporaryAuthKeyGateRefusesRequestWithoutKeyKind(t *testing.T) {
	called := false
	next := mtproto.HandlerFunc(func(*mtproto.Conn, *mtproto.Request) error {
		called = true
		return nil
	})
	req := temporaryGateSignInRequest(t, true)
	req.KeyKind = mtproto.AuthKeyKind(0) // the zero value: a request that never set its key kind
	if err := temporaryAuthKeyGate(next).OnMessage(nil, req); !errors.Is(err, errAuthKeyPermEmpty) {
		t.Fatalf("gate error = %v, want %v", err, errAuthKeyPermEmpty)
	}
	if called {
		t.Fatal("gate forwarded a request whose key kind was never classified")
	}
}

func TestTemporaryAuthKeyGateForwardsSignInOnBoundKey(t *testing.T) {
	called := false
	next := mtproto.HandlerFunc(func(*mtproto.Conn, *mtproto.Request) error {
		called = true
		return nil
	})
	req := temporaryGateSignInRequest(t, true)
	if err := temporaryAuthKeyGate(next).OnMessage(nil, req); err != nil {
		t.Fatalf("gate error on bound key = %v, want forwarded", err)
	}
	if !called {
		t.Fatal("gate refused sign-in on a bound temporary key, which is its permanent key")
	}
}
