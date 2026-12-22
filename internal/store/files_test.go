package store_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

const bigQuota = int64(1) << 31

func allocate(t *testing.T, s *store.Store, uploaderID, size int64) store.File {
	t.Helper()
	f, err := s.AllocateFile(context.Background(), uploaderID, size, "text/plain", "hello.txt", bigQuota)
	if err != nil {
		t.Fatalf("allocate file: %v", err)
	}
	return f
}

// TestFilesRejectsNonPositiveID pins the invariant three readers already depend
// on and none of them enforce: the download gate's m.file_id = f.id, which with
// a row at id 0 would read every text message as an entitlement to that file;
// MediaErasureSummary's walk, which starts at after_id = 0 and so could never
// classify such a row; and the m.file_id <> 0 conjunct in MediaErasureScan,
// whose no-op argument holds only while no files row carries the sentinel.
// BIGSERIAL supplies a default and constrains nothing, so an explicit insert
// naming id is the way in. AllocateFile never names id, which is why this goes
// through raw SQL rather than the store API.
func TestFilesRejectsNonPositiveID(t *testing.T) {
	pgtest.SkipSQLite(t, "uses PostgreSQL schema fixtures and raw database connections")
	t.Parallel()
	ctx := context.Background()
	dsn := pgtest.DSN(t)
	s := openStore(t, dsn)
	uploader, err := s.CreateUser(ctx, "+15550000001")
	if err != nil {
		t.Fatalf("create uploader: %v", err)
	}

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }() //nolint:errcheck // best-effort close

	for _, id := range []int64{0, -1} {
		_, err := conn.Exec(ctx,
			`INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name)
			 VALUES ($1, $2, 1, 0, 'text/plain', 'x.txt')`, id, uploader.ID)
		if err == nil {
			t.Fatalf("insert at files.id = %d must be refused", id)
		}
		if !strings.Contains(err.Error(), "files_id_positive") {
			t.Fatalf("files.id = %d: want a files_id_positive violation, got %v", id, err)
		}
	}
}

func TestAllocateFileReservesUnstoredRow(t *testing.T) {
	t.Parallel()
	s := open(t)
	u := mustUser(t, s, "+15559100001")

	f := allocate(t, s, u.ID, 11)
	if f.ID == 0 {
		t.Fatal("file id is zero")
	}
	if f.AccessHash == 0 {
		t.Fatal("access hash is the zero sentinel")
	}
	if f.Stored {
		t.Fatal("fresh row is already stored")
	}
	if f.Size != 11 || f.MimeType != "text/plain" || f.FileName != "hello.txt" || f.UploaderID != u.ID {
		t.Fatalf("row wrong: %+v", f)
	}

	other := allocate(t, s, u.ID, 11)
	if other.AccessHash == f.AccessHash {
		t.Fatalf("two allocations share access hash %d", f.AccessHash)
	}
	if other.ID == f.ID {
		t.Fatalf("two allocations share id %d", f.ID)
	}
}

func TestAllocateFileEnforcesStorageQuota(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	u := mustUser(t, s, "+15559100011")

	const quota = int64(100)
	if _, err := s.AllocateFile(ctx, u.ID, 60, "text/plain", "a.txt", quota); err != nil {
		t.Fatalf("first allocate: %v", err)
	}
	if _, err := s.AllocateFile(ctx, u.ID, 41, "text/plain", "b.txt", quota); !errors.Is(err, store.ErrStorageQuota) {
		t.Fatalf("over quota: want ErrStorageQuota, got %v", err)
	}
	// A size that would wrap the signed sum negative is still over quota, not
	// under it.
	if _, err := s.AllocateFile(ctx, u.ID, math.MaxInt64, "text/plain", "huge.txt", quota); !errors.Is(err, store.ErrStorageQuota) {
		t.Fatalf("overflowing size: want ErrStorageQuota, got %v", err)
	}
	// Neither rejection inserted a row: the exact remaining 40 bytes still fit,
	// which they would not if 41 or MaxInt64 had been recorded.
	if _, err := s.AllocateFile(ctx, u.ID, 40, "text/plain", "c.txt", quota); err != nil {
		t.Fatalf("at quota after rejection: %v", err)
	}
	if _, err := s.AllocateFile(ctx, u.ID, 1, "text/plain", "d.txt", quota); !errors.Is(err, store.ErrStorageQuota) {
		t.Fatalf("full quota: want ErrStorageQuota, got %v", err)
	}
}

