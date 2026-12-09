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

const (
	// rejectLogRetain is how long a bucket outlives its window's deadline. A
	// denial from that window can reach admission after the deadline, and it must
	// still be recognised as a repeat of the window's line, not as a new window.
	rejectLogRetain = 2 * time.Minute
	// rejectLogExpirePerCall bounds the expiry work one admission does, so no
	// admission walks the whole map under the lock.
	rejectLogExpirePerCall = 4
)

// rejectLimiter names the limiter that answered a denied checkPassword. Only the
// constants below are valid, so a typo cannot open a second suppression bucket.
type rejectLimiter string

const (
	rejectLimiterAccount rejectLimiter = "account"
	rejectLimiterIP      rejectLimiter = "ip"
)

// rejectLogKey names one suppression bucket: a server-resolved user id and the
// limiter that answered. The user id comes from the pending login, so the key
// space is bounded by accounts that have a password, not by client input.
type rejectLogKey struct {
	userID  int64
	limiter rejectLimiter
}

// rejectLogWindow is the state of one bucket: the exact deadline of the denial
// window that the last written line reported, and the denials counted since.
type rejectLogWindow struct {
	until      time.Time
	suppressed int64
}

// rejectLogExpiry is one entry in the expiry queue, in the order buckets were
// written. An entry is stale when its bucket has since moved to a later window.
type rejectLogExpiry struct {
	key   rejectLogKey
	until time.Time
}

// rejectLog decides which rate-limited auth.checkPassword denials write a line.
// A window is identified by its exact deadline, so every denial of one limiter
// window shares one decision, however late it reaches admission. Its mutex is a
// leaf: it is taken alone and never held across a store call or a log write, so
// it has no lock order against any other lock. The zero value is ready to use.
type rejectLog struct {
	mu      sync.Mutex
	windows map[rejectLogKey]rejectLogWindow
	expiry  []rejectLogExpiry
}

// admit reports whether a denial for the window ending at until writes a line.
// A denial for the window the key's last line reported, or for an earlier one,
// is counted and not written. A denial for a later window writes, returns how
// many denials were counted since the last line, which this line carries, and
// makes until the key's window. now only drives expiry, never the decision.
func (l *rejectLog) admit(key rejectLogKey, now, until time.Time) (int64, bool) {
	if until.IsZero() {
		// A denial with no deadline names no window, so there is nothing to
		// suppress it against. It is written every time and keeps no bucket.
		return 0, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.expireLocked(now)
	w, seen := l.windows[key]
	if seen && !until.After(w.until) {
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
	l.windows[key] = rejectLogWindow{until: until}
	l.expiry = append(l.expiry, rejectLogExpiry{key: key, until: until})
	return suppressed, true
}

// expireLocked retires at most rejectLogExpirePerCall buckets from the head of
// the expiry queue. A bucket is dropped once its window has been over for
// rejectLogRetain and it owes no count. A stale queue entry, one whose bucket
// has moved on, is skipped. A bucket still holding a count stays, so its next
// line can carry the count.
func (l *rejectLog) expireLocked(now time.Time) {
	for range rejectLogExpirePerCall {
		if len(l.expiry) == 0 || now.Before(l.expiry[0].until.Add(rejectLogRetain)) {
			return
		}
		e := l.expiry[0]
		l.expiry = l.expiry[1:]
		if w, ok := l.windows[e.key]; ok && w.until.Equal(e.until) && w.suppressed == 0 {
			delete(l.windows, e.key)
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
// and limiter already have a line for this denial window. until is the exact end
// of the window that denied the request. The suppressed count rides on the next
// line written for that key.
func (h *handlers) logCheckPasswordRateLimited(r *mtproto.Request, userID int64, limiter rejectLimiter, until time.Time, wait time.Duration) {
	suppressed, ok := h.checkPasswordRejects.admit(rejectLogKey{userID: userID, limiter: limiter}, time.Now(), until)
	if !ok {
		return
	}
	h.log.Info("check password rejected", "outcome", outcomeRateLimited, "user_id", userID,
		"listener", listenerName(r.RateLimitListener), "limiter", string(limiter),
		"wait_seconds", int64(wait/time.Second), "suppressed", suppressed)
}
