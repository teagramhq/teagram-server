package mtproto

import (
	"slices"
	"testing"
	"time"

	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/layercompat"
)

func TestRPCReplayTombstonesAreBoundedAndReleased(t *testing.T) {
	t.Parallel()
	const (
		authKey = 1
		session = 2
	)

	cache := &rpcReplayCache{}
	requestCount := rpcReplayMaxEntries + rpcReplayAdmissionTombstones
	for i := range requestCount {
		msgID := int64(i+1) * 4
		if verdict, _ := cache.begin(authKey, session, msgID, layercompat.TierCurrent); verdict != rpcReplayExecute {
			t.Fatalf("begin(%d) = %v, want execute", msgID, verdict)
		}
	}
	if got := len(cache.recentlyEvictedIDs) - cache.recentlyEvictedHead; got != rpcReplayAdmissionTombstones {
		t.Fatalf("recently evicted IDs = %d, want admission limit %d", got, rpcReplayAdmissionTombstones)
	}
	if got := len(cache.recentlyEvictedSet); got != rpcReplayAdmissionTombstones {
		t.Fatalf("recently evicted index size = %d, want admission limit %d", got, rpcReplayAdmissionTombstones)
	}

	if verdict, _ := cache.begin(authKey, session, 4, layercompat.TierCurrent); verdict != rpcReplayDrop {
		t.Fatalf("begin(evicted ID) = %v, want silent drop", verdict)
	}
	if verdict, _ := cache.begin(authKey, session, 0, layercompat.TierCurrent); verdict != rpcReplayTooLow {
		t.Fatalf("begin(unseen low-water ID) = %v, want too-low", verdict)
	}
	newID := int64(requestCount+1) * 4
	if verdict, _ := cache.begin(authKey, session, newID, layercompat.TierCurrent); verdict != rpcReplayRateLimited {
		t.Fatalf("begin(new ID at cap) = %v, want rate limited", verdict)
	}

	// Results for requests already admitted can still evict older entries by
	// bytes. The reserved cache window keeps those evictions inside the hard cap.
	pending := append([]int64(nil), cache.order...)
	wire := make([]byte, rpcReplayMaxEntryBytes)
	for _, msgID := range pending {
		cache.record(authKey, session, msgID, rpcReplayResult{wire: wire, tier: layercompat.TierCurrent})
	}
	if got := len(cache.recentlyEvictedIDs) - cache.recentlyEvictedHead; got > rpcReplayMaxEvictedIDs {
		t.Fatalf("recently evicted IDs after pending results = %d, exceed hard cap %d", got, rpcReplayMaxEvictedIDs)
	}
	if got := len(cache.recentlyEvictedSet); got != len(cache.recentlyEvictedIDs)-cache.recentlyEvictedHead {
		t.Fatalf("recently evicted index size after pending results = %d, want %d", got, len(cache.recentlyEvictedIDs)-cache.recentlyEvictedHead)
	}

	expired := cache.recentlyEvictedEpoch.Add(rpcReplayDispatchWindow + 2*time.Second)
	cache.pruneRecentlyEvicted(expired)
	if cache.recentlyEvictedIDs != nil || cache.recentlyEvictedSet != nil ||
		cache.recentlyEvictedSetPeak != 0 || cache.recentlyEvictedBatches != nil ||
		!cache.recentlyEvictedEpoch.IsZero() {
		t.Fatal("expired tombstone storage was not released")
	}
}