func TestMarkFileStoredIsOnce(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	u := mustUser(t, s, "+15559100021")

	f := allocate(t, s, u.ID, 11)
	if err := s.MarkFileStored(ctx, f.ID); err != nil {
		t.Fatalf("mark stored: %v", err)
	}
	if err := s.MarkFileStored(ctx, f.ID); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("second mark: want ErrFileNotFound, got %v", err)
	}
	if err := s.MarkFileStored(ctx, f.ID+(1<<40)); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("absent id: want ErrFileNotFound, got %v", err)
	}
}

// The allocation claim exists before the row is visible. If the eraser gets
// the files row first, its nonblocking claim check commits a no-op and retains
// the row; assembly then completes normally. This drives the real blob sweep,
// including its commit path, rather than a test-only row lock that rolls back.
func TestAllocateAndCompleteFileSurvivesEraserRowLockFirst(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING query AllocatedFileIDCeiling")
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	u := mustUser(t, s, "+15559100025")

	const body = "assembled"
	claimed := make(chan int64)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAssembly := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseAssembly()
	store.SetAssemblyClaimHook(s, func(fileID int64) {
		claimed <- fileID
		<-release
	})
	defer store.SetAssemblyClaimHook(s, nil)

	type assemblyResult struct {
		file store.File
		err  error
	}
	done := make(chan assemblyResult, 1)
	go func() {
		file, err := s.AllocateAndCompleteFile(ctx, u.ID, int64(len(body)), "text/plain", "hello.txt", bigQuota, nil, func(file store.File) error {
			_, err := store.BlobsOf(s).Put(ctx, blob.Key(file.ID), bytes.NewReader([]byte(body)))
			return err
		})
		done <- assemblyResult{file: file, err: err}
	}()

	fileID := <-claimed
	tempKey := blob.Key(fileID) + blob.TempSuffix
	if _, err := store.BlobsOf(s).Put(ctx, tempKey, bytes.NewReader([]byte("pending"))); err != nil {
		t.Fatalf("plant temporary: %v", err)
	}

	cutoff := time.Now().Add(time.Hour)
	counts, err := s.SweepBlobErasure(ctx, cutoff, cutoff)
	if err != nil {
		t.Fatalf("blob sweep: %v", err)
	}
	if counts.TempConsidered != 1 || counts.TempContended != 1 || counts.TempUnlinkAttempts != 0 {
		t.Fatalf("blob sweep counts = %+v, want one claim-contended candidate and no unlink", counts)
	}
	if _, err := store.BlobsOf(s).ReadAt(ctx, tempKey, 0, 1); err != nil {
		t.Fatalf("claim-contended temporary was removed: %v", err)
	}
	if err := store.BlobsOf(s).Remove(ctx, tempKey); err != nil {
		t.Fatalf("remove planted temporary: %v", err)
	}

	releaseAssembly()
	result := <-done
	if result.err != nil {
		t.Fatalf("complete assembly after eraser committed its no-op: %v", result.err)
	}
	if result.file.ID != fileID || !result.file.Stored {
		t.Fatalf("completed file = %+v, want id %d stored", result.file, fileID)
	}
	got, err := store.BlobsOf(s).ReadAt(ctx, blob.Key(fileID), 0, int64(len(body)))
	if err != nil {
		t.Fatalf("read assembled bytes: %v", err)
	}
	if string(got) != body {
		t.Fatalf("assembled bytes = %q, want %q", got, body)
	}
}

