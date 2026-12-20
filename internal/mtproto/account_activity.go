package mtproto

import (
	"context"
	"errors"
	"time"
)

type accountActivityTouchState struct {
	userID    int64
	nextCheck time.Time
	done      chan struct{}
	err       error
}

func (s *accountActivityTouchState) wait(ctx context.Context) (time.Time, error, bool) {
	select {
	case <-s.done:
		return s.nextCheck, s.err, true
	default:
	}
	select {
	case <-s.done:
		return s.nextCheck, s.err, true
	case <-ctx.Done():
		return time.Time{}, ctx.Err(), false
	}
}

// EnsureAccountActivity runs touch once the previous database-derived deadline
// has passed. Concurrent requests on the same connection share an in-flight
// check and its result.
func (c *Conn) EnsureAccountActivity(ctx context.Context, userID int64, now func() time.Time, touch func() (time.Time, error)) error {
	if c == nil || userID <= 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if now == nil {
		now = time.Now
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		current := c.accountActivityTouch.Load()
		if current != nil {
			nextCheck, touchErr, completed := current.wait(ctx)
			if !completed {
				return touchErr
			}
			if touchErr != nil {
				if !errors.Is(touchErr, context.Canceled) && !errors.Is(touchErr, context.DeadlineExceeded) {
					return touchErr
				}
				continue
			}
			if current.userID == userID && now().Before(nextCheck) {
				return nil
			}
		}

		next := &accountActivityTouchState{userID: userID, done: make(chan struct{})}
		if !c.accountActivityTouch.CompareAndSwap(current, next) {
			continue
		}

		next.nextCheck, next.err = touch()
		if next.err != nil {
			c.accountActivityTouch.CompareAndSwap(next, nil)
		}
		close(next.done)
		return next.err
	}
}
