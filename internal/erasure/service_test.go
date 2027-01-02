package erasure_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/erasure"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

func init() {
	pgtest.RegisterSQLiteTemplateBuilder(func(path string, key []byte) error {
		database, err := sqlite.Open(path, key, sqlite.Options{})
		if err != nil {
			return err
		}
		return database.Close()
	})
}

func TestMain(m *testing.M) {
	code := m.Run()
	if err := pgtest.Cleanup(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

// server is one run of teagramd as far as erasure is concerned: a store and the
// service over a journal directory.
type server struct {
	t       *testing.T
	st      *store.Store
	service *erasure.Service
	stop    func()
}

func openStore(t *testing.T, dsn string) *store.Store {
	t.Helper()
	st, err := store.Open(t.Context(), dsn, pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	return st
}

// recoverGate runs the startup gate and returns its error.
func recoverGate(t *testing.T, dsn, dir string) error {
	t.Helper()
	st := openStore(t, dsn)
	defer closeStore(t, st)
	journal, err := erasure.OpenJournal(dir)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	writer := lockJournal(t, journal)
	defer releaseJournal(t, writer)
	return erasure.NewService(st, writer, slog.New(slog.DiscardHandler)).Recover(t.Context())
}

func lockJournal(t *testing.T, journal *erasure.Journal) *erasure.WriterLock {
	t.Helper()
	writer, err := journal.Lock()
	if err != nil {
		t.Fatalf("lock journal: %v", err)
	}
	return writer
}

func releaseJournal(t *testing.T, writer *erasure.WriterLock) {
	t.Helper()
	if err := writer.Release(); err != nil {
		t.Errorf("release journal: %v", err)
	}
}

func closeStore(t *testing.T, st *store.Store) {
	t.Helper()
	if err := st.Close(); err != nil {
		t.Errorf("close store: %v", err)
	}
}

func start(t *testing.T, dsn, dir string, opts ...erasure.Option) *server {
	t.Helper()
	return startLogging(t, slog.New(slog.DiscardHandler), dsn, dir, opts...)
}

func startLogging(t *testing.T, log *slog.Logger, dsn, dir string, opts ...erasure.Option) *server {
	t.Helper()
	st := openStore(t, dsn)
	journal, err := erasure.OpenJournal(dir)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	writer := lockJournal(t, journal)
	service := erasure.NewService(st, writer, log, opts...)
	if err := service.Recover(t.Context()); err != nil {
		releaseJournal(t, writer)
		closeStore(t, st)
		t.Fatalf("recover: %v", err)
	}
	s := &server{t: t, st: st, service: service}
	stopService, err := service.Start()
	if err != nil {
		releaseJournal(t, writer)
		closeStore(t, st)
		t.Fatalf("start: %v", err)
	}
	stopped := false
	s.stop = func() {
		if stopped {
			return
		}
		stopped = true
		stopService()
		releaseJournal(t, writer)
		closeStore(t, st)
	}
	t.Cleanup(s.stop)
	return s
}

func (s *server) user(phone string) store.User {
	s.t.Helper()
	u, err := s.st.CreateUser(s.t.Context(), phone)
	if err != nil {
		s.t.Fatalf("create user %s: %v", phone, err)
	}
	return u
}

func (s *server) account(id int64) store.User {
	s.t.Helper()
	u, ok, err := s.st.UserByID(s.t.Context(), id)
	if err != nil || !ok {
		s.t.Fatalf("user %d: found=%v err=%v", id, ok, err)
	}
	return u
}

func (s *server) erase(userID int64, at time.Time) {
	s.t.Helper()
	if err := s.service.EraseAccount(s.t.Context(), userID, at); err != nil {
		s.t.Fatalf("erase %d: %v", userID, err)
	}
}

func (s *server) outbox() []store.AccountErasureRow {
	s.t.Helper()
	records, err := s.st.AccountErasures(s.t.Context())
	if err != nil {
		s.t.Fatal(err)
	}
	return records
}

func (s *server) lastRestore() time.Time {
	s.t.Helper()
	_, at, err := s.st.AccountErasureState(s.t.Context())
	if err != nil {
		s.t.Fatal(err)
	}
	return at
}

// newDeployment returns a database that already has its administrator, so
// later accounts can be erased, and an unused journal directory.
func newDeployment(t *testing.T) (dsn, dir string) {
	t.Helper()
	dsn = pgtest.DSN(t)
	st := openStore(t, dsn)
	defer closeStore(t, st)
	if _, err := st.CreateUser(t.Context(), "+15551820000"); err != nil {
		t.Fatalf("create administrator: %v", err)
	}
	return dsn, filepath.Join(t.TempDir(), "journal")
}

// cloneDatabase copies a database no store has open, as a dump taken now would.
func cloneDatabase(t *testing.T, dsn string) string {
	t.Helper()
	if path, ok := strings.CutPrefix(dsn, "sqlite:"); ok {
		clone := filepath.Join(t.TempDir(), "clone.db")
		for _, suffix := range []string{"", "-wal"} {
			data, err := os.ReadFile(path + suffix)
			if errors.Is(err, fs.ErrNotExist) && suffix != "" {
				continue
			}
			if err != nil {
				t.Fatalf("read database: %v", err)
			}
			writeFile(t, clone+suffix, string(data))
		}
		return "sqlite:" + clone
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := "t_restore_" + pgtest.RandomHex()
	conn, err := pgx.Connect(t.Context(), pgtest.AdminDSN())
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	defer func() {
		if err := conn.Close(context.Background()); err != nil {
			t.Errorf("close admin connection: %v", err)
		}
	}()
	// A closed pool's backends can take a moment to leave.
	statement := "CREATE DATABASE " + pgx.Identifier{name}.Sanitize() +
		" TEMPLATE " + pgx.Identifier{cfg.Database}.Sanitize()
	for attempt := 0; ; attempt++ {
		if _, err = conn.Exec(t.Context(), statement); err == nil {
			break
		}
		if attempt == 100 {
			t.Fatalf("clone database: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	pgtest.RegisterDatabaseCleanup(t, name)
	return pgtest.DSNFrom(name)
}

func journalPath(dir string) string { return filepath.Join(dir, erasure.JournalFile) }

// breakJournal makes appends fail until the returned function puts the journal
// back. A missing file fails for root too, unlike a permission change.
func breakJournal(t *testing.T, dir string) (repair func()) {
	t.Helper()
	moved := journalPath(dir) + ".moved"
	if err := os.Rename(journalPath(dir), moved); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Rename(moved, journalPath(dir)); err != nil {
			t.Fatal(err)
		}
	}
}

func journalRecords(t *testing.T, dir string) map[int64]store.AccountErasure {
	t.Helper()
	journal, err := erasure.OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	return loadRecords(t, journal)
}

// erasedAt is recent, so the username hold counted from it is still running.
var erasedAt = time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Microsecond)

func TestRecoverOnFirstStartCreatesTheJournal(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	for range 2 {
		s := start(t, dsn, dir)
		if records := journalRecords(t, dir); len(records) != 0 {
			t.Fatalf("records = %+v", records)
		}
		if at := s.lastRestore(); !at.IsZero() {
			t.Fatalf("restore recorded at %v on a database that was never restored", at)
		}
		s.stop()
	}
}

func TestEraseAccountJournalsBeforeSuccess(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	s := start(t, dsn, dir)
	b := s.user("+15551820001")

	s.erase(b.ID, erasedAt)
	// A repeat, with another time, is the same erasure.
	s.erase(b.ID, erasedAt.Add(time.Hour))

	if !s.account(b.ID).IsDeleted() {
		t.Fatal("account not erased")
	}
	records := s.outbox()
	if len(records) != 1 || !records[0].Flushed || records[0].UserID != b.ID || !records[0].DeletedAt.Equal(erasedAt) {
		t.Fatalf("outbox = %+v", records)
	}
	journal := journalRecords(t, dir)
	if len(journal) != 1 || journal[records[0].Seq].UserID != b.ID || !journal[records[0].Seq].DeletedAt.Equal(erasedAt) {
		t.Fatalf("journal = %+v", journal)
	}
}

func TestRecoverRefusesAStartedService(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	s := start(t, dsn, dir)
	if err := s.service.Recover(t.Context()); err == nil || !strings.Contains(err.Error(), "already started") {
		t.Fatalf("recover on a started service = %v", err)
	}
	// The refusal leaves the running service with its writer lock and flusher.
	journal, err := erasure.OpenJournal(dir)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	if _, err := journal.Lock(); !errors.Is(err, erasure.ErrJournalInUse) {
		t.Fatalf("lock beside a running service = %v, want ErrJournalInUse", err)
	}
	s.erase(s.user("+15551820001").ID, erasedAt)
}

func TestEraseAccountRefusalWritesNoRecord(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	s := start(t, dsn, dir)
	bot, _, err := s.st.CreateBot(t.Context(), "journal_bot", "Bot")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.service.EraseAccount(t.Context(), bot.ID, erasedAt); !errors.Is(err, store.ErrBotAccount) {
		t.Errorf("erase bot = %v", err)
	}
	if err := s.service.EraseAccount(t.Context(), 999999, erasedAt); !errors.Is(err, store.ErrUserNotFound) {
		t.Errorf("erase unknown = %v", err)
	}
	if records := s.outbox(); len(records) != 0 {
		t.Fatalf("outbox = %+v", records)
	}
}

func TestBreakerRefusesErasuresUntilAnAppendSucceeds(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	s := start(t, dsn, dir, erasure.WithBeatInterval(time.Hour))
	b, c := s.user("+15551820001"), s.user("+15551820002")

	repair := breakJournal(t, dir)
	if err := s.service.EraseAccount(t.Context(), b.ID, erasedAt); !errors.Is(err, erasure.ErrJournalUnavailable) {
		t.Fatalf("erase with an unwritable journal = %v", err)
	}
	if err := s.service.EraseAccount(t.Context(), c.ID, erasedAt); !errors.Is(err, erasure.ErrJournalUnavailable) {
		t.Fatalf("erase with the breaker open = %v", err)
	}
	if s.account(c.ID).IsDeleted() {
		t.Fatal("the open breaker let an erasure commit")
	}

	repair()
	s.erase(c.ID, erasedAt)
	records := s.outbox()
	if len(records) != 2 || !records[0].Flushed || !records[1].Flushed {
		t.Fatalf("outbox = %+v", records)
	}
	journal := journalRecords(t, dir)
	if len(journal) != 2 || journal[records[0].Seq].UserID != b.ID || journal[records[1].Seq].UserID != c.ID {
		t.Fatalf("journal = %+v", journal)
	}
}

func TestPendingRecordIsFlushedWithoutAnotherErasure(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	s := start(t, dsn, dir, erasure.WithBeatInterval(20*time.Millisecond))
	b := s.user("+15551820001")

	repair := breakJournal(t, dir)
	if err := s.service.EraseAccount(t.Context(), b.ID, erasedAt); err == nil {
		t.Fatal("erase with an unwritable journal succeeded")
	}
	repair()

	deadline := time.Now().Add(10 * time.Second)
	for records := s.outbox(); !records[0].Flushed; records = s.outbox() {
		if time.Now().After(deadline) {
			t.Fatal("pending record was never flushed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if journal := journalRecords(t, dir); len(journal) != 1 {
		t.Fatalf("journal = %+v", journal)
	}
}

func expectFailure(t *testing.T, s *server) {
	t.Helper()
	select {
	case err := <-s.service.Failed():
		if !errors.Is(err, erasure.ErrDiverged) {
			t.Fatalf("failure = %v, want ErrDiverged", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the service did not report the diverged database")
	}
}

func TestTripwireOnDivergedSequence(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	s := start(t, dsn, dir, erasure.WithBeatInterval(time.Hour))
	b, c, d := s.user("+15551820001"), s.user("+15551820002"), s.user("+15551820003")
	s.erase(b.ID, erasedAt)

	// The journal already holds the next sequence for another account, as it
	// would after the database was rolled back under the running server.
	next := s.outbox()[0].Seq + 1
	journal, err := erasure.OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	appendRecords(t, journal, store.AccountErasure{Seq: next, UserID: 4242, DeletedAt: erasedAt})

	if err := s.service.EraseAccount(t.Context(), c.ID, erasedAt); !errors.Is(err, erasure.ErrDiverged) {
		t.Fatalf("erase over a diverged sequence = %v", err)
	}
	expectFailure(t, s)
	if err := s.service.EraseAccount(t.Context(), d.ID, erasedAt); !errors.Is(err, erasure.ErrDiverged) {
		t.Fatalf("erase after the tripwire = %v", err)
	}
	if s.account(d.ID).IsDeleted() {
		t.Fatal("an erasure committed after the tripwire")
	}
}

func TestHeartbeatRollbackUnderARunningServerTrips(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	s := start(t, dsn, dir, erasure.WithBeatInterval(20*time.Millisecond))
	// The directory is ahead of the database, as after a restore under it.
	writeFile(t, filepath.Join(dir, "beat"), "1000000\n")
	expectFailure(t, s)
}

func TestCorruptHeartbeatUnderARunningServerTrips(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	s := start(t, dsn, dir, erasure.WithBeatInterval(20*time.Millisecond))
	beatPath := filepath.Join(dir, "beat")
	err := damageUntilFailure(t, s, func() { writeFile(t, beatPath, "12x\n") })
	var syntax *strconv.NumError
	if !errors.Is(err, erasure.ErrDiverged) || !errors.As(err, &syntax) || !strings.Contains(err.Error(), beatPath) {
		t.Fatalf("failure = %v, want ErrDiverged with the parse error and %s", err, beatPath)
	}
	// Several beats later the damage is still there to be examined.
	time.Sleep(100 * time.Millisecond)
	if got := readFile(t, beatPath); got != "12x\n" {
		t.Fatalf("the unreadable heartbeat was overwritten with %q", got)
	}
}

func TestMissingHeartbeatUnderARunningServerTrips(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	s := start(t, dsn, dir, erasure.WithBeatInterval(20*time.Millisecond))
	err := damageUntilFailure(t, s, func() {
		if err := os.Remove(filepath.Join(dir, "beat")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	})
	if !errors.Is(err, erasure.ErrDiverged) {
		t.Fatalf("failure = %v, want ErrDiverged", err)
	}
}

// damageUntilFailure repeats damage until the service reports a failure: one
// call could land between a beat's read and its write, which would undo it.
func damageUntilFailure(t *testing.T, s *server, damage func()) error {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		damage()
		select {
		case err := <-s.service.Failed():
			damage()
			return err
		case <-deadline:
			t.Fatal("the service did not report the damaged heartbeat")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// pend commits an erasure whose record the journal has not received.
func pend(t *testing.T, dsn string, userID int64) store.AccountErasure {
	t.Helper()
	st := openStore(t, dsn)
	defer closeStore(t, st)
	if err := st.EraseAccountRecorded(t.Context(), userID, erasedAt); err != nil {
		t.Fatal(err)
	}
	pending, err := st.PendingAccountErasures(t.Context())
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	return pending[0]
}

func TestRecoverFlushesPendingRecords(t *testing.T) {
	t.Parallel()
	for name, alreadyHeld := range map[string]bool{"journal lacks it": false, "journal holds it": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dsn, dir := newDeployment(t)
			s := start(t, dsn, dir)
			b := s.user("+15551820001")
			s.stop()
			record := pend(t, dsn, b.ID)
			var held string
			if alreadyHeld {
				// A crash between the fsync and the flushed mark.
				journal, err := erasure.OpenJournal(dir)
				if err != nil {
					t.Fatal(err)
				}
				appendRecords(t, journal, record)
				held = readFile(t, journalPath(dir))
			}

			s = start(t, dsn, dir)
			if records := s.outbox(); len(records) != 1 || !records[0].Flushed {
				t.Fatalf("outbox = %+v", records)
			}
			if journal := journalRecords(t, dir); len(journal) != 1 || journal[record.Seq].UserID != b.ID {
				t.Fatalf("journal = %+v", journal)
			}
			if alreadyHeld && readFile(t, journalPath(dir)) != held {
				t.Fatal("re-flushing a held record changed the journal")
			}
		})
	}
}

func TestRecoverReplaysErasuresLostToARestore(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	s := start(t, dsn, dir)
	b := s.user("+15551820001")
	kept := s.user("+15551820002")
	late := s.user("+15551820006")
	old := s.user("+15551820007")
	if err := s.st.ClaimUsername(t.Context(), b.ID, "replayedhandle"); err != nil {
		t.Fatal(err)
	}
	if err := s.st.ClaimUsername(t.Context(), old.ID, "expiredhandle"); err != nil {
		t.Fatal(err)
	}
	s.stop()
	snapshot := cloneDatabase(t, dsn)

	// The loss window: B is erased, and an account is both created and erased.
	s = start(t, dsn, dir)
	s.erase(b.ID, erasedAt)
	s.user("+15551820003")
	short := s.user("+15551820004")
	s.erase(short.ID, erasedAt.Add(time.Minute))
	if err := s.st.ClaimUsername(t.Context(), late.ID, "lostwindowhandle"); err != nil {
		t.Fatal(err)
	}
	s.erase(late.ID, erasedAt.Add(2*time.Minute))
	s.erase(old.ID, erasedAt.Add(-store.UsernameHoldPeriod))
	lost := s.outbox()
	s.stop()

	s = start(t, snapshot, dir)
	if !s.account(b.ID).IsDeleted() || !s.account(short.ID).IsDeleted() {
		t.Fatalf("erasures not replayed: %+v, %+v", s.account(b.ID), s.account(short.ID))
	}
	if s.account(kept.ID).IsDeleted() {
		t.Fatal("replay erased an account that was never erased")
	}
	replayed := s.outbox()
	if len(replayed) != 4 || !s.account(late.ID).IsDeleted() || !s.account(old.ID).IsDeleted() {
		t.Fatalf("outbox = %+v", replayed)
	}
	for i, record := range replayed {
		if record.Seq != lost[i].Seq || record.UserID != lost[i].UserID || !record.DeletedAt.Equal(lost[i].DeletedAt) || !record.Flushed {
			t.Fatalf("replayed record %+v, want %+v", record, lost[i])
		}
	}
	// The username hold counts from the original deletion, not from the replay.
	handle, ok, err := s.st.UsernameByHandle(t.Context(), "replayedhandle")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatalf("erased handle still resolves: %+v", handle)
	}
	if err := s.st.ClaimUsername(t.Context(), kept.ID, "expiredhandle"); err != nil {
		t.Fatalf("claim of a handle whose hold ran out before the replay: %v", err)
	}
	// A name the restored database still had is held. One first taken inside
	// the loss window is unknown to it and to the journal, so it is free.
	if err := s.st.ClaimUsername(t.Context(), kept.ID, "replayedhandle"); !errors.Is(err, store.ErrUsernameOccupied) {
		t.Fatalf("claim of the held handle = %v, want ErrUsernameOccupied", err)
	}
	if err := s.st.ClaimUsername(t.Context(), kept.ID, "lostwindowhandle"); err != nil {
		t.Fatalf("claim of a handle first taken inside the loss window: %v", err)
	}
	if s.lastRestore().IsZero() {
		t.Fatal("restore was not recorded")
	}
	// Neither an erased id nor its sequence is issued again.
	next := s.user("+15551820005")
	if next.ID <= short.ID {
		t.Fatalf("new user id %d reuses the loss window up to %d", next.ID, short.ID)
	}
	s.erase(next.ID, erasedAt)
	if records := s.outbox(); records[4].Seq <= lost[3].Seq {
		t.Fatalf("new sequence %d is not past %d", records[4].Seq, lost[3].Seq)
	}
}

func TestRecoverDetectsARestoreThatLostNoErasure(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	// A dump from before this server ever ran the gate.
	untouched := cloneDatabase(t, dsn)
	start(t, dsn, dir).stop()
	snapshot := cloneDatabase(t, dsn)

	// The server keeps running, so the heartbeat moves past the dump.
	s := start(t, dsn, dir, erasure.WithBeatInterval(10*time.Millisecond))
	first, _, err := s.st.AccountErasureState(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for beat := first; beat < first+2; {
		if time.Now().After(deadline) {
			t.Fatal("heartbeat did not advance")
		}
		time.Sleep(10 * time.Millisecond)
		if beat, _, err = s.st.AccountErasureState(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	s.stop()

	s = start(t, dsn, dir)
	if at := s.lastRestore(); !at.IsZero() {
		t.Fatalf("an ordinary restart recorded a restore at %v", at)
	}
	s.stop()

	for name, restored := range map[string]string{"dump": snapshot, "dump from before the gate": untouched} {
		before := time.Now().Add(-time.Minute)
		s = start(t, restored, dir)
		if at := s.lastRestore(); at.Before(before) {
			t.Fatalf("%s: last restore = %v, want about now", name, at)
		}
		s.stop()
	}
}

// Stopping the server cancels the flusher's context. A heartbeat under way still
// finishes, because a cancelled database write can make the store fail to close.
func TestStopDoesNotCancelAHeartbeat(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	st := openStore(t, dsn)
	defer closeStore(t, st)
	journal, err := erasure.OpenJournal(dir)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	writer := lockJournal(t, journal)
	defer releaseJournal(t, writer)
	service := erasure.NewService(st, writer, slog.New(slog.DiscardHandler))
	if err := service.Recover(t.Context()); err != nil {
		t.Fatalf("recover: %v", err)
	}
	before, _, err := st.AccountErasureState(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	stopping, cancel := context.WithCancel(t.Context())
	cancel()
	erasure.Tick(stopping, service)

	after, _, err := st.AccountErasureState(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if after != before+1 {
		t.Fatalf("database heartbeat = %d, want %d", after, before+1)
	}
}

func TestRecoverRecordsARestoreWhenTheHeartbeatIsGone(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	start(t, dsn, dir).stop()
	// The database has run the gate before, so this is not a first start, and
	// nothing left can show whether it was restored.
	if err := os.Remove(filepath.Join(dir, "beat")); err != nil {
		t.Fatal(err)
	}
	if at := start(t, dsn, dir).lastRestore(); at.IsZero() {
		t.Fatal("a lost heartbeat did not record a restore")
	}
}

// A dump taken while the server is stopped holds the same heartbeat as the
// journal directory, so only the length of the stop can tell that restoring it
// may have gone back more than an hour.
func TestRecoverRecordsARestoreOfADumpTakenWhileStopped(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		stopped  time.Duration
		recorded bool
	}{
		"stopped under an hour": {stopped: 50 * time.Minute},
		"stopped over an hour":  {stopped: 70 * time.Minute, recorded: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dsn, dir := newDeployment(t)
			start(t, dsn, dir).stop()
			snapshot := cloneDatabase(t, dsn)
			ageHeartbeat(t, dir, tc.stopped)

			s := start(t, snapshot, dir)
			at := s.lastRestore()
			if !at.IsZero() != tc.recorded {
				t.Fatalf("last restore = %v, want recorded %v", at, tc.recorded)
			}
			s.stop()
			// The start renewed the heartbeat: the next one records nothing new.
			if again := start(t, snapshot, dir).lastRestore(); !again.Equal(at) {
				t.Fatalf("last restore moved from %v to %v on an immediate restart", at, again)
			}
		})
	}
}

// journaled leaves one erasure both journaled and in the database.
func journaled(t *testing.T) (dsn, dir string, record store.AccountErasure) {
	t.Helper()
	dsn, dir = newDeployment(t)
	s := start(t, dsn, dir)
	b := s.user("+15551820001")
	s.erase(b.ID, erasedAt)
	record = s.outbox()[0].AccountErasure
	s.stop()
	return dsn, dir, record
}

func expectRefusal(t *testing.T, dsn, dir string, wants ...string) {
	t.Helper()
	err := recoverGate(t, dsn, dir)
	if err == nil {
		t.Fatalf("recover succeeded, want an error naming %q", wants)
	}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("recover = %v, want an error naming %q", err, want)
		}
	}
}

func TestRecoverRefusesADatabaseSequenceTheJournalLacks(t *testing.T) {
	t.Parallel()
	dsn, dir, _ := journaled(t)
	writeFile(t, journalPath(dir), "")
	expectRefusal(t, dsn, dir, "journal lacks", "keep both", "never replayed")
}

func TestRecoverRefusesADifferingPayload(t *testing.T) {
	t.Parallel()
	dsn, dir, record := journaled(t)
	record.UserID++
	writeFile(t, journalPath(dir), recordLine(t, record))
	expectRefusal(t, dsn, dir, "differs", "keep both", "never run reseed")
}

func TestRecoverRefusesAMissingJournalWithRecords(t *testing.T) {
	t.Parallel()
	dsn, dir, _ := journaled(t)
	if err := os.Remove(journalPath(dir)); err != nil {
		t.Fatal(err)
	}
	expectRefusal(t, dsn, dir, "restore the journal directory", "reseed-erasure-journal", "never replayed")
	if _, err := os.Stat(journalPath(dir)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a refused start left a journal behind: %v", err)
	}
}

// A heartbeat shows that a journal was written here before, whether or not the
// restored database still holds a record. Recreating it would drop the only copy
// of the erasures the restore removed.
func TestRecoverRefusesAMissingJournalAfterAHeartbeat(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		// ran says the dump was taken after the first start, so it holds a heartbeat.
		ran  bool
		lose func(t *testing.T, dir string)
	}{
		"in the database": {ran: true, lose: func(t *testing.T, dir string) {
			t.Helper()
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		}},
		"in the directory": {lose: func(t *testing.T, dir string) {
			t.Helper()
			if err := os.Remove(journalPath(dir)); err != nil {
				t.Fatal(err)
			}
		}},
		"unreadable in the directory": {lose: func(t *testing.T, dir string) {
			t.Helper()
			if err := os.Remove(journalPath(dir)); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "beat"), "junk\n")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dsn, dir := newDeployment(t)
			st := openStore(t, dsn)
			b, err := st.CreateUser(t.Context(), "+15551820001")
			if err != nil {
				t.Fatal(err)
			}
			closeStore(t, st)
			snapshot := cloneDatabase(t, dsn)
			s := start(t, dsn, dir)
			if tc.ran {
				s.stop()
				snapshot = cloneDatabase(t, dsn)
				s = start(t, dsn, dir)
			}
			s.erase(b.ID, erasedAt)
			s.stop()
			tc.lose(t, dir)

			expectRefusal(t, snapshot, dir, "restore the journal directory", "reseed-erasure-journal", "never replayed")
			if _, err := os.Stat(journalPath(dir)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("a refused start left a journal behind: %v", err)
			}
		})
	}
}

func TestRecoverRefusesAnUndecodableRecord(t *testing.T) {
	t.Parallel()
	dsn, dir, _ := journaled(t)
	writeFile(t, journalPath(dir), readFile(t, journalPath(dir))+"junk\n")
	expectRefusal(t, dsn, dir, "decode")
}

func TestRecoverRefusesARecordThatCannotBeApplied(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	s := start(t, dsn, dir)
	bot, _, err := s.st.CreateBot(t.Context(), "replay_bot", "Bot")
	if err != nil {
		t.Fatal(err)
	}
	s.stop()
	journal, err := erasure.OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	appendRecords(t, journal, store.AccountErasure{Seq: 7, UserID: bot.ID, DeletedAt: erasedAt})
	expectRefusal(t, dsn, dir, "replay")
}

func TestReseedAppendsMissingRecordsAndDiscardsNone(t *testing.T) {
	t.Parallel()
	dsn, dir, record := journaled(t)
	// The journal lost the database's record and holds one of its own.
	other := store.AccountErasure{Seq: record.Seq + 5, UserID: 4242, DeletedAt: erasedAt}
	writeFile(t, journalPath(dir), recordLine(t, other))
	ageHeartbeat(t, dir, time.Hour)

	st := openStore(t, dsn)
	defer closeStore(t, st)
	journal, err := erasure.OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	added, err := reseed(t, st, journal)
	if err != nil || added != 1 {
		t.Fatalf("reseed = %d, %v", added, err)
	}
	got := loadRecords(t, journal)
	if len(got) != 2 || got[record.Seq].UserID != record.UserID || got[other.Seq].UserID != 4242 {
		t.Fatalf("journal = %+v", got)
	}

	// A conflicting record is reported, and both sides keep theirs.
	record.UserID++
	writeFile(t, journalPath(dir), recordLine(t, record))
	held := readFile(t, journalPath(dir))
	if _, err := reseed(t, st, journal); !errors.Is(err, erasure.ErrDiverged) {
		t.Fatalf("reseed over a conflict = %v", err)
	}
	if readFile(t, journalPath(dir)) != held {
		t.Fatal("reseed changed a conflicting journal")
	}
	if records, err := st.AccountErasures(t.Context()); err != nil || len(records) != 1 {
		t.Fatalf("outbox = %+v, %v", records, err)
	}
}

func TestReseedRecreatesAMissingJournal(t *testing.T) {
	t.Parallel()
	dsn, dir, record := journaled(t)
	if err := os.Remove(journalPath(dir)); err != nil {
		t.Fatal(err)
	}
	ageHeartbeat(t, dir, time.Hour)
	st := openStore(t, dsn)
	journal, err := erasure.OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	added, err := reseed(t, st, journal)
	if err != nil || added != 1 {
		t.Fatalf("reseed = %d, %v", added, err)
	}
	closeStore(t, st)
	start(t, dsn, dir)
	if got := journalRecords(t, dir); got[record.Seq].UserID != record.UserID {
		t.Fatalf("journal = %+v", got)
	}
}

// reseed runs one reseed as the maintenance command does, under the writer lock.
func reseed(t *testing.T, st *store.Store, journal *erasure.Journal) (int, error) {
	t.Helper()
	writer, err := journal.Lock()
	if err != nil {
		t.Fatal(err)
	}
	added, err := erasure.Reseed(t.Context(), st, writer)
	if releaseErr := writer.Release(); releaseErr != nil {
		t.Fatal(releaseErr)
	}
	return added, err
}

// ageHeartbeat makes the journal directory look as it does once the server has
// been stopped for that long.
func ageHeartbeat(t *testing.T, dir string, stopped time.Duration) {
	t.Helper()
	past := time.Now().Add(-stopped)
	if err := os.Chtimes(filepath.Join(dir, "beat"), past, past); err != nil {
		t.Fatal(err)
	}
}

func TestReseedRefusesWhileTheServerMayBeRunning(t *testing.T) {
	t.Parallel()
	dsn, dir, record := journaled(t)
	// The server beats even while the journal cannot take records.
	s := start(t, dsn, dir, erasure.WithBeatInterval(20*time.Millisecond))
	c := s.user("+15551820002")
	repair := breakJournal(t, dir)
	if err := s.service.EraseAccount(t.Context(), c.ID, erasedAt); err == nil {
		t.Fatal("erase with an unwritable journal succeeded")
	}
	ageHeartbeat(t, dir, time.Hour)
	deadline := time.Now().Add(10 * time.Second)
	for {
		info, err := os.Stat(filepath.Join(dir, "beat"))
		if err != nil {
			t.Fatal(err)
		}
		if time.Since(info.ModTime()) < time.Minute {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no heartbeat while the journal cannot be written")
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.stop()
	repair()

	writeFile(t, journalPath(dir), "")
	st := openStore(t, dsn)
	defer closeStore(t, st)
	journal, err := erasure.OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reseed(t, st, journal); err == nil || !strings.Contains(err.Error(), "stop teagramd") {
		t.Fatalf("reseed beside a running server = %v", err)
	}
	if got := loadRecords(t, journal); len(got) != 0 {
		t.Fatalf("a refused reseed wrote %+v", got)
	}
	ageHeartbeat(t, dir, time.Hour)
	if added, err := reseed(t, st, journal); err != nil || added != 2 {
		t.Fatalf("reseed once stopped = %d, %v", added, err)
	}
	if got := loadRecords(t, journal); got[record.Seq].UserID != record.UserID {
		t.Fatalf("journal = %+v", got)
	}
}

func TestBreakerOpeningIsLoggedOnceWithItsCause(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	var log bytes.Buffer
	s := startLogging(t, slog.New(slog.NewTextHandler(&log, nil)), dsn, dir, erasure.WithBeatInterval(time.Hour))
	b, c := s.user("+15551820001"), s.user("+15551820002")

	breakJournal(t, dir)
	for _, id := range []int64{b.ID, c.ID} {
		if err := s.service.EraseAccount(t.Context(), id, erasedAt); err == nil {
			t.Fatal("erase with an unwritable journal succeeded")
		}
	}
	s.stop()
	var opened []string
	for line := range strings.Lines(log.String()) {
		if strings.Contains(line, "level=ERROR") && strings.Contains(line, "breaker opened") {
			opened = append(opened, line)
		}
	}
	if len(opened) != 1 || !strings.Contains(opened[0], erasure.JournalFile) {
		t.Fatalf("breaker lines = %q, want one naming the cause", opened)
	}
}

func TestEraseAccountBeforeStartFails(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	st := openStore(t, dsn)
	defer closeStore(t, st)
	journal, err := erasure.OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	writer := lockJournal(t, journal)
	defer releaseJournal(t, writer)
	service := erasure.NewService(st, writer, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := service.EraseAccount(ctx, 1, erasedAt); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("erase before Start = %v, want an immediate error", err)
	}
}

func TestStartRunsOnce(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	s := start(t, dsn, dir)
	if _, err := s.service.Start(); err == nil {
		t.Fatal("a second Start succeeded")
	}
}

func TestCorruptJournalUnderARunningServerIsItsOwnError(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	var log bytes.Buffer
	s := startLogging(t, slog.New(slog.NewTextHandler(&log, nil)), dsn, dir, erasure.WithBeatInterval(time.Hour))
	b, c := s.user("+15551820001"), s.user("+15551820002")

	writeFile(t, journalPath(dir), "junk\n")
	err := s.service.EraseAccount(t.Context(), b.ID, erasedAt)
	if !errors.Is(err, erasure.ErrJournalCorrupt) || errors.Is(err, erasure.ErrJournalUnavailable) {
		t.Fatalf("erase over a corrupt journal = %v, want ErrJournalCorrupt", err)
	}
	// The breaker holds new erasures back here too.
	if err := s.service.EraseAccount(t.Context(), c.ID, erasedAt); !errors.Is(err, erasure.ErrJournalCorrupt) {
		t.Fatalf("erase with the breaker open = %v", err)
	}
	if s.account(c.ID).IsDeleted() {
		t.Fatal("the open breaker let an erasure commit")
	}
	s.stop()
	if n := strings.Count(log.String(), "breaker opened"); n != 1 {
		t.Fatalf("breaker logged %d times", n)
	}
	if got := readFile(t, journalPath(dir)); got != "junk\n" {
		t.Fatalf("the corrupt journal was changed to %q", got)
	}
}

func TestConcurrentErasuresAreSerialized(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	s := start(t, dsn, dir, erasure.WithBeatInterval(5*time.Millisecond))
	ids := make([]int64, 8)
	for i := range ids {
		ids[i] = s.user(fmt.Sprintf("+1555182001%d", i)).ID
	}
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() {
			if err := s.service.EraseAccount(t.Context(), id, erasedAt); err != nil {
				t.Errorf("erase %d: %v", id, err)
			}
		})
	}
	wg.Wait()

	records, journal := s.outbox(), journalRecords(t, dir)
	if len(records) != len(ids) || len(journal) != len(ids) {
		t.Fatalf("outbox = %+v, journal = %+v", records, journal)
	}
	erased := make([]int64, 0, len(records))
	for i, r := range records {
		if r.Seq != records[0].Seq+int64(i) || !r.Flushed || journal[r.Seq].UserID != r.UserID || !journal[r.Seq].DeletedAt.Equal(r.DeletedAt) {
			t.Fatalf("record %d = %+v, journal holds %+v", i, r, journal[r.Seq])
		}
		erased = append(erased, r.UserID)
	}
	slices.Sort(erased)
	if !slices.Equal(erased, ids) {
		t.Fatalf("erased = %v, want %v", erased, ids)
	}
}

func TestRecoverIgnoresACrashBetweenTheTwoHeartbeatWrites(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	start(t, dsn, dir).stop()
	// The database advanced and the directory never heard of it.
	st := openStore(t, dsn)
	if _, err := st.AdvanceAccountErasureBeat(t.Context()); err != nil {
		t.Fatal(err)
	}
	closeStore(t, st)
	if at := start(t, dsn, dir).lastRestore(); !at.IsZero() {
		t.Fatalf("restore recorded at %v after a crash between the heartbeat writes", at)
	}
}

func TestRecoverRecordsARestoreWhenTheHeartbeatIsUnreadable(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	start(t, dsn, dir).stop()
	writeFile(t, filepath.Join(dir, "beat"), "junk\n")
	s := start(t, dsn, dir)
	if s.lastRestore().IsZero() {
		t.Fatal("an unreadable heartbeat did not record a restore")
	}
	if got := readFile(t, filepath.Join(dir, "beat")); got == "junk\n" {
		t.Fatal("the startup gate left the heartbeat unreadable")
	}
}

func TestRecoverRefusesADamagedFinalTerminator(t *testing.T) {
	t.Parallel()
	for name, damage := range map[string]func(string) string{
		"overwritten": func(journal string) string { return strings.TrimSuffix(journal, "\n") + "\x00" },
		"cut off":     func(journal string) string { return strings.TrimSuffix(journal, "\n") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dsn, dir := newDeployment(t)
			s := start(t, dsn, dir)
			b := s.user("+15551820001")
			s.stop()
			// Nothing in this dump knows of the erasure but the journal.
			snapshot := cloneDatabase(t, dsn)
			s = start(t, dsn, dir)
			s.erase(b.ID, erasedAt)
			s.stop()
			damaged := damage(readFile(t, journalPath(dir)))
			writeFile(t, journalPath(dir), damaged)

			expectRefusal(t, snapshot, dir, "corrupt", "line 1")
			if got := readFile(t, journalPath(dir)); got != damaged {
				t.Fatalf("a refused start changed the journal to %q", got)
			}
		})
	}
}

func TestRecoverRewritesAnUnfinishedAppendOfAPendingRecord(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	s := start(t, dsn, dir)
	b := s.user("+15551820001")
	s.stop()
	record := pend(t, dsn, b.ID)
	// A crash part way through the append, which was never acknowledged.
	writeFile(t, journalPath(dir), recordLine(t, record)[:9])

	start(t, dsn, dir)
	if got := readFile(t, journalPath(dir)); got != recordLine(t, record) {
		t.Fatalf("journal = %q", got)
	}
}

func TestOneServiceWritesAJournal(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	journal, err := erasure.OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	st := openStore(t, dsn)
	t.Cleanup(func() { closeStore(t, st) })
	writer := lockJournal(t, journal)
	first := erasure.NewService(st, writer, slog.New(slog.DiscardHandler), erasure.WithBeatInterval(time.Hour))
	if err := first.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	stop, err := first.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	b, err := st.CreateUser(t.Context(), "+15551820001")
	if err != nil {
		t.Fatal(err)
	}
	c, err := st.CreateUser(t.Context(), "+15551820002")
	if err != nil {
		t.Fatal(err)
	}

	// A second writer must not get to the file while the first may still take
	// back an append of its own.
	refused := func() {
		t.Helper()
		other, err := erasure.OpenJournal(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := other.Lock(); !errors.Is(err, erasure.ErrJournalInUse) {
			t.Fatalf("second writer lock = %v, want ErrJournalInUse", err)
		}
	}
	refused()
	failure := errors.New("sync failed")
	erasure.SetSync(journal, func(*os.File) error { return failure })
	if err := first.EraseAccount(t.Context(), b.ID, erasedAt); !errors.Is(err, failure) {
		t.Fatalf("erase = %v, want the sync failure", err)
	}
	refused()
	if got := readFile(t, journalPath(dir)); got != "" {
		t.Fatalf("a failed append left %q", got)
	}
	erasure.SetSync(journal, (*os.File).Sync)
	if err := first.EraseAccount(t.Context(), c.ID, erasedAt); err != nil {
		t.Fatal(err)
	}
	stop()

	// Stopping the first one and releasing its lock hands the journal over, with
	// both records.
	releaseJournal(t, writer)
	next := lockJournal(t, journal)
	defer releaseJournal(t, next)
	if err := erasure.NewService(st, next, slog.New(slog.DiscardHandler)).Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := journalRecords(t, dir); len(got) != 2 {
		t.Fatalf("journal = %+v", got)
	}
}

// A database file among the journal's own files would be replaced by one.
func TestRecoverRefusesADatabaseInsideTheJournalDirectory(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		file   string
		linked bool
	}{
		"named like the heartbeat": {file: "beat"},
		"in a subdirectory":        {file: filepath.Join("data", "teagram.db")},
		"reached through a link":   {file: "teagram.db", linked: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			dir := filepath.Join(root, "journal")
			path := filepath.Join(dir, tc.file)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			dsn := "sqlite:" + path
			if tc.linked {
				link := filepath.Join(root, "link")
				if err := os.Symlink(dir, link); err != nil {
					t.Fatal(err)
				}
				dsn = "sqlite:" + filepath.Join(link, tc.file)
			}
			st := openStore(t, dsn)
			u, err := st.CreateUser(t.Context(), "+15551820001")
			if err != nil {
				t.Fatal(err)
			}
			closeStore(t, st)

			expectRefusal(t, dsn, dir, "TG_ERASURE_JOURNAL_DIR", tc.file)
			st = openStore(t, dsn)
			defer closeStore(t, st)
			if _, ok, err := st.UserByID(t.Context(), u.ID); err != nil || !ok {
				t.Fatalf("the database lost user %d: found=%v err=%v", u.ID, ok, err)
			}
			journal, err := erasure.OpenJournal(dir)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := reseed(t, st, journal); err == nil || !strings.Contains(err.Error(), "TG_ERASURE_JOURNAL_DIR") {
				t.Fatalf("reseed = %v", err)
			}
		})
	}
}

// A dump taken before anyone registered has its administrator election open,
// which a replayed tombstone must neither need nor use up.
func TestRecoverReplaysIntoADumpFromBeforeTheFirstRegistration(t *testing.T) {
	t.Parallel()
	dsn := pgtest.DSN(t)
	dir := filepath.Join(t.TempDir(), "journal")
	start(t, dsn, dir).stop()
	snapshot := cloneDatabase(t, dsn)

	s := start(t, dsn, dir)
	administrator := s.user("+15551820001")
	b := s.user("+15551820002")
	s.erase(b.ID, erasedAt)
	s.stop()

	s = start(t, snapshot, dir)
	if !s.account(b.ID).IsDeleted() {
		t.Fatal("erasure not replayed")
	}
	next := s.user("+15551820003")
	if next.ID <= b.ID || next.ID <= administrator.ID {
		t.Fatalf("new user id %d reuses the loss window", next.ID)
	}
	// The first real registration still wins the election.
	if err := s.service.EraseAccount(t.Context(), next.ID, erasedAt); !errors.Is(err, store.ErrEraseServerAdministrator) {
		t.Fatalf("erase of the first registration = %v, want ErrEraseServerAdministrator", err)
	}
}

func TestReseedSyncsAHeldPendingRecord(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	start(t, dsn, dir).stop()
	st := openStore(t, dsn)
	b, err := st.CreateUser(t.Context(), "+15551820001")
	if err != nil {
		t.Fatal(err)
	}
	closeStore(t, st)
	// A crash between the write and the fsync.
	record := pend(t, dsn, b.ID)
	writeFile(t, journalPath(dir), recordLine(t, record))
	ageHeartbeat(t, dir, time.Hour)

	st = openStore(t, dsn)
	defer closeStore(t, st)
	journal, err := erasure.OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("sync failed")
	erasure.SetSync(journal, func(*os.File) error { return failure })
	if _, err := reseed(t, st, journal); !errors.Is(err, failure) {
		t.Fatalf("reseed = %v, want the sync failure", err)
	}
	if pending, err := st.PendingAccountErasures(t.Context()); err != nil || len(pending) != 1 {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	erasure.SetSync(journal, (*os.File).Sync)
	if added, err := reseed(t, st, journal); err != nil || added != 0 {
		t.Fatalf("reseed = %d, %v", added, err)
	}
	if pending, err := st.PendingAccountErasures(t.Context()); err != nil || len(pending) != 0 {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
}

// A replayed record is stored as flushed, so it has to be on disk first.
func TestRecoverSyncsARecordBeforeReplayingIt(t *testing.T) {
	t.Parallel()
	dsn, dir := newDeployment(t)
	s := start(t, dsn, dir)
	b := s.user("+15551820001")
	s.stop()
	snapshot := cloneDatabase(t, dsn)
	s = start(t, dsn, dir)
	s.erase(b.ID, erasedAt)
	s.stop()

	st := openStore(t, snapshot)
	defer closeStore(t, st)
	journal, err := erasure.OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("sync failed")
	erasure.SetSync(journal, func(*os.File) error { return failure })
	writer := lockJournal(t, journal)
	defer releaseJournal(t, writer)
	service := erasure.NewService(st, writer, slog.New(slog.DiscardHandler))
	if err := service.Recover(t.Context()); !errors.Is(err, failure) {
		t.Fatalf("recover = %v, want the sync failure", err)
	}
	if rows, err := st.AccountErasures(t.Context()); err != nil || len(rows) != 0 {
		t.Fatalf("outbox = %+v, %v", rows, err)
	}
}