// Media erasure can take the files row before assembly takes its shared hold.
// The session claim still makes that ordering safe: the eraser's try-lock must
// commit a no-op and let the assembly complete.
func TestMediaErasureSkipsClaimedAssembly(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	u := mustUser(t, s, "+15559100026")

	const body = "assembled after media eraser"
	claimed := make(chan int64)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAssembly := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseAssembly()
	store.SetAssemblyClaimHook(s, func(fileID int64) {
		claimed <- fileID
		<-release
	})
	defer store.SetAssemblyClaimHook(s, nil)

	type assemblyResult struct {
		file store.File
		err  error
	}
	done := make(chan assemblyResult, 1)
	go func() {
		file, err := s.AllocateAndCompleteFile(ctx, u.ID, int64(len(body)), "text/plain", "hello.txt", bigQuota, nil, func(file store.File) error {
			_, err := store.BlobsOf(s).Put(ctx, blob.Key(file.ID), bytes.NewReader([]byte(body)))
			return err
		})
		done <- assemblyResult{file: file, err: err}
	}()

	var fileID int64
	select {
	case fileID = <-claimed:
	case result := <-done:
		t.Fatalf("assembly exited before its claim hook: %v", result.err)
	case <-time.After(2 * time.Second):
		t.Fatal("assembly did not reach its held claim")
	}

	counts, err := s.SweepMediaErasure(ctx, time.Now().Add(time.Hour), store.ErasureScanBatch)
	if err != nil {
		t.Fatalf("media erasure sweep: %v", err)
	}
	if counts.UnassembledConsidered != 1 || counts.UnassembledContended != 1 || counts.UnassembledErased != 0 {
		t.Fatalf("media erasure counts = %+v, want one claim-contended row and no erase", counts)
	}
	if !rowPresent(t, s, fileID) {
		t.Fatalf("media erasure removed claimed file row %d", fileID)
	}

	releaseAssembly()
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatalf("assembly after media erasure: %v", result.err)
		}
		if result.file.ID != fileID || !result.file.Stored {
			t.Fatalf("completed file = %+v, want id %d stored", result.file, fileID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("assembly did not complete after media erasure released the claim hook")
	}
	got, err := store.BlobsOf(s).ReadAt(ctx, blob.Key(fileID), 0, int64(len(body)))
	if err != nil {
		t.Fatalf("read assembled bytes: %v", err)
	}
	if string(got) != body {
		t.Fatalf("assembled bytes = %q, want %q", got, body)
	}
}

// A stalled claim cleanup must not keep the assembly slot occupied. The first
// unlock waits for its bounded context, while the second assembly proves that
// the slot is released before that cleanup path can finish.
func TestStalledAssemblyClaimUnlockDoesNotStrandSlot(t *testing.T) {
	t.Parallel()
	var logOutput bytes.Buffer
	s := openAssemblyStore(t, 4, store.WithLogger(slog.New(slog.NewTextHandler(&logOutput, nil))))
	ctx := context.Background()
	firstUser := mustUser(t, s, "+15559100027")
	secondUser := mustUser(t, s, "+15559100028")

	unlockStarted := make(chan struct{})
	unlockFinished := make(chan struct{})
	var unlockCalls atomic.Int32
	var discardedWhileUnlocking atomic.Bool
	var laterUnlockSucceeded atomic.Bool
	var unlockedKey atomic.Int64
	store.SetAssemblyClaimDiscardHook(s, func() {
		select {
		case <-unlockFinished:
		default:
			discardedWhileUnlocking.Store(true)
		}
	})
	defer store.SetAssemblyClaimDiscardHook(s, nil)
	store.SetAssemblyClaimUnlockHook(s, func(ctx context.Context, conn store.DBTX, key int64) (bool, error) {
		if unlockCalls.Add(1) == 1 {
			unlockedKey.Store(key)
			close(unlockStarted)
			<-ctx.Done()
			close(unlockFinished)
			return false, ctx.Err()
		}
		released, err := store.UnlockAssemblyClaimForTest(ctx, s, conn, key)
		if err == nil && released {
			laterUnlockSucceeded.Store(true)
		}
		return released, err
	})
	defer store.SetAssemblyClaimUnlockHook(s, nil)

	type assemblyResult struct {
		file store.File
		err  error
	}
	firstDone := make(chan assemblyResult, 1)
	go func() {
		file, err := s.AllocateAndCompleteFile(ctx, firstUser.ID, 1, "application/octet-stream", "first.bin", bigQuota, nil, func(store.File) error {
			return nil
		})
		firstDone <- assemblyResult{file: file, err: err}
	}()
	select {
	case <-unlockStarted:
	case result := <-firstDone:
		t.Fatalf("first assembly exited before its unlock hook: %v", result.err)
	case <-time.After(2 * time.Second):
		t.Fatal("first assembly did not enter stalled unlock cleanup")
	}

	secondReady := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		_, err := s.AllocateAndCompleteFile(ctx, secondUser.ID, 1, "application/octet-stream", "second.bin", bigQuota, nil, func(store.File) error {
			close(secondReady)
			return nil
		})
		secondDone <- err
	}()
	select {
	case <-secondReady:
	case <-time.After(750 * time.Millisecond):
		<-firstDone
		if err := <-secondDone; err != nil {
			t.Errorf("second assembly after timeout: %v", err)
		}
		t.Fatal("second assembly did not reach Put while first unlock was stalled")
	}

	select {
	case result := <-firstDone:
		if result.err != nil {
			t.Fatalf("first assembly after unlock timeout: %v", result.err)
		}
		if result.file.ID == 0 {
			t.Fatal("first assembly returned a zero file after unlock timeout")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first assembly remained blocked in claim cleanup")
	}
	if discardedWhileUnlocking.Load() {
		t.Fatal("claim connection was discarded while unlock query was still in flight")
	}
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("second assembly: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second assembly did not finish after the slot was released")
	}
	if !laterUnlockSucceeded.Load() {
		t.Fatal("later assembly claim unlock did not release its real session lock")
	}
	logged := logOutput.String()
	if !strings.Contains(logged, "file assembly claim release failed after successful upload") ||
		!strings.Contains(logged, "lock_key="+strconv.FormatInt(unlockedKey.Load(), 10)) ||
		!strings.Contains(logged, "owner_id="+strconv.FormatInt(firstUser.ID, 10)) {
		t.Fatalf("successful upload cleanup warning = %q; want lock key and owner", logged)
	}
}

