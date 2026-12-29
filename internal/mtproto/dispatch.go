package mtproto

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/teagramhq/teagram-server/internal/store"
)

// AuthKeyKind classifies the key a frame was encrypted with. One value per
// state keeps "bound but not temporary" unrepresentable.
type AuthKeyKind uint8

const (
	// AuthKeyUnknown is the zero value: a Request whose key kind was never set.
	// The temporary-key gate and the bind refuse it, so a Request built without
	// its kind fails closed instead of reading as a permanent key.
	AuthKeyUnknown AuthKeyKind = iota
	// AuthKeyPermanent is a permanent key, whose authorization is its own.
	AuthKeyPermanent
	// AuthKeyTemporaryUnbound is a temporary key no permanent key has bound. It
	// has no authorization, so only pre-auth methods run on it.
	AuthKeyTemporaryUnbound
	// AuthKeyTemporaryBound is a temporary key bound to a permanent key. Its
	// authorization is that permanent key's.
	AuthKeyTemporaryBound
)

// Request represents a decrypted MTProto RPC request handed to a Handler.
type Request struct {
	// AuthKeyID is the permanent authorization key ID for the session. For an
	// unbound temporary key it is the temporary key's own ID.
	AuthKeyID [8]byte
	// UserID is the user bound to the auth key, or 0 when unbound.
	// Auth-key/user binding is wired in a later task; it stays 0 here.
	UserID int64
	// Provisional is true when the bound user is username-mode and has not
	// yet completed sign-in (no verifier stored). It is derived from the
	// AuthKeyByID lookup that already runs per frame, never an extra query.
	Provisional bool
	// KeyKind is the kind of key the frame was encrypted with, independently of
	// the resolved authorization identity. A bound temporary key answers for its
	// permanent key; an unbound one has no authorization of its own.
	KeyKind AuthKeyKind
	// ClientAddr is the peer address of the connection this request arrived on,
	// read off the socket at accept. It is the only address the server has, and
	// it is never derived from anything the client sends: MTProto carries no
	// client-supplied address, and a header on this protocol would be forgeable
	// anyway. The zero value means the socket had no address the server could
	// parse — a transport-layer fault a handler must decide about explicitly,
	// never a bucket to group requests into.
	ClientAddr netip.Addr
	// RateLimitListener is the immutable listener scope assigned at accept.
	// It is never selected from Host, Origin, forwarded headers, or RPC input.
	RateLimitListener store.RateLimitListener
	// conn is the accepted connection that supplies the immutable listener policy.
	conn *Conn
	// cipherAuthKeyID is the ID of the key the frame was decrypted with. Unlike
	// AuthKeyID it does not change when a temporary key binds.
	cipherAuthKeyID int64
	// ClientAddrFromProxyV2 is true when ClientAddr came from an allowlisted
	// PROXY v2 header rather than the socket peer.
	ClientAddrFromProxyV2 bool
	// ReCaptchaToken is the client token from invokeWithReCaptcha. It is
	// populated only for supported auth methods and must not be logged or
	// retained after the request.
	ReCaptchaToken string
	// AuthorizationMetadata is the bounded initConnection device description
	// for this connection, copied onto each request until the auth key is bound.
	AuthorizationMetadata AuthorizationMetadata
	// SessionID is the MTProto session ID from the decrypted message.
	SessionID int64
	// MsgID is the message ID of the request, used as the RPC result target.
	MsgID int64
	// ReceivedAt is when the connection reader received this frame. A zero
	// value means the transport did not record a receive timestamp.
	ReceivedAt time.Time
	// seqNo is the request's msg_seqno, echoed by a bad_msg_notification. An
	// odd one marks a content message owed an acknowledgement.
	seqNo int
	// Buf holds the packed plaintext message body as received after decryption.
	Buf *bin.Buffer
	// Body is the decoded RPC body cursor. It starts at Buf and moves through
	// invocation wrappers; gzip decoding replaces it while Buf keeps the packed
	// bytes.
	Body *bin.Buffer
	// Ctx is the request context.
	Ctx context.Context
	// CompletionCtx is the admitted request context without connection-scoped
	// peer cancellation. It retains the shared RPC deadline and server cutoff
	// for work that must finish after a committed first phase.
	CompletionCtx context.Context
	// admission is shared by serial RPCs queued inside one message container.
	admission *rpcAdmission
	// contextCanceled records whether the request context was canceled before
	// normal handler cleanup canceled its child context.
	contextCanceled bool
	// gzipBody caches a safely decoded request body for scheduling and dispatch.
	gzipBody *bin.Buffer
	// frame is shared by every request the same frame carried.
	frame *frameInspection
	// ackQueued is set when the container or concurrent scheduler already
	// queued the message's acknowledgement.
	ackQueued bool
	// ackAdmission carries the prefetched frame's ACK deadline into dispatch.
	ackAdmission *readAheadAckAdmission
	// declaredLayerRecorded is set before concurrent dispatch so a worker does
	// not apply an older request's wrapper after a newer declaration arrived.
	declaredLayerRecorded bool
	// contentRPCAdmitted records that concurrent dispatch performed replay
	// admission before recording an invokeWithLayer declaration.
	contentRPCAdmitted bool
	// selfRevocation is captured before a revocation handler consumes its body.
	selfRevocation bool
	// offServeLoop marks a request running beside the serve loop.
	offServeLoop bool
	// signedInUserID is the user this request signed in, 0 if it signed none in.
	signedInUserID int64
	// removedNoUser is set by a revocation that found no user to remove.
	removedNoUser bool
	// sessionCreatedBarrier keeps pushes queued until an accepted layer
	// declaration has been applied to this connection.
	sessionCreatedBarrier *sessionCreatedBarrier
	// barrierLender is the container request that lent this entry the barrier.
	barrierLender *Request
	// msgIDTimeChecked records that concurrent dispatch validated the request
	// before replay admission, so a queued worker does not validate it again.
	msgIDTimeChecked bool

	// rpcMethod and rpcResult are set by the dispatcher and reply path for the
	// optional RPC tracing boundary. rpcTypeID supports acknowledgement failure
	// diagnostics, while rpcLogMethod preserves a decoded method before dispatch.
	// They stay inside this package so request data cannot become trace data.
	rpcMethod    string
	rpcTypeID    uint32
	rpcTypeIDSet bool
	rpcLogMethod string
	rpcResult    RPCResultClass
	rpcStart     func(string)
}

// RecordSignedInUser records that the request's answer belongs to userID, the
// user it signed in. Its UserID is the identity its frame arrived with, which a
// login, or an earlier entry of the same container, leaves behind.
func (r *Request) RecordSignedInUser(userID int64) {
	r.signedInUserID = userID
}

