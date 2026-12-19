package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
)

func TestTouchAccountActivityBumpsStaleValueAndThrottles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dsn := pgtest.DSN(t)
	s, err := Open(ctx, dsn, pgtest.EncKey(), WithoutBlobStore())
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
	assertAccountActivityBump(t, ctx, s, user.ID, strings.HasPrefix(dsn, "sqlite:"))
}

func TestTouchAccountActivitySQLiteBumpsStaleValueAndThrottles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	key := make([]byte, 32)
	key[0] = 42
	path := filepath.Join(t.TempDir(), "account-activity.db")
	s, err := Open(ctx, "sqlite:"+path, key, WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	user, err := s.CreateUser(ctx, "+15551234571")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	assertAccountActivityBump(t, ctx, s, user.ID, true)
}

func TestTouchAccountActivityMissingAccountReturnsError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	key := make([]byte, 32)
	key[0] = 42
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "missing-account-activity.db"), key, WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	if _, err := s.TouchAccountActivity(ctx, 73); err == nil || !strings.Contains(err.Error(), "account activity for user 73") {
		t.Fatalf("touch missing account activity error = %v, want contextual error", err)
	}
}

func assertAccountActivityBump(t *testing.T, ctx context.Context, s *Store, userID int64, sqlite bool) {
	t.Helper()
	createdAt, initialActivity, _, err := accountActivityValues(ctx, s, userID, sqlite)
	if err != nil {
		t.Fatalf("read initial account timestamps: %v", err)
	}
	if initialActivity != createdAt {
		t.Fatalf("initial last activity = %d, want account creation time %d", initialActivity, createdAt)
	}

	staleSQL := `UPDATE users SET last_activity_at = now() - interval '2 hours' WHERE id = $1`
	if sqlite {
		staleSQL = `UPDATE users SET last_activity_at = sqlite_now_unix_micros() - 7200000000 WHERE id = $1`
	}
	if _, err := s.rawDB().Exec(ctx, staleSQL, userID); err != nil {
		t.Fatalf("make account activity stale: %v", err)
	}
	_, staleActivity, _, err := accountActivityValues(ctx, s, userID, sqlite)
	if err != nil {
		t.Fatalf("read stale account activity: %v", err)
	}

	staleCheckAt, err := s.TouchAccountActivity(ctx, userID)
	if err != nil {
		t.Fatalf("touch stale account activity: %v", err)
	}
	if remaining := time.Until(staleCheckAt); remaining < 59*time.Minute || remaining > time.Hour {
		t.Fatalf("next stale activity check in %s, want about one hour", remaining)
	}
	_, bumpedActivity, databaseNow, err := accountActivityValues(ctx, s, userID, sqlite)
	if err != nil {
		t.Fatalf("read bumped account activity: %v", err)
	}
	if bumpedActivity == staleActivity {
		t.Fatal("stale account activity did not move")
	}
	if delta := databaseNow - bumpedActivity; delta < 0 || delta > int64(time.Second/time.Microsecond) {
		t.Fatalf("bumped account activity is %d microseconds from database time, want within one second", delta)
	}

	recentCheckAt, err := s.TouchAccountActivity(ctx, userID)
	if err != nil {
		t.Fatalf("touch recent account activity: %v", err)
	}
	if remaining := time.Until(recentCheckAt); remaining < 59*time.Minute || remaining > time.Hour {
		t.Fatalf("next recent activity check in %s, want nearly one hour", remaining)
	}
	_, unchangedActivity, _, err := accountActivityValues(ctx, s, userID, sqlite)
	if err != nil {
		t.Fatalf("read recent account activity: %v", err)
	}
	if unchangedActivity != bumpedActivity {
		t.Fatalf("recent account activity changed from %d to %d within the hour", bumpedActivity, unchangedActivity)
	}
}

func accountActivityValues(ctx context.Context, s *Store, userID int64, sqlite bool) (createdAt, activity, databaseNow int64, err error) {
	query := `
SELECT (extract(epoch FROM created_at) * 1000000)::bigint,
       (extract(epoch FROM last_activity_at) * 1000000)::bigint,
       (extract(epoch FROM now()) * 1000000)::bigint
FROM users
WHERE id = $1`
	if sqlite {
		query = `
SELECT created_at, last_activity_at, sqlite_now_unix_micros()
FROM users
WHERE id = $1`
	}
	err = s.rawDB().QueryRow(ctx, query, userID).Scan(&createdAt, &activity, &databaseNow)
	return createdAt, activity, databaseNow, err
}
