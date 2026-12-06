package store_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

func TestSaveAndGetAuthKey(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING auth-key queries or raw PostgreSQL pool SQL")
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	const id = int64(0x1001)
	value := []byte{0x00, 0xff, 0x10, 0x20, 0x00}

	if err := s.SaveAuthKey(ctx, id, value); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, ok, err := s.AuthKeyByID(ctx, id)
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if got.ID != id {
		t.Errorf("id: got %d want %d", got.ID, id)
	}
	if !bytes.Equal(got.Value, value) {
		t.Errorf("value: got %v want %v", got.Value, value)
	}
	if got.UserID != 0 {
		t.Errorf("unbound key has UserID %d, want 0", got.UserID)
	}
}

func TestAuthKeyByIDMissing(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING auth-key queries or raw PostgreSQL pool SQL")
	t.Parallel()
	s := open(t)
	ctx := context.Background()

	_, ok, err := s.AuthKeyByID(ctx, 0xdead)
	if err != nil {
		t.Fatalf("get missing: %v", err)
	}
	if ok {
		t.Error("ok=true for absent key")
	}
}

func TestAuthKeyEncryptionReadiness(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING auth-key queries or raw PostgreSQL pool SQL")
	t.Parallel()
	ctx := context.Background()
	dsn := pgtest.DSN(t)
	s, err := store.Open(ctx, dsn, pgtest.EncKey(), store.WithBlobStore(testBlobs(t)))
	if err != nil {
		t.Fatalf("open primary store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close primary store: %v", err)
		}
	})
	validator, ok := any(s).(interface {
		ValidateAuthKeyEncryption(context.Context) (bool, error)
	})
	if !ok {
		t.Fatal("Store does not expose auth-key encryption readiness validation")
	}

	hasKeys, err := validator.ValidateAuthKeyEncryption(ctx)
	if err != nil || hasKeys {
		t.Fatalf("empty database validation = hasKeys %v, err %v; want explicit empty first-bootstrap result", hasKeys, err)
	}
	if err := s.SaveAuthKey(ctx, 0x1263, []byte("stored auth key")); err != nil {
		t.Fatalf("save encrypted auth key: %v", err)
	}
	hasKeys, err = validator.ValidateAuthKeyEncryption(ctx)
	if err != nil || !hasKeys {
		t.Fatalf("matching-key validation = hasKeys %v, err %v; want encrypted auth key to decrypt", hasKeys, err)
	}

	replica, err := store.Open(ctx, dsn, pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open second replica store with shared encryption identity: %v", err)
	}
	t.Cleanup(func() {
		if err := replica.Close(); err != nil {
			t.Errorf("close second replica store: %v", err)
		}
	})
	replicaValidator, ok := any(replica).(interface {
		ValidateAuthKeyEncryption(context.Context) (bool, error)
	})
	if !ok {
		t.Fatal("Store does not expose auth-key encryption readiness validation")
	}
	hasKeys, err = replicaValidator.ValidateAuthKeyEncryption(ctx)
	if err != nil || !hasKeys {
		t.Fatalf("second replica validation = hasKeys %v, err %v; want shared stored auth key to decrypt", hasKeys, err)
	}

	wrongKey := bytes.Repeat([]byte{0xa5}, 32)
	wrong, err := store.Open(ctx, dsn, wrongKey, store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store with mismatched encryption key: %v", err)
	}
	t.Cleanup(func() {
		if err := wrong.Close(); err != nil {
			t.Errorf("close mismatched-key store: %v", err)
		}
	})
	wrongValidator, ok := any(wrong).(interface {
		ValidateAuthKeyEncryption(context.Context) (bool, error)
	})
	if !ok {
		t.Fatal("Store does not expose auth-key encryption readiness validation")
	}
	hasKeys, err = wrongValidator.ValidateAuthKeyEncryption(ctx)
	if err == nil || !hasKeys {
		t.Fatalf("mismatched-key validation = hasKeys %v, err %v; want a decryption failure", hasKeys, err)
	}
}

