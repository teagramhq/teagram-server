package store_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/store"
)

func TestNotificationSchedulerIsolatesBlockedKeys(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	scheduler := store.NewNotificationSchedulerForTest(ctx)
	defer scheduler.Stop()

	aStarted := make(chan struct{})
	releaseA := make(chan struct{})
	aSecond := make(chan struct{})
	bDone := make(chan struct{})
	if !scheduler.Submit("a", ctx, false, func(context.Context) {
		close(aStarted)
		<-releaseA
	}) {
		t.Fatal("submit first A task")
	}
	select {
	case <-aStarted:
	case <-time.After(time.Second):
		t.Fatal("first A task did not start")
	}
	if !scheduler.Submit("a", ctx, false, func(context.Context) {
		close(aSecond)
	}) {
		t.Fatal("submit second A task")
	}
	if !scheduler.Submit("b", ctx, false, func(context.Context) {
		close(bDone)
	}) {
		t.Fatal("submit B task")
	}
	select {
	case <-bDone:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("B task waited behind blocked A task")
	}
	select {
	case <-aSecond:
		t.Fatal("same-key A task ran out of order")
	default:
	}
	for range store.NotificationQueueLimitForTest() * 2 {
		scheduler.Submit("a", ctx, false, func(context.Context) {})
	}
	cDone := make(chan struct{})
	if !scheduler.Submit("c", ctx, false, func(context.Context) {
		close(cDone)
	}) {
		t.Fatal("a full A lane rejected an unrelated C task")
	}
	select {
	case <-cDone:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("C task waited behind the full A lane")
	}
	close(releaseA)
	select {
	case <-aSecond:
	case <-time.After(time.Second):
		t.Fatal("second A task did not run after the first completed")
	}
}

func TestNotificationSchedulerCoalescesAndBoundsPendingWork(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	scheduler := store.NewNotificationSchedulerForTest(ctx)
	defer scheduler.Stop()

	started := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32
	done := make(chan struct{})
	if !scheduler.Submit("user", ctx, true, func(context.Context) {
		runs.Add(1)
		close(started)
		<-release
	}) {
		t.Fatal("submit initial task")
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("initial task did not start")
	}
	for range store.NotificationQueueLimitForTest() * 4 {
		if !scheduler.Submit("user", ctx, true, func(context.Context) {
			runs.Add(1)
			close(done)
		}) {
			t.Fatal("coalescible task was rejected")
		}
	}
	pending := scheduler.Pending()
	if pending != 1 {
		t.Fatalf("pending coalescible tasks = %d, want one", pending)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("coalesced task did not run")
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("scheduler runs = %d, want initial plus one coalesced task", got)
	}
}

func TestNotificationSchedulerCapsOneOwnersPendingWork(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	scheduler := store.NewNotificationSchedulerForTest(ctx)

	aStarted := make(chan struct{})
	releaseA := make(chan struct{})
	bStarted := make(chan struct{})
	releaseB := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releaseA)
			close(releaseB)
		})
	}
	defer func() {
		release()
		scheduler.Stop()
	}()
	if !scheduler.Submit("a", ctx, false, func(context.Context) {
		close(aStarted)
		<-releaseA
	}) {
		t.Fatal("submit first A task")
	}
	select {
	case <-aStarted:
	case <-time.After(time.Second):
		t.Fatal("first A task did not start")
	}
	if !scheduler.Submit("b", ctx, false, func(context.Context) {
		close(bStarted)
		<-releaseB
	}) {
		t.Fatal("submit first B task")
	}
	select {
	case <-bStarted:
	case <-time.After(time.Second):
		t.Fatal("first B task did not start")
	}

	acceptedA := 0
	for range store.NotificationQueueLimitForTest() * 2 {
		if scheduler.Submit("a", ctx, false, func(context.Context) {}) {
			acceptedA++
		}
	}
	if want := store.NotificationLanePendingLimitForTest(); acceptedA != want {
		t.Fatalf("accepted A pending tasks = %d, want per-owner cap %d", acceptedA, want)
	}
	if got := scheduler.Pending(); got != acceptedA {
		t.Fatalf("pending callbacks = %d, want %d", got, acceptedA)
	}

	bNudge := make(chan struct{})
	if !scheduler.Submit("b", ctx, false, func(context.Context) {
		close(bNudge)
	}) {
		t.Fatal("B nudge was rejected by A's pending work")
	}
	release()
	select {
	case <-bNudge:
	case <-time.After(time.Second):
		t.Fatal("B nudge did not run")
	}
}

// A batch's notification keeps the pts it starts after when a later post's
// notification replaces it in the queue, so the one delivery still covers it.
func TestNotificationSchedulerKeepsBatchStartWhenCoalescing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ranged := func(after, through int) context.Context {
		return store.WithChannelPostThrough(store.WithChannelPostBatch(ctx, after), through)
	}
	for name, c := range map[string]struct {
		queued []context.Context
		want   [2]int // starts after, stops at (0: no stop)
	}{
		"batch then post":  {[]context.Context{store.WithChannelPostBatch(ctx, 5), ctx}, [2]int{5, 0}},
		"post then batch":  {[]context.Context{ctx, store.WithChannelPostBatch(ctx, 5)}, [2]int{5, 0}},
		"batch then batch": {[]context.Context{store.WithChannelPostBatch(ctx, 5), store.WithChannelPostBatch(ctx, 9)}, [2]int{5, 0}},
		"range then range": {[]context.Context{ranged(5, 7), ranged(7, 9)}, [2]int{5, 9}},
		"range then batch": {[]context.Context{ranged(5, 7), store.WithChannelPostBatch(ctx, 7)}, [2]int{5, 0}},
		"batch then range": {[]context.Context{store.WithChannelPostBatch(ctx, 5), ranged(6, 8)}, [2]int{5, 0}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			scheduler := store.NewNotificationSchedulerForTest(t.Context())
			defer scheduler.Stop()
			started, release := make(chan struct{}), make(chan struct{})
			// Deferred after Stop, so it runs first: Stop waits for the running task.
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			if !scheduler.Submit("post:1", ctx, true, func(context.Context) {
				close(started)
				<-release
			}) {
				t.Fatal("submit running task")
			}
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("running task did not start")
			}
			got := make(chan [2]int, 1)
			for _, taskCtx := range c.queued {
				if !scheduler.Submit("post:1", taskCtx, true, func(ctx context.Context) {
					afterPts, _ := store.ChannelPostBatchFromContext(ctx)
					got <- [2]int{afterPts, store.ChannelPostThroughFromContext(ctx)}
				}) {
					t.Fatal("submit queued task")
				}
			}
			unblock()
			select {
			case bounds := <-got:
				if bounds != c.want {
					t.Fatalf("batch runs over pts %v, want %v", bounds, c.want)
				}
			case <-time.After(time.Second):
				t.Fatal("coalesced task did not run")
			}
		})
	}
}
