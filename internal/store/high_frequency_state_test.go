//nolint:testpackage // Tests SQLite's private state actor and writer queue directly.
package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

	const messagesPerSecond = 20
	var statusWrites, typingWrites, sendCounterWrites, messageWrites, flushWrites atomic.Int64
	statusCtx := sqlite.WithWriteQueueObserver(ctx, func() { statusWrites.Add(1) })
	typingCtx := sqlite.WithWriteQueueObserver(ctx, func() { typingWrites.Add(1) })
	sendCounterCtx := sqlite.WithWriteQueueObserver(ctx, func() { sendCounterWrites.Add(1) })
	messageCtx := sqlite.WithWriteQueueObserver(ctx, func() { messageWrites.Add(1) })
	flushCtx := sqlite.WithWriteQueueObserver(ctx, func() { flushWrites.Add(1) })
	typingLimit := RateLimitConfig{Limit: 1, Window: time.Minute}
	sendLimit := RateLimitConfig{Limit: 60, Window: time.Minute}
	start := make(chan struct{})
	var events sync.WaitGroup
	var eventErrors sync.Mutex
	var errs []error
	recordError := func(err error) {
		eventErrors.Lock()
		errs = append(errs, err)
		eventErrors.Unlock()
	}
	sendSlots := make([]chan struct{}, messagesPerSecond)
	for i := range sendSlots {
		sendSlots[i] = make(chan struct{})
	}
	events.Add(clients)
	for i, user := range users {
		go func(client int, user User) {
			defer events.Done()
			<-start
			if err := s.SetUserStatus(statusCtx, user.ID, true); err != nil {
				recordError(fmt.Errorf("set user %d online: %w", user.ID, err))
			}
			if client >= messagesPerSecond {
				return
			}
			<-sendSlots[client]
			if result, err := s.CheckRateLimitCost(typingCtx, user.ID, TypingRateLimitSurface, typingLimit, 1); err != nil || result != nil {
				if err != nil {
					recordError(fmt.Errorf("charge typing counter for user %d: %w", user.ID, err))
				} else {
					recordError(fmt.Errorf("typing counter for user %d was denied: %+v", user.ID, result))
				}
			}
			// Public messages.sendMessage charges this surface before the store mutation.
			if result, err := s.CheckRateLimitCost(sendCounterCtx, user.ID, MessageSendRateLimitSurface, sendLimit, 1); err != nil || result != nil {
				if err != nil {
					recordError(fmt.Errorf("charge message-send counter for user %d: %w", user.ID, err))
				} else {
					recordError(fmt.Errorf("message-send counter for user %d was denied: %+v", user.ID, result))
				}
			}
			_, _, _, duplicate, err := s.SendMessage(messageCtx, user.ID, users[(client+1)%len(users)].ID, fmt.Sprintf("load message %d", client), int64(client+1), 0, 0)
			if err != nil {
				recordError(fmt.Errorf("send message %d: %w", client, err))
			} else if duplicate {
				recordError(fmt.Errorf("send message %d was reported as a duplicate", client))
			}
		}(i, user)
	}
	close(start)
	sendTicker := time.NewTicker(time.Second / messagesPerSecond)
	defer sendTicker.Stop()
	for i := range messagesPerSecond {
		<-sendTicker.C
		close(sendSlots[i])
	}
	events.Wait()
	for _, err := range errs {
		t.Error(err)
	}
	if got := statusWrites.Load(); got != 0 {
		t.Fatalf("status events queued %d writer transactions, want 0 before flush", got)
	}
	if got := typingWrites.Load(); got != 0 {
		t.Fatalf("typing events queued %d writer transactions, want 0 before flush", got)
	}
	if got := sendCounterWrites.Load(); got != 0 {
		t.Fatalf("message-send counters queued %d writer transactions, want 0 before flush", got)
	}
	if got := messageWrites.Load(); got != messagesPerSecond {
		t.Fatalf("message sends queued %d writer transactions, want %d synchronous transactions", got, messagesPerSecond)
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
		Surface:   TypingRateLimitSurface,
	}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("stored typing rate limit before flush error = %v, want no row", err)
	}
	if _, err := s.q.GetRateLimitState(ctx, db.GetRateLimitStateParams{
		SubjectID: users[0].ID,
		Surface:   MessageSendRateLimitSurface,
	}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("stored message-send rate limit before flush error = %v, want no row", err)
	}
	if result, err := s.CheckRateLimitBudgetCost(ctx, users[0].ID, TypingRateLimitSurface, typingLimit, 1); err != nil || result == nil {
		t.Fatalf("typing budget before flush = %+v err=%v, want exhausted in-memory counter", result, err)
	}
	if result, err := s.CheckRateLimitBudgetCost(ctx, users[0].ID, MessageSendRateLimitSurface, sendLimit, sendLimit.Limit-1); err != nil || result != nil {
		t.Fatalf("message-send budget before flush = %+v err=%v, want one independent token charged", result, err)
	}
	if result, err := s.CheckRateLimitBudgetCost(ctx, users[0].ID, MessageSendRateLimitSurface, sendLimit, sendLimit.Limit); err != nil || result == nil {
		t.Fatalf("message-send budget for the full limit before flush = %+v err=%v, want denied after one token was charged", result, err)
	}

	if err := s.highFrequencyState.flush(flushCtx); err != nil {
		t.Fatalf("flush high-frequency state: %v", err)
	}
	if got := flushWrites.Load(); got != 1 {
		t.Fatalf("high-frequency flush queued %d writer transactions, want one", got)
	}
	for _, surface := range []string{TypingRateLimitSurface, MessageSendRateLimitSurface} {
		row, err := s.q.GetRateLimitState(ctx, db.GetRateLimitStateParams{SubjectID: users[0].ID, Surface: surface})
		if err != nil || row.TokenCount != 1 {
			t.Fatalf("stored %s counter after flush = %+v err=%v, want one token", surface, row, err)
		}
	}
	if err := s.SetUserStatus(ctx, ids[1], false); err != nil {
		t.Fatalf("set user %d offline after manual flush: %v", ids[1], err)
	}
	if result, err := s.CheckRateLimitCost(ctx, users[20].ID, TypingRateLimitSurface, typingLimit, 1); err != nil || result != nil {
		t.Fatalf("charge typing counter after manual flush: result=%+v err=%v", result, err)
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
		wantOnline := id != ids[1]
		if err != nil || !ok || user.IsOnline != wantOnline || user.LastSeenAt == nil {
			t.Fatalf("user %d after close = %+v, present=%t err=%v; want online=%t with persisted last-seen", id, user, ok, err, wantOnline)
		}
	}
	if result, err := reopened.CheckRateLimitBudgetCost(ctx, users[0].ID, TypingRateLimitSurface, typingLimit, 1); err != nil || result == nil {
		t.Fatalf("typing budget after close = %+v err=%v, want exhausted persisted counter", result, err)
	}
	if result, err := reopened.CheckRateLimitBudgetCost(ctx, users[0].ID, MessageSendRateLimitSurface, sendLimit, sendLimit.Limit); err != nil || result == nil {
		t.Fatalf("message-send budget after close = %+v err=%v, want persisted counter", result, err)
	}
	if result, err := reopened.CheckRateLimitBudgetCost(ctx, users[20].ID, TypingRateLimitSurface, typingLimit, 1); err != nil || result == nil {
		t.Fatalf("typing budget charged after manual flush = %+v err=%v, want exhausted persisted counter", result, err)
	}
}

