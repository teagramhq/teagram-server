package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

func openAccountActivityStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.Context(), pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return s
}

func TestTouchAccountActivityBumpsStaleValueAndThrottles(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openAccountActivityStore(t)
	user, err := s.CreateUser(ctx, "+15551234570")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	createdAt, initialActivity, _, err := accountActivityValues(ctx, s, user.ID)
	if err != nil {
		t.Fatalf("read initial account timestamps: %v", err)
	}
	if initialActivity != createdAt {
		t.Fatalf("initial last activity = %d, want account creation time %d", initialActivity, createdAt)
	}

	makeActivityStale(t, ctx, s, user.ID)
	_, staleActivity, _, err := accountActivityValues(ctx, s, user.ID)
	if err != nil {
		t.Fatalf("read stale account activity: %v", err)
	}

	staleCheckAt, err := s.TouchAccountActivity(ctx, user.ID)
	if err != nil {
		t.Fatalf("touch stale account activity: %v", err)
	}
	if remaining := time.Until(staleCheckAt); remaining < 59*time.Minute || remaining > time.Hour {
		t.Fatalf("next stale activity check in %s, want about one hour", remaining)
	}
	_, bumpedActivity, databaseNow, err := accountActivityValues(ctx, s, user.ID)
	if err != nil {
		t.Fatalf("read bumped account activity: %v", err)
	}
	if bumpedActivity == staleActivity {
		t.Fatal("stale account activity did not move")
	}
	if delta := databaseNow - bumpedActivity; delta < 0 || delta > int64(time.Second/time.Microsecond) {
		t.Fatalf("bumped account activity is %d microseconds from database time, want within one second", delta)
	}

	recentCheckAt, err := s.TouchAccountActivity(ctx, user.ID)
	if err != nil {
		t.Fatalf("touch recent account activity: %v", err)
	}
	if remaining := time.Until(recentCheckAt); remaining < 59*time.Minute || remaining > time.Hour {
		t.Fatalf("next recent activity check in %s, want nearly one hour", remaining)
	}
	_, unchangedActivity, _, err := accountActivityValues(ctx, s, user.ID)
	if err != nil {
		t.Fatalf("read recent account activity: %v", err)
	}
	if unchangedActivity != bumpedActivity {
		t.Fatalf("recent account activity changed from %d to %d within the hour", bumpedActivity, unchangedActivity)
	}
}

type delayedActivityClock struct {
	Querier

	winner Tx
}

func (q *delayedActivityClock) AccountActivityClock(ctx context.Context, userID int64) (db.AccountActivityClockRow, error) {
	row, err := q.Querier.AccountActivityClock(ctx, userID)
	if err != nil {
		return row, err
	}
	if q.winner != nil {
		// Commit the other writer between the stale read and the conditional update.
		if err := q.winner.Commit(ctx); err != nil {
			return row, err
		}
		q.winner = nil
	} else {
		// Delay delivery only after the database sampled the clock on the reread.
		time.Sleep(400 * time.Millisecond)
	}
	return row, nil
}

func TestTouchAccountActivityConcurrentBumpRecomputesDeadline(t *testing.T) {
	t.Parallel()
	s := openAccountActivityStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	user, err := s.CreateUser(ctx, "+15551234572")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	makeActivityStale(t, ctx, s, user.ID)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin first account activity update: %v", err)
	}
	clock := &delayedActivityClock{Querier: s.q, winner: tx}
	defer func() {
		if clock.winner != nil {
			if err := tx.Rollback(context.Background()); err != nil {
				t.Errorf("roll back first account activity update: %v", err)
			}
		}
	}()
	update := `UPDATE users SET last_activity_at = now() - INTERVAL '1 minute' WHERE id = $1
		RETURNING (extract(EPOCH FROM last_activity_at) * 1000000)::bigint`
	if s.isSQLite() {
		update = `UPDATE users SET last_activity_at = sqlite_now_unix_micros() - 60000000 WHERE id = $1
			RETURNING last_activity_at`
	}
	var winningActivity int64
	if err := tx.QueryRow(ctx, update, user.ID).Scan(&winningActivity); err != nil {
		t.Fatalf("hold fresh account activity update: %v", err)
	}

	s.q = clock
	defer func() { s.q = clock.Querier }()
	checkAt, err := s.TouchAccountActivity(ctx, user.ID)
	if err != nil {
		t.Fatalf("second account activity touch: %v", err)
	}

	_, activityAt, databaseNow, err := accountActivityValues(ctx, s, user.ID)
	if err != nil {
		t.Fatalf("read account activity after concurrent update: %v", err)
	}
	if activityAt != winningActivity {
		t.Fatalf("concurrent touch changed activity from %d to %d within the hour", winningActivity, activityAt)
	}
	age := time.Duration(databaseNow-activityAt) * time.Microsecond
	expectedCheckAt := time.Now().Add(time.Hour - age)
	if checkAt.After(expectedCheckAt.Add(100 * time.Millisecond)) {
		t.Fatalf("next account activity check = %s, later than stored activity deadline %s", checkAt, expectedCheckAt)
	}
}

func TestTouchAccountActivityMissingAccountReturnsError(t *testing.T) {
	t.Parallel()
	s := openAccountActivityStore(t)
	if _, err := s.TouchAccountActivity(t.Context(), 73); err == nil || !strings.Contains(err.Error(), "account activity for user 73") {
		t.Fatalf("touch missing account activity error = %v, want contextual error", err)
	}
}

func accountActivityValues(ctx context.Context, s *Store, userID int64) (createdAt, activity, databaseNow int64, err error) {
	query := `
SELECT (extract(epoch FROM created_at) * 1000000)::bigint,
       (extract(epoch FROM last_activity_at) * 1000000)::bigint,
       (extract(epoch FROM now()) * 1000000)::bigint
FROM users
WHERE id = $1`
	if s.isSQLite() {
		query = `
SELECT created_at, last_activity_at, sqlite_now_unix_micros()
FROM users
WHERE id = $1`
	}
	err = s.rawDB().QueryRow(ctx, query, userID).Scan(&createdAt, &activity, &databaseNow)
	return createdAt, activity, databaseNow, err
}

func makeActivityStale(t *testing.T, ctx context.Context, s *Store, userID int64) {
	t.Helper()
	staleSQL := `UPDATE users SET last_activity_at = now() - interval '2 hours' WHERE id = $1`
	if s.isSQLite() {
		staleSQL = `UPDATE users SET last_activity_at = sqlite_now_unix_micros() - 7200000000 WHERE id = $1`
	}
	if _, err := s.rawDB().Exec(ctx, staleSQL, userID); err != nil {
		t.Fatalf("make account activity stale: %v", err)
	}
}