func TestRPCReplayTombstoneBatchesPruneFromFront(t *testing.T) {
	t.Parallel()
	epoch := time.Now()
	cache := &rpcReplayCache{
		recentlyEvictedIDs:   []int64{4, 8, 12, 16},
		recentlyEvictedEpoch: epoch,
		recentlyEvictedBatches: []rpcReplayExpiryBatch{
			{expiresAfter: rpcReplayDispatchWindow + time.Second, count: 2},
			{expiresAfter: rpcReplayDispatchWindow + 2*time.Second, count: 2},
		},
	}

	cache.pruneRecentlyEvicted(epoch.Add(rpcReplayDispatchWindow + 1500*time.Millisecond))
	if got := cache.recentlyEvictedIDs; len(got) != 2 || got[0] != 12 || got[1] != 16 {
		t.Fatalf("IDs after pruning the expired prefix = %v, want [12 16]", got)
	}
	if got := cache.recentlyEvictedBatches; len(got) != 1 || got[0].count != 2 {
		t.Fatalf("batches after pruning the expired prefix = %v, want one batch of 2", got)
	}

	cache.pruneRecentlyEvicted(epoch.Add(rpcReplayDispatchWindow + 3*time.Second))
	if cache.recentlyEvictedIDs != nil || cache.recentlyEvictedBatches != nil || !cache.recentlyEvictedEpoch.IsZero() {
		t.Fatal("fully expired tombstone storage was not released")
	}
}

func TestRPCReplayTombstoneIndexTracksPruneAndCompacts(t *testing.T) {
	t.Parallel()
	epoch := time.Now().Add(-(rpcReplayDispatchWindow + 2*time.Second))
	ids := []int64{4, 8, 12, 16, 20, 24, 28, 32}
	set := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	cache := &rpcReplayCache{
		authKey:                1,
		session:                2,
		lowWater:               32,
		recentlyEvictedIDs:     ids,
		recentlyEvictedSet:     set,
		recentlyEvictedSetPeak: len(set),
		recentlyEvictedEpoch:   epoch,
		recentlyEvictedBatches: []rpcReplayExpiryBatch{
			{expiresAfter: rpcReplayDispatchWindow + time.Second, count: 5},
			{expiresAfter: rpcReplayDispatchWindow + 30*time.Second, count: 3},
		},
	}

	cache.pruneRecentlyEvicted(time.Now())
	if got := len(cache.recentlyEvictedSet); got != 3 {
		t.Fatalf("live tombstone index size = %d, want 3", got)
	}
	if cache.recentlyEvictedSetPeak != 3 {
		t.Fatalf("tombstone index peak after compaction = %d, want 3", cache.recentlyEvictedSetPeak)
	}
	for _, id := range []int64{4, 8, 12, 16, 20} {
		if _, ok := cache.recentlyEvictedSet[id]; ok {
			t.Errorf("expired msg_id %d remains in tombstone index", id)
		}
	}
	for _, id := range []int64{24, 28, 32} {
		if _, ok := cache.recentlyEvictedSet[id]; !ok {
			t.Errorf("live msg_id %d is missing from tombstone index", id)
		}
	}
	if verdict, _ := cache.begin(1, 2, 24, layercompat.TierCurrent); verdict != rpcReplayDrop {
		t.Fatalf("begin(live evicted ID) = %v, want silent drop", verdict)
	}
	if verdict, _ := cache.begin(1, 2, 4, layercompat.TierCurrent); verdict != rpcReplayTooLow {
		t.Fatalf("begin(expired evicted ID) = %v, want too-low", verdict)
	}

	cache.pruneRecentlyEvicted(epoch.Add(rpcReplayDispatchWindow + 31*time.Second))
	if cache.recentlyEvictedSet != nil || cache.recentlyEvictedSetPeak != 0 {
		t.Fatal("fully expired tombstone index was not released")
	}
}

