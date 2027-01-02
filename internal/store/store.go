// Package store persists users and login codes in Postgres.
package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/catalog"
	"github.com/teagramhq/teagram-server/internal/keycrypt"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

// Store is the Postgres-backed persistence layer.
type Store struct {
	pool                             storePool
	q                                Querier
	queryForDBTX                     func(DBTX) Querier
	locker                           Locker
	notifier                         Notifier
	fileIDReservationOnce            sync.Once
	fileIDReservationGate            chan struct{}
	cipher                           *keycrypt.Cipher
	sqliteHighFrequencyFlushInterval time.Duration
	sqliteFile                       string
	highFrequencyState               *highFrequencyState
	// blobs is the backend in-flight upload part bytes go to; the parts rows
	// account for them. Every Store owns one.
	blobs blob.Store
	// withoutBlobStore permits database-only callers such as the invite operator
	// commands to open the Store without initializing an upload backend.
	withoutBlobStore bool

	// log carries the store's own diagnostics: the states a write reaches that
	// no return value reports. Never nil — Open defaults it to slog.Default(),
	// so a caller that passes no logger still gets those records somewhere
	// rather than silence.
	log *slog.Logger

	// logAuthKeyUnbinds enables per-operation auth-key unbind diagnostics. It is
	// opt-in so deployments only expose these identifiers where troubleshooting
	// requires them.
	logAuthKeyUnbinds bool

	// sessionIP and sessionDeviceLabels independently control which authorization
	// metadata is persisted and exposed. Session IP is privacy-sensitive and
	// defaults off; labels preserve the existing default-on device view.
	sessionIP           bool
	sessionDeviceLabels bool

	// Channel bounds, seeded from the defaults in channels.go. They are fields
	// rather than constants only so a test can exercise the cap branches without
	// writing 10 000 rows; a test lowering them on its own Store cannot disturb
	// another test's Store, which package-level vars would not give under
	// t.Parallel().
	maxChannelParticipants int
	maxChannelsPerUser     int
	// maxContactsPerUser defaults to the shipped bound; only the performance
	// fixture overrides it.
	maxContactsPerUser int

	// newChannelID draws a new channel's id, seeded with randomChannelID. It is
	// a field for the reason the bounds above are: the collision retry and the
	// fail-closed branch are unreachable through crypto/rand at any test's
	// scale, and a test substituting a draw on its own Store leaves every other
	// Store in a parallel run alone.
	newChannelID func() (int64, error)

	// newPollID draws a poll's id, seeded with randomPollID. It is a field so a
	// test can force poll collisions on one Store without sharing randomness
	// controls with a parallel test's Store.
	newPollID func() (int64, error)

	// deniedHook is a test-only callback fired in CheckRateLimit after the
	// INSERT denial and before the GET. Scoped to the Store so parallel tests
	// each own their own hook without racing.
	deniedHook func()

	// reserveGapHook is a test-only callback fired in ReserveRateLimit after the
	// attempt denies and before the denial's expires_at read. Scoped to the Store for
	// the reason deniedHook is.
	reserveGapHook func()

	// searchPageHook is a test-only callback fired in SearchGlobal between the
	// key read and the body read, the window a delete or a ban lands in. Scoped
	// to the Store for the reason deniedHook is.
	searchPageHook func()

	// deleteWalkHook is a test-only callback fired in DeleteMessages after the
	// fan-out copies are read and before the per-owner locks are taken. That gap
	// is where a concurrent self-delete that committed while the walk waited on
	// an owner lock lands — the window the walk's already-deleted check has to
	// survive — and it is not otherwise reachable deterministically: a test that
	// raced the walk from a goroutine would be asserting on whichever side the
	// scheduler happened to run first.
	// Scoped to the Store for the reason searchPageHook is.
	deleteWalkHook func()

	// deleteCopyHook is a test-only callback after one self-only message copy
	// has been soft-deleted. It lets concurrency tests hold the transaction
	// between rows in a batch, with any trigger locks still held.
	deleteCopyHook func(ownerID, localID int64)

	// These pauses let composition tests place a committed receipt between the
	// initial lock-free lookup and target resolution, or after the locked identity check.
	messageDeleteReceiptBeforeResolutionHook func() error
	messageDeleteReceiptAfterLockedMissHook  func()

	// authKeyResetBeforeCommitHook pauses a reset after its UPDATE has run and
	// before the commit decision. It gives cancellation tests a deterministic
	// point to prove the transaction rolls back without exposing target ids.
	authKeyResetBeforeCommitHook func()

	// peerDialogsSnapshotHook is a test-only callback fired after the
	// messages.getPeerDialogs transaction starts and before its first read. It
	// gives concurrency tests a deterministic point to commit a membership
	// change before selection and hydration use the snapshot.
	peerDialogsSnapshotHook func()

	// getMessagesSnapshotHook fires after the first message-row read establishes
	// the repeatable-read snapshot and before membership or hydration reads.
	getMessagesSnapshotHook func()

	// dialogPinMutationHook pauses a pin mutation after it owns the account
	// advisory lock, so tests can place membership removals on either side of it.
	dialogPinMutationHook func()

	// leaveChannelOwnerLockHook pauses a channel leave after the channel row is
	// locked and before the member owner's advisory lock is acquired.
	leaveChannelOwnerLockHook func()

	// chatInfoSnapshotHook is a test-only callback fired after the member-chat
	// selection read and before participant/profile hydration. It lets tests
	// commit membership changes between reads and verify snapshot consistency.
	chatInfoSnapshotHook func()

	// chatHistorySnapshotHook is a test-only callback fired after history
	// membership selection and before message, participant, and profile reads.
	chatHistorySnapshotHook func()

	// chatListInfoSnapshotHook is a test-only callback fired after the member-chat
	// selection read and before its bounded participant-count read. It lets tests
	// commit membership changes between reads and verify snapshot consistency.
	chatListInfoSnapshotHook func([]int64)

	// chatListInfoBeforeSnapshotHook is a test-only callback fired before the
	// member-chat snapshot opens. It lets tests commit membership changes between a
	// caller's earlier reads and the chat snapshot that follows.
	chatListInfoBeforeSnapshotHook func()

	// channelFullInfoSnapshotHook is a test-only callback fired after the
	// channel and viewer membership are selected and before full-info hydration.
	// It lets tests commit a removal or ban between those reads and verify that
	// the reply still uses one database snapshot.
	channelFullInfoSnapshotHook func()

	// channelParticipantsSnapshotHook is a test-only callback fired after the
	// channel and viewer membership are selected and before participant rows are
	// read. It lets tests commit a removal and concurrent add at that boundary.
	channelParticipantsSnapshotHook func()

	// channelPhotoRetryAfterCommitHook is a test-only pause after a channel photo
	// retry read commits with no existing post. It lets API tests hold sends
	// before their next permission check and assembly. Scoped to the Store so
	// parallel tests remain isolated.
	channelPhotoRetryAfterCommitHook func(context.Context, int64, int64, int64) error

	// channelAlbumRetryAfterCommitHook is a test-only pause after a channel
	// album retry read commits with no existing post. It lets API tests hold
	// concurrent retries before their preflight and grant checks.
	channelAlbumRetryAfterCommitHook func(context.Context, int64, int64, []int64) error

	// filteredChannelSearchSnapshotHook is a test-only callback fired after the
	// filtered channel search transaction starts and before its membership read.
	// It lets tests commit a ban in the gap after handler admission.
	filteredChannelSearchSnapshotHook func()

	// eraseHook is a test-only callback fired in SweepMediaErasure between the
	// scan that names a candidate and the transaction that erases it, carrying
	// the file id. That gap is where every race this pass has to survive lands —
	// a forward, a fresh send, a channel post — and it is not otherwise
	// reachable: a test that raced the sweep from a goroutine would be asserting
	// on whichever side the scheduler happened to run first. Scoped to the Store
	// for the reason deniedHook is.
	eraseHook func(fileID int64)

	// assemblyClaimHook is a test-only callback fired after an assembly's
	// allocation transaction commits with its session claim held and before the
	// completion transaction takes the files row lock. It controls the reverse
	// ordering where the eraser gets the row first without exposing that seam to
	// production callers.
	assemblyClaimHook func(fileID int64)

	// assemblyClaimScanHook is a test-only replacement for a claim attempt. It
	// can acquire the session lock and then return an error, modeling the
	// ambiguous case where the caller never receives a usable result.
	assemblyClaimScanHook func(fileID int64, try func() (bool, error)) (bool, error)

	// assemblyClaimUnlockHook is a test-only replacement for the claim unlock
	// operation. It controls a stalled cleanup without exposing a production
	// callback or a fake database connection.
	assemblyClaimUnlockHook func(context.Context, DBTX, int64) (bool, error)

	// assemblyClaimDiscardHook is a test-only callback fired immediately before
	// an assembly claim connection is hijacked and closed.
	assemblyClaimDiscardHook func()

	// profilePartsSnapshotHook is a test-only callback fired in the gallery lane
	// between the parts snapshot and the digest pass, the window a concurrent
	// part save lands in. Scoped to the Store for the reason deniedHook is: a
	// parallel test's uploads run on its own Store, so no other test's upload
	// consumes the hook or trips its trigger.
	profilePartsSnapshotHook func(ownerID, clientFileID int64)

	// profilePartsBeforeAssembleHook is a test-only callback fired in the gallery
	// lane between the completion's part reconciliation and its Put callback, the
	// window a part save replaces the already-digested set. Scoped to the
	// Store for the reason profilePartsSnapshotHook is.
	profilePartsBeforeAssembleHook func(ownerID, clientFileID int64)

	// userFromDBHook is a test-only pause after the database row has been read
	// and before its captured status overlay is applied. It makes the flush/read
	// race deterministic without involving scheduler timing.
	userFromDBHook func()

	// now reads the clock the client-visible rate-limit wait is measured
	// against. Production always holds time.Now; it is a field so a test can
	// pin the remainder of an open window to an exact sub-second value instead
	// of racing a real one, which on a loaded host closes before the assertion
	// runs. Scoped to the Store for the reason deniedHook is.
	now func() time.Time

	// statementTimeout, when non-zero, is applied as a session default on every
	// pooled connection at connect time. It lives on the Store only so Open can
	// read it after the options run; see WithStatementTimeout.
	statementTimeout time.Duration
	poolConfig       *PoolConfig
	queryTracer      pgx.QueryTracer

	// assemblySlots bounds the number of connections an in-flight assembled
	// upload may pin. Open sizes it from the pool's configured maximum after
	// reserving the non-assembly share of the pool for ordinary request paths.
	assemblySlots    chan struct{}
	assemblyLimit    int
	assemblyHeadroom int

	// profileAssemblySlots is the gallery lane's own assembly bound, carved out of
	// the pool's non-assembly share: min(assemblyLimit, headroom-1) in-flight
	// uploads, one per pinned connection. The gallery lane takes no shared
	// assembly slot at all, so a paused Put in this lane can never queue another
	// owner's media assembly: the messaging lane keeps all assemblyLimit slots and
	// the pool keeps one connection for ordinary traffic. A deployment whose pool
	// cannot yield that reserve gets capacity zero and ProfileUpload refuses.
	profileAssemblySlots chan struct{}

	// catalogSnapshot is replaced only after a complete repeatable-read load
	// validates every English pack. Readers never observe a partially loaded
	// catalog and never need a database round trip.
	catalogSnapshot atomic.Pointer[catalog.Snapshot]
}

