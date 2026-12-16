package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// DefaultSQLiteHighFrequencyFlushInterval is the normal durability window for
// SQLite presence and high-frequency rate-limit state.
const DefaultSQLiteHighFrequencyFlushInterval = time.Second

// TypingRateLimitSurface identifies the messages.setTyping rate-limit counter.
const TypingRateLimitSurface = "messages_set_typing"

// MessageSendRateLimitSurface identifies the shared public message-send counter.
const MessageSendRateLimitSurface = "message_send"

var errHighFrequencyStateClosed = errors.New("SQLite high-frequency state is closed")

type cachedUserStatus struct {
	online   bool
	lastSeen time.Time
}

// highFrequencySnapshot holds pending status for actor writes and concurrent
// reads. mu is a leaf lock; it is held for map access and the final deadline
// check before status publication. No other lock is acquired while it is held.
type highFrequencySnapshot struct {
	mu         sync.RWMutex
	statuses   map[int64]cachedUserStatus
	generation uint64
}

func (snapshot *highFrequencySnapshot) setStatusLocked(
	ctx context.Context,
	userID int64,
	online bool,
	lastSeen time.Time,
	publication *atomic.Uint32,
) error {
	if publication == nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	} else if !publication.CompareAndSwap(highFrequencyStatusPending, highFrequencyStatusPublished) {
		return ctx.Err()
	}
	snapshot.statuses[userID] = cachedUserStatus{online: online, lastSeen: lastSeen}
	return nil
}

func (snapshot *highFrequencySnapshot) pendingStatuses() map[int64]cachedUserStatus {
	snapshot.mu.RLock()
	defer snapshot.mu.RUnlock()
	statuses := make(map[int64]cachedUserStatus, len(snapshot.statuses))
	maps.Copy(statuses, snapshot.statuses)
	return statuses
}

func (snapshot *highFrequencySnapshot) pendingStatusesFor(userIDs []int64) map[int64]cachedUserStatus {
	statuses, _ := snapshot.pendingStatusesForGeneration(userIDs)
	return statuses
}

func (snapshot *highFrequencySnapshot) pendingStatusesForGeneration(userIDs []int64) (map[int64]cachedUserStatus, uint64) {
	snapshot.mu.RLock()
	defer snapshot.mu.RUnlock()
	statuses := make(map[int64]cachedUserStatus, len(userIDs))
	for _, userID := range userIDs {
		if status, ok := snapshot.statuses[userID]; ok {
			statuses[userID] = status
		}
	}
	return statuses, snapshot.generation
}

func (snapshot *highFrequencySnapshot) statusGeneration() uint64 {
	snapshot.mu.RLock()
	defer snapshot.mu.RUnlock()
	return snapshot.generation
}

func (snapshot *highFrequencySnapshot) hasPendingStatuses() bool {
	snapshot.mu.RLock()
	defer snapshot.mu.RUnlock()
	return len(snapshot.statuses) > 0
}

func (snapshot *highFrequencySnapshot) clearStatuses(statuses map[int64]cachedUserStatus) {
	snapshot.mu.Lock()
	defer snapshot.mu.Unlock()
	for userID, flushed := range statuses {
		if pending, ok := snapshot.statuses[userID]; ok && pending == flushed {
			delete(snapshot.statuses, userID)
		}
	}
	if len(statuses) > 0 {
		snapshot.generation++
	}
}

type bufferedRateLimitState struct {
	tokenCount  int64
	windowStart time.Time
	expiresAt   time.Time
}

type rateLimitKey struct {
	subjectID int64
	surface   string
}

type highFrequencyRequest interface {
	isHighFrequencyRequest()
}

type setHighFrequencyStatusRequest struct {
	userID int64
	online bool
}

func (*setHighFrequencyStatusRequest) isHighFrequencyRequest() {}

type bufferedRateLimitRequest struct {
	subjectID int64
	surface   string
	limit     RateLimitConfig
	cost      int
}