// If the result of pg_try_advisory_lock becomes ambiguous after PostgreSQL has
// taken the session lock, the connection must be discarded rather than pooled.
// The direct unlock below observes the session state from the next pooled
// connection and fails if the claimed connection was returned for reuse.
func TestAmbiguousAssemblyClaimDiscardsConnection(t *testing.T) {
	pgtest.SkipSQLite(t, "uses StorePool raw SQL to force an ambiguous assembly claim")
	t.Parallel()
	s := openAssemblyStore(t, 2)
	ctx := context.Background()
	u := mustUser(t, s, "+15559100029")
	ambiguous := errors.New("test ambiguous claim result")
	var fileID int64
	store.SetAssemblyClaimScanHook(s, func(id int64, try func() (bool, error)) (bool, error) {
		fileID = id
		acquired, err := try()
		if err != nil {
			return acquired, err
		}
		return acquired, ambiguous
	})
	defer store.SetAssemblyClaimScanHook(s, nil)

	_, err := s.AllocateAndCompleteFile(ctx, u.ID, 1, "application/octet-stream", "ambiguous.bin", bigQuota, nil, func(store.File) error {
		return errors.New("assembly callback ran after ambiguous claim")
	})
	if !errors.Is(err, ambiguous) {
		t.Fatalf("ambiguous claim: want sentinel error, got %v", err)
	}
	if fileID == 0 {
		t.Fatal("ambiguous claim hook did not observe a file id")
	}

	conn, err := store.StorePool(s).Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire probe connection: %v", err)
	}
	var unlocked bool
	if err := conn.QueryRow(ctx, `SELECT pg_advisory_unlock($1)`, -fileID).Scan(&unlocked); err != nil {
		conn.Release()
		t.Fatalf("probe advisory unlock: %v", err)
	}
	conn.Release()
	if unlocked {
		t.Fatalf("ambiguous claim for file %d remained held on a pooled connection", fileID)
	}
}

