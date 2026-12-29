package erasure

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/teagramhq/teagram-server/internal/store"
)

// DefaultBeatInterval is how often a running server advances the heartbeat and
// retries pending records. A restore to a point older than this is detected.
const DefaultBeatInterval = time.Minute

// flushTimeout bounds the database work of a flush, which is detached from the
// caller: the erasure it records has already committed.
const flushTimeout = 30 * time.Second

var (
	// ErrJournalUnavailable is returned while the journal cannot be written.
	ErrJournalUnavailable = errors.New("erasure journal cannot be written")

	errStopped = errors.New("erasure service is stopped")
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

// NewService returns a service over st and journal. Call Recover, then Start.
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
// from the database, and records when a restore was detected. An error means the
// two cannot be reconciled and the server must not start.
func (s *Service) Recover(ctx context.Context) error {
	// Read the heartbeat file before the database and the database before the
	// journal: each is written in the opposite order.
	fileBeat, err := s.journal.readBeat()
	beatUnreadable := errors.Is(err, errBeatCorrupt)
	if err != nil && !beatUnreadable {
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
	records, exists, err := s.journal.Load()
	if err != nil {
		return err
	}
	if !exists {
		if len(rows) > 0 {
			return fmt.Errorf("erasure journal is missing but the database holds %d erasure records; "+
				"put the journal directory back or run `teagramd maintenance reseed-erasure-journal`", len(rows))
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
		case ok && !samePayload(held, row):
			return fmt.Errorf("erasure sequence %d differs between the database and the journal", row.Seq)
		case !ok && row.Flushed:
			return fmt.Errorf("database has erasure sequence %d the journal lacks; "+
				"run `teagramd maintenance reseed-erasure-journal` after checking the journal directory", row.Seq)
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

	// Recorded before the replay: once replayed, a restore that left the
	// heartbeat level would no longer show.
	if len(missing) > 0 || beatLost || fileBeat > dbBeat {
		s.log.Warn("database restore detected or not ruled out", "erasures_to_replay", len(missing),
			"database_heartbeat", dbBeat, "journal_heartbeat", fileBeat, "journal_heartbeat_lost", beatLost)
		if err := s.st.RecordAccountErasureRestore(ctx); err != nil {
			return err
		}
	}
	for _, r := range missing {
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

// Start runs the flusher until the returned function is called.
func (s *Service) Start() (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	go s.run(ctx)
	return func() {
		cancel()
		<-s.stopped
	}
}

// Failed reports that the database no longer matches the journal. The server
// must stop admitting clients and exit.
func (s *Service) Failed() <-chan error { return s.failed }

// EraseAccount erases userID and returns nil only once the journal holds the
// record on disk. After an error the erasure may still have committed, in which
// case its record stays pending and is flushed later.
func (s *Service) EraseAccount(ctx context.Context, userID int64, deletedAt time.Time) error {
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
	case errors.Is(err, ErrJournalUnavailable):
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
			if errors.Is(err, ErrDiverged) {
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
// would hide that from the next start.
func (s *Service) beat(ctx context.Context) error {
	fileBeat, err := s.journal.readBeat()
	if err != nil && !errors.Is(err, errBeatCorrupt) {
		return err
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
// hold differently is ErrDiverged and nothing is written.
func Reseed(ctx context.Context, st *store.Store, journal *Journal) (int, error) {
	rows, err := st.AccountErasures(ctx)
	if err != nil {
		return 0, err
	}
	records, exists, err := journal.Load()
	if err != nil {
		return 0, err
	}
	for _, row := range rows {
		if held, ok := records[row.Seq]; ok && !samePayload(held, row) {
			return 0, fmt.Errorf("%w: sequence %d", ErrDiverged, row.Seq)
		}
	}
	if !exists {
		if err := journal.Create(); err != nil {
			return 0, err
		}
	}
	added := 0
	for _, row := range rows {
		if _, ok := records[row.Seq]; !ok {
			if err := journal.Backfill(row); err != nil {
				return added, err
			}
			added++
		}
		if !row.Flushed {
			if err := st.MarkAccountErasureFlushed(ctx, row.Seq); err != nil {
				return added, err
			}
		}
	}
	return added, nil
}
