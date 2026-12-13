package store

import (
	"bytes"
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
)

func TestBindTemporaryAuthKeyIsOneConditionalWrite(t *testing.T) {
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
	const permanentID int64 = 0x0a0b0c0d0e0f1011
	const temporaryID int64 = 0x0b0c0d0e0f101112
	const otherTemporaryID int64 = 0x0c0d0e0f10111213
	const shortLivedID int64 = 0x0d0e0f1011121314
	const unknownID int64 = 0x0e0f101112131415
	permanentValue := bytes.Repeat([]byte{0x3c}, 256)
	temporaryValue := bytes.Repeat([]byte{0xc3}, 256)
	if err := s.SaveAuthKey(ctx, permanentID, permanentValue); err != nil {
		t.Fatalf("save permanent key: %v", err)
	}
	if err := s.BindAuthKeyUser(ctx, permanentID, user.ID); err != nil {
		t.Fatalf("bind permanent key: %v", err)
	}
	for _, id := range []int64{temporaryID, otherTemporaryID} {
		if err := s.SaveTemporaryAuthKey(ctx, id, temporaryValue, 3600); err != nil {
			t.Fatalf("save temporary key %d: %v", id, err)
		}
	}

	value, ok, err := s.PermanentAuthKey(ctx, permanentID)
	if err != nil || !ok {
		t.Fatalf("permanent auth key: ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(value, permanentValue) {
		t.Fatal("permanent auth key material changed")
	}
	if _, ok, err := s.PermanentAuthKey(ctx, temporaryID); err != nil || ok {
		t.Fatalf("permanent lookup of a temporary key: ok=%v err=%v, want miss", ok, err)
	}
	if exists, _, err := s.TemporaryAuthKeyBound(ctx, unknownID); err != nil || exists {
		t.Fatalf("link of an unknown key: exists=%v err=%v, want absent", exists, err)
	}

	now := time.Now()
	later := now.Add(2 * time.Hour).Unix()
	soon := now.Add(2 * time.Second).Unix()

	if bound, err := s.BindTemporaryAuthKey(ctx, temporaryID, permanentID, later); err != nil || !bound {
		t.Fatalf("bind with later expiry: bound=%v err=%v", bound, err)
	}
	resolved, ok, err := s.FrameAuthKeyByID(ctx, temporaryID, time.Minute)
	if err != nil || !ok {
		t.Fatalf("resolve bound temporary key: ok=%v err=%v", ok, err)
	}
	if resolved.AuthorizationID != permanentID || resolved.UserID != user.ID || !resolved.Temporary {
		t.Fatalf("bound temporary identity = %+v, want permanent %d for user %d", resolved, permanentID, user.ID)
	}
	if bound, err := s.BindTemporaryAuthKey(ctx, temporaryID, permanentID, soon); err != nil || bound {
		t.Fatalf("second bind of a bound key: bound=%v err=%v, want no write", bound, err)
	}
	if exists, bound, err := s.TemporaryAuthKeyBound(ctx, temporaryID); err != nil || !exists || !bound {
		t.Fatalf("link after bind: exists=%v bound=%v err=%v", exists, bound, err)
	}

	// A one-second lifetime lets the test observe the expiry cap with a bind
	// that asks for a much later expiry. It is saved right before its bind so a
	// slow run cannot let the lifetime lapse first.
	if err := s.SaveTemporaryAuthKey(ctx, shortLivedID, temporaryValue, 1); err != nil {
		t.Fatalf("save short-lived temporary key: %v", err)
	}
	if bound, err := s.BindTemporaryAuthKey(ctx, shortLivedID, permanentID, later); err != nil || !bound {
		t.Fatalf("bind of a one-second key with a later expiry: bound=%v err=%v", bound, err)
	}
	// Read back before the one-second lifetime can lapse: the bind must not
	// extend it to the requested expiry.
	assertTemporaryRemainingAtMost(ctx, t, s, shortLivedID, 3*time.Second)
	if bound, err := s.BindTemporaryAuthKey(ctx, otherTemporaryID, permanentID, soon); err != nil || !bound {
		t.Fatalf("bind with an earlier expiry: bound=%v err=%v", bound, err)
	}
	assertTemporaryRemainingAtMost(ctx, t, s, otherTemporaryID, 4*time.Second)

	if bound, err := s.BindTemporaryAuthKey(ctx, otherTemporaryID+1, permanentID, later); err != nil || bound {
		t.Fatalf("bind of an unknown key: bound=%v err=%v, want no write", bound, err)
	}
}

// TestBindTemporaryAuthKeyRefusesExpiredRequestOrRow checks the two expiry
// refusals on both databases. Each refused bind targets a live, unbound row, so
// only the requested expiry or the row's own expiry can make it fail.
func TestBindTemporaryAuthKeyRefusesExpiredRequestOrRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("postgres", func(t *testing.T) {
		pgtest.SkipSQLite(t, "uses PostgreSQL clock timestamps and raw PostgreSQL store queries")
		t.Parallel()
		s, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore())
		if err != nil {
			t.Fatalf("open Postgres store: %v", err)
		}
		t.Cleanup(func() {
			if err := s.Close(); err != nil {
				t.Errorf("close Postgres store: %v", err)
			}
		})
		assertExpiredBindsRefused(ctx, t, s, func(id int64) {
			if _, err := s.rawDB().Exec(ctx,
				`UPDATE temporary_auth_keys SET expires_at = clock_timestamp() - interval '1 second' WHERE id = $1`, id,
			); err != nil {
				t.Fatalf("expire Postgres temporary key: %v", err)
			}
		})
	})

	t.Run("sqlite", func(t *testing.T) {
		t.Parallel()
		s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "bind-expiry.db"), pgtest.EncKey(), WithoutBlobStore())
		if err != nil {
			t.Fatalf("open SQLite store: %v", err)
		}
		t.Cleanup(func() {
			if err := s.Close(); err != nil {
				t.Errorf("close SQLite store: %v", err)
			}
		})
		sqliteStore, ok := s.pool.(*sqlitePool)
		if !ok {
			t.Fatal("opened SQLite store has an unexpected pool type")
		}
		assertExpiredBindsRefused(ctx, t, s, func(id int64) {
			if _, err := sqliteStore.db.ExecContext(ctx,
				`UPDATE temporary_auth_keys SET expires_at = 0 WHERE id = ?1`, id,
			); err != nil {
				t.Fatalf("expire SQLite temporary key: %v", err)
			}
		})
	})
}

