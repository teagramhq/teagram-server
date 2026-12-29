package mtproto

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tgerr"

	"github.com/teagramhq/teagram-server/internal/layercompat"
)

// Wire results are byte-bounded, source encoders for cross-layer replays are
// retained for at most rpcReplayMaxSources entries across a connection's scopes,
// the most recent of this one first, and evicted
// request IDs use a compact, time-bounded window sized for the stated peak
// content-RPC rate. An in-window resend is dropped rather than executed twice.
// Once that window expires, normal msg_id validation can request a new ID and
// a fresh execution.
const (
	rpcReplayMaxEntries     = 512
	rpcReplayMaxBytes       = 512 << 10
	rpcReplayMaxEntryBytes  = 64 << 10
	rpcReplayDispatchWindow = msgIDMaxPast + msgIDMaxFuture
	// Retain a full dispatch window at 256 content RPCs/s, plus batch slack and
	// one result-cache window for RPCs admitted before their result size is known.
	rpcReplayPeakContentRPCsPerSecond = 256
	rpcReplayEvictionReserve          = rpcReplayMaxEntries
	rpcReplayMaxEvictedIDs            = rpcReplayPeakContentRPCsPerSecond*int((rpcReplayDispatchWindow+time.Second)/time.Second) + rpcReplayEvictionReserve
	rpcReplayAdmissionTombstones      = rpcReplayMaxEvictedIDs - rpcReplayEvictionReserve
	// Retaining an encoder pins its complete object graph, so keep that window
	// small and drop changed-family resends after their source is released.
	rpcReplayMaxSources = 32
	// A connection keeps what ran in this many scopes it has left. They share
	// one more rpcReplayMaxBytes of results and the evicted ID budget.
	rpcReplayMaxParked = 8
)

// The lines for a content request dropped over who it first ran for.
const (
	otherAuthorizationMessage = "skipped request that already ran under another authorization"
	otherUserResultMessage    = "skipped resend of a result produced for another user"
	forgottenRequestMessage   = "skipped request too old to tell whether it ran under another authorization"
	duplicateRequestMessage   = "skipped duplicate request with no result to send again"
)

// badMsgIDTooLow is the bad_msg_notification code for an old msg_id or an
// unseen msg_id below the replay cache's low-water mark.
const badMsgIDTooLow = 16

// rpcOwnerLedger remembers who each content request first ran for, for the life
// of the connection. The replay cache keeps only so many scopes, and so many
// requests in each, so this is what still stops a resend from running again
// for someone else, or at all in a scope the cache forgot.
// It is guarded by writeMu.
type rpcOwnerLedger struct {
	owners map[rpcMessage]rpcOwner
	order  []rpcMessage
	// floors covers the requests forgotten to stay within bounds, per cipher
	// key and session, so one scope's history cannot refuse another's requests.
	floors     map[rpcScope]rpcFloor
	floorOrder []rpcScope
	// overflow covers the scopes dropped from floors, and so applies to all.
	overflow *rpcFloor
}

type rpcScope struct{ authKey, session int64 }

type rpcMessage struct {
	scope rpcScope
	msgID int64
}

// rpcFloor is the highest forgotten msg_id. An unknown request at or below it
// may be a forgotten one, so it runs only for the owner all of those had.
type rpcFloor struct {
	msgID int64
	owner rpcOwner
	mixed bool
}

func (f rpcFloor) refuses(msgID int64, owner rpcOwner) bool {
	return msgID <= f.msgID && (f.mixed || owner != f.owner)
}

func (f rpcFloor) merge(other rpcFloor) rpcFloor {
	return rpcFloor{
		msgID: max(f.msgID, other.msgID),
		owner: f.owner,
		mixed: f.mixed || other.mixed || f.owner != other.owner,
	}
}

type rpcOwner struct{ userID, authKeyID int64 }

// claim records owner for msg unless it already has one, and reports whether
// msg may run for owner.
func (l *rpcOwnerLedger) claim(msg rpcMessage, owner rpcOwner) bool {
	if first, ok := l.owners[msg]; ok {
		return first == owner
	}
	if floor, ok := l.floors[msg.scope]; ok && floor.refuses(msg.msgID, owner) {
		return false
	}
	if l.overflow != nil && l.overflow.refuses(msg.msgID, owner) {
		return false
	}
	if l.owners == nil {
		l.owners = make(map[rpcMessage]rpcOwner)
	}
	l.owners[msg] = owner
	l.order = append(l.order, msg)
	if len(l.order) > rpcReplayMaxEntries {
		l.forgetOldest()
	}
	return true
}

