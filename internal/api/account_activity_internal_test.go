package api

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/url"
	"path/filepath"
	"testing"

	sqlite3 "github.com/ncruces/go-sqlite3"
	sqlite3driver "github.com/ncruces/go-sqlite3/driver"
	_ "github.com/ncruces/go-sqlite3/vfs/adiantum"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

func TestAuthenticatedActivityCanceledRequestReturnsContextErrorWithoutLogging(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	key := make([]byte, 32)
	key[0] = 42
	s, err := store.Open(context.Background(), "sqlite:"+filepath.Join(t.TempDir(), "canceled-activity.db"), key, store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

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

func TestAuthenticatedActivityMissingAccountReturnsInternalRPCError(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, 32)
	key[0] = 42
	s, err := store.Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "missing-account-activity.db"), key, store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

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
	for _, tc := range []struct {
		name        string
		keyKind     mtproto.AuthKeyKind
		wantTouched bool
	}{
		{name: "unbound", keyKind: mtproto.AuthKeyTemporaryUnbound},
		{name: "bound", keyKind: mtproto.AuthKeyTemporaryBound, wantTouched: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			key := make([]byte, 32)
			key[0] = 42
			path := filepath.Join(t.TempDir(), "account-activity.db")
			s, err := store.Open(ctx, "sqlite:"+path, key, store.WithoutBlobStore())
			if err != nil {
				t.Fatalf("open SQLite store: %v", err)
			}
			t.Cleanup(func() {
				if err := s.Close(); err != nil {
					t.Errorf("close SQLite store: %v", err)
				}
			})
			user, err := s.CreateUser(ctx, "+15551234573")
			if err != nil {
				t.Fatalf("create user: %v", err)
			}
			rawDB := openAccountActivitySQLiteDB(t, path, key)
			const staleActivity int64 = 1577836800000000
			if _, err := rawDB.ExecContext(ctx, "UPDATE users SET last_activity_at = ? WHERE id = ?", staleActivity, user.ID); err != nil {
				t.Fatalf("make account activity stale: %v", err)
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
			if err := rawDB.QueryRowContext(ctx, "SELECT last_activity_at FROM users WHERE id = ?", user.ID).Scan(&got); err != nil {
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

func openAccountActivitySQLiteDB(t *testing.T, path string, key []byte) *sql.DB {
	t.Helper()
	uri := url.URL{Scheme: "file", Path: path}
	query := uri.Query()
	query.Set("mode", "rw")
	query.Set("_timefmt", "unixepoch_micro")
	query.Set("vfs", "adiantum")
	uri.RawQuery = query.Encode()

	db, err := sqlite3driver.Open(uri.String(), func(conn *sqlite3.Conn) error {
		return conn.Exec("PRAGMA hexkey='" + hex.EncodeToString(key) + "';")
	})
	if err != nil {
		t.Fatalf("open raw encrypted SQLite connection: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close raw SQLite connection: %v", err)
		}
	})
	return db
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
