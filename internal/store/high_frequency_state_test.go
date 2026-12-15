//nolint:testpackage // Tests SQLite's private state actor and writer queue directly.
package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

func TestSQLiteHighFrequencyStateAvoidsPerEventWritesAndSurvivesClose(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "high-frequency-state.db")
	s, err := Open(ctx, "sqlite:"+path, pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			if err := s.Close(); err != nil {
				t.Errorf("close SQLite store: %v", err)
			}
		}
	})

	const clients = 50
	users := make([]User, clients)
	ids := make([]int64, clients)
	for i := range users {
		users[i], err = s.CreateUser(ctx, "+1555127"+formatTestUserNumber(i))
		if err != nil {
			t.Fatalf("create user %d: %v", i, err)
		}
		ids[i] = users[i].ID
	}

	var queuedWrites atomic.Int64
	eventCtx := sqlite.WithWriteQueueObserver(ctx, func() { queuedWrites.Add(1) })
	for _, user := range users {
		if err := s.SetUserStatus(eventCtx, user.ID, true); err != nil {
			t.Fatalf("set user %d online: %v", user.ID, err)
		}
	}
	limit := RateLimitConfig{Limit: 20, Window: time.Minute}
	for range limit.Limit {
		if result, err := s.CheckRateLimitCost(eventCtx, users[0].ID, "messages_set_typing", limit, 1); err != nil || result != nil {
			t.Fatalf("charge typing counter: result=%+v err=%v", result, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got := queuedWrites.Load(); got != 0 {
		t.Fatalf("high-frequency events queued %d writer transactions, want 0 before flush", got)
	}

	readUsers, err := s.UsersByID(ctx, ids)
	if err != nil {
		t.Fatalf("read users before flush: %v", err)
	}
	for _, id := range ids {
		user, ok := readUsers[id]
		if !ok || !user.IsOnline || user.LastSeenAt == nil {
			t.Fatalf("user %d before flush = %+v, present=%t; want online with last-seen time", id, user, ok)
		}
	}
	storedUser, err := s.q.UserByID(ctx, ids[0])
	if err != nil {
		t.Fatalf("read stored status before flush: %v", err)
	}
	if storedUser.IsOnline {
		t.Fatal("online status reached SQLite before the flush")
	}
	if _, err := s.q.GetRateLimitState(ctx, db.GetRateLimitStateParams{
		SubjectID: users[0].ID,
		Surface:   typingRateLimitSurface,
	}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("stored typing rate limit before flush error = %v, want no row", err)
	}
	if result, err := s.CheckRateLimitBudgetCost(ctx, users[0].ID, typingRateLimitSurface, limit, 1); err != nil || result == nil {
		t.Fatalf("typing budget before flush = %+v err=%v, want exhausted in-memory counter", result, err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("close SQLite store: %v", err)
	}
	closed = true

	reopened, err := Open(ctx, "sqlite:"+path, pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("reopen SQLite store: %v", err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("close reopened SQLite store: %v", err)
		}
	}()

	for _, id := range ids {
		user, ok, err := reopened.UserByID(ctx, id)
		if err != nil || !ok || !user.IsOnline || user.LastSeenAt == nil {
			t.Fatalf("user %d after close = %+v, present=%t err=%v; want persisted online status", id, user, ok, err)
		}
	}
	if result, err := reopened.CheckRateLimitBudgetCost(ctx, users[0].ID, "messages_set_typing", limit, 1); err != nil || result == nil {
		t.Fatalf("typing budget after close = %+v err=%v, want exhausted persisted counter", result, err)
	}
}

func TestHighFrequencyCallReturnsWhenContextExpiresWaitingForActor(t *testing.T) {
	requests := make(chan highFrequencyRequest, 1)
	done := make(chan struct{})
	defer close(done)
	state := &highFrequencyState{requests: requests, done: done}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := state.call(ctx, highFrequencyRequest{ctx: ctx, kind: setHighFrequencyStatus})
		result <- err
	}()

	request := <-requests
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("call error = %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("call did not return after its context was canceled")
	}

	request.result <- highFrequencyResponse{}
}

func TestSQLiteHighFrequencyStatusSnapshotIsUpdatedInPlace(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "status-snapshot.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()

	user, err := s.CreateUser(ctx, "+15551279997")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	snapshot := s.userStatusSnapshot()
	if err := s.SetUserStatus(ctx, user.ID, true); err != nil {
		t.Fatalf("set online: %v", err)
	}
	if got := s.userStatusSnapshot(); got != snapshot {
		t.Fatal("status update replaced the shared snapshot")
	}
	updated, ok, err := s.UserByID(ctx, user.ID)
	if err != nil || !ok || !updated.IsOnline || updated.LastSeenAt == nil {
		t.Fatalf("user after status update = %+v, present=%t err=%v; want latest online status", updated, ok, err)
	}
}

func TestSQLiteHighFrequencyFlushRetainsStateAfterFailure(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "failed-high-frequency-flush.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()

	user, err := s.CreateUser(ctx, "+15551279996")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	base := time.Now()
	s.now = func() time.Time { return base }
	if err := s.SetUserStatus(ctx, user.ID, true); err != nil {
		t.Fatalf("set online: %v", err)
	}
	limit := RateLimitConfig{Limit: 10, Window: 24 * time.Hour}
	if result, err := s.CheckRateLimitCost(ctx, user.ID, typingRateLimitSurface, limit, 1); err != nil || result != nil {
		t.Fatalf("charge typing counter: result=%+v err=%v", result, err)
	}
	if _, err := s.pool.Exec(ctx, `CREATE TRIGGER reject_status_flush BEFORE UPDATE ON users BEGIN SELECT RAISE(ABORT, 'reject status flush'); END`); err != nil {
		t.Fatalf("install flush failure trigger: %v", err)
	}
	if err := s.highFrequencyState.flush(ctx); err == nil {
		t.Fatal("flush succeeded with a rejecting trigger")
	}
	s.now = func() time.Time { return base.Add(2 * time.Hour) }
	_, typingErr := s.CheckRateLimitCost(ctx, user.ID, typingRateLimitSurface, limit, 1)
	writeErr := s.SetUserStatus(ctx, user.ID, false)
	if _, err := s.pool.Exec(ctx, `DROP TRIGGER reject_status_flush`); err != nil {
		t.Fatalf("remove flush failure trigger: %v", err)
	}
	if typingErr == nil {
		t.Fatal("charged another typing event after the pending state exceeded one flush interval")
	}
	if writeErr == nil {
		t.Fatal("accepted another buffered update after the pending state exceeded one flush interval")
	}
	if err := s.SetUserStatus(ctx, user.ID, false); err != nil {
		t.Fatalf("retry pending flush after removing trigger: %v", err)
	}
	stored, err := s.q.UserByID(ctx, user.ID)
	if err != nil {
		t.Fatalf("read persisted status after retry: %v", err)
	}
	if !stored.IsOnline {
		t.Fatal("retry did not persist the online status before accepting the next update")
	}
	counter, err := s.q.GetRateLimitState(ctx, db.GetRateLimitStateParams{
		SubjectID: user.ID,
		Surface:   typingRateLimitSurface,
	})
	if err != nil || counter.TokenCount != 1 {
		t.Fatalf("persisted typing counter after retry = %+v err=%v, want one charge", counter, err)
	}
}

func TestSQLiteHighFrequencyFlushBatchesStateInOneTransaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "batched-high-frequency-state.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()

	user, err := s.CreateUser(ctx, "+15551279998")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := s.SetUserStatus(ctx, user.ID, true); err != nil {
		t.Fatalf("set online: %v", err)
	}
	limit := RateLimitConfig{Limit: 20, Window: time.Minute}
	if result, err := s.CheckRateLimitCost(ctx, user.ID, typingRateLimitSurface, limit, 1); err != nil || result != nil {
		t.Fatalf("charge typing counter: result=%+v err=%v", result, err)
	}

	var queuedWrites atomic.Int64
	flushCtx := sqlite.WithWriteQueueObserver(ctx, func() { queuedWrites.Add(1) })
	if err := s.highFrequencyState.flush(flushCtx); err != nil {
		t.Fatalf("flush high-frequency state: %v", err)
	}
	if got := queuedWrites.Load(); got != 1 {
		t.Fatalf("flush queued %d writer transactions, want one for both states", got)
	}
}

func TestSQLiteHighFrequencyStateFlushesPeriodically(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "periodic-high-frequency-state.db")
	s, err := Open(ctx, "sqlite:"+path, pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()

	user, err := s.CreateUser(ctx, "+15551279999")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := s.SetUserStatus(ctx, user.ID, true); err != nil {
		t.Fatalf("set online: %v", err)
	}
	limit := RateLimitConfig{Limit: 20, Window: time.Minute}
	if result, err := s.CheckRateLimitCost(ctx, user.ID, typingRateLimitSurface, limit, 1); err != nil || result != nil {
		t.Fatalf("charge typing counter: result=%+v err=%v", result, err)
	}

	deadline := time.NewTimer(3 * DefaultSQLiteHighFrequencyFlushInterval)
	defer deadline.Stop()
	probe := time.NewTicker(10 * time.Millisecond)
	defer probe.Stop()
	for {
		storedUser, userErr := s.q.UserByID(ctx, user.ID)
		counter, counterErr := s.q.GetRateLimitState(ctx, db.GetRateLimitStateParams{
			SubjectID: user.ID,
			Surface:   typingRateLimitSurface,
		})
		if userErr != nil {
			t.Fatalf("read stored status: %v", userErr)
		}
		if counterErr != nil && !errors.Is(counterErr, pgx.ErrNoRows) {
			t.Fatalf("read stored typing counter: %v", counterErr)
		}
		if storedUser.IsOnline && counterErr == nil && counter.TokenCount == 1 {
			return
		}
		select {
		case <-probe.C:
		case <-deadline.C:
			t.Fatalf("periodic flush did not persist status and typing counter; status=%t counter=%+v err=%v", storedUser.IsOnline, counter, counterErr)
		}
	}
}

func formatTestUserNumber(n int) string {
	return fmt.Sprintf("%04d", n)
}