// The SQLite delete path still depends on PollIDsForMessageCopies.
// Set the same tombstones directly for these download visibility fixtures.
func revokeDownloadSource(t *testing.T, s *store.Store, message store.Message, both bool) {
	t.Helper()
	ctx := t.Context()
	if store.StoreIsSQLiteForTest(s) {
		if both {
			if err := store.SetMessageDeleted(ctx, s, message.OwnerID, message.LocalID); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.SetMessageDeleted(ctx, s, message.PeerID, message.PeerLocalID); err != nil {
			t.Fatal(err)
		}
		return
	}
	owner, local := message.PeerID, message.PeerLocalID
	if both {
		owner, local = message.OwnerID, message.LocalID
	}
	if _, err := s.DeleteMessages(ctx, owner, []int64{local}, both); err != nil {
		t.Fatalf("delete download source: %v", err)
	}
}

// The gate: every rejection is the identical ErrFileNotFound, so a caller
// cannot tell an absent id from a wrong hash from a file that is not theirs.
func TestFileForDownloadGate(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	a := mustUser(t, s, "+15559100031")
	b := mustUser(t, s, "+15559100032")
	stranger := mustUser(t, s, "+15559100033")

	f := allocate(t, s, a.ID, 11)
	if err := s.MarkFileStored(ctx, f.ID); err != nil {
		t.Fatalf("mark stored: %v", err)
	}
	sender, _, _, _, err := s.SendMessage(ctx, a.ID, b.ID, "here", 1, f.ID, 0) //nolint:dogsled // only the stored message is needed here
	if err != nil {
		t.Fatalf("send: %v", err)
	}

	got, err := s.FileForDownload(ctx, f.ID, f.AccessHash, a.ID)
	if err != nil {
		t.Fatalf("owner download: %v", err)
	}
	if got.ID != f.ID || got.AccessHash != f.AccessHash || !got.Stored {
		t.Fatalf("downloaded row wrong: %+v", got)
	}
	if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, b.ID); err != nil {
		t.Fatalf("recipient download: %v", err)
	}

	if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash+1, a.ID); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("wrong hash: want ErrFileNotFound, got %v", err)
	}
	if _, err := s.FileForDownload(ctx, f.ID+(1<<40), f.AccessHash, a.ID); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("absent id: want ErrFileNotFound, got %v", err)
	}
	if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, stranger.ID); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("stranger: want ErrFileNotFound, got %v", err)
	}

	// Soft-deleting the message revokes retrieval on both sides.
	revokeDownloadSource(t, s, sender, true)
	if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, a.ID); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("after delete, sender: want ErrFileNotFound, got %v", err)
	}
	if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, b.ID); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("after delete, recipient: want ErrFileNotFound, got %v", err)
	}
}

func TestLegacyCustomEmojiEntityDoesNotGrantPlainFileDownload(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	alice := mustUser(t, s, "+15559100034")
	sender := mustUser(t, s, "+15559100035")
	recipient := mustUser(t, s, "+15559100036")

	f := allocate(t, s, alice.ID, 11)
	if err := s.MarkFileStored(ctx, f.ID); err != nil {
		t.Fatalf("mark stored: %v", err)
	}
	original, _, _, _, err := s.SendMessage(ctx, alice.ID, sender.ID, "photo", 1, f.ID, 0) //nolint:dogsled // only message row needed
	if err != nil {
		t.Fatalf("send original file: %v", err)
	}
	if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, sender.ID); err != nil {
		t.Fatalf("recipient download before revocation: %v", err)
	}

	legacy, _, _, _, err := s.SendMessage(ctx, sender.ID, recipient.ID, "x", 2, 0, 0) //nolint:dogsled // only message row needed
	if err != nil {
		t.Fatalf("send legacy message: %v", err)
	}
	encoded, err := store.EncodeMessageEntities([]store.PollDescriptionEntity{{
		Type: store.PollDescriptionEntityCustomEmoji, Offset: 0, Length: 1, Argument: f.ID,
	}})
	if err != nil {
		t.Fatalf("encode legacy custom emoji entity: %v", err)
	}
	result, err := store.StoreDBTXForTest(s).Exec(ctx,
		`UPDATE messages SET entities = $1 WHERE owner_id = $2 AND local_id = $3`,
		encoded, sender.ID, legacy.LocalID,
	)
	if err != nil {
		t.Fatalf("insert legacy entity row: %v", err)
	}
	if result.RowsAffected() != 1 {
		t.Fatalf("legacy entity update affected %d rows, want 1", result.RowsAffected())
	}

	revokeDownloadSource(t, s, original, true)
	if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, sender.ID); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("legacy entity after revocation: want ErrFileNotFound, got %v", err)
	}
}