// SignedInUser is the user recorded by RecordSignedInUser, 0 if none was.
func (r *Request) SignedInUser() int64 {
	return r.signedInUserID
}

// RecordNoUserRemoved records that a revocation found no user on its key, so
// its success leaves the authorization as it was.
func (r *Request) RecordNoUserRemoved() {
	r.removedNoUser = true
}

// RemovedNoUser reports whether RecordNoUserRemoved was called.
func (r *Request) RemovedNoUser() bool {
	return r.removedNoUser
}

// Temporary reports whether the frame was encrypted with a temporary key,
// bound or not.
func (r *Request) Temporary() bool {
	return r != nil && (r.KeyKind == AuthKeyTemporaryUnbound || r.KeyKind == AuthKeyTemporaryBound)
}

func (r *Request) completeSessionCreatedBarrier(c *Conn, err error) error {
	if r == nil || r.sessionCreatedBarrier == nil {
		return nil
	}
	barrier := r.sessionCreatedBarrier
	r.sessionCreatedBarrier = nil
	// Drop the lender here: a queued request would otherwise keep the
	// container's frame, with all that was inflated from it, while it runs.
	lender := r.barrierLender
	r.barrierLender = nil
	// An entry that ends without an accepted declaration returns the barrier:
	// a later entry may still declare the layer queued pushes must use.
	if lender != nil && !r.declaredLayerRecorded && err == nil {
		barrier.allowIndependentPushes()
		lender.sessionCreatedBarrier = barrier
		return nil
	}
	return c.completeSessionCreated(barrier, err)
}

// AuthenticatedAccountID returns the account resolved for a bound key on a
// server-owned connection. Synthetic dispatcher requests cannot establish this
// authentication boundary by setting UserID alone.
func (r *Request) AuthenticatedAccountID() int64 {
	if r == nil || r.conn == nil || r.UserID <= 0 {
		return 0
	}
	if r.KeyKind != AuthKeyPermanent && r.KeyKind != AuthKeyTemporaryBound {
		return 0
	}
	return r.UserID
}

// Tailnet reports whether this request arrived through a listener configured
// for the tailnet path.
func (r *Request) Tailnet() bool {
	return r != nil && r.conn != nil && r.conn.listenerPath == ListenerPathTailnet
}

// MarkRequestTailnetForTesting is a test-only helper that marks a synthetic
// request for internal API tests. Served production requests get this value
// only from their accepted Conn.
func MarkRequestTailnetForTesting(r *Request) {
	if r != nil {
		r.conn = &Conn{listenerPath: ListenerPathTailnet}
	}
}

// Handler processes decrypted MTProto requests.
type Handler interface {
	OnMessage(c *Conn, req *Request) error
}

// InvokeWithReCaptchaPolicy reports whether the active handler accepts the
// invokeWithReCaptcha envelope. Handler decorators that forward dispatch must
// forward this policy too so ACK classification matches the final dispatcher.
type InvokeWithReCaptchaPolicy interface {
	AllowsInvokeWithReCaptcha() bool
}

func handlerAllowsInvokeWithReCaptcha(handler Handler) bool {
	policy, ok := handler.(InvokeWithReCaptchaPolicy)
	return !ok || policy.AllowsInvokeWithReCaptcha()
}

// SignUpPolicy reports whether the active handler can admit auth.signUp at
// all. Handler decorators must forward it for the same reason as
// InvokeWithReCaptchaPolicy.
type SignUpPolicy interface {
	AllowsSignUp() bool
}

func handlerAllowsSignUp(handler Handler) bool {
	policy, ok := handler.(SignUpPolicy)
	return !ok || policy.AllowsSignUp()
}

var _ Handler = HandlerFunc(nil)

// HandlerFunc adapts a function to the Handler interface.
type HandlerFunc func(c *Conn, req *Request) error

// OnMessage implements Handler.
func (h HandlerFunc) OnMessage(c *Conn, req *Request) error {
	return h(c, req)
}

// ConcurrentRPCClassifier opts explicitly selected RPCs into concurrent
// dispatch with later requests on the same connection. Only requests whose
// result does not depend on per-connection request order are eligible.
type ConcurrentRPCClassifier interface {
	CanRunConcurrently(typeID uint32) bool
}

// ConcurrentRPCBarrierClassifier marks requests that must wait for concurrent
// work already admitted on the same connection before they are dispatched.
type ConcurrentRPCBarrierClassifier interface {
	MustWaitForConcurrentRPC(typeID uint32) bool
}

type concurrentRPCHandler struct {
	next    Handler
	typeIDs map[uint32]struct{}
}

func (h *concurrentRPCHandler) OnMessage(c *Conn, req *Request) error {
	return h.next.OnMessage(c, req)
}

func (h *concurrentRPCHandler) AllowsInvokeWithReCaptcha() bool {
	return handlerAllowsInvokeWithReCaptcha(h.next)
}

func (h *concurrentRPCHandler) AllowsSignUp() bool {
	return handlerAllowsSignUp(h.next)
}

func (h *concurrentRPCHandler) CanRunConcurrently(typeID uint32) bool {
	_, ok := h.typeIDs[typeID]
	return ok
}

func (h *concurrentRPCHandler) MustWaitForConcurrentRPC(typeID uint32) bool {
	classifier, ok := h.next.(ConcurrentRPCBarrierClassifier)
	return ok && classifier.MustWaitForConcurrentRPC(typeID)
}

// ConcurrentRPCs marks the listed RPC constructors as safe to run while later
// requests on the same connection are dispatched. InvokeWithLayer and
// InvokeWithoutUpdates envelopes are transparent; stateful wrappers,
// dependencies, and containers remain serial.
func ConcurrentRPCs(next Handler, typeIDs ...uint32) Handler {
	if next == nil || len(typeIDs) == 0 {
		return next
	}
	registered := make(map[uint32]struct{}, len(typeIDs))
	for _, id := range typeIDs {
		registered[id] = struct{}{}
	}
	return &concurrentRPCHandler{next: next, typeIDs: registered}
}

type concurrentRPCBarrierHandler struct {
	next    Handler
	typeIDs map[uint32]struct{}
}

func (h *concurrentRPCBarrierHandler) OnMessage(c *Conn, req *Request) error {
	return h.next.OnMessage(c, req)
}

func (h *concurrentRPCBarrierHandler) AllowsInvokeWithReCaptcha() bool {
	return handlerAllowsInvokeWithReCaptcha(h.next)
}

func (h *concurrentRPCBarrierHandler) AllowsSignUp() bool {
	return handlerAllowsSignUp(h.next)
}

