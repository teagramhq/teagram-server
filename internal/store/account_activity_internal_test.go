package store

import (
	"context"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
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

type delayedActivityClock struct {
	Querier

	winningActivity int64
}

func (q delayedActivityClock) AccountActivityClock(ctx context.Context, userID int64) (db.AccountActivityClockRow, error) {
	row, err := q.Querier.AccountActivityClock(ctx, userID)
	if err == nil && row.LastActivityAt == q.winningActivity {
		// Delay delivery only after PostgreSQL sampled the clock on the reread.
		time.Sleep(400 * time.Millisecond)
	}
	return row, err
}

func TestTouchAccountActivityConcurrentBumpRecomputesDeadline(t *testing.T) {
	pgtest.SkipSQLite(t, "coordinates concurrent PostgreSQL row updates")
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dsn := pgtest.DSN(t)
	const applicationName = "account_activity_race"
	dsnB := accountActivityDSNWithApplicationName(t, dsn, applicationName)
	key := pgtest.EncKey()
	storeA, err := Open(ctx, dsn, key, WithoutBlobStore())
	if err != nil {
		t.Fatalf("open first store: %v", err)
	}
	t.Cleanup(func() {
		if err := storeA.Close(); err != nil {
			t.Errorf("close first store: %v", err)
		}
	})
	storeB, err := Open(ctx, dsnB, key, WithoutBlobStore())
	if err != nil {
		t.Fatalf("open second store: %v", err)
	}
	t.Cleanup(func() {
		if err := storeB.Close(); err != nil {
			t.Errorf("close second store: %v", err)
		}
	})

	user, err := storeA.CreateUser(ctx, "+15551234572")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if _, err := storeA.rawDB().Exec(ctx,
		`UPDATE users SET last_activity_at = now() - INTERVAL '2 hours' WHERE id = $1`, user.ID,
	); err != nil {
		t.Fatalf("make account activity stale: %v", err)
	}

	conn, err := storeA.pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire first connection: %v", err)
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin first account activity update: %v", err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		if err := tx.Rollback(context.Background()); err != nil {
			t.Errorf("roll back first account activity update: %v", err)
		}
	}()
	var winningActivity int64
	if err := tx.QueryRow(ctx, `
		UPDATE users SET last_activity_at = now() - INTERVAL '1 minute' WHERE id = $1
		RETURNING (extract(EPOCH FROM last_activity_at) * 1000000)::bigint`, user.ID).Scan(&winningActivity); err != nil {
		t.Fatalf("hold fresh account activity update: %v", err)
	}

	storeB.q = delayedActivityClock{Querier: storeB.q, winningActivity: winningActivity}
	type touchResult struct {
		checkAt time.Time
		err     error
	}
	result := make(chan touchResult, 1)
	go func() {
		checkAt, err := storeB.TouchAccountActivity(ctx, user.ID)
		result <- touchResult{checkAt: checkAt, err: err}
	}()

	lockDeadline := time.Now().Add(5 * time.Second)
	for {
		var waiting bool
		// Read outside the locking transaction so each poll sees fresh activity.
		if err := storeA.rawDB().QueryRow(ctx, `
			SELECT EXISTS (
				SELECT FROM pg_stat_activity
				WHERE datname = current_database()
				  AND application_name = $1
				  AND wait_event_type = 'Lock'
				  AND query LIKE '%last_activity_at%'
			)`, applicationName).Scan(&waiting); err != nil {
			t.Fatalf("read account activity update wait state: %v", err)
		}
		if waiting {
			break
		}
		select {
		case touch := <-result:
			t.Fatalf("second account activity touch returned before waiting for the row lock: %v", touch.err)
		default:
		}
		if time.Now().After(lockDeadline) {
			t.Fatal("second account activity touch never waited for the row lock")
		}
		time.Sleep(5 * time.Millisecond)
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit first account activity update: %v", err)
	}
	committed = true
	touch := <-result
	if touch.err != nil {
		t.Fatalf("second account activity touch: %v", touch.err)
	}

	_, activityAt, databaseNow, err := accountActivityValues(ctx, storeB, user.ID, false)
	if err != nil {
		t.Fatalf("read account activity after concurrent update: %v", err)
	}
	if activityAt != winningActivity {
		t.Fatalf("concurrent touch changed activity from %d to %d within the hour", winningActivity, activityAt)
	}
	age := time.Duration(databaseNow-activityAt) * time.Microsecond
	expectedCheckAt := time.Now().Add(time.Hour - age)
	if touch.checkAt.After(expectedCheckAt.Add(100 * time.Millisecond)) {
		t.Fatalf("next account activity check = %s, later than stored activity deadline %s", touch.checkAt, expectedCheckAt)
	}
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

func accountActivityDSNWithApplicationName(t *testing.T, dsn, applicationName string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse account activity DSN: %v", err)
	}
	query := u.Query()
	query.Set("application_name", applicationName)
	u.RawQuery = query.Encode()
	return u.String()
}
