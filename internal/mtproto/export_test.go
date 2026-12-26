package mtproto

import (
	"os"
	"testing"
	"time"

	"github.com/gotd/td/clock"
)

// SetClockForTest swaps the server's time source for conns accepted after the
// call. Tests use it to move time past a temporary key's expiry while a socket
// sits idle.
func SetClockForTest(s *Server, c clock.Clock) {
	s.clock = c
}

// SetExchangePQForTest selects the cheap test-only pq source for s.
func SetExchangePQForTest(s *Server) {
	s.exchangePQ = exchangePQForTest
}

// SetTemporaryExpiryForTest marks c as bound to a temporary key that stops
// answering at expiresAt, as setKeyWithIdentity does for a bound socket.
func SetTemporaryExpiryForTest(c *Conn, expiresAt time.Time) {
	c.temporaryKey.Store(true)
	c.temporaryExpiresAt.Store(expiresAt.UnixNano())
}

// LockSessionRegistryForTest holds the registry lock until the returned
// function is called.
func LockSessionRegistryForTest(registry *SessionRegistry) func() {
	registry.mu.Lock()
	return registry.mu.Unlock
}

// TestMain turns the msg_id time window off for servers built by this
// package's tests: their scripted frames use fixed msg_ids such as 1<<32.
// Tests of the window turn it back on with EnableMsgIDTimeCheck.
func TestMain(m *testing.M) {
	checkMsgIDTimeByDefault = false
	os.Exit(m.Run())
}

// EnableMsgIDTimeCheck turns the msg_id time window on for s, as in production.
func EnableMsgIDTimeCheck(s *Server) {
	s.checkMsgIDTime = true
}

// SeedRPCReplayRateLimitForTest fills c's replay tombstone window while
// preserving a deterministic expiry for a subsequent wire-level request.
func SeedRPCReplayRateLimitForTest(c *Conn, req *Request, retryAfter time.Duration) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	ids := make([]int64, rpcReplayAdmissionTombstones)
	set := make(map[int64]struct{}, len(ids))
	firstID := req.MsgID - int64(len(ids)-1)*4
	for i := range ids {
		msgID := firstID + int64(i)*4
		ids[i] = msgID
		set[msgID] = struct{}{}
	}
	c.rpcReplay = rpcReplayCache{
		authKey:                requestCipherKeyID(req),
		session:                req.SessionID,
		lowWater:               req.MsgID,
		recentlyEvictedIDs:     ids,
		recentlyEvictedSet:     set,
		recentlyEvictedSetPeak: len(set),
		recentlyEvictedBatches: []rpcReplayExpiryBatch{{expiresAfter: retryAfter, count: len(ids)}},
		recentlyEvictedEpoch:   time.Now(),
	}
}

// Bounds on the per-connection memory of answered requests.
const (
	RPCReplayMaxEntries    = rpcReplayMaxEntries
	RPCReplayMaxParked     = rpcReplayMaxParked
	RPCReplayMaxBytes      = rpcReplayMaxBytes
	RPCReplayMaxEntryBytes = rpcReplayMaxEntryBytes
)
