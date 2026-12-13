package mtproto

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"time"
)

// SessionRegistry tracks live connections by authenticated user for update
// delivery and remembers the session-created notifications sent by this server.
type SessionRegistry struct {
	// Lock order is layerCountsMu then mu. Mutations acquire the metrics lock
	// before the delivery lock so a metrics snapshot never makes Conns wait.
	layerCountsMu      sync.RWMutex
	mu                 sync.Mutex
	m                  map[int64][]*Conn
	registering        map[registrationKey]*registrationWatch
	limitedUserConns   map[int64]int
	onStatusChange     func(context.Context, int64, bool)
	statusChangeTails  map[int64]*StatusChange
	maxUserConns       int
	recoveryConns      []*Conn
	recoveryCursor     int
	totalConns         atomic.Int64
	registeredLayers   map[*Conn]connLayerRegistration
	connectionsByLayer map[int64]int
	unknownLayerConns  int

	createdSessionsMu       sync.Mutex
	createdSessions         map[createdSessionKey]*createdSessionEntry
	createdSessionOrder     list.List
	createdSessionsByKey    map[[8]byte]*list.List
	inFlightCreatedSessions map[createdSessionKey]chan struct{}
}

// StatusChange is an ordered connection-status notification for one user. Its
// fields are private so notifications can only be produced by SessionRegistry.
type StatusChange struct {
	userID  int64
	online  bool
	after   <-chan struct{}
	done    chan struct{}
	claimed atomic.Bool
}

// LiveAccountsSnapshot is a bounded copy of the authenticated connections in
// the registry. AccountIDs is populated only when Complete is true; an
// over-limit snapshot never exposes a truncated prefix as a complete set.
type LiveAccountsSnapshot struct {
	Connections int
	Sessions    int
	AccountIDs  []int64
	Complete    bool
}

// ConnectionLayerCounts is the process-local distribution of live registered
// connections by their declared MTProto API layer.
type ConnectionLayerCounts struct {
	ByLayer             map[int64]int
	Unknown             int
	EligibleConnections int
	SampledConnections  int
	Complete            bool
}

// DeliveryLagSample is the aggregate result of sampling the live authenticated
// connections in one registry snapshot. It carries no account or connection
// identity; the registry keeps those details private to the sampling pass.
type DeliveryLagSample struct {
	EligibleConnections int
	SampledConnections  int
	WorstPts            int64
	// Complete is false when the registry snapshot or sampling pass stopped at
	// its context deadline. It is intentionally not part of the admin payload;
	// the sampler uses it to avoid treating an interrupted empty pass as full.
	Complete bool
}

type deliveryLagConnection struct {
	ownerID int64
	conn    *Conn
}

type deliveryLagHead struct {
	head int64
	ok   bool
}

type connLayerRegistration struct {
	layer       int64
	known       bool
	connections int
}

// NewSessionRegistry creates an empty registry.
func NewSessionRegistry() *SessionRegistry {
	r := &SessionRegistry{
		m:                       map[int64][]*Conn{},
		limitedUserConns:        map[int64]int{},
		registeredLayers:        map[*Conn]connLayerRegistration{},
		connectionsByLayer:      map[int64]int{},
		createdSessions:         map[createdSessionKey]*createdSessionEntry{},
		createdSessionsByKey:    map[[8]byte]*list.List{},
		inFlightCreatedSessions: map[createdSessionKey]chan struct{}{},
		maxUserConns:            MaxUserConns,
	}
	return r
}

const (
	sessionCreatedTTL               = 24 * time.Hour
	maxRememberedSessions           = 8192
	maxRememberedSessionsPerAuthKey = 64
)

type createdSessionKey struct {
	authKeyID [8]byte
	sessionID int64
}

type createdSessionEntry struct {
	key         createdSessionKey
	expiresAt   time.Time
	globalOrder *list.Element
	keyOrder    *list.Element
}