// Sentinel errors returned by Store methods.
var (
	ErrCodeInvalid = errors.New("phone code invalid")
	ErrCodeExpired = errors.New("phone code expired")
	// ErrCodeExhausted is returned by VerifyCode when the per-code attempt cap
	// has been reached; the code can no longer be verified.
	ErrCodeExhausted = errors.New("phone code exhausted")
	// ErrResendTooSoon is returned by IssueCode when an active code was issued
	// within the resend cooldown window.
	ErrResendTooSoon = errors.New("phone code resend too soon")
	// ErrAuthKeyNotFound is returned when an auth-key operation matches no row.
	ErrAuthKeyNotFound = errors.New("auth key not found")
	// ErrAuthKeyUnauthorized is returned when the caller key is not currently
	// bound to the owner requesting an authorization reset.
	ErrAuthKeyUnauthorized = errors.New("auth key is not authorized for owner")
	// ErrChatFull is returned when a membership change would take a chat past
	// maxChatParticipants.
	ErrChatFull = errors.New("chat participants limit reached")
	// ErrNotMember is returned when a chat write is attempted by a user who is
	// not a participant of the chat, and by an absent chat id — the two are
	// deliberately indistinguishable.
	ErrNotMember = errors.New("not a chat member")
	// ErrChatCreatorDeleted is returned when a create announcement loses its
	// creator to account deletion after initial membership committed.
	ErrChatCreatorDeleted = errors.New("chat creator deleted before announcement")
	// ErrChatAdminRequired is returned when a basic-chat control is denied
	// by current default rights or requires channel administrator rights.
	ErrChatAdminRequired = errors.New("chat admin required")
	// ErrReactionInvalid is returned when a message reaction is outside the
	// standard set or the basic group's current allowed set.
	ErrReactionInvalid = errors.New("reaction invalid")
	// ErrChatLinkExists is returned when a public channel username conflicts
	// with hidden prehistory.
	ErrChatLinkExists          = errors.New("chat link exists")
	ErrPeerBlockedUser         = errors.New("peer blocked caller")
	ErrHistoryTTLPeerInvalid   = errors.New("history TTL peer invalid")
	ErrHistoryTTLPeriodInvalid = errors.New("history TTL period invalid")
	// ErrChannelCreatorRequired is returned when a current channel member is
	// not the creator attempting to delete the channel.
	ErrChannelCreatorRequired = errors.New("channel creator required")
	// ErrChannelTitleNotModified is returned when an authorized channel title
	// edit repeats the current value.
	ErrChannelTitleNotModified = errors.New("channel title not modified")
	// ErrChannelAboutNotModified is returned when an authorized channel about
	// edit repeats the current value.
	ErrChannelAboutNotModified = errors.New("channel about not modified")
	// ErrChatAdminTargetCreator is returned when an administrator change targets
	// the basic-chat creator.
	ErrChatAdminTargetCreator = errors.New("chat creator administrator status is immutable")
	// ErrChatTargetNotMember is returned when an administrator change targets a
	// user who is not currently in the chat.
	ErrChatTargetNotMember = errors.New("target is not a chat member")
	// ErrChatWriteForbidden is returned when a group or channel default
	// restriction denies a member's message or invitation.
	ErrChatWriteForbidden = errors.New("chat write forbidden by default restrictions")
	// ErrChannelFull is returned when a join would take a channel past
	// maxChannelParticipants.
	ErrChannelFull = errors.New("channel participants limit reached")
	// ErrTooManyChannels is returned when a join would take an account past
	// maxChannelsPerUser.
	ErrTooManyChannels = errors.New("channel limit per account reached")
	// ErrInviteInvalid is returned for every rejection that depends on an invite
	// secret or hash. They are one error on purpose — a distinguishable set makes
	// either invite space probeable, and the secret/hash is the whole admission
	// boundary.
	ErrInviteInvalid = errors.New("channel invite invalid")
	// ErrRandomIDDuplicate rejects replay of a channel random id whose stored
	// post cannot satisfy the current request's author, tombstone, service or
	// media-kind requirements.
	ErrRandomIDDuplicate = errors.New("random id belongs to another channel post")
	// ErrRandomIDExpired rejects a retry whose original message has expired.
	// Its contents are never returned to the caller.
	ErrRandomIDExpired = errors.New("random id belongs to an expired message")
	// ErrMediaInvalid rejects a channel media retry whose stored post carries no
	// media of the kind the request offers. It is separate from
	// ErrRandomIDDuplicate because the random id is the caller's own live post:
	// the request is the mismatch, and the answer is the same one a bad media
	// body gets rather than one that describes the id.
	ErrMediaInvalid = errors.New("channel media does not match the request")
)