func (h *concurrentRPCBarrierHandler) CanRunConcurrently(typeID uint32) bool {
	classifier, ok := h.next.(ConcurrentRPCClassifier)
	return ok && classifier.CanRunConcurrently(typeID)
}

func (h *concurrentRPCBarrierHandler) MustWaitForConcurrentRPC(typeID uint32) bool {
	if _, ok := h.typeIDs[typeID]; ok {
		return true
	}
	classifier, ok := h.next.(ConcurrentRPCBarrierClassifier)
	return ok && classifier.MustWaitForConcurrentRPC(typeID)
}

// ConcurrentRPCBarriers marks the listed methods to wait for already-admitted
// concurrent RPCs before dispatch. Concurrent classification on next is
// forwarded so the policies can be composed around one handler.
func ConcurrentRPCBarriers(next Handler, typeIDs ...uint32) Handler {
	if next == nil || len(typeIDs) == 0 {
		return next
	}
	registered := make(map[uint32]struct{}, len(typeIDs))
	for _, id := range typeIDs {
		registered[id] = struct{}{}
	}
	return &concurrentRPCBarrierHandler{next: next, typeIDs: registered}
}

func declaredLayerFromBody(body *bin.Buffer) (int, bool) {
	if body == nil {
		return 0, false
	}
	b := &bin.Buffer{Buf: body.Buf}
	id, err := b.PeekID()
	if err != nil {
		return 0, false
	}
	obj := &peekIDObject{}
	var declaredLayer int
	hasLayer := false
	// Only these envelopes let the dispatcher reach a nested declaration.
	// In particular, invokeAfterMsg refuses a wrapped query.
	for {
		var wrapper bin.Decoder
		var layer *tg.InvokeWithLayerRequest
		switch id {
		case tg.InvokeWithLayerRequestTypeID:
			layer = &tg.InvokeWithLayerRequest{Query: obj}
			wrapper = layer
		case tg.InitConnectionRequestTypeID:
			wrapper = &tg.InitConnectionRequest{Query: obj}
		case tg.InvokeWithoutUpdatesRequestTypeID:
			wrapper = &tg.InvokeWithoutUpdatesRequest{Query: obj}
		default:
			return declaredLayer, hasLayer
		}
		if err := wrapper.Decode(b); err != nil {
			return declaredLayer, hasLayer
		}
		if layer != nil {
			declaredLayer = layer.Layer
			hasLayer = true
		}
		id = obj.TypeID
	}
}

// inspectGZIPBudget is how many bytes of one frame's gzips are kept, and how far
// the checks ahead of dispatch go on inflating them. A gzip begun within it can
// still run to the decoder's own 10 MiB limit.
const inspectGZIPBudget = 10 << 20

// frameInspection is what has been read out of one frame's body. The reader, the
// checks ahead of dispatch and dispatch share it, so that they reuse what one of
// them inflated and draw on one budget. One goroutine holds it at a time.
type frameInspection struct {
	limit    int
	retained int
	// gzips is keyed by a gzip's encoded bytes.
	gzips   map[string]inflatedGZIP
	changes bodyChanges
	// own is the receipts of a frame that holds its own, under own.binding.
	own *readAheadAckAdmission
}

type inflatedGZIP struct {
	data []byte
	err  error
}

func newFrameInspection() *frameInspection {
	return &frameInspection{limit: inspectGZIPBudget}
}

// inflate returns what the gzip that b holds contains, and keeps it for whoever
// reads it next while the budget lasts. b is not consumed.
func (f *frameInspection) inflate(b *bin.Buffer) (*bin.Buffer, error) {
	if kept, ok := f.gzips[string(b.Buf)]; ok {
		return &bin.Buffer{Buf: kept.data}, kept.err
	}
	var packed proto.GZIP
	err := packed.Decode(&bin.Buffer{Buf: b.Buf})
	if f.retained < f.limit {
		if f.gzips == nil {
			f.gzips = make(map[string]inflatedGZIP)
		}
		f.gzips[string(b.Buf)] = inflatedGZIP{data: packed.Data, err: err}
		f.retained += len(b.Buf) + len(packed.Data)
	}
	return &bin.Buffer{Buf: packed.Data}, err
}

// release gives up the inflated bodies, and with them what they charged to the
// budget. The listing stays.
func (f *frameInspection) release() {
	f.gzips, f.retained = nil, 0
}

// inspect is inflate for a check ahead of dispatch: past the budget it inflates
// nothing and reports false.
func (f *frameInspection) inspect(b *bin.Buffer) (*bin.Buffer, bool, error) {
	if _, ok := f.gzips[string(b.Buf)]; !ok && f.retained >= f.limit {
		return nil, false, nil
	}
	inflated, err := f.inflate(b)
	return inflated, true, err
}

// inspection returns what has been read out of the frame that carried r.
func (r *Request) inspection() *frameInspection {
	if r.frame == nil {
		r.frame = newFrameInspection()
	}
	return r.frame
}

// Like dispatch, this opens containers but nothing inside a gzip.
func bodyHasDeclaredLayer(body *bin.Buffer, depth int, inspection *frameInspection) bool {
	if body == nil {
		return false
	}
	if depth >= 4 {
		// A deeper body may still contain invokeWithLayer. Keep dependent pushes
		// behind the barrier until dispatch resolves the declaration.
		return true
	}
	b := &bin.Buffer{Buf: body.Buf}
	id, err := b.PeekID()
	if err != nil {
		return false
	}
	switch id {
	case proto.GZIPTypeID:
		inflated, ok, err := inspection.inspect(b)
		if !ok {
			return true
		}
		if err != nil {
			return false
		}
		_, hasLayer := declaredLayerFromBody(inflated)
		return hasLayer
	case proto.MessageContainerTypeID:
		var container proto.MessageContainer
		if err := container.Decode(b); err != nil {
			return false
		}
		for _, message := range container.Messages {
			if bodyHasDeclaredLayer(&bin.Buffer{Buf: message.Body}, depth+1, inspection) {
				return true
			}
		}
		return false
	default:
		_, hasLayer := declaredLayerFromBody(b)
		return hasLayer
	}
}

func requestBodyHasDeclaredLayer(req *Request) bool {
	if req == nil {
		return false
	}
	body := req.BodyBuffer()
	if body == nil {
		return false
	}
	b := &bin.Buffer{Buf: body.Buf}
	id, err := b.PeekID()
	if err != nil {
		return false
	}
	if id != proto.GZIPTypeID {
		return bodyHasDeclaredLayer(body, 0, req.inspection())
	}
	// Dispatch needs this one whatever the budget says.
	if req.gzipBody == nil {
		inflated, err := req.inspection().inflate(b)
		if err != nil {
			return false
		}
		req.gzipBody = inflated
	}
	_, hasLayer := declaredLayerFromBody(req.gzipBody)
	return hasLayer
}