func assertExpiredBindsRefused(ctx context.Context, t *testing.T, s *Store, expireRow func(id int64)) {
	t.Helper()
	const permanentID int64 = 0x4a4b4c4d4e4f5051
	const pastRequestID int64 = 0x5a5b5c5d5e5f6061
	const expiredRowID int64 = 0x6a6b6c6d6e6f7071
	value := bytes.Repeat([]byte{0x7e}, 256)
	if err := s.SaveAuthKey(ctx, permanentID, value); err != nil {
		t.Fatalf("save permanent key: %v", err)
	}
	for _, id := range []int64{pastRequestID, expiredRowID} {
		if err := s.SaveTemporaryAuthKey(ctx, id, value, 3600); err != nil {
			t.Fatalf("save temporary key %d: %v", id, err)
		}
	}

	past := time.Now().Add(-time.Minute).Unix()
	if bound, err := s.BindTemporaryAuthKey(ctx, pastRequestID, permanentID, past); err != nil || bound {
		t.Fatalf("bind of a live key with expires_at in the past: bound=%v err=%v, want no write", bound, err)
	}
	expireRow(expiredRowID)
	future := time.Now().Add(2 * time.Hour).Unix()
	if bound, err := s.BindTemporaryAuthKey(ctx, expiredRowID, permanentID, future); err != nil || bound {
		t.Fatalf("bind of an expired key with a future expires_at: bound=%v err=%v, want no write", bound, err)
	}
	for _, id := range []int64{pastRequestID, expiredRowID} {
		exists, bound, err := s.TemporaryAuthKeyBound(ctx, id)
		if err != nil || !exists || bound {
			t.Fatalf("link of key %d: exists=%v bound=%v err=%v, want an unbound row", id, exists, bound, err)
		}
	}
}

// assertTemporaryRemainingAtMost resolves a bound temporary key through
// FrameAuthKeyByID, which both dialects answer, and fails if the key keeps
// answering for longer than limit. A bind that extends a key past its stored
// expiry shows up here as a remaining lifetime near the requested one.
func assertTemporaryRemainingAtMost(ctx context.Context, t *testing.T, s *Store, id int64, limit time.Duration) {
	t.Helper()
	resolved, ok, err := s.FrameAuthKeyByID(ctx, id, time.Minute)
	if err != nil || !ok {
		t.Fatalf("resolve bound temporary key %d: ok=%v err=%v", id, ok, err)
	}
	if resolved.TemporaryRemaining > limit {
		t.Fatalf("bound temporary key %d remains %v, want at most %v: the bind extended its stored expiry", id, resolved.TemporaryRemaining, limit)
	}
}

// Two binds of one unbound temporary key race to take it. The conditional
// write must let exactly one of them through, and the stored link must name
// that winner's permanent key.
func TestBindTemporaryAuthKeyConcurrentBindsOneWinner(t *testing.T) {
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

	const temporaryID int64 = 0x1a1b1c1d1e1f2021
	const firstPermanentID int64 = 0x2a2b2c2d2e2f3031
	const secondPermanentID int64 = 0x3a3b3c3d3e3f4041
	value := bytes.Repeat([]byte{0x5c}, 256)
	for _, id := range []int64{firstPermanentID, secondPermanentID} {
		if err := s.SaveAuthKey(ctx, id, value); err != nil {
			t.Fatalf("save permanent key %d: %v", id, err)
		}
	}
	if err := s.SaveTemporaryAuthKey(ctx, temporaryID, value, 3600); err != nil {
		t.Fatalf("save temporary key: %v", err)
	}

	later := time.Now().Add(2 * time.Hour).Unix()
	permanents := [2]int64{firstPermanentID, secondPermanentID}
	var (
		start = make(chan struct{})
		done  sync.WaitGroup
		bound [2]bool
		errs  [2]error
	)
	for i := range permanents {
		done.Go(func() {
			<-start
			bound[i], errs[i] = s.BindTemporaryAuthKey(ctx, temporaryID, permanents[i], later)
		})
	}
	close(start)
	done.Wait()

	winner := int64(0)
	wins := 0
	for i := range permanents {
		if errs[i] != nil {
			t.Fatalf("concurrent bind with permanent %d: %v", permanents[i], errs[i])
		}
		if bound[i] {
			wins++
			winner = permanents[i]
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent binds of one temporary key: %d writes succeeded, want exactly 1", wins)
	}
	resolved, ok, err := s.FrameAuthKeyByID(ctx, temporaryID, time.Minute)
	if err != nil || !ok {
		t.Fatalf("resolve bound temporary key: ok=%v err=%v", ok, err)
	}
	if resolved.AuthorizationID != winner {
		t.Fatalf("bound permanent key = %d, want the winning bind's %d", resolved.AuthorizationID, winner)
	}
}