func (r *SessionRegistry) initCreatedSessionsLocked() {
	if r.createdSessions == nil {
		r.createdSessions = make(map[createdSessionKey]*createdSessionEntry)
	}
	if r.createdSessionsByKey == nil {
		r.createdSessionsByKey = make(map[[8]byte]*list.List)
	}
	if r.inFlightCreatedSessions == nil {
		r.inFlightCreatedSessions = make(map[createdSessionKey]chan struct{})
	}
}

func createdSessionFromOrder(element *list.Element) *createdSessionEntry {
	entry, ok := element.Value.(*createdSessionEntry)
	if !ok {
		panic("session-created order contains an invalid entry")
	}
	return entry
}

func (r *SessionRegistry) addCreatedSessionLocked(entry *createdSessionEntry) {
	r.createdSessions[entry.key] = entry
	entry.globalOrder = r.createdSessionOrder.PushBack(entry)
	keyOrder := r.createdSessionsByKey[entry.key.authKeyID]
	if keyOrder == nil {
		keyOrder = &list.List{}
		r.createdSessionsByKey[entry.key.authKeyID] = keyOrder
	}
	entry.keyOrder = keyOrder.PushBack(entry)
}

func (r *SessionRegistry) removeCreatedSessionLocked(entry *createdSessionEntry) {
	delete(r.createdSessions, entry.key)
	if entry.globalOrder != nil {
		r.createdSessionOrder.Remove(entry.globalOrder)
		entry.globalOrder = nil
	}
	if entry.keyOrder != nil {
		keyOrder := r.createdSessionsByKey[entry.key.authKeyID]
		keyOrder.Remove(entry.keyOrder)
		entry.keyOrder = nil
		if keyOrder.Len() == 0 {
			delete(r.createdSessionsByKey, entry.key.authKeyID)
		}
	}
}

func (r *SessionRegistry) removeOldestExpiredCreatedSessionLocked(now time.Time) {
	oldest := r.createdSessionOrder.Front()
	if oldest == nil {
		return
	}
	entry := createdSessionFromOrder(oldest)
	if !now.Before(entry.expiresAt) {
		r.removeCreatedSessionLocked(entry)
	}
}

