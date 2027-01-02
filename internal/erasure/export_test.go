package erasure

import (
	"context"
	"os"
)

// EncodeRecord is the line a journal holds for a record, for tests that need a
// long journal without syncing it line by line.
var EncodeRecord = encodeRecord

// SetSync replaces how j syncs an appended record.
func SetSync(j *Journal, sync func(*os.File) error) { j.syncFile = sync }

// Tick runs one flusher tick on a recovered service that has not started.
func Tick(ctx context.Context, s *Service) { s.tick(ctx) }