// What a connection keeps for the scopes it left shares one budget for result
// bytes, one for evicted IDs, and one window of source encoders.
func TestRPCReplayParkedScopesShareBounds(t *testing.T) {
	t.Parallel()
	const authKey = 1
	cache := &rpcReplayCache{}
	wire := make([]byte, rpcReplayMaxEntryBytes)
	const perScope = rpcReplayMaxBytes / rpcReplayMaxEntryBytes
	for session := range int64(rpcReplayMaxParked + 1) {
		cache.switchTo(authKey, session)
		for i := range int64(perScope) {
			msgID := (i + 1) * 4
			cache.begin(authKey, session, msgID, layercompat.TierCurrent)
			cache.record(authKey, session, msgID, rpcReplayResult{wire: wire, message: &tg.BoolTrue{}})
		}
	}
	if got := len(cache.parked); got != rpcReplayMaxParked {
		t.Fatalf("parked scopes = %d, want %d", got, rpcReplayMaxParked)
	}
	bytes, sources := 0, 0
	for _, scope := range append(cache.parked, cache) {
		if scope != cache {
			bytes += scope.bytes
		}
		for _, result := range scope.results {
			if result != nil && result.message != nil {
				sources++
			}
		}
	}
	if sources > rpcReplayMaxSources {
		t.Errorf("source encoders = %d, want at most %d", sources, rpcReplayMaxSources)
	}
	if bytes > rpcReplayMaxBytes {
		t.Errorf("parked result bytes = %d, want at most %d", bytes, rpcReplayMaxBytes)
	}
	// The scope left last keeps its answers; an older one only drops resends.
	cache.switchTo(authKey, rpcReplayMaxParked-1)
	if verdict, _ := cache.begin(authKey, rpcReplayMaxParked-1, 4, layercompat.TierCurrent); verdict != rpcReplayAnswer {
		t.Errorf("resend in the scope left last = %v, want its answer", verdict)
	}
	cache.switchTo(authKey, 1)
	if verdict, _ := cache.begin(authKey, 1, 4, layercompat.TierCurrent); verdict != rpcReplayDrop {
		t.Errorf("resend in an older scope = %v, want silent drop", verdict)
	}
}

// Leaving a scope must not free the room its evicted IDs take.
func TestRPCReplayRateLimitCountsParkedScopes(t *testing.T) {
	t.Parallel()
	const authKey = 1
	cache := &rpcReplayCache{}
	cache.switchTo(authKey, 1)
	for i := range rpcReplayMaxEntries + rpcReplayAdmissionTombstones {
		if verdict, _ := cache.begin(authKey, 1, int64(i+1)*4, layercompat.TierCurrent); verdict != rpcReplayExecute {
			t.Fatalf("begin %d = %v, want execute", i, verdict)
		}
	}
	cache.switchTo(authKey, 2)
	if verdict, _ := cache.begin(authKey, 2, 4, layercompat.TierCurrent); verdict != rpcReplayRateLimited {
		t.Fatalf("new ID in another scope = %v, want rate limited", verdict)
	}
	if wait := cache.retryAfter(time.Now()); wait <= time.Second {
		t.Errorf("retry after %s, want the wait for the parked IDs to expire", wait)
	}
}

// The scopes left keep their source encoders, so the one window bounds them
// across the whole connection, the longest left giving its up first.
func TestRPCReplaySourcesAreBoundedAcrossScopes(t *testing.T) {
	t.Parallel()
	const authKey = 1
	cache := &rpcReplayCache{}
	answer := func(session, msgID int64) {
		t.Helper()
		if verdict, _ := cache.begin(authKey, session, msgID, layercompat.TierCurrent); verdict != rpcReplayExecute {
			t.Fatalf("begin %d = %d, want execute", msgID, verdict)
		}
		cache.record(authKey, session, msgID, rpcReplayResult{wire: []byte{1}, message: &tg.BoolTrue{}})
	}
	held := func(scope *rpcReplayCache) (n int) {
		for _, result := range scope.results {
			if result != nil && result.message != nil {
				n++
			}
		}
		return n
	}
	requireHeld := func(want ...int) {
		t.Helper()
		got := make([]int, 0, len(cache.parked)+1)
		for _, scope := range cache.parked {
			got = append(got, held(scope))
		}
		got = append(got, held(cache))
		if !slices.Equal(got, want) {
			t.Fatalf("source encoders per scope, longest left first = %v, want %v", got, want)
		}
	}

	const half = rpcReplayMaxSources / 2
	msgID := int64(0)
	for _, session := range []int64{1, 2} {
		cache.switchTo(authKey, session)
		for range half {
			msgID += 4
			answer(session, msgID)
		}
	}
	requireHeld(half, half)
	cache.switchTo(authKey, 3)
	for range half + 1 {
		msgID += 4
		answer(3, msgID)
	}
	requireHeld(0, half-1, half+1)
}
