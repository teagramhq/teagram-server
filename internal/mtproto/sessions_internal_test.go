package mtproto

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestSessionRegistrySampleDeliveryLagLockContention(t *testing.T) {
	r := NewSessionRegistry()
	if !r.Add(1, &Conn{}) {
		t.Fatal("register connection")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	var calls atomic.Int64
	r.mu.Lock()
	result := make(chan DeliveryLagSample, 1)
	go func() {
		result <- r.SampleDeliveryLag(ctx, func(context.Context, int64) (int64, error) {
			calls.Add(1)
			return 1, nil
		})
	}()
	sample := <-result
	r.mu.Unlock()

	if sample.EligibleConnections != 1 || sample.SampledConnections != 0 || sample.Complete {
		t.Fatalf("lock-contention sample = %+v, want eligible=1, sampled=0, incomplete", sample)
	}
	if calls.Load() != 0 {
		t.Fatalf("account-head calls = %d, want 0 under lock contention", calls.Load())
	}
}

func TestSessionRegistryDeclaredLayerCountsLockContention(t *testing.T) {
	r := NewSessionRegistry()
	if !r.Add(1, &Conn{}) {
		t.Fatal("register connection")
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	result := make(chan ConnectionLayerCounts, 1)
	go func() {
		result <- r.DeclaredLayerCounts()
	}()

	select {
	case counts := <-result:
		if counts.EligibleConnections != 1 || counts.SampledConnections != 0 || counts.Complete {
			t.Fatalf("lock-contention counts = %+v, want eligible=1, sampled=0, incomplete", counts)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("declared layer count waited on the registry lock")
	}
}

func TestSessionRegistryDeclaredLayerCountsCapsSnapshot(t *testing.T) {
	r := NewSessionRegistry()
	for i := range deliveryLagSnapshotLimit + 1 {
		conn := &Conn{}
		conn.setDeclaredLayer(228)
		if !r.Add(int64(i+1), conn) {
			t.Fatalf("register connection %d", i)
		}
	}

	counts := r.DeclaredLayerCounts()
	if got := counts.ByLayer[228]; got != deliveryLagSnapshotLimit {
		t.Errorf("layer 228 count = %d, want snapshot cap %d", got, deliveryLagSnapshotLimit)
	}
	if counts.EligibleConnections != deliveryLagSnapshotLimit+1 || counts.SampledConnections != deliveryLagSnapshotLimit || counts.Complete {
		t.Errorf("capped counts = %+v, want eligible=%d, sampled=%d, incomplete", counts, deliveryLagSnapshotLimit+1, deliveryLagSnapshotLimit)
	}
}

func TestSessionRegistryTailnetConnectionsDoNotUseLimitedPathCap(t *testing.T) {
	r := NewSessionRegistry()
	if err := r.setMaxUserConns(1); err != nil {
		t.Fatalf("set user connection cap: %v", err)
	}

	limited := &Conn{}
	if !r.Add(7, limited) {
		t.Fatal("first limited connection was refused")
	}
	tailnet := &Conn{listenerPath: ListenerPathTailnet}
	if !r.Add(7, tailnet) {
		t.Fatal("tailnet connection was refused by the limited-path cap")
	}
	if got := len(r.Conns(7)); got != 2 {
		t.Fatalf("registered connections = %d, want both public and tailnet connections", got)
	}

	if r.Add(7, &Conn{}) {
		t.Fatal("second limited connection passed the public-path cap")
	}
	r.Remove(7, tailnet)
	if r.Add(7, &Conn{}) {
		t.Fatal("removing a tailnet connection freed a public-path slot")
	}
	r.Remove(7, limited)
	if !r.Add(7, &Conn{}) {
		t.Fatal("limited connection was refused after the limited connection left")
	}
}