func (l *rpcOwnerLedger) forgetOldest() {
	oldest := l.order[0]
	l.order = l.order[1:]
	forgotten := rpcFloor{msgID: oldest.msgID, owner: l.owners[oldest]}
	delete(l.owners, oldest)
	l.addFloor(oldest.scope, forgotten)
}

// seal refuses every request of scope up to msgID, whoever it is for: the replay
// cache forgot the scope, so any of them may have run.
func (l *rpcOwnerLedger) seal(scope rpcScope, msgID int64) {
	l.order = slices.DeleteFunc(l.order, func(msg rpcMessage) bool {
		if msg.scope != scope {
			return false
		}
		delete(l.owners, msg)
		return true
	})
	l.addFloor(scope, rpcFloor{msgID: msgID, mixed: true})
}

func (l *rpcOwnerLedger) addFloor(scope rpcScope, added rpcFloor) {
	if floor, ok := l.floors[scope]; ok {
		l.floors[scope] = floor.merge(added)
		return
	}
	if l.floors == nil {
		l.floors = make(map[rpcScope]rpcFloor)
	}
	l.floors[scope] = added
	l.floorOrder = append(l.floorOrder, scope)
	if len(l.floorOrder) <= rpcReplayMaxEntries {
		return
	}
	// A client that keeps changing sessions must not grow the ledger.
	first := l.floorOrder[0]
	l.floorOrder = l.floorOrder[1:]
	dropped := l.floors[first]
	delete(l.floors, first)
	if l.overflow != nil {
		dropped = l.overflow.merge(dropped)
	}
	l.overflow = &dropped
}

type rpcReplayVerdict int

const (
	rpcReplayExecute rpcReplayVerdict = iota
	rpcReplayAnswer
	rpcReplayDrop
	rpcReplayTooLow
	rpcReplayRateLimited
)

// rpcReplayCache remembers content requests dispatched on one auth key and
// session, with the rpc_result each produced. It answers or drops a retransmit
// within the msg_id acceptance window instead of executing it twice. It is
// guarded by writeMu.
//
// A key or session change parks it, and a change back resumes it; an owner
// change deliberately does not, so that a resend never runs again. A self-revocation unbinds the key between a
// request and its resend. Whether a stored result may still be sent is for
// rpcReplayResult.answers to decide.
type rpcReplayCache struct {
	authKey int64
	session int64
	// results maps a dispatched msg_id to its encoded rpc_result and, while the
	// source window lasts, its source encoder. A nil result
	// means the request is still running, or its result was over
	// rpcReplayMaxEntryBytes: either way a duplicate is dropped.
	results map[int64]*rpcReplayResult
	// order holds the msg_ids in results, oldest first.
	order []int64
	// recentlyEvictedIDs distinguishes an executed request evicted from results
	// from an unseen low-water msg_id. IDs are stored as compact int64 values;
	// expiry batches let the FIFO discard them without a per-ID time.Time.
	recentlyEvictedIDs  []int64
	recentlyEvictedHead int
	// recentlyEvictedSet gives bounded-time membership checks for low-water IDs.
	recentlyEvictedSet map[int64]struct{}
	// recentlyEvictedSetPeak triggers a rebuild after the live set halves.
	recentlyEvictedSetPeak   int
	recentlyEvictedBatches   []rpcReplayExpiryBatch
	recentlyEvictedBatchHead int
	recentlyEvictedEpoch     time.Time
	// sourceOrder contains IDs whose result still holds its encoder.
	sourceOrder []int64
	bytes       int
	// lowWater is the highest evicted msg_id. A msg_id at or below it may be a
	// resend of a forgotten request; recentlyEvicted distinguishes it from an
	// unseen msg_id that should receive bad_msg_notification 16.
	lowWater int64
	// answered is shared with the ACK bindings of this scope. reset drops it
	// with the results.
	answered *answeredRequests
	// parked holds the scopes left, the latest last. Only the current cache has
	// any.
	parked []*rpcReplayCache
}

// answeredRequests lists the latest requests answered in one cipher key and
// session, and which of them got an rpc_error. A copy of one is never run
// again, nor is anything at or below the replay cache's low-water mark. It is
// written under writeMu and read by the peer reader, which must not wait for
// that lock. A nil list holds nothing.
type answeredRequests struct {
	all, errored msgIDRing
	lowWater     atomic.Int64
}

