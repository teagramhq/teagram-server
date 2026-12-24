package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"time"

	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/photothumb"
	"github.com/teagramhq/teagram-server/internal/store"
)

const (
	maxDocumentThumbBytes  = 1 << 20
	documentPreviewTimeout = 10 * time.Second
)

// documentPreview makes the server's own preview of a document from the
// client's thumbnail. Only the worker decodes its pixels, and the client's
// bytes are never stored as the preview. A thumbnail never fails a send: every
// failure returns nil, and the document goes without a preview.
//
// Call it after every check that can refuse the request and before the file row
// is allocated, so no worker runs under the assembly's slot, connection or lock.
func (h *handlers) documentPreview(
	ctx context.Context, userID int64, thumb tg.InputFileClass, documentBytes int64, grantTTL time.Duration,
) *store.PhotoDerivativeInput {
	if thumb == nil || h.photoThumbs == nil {
		return nil
	}
	thumbID, parts, _, err := inputFileParts(thumb)
	if err != nil {
		h.photoThumbs.RecordFailure(photothumb.FailureInvalidInput)
		return nil
	}
	var checksum string
	if file, ok := thumb.(*tg.InputFile); ok {
		checksum = file.MD5Checksum
	}
	ctx, cancel := context.WithTimeout(ctx, documentPreviewTimeout)
	defer cancel()
	admissible, err := h.store.DocumentPreviewAdmissible(ctx, userID, documentBytes, h.maxUserStorageBytes, grantTTL)
	if err != nil {
		h.log.Error("check document preview quota", "user_id", userID, "err", err)
		h.photoThumbs.RecordFailure(photothumb.FailurePersistence)
		return nil
	}
	if !admissible {
		return nil
	}
	lease, _ := h.photoThumbs.TryAcquire(userID)
	if lease == nil {
		return nil
	}
	defer lease.Close()

	// The size comes from the part summary, so an oversized thumbnail is
	// refused before any of its bytes are read. uploadPartsForAssembly logs its
	// own server failures.
	refs, total, err := h.uploadPartsForAssembly(ctx, userID, thumbID, parts)
	if errors.Is(err, errInternal) {
		h.photoThumbs.RecordFailure(photothumb.FailurePersistence)
		return nil
	}
	if err != nil || total > maxDocumentThumbBytes {
		h.photoThumbs.RecordFailure(photothumb.FailureInvalidInput)
		return nil
	}
	input, err := io.ReadAll(io.LimitReader(newPartsReader(ctx, h.store, refs, total), total))
	if err != nil {
		h.log.Error("read document thumbnail", "user_id", userID, "err", err)
		h.photoThumbs.RecordFailure(photothumb.FailureInput)
		return nil
	}
	dimensions, err := validateJPEG(bytes.NewReader(input), total, checksum)
	if err != nil {
		h.photoThumbs.RecordFailure(photothumb.FailureInvalidInput)
		return nil
	}
	result, reason := lease.ProcessDocumentThumbnail(ctx, input, dimensions.width, dimensions.height)
	if reason != photothumb.FailureNone {
		return nil
	}
	return &store.PhotoDerivativeInput{
		MWidth:  int32(result.MWidth),  //nolint:gosec // G115: supervisor validates derivative dimensions <=320.
		MHeight: int32(result.MHeight), //nolint:gosec // G115: supervisor validates derivative dimensions <=320.
		MBytes:  result.M, Stripped: result.Stripped,
	}
}

// discardDocumentThumb drops a stored document's thumbnail parts, used or not.
// The TTL sweeper takes whatever a failure leaves behind.
func (h *handlers) discardDocumentThumb(ctx context.Context, userID int64, thumb tg.InputFileClass) {
	if thumb == nil {
		return
	}
	// Not inputFileParts: a bad part count must not keep saved parts charged.
	var thumbID int64
	switch file := thumb.(type) {
	case *tg.InputFile:
		thumbID = file.ID
	case *tg.InputFileBig:
		thumbID = file.ID
	}
	if thumbID == 0 {
		return
	}
	if _, err := h.store.DeleteUploadParts(ctx, userID, thumbID); err != nil {
		h.log.Error("delete thumbnail upload parts", "user_id", userID, "file_id", thumbID, "err", err)
	}
}