// Option configures a Store at Open time.
type Option func(*Store)

// assemblyPoolShareDivisor keeps in-flight assemblies to at most one quarter
// of the configured pool, with the one-slot floor applied at small pool sizes.
const assemblyPoolShareDivisor = 4

// WithStatementTimeout sets the Postgres statement_timeout every connection in
// the pool runs under: a single SQL statement that runs longer is cancelled by
// the server, and its transaction rolls back, while the session itself
// survives. It is the second half of the bound on how long one RPC can hold a
// transaction open — the per-request deadline in internal/mtproto bounds the
// handler from the client side; this bounds each statement from the database
// side, catching a wedged statement even where no request context flows.
//
// It is a ceiling on one statement, not on an RPC, and it deliberately applies
// to everything that shares the pool, sweeps included — which is why the
// default sits far above any measured legitimate statement, including the
// media-erasure report's worst measured batch (2.2s at ~300k media messages).
// Zero disables it.
func WithStatementTimeout(d time.Duration) Option {
	return func(s *Store) {
		if d > 0 {
			s.statementTimeout = d
		}
	}
}

// WithSQLiteHighFrequencyFlushInterval sets how often SQLite presence and
// typing or message-send rate-limit state is written to the database. It
// defaults to one second and has no effect in Postgres mode.
func WithSQLiteHighFrequencyFlushInterval(d time.Duration) Option {
	return func(s *Store) {
		if d > 0 {
			s.sqliteHighFrequencyFlushInterval = d
		}
	}
}

