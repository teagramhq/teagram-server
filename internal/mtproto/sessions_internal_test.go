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
	conn := &Conn{}
	conn.setDeclaredLayer(228)
	if !r.Add(1, conn) {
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
		if counts.ByLayer[228] != 1 || counts.EligibleConnections != 1 || counts.SampledConnections != 1 || !counts.Complete {
			t.Fatalf("lock-contention counts = %+v, want exact layer 228 count and complete snapshot", counts)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("declared layer count waited on the registry lock")
	}
}

func TestSessionRegistryDeclaredLayerCountsExactBeyondSnapshotLimit(t *testing.T) {
	r := NewSessionRegistry()
	conns := make([]*Conn, deliveryLagSnapshotLimit+1)
	for i := range conns {
		conn := &Conn{}
		conn.setDeclaredLayer(228)
		if !r.Add(int64(i+1), conn) {
			t.Fatalf("register connection %d", i)
		}
		conns[i] = conn
	}

	counts := r.DeclaredLayerCounts()
	if got := counts.ByLayer[228]; got != len(conns) {
		t.Errorf("layer 228 count = %d, want %d", got, len(conns))
	}
	if counts.EligibleConnections != len(conns) || counts.SampledConnections != len(conns) || !counts.Complete {
		t.Errorf("initial counts = %+v, want eligible=sampled=%d, complete", counts, len(conns))
	}

	unknown := &Conn{}
	if !r.Add(deliveryLagSnapshotLimit+2, unknown) {
		t.Fatal("register unknown-layer connection")
	}
	conns[0].setDeclaredLayer(233)
	counts = r.DeclaredLayerCounts()
	if counts.ByLayer[228] != len(conns)-1 || counts.ByLayer[233] != 1 || counts.Unknown != 1 {
		t.Errorf("counts after redeclaration = %+v, want layer 228=%d, layer 233=1, unknown=1", counts, len(conns)-1)
	}
	if counts.EligibleConnections != len(conns)+1 || counts.SampledConnections != len(conns)+1 || !counts.Complete {
		t.Errorf("counts after registration = %+v, want eligible=sampled=%d, complete", counts, len(conns)+1)
	}

	r.Remove(1, conns[0])
	r.Remove(deliveryLagSnapshotLimit+2, unknown)
	counts = r.DeclaredLayerCounts()
	if counts.ByLayer[228] != len(conns)-1 || counts.ByLayer[233] != 0 || counts.Unknown != 0 {
		t.Errorf("counts after removal = %+v, want layer 228=%d, layer 233=0, unknown=0", counts, len(conns)-1)
	}
	if counts.EligibleConnections != len(conns)-1 || counts.SampledConnections != len(conns)-1 || !counts.Complete {
		t.Errorf("counts after removal = %+v, want eligible=sampled=%d, complete", counts, len(conns)-1)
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