// sendSessionCreatedOnce waits for an in-flight send for the same auth-key and
// session pair. It keeps cache work off the connection registry lock, removes a
// failed send so a reconnect can retry it, and remembers a successful send
// until its bounded expiry.
func (r *SessionRegistry) sendSessionCreatedOnce(
	ctx context.Context,
	authKeyID [8]byte,
	sessionID int64,
	now func() time.Time,
	send func() error,
) error {
	key := createdSessionKey{authKeyID: authKeyID, sessionID: sessionID}
	for {
		r.createdSessionsMu.Lock()
		r.initCreatedSessionsLocked()
		currentTime := now()
		if wait := r.inFlightCreatedSessions[key]; wait != nil {
			r.createdSessionsMu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if entry := r.createdSessions[key]; entry != nil {
			if currentTime.Before(entry.expiresAt) {
				r.createdSessionsMu.Unlock()
				return nil
			}
			r.removeCreatedSessionLocked(entry)
		}

		r.removeOldestExpiredCreatedSessionLocked(currentTime)
		if keyOrder := r.createdSessionsByKey[authKeyID]; keyOrder != nil && keyOrder.Len() >= maxRememberedSessionsPerAuthKey {
			r.removeCreatedSessionLocked(createdSessionFromOrder(keyOrder.Front()))
		}

		if len(r.createdSessions) >= maxRememberedSessions {
			r.removeCreatedSessionLocked(createdSessionFromOrder(r.createdSessionOrder.Front()))
		}

		done := make(chan struct{})
		r.inFlightCreatedSessions[key] = done
		r.createdSessionsMu.Unlock()

		err := send()

		r.createdSessionsMu.Lock()
		delete(r.inFlightCreatedSessions, key)
		if err == nil {
			completedAt := now()
			r.removeOldestExpiredCreatedSessionLocked(completedAt)
			if keyOrder := r.createdSessionsByKey[authKeyID]; keyOrder != nil && keyOrder.Len() >= maxRememberedSessionsPerAuthKey {
				r.removeCreatedSessionLocked(createdSessionFromOrder(keyOrder.Front()))
			}
			if len(r.createdSessions) >= maxRememberedSessions {
				r.removeCreatedSessionLocked(createdSessionFromOrder(r.createdSessionOrder.Front()))
			}
			r.addCreatedSessionLocked(&createdSessionEntry{
				key:       key,
				expiresAt: completedAt.Add(sessionCreatedTTL),
			})
		}
		close(done)
		r.createdSessionsMu.Unlock()
		return err
	}
}

// MaxUserConns is the deployment-wide cap on live connections one user may
// hold. Server divides it across replicas and each registry enforces its share.
// Delivery walks every one of them per notification, so an account holding
// sockets without bound multiplies the cost of each of its own updates. A real
// client holds one socket per session and a handful of sessions, so the cap is
// far above legitimate use and only bites a client opening sockets in a loop.
const MaxUserConns = 20

func (r *SessionRegistry) setMaxUserConns(limit int) error {
	if limit < 1 {
		return fmt.Errorf("per-user connection cap is %d: must be positive", limit)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for userID, count := range r.limitedUserConns {
		if count > limit {
			return fmt.Errorf("per-user connection cap %d is below user %d's current count %d", limit, userID, count)
		}
	}
	r.maxUserConns = limit
	return nil
}

const (
	deliveryLagSnapshotLimit = 1024
	deliveryLagLockRetry     = time.Millisecond
)

// Add registers c as a live connection for userID, reporting whether it fit
// under the per-user cap. At the cap the new connection is refused and the live
// ones are left alone: dropping the oldest would take a working session away
// from a user for opening one more, which is the worse failure of the two.
func (r *SessionRegistry) Add(userID int64, c *Conn) bool {
	added, _ := r.add(userID, c, false)
	return added
}

// AddWithStatus registers c and returns an online notification for userID. The
// returned notification must be passed to NotifyStatusChange after releasing
// application locks.
func (r *SessionRegistry) AddWithStatus(userID int64, c *Conn) (bool, *StatusChange) {
	return r.add(userID, c, true)
}

// registrationKey identifies one permanent auth key of one user. Evictions are
// per key, so a registration is watched only for the key it is registering.
type registrationKey struct {
	userID    int64
	authKeyID int64
}

// registrationWatch counts one key's sockets between reading the key and
// entering the bucket, and records whether an eviction for that key landed
// while any of them were watched.
type registrationWatch struct {
	pending int
	evicted bool
}

// beginRegistration starts watching for evictions of authKeyID for userID. It
// runs before the key is read for a registration, so an eviction that lands
// after the read is still seen even though the socket is not in the bucket yet.
func (r *SessionRegistry) beginRegistration(userID, authKeyID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.registering == nil {
		r.registering = make(map[registrationKey]*registrationWatch)
	}
	key := registrationKey{userID: userID, authKeyID: authKeyID}
	w := r.registering[key]
	if w == nil {
		w = &registrationWatch{}
		r.registering[key] = w
	}
	w.pending++
}

// endRegistration stops watching authKeyID for userID and reports whether an
// eviction for it landed while the watch was open.
func (r *SessionRegistry) endRegistration(userID, authKeyID int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.endRegistrationLocked(userID, authKeyID)
}

// endRegistrationLocked is endRegistration for a caller already holding mu.
func (r *SessionRegistry) endRegistrationLocked(userID, authKeyID int64) bool {
	key := registrationKey{userID: userID, authKeyID: authKeyID}
	w := r.registering[key]
	if w == nil {
		return false
	}
	evicted := w.evicted
	w.pending--
	if w.pending == 0 {
		delete(r.registering, key)
	}
	return evicted
}

// finishRegistration ends the watch on authKeyID for userID and admits c in one
// critical section. An eviction that landed while the watch was open refuses c
// before it enters the bucket, so a refused socket queues no presence change.
// Otherwise c is admitted and its online transition is queued under the same lock.
func (r *SessionRegistry) finishRegistration(userID, authKeyID int64, c *Conn) (admitted, evicted bool, change *StatusChange) {
	r.layerCountsMu.Lock()
	defer r.layerCountsMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.endRegistrationLocked(userID, authKeyID) {
		return false, true, nil
	}
	admitted, change = r.addLocked(userID, c, true)
	return admitted, false, change
}

// NoteEviction records an eviction for authKeyID of userID. A socket being
// registered for that key is refused: the eviction may have reached the registry
// before the socket was in its bucket, where it could not close the socket.
// Sockets registering other keys of the same user are unaffected.
func (r *SessionRegistry) NoteEviction(userID, authKeyID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if w := r.registering[registrationKey{userID: userID, authKeyID: authKeyID}]; w != nil {
		w.evicted = true
	}
}

func (r *SessionRegistry) add(userID int64, c *Conn, trackStatus bool) (bool, *StatusChange) {
	r.layerCountsMu.Lock()
	defer r.layerCountsMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.addLocked(userID, c, trackStatus)
}

// addLocked is add for a caller already holding layerCountsMu and mu.
func (r *SessionRegistry) addLocked(userID int64, c *Conn, trackStatus bool) (bool, *StatusChange) {
	if c.listenerPath != ListenerPathTailnet && r.limitedUserConns[userID] >= r.maxUserConns {
		return false, nil
	}
	r.m[userID] = append(r.m[userID], c)
	if c != nil {
		c.registry.Store(r)
	}
	registration, exists := r.registeredLayers[c]
	if !exists {
		registration.known = false
		if c != nil {
			registration.layer, registration.known = c.DeclaredLayer()
		}
	}
	registration.connections++
	r.registeredLayers[c] = registration
	r.adjustDeclaredLayerCountLocked(registration, 1)
	r.totalConns.Add(1)
	if c.listenerPath != ListenerPathTailnet {
		if r.limitedUserConns == nil {
			r.limitedUserConns = make(map[int64]int)
		}
		r.limitedUserConns[userID]++
	}
	r.recoveryConns = append(r.recoveryConns, c)
	if trackStatus {
		return true, r.queueStatusChangeLocked(userID, true)
	}
	return true, nil
}

// Remove deregisters c from userID and reports whether it removed the last
// connection. The removal and last-connection decision are one registry
// operation, so concurrent removals cannot both report the same transition.
func (r *SessionRegistry) Remove(userID int64, c *Conn) bool {
	last, _ := r.remove(userID, c, false)
	return last
}

// RemoveWithStatus deregisters c and returns the offline notification when it
// removes the last live connection for userID. The returned transition must be
// passed to NotifyStatusChange after releasing application locks.
func (r *SessionRegistry) RemoveWithStatus(userID int64, c *Conn) (bool, *StatusChange) {
	return r.remove(userID, c, true)
}

func (r *SessionRegistry) remove(userID int64, c *Conn, trackStatus bool) (bool, *StatusChange) {
	r.layerCountsMu.Lock()
	defer r.layerCountsMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	conns := r.m[userID]
	removed := false
	for i, x := range conns {
		if x == c {
			r.m[userID] = append(conns[:i], conns[i+1:]...)
			registration := r.registeredLayers[c]
			r.adjustDeclaredLayerCountLocked(registration, -1)
			r.totalConns.Add(-1)
			registration.connections--
			if registration.connections == 0 {
				delete(r.registeredLayers, c)
				if c != nil && c.registry.Load() == r {
					c.registry.Store(nil)
				}
			} else {
				r.registeredLayers[c] = registration
			}
			if c.listenerPath != ListenerPathTailnet {
				if n := r.limitedUserConns[userID] - 1; n > 0 {
					r.limitedUserConns[userID] = n
				} else {
					delete(r.limitedUserConns, userID)
				}
			}
			removed = true
			break
		}
	}
	for i, x := range r.recoveryConns {
		if x == c {
			r.recoveryConns = append(r.recoveryConns[:i], r.recoveryConns[i+1:]...)
			if len(r.recoveryConns) == 0 {
				r.recoveryCursor = 0
			} else {
				if i < r.recoveryCursor {
					r.recoveryCursor--
				}
				r.recoveryCursor %= len(r.recoveryConns)
			}
			break
		}
	}
	last := removed && len(r.m[userID]) == 0
	if last {
		delete(r.m, userID)
		if trackStatus {
			return true, r.queueStatusChangeLocked(userID, false)
		}
	}
	return last, nil
}

// queueStatusChangeLocked adds a transition to the per-user callback order.
// The registry lock is held only while linking the transition, never while its
// callback runs.
func (r *SessionRegistry) queueStatusChangeLocked(userID int64, online bool) *StatusChange {
	change := &StatusChange{userID: userID, online: online, done: make(chan struct{})}
	if tail := r.statusChangeTails[userID]; tail != nil {
		change.after = tail.done
	}
	if r.statusChangeTails == nil {
		r.statusChangeTails = make(map[int64]*StatusChange)
	}
	r.statusChangeTails[userID] = change
	return change
}

// setStatusChangeHandler installs the connection-lifecycle status callback.
// The callback is copied under mu and always invoked after releasing it.
func (r *SessionRegistry) setStatusChangeHandler(fn func(context.Context, int64, bool)) {
	r.mu.Lock()
	r.onStatusChange = fn
	r.mu.Unlock()
}

// NotifyStatusChange invokes a transition's callback after all earlier
// transitions for that user have completed. Neither the registry lock nor a
// per-user lock is held while waiting or running callback I/O.
func (r *SessionRegistry) NotifyStatusChange(ctx context.Context, change *StatusChange) {
	r.notifyStatusChange(ctx, change, nil)
}

// NotifyStatusChangeWithContext creates the callback context after all earlier
// transitions for that user have completed. The factory and callback both run
// without the registry lock held.
func (r *SessionRegistry) NotifyStatusChangeWithContext(
	ctx context.Context,
	change *StatusChange,
	contextFactory func(context.Context) (context.Context, context.CancelFunc),
) {
	r.notifyStatusChange(ctx, change, contextFactory)
}

func (r *SessionRegistry) notifyStatusChange(
	ctx context.Context,
	change *StatusChange,
	contextFactory func(context.Context) (context.Context, context.CancelFunc),
) {
	if change == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !change.claimed.CompareAndSwap(false, true) {
		<-change.done
		return
	}
	defer func() {
		close(change.done)
		r.mu.Lock()
		if r.statusChangeTails[change.userID] == change {
			delete(r.statusChangeTails, change.userID)
		}
		r.mu.Unlock()
	}()
	if change.after != nil {
		<-change.after
	}
	r.mu.Lock()
	fn := r.onStatusChange
	r.mu.Unlock()
	if fn != nil {
		callbackCtx := ctx
		if contextFactory != nil {
			var cancel context.CancelFunc
			callbackCtx, cancel = contextFactory(ctx)
			defer cancel()
		}
		fn(callbackCtx, change.userID, change.online)
	}
}

// DialogFilterRecoveryCandidates returns a bounded round-robin snapshot. The
// cursor advances across ticks so a large registry cannot starve later conns.
func (r *SessionRegistry) DialogFilterRecoveryCandidates(limit int) []*Conn {
	if limit <= 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	count := min(limit, len(r.recoveryConns))
	if count == 0 {
		return nil
	}
	out := make([]*Conn, count)
	start := r.recoveryCursor % len(r.recoveryConns)
	for i := range count {
		out[i] = r.recoveryConns[(start+i)%len(r.recoveryConns)]
	}
	r.recoveryCursor = (start + count) % len(r.recoveryConns)
	return out
}

// Conns returns a snapshot copy of userID's live connections, so callers can
// iterate and write without holding the registry lock.
func (r *SessionRegistry) Conns(userID int64) []*Conn {
	r.mu.Lock()
	defer r.mu.Unlock()
	conns := r.m[userID]
	out := make([]*Conn, len(conns))
	copy(out, conns)
	return out
}

// LiveUserIDs returns a detached snapshot of accounts with live connections.
func (r *SessionRegistry) LiveUserIDs() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]int64, 0, len(r.m))
	for userID := range r.m {
		ids = append(ids, userID)
	}
	return ids
}