func requestBindsAuthorization(body *bin.Buffer, authorizationID int64, depth int) bool {
	return requestBindsAuthorizationWithPolicy(body, authorizationID, depth, true)
}

func requestBindsAuthorizationWithPolicy(body *bin.Buffer, authorizationID int64, depth int, allowReCaptcha bool) bool {
	return requestBindsAuthorizationAtMessage(body, authorizationID, 0, depth, allowReCaptcha, false, AuthKeyUnknown, time.Time{}, nil)
}

// The arguments after allowReCaptcha are those of bodyChanges.judge.
func requestBindsAuthorizationAtMessage(body *bin.Buffer, authorizationID, messageID int64, depth int, allowReCaptcha, signUpClosed bool, keyKind AuthKeyKind, oldest time.Time, answered *answeredRequests) bool {
	changes := newFrameInspection().list(body, messageID, depth, allowReCaptcha)
	binds, _ := changes.newest(authorizationID, keyKind, signUpClosed, oldest, answered)
	return binds
}

// authorizationChange is one request that can change the authorization.
type authorizationChange struct {
	msgID   int64
	after   int64 // the invokeAfterMsg dependency, 0 when there is none
	running bool  // taken up by dispatch, so no longer bound by the msg_id window
}

// listedContainerDepth is the depth from which a container is no longer opened
// ahead of dispatch.
const listedContainerDepth = 4

// bodyChanges lists what in a body could change an authorization, whatever key
// it is judged under and whenever. Listing inflates, judging does not, so a body
// is listed once and judged as often as the answer can differ.
type bodyChanges struct {
	listed bool
	// unlisted reports that not all could be listed: the body nests too deeply,
	// does not decode as a container or inflates past the budget.
	unlisted bool
	requests []listedRequest
}

type listedRequest struct {
	msgID     int64
	after     int64  // the invokeAfterMsg dependency, 0 when there is none
	method    uint32 // 0 when the request does not decode
	resetHash *int64 // account.resetAuthorization's target, nil when unreadable
}

// list returns what could change an authorization in body, the frame sent as
// message messageID, reading it on the first call only.
func (f *frameInspection) list(body *bin.Buffer, messageID int64, depth int, allowReCaptcha bool) *bodyChanges {
	if !f.changes.listed {
		f.changes.listed = true
		f.changes.add(f, body, messageID, depth, allowReCaptcha)
	}
	return &f.changes
}

// add lists body, sent as message messageID. Like dispatch, it opens containers
// but nothing inside a gzip.
func (c *bodyChanges) add(inspection *frameInspection, body *bin.Buffer, messageID int64, depth int, allowReCaptcha bool) {
	if body == nil {
		return
	}
	b := &bin.Buffer{Buf: body.Buf}
	id, err := b.PeekID()
	if err != nil {
		return
	}
	if depth >= listedContainerDepth && (id == proto.GZIPTypeID || id == proto.MessageContainerTypeID) {
		// Dispatch still unwraps containers at this depth. Hold later ACKs
		// because a deeper request may revoke or replace this authorization.
		c.unlisted = true
		return
	}
	switch id {
	case proto.MessageContainerTypeID:
		var container proto.MessageContainer
		if err := container.Decode(b); err != nil {
			// A container's own msg_id is not checked before it is decoded.
			c.unlisted = true
			return
		}
		for _, message := range container.Messages {
			c.add(inspection, &bin.Buffer{Buf: message.Body}, message.ID, depth+1, allowReCaptcha)
		}
		return
	case proto.GZIPTypeID:
		inflated, ok, err := inspection.inspect(b)
		if !ok {
			c.unlisted = true
			return
		}
		if err != nil {
			c.requests = append(c.requests, listedRequest{msgID: messageID})
			return
		}
		b = inflated
		if id, err = b.PeekID(); err != nil {
			return
		}
	}
	id, after, alwaysRefused, err := enclosedInvokeMethodID(b, id, allowReCaptcha, messageID, nil)
	if alwaysRefused {
		return
	}
	request := listedRequest{msgID: messageID, after: after, method: id}
	switch {
	case err != nil:
		request.method = 0
	case id == tg.AccountResetAuthorizationRequestTypeID:
		var reset tg.AccountResetAuthorizationRequest
		if reset.Decode(b) == nil {
			request.resetHash = &reset.Hash
		}
	case id == tg.AuthBindTempAuthKeyRequestTypeID,
		id == tg.AuthCheckPasswordRequestTypeID,
		id == tg.AuthLogOutRequestTypeID,
		id == tg.AuthSignInRequestTypeID,
		id == tg.AuthSignUpRequestTypeID:
	default:
		return
	}
	c.requests = append(c.requests, request)
}

// judge visits every listed request that can change the authorization, and
// reports whether there may be more than it can visit. keyKind is the kind of
// the key the frame was encrypted with; AuthKeyUnknown counts every change. A
// msg_id older than oldest is refused unexecuted, so it changes nothing; oldest
// is zero when msg_id time is not checked. So does one answered refuses, or one
// waiting on a request that failed. With signUpClosed the listener refuses every
// auth.signUp.
func (c *bodyChanges) judge(authorizationID int64, keyKind AuthKeyKind, signUpClosed bool, oldest time.Time, answered *answeredRequests, visit func(authorizationChange)) bool {
	unlisted := c.unlisted
	for _, request := range c.requests {
		// Dispatch refuses such a message, whatever it holds, without running it.
		if (!oldest.IsZero() && msgIDTime(request.msgID).Before(oldest)) ||
			answered.refuses(request.msgID) || answered.failed(request.after) {
			continue
		}
		switch {
		case request.method == 0:
			unlisted = true
		case request.changesAuthorization(authorizationID, keyKind, signUpClosed):
			visit(authorizationChange{msgID: request.msgID, after: request.after})
		}
	}
	return unlisted
}

// newest reports whether anything listed can still change the authorization,
// and the newest msg_id among those changes: 0 when there is none or they cannot
// all be listed.
func (c *bodyChanges) newest(authorizationID int64, keyKind AuthKeyKind, signUpClosed bool, oldest time.Time, answered *answeredRequests) (bool, int64) {
	found, newest := false, int64(0)
	unlisted := c.judge(authorizationID, keyKind, signUpClosed, oldest, answered,
		func(change authorizationChange) { found, newest = true, max(newest, change.msgID) })
	if unlisted {
		return true, 0
	}
	return found, newest
}