func TestHighFrequencyCallReturnsWhenContextExpiresWaitingForActor(t *testing.T) {
	requests := make(chan highFrequencyCall, 1)
	done := make(chan struct{})
	defer close(done)
	state := &highFrequencyState{requests: requests, done: done}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := state.call(ctx, &setHighFrequencyStatusRequest{})
		result <- err
	}()

	call := <-requests
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("call error = %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("call did not return after its context was canceled")
	}

	call.result <- highFrequencyResponse{}
}

type errObservedContext struct {
	context.Context

	checked chan struct{}
	once    sync.Once
}

func (ctx *errObservedContext) Err() error {
	ctx.once.Do(func() { close(ctx.checked) })
	return ctx.Context.Err()
}

func TestHighFrequencySnapshotCopiesOnlyRequestedStatuses(t *testing.T) {
	snapshot := highFrequencySnapshot{statuses: make(map[int64]cachedUserStatus, 50)}
	for id := int64(1); id <= 50; id++ {
		snapshot.statuses[id] = cachedUserStatus{online: id%2 == 0}
	}

	copied := snapshot.pendingStatusesFor([]int64{24, 41})
	if len(copied) != 2 {
		t.Fatalf("copied %d statuses, want only two requested IDs", len(copied))
	}
	if !copied[24].online || copied[41].online {
		t.Fatalf("copied requested statuses = %+v, want IDs 24 and 41", copied)
	}
	if _, ok := copied[22]; ok {
		t.Fatal("copied a status that was not requested")
	}
}

func TestSQLiteHighFrequencyStatusTimestampFollowsActorApplicationOrder(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "status-application-order.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()
	user, err := s.CreateUser(ctx, "+15551279991")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	base := time.Date(2026, time.December, 15, 12, 0, 0, 0, time.UTC)
	firstClockEntered := make(chan struct{})
	releaseFirstClock := make(chan struct{})
	var releaseOnce sync.Once
	releaseClock := func() { releaseOnce.Do(func() { close(releaseFirstClock) }) }
	defer releaseClock()
	var clockCalls atomic.Int64
	SetNowFunc(s, func() time.Time {
		call := clockCalls.Add(1)
		if call == 1 {
			close(firstClockEntered)
			<-releaseFirstClock
		}
		return base.Add(time.Duration(call) * time.Second)
	})

	firstDone := make(chan error, 1)
	go func() { firstDone <- s.SetUserStatus(ctx, user.ID, true) }()
	releaseClockAndJoinFirst := func() {
		releaseClock()
		if err := <-firstDone; err != nil {
			t.Errorf("first status update after releasing actor clock: %v", err)
		}
	}
	select {
	case <-firstClockEntered:
	case <-time.After(time.Second):
		t.Fatal("first status update did not reach the actor clock")
	}

	secondDone := make(chan error, 1)
	go func() { secondDone <- s.SetUserStatus(ctx, user.ID, false) }()
	queued := time.NewTicker(time.Millisecond)
	defer queued.Stop()
	queueDeadline := time.NewTimer(time.Second)
	defer queueDeadline.Stop()
	for len(s.highFrequencyState.requests) == 0 {
		select {
		case err := <-secondDone:
			releaseClockAndJoinFirst()
			t.Fatalf("second update completed before the first actor update: %v", err)
		case <-queued.C:
		case <-queueDeadline.C:
			t.Fatal("second status update was not queued behind the first")
		}
	}
	select {
	case err := <-secondDone:
		releaseClockAndJoinFirst()
		t.Fatalf("second update completed while the first actor update was blocked: %v", err)
	default:
	}
	releaseClock()
	if err := <-firstDone; err != nil {
		t.Fatalf("first status update: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second status update: %v", err)
	}

	got, ok, err := s.UserByID(ctx, user.ID)
	if err != nil || !ok {
		t.Fatalf("read final status: user=%+v present=%t err=%v", got, ok, err)
	}
	if got.IsOnline {
		t.Fatal("older first update overwrote the second session's offline status")
	}
	if got.LastSeenAt == nil || !got.LastSeenAt.After(base.Add(time.Second)) {
		t.Fatalf("last-seen timestamp = %v, want timestamp from the later actor update", got.LastSeenAt)
	}
}