func TestLegacyChannelCustomEmojiEntityDoesNotGrantPlainFileDownload(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	alice := mustUser(t, s, "+15559100065")
	sender := mustUser(t, s, "+15559100066")
	member := mustUser(t, s, "+15559100067")

	f := allocate(t, s, alice.ID, 11)
	if err := s.MarkFileStored(ctx, f.ID); err != nil {
		t.Fatalf("mark stored: %v", err)
	}
	original, _, _, _, err := s.SendMessage(ctx, alice.ID, sender.ID, "photo", 1, f.ID, 0) //nolint:dogsled // only message row needed
	if err != nil {
		t.Fatalf("send original file: %v", err)
	}

	channel, _, err := store.SeedChannelWithMember(ctx, s, sender.ID, member.ID)
	if err != nil {
		t.Fatalf("seed channel: %v", err)
	}
	post, _, _, err := s.PostChannelMessageAs(ctx, channel.ID, sender.ID, "x", 0, nil, 0)
	if err != nil {
		t.Fatalf("send channel post: %v", err)
	}
	encoded, err := store.EncodeMessageEntities([]store.PollDescriptionEntity{{
		Type: store.PollDescriptionEntityCustomEmoji, Offset: 0, Length: 1, Argument: f.ID,
	}})
	if err != nil {
		t.Fatalf("encode legacy custom emoji entity: %v", err)
	}
	result, err := store.StoreDBTXForTest(s).Exec(ctx,
		`UPDATE channel_messages SET entities = $1 WHERE channel_id = $2 AND local_id = $3`,
		encoded, channel.ID, post.LocalID,
	)
	if err != nil {
		t.Fatalf("insert legacy channel entity row: %v", err)
	}
	if result.RowsAffected() != 1 {
		t.Fatalf("legacy channel entity update affected %d rows, want 1", result.RowsAffected())
	}

	revokeDownloadSource(t, s, original, true)
	for _, viewer := range []struct {
		name string
		id   int64
	}{{name: "sender", id: sender.ID}, {name: "second channel member", id: member.ID}} {
		if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, viewer.id); !errors.Is(err, store.ErrFileNotFound) {
			t.Errorf("legacy channel entity after revocation for %s: want ErrFileNotFound, got %v", viewer.name, err)
		}
	}
}

func TestFileForDownloadRejectsUnstoredFile(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	a := mustUser(t, s, "+15559100041")
	b := mustUser(t, s, "+15559100042")

	f := allocate(t, s, a.ID, 11)
	if _, _, _, _, err := s.SendMessage(ctx, a.ID, b.ID, "here", 1, f.ID, 0); err != nil {
		t.Fatalf("send: %v", err)
	}
	if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, a.ID); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("unstored file: want ErrFileNotFound, got %v", err)
	}
}

func TestFilesByIDsReturnsOnlyStored(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	u := mustUser(t, s, "+15559100051")

	stored := allocate(t, s, u.ID, 11)
	unstored := allocate(t, s, u.ID, 12)
	if err := s.MarkFileStored(ctx, stored.ID); err != nil {
		t.Fatalf("mark stored: %v", err)
	}

	got, err := s.FilesByIDs(ctx, []int64{stored.ID, unstored.ID, stored.ID + (1 << 40)})
	if err != nil {
		t.Fatalf("files by ids: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d files, want only the stored one: %+v", len(got), got)
	}
	if got[stored.ID].Size != 11 || !got[stored.ID].Stored {
		t.Fatalf("stored file wrong: %+v", got[stored.ID])
	}

	empty, err := s.FilesByIDs(ctx, nil)
	if err != nil {
		t.Fatalf("files by nil ids: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("nil ids = %+v, want an empty non-nil map", empty)
	}
}

// The channel branch of the gate: membership entitles, and a ban, a
// non-membership and a soft-deleted post all revoke — as the same
// ErrFileNotFound the 1:1 branch returns.
func TestFileForDownloadChannelMember(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15559100061")
	member := mustUser(t, s, "+15559100062")
	stranger := mustUser(t, s, "+15559100063")

	f := allocate(t, s, creator.ID, 11)
	if err := s.MarkFileStored(ctx, f.ID); err != nil {
		t.Fatalf("mark stored: %v", err)
	}
	channelID, localID, err := store.SeedChannelPost(ctx, s, creator.ID, member.ID, f.ID)
	if err != nil {
		t.Fatalf("seed channel post: %v", err)
	}

	got, err := s.FileForDownload(ctx, f.ID, f.AccessHash, member.ID)
	if err != nil {
		t.Fatalf("member download: %v", err)
	}
	if got.ID != f.ID || !got.Stored {
		t.Fatalf("downloaded row wrong: %+v", got)
	}
	if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, stranger.ID); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("non-member: want ErrFileNotFound, got %v", err)
	}

	// Membership of SOME channel is not membership of the posting one. Without
	// cp.channel_id = cm.channel_id in the join, outsider — a member of a
	// different channel and of nothing else — reads this channel's file.
	outsider := mustUser(t, s, "+15559100064")
	other := allocate(t, s, creator.ID, 11)
	if _, _, err := store.SeedChannelPost(ctx, s, creator.ID, outsider.ID, other.ID); err != nil {
		t.Fatalf("seed second channel: %v", err)
	}
	if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, outsider.ID); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("member of another channel: want ErrFileNotFound, got %v", err)
	}

	// Membership entitles to the files a post in that channel carries, not to
	// every stored file: without cm.file_id = f.id, orphan — stored and posted
	// nowhere — is readable by any member of any channel.
	orphan := allocate(t, s, creator.ID, 11)
	if err := s.MarkFileStored(ctx, orphan.ID); err != nil {
		t.Fatalf("mark orphan stored: %v", err)
	}
	if _, err := s.FileForDownload(ctx, orphan.ID, orphan.AccessHash, member.ID); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("file with no channel post: want ErrFileNotFound, got %v", err)
	}

	// A live ban revokes, and lifting it restores.
	future := time.Now().Add(time.Hour)
	if err := store.SetChannelBan(ctx, s, channelID, member.ID, &future); err != nil {
		t.Fatalf("ban: %v", err)
	}
	if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, member.ID); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("banned member: want ErrFileNotFound, got %v", err)
	}
	if err := store.SetChannelBan(ctx, s, channelID, member.ID, nil); err != nil {
		t.Fatalf("unban: %v", err)
	}
	if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, member.ID); err != nil {
		t.Fatalf("after unban: %v", err)
	}

	// A lapsed ban is not a ban.
	past := time.Now().Add(-time.Hour)
	if err := store.SetChannelBan(ctx, s, channelID, member.ID, &past); err != nil {
		t.Fatalf("lapsed ban: %v", err)
	}
	if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, member.ID); err != nil {
		t.Fatalf("lapsed ban: %v", err)
	}

	// Soft-deleting the post revokes retrieval, as it does on the 1:1 branch.
	if err := store.SetChannelPostDeleted(ctx, s, channelID, localID); err != nil {
		t.Fatalf("delete post: %v", err)
	}
	if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, member.ID); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("deleted post: want ErrFileNotFound, got %v", err)
	}
}