func (r listedRequest) changesAuthorization(authorizationID int64, keyKind AuthKeyKind, signUpClosed bool) bool {
	// An unbound temporary key can bind and nothing else here. Every other
	// kind of key is refused a bind.
	if keyKind == AuthKeyTemporaryUnbound {
		return r.method == tg.AuthBindTempAuthKeyRequestTypeID
	}
	switch r.method {
	case tg.AuthBindTempAuthKeyRequestTypeID:
		return keyKind == AuthKeyUnknown
	case tg.AuthCheckPasswordRequestTypeID,
		tg.AuthLogOutRequestTypeID,
		tg.AuthSignInRequestTypeID:
		return true
	case tg.AuthSignUpRequestTypeID:
		return !signUpClosed
	case tg.AccountResetAuthorizationRequestTypeID:
		return r.resetHash == nil || *r.resetHash == authorizationID
	default:
		return false
	}
}

func requestIsSelfRevocation(req *Request) bool {
	if req == nil {
		return false
	}
	if req.selfRevocation {
		return true
	}
	if req.rpcTypeIDSet {
		switch req.rpcTypeID {
		case tg.AuthLogOutRequestTypeID:
			return true
		case tg.AccountResetAuthorizationRequestTypeID:
		default:
			return false
		}
	}
	body := req.Buf
	if req.gzipBody != nil {
		body = req.gzipBody
	}
	if body == nil {
		body = req.BodyBuffer()
	}
	if body == nil {
		return false
	}
	b := &bin.Buffer{Buf: body.Buf}
	id, err := b.PeekID()
	if err != nil {
		return false
	}
	id, _, _, err = enclosedInvokeMethodID(b, id, true, req.MsgID, nil)
	if err != nil || (req.rpcTypeIDSet && req.rpcTypeID != id) {
		return false
	}
	switch id {
	case tg.AuthLogOutRequestTypeID:
		return true
	case tg.AccountResetAuthorizationRequestTypeID:
		var reset tg.AccountResetAuthorizationRequest
		if err := reset.Decode(b); err != nil {
			return false
		}
		return reset.Hash == AuthKeyIDInt64(req.AuthKeyID)
	default:
		return false
	}
}

// concurrentRPCMethodID returns a direct method ID through the two stateless
// envelopes used around ordinary client requests. Other wrappers retain their
// sequencing semantics and cannot opt a request into concurrent dispatch.
type concurrentRPCMethod struct {
	typeID        uint32
	declaredLayer int
	hasLayer      bool
	valid         bool
}

func concurrentRPCMethodID(body *bin.Buffer) concurrentRPCMethod {
	if body == nil {
		return concurrentRPCMethod{}
	}
	b := &bin.Buffer{Buf: body.Buf}
	id, err := b.PeekID()
	if err != nil {
		return concurrentRPCMethod{}
	}
	var declaredLayer int
	hasDeclaredLayer := false
	for id == tg.InvokeWithLayerRequestTypeID || id == tg.InvokeWithoutUpdatesRequestTypeID {
		obj := &peekIDObject{}
		var wrapper bin.Decoder
		var layer *tg.InvokeWithLayerRequest
		switch id {
		case tg.InvokeWithLayerRequestTypeID:
			layer = &tg.InvokeWithLayerRequest{Query: obj}
			wrapper = layer
		case tg.InvokeWithoutUpdatesRequestTypeID:
			wrapper = &tg.InvokeWithoutUpdatesRequest{Query: obj}
		}
		if err := wrapper.Decode(b); err != nil {
			return concurrentRPCMethod{}
		}
		if layer != nil {
			declaredLayer = layer.Layer
			hasDeclaredLayer = true
		}
		id = obj.TypeID
	}
	if id == proto.MessageContainerTypeID || id == proto.GZIPTypeID || isInvokeWrapper(id) {
		return concurrentRPCMethod{}
	}
	return concurrentRPCMethod{
		typeID:        id,
		declaredLayer: declaredLayer,
		hasLayer:      hasDeclaredLayer,
		valid:         true,
	}
}

// BodyBuffer returns the logical RPC body. Request.Buf remains the packed
// plaintext frame while wrappers and gzip decoding update this cursor.
func (r *Request) BodyBuffer() *bin.Buffer {
	if r == nil {
		return nil
	}
	if r.Body != nil {
		return r.Body
	}
	return r.Buf
}

// Dispatcher routes requests to handlers keyed by TL constructor ID.
type Dispatcher struct {
	mux      sync.Mutex
	reqs     map[uint32]Handler
	methods  map[uint32]string
	fallback Handler
}

var _ Handler = (*Dispatcher)(nil)

// NewDispatcher creates an empty Dispatcher.
func NewDispatcher() *Dispatcher {
	return &Dispatcher{
		reqs:    map[uint32]Handler{},
		methods: map[uint32]string{},
	}
}

// Handle registers a handler for the given TL constructor ID.
func (d *Dispatcher) Handle(id uint32, h Handler) *Dispatcher {
	return d.HandleNamed(id, compiledMethodName(id), h)
}

// HandleNamed registers h with the fixed method name used by RPC tracing.
// The name is supplied by compiled server code, never by a request.
func (d *Dispatcher) HandleNamed(id uint32, name string, h Handler) *Dispatcher {
	d.mux.Lock()
	d.reqs[id] = h
	if canonical := sanitizeRPCMethod(name); canonical != UnknownRPCMethod {
		d.methods[id] = canonical
	} else {
		delete(d.methods, id)
	}
	d.mux.Unlock()
	return d
}

// HandleFunc registers a handler function for the given TL constructor ID.
func (d *Dispatcher) HandleFunc(id uint32, fn func(c *Conn, req *Request) error) *Dispatcher {
	return d.Handle(id, HandlerFunc(fn))
}

// HandleFuncNamed registers fn with the fixed method name used by RPC
// tracing. It is for handlers whose constructor is not present in the gotd
// generated registry.
func (d *Dispatcher) HandleFuncNamed(id uint32, name string, fn func(c *Conn, req *Request) error) *Dispatcher {
	return d.HandleNamed(id, name, HandlerFunc(fn))
}

// Fallback sets the handler invoked for unregistered constructor IDs.
func (d *Dispatcher) Fallback(h Handler) *Dispatcher {
	d.mux.Lock()
	d.fallback = h
	d.mux.Unlock()
	return d
}

