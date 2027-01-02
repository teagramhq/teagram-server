// Package erasure keeps account erasures durable across a database restore. It
// appends each one to a journal outside the database and replays that journal
// before the server admits any client.
package erasure

import (
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/teagramhq/teagram-server/internal/store"
)

// JournalFile is the append-only erasure journal inside the journal directory.
const JournalFile = "erasures.journal"

// beatFile holds the last heartbeat this directory saw the database reach.
const beatFile = "beat"

// lockFile is locked by whoever is writing the journal.
const lockFile = "writer.lock"

const recordKind = "account"

var (
	// ErrDiverged reports that an append would contradict the journal: the
	// database handed out a sequence the journal already covers, for something
	// else. It means the database was replaced or rolled back.
	ErrDiverged = errors.New("erasure journal disagrees with the database at or below its latest sequence")
	// ErrJournalCorrupt reports a journal line that does not decode. Nothing is
	// appended to such a journal.
	ErrJournalCorrupt = errors.New("erasure journal is corrupt")
	// ErrJournalInUse reports that another server or a reseed holds the journal.
	ErrJournalInUse = errors.New("erasure journal has another writer")

	errBeatCorrupt = errors.New("erasure journal heartbeat is unreadable")

	castagnoli = crc32.MakeTable(crc32.Castagnoli)
)

// dirSetting is the setting that names the journal directory.
const dirSetting = "TG_ERASURE_JOURNAL_DIR"

// Journal is the node-local erasure journal. It has one writer at a time, which
// holds the writer lock: a server's flusher or a reseed.
type Journal struct {
	dir string
	// syncFile is (*os.File).Sync, replaced by tests to fail an append.
	syncFile func(*os.File) error
	// checked is the journal as the last append left it, so that the next one
	// need not read it again. Only the one writer touches it.
	checked *checkedFile
}

// checkedFile is a journal file whose every line has been read and validated,
// or written by this Journal.
type checkedFile struct {
	info    fs.FileInfo
	highest int64
}

// unchanged reports whether info still describes the file c was taken from.
func (c *checkedFile) unchanged(info fs.FileInfo) bool {
	return c != nil && os.SameFile(c.info, info) && c.info.Size() == info.Size() && c.info.ModTime().Equal(info.ModTime())
}

// OpenJournal prepares dir and fails unless it can be written.
func OpenJournal(dir string) (*Journal, error) {
	if dir == "" {
		return nil, errors.New("erasure journal: " + dirSetting + " names no directory")
	}
	fail := func(step string, err error) (*Journal, error) {
		return nil, fmt.Errorf("erasure journal: %s (%s=%s): %w", step, dirSetting, dir, err)
	}
	_, statErr := os.Stat(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fail("create the directory", err)
	}
	if errors.Is(statErr, fs.ErrNotExist) {
		if err := syncDir(filepath.Dir(dir)); err != nil {
			return fail("sync the parent directory", err)
		}
	}
	probe, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return fail("create a file in the directory", err)
	}
	discard := func(step string, err error) (*Journal, error) {
		return fail(step, errors.Join(err, probe.Close(), os.Remove(probe.Name())))
	}
	if _, err := probe.WriteString("probe\n"); err != nil {
		return discard("write a file in the directory", err)
	}
	if err := probe.Sync(); err != nil {
		return discard("sync a file in the directory", err)
	}
	if err := errors.Join(probe.Close(), os.Remove(probe.Name())); err != nil {
		return fail("close and remove a file in the directory", err)
	}
	j := &Journal{dir: dir, syncFile: (*os.File).Sync}
	file, err := os.OpenFile(j.path(), os.O_RDWR, 0) // #nosec G304 -- operator-configured directory, fixed name.
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return j, nil
	case err != nil:
		return fail("open the journal for writing", err)
	}
	if err := file.Close(); err != nil {
		return fail("close the journal", err)
	}
	return j, nil
}

// usable rejects a Journal that OpenJournal did not return, whose files would
// land in the working directory.
func (j *Journal) usable() error {
	if j.dir == "" {
		return errors.New("erasure journal: no directory")
	}
	return nil
}

func (j *Journal) path() string { return filepath.Join(j.dir, JournalFile) }

