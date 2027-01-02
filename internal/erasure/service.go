package erasure

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/teagramhq/teagram-server/internal/store"
)

// DefaultBeatInterval is how often a running server advances the heartbeat and
// retries pending records. A restore to a point older than this is detected.
const DefaultBeatInterval = time.Minute

// reseedQuiet is how old the heartbeat must be before a reseed runs. A running
// server rewrites it every DefaultBeatInterval.
const reseedQuiet = 2 * DefaultBeatInterval

// restoreHorizon is how far back a restore has to reach to be one that startup
// must not miss.
const restoreHorizon = time.Hour

// ReseedWarning is what an operator has to know before reseeding.
const ReseedWarning = "reseed builds the journal from the database's rows only: " +
	"an erasure that only the lost journal held is never replayed, and that account stays un-erased"

// flushTimeout bounds the database work of a flush or a heartbeat, which is
// detached from cancellation: a flush records an erasure that has already
// committed, and a cancelled write can make the store fail to close.
const flushTimeout = 30 * time.Second

var (
	// ErrJournalUnavailable is returned while the journal cannot be written.
	ErrJournalUnavailable = errors.New("erasure journal cannot be written")

	errStopped        = errors.New("erasure service is stopped")
	errNotStarted     = errors.New("erasure service is not started")
	errAlreadyStarted = errors.New("erasure service is already started")
	errNotRecovered   = errors.New("erasure service has not recovered")
)

// Option configures a Service.
type Option func(*Service)

// WithBeatInterval overrides DefaultBeatInterval.
func WithBeatInterval(d time.Duration) Option {
	return func(s *Service) { s.beatInterval = d }
}

// Service is the only path by which an erasure reaches the journal. One
// goroutine does all the writing, so appends never overlap.
type Service struct {
	st           *store.Store
	journal      *Journal
	log          *slog.Logger
	beatInterval time.Duration

	requests chan eraseRequest
	failed   chan error
	stopped  chan struct{}
	started  atomic.Bool
	// unlock releases the journal's writer lock, held from Recover to Close.
	unlock func() error

	// Owned by the flusher goroutine.
	breakerOpen bool
	tripped     error
}

type eraseRequest struct {
	ctx       context.Context //nolint:containedctx // handed to the flusher goroutine with the call it belongs to.
	userID    int64
	deletedAt time.Time
	reply     chan error
}