// OnMessage implements Handler by peeking the request constructor ID and
// dispatching to the registered handler, else the fallback.
func (d *Dispatcher) OnMessage(c *Conn, req *Request) error {
	id, err := req.BodyBuffer().PeekID()
	if err != nil {
		return fmt.Errorf("peek id: %w", err)
	}
	req.rpcTypeID = id
	req.rpcTypeIDSet = true
	req.selfRevocation = requestIsSelfRevocation(req)
	if c != nil && needsAck(req.seqNo, id) {
		// Wrapper and gzip constructors are replaced before dispatch. Refresh
		// the queued acknowledgement with the leaf RPC used by its handler.
		c.queueRPCAck(req, id)
	}

	d.mux.Lock()
	h, ok := d.reqs[id]
	method := d.methods[id]
	fallback := d.fallback
	d.mux.Unlock()
	if method == "" {
		method = unknownRPCMethod
	}
	req.rpcMethod = method
	logMethod := method
	if logMethod == unknownRPCMethod {
		if decoded := compiledMethodName(id); decoded != "" {
			logMethod = decoded
		}
	}
	req.rpcLogMethod = logMethod
	if req.rpcStart != nil {
		req.rpcStart(method)
	}

	if ok {
		return h.OnMessage(c, req)
	}
	if fallback != nil {
		return fallback.OnMessage(c, req)
	}
	return markRequestFailureCause(requestFailureUnknownMethod, fmt.Errorf("unexpected type %#x", id))
}

func setRPCMethodForHandler(req *Request, id uint32, handler Handler) {
	if req == nil {
		return
	}
	method := ""
	if d, ok := handler.(*Dispatcher); ok {
		d.mux.Lock()
		method = d.methods[id]
		d.mux.Unlock()
	}
	if method == "" {
		method = compiledMethodName(id)
	}
	if method == "" {
		method = unknownRPCMethod
	}
	req.rpcLogMethod = method
}

// compiledMethodName resolves an id through gotd's generated type registry.
// The dispatcher records only ids explicitly registered by this process, so a
// valid method in the schema that this server does not handle still collapses
// to unknown at the tracing boundary.
func compiledMethodName(id uint32) string {
	name, ok := compiledMethodNames[id]
	if !ok {
		return ""
	}
	return name
}

var compiledMethodNames = func() map[uint32]string {
	methods := make(map[uint32]string)
	for id, name := range tg.TypesMap() {
		method, _, ok := strings.Cut(name, "#")
		if ok && strings.Contains(method, ".") {
			methods[id] = method
		}
	}
	return methods
}()

var compiledMethodVocabulary = func() map[string]struct{} {
	methods := make(map[string]struct{}, len(compiledMethodNames)+1)
	for _, name := range compiledMethodNames {
		methods[name] = struct{}{}
	}
	// gotd does not generate these custom teagram.* requests; the application
	// handlers provide their fixed names at registration.
	methods["messages.revokeExportedChatInvite"] = struct{}{}
	methods["teagram.createUserInvite"] = struct{}{}
	methods["teagram.listUserInvites"] = struct{}{}
	methods["teagram.revokeUserInvite"] = struct{}{}
	return methods
}()

// UnpackInvoke peels invokeWithLayer, initConnection and invokeWithoutUpdates
// wrappers off the request buffer before delegating to next, leaving the buffer
// positioned at the inner query. Mirrors gotd tgtest/middleware.go.
func UnpackInvoke(next Handler) Handler {
	return HandlerFunc(func(c *Conn, req *Request) error {
		id, err := req.BodyBuffer().PeekID()
		if err != nil {
			return fmt.Errorf("peek id: %w", err)
		}

		obj := &peekIDObject{}
		var r bin.Decoder
		var layer *tg.InvokeWithLayerRequest
		for {
			setRPCMethodForHandler(req, id, next)
			switch id {
			case tg.InvokeWithLayerRequestTypeID:
				layer = &tg.InvokeWithLayerRequest{Query: obj}
				r = layer
			case tg.InitConnectionRequestTypeID:
				if err := unpackInitConnection(c, req, obj); err != nil {
					return err
				}
				id = obj.TypeID
				continue
			case tg.InvokeWithoutUpdatesRequestTypeID:
				r = &tg.InvokeWithoutUpdatesRequest{Query: obj}
			default:
				return next.OnMessage(c, req)
			}

			if err := r.Decode(req.BodyBuffer()); err != nil {
				return err
			}
			if layer != nil && c != nil && !req.declaredLayerRecorded {
				c.setDeclaredLayer(layer.Layer)
				layer = nil
			}
			id = obj.TypeID
		}
	})
}

func unpackInitConnection(c *Conn, req *Request, obj *peekIDObject) error {
	init := &tg.InitConnectionRequest{Query: obj}
	if err := init.Decode(req.BodyBuffer()); err != nil {
		return err
	}
	if c != nil {
		c.setSystemLangCodeHint(init.SystemLangCode)
		metadata := AuthorizationMetadata{
			DeviceModel: init.DeviceModel, Platform: init.LangPack,
			SystemVersion: init.SystemVersion, APIID: init.APIID, AppVersion: init.AppVersion,
		}
		c.setAuthorizationMetadata(metadata)
		req.AuthorizationMetadata = c.AuthorizationMetadata()
	} else {
		req.AuthorizationMetadata = boundedAuthorizationMetadata(AuthorizationMetadata{
			DeviceModel: init.DeviceModel, Platform: init.LangPack,
			SystemVersion: init.SystemVersion, APIID: init.APIID, AppVersion: init.AppVersion,
		})
	}
	return nil
}

// InvokeAfterMsgRefusal identifies whether an invokeAfterMsg dependency was
// unknown/invalid or completed with an RPC error.
type InvokeAfterMsgRefusal int

const (
	InvokeAfterMsgWaitTimeout InvokeAfterMsgRefusal = iota + 1
	InvokeAfterMsgWaitFailed
)

// UnpackInvokeWithAfterMsg unwraps the ordinary invocation envelopes and
// implements invokeAfterMsg only when its dependency completed successfully on
// this connection and session. onRefusal owns the refusal response and any
// application-specific accounting; unknown dependencies have already consumed
// the connection's unimplemented-method budget.
func UnpackInvokeWithAfterMsg(next Handler, onRefusal func(*Conn, *Request, uint32, InvokeAfterMsgRefusal, UnimplementedVerdict) error) Handler {
	return unpackInvokeWithAfterMsg(next, onRefusal, false)
}

// UnpackInvokeWithAfterMsgAndReCaptcha additionally accepts one direct
// invokeWithReCaptcha(auth.signUp) wrapper. The application enables it only
// when a sign-up verifier is configured; every other wrapper retains the
// existing refusal path.
func UnpackInvokeWithAfterMsgAndReCaptcha(next Handler, onRefusal func(*Conn, *Request, uint32, InvokeAfterMsgRefusal, UnimplementedVerdict) error) Handler {
	return unpackInvokeWithAfterMsg(next, onRefusal, true)
}