// refuses reports whether replay admission will not execute msgID again.
func (a *answeredRequests) refuses(msgID int64) bool {
	return a != nil && (msgID <= a.lowWater.Load() || a.all.contains(msgID))
}

func (a *answeredRequests) failed(msgID int64) bool {
	return a != nil && a.errored.contains(msgID)
}

type msgIDRing struct {
	ids  [rpcReplayMaxEntries]atomic.Int64
	next int // guarded by writeMu
}

func (r *msgIDRing) add(msgID int64) {
	r.ids[r.next].Store(msgID)
	r.next = (r.next + 1) % len(r.ids)
}

func (r *msgIDRing) contains(msgID int64) bool {
	if msgID == 0 {
		return false
	}
	for i := range r.ids {
		if r.ids[i].Load() == msgID {
			return true
		}
	}
	return false
}

type rpcReplayExpiryBatch struct {
	expiresAfter time.Duration
	count        int
}

type rpcReplayResult struct {
	wire        []byte
	message     bin.Encoder
	legacyLayer bool
	// userID is the user the result was produced for, 0 when nobody was signed
	// in. removedUser marks the answer to the request that took that user off
	// the key.
	userID      int64
	removedUser bool
	failed      bool // the result is an rpc_error
}

// answers reports whether the result may be sent again to a request from
// userID. One produced while nobody was signed in may: its holder already got
// it. A signed-in user's goes to that user, and to a key with nobody signed in
// only for the request that removed them.
func (r *rpcReplayResult) answers(userID int64) bool {
	return r.userID == 0 || r.userID == userID || (userID == 0 && r.removedUser)
}

func (r *rpcReplayCache) reset(authKey, session int64) {
	*r = rpcReplayCache{authKey: authKey, session: session}
}

// switchTo parks the current scope and resumes authKey and session, so that
// what ran there is still known on the way back. When that leaves more than
// rpcReplayMaxParked scopes, the one left longest ago is forgotten and returned
// with the highest msg_id it ran.
func (r *rpcReplayCache) switchTo(authKey, session int64) (forgotten rpcScope, highest int64, ok bool) {
	if r.authKey == authKey && r.session == session {
		return rpcScope{}, 0, false
	}
	parked := r.parked
	r.parked = nil
	if len(r.order) > 0 || r.lowWater > 0 {
		left := *r
		parked = append(parked, &left)
	}
	if i := slices.IndexFunc(parked, func(p *rpcReplayCache) bool {
		return p.authKey == authKey && p.session == session
	}); i >= 0 {
		*r = *parked[i]
		parked = slices.Delete(parked, i, i+1)
	} else {
		r.reset(authKey, session)
	}
	if len(parked) > rpcReplayMaxParked {
		oldest := parked[0]
		parked = slices.Delete(parked, 0, 1)
		forgotten, ok = rpcScope{authKey: oldest.authKey, session: oldest.session}, true
		highest = oldest.lowWater
		if len(oldest.order) > 0 {
			highest = max(highest, slices.Max(oldest.order))
		}
	}
	bytes := 0
	for _, scope := range slices.Backward(parked) {
		if bytes+scope.bytes > rpcReplayMaxBytes {
			scope.releaseResults()
		}
		bytes += scope.bytes
	}
	r.parked = parked
	return forgotten, highest, ok
}

// switchReplayLocked makes the replay cache serve authKey and session. writeMu
// must be held.
func (c *Conn) switchReplayLocked(authKey, session int64) {
	if scope, highest, forgot := c.rpcReplay.switchTo(authKey, session); forgot {
		c.rpcOwners.seal(scope, highest)
	}
}

// releaseResults drops every stored result, so a resend is silently dropped.
func (r *rpcReplayCache) releaseResults() {
	for msgID := range r.results {
		r.results[msgID] = nil
	}
	r.sourceOrder = nil
	r.bytes = 0
}

// evictedIDs counts the IDs remembered as evicted in every scope kept.
func (r *rpcReplayCache) evictedIDs(now time.Time) int {
	count := len(r.recentlyEvictedIDs) - r.recentlyEvictedHead
	for _, scope := range r.parked {
		scope.pruneRecentlyEvicted(now)
		count += len(scope.recentlyEvictedIDs) - scope.recentlyEvictedHead
	}
	return count
}

