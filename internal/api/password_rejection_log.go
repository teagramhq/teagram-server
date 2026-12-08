package api

import (
	"sync"
	"time"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

// Outcomes of an auth.checkPassword that ends without a session. Each names its
// own log line, so an investigation can tell a wrong password from a rate limit
// from a stale challenge.
const (
	outcomeFalseProof   = "false_proof"
	outcomeNoPassword   = "no_password"
	outcomeSRPIDInvalid = "srp_id_invalid"
	outcomeRateLimited  = "rate_limited"
)

// rejectLogKey names one suppression bucket: a server-resolved user id and the
// limiter that answered. The user id comes from the pending login, so the key
// space is bounded by accounts that have a password, not by client input.
type rejectLogKey struct {
	userID  int64
	limiter string
}

// rejectLogWindow is the state of one bucket: the end of the denial window that
// the last written line reported, and the denials seen since that line.
type rejectLogWindow struct {
	until      time.Time
	suppressed int64
}

// rejectLogSweepEvery is how often admission sweeps expired buckets. The sweep
// walks the whole map under the lock, so it runs on a timer rather than on every
// written line; the map is bounded by accounts with a password either way.
const rejectLogSweepEvery = time.Minute

// rejectLog decides which rate-limited auth.checkPassword denials write a line.
// Its mutex is a leaf: it is taken alone and never held across a store call or
// a log write, so it has no lock order against any other lock. The zero value is
// ready to use.
type rejectLog struct {
	mu        sync.Mutex
	windows   map[rejectLogKey]rejectLogWindow
	nextSweep time.Time
}

// admit reports whether a denial at now writes a line. A denial inside the
// window that the last line for key reported (now before until) is suppressed.
// Otherwise it writes, returns how many denials were suppressed since the last
// line, which this line carries, and starts a window ending at until.
func (l *rejectLog) admit(key rejectLogKey, now, until time.Time) (int64, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	w, seen := l.windows[key]
	if seen && now.Before(w.until) {
		w.suppressed++
		l.windows[key] = w
		return 0, false
	}
	var suppressed int64
	if seen {
		suppressed = w.suppressed
	}
	if l.windows == nil {
		l.windows = make(map[rejectLogKey]rejectLogWindow)
	}
	if !now.Before(l.nextSweep) {
		l.pruneLocked(now)
		l.nextSweep = now.Add(rejectLogSweepEvery)
	}
	l.windows[key] = rejectLogWindow{until: until}
	return suppressed, true
}

// pruneLocked drops buckets whose window has ended and that owe no count. A
// bucket still holding a count stays until its next line carries that count.
func (l *rejectLog) pruneLocked(now time.Time) {
	for key, w := range l.windows {
		if !now.Before(w.until) && w.suppressed == 0 {
			delete(l.windows, key)
		}
	}
}

// listenerName names the listener scope a request arrived on, for log lines.
func listenerName(l store.RateLimitListener) string {
	if l == store.RateLimitListenerPublic {
		return "public"
	}
	return "tailnet"
}

// logCheckPasswordRejected writes the line for a proof that ended without a
// session. It carries only the outcome, the server-resolved user id and the
// listener: never the proof, the challenge, or the stored password material.
func (h *handlers) logCheckPasswordRejected(r *mtproto.Request, userID int64, outcome string) {
	h.log.Info("check password rejected", "outcome", outcome, "user_id", userID, "listener", listenerName(r.RateLimitListener))
}

// logCheckPasswordRateLimited writes the rate-limited line unless the same user
// and limiter already have a line in this denial window. until is the exact end
// of that window, so the first denial of the next window is never suppressed.
// The suppressed count rides on the next line written for that key.
func (h *handlers) logCheckPasswordRateLimited(r *mtproto.Request, userID int64, limiter string, until time.Time, wait time.Duration) {
	suppressed, ok := h.checkPasswordRejects.admit(rejectLogKey{userID: userID, limiter: limiter}, time.Now(), until)
	if !ok {
		return
	}
	h.log.Info("check password rejected", "outcome", outcomeRateLimited, "user_id", userID,
		"listener", listenerName(r.RateLimitListener), "limiter", limiter,
		"wait_seconds", int64(wait/time.Second), "suppressed", suppressed)
}