type checkBufferedRateLimitRequest struct{ bufferedRateLimitRequest }

func (*checkBufferedRateLimitRequest) isHighFrequencyRequest() {}

type checkBufferedRateLimitBudgetRequest struct{ bufferedRateLimitRequest }

func (*checkBufferedRateLimitBudgetRequest) isHighFrequencyRequest() {}

type flushHighFrequencyStateRequest struct{}

func (*flushHighFrequencyStateRequest) isHighFrequencyRequest() {}

type closeHighFrequencyStateRequest struct{}

func (*closeHighFrequencyStateRequest) isHighFrequencyRequest() {}

type highFrequencyCall struct {
	ctx               context.Context
	request           highFrequencyRequest
	result            chan highFrequencyResponse
	statusPublication *atomic.Uint32
}

const (
	highFrequencyStatusPending uint32 = iota
	highFrequencyStatusCanceled
	highFrequencyStatusPublished
)

type highFrequencyResponse struct {
	rateLimit *RateLimitResult
	err       error
}

type highFrequencyState struct {
	store    *Store
	interval time.Duration
	requests chan highFrequencyCall
	done     chan struct{}
	snapshot *highFrequencySnapshot
	closeErr error
}

func newHighFrequencyState(store *Store, interval time.Duration) *highFrequencyState {
	if interval <= 0 {
		interval = DefaultSQLiteHighFrequencyFlushInterval
	}
	state := &highFrequencyState{
		store:    store,
		interval: interval,
		requests: make(chan highFrequencyCall, 256),
		done:     make(chan struct{}),
		snapshot: &highFrequencySnapshot{statuses: make(map[int64]cachedUserStatus)},
	}
	go state.run()
	return state
}

func (state *highFrequencyState) userStatusSnapshotFor(userIDs []int64) map[int64]cachedUserStatus {
	return state.snapshot.pendingStatusesFor(userIDs)
}

func (state *highFrequencyState) userStatusSnapshotForGeneration(userIDs []int64) (map[int64]cachedUserStatus, uint64) {
	return state.snapshot.pendingStatusesForGeneration(userIDs)
}

func (state *highFrequencyState) setUserStatus(ctx context.Context, userID int64, online bool) error {
	response, err := state.call(ctx, &setHighFrequencyStatusRequest{userID: userID, online: online})
	if err != nil {
		return err
	}
	return response.err
}

func (state *highFrequencyState) checkRateLimit(
	ctx context.Context,
	subjectID int64,
	surface string,
	cfg RateLimitConfig,
	cost int,
	consume bool,
) (*RateLimitResult, error) {
	requestData := bufferedRateLimitRequest{
		subjectID: subjectID,
		surface:   surface,
		limit:     cfg,
		cost:      cost,
	}
	var request highFrequencyRequest = &checkBufferedRateLimitRequest{bufferedRateLimitRequest: requestData}
	if !consume {
		request = &checkBufferedRateLimitBudgetRequest{bufferedRateLimitRequest: requestData}
	}
	response, err := state.call(ctx, request)
	if err != nil {
		return nil, err
	}
	return response.rateLimit, response.err
}

func (state *highFrequencyState) flush(ctx context.Context) error {
	response, err := state.call(ctx, &flushHighFrequencyStateRequest{})
	if err != nil {
		return err
	}
	return response.err
}

func (state *highFrequencyState) close() error {
	response, err := state.call(context.Background(), &closeHighFrequencyStateRequest{})
	if err != nil {
		if errors.Is(err, errHighFrequencyStateClosed) {
			return state.closeErr
		}
		return err
	}
	return response.err
}

