package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// DefaultSQLiteHighFrequencyFlushInterval is the normal durability window for
// SQLite presence and typing rate-limit state.
const DefaultSQLiteHighFrequencyFlushInterval = time.Second

const typingRateLimitSurface = "messages_set_typing"

var errHighFrequencyStateClosed = errors.New("SQLite high-frequency state is closed")

type cachedUserStatus struct {
	online   bool
	lastSeen time.Time
}

type highFrequencySnapshot struct {
	mu       sync.RWMutex
	statuses map[int64]cachedUserStatus
}

func (snapshot *highFrequencySnapshot) status(userID int64) (cachedUserStatus, bool) {
	snapshot.mu.RLock()
	defer snapshot.mu.RUnlock()
	status, ok := snapshot.statuses[userID]
	return status, ok
}

func (snapshot *highFrequencySnapshot) setStatus(userID int64, status cachedUserStatus) {
	snapshot.mu.Lock()
	snapshot.statuses[userID] = status
	snapshot.mu.Unlock()
}

func (snapshot *highFrequencySnapshot) deleteStatus(userID int64) {
	snapshot.mu.Lock()
	delete(snapshot.statuses, userID)
	snapshot.mu.Unlock()
}

type typingRateLimitState struct {
	tokenCount  int64
	windowStart time.Time
	expiresAt   time.Time
}

type highFrequencyRequestKind uint8

const (
	setHighFrequencyStatus highFrequencyRequestKind = iota
	checkTypingRateLimit
	checkTypingRateLimitBudget
	flushHighFrequencyState
	closeHighFrequencyState
)

type highFrequencyRequest struct {
	kind     highFrequencyRequestKind
	ctx      context.Context
	userID   int64
	online   bool
	lastSeen time.Time
	cost     int
	limit    RateLimitConfig
	result   chan highFrequencyResponse
}

type highFrequencyResponse struct {
	rateLimit *RateLimitResult
	err       error
}

type highFrequencyState struct {
	store    *Store
	interval time.Duration
	requests chan highFrequencyRequest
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
		requests: make(chan highFrequencyRequest, 256),
		done:     make(chan struct{}),
		snapshot: &highFrequencySnapshot{statuses: make(map[int64]cachedUserStatus)},
	}
	go state.run()
	return state
}

func (state *highFrequencyState) userStatusSnapshot() *highFrequencySnapshot {
	return state.snapshot
}

func (state *highFrequencyState) setUserStatus(ctx context.Context, userID int64, online bool, at time.Time) error {
	response, err := state.call(ctx, highFrequencyRequest{
		kind:     setHighFrequencyStatus,
		ctx:      ctx,
		userID:   userID,
		online:   online,
		lastSeen: at,
	})
	if err != nil {
		return err
	}
	return response.err
}

func (state *highFrequencyState) checkRateLimit(
	ctx context.Context,
	subjectID int64,
	cfg RateLimitConfig,
	cost int,
	consume bool,
) (*RateLimitResult, error) {
	kind := checkTypingRateLimitBudget
	if consume {
		kind = checkTypingRateLimit
	}
	response, err := state.call(ctx, highFrequencyRequest{
		kind:   kind,
		ctx:    ctx,
		userID: subjectID,
		cost:   cost,
		limit:  cfg,
	})
	if err != nil {
		return nil, err
	}
	return response.rateLimit, response.err
}

func (state *highFrequencyState) flush(ctx context.Context) error {
	response, err := state.call(ctx, highFrequencyRequest{kind: flushHighFrequencyState, ctx: ctx})
	if err != nil {
		return err
	}
	return response.err
}