// lock takes the writer lock until the returned function is called. A failed
// append is taken back by truncating, which would discard what a second writer
// had appended and acknowledged meanwhile. It never waits.
func (j *Journal) lock() (unlock func() error, err error) {
	if err := j.usable(); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(j.dir, lockFile), os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- operator-configured directory, fixed name.
	if err != nil {
		return nil, fmt.Errorf("erasure journal: open the writer lock: %w", err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			err = fmt.Errorf("%w (%s=%s): stop the other teagramd or reseed", ErrJournalInUse, dirSetting, j.dir)
		}
		return nil, errors.Join(fmt.Errorf("erasure journal: take the writer lock: %w", err), file.Close())
	}
	return file.Close, nil
}

// WriterLock is a journal's writer lock, held.
type WriterLock struct {
	journal *Journal
	release func() error
}

// Lock takes the writer lock for a reseed, which must hold it before it first
// touches the database. It never waits.
func (j *Journal) Lock() (*WriterLock, error) {
	release, err := j.lock()
	if err != nil {
		return nil, err
	}
	return &WriterLock{journal: j, release: release}, nil
}

// Release gives the lock up.
func (l *WriterLock) Release() error {
	if err := l.release(); err != nil {
		return fmt.Errorf("erasure journal: release the writer lock: %w", err)
	}
	return nil
}

