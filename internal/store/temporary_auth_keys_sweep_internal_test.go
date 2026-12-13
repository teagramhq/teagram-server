package store

import (
	"bytes"
	"context"
	"testing"

	"github.com/teagramhq/teagram-server/internal/pgtest"
)

func expireTemporaryAuthKeyForSweep(t *testing.T, ctx context.Context, s *Store, id int64) {
	t.Helper()
	query := `UPDATE temporary_auth_keys SET expires_at = clock_timestamp() - interval '1 second' WHERE id = $1`
	if s.isSQLite() {
		query = `UPDATE temporary_auth_keys SET expires_at = 0 WHERE id = $1`
	}
	if _, err := s.rawDB().Exec(ctx, query, id); err != nil {
		t.Fatalf("expire temporary key %d: %v", id, err)
	}
}

func countTemporaryAuthKeysForSweep(t *testing.T, ctx context.Context, s *Store, id int64) int {
	t.Helper()
	var count int
	if err := s.rawDB().QueryRow(ctx, `SELECT count(*) FROM temporary_auth_keys WHERE id = $1`, id).Scan(&count); err != nil {
		t.Fatalf("count temporary key %d: %v", id, err)
	}
	return count
}

func TestSweepExpiredTemporaryAuthKeysDeletesOnlyExpiredTemporaryRows(t *testing.T) {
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

	user, err := s.CreateUser(ctx, "+15551234570")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	const permanentID int64 = 0x1a2b3c4d5e6f701
	const expiredID int64 = 0x2b3c4d5e6f70812
	const expiredBoundID int64 = 0x3c4d5e6f7081923
	const unexpiredID int64 = 0x4d5e6f708192a34
	const unexpiredBoundID int64 = 0x5e6f708192a3b45
	value := bytes.Repeat([]byte{0xa5}, 256)
	if err := s.SaveAuthKey(ctx, permanentID, bytes.Repeat([]byte{0x5a}, 256)); err != nil {
		t.Fatalf("save permanent key: %v", err)
	}
	if err := s.BindAuthKeyUser(ctx, permanentID, user.ID); err != nil {
		t.Fatalf("bind permanent key: %v", err)
	}
	for _, id := range []int64{expiredID, expiredBoundID, unexpiredID, unexpiredBoundID} {
		if err := s.SaveTemporaryAuthKey(ctx, id, value, 3600); err != nil {
			t.Fatalf("save temporary key %d: %v", id, err)
		}
	}
	for _, id := range []int64{expiredBoundID, unexpiredBoundID} {
		if _, err := s.rawDB().Exec(ctx,
			`UPDATE temporary_auth_keys SET permanent_auth_key_id = $1 WHERE id = $2`, permanentID, id,
		); err != nil {
			t.Fatalf("link temporary key %d: %v", id, err)
		}
	}
	expireTemporaryAuthKeyForSweep(t, ctx, s, expiredID)
	expireTemporaryAuthKeyForSweep(t, ctx, s, expiredBoundID)

	deleted, err := s.SweepExpiredTemporaryAuthKeys(ctx, 100)
	if err != nil {
		t.Fatalf("sweep expired temporary auth keys: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("deleted = %d, want 2", deleted)
	}
	for _, id := range []int64{expiredID, expiredBoundID} {
		if n := countTemporaryAuthKeysForSweep(t, ctx, s, id); n != 0 {
			t.Fatalf("expired temporary key %d rows = %d, want 0", id, n)
		}
	}
	for _, id := range []int64{unexpiredID, unexpiredBoundID} {
		if n := countTemporaryAuthKeysForSweep(t, ctx, s, id); n != 1 {
			t.Fatalf("unexpired temporary key %d rows = %d, want 1", id, n)
		}
	}
	var permanentRows int
	if err := s.rawDB().QueryRow(ctx, `SELECT count(*) FROM auth_keys WHERE id = $1`, permanentID).Scan(&permanentRows); err != nil {
		t.Fatalf("count permanent key: %v", err)
	}
	if permanentRows != 1 {
		t.Fatalf("permanent key rows = %d, want 1", permanentRows)
	}
}

func TestSweepExpiredTemporaryAuthKeysClearsEveryBatchInOnePass(t *testing.T) {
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

	const batch = 2
	ids := []int64{0x6f708192a3b4c56, 0x708192a3b4c5d67, 0x8192a3b4c5d6e78, 0x92a3b4c5d6e7f89, 0xa3b4c5d6e7f809a}
	value := bytes.Repeat([]byte{0xa5}, 256)
	for _, id := range ids {
		if err := s.SaveTemporaryAuthKey(ctx, id, value, 1); err != nil {
			t.Fatalf("save temporary key %d: %v", id, err)
		}
		expireTemporaryAuthKeyForSweep(t, ctx, s, id)
	}

	one, err := s.q.SweepExpiredTemporaryAuthKeyBatch(ctx, batch)
	if err != nil {
		t.Fatalf("sweep one batch: %v", err)
	}
	if one != batch {
		t.Fatalf("one statement deleted %d, want %d", one, batch)
	}
	remaining := 0
	for _, id := range ids {
		remaining += countTemporaryAuthKeysForSweep(t, ctx, s, id)
	}
	if want := len(ids) - batch; remaining != want {
		t.Fatalf("rows after one batch = %d, want %d", remaining, want)
	}

	deleted, err := s.SweepExpiredTemporaryAuthKeys(ctx, batch)
	if err != nil {
		t.Fatalf("sweep expired temporary auth keys: %v", err)
	}
	if deleted != len(ids)-batch {
		t.Fatalf("deleted = %d, want %d across batches of %d", deleted, len(ids)-batch, batch)
	}
	for _, id := range ids {
		if n := countTemporaryAuthKeysForSweep(t, ctx, s, id); n != 0 {
			t.Fatalf("temporary key %d rows = %d, want 0", id, n)
		}
	}
	deleted, err = s.SweepExpiredTemporaryAuthKeys(ctx, batch)
	if err != nil || deleted != 0 {
		t.Fatalf("second sweep deleted=%d err=%v, want 0 and nil", deleted, err)
	}
}

func TestSweepExpiredTemporaryAuthKeysRejectsInvalidBatchAndClosedStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, err := s.SweepExpiredTemporaryAuthKeys(ctx, 0); err == nil {
		t.Fatal("sweep with batch 0 succeeded, want error")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if _, err := s.SweepExpiredTemporaryAuthKeys(ctx, 10); err == nil {
		t.Fatal("sweep on closed store succeeded, want error")
	}
}