func (state *highFrequencyState) close() error {
	response, err := state.call(context.Background(), highFrequencyRequest{kind: closeHighFrequencyState, ctx: context.Background()})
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
	request.result = make(chan highFrequencyResponse, 1)
	select {
	case state.requests <- request:
	case <-ctx.Done():
		return highFrequencyResponse{}, ctx.Err()
	case <-state.done:
		return highFrequencyResponse{}, errHighFrequencyStateClosed
	}
	select {
	case response := <-request.result:
		return response, nil
	case <-ctx.Done():
		return highFrequencyResponse{}, ctx.Err()
	case <-state.done:
		select {
		case response := <-request.result:
			return response, nil
		default:
			return highFrequencyResponse{}, errHighFrequencyStateClosed
		}
	}
}

func (state *highFrequencyState) run() {
	ticker := time.NewTicker(state.interval)
	defer ticker.Stop()

	statuses := make(map[int64]cachedUserStatus)
	dirtyStatuses := make(map[int64]cachedUserStatus)
	typingLimits := make(map[int64]typingRateLimitState)
	dirtyTypingLimits := make(map[int64]typingRateLimitState)
	dirtySince := time.Time{}

	for {
		select {
		case request := <-state.requests:
			response := state.handle(request, statuses, dirtyStatuses, typingLimits, dirtyTypingLimits, &dirtySince)
			if len(dirtyStatuses) == 0 && len(dirtyTypingLimits) == 0 {
				dirtySince = time.Time{}
			} else if dirtySince.IsZero() {
				dirtySince = state.store.now()
			}
			request.result <- response
			if request.kind == closeHighFrequencyState {
				state.closeErr = response.err
				close(state.done)
				return
			}
		case <-ticker.C:
			state.expireTypingLimits(typingLimits, dirtyTypingLimits, state.store.now())
			if len(dirtyStatuses) == 0 && len(dirtyTypingLimits) == 0 {
				dirtySince = time.Time{}
			}
			if err := state.flushDirty(context.Background(), statuses, dirtyStatuses, dirtyTypingLimits); err != nil {
				state.store.log.Error("flush SQLite high-frequency state", "err", err)
			} else if len(dirtyStatuses) == 0 && len(dirtyTypingLimits) == 0 {
				dirtySince = time.Time{}
			}
		}
	}
}

func (state *highFrequencyState) handle(
	request highFrequencyRequest,
	statuses map[int64]cachedUserStatus,
	dirtyStatuses map[int64]cachedUserStatus,
	typingLimits map[int64]typingRateLimitState,
	dirtyTypingLimits map[int64]typingRateLimitState,
	dirtySince *time.Time,
) highFrequencyResponse {
	if err := request.ctx.Err(); err != nil && request.kind != closeHighFrequencyState {
		return highFrequencyResponse{err: err}
	}
	if (request.kind == setHighFrequencyStatus || request.kind == checkTypingRateLimit) &&
		!dirtySince.IsZero() && state.store.now().Sub(*dirtySince) >= state.interval {
		if err := state.flushDirty(request.ctx, statuses, dirtyStatuses, dirtyTypingLimits); err != nil {
			return highFrequencyResponse{err: fmt.Errorf("flush overdue SQLite high-frequency state: %w", err)}
		}
		*dirtySince = time.Time{}
	}
	switch request.kind {
	case setHighFrequencyStatus:
		status := cachedUserStatus{online: request.online, lastSeen: request.lastSeen}
		statuses[request.userID] = status
		dirtyStatuses[request.userID] = status
		state.snapshot.setStatus(request.userID, status)
		return highFrequencyResponse{}
	case checkTypingRateLimit, checkTypingRateLimitBudget:
		result, err := state.checkTypingLimit(request, typingLimits, dirtyTypingLimits)
		return highFrequencyResponse{rateLimit: result, err: err}
	case flushHighFrequencyState:
		return highFrequencyResponse{err: state.flushDirty(request.ctx, statuses, dirtyStatuses, dirtyTypingLimits)}
	case closeHighFrequencyState:
		return highFrequencyResponse{err: state.flushDirty(request.ctx, statuses, dirtyStatuses, dirtyTypingLimits)}
	default:
		return highFrequencyResponse{err: fmt.Errorf("unknown SQLite high-frequency operation %d", request.kind)}
	}
}