func (state *highFrequencyState) call(ctx context.Context, request highFrequencyRequest) (highFrequencyResponse, error) {
	if ctx == nil {
		return highFrequencyResponse{}, errors.New("SQLite high-frequency state: context is nil")
	}
	call := highFrequencyCall{ctx: ctx, request: request, result: make(chan highFrequencyResponse, 1)}
	if _, isStatusUpdate := request.(*setHighFrequencyStatusRequest); isStatusUpdate {
		call.statusPublication = new(atomic.Uint32)
	}
	select {
	case state.requests <- call:
	case <-ctx.Done():
		return highFrequencyResponse{}, ctx.Err()
	case <-state.done:
		return highFrequencyResponse{}, errHighFrequencyStateClosed
	}
	select {
	case response := <-call.result:
		return response, nil
	case <-ctx.Done():
		if call.statusPublication != nil {
			if call.statusPublication.CompareAndSwap(highFrequencyStatusPending, highFrequencyStatusCanceled) {
				return highFrequencyResponse{}, ctx.Err()
			}
			if call.statusPublication.Load() == highFrequencyStatusPublished {
				return <-call.result, nil
			}
		}
		return highFrequencyResponse{}, ctx.Err()
	case <-state.done:
		select {
		case response := <-call.result:
			return response, nil
		default:
			return highFrequencyResponse{}, errHighFrequencyStateClosed
		}
	}
}

func (state *highFrequencyState) run() {
	ticker := time.NewTicker(state.interval)
	defer ticker.Stop()

	rateLimits := make(map[rateLimitKey]bufferedRateLimitState)
	dirtyRateLimits := make(map[rateLimitKey]bufferedRateLimitState)
	dirtySince := time.Time{}

	for {
		select {
		case call := <-state.requests:
			response := state.handle(call, rateLimits, dirtyRateLimits, &dirtySince)
			if !state.snapshot.hasPendingStatuses() && len(dirtyRateLimits) == 0 {
				dirtySince = time.Time{}
			} else if dirtySince.IsZero() {
				dirtySince = state.store.now()
			}
			call.result <- response
			if _, closeRequest := call.request.(*closeHighFrequencyStateRequest); closeRequest {
				state.closeErr = response.err
				close(state.done)
				return
			}
		case <-ticker.C:
			if len(rateLimits) > 0 {
				state.expireRateLimits(rateLimits, dirtyRateLimits, state.store.now())
			}
			if !state.snapshot.hasPendingStatuses() && len(dirtyRateLimits) == 0 {
				dirtySince = time.Time{}
			}
			if err := state.flushDirty(context.Background(), dirtyRateLimits); err != nil {
				state.store.log.Error("flush SQLite high-frequency state", "err", err)
			} else if !state.snapshot.hasPendingStatuses() && len(dirtyRateLimits) == 0 {
				dirtySince = time.Time{}
			}
		}
	}
}

func (state *highFrequencyState) handle(
	call highFrequencyCall,
	rateLimits map[rateLimitKey]bufferedRateLimitState,
	dirtyRateLimits map[rateLimitKey]bufferedRateLimitState,
	dirtySince *time.Time,
) highFrequencyResponse {
	_, isClose := call.request.(*closeHighFrequencyStateRequest)
	if err := call.ctx.Err(); err != nil && !isClose {
		return highFrequencyResponse{err: err}
	}
	_, isStatusUpdate := call.request.(*setHighFrequencyStatusRequest)
	_, isRateLimitCharge := call.request.(*checkBufferedRateLimitRequest)
	if isStatusUpdate || isRateLimitCharge {
		if err := state.flushIfOverdue(call.ctx, dirtyRateLimits, dirtySince); err != nil {
			return highFrequencyResponse{err: err}
		}
	}
	switch request := call.request.(type) {
	case *setHighFrequencyStatusRequest:
		return highFrequencyResponse{err: state.publishStatus(
			call.ctx,
			request.userID,
			request.online,
			call.statusPublication,
			dirtyRateLimits,
			dirtySince,
		)}
	case *checkBufferedRateLimitRequest:
		result, err := state.checkBufferedRateLimit(call.ctx, &request.bufferedRateLimitRequest, true, rateLimits, dirtyRateLimits, dirtySince)
		return highFrequencyResponse{rateLimit: result, err: err}
	case *checkBufferedRateLimitBudgetRequest:
		result, err := state.checkBufferedRateLimit(call.ctx, &request.bufferedRateLimitRequest, false, rateLimits, dirtyRateLimits, dirtySince)
		return highFrequencyResponse{rateLimit: result, err: err}
	case *flushHighFrequencyStateRequest:
		return highFrequencyResponse{err: state.flushDirty(call.ctx, dirtyRateLimits)}
	case *closeHighFrequencyStateRequest:
		return highFrequencyResponse{err: state.flushDirty(call.ctx, dirtyRateLimits)}
	default:
		return highFrequencyResponse{err: fmt.Errorf("unknown SQLite high-frequency request %T", request)}
	}
}