type invokeAfterMsgHandler struct {
	next           Handler
	onRefusal      func(*Conn, *Request, uint32, InvokeAfterMsgRefusal, UnimplementedVerdict) error
	allowReCaptcha bool
}

func (h *invokeAfterMsgHandler) CanRunConcurrently(typeID uint32) bool {
	classifier, ok := h.next.(ConcurrentRPCClassifier)
	return ok && classifier.CanRunConcurrently(typeID)
}

func (h *invokeAfterMsgHandler) MustWaitForConcurrentRPC(typeID uint32) bool {
	classifier, ok := h.next.(ConcurrentRPCBarrierClassifier)
	return ok && classifier.MustWaitForConcurrentRPC(typeID)
}

func (h *invokeAfterMsgHandler) OnMessage(c *Conn, req *Request) error {
	return h.onMessage(c, req)
}

func (h *invokeAfterMsgHandler) AllowsInvokeWithReCaptcha() bool {
	return h.allowReCaptcha
}

func (h *invokeAfterMsgHandler) AllowsSignUp() bool {
	return handlerAllowsSignUp(h.next)
}

func unpackInvokeWithAfterMsg(next Handler, onRefusal func(*Conn, *Request, uint32, InvokeAfterMsgRefusal, UnimplementedVerdict) error, allowReCaptcha bool) Handler {
	return &invokeAfterMsgHandler{next: next, onRefusal: onRefusal, allowReCaptcha: allowReCaptcha}
}

func (h *invokeAfterMsgHandler) onMessage(c *Conn, req *Request) error {
	next, onRefusal, allowReCaptcha := h.next, h.onRefusal, h.allowReCaptcha
	id, err := req.BodyBuffer().PeekID()
	if err != nil {
		return fmt.Errorf("peek id: %w", err)
	}

	obj := &peekIDObject{}
	refuse := func(innerID uint32, reason InvokeAfterMsgRefusal, charge bool) error {
		verdict := UnimplementedAnswer
		if charge && c != nil {
			verdict = c.ChargeUnimplemented()
		}
		if onRefusal != nil {
			return onRefusal(c, req, innerID, reason, verdict)
		}
		if c == nil {
			return errors.New("invokeAfterMsg refused without connection")
		}
		if reason == InvokeAfterMsgWaitFailed {
			return c.SendErr(req, tgerr.New(400, "MSG_WAIT_FAILED"))
		}
		switch verdict {
		case UnimplementedClose:
			return errors.New("unimplemented-method ceiling")
		case UnimplementedFloodWait:
			return c.SendErr(req, tgerr.New(420, "FLOOD_WAIT_30"))
		default:
			return c.SendErr(req, tgerr.New(400, "MSG_WAIT_TIMEOUT"))
		}
	}
	refuseUnsupported := func(innerID uint32) error {
		if isInvokeWrapper(innerID) {
			var err error
			innerID, _, _, err = enclosedInvokeMethodID(req.BodyBuffer(), innerID, allowReCaptcha, req.MsgID, nil)
			if err != nil {
				return err
			}
		}
		setRPCMethodForHandler(req, innerID, next)
		return refuse(innerID, InvokeAfterMsgWaitTimeout, true)
	}
	for {
		setRPCMethodForHandler(req, id, next)
		switch id {
		case tg.InvokeWithLayerRequestTypeID:
			layer := &tg.InvokeWithLayerRequest{Query: obj}
			if err := layer.Decode(req.BodyBuffer()); err != nil {
				return err
			}
			if c != nil && !req.declaredLayerRecorded {
				c.setDeclaredLayer(layer.Layer)
			}
			id = obj.TypeID
		case tg.InitConnectionRequestTypeID:
			if err := unpackInitConnection(c, req, obj); err != nil {
				return err
			}
			id = obj.TypeID
		case tg.InvokeWithoutUpdatesRequestTypeID:
			if err := (&tg.InvokeWithoutUpdatesRequest{Query: obj}).Decode(req.BodyBuffer()); err != nil {
				return err
			}
			id = obj.TypeID
		case tg.InvokeAfterMsgRequestTypeID:
			var wrapper tg.InvokeAfterMsgRequest
			wrapper.Query = obj
			if err := wrapper.Decode(req.BodyBuffer()); err != nil {
				return err
			}
			id = obj.TypeID
			setRPCMethodForHandler(req, id, next)
			if isInvokeWrapper(id) {
				return refuseUnsupported(id)
			}
			if !invokeAfterMsgDependencyValid(wrapper.MsgID, req.MsgID) || c == nil {
				return refuse(id, InvokeAfterMsgWaitTimeout, true)
			}
			found, success := c.RPCDependencyOutcome(req.SessionID, wrapper.MsgID, req.MsgID)
			if !found {
				return refuse(id, InvokeAfterMsgWaitTimeout, true)
			}
			if !success {
				return refuse(id, InvokeAfterMsgWaitFailed, false)
			}
			continue
		case tg.InvokeAfterMsgsRequestTypeID:
			var wrapper tg.InvokeAfterMsgsRequest
			wrapper.Query = obj
			if err := wrapper.Decode(req.BodyBuffer()); err != nil {
				return err
			}
			id = obj.TypeID
			setRPCMethodForHandler(req, id, next)
			return refuseUnsupported(id)
		case tg.InvokeWithTakeoutRequestTypeID:
			var wrapper tg.InvokeWithTakeoutRequest
			wrapper.Query = obj
			if err := wrapper.Decode(req.BodyBuffer()); err != nil {
				return err
			}
			id = obj.TypeID
			setRPCMethodForHandler(req, id, next)
			return refuseUnsupported(id)
		case tg.InvokeWithGooglePlayIntegrityRequestTypeID:
			var wrapper tg.InvokeWithGooglePlayIntegrityRequest
			wrapper.Query = obj
			if err := wrapper.Decode(req.BodyBuffer()); err != nil {
				return err
			}
			id = obj.TypeID
			setRPCMethodForHandler(req, id, next)
			return refuseUnsupported(id)
		case tg.InvokeWithBusinessConnectionRequestTypeID:
			var wrapper tg.InvokeWithBusinessConnectionRequest
			wrapper.Query = obj
			if err := wrapper.Decode(req.BodyBuffer()); err != nil {
				return err
			}
			id = obj.TypeID
			setRPCMethodForHandler(req, id, next)
			return refuseUnsupported(id)
		case tg.InvokeWithReCaptchaRequestTypeID:
			var wrapper tg.InvokeWithReCaptchaRequest
			wrapper.Query = obj
			if err := wrapper.Decode(req.BodyBuffer()); err != nil {
				return err
			}
			id = obj.TypeID
			setRPCMethodForHandler(req, id, next)
			if !allowReCaptcha || (id != tg.AuthSendCodeRequestTypeID && id != tg.AuthCheckPasswordRequestTypeID && id != tg.AuthSignUpRequestTypeID) {
				return refuseUnsupported(id)
			}
			req.ReCaptchaToken = wrapper.Token
			continue
		case tg.InvokeWithApnsSecretRequestTypeID:
			var wrapper tg.InvokeWithApnsSecretRequest
			wrapper.Query = obj
			if err := wrapper.Decode(req.BodyBuffer()); err != nil {
				return err
			}
			id = obj.TypeID
			setRPCMethodForHandler(req, id, next)
			return refuseUnsupported(id)
		case tg.InvokeWithMessagesRangeRequestTypeID:
			var wrapper tg.InvokeWithMessagesRangeRequest
			wrapper.Query = obj
			if err := wrapper.Decode(req.BodyBuffer()); err != nil {
				return err
			}
			id = obj.TypeID
			setRPCMethodForHandler(req, id, next)
			return refuseUnsupported(id)
		default:
			if req.ReCaptchaToken != "" {
				defer func() { req.ReCaptchaToken = "" }()
			}
			return next.OnMessage(c, req)
		}
	}
}

