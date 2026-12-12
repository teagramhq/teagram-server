package mtproto_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/crypto"
	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

// lookupLatencyTracer holds the reply to the next temporary-key lookup for
// delay after the database has evaluated the lookup, as a slow return path
// would. The database computes the remaining lifetime before the reply starts.
type lookupLatencyTracer struct {
	armed atomic.Bool
	delay time.Duration
}

type delayedLookupKey struct{}

func (t *lookupLatencyTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if isTemporaryLookup(data.SQL) && t.armed.CompareAndSwap(true, false) {
		return context.WithValue(ctx, delayedLookupKey{}, true)
	}
	return ctx
}

func (t *lookupLatencyTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if ctx.Value(delayedLookupKey{}) == true {
		time.Sleep(t.delay)
	}
}

func isTemporaryLookup(sql string) bool {
	return strings.Contains(sql, "FROM temporary_auth_keys temp") && strings.Contains(sql, "temporary_remaining_micros")
}

// TestTemporaryKeyExpiryIgnoresLookupLatency checks that a temporary key's
// expiry is anchored before the lookup, so latency between the database's
// remaining-time read and the reply cannot extend the key past its stored
// expiry.
func TestTemporaryKeyExpiryIgnoresLookupLatency(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	const lifetime = 30 * time.Second
	const replyDelay = 1500 * time.Millisecond
	const slack = 500 * time.Millisecond

	tracer := &lookupLatencyTracer{delay: replyDelay}
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("blob store: %v", err)
	}
	st, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithBlobStore(blobs), store.WithQueryTracer(tracer))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	var rawKey crypto.Key
	for i := range rawKey {
		rawKey[i] = byte(0x5a + i)
	}
	key := rawKey.WithID()
	keys := mtproto.NewPgAuthKeyStore(st)
	savedAt := time.Now()
	temporaries, ok := keys.(mtproto.TemporaryAuthKeyStore)
	if !ok {
		t.Fatal("pg auth key store does not implement TemporaryAuthKeyStore")
	}
	if err := temporaries.SaveTemporary(ctx, key, int32(lifetime/time.Second)); err != nil {
		t.Fatalf("save temporary auth key: %v", err)
	}

	resolver, ok := keys.(mtproto.AuthKeyResolver)
	if !ok {
		t.Fatal("pg auth key store does not implement AuthKeyResolver")
	}
	tracer.armed.Store(true)
	resolution, ok, err := resolver.Resolve(ctx, key.ID, time.Minute)
	if err != nil {
		t.Fatalf("resolve temporary auth key: %v", err)
	}
	if !ok {
		t.Fatal("resolve temporary auth key: key not found")
	}
	if tracer.armed.Load() {
		t.Fatal("lookup latency was not injected; the test did not exercise the lookup")
	}

	limit := savedAt.Add(lifetime + slack)
	if got := resolution.ExpiresAt(); got.After(limit) {
		t.Fatalf("temporary key expiry = %v, want at most %v (stored lifetime %v plus %v slack); lookup latency extended the key", got, limit, lifetime, slack)
	}
}
