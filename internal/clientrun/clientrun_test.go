package clientrun_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/clientrun"
)

type fakeClient func(context.Context, func(context.Context) error) error

func (client fakeClient) Run(ctx context.Context, f func(context.Context) error) error {
	return client(ctx, f)
}

func TestRunSucceedsOnlyWhenCallbackRanAndSucceeded(t *testing.T) {
	t.Parallel()
	callbackErr := errors.New("callback failed")
	stopErr := errors.New("connection died")
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	// Each client mimics one way gotd's Client.Run reports the callback.
	neverRuns := fakeClient(func(context.Context, func(context.Context) error) error { return nil })
	neverRunsAndFails := fakeClient(func(context.Context, func(context.Context) error) error { return stopErr })
	dropsError := fakeClient(func(ctx context.Context, f func(context.Context) error) error {
		_ = f(ctx) //nolint:errcheck // gotd drops the error once its context ended.
		return nil
	})
	replacesError := fakeClient(func(ctx context.Context, f func(context.Context) error) error {
		_ = f(ctx) //nolint:errcheck // gotd reports the failure that stopped it instead.
		return stopErr
	})
	wrapsError := fakeClient(func(ctx context.Context, f func(context.Context) error) error {
		if err := f(ctx); err != nil {
			return fmt.Errorf("callback: %w", err)
		}
		return nil
	})

	tests := []struct {
		name     string
		ctx      context.Context
		client   fakeClient
		callback error
		want     []error
	}{
		{name: "never ran", ctx: context.Background(), client: neverRuns, want: []error{clientrun.ErrCallbackNotRun}},
		{name: "never ran before deadline", ctx: expired, client: neverRuns, want: []error{clientrun.ErrCallbackNotRun, context.DeadlineExceeded}},
		{name: "never ran with client error", ctx: context.Background(), client: neverRunsAndFails, want: []error{stopErr}},
		{name: "error dropped", ctx: context.Background(), client: dropsError, callback: callbackErr, want: []error{callbackErr}},
		{name: "error replaced", ctx: context.Background(), client: replacesError, callback: callbackErr, want: []error{callbackErr, stopErr}},
		{name: "error wrapped", ctx: context.Background(), client: wrapsError, callback: callbackErr, want: []error{callbackErr}},
		{name: "succeeded", ctx: context.Background(), client: wrapsError},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := clientrun.Run(test.ctx, test.client, func(context.Context) error { return test.callback })
			if len(test.want) == 0 && err != nil {
				t.Fatalf("error = %v, want none", err)
			}
			for _, want := range test.want {
				if !errors.Is(err, want) {
					t.Fatalf("error = %v, want %v", err, want)
				}
			}
		})
	}
}

// gotd drops the callback's error once the context has ended, so an ended
// context must not excuse the failure here either.
func TestRunKeepsCallbackErrorAfterContextEnded(t *testing.T) {
	t.Parallel()
	callbackErr := errors.New("callback failed")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dropsError := fakeClient(func(ctx context.Context, f func(context.Context) error) error {
		_ = f(ctx) //nolint:errcheck // gotd drops the error once its context ended.
		return nil
	})

	err := clientrun.Run(ctx, dropsError, func(ctx context.Context) error {
		cancel()
		<-ctx.Done()
		return callbackErr
	})
	if !errors.Is(err, callbackErr) {
		t.Fatalf("error = %v, want %v", err, callbackErr)
	}
}
