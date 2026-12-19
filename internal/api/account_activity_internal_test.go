package api

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

func TestAuthenticatedActivityStoreFailureReturnsInternalRPCError(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, 32)
	key[0] = 42
	s, err := store.Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "activity.db"), key, store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close SQLite store: %v", err)
	}

	logs := &accountActivityLogCapture{}
	nextCalled := false
	h := &authenticatedActivityHandler{
		next: mtproto.HandlerFunc(func(*mtproto.Conn, *mtproto.Request) error {
			nextCalled = true
			return nil
		}),
		store: s,
		log:   slog.New(logs),
	}
	req := &mtproto.Request{Ctx: ctx, UserID: 7, KeyKind: mtproto.AuthKeyPermanent}
	mtproto.MarkRequestTailnetForTesting(req)

	if err := h.OnMessage(&mtproto.Conn{}, req); !errors.Is(err, errInternal) {
		t.Fatalf("activity store failure = %v, want errInternal", err)
	}
	if nextCalled {
		t.Fatal("dispatched RPC after account activity recording failed")
	}
	if !logs.called || logs.record.Message != "record authenticated account activity" {
		t.Fatalf("activity failure log = called %v, message %q", logs.called, logs.record.Message)
	}
	var loggedError string
	logs.record.Attrs(func(attr slog.Attr) bool {
		if attr.Key == "err" {
			loggedError = attr.Value.String()
		}
		return true
	})
	if loggedError == "" {
		t.Fatal("activity failure log did not include the underlying error")
	}
}

type accountActivityLogCapture struct {
	record slog.Record
	called bool
}

func (*accountActivityLogCapture) Enabled(context.Context, slog.Level) bool { return true }

func (h *accountActivityLogCapture) Handle(_ context.Context, record slog.Record) error {
	h.record = record.Clone()
	h.called = true
	return nil
}

func (h *accountActivityLogCapture) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *accountActivityLogCapture) WithGroup(string) slog.Handler { return h }
