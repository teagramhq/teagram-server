package store_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/store"
)

func TestDocumentPreviewPublishesUnderItsDocument(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	owner := mustUser(t, s, "+15559300101")
	original := []byte("video body")
	preview := &store.PhotoDerivativeInput{
		MWidth: 200, MHeight: 112, MBytes: []byte("preview bytes"), Stripped: []byte{1, 22, 40, 0xff},
	}
	upload := func(maxBytes int64) store.File {
		t.Helper()
		file, err := s.AllocateAndCompleteDocumentFileWithPreview(ctx, owner.ID, int64(len(original)),
			"video/mp4", "clip.mp4", maxBytes, []string{"send_videos"}, nil, 0, preview,
			func(file store.File) error {
				_, err := store.BlobsOf(s).Put(ctx, blob.Key(file.ID), bytes.NewReader(original))
				return err
			})
		if err != nil {
			t.Fatalf("upload document: %v", err)
		}
		return file
	}

	file := upload(bigQuota)
	if file.PhotoDerivatives == nil || file.PhotoDerivatives.MWidth != 200 || file.PhotoDerivatives.MHeight != 112 {
		t.Fatalf("published preview = %+v", file.PhotoDerivatives)
	}
	stored, err := s.DocumentPreview(ctx, file.ID)
	if err != nil || stored.MSize != len(preview.MBytes) {
		t.Fatalf("stored preview = %+v, %v", stored, err)
	}
	chunk, err := s.DocumentPreviewChunk(ctx, file.ID, 8, 1024)
	if err != nil || string(chunk) != "bytes" {
		t.Fatalf("preview chunk = %q, %v", chunk, err)
	}

	// Room for the second document but not for a preview beside it.
	used := int64(len(original) + len(preview.MBytes) + len(preview.Stripped))
	bare := upload(used + int64(len(original)))
	if bare.PhotoDerivatives != nil {
		t.Fatalf("preview past the quota = %+v, want none", bare.PhotoDerivatives)
	}
	if _, err := s.DocumentPreview(ctx, bare.ID); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("preview of a bare document = %v, want ErrFileNotFound", err)
	}
}

func TestDocumentPreviewDroppedWhenQuotaFillsDuringItsUpload(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s := open(t)
	owner := mustUser(t, s, "+15559300102")
	original := []byte("video body")
	size := int64(len(original))
	maxBytes := size + store.PhotoDerivativeQuotaHeadroom

	second := make(chan error, 1)

	file, err := s.AllocateAndCompleteDocumentFileWithPreview(ctx, owner.ID, size,
		"video/mp4", "clip.mp4", maxBytes, []string{"send_videos"}, nil, 0,
		&store.PhotoDerivativeInput{MWidth: 200, MHeight: 112, MBytes: []byte("preview bytes"), Stripped: []byte{1, 22, 40, 0xff}},
		func(file store.File) error {
			// A second upload asks for the rest of the quota while this one is
			// still writing its bytes. PostgreSQL admits it now; SQLite holds it
			// until this one commits.
			done := make(chan error, 1)
			go func() {
				_, err := s.AllocateFile(ctx, owner.ID, maxBytes-size, "text/plain", "second.txt", maxBytes)
				done <- err
			}()
			select {
			case err := <-done:
				second <- err
			case <-time.After(10 * time.Second):
				go func() { second <- <-done }()
			}
			_, err := store.BlobsOf(s).Put(ctx, blob.Key(file.ID), bytes.NewReader(original))
			return err
		})
	if err != nil {
		t.Fatalf("upload document: %v", err)
	}
	// Whichever got the room, both together stay within the quota.
	switch secondErr := <-second; {
	case secondErr == nil:
		if file.PhotoDerivatives != nil {
			t.Fatalf("published preview = %+v after the quota filled, want none", file.PhotoDerivatives)
		}
		if _, err := s.DocumentPreview(ctx, file.ID); !errors.Is(err, store.ErrFileNotFound) {
			t.Fatalf("preview past the quota = %v, want ErrFileNotFound", err)
		}
	case errors.Is(secondErr, store.ErrStorageQuota):
		if file.PhotoDerivatives == nil {
			t.Fatal("second upload was refused but the first has no preview")
		}
	default:
		t.Fatalf("second upload: %v", secondErr)
	}
}