func TestSaveAuthKeyIsIdempotentUpsert(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING auth-key queries or raw PostgreSQL pool SQL")
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	const id = int64(0x1002)

	if err := s.SaveAuthKey(ctx, id, []byte("first")); err != nil {
		t.Fatalf("first save: %v", err)
	}
	if err := s.SaveAuthKey(ctx, id, []byte("second")); err != nil {
		t.Fatalf("second save: %v", err)
	}
	got, ok, err := s.AuthKeyByID(ctx, id)
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(got.Value, []byte("second")) {
		t.Errorf("value not updated: got %q want %q", got.Value, "second")
	}
}

func TestBindAuthKeyUser(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING auth-key queries or raw PostgreSQL pool SQL")
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	const id = int64(0x1003)

	u, err := s.CreateUser(ctx, "+15551240003")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := s.SaveAuthKey(ctx, id, []byte("k")); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := s.BindAuthKeyUser(ctx, id, u.ID); err != nil {
		t.Fatalf("bind: %v", err)
	}
	got, ok, err := s.AuthKeyByID(ctx, id)
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if got.UserID != u.ID {
		t.Errorf("UserID: got %d want %d", got.UserID, u.ID)
	}
}

func TestBindAuthKeyUserMissingKeyFailsClosed(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING auth-key queries or raw PostgreSQL pool SQL")
	t.Parallel()
	s := open(t)
	ctx := context.Background()

	u, err := s.CreateUser(ctx, "+15551240099")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	// No SaveAuthKey: the key row does not exist, so the bind must not silently
	// succeed.
	err = s.BindAuthKeyUser(ctx, 0xdead, u.ID)
	if !errors.Is(err, store.ErrAuthKeyNotFound) {
		t.Fatalf("bind missing key: got %v, want ErrAuthKeyNotFound", err)
	}
}

