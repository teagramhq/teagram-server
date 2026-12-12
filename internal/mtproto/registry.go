package mtproto

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/netip"
	"sync"
	"time"

	"github.com/gotd/td/crypto"
)

// PendingLogin is the half-authorized 2FA state returned with an auth key.
// StartedAt is zero for legacy pending rows without the shared lease timestamp.
type PendingLogin struct {
	UserID    int64
	StartedAt time.Time
	Remaining time.Duration
}

// AuthKeyResolution keeps cipher material separate from the permanent key
// whose authorization governs the frame.
type AuthKeyResolution struct {
	key                crypto.AuthKey
	authorizationKeyID [8]byte
	userID             int64
	provisional        bool
	pending            PendingLogin
	temporary          bool
	// expiresAt is when a temporary key stops answering. Zero means no
	// deadline is carried, as for a permanent key.
	expiresAt time.Time
}

// NewPermanentAuthKeyResolution builds a resolution whose cipher and
// authorization identities are the same permanent key.
func NewPermanentAuthKeyResolution(key crypto.AuthKey, userID int64, provisional bool, pending PendingLogin) AuthKeyResolution {
	return AuthKeyResolution{
		key: key, authorizationKeyID: key.ID, userID: userID,
		provisional: provisional, pending: pending,
	}
}

// NewTemporaryAuthKeyResolution builds a resolution whose authorization
// identity is supplied by the temporary-key lookup that resolved its parent.
// expiresAt is the instant the temporary key stops answering; it is required,
// so a temporary resolution always carries its deadline.
func NewTemporaryAuthKeyResolution(key crypto.AuthKey, authorizationKeyID int64, userID int64, provisional bool, pending PendingLogin, expiresAt time.Time) AuthKeyResolution {
	return AuthKeyResolution{
		key: key, authorizationKeyID: authKeyIDFromInt64(authorizationKeyID), userID: userID,
		provisional: provisional, pending: pending, temporary: true, expiresAt: expiresAt,
	}
}

// Key returns the key material used to decrypt the frame.
func (r AuthKeyResolution) Key() crypto.AuthKey { return r.key }

// AuthorizationKeyID returns the permanent key identity that owns the frame.
func (r AuthKeyResolution) AuthorizationKeyID() [8]byte { return r.authorizationKeyID }

// UserID returns the user bound to the permanent authorization key.
func (r AuthKeyResolution) UserID() int64 { return r.userID }

// Provisional reports whether the authorization is in a provisional state.
func (r AuthKeyResolution) Provisional() bool { return r.provisional }

// Pending returns the pending two-factor login lease for the authorization.
func (r AuthKeyResolution) Pending() PendingLogin { return r.pending }

// Temporary reports whether the frame was decrypted with a temporary key.
func (r AuthKeyResolution) Temporary() bool { return r.temporary }

// ExpiresAt returns when the temporary key stops answering, or the zero time
// for a permanent key, which carries no deadline.
func (r AuthKeyResolution) ExpiresAt() time.Time { return r.expiresAt }

// AuthKeyResolver optionally resolves temporary keys and their permanent
// authorization in the same lookup. Stores without temporary keys keep using
// AuthKeyStore.Get.
type AuthKeyResolver interface {
	Resolve(context.Context, [8]byte, time.Duration) (AuthKeyResolution, bool, error)
}

// TemporaryAuthKeyStore persists temporary keys separately from permanent
// authorization rows.
type TemporaryAuthKeyStore interface {
	SaveTemporary(context.Context, crypto.AuthKey, int32) error
}

// AuthKeyStore persists MTProto auth keys established during key exchange.
type AuthKeyStore interface {
	// Save stores the auth key, keyed by its ID.
	Save(ctx context.Context, key crypto.AuthKey) error
	// Get returns the auth key, the user bound to it (0 when unbound), and
	// whether the session is provisional (username-mode with no verifier)
	// in a single lookup, along with any pending 2FA login identity and its
	// database start time; ok is false when the key is absent.
	Get(ctx context.Context, id [8]byte, pendingLifetime time.Duration) (key crypto.AuthKey, userID int64, provisional bool, pending PendingLogin, ok bool, err error)
	// Touch advances the key's last-seen time; it is best-effort activity
	// tracking and callers may ignore transient errors.
	Touch(ctx context.Context, id [8]byte) error
}

// AuthKeyMetadataToucher optionally receives the accepted socket address and
// initConnection description when the throttled touch writes activity.
type AuthKeyMetadataToucher interface {
	TouchWithMetadata(ctx context.Context, id [8]byte, addr netip.Addr, expectedUserID int64, metadata *AuthorizationMetadata) error
}

