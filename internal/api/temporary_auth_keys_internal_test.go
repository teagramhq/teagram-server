package api

import (
	"errors"
	"testing"

	"github.com/gotd/td/bin"

	"github.com/teagramhq/teagram-server/internal/mtproto"
)

func TestTemporaryAuthKeyGateRejectsMalformedBody(t *testing.T) {
	called := false
	next := mtproto.HandlerFunc(func(*mtproto.Conn, *mtproto.Request) error {
		called = true
		return nil
	})
	req := &mtproto.Request{
		TemporaryAuthKey: true,
		Buf:              &bin.Buffer{},
	}
	if err := temporaryAuthKeyGate(next).OnMessage(nil, req); !errors.Is(err, errAuthKeyPermEmpty) {
		t.Fatalf("gate error = %v, want %v", err, errAuthKeyPermEmpty)
	}
	if called {
		t.Fatal("gate forwarded a temporary-key request with an unreadable method ID")
	}
}