// WithSessionIP enables storage and exposure of client addresses on
// authorization rows. The default is disabled.
func WithSessionIP(enabled bool) Option {
	return func(s *Store) {
		s.sessionIP = enabled
	}
}

// WithSessionDeviceLabels enables storage and exposure of device and app labels
// on authorization rows. It defaults on to preserve current device management.
func WithSessionDeviceLabels(enabled bool) Option {
	return func(s *Store) {
		s.sessionDeviceLabels = enabled
	}
}

// WithBlobStore wires the blob backend the Store uses for in-flight upload
// part bytes.
func WithBlobStore(blobs blob.Store) Option {
	return func(s *Store) {
		s.blobs = blobs
	}
}

// WithoutBlobStore opens a Store for database-only operations that never touch
// upload or media blobs. It is deliberately opt-in; the server path still
// refuses to start without a configured blob backend.
func WithoutBlobStore() Option {
	return func(s *Store) {
		s.withoutBlobStore = true
	}
}

// WithLogger routes the store's diagnostics to log instead of slog.Default().
// It is per-Store rather than a package-level setting so that two Stores in one
// process — every parallel test in this package — cannot write into each
// other's handler.
func WithLogger(log *slog.Logger) Option {
	return func(s *Store) {
		if log != nil {
			s.log = log
		}
	}
}

// WithAuthKeyUnbindLogging enables structured diagnostics for auth-key
// unbinds. Auth-key bytes and credentials are never included.
func WithAuthKeyUnbindLogging(enabled bool) Option {
	return func(s *Store) {
		s.logAuthKeyUnbinds = enabled
	}
}

func (s *Store) logAuthKeyUnbind(operation, reason, outcome string, authKeyID, userID int64) {
	if !s.logAuthKeyUnbinds {
		return
	}
	attrs := []any{
		"operation", operation,
		"reason", reason,
		"outcome", outcome,
		"auth_key_id", authKeyID,
	}
	if userID != 0 {
		attrs = append(attrs, "user_id", userID)
	}
	s.log.Info("auth key unbind", attrs...)
}

func (s *Store) queriesForDBTX(dbtx DBTX) Querier {
	var q Querier
	if s.queryForDBTX == nil {
		q = db.New(dbtx)
	} else {
		q = s.queryForDBTX(dbtx)
	}
	return q
}

func (s *Store) queriesForTx(tx Tx) Querier {
	return s.queriesForDBTX(tx)
}

func (s *Store) rawDB() DBTX {
	return s.pool
}

func (s *Store) isSQLite() bool {
	_, ok := s.pool.(*sqlitePool)
	return ok
}

func (s *Store) begin(ctx context.Context) (NotifyingTx, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return s.wrapTransaction(tx), nil
}

func (s *Store) beginTx(ctx context.Context, opts pgx.TxOptions) (NotifyingTx, error) {
	tx, err := s.pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return s.wrapTransaction(tx), nil
}

func (s *Store) acquire(ctx context.Context) (PoolConn, error) {
	return s.pool.Acquire(ctx)
}