// NewService returns a service over st and journal. Call Recover, then Start,
// and Close if Start is never reached.
func NewService(st *store.Store, journal *Journal, log *slog.Logger, opts ...Option) *Service {
	s := &Service{
		st:           st,
		journal:      journal,
		log:          log,
		beatInterval: DefaultBeatInterval,
		requests:     make(chan eraseRequest),
		failed:       make(chan error, 1),
		stopped:      make(chan struct{}),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Recover reconciles the database with the journal. It must succeed before any
// listener opens. It flushes pending records, replays the ones a restore removed
// from the database, and records when a restore was detected or could not be
// ruled out. An error means the two cannot be reconciled and the server must not
// start. The service holds the journal from then on, so a second one cannot
// recover over the same directory.
func (s *Service) Recover(ctx context.Context) (err error) {
	// The flusher owns the journal from Start on. This returns before the
	// deferred Close, which would take the writer lock from under it.
	if s.started.Load() {
		return errAlreadyStarted
	}
	// First, so nothing is written where the database might be.
	if err := s.journal.rejectDatabase(s.st.SQLiteFile()); err != nil {
		return err
	}
	if s.unlock == nil {
		unlock, err := s.journal.lock()
		if err != nil {
			return err
		}
		s.unlock = unlock
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, s.Close())
		}
	}()
	// Read the heartbeat file before the database and the database before the
	// journal: each is written in the opposite order.
	fileBeat, err := s.journal.readBeat()
	beatUnreadable := errors.Is(err, errBeatCorrupt)
	if err != nil && !beatUnreadable {
		return err
	}
	beatAge, beating, err := s.journal.beatAge()
	if err != nil {
		return err
	}
	dbBeat, _, err := s.st.AccountErasureState(ctx)
	if err != nil {
		return err
	}
	rows, err := s.st.AccountErasures(ctx)
	if err != nil {
		return err
	}
	records, exists, err := s.journal.Load(pendingRecords(rows)...)
	if err != nil {
		return err
	}
	if !exists {
		// The journal is created before either heartbeat is written, so one on
		// any side means it existed, even if the restored database holds no record.
		if len(rows) > 0 || dbBeat > 0 || fileBeat > 0 || beatUnreadable {
			return fmt.Errorf("erasure journal is missing but this is not a first start "+
				"(%d erasure records, database heartbeat %d, journal heartbeat %d); "+
				"restore the journal directory. Only if no copy of it exists, run "+
				"`teagramd maintenance reseed-erasure-journal`: %s", len(rows), dbBeat, fileBeat, ReseedWarning)
		}
		if err := s.journal.Create(); err != nil {
			return err
		}
	}

	inDatabase := make(map[int64]bool, len(rows))
	for _, row := range rows {
		inDatabase[row.Seq] = true
		held, ok := records[row.Seq]
		switch {
		case ok && !samePayload(held, row.AccountErasure):
			return fmt.Errorf("erasure sequence %d differs between the database and the journal; "+
				"keep both, restore the journal from its own backup if it is the damaged side, "+
				"and never run reseed over a differing record", row.Seq)
		case !ok && row.Flushed:
			return fmt.Errorf("database has erasure sequence %d the journal lacks; "+
				"keep both and restore the journal from its own backup. Only if no copy of it exists, run "+
				"`teagramd maintenance reseed-erasure-journal`: %s", row.Seq, ReseedWarning)
		}
	}
	if err := s.flush(ctx, s.journal.Backfill); err != nil {
		return fmt.Errorf("flush pending erasure records: %w", err)
	}

	var missing []store.AccountErasure
	var maxUserID int64
	for _, seq := range slices.Sorted(maps.Keys(records)) {
		maxUserID = max(maxUserID, records[seq].UserID)
		if !inDatabase[seq] {
			missing = append(missing, records[seq])
		}
	}

	// A database that has a heartbeat has been through here before, so a
	// directory without one has lost the means to rule a restore out.
	beatLost := beatUnreadable || (fileBeat == 0 && dbBeat > 0)
	// A dump taken while no server was running holds the same heartbeat as the
	// directory. Once the last one is older than the horizon, restoring such a
	// dump could have gone back that far, so a long stop counts as a restore.
	longStop := beating && beatAge > restoreHorizon

	// Recorded before the replay: once replayed, a restore that left the
	// heartbeat level would no longer show.
	if len(missing) > 0 || beatLost || longStop || fileBeat > dbBeat {
		s.log.Warn("database restore detected or not ruled out", "erasures_to_replay", len(missing),
			"database_heartbeat", dbBeat, "journal_heartbeat", fileBeat, "journal_heartbeat_lost", beatLost,
			"journal_heartbeat_age", beatAge.Truncate(time.Second))
		if err := s.st.RecordAccountErasureRestore(ctx); err != nil {
			return err
		}
	}
	for _, r := range missing {
		// Replay stores the record as flushed, so sync its line first: it may
		// have been written just before a crash.
		if err := s.journal.Backfill(r); err != nil {
			return err
		}
		if err := s.st.ReplayAccountErasure(ctx, r); err != nil {
			return fmt.Errorf("replay erasure sequence %d for user %d: %w", r.Seq, r.UserID, err)
		}
		s.log.Info("replayed account erasure", "seq", r.Seq, "user_id", r.UserID)
	}
	if len(records) > 0 {
		if err := s.st.AdvanceAccountErasureSequences(ctx, maxSeq(records), maxUserID); err != nil {
			return err
		}
	}

	beat := max(fileBeat, dbBeat) + 1
	if err := s.st.RaiseAccountErasureBeat(ctx, beat); err != nil {
		return err
	}
	return s.journal.writeBeat(beat)
}

