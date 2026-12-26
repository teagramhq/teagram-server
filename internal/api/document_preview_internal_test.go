package api

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/photothumb"
)

func TestDocumentPreviewCountsPartLookupFaultAsServerFailure(t *testing.T) {
	pgtest.SkipSQLite(t, "breaks the parts lookup over a raw PostgreSQL connection")
	t.Parallel()
	ctx := context.Background()
	s, conn := savedGIFTestStore(t)
	owner := savedGIFTestUser(t, s, "+15559500101")

	// The lookup fails before any worker would start, so it is never run.
	worker := filepath.Join(t.TempDir(), "photothumb")
	if err := os.WriteFile(worker, []byte("#!/bin/sh\nexit 1\n"), 0o600); err != nil {
		t.Fatalf("write worker: %v", err)
	}
	if err := os.Chmod(worker, 0o700); err != nil { // #nosec G302 -- the supervisor requires an executable test worker.
		t.Fatalf("make worker executable: %v", err)
	}
	supervisor, err := photothumb.NewForTesting(worker)
	if err != nil {
		t.Fatalf("create supervisor: %v", err)
	}
	h := testHandlers(s)
	h.photoThumbs, h.maxUserStorageBytes = supervisor, TestMaxUserStorageBytes

	if _, err := conn.Exec(ctx, `ALTER TABLE upload_parts RENAME TO upload_parts_unavailable`); err != nil {
		t.Fatalf("break the parts lookup: %v", err)
	}
	preview := h.documentPreview(ctx, owner.ID, &tg.InputFile{ID: 1, Parts: 1, Name: "t.jpg"}, 1, time.Duration(0))
	if preview != nil {
		t.Fatalf("preview = %+v, want none", preview)
	}
	if got := supervisor.Metrics(); got.Persistence != 1 || got.InvalidInput != 0 {
		t.Fatalf("failure metrics = %+v, want one persistence failure", got)
	}
}
