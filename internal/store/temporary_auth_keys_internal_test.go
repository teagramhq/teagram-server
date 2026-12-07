package store

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
)

func TestTemporaryAuthKeyFrameLookupAndExpiry(t *testing.T) {
	pgtest.SkipSQLite(t, "uses PostgreSQL clock timestamps and raw PostgreSQL store queries")
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	user, err := s.CreateUser(ctx, "+15551234567")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	const permanentID int64 = 0x102030405060708
	const temporaryID int64 = 0x203040506070809
	const expiredID int64 = 0x30405060708090a
	const cappedID int64 = 0x405060708090a0b
	permanentValue := bytes.Repeat([]byte{0x5a}, 256)
	temporaryValue := bytes.Repeat([]byte{0xa5}, 256)
	if err := s.SaveAuthKey(ctx, permanentID, permanentValue); err != nil {
		t.Fatalf("save permanent key: %v", err)
	}
	if err := s.BindAuthKeyUser(ctx, permanentID, user.ID); err != nil {
		t.Fatalf("bind permanent key: %v", err)
	}
	if err := s.SaveTemporaryAuthKey(ctx, temporaryID, temporaryValue, 3600); err != nil {
		t.Fatalf("save temporary key: %v", err)
	}
	var shortLifetimeMicros int64
	if err := s.rawDB().QueryRow(ctx,
		`SELECT (EXTRACT(EPOCH FROM (expires_at - created_at)) * 1000000)::bigint FROM temporary_auth_keys WHERE id = $1`, temporaryID,
	).Scan(&shortLifetimeMicros); err != nil {
		t.Fatalf("read short temporary lifetime: %v", err)
	}
	wantShortLifetimeMicros := time.Hour.Microseconds()
	if shortLifetimeMicros < wantShortLifetimeMicros-time.Second.Microseconds() || shortLifetimeMicros > wantShortLifetimeMicros {
		t.Fatalf("short temporary lifetime = %dµs, want approximately %dµs", shortLifetimeMicros, wantShortLifetimeMicros)
	}
	if _, ok, err := s.AuthKeyByID(ctx, temporaryID); err != nil || ok {
		t.Fatalf("permanent lookup for temporary key: ok=%v err=%v, want miss", ok, err)
	}
	if _, err := s.rawDB().Exec(ctx,
		`UPDATE temporary_auth_keys SET permanent_auth_key_id = $1 WHERE id = $2`,
		permanentID, temporaryID,
	); err != nil {
		t.Fatalf("link temporary key: %v", err)
	}
	resolved, ok, err := s.FrameAuthKeyByID(ctx, temporaryID, time.Minute)
	if err != nil || !ok {
		t.Fatalf("resolve linked temporary key: ok=%v err=%v", ok, err)
	}
	if resolved.ID != temporaryID || resolved.AuthorizationID != permanentID || resolved.UserID != user.ID || !resolved.Temporary {
		t.Fatalf("linked temporary identity = %+v, want cipher id %d, permanent id %d, user %d, temporary", resolved, temporaryID, permanentID, user.ID)
	}
	if !bytes.Equal(resolved.Value, temporaryValue) {
		t.Fatal("resolved temporary key material changed")
	}
	var storedValue []byte
	if err := s.rawDB().QueryRow(ctx, `SELECT key_value FROM temporary_auth_keys WHERE id = $1`, temporaryID).Scan(&storedValue); err != nil {
		t.Fatalf("read stored temporary key: %v", err)
	}
	if bytes.Equal(storedValue, temporaryValue) {
		t.Fatal("temporary key material was stored without at-rest encryption")
	}

	if err := s.SaveTemporaryAuthKey(ctx, expiredID, temporaryValue, 1); err != nil {
		t.Fatalf("save expiring key: %v", err)
	}
	if _, err := s.rawDB().Exec(ctx,
		`UPDATE temporary_auth_keys SET expires_at = clock_timestamp() - interval '1 second' WHERE id = $1`,
		expiredID,
	); err != nil {
		t.Fatalf("expire temporary key: %v", err)
	}
	if _, ok, err := s.FrameAuthKeyByID(ctx, expiredID, time.Minute); err != nil || ok {
		t.Fatalf("expired temporary lookup: ok=%v err=%v, want miss", ok, err)
	}
	if _, ok, err := s.FrameAuthKeyByID(ctx, expiredID+1, time.Minute); err != nil || ok {
		t.Fatalf("unknown temporary lookup: ok=%v err=%v, want miss", ok, err)
	}

	if err := s.SaveTemporaryAuthKey(ctx, cappedID, temporaryValue, 100000); err != nil {
		t.Fatalf("save capped-lifetime key: %v", err)
	}
	var lifetimeMicros int64
	if err := s.rawDB().QueryRow(ctx,
		`SELECT (EXTRACT(EPOCH FROM (expires_at - created_at)) * 1000000)::bigint FROM temporary_auth_keys WHERE id = $1`, cappedID,
	).Scan(&lifetimeMicros); err != nil {
		t.Fatalf("read capped lifetime: %v", err)
	}
	wantLifetimeMicros := (24 * time.Hour).Microseconds()
	if lifetimeMicros < wantLifetimeMicros-int64(time.Second/time.Microsecond) || lifetimeMicros > wantLifetimeMicros {
		t.Fatalf("capped temporary lifetime = %dµs, want approximately %dµs", lifetimeMicros, wantLifetimeMicros)
	}

	if err := s.DeleteAuthKey(ctx, permanentID); err != nil {
		t.Fatalf("delete parent authorization: %v", err)
	}
	if _, ok, err := s.FrameAuthKeyByID(ctx, temporaryID, time.Minute); err != nil || ok {
		t.Fatalf("temporary lookup after parent deletion: ok=%v err=%v, want miss", ok, err)
	}
}

func TestSaveTemporaryAuthKeyRejectsNonPositiveLifetimeWithoutWriting(t *testing.T) {
	pgtest.SkipSQLite(t, "uses PostgreSQL store queries")
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	for i, lifetime := range []int32{0, -5} {
		id := int64(0x5060708090a0b0c) + int64(i)
		if err := s.SaveTemporaryAuthKey(ctx, id, []byte("key"), lifetime); err == nil {
			t.Errorf("SaveTemporaryAuthKey lifetime %d succeeded, want rejection", lifetime)
		}
		var count int
		if err := s.rawDB().QueryRow(ctx, `SELECT count(*) FROM temporary_auth_keys WHERE id = $1`, id).Scan(&count); err != nil {
			t.Fatalf("count row for lifetime %d: %v", lifetime, err)
		}
		if count != 0 {
			t.Errorf("lifetime %d wrote %d rows, want none", lifetime, count)
		}
	}
}