func (state *highFrequencyState) checkTypingLimit(
	request highFrequencyRequest,
	typingLimits map[int64]typingRateLimitState,
	dirtyTypingLimits map[int64]typingRateLimitState,
) (*RateLimitResult, error) {
	counter, found := typingLimits[request.userID]
	if !found {
		row, err := state.store.q.GetRateLimitState(request.ctx, db.GetRateLimitStateParams{
			SubjectID: request.userID,
			Surface:   typingRateLimitSurface,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("load typing rate limit state: %w", err)
		}
		if err == nil {
			counter = typingRateLimitState{
				tokenCount:  int64(row.TokenCount),
				windowStart: row.WindowStart.Time,
				expiresAt:   row.ExpiresAt.Time,
			}
			found = true
		}
	}

	now := state.store.now()
	if !found || !counter.expiresAt.After(now) {
		counter = typingRateLimitState{}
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
			typingLimits[request.userID] = counter
		}
		return &RateLimitResult{Wait: waitUntil(now, expiresAt)}, nil
	}
	if request.kind == checkTypingRateLimitBudget {
		return nil, nil //nolint:nilnil // nil result means this budget check is allowed.
	}

	counter.tokenCount += int64(request.cost)
	counter.windowStart = windowStart
	counter.expiresAt = expiresAt
	typingLimits[request.userID] = counter
	dirtyTypingLimits[request.userID] = counter
	return nil, nil //nolint:nilnil // nil result means this rate-limit check is allowed.
}

func (state *highFrequencyState) expireTypingLimits(
	typingLimits map[int64]typingRateLimitState,
	dirtyTypingLimits map[int64]typingRateLimitState,
	now time.Time,
) {
	for subjectID, counter := range typingLimits {
		if !counter.expiresAt.After(now) {
			delete(typingLimits, subjectID)
			delete(dirtyTypingLimits, subjectID)
		}
	}
}

func (state *highFrequencyState) flushDirty(
	ctx context.Context,
	statuses map[int64]cachedUserStatus,
	dirtyStatuses map[int64]cachedUserStatus,
	dirtyTypingLimits map[int64]typingRateLimitState,
) error {
	if len(dirtyStatuses) == 0 && len(dirtyTypingLimits) == 0 {
		return nil
	}
	if err := state.store.flushHighFrequencyState(ctx, dirtyStatuses, dirtyTypingLimits); err != nil {
		return err
	}
	for userID := range dirtyStatuses {
		delete(statuses, userID)
		delete(dirtyStatuses, userID)
		state.snapshot.deleteStatus(userID)
	}
	for subjectID := range dirtyTypingLimits {
		delete(dirtyTypingLimits, subjectID)
	}
	return nil
}

func (s *Store) flushHighFrequencyState(
	ctx context.Context,
	statuses map[int64]cachedUserStatus,
	typingLimits map[int64]typingRateLimitState,
) error {
	if len(statuses) == 0 && len(typingLimits) == 0 {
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

	subjectIDs := make([]int64, 0, len(typingLimits))
	for subjectID := range typingLimits {
		subjectIDs = append(subjectIDs, subjectID)
	}
	slices.Sort(subjectIDs)
	for _, subjectID := range subjectIDs {
		counter := typingLimits[subjectID]
		if err := qtx.ReplaceRateLimitState(ctx, db.ReplaceRateLimitStateParams{
			SubjectID:   subjectID,
			Surface:     typingRateLimitSurface,
			TokenCount:  int32(counter.tokenCount), //nolint:gosec // typing counters are bounded by their configured limit
			WindowStart: pgtype.Timestamptz{Time: counter.windowStart, Valid: true},
			ExpiresAt:   pgtype.Timestamptz{Time: counter.expiresAt, Valid: true},
		}); err != nil {
			return fmt.Errorf("flush typing rate limit for user %d: %w", subjectID, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit high-frequency state flush: %w", err)
	}
	return nil
}