// begin records msgID as dispatched unless it was seen before or the bounded
// tombstone budget is full. It reports how to treat a duplicate and any result
// to answer it with. A changed-family duplicate whose source encoder aged out
// is silently dropped instead of being answered with a result from the wrong
// constructor set. An evicted request is also dropped while its msg_id remains
// within the accepted time window; an unseen low-water msg_id gets the usual
// too-low response.
func (r *rpcReplayCache) begin(authKey, session, msgID int64, legacyLayer bool) (rpcReplayVerdict, *rpcReplayResult) {
	if r.authKey != authKey || r.session != session {
		r.reset(authKey, session)
	}
	now := time.Now()
	r.pruneRecentlyEvicted(now)
	if result, ok := r.results[msgID]; ok {
		if result == nil {
			return rpcReplayDrop, nil
		}
		if legacyLayer != result.legacyLayer && result.message == nil {
			return rpcReplayDrop, nil
		}
		return rpcReplayAnswer, result
	}
	if msgID <= r.lowWater {
		if _, ok := r.recentlyEvictedSet[msgID]; ok {
			return rpcReplayDrop, nil
		}
		return rpcReplayTooLow, nil
	}
	if r.evictedIDs(now) >= rpcReplayAdmissionTombstones {
		return rpcReplayRateLimited, nil
	}
	if r.results == nil {
		r.results = make(map[int64]*rpcReplayResult)
	}
	r.results[msgID] = nil
	r.order = append(r.order, msgID)
	r.evict()
	return rpcReplayExecute, nil
}

// awaiting reports whether msgID is dispatched in this scope and still has no
// remembered result.
func (r *rpcReplayCache) awaiting(authKey, session, msgID int64) bool {
	if r.authKey != authKey || r.session != session {
		return false
	}
	result, ok := r.results[msgID]
	return ok && result == nil
}

// answeredIn returns the answered requests of the scope, or nil when the cache
// holds another one.
func (r *rpcReplayCache) answeredIn(authKey, session int64) *answeredRequests {
	if r.authKey != authKey || r.session != session {
		return nil
	}
	if r.answered == nil {
		r.answered = new(answeredRequests)
		r.answered.lowWater.Store(r.lowWater)
	}
	return r.answered
}

// assign gives the stored result of msgID, produced for nobody, to userID.
func (r *rpcReplayCache) assign(authKey, session, msgID, userID int64) {
	if r.authKey != authKey || r.session != session {
		return
	}
	if result := r.results[msgID]; result != nil && result.userID == 0 {
		result.userID = userID
	}
}

// claimBindResult gives this frame's bind result to the owner the connection
// adopted from it.
func (c *Conn) claimBindResult(userID int64) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	// Only the first adoption names the bind's owner, even when it is nobody.
	c.rpcReplay.assign(c.authKey.IntID(), c.sessionID, c.bindResultMsgID, userID)
	c.bindResultMsgID = 0
}

// record stores the encoded rpc_result sent for msgID. A result over the
// per-entry cap is not stored, leaving the request answered without a body.
func (r *rpcReplayCache) record(authKey, session, msgID int64, result rpcReplayResult) {
	if !r.awaiting(authKey, session, msgID) {
		return
	}
	answered := r.answeredIn(authKey, session)
	answered.all.add(msgID)
	if result.failed {
		answered.errored.add(msgID)
	}
	if len(result.wire) == 0 || len(result.wire) > rpcReplayMaxEntryBytes {
		return
	}
	r.results[msgID] = &result
	r.bytes += len(result.wire)
	if result.message != nil {
		r.sourceOrder = append(r.sourceOrder, msgID)
		r.evictSources()
	}
	r.evict()
}

// evictSources keeps the source encoders of this scope and the parked ones
// within one window, the scope left longest ago giving its up first. An encoder
// pins its whole object graph.
func (r *rpcReplayCache) evictSources() {
	held := len(r.sourceOrder)
	for _, scope := range r.parked {
		held += len(scope.sourceOrder)
	}
	for _, scope := range r.parked {
		for held > rpcReplayMaxSources && len(scope.sourceOrder) > 0 {
			scope.releaseOldestSource()
			held--
		}
	}
	for len(r.sourceOrder) > rpcReplayMaxSources {
		r.releaseOldestSource()
	}
}