func (state *highFrequencyState) publishStatus(
	ctx context.Context,
	userID int64,
	online bool,
	publication *atomic.Uint32,
	dirtyRateLimits map[rateLimitKey]bufferedRateLimitState,
	dirtySince *time.Time,
) error {
	for {
		state.snapshot.mu.Lock()
		now := state.store.now()
		if !dirtySince.IsZero() && now.Sub(*dirtySince) >= state.interval {
			state.snapshot.mu.Unlock()
			// Flush without the snapshot lock. A failed flush must leave this
			// status unpublished; a successful flush gets a fresh deadline check.
			if err := state.flushIfOverdue(ctx, dirtyRateLimits, dirtySince); err != nil {
				return err
			}
			continue
		}
		err := state.snapshot.setStatusLocked(ctx, userID, online, now, publication)
		state.snapshot.mu.Unlock()
		return err
	}
}

func (state *highFrequencyState) flushIfOverdue(
	ctx context.Context,
	dirtyRateLimits map[rateLimitKey]bufferedRateLimitState,
	dirtySince *time.Time,
) error {
	if dirtySince.IsZero() || state.store.now().Sub(*dirtySince) < state.interval {
		return nil
	}
	if err := state.flushDirty(ctx, dirtyRateLimits); err != nil {
		return fmt.Errorf("flush overdue SQLite high-frequency state: %w", err)
	}
	*dirtySince = time.Time{}
	return nil
}