// TotalConns returns the total number of live connections across all users.
func (r *SessionRegistry) TotalConns() int {
	return int(r.totalConns.Load())
}

// TotalSessions returns the number of distinct users with at least one live
// connection — i.e. authenticated sessions currently attached.
func (r *SessionRegistry) TotalSessions() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.m)
}

// DeclaredLayerCounts returns an exact distribution of registered live
// connections. Unknown includes connections that have not sent invokeWithLayer.
func (r *SessionRegistry) DeclaredLayerCounts() ConnectionLayerCounts {
	r.layerCountsMu.RLock()
	defer r.layerCountsMu.RUnlock()
	counts := ConnectionLayerCounts{
		ByLayer:             make(map[int64]int, len(r.connectionsByLayer)),
		Unknown:             r.unknownLayerConns,
		EligibleConnections: int(r.totalConns.Load()),
		SampledConnections:  int(r.totalConns.Load()),
		Complete:            true,
	}
	maps.Copy(counts.ByLayer, r.connectionsByLayer)
	return counts
}

func (r *SessionRegistry) updateDeclaredLayer(c *Conn) {
	if c == nil {
		return
	}
	r.layerCountsMu.Lock()
	defer r.layerCountsMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	layer, known := c.DeclaredLayer()
	registration, exists := r.registeredLayers[c]
	if !exists || registration.known == known && (!known || registration.layer == layer) {
		return
	}
	r.adjustDeclaredLayerCountLocked(registration, -registration.connections)
	registration.layer = layer
	registration.known = known
	r.registeredLayers[c] = registration
	r.adjustDeclaredLayerCountLocked(registration, registration.connections)
}

