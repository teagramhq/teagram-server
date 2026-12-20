package api

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

func TestAuthenticatedActivityCanceledRequestReturnsContextErrorWithoutLogging(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := openAccountActivityStore(t)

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

	if err := h.OnMessage(&mtproto.Conn{}, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled activity request error = %v, want context.Canceled", err)
	}
	if nextCalled {
		t.Fatal("dispatched RPC after request context was canceled")
	}
	if logs.called {
		t.Fatalf("canceled activity request logged an error: %q", logs.record.Message)
	}
}

func TestAuthenticatedActivityStoreFailureReturnsInternalRPCError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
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

func TestAuthenticatedActivityMissingAccountReturnsInternalRPCError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openAccountActivityStore(t)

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
	req := &mtproto.Request{Ctx: ctx, UserID: 73, KeyKind: mtproto.AuthKeyPermanent}
	mtproto.MarkRequestTailnetForTesting(req)

	if err := h.OnMessage(&mtproto.Conn{}, req); !errors.Is(err, errInternal) {
		t.Fatalf("missing account activity error = %v, want errInternal", err)
	}
	if nextCalled {
		t.Fatal("dispatched RPC after account activity recording failed")
	}
	if !logs.called {
		t.Fatal("missing account activity was not logged")
	}
}

func TestAuthenticatedActivityMissingStoreFailsRPC(t *testing.T) {
	t.Parallel()
	logs := &accountActivityLogCapture{}
	nextCalled := false
	h := &authenticatedActivityHandler{
		next: mtproto.HandlerFunc(func(*mtproto.Conn, *mtproto.Request) error {
			nextCalled = true
			return nil
		}),
		log: slog.New(logs),
	}
	req := &mtproto.Request{Ctx: context.Background(), UserID: 7, KeyKind: mtproto.AuthKeyPermanent}
	mtproto.MarkRequestTailnetForTesting(req)

	if err := h.OnMessage(&mtproto.Conn{}, req); !errors.Is(err, errInternal) {
		t.Fatalf("missing activity store error = %v, want errInternal", err)
	}
	if nextCalled {
		t.Fatal("dispatched RPC without an activity store")
	}
	if !logs.called || logs.record.Message != "record authenticated account activity" {
		t.Fatalf("missing activity store log = called %v, message %q", logs.called, logs.record.Message)
	}
}

func TestAuthenticatedActivityTracksTemporaryKeyBinding(t *testing.T) {
	pgtest.SkipSQLite(t, "bound-key activity test uses PostgreSQL raw connections")
	t.Parallel()
	for _, tc := range []struct {
		name        string
		keyKind     mtproto.AuthKeyKind
		wantTouched bool
	}{
		{name: "unbound", keyKind: mtproto.AuthKeyTemporaryUnbound},
		{name: "bound", keyKind: mtproto.AuthKeyTemporaryBound, wantTouched: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			dsn := pgtest.DSN(t)
			s, err := store.Open(ctx, dsn, pgtest.EncKey(), store.WithoutBlobStore())
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			t.Cleanup(func() {
				if err := s.Close(); err != nil {
					t.Errorf("close store: %v", err)
				}
			})
			rawDB, err := pgx.Connect(ctx, dsn)
			if err != nil {
				t.Fatalf("connect raw database: %v", err)
			}
			t.Cleanup(func() {
				if err := rawDB.Close(ctx); err != nil {
					t.Errorf("close raw database: %v", err)
				}
			})
			user, err := s.CreateUser(ctx, "+15551234573")
			if err != nil {
				t.Fatalf("create user: %v", err)
			}
			if _, err := rawDB.Exec(ctx, "UPDATE users SET last_activity_at = now() - INTERVAL '2 hours' WHERE id = $1", user.ID); err != nil {
				t.Fatalf("make account activity stale: %v", err)
			}
			var staleActivity int64
			if err := rawDB.QueryRow(ctx, "SELECT (extract(epoch FROM last_activity_at) * 1000000)::bigint FROM users WHERE id = $1", user.ID).Scan(&staleActivity); err != nil {
				t.Fatalf("read stale account activity: %v", err)
			}

			nextCalled := false
			h := &authenticatedActivityHandler{
				next: mtproto.HandlerFunc(func(*mtproto.Conn, *mtproto.Request) error {
					nextCalled = true
					return nil
				}),
				store: s,
				log:   slog.New(slog.DiscardHandler),
			}
			req := &mtproto.Request{Ctx: ctx, UserID: user.ID, KeyKind: tc.keyKind}
			mtproto.MarkRequestTailnetForTesting(req)
			if err := h.OnMessage(&mtproto.Conn{}, req); err != nil {
				t.Fatalf("activity request: %v", err)
			}
			if !nextCalled {
				t.Fatal("request was not dispatched")
			}

			var got int64
			if err := rawDB.QueryRow(ctx, "SELECT (extract(epoch FROM last_activity_at) * 1000000)::bigint FROM users WHERE id = $1", user.ID).Scan(&got); err != nil {
				t.Fatalf("read account activity: %v", err)
			}
			if tc.wantTouched && got <= staleActivity {
				t.Fatalf("bound temporary key left account activity at %d, want it after %d", got, staleActivity)
			}
			if !tc.wantTouched && got != staleActivity {
				t.Fatalf("unbound temporary key changed account activity from %d to %d", staleActivity, got)
			}
		})
	}
}

func openAccountActivityStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), pgtest.DSN(t), pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open account activity store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close account activity store: %v", err)
		}
	})
	return s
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