func TestAuthKeysByUser(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING auth-key queries or raw PostgreSQL pool SQL")
	t.Parallel()
	s := open(t)
	ctx := context.Background()

	u, err := s.CreateUser(ctx, "+15551240004")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	ids := []int64{0x2001, 0x2002}
	for _, id := range ids {
		if err := s.SaveAuthKey(ctx, id, []byte("k")); err != nil {
			t.Fatalf("save %d: %v", id, err)
		}
		if err := s.BindAuthKeyUser(ctx, id, u.ID); err != nil {
			t.Fatalf("bind %d: %v", id, err)
		}
	}
	keys, err := s.AuthKeysByUser(ctx, u.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(keys) != len(ids) {
		t.Fatalf("got %d keys, want %d", len(keys), len(ids))
	}
	for _, k := range keys {
		if k.UserID != u.ID {
			t.Errorf("key %d bound to %d, want %d", k.ID, k.UserID, u.ID)
		}
	}
}

func TestDeleteAuthKey(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING auth-key queries or raw PostgreSQL pool SQL")
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	const id = int64(0x1004)

	if err := s.SaveAuthKey(ctx, id, []byte("k")); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := s.DeleteAuthKey(ctx, id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	_, ok, err := s.AuthKeyByID(ctx, id)
	if err != nil {
		t.Fatalf("get after delete: %v", err)
	}
	if ok {
		t.Error("key still present after delete")
	}
}

// --- Provisional state tests ---

func TestAuthKeyProvisionalUnbound(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING auth-key queries or raw PostgreSQL pool SQL")
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	const id = int64(0x4001)

	if err := s.SaveAuthKey(ctx, id, []byte("k")); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, ok, err := s.AuthKeyByID(ctx, id)
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if got.Provisional {
		t.Error("unbound key should not be provisional")
	}
}

func TestAuthKeyProvisionalPhoneMode(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING auth-key queries or raw PostgreSQL pool SQL")
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	const id = int64(0x4002)

	u, err := s.CreateUser(ctx, "+15551270001")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := s.SaveAuthKey(ctx, id, []byte("k")); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := s.BindAuthKeyUser(ctx, id, u.ID); err != nil {
		t.Fatalf("bind: %v", err)
	}
	got, ok, err := s.AuthKeyByID(ctx, id)
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if got.Provisional {
		t.Error("phone-mode key should not be provisional")
	}
}

func TestAuthKeyProvisionalUsernameModeNoVerifier(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING auth-key queries or raw PostgreSQL pool SQL")
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	const id = int64(0x4003)

	u, err := s.CreateUsernameUser(ctx, "alice1", "Alice", "Smith")
	if err != nil {
		t.Fatalf("create username user: %v", err)
	}
	if err := s.SaveAuthKey(ctx, id, []byte("k")); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := s.BindAuthKeyUser(ctx, id, u.ID); err != nil {
		t.Fatalf("bind: %v", err)
	}
	got, ok, err := s.AuthKeyByID(ctx, id)
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if !got.Provisional {
		t.Error("username-mode key with no verifier should be provisional")
	}
}

func TestAuthKeyProvisionalClearedAfterVerifier(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING auth-key queries or raw PostgreSQL pool SQL")
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	const id = int64(0x4004)

	u, err := s.CreateUsernameUser(ctx, "bob1", "Bob", "Jones")
	if err != nil {
		t.Fatalf("create username user: %v", err)
	}
	if err := s.SaveAuthKey(ctx, id, []byte("k")); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := s.BindAuthKeyUser(ctx, id, u.ID); err != nil {
		t.Fatalf("bind: %v", err)
	}
	// Before verifier: provisional.
	got, ok, err := s.AuthKeyByID(ctx, id)
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if !got.Provisional {
		t.Error("should be provisional before verifier")
	}

	// Store a verifier (simulates checkPassword completing SRP proof).
	if err := s.UpsertPassword(ctx, store.UserPassword{
		UserID:   u.ID,
		Salt1:    []byte("salt1"),
		Salt2:    []byte("salt2"),
		Verifier: []byte{0x01, 0x02},
	}); err != nil {
		t.Fatalf("upsert password: %v", err)
	}

	// After verifier: no longer provisional.
	got, ok, err = s.AuthKeyByID(ctx, id)
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if got.Provisional {
		t.Error("should not be provisional after verifier")
	}
}

func TestAuthKeyProvisionalPendingUser(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING auth-key queries or raw PostgreSQL pool SQL")
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	const id = int64(0x4005)

	u, err := s.CreateUsernameUser(ctx, "carol1", "Carol", "White")
	if err != nil {
		t.Fatalf("create username user: %v", err)
	}
	if err := s.SaveAuthKey(ctx, id, []byte("k")); err != nil {
		t.Fatalf("save: %v", err)
	}
	// Set pending (user_id cleared, pending_user_id set).
	if err := s.SetPendingUser(ctx, id, u.ID); err != nil {
		t.Fatalf("set pending: %v", err)
	}
	got, ok, err := s.AuthKeyByID(ctx, id)
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	// Pending key has user_id = NULL, so Provisional must be false
	// (unbound keys are not provisional).
	if got.Provisional {
		t.Error("pending key should not be provisional (user_id is NULL)")
	}
}

func TestAuthKeyEverBoundMarker(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING auth-key queries or raw PostgreSQL pool SQL")
	t.Parallel()
	ctx := context.Background()
	dsn := pgtest.DSN(t)
	s := openStore(t, dsn)
	owner := mustUser(t, s, "+15551234101")

	const freshID = int64(0x4010)
	if err := s.SaveAuthKey(ctx, freshID, []byte("fresh key")); err != nil {
		t.Fatalf("save fresh key: %v", err)
	}
	fresh, ok, err := s.AuthKeyByID(ctx, freshID)
	if err != nil || !ok {
		t.Fatalf("read fresh key: ok=%v err=%v", ok, err)
	}
	if !fresh.EverBoundAt.IsZero() {
		t.Fatalf("fresh key has ever-bound marker %s", fresh.EverBoundAt)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect for constraint check: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }() //nolint:errcheck // best-effort close
	if _, err := conn.Exec(ctx, `UPDATE auth_keys SET user_id = $1 WHERE id = $2`, owner.ID, freshID); err != nil {
		t.Fatalf("bind fresh key through the old server: %v", err)
	}
	fresh, ok, err = s.AuthKeyByID(ctx, freshID)
	if err != nil || !ok {
		t.Fatalf("read old-server bound key: ok=%v err=%v", ok, err)
	}
	if fresh.EverBoundAt.IsZero() {
		t.Fatal("database did not mark a key bound through the old server")
	}

	const boundID = int64(0x4011)
	if err := s.SaveAuthKey(ctx, boundID, []byte("bound key")); err != nil {
		t.Fatalf("save bound key: %v", err)
	}
	if err := s.BindAuthKeyUser(ctx, boundID, owner.ID); err != nil {
		t.Fatalf("bind key: %v", err)
	}
	bound, ok, err := s.AuthKeyByID(ctx, boundID)
	if err != nil || !ok {
		t.Fatalf("read bound key: ok=%v err=%v", ok, err)
	}
	marker := bound.EverBoundAt
	if marker.IsZero() {
		t.Fatal("bound key has no ever-bound marker")
	}
	boundKeys, err := s.AuthKeysByUser(ctx, owner.ID)
	if err != nil {
		t.Fatalf("list bound keys: %v", err)
	}
	if len(boundKeys) != 2 {
		t.Fatalf("listed %d keys after old-server and current-server binds, want 2", len(boundKeys))
	}
	markersByID := make(map[int64]time.Time, len(boundKeys))
	for _, key := range boundKeys {
		markersByID[key.ID] = key.EverBoundAt
	}
	if listedMarker := markersByID[freshID]; !listedMarker.Equal(fresh.EverBoundAt) {
		t.Fatalf("listed old-server key marker = %s, want %s", listedMarker, fresh.EverBoundAt)
	}
	if listedMarker := markersByID[boundID]; !listedMarker.Equal(marker) {
		t.Fatalf("listed current-server key marker = %s, want %s", listedMarker, marker)
	}
	if _, found, err := s.LogOutAuthKey(ctx, boundID); err != nil || !found {
		t.Fatalf("log out key: found=%v err=%v", found, err)
	}
	unbound, ok, err := s.AuthKeyByID(ctx, boundID)
	if err != nil || !ok {
		t.Fatalf("read logged-out key: ok=%v err=%v", ok, err)
	}
	if afterLogout := unbound.EverBoundAt; !afterLogout.Equal(marker) {
		t.Fatalf("logout changed ever-bound marker from %s to %s", marker, afterLogout)
	}

	const metadataID = int64(0x4012)
	if err := s.SaveAuthKey(ctx, metadataID, []byte("metadata key")); err != nil {
		t.Fatalf("save metadata key: %v", err)
	}
	if err := s.BindAuthKeyUserWithMetadata(ctx, metadataID, owner.ID, store.AuthorizationMetadata{}); err != nil {
		t.Fatalf("bind key with metadata: %v", err)
	}
	metadataKey, ok, err := s.AuthKeyByID(ctx, metadataID)
	if err != nil || !ok {
		t.Fatalf("read metadata key: ok=%v err=%v", ok, err)
	}
	if metadataKey.EverBoundAt.IsZero() {
		t.Fatal("metadata-bound key has no ever-bound marker")
	}

	const promotedID = int64(0x4013)
	if err := s.SaveAuthKey(ctx, promotedID, []byte("promoted key")); err != nil {
		t.Fatalf("save promoted key: %v", err)
	}
	startedAt, _, err := s.StagePendingUser(ctx, promotedID, owner.ID, time.Minute)
	if err != nil {
		t.Fatalf("stage pending user: %v", err)
	}
	if err := s.PromotePendingUser(ctx, promotedID, owner.ID, startedAt, time.Minute); err != nil {
		t.Fatalf("promote pending user: %v", err)
	}
	promoted, ok, err := s.AuthKeyByID(ctx, promotedID)
	if err != nil || !ok {
		t.Fatalf("read promoted key: ok=%v err=%v", ok, err)
	}
	if promoted.EverBoundAt.IsZero() {
		t.Fatal("promoted key has no ever-bound marker")
	}
}
