package mtproto

import (
	"context"
	"net/netip"
	"time"

	"github.com/gotd/td/crypto"

	"github.com/teagramhq/teagram-server/internal/store"
)

// pgAuthKeyStore is an AuthKeyStore backed by the Postgres store. It persists
// auth keys across server restarts so a logged-in client stays authorized
// without a new handshake.
type pgAuthKeyStore struct {
	s *store.Store
}

var _ AuthKeyStore = (*pgAuthKeyStore)(nil)
var _ AuthKeyResolver = (*pgAuthKeyStore)(nil)
var _ TemporaryAuthKeyStore = (*pgAuthKeyStore)(nil)
var _ AuthKeyMetadataToucher = (*pgAuthKeyStore)(nil)
var _ keyExchangeRateLimitStore = (*pgAuthKeyStore)(nil)

// NewPgAuthKeyStore returns an AuthKeyStore that reads and writes auth keys via s.
func NewPgAuthKeyStore(s *store.Store) AuthKeyStore {
	return &pgAuthKeyStore{s: s}
}

// Save stores the key by its int64 id with the full 256-byte key value.
func (p *pgAuthKeyStore) Save(ctx context.Context, key crypto.AuthKey) error {
	return p.s.SaveAuthKey(ctx, key.IntID(), key.Value[:])
}

func (p *pgAuthKeyStore) SaveTemporary(ctx context.Context, key crypto.AuthKey, expiresIn int32) error {
	return p.s.SaveTemporaryAuthKey(ctx, key.IntID(), key.Value[:], expiresIn)
}

// Get loads the stored key value and the bound user in one lookup and
// reconstructs the AuthKey. The id is recomputed from the key bytes
// (crypto.Key.WithID), so it round-trips exactly: identical value bytes yield an
// identical fingerprint and int64 id. userID is 0 when the key is unbound.
// provisional is true when the bound user is username-mode with no verifier.
func (p *pgAuthKeyStore) Get(ctx context.Context, id [8]byte, pendingLifetime time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	resolved, ok, err := p.Resolve(ctx, id, pendingLifetime)
	if err != nil {
		return crypto.AuthKey{}, 0, false, PendingLogin{}, false, err
	}
	if !ok {
		return crypto.AuthKey{}, 0, false, PendingLogin{}, false, nil
	}
	return resolved.Key(), resolved.UserID(), resolved.Provisional(), resolved.Pending(), true, nil
}

func (p *pgAuthKeyStore) Resolve(ctx context.Context, id [8]byte, pendingLifetime time.Duration) (AuthKeyResolution, bool, error) {
	// The database reads the temporary key's remaining lifetime during the
	// lookup, so anchor the expiry before it. Latency after that read then
	// shortens the key's life instead of extending it past the stored expiry.
	lookupStarted := time.Now()
	row, ok, err := p.s.FrameAuthKeyByID(ctx, AuthKeyIDInt64(id), pendingLifetime)
	if err != nil {
		return AuthKeyResolution{}, false, err
	}
	if !ok {
		return AuthKeyResolution{}, false, nil
	}
	var value crypto.Key
	copy(value[:], row.Value)
	pending := PendingLogin{
		UserID: row.PendingUserID, StartedAt: row.PendingStartedAt,
		Remaining: row.PendingRemaining,
	}
	key := value.WithID()
	if row.Temporary {
		return NewTemporaryAuthKeyResolution(
			key, row.AuthorizationID, row.UserID, row.Provisional, pending,
		).WithExpiry(lookupStarted.Add(row.TemporaryRemaining)), true, nil
	}
	return NewPermanentAuthKeyResolution(key, row.UserID, row.Provisional, pending), true, nil
}

// Touch advances the key's last-seen time via the store.
func (p *pgAuthKeyStore) Touch(ctx context.Context, id [8]byte) error {
	return p.s.TouchAuthKey(ctx, AuthKeyIDInt64(id))
}

// TouchWithMetadata advances last-seen and refreshes bound session details
// from the accepted socket and any initConnection received on this connection.
func (p *pgAuthKeyStore) TouchWithMetadata(ctx context.Context, id [8]byte, addr netip.Addr, expectedUserID int64, metadata *AuthorizationMetadata) error {
	var stored *store.AuthorizationMetadata
	if metadata != nil {
		stored = &store.AuthorizationMetadata{
			DeviceModel: metadata.DeviceModel, Platform: metadata.Platform,
			SystemVersion: metadata.SystemVersion, APIID: authorizationMetadataAPIID(metadata.APIID),
			AppVersion: metadata.AppVersion,
		}
	}
	return p.s.TouchAuthKeyWithIP(ctx, AuthKeyIDInt64(id), addr, expectedUserID, stored)
}

func authorizationMetadataAPIID(value int) int32 {
	if value < -1<<31 || value > 1<<31-1 {
		return 0
	}
	return int32(value)
}

func (p *pgAuthKeyStore) TryAcquireLimitLease(
	ctx context.Context,
	subjectID int64,
	surface string,
	limit int,
	ttl time.Duration,
) (*store.LimitLease, *store.RateLimitResult, error) {
	return p.s.TryAcquireLimitLease(ctx, subjectID, surface, limit, ttl)
}

func (p *pgAuthKeyStore) RenewLimitLease(ctx context.Context, lease *store.LimitLease, ttl time.Duration) error {
	return p.s.RenewLimitLease(ctx, lease, ttl)
}

func (p *pgAuthKeyStore) ReleaseLimitLease(ctx context.Context, lease *store.LimitLease) error {
	return p.s.ReleaseLimitLease(ctx, lease)
}

func (p *pgAuthKeyStore) CheckDiscoveryRateLimit(
	ctx context.Context,
	addr netip.Addr,
	global store.RateLimitConfig,
	perNetwork store.RateLimitConfig,
) (*store.RateLimitResult, error) {
	return p.s.CheckDiscoveryRateLimit(ctx, addr, global, perNetwork)
}

func (p *pgAuthKeyStore) CheckIPRateLimit(
	ctx context.Context,
	addr netip.Addr,
	surface string,
	cfg store.RateLimitConfig,
) (*store.RateLimitResult, error) {
	return p.s.CheckIPRateLimit(ctx, addr, surface, cfg)
}
