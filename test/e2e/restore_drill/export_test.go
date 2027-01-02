package restoredrill

import (
	"testing"
	"time"
)

// CheckTimeout is the checker's own bound on one check.
const CheckTimeout = checkTimeout

// SetDialTimeout shortens one connection attempt for the rest of the test. The
// test must not run in parallel.
func SetDialTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	previous := dialTimeout
	dialTimeout = timeout
	t.Cleanup(func() { dialTimeout = previous })
}