func (r *SessionRegistry) adjustDeclaredLayerCountLocked(registration connLayerRegistration, delta int) {
	if !registration.known {
		r.unknownLayerConns += delta
		return
	}
	count := r.connectionsByLayer[registration.layer] + delta
	if count == 0 {
		delete(r.connectionsByLayer, registration.layer)
		return
	}
	r.connectionsByLayer[registration.layer] = count
}

// SnapshotLiveAccounts copies the distinct account IDs and connection count
// under the registry lock. It acquires that lock only for bounded snapshot
// work, and returns an unavailable set rather than copying a partial prefix
// when the account cap is exceeded.
func (r *SessionRegistry) SnapshotLiveAccounts(ctx context.Context, maxAccounts int) (LiveAccountsSnapshot, error) {
	if maxAccounts < 0 {
		return LiveAccountsSnapshot{}, errors.New("max accounts must not be negative")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !r.tryLock(ctx) {
		return LiveAccountsSnapshot{}, fmt.Errorf("acquire registry snapshot lock: %w", ctx.Err())
	}
	defer r.mu.Unlock()

	snapshot := LiveAccountsSnapshot{
		Connections: int(r.totalConns.Load()),
		Sessions:    len(r.m),
	}
	if err := ctx.Err(); err != nil {
		return LiveAccountsSnapshot{}, fmt.Errorf("snapshot live accounts: %w", err)
	}
	if snapshot.Sessions > maxAccounts {
		return snapshot, nil
	}
	snapshot.AccountIDs = make([]int64, 0, snapshot.Sessions)
	for userID := range r.m {
		if err := ctx.Err(); err != nil {
			return LiveAccountsSnapshot{}, fmt.Errorf("snapshot live accounts: %w", err)
		}
		if userID <= 0 {
			return LiveAccountsSnapshot{}, errors.New("live account ID must be positive")
		}
		snapshot.AccountIDs = append(snapshot.AccountIDs, userID)
	}
	if err := ctx.Err(); err != nil {
		return LiveAccountsSnapshot{}, fmt.Errorf("snapshot live accounts: %w", err)
	}
	snapshot.Complete = true
	return snapshot, nil
}

// SampleDeliveryLag snapshots at most 1024 connections, then reads each
// distinct account head once and compares it with every selected connection.
// The exact eligible count is maintained separately, so a large registry can
// be reported as partial without allocating or inspecting its entire
// population. The accountHead callback runs after the registry lock is
// released, so database work never blocks connection registration, removal, or
// delivery.
//
// An account-head error leaves all of that account's connections unsampled.
// The caller can therefore distinguish a partial or empty sample from a
// complete zero without publishing a fabricated caught-up result.
func (r *SessionRegistry) SampleDeliveryLag(
	ctx context.Context,
	accountHead func(context.Context, int64) (int64, error),
) DeliveryLagSample {
	if ctx == nil {
		ctx = context.Background()
	}
	connections, eligible, complete := r.deliveryLagSnapshot(ctx)
	sample := DeliveryLagSample{EligibleConnections: eligible, Complete: complete}
	if len(connections) == 0 || accountHead == nil {
		return sample
	}

	heads := make(map[int64]deliveryLagHead, len(connections))
	for _, connection := range connections {
		if ctx.Err() != nil {
			sample.Complete = false
			break
		}
		result, ok := heads[connection.ownerID]
		if !ok {
			head, err := accountHead(ctx, connection.ownerID)
			if ctx.Err() != nil {
				sample.Complete = false
				break
			}
			result = deliveryLagHead{head: head, ok: err == nil}
			heads[connection.ownerID] = result
		}
		if !result.ok || connection.conn == nil {
			continue
		}

		if ctx.Err() != nil {
			sample.Complete = false
			break
		}
		sample.SampledConnections++
		watermark := int64(connection.conn.LastPushedPts())
		if result.head <= watermark {
			continue
		}
		lag := result.head - watermark
		if lag > sample.WorstPts {
			sample.WorstPts = lag
		}
	}
	if ctx.Err() != nil {
		sample.Complete = false
	}
	return sample
}

// deliveryLagSnapshot obtains the registry lock only while copying the
// bounded work set. TryLock plus the sampling context makes lock acquisition
// deadline-aware; callers still receive the exact O(1) count maintained by
// Add and Remove when contention prevents a snapshot.
func (r *SessionRegistry) deliveryLagSnapshot(ctx context.Context) ([]deliveryLagConnection, int, bool) {
	if !r.tryLock(ctx) {
		return nil, int(r.totalConns.Load()), false
	}
	defer r.mu.Unlock()

	eligible := int(r.totalConns.Load())
	if ctx.Err() != nil {
		return nil, eligible, false
	}
	limit := min(eligible, deliveryLagSnapshotLimit)
	connections := make([]deliveryLagConnection, 0, limit)
	for ownerID, conns := range r.m {
		for i := 0; i < len(conns) && len(connections) < limit; i++ {
			if ctx.Err() != nil {
				return connections, eligible, false
			}
			connections = append(connections, deliveryLagConnection{ownerID: ownerID, conn: conns[i]})
		}
		if len(connections) == limit {
			return connections, eligible, true
		}
	}
	return connections, eligible, true
}

func (r *SessionRegistry) tryLock(ctx context.Context) bool {
	for {
		if ctx.Err() != nil {
			return false
		}
		if r.mu.TryLock() {
			return true
		}

		timer := time.NewTimer(deliveryLagLockRetry)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return false
		case <-timer.C:
		}
	}
}