// rejectDatabase fails if the database file is anywhere inside the journal
// directory, by its own name or through a link: writing the journal's files
// could replace it, and restoring it would take the journal along.
func (j *Journal) rejectDatabase(path string) error {
	if path == "" {
		return nil
	}
	if err := j.usable(); err != nil {
		return err
	}
	dir, err := os.Stat(j.dir)
	if err != nil {
		return fmt.Errorf("erasure journal: stat the directory: %w", err)
	}
	named, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("erasure journal: resolve the database path: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(named)
	if err != nil {
		return fmt.Errorf("erasure journal: resolve the database path: %w", err)
	}
	for _, file := range []string{named, resolved} {
		for parent := filepath.Dir(file); ; parent = filepath.Dir(parent) {
			info, err := os.Stat(parent)
			if err != nil {
				return fmt.Errorf("erasure journal: stat a parent of the database: %w", err)
			}
			if os.SameFile(info, dir) {
				return fmt.Errorf("erasure journal: the database %s is inside the journal directory "+
					"(%s=%s); keep the two apart", path, dirSetting, j.dir)
			}
			if parent == filepath.Dir(parent) {
				break
			}
		}
	}
	return nil
}

// Load returns the journal's records by sequence, and whether the file exists.
// It fails on any record that does not decode. An unterminated last line is
// ignored only if it is the start of one of the pending records, those the
// database still has to write.
func (j *Journal) Load(pending ...store.AccountErasure) (map[int64]store.AccountErasure, bool, error) {
	data, err := os.ReadFile(j.path()) // #nosec G304 -- operator-configured directory, fixed name.
	if errors.Is(err, fs.ErrNotExist) {
		return map[int64]store.AccountErasure{}, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("erasure journal: read: %w", err)
	}
	records, _, err := decodeJournal(data, pending...)
	if err != nil {
		return nil, true, err
	}
	return records, true, nil
}

// Create makes an empty journal if there is none. It never truncates one.
func (j *Journal) Create() error {
	if err := j.usable(); err != nil {
		return err
	}
	file, err := os.OpenFile(j.path(), os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304 -- operator-configured directory, fixed name.
	if err != nil {
		return fmt.Errorf("erasure journal: create: %w", err)
	}
	if err := errors.Join(file.Sync(), file.Close(), syncDir(j.dir)); err != nil {
		return fmt.Errorf("erasure journal: create: %w", err)
	}
	return nil
}

// Append writes r and syncs it to disk. A record the journal already holds is
// left alone. Any other record at or below the latest sequence is ErrDiverged.
func (j *Journal) Append(r store.AccountErasure) error { return j.write(r, true) }

// Backfill is Append for startup and reseed, which may also add a sequence the
// journal never received. It still never replaces a record.
func (j *Journal) Backfill(r store.AccountErasure) error { return j.write(r, false) }

func (j *Journal) write(r store.AccountErasure, ordered bool) (err error) {
	if err := j.usable(); err != nil {
		return err
	}
	if err := validRecord(r); err != nil {
		return fmt.Errorf("erasure journal: refuse record: %w", err)
	}
	// No O_CREATE: a journal that has vanished has lost its history.
	file, err := os.OpenFile(j.path(), os.O_RDWR|os.O_APPEND, 0) // #nosec G304 -- operator-configured directory, fixed name.
	if err != nil {
		return fmt.Errorf("erasure journal: open: %w", err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("erasure journal: close: %w", closeErr))
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("erasure journal: stat: %w", err)
	}
	// A sequence past the latest one cannot repeat or contradict a record.
	if c := j.checked; c.unchanged(info) && r.Seq > c.highest {
		return j.appendLine(file, r, info.Size(), r.Seq)
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return fmt.Errorf("erasure journal: read: %w", err)
	}
	records, complete, err := decodeJournal(data, r)
	if err != nil {
		return err
	}
	if held, ok := records[r.Seq]; ok {
		if !samePayload(held, r) {
			return fmt.Errorf("%w: sequence %d", ErrDiverged, r.Seq)
		}
		// The line may have been written but never synced before a crash.
		if err := j.syncFile(file); err != nil {
			return fmt.Errorf("erasure journal: sync: %w", err)
		}
		return nil
	}
	if ordered && r.Seq < maxSeq(records) {
		return fmt.Errorf("%w: sequence %d", ErrDiverged, r.Seq)
	}
	if complete < len(data) {
		if err := file.Truncate(int64(complete)); err != nil {
			return fmt.Errorf("erasure journal: drop unfinished append: %w", err)
		}
	}
	return j.appendLine(file, r, int64(complete), max(maxSeq(records), r.Seq))
}

// appendLine writes r after the size bytes of records in file and syncs it.
// highest is the latest sequence the file then holds.
func (j *Journal) appendLine(file *os.File, r store.AccountErasure, size, highest int64) error {
	j.checked = nil
	_, err := file.WriteString(encodeRecord(r))
	if err == nil {
		err = j.syncFile(file)
	}
	if err != nil {
		// Take the line back: after a failed sync a later sync can succeed
		// without the bytes ever reaching disk.
		return fmt.Errorf("erasure journal: append: %w", errors.Join(err, file.Truncate(size)))
	}
	// The record is on disk whether or not this succeeds; without it the next
	// append reads the file again.
	if info, err := file.Stat(); err == nil {
		j.checked = &checkedFile{info: info, highest: highest}
	}
	return nil
}

// validRecord holds the values a journal line can carry, for the writer and the
// decoder alike.
func validRecord(r store.AccountErasure) error {
	switch {
	case r.Seq <= 0:
		return fmt.Errorf("sequence %d is not positive", r.Seq)
	case r.UserID <= 0:
		return fmt.Errorf("user id %d is not positive", r.UserID)
	case r.DeletedAt.IsZero():
		return errors.New("no deletion time")
	}
	return nil
}

// encodeRecord renders the one line a record takes. The checksum keeps a
// damaged line from erasing some other account on replay.
func encodeRecord(r store.AccountErasure) string {
	body := fmt.Sprintf("%d %s %d %d", r.Seq, recordKind, r.UserID, r.DeletedAt.UnixMicro())
	return fmt.Sprintf("%s %08x\n", body, crc32.Checksum([]byte(body), castagnoli))
}

func decodeRecord(line string) (store.AccountErasure, error) {
	fields := strings.Split(line, " ")
	if len(fields) != 5 {
		return store.AccountErasure{}, errors.New("want five fields")
	}
	seq, seqErr := strconv.ParseInt(fields[0], 10, 64)
	userID, userErr := strconv.ParseInt(fields[2], 10, 64)
	micros, timeErr := strconv.ParseInt(fields[3], 10, 64)
	if err := errors.Join(seqErr, userErr, timeErr); err != nil {
		return store.AccountErasure{}, err
	}
	r := store.AccountErasure{Seq: seq, UserID: userID, DeletedAt: time.UnixMicro(micros).UTC()}
	if err := validRecord(r); err != nil {
		return store.AccountErasure{}, err
	}
	// Re-encoding checks the kind, the checksum and the exact spelling at once.
	if encodeRecord(r) != line+"\n" {
		return store.AccountErasure{}, errors.New("unknown kind, bad checksum or malformed value")
	}
	return r, nil
}

// decodeJournal parses the complete lines of data and returns their length. An
// unterminated tail is either an append that never finished or an acknowledged
// record whose end was damaged. It is taken for the former, and left out, only
// if it is the start of a pending record's line: that record was never
// acknowledged, and it is still there to be written.
func decodeJournal(data []byte, pending ...store.AccountErasure) (map[int64]store.AccountErasure, int, error) {
	complete := bytes.LastIndexByte(data, '\n') + 1
	records := map[int64]store.AccountErasure{}
	lines := strings.SplitAfter(string(data), "\n")
	tail := lines[len(lines)-1]
	lines = lines[:len(lines)-1]
	for i, line := range lines {
		r, err := decodeRecord(strings.TrimSuffix(line, "\n"))
		if err != nil {
			return nil, 0, fmt.Errorf("%w: decode line %d: %w", ErrJournalCorrupt, i+1, err)
		}
		if held, ok := records[r.Seq]; ok && !samePayload(held, r) {
			return nil, 0, fmt.Errorf("%w: decode line %d: sequence %d appears twice", ErrJournalCorrupt, i+1, r.Seq)
		}
		records[r.Seq] = r
	}
	unfinished := func(r store.AccountErasure) bool { return strings.HasPrefix(encodeRecord(r), tail) }
	if tail != "" && !slices.ContainsFunc(pending, unfinished) {
		return nil, 0, fmt.Errorf("%w: decode line %d: it has no end and no pending record explains it",
			ErrJournalCorrupt, len(lines)+1)
	}
	return records, complete, nil
}

func samePayload(a, b store.AccountErasure) bool {
	return a.UserID == b.UserID && a.DeletedAt.UnixMicro() == b.DeletedAt.UnixMicro()
}

func maxSeq(records map[int64]store.AccountErasure) int64 {
	var highest int64
	for seq := range records {
		highest = max(highest, seq)
	}
	return highest
}

// readBeat returns the stored heartbeat, or zero when none was written yet.
func (j *Journal) readBeat() (int64, error) {
	path := filepath.Join(j.dir, beatFile)
	data, err := os.ReadFile(path) // #nosec G304 -- operator-configured directory, fixed name.
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("erasure journal: read heartbeat: %w", err)
	}
	beat, err := strconv.ParseInt(strings.TrimSuffix(string(data), "\n"), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %s: %w", errBeatCorrupt, path, err)
	}
	if beat < 0 {
		return 0, fmt.Errorf("%w: %s: negative value %d", errBeatCorrupt, path, beat)
	}
	return beat, nil
}

// beatAge returns how long ago the heartbeat was written, by the file's
// modification time, and false when there is none.
func (j *Journal) beatAge() (time.Duration, bool, error) {
	info, err := os.Stat(filepath.Join(j.dir, beatFile))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("erasure journal: stat heartbeat: %w", err)
	}
	return time.Since(info.ModTime()), true, nil
}

// writeBeat replaces the stored heartbeat atomically.
func (j *Journal) writeBeat(beat int64) error {
	if err := j.usable(); err != nil {
		return err
	}
	file, err := os.CreateTemp(j.dir, ".beat-*")
	if err != nil {
		return fmt.Errorf("erasure journal: write heartbeat: %w", err)
	}
	_, writeErr := file.WriteString(strconv.FormatInt(beat, 10) + "\n")
	err = errors.Join(writeErr, file.Sync(), file.Close())
	if err == nil {
		err = os.Rename(file.Name(), filepath.Join(j.dir, beatFile))
	}
	if err != nil {
		return fmt.Errorf("erasure journal: write heartbeat: %w", errors.Join(err, os.Remove(file.Name())))
	}
	if err := syncDir(j.dir); err != nil {
		return fmt.Errorf("erasure journal: write heartbeat: %w", err)
	}
	return nil
}

func syncDir(dir string) error {
	file, err := os.Open(dir) // #nosec G304 -- operator-configured directory.
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}
