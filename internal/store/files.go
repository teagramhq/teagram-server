package store

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

// FileKind is the stored media classification.
type FileKind string

const (
	FileKindDocument FileKind = "document"
	FileKindPhoto    FileKind = "photo"
)

// PhotoDimensions are the validated top-level JPEG dimensions persisted with
// a photo's file row.
type PhotoDimensions struct {
	Width  int32
	Height int32
}

// PhotoDerivativeInput is the bounded worker output staged with a photo, or
// with a document as its preview. m_bytes stays out of hydrated messages and is
// written only with publication.
type PhotoDerivativeInput struct {
	MWidth   int32
	MHeight  int32
	MBytes   []byte
	Stripped []byte
}

// PhotoAssembly is the validated original's dimensions and optional previews.
// A nil Derivatives value publishes an original-only photo.
type PhotoAssembly struct {
	Dimensions    PhotoDimensions
	ContentSHA256 []byte
	Derivatives   *PhotoDerivativeInput
}

const PhotoDerivativeQuotaHeadroom int64 = 65_536 + 2_048

// MaxUploadGrantsPerAccount bounds the number of unsent media files an account
// may hold at once.
const MaxUploadGrantsPerAccount = 100

const uploadGrantCleanupTimeout = 5 * time.Second

// PhotoDerivatives are the immutable preview metadata published with a photo.
// MSize is zero when the row carries only the stripped preview. m_bytes is
// deliberately not hydrated onto messages.
type PhotoDerivatives struct {
	MWidth   int
	MHeight  int
	MSize    int
	Stripped []byte
}

// File is a stored uploaded file. AccessHash is 64 random bits drawn per row;
// it is deliberately not the peer access_hash placeholder (access_hash ==
// user_id), which is satisfiable by construction.
type File struct {
	ID               int64
	UploaderID       int64
	AccessHash       int64
	Size             int64
	MimeType         string
	FileName         string
	Kind             FileKind
	Width            int
	Height           int
	SubtypeRights    []string // nil means unknown; a non-nil empty slice means known generic.
	Attributes       *DocumentAttributes
	Stored           bool
	Date             time.Time
	ContentSHA256    []byte
	PhotoDerivatives *PhotoDerivatives
}

// ErrStorageQuota is returned when a new file would take an account past its
// total stored-bytes cap.
var ErrStorageQuota = errors.New("storage quota exceeded")

// ErrFileNotFound is returned by the download lookups for every rejection: an
// id that does not exist, a wrong access hash, a file whose bytes were never
// stored, a caller who owns no live message referencing it, and on the gallery
// lane a file that is not this owner's live gallery entry or a viewer the owner
// blocked. They are one error on purpose — see the queries' comments.
var ErrFileNotFound = errors.New("file not found")

// ErrFileMissing is returned when a message would reference a files row that is
// not there to lock. It is separate from ErrFileNotFound because it is not a
// download rejection and answers nothing about a file the caller was not
// already holding: both paths that reach it arrive carrying a file id read off
// the caller's own upload or off a message the caller owns.
var ErrFileMissing = errors.New("referenced file is missing")

// ErrInvalidPhotoDimensions reports dimensions outside the supported photo
// bounds. Store checks them before publishing stored=true, and the database
// constraint enforces them again at commit.
var ErrInvalidPhotoDimensions = errors.New("invalid photo dimensions")

// ErrUploadGrantLimit is returned when an account already has the maximum
// number of unexpired uploadMedia grants.
var ErrUploadGrantLimit = errors.New("upload grant limit exceeded")

func fileFromRow(r db.File) (File, error) {
	file := fileFromColumns(r.ID, r.UploaderID, r.AccessHash, r.Size, r.MimeType, r.FileName,
		r.MediaKind, r.Width, r.Height, r.SubtypeRights, r.Stored, r.Date, r.ContentSha256)
	if len(r.DocumentAttributes) > 0 {
		file.Attributes = new(DocumentAttributes)
		if err := json.Unmarshal(r.DocumentAttributes, file.Attributes); err != nil {
			return File{}, fmt.Errorf("file %d: decode document attributes: %w", r.ID, err)
		}
	}
	return file, nil
}

func fileFromColumns(
	id, uploaderID, accessHash, size int64,
	mimeType, fileName, mediaKind string,
	widthValue, heightValue *int32,
	subtypeRights []string,
	stored bool,
	date pgtype.Timestamptz,
	contentSHA256 []byte,
) File {
	var width, height int
	if widthValue != nil {
		width = int(*widthValue)
	}
	if heightValue != nil {
		height = int(*heightValue)
	}
	return File{
		ID:            id,
		UploaderID:    uploaderID,
		AccessHash:    accessHash,
		Size:          size,
		MimeType:      mimeType,
		FileName:      fileName,
		Kind:          FileKind(mediaKind),
		Width:         width,
		Height:        height,
		SubtypeRights: subtypeRights,
		Stored:        stored,
		Date:          date.Time,
		ContentSHA256: contentSHA256,
	}
}

func photoDerivativesFromRow(mWidth, mHeight, mSize *int32, stripped []byte) *PhotoDerivatives {
	derivatives := &PhotoDerivatives{Stripped: stripped}
	if mWidth != nil {
		derivatives.MWidth = int(*mWidth)
	}
	if mHeight != nil {
		derivatives.MHeight = int(*mHeight)
	}
	if mSize != nil {
		derivatives.MSize = int(*mSize)
	}
	return derivatives
}

func filesByIDs(ctx context.Context, q Querier, ids []int64) (map[int64]File, error) {
	files := make(map[int64]File, len(ids))
	if len(ids) == 0 {
		return files, nil
	}
	rows, err := q.FilesByIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("files by ids: %w", err)
	}
	for _, row := range rows {
		file, err := fileFromRow(row)
		if err != nil {
			return nil, err
		}
		files[row.ID] = file
	}
	if err := attachDerivatives(ctx, q, ids, files); err != nil {
		return nil, err
	}
	return files, nil
}

// attachDerivatives adds preview metadata to the files already in the map.
func attachDerivatives(ctx context.Context, q Querier, ids []int64, files map[int64]File) error {
	rows, err := q.PhotoDerivativesByFileIDs(ctx, ids)
	if err != nil {
		return fmt.Errorf("photo derivatives by file ids: %w", err)
	}
	for _, row := range rows {
		file, ok := files[row.FileID]
		if !ok {
			continue
		}
		file.PhotoDerivatives = photoDerivativesFromRow(row.MWidth, row.MHeight, row.MSize, row.Stripped)
		files[row.FileID] = file
	}
	return nil
}

