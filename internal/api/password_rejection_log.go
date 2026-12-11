package api

import (
	"sync"
	"time"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

// rejectOutcome names why an auth.checkPassword ended without a session. Each
// outcome names its own log line, so an investigation can tell a wrong password
// from a rate limit from a stale challenge. The zero value is no rejection: an
// internal failure or a success, which logs nothing.
type rejectOutcome string

// Outcomes of an auth.checkPassword that ends without a session.
const (
	outcomeFalseProof   rejectOutcome = "false_proof"
	outcomeNoPassword   rejectOutcome = "no_password"
	outcomeSRPIDInvalid rejectOutcome = "srp_id_invalid"
	outcomeRateLimited  rejectOutcome = "rate_limited"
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

// rejectLimiter names the limiter that answered a denied checkPassword. Callers
// pass only the constants below. The type does not stop a string literal from
// converting to it, so a new value needs a new constant here, not a literal.
type rejectLimiter string

const (
	rejectLimiterAccount rejectLimiter = "account"
	rejectLimiterIP      rejectLimiter = "ip"
)

// rejectLogKey names one suppression bucket: a server-resolved user id and the
// limiter that answered. The user id is resolved on the server from the pending
// login, so the key space is bounded by the user ids the server resolves, not by
// client input.
type rejectLogKey struct {
	userID  int64
	limiter rejectLimiter
}

// rejectLogWindow is the live bucket of one key. It holds the horizon the
// denials are counted against, the furthest end an overlap may move that horizon
// to, and the denials counted since the last written line. Every bucket in the
// map is armed by arm, so it always has a horizon and one queued expiry. The
// horizon starts at the exact deadline of the denial window that the last
// written line reported. The reach is one window past that deadline, so a
// continuous chain of overlapping buckets writes a line about once per window
// rather than never. A pruned bucket keeps no window; its count moves to
// rejectLog.owed.
type rejectLogWindow struct {
	until time.Time
	reach time.Time
	// suppressed counts the denials that landed in this bucket since its line.
	suppressed int64
	// span is the configured length of the limiter window the bucket serves.
	span time.Duration
	// setAt is this process's monotonic reading when the horizon was last set, by
	// the admission that armed the bucket or moved its horizon through overlap.
	// Expiry runs off it, never off a database deadline, so a clock offset between
	// this host and Postgres cannot move the drop point.
	setAt time.Time
	// queued is the expiry time of the one entry that is live for this key. Any
	// other entry for the key is stale and is discarded when it reaches the head.
	queued time.Time
}

// expiresAt is when the bucket may be retired: the configured window plus the
// retention after the admission that last set its horizon. The horizon's window
// ends within span of that admission, so the bucket outlives its window by at
// least rejectLogRetain, measured on this process's monotonic clock.
func (w rejectLogWindow) expiresAt() time.Time {
	return w.setAt.Add(w.span + rejectLogRetain)
}

// rejectLogExpiry is one entry in the expiry queue, at the monotonic time the
// bucket may be retired. An entry is stale when its bucket has since moved on.
type rejectLogExpiry struct {
	key rejectLogKey
	at  time.Time
}

// rejectLogExpiries is a min-heap of expiry entries ordered by expiry time.
// Buckets of different windows interleave, so the earliest expiry must be at the
// head for an unexpired long window not to hold back expired short ones.
type rejectLogExpiries []rejectLogExpiry

// push adds e and sifts it up to its place.
func (q *rejectLogExpiries) push(e rejectLogExpiry) {
	*q = append(*q, e)
	h := *q
	for i := len(h) - 1; i > 0; {
		parent := (i - 1) / 2
		if !h[i].at.Before(h[parent].at) {
			return
		}
		h[i], h[parent] = h[parent], h[i]
		i = parent
	}
}

// pop removes and returns the earliest deadline. It reports false on an empty
// heap.
func (q *rejectLogExpiries) pop() (rejectLogExpiry, bool) {
	h := *q
	if len(h) == 0 {
		return rejectLogExpiry{}, false
	}
	top := h[0]
	last := len(h) - 1
	h[0] = h[last]
	h = h[:last]
	*q = h
	for i := 0; ; {
		least := i
		if c := 2*i + 1; c < len(h) && h[c].at.Before(h[least].at) {
			least = c
		}
		if c := 2*i + 2; c < len(h) && h[c].at.Before(h[least].at) {
			least = c
		}
		if least == i {
			return top, true
		}
		h[i], h[least] = h[least], h[i]
		i = least
	}
}

// rejectLog decides which rate-limited auth.checkPassword denials write a line.
// Decisions use only database-issued deadlines and the configured window, never
// this process's clock, so a clock offset between replicas and the database
// cannot hide a line. The one exit that has no store window is the
// unparseable-client-address FLOOD_WAIT in checkPassword (passwords.go): it takes
// its boundary from this process's clock, truncated to the configured IP window,
// so every denial in that window shares one deadline. Its mutex is a leaf: it is
// taken alone and never held across a store call or a log write, so it has no
// lock order against any other lock. The zero value is ready to use.
type rejectLog struct {
	mu      sync.Mutex
	windows map[rejectLogKey]rejectLogWindow
	// owed holds the denials that a pruned bucket counted and no line has reported
	// yet. A key is in owed only while it has no window. The next written line for
	// the key takes its entry.
	owed   map[rejectLogKey]int64
	expiry rejectLogExpiries
}

// rejectLogs holds one rejectLog per store. Every listener's handler shares the
// one store, so a denial of an account window reaches the same line and the same
// count on whichever listener it arrived on. Keying by store keeps separate
// stores, as in tests, from sharing a log. The registry mutex is a leaf: it is
// taken alone, only to look up or add an entry.
var (
	rejectLogsMu sync.Mutex
	rejectLogs   = map[*store.Store]*rejectLog{}
)

func rejectLogFor(s *store.Store) *rejectLog {
	rejectLogsMu.Lock()
	defer rejectLogsMu.Unlock()
	l, ok := rejectLogs[s]
	if !ok {
		l = &rejectLog{}
		rejectLogs[s] = l
	}
	return l
}

// admit reports whether a denial writes a line. The denial belongs to the window
// ending at until, which opened at until - window. It is counted and not written
// when that window is the one the key's last line reported, or an earlier one.
// It is also counted, not written, when it opened before the reported horizon
// ended and ends no later than the reach: an overlapping bucket of the same user
// and limiter, which moves the horizon to its own end. A denial that would
// extend past the reach writes, so overlap alone cannot silence a continuous
// attack for longer than one window. Otherwise it writes, returns how many
// denials were counted since the last line, which this line carries, and makes
// until the key's horizon and until+window its reach. A zero until names no
// store window, so it takes the configured window containing now. now otherwise
// only drives expiry.
func (l *rejectLog) admit(key rejectLogKey, now, until time.Time, window time.Duration) (int64, bool) {
	if until.IsZero() {
		until = now.Truncate(window).Add(window)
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
	if seen && until.Add(-window).Before(w.until) && !until.After(w.reach) {
		// An overlapping bucket is counted, and the horizon moves to its end, but
		// never past the reach. Its expiry moves with the admission that set it.
		w.suppressed++
		w.until = until
		w.setAt = now
		l.windows[key] = w
		return 0, false
	}
	suppressed := l.takeOwed(key)
	if seen {
		suppressed += w.suppressed
	}
	l.arm(key, rejectLogWindow{until: until, reach: until.Add(window), span: window, setAt: now})
	return suppressed, true
}

// takeOwed returns the denials a pruned bucket still owed for key and clears
// them, because the line about to be written reports them. The caller holds l.mu.
func (l *rejectLog) takeOwed(key rejectLogKey) int64 {
	n := l.owed[key]
	delete(l.owed, key)
	return n
}

// arm stores the bucket for key with its horizon at w.until and queues its one
// live expiry entry at expiresAt. It is the only writer of queued and the only
// place an expiry entry is pushed, so the heap holds the live entry for each key
// plus stale ones, and the two cannot drift apart. The caller holds l.mu.
func (l *rejectLog) arm(key rejectLogKey, w rejectLogWindow) {
	if l.windows == nil {
		l.windows = make(map[rejectLogKey]rejectLogWindow)
	}
	w.queued = w.expiresAt()
	l.windows[key] = w
	l.expiry.push(rejectLogExpiry{key: key, at: w.queued})
}

// expireLocked retires at most rejectLogExpirePerCall buckets from the head of
// the expiry heap, which is the earliest expiry. now is this process's monotonic
// clock, so the comparison is between two readings of this host, never between
// a database deadline and the wall clock. A bucket is pruned once it has been
// over for rejectLogRetain. Its window goes with it, but a count it still owes
// moves to owed, so the next line for that key reports it. Each key has one live
// entry, the one its bucket queued. An entry that is not live is stale and is
// discarded. A live entry whose horizon moved on through overlap is requeued
// once, at its new expiry, so the heap holds at most one entry per key plus the
// stale ones not yet reached.
func (l *rejectLog) expireLocked(now time.Time) {
	for range rejectLogExpirePerCall {
		if len(l.expiry) == 0 || now.Before(l.expiry[0].at) {
			return
		}
		e, _ := l.expiry.pop()
		w, ok := l.windows[e.key]
		switch {
		case !ok:
		case !w.queued.Equal(e.at):
			// A stale entry: the key's live entry is a later one.
		case w.expiresAt().After(e.at):
			// The horizon moved on through overlapping buckets. The live entry waits
			// for the new expiry.
			l.arm(e.key, w)
		default:
			// The window is pruned. A count it still owes moves to owed, so the next
			// line for the key reports it.
			delete(l.windows, e.key)
			if w.suppressed > 0 {
				if l.owed == nil {
					l.owed = make(map[rejectLogKey]int64)
				}
				l.owed[e.key] += w.suppressed
			}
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
func (h *handlers) logCheckPasswordRejected(r *mtproto.Request, userID int64, outcome rejectOutcome) {
	h.log.Info("check password rejected", "outcome", string(outcome), "user_id", userID, "listener", listenerName(r.RateLimitListener))
}

// logCheckPasswordRateLimited writes the rate-limited line unless the same user
// and limiter already have a line for this denial window or an overlapping one.
// until is the exact end of the window that denied the request, and window is
// that limiter's configured length. The suppressed count rides on the next line
// written for that key.
func (h *handlers) logCheckPasswordRateLimited(r *mtproto.Request, userID int64, limiter rejectLimiter, until time.Time, window, wait time.Duration) {
	suppressed, ok := rejectLogFor(h.store).admit(rejectLogKey{userID: userID, limiter: limiter}, time.Now(), until, window)
	if !ok {
		return
	}
	h.log.Info("check password rejected", "outcome", string(outcomeRateLimited), "user_id", userID,
		"listener", listenerName(r.RateLimitListener), "limiter", string(limiter),
		"wait_seconds", int64(wait/time.Second), "suppressed", suppressed)
}
