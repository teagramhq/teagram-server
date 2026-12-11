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
	if remaining := resolved.TemporaryRemaining; remaining < time.Hour-time.Minute || remaining > time.Hour {
		t.Fatalf("temporary remaining = %v, want about the saved hour", remaining)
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

func TestSQLiteTemporaryAuthKeyFrameLookupAndLifetime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+t.TempDir()+"/temporary-auth-keys.db", pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	sqliteStore, ok := s.pool.(*sqlitePool)
	if !ok {
		t.Fatal("opened SQLite store has an unexpected pool type")
	}
	db := sqliteStore.db

	user, err := s.CreateUser(ctx, "+15551234568")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	const permanentID int64 = 0x112233445566778
	const unlinkedID int64 = 0x223344556677889
	const expiredID int64 = 0x334455667788990
	const cappedID int64 = 0x445566778899001
	const malformedID int64 = 0x667788990011223
	permanentValue := bytes.Repeat([]byte{0x5a}, 256)
	temporaryValue := bytes.Repeat([]byte{0xa5}, 256)
	if err := s.SaveAuthKey(ctx, permanentID, permanentValue); err != nil {
		t.Fatalf("save permanent key: %v", err)
	}
	if err := s.BindAuthKeyUser(ctx, permanentID, user.ID); err != nil {
		t.Fatalf("bind permanent key: %v", err)
	}
	if err := s.SaveTemporaryAuthKey(ctx, unlinkedID, temporaryValue, 3600); err != nil {
		t.Fatalf("save unlinked temporary key: %v", err)
	}
	unlinked, ok, err := s.FrameAuthKeyByID(ctx, unlinkedID, time.Minute)
	if err != nil || !ok {
		t.Fatalf("resolve unlinked temporary key: ok=%v err=%v", ok, err)
	}
	if unlinked.ID != unlinkedID || unlinked.AuthorizationID != unlinkedID || unlinked.UserID != 0 || !unlinked.Temporary {
		t.Fatalf("unlinked temporary identity = %+v, want its own unbound temporary identity", unlinked)
	}
	if !bytes.Equal(unlinked.Value, temporaryValue) {
		t.Fatal("unlinked temporary lookup returned different key material")
	}
	var shortLifetimeMicros int64
	if err := db.QueryRowContext(ctx,
		`SELECT expires_at - created_at FROM temporary_auth_keys WHERE id = ?1`, unlinkedID,
	).Scan(&shortLifetimeMicros); err != nil {
		t.Fatalf("read short temporary lifetime: %v", err)
	}
	wantShortLifetimeMicros := time.Hour.Microseconds()
	if shortLifetimeMicros < wantShortLifetimeMicros-time.Second.Microseconds() || shortLifetimeMicros > wantShortLifetimeMicros+time.Second.Microseconds() {
		t.Fatalf("short temporary lifetime = %dµs, want approximately %dµs", shortLifetimeMicros, wantShortLifetimeMicros)
	}

	if err := s.SaveTemporaryAuthKey(ctx, expiredID, temporaryValue, 1); err != nil {
		t.Fatalf("save expiring key: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE temporary_auth_keys SET expires_at = 0 WHERE id = ?1`, expiredID); err != nil {
		t.Fatalf("expire temporary key: %v", err)
	}
	if _, ok, err := s.FrameAuthKeyByID(ctx, expiredID, time.Minute); err != nil || ok {
		t.Fatalf("expired temporary lookup: ok=%v err=%v, want miss", ok, err)
	}

	const linkedID int64 = 0x556677889900112
	if err := s.SaveTemporaryAuthKey(ctx, linkedID, temporaryValue, 3600); err != nil {
		t.Fatalf("save linked temporary key: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE temporary_auth_keys SET permanent_auth_key_id = ?1 WHERE id = ?2`, permanentID, linkedID,
	); err != nil {
		t.Fatalf("link temporary key: %v", err)
	}
	linked, ok, err := s.FrameAuthKeyByID(ctx, linkedID, time.Minute)
	if err != nil || !ok {
		t.Fatalf("resolve linked temporary key: ok=%v err=%v", ok, err)
	}
	if linked.ID != linkedID || linked.AuthorizationID != permanentID || linked.UserID != user.ID || !linked.Temporary {
		t.Fatalf("linked temporary identity = %+v, want cipher id %d, permanent id %d, user %d, temporary", linked, linkedID, permanentID, user.ID)
	}
	if err := s.SaveTemporaryAuthKey(ctx, malformedID, temporaryValue, 3600); err != nil {
		t.Fatalf("save malformed-value key: %v", err)
	}
	malformedValue, err := s.cipher.Seal([]byte("short"))
	if err != nil {
		t.Fatalf("encrypt malformed key value: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE temporary_auth_keys SET key_value = ?1 WHERE id = ?2`, malformedValue, malformedID); err != nil {
		t.Fatalf("store malformed key value: %v", err)
	}
	if _, ok, err := s.FrameAuthKeyByID(ctx, malformedID, time.Minute); err == nil || ok {
		t.Fatalf("malformed frame key lookup: ok=%v err=%v, want validation error", ok, err)
	}

	if err := s.SaveTemporaryAuthKey(ctx, cappedID, temporaryValue, 100000); err != nil {
		t.Fatalf("save capped-lifetime key: %v", err)
	}
	var cappedLifetimeMicros int64
	if err := db.QueryRowContext(ctx,
		`SELECT expires_at - created_at FROM temporary_auth_keys WHERE id = ?1`, cappedID,
	).Scan(&cappedLifetimeMicros); err != nil {
		t.Fatalf("read capped temporary lifetime: %v", err)
	}
	wantCappedLifetimeMicros := (24 * time.Hour).Microseconds()
	if cappedLifetimeMicros < wantCappedLifetimeMicros-time.Second.Microseconds() || cappedLifetimeMicros > wantCappedLifetimeMicros+time.Second.Microseconds() {
		t.Fatalf("capped temporary lifetime = %dµs, want approximately %dµs", cappedLifetimeMicros, wantCappedLifetimeMicros)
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
