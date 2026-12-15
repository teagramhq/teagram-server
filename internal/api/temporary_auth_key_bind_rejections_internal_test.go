package api

import (
	"context"
	"log/slog"
	"testing"
	"time"
)

type bindRefusalCapture struct {
	records []slog.Record
}

func (h *bindRefusalCapture) Enabled(context.Context, slog.Level) bool { return true }

func (h *bindRefusalCapture) Handle(_ context.Context, record slog.Record) error {
	h.records = append(h.records, record.Clone())
	return nil
}

func (h *bindRefusalCapture) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *bindRefusalCapture) WithGroup(string) slog.Handler { return h }

func TestLogBindRefusedSamplesEachReason(t *testing.T) {
	t.Parallel()

	logs := &bindRefusalCapture{}
	now := time.Unix(1_700_000_000, 0)
	h := &handlers{
		log: slog.New(logs),
		now: func() time.Time { return now },
	}
	reasons := []bindRefusalReason{
		bindRefusalMalformedRequest,
		bindRefusalPermanentKeyMissing,
		bindRefusalVerificationFailed,
		bindRefusalTemporaryKeyMissing,
		bindRefusalTemporaryKeyExpired,
	}
	const tempID = int64(8_765_432_100)
	const suppressedPerReason = 25

	// Each logBindRefused call represents one refused bind; all handler refusal
	// paths converge on this method.
	for _, reason := range reasons {
		h.logBindRefused(tempID, reason)
	}
	for range suppressedPerReason {
		for _, reason := range reasons {
			h.logBindRefused(tempID, reason)
		}
	}

	if got, want := len(logs.records), len(reasons); got != want {
		t.Fatalf("records during one interval = %d, want %d", got, want)
	}

	// The next interval reports how many refusals of each reason were
	// suppressed during the previous one.
	now = now.Add(11 * time.Second)
	for _, reason := range reasons {
		h.logBindRefused(tempID, reason)
	}
	if got, want := len(logs.records), 2*len(reasons); got != want {
		t.Fatalf("records after next interval = %d, want %d", got, want)
	}

	for i, reason := range reasons {
		for interval, wantSuppressed := range []string{"0", "25"} {
			record := logs.records[interval*len(reasons)+i]
			if record.Message != "bind temporary auth key: refused, nothing bound" {
				t.Errorf("record message = %q, want bind refusal message", record.Message)
			}
			if record.Level != slog.LevelInfo {
				t.Errorf("record level = %s, want INFO", record.Level)
			}
			fields := map[string]string{}
			record.Attrs(func(attr slog.Attr) bool {
				fields[attr.Key] = attr.Value.String()
				return true
			})
			if fields["temp_auth_key_id"] != "8765432100" {
				t.Errorf("temp_auth_key_id = %q, want 8765432100", fields["temp_auth_key_id"])
			}
			if fields["reason"] != reason.String() {
				t.Errorf("reason = %q, want %q", fields["reason"], reason.String())
			}
			if fields["suppressed"] != wantSuppressed {
				t.Errorf("suppressed for %q in interval %d = %q, want %q", reason, interval, fields["suppressed"], wantSuppressed)
			}
		}
	}
}