func TestSQLiteStatusUpdateRechecksOverdueDeadlineAfterSnapshotLock(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "status-overdue-lock.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()
	user, err := s.CreateUser(ctx, "+15551279989")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	base := time.Date(2026, time.December, 15, 12, 0, 0, 0, time.UTC)
	var now atomic.Int64
	now.Store(base.UnixNano())
	SetNowFunc(s, func() time.Time { return time.Unix(0, now.Load()).UTC() })
	if err := s.SetUserStatus(ctx, user.ID, true); err != nil {
		t.Fatalf("set initial online status: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `CREATE TRIGGER reject_status_flush BEFORE UPDATE ON users BEGIN SELECT RAISE(ABORT, 'reject status flush'); END`); err != nil {
		t.Fatalf("install rejecting flush trigger: %v", err)
	}
	defer func() {
		if _, err := s.pool.Exec(context.Background(), `DROP TRIGGER IF EXISTS reject_status_flush`); err != nil {
			t.Errorf("remove rejecting flush trigger: %v", err)
		}
	}()

	snapshot := s.highFrequencyState.snapshot
	snapshot.mu.RLock()
	actorStarted := make(chan struct{})
	secondDone := make(chan error, 1)
	statusCtx := &errObservedContext{Context: ctx, checked: actorStarted}
	go func() { secondDone <- s.SetUserStatus(statusCtx, user.ID, false) }()

	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	select {
	case <-actorStarted:
	case <-deadline.C:
		snapshot.mu.RUnlock()
		t.Fatal("second status update did not reach the state actor")
	}
	deadline.Reset(time.Second)
	writerWaiting := false
	var queuedReaderDone chan struct{}
	for !writerWaiting {
		readerEntered := make(chan struct{})
		readerDone := make(chan struct{})
		go func() {
			snapshot.mu.RLock()
			close(readerEntered)
			snapshot.mu.RUnlock()
			close(readerDone)
		}()
		select {
		case <-readerEntered:
			<-readerDone
			select {
			case err := <-secondDone:
				snapshot.mu.RUnlock()
				t.Fatalf("second status update completed before the snapshot writer queued: %v", err)
			default:
			}
		case <-time.After(5 * time.Millisecond):
			writerWaiting = true
		case <-deadline.C:
			snapshot.mu.RUnlock()
			t.Fatal("second status update did not reach the snapshot write lock")
		}
		if writerWaiting {
			queuedReaderDone = readerDone
		}
	}

	now.Store(base.Add(2 * time.Hour).UnixNano())
	snapshot.mu.RUnlock()
	<-queuedReaderDone
	if err := <-secondDone; err == nil || !strings.Contains(err.Error(), "reject status flush") {
		t.Fatalf("second status update error = %v, want rejected overdue flush", err)
	}
	if status := s.userStatusSnapshotFor([]int64{user.ID})[user.ID]; !status.online {
		t.Fatalf("pending status after rejected overdue flush = %+v, want original online value", status)
	}

	if _, err := s.pool.Exec(ctx, `DROP TRIGGER reject_status_flush`); err != nil {
		t.Fatalf("remove rejecting flush trigger: %v", err)
	}
	if err := s.highFrequencyState.flush(ctx); err != nil {
		t.Fatalf("flush retained status: %v", err)
	}
}

func TestSQLiteHighFrequencyStatusCancellationWhileSnapshotLockAndWriterBlocked(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "status-cancel-lock.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()
	user, err := s.CreateUser(ctx, "+15551279990")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	heldWriter, err := s.begin(ctx)
	if err != nil {
		t.Fatalf("hold SQLite writer: %v", err)
	}
	writerReleased := false
	defer func() {
		if !writerReleased {
			if err := heldWriter.Rollback(context.Background()); err != nil {
				t.Errorf("release held SQLite writer during cleanup: %v", err)
			}
		}
	}()

	baseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	statusCtx := &errObservedContext{Context: baseCtx, checked: make(chan struct{})}
	s.highFrequencyState.snapshot.mu.Lock()
	statusDone := make(chan error, 1)
	go func() { statusDone <- s.highFrequencyState.setUserStatus(statusCtx, user.ID, true) }()
	select {
	case <-statusCtx.checked:
	case <-time.After(time.Second):
		s.highFrequencyState.snapshot.mu.Unlock()
		t.Fatal("status actor did not pass its initial context check")
	}
	cancel()
	select {
	case err := <-statusDone:
		if !errors.Is(err, context.Canceled) {
			s.highFrequencyState.snapshot.mu.Unlock()
			t.Fatalf("canceled status call error = %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		s.highFrequencyState.snapshot.mu.Unlock()
		t.Fatal("status caller did not return after cancellation")
	}
	s.highFrequencyState.snapshot.mu.Unlock()

	writeQueued := make(chan struct{})
	flushCtx := sqlite.WithWriteQueueObserver(ctx, func() { close(writeQueued) })
	flushDone := make(chan error, 1)
	go func() { flushDone <- s.highFrequencyState.flush(flushCtx) }()
	unexpectedWrite := false
	select {
	case err := <-flushDone:
		if err != nil {
			t.Fatalf("flush after canceled status: %v", err)
		}
	case <-writeQueued:
		unexpectedWrite = true
	case <-time.After(time.Second):
		unexpectedWrite = true
	}
	if err := heldWriter.Rollback(ctx); err != nil {
		t.Fatalf("release held SQLite writer: %v", err)
	}
	writerReleased = true
	if unexpectedWrite {
		select {
		case err := <-flushDone:
			if err != nil {
				t.Fatalf("drain flush after unexpected write: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("flush remained blocked after releasing SQLite writer")
		}
		t.Fatal("canceled status was published and queued for persistence")
	}
	stored, err := s.q.UserByID(ctx, user.ID)
	if err != nil {
		t.Fatalf("read stored user after cancellation: %v", err)
	}
	if stored.IsOnline {
		t.Fatal("canceled status was persisted")
	}
}

func TestSQLiteHighFrequencyPublishedStatusWinsCancellation(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "status-published-cancel.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()
	user, err := s.CreateUser(ctx, "+15551279989")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	secondClockEntered := make(chan struct{})
	releaseSecondClock := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(releaseSecondClock) })
	var clockCalls atomic.Int64
	base := time.Date(2026, time.December, 15, 12, 0, 0, 0, time.UTC)
	SetNowFunc(s, func() time.Time {
		if clockCalls.Add(1) == 2 {
			close(secondClockEntered)
			<-releaseSecondClock
		}
		return base
	})

	statusCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	statusDone := make(chan error, 1)
	go func() { statusDone <- s.SetUserStatus(statusCtx, user.ID, true) }()
	select {
	case <-secondClockEntered:
	case <-time.After(time.Second):
		t.Fatal("status actor did not reach its post-publication clock read")
	}
	if status, ok := s.userStatusSnapshotFor([]int64{user.ID})[user.ID]; !ok || !status.online {
		t.Fatalf("status snapshot at blocked clock read = %+v, present=%t; want published online status", status, ok)
	}

	cancel()
	select {
	case err := <-statusDone:
		releaseOnce.Do(func() { close(releaseSecondClock) })
		if err != nil {
			t.Fatalf("published status returned while the actor clock was blocked: %v", err)
		}
		t.Fatal("status call returned before the actor completed its blocked clock read")
	case <-time.After(50 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(releaseSecondClock) })
	if err := <-statusDone; err != nil {
		t.Fatalf("published status returned after cancellation: %v, want success", err)
	}
}

func TestSQLiteTypingChargeFlushesBatchMadeOverdueDuringRead(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "typing-overdue-read.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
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
	user, err := s.CreateUser(ctx, "+15551279988")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	base := time.Date(2026, time.December, 15, 12, 0, 0, 0, time.UTC)
	clock := new(atomic.Pointer[time.Time])
	clock.Store(&base)
	SetNowFunc(s, func() time.Time { return *clock.Load() })
	if err := s.SetUserStatus(ctx, user.ID, true); err != nil {
		t.Fatalf("set pending status: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `CREATE TRIGGER reject_status_flush BEFORE UPDATE ON users BEGIN SELECT RAISE(ABORT, 'reject status flush'); END`); err != nil {
		t.Fatalf("install rejecting flush trigger: %v", err)
	}
	defer func() {
		if closed {
			return
		}
		if _, err := s.pool.Exec(context.Background(), `DROP TRIGGER IF EXISTS reject_status_flush`); err != nil {
			t.Errorf("remove rejecting flush trigger: %v", err)
		}
	}()

	sqliteStore, ok := s.pool.(*sqlitePool)
	if !ok {
		t.Fatal("SQLite store has an unexpected pool type")
	}
	readerDB := sqliteStore.db
	readers := make([]*sqlite.Tx, 4)
	released := make([]bool, len(readers))
	defer func() {
		for i, reader := range readers {
			if reader != nil && !released[i] {
				if err := reader.Rollback(); err != nil {
					t.Errorf("release SQLite reader %d: %v", i, err)
				}
			}
		}
	}()
	for i := range readers {
		readers[i], err = readerDB.BeginReadTx(ctx)
		if err != nil {
			t.Fatalf("hold SQLite reader %d: %v", i, err)
		}
	}

	readEntered := make(chan struct{})
	baseQuerier := s.q
	s.q = &signalRateLimitLookupQuerier{Querier: baseQuerier, entered: readEntered}
	defer func() { s.q = baseQuerier }()
	chargeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	type chargeResult struct {
		result *RateLimitResult
		err    error
	}
	charged := make(chan chargeResult, 1)
	go func() {
		result, err := s.CheckRateLimitCost(chargeCtx, user.ID, TypingRateLimitSurface, RateLimitConfig{Limit: 1, Window: time.Minute}, 1)
		charged <- chargeResult{result: result, err: err}
	}()
	select {
	case <-readEntered:
	case <-chargeCtx.Done():
		t.Fatalf("typing lookup did not reach the held reader pool: %v", chargeCtx.Err())
	}
	select {
	case result := <-charged:
		t.Fatalf("typing charge completed with all SQLite readers held: result=%+v err=%v", result.result, result.err)
	case <-time.After(25 * time.Millisecond):
	}

	afterDeadline := base.Add(2 * time.Hour)
	clock.Store(&afterDeadline)
	if err := readers[0].Rollback(); err != nil {
		t.Fatalf("release reader for typing lookup: %v", err)
	}
	released[0] = true
	select {
	case result := <-charged:
		if result.err == nil || !strings.Contains(result.err.Error(), "reject status flush") {
			t.Fatalf("typing charge after overdue read = %+v err=%v, want rejecting flush error", result.result, result.err)
		}
	case <-chargeCtx.Done():
		t.Fatalf("typing charge did not finish after releasing a reader: %v", chargeCtx.Err())
	}

	for i := 1; i < len(readers); i++ {
		if err := readers[i].Rollback(); err != nil {
			t.Fatalf("release remaining SQLite reader %d: %v", i, err)
		}
		released[i] = true
	}
	result, err := s.CheckRateLimitBudgetCost(ctx, user.ID, TypingRateLimitSurface, RateLimitConfig{Limit: 1, Window: time.Minute}, 1)
	if err != nil || result != nil {
		t.Fatalf("typing budget after rejected overdue flush = %+v err=%v, want uncharged allowance", result, err)
	}
	if _, err := s.pool.Exec(ctx, `DROP TRIGGER reject_status_flush`); err != nil {
		t.Fatalf("remove rejecting flush trigger: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close SQLite store: %v", err)
	}
	closed = true
}

type signalRateLimitLookupQuerier struct {
	Querier

	entered chan struct{}
	once    sync.Once
}

func (querier *signalRateLimitLookupQuerier) GetRateLimitState(ctx context.Context, arg db.GetRateLimitStateParams) (db.GetRateLimitStateRow, error) {
	querier.once.Do(func() { close(querier.entered) })
	return querier.Querier.GetRateLimitState(ctx, arg)
}

func TestHighFrequencyIdleTickerDoesNotReadStoreClock(t *testing.T) {
	var clockReads atomic.Int64
	store := &Store{
		now: func() time.Time {
			clockReads.Add(1)
			return time.Now()
		},
		log: slog.Default(),
	}
	state := newHighFrequencyState(store, 5*time.Millisecond)
	for range 10 {
		SetNowFunc(store, func() time.Time {
			clockReads.Add(1)
			return time.Now()
		})
		time.Sleep(time.Millisecond)
	}
	time.Sleep(40 * time.Millisecond)
	if err := state.close(); err != nil {
		t.Fatalf("close idle high-frequency state: %v", err)
	}
	if got := clockReads.Load(); got != 0 {
		t.Fatalf("idle ticker read the store clock %d times without typing counters", got)
	}
}

func TestSQLiteHighFrequencyStatusSnapshotIsCopiedBeforeHydration(t *testing.T) {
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
	before := s.userStatusSnapshot()
	if err := s.SetUserStatus(ctx, user.ID, true); err != nil {
		t.Fatalf("set online: %v", err)
	}
	if _, ok := before[user.ID]; ok {
		t.Fatal("status update changed an already captured status snapshot")
	}
	snapshot := s.userStatusSnapshot()
	status, ok := snapshot[user.ID]
	if !ok || !status.online {
		t.Fatalf("captured statuses = %+v, want pending online status", snapshot)
	}
	updated, ok, err := s.UserByID(ctx, user.ID)
	if err != nil || !ok || !updated.IsOnline || updated.LastSeenAt == nil {
		t.Fatalf("user after status update = %+v, present=%t err=%v; want latest online status", updated, ok, err)
	}
	if !updated.LastSeenAt.Equal(status.lastSeen) {
		t.Fatalf("last-seen timestamp = %v, want captured value %v", updated.LastSeenAt, status.lastSeen)
	}
}

func TestSQLiteHighFrequencyStatusSnapshotSurvivesFlushBetweenReadAndHydration(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "status-snapshot-race.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()

	user, err := s.CreateUser(ctx, "+15551279994")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := s.SetUserStatus(ctx, user.ID, true); err != nil {
		t.Fatalf("set online: %v", err)
	}
	expectedStatus := s.userStatusSnapshot()[user.ID]
	var flushErr error
	s.userFromDBHook = func() {
		s.userFromDBHook = nil
		flushErr = s.highFrequencyState.flush(ctx)
	}

	got, ok, err := s.UserByID(ctx, user.ID)
	if err != nil || !ok {
		t.Fatalf("user lookup: user=%+v present=%t err=%v", got, ok, err)
	}
	if flushErr != nil {
		t.Fatalf("flush between database read and hydration: %v", flushErr)
	}
	if !got.IsOnline {
		t.Fatalf("user status after concurrent flush = %+v, want online status from captured overlay", got)
	}
	if got.LastSeenAt == nil || !got.LastSeenAt.Equal(expectedStatus.lastSeen) {
		t.Fatalf("last-seen timestamp after concurrent flush = %v, want captured timestamp %v", got.LastSeenAt, expectedStatus.lastSeen)
	}
}

func TestSQLiteUserByPhoneRetriesWhenFlushOverlapsLookup(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "phone-status-flush-retry.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()
	user, err := s.CreateUser(ctx, "+15551279988")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := s.SetUserStatus(ctx, user.ID, true); err != nil {
		t.Fatalf("set online: %v", err)
	}

	baseQuerier := s.q
	lookup := &flushAfterUserByPhoneReadQuerier{
		Querier: baseQuerier,
		flush:   func() error { return s.highFrequencyState.flush(ctx) },
	}
	s.q = lookup
	defer func() { s.q = baseQuerier }()

	got, ok, err := s.UserByPhone(ctx, user.Phone)
	if err != nil || !ok {
		t.Fatalf("lookup by phone: user=%+v present=%t err=%v", got, ok, err)
	}
	if lookup.flushErr != nil {
		t.Fatalf("flush between query and snapshot capture: %v", lookup.flushErr)
	}
	if lookup.reads != 2 {
		t.Fatalf("phone lookup reads = %d, want retry after overlapping flush", lookup.reads)
	}
	if !got.IsOnline || got.LastSeenAt == nil {
		t.Fatalf("user after overlapping flush = %+v, want the persisted online status", got)
	}
}

func TestSQLiteUserByPhoneBoundsRetriesAcrossRepeatedFlushes(t *testing.T) {
	const interval = 10 * time.Millisecond
	ctx := context.Background()
	s, err := Open(
		ctx,
		"sqlite:"+filepath.Join(t.TempDir(), "phone-status-repeated-flushes.db"),
		pgtest.EncKey(),
		WithoutBlobStore(),
		WithSQLiteHighFrequencyFlushInterval(interval),
	)
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()
	user, err := s.CreateUser(ctx, "+15551279984")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	baseQuerier := s.q
	lookup := &flushDuringUserByPhoneReadQuerier{
		Querier:  baseQuerier,
		store:    s,
		userID:   user.ID,
		interval: interval,
	}
	s.q = lookup
	defer func() { s.q = baseQuerier }()

	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _, err = s.UserByPhone(readCtx, user.Phone)
	if err == nil {
		t.Fatal("lookup succeeded despite a status flush overlapping every read")
	}
	if !errors.Is(err, ErrUserStatusSnapshotRetry) {
		t.Fatalf("lookup error = %v, want the retryable status snapshot error", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lookup reached its deadline instead of returning a bounded retry error: %v", err)
	}
	if lookup.flushes < 2 {
		t.Fatalf("lookup overlapped %d periodic status flushes, want more than one", lookup.flushes)
	}
}

type flushDuringUserByPhoneReadQuerier struct {
	Querier

	store    *Store
	userID   int64
	interval time.Duration
	reads    int
	flushes  int
}

func (querier *flushDuringUserByPhoneReadQuerier) UserByPhone(ctx context.Context, phone *string) (db.UserByPhoneRow, error) {
	row, err := querier.Querier.UserByPhone(ctx, phone)
	querier.reads++
	if err != nil {
		return row, err
	}

	generation := querier.store.userStatusGeneration()
	if err := querier.store.SetUserStatus(ctx, querier.userID, querier.reads%2 == 1); err != nil {
		return row, err
	}
	ticker := time.NewTicker(querier.interval / 5)
	defer ticker.Stop()
	for {
		if querier.store.userStatusGeneration() > generation {
			querier.flushes++
			return row, nil
		}
		select {
		case <-ctx.Done():
			return row, ctx.Err()
		case <-ticker.C:
		}
	}
}

type flushAfterUserByPhoneReadQuerier struct {
	Querier

	flush    func() error
	reads    int
	flushErr error
}

func (querier *flushAfterUserByPhoneReadQuerier) UserByPhone(ctx context.Context, phone *string) (db.UserByPhoneRow, error) {
	row, err := querier.Querier.UserByPhone(ctx, phone)
	querier.reads++
	if querier.reads == 1 && err == nil {
		querier.flushErr = querier.flush()
	}
	return row, err
}

func TestSQLiteSearchContactsRetriesWhenFlushOverlapsLookup(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "contact-status-flush-retry.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()
	owner, err := s.CreateUser(ctx, "+15551279987")
	if err != nil {
		t.Fatalf("create contact owner: %v", err)
	}
	target, err := s.CreateUser(ctx, "+15551279985")
	if err != nil {
		t.Fatalf("create contact target: %v", err)
	}
	firstName, lastName := "Flush", "Overlap"
	if err := s.UpdateProfile(ctx, target.ID, &firstName, &lastName); err != nil {
		t.Fatalf("set target profile: %v", err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, owner.ID, target.ID, "contact search fixture", 812, 0, 0); err != nil {
		t.Fatalf("create target dialog: %v", err)
	}
	if err := s.SetUserStatus(ctx, target.ID, true); err != nil {
		t.Fatalf("set target online: %v", err)
	}

	baseQuerier := s.q
	lookup := &flushAfterSearchContactQuerier{
		Querier: baseQuerier,
		flush:   func() error { return s.highFrequencyState.flush(ctx) },
	}
	s.q = lookup
	defer func() { s.q = baseQuerier }()

	lookup.flushNext = true
	users, err := s.SearchContacts(ctx, owner.ID, "Flush", 10)
	if err != nil {
		t.Fatalf("search contacts: %v", err)
	}
	if len(users) != 1 || users[0].ID != target.ID || !users[0].IsOnline {
		t.Fatalf("contact search results = %+v, want the target with persisted online status", users)
	}
	if lookup.searchReads != 2 || lookup.flushErr != nil {
		t.Fatalf("contact search reads=%d flush err=%v, want one retry after a successful flush", lookup.searchReads, lookup.flushErr)
	}
}

type flushAfterSearchContactQuerier struct {
	Querier

	flush       func() error
	flushNext   bool
	searchReads int
	flushErr    error
}

func (querier *flushAfterSearchContactQuerier) SearchContactsByName(ctx context.Context, arg db.SearchContactsByNameParams) ([]db.SearchContactsByNameRow, error) {
	rows, err := querier.Querier.SearchContactsByName(ctx, arg)
	querier.searchReads++
	if querier.flushNext && err == nil {
		querier.flushNext = false
		querier.flushErr = querier.flush()
	}
	return rows, err
}

func TestUsernameByHandleRetriesWhenOwnerChanges(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "username-owner-retry.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()
	staleOwner, err := s.CreateUser(ctx, "+15551279987")
	if err != nil {
		t.Fatalf("create stale owner: %v", err)
	}
	currentOwner, err := s.CreateUser(ctx, "+15551279986")
	if err != nil {
		t.Fatalf("create current owner: %v", err)
	}
	if err := s.SetUserStatus(ctx, currentOwner.ID, true); err != nil {
		t.Fatalf("set current owner online: %v", err)
	}

	baseQuerier := s.q
	currentRow, err := baseQuerier.UserByID(ctx, currentOwner.ID)
	if err != nil {
		t.Fatalf("read current owner: %v", err)
	}
	lookup := &changingUsernameOwnerQuerier{
		Querier:        baseQuerier,
		staleOwnerID:   staleOwner.ID,
		currentOwnerID: currentOwner.ID,
		user: db.GetUserByUsernameRow{
			ID:                    currentRow.ID,
			Phone:                 currentRow.Phone,
			FirstName:             currentRow.FirstName,
			LastName:              currentRow.LastName,
			CreatedAt:             currentRow.CreatedAt,
			IsOnline:              currentRow.IsOnline,
			LastSeenAt:            currentRow.LastSeenAt,
			Username:              "owner_retry",
			Kind:                  currentRow.Kind,
			EmojiStatusDocumentID: currentRow.EmojiStatusDocumentID,
		},
	}
	s.q = lookup
	defer func() { s.q = baseQuerier }()

	resolution, ok, err := s.UsernameByHandle(ctx, "owner_retry")
	if err != nil || !ok {
		t.Fatalf("lookup after owner change: resolution=%+v ok=%t err=%v", resolution, ok, err)
	}
	if lookup.ownerReads != 2 || lookup.userReads != 2 {
		t.Fatalf("username owner reads=%d user reads=%d, want retry after stale owner", lookup.ownerReads, lookup.userReads)
	}
	if resolution.User.ID != currentOwner.ID || !resolution.User.IsOnline {
		t.Fatalf("lookup result = %+v, want current owner %d with pending online status", resolution.User, currentOwner.ID)
	}
}

func TestUsernameByHandleRetriesOnlyWithSQLiteHighFrequencyState(t *testing.T) {
	for _, test := range []struct {
		name          string
		sqlite        bool
		wantOwnerRead int
	}{
		{name: "SQLite", sqlite: true, wantOwnerRead: 2},
		{name: "Postgres", wantOwnerRead: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			lookup := &disappearingUsernameOwnerQuerier{}
			s := &Store{q: lookup}
			if test.sqlite {
				s.highFrequencyState = &highFrequencyState{
					snapshot: &highFrequencySnapshot{statuses: make(map[int64]cachedUserStatus)},
				}
			}

			_, ok, err := s.UsernameByHandle(context.Background(), "vanishing_handle")
			if err != nil || ok {
				t.Fatalf("lookup after owner disappears: ok=%t err=%v, want clean miss", ok, err)
			}
			if lookup.ownerReads != test.wantOwnerRead {
				t.Fatalf("username owner reads = %d, want %d", lookup.ownerReads, test.wantOwnerRead)
			}
			if lookup.userReads != 1 {
				t.Fatalf("user reads = %d, want 1", lookup.userReads)
			}
		})
	}
}

func TestUsernameByHandleReturnsResolvedUserWhenOwnerDiffersInPostgres(t *testing.T) {
	phone := "+15551279983"
	lookup := &changingUsernameOwnerQuerier{
		staleOwnerID:   1,
		currentOwnerID: 2,
		user: db.GetUserByUsernameRow{
			ID:       2,
			Kind:     "user",
			Phone:    &phone,
			Username: "resolved_handle",
		},
	}
	s := &Store{q: lookup}

	resolution, ok, err := s.UsernameByHandle(context.Background(), "resolved_handle")
	if err != nil || !ok {
		t.Fatalf("Postgres username lookup: resolution=%+v ok=%t err=%v", resolution, ok, err)
	}
	if resolution.User.ID != lookup.currentOwnerID {
		t.Fatalf("resolved user ID = %d, want the user returned by GetUserByUsername (%d)", resolution.User.ID, lookup.currentOwnerID)
	}
	if lookup.ownerReads != 1 || lookup.userReads != 1 {
		t.Fatalf("Postgres username reads: owner=%d user=%d, want one query of each", lookup.ownerReads, lookup.userReads)
	}
}

type changingUsernameOwnerQuerier struct {
	Querier

	staleOwnerID   int64
	currentOwnerID int64
	user           db.GetUserByUsernameRow
	ownerReads     int
	userReads      int
}

func (querier *changingUsernameOwnerQuerier) GetUsernameByHandle(_ context.Context, handle string) (db.GetUsernameByHandleRow, error) {
	querier.ownerReads++
	ownerID := querier.staleOwnerID
	if querier.ownerReads > 1 {
		ownerID = querier.currentOwnerID
	}
	return db.GetUsernameByHandleRow{Handle: handle, OwnerType: "user", OwnerID: ownerID}, nil
}

func (querier *changingUsernameOwnerQuerier) GetUserByUsername(context.Context, string) (db.GetUserByUsernameRow, error) {
	querier.userReads++
	return querier.user, nil
}

type disappearingUsernameOwnerQuerier struct {
	Querier

	ownerReads int
	userReads  int
}

func (querier *disappearingUsernameOwnerQuerier) GetUsernameByHandle(_ context.Context, handle string) (db.GetUsernameByHandleRow, error) {
	querier.ownerReads++
	if querier.ownerReads > 1 {
		return db.GetUsernameByHandleRow{}, pgx.ErrNoRows
	}
	return db.GetUsernameByHandleRow{Handle: handle, OwnerType: "user", OwnerID: 1}, nil
}

func (querier *disappearingUsernameOwnerQuerier) GetUserByUsername(context.Context, string) (db.GetUserByUsernameRow, error) {
	querier.userReads++
	return db.GetUserByUsernameRow{}, pgx.ErrNoRows
}

func TestHighFrequencyStatusOverlayCoversUserHydrationPaths(t *testing.T) {
	ctx := context.Background()
	// Several hydration queries lack SQLite adapters. PostgreSQL covers every
	// hydration path; SQLite runs the subset its adapter supports.
	s, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if s.highFrequencyState == nil {
		s.highFrequencyState = newHighFrequencyState(s, time.Hour)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()

	owner, err := s.CreateUser(ctx, "+15551279993")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	target, err := s.CreateUser(ctx, "+15551279992")
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	firstName, lastName := "Presence", "Target"
	if err := s.UpdateProfile(ctx, target.ID, &firstName, &lastName); err != nil {
		t.Fatalf("set target profile: %v", err)
	}
	if err := s.ClaimUsername(ctx, target.ID, "presence_target"); err != nil {
		t.Fatalf("claim target username: %v", err)
	}
	if _, err := s.q.InsertContact(ctx, db.InsertContactParams{OwnerID: owner.ID, ContactID: target.ID}); err != nil {
		t.Fatalf("insert target contact fixture: %v", err)
	}
	directMessage, senderPts, recipientPts, duplicate, err := s.SendMessage(ctx, owner.ID, target.ID, "direct", 101, 0, 0)
	if err != nil {
		t.Fatalf("send direct message: %v", err)
	}
	if duplicate || senderPts == 0 || recipientPts == 0 {
		t.Fatalf("send direct message result: sender pts=%d recipient pts=%d duplicate=%t", senderPts, recipientPts, duplicate)
	}
	chat, err := s.CreateChat(ctx, owner.ID, "status chat", []int64{target.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	if err := s.q.InsertMessage(ctx, db.InsertMessageParams{
		OwnerID: owner.ID, LocalID: 999, PeerType: int16(PeerTypeChat), PeerID: chat.ID,
		FromID: target.ID, Message: "group", FanoutID: 1,
	}); err != nil {
		t.Fatalf("insert chat history fixture: %v", err)
	}
	if _, err := s.ToggleDialogPin(ctx, owner.ID, DialogPinPeer{PeerType: PeerTypeUser, PeerID: target.ID}, true, time.Now()); err != nil {
		t.Fatalf("pin target dialog: %v", err)
	}
	if err := s.SetUserStatus(ctx, target.ID, true); err != nil {
		t.Fatalf("set target online: %v", err)
	}
	expectedStatus := s.userStatusSnapshot()[target.ID]

	findUsers := func(users []User) (User, error) {
		for _, user := range users {
			if user.ID == target.ID {
				return user, nil
			}
		}
		return User{}, fmt.Errorf("user %d was not hydrated", target.ID)
	}
	findChannelHistoryUser := func(users []ChannelHistoryUser) (User, error) {
		for _, result := range users {
			if result.User.ID == target.ID {
				return result.User, nil
			}
		}
		return User{}, fmt.Errorf("user %d was not hydrated", target.ID)
	}

	tests := []struct {
		name            string
		sqliteSupported bool
		read            func() (User, error)
	}{
		{name: "CreateUser", sqliteSupported: true, read: func() (User, error) {
			user, err := s.CreateUser(ctx, target.Phone)
			return user, err
		}},
		{name: "UserByID", sqliteSupported: true, read: func() (User, error) {
			user, ok, err := s.UserByID(ctx, target.ID)
			if err != nil {
				return User{}, err
			}
			if !ok {
				return User{}, fmt.Errorf("user %d was not found", target.ID)
			}
			return user, nil
		}},
		{name: "UsersByID", sqliteSupported: true, read: func() (User, error) {
			users, err := s.UsersByID(ctx, []int64{target.ID})
			if err != nil {
				return User{}, err
			}
			user, ok := users[target.ID]
			if !ok {
				return User{}, fmt.Errorf("user %d was not found", target.ID)
			}
			return user, nil
		}},
		{name: "UsersByIDForViewer", sqliteSupported: true, read: func() (User, error) {
			users, err := s.UsersByIDForViewer(ctx, []int64{target.ID}, owner.ID)
			if err != nil {
				return User{}, err
			}
			user, ok := users[target.ID]
			if !ok {
				return User{}, fmt.Errorf("user %d was not found", target.ID)
			}
			return user.User, nil
		}},
		{name: "UserByPhone", sqliteSupported: true, read: func() (User, error) {
			user, ok, err := s.UserByPhone(ctx, target.Phone)
			if err != nil {
				return User{}, err
			}
			if !ok {
				return User{}, fmt.Errorf("user %d was not found", target.ID)
			}
			return user, nil
		}},
		{name: "SearchContacts", sqliteSupported: true, read: func() (User, error) {
			users, err := s.SearchContacts(ctx, owner.ID, "Presence", 10)
			if err != nil {
				return User{}, err
			}
			return findUsers(users)
		}},
		{name: "ContactsWithUsers", read: func() (User, error) {
			contacts, _, err := s.ContactsWithUsers(ctx, owner.ID)
			if err != nil {
				return User{}, err
			}
			users := make([]User, len(contacts))
			for i, contact := range contacts {
				users[i] = contact.User
			}
			return findUsers(users)
		}},
		{name: "UsernameByHandle", sqliteSupported: true, read: func() (User, error) {
			resolution, ok, err := s.UsernameByHandle(ctx, "presence_target")
			if err != nil {
				return User{}, err
			}
			if !ok {
				return User{}, errors.New("username presence_target was not found")
			}
			return resolution.User, nil
		}},
		{name: "PeerSettingsForViewer", sqliteSupported: true, read: func() (User, error) {
			snapshot, ok, err := s.PeerSettingsForViewer(ctx, owner.ID, PeerDialogKey{PeerType: PeerTypeUser, PeerID: target.ID})
			if err != nil {
				return User{}, err
			}
			if !ok {
				return User{}, fmt.Errorf("peer %d was not found", target.ID)
			}
			return snapshot.User.User, nil
		}},
		{name: "PeerDialogsSnapshot", read: func() (User, error) {
			snapshot, err := s.PeerDialogsSnapshot(ctx, owner.ID, []PeerDialogKey{{PeerType: PeerTypeUser, PeerID: target.ID}})
			if err != nil {
				return User{}, err
			}
			user, ok := snapshot.Users[target.ID]
			if !ok {
				return User{}, fmt.Errorf("user %d was not hydrated", target.ID)
			}
			return user, nil
		}},
		{name: "DialogPinsPeerSnapshot", read: func() (User, error) {
			snapshot, err := s.DialogPinsPeerSnapshot(ctx, owner.ID, time.Now())
			if err != nil {
				return User{}, err
			}
			user, ok := snapshot.PeerDialogs.Users[target.ID]
			if !ok {
				return User{}, fmt.Errorf("user %d was not hydrated", target.ID)
			}
			return user, nil
		}},
		{name: "MessagesForLookupSnapshot", read: func() (User, error) {
			snapshot, err := s.MessagesForLookupSnapshot(ctx, owner.ID, []MessageLookup{{ID: directMessage.LocalID}})
			if err != nil {
				return User{}, err
			}
			user, ok := snapshot.Users[target.ID]
			if !ok {
				return User{}, fmt.Errorf("user %d was not hydrated", target.ID)
			}
			return user, nil
		}},
		{name: "ChatHistoryForMemberSnapshot", read: func() (User, error) {
			snapshot, err := s.ChatHistoryForMemberSnapshot(ctx, owner.ID, chat.ID, 0, 0, 0, 20)
			if err != nil {
				return User{}, err
			}
			user, ok := snapshot.Users[target.ID]
			if !ok {
				return User{}, fmt.Errorf("user %d was not hydrated", target.ID)
			}
			return user.User, nil
		}},
		{name: "ChatInfoForMemberSnapshot", read: func() (User, error) {
			snapshot, err := s.ChatInfoForMemberSnapshot(ctx, owner.ID, []int64{chat.ID})
			if err != nil {
				return User{}, err
			}
			user, ok := snapshot.Users[target.ID]
			if !ok {
				return User{}, fmt.Errorf("user %d was not hydrated", target.ID)
			}
			return user, nil
		}},
		{name: "ChannelHistoryUsersForViewer", read: func() (User, error) {
			users, err := s.ChannelHistoryUsersForViewer(ctx, owner.ID, []int64{target.ID})
			if err != nil {
				return User{}, err
			}
			return findChannelHistoryUser(users)
		}},
	}
	sqlite := os.Getenv("TG_DIALECT") == "sqlite"
	for _, test := range tests {
		if sqlite && !test.sqliteSupported {
			continue
		}
		t.Run(test.name, func(t *testing.T) {
			user, err := test.read()
			if err != nil {
				t.Fatalf("read hydrated user: %v", err)
			}
			if !user.IsOnline || user.LastSeenAt == nil || !user.LastSeenAt.Equal(expectedStatus.lastSeen) {
				t.Fatalf("hydrated user = %+v, want pending online status with last-seen timestamp %v", user, expectedStatus.lastSeen)
			}
		})
	}
}

func TestHighFrequencyHydrationReadsRetryOverlappingFlushes(t *testing.T) {
	pgtest.SkipSQLite(
		t,
		"uses PostgreSQL repeatable-read snapshots to force a flush between user query and status capture",
	)
	ctx := context.Background()
	s, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if s.highFrequencyState == nil {
		s.highFrequencyState = newHighFrequencyState(s, time.Hour)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()

	owner, err := s.CreateUser(ctx, "+15551279981")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	target, err := s.CreateUser(ctx, "+15551279982")
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	if _, err := s.q.InsertContact(ctx, db.InsertContactParams{OwnerID: owner.ID, ContactID: target.ID}); err != nil {
		t.Fatalf("insert contact: %v", err)
	}
	directMessage, _, _, duplicate, err := s.SendMessage(ctx, owner.ID, target.ID, "status retry fixture", 811, 0, 0)
	if err != nil || duplicate {
		t.Fatalf("send direct message: duplicate=%t err=%v", duplicate, err)
	}
	chat, err := s.CreateChat(ctx, owner.ID, "status retry chat", []int64{target.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	if err := s.q.InsertMessage(ctx, db.InsertMessageParams{
		OwnerID: owner.ID, LocalID: 812, PeerType: int16(PeerTypeChat), PeerID: chat.ID,
		FromID: target.ID, Message: "history status retry fixture", FanoutID: 812,
	}); err != nil {
		t.Fatalf("insert chat message: %v", err)
	}
	if _, err := s.ToggleDialogPin(ctx, owner.ID, DialogPinPeer{PeerType: PeerTypeUser, PeerID: target.ID}, true, time.Now()); err != nil {
		t.Fatalf("pin target dialog: %v", err)
	}

	baseQuerier := s.q
	control := &statusFlushRetryControl{
		flush: func() error { return s.highFrequencyState.flush(ctx) },
	}
	s.queryForDBTX = func(dbtx DBTX) Querier {
		return &flushAfterUsersByIDQuerier{Querier: db.New(dbtx), afterRead: control.afterRead}
	}
	s.q = &flushAfterContactsWithUsersQuerier{Querier: baseQuerier, afterRead: control.afterRead}
	defer func() { s.q = baseQuerier }()

	reads := []struct {
		name string
		read func() (User, error)
	}{
		{name: "contacts", read: func() (User, error) {
			contacts, _, err := s.ContactsWithUsers(ctx, owner.ID)
			if err != nil {
				return User{}, err
			}
			if len(contacts) != 1 {
				return User{}, fmt.Errorf("contacts returned %d rows", len(contacts))
			}
			return contacts[0].User, nil
		}},
		{name: "chat history", read: func() (User, error) {
			snapshot, err := s.ChatHistoryForMemberSnapshot(ctx, owner.ID, chat.ID, 0, 0, 0, 20)
			return snapshot.Users[target.ID].User, err
		}},
		{name: "chat info", read: func() (User, error) {
			snapshot, err := s.ChatInfoForMemberSnapshot(ctx, owner.ID, []int64{chat.ID})
			return snapshot.Users[target.ID], err
		}},
		{name: "peer dialogs", read: func() (User, error) {
			snapshot, err := s.PeerDialogsSnapshot(ctx, owner.ID, []PeerDialogKey{{PeerType: PeerTypeUser, PeerID: target.ID}})
			return snapshot.Users[target.ID], err
		}},
		{name: "pinned peer dialogs", read: func() (User, error) {
			snapshot, err := s.DialogPinsPeerSnapshot(ctx, owner.ID, time.Now())
			return snapshot.PeerDialogs.Users[target.ID], err
		}},
		{name: "message lookup", read: func() (User, error) {
			snapshot, err := s.MessagesForLookupSnapshot(ctx, owner.ID, []MessageLookup{{ID: directMessage.LocalID}})
			return snapshot.Users[target.ID], err
		}},
	}
	for _, test := range reads {
		t.Run(test.name, func(t *testing.T) {
			if err := s.SetUserStatus(ctx, target.ID, true); err != nil {
				t.Fatalf("set pending status: %v", err)
			}
			control.prepare()
			user, err := test.read()
			if err != nil {
				t.Fatalf("read hydrated user: %v", err)
			}
			if !user.IsOnline || user.LastSeenAt == nil {
				t.Fatalf("hydrated user = %+v, want online status persisted by the overlapping flush", user)
			}
			if got := control.readCount; got != 2 {
				t.Fatalf("user hydration queries = %d, want retry after the overlapping flush", got)
			}
			if control.flushErr != nil {
				t.Fatalf("flush between query and status capture: %v", control.flushErr)
			}
		})
	}
}

type statusFlushRetryControl struct {
	flush     func() error
	flushNext bool
	readCount int
	flushErr  error
}

func (control *statusFlushRetryControl) prepare() {
	control.flushNext = true
	control.readCount = 0
	control.flushErr = nil
}

func (control *statusFlushRetryControl) afterRead() {
	control.readCount++
	if !control.flushNext {
		return
	}
	control.flushNext = false
	control.flushErr = control.flush()
}

type flushAfterUsersByIDQuerier struct {
	Querier

	afterRead func()
}

func (querier *flushAfterUsersByIDQuerier) UsersByID(ctx context.Context, ids []int64) ([]db.UsersByIDRow, error) {
	rows, err := querier.Querier.UsersByID(ctx, ids)
	if err == nil {
		querier.afterRead()
	}
	return rows, err
}

func (querier *flushAfterUsersByIDQuerier) UsersByIDForViewer(ctx context.Context, arg db.UsersByIDForViewerParams) ([]db.UsersByIDForViewerRow, error) {
	rows, err := querier.Querier.UsersByIDForViewer(ctx, arg)
	if err == nil {
		querier.afterRead()
	}
	return rows, err
}

type flushAfterContactsWithUsersQuerier struct {
	Querier

	afterRead func()
}

func (querier *flushAfterContactsWithUsersQuerier) ContactsWithUsers(ctx context.Context, ownerID int64) ([]db.ContactsWithUsersRow, error) {
	rows, err := querier.Querier.ContactsWithUsers(ctx, ownerID)
	if err == nil {
		querier.afterRead()
	}
	return rows, err
}

func TestSQLiteHighFrequencyTickerRetainsStateAfterFailure(t *testing.T) {
	ctx := context.Background()
	interval := 25 * time.Millisecond
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "failed-high-frequency-flush.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(interval))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()

	first, err := s.CreateUser(ctx, "+15551279996")
	if err != nil {
		t.Fatalf("create first user: %v", err)
	}
	second, err := s.CreateUser(ctx, "+15551279995")
	if err != nil {
		t.Fatalf("create second user: %v", err)
	}
	logErrors := make(chan string, 1)
	s.log = slog.New(highFrequencyErrorHandler{errors: logErrors})
	if _, err := s.pool.Exec(ctx, `CREATE TRIGGER reject_status_flush BEFORE UPDATE ON users BEGIN SELECT RAISE(ABORT, 'reject status flush'); END`); err != nil {
		t.Fatalf("install flush failure trigger: %v", err)
	}
	if err := s.SetUserStatus(ctx, first.ID, true); err != nil {
		t.Fatalf("set first user online: %v", err)
	}
	writeReturnedAt := time.Now()
	select {
	case message := <-logErrors:
		if message != "flush SQLite high-frequency state" {
			t.Fatalf("ticker error log = %q, want flush failure", message)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ticker did not report the rejected flush")
	}
	if wait := time.Until(writeReturnedAt.Add(interval)); wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		<-timer.C
	}
	if err := s.SetUserStatus(ctx, second.ID, true); err == nil {
		t.Fatal("accepted a status write while the rejected batch could not persist")
	}
	if _, err := s.pool.Exec(ctx, `DROP TRIGGER reject_status_flush`); err != nil {
		t.Fatalf("remove flush failure trigger: %v", err)
	}
	if err := s.SetUserStatus(ctx, second.ID, true); err != nil {
		t.Fatalf("retry pending flush after removing trigger: %v", err)
	}
	stored, err := s.q.UserByID(ctx, first.ID)
	if err != nil {
		t.Fatalf("read persisted first status after retry: %v", err)
	}
	if !stored.IsOnline {
		t.Fatal("retry did not persist the original status before accepting the next update")
	}
}

func TestSQLiteHighFrequencyCloseReturnsFinalFlushFailure(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "failed-close-high-frequency.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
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

	user, err := s.CreateUser(ctx, "+15551279994")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := s.SetUserStatus(ctx, user.ID, true); err != nil {
		t.Fatalf("set online: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `CREATE TRIGGER reject_status_flush BEFORE UPDATE ON users BEGIN SELECT RAISE(ABORT, 'reject status flush'); END`); err != nil {
		t.Fatalf("install flush failure trigger: %v", err)
	}

	err = s.Close()
	closed = true
	if err == nil || !strings.Contains(err.Error(), "reject status flush") {
		t.Fatalf("close error = %v, want rejected final flush", err)
	}
}

func TestSQLiteTypingRateLimitResetsExpiredWindow(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "typing-window-reset.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()

	base := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	now := base
	s.now = func() time.Time { return now }
	cases := []struct {
		name             string
		denialOffset     time.Duration
		pastExpiryOffset time.Duration
		wantWait         time.Duration
	}{
		{name: "fractional remainder rounds up", denialOffset: 250 * time.Millisecond, pastExpiryOffset: 100 * time.Millisecond, wantWait: 10 * time.Second},
		{name: "subsecond remainder rounds up", denialOffset: 1250 * time.Millisecond, pastExpiryOffset: 250 * time.Millisecond, wantWait: 9 * time.Second},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			user, err := s.CreateUser(ctx, "+1555127999"+formatTestUserNumber(i))
			if err != nil {
				t.Fatalf("create user: %v", err)
			}
			cfg := RateLimitConfig{Limit: 1, Window: 10 * time.Second}
			now = base
			if result, err := s.CheckRateLimitCost(ctx, user.ID, TypingRateLimitSurface, cfg, 1); err != nil || result != nil {
				t.Fatalf("initial charge: result=%+v err=%v", result, err)
			}

			now = base.Add(tc.denialOffset)
			result, err := s.CheckRateLimitCost(ctx, user.ID, TypingRateLimitSurface, cfg, 1)
			if err != nil || result == nil || result.Wait != tc.wantWait || result.Wait%time.Second != 0 {
				t.Fatalf("denial at limit = %+v err=%v, want whole-second wait %s", result, err, tc.wantWait)
			}

			now = base.Add(cfg.Window + tc.pastExpiryOffset)
			if result, err := s.CheckRateLimitCost(ctx, user.ID, TypingRateLimitSurface, cfg, 1); err != nil || result != nil {
				t.Fatalf("charge after expiry: result=%+v err=%v, want reset allowance", result, err)
			}
			result, err = s.CheckRateLimitCost(ctx, user.ID, TypingRateLimitSurface, cfg, 1)
			if err != nil || result == nil || result.Wait != cfg.Window || result.Wait%time.Second != 0 {
				t.Fatalf("second charge after expiry = %+v err=%v, want count 1 and wait %s", result, err, cfg.Window)
			}
		})
	}
}

type highFrequencyErrorHandler struct {
	errors chan<- string
}

func (handler highFrequencyErrorHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelError
}

func (handler highFrequencyErrorHandler) Handle(_ context.Context, record slog.Record) error {
	select {
	case handler.errors <- record.Message:
	default:
	}
	return nil
}

func (handler highFrequencyErrorHandler) WithAttrs([]slog.Attr) slog.Handler { return handler }

func (handler highFrequencyErrorHandler) WithGroup(string) slog.Handler { return handler }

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
	if result, err := s.CheckRateLimitCost(ctx, user.ID, TypingRateLimitSurface, limit, 1); err != nil || result != nil {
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
	if result, err := s.CheckRateLimitCost(ctx, user.ID, TypingRateLimitSurface, limit, 1); err != nil || result != nil {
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
			Surface:   TypingRateLimitSurface,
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