// Close releases the journal. The function Start returns does it too.
func (s *Service) Close() error {
	if s.unlock == nil {
		return nil
	}
	unlock := s.unlock
	s.unlock = nil
	if err := unlock(); err != nil {
		return fmt.Errorf("erasure journal: release the writer lock: %w", err)
	}
	return nil
}

// Start runs the flusher until the returned function is called. A service
// starts once, after Recover.
func (s *Service) Start() (stop func(), err error) {
	if s.unlock == nil {
		return nil, errNotRecovered
	}
	if !s.started.CompareAndSwap(false, true) {
		return nil, errAlreadyStarted
	}
	ctx, cancel := context.WithCancel(context.Background())
	go s.run(ctx)
	return sync.OnceFunc(func() {
		cancel()
		<-s.stopped
		if err := s.Close(); err != nil {
			s.log.Error("close the erasure service", "err", err)
		}
	}), nil
}

// Failed reports that the database no longer matches the journal. The server
// must stop admitting clients and exit.
func (s *Service) Failed() <-chan error { return s.failed }

// EraseAccount erases userID and returns nil only once the journal holds the
// record on disk. After an error the erasure may still have committed, in which
// case its record stays pending and is flushed later.
func (s *Service) EraseAccount(ctx context.Context, userID int64, deletedAt time.Time) error {
	if !s.started.Load() {
		return errNotStarted
	}
	request := eraseRequest{ctx: ctx, userID: userID, deletedAt: deletedAt, reply: make(chan error, 1)}
	select {
	case s.requests <- request:
		return <-request.reply
	case <-s.stopped:
		return errStopped
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) run(ctx context.Context) {
	defer close(s.stopped)
	ticker := time.NewTicker(s.beatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case request := <-s.requests:
			request.reply <- s.erase(request.ctx, request.userID, request.deletedAt)
		case <-ticker.C:
			s.tick(ctx)
		}
	}
}

func (s *Service) erase(ctx context.Context, userID int64, deletedAt time.Time) error {
	if s.tripped != nil {
		return s.tripped
	}
	// With the breaker open, nothing new commits until the journal takes the
	// records already waiting for it.
	if s.breakerOpen {
		if err := s.flushPending(ctx); err != nil {
			return err
		}
	}
	if err := s.st.EraseAccountRecorded(ctx, userID, deletedAt); err != nil {
		return err
	}
	return s.flushPending(ctx)
}

func (s *Service) tick(ctx context.Context) {
	if s.tripped != nil {
		return
	}
	if err := s.flushPending(ctx); err != nil {
		s.log.Error("flush pending erasure records", "err", err)
	}
	// The heartbeat also tells a reseed that this server is running, so a
	// journal that cannot be written does not stop it.
	if s.tripped != nil {
		return
	}
	if err := s.beat(ctx); err != nil {
		s.log.Error("erasure heartbeat", "err", err)
	}
}

// flushPending appends the waiting records and moves the breaker and tripwire.
func (s *Service) flushPending(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTimeout)
	defer cancel()
	err := s.flush(ctx, s.journal.Append)
	switch {
	case errors.Is(err, ErrDiverged):
		s.trip(err)
	case errors.Is(err, ErrJournalUnavailable), errors.Is(err, ErrJournalCorrupt):
		if !s.breakerOpen {
			s.log.Error("erasure journal breaker opened; refusing new erasures", "err", err)
		}
		s.breakerOpen = true
	case err == nil:
		s.breakerOpen = false
	}
	return err
}

