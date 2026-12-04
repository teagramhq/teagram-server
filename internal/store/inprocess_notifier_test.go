package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/store"
)

func TestInProcessNotifierKeepsSubscribedPayloadOrder(t *testing.T) {
	ctx := context.Background()
	notifier := store.NewInProcessNotifier(4)
	listener, err := notifier.Listen(ctx, "", []string{store.ChannelUpdates})
	if err != nil {
		t.Fatalf("listen for updates: %v", err)
	}
	t.Cleanup(func() {
		if err := listener.Close(ctx); err != nil {
			t.Errorf("close listener: %v", err)
		}
	})

	for _, notification := range []store.Notification{
		{Channel: store.ChannelUpdates, Payload: "first"},
		{Channel: store.ChannelTyping, Payload: "ignored"},
		{Channel: store.ChannelUpdates, Payload: "second"},
	} {
		if err := notifier.Notify(ctx, notification.Channel, notification.Payload); err != nil {
			t.Fatalf("publish %q: %v", notification.Payload, err)
		}
	}
	for _, want := range []string{"first", "second"} {
		got, err := listener.WaitForNotification(ctx)
		if err != nil {
			t.Fatalf("wait for %q: %v", want, err)
		}
		if got.Channel != store.ChannelUpdates || got.Payload != want {
			t.Fatalf("notification = %+v, want updates/%q", got, want)
		}
	}
}

func TestInProcessNotifierDropsOverflowForLaterPollRecovery(t *testing.T) {
	ctx := context.Background()
	notifier := store.NewInProcessNotifier(1)
	listener, err := notifier.Listen(ctx, "", []string{store.ChannelUpdates})
	if err != nil {
		t.Fatalf("listen for updates: %v", err)
	}
	t.Cleanup(func() {
		if err := listener.Close(ctx); err != nil {
			t.Errorf("close listener: %v", err)
		}
	})
	if err := notifier.Notify(ctx, store.ChannelUpdates, "before-drop"); err != nil {
		t.Fatalf("publish first update: %v", err)
	}
	if err := notifier.Notify(ctx, store.ChannelUpdates, "dropped"); err != nil {
		t.Fatalf("publish overflowing update: %v", err)
	}
	if got := notifier.Dropped(); got != 1 {
		t.Fatalf("dropped notification count = %d, want 1", got)
	}
	first, err := listener.WaitForNotification(ctx)
	if err != nil || first.Payload != "before-drop" {
		t.Fatalf("first notification = %+v, %v; want before-drop", first, err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if got, err := listener.WaitForNotification(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("overflow notification = %+v, %v; want a dropped event and poll recovery", got, err)
	}
}
