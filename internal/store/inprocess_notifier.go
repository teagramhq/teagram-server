package store

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
)

const defaultInProcessNotificationQueue = 256

var errInProcessListenerClosed = errors.New("store: in-process notification listener is closed")

// InProcessNotifier carries SQLite notifications to the same listener
// transport used by the Postgres store. A full subscriber queue drops events;
// callers recover the state through getDifference on their next poll.
type InProcessNotifier struct {
	mu       sync.Mutex
	capacity int
	nextID   uint64
	subs     map[uint64]*inProcessSubscription
	dropped  atomic.Uint64
	log      *slog.Logger
}

type inProcessSubscription struct {
	channels map[string]struct{}
	queue    chan *Notification
}

// NewInProcessNotifier creates a notifier with a bounded queue per listener.
// A nonpositive capacity selects the default queue size.
func NewInProcessNotifier(capacity int, logger *slog.Logger) *InProcessNotifier {
	if capacity <= 0 {
		capacity = defaultInProcessNotificationQueue
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &InProcessNotifier{capacity: capacity, subs: make(map[uint64]*inProcessSubscription), log: logger}
}

func (n *InProcessNotifier) Notify(ctx context.Context, channel, payload string) error {
	if ctx == nil {
		return errors.New("store: notification context is nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if channel == "" {
		return errors.New("store: notification channel is empty")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, sub := range n.subs {
		if _, ok := sub.channels[channel]; !ok {
			continue
		}
		notification := &Notification{Channel: channel, Payload: payload}
		select {
		case sub.queue <- notification:
		default:
			dropped := n.dropped.Add(1)
			if dropped&(dropped-1) == 0 {
				n.log.Warn("in-process notification queue full", "channel", channel, "dropped", dropped)
			}
		}
	}
	return nil
}

func (n *InProcessNotifier) NotifyTx(_ context.Context, tx NotifyingTx, channel, payload string) error {
	return tx.bufferNotification(channel, payload)
}

func (n *InProcessNotifier) Listen(ctx context.Context, _ string, channels []string) (NotificationTransport, error) {
	if ctx == nil {
		return nil, errors.New("store: listener context is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(channels) == 0 {
		return nil, errors.New("store: listener requires at least one channel")
	}
	accepted := make(map[string]struct{}, len(channels))
	for _, channel := range channels {
		if channel == "" {
			return nil, errors.New("store: listener channel is empty")
		}
		accepted[channel] = struct{}{}
	}
	sub := &inProcessSubscription{channels: accepted, queue: make(chan *Notification, n.capacity)}
	n.mu.Lock()
	n.nextID++
	id := n.nextID
	n.subs[id] = sub
	n.mu.Unlock()
	return &inProcessNotificationTransport{notifier: n, id: id, sub: sub}, nil
}

// Dropped reports notifications omitted because at least one listener queue
// was full. It is intended for operational checks and tests.
func (n *InProcessNotifier) Dropped() uint64 {
	return n.dropped.Load()
}

type inProcessNotificationTransport struct {
	notifier *InProcessNotifier
	id       uint64
	sub      *inProcessSubscription
	once     sync.Once
}

func (t *inProcessNotificationTransport) WaitForNotification(ctx context.Context) (*Notification, error) {
	if ctx == nil {
		return nil, errors.New("store: notification wait context is nil")
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case notification, ok := <-t.sub.queue:
		if !ok {
			return nil, errInProcessListenerClosed
		}
		return notification, nil
	}
}

func (t *inProcessNotificationTransport) Close(context.Context) error {
	t.once.Do(func() {
		t.notifier.mu.Lock()
		delete(t.notifier.subs, t.id)
		close(t.sub.queue)
		t.notifier.mu.Unlock()
	})
	return nil
}

var _ Notifier = (*InProcessNotifier)(nil)
var _ NotificationTransport = (*inProcessNotificationTransport)(nil)