// newAccessHash draws a file's 64-bit access hash. It fails closed: a
// crypto/rand error is returned, never swallowed and never replaced with a
// fallback draw, and 0 is redrawn because it is the "no access hash" sentinel
// on the wire. The redraw is bounded so a broken RNG is an error rather than a
// spin — at 64 random bits, eight consecutive zero draws is not chance.
func newAccessHash() (int64, error) {
	var buf [8]byte
	for range 8 {
		if _, err := rand.Read(buf[:]); err != nil {
			return 0, fmt.Errorf("access hash: %w", err)
		}
		if h := int64(binary.BigEndian.Uint64(buf[:])); h != 0 { //nolint:gosec // G115: opaque 64-bit reinterpretation, sign irrelevant
			return h, nil
		}
	}
	return 0, errors.New("access hash: rand returned zero repeatedly")
}

// AllocateFile reserves a files row for an upload the caller is about to store,
// enforcing maxUserBytes over that account's existing files. The row is created
// with stored = false: the bytes are written to the blob store afterwards and
// MarkFileStored flips it, so a crashed assembly leaves an unreachable row
// rather than a file id that serves whatever is at its key. Assembly callers
// must use AllocateAndCompleteFile, which holds its claim before this row is
// visible to the eraser.
//
// Lock: one advisory lock on uploaderID and no other lock of any kind, so two
// concurrent allocations for one account cannot both read a sum under the cap
// and both commit, and this transaction cannot be part of a lock cycle. Same
// reasoning as SaveUploadPart.
func (s *Store) AllocateFile(ctx context.Context, uploaderID, size int64, mimeType, fileName string, maxUserBytes int64) (File, error) {
	if size <= 0 {
		return File{}, fmt.Errorf("allocate file: size %d is not positive", size)
	}
	unlockFileIDReservation, err := s.lockFileIDReservation(ctx)
	if err != nil {
		return File{}, err
	}
	defer unlockFileIDReservation()
	tx, err := s.begin(ctx)
	if err != nil {
		return File{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit

	file, err := allocateFileTx(ctx, s.lockerForUse(), tx, s.queriesForTx(tx), uploaderID, size, mimeType, fileName, maxUserBytes, nil, nil, false, 0)
	if err != nil {
		return File{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return File{}, fmt.Errorf("commit: %w", err)
	}
	unlockFileIDReservation()
	return file, nil
}

// AllocateAndCompleteFile allocates a not-stored row and assembles it under a
// claim that the eraser cannot mistake for an abandoned row. The claim is a
// session advisory lock on the same connection as both transactions and stays
// held through Put and MarkFileStored's commit. SQLite reserves the next
// AUTOINCREMENT id and takes its claim before admitting the allocation write;
// Postgres takes the sequence-assigned id's claim before allocation commits. A
// crashed process loses the connection and therefore the claim, leaving the row
// reclaimable without an expiry policy.
//
// subtypeRights is persisted with the inserted row. Nil means unknown, and a
// non-nil empty slice means known generic; the classification is never updated
// after insertion. attributes is persisted alongside it under the same rule,
// and nil means the sender declared none.
//
// Lock order. Allocation takes the uploader advisory lock first, then the
// assembly claim, and commits before taking the files row's shared lock. A
// reference writer takes its chat row and owner advisory locks before that
// shared files-row lock. The eraser takes the files row exclusively with
// SKIP LOCKED and only then tries the assembly claim without waiting. The
// eraser therefore cannot form a cycle with assembly or a reference writer,
// including when it gets the row before assembly takes its shared hold.
func (s *Store) AllocateAndCompleteFile(
	ctx context.Context,
	uploaderID, size int64,
	mimeType, fileName string,
	maxUserBytes int64,
	subtypeRights []string,
	attributes *DocumentAttributes,
	put func(File) error,
) (file File, err error) {
	return s.allocateAndCompleteDocumentFile(ctx, uploaderID, size, mimeType, fileName, maxUserBytes, subtypeRights, attributes, 0, nil, put)
}

// AllocateAndCompleteFileWithUploadGrant assembles a document and records its
// unexpired uploadMedia grant in the same transaction that marks the file
// stored. A limit refusal leaves the allocated file unstored and unreachable.
func (s *Store) AllocateAndCompleteFileWithUploadGrant(
	ctx context.Context,
	uploaderID, size int64,
	mimeType, fileName string,
	maxUserBytes int64,
	subtypeRights []string,
	attributes *DocumentAttributes,
	grantTTL time.Duration,
	put func(File) error,
) (File, error) {
	if grantTTL <= 0 {
		return File{}, errors.New("upload grant TTL must be positive")
	}
	return s.allocateAndCompleteDocumentFile(ctx, uploaderID, size, mimeType, fileName, maxUserBytes, subtypeRights, attributes, grantTTL, nil, put)
}

// AllocateAndCompleteDocumentFileWithPreview assembles a document and publishes
// its preview in the transaction that marks it stored, with an upload grant when
// grantTTL is positive. The preview never decides the upload: one that does not
// fit the quota, or that the schema rejects, is dropped.
func (s *Store) AllocateAndCompleteDocumentFileWithPreview(
	ctx context.Context,
	uploaderID, size int64,
	mimeType, fileName string,
	maxUserBytes int64,
	subtypeRights []string,
	attributes *DocumentAttributes,
	grantTTL time.Duration,
	preview *PhotoDerivativeInput,
	put func(File) error,
) (File, error) {
	if grantTTL < 0 {
		return File{}, errors.New("upload grant TTL must not be negative")
	}
	return s.allocateAndCompleteDocumentFile(ctx, uploaderID, size, mimeType, fileName, maxUserBytes, subtypeRights, attributes, grantTTL, preview, put)
}

func (s *Store) allocateAndCompleteDocumentFile(
	ctx context.Context,
	uploaderID, size int64,
	mimeType, fileName string,
	maxUserBytes int64,
	subtypeRights []string,
	attributes *DocumentAttributes,
	grantTTL time.Duration,
	preview *PhotoDerivativeInput,
	put func(File) error,
) (file File, err error) {
	var assemble func(File) (PhotoDimensions, error)
	if put != nil {
		assemble = func(file File) (PhotoDimensions, error) {
			return PhotoDimensions{}, put(file)
		}
	}
	var assemblePhoto func(File) (PhotoAssembly, error)
	if assemble != nil {
		assemblePhoto = func(file File) (PhotoAssembly, error) {
			dimensions, err := assemble(file)
			return PhotoAssembly{Dimensions: dimensions, Derivatives: preview}, err
		}
	}
	return s.allocateAndCompleteFile(ctx, uploaderID, size, mimeType, fileName, maxUserBytes, subtypeRights, attributes, false, assemblePhoto, nil, grantTTL)
}

// AllocateAndCompletePhotoFile assembles a validated JPEG and atomically
// publishes its photo metadata with the stored flag. Failed assemblies retain
// the default, unreachable document row so the existing eraser can reclaim it.
// assemble returns dimensions only after validating the exact bytes it stored.
func (s *Store) AllocateAndCompletePhotoFile(
	ctx context.Context,
	uploaderID, size int64,
	mimeType, fileName string,
	maxUserBytes int64,
	assemble func(File) (PhotoDimensions, error),
) (File, error) {
	var assemblePhoto func(File) (PhotoAssembly, error)
	if assemble != nil {
		assemblePhoto = func(file File) (PhotoAssembly, error) {
			dimensions, err := assemble(file)
			return PhotoAssembly{Dimensions: dimensions}, err
		}
	}
	return s.allocateAndCompletePhotoFile(ctx, uploaderID, size, mimeType, fileName, maxUserBytes, assemblePhoto, nil, 0)
}

// AllocateAndCompletePhotoFileWithDerivatives publishes the original and a
// validated candidate derivative row in one stored=true transaction. A
// derivative insert rejected by the database falls back to original-only.
func (s *Store) AllocateAndCompletePhotoFileWithDerivatives(
	ctx context.Context,
	uploaderID, size int64,
	mimeType, fileName string,
	maxUserBytes int64,
	assemble func(File) (PhotoAssembly, error),
) (File, bool, error) {
	var derivativesStored bool
	file, err := s.allocateAndCompletePhotoFile(ctx, uploaderID, size, mimeType, fileName, maxUserBytes, assemble, &derivativesStored, 0)
	return file, derivativesStored, err
}

// AllocateAndCompletePhotoFileWithDerivativesAndUploadGrant publishes the
// validated photo, optional derivatives, stored flag and upload grant in one
// transaction.
func (s *Store) AllocateAndCompletePhotoFileWithDerivativesAndUploadGrant(
	ctx context.Context,
	uploaderID, size int64,
	mimeType, fileName string,
	maxUserBytes int64,
	grantTTL time.Duration,
	assemble func(File) (PhotoAssembly, error),
) (File, bool, error) {
	if grantTTL <= 0 {
		return File{}, false, errors.New("upload grant TTL must be positive")
	}
	var derivativesStored bool
	file, err := s.allocateAndCompletePhotoFile(ctx, uploaderID, size, mimeType, fileName, maxUserBytes, assemble, &derivativesStored, grantTTL)
	return file, derivativesStored, err
}

func (s *Store) allocateAndCompletePhotoFile(
	ctx context.Context,
	uploaderID, size int64,
	mimeType, fileName string,
	maxUserBytes int64,
	assemble func(File) (PhotoAssembly, error),
	derivativesStored *bool,
	grantTTL time.Duration,
) (File, error) {
	return s.allocateAndCompleteFile(ctx, uploaderID, size, mimeType, fileName, maxUserBytes, nil, nil, true, assemble, derivativesStored, grantTTL)
}

func validPhotoDimensions(dimensions PhotoDimensions) bool {
	width, height := dimensions.Width, dimensions.Height
	if width < 1 || width > 10000 || height < 1 || height > 10000 || width+height > 10000 {
		return false
	}
	longSide, shortSide := width, height
	if height > width {
		longSide, shortSide = height, width
	}
	return longSide <= shortSide*20 && int64(width)*int64(height) <= 16777216
}

func (s *Store) allocateAndCompleteFile(
	ctx context.Context,
	uploaderID, size int64,
	mimeType, fileName string,
	maxUserBytes int64,
	subtypeRights []string,
	attributes *DocumentAttributes,
	photo bool,
	assemble func(File) (PhotoAssembly, error),
	derivativesStored *bool,
	grantTTL time.Duration,
) (file File, err error) {
	if size <= 0 {
		return File{}, fmt.Errorf("allocate file: size %d is not positive", size)
	}
	if assemble == nil {
		return File{}, errors.New("allocate file: nil assembly callback")
	}
	select {
	case s.assemblySlots <- struct{}{}:
	case <-ctx.Done():
		return File{}, fmt.Errorf("allocate file: wait for assembly slot: %w", ctx.Err())
	}
	slotReleased := false
	releaseSlot := func() {
		if slotReleased {
			return
		}
		slotReleased = true
		<-s.assemblySlots
	}
	defer releaseSlot()

	conn, err := s.acquire(ctx)
	if err != nil {
		return File{}, fmt.Errorf("allocate file: acquire connection: %w", err)
	}
	claim := fileAssemblyClaim{
		conn:        conn,
		locker:      s.lockerForUse(),
		scan:        s.assemblyClaimScanHook,
		unlockHook:  s.assemblyClaimUnlockHook,
		discardHook: s.assemblyClaimDiscardHook,
	}
	var allocatedFileID int64
	defer func() {
		// The claim cleanup may have to wait for a database operation or discard
		// a wedged session. Free the assembly slot first so request traffic and
		// another assembly are never queued behind that cleanup.
		releaseSlot()
		if allocatedFileID != 0 && errors.Is(err, ErrUploadGrantLimit) {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), uploadGrantCleanupTimeout)
			cleanupErr := s.cleanupUploadGrantCandidate(cleanupCtx, conn, allocatedFileID)
			cancel()
			if cleanupErr != nil {
				file = File{}
				err = fmt.Errorf("clean up cap-refused upload %d: %w", allocatedFileID, cleanupErr)
			}
		}
		if releaseErr := claim.release(); releaseErr != nil {
			if err == nil {
				s.log.Warn("file assembly claim release failed after successful upload",
					"lock_key", fileAssemblyLockKey(file.ID), "owner_id", uploaderID, "file_id", file.ID, "err", releaseErr)
				return
			}
			err = fmt.Errorf("%w; %w", err, releaseErr)
		}
	}()

	if err = func() error {
		tx, reservedFileID, unlockFileIDReservation, err := s.beginAssemblyFileAllocation(ctx, conn, &claim)
		if err != nil {
			return fmt.Errorf("allocate file: begin: %w", err)
		}
		defer unlockFileIDReservation()
		defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit

		file, err = allocateFileTx(ctx, s.lockerForUse(), tx, s.queriesForTx(tx), uploaderID, size, mimeType, fileName, maxUserBytes, subtypeRights, attributes, photo, grantTTL)
		if err != nil {
			return err
		}
		if reservedFileID != 0 && file.ID != reservedFileID {
			return fmt.Errorf("allocate file: reserved id %d but inserted id %d", reservedFileID, file.ID)
		}
		allocatedFileID = file.ID
		if reservedFileID == 0 {
			if err := claim.acquire(ctx, file.ID); err != nil {
				return err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("allocate file: commit: %w", err)
		}
		unlockFileIDReservation()
		return nil
	}(); err != nil {
		return File{}, err
	}

	if s.assemblyClaimHook != nil {
		s.assemblyClaimHook(file.ID)
	}

	tx, err := beginWith(ctx, conn)
	if err != nil {
		return File{}, fmt.Errorf("complete file assembly: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit

	qtx := s.queriesForTx(tx)
	if err := lockFileRefs(ctx, qtx, file.ID); err != nil {
		return File{}, err
	}
	assembly, err := assemble(file)
	if err != nil {
		return File{}, err
	}
	dimensions := assembly.Dimensions
	if photo && !validPhotoDimensions(dimensions) {
		return File{}, ErrInvalidPhotoDimensions
	}
	if photo && grantTTL > 0 && len(assembly.ContentSHA256) != 32 {
		return File{}, errors.New("photo upload grant requires a SHA-256 content digest")
	}
	if !photo && assembly.Derivatives != nil {
		// The blob put ran without the owner's lock, so other uploads may have
		// filled the quota since this one was allocated. The lock is held to
		// commit, and the sum already counts this file.
		if err := lockOwnersWith(s.lockerForUse(), ctx, tx, uploaderID); err != nil {
			return File{}, fmt.Errorf("lock document preview owner: %w", err)
		}
		used, err := qtx.UserStoredBytes(ctx, uploaderID)
		if err != nil {
			return File{}, fmt.Errorf("user stored bytes: %w", err)
		}
		if !previewRoom(0, used, maxUserBytes) {
			assembly.Derivatives = nil
		}
	}
	derivativesInserted := false
	if assembly.Derivatives != nil && validDerivativeInput(assembly.Derivatives, photo) {
		if _, err := tx.Exec(ctx, "SAVEPOINT photo_derivative_write"); err != nil {
			return File{}, fmt.Errorf("save photo derivative savepoint: %w", err)
		}
		derivative := assembly.Derivatives
		var mWidth, mHeight, mSize *int32
		var mBytes []byte
		if len(derivative.MBytes) != 0 {
			mWidth = &derivative.MWidth
			mHeight = &derivative.MHeight
			size := int32(len(derivative.MBytes)) //nolint:gosec // G115: validDerivativeInput caps this at 65,536 bytes.
			mSize = &size
			mBytes = derivative.MBytes
		}
		writeErr := qtx.InsertPhotoDerivative(ctx, db.InsertPhotoDerivativeParams{
			FileID: file.ID, MWidth: mWidth, MHeight: mHeight, MSize: mSize, MBytes: mBytes, Stripped: derivative.Stripped,
		})
		if writeErr != nil {
			s.log.Error("photo derivative insert rejected", "file_id", file.ID, "err", writeErr)
			if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT photo_derivative_write"); err != nil {
				return File{}, fmt.Errorf("rollback rejected photo derivative: %w", err)
			}
			if _, err := tx.Exec(ctx, "RELEASE SAVEPOINT photo_derivative_write"); err != nil {
				return File{}, fmt.Errorf("release rejected photo derivative savepoint: %w", err)
			}
		} else {
			if _, err := tx.Exec(ctx, "RELEASE SAVEPOINT photo_derivative_write"); err != nil {
				return File{}, fmt.Errorf("release photo derivative savepoint: %w", err)
			}
			derivativesInserted = true
		}
	}
	if grantTTL > 0 {
		// Serialize only the final cap check and insertion, after the blob put.
		// This holds the owner's existing advisory lock briefly while the file
		// row is shared-locked. Reference writers use the same shared file lock,
		// so they can finish and release the owner lock; erasure does not wait on
		// the owner lock.
		if err := lockOwnersWith(s.lockerForUse(), ctx, tx, uploaderID); err != nil {
			return File{}, fmt.Errorf("lock upload grant owner: %w", err)
		}
		if err := checkUploadGrantSlot(ctx, qtx, uploaderID, grantTTL); err != nil {
			return File{}, err
		}
		if err := qtx.InsertFileUploadGrant(ctx, db.InsertFileUploadGrantParams{FileID: file.ID, OwnerID: uploaderID}); err != nil {
			return File{}, fmt.Errorf("insert upload grant: %w", err)
		}
	}

	var n int64
	if photo {
		n, err = qtx.MarkPhotoFileStored(ctx, db.MarkPhotoFileStoredParams{
			ID:            file.ID,
			Width:         &dimensions.Width,
			Height:        &dimensions.Height,
			ContentSha256: assembly.ContentSHA256,
		})
	} else {
		n, err = qtx.MarkFileStored(ctx, file.ID)
	}
	if err != nil {
		return File{}, fmt.Errorf("mark file stored: %w", err)
	}
	if n == 0 {
		return File{}, ErrFileMissing
	}
	if err := tx.Commit(ctx); err != nil {
		return File{}, fmt.Errorf("complete file assembly: commit: %w", err)
	}
	if derivativesStored != nil {
		*derivativesStored = derivativesInserted
	}
	file.Stored = true
	if photo {
		file.Kind = FileKindPhoto
		file.Width = int(dimensions.Width)
		file.Height = int(dimensions.Height)
		file.SubtypeRights = []string{"send_photos"}
		file.ContentSHA256 = assembly.ContentSHA256
	}
	if derivativesInserted {
		file.PhotoDerivatives = photoDerivativesFromInput(assembly.Derivatives)
	}
	return file, nil
}

func (s *Store) beginAssemblyFileAllocation(
	ctx context.Context,
	conn PoolConn,
	claim *fileAssemblyClaim,
) (Tx, int64, func(), error) {
	if !s.lockerForUse().SessionLocksBeforeWrite() {
		tx, err := beginWith(ctx, conn)
		return tx, 0, func() {}, err
	}

	unlockReservation, err := s.lockFileIDReservation(ctx)
	if err != nil {
		return nil, 0, func() {}, err
	}
	fail := func(err error) (Tx, int64, func(), error) {
		unlockReservation()
		return nil, 0, func() {}, err
	}
	ceilingReader, ok := s.queriesForDBTX(conn).(interface {
		SQLiteFileIDCeiling(context.Context) (int64, error)
	})
	if !ok {
		return fail(errors.New("allocate file: SQLite adapter cannot read the file id ceiling"))
	}
	ceiling, err := ceilingReader.SQLiteFileIDCeiling(ctx)
	if err != nil {
		return fail(fmt.Errorf("allocate file: read SQLite file id ceiling: %w", err))
	}
	const maxInt64 = int64(^uint64(0) >> 1)
	if ceiling < 0 || ceiling == maxInt64 {
		return fail(fmt.Errorf("allocate file: SQLite file id ceiling %d cannot be advanced", ceiling))
	}
	reservedFileID := ceiling + 1
	acquired, err := claim.tryAcquire(ctx, reservedFileID)
	if err != nil {
		return fail(err)
	}
	if !acquired {
		return fail(fmt.Errorf("allocate file: reserved claim key %d is already held", reservedFileID))
	}
	tx, err := beginWith(ctx, conn)
	if err != nil {
		return fail(err)
	}
	return tx, reservedFileID, unlockReservation, nil
}

// validDerivativeInput bounds worker output before it is written. A photo's m is
// optional and has a long side of exactly 320; a document preview always has an
// m, at whatever size up to 320 its thumbnail had.
func validDerivativeInput(derivative *PhotoDerivativeInput, photo bool) bool {
	if derivative == nil || len(derivative.Stripped) < 3 || len(derivative.Stripped) > 2_048 ||
		derivative.Stripped[0] != 1 || derivative.Stripped[1] < 1 || derivative.Stripped[1] > 40 ||
		derivative.Stripped[2] < 1 || derivative.Stripped[2] > 40 {
		return false
	}
	if len(derivative.MBytes) == 0 {
		return photo && derivative.MWidth == 0 && derivative.MHeight == 0
	}
	if len(derivative.MBytes) > 65_536 || derivative.MWidth < 1 || derivative.MWidth > 320 || derivative.MHeight < 1 || derivative.MHeight > 320 {
		return false
	}
	return !photo || max(derivative.MWidth, derivative.MHeight) == 320
}

func photoDerivativesFromInput(derivative *PhotoDerivativeInput) *PhotoDerivatives {
	result := &PhotoDerivatives{Stripped: derivative.Stripped}
	if len(derivative.MBytes) > 0 {
		result.MWidth = int(derivative.MWidth)
		result.MHeight = int(derivative.MHeight)
		result.MSize = len(derivative.MBytes)
	}
	return result
}

// allocateFileTx performs the row reservation under a caller-owned
// transaction. The caller chooses whether the transaction's connection also
// carries an assembly claim before it commits.
func allocateFileTx(
	ctx context.Context,
	locker Locker,
	tx Tx,
	qtx Querier,
	uploaderID, size int64,
	mimeType, fileName string,
	maxUserBytes int64,
	subtypeRights []string,
	attributes *DocumentAttributes,
	photo bool,
	grantTTL time.Duration,
) (File, error) {
	if err := lockOwnersWith(locker, ctx, tx, uploaderID); err != nil {
		return File{}, err
	}
	if grantTTL > 0 {
		if err := checkUploadGrantSlot(ctx, qtx, uploaderID, grantTTL); err != nil {
			return File{}, err
		}
	}

	used, err := qtx.UserStoredBytes(ctx, uploaderID)
	if err != nil {
		return File{}, fmt.Errorf("user stored bytes: %w", err)
	}
	// Written as a subtraction rather than used+size so a size near MaxInt64
	// cannot wrap the sum negative and be admitted. size > 0 is rejected by the
	// public callers and maxUserBytes is config-side and non-negative, so this is
	// exact.
	if size > maxUserBytes || used > maxUserBytes-size || photo && !previewRoom(size, used, maxUserBytes) {
		return File{}, ErrStorageQuota
	}

	hash, err := newAccessHash()
	if err != nil {
		return File{}, err
	}
	encodedAttributes, err := encodeDocumentAttributes(attributes)
	if err != nil {
		return File{}, err
	}
	row, err := qtx.InsertFile(ctx, db.InsertFileParams{
		UploaderID:         uploaderID,
		AccessHash:         hash,
		Size:               size,
		MimeType:           mimeType,
		FileName:           fileName,
		SubtypeRights:      subtypeRights,
		DocumentAttributes: encodedAttributes,
	})
	if err != nil {
		return File{}, fmt.Errorf("insert file: %w", err)
	}
	return fileFromRow(row)
}

// previewRoom reports whether a file of size bytes and the largest possible
// preview both fit beside used bytes. The caller has checked size <= max, or
// passes a size of zero when used already counts the file.
func previewRoom(size, used, maxUserBytes int64) bool {
	return PhotoDerivativeQuotaHeadroom <= maxUserBytes-size && used <= maxUserBytes-size-PhotoDerivativeQuotaHeadroom
}

// DocumentPreviewAdmissible is a read-only look at whether an upload of size
// bytes could keep a preview, so no worker runs for a document the allocation
// would refuse or whose preview it would drop. Allocation and publication
// decide again under the owner's lock. A positive grantTTL adds the grant cap.
func (s *Store) DocumentPreviewAdmissible(ctx context.Context, ownerID, size, maxUserBytes int64, grantTTL time.Duration) (bool, error) {
	used, err := s.q.UserStoredBytes(ctx, ownerID)
	if err != nil {
		return false, fmt.Errorf("user stored bytes: %w", err)
	}
	if size > maxUserBytes || !previewRoom(size, used, maxUserBytes) {
		return false, nil
	}
	if grantTTL <= 0 {
		return true, nil
	}
	count, err := s.q.FileUploadGrantCount(ctx, db.FileUploadGrantCountParams{
		OwnerID: ownerID, CreatedAt: pgtype.Timestamptz{Time: time.Now().Add(-grantTTL), Valid: true},
	})
	if err != nil {
		return false, fmt.Errorf("count upload grants: %w", err)
	}
	return count < MaxUploadGrantsPerAccount, nil
}

func checkUploadGrantSlot(ctx context.Context, qtx Querier, ownerID int64, grantTTL time.Duration) error {
	cutoff := time.Now().Add(-grantTTL)
	if err := qtx.DeleteExpiredFileUploadGrants(ctx, db.DeleteExpiredFileUploadGrantsParams{
		OwnerID: ownerID, CreatedAt: pgtype.Timestamptz{Time: cutoff, Valid: true},
	}); err != nil {
		return fmt.Errorf("delete expired upload grants: %w", err)
	}
	count, err := qtx.FileUploadGrantCount(ctx, db.FileUploadGrantCountParams{
		OwnerID: ownerID, CreatedAt: pgtype.Timestamptz{Time: cutoff, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("count upload grants: %w", err)
	}
	if count >= MaxUploadGrantsPerAccount {
		return ErrUploadGrantLimit
	}
	return nil
}

func (s *Store) cleanupUploadGrantCandidate(ctx context.Context, conn PoolConn, fileID int64) error {
	tx, err := beginWith(ctx, conn)
	if err != nil {
		return fmt.Errorf("begin cleanup: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)
	if _, err := qtx.LockFileForUploadGrantCleanup(ctx, fileID); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("lock candidate: %w", err)
		}
		if err := s.blobs.Remove(ctx, blob.Key(fileID)); err != nil {
			return fmt.Errorf("remove orphaned candidate blob: %w", err)
		}
		return nil
	}
	if _, err := qtx.ClearDeletedChannelFileRefs(ctx, &fileID); err != nil {
		return fmt.Errorf("clear deleted channel references: %w", err)
	}
	deleted, err := qtx.DeleteUnassembledFile(ctx, db.DeleteUnassembledFileParams{
		ID: fileID, OlderThan: pgtype.Timestamptz{Time: time.Now().Add(time.Second), Valid: true},
	})
	if err != nil {
		return fmt.Errorf("delete unassembled candidate: %w", err)
	}
	if deleted == 0 {
		return errors.New("candidate became stored or referenced before cleanup")
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit candidate cleanup: %w", err)
	}
	if err := s.blobs.Remove(ctx, blob.Key(fileID)); err != nil {
		return fmt.Errorf("remove candidate blob: %w", err)
	}
	return nil
}

// fileAssemblyClaim is a session advisory lock held by the connection that
// owns an in-flight assembly. Session scope is deliberate: the allocation
// transaction commits while the claim remains held, and the connection stays
// checked out until the blob Put and MarkFileStored commit finish.
type fileAssemblyClaim struct {
	conn        PoolConn
	lockConn    PoolConn
	locker      Locker
	key         int64
	held        bool
	discard     bool
	scan        func(fileID int64, try func() (bool, error)) (bool, error)
	unlockHook  func(context.Context, DBTX, int64) (bool, error)
	discardHook func()
}

const assemblyClaimUnlockTimeout = time.Second

// fileAssemblyLockKey occupies the negative half of the one-argument advisory
// lock space. files.id is constrained positive, as are the user ids passed to
// lockOwners, so this class cannot collide with the existing owner locks.
func fileAssemblyLockKey(fileID int64) int64 { return -fileID }

func (c *fileAssemblyClaim) acquire(ctx context.Context, fileID int64) error {
	acquired, err := c.tryAcquire(ctx, fileID)
	if err != nil {
		return err
	}
	if !acquired {
		return fmt.Errorf("file assembly claim: key %d is already held", fileID)
	}
	return nil
}

// tryAcquire attempts the session claim and reports whether it was taken. The
// gallery lane needs the yes/no answer as a value: a pending receipt's row can
// be under a claim that the profile-domain hold does not serialize against, so
// "not acquired" is that caller's rejection to classify, not this helper's
// error.
func (c *fileAssemblyClaim) tryAcquire(ctx context.Context, fileID int64) (bool, error) {
	c.key = fileAssemblyLockKey(fileID)
	try := func() (bool, error) {
		return c.lockerForUse().TrySessionLock(ctx, c.conn, c.key)
	}
	var acquired bool
	var err error
	if c.scan != nil {
		acquired, err = c.scan(fileID, try)
	} else {
		acquired, err = try()
	}
	if err != nil {
		// A session advisory lock survives transaction rollback. An error while
		// consuming this result therefore makes the connection unsafe to pool,
		// even though held has not yet been recorded.
		c.discard = true
		return false, fmt.Errorf("file assembly claim: acquire: %w", err)
	}
	if !acquired {
		return false, nil
	}
	c.lockConn = c.conn
	c.held = true
	return true, nil
}

func (c *fileAssemblyClaim) lockerForUse() Locker {
	if c.locker != nil {
		return c.locker
	}
	return postgresLocker{}
}

// unlockCurrent releases the session claim this helper last took, if it holds one.
// The gallery lane needs it: when a receipt's row turns out to be gone, the
// operation moves to a newly allocated file id, and a per-file claim on the row
// that is not coming back must not stay pinned to the session.
func (c *fileAssemblyClaim) unlockCurrent(ctx context.Context) error {
	if !c.held {
		return nil
	}
	key := c.key
	released, err := c.unlock(ctx)
	if err != nil {
		// A session advisory lock survives the failed query, so the session
		// may still hold the claim and cannot go back to the pool.
		c.discard = true
		c.held = false
		return fmt.Errorf("file assembly claim: unlock current: %w", err)
	}
	c.held = false
	if !released {
		return fmt.Errorf("file assembly claim: key %d was not held", key)
	}
	return nil
}

type fileAssemblyUnlockResult struct {
	released bool
	err      error
}

func (c *fileAssemblyClaim) unlock(ctx context.Context) (bool, error) {
	if c.lockConn == nil {
		return false, errors.New("file assembly claim: acquiring connection is nil")
	}
	if c.unlockHook != nil {
		return c.unlockHook(ctx, c.lockConn, c.key)
	}
	return c.lockerForUse().SessionUnlock(ctx, c.lockConn, c.key)
}

func discardFileAssemblyConnectionWithLockers(conn PoolConn, lockers ...Locker) error {
	var releaseErr error
	for _, locker := range lockers {
		releaseErr = errors.Join(releaseErr, locker.ReleaseSessionLocks(conn))
	}
	raw := conn.Hijack()
	if raw == nil {
		conn.Release()
		return errors.Join(releaseErr, errors.New("file assembly claim: pinned connection cannot be hijacked"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), assemblyClaimUnlockTimeout)
	defer cancel()
	return errors.Join(releaseErr, raw.Close(ctx))
}

func (c *fileAssemblyClaim) discardConnection(conn PoolConn) error {
	if c.discardHook != nil {
		c.discardHook()
	}
	return discardFileAssemblyConnectionWithLockers(conn, c.lockerForUse())
}

// release unlocks the session claim before returning the connection to the
// pool. If the unlock query cannot run, closing the hijacked connection still
// releases the session lock at PostgreSQL, and avoids returning a claimed
// connection to unrelated work.
func (c *fileAssemblyClaim) release() error {
	conn := c.conn
	if conn == nil {
		return nil
	}
	c.conn = nil
	defer func() { c.lockConn = nil }()
	if !c.held && !c.discard {
		conn.Release()
		return nil
	}
	if c.discard {
		if err := c.discardConnection(conn); err != nil {
			return fmt.Errorf("file assembly claim: discard: %w", err)
		}
		return nil
	}

	unlockCtx, cancel := context.WithTimeout(context.Background(), assemblyClaimUnlockTimeout)
	defer cancel()
	result := make(chan fileAssemblyUnlockResult, 1)
	go func() {
		released, err := c.unlock(unlockCtx)
		result <- fileAssemblyUnlockResult{released: released, err: err}
	}()

	select {
	case result := <-result:
		if result.err != nil {
			if closeErr := c.discardConnection(conn); closeErr != nil {
				return fmt.Errorf("file assembly claim: unlock: %w; close: %w", result.err, closeErr)
			}
			return fmt.Errorf("file assembly claim: unlock: %w", result.err)
		}
		if !result.released {
			conn.Release()
			return fmt.Errorf("file assembly claim: key %d was not held", c.key)
		}
		conn.Release()
		return nil
	case <-unlockCtx.Done():
		// pgx cancellation and this select race at the deadline. Join the
		// operation before hijacking its connection; otherwise Close can run
		// concurrently with the query on the same *pgx.Conn.
		unlockResult := <-result
		if closeErr := c.discardConnection(conn); closeErr != nil {
			return fmt.Errorf("file assembly claim: unlock: %w; close: %w", errors.Join(unlockCtx.Err(), unlockResult.err), closeErr)
		}
		return fmt.Errorf("file assembly claim: unlock: %w", errors.Join(unlockCtx.Err(), unlockResult.err))
	}
}

// tryFileAssemblyClaim is the eraser's nonblocking half of the assembly
// interlock. The eraser has already taken the files row exclusively when it
// calls this. A live assembly's session claim makes the try-lock fail; the
// eraser commits its no-op and retains the row instead of waiting on the
// connection that is holding the blob Put open.
func (s *Store) tryFileAssemblyClaim(ctx context.Context, tx Tx, fileID int64) (bool, error) {
	acquired, err := s.lockerForUse().TryXactLock(ctx, tx, fileAssemblyLockKey(fileID))
	if err != nil {
		return false, fmt.Errorf("file assembly claim: try: %w", err)
	}
	return acquired, nil
}

// MarkFileStored records that a file's bytes are in the blob store, making it
// downloadable. Returns ErrFileNotFound if no row moved, which means the id is
// absent or it was already marked.
func (s *Store) MarkFileStored(ctx context.Context, fileID int64) error {
	n, err := s.q.MarkFileStored(ctx, fileID)
	if err != nil {
		return fmt.Errorf("mark file stored: %w", err)
	}
	if n == 0 {
		return ErrFileNotFound
	}
	return nil
}

// FileForDownload resolves a download request to a file the caller is entitled
// to read. Every rejection is ErrFileNotFound.
func (s *Store) FileForDownload(ctx context.Context, fileID, accessHash, callerID int64) (File, error) {
	row, err := s.q.FileForDownload(ctx, db.FileForDownloadParams{
		ID:         fileID,
		AccessHash: accessHash,
		OwnerID:    callerID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return File{}, ErrFileNotFound
	case err != nil:
		return File{}, fmt.Errorf("file for download: %w", err)
	}
	return fileFromRow(row)
}

// CurrentChatPhotoForDownload resolves an InputPhotoFileLocation through the
// live current-photo selection of a group the caller still belongs to.
func (s *Store) CurrentChatPhotoForDownload(ctx context.Context, fileID, accessHash, callerID int64) (File, error) {
	row, err := s.q.CurrentChatPhotoForDownload(ctx, db.CurrentChatPhotoForDownloadParams{
		ViewerID: callerID, FileID: fileID, AccessHash: accessHash,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return File{}, ErrFileNotFound
	case err != nil:
		return File{}, fmt.Errorf("current chat photo for download: %w", err)
	}
	return fileFromRow(row)
}

// CurrentChatPeerPhotoForDownload resolves the exact current photo named by an
// InputPeerPhotoFileLocation after checking the caller's group membership.
func (s *Store) CurrentChatPeerPhotoForDownload(ctx context.Context, chatID, fileID, callerID int64) (File, error) {
	row, err := s.q.CurrentChatPeerPhotoForDownload(ctx, db.CurrentChatPeerPhotoForDownloadParams{
		ViewerID: callerID, ChatID: chatID, FileID: fileID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return File{}, ErrFileNotFound
	case err != nil:
		return File{}, fmt.Errorf("current chat peer photo for download: %w", err)
	}
	return fileFromRow(row)
}

// CurrentChannelPhotoForDownload resolves an InputPhotoFileLocation through a
// channel's exact current avatar and the caller's live, unbanned membership.
func (s *Store) CurrentChannelPhotoForDownload(ctx context.Context, fileID, accessHash, callerID int64) (File, error) {
	row, err := s.q.CurrentChannelPhotoForDownload(ctx, db.CurrentChannelPhotoForDownloadParams{
		ViewerID: callerID, FileID: fileID, AccessHash: accessHash,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return File{}, ErrFileNotFound
	case err != nil:
		return File{}, fmt.Errorf("current channel photo for download: %w", err)
	}
	return fileFromRow(row)
}

// CurrentChannelPeerPhotoForDownload resolves the exact current avatar named
// by an InputPeerPhotoFileLocation after membership and ban checks.
func (s *Store) CurrentChannelPeerPhotoForDownload(ctx context.Context, channelID, fileID, callerID int64) (File, error) {
	row, err := s.q.CurrentChannelPeerPhotoForDownload(ctx, db.CurrentChannelPeerPhotoForDownloadParams{
		ViewerID: callerID, ChannelID: channelID, FileID: fileID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return File{}, ErrFileNotFound
	case err != nil:
		return File{}, fmt.Errorf("current channel peer photo for download: %w", err)
	}
	return fileFromRow(row)
}

// DocumentPreview returns a document's preview metadata. It authorizes nothing:
// call it only for a document FileForDownload has just returned to the caller.
func (s *Store) DocumentPreview(ctx context.Context, fileID int64) (*PhotoDerivatives, error) {
	rows, err := s.q.PhotoDerivativesByFileIDs(ctx, []int64{fileID})
	if err != nil {
		return nil, fmt.Errorf("document preview: %w", err)
	}
	if len(rows) == 0 || rows[0].MSize == nil {
		return nil, ErrFileNotFound
	}
	return photoDerivativesFromRow(rows[0].MWidth, rows[0].MHeight, rows[0].MSize, rows[0].Stripped), nil
}

// DocumentPreviewChunk reads one bounded slice of a document's preview, under
// the same condition as DocumentPreview.
func (s *Store) DocumentPreviewChunk(ctx context.Context, fileID, offset, limit int64) ([]byte, error) {
	chunk, err := s.q.DocumentPreviewChunk(ctx, db.DocumentPreviewChunkParams{
		// The protocol window and stored m bound keep both values far below int32.
		ByteOffset: int32(offset), //nolint:gosec // G115: validated against the 65,536-byte derivative bound.
		Lim:        int32(limit),  //nolint:gosec // G115: bounded by the protocol's 1 MiB window and m size.
		FileID:     fileID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, ErrFileNotFound
	case err != nil:
		return nil, fmt.Errorf("document preview chunk: %w", err)
	}
	return chunk, nil
}

// PhotoDerivativeForDownload returns an advertised m size after checking the
// live message, current chat-photo or current unbanned channel entitlement.
func (s *Store) PhotoDerivativeForDownload(ctx context.Context, fileID, accessHash, callerID int64) (*PhotoDerivatives, error) {
	row, err := s.q.PhotoDerivativeForDownload(ctx, db.PhotoDerivativeForDownloadParams{
		ID: fileID, AccessHash: accessHash, OwnerID: callerID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, ErrFileNotFound
	case err != nil:
		return nil, fmt.Errorf("photo derivative for download: %w", err)
	}
	return photoDerivativesFromRow(row.MWidth, row.MHeight, row.MSize, row.Stripped), nil
}

// PhotoDerivativeChunkForDownload reads one bounded m byte slice. The query
// repeats the live entitlement predicate in the statement that returns bytes.
func (s *Store) PhotoDerivativeChunkForDownload(
	ctx context.Context, fileID, accessHash, callerID, offset, limit int64,
) ([]byte, error) {
	row, err := s.q.PhotoDerivativeChunkForDownload(ctx, db.PhotoDerivativeChunkForDownloadParams{
		// The protocol window and stored m bound keep both values far below int32.
		ByteOffset: int32(offset), //nolint:gosec // G115: validated against the 65,536-byte derivative bound.
		Lim:        int32(limit),  //nolint:gosec // G115: bounded by the protocol's 1 MiB window and m size.
		ID:         fileID,
		AccessHash: accessHash,
		OwnerID:    callerID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, ErrFileNotFound
	case err != nil:
		return nil, fmt.Errorf("photo derivative chunk for download: %w", err)
	}
	return row, nil
}

// lockFileRefs takes the shared row lock on every file a message is about to
// reference, and fails closed with ErrFileMissing when one of them is not there
// to lock. Zero is the "no media" sentinel and is dropped, so a text message
// takes no lock and issues no query at all.
//
// Lock order. This is the last lock class a reference-creating transaction
// takes: the chats row lock and the per-owner advisory locks are both already
// held by the time any caller gets here, and none of them is ever taken after.
// A transaction holding a files row therefore waits for nothing else in this
// server, which is what makes a cycle through it impossible. Assembly takes
// its session claim while the allocation transaction still holds the uploader
// advisory lock, commits that transaction, and then takes this shared row lock
// before the blob Put. It takes nothing else while Put runs. Within the class
// the ids are taken ascending, so a caller naming several files cannot hold one
// and wait for another a second caller holds the other way round — the same
// rule lockOwners follows, and the one an eraser has to follow too.
func lockFileRefs(ctx context.Context, qtx Querier, ids ...int64) error {
	live := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id != 0 {
			live = append(live, id)
		}
	}
	live = ascendingUnique(live)
	if len(live) == 0 {
		return nil
	}
	locked, err := qtx.LockFilesForReference(ctx, live)
	if err != nil {
		return fmt.Errorf("lock files %v: %w", live, err)
	}
	if len(locked) != len(live) {
		return ErrFileMissing
	}
	return nil
}

// MaxFileID returns the highest id among the files rows that exist, or zero
// on an empty table. It is a ceiling on the rows, not on the id space: once a
// row is deleted it falls below the erased ids, which is what a row-paging
// walk like MediaErasureSummary wants and what a disk classification does not.
func (s *Store) MaxFileID(ctx context.Context) (int64, error) {
	id, err := s.q.MaxFileID(ctx)
	if err != nil {
		return 0, fmt.Errorf("max file id: %w", err)
	}
	return id, nil
}

// AllocatedFileIDCeiling returns the highest file id ever allocated, or zero
// on an empty table. files.id is BIGSERIAL and the sequence never reuses an id
// and never falls back, so the value is a snapshot of the id space that stays
// meaningful after it is read: an id at or below it was allocated before the
// read, every id allocated afterwards is above it, and it never drops below an
// id whose row was once committed.
//
// That is what makes a pass over the blob store's disk sound. Reading this
// first and then listing the tree means a blob written during the listing is
// above the snapshot and therefore out of scope by construction, rather than
// classified against a table read that predates it.
func (s *Store) AllocatedFileIDCeiling(ctx context.Context) (int64, error) {
	id, err := s.q.AllocatedFileIDCeiling(ctx)
	if err != nil {
		return 0, fmt.Errorf("allocated file id ceiling: %w", err)
	}
	return id, nil
}

// ExistingFileIDs returns which of ids the files table still has a row for,
// stored or not. Ids with no row are simply absent from the set.
func (s *Store) ExistingFileIDs(ctx context.Context, ids []int64) (map[int64]struct{}, error) {
	out := make(map[int64]struct{}, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.q.ExistingFileIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("existing file ids: %w", err)
	}
	for _, id := range rows {
		out[id] = struct{}{}
	}
	return out, nil
}

// SetFileContentSHA256 records the digest of a file stored without one. A
// recorded digest is never replaced.
func (s *Store) SetFileContentSHA256(ctx context.Context, fileID int64, digest []byte) error {
	if err := s.q.SetFileContentSHA256(ctx, db.SetFileContentSHA256Params{ID: fileID, ContentSha256: digest}); err != nil {
		return fmt.Errorf("set file %d content digest: %w", fileID, err)
	}
	return nil
}

// FilesByIDs loads stored files by id, keyed by id, for hydrating media onto
// message rows. Absent and unstored ids are simply missing from the map.
func (s *Store) FilesByIDs(ctx context.Context, ids []int64) (map[int64]File, error) {
	return filesByIDs(ctx, s.q, ids)
}