func (r *rpcReplayCache) releaseOldestSource() {
	oldest := r.sourceOrder[0]
	r.sourceOrder[0] = 0
	r.sourceOrder = r.sourceOrder[1:]
	if result := r.results[oldest]; result != nil {
		result.message = nil
	}
}

func (r *rpcReplayCache) evict() {
	for len(r.order) > rpcReplayMaxEntries || r.bytes > rpcReplayMaxBytes {
		oldest := r.order[0]
		r.order = r.order[1:]
		if result := r.results[oldest]; result != nil {
			r.bytes -= len(result.wire)
		}
		delete(r.results, oldest)
		r.lowWater = max(r.lowWater, oldest)
		if r.answered != nil {
			r.answered.lowWater.Store(r.lowWater)
		}
		r.rememberEvicted(oldest)
	}
}

func (r *rpcReplayCache) rememberEvicted(msgID int64) {
	now := time.Now()
	if r.recentlyEvictedEpoch.IsZero() {
		r.recentlyEvictedEpoch = now
	}
	if r.recentlyEvictedSet == nil {
		r.recentlyEvictedSet = make(map[int64]struct{})
	}
	r.recentlyEvictedSet[msgID] = struct{}{}
	if len(r.recentlyEvictedSet) > r.recentlyEvictedSetPeak {
		r.recentlyEvictedSetPeak = len(r.recentlyEvictedSet)
	}
	bucket := int64(now.Sub(r.recentlyEvictedEpoch) / time.Second)
	expiresAfter := time.Duration((bucket+1)*int64(time.Second)) + rpcReplayDispatchWindow
	last := len(r.recentlyEvictedBatches) - 1
	if last >= r.recentlyEvictedBatchHead && r.recentlyEvictedBatches[last].expiresAfter == expiresAfter {
		r.recentlyEvictedBatches[last].count++
	} else {
		r.recentlyEvictedBatches = append(r.recentlyEvictedBatches, rpcReplayExpiryBatch{
			expiresAfter: expiresAfter,
			count:        1,
		})
	}
	r.recentlyEvictedIDs = append(r.recentlyEvictedIDs, msgID)
}

func (r *rpcReplayCache) pruneRecentlyEvicted(now time.Time) {
	if r.recentlyEvictedEpoch.IsZero() {
		return
	}
	elapsed := now.Sub(r.recentlyEvictedEpoch)
	for r.recentlyEvictedBatchHead < len(r.recentlyEvictedBatches) &&
		r.recentlyEvictedBatches[r.recentlyEvictedBatchHead].expiresAfter <= elapsed {
		batch := &r.recentlyEvictedBatches[r.recentlyEvictedBatchHead]
		end := r.recentlyEvictedHead + batch.count
		for _, msgID := range r.recentlyEvictedIDs[r.recentlyEvictedHead:end] {
			delete(r.recentlyEvictedSet, msgID)
		}
		r.recentlyEvictedHead += batch.count
		*batch = rpcReplayExpiryBatch{}
		r.recentlyEvictedBatchHead++
	}
	if r.recentlyEvictedHead == len(r.recentlyEvictedIDs) {
		r.recentlyEvictedIDs = nil
		r.recentlyEvictedHead = 0
		r.recentlyEvictedSet = nil
		r.recentlyEvictedSetPeak = 0
		r.recentlyEvictedBatches = nil
		r.recentlyEvictedBatchHead = 0
		r.recentlyEvictedEpoch = time.Time{}
		return
	}
	if len(r.recentlyEvictedSet)*2 < r.recentlyEvictedSetPeak {
		compacted := make(map[int64]struct{}, len(r.recentlyEvictedSet))
		for msgID := range r.recentlyEvictedSet {
			compacted[msgID] = struct{}{}
		}
		r.recentlyEvictedSet = compacted
		r.recentlyEvictedSetPeak = len(compacted)
	}
	if r.recentlyEvictedHead*2 >= len(r.recentlyEvictedIDs) {
		live := r.recentlyEvictedIDs[r.recentlyEvictedHead:]
		compacted := make([]int64, len(live))
		copy(compacted, live)
		r.recentlyEvictedIDs = compacted
		r.recentlyEvictedHead = 0
	}
	if r.recentlyEvictedBatchHead*2 >= len(r.recentlyEvictedBatches) {
		live := r.recentlyEvictedBatches[r.recentlyEvictedBatchHead:]
		compacted := make([]rpcReplayExpiryBatch, len(live))
		copy(compacted, live)
		r.recentlyEvictedBatches = compacted
		r.recentlyEvictedBatchHead = 0
	}
}

