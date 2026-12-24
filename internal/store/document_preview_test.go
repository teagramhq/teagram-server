package store_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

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
