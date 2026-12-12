package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

// TestAuthKeySweepDeletesExpiredTemporaryKeysWithNeverBoundSweepDisabled covers
// the zero-retention configuration: the never-bound pass is off, but an expired
// temporary key must still be hard-deleted on the next tick.
func TestAuthKeySweepDeletesExpiredTemporaryKeysWithNeverBoundSweepDisabled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	const tempID int64 = 0x6f70812934a5b56
	if err := s.SaveTemporaryAuthKey(ctx, tempID, bytes.Repeat([]byte{0x3c}, 256), 1); err != nil {
		t.Fatalf("save temporary key: %v", err)
	}
	// The expiry is read from the database clock, so wait past a one-second lifetime.
	time.Sleep(1500 * time.Millisecond)

	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	sweepAuthKeysOnce(ctx, s, 0, 0, time.Minute, log)

	if strings.Contains(logs.String(), "sweep never-bound auth keys") {
		t.Fatalf("never-bound pass ran with zero retention windows; log = %q", logs.String())
	}
	if !strings.Contains(logs.String(), "swept expired temporary auth keys") {
		t.Fatalf("expired temporary pass did not run; log = %q", logs.String())
	}
	remaining, err := s.SweepExpiredTemporaryAuthKeys(ctx, store.TemporaryAuthKeySweepBatch)
	if err != nil {
		t.Fatalf("sweep expired temporary keys: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("expired temporary key survived the tick; %d rows remain", remaining)
	}
}

// TestAuthKeySweepRunsNeverBoundPassWithPositiveWindows covers the configured
// path: with both retention windows positive, one tick runs the never-bound pass
// and then the expired temporary key pass.
func TestAuthKeySweepRunsNeverBoundPassWithPositiveWindows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	sweepAuthKeysOnce(ctx, s, time.Hour, 72*time.Hour, time.Minute, log)

	if !strings.Contains(logs.String(), "swept never-bound auth keys") {
		t.Fatalf("never-bound pass did not run with positive windows; log = %q", logs.String())
	}
	if !strings.Contains(logs.String(), "swept expired temporary auth keys") {
		t.Fatalf("expired temporary pass did not run; log = %q", logs.String())
	}
}

// TestAuthKeySweepLogsExpiredTemporaryErrorOnClosedStore covers the error
// branch: a failed expired temporary key sweep is logged at ERROR level, not
// reported as a successful pass.
func TestAuthKeySweepLogsExpiredTemporaryErrorOnClosedStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	sweepAuthKeysOnce(ctx, s, 0, 0, time.Minute, log)

	const want = `level=ERROR msg="sweep expired temporary auth keys"`
	if !strings.Contains(logs.String(), want) {
		t.Fatalf("closed-store sweep failure not logged at ERROR; log = %q", logs.String())
	}
	if strings.Contains(logs.String(), `msg="swept expired temporary auth keys"`) {
		t.Fatalf("closed-store sweep reported success; log = %q", logs.String())
	}
}
