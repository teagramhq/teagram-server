package mtproto

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConnEnsuresAccountActivityOnlyWhenDue(t *testing.T) {
	conn := &Conn{}
	now := time.Date(2026, time.December, 19, 12, 0, 0, 0, time.UTC)
	var touches atomic.Int32
	touch := func() (time.Time, error) {
		touches.Add(1)
		return now.Add(time.Hour), nil
	}
	ensure := func(userID int64) error {
		return conn.EnsureAccountActivity(context.Background(), userID, func() time.Time { return now }, touch)
	}

	if err := ensure(1); err != nil {
		t.Fatalf("ensure first activity: %v", err)
	}
	now = now.Add(time.Hour - time.Nanosecond)
	if err := ensure(1); err != nil {
		t.Fatalf("ensure recent activity: %v", err)
	}
	if got := touches.Load(); got != 1 {
		t.Fatalf("touches before deadline = %d, want 1", got)
	}

	now = now.Add(time.Nanosecond)
	if err := ensure(1); err != nil {
		t.Fatalf("ensure due activity: %v", err)
	}
	if got := touches.Load(); got != 2 {
		t.Fatalf("touches at deadline = %d, want 2", got)
	}

	if err := ensure(2); err != nil {
		t.Fatalf("ensure different account: %v", err)
	}
	if got := touches.Load(); got != 3 {
		t.Fatalf("touches after account change = %d, want 3", got)
	}
}

func TestConnConcurrentAccountActivityChecksShareTouch(t *testing.T) {
	conn := &Conn{}
	now := time.Date(2026, time.December, 19, 12, 0, 0, 0, time.UTC)
	started := make(chan struct{})
	release := make(chan struct{})
	var touches atomic.Int32
	firstTouch := func() (time.Time, error) {
		touches.Add(1)
		close(started)
		<-release
		return now.Add(time.Hour), nil
	}
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- conn.EnsureAccountActivity(context.Background(), 1, func() time.Time { return now }, firstTouch)
	}()
	<-started

	secondContext := &activityWaitContext{Context: context.Background(), waiting: make(chan struct{})}
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- conn.EnsureAccountActivity(secondContext, 1, func() time.Time { return now }, func() (time.Time, error) {
			touches.Add(1)
			return now.Add(time.Hour), nil
		})
	}()
	<-secondContext.waiting
	close(release)

	if err := <-firstDone; err != nil {
		t.Fatalf("first activity check: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second activity check: %v", err)
	}
	if got := touches.Load(); got != 1 {
		t.Fatalf("concurrent touches = %d, want 1", got)
	}
}

func TestConnDoesNotCacheFailedAccountActivityCheck(t *testing.T) {
	conn := &Conn{}
	now := time.Date(2026, time.December, 19, 12, 0, 0, 0, time.UTC)
	wantErr := errors.New("database unavailable")
	var touches atomic.Int32
	touch := func() (time.Time, error) {
		if touches.Add(1) == 1 {
			return time.Time{}, wantErr
		}
		return now.Add(time.Hour), nil
	}

	if err := conn.EnsureAccountActivity(context.Background(), 1, func() time.Time { return now }, touch); !errors.Is(err, wantErr) {
		t.Fatalf("first activity check error = %v, want %v", err, wantErr)
	}
	if err := conn.EnsureAccountActivity(context.Background(), 1, func() time.Time { return now }, touch); err != nil {
		t.Fatalf("retry activity check: %v", err)
	}
	if got := touches.Load(); got != 2 {
		t.Fatalf("touches after retry = %d, want 2", got)
	}
}

func TestAccountActivityTouchStateWaitDoesNotExposePendingResult(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	state := &accountActivityTouchState{
		nextCheck: time.Date(2026, time.December, 19, 13, 0, 0, 0, time.UTC),
		done:      make(chan struct{}),
		err:       errors.New("not published"),
	}

	nextCheck, err, completed := state.wait(ctx)
	if completed {
		t.Fatal("pending activity result was reported complete")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("pending activity wait error = %v, want context cancellation", err)
	}
	if !nextCheck.IsZero() {
		t.Fatalf("pending activity wait exposed next check %v", nextCheck)
	}
}

func TestConnCanceledActivityCheckDoesNotCancelWaiter(t *testing.T) {
	conn := &Conn{}
	now := time.Date(2026, time.December, 19, 12, 0, 0, 0, time.UTC)
	started := make(chan struct{})
	release := make(chan struct{})
	var touches atomic.Int32
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- conn.EnsureAccountActivity(context.Background(), 1, func() time.Time { return now }, func() (time.Time, error) {
			touches.Add(1)
			close(started)
			<-release
			return time.Time{}, context.Canceled
		})
	}()
	<-started

	waitContext := &activityWaitContext{Context: context.Background(), waiting: make(chan struct{})}
	waiterDone := make(chan error, 1)
	go func() {
		waiterDone <- conn.EnsureAccountActivity(waitContext, 1, func() time.Time { return now }, func() (time.Time, error) {
			touches.Add(1)
			return now.Add(time.Hour), nil
		})
	}()
	<-waitContext.waiting
	close(release)

	if err := <-firstDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("first activity check error = %v, want context cancellation", err)
	}
	if err := <-waiterDone; err != nil {
		t.Fatalf("waiter activity check: %v", err)
	}
	if got := touches.Load(); got != 2 {
		t.Fatalf("touches after canceled check = %d, want 2", got)
	}
}

type activityWaitContext struct {
	context.Context

	waiting chan struct{}
	once    sync.Once
}

func (c *activityWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}