func (state *highFrequencyState) checkBufferedRateLimit(
	ctx context.Context,
	request *bufferedRateLimitRequest,
	consume bool,
	rateLimits map[rateLimitKey]bufferedRateLimitState,
	dirtyRateLimits map[rateLimitKey]bufferedRateLimitState,
	dirtySince *time.Time,
) (*RateLimitResult, error) {
	key := rateLimitKey{subjectID: request.subjectID, surface: request.surface}
	counter, found := rateLimits[key]
	if !found {
		row, err := state.store.q.GetRateLimitState(ctx, db.GetRateLimitStateParams{
			SubjectID: request.subjectID,
			Surface:   request.surface,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("load %s rate limit state for user %d: %w", request.surface, request.subjectID, err)
		}
		if err == nil {
			counter = bufferedRateLimitState{
				tokenCount:  int64(row.TokenCount),
				windowStart: row.WindowStart.Time,
				expiresAt:   row.ExpiresAt.Time,
			}
			found = true
		}
	}
	if consume {
		if err := state.flushIfOverdue(ctx, dirtyRateLimits, dirtySince); err != nil {
			return nil, err
		}
	}

	now := state.store.now()
	if !found || !counter.expiresAt.After(now) {
		counter = bufferedRateLimitState{}
		found = false
	}
	windowStart := now
	expiresAt := now.Add(request.limit.Window)
	if found {
		windowStart = counter.windowStart
		expiresAt = counter.expiresAt
	}

	if request.cost > request.limit.Limit || counter.tokenCount+int64(request.cost) > int64(request.limit.Limit) {
		if found {
			rateLimits[key] = counter
		}
		return &RateLimitResult{Wait: waitUntil(now, expiresAt)}, nil
	}
	if !consume {
		return nil, nil //nolint:nilnil // nil result means this budget check is allowed.
	}

	counter.tokenCount += int64(request.cost)
	counter.windowStart = windowStart
	counter.expiresAt = expiresAt
	rateLimits[key] = counter
	dirtyRateLimits[key] = counter
	return nil, nil //nolint:nilnil // nil result means this rate-limit check is allowed.
}

func (state *highFrequencyState) expireRateLimits(
	rateLimits map[rateLimitKey]bufferedRateLimitState,
	dirtyRateLimits map[rateLimitKey]bufferedRateLimitState,
	now time.Time,
) {
	for key, counter := range rateLimits {
		if !counter.expiresAt.After(now) {
			delete(rateLimits, key)
			delete(dirtyRateLimits, key)
		}
	}
}

func (state *highFrequencyState) flushDirty(
	ctx context.Context,
	dirtyRateLimits map[rateLimitKey]bufferedRateLimitState,
) error {
	statuses := state.snapshot.pendingStatuses()
	if len(statuses) == 0 && len(dirtyRateLimits) == 0 {
		return nil
	}
	if err := state.store.flushHighFrequencyState(ctx, statuses, dirtyRateLimits); err != nil {
		return err
	}
	state.snapshot.clearStatuses(statuses)
	for key := range dirtyRateLimits {
		delete(dirtyRateLimits, key)
	}
	return nil
}

func (s *Store) flushHighFrequencyState(
	ctx context.Context,
	statuses map[int64]cachedUserStatus,
	rateLimits map[rateLimitKey]bufferedRateLimitState,
) error {
	if len(statuses) == 0 && len(rateLimits) == 0 {
		return nil
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("begin high-frequency state flush: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	statusIDs := make([]int64, 0, len(statuses))
	for userID := range statuses {
		statusIDs = append(statusIDs, userID)
	}
	slices.Sort(statusIDs)
	for _, userID := range statusIDs {
		status := statuses[userID]
		count, err := qtx.SetUserStatusAt(ctx, db.SetUserStatusAtParams{
			ID:         userID,
			IsOnline:   status.online,
			LastSeenAt: pgtype.Timestamptz{Time: status.lastSeen, Valid: true},
		})
		if err != nil {
			return fmt.Errorf("flush status for user %d: %w", userID, err)
		}
		if count == 0 {
			return fmt.Errorf("flush status for user %d: user not found", userID)
		}
	}

	rateLimitKeys := make([]rateLimitKey, 0, len(rateLimits))
	for key := range rateLimits {
		rateLimitKeys = append(rateLimitKeys, key)
	}
	sort.Slice(rateLimitKeys, func(i, j int) bool {
		if rateLimitKeys[i].subjectID != rateLimitKeys[j].subjectID {
			return rateLimitKeys[i].subjectID < rateLimitKeys[j].subjectID
		}
		return rateLimitKeys[i].surface < rateLimitKeys[j].surface
	})
	for _, key := range rateLimitKeys {
		counter := rateLimits[key]
		if err := qtx.ReplaceRateLimitState(ctx, db.ReplaceRateLimitStateParams{
			SubjectID:   key.subjectID,
			Surface:     key.surface,
			TokenCount:  int32(counter.tokenCount), //nolint:gosec // buffered counters are bounded by their configured limits
			WindowStart: pgtype.Timestamptz{Time: counter.windowStart, Valid: true},
			ExpiresAt:   pgtype.Timestamptz{Time: counter.expiresAt, Valid: true},
		}); err != nil {
			return fmt.Errorf("flush %s rate limit for user %d: %w", key.surface, key.subjectID, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit high-frequency state flush: %w", err)
	}
	return nil
}
