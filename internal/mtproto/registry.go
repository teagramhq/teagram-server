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
	Key                crypto.AuthKey
	AuthorizationKeyID [8]byte
	UserID             int64
	Provisional        bool
	Pending            PendingLogin
	Temporary          bool
}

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
	return AuthKeyResolution{
		Key: key, AuthorizationKeyID: key.ID, UserID: userID,
		Provisional: provisional, Pending: pending,
	}, true, nil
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
	return resolved.Key, resolved.UserID, resolved.Provisional, resolved.Pending, ok, err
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
		return AuthKeyResolution{
			Key: temporary.key, AuthorizationKeyID: temporary.authorizationID,
			UserID: temporary.userID, Provisional: temporary.provisional,
			Pending: temporary.pending, Temporary: true,
		}, true, nil
	}
	key, ok := s.keys[id]
	if !ok {
		return AuthKeyResolution{}, false, nil
	}
	return AuthKeyResolution{Key: key, AuthorizationKeyID: key.ID}, true, nil
}

// Touch is a no-op: the in-memory store does not track last-seen times.
func (s *memoryAuthKeyStore) Touch(_ context.Context, _ [8]byte) error {
	return nil
}