// AuthKeyIDInt64 converts an 8-byte MTProto auth key ID to the int64 storage id,
// delegating to gotd's own little-endian conversion so save and lookup stay
// consistent. It is the single source of truth for the [8]byte<->int64 mapping.
func AuthKeyIDInt64(id [8]byte) int64 {
	return crypto.AuthKey{ID: id}.IntID()
}

func authKeyIDFromInt64(id int64) [8]byte {
	var keyID [8]byte
	binary.LittleEndian.PutUint64(keyID[:], uint64(id)) //nolint:gosec // auth key IDs are opaque 64-bit patterns; preserve their bits.
	return keyID
}

func resolveAuthKey(ctx context.Context, keys AuthKeyStore, id [8]byte, pendingLifetime time.Duration) (AuthKeyResolution, bool, error) {
	if resolver, ok := keys.(AuthKeyResolver); ok {
		return resolver.Resolve(ctx, id, pendingLifetime)
	}
	key, userID, provisional, pending, found, err := keys.Get(ctx, id, pendingLifetime)
	if err != nil || !found {
		return AuthKeyResolution{}, found, err
	}
	return NewPermanentAuthKeyResolution(key, userID, provisional, pending), true, nil
}

// memoryAuthKeyStore is an in-memory AuthKeyStore for tests and single-process
// use. A Postgres-backed store replaces it in a later task.
type memoryAuthKeyStore struct {
	mu            sync.Mutex
	keys          map[[8]byte]crypto.AuthKey
	temporaryKeys map[[8]byte]memoryTemporaryAuthKey

	limitMu        sync.Mutex
	exchangeLimits map[memoryExchangeLimitKey]memoryExchangeLimitCounter
}

type memoryTemporaryAuthKey struct {
	key             crypto.AuthKey
	authorizationID [8]byte
	userID          int64
	provisional     bool
	pending         PendingLogin
	expiresAt       time.Time
}

var _ AuthKeyStore = (*memoryAuthKeyStore)(nil)

// NewMemoryAuthKeyStore creates an empty in-memory AuthKeyStore.
func NewMemoryAuthKeyStore() AuthKeyStore {
	return &memoryAuthKeyStore{
		keys:          map[[8]byte]crypto.AuthKey{},
		temporaryKeys: map[[8]byte]memoryTemporaryAuthKey{},
	}
}

// Save stores the auth key by its ID.
func (s *memoryAuthKeyStore) Save(_ context.Context, key crypto.AuthKey) error {
	s.mu.Lock()
	s.keys[key.ID] = key
	s.mu.Unlock()
	return nil
}

// Get returns the auth key for the given ID. The in-memory store does not track
// user bindings, so userID is always 0 and provisional is always false.
func (s *memoryAuthKeyStore) Get(ctx context.Context, id [8]byte, pendingLifetime time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	resolved, ok, err := s.Resolve(ctx, id, pendingLifetime)
	return resolved.key, resolved.userID, resolved.provisional, resolved.pending, ok, err
}

func (s *memoryAuthKeyStore) SaveTemporary(ctx context.Context, key crypto.AuthKey, expiresIn int32) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("save in-memory temporary auth key: %w", err)
	}
	if expiresIn <= 0 {
		return fmt.Errorf("save in-memory temporary auth key: expires_in must be positive, got %d", expiresIn)
	}
	lifetime := time.Duration(min(expiresIn, 86400)) * time.Second
	s.mu.Lock()
	if s.temporaryKeys == nil {
		s.temporaryKeys = make(map[[8]byte]memoryTemporaryAuthKey)
	}
	s.temporaryKeys[key.ID] = memoryTemporaryAuthKey{
		key: key, authorizationID: key.ID, expiresAt: time.Now().Add(lifetime),
	}
	s.mu.Unlock()
	return nil
}

func (s *memoryAuthKeyStore) Resolve(_ context.Context, id [8]byte, _ time.Duration) (AuthKeyResolution, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if temporary, ok := s.temporaryKeys[id]; ok {
		if !temporary.expiresAt.After(time.Now()) {
			return AuthKeyResolution{}, false, nil
		}
		if temporary.authorizationID != id {
			if _, ok := s.keys[temporary.authorizationID]; !ok {
				return AuthKeyResolution{}, false, nil
			}
		}
		return NewTemporaryAuthKeyResolution(
			temporary.key, AuthKeyIDInt64(temporary.authorizationID), temporary.userID,
			temporary.provisional, temporary.pending, temporary.expiresAt,
		), true, nil
	}
	key, ok := s.keys[id]
	if !ok {
		return AuthKeyResolution{}, false, nil
	}
	return NewPermanentAuthKeyResolution(key, 0, false, PendingLogin{}), true, nil
}

// Touch is a no-op: the in-memory store does not track last-seen times.
func (s *memoryAuthKeyStore) Touch(_ context.Context, _ [8]byte) error {
	return nil
}