// enclosedInvokeMethodID walks supported wrapper bodies without dispatching
// them, returning the leaf constructor for refusal accounting. In particular,
// a nested folder mutation must still spend its attempt budget and repair only
// its requester even though the wrapper form itself is unsupported. It also
// returns the msg_id an invokeAfterMsg on the way waits for, or 0.
func enclosedInvokeMethodID(b *bin.Buffer, id uint32, allowReCaptcha bool, messageID int64, answered *answeredRequests) (uint32, int64, bool, error) {
	obj := &peekIDObject{}
	var after int64
	alwaysRefused := false
	for isInvokeWrapper(id) {
		wrapperID := id
		alwaysRefused = alwaysRefused || invokeWrapperAlwaysRefused(wrapperID)
		var r bin.Decoder
		var invokeAfter *tg.InvokeAfterMsgRequest
		switch id {
		case tg.InvokeAfterMsgRequestTypeID:
			invokeAfter = &tg.InvokeAfterMsgRequest{Query: obj}
			r = invokeAfter
		case tg.InvokeAfterMsgsRequestTypeID:
			r = &tg.InvokeAfterMsgsRequest{Query: obj}
		case tg.InvokeWithLayerRequestTypeID:
			r = &tg.InvokeWithLayerRequest{Query: obj}
		case tg.InitConnectionRequestTypeID:
			r = &tg.InitConnectionRequest{Query: obj}
		case tg.InvokeWithoutUpdatesRequestTypeID:
			r = &tg.InvokeWithoutUpdatesRequest{Query: obj}
		case tg.InvokeWithTakeoutRequestTypeID:
			r = &tg.InvokeWithTakeoutRequest{Query: obj}
		case tg.InvokeWithGooglePlayIntegrityRequestTypeID:
			r = &tg.InvokeWithGooglePlayIntegrityRequest{Query: obj}
		case tg.InvokeWithBusinessConnectionRequestTypeID:
			r = &tg.InvokeWithBusinessConnectionRequest{Query: obj}
		case tg.InvokeWithReCaptchaRequestTypeID:
			r = &tg.InvokeWithReCaptchaRequest{Query: obj}
		case tg.InvokeWithApnsSecretRequestTypeID:
			r = &tg.InvokeWithApnsSecretRequest{Query: obj}
		case tg.InvokeWithMessagesRangeRequestTypeID:
			r = &tg.InvokeWithMessagesRangeRequest{Query: obj}
		default:
			return id, after, alwaysRefused, nil
		}
		if err := r.Decode(b); err != nil {
			return 0, after, alwaysRefused, err
		}
		id = obj.TypeID
		switch wrapperID {
		case tg.InvokeAfterMsgRequestTypeID:
			after = invokeAfter.MsgID
			alwaysRefused = alwaysRefused || !invokeAfterMsgDependencyValid(invokeAfter.MsgID, messageID) ||
				answered.failed(invokeAfter.MsgID) || isInvokeWrapper(id)
		case tg.InvokeWithReCaptchaRequestTypeID:
			alwaysRefused = alwaysRefused || !allowReCaptcha || (id != tg.AuthSendCodeRequestTypeID && id != tg.AuthCheckPasswordRequestTypeID && id != tg.AuthSignUpRequestTypeID)
		}
	}
	return id, after, alwaysRefused, nil
}

func invokeAfterMsgDependencyValid(dependencyID, messageID int64) bool {
	return dependencyID > 0 && dependencyID < messageID
}

func invokeWrapperAlwaysRefused(id uint32) bool {
	switch id {
	case tg.InvokeAfterMsgsRequestTypeID,
		tg.InvokeWithTakeoutRequestTypeID,
		tg.InvokeWithGooglePlayIntegrityRequestTypeID,
		tg.InvokeWithBusinessConnectionRequestTypeID,
		tg.InvokeWithApnsSecretRequestTypeID,
		tg.InvokeWithMessagesRangeRequestTypeID:
		return true
	default:
		return false
	}
}

func isInvokeWrapper(id uint32) bool {
	switch id {
	case tg.InvokeAfterMsgRequestTypeID,
		tg.InvokeAfterMsgsRequestTypeID,
		tg.InvokeWithLayerRequestTypeID,
		tg.InitConnectionRequestTypeID,
		tg.InvokeWithoutUpdatesRequestTypeID,
		tg.InvokeWithTakeoutRequestTypeID,
		tg.InvokeWithGooglePlayIntegrityRequestTypeID,
		tg.InvokeWithBusinessConnectionRequestTypeID,
		tg.InvokeWithReCaptchaRequestTypeID,
		tg.InvokeWithApnsSecretRequestTypeID,
		tg.InvokeWithMessagesRangeRequestTypeID:
		return true
	default:
		return false
	}
}

// peekIDObject is a bin.Object that records the constructor ID of the value it
// decodes without consuming it, so the wrapper's Query points at the inner body.
type peekIDObject struct {
	TypeID uint32
}

// Decode records the peeked constructor ID.
func (t *peekIDObject) Decode(b *bin.Buffer) error {
	id, err := b.PeekID()
	if err != nil {
		return fmt.Errorf("peek id: %w", err)
	}
	t.TypeID = id
	return nil
}

// Encode always errors: peekIDObject is decode-only.
func (t *peekIDObject) Encode(*bin.Buffer) error {
	return errors.New("peekIDObject must not be encoded")
}