// retryAfter is how long until the first evicted IDs of any scope kept expire,
// and at least a second.
func (r *rpcReplayCache) retryAfter(now time.Time) time.Duration {
	wait, found := r.untilExpiry(now)
	for _, scope := range r.parked {
		if other, ok := scope.untilExpiry(now); ok && (!found || other < wait) {
			wait, found = other, true
		}
	}
	return max(wait, time.Second)
}

func (r *rpcReplayCache) untilExpiry(now time.Time) (time.Duration, bool) {
	if r.recentlyEvictedBatchHead >= len(r.recentlyEvictedBatches) || r.recentlyEvictedEpoch.IsZero() {
		return 0, false
	}
	elapsed := now.Sub(r.recentlyEvictedEpoch)
	return r.recentlyEvictedBatches[r.recentlyEvictedBatchHead].expiresAfter - elapsed, true
}

func requestAuthKeyID(req *Request) int64 {
	return crypto.AuthKey{ID: req.AuthKeyID}.IntID()
}

// requestCipherKeyID is the key the frame was encrypted with. The replay cache
// keys on it, not on the authorization key: binding a temporary key changes the
// latter while the cipher key, and so the cache's entries, stay the same.
func requestCipherKeyID(req *Request) int64 {
	return req.cipherAuthKeyID
}

// droppedRequestLogAttrs names a request that gets no rpc_result.
func droppedRequestLogAttrs(req *Request) []any {
	return []any{"msg_id", req.MsgID, "user_id", req.UserID, "auth_key_id", requestAuthKeyID(req)}
}

// logDroppedRequest says why req gets no rpc_result. A client repeats a msg_id
// at will, so the line is sampled.
func (c *Conn) logDroppedRequest(sampler *logSampler, level slog.Level, message string, req *Request) {
	if suppressed, ok := sampler.allow(c.clock.Now(), preAuthLogInterval); ok {
		c.log.Log(req.Ctx, level, message, append(droppedRequestLogAttrs(req), "suppressed", suppressed)...)
	}
}

// flushDroppedRequestLogs writes the counts still held when the connection ends.
func (c *Conn) flushDroppedRequestLogs() {
	now := c.clock.Now()
	if suppressed, ok := c.otherAuthorizationLog.flush(now); ok {
		c.log.Info(otherAuthorizationMessage, "suppressed", suppressed)
	}
	if suppressed, ok := c.otherUserResultLog.flush(now); ok {
		c.log.Info(otherUserResultMessage, "suppressed", suppressed)
	}
	if suppressed, ok := c.forgottenRequestLog.flush(now); ok {
		c.log.Warn(forgottenRequestMessage, "suppressed", suppressed)
	}
	if suppressed, ok := c.duplicateRequestLog.flush(now); ok {
		c.log.Info(duplicateRequestMessage, "suppressed", suppressed)
	}
}