// flush writes every pending record with write, then marks it flushed.
func (s *Service) flush(ctx context.Context, write func(store.AccountErasure) error) error {
	pending, err := s.st.PendingAccountErasures(ctx)
	if err != nil {
		return err
	}
	for _, r := range pending {
		if err := write(r); err != nil {
			if errors.Is(err, ErrDiverged) || errors.Is(err, ErrJournalCorrupt) {
				return err
			}
			return fmt.Errorf("%w: %w", ErrJournalUnavailable, err)
		}
		if err := s.st.MarkAccountErasureFlushed(ctx, r.Seq); err != nil {
			return err
		}
	}
	return nil
}

// beat advances the heartbeat in the database, then in the journal directory. A
// database behind the directory was rolled back under this server; advancing it
// would hide that from the next start. So would replacing a heartbeat that is
// unreadable or gone, which Recover left in place.
func (s *Service) beat(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTimeout)
	defer cancel()
	fileBeat, err := s.journal.readBeat()
	switch {
	case errors.Is(err, errBeatCorrupt):
		s.trip(fmt.Errorf("%w: %w", ErrDiverged, err))
		return nil
	case err != nil:
		return err
	case fileBeat == 0:
		s.trip(fmt.Errorf("%w: the journal heartbeat is gone", ErrDiverged))
		return nil
	}
	dbBeat, _, err := s.st.AccountErasureState(ctx)
	if err != nil {
		return err
	}
	if fileBeat > dbBeat {
		s.trip(fmt.Errorf("%w: database heartbeat %d is behind %d", ErrDiverged, dbBeat, fileBeat))
		return nil
	}
	next, err := s.st.AdvanceAccountErasureBeat(ctx)
	if err != nil {
		return err
	}
	return s.journal.writeBeat(max(next, fileBeat))
}

func (s *Service) trip(err error) {
	s.tripped = err
	s.log.Error("database no longer matches the erasure journal; stopping", "err", err)
	s.failed <- err
}

// Reseed appends the database's records that the journal lacks and returns how
// many. It never removes or replaces a record on either side; a sequence the two
// hold differently is ErrDiverged and nothing is written. It refuses while the
// heartbeat is fresh or the writer lock is held, as a server is then writing the
// journal. See ReseedWarning for what it cannot recover.
func Reseed(ctx context.Context, st *store.Store, journal *Journal) (added int, err error) {
	if err := journal.rejectDatabase(st.SQLiteFile()); err != nil {
		return 0, err
	}
	age, beating, err := journal.beatAge()
	if err != nil {
		return 0, err
	}
	if beating && age < reseedQuiet {
		return 0, fmt.Errorf("the journal heartbeat is %s old: stop teagramd and wait until it is %s old",
			age.Truncate(time.Second), reseedQuiet)
	}
	unlock, err := journal.lock()
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	rows, err := st.AccountErasures(ctx)
	if err != nil {
		return 0, err
	}
	records, exists, err := journal.Load(pendingRecords(rows)...)
	if err != nil {
		return 0, err
	}
	for _, row := range rows {
		if held, ok := records[row.Seq]; ok && !samePayload(held, row.AccountErasure) {
			return 0, fmt.Errorf("%w: sequence %d", ErrDiverged, row.Seq)
		}
	}
	if !exists {
		if err := journal.Create(); err != nil {
			return 0, err
		}
	}
	for _, row := range rows {
		_, held := records[row.Seq]
		// A pending record's line may never have been synced; Backfill syncs a
		// held one.
		if !held || !row.Flushed {
			if err := journal.Backfill(row.AccountErasure); err != nil {
				return added, err
			}
			if !held {
				added++
			}
		}
		if !row.Flushed {
			if err := st.MarkAccountErasureFlushed(ctx, row.Seq); err != nil {
				return added, err
			}
		}
	}
	return added, nil
}

// pendingRecords are the records among rows the journal has yet to receive.
func pendingRecords(rows []store.AccountErasureRow) []store.AccountErasure {
	var pending []store.AccountErasure
	for _, row := range rows {
		if !row.Flushed {
			pending = append(pending, row.AccountErasure)
		}
	}
	return pending
}