func (s *Store) lockFileIDReservation(ctx context.Context) (func(), error) {
	if !s.lockerForUse().SessionLocksBeforeWrite() {
		return func() {}, nil
	}
	if ctx == nil {
		return nil, errors.New("store: file id reservation context is nil")
	}
	s.fileIDReservationOnce.Do(func() {
		s.fileIDReservationGate = make(chan struct{}, 1)
	})
	select {
	case s.fileIDReservationGate <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-s.fileIDReservationGate }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Open connects to Postgres and verifies the schema is migrated. encKey is the
// 32-byte master key used to encrypt auth keys at rest. The schema is owned by
// the Atlas migrations; Open does not apply them, but fails fast if the target
// database has not been migrated.
func Open(ctx context.Context, dsn string, encKey []byte, opts ...Option) (*Store, error) {
	cipher, err := keycrypt.New(encKey)
	if err != nil {
		return nil, err
	}
	s := &Store{
		cipher:                           cipher,
		maxChannelParticipants:           defaultMaxChannelParticipants,
		maxChannelsPerUser:               defaultMaxChannelsPerUser,
		maxContactsPerUser:               MaxContactsPerUser,
		newChannelID:                     randomChannelID,
		newPollID:                        randomPollID,
		log:                              slog.Default(),
		sessionDeviceLabels:              true,
		now:                              time.Now,
		sqliteHighFrequencyFlushInterval: DefaultSQLiteHighFrequencyFlushInterval,
	}
	for _, opt := range opts {
		opt(s)
	}
	if path, ok := strings.CutPrefix(dsn, "sqlite:"); ok {
		s.sqliteFile = path
		return openSQLiteStore(ctx, path, encKey, s)
	}
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if s.poolConfig != nil {
		cfg := s.poolConfig
		if cfg.MaxConns < 2 || cfg.MinConns < 0 || cfg.MinConns > cfg.MaxConns || cfg.MaxConnIdleTime <= 0 {
			return nil, errors.New("store: invalid pool limits")
		}
		poolCfg.MaxConns = cfg.MaxConns
		poolCfg.MinConns = cfg.MinConns
		poolCfg.MaxConnIdleTime = cfg.MaxConnIdleTime
	}
	if poolCfg.MaxConns < 2 {
		return nil, fmt.Errorf("store: pool max connections %d must leave one connection for non-assembly work", poolCfg.MaxConns)
	}
	assemblyLimit := max(1, int(poolCfg.MaxConns)/assemblyPoolShareDivisor)
	s.assemblyLimit = assemblyLimit
	s.assemblyHeadroom = int(poolCfg.MaxConns) - assemblyLimit
	s.assemblySlots = make(chan struct{}, assemblyLimit)
	// The lane's reserve: at most the assembly budget's size, drawn from the
	// headroom, and one connection short of it so ordinary traffic always has a
	// connection. Capacity zero is the signal to refuse, not to share.
	s.profileAssemblySlots = make(chan struct{}, min(assemblyLimit, max(0, s.assemblyHeadroom-1)))
	// Session default rather than SET per statement: one line at connect, and
	// every query on the connection carries the ceiling with no per-call cost.
	if s.statementTimeout > 0 {
		poolCfg.ConnConfig.RuntimeParams["statement_timeout"] = strconv.FormatInt(s.statementTimeout.Milliseconds(), 10)
	}
	if s.queryTracer != nil {
		poolCfg.ConnConfig.Tracer = s.queryTracer
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	postgres := postgresPool{pool: pool}
	s.pool = postgres
	s.locker = postgresLocker{}
	s.notifier = postgresNotifier{db: postgres}
	s.queryForDBTX = func(dbtx DBTX) Querier { return db.New(dbtx) }
	s.q = s.queriesForDBTX(postgres)
	// Required rather than defaulted: the part bytes live in the blob backend,
	// so a Store without one cannot serve an upload at all, and there is no
	// directory this package could pick on a caller's behalf that would be
	// right. Left to default it, the miss surfaces as a nil dereference on the
	// first saveFilePart a running server takes.
	if s.blobs == nil && !s.withoutBlobStore {
		pool.Close()
		return nil, errors.New("store: no blob backend configured; pass WithBlobStore")
	}
	// The schema check runs on its own throwaway connection rather than the
	// pool, so it never sits under the session defaults the pool carries — a
	// short WithStatementTimeout is a ceiling on request work, and startup must
	// not fail on a loaded host merely because its own setup query outlived it.
	// The connection derives from the already-parsed pool config rather than
	// re-parsing the raw DSN: pgx.Connect would read pool_* parameters as
	// runtime params and Postgres would reject them in a startup packet, so a
	// DSN tuning the pool through its URL — valid for pgxpool — must be seen by
	// exactly one parser. The statement ceiling is stripped from the copy so
	// the setup query stays outside it.
	setupCfg := *poolCfg.ConnConfig
	if s.statementTimeout > 0 {
		setupCfg.RuntimeParams = maps.Clone(poolCfg.ConnConfig.RuntimeParams)
		delete(setupCfg.RuntimeParams, "statement_timeout")
	}
	setupConn, err := pgx.ConnectConfig(ctx, &setupCfg)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("schema check connect: %w", err)
	}
	err = s.checkSchema(ctx, setupConn)
	if cerr := setupConn.Close(ctx); cerr != nil && err == nil {
		err = fmt.Errorf("schema check close: %w", cerr)
	}
	if err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

// SessionIPEnabled reports whether the Store stores and exposes session IPs.
func (s *Store) SessionIPEnabled() bool { return s.sessionIP }

// SessionDeviceLabelsEnabled reports whether the Store stores and exposes
// device and app labels for sessions.
func (s *Store) SessionDeviceLabelsEnabled() bool { return s.sessionDeviceLabels }

// AssemblyConcurrencyLimit returns the startup-derived cap on in-flight
// assembled uploads. It is surfaced for the command's startup diagnostic.
func (s *Store) AssemblyConcurrencyLimit() int { return s.assemblyLimit }

// AssemblyPoolHeadroom returns the number of pool connections left for ordinary
// request paths while every assembly slot is occupied.
func (s *Store) AssemblyPoolHeadroom() int { return s.assemblyHeadroom }

// queryRower is the one method of pgxpool.Pool and pgx.Conn checkSchema needs.
type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// schemaCheckQuery reads every sentinel checkSchema requires in one round
// trip. Column checks read pg_attribute, not information_schema.columns: the
// view's expansion makes the planner allocate about 17 MiB for this query, which
// OOM-kills a backend inside the Lima demo's 49 MiB postgres container at the
// first server start after a migration.
const schemaCheckQuery = `
		SELECT to_regclass('public.chat_participants') IS NOT NULL,
		       EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.messages')
		                AND attname = 'fanout_id' AND attnum > 0 AND NOT attisdropped),
		       to_regclass('public.message_events') IS NOT NULL,
		       EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.users')
		                AND attname = 'is_online' AND attnum > 0 AND NOT attisdropped),
		       to_regclass('public.encrypted_events') IS NOT NULL,
		       EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.messages')
		                AND attname = 'fwd_from_id' AND attnum > 0 AND NOT attisdropped),
		       to_regclass('public.message_reactions') IS NOT NULL,
		       EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.chats')
		                AND attname = 'pinned_message_id' AND attnum > 0 AND NOT attisdropped),
		       EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.channels')
		                AND attname = 'pinned_message_id' AND attnum > 0 AND NOT attisdropped),
		       EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.users')
		                AND attname = 'name_tsv' AND attnum > 0 AND NOT attisdropped),
		       to_regclass('public.rate_limits') IS NOT NULL,
		       to_regclass('public.user_notify_settings') IS NOT NULL,
		       to_regclass('public.send_code_ip_calls') IS NOT NULL,
		       to_regclass('public.sign_in_fail_calls') IS NOT NULL,
		       EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.users')
		                AND attname = 'login_mode' AND attnum > 0 AND NOT attisdropped),
		       EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.users')
		                AND attname = 'authorization_ttl_days' AND attnum > 0 AND NOT attisdropped),
		       to_regclass('public.admin_sessions') IS NOT NULL,
		       EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.upload_parts')
		                AND attname = 'size' AND attnum > 0 AND NOT attisdropped),
		       EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.upload_parts')
		                AND attname = 'blob_key' AND attnum > 0 AND NOT attisdropped),
		       EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.upload_parts')
		                AND attname = 'payload' AND attnum > 0 AND NOT attisdropped),
		       EXISTS(SELECT 1 FROM pg_catalog.pg_index
		              WHERE indexrelid = to_regclass('public.messages_file_idx')
		                AND indisvalid),
		       EXISTS(SELECT 1 FROM pg_catalog.pg_index
		              WHERE indexrelid = to_regclass('public.upload_parts_blob_key_idx')
		                AND indisvalid),
		       to_regclass('public.blocked_users') IS NOT NULL,
		       to_regclass('public.registration_invites') IS NOT NULL,
		       EXISTS(SELECT 1 FROM pg_catalog.pg_index
		              WHERE indexrelid = to_regclass('public.registration_invites_live_handle_idx')
		                AND indisvalid),
	       to_regclass('public.server_administration') IS NOT NULL,
	       EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.files')
		                AND attname = 'subtype_rights' AND attnum > 0 AND NOT attisdropped),
	       EXISTS(SELECT 1 FROM pg_catalog.pg_constraint
	              WHERE conrelid = to_regclass('public.files')
	                AND conname = 'files_subtype_rights_valid'
	                AND convalidated),
	       (EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.files')
		                AND attname = 'media_kind' AND attnum > 0 AND NOT attisdropped)
	        AND EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.files')
		                AND attname = 'width' AND attnum > 0 AND NOT attisdropped)
	        AND EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.files')
		                AND attname = 'height' AND attnum > 0 AND NOT attisdropped)),
	       EXISTS(SELECT 1 FROM pg_catalog.pg_constraint
	              WHERE conrelid = to_regclass('public.files')
	                AND conname = 'files_media_metadata_valid'
	                AND convalidated),
	       to_regclass('public.language_catalog_packs') IS NOT NULL,
	       to_regclass('public.channel_read_state') IS NOT NULL,
	       to_regclass('public.fleet_process_snapshots') IS NOT NULL,
	       to_regclass('public.fleet_live_accounts') IS NOT NULL,
	       to_regclass('public.srp_challenges') IS NOT NULL,
	       EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.auth_keys')
		                AND attname = 'ever_bound_at' AND attnum > 0 AND NOT attisdropped),
	       EXISTS(SELECT 1 FROM pg_catalog.pg_constraint
	              WHERE conrelid = to_regclass('public.auth_keys')
	                AND conname = 'auth_keys_user_requires_ever_bound'
	                AND contype = 'c'
	                AND convalidated),
	       (EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.chats')
		                AND attname = 'current_photo_file_id' AND attnum > 0 AND NOT attisdropped)
	        AND EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
		              WHERE attrelid = to_regclass('public.chats')
		                AND attname = 'current_photo_uploader_id' AND attnum > 0 AND NOT attisdropped)),
	       EXISTS(SELECT 1 FROM pg_catalog.pg_constraint
	              WHERE conrelid = to_regclass('public.chats')
	                AND conname = 'chats_current_photo_fields_paired'
	                AND convalidated),
	       EXISTS(SELECT 1 FROM pg_catalog.pg_constraint
	              WHERE conrelid = to_regclass('public.chats')
	                AND conname = 'chats_current_photo_file_owned_by_uploader'
	                AND convalidated),
	       EXISTS(SELECT 1 FROM pg_catalog.pg_index
	              WHERE indexrelid = to_regclass('public.chats_current_photo_file_id_idx')
	                AND indisvalid),
	       EXISTS(SELECT 1 FROM pg_catalog.pg_index
	              WHERE indexrelid = to_regclass('public.profile_upload_receipt_file_id_idx')
	                AND indisvalid),
	       to_regclass('public.owner_dialog_counts') IS NOT NULL,
	       EXISTS(SELECT 1 FROM pg_catalog.pg_index
	              WHERE indexrelid = to_regclass('public.dialogs_owner_page_idx')
	                AND indisvalid),
	       EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
	              WHERE attrelid = to_regclass('public.users')
	                AND attname = 'last_activity_at' AND attnum > 0
	                AND NOT attisdropped AND attnotnull),
	       EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
	              WHERE attrelid = to_regclass('public.users')
	                AND attname = 'deleted_at' AND attnum > 0
	                AND NOT attisdropped),
	       EXISTS(SELECT 1 FROM pg_catalog.pg_constraint
	              WHERE conrelid = to_regclass('public.usernames')
	                AND conname = 'usernames_owner_type_check'
	                AND pg_get_constraintdef(oid) LIKE '%user_hold%'
	                AND convalidated),
	       EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
	              WHERE attrelid = to_regclass('public.files')
	                AND attname = 'document_attributes' AND attnum > 0
	                AND NOT attisdropped),
	       (to_regclass('public.channel_post_date_skews') IS NOT NULL
	        AND (SELECT count(*) = 2 FROM pg_catalog.pg_attribute
	              WHERE attrelid IN (to_regclass('public.messages'), to_regclass('public.channel_messages'))
	                AND attname = 'media_kinds' AND attnum > 0 AND NOT attisdropped)),
	       (SELECT count(*) = 30 FROM pg_catalog.pg_index
	              WHERE indisvalid AND indexrelid = ANY (ARRAY[
	                  to_regclass('public.messages_private_document_idx'),
	                  to_regclass('public.messages_group_document_idx'),
	                  to_regclass('public.channel_messages_document_idx'),
	                  to_regclass('public.channel_messages_document_local_idx'),
	                  to_regclass('public.messages_private_photo_idx'),
	                  to_regclass('public.messages_group_photo_idx'),
	                  to_regclass('public.channel_messages_photo_idx'),
	                  to_regclass('public.channel_messages_photo_local_idx'),
	                  to_regclass('public.messages_private_video_idx'),
	                  to_regclass('public.messages_group_video_idx'),
	                  to_regclass('public.channel_messages_video_idx'),
	                  to_regclass('public.channel_messages_video_local_idx'),
	                  to_regclass('public.messages_private_gif_idx'),
	                  to_regclass('public.messages_group_gif_idx'),
	                  to_regclass('public.channel_messages_gif_idx'),
	                  to_regclass('public.channel_messages_gif_local_idx'),
	                  to_regclass('public.messages_private_voice_idx'),
	                  to_regclass('public.messages_group_voice_idx'),
	                  to_regclass('public.channel_messages_voice_idx'),
	                  to_regclass('public.channel_messages_voice_local_idx'),
	                  to_regclass('public.messages_private_music_idx'),
	                  to_regclass('public.messages_group_music_idx'),
	                  to_regclass('public.channel_messages_music_idx'),
	                  to_regclass('public.channel_messages_music_local_idx'),
	                  to_regclass('public.messages_private_link_idx'),
	                  to_regclass('public.messages_group_link_idx'),
	                  to_regclass('public.channel_messages_link_idx'),
	                  to_regclass('public.channel_messages_link_local_idx'),
	                  to_regclass('public.messages_media_text_idx'),
	                  to_regclass('public.channel_messages_media_text_idx')
	              ]::regclass[])),
	       (to_regclass('public.account_erasures') IS NOT NULL
	        AND to_regclass('public.account_erasure_state') IS NOT NULL)`

// checkSchema fails fast when the database has not been migrated to the current
// version, turning a confusing runtime "column does not exist" into a clear
// startup error.
//
// ponytail: presence-check of required migration artifacts, not a version
// table — pgtest applies raw SQL and has no Atlas revisions table to read.
// Update these sentinels when a migration adds required schema.
//
// Indexes count as schema here. A database that stops short of one, or carries
// one left invalid by a failed concurrent build, still opens clean on every
// column check and then plans a different query — the media reference predicate
// silently degrades to a per-row Seq Scan of messages — so either state is
// exactly the un-migrated state this is here to refuse.
// getDialogs also requires the dialog-count table and a valid page index.
func (s *Store) checkSchema(ctx context.Context, q queryRower) error {
	var hasParticipants, hasFanoutID, hasEvents, hasUserStatus, hasEncryptedEvents, hasFwdFromID, hasReactions, hasPinnedChat, hasPinnedChannel, hasNameTsv, hasRateLimits, hasNotifySettings, hasSendCodeIP, hasSignInFail, hasLoginMode, hasAuthorizationTTL, hasAdminSessions, hasPartSize, hasPartBlobKey, hasPartPayload, hasMessageFileIdx, hasPartBlobKeyIdx, hasBlockedUsers, hasRegistrationInvites, hasRegistrationInviteLiveIdx, hasServerAdministration, hasFileSubtypeRights, hasValidatedFileSubtypeRights, hasFileMediaMetadata, hasValidatedFileMediaMetadata, hasLanguageCatalog, hasChannelReadState, hasFleetSnapshots, hasFleetLiveAccounts, hasSRPChallenges, hasAuthKeysEverBound, hasValidatedAuthKeysEverBound, hasChatPhotoColumns, hasChatPhotoPair, hasChatPhotoOwnership, hasChatPhotoIndex, hasChatPhotoReceiptIndex, hasOwnerDialogCounts, hasDialogsOwnerPageIdx, hasUserLastActivity, hasUserDeletedAt, hasUserHandleHold, hasFileDocumentAttributes, hasMediaKinds, hasMediaKindIndexes, hasAccountErasureJournal bool
	err := q.QueryRow(ctx, schemaCheckQuery).Scan(&hasParticipants, &hasFanoutID, &hasEvents, &hasUserStatus, &hasEncryptedEvents, &hasFwdFromID, &hasReactions, &hasPinnedChat, &hasPinnedChannel, &hasNameTsv, &hasRateLimits, &hasNotifySettings, &hasSendCodeIP, &hasSignInFail, &hasLoginMode, &hasAuthorizationTTL, &hasAdminSessions, &hasPartSize, &hasPartBlobKey, &hasPartPayload, &hasMessageFileIdx, &hasPartBlobKeyIdx, &hasBlockedUsers, &hasRegistrationInvites, &hasRegistrationInviteLiveIdx, &hasServerAdministration, &hasFileSubtypeRights, &hasValidatedFileSubtypeRights, &hasFileMediaMetadata, &hasValidatedFileMediaMetadata, &hasLanguageCatalog, &hasChannelReadState, &hasFleetSnapshots, &hasFleetLiveAccounts, &hasSRPChallenges, &hasAuthKeysEverBound, &hasValidatedAuthKeysEverBound, &hasChatPhotoColumns, &hasChatPhotoPair, &hasChatPhotoOwnership, &hasChatPhotoIndex, &hasChatPhotoReceiptIndex, &hasOwnerDialogCounts, &hasDialogsOwnerPageIdx, &hasUserLastActivity, &hasUserDeletedAt, &hasUserHandleHold, &hasFileDocumentAttributes, &hasMediaKinds, &hasMediaKindIndexes, &hasAccountErasureJournal)
	if err != nil {
		return fmt.Errorf("schema check: %w", err)
	}
	if !hasPartSize {
		return errors.New("database schema is not migrated: required column upload_parts.size is missing; run: atlas migrate apply --env local")
	}
	if hasPartPayload {
		return errors.New("database schema is not migrated: obsolete column upload_parts.payload is present; run: atlas migrate apply --env local")
	}
	if !hasParticipants || !hasFanoutID || !hasEvents || !hasUserStatus || !hasEncryptedEvents || !hasFwdFromID || !hasReactions || !hasPinnedChat || !hasPinnedChannel || !hasNameTsv || !hasRateLimits || !hasNotifySettings || !hasSendCodeIP || !hasSignInFail || !hasLoginMode || !hasAuthorizationTTL || !hasAdminSessions || !hasPartBlobKey || !hasMessageFileIdx || !hasPartBlobKeyIdx || !hasBlockedUsers || !hasRegistrationInvites || !hasRegistrationInviteLiveIdx || !hasServerAdministration || !hasFileSubtypeRights || !hasValidatedFileSubtypeRights || !hasFileMediaMetadata || !hasValidatedFileMediaMetadata || !hasLanguageCatalog || !hasChannelReadState || !hasFleetSnapshots || !hasFleetLiveAccounts || !hasSRPChallenges || !hasAuthKeysEverBound || !hasValidatedAuthKeysEverBound || !hasChatPhotoColumns || !hasChatPhotoPair || !hasChatPhotoOwnership || !hasChatPhotoIndex || !hasChatPhotoReceiptIndex || !hasOwnerDialogCounts || !hasDialogsOwnerPageIdx || !hasUserLastActivity || !hasUserDeletedAt || !hasUserHandleHold || !hasFileDocumentAttributes || !hasMediaKinds || !hasMediaKindIndexes || !hasAccountErasureJournal {
		return errors.New("database schema is not migrated; run: atlas migrate apply --env local")
	}
	return nil
}

// Close releases the connection pool.
func (s *Store) Close() error {
	var stateErr error
	if s.highFrequencyState != nil {
		stateErr = s.highFrequencyState.close()
	}
	s.pool.Close()
	if closer, ok := s.pool.(interface{ closeError() error }); ok {
		return errors.Join(stateErr, closer.closeError())
	}
	return stateErr
}
