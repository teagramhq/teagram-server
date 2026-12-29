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
	"strconv"
	"strings"
	"time"

	"github.com/teagramhq/teagram-server/internal/store"
)

// JournalFile is the append-only erasure journal inside the journal directory.
const JournalFile = "erasures.journal"

// beatFile holds the last heartbeat this directory saw the database reach.
const beatFile = "beat"

const recordKind = "account"

var (
	// ErrDiverged reports that an append would contradict the journal: the
	// database handed out a sequence the journal already covers, for something
	// else. It means the database was replaced or rolled back.
	ErrDiverged = errors.New("erasure journal disagrees with the database at or below its latest sequence")

	errBeatCorrupt = errors.New("erasure journal heartbeat is unreadable")

	castagnoli = crc32.MakeTable(crc32.Castagnoli)
)

// Journal is the node-local erasure journal. It has one writer at a time.
type Journal struct{ dir string }

// OpenJournal prepares dir and fails unless it can be written.
func OpenJournal(dir string) (*Journal, error) {
	if dir == "" {
		return nil, errors.New("erasure journal: directory required")
	}
	_, statErr := os.Stat(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("erasure journal: create directory: %w", err)
	}
	if errors.Is(statErr, fs.ErrNotExist) {
		if err := syncDir(filepath.Dir(dir)); err != nil {
			return nil, fmt.Errorf("erasure journal: sync parent directory: %w", err)
		}
	}
	probe, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return nil, fmt.Errorf("erasure journal: directory is not writable: %w", err)
	}
	_, writeErr := probe.WriteString("probe\n")
	if err := errors.Join(writeErr, probe.Sync(), probe.Close(), os.Remove(probe.Name())); err != nil {
		return nil, fmt.Errorf("erasure journal: directory is not writable: %w", err)
	}
	j := &Journal{dir: dir}
	file, err := os.OpenFile(j.path(), os.O_RDWR, 0) // #nosec G304 -- operator-configured directory, fixed name.
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return j, nil
	case err != nil:
		return nil, fmt.Errorf("erasure journal: file is not writable: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("erasure journal: %w", err)
	}
	return j, nil
}

func (j *Journal) path() string { return filepath.Join(j.dir, JournalFile) }

// Load returns the journal's records by sequence, and whether the file exists.
// It fails on any record that does not decode.
func (j *Journal) Load() (map[int64]store.AccountErasure, bool, error) {
	data, err := os.ReadFile(j.path()) // #nosec G304 -- operator-configured directory, fixed name.
	if errors.Is(err, fs.ErrNotExist) {
		return map[int64]store.AccountErasure{}, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("erasure journal: read: %w", err)
	}
	records, _, err := decodeJournal(data)
	if err != nil {
		return nil, true, err
	}
	return records, true, nil
}

// Create makes an empty journal if there is none. It never truncates one.
func (j *Journal) Create() error {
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
	data, err := io.ReadAll(file)
	if err != nil {
		return fmt.Errorf("erasure journal: read: %w", err)
	}
	records, complete, err := decodeJournal(data)
	if err != nil {
		return err
	}
	if held, ok := records[r.Seq]; ok {
		if !samePayload(held, r) {
			return fmt.Errorf("%w: sequence %d", ErrDiverged, r.Seq)
		}
		// The line may have been written but never synced before a crash.
		if err := file.Sync(); err != nil {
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
	_, err = file.WriteString(encodeRecord(r))
	if err == nil {
		err = file.Sync()
	}
	if err != nil {
		// Take the line back: after a failed sync a later sync can succeed
		// without the bytes ever reaching disk.
		return fmt.Errorf("erasure journal: append: %w", errors.Join(err, file.Truncate(int64(complete))))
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
	// Re-encoding checks the kind, the checksum and the exact spelling at once.
	if seq <= 0 || userID <= 0 || encodeRecord(r) != line+"\n" {
		return store.AccountErasure{}, errors.New("unknown kind, bad checksum or malformed value")
	}
	return r, nil
}

// decodeJournal parses the complete lines of data and returns their length. An
// unterminated tail is an append that never finished, so it was never
// acknowledged and is not a record.
func decodeJournal(data []byte) (map[int64]store.AccountErasure, int, error) {
	complete := bytes.LastIndexByte(data, '\n') + 1
	records := map[int64]store.AccountErasure{}
	if complete == 0 {
		return records, 0, nil
	}
	for i, line := range strings.Split(string(data[:complete-1]), "\n") {
		r, err := decodeRecord(line)
		if err != nil {
			return nil, 0, fmt.Errorf("erasure journal: decode line %d: %w", i+1, err)
		}
		if held, ok := records[r.Seq]; ok && !samePayload(held, r) {
			return nil, 0, fmt.Errorf("erasure journal: decode line %d: sequence %d appears twice", i+1, r.Seq)
		}
		records[r.Seq] = r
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
	data, err := os.ReadFile(filepath.Join(j.dir, beatFile)) // #nosec G304 -- operator-configured directory, fixed name.
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("erasure journal: read heartbeat: %w", err)
	}
	beat, err := strconv.ParseInt(strings.TrimSuffix(string(data), "\n"), 10, 64)
	if err != nil || beat < 0 {
		return 0, errBeatCorrupt
	}
	return beat, nil
}

// writeBeat replaces the stored heartbeat atomically.
func (j *Journal) writeBeat(beat int64) error {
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