func TestDeletedCreatorChannelAttachment(t *testing.T) {
	t.Parallel()
	ctx, s := t.Context(), open(t)
	creator := mustUser(t, s, "+15551509361")
	admin := mustUser(t, s, "+15551509362")
	photo, err := s.AllocateFile(ctx, admin.ID, 8, "image/jpeg", "photo.jpg", bigQuota)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreDBTXForTest(s).Exec(ctx, `
		INSERT INTO photo_derivatives (file_id, m_width, m_height, m_size, m_bytes, stripped)
		VALUES ($1, 320, 240, 7, $2, $3)`, photo.ID, []byte("preview"), []byte{1, 1, 1}); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreExecDialectSQLForTest(ctx, s,
		`UPDATE files SET stored = true, media_kind = 'photo', width = 640, height = 480,
		 subtype_rights = ARRAY['send_photos']::text[] WHERE id = $1`,
		`UPDATE files SET stored = 1, media_kind = 'photo', width = 640, height = 480,
		 subtype_rights = '["send_photos"]' WHERE id = ?1`, photo.ID); err != nil {
		t.Fatal(err)
	}
	ch, _, err := store.SeedChannelWithMember(ctx, s, creator.ID, admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetChannelRoleWithRights(ctx, ch.ID, creator.ID, admin.ID, 1, true); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.PostChannelMessage(ctx, ch.ID, admin.ID, "photo", 1, &photo.ID, 0); err != nil {
		t.Fatal(err)
	}
	check := func(viewer int64, want error) {
		t.Helper()
		// FileForDownload is pending on SQLite. Both thumbnail reads run on both databases.
		if !store.StoreIsSQLiteForTest(s) {
			if _, err := s.FileForDownload(ctx, photo.ID, photo.AccessHash, viewer); !errors.Is(err, want) {
				t.Errorf("viewer %d attachment = %v, want %v", viewer, err, want)
			}
		}
		if _, err := s.PhotoDerivativeForDownload(ctx, photo.ID, photo.AccessHash, viewer); !errors.Is(err, want) {
			t.Errorf("viewer %d preview = %v, want %v", viewer, err, want)
		}
		if _, err := s.PhotoDerivativeChunkForDownload(ctx, photo.ID, photo.AccessHash, viewer, 0, 7); !errors.Is(err, want) {
			t.Errorf("viewer %d bytes = %v, want %v", viewer, err, want)
		}
	}
	check(creator.ID, nil)
	tombstoneUser(t, s, creator.ID)
	check(creator.ID, store.ErrFileNotFound)
	check(admin.ID, nil)
}
