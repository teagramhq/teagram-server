package api

import (
	"sync"
	"time"
)

const bindRefusalLogInterval = 10 * time.Second

type bindRefusalReason uint8

const (
	bindRefusalMalformedRequest bindRefusalReason = iota
	bindRefusalPermanentKeyMissing
	bindRefusalVerificationFailed
	bindRefusalTemporaryKeyMissing
	bindRefusalTemporaryKeyExpired
	bindRefusalReasonCount
)

func (r bindRefusalReason) String() string {
	return [...]string{
		"malformed request",
		"permanent key missing",
		"encrypted bind failed verification",
		"temporary key missing",
		"temporary key expired or expires_at not in the future",
	}[r]
}

type bindRefusalSample struct {
	last        int64
	initialized bool
	suppressed  int64
}

// bindRefusalSampler keeps each fixed bind failure reason on its own interval.
type bindRefusalSampler struct {
	mu      sync.Mutex
	samples [bindRefusalReasonCount]bindRefusalSample
}

func (s *bindRefusalSampler) allow(reason bindRefusalReason, now time.Time) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sample := &s.samples[reason]
	n := now.UnixNano()
	if sample.initialized && n-sample.last < int64(bindRefusalLogInterval) {
		sample.suppressed++
		return 0, false
	}
	dropped := sample.suppressed
	sample.last = n
	sample.initialized = true
	sample.suppressed = 0
	return dropped, true
}

// logBindRefused records why a bind bound nothing. It carries the temporary
// key's ID and a fixed reason, never the decrypted inner or any key bytes.
func (h *handlers) logBindRefused(tempID int64, reason bindRefusalReason) {
	suppressed, ok := h.bindRefusalLogs.allow(reason, h.now())
	if !ok {
		return
	}
	h.log.Info(
		"bind temporary auth key: refused, nothing bound",
		"temp_auth_key_id", tempID,
		"reason", reason.String(),
		"suppressed", suppressed,
	)
}
