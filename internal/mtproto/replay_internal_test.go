package mtproto

import (
	"testing"
	"time"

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
		cache.record(authKey, session, msgID, wire, nil, layercompat.TierCurrent)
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
