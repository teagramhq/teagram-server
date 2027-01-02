package erasure_test

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/erasure"
	"github.com/teagramhq/teagram-server/internal/store"
)

func record(seq, userID int64) store.AccountErasure {
	return store.AccountErasure{Seq: seq, UserID: userID, DeletedAt: time.UnixMicro(1_700_000_000_000_000 + seq).UTC()}
}

func newJournal(t *testing.T) (*erasure.Journal, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "journal")
	j, err := erasure.OpenJournal(dir)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	if err := j.Create(); err != nil {
		t.Fatalf("create journal: %v", err)
	}
	return j, filepath.Join(dir, erasure.JournalFile)
}

func appendRecords(t *testing.T, j *erasure.Journal, records ...store.AccountErasure) {
	t.Helper()
	for _, r := range records {
		if err := j.Append(r); err != nil {
			t.Fatalf("append seq %d: %v", r.Seq, err)
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil { // #nosec G703 -- fixed file names under test directories.
		t.Fatalf("write %s: %v", path, err)
	}
}

func loadRecords(t *testing.T, j *erasure.Journal) map[int64]store.AccountErasure {
	t.Helper()
	records, exists, err := j.Load()
	if err != nil || !exists {
		t.Fatalf("load: exists=%v err=%v", exists, err)
	}
	return records
}

func TestJournalKeepsRecordsAcrossReopen(t *testing.T) {
	t.Parallel()
	j, path := newJournal(t)
	appendRecords(t, j, record(1, 10), record(2, 11))

	reopened, err := erasure.OpenJournal(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	got := loadRecords(t, reopened)
	if len(got) != 2 || got[1] != record(1, 10) || got[2] != record(2, 11) {
		t.Fatalf("records = %+v", got)
	}
	// Sequence, kind, user id, deletion time and a checksum: nothing that
	// names the person.
	line := regexp.MustCompile(`^(\d+ account \d+ \d+ [0-9a-f]{8}\n){2}$`)
	if content := readFile(t, path); !line.MatchString(content) {
		t.Fatalf("journal content %q", content)
	}
}

func TestJournalLoadReportsMissingFile(t *testing.T) {
	t.Parallel()
	j, err := erasure.OpenJournal(filepath.Join(t.TempDir(), "journal"))
	if err != nil {
		t.Fatal(err)
	}
	records, exists, err := j.Load()
	if err != nil || exists || len(records) != 0 {
		t.Fatalf("load = %v, %v, %v", records, exists, err)
	}
	// Only the startup gate creates the file: a journal removed under a running
	// server must not be silently replaced by an empty one.
	if err := j.Append(record(1, 10)); err == nil {
		t.Fatal("append to a missing journal succeeded")
	}
}

func TestOpenJournalRefusesUnwritableDirectory(t *testing.T) {
	t.Parallel()
	refused := func(dir string) {
		t.Helper()
		_, err := erasure.OpenJournal(dir)
		if err == nil || !strings.Contains(err.Error(), "TG_ERASURE_JOURNAL_DIR") || !strings.Contains(err.Error(), dir) {
			t.Fatalf("open %s = %v, want an error naming the setting and the path", dir, err)
		}
	}
	file := filepath.Join(t.TempDir(), "occupied")
	writeFile(t, file, "")
	refused(file)
	if os.Geteuid() == 0 {
		return
	}
	readOnly := filepath.Join(t.TempDir(), "read-only")
	if err := os.Mkdir(readOnly, 0o500); err != nil {
		t.Fatal(err)
	}
	refused(readOnly)
}

func TestJournalAppendOfHeldRecordChangesNothing(t *testing.T) {
	t.Parallel()
	j, path := newJournal(t)
	appendRecords(t, j, record(1, 10), record(2, 11))
	before := readFile(t, path)
	appendRecords(t, j, record(1, 10), record(2, 11))
	if after := readFile(t, path); after != before {
		t.Fatalf("journal changed from %q to %q", before, after)
	}
}

func TestJournalAppendRefusesDivergedSequence(t *testing.T) {
	t.Parallel()
	j, path := newJournal(t)
	appendRecords(t, j, record(2, 11), record(5, 12))
	before := readFile(t, path)

	other := record(5, 99)
	for name, r := range map[string]store.AccountErasure{
		"same sequence, other user": other,
		"unheld below the maximum":  record(3, 13),
	} {
		if err := j.Append(r); !errors.Is(err, erasure.ErrDiverged) {
			t.Errorf("%s: append = %v, want ErrDiverged", name, err)
		}
	}
	if after := readFile(t, path); after != before {
		t.Fatalf("refused appends changed the journal to %q", after)
	}

	// Startup and reseed fill in records the journal never received, but never
	// overwrite one.
	if err := j.Backfill(record(3, 13)); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if err := j.Backfill(other); !errors.Is(err, erasure.ErrDiverged) {
		t.Fatalf("backfill over another payload = %v, want ErrDiverged", err)
	}
	if got := loadRecords(t, j); len(got) != 3 || got[3] != record(3, 13) || got[5] != record(5, 12) {
		t.Fatalf("records = %+v", got)
	}
}

func TestJournalLoadRefusesUndecodableRecord(t *testing.T) {
	t.Parallel()
	j, path := newJournal(t)
	appendRecords(t, j, record(1, 10), record(2, 11))
	good := readFile(t, path)

	for name, content := range map[string]string{
		"garbage line":      good + "not a record\n",
		"changed user id":   strings.Replace(good, " account 10 ", " account 19 ", 1),
		"unknown kind":      strings.Replace(good, " account ", " message ", 1),
		"blank line":        good + "\n",
		"duplicate differs": good + recordLine(t, record(2, 77)),
	} {
		writeFile(t, path, content)
		if _, _, err := j.Load(); err == nil {
			t.Errorf("%s: load succeeded", name)
		}
	}
}

// recordLine is the line a journal holds for r.
func recordLine(t *testing.T, r store.AccountErasure) string {
	t.Helper()
	j, path := newJournal(t)
	appendRecords(t, j, r)
	return readFile(t, path)
}

func TestJournalDiscardsAnUnfinishedAppend(t *testing.T) {
	t.Parallel()
	j, path := newJournal(t)
	appendRecords(t, j, record(1, 10))
	// A crash part way through an append: never acknowledged, so not a record.
	writeFile(t, path, readFile(t, path)+"2 account 1")

	// Only the record still waiting to be written explains the tail.
	records, _, err := j.Load(record(2, 11))
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %+v, %v", records, err)
	}
	for name, pending := range map[string][]store.AccountErasure{
		"nothing pending":        nil,
		"another record pending": {record(3, 12)},
	} {
		if _, _, err := j.Load(pending...); !errors.Is(err, erasure.ErrJournalCorrupt) {
			t.Errorf("%s: load = %v, want ErrJournalCorrupt", name, err)
		}
	}
	if err := j.Append(record(3, 12)); !errors.Is(err, erasure.ErrJournalCorrupt) {
		t.Fatalf("append past an unexplained tail = %v", err)
	}
	appendRecords(t, j, record(2, 11))
	if got := loadRecords(t, j); len(got) != 2 || got[2] != record(2, 11) {
		t.Fatalf("records after append = %+v", got)
	}
}

func TestJournalRefusesRecordsItCouldNotReadBack(t *testing.T) {
	t.Parallel()
	j, path := newJournal(t)
	for name, r := range map[string]store.AccountErasure{
		"no sequence":      record(0, 10),
		"no user":          record(1, 0),
		"no deletion time": {Seq: 1, UserID: 10},
	} {
		if err := j.Append(r); err == nil {
			t.Errorf("%s: append succeeded", name)
		}
		if err := j.Backfill(r); err == nil {
			t.Errorf("%s: backfill succeeded", name)
		}
	}
	if content := readFile(t, path); content != "" {
		t.Fatalf("journal content %q", content)
	}
}

func TestZeroJournalWritesNothing(t *testing.T) {
	t.Parallel()
	var j erasure.Journal
	if err := j.Create(); err == nil {
		t.Error("create without a directory succeeded")
	}
	if err := j.Append(record(1, 10)); err == nil {
		t.Error("append without a directory succeeded")
	}
}

// An erasure must not cost more for every one that came before it. Not
// parallel: AllocsPerRun counts the whole process.
func TestJournalAppendDoesNotReadEarlierRecords(t *testing.T) {
	j, path := newJournal(t)
	erasure.SetSync(j, func(*os.File) error { return nil })
	const held = 2000
	var earlier strings.Builder
	for seq := int64(1); seq <= held; seq++ {
		earlier.WriteString(erasure.EncodeRecord(record(seq, 10+seq)))
	}
	writeFile(t, path, earlier.String())
	// The first append after a start reads what is there.
	appendRecords(t, j, record(held+1, 1))

	next := int64(held + 1)
	allocs := testing.AllocsPerRun(5, func() {
		next++
		appendRecords(t, j, record(next, 1))
	})
	if allocs > 100 {
		t.Fatalf("an append allocates %.0f times with %d records held", allocs, held)
	}
	if got := loadRecords(t, j); len(got) != int(next) {
		t.Fatalf("records = %d, want %d", len(got), next)
	}
}

// Skipping the read of a file it has already checked must not blind the writer
// to a change made to that file since.
func TestJournalAppendNoticesAChangedFile(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(t *testing.T, path, damaged string){
		"edited in place": func(t *testing.T, path, damaged string) {
			t.Helper()
			writeFile(t, path, damaged)
			later := time.Now().Add(time.Second)
			if err := os.Chtimes(path, later, later); err != nil {
				t.Fatal(err)
			}
		},
		// A copy put in its place can carry the same size and time.
		"replaced": func(t *testing.T, path, damaged string) {
			t.Helper()
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, path+".new", damaged)
			if err := os.Chtimes(path+".new", info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".new", path); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			j, path := newJournal(t)
			appendRecords(t, j, record(1, 10), record(2, 11))
			change(t, path, strings.Replace(readFile(t, path), " account 10 ", " account 19 ", 1))
			if err := j.Append(record(3, 12)); !errors.Is(err, erasure.ErrJournalCorrupt) {
				t.Fatalf("append = %v, want ErrJournalCorrupt", err)
			}
		})
	}
}

func TestJournalTakesBackAnAppendItCouldNotSync(t *testing.T) {
	t.Parallel()
	j, path := newJournal(t)
	appendRecords(t, j, record(1, 10))
	before := readFile(t, path)

	failure := errors.New("sync failed")
	var synced string
	erasure.SetSync(j, func(*os.File) error {
		synced = readFile(t, path)
		return failure
	})
	if err := j.Append(record(2, 11)); !errors.Is(err, failure) {
		t.Fatalf("append = %v, want the sync failure", err)
	}
	if synced == before {
		t.Fatal("the sync ran before the line was written")
	}
	if after := readFile(t, path); after != before {
		t.Fatalf("a failed append left %q", after)
	}

	erasure.SetSync(j, (*os.File).Sync)
	appendRecords(t, j, record(2, 11))
	if got := loadRecords(t, j); len(got) != 2 || got[2] != record(2, 11) {
		t.Fatalf("records = %+v", got)
	}
}
