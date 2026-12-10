package api

import (
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRejectLogAdmitWritesOncePerWindowAndCarriesCount(t *testing.T) {
	t.Parallel()
	var l rejectLog
	key := rejectLogKey{userID: 7, limiter: rejectLimiterAccount}
	t0 := time.Unix(1000, 0)
	const window = 10 * time.Second
	until := t0.Add(window)

	if n, ok := l.admit(key, t0, until, window); !ok || n != 0 {
		t.Fatalf("first denial = (%d, %v), want (0, true)", n, ok)
	}
	for i := range 4 {
		if _, ok := l.admit(key, t0.Add(time.Duration(i+1)*time.Second), until, window); ok {
			t.Fatalf("denial %d of the window wrote a line", i+1)
		}
	}
	// A denial of the same window that reaches admission after its deadline is
	// still a repeat of that window.
	if _, ok := l.admit(key, until.Add(time.Second), until, window); ok {
		t.Fatal("late denial of the same window wrote a line")
	}
	n, ok := l.admit(key, until.Add(time.Second), until.Add(window), window)
	if !ok || n != 5 {
		t.Fatalf("first denial of the next window = (%d, %v), want (5, true)", n, ok)
	}
}

// TestRejectLogLateDenialsOfOneWindowShareOneLine covers denials of one limiter
// window that were issued before its deadline but reach admission after it.
// Each one used to compare the local clock with the deadline and write its own
// line.
func TestRejectLogLateDenialsOfOneWindowShareOneLine(t *testing.T) {
	t.Parallel()
	var l rejectLog
	key := rejectLogKey{userID: 7, limiter: rejectLimiterAccount}
	t0 := time.Unix(1000, 0)
	const window = 10 * time.Second
	deadline := t0.Add(window)

	if _, ok := l.admit(key, t0, deadline, window); !ok {
		t.Fatal("first denial did not write")
	}
	late := deadline.Add(300 * time.Millisecond)
	for i := range 3 {
		if _, ok := l.admit(key, late, deadline, window); ok {
			t.Fatalf("late denial %d of the window wrote its own line", i+1)
		}
	}
}

// TestRejectLogEarlierWindowDenialIsCountedNotWritten checks that a denial for an
// earlier window arriving after a later window's line is counted into that line,
// and does not reopen the earlier window.
func TestRejectLogEarlierWindowDenialIsCountedNotWritten(t *testing.T) {
	t.Parallel()
	var l rejectLog
	key := rejectLogKey{userID: 7, limiter: rejectLimiterAccount}
	t0 := time.Unix(1000, 0)
	const window = 10 * time.Second
	d1 := t0.Add(window)
	d2 := d1.Add(window)

	if _, ok := l.admit(key, t0, d2, window); !ok {
		t.Fatal("later window's first denial did not write")
	}
	if _, ok := l.admit(key, t0, d1, window); ok {
		t.Fatal("earlier window's late denial wrote a line")
	}
	if _, ok := l.admit(key, t0, d2, window); ok {
		t.Fatal("repeat of the later window wrote a line")
	}
	n, ok := l.admit(key, d2, d2.Add(window), window)
	if !ok || n != 2 {
		t.Fatalf("next window after the counted denials = (%d, %v), want (2, true)", n, ok)
	}
}

// TestRejectLogWindowBoundaryIsExact pins the boundaries of an overlap. A denial
// whose window opened one nanosecond before the reported horizon is an
// overlapping bucket and is counted. A bucket ending exactly at the reach, one
// window past the reported deadline, is still counted. A bucket ending one
// nanosecond past the reach writes.
func TestRejectLogWindowBoundaryIsExact(t *testing.T) {
	t.Parallel()
	var l rejectLog
	key := rejectLogKey{userID: 9, limiter: rejectLimiterIP}
	t0 := time.Unix(2000, 0)
	const window = 9300 * time.Millisecond
	deadline := t0.Add(window)
	reach := deadline.Add(window)

	if _, ok := l.admit(key, t0, deadline, window); !ok {
		t.Fatal("first denial did not write")
	}
	if _, ok := l.admit(key, t0, deadline, window); ok {
		t.Fatal("denial with the same deadline wrote a line")
	}
	// The overlapping bucket opens one nanosecond before the reported end, so it
	// is counted, and the horizon moves to its own end.
	horizon := deadline.Add(window - time.Nanosecond)
	if _, ok := l.admit(key, t0, horizon, window); ok {
		t.Fatal("overlapping bucket one nanosecond before the window end wrote a line")
	}
	// A bucket opening exactly at the reported deadline overlaps the moved horizon
	// and ends exactly at the reach, so it is still counted and moves the horizon
	// to the reach.
	if _, ok := l.admit(key, deadline, reach, window); ok {
		t.Fatal("bucket ending exactly at the reach wrote a line")
	}
	// One nanosecond further, the overlap would pass the reach, so the bucket
	// writes and carries the three counted denials.
	n, ok := l.admit(key, deadline.Add(time.Nanosecond), reach.Add(time.Nanosecond), window)
	if !ok || n != 3 {
		t.Fatalf("bucket ending one nanosecond past the reach = (%d, %v), want (3, true)", n, ok)
	}
}

// TestRejectLogOverlappingBucketsShareOneLine covers one user's IP denials from
// several client-address buckets. Each bucket has its own deadline, so the
// buckets overlap and each would have written its own line. One line per
// overlapping stretch is written, and the counts from the others ride on it.
func TestRejectLogOverlappingBucketsShareOneLine(t *testing.T) {
	t.Parallel()
	var l rejectLog
	key := rejectLogKey{userID: 7, limiter: rejectLimiterIP}
	t0 := time.Unix(1000, 0)
	const window = 10 * time.Second

	if n, ok := l.admit(key, t0, t0.Add(window), window); !ok || n != 0 {
		t.Fatalf("first bucket = (%d, %v), want (0, true)", n, ok)
	}
	// Two more buckets opened inside the first one's window.
	for i := range 2 {
		start := t0.Add(time.Duration(i+1) * time.Second)
		if _, ok := l.admit(key, start, start.Add(window), window); ok {
			t.Fatalf("overlapping bucket %d wrote its own line", i+1)
		}
	}
	// The bucket opening at 10s overlaps the extended overlap, so it is counted
	// too and moves the horizon to 20s. The next line waits for a window that
	// opens at 20s.
	if _, ok := l.admit(key, t0.Add(10*time.Second), t0.Add(20*time.Second), window); ok {
		t.Fatal("bucket opening inside the extended overlap wrote a line")
	}
	n, ok := l.admit(key, t0.Add(20*time.Second), t0.Add(30*time.Second), window)
	if !ok || n != 3 {
		t.Fatalf("window after the overlap = (%d, %v), want (3, true)", n, ok)
	}
}

// TestRejectLogOverlappingChainWritesAgainPastBound runs a continuous chain of
// buckets, each opening one second before the one before ends. Overlap is counted
// only up to the reach, one window past the last line's deadline, so the chain
// writes again each time it outruns that reach. No denial is lost on the way.
func TestRejectLogOverlappingChainWritesAgainPastBound(t *testing.T) {
	t.Parallel()
	var l rejectLog
	key := rejectLogKey{userID: 7, limiter: rejectLimiterIP}
	t0 := time.Unix(1000, 0)
	const window = 10 * time.Second
	const step = 9 * time.Second
	const buckets = 14 // openings at 0s, 9s, ..., 117s

	var written []time.Duration
	var carried int64
	for i := range buckets {
		start := time.Duration(i) * step
		n, ok := l.admit(key, t0.Add(start), t0.Add(start+window), window)
		if ok {
			written = append(written, start)
			carried += n
		}
	}
	// The bucket at 0s writes and reaches 20s. The one at 9s ends at 19s, inside
	// the reach, so it is counted. The one at 18s ends at 28s, past the reach, so
	// it writes and carries that count. The pattern repeats, a line every 18s.
	want := []time.Duration{0, 18 * time.Second, 36 * time.Second, 54 * time.Second, 72 * time.Second, 90 * time.Second, 108 * time.Second}
	if !slices.Equal(written, want) {
		t.Fatalf("lines written at %v, want %v", written, want)
	}
	// Every denial is a written line, carried by one, or still counted.
	pending := l.windows[key].suppressed
	if got := int64(len(written)) + carried + pending; got != buckets {
		t.Fatalf("accounted for %d of %d denials (lines %d, carried %d, pending %d)", got, buckets, len(written), carried, pending)
	}
}

func TestRejectLogKeysAreIndependent(t *testing.T) {
	t.Parallel()
	var l rejectLog
	t0 := time.Unix(1000, 0)
	const window = time.Minute
	until := t0.Add(window)
	if _, ok := l.admit(rejectLogKey{userID: 7, limiter: rejectLimiterAccount}, t0, until, window); !ok {
		t.Fatal("account denial for user 7 did not write")
	}
	if _, ok := l.admit(rejectLogKey{userID: 7, limiter: rejectLimiterIP}, t0, until, window); !ok {
		t.Fatal("ip denial for user 7 was suppressed by its account line")
	}
	if _, ok := l.admit(rejectLogKey{userID: 8, limiter: rejectLimiterAccount}, t0, until, window); !ok {
		t.Fatal("account denial for user 8 was suppressed by user 7's line")
	}
}

// TestRejectLogZeroDeadlineUsesTheConfiguredWindow checks a denial that names no
// store window. It takes the configured window containing now, so the first one
// writes and the rest of that window are counted, never written line by line.
func TestRejectLogZeroDeadlineUsesTheConfiguredWindow(t *testing.T) {
	t.Parallel()
	var l rejectLog
	key := rejectLogKey{userID: 3, limiter: rejectLimiterIP}
	t0 := time.Unix(1000, 0)
	const window = 10 * time.Second

	if n, ok := l.admit(key, t0, time.Time{}, window); !ok || n != 0 {
		t.Fatalf("first zero-deadline denial = (%d, %v), want (0, true)", n, ok)
	}
	for i := range 2 {
		if _, ok := l.admit(key, t0.Add(time.Duration(i+1)*time.Second), time.Time{}, window); ok {
			t.Fatalf("zero-deadline denial %d of the window wrote a line", i+1)
		}
	}
	if _, ok := l.windows[key]; !ok {
		t.Fatal("zero-deadline denials kept no bucket, so they cannot be suppressed")
	}
}

// TestRejectLogConcurrentAdmitWritesOneLinePerWindow runs many denials of one key
// and window at once. The mutex is what bounds the flood, so exactly one of them
// may write.
func TestRejectLogConcurrentAdmitWritesOneLinePerWindow(t *testing.T) {
	t.Parallel()
	var l rejectLog
	key := rejectLogKey{userID: 9, limiter: rejectLimiterAccount}
	t0 := time.Unix(1000, 0)
	const window = time.Minute
	until := t0.Add(window)
	const denials = 64

	var wrote atomic.Int64
	var wg sync.WaitGroup
	for range denials {
		wg.Go(func() {
			if _, ok := l.admit(key, t0, until, window); ok {
				wrote.Add(1)
			}
		})
	}
	wg.Wait()
	if got := wrote.Load(); got != 1 {
		t.Fatalf("%d concurrent denials of one window wrote %d lines, want 1", denials, got)
	}
}

// TestRejectLogExpiresAFewBucketsPerAdmission checks that expiry is bounded: one
// admission retires at most rejectLogExpirePerCall buckets, and the rest follow
// on later admissions. A bucket owing a count is retired with it.
func TestRejectLogExpiresAFewBucketsPerAdmission(t *testing.T) {
	t.Parallel()
	var l rejectLog
	t0 := time.Unix(1000, 0)
	const window = time.Second
	until := t0.Add(window)
	counted := rejectLogKey{userID: 100, limiter: rejectLimiterAccount}
	const quietKeys = 10

	for id := range quietKeys {
		if _, ok := l.admit(rejectLogKey{userID: int64(id), limiter: rejectLimiterAccount}, t0, until, window); !ok {
			t.Fatalf("quiet key %d did not write", id)
		}
	}
	if _, ok := l.admit(counted, t0, until, window); !ok {
		t.Fatal("counted key did not write")
	}
	if _, ok := l.admit(counted, t0, until, window); ok {
		t.Fatal("suppressed denial wrote a line")
	}

	late := until.Add(rejectLogRetain)
	before := len(l.windows)
	if _, ok := l.admit(rejectLogKey{userID: 200, limiter: rejectLimiterAccount}, late, late.Add(time.Minute), time.Minute); !ok {
		t.Fatal("fresh key did not write")
	}
	if dropped := before + 1 - len(l.windows); dropped > rejectLogExpirePerCall {
		t.Fatalf("one admission dropped %d buckets, want at most %d", dropped, rejectLogExpirePerCall)
	}
	if len(l.windows) == before+1 {
		t.Fatal("expired buckets were not retired at all")
	}

	for id := range 10 {
		if _, ok := l.admit(rejectLogKey{userID: int64(300 + id), limiter: rejectLimiterAccount}, late, late.Add(time.Minute), time.Minute); !ok {
			t.Fatalf("fresh key %d did not write", id)
		}
	}
	for id := range quietKeys {
		if _, ok := l.windows[rejectLogKey{userID: int64(id), limiter: rejectLimiterAccount}]; ok {
			t.Fatalf("expired quiet key %d was never retired", id)
		}
	}
	if _, ok := l.windows[counted]; ok {
		t.Fatal("expired counted bucket kept its window")
	}
	if got := l.owed[counted]; got != 1 {
		t.Fatalf("owed count of the pruned bucket = %d, want 1", got)
	}
	n, ok := l.admit(counted, late, late.Add(window), window)
	if !ok || n != 1 {
		t.Fatalf("counted key after its window = (%d, %v), want (1, true): the pruned count must ride on the next line", n, ok)
	}
}

// TestRejectLogCarriesCountAcrossPrune checks that pruning an expired window
// keeps the denials it owed, so the next line for that key reports them. The
// pruning comes from an unrelated admission, and the count is read once: the
// line after the carry starts from zero.
func TestRejectLogCarriesCountAcrossPrune(t *testing.T) {
	t.Parallel()
	var l rejectLog
	t0 := time.Unix(1000, 0)
	const window = time.Second
	key := rejectLogKey{userID: 50, limiter: rejectLimiterAccount}
	other := rejectLogKey{userID: 51, limiter: rejectLimiterAccount}

	if _, ok := l.admit(key, t0, t0.Add(window), window); !ok {
		t.Fatal("first denial did not write")
	}
	for range 3 {
		if _, ok := l.admit(key, t0, t0.Add(window), window); ok {
			t.Fatal("repeat of the window wrote a line")
		}
	}

	late := t0.Add(window + rejectLogRetain)
	if _, ok := l.admit(other, late, late.Add(window), window); !ok {
		t.Fatal("unrelated admission did not write")
	}
	if got := l.owed[key]; got != 3 {
		t.Fatalf("owed count after the prune = %d, want 3", got)
	}
	if _, ok := l.windows[key]; ok {
		t.Fatal("pruned window was kept")
	}
	for k, w := range l.windows {
		if w.until.IsZero() || w.queued.IsZero() {
			t.Fatalf("live bucket %v has no horizon or queued entry: %+v", k, w)
		}
	}

	n, ok := l.admit(key, late, late.Add(window), window)
	if !ok || n != 3 {
		t.Fatalf("first denial after the prune = (%d, %v), want (3, true)", n, ok)
	}
	if _, ok := l.admit(key, late, late.Add(window), window); ok {
		t.Fatal("repeat after the carried line wrote a line")
	}
	if n, ok := l.admit(key, late.Add(window), late.Add(2*window), window); !ok || n != 1 {
		t.Fatalf("next window after the carry = (%d, %v), want (1, true): the carried count must not repeat", n, ok)
	}
}

// TestRejectLogRekeyedBucketSurvivesStaleExpiry checks that a bucket which moved
// to a later window is not dropped when the queue entry of its earlier window
// expires.
func TestRejectLogRekeyedBucketSurvivesStaleExpiry(t *testing.T) {
	t.Parallel()
	var l rejectLog
	t0 := time.Unix(1000, 0)
	const window = time.Second
	key := rejectLogKey{userID: 1, limiter: rejectLimiterAccount}
	other := rejectLogKey{userID: 2, limiter: rejectLimiterAccount}
	d1 := t0.Add(window)
	d2 := t0.Add(3 * time.Second)

	if _, ok := l.admit(key, t0, d1, window); !ok {
		t.Fatal("first window did not write")
	}
	if _, ok := l.admit(key, t0.Add(2*time.Second), d2, window); !ok {
		t.Fatal("later window did not write")
	}
	// Past the first entry's expiry, before the live one's: the stale entry is
	// popped here and must not drop the bucket.
	late := t0.Add(2*time.Minute + 2*time.Second)
	if _, ok := l.admit(other, late, late.Add(time.Minute), time.Minute); !ok {
		t.Fatal("other key did not write")
	}
	if _, ok := l.windows[key]; !ok {
		t.Fatal("live bucket was dropped by its stale earlier queue entry")
	}
}

// TestRejectLogContinuousChainKeepsOneExpiryPerKey runs a continuous attack for
// many windows on one key. Its expiry queue must stay bounded by the retention
// span, not grow with the number of lines the attack has written.
func TestRejectLogContinuousChainKeepsOneExpiryPerKey(t *testing.T) {
	t.Parallel()
	var l rejectLog
	key := rejectLogKey{userID: 7, limiter: rejectLimiterIP}
	t0 := time.Unix(1000, 0)
	const window = 10 * time.Second
	const step = 9 * time.Second
	const buckets = 2000

	for i := range buckets {
		start := time.Duration(i) * step
		l.admit(key, t0.Add(start), t0.Add(start+window), window)
	}
	// Only entries whose windows are still inside the retention span can be
	// queued. At one line per 18s with a 2 minute retention, that is a handful.
	const bound = 16
	if n := len(l.expiry); n > bound {
		t.Fatalf("expiry queue holds %d entries after %d denials, want at most %d", n, buckets, bound)
	}
}

// TestRejectLogExpiriesPopsEarliestDeadlineFirst checks the expiry heap returns
// entries in deadline order whatever order they were pushed in.
func TestRejectLogExpiriesPopsEarliestDeadlineFirst(t *testing.T) {
	t.Parallel()
	var q rejectLogExpiries
	t0 := time.Unix(1000, 0)
	offsets := []int{5, 1, 9, 3, 7, 2, 8, 0, 6, 4, 4}
	for i, off := range offsets {
		q.push(rejectLogExpiry{key: rejectLogKey{userID: int64(i)}, at: t0.Add(time.Duration(off) * time.Second)})
	}
	var prev time.Time
	for i := range offsets {
		e, ok := q.pop()
		if !ok {
			t.Fatalf("pop %d reported an empty heap with %d entries left", i, len(offsets)-i)
		}
		if i > 0 && e.at.Before(prev) {
			t.Fatalf("pop %d returned %s after %s, want non-decreasing deadlines", i, e.at, prev)
		}
		prev = e.at
	}
	if len(q) != 0 {
		t.Fatalf("heap holds %d entries after popping all, want none", len(q))
	}
}

// TestRejectLogRetiresShortWindowBucketsBehindLongHead checks mixed windows: a
// long-window bucket admitted first must not keep already-expired short-window
// buckets from being retired behind it.
func TestRejectLogRetiresShortWindowBucketsBehindLongHead(t *testing.T) {
	t.Parallel()
	var l rejectLog
	t0 := time.Unix(1000, 0)
	const shortWindow = 10 * time.Second
	const longWindow = time.Hour
	const shortKeys = 8
	long := rejectLogKey{userID: 1, limiter: rejectLimiterIP}

	if _, ok := l.admit(long, t0, t0.Add(longWindow), longWindow); !ok {
		t.Fatal("long-window denial did not write")
	}
	for id := range shortKeys {
		key := rejectLogKey{userID: int64(10 + id), limiter: rejectLimiterAccount}
		if _, ok := l.admit(key, t0, t0.Add(shortWindow), shortWindow); !ok {
			t.Fatalf("short-window key %d did not write", id)
		}
	}

	// Every short window is past its retention; the long head is not.
	late := t0.Add(shortWindow + rejectLogRetain + time.Second)
	for id := range shortKeys {
		key := rejectLogKey{userID: int64(100 + id), limiter: rejectLimiterAccount}
		if _, ok := l.admit(key, late, late.Add(shortWindow), shortWindow); !ok {
			t.Fatalf("fresh key %d did not write", id)
		}
	}
	for id := range shortKeys {
		key := rejectLogKey{userID: int64(10 + id), limiter: rejectLimiterAccount}
		if _, ok := l.windows[key]; ok {
			t.Fatalf("expired short-window key %d sat behind the unexpired long head", id)
		}
	}
	if _, ok := l.windows[long]; !ok {
		t.Fatal("unexpired long-window bucket was retired early")
	}
}

// TestRejectLogHostClockAheadKeepsBucketForItsWindow checks that expiry does not
// read the database deadline against this host's clock. The host here runs three
// minutes ahead of the database, so the deadline already looks three minutes in
// the past when the first denial arrives. A repeat within the window must still
// be suppressed, because the bucket is kept for its window on the monotonic clock.
func TestRejectLogHostClockAheadKeepsBucketForItsWindow(t *testing.T) {
	t.Parallel()
	var l rejectLog
	key := rejectLogKey{userID: 4, limiter: rejectLimiterAccount}
	t0 := time.Unix(1000, 0)
	const window = time.Minute
	const skew = 3 * time.Minute
	dbDeadline := t0.Add(window - skew)

	if _, ok := l.admit(key, t0, dbDeadline, window); !ok {
		t.Fatal("first denial did not write")
	}
	if _, ok := l.admit(key, t0.Add(30*time.Second), dbDeadline, window); ok {
		t.Fatal("repeat denial inside the window wrote a line: the bucket was dropped on the clock offset")
	}
}
