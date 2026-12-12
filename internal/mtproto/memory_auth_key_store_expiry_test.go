package mtproto_test

import (
	"context"
	"testing"
	"time"

	"github.com/gotd/td/crypto"

	"github.com/teagramhq/teagram-server/internal/mtproto"
)

// TestMemoryAuthKeyStoreTemporaryResolutionCarriesExpiry checks that a
// temporary key resolved from the in-memory store reports the instant it stops
// answering. A resolution without that instant never suppresses push.
func TestMemoryAuthKeyStoreTemporaryResolutionCarriesExpiry(t *testing.T) {
	ctx := context.Background()
	store := mtproto.NewMemoryAuthKeyStore()
	temporary, ok := store.(mtproto.TemporaryAuthKeyStore)
	if !ok {
		t.Fatal("in-memory auth-key store does not save temporary keys")
	}
	resolver, ok := store.(mtproto.AuthKeyResolver)
	if !ok {
		t.Fatal("in-memory auth-key store does not resolve temporary keys")
	}
	var raw crypto.Key
	raw[0] = 1
	key := raw.WithID()
	if err := temporary.SaveTemporary(ctx, key, 3600); err != nil {
		t.Fatalf("save temporary key: %v", err)
	}

	resolved, ok, err := resolver.Resolve(ctx, key.ID, time.Minute)
	if err != nil || !ok {
		t.Fatalf("resolve temporary key: ok=%v err=%v", ok, err)
	}
	if !resolved.Temporary() {
		t.Fatal("resolved key is not temporary")
	}
	expiresAt := resolved.ExpiresAt()
	if expiresAt.IsZero() {
		t.Fatal("temporary resolution carries no expiry, so push suppression never applies")
	}
	want := time.Now().Add(time.Hour)
	if expiresAt.Before(want.Add(-time.Minute)) || expiresAt.After(want.Add(time.Minute)) {
		t.Fatalf("temporary resolution expires at %s, want about %s", expiresAt, want)
	}
}