// admitContentRPC reports whether req, a content request, should be executed.
// A duplicate of an answered request is answered again with the stored
// rpc_result under a fresh server msg_id; a duplicate of a running request, of
// one whose result was too large to keep, or of one answered for another user,
// is dropped. An evicted request is
// dropped while its msg_id remains acceptable, while an unseen request below
// the low-water mark gets bad_msg_notification 16 so the client can correct it.
// New requests are rate-limited when the per-connection tombstone budget is full.
// A request that already ran on this connection for another user or
// authorization key is dropped, even after the replay cache forgot it.
func (c *Conn) admitContentRPC(req *Request) (bool, error) {
	writeCtx, cancel := c.boundedWriteContext(context.WithoutCancel(req.Ctx))
	defer cancel()

	var sendErr error
	c.writeMu.Lock()
	layer, known := c.DeclaredLayer()
	legacyLayer := layercompat.NeedsLegacyConstructors(layer, known)
	c.switchReplayLocked(requestCipherKeyID(req), req.SessionID)
	verdict, result := c.rpcReplay.begin(requestCipherKeyID(req), req.SessionID, req.MsgID, legacyLayer)
	message := rpcMessage{scope: rpcScope{authKey: requestCipherKeyID(req), session: req.SessionID}, msgID: req.MsgID}
	_, taken := c.rpcOwners.owners[message]
	sameOwner := c.rpcOwners.claim(message, rpcOwner{userID: req.UserID, authKeyID: requestAuthKeyID(req)})
	switch verdict {
	case rpcReplayExecute:
		c.writeMu.Unlock()
		switch {
		case sameOwner:
		case taken:
			c.logDroppedRequest(&c.otherAuthorizationLog, slog.LevelInfo, otherAuthorizationMessage, req)
		default:
			// Refused by what the ledger forgot, so it may never have run and
			// its client gets no answer.
			c.logDroppedRequest(&c.forgottenRequestLog, slog.LevelWarn, forgottenRequestMessage, req)
		}
		return sameOwner, nil
	case rpcReplayDrop:
		c.writeMu.Unlock()
		c.logDroppedRequest(&c.duplicateRequestLog, slog.LevelInfo, duplicateRequestMessage, req)
		return false, nil
	case rpcReplayAnswer:
		if !result.answers(req.UserID) {
			c.writeMu.Unlock()
			c.logDroppedRequest(&c.otherUserResultLog, slog.LevelInfo, otherUserResultMessage, req)
			return false, nil
		}
		c.answeredLocked(req.MsgID)
		// sendLocked encrypts in place, so the stored result is copied. A
		// connection may have declared another layer since the original
		// execution; re-encode its source result when that changes the
		// constructor family while keeping the original request deduplicated.
		wire := result.wire
		layer, known = c.DeclaredLayer()
		if layercompat.NeedsLegacyConstructors(layer, known) != result.legacyLayer {
			if result.message == nil {
				c.writeMu.Unlock()
				c.logDroppedRequest(&c.duplicateRequestLog, slog.LevelInfo, duplicateRequestMessage, req)
				return false, nil
			}
			wire, sendErr = encodeReplayResult(req.MsgID, result.message, layer, known)
			if sendErr != nil {
				c.writeMu.Unlock()
				return false, fmt.Errorf("re-encode duplicate result for declared layer %d: %w", layer, sendErr)
			}
		}
		sendErr = c.sendLockedWithWriteTime(writeCtx, proto.MessageServerResponse, &bin.Buffer{Buf: slices.Clone(wire)}, c.replyStamp(req), true)
	case rpcReplayTooLow:
		b, err := encodeBadMsgTooLow(req)
		if err != nil {
			c.writeMu.Unlock()
			return false, err
		}
		c.answeredLocked(req.MsgID)
		sendErr = c.sendLockedWithWriteTime(writeCtx, proto.MessageServerResponse, &b, c.replyStamp(req), true)
	case rpcReplayRateLimited:
		wait := c.rpcReplay.retryAfter(time.Now())
		seconds := int((wait + time.Second - 1) / time.Second)
		c.writeMu.Unlock()
		// This request was not dispatched, so don't reserve its msg_id. Tell
		// the client when enough expired replay IDs will free bounded capacity.
		return false, c.SendErr(req, tgerr.New(420, fmt.Sprintf("FLOOD_WAIT_%d", seconds)))
	}
	c.writeMu.Unlock()
	if sendErr != nil {
		if closeErr := c.closeAfterSendFailure(sendErr); closeErr != nil {
			sendErr = errors.Join(sendErr, fmt.Errorf("close failed RPC transport: %w", closeErr))
		}
		return false, fmt.Errorf("answer duplicate request: %w", sendErr)
	}
	return false, nil
}

func encodeBadMsgTooLow(req *Request) (bin.Buffer, error) {
	var b bin.Buffer
	if err := (&mt.BadMsgNotification{
		BadMsgID:    req.MsgID,
		BadMsgSeqno: req.seqNo,
		ErrorCode:   badMsgIDTooLow,
	}).Encode(&b); err != nil {
		return bin.Buffer{}, fmt.Errorf("encode bad_msg_notification: %w", err)
	}
	return b, nil
}

func encodeReplayResult(msgID int64, message bin.Encoder, layer int64, known bool) ([]byte, error) {
	var result bin.Buffer
	if err := layercompat.ForLayer(message, layer, known).Encode(&result); err != nil {
		return nil, fmt.Errorf("encode layer-compatible result: %w", err)
	}
	var wire bin.Buffer
	if err := (&proto.Result{RequestMessageID: msgID, Result: result.Raw()}).Encode(&wire); err != nil {
		return nil, fmt.Errorf("encode result envelope: %w", err)
	}
	return wire.Copy(), nil
}
