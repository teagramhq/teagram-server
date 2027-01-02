// Package mtproto implements a minimal MTProto server loop built directly on
// gotd's exported packages (transport, exchange, crypto, proto, mt). It owns the
// accept loop, key exchange, session bookkeeping and message dispatch so the
// application no longer depends on gotd's internal tgtest server.
package mtproto

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/clock"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mtproto"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/transport"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teagramhq/teagram-server/internal/store"
)

const (
	transportTCP = "TCP"

	defaultReadTimeout  = 30 * time.Second
	defaultWriteTimeout = 30 * time.Second
	// defaultAuthenticatedReadTimeout gives authenticated clients enough time
	// to send their first ping_delay_disconnect. gotd sends that ping every
	// minute by default and advertises a 75-second disconnect delay.
	defaultAuthenticatedReadTimeout = 75 * time.Second
	// maxPingDelayDisconnectReadTimeout keeps a client-supplied disconnect_delay
	// from holding an authenticated connection open without a finite bound.
	maxPingDelayDisconnectReadTimeout = 5 * time.Minute
	// DefaultRPCDeadline is the shipped per-RPC deadline. It bounds how long a
	// single dispatched RPC may run — and therefore how long any transaction it
	// opens can stay open — before its context is cancelled and the client
	// answered with a generic INTERNAL error. The connection stays up; the next
	// frame on it starts a fresh request with a full deadline, so a chunked
	// upload or download is bounded per chunk, never per logical transfer.
	//
	// It is derived from measurement, not chosen. Instrumented dispatch over
	// this repo's own e2e suite puts the slowest legitimate RPC at 638 ms wall —
	// messages.sendMessage, which fans an update out to every recipient; the
	// next slowest are messages.createChat at 359 ms, channels.createChannel at
	// 344 ms and auth.signIn at 333 ms, and per-part upload saves never crossed
	// the 20 ms instrumentation floor on local Postgres. 23s is roughly 36 times
	// that slowest call — headroom for hardware several times slower than the
	// host it was measured on, under production load — and sits above the 17s
	// shipped statement timeout (DefaultStatementTimeout in internal/config), so
	// on a genuinely wedged statement the database cancels first and the failure
	// stays inside the transaction that caused it.
	DefaultRPCDeadline = 23 * time.Second
	// defaultHandshakeTimeout bounds how long an accepted socket may take to
	// declare its transport. A client that sends nothing is closed after it,
	// which is what keeps a silent connection from costing the server a slot
	// for as long as the peer cares to hold it open.
	defaultHandshakeTimeout = 30 * time.Second
	// AuthKeyTouchInterval throttles per-connection last-seen updates so an active
	// session writes its activity time at most once per interval, not per frame.
	AuthKeyTouchInterval = 60 * time.Second
	touchInterval        = AuthKeyTouchInterval
)

var (
	errAuthKeyLookupFailure      = errors.New("auth key lookup failed")
	errRegistrationRevoked       = errors.New("auth key revoked before the socket was registered")
	errBindingMoved              = errors.New("auth key binding moved before the socket was registered")
	errRegistrationCap           = errors.New("user socket cap reached before request dispatch")
	errAuthKeyPersistenceFailure = errors.New("auth key persistence failed")
	errAuthKeyExchangeFailure    = errors.New("auth key exchange failed")
	errRequestHandlingFailure    = errors.New("request handling failed")
	errIdleReadTimeout           = errors.New("connection idle timeout")
)

type webSocketServeFailureError struct {
	stage       string
	cause       string
	err         error
	diagnostics *transportCloseDiagnostics
}

func (e *webSocketServeFailureError) Error() string {
	return "WebSocket serve loop " + e.stage + ": " + safeWebSocketErrorText(e.err, e.cause)
}

func (e *webSocketServeFailureError) Unwrap() error { return e.err }

type authKeyNotFoundReason string

const (
	authKeyLookupMiss         authKeyNotFoundReason = "lookup_miss"
	authKeyExchangeLookupMiss authKeyNotFoundReason = "exchange_lookup_miss"
)

type serverFailureCategory string

const (
	serverFailureKeyPersistence serverFailureCategory = "key_persistence"
	serverFailureExchange       serverFailureCategory = "exchange"
	serverFailureRequest        serverFailureCategory = "request_handling"
	serverFailureAuthKeyLookup  serverFailureCategory = "auth_key_lookup"
	serverFailureIdleTimeout    serverFailureCategory = "idle_timeout"
	serverFailureWebSocket      serverFailureCategory = "websocket_serve"
)

// Server is an MTProto server: it accepts transport connections, performs key
// exchange for new clients, and dispatches decrypted RPC requests to a Handler.
type Server struct {
	connectionIDs           atomic.Uint64
	dcID                    int
	key                     exchange.PrivateKey
	keys                    AuthKeyStore
	handler                 Handler
	clientDiscoveryDocument []byte
	rpcTracer               *RPCTracer
	registry                *SessionRegistry
	shutdown                *serverShutdown
	peerCancels             *peerCancelBudget

	cipher     crypto.Cipher
	exchangePQ func() (*big.Int, error)
	clock      clock.Clock
	msgID      mtproto.MessageIDSource
	// checkMsgIDTime refuses client msg_ids outside the time window around
	// clock. Always on outside this package's own tests.
	checkMsgIDTime bool

	readTimeout time.Duration
	// authenticatedReadTimeout is the rolling inactivity timeout after a frame
	// authenticates, until ping_delay_disconnect arms its separate bounded
	// deferred-close deadline.
	authenticatedReadTimeout time.Duration
	writeTimeout             time.Duration
	// handshakeTimeout bounds transport negotiation on a freshly accepted
	// socket, before any frame exists to apply readTimeout to.
	handshakeTimeout time.Duration
	// rpcDeadline is the per-request ceiling every dispatched RPC runs under.
	// Zero disables it, like a zero PreAuth bound disables its cap.
	rpcDeadline time.Duration

	// proxyV2 is the balancer allowlist when client addresses come from PROXY
	// protocol v2 headers, and nil when they come from the socket itself.
	// Written once before Serve and only read after, so the accept path needs
	// no synchronisation to see it.
	proxyV2 *proxyV2Source
	// cfConnectingIPProxies is the optional source allowlist for the public
	// WebSocket's CF-Connecting-IP header. An empty list preserves the existing
	// trust-mode behavior; a non-empty list restricts it. Written once before
	// ServeWebSocket.
	cfConnectingIPProxies []netip.Prefix
	// Listener paths are assigned by the process configuration before serving.
	tcpListenerPath       ListenerPath
	webSocketListenerPath ListenerPath
	// webSocketOriginPatterns names the browser origins allowed to cross from
	// their page into the WebSocket endpoint. An empty list still permits
	// clients that carry no Origin header, but no cross-origin browser request.
	// Written once before ServeWebSocket and only read by its handlers.
	webSocketOriginPatterns []string
	// webSocketBrowserOnly requires an allow-listed Origin on the default
	// WebSocket listener. Written once before ServeWebSocket.
	webSocketBrowserOnly bool
	// negotiationLog thins the per-connection negotiation failure line, which
	// anyone who can reach the port can provoke.
	negotiationLog logSampler
	// preAuth bounds what connections that have not authenticated may hold.
	// Written once before Serve and only read after, like proxyV2.
	preAuthLimits PreAuthLimits
	preAuth       *preAuthLimiter
	replicaCount  int
	// exchangeLimits are the deployment-wide anonymous key-exchange budgets;
	// exchangeBudget holds the process-local share of the global ceiling.
	exchangeLimits    ExchangeLimits
	exchangeBudget    *keyExchangeBudget
	exchangeBudgetLog logSampler
	// discovery bounds valid local-direct preflight requests admitted to the
	// response path. Written once before Serve and only read after, like the
	// other admission controls.
	discovery    *discoveryLimiter
	discoveryLog logSampler
	// One sampler per pre-auth event, never one shared between them: each is
	// provoked by whoever can reach the port, and a flood against one bound
	// would otherwise spend the shared window and silence the others — leaving
	// the operator with the one line that says which bound is firing suppressed
	// by the flood it describes.
	globalCapLog logSampler
	netCapLog    logSampler
	ceilingLog   logSampler
	// A bad trusted-address header can turn a tunnel configuration error into
	// an outage for every public visitor; keep this signal independent and
	// sampled so malformed requests cannot flood the operator's logs.
	clientAddrHeaderLog logSampler
	// Accepted and ignored forwarded-header decisions have separate samplers so
	// an untrusted-peer flood cannot silence the trusted-path signal.
	clientAddrTrustLog  logSampler
	clientAddrIgnoreLog logSampler
	// A pre-auth close is one more line a peer can provoke per socket; keep its
	// sampling window independent from the other pre-auth events.
	preAuthCloseLog logSampler
	// Admitted unauthenticated sockets can be opened and closed at an unbounded
	// rate, so their open records have an independent sampling window as well.
	preAuthOpenLog logSampler
	// Signed-in clients can also provoke INFO close diagnostics with malformed
	// frames or timeouts; keep those sampled independently of pre-auth closes.
	authorizedCloseLog logSampler
	// unboundKeys bounds what one auth key with nobody signed in on it may
	// hold, which is what the pre-auth bounds stop counting and the per-user cap
	// never starts. Written once before Serve and only read after, like proxyV2.
	unboundKeys           *unboundKeyLimiter
	maxConnsPerUnboundKey int
	// Its own sampler, for the reason the three above have theirs: the refusals
	// are driven by a peer reusing one key, and a flood against this bound must
	// not spend the window that says which other bound is firing.
	unboundKeyLog logSampler
	// A failed store lookup may include an at-rest decryption error. Report the
	// lookup failure without exposing the underlying storage or cipher error.
	authKeyLookupErrorLog logSampler
	// Keep each server-side failure class sampled independently. The category
	// names are fixed; raw storage, exchange, and request errors may carry secrets
	// or attacker-controlled data and never reach these log records.
	keyPersistenceErrorLog   logSampler
	exchangeErrorLog         logSampler
	requestHandlingErrorLog  logSampler
	idleTimeoutErrorLog      logSampler
	webSocketServeErrorLog   logSampler
	concurrentRPCOverloadLog logSampler
	concurrentRPCFailureLog  logSampler
	// Keep the two server-generated -404 paths independently sampled across all
	// connections handled by this server.
	lookupMissLog         logSampler
	exchangeLookupMissLog logSampler
	// pendingLogins bounds connections that have received SESSION_PASSWORD_NEEDED.
	// Postgres-backed auth-key stores use a cluster-wide lease; in-memory stores
	// retain the process-local limiter for tests and embedders.
	pendingLogins      *pendingLoginLimiter
	pendingLoginLeases pendingLoginLeaseStore
	// pendingLoginLifetime is the absolute lease started by the first pending
	// marker transition. It is fixed in production and shortened only by tests.
	pendingLoginLifetime   time.Duration
	pendingLoginCapLog     logSampler
	pendingLoginCeilingLog logSampler

	log *slog.Logger
}

// OnStatusChange sets a callback that fires when a user's connection count
// transitions between zero and non-zero.
func (s *Server) OnStatusChange(fn func(ctx context.Context, userID int64, online bool)) {
	s.registry.setStatusChangeHandler(fn)
}

// SetRPCTracer installs the optional bounded RPC tracing boundary. Call it
// before Serve or ServeConn; a nil or disabled tracer leaves the request path
// unchanged and starts no tracing worker. The boundary includes fallback error
// replies written by Server.handle.
func (s *Server) SetRPCTracer(tracer *RPCTracer) {
	if existing, ok := s.handler.(*rpcTraceHandler); ok {
		s.handler = existing.next
	}
	s.rpcTracer = tracer
}

// TrustProxyV2Headers makes the server take each client address from a PROXY
// protocol v2 header instead of the socket it arrived on, honoured only from a
// source in allow. Call it before Serve.
//
// This is the mode for running behind an L4 load balancer, where every socket's
// peer address is the balancer's and socket keying puts every client on earth in
// one bucket. See proxyV2Source for what the allowlist is load-bearing for.
func (s *Server) TrustProxyV2Headers(allow []netip.Prefix) {
	// Cloned: the allowlist is the trust decision, and it must not change under
	// the server because a caller reused the slice it passed in.
	s.proxyV2 = &proxyV2Source{allow: slices.Clone(allow)}
}

// TrustCFConnectingIPProxies restricts which socket peers may assert the
// CF-Connecting-IP header on the public WebSocket listener. An empty list keeps
// the legacy behavior and accepts the header from any peer. Call it before
// serving that listener.
func (s *Server) TrustCFConnectingIPProxies(allow []netip.Prefix) {
	s.cfConnectingIPProxies = slices.Clone(allow)
}

// SetTCPListenerPath assigns the policy for the raw MTProto listener. A tailnet
// path is trusted only because of this listener configuration, never because
// of data on an accepted connection.
func (s *Server) SetTCPListenerPath(path ListenerPath) error {
	if err := validateListenerPath(path); err != nil {
		return fmt.Errorf("raw MTProto listener: %w", err)
	}
	s.tcpListenerPath = path
	return nil
}

// SetWebSocketListenerPath assigns the policy for the default WebSocket
// listener. The public WebSocket listener has a separate API and stays limited.
func (s *Server) SetWebSocketListenerPath(path ListenerPath) error {
	if err := validateListenerPath(path); err != nil {
		return fmt.Errorf("WebSocket listener: %w", err)
	}
	s.webSocketListenerPath = path
	return nil
}

func validateListenerPath(path ListenerPath) error {
	if path != ListenerPathLimited && path != ListenerPathTailnet {
		return fmt.Errorf("path %q must be %q or %q", path, ListenerPathLimited, ListenerPathTailnet)
	}
	return nil
}

func (s *Server) trustsCFConnectingIP(peer netip.Addr) bool {
	if len(s.cfConnectingIPProxies) == 0 {
		return true
	}
	return peer.IsValid() && slices.ContainsFunc(s.cfConnectingIPProxies, func(p netip.Prefix) bool { return p.Contains(peer) })
}

// SetPreAuthLimits replaces the bounds on what connections that have not
// authenticated may hold. Call it before Serve.
//
// A zero field is taken as given and turns its bound off: the defaults are
// DefaultPreAuthLimits, and an operator turning a bound off has to be able to.
// A negative one is refused rather than read as zero, because those two say
// opposite things — one is a decision, the other is a typo or a unit mistake,
// and the failure they share is a bound that is silently not there. The config
// loader refuses them by name one layer up; this is the same rule at the API,
// for every other caller.
func (s *Server) SetPreAuthLimits(l PreAuthLimits) error {
	switch {
	case l.MaxConns < 0:
		return fmt.Errorf("pre-auth MaxConns is %d: must not be negative, and 0 disables the cap", l.MaxConns)
	case l.MaxConnsPerNet < 0:
		return fmt.Errorf("pre-auth MaxConnsPerNet is %d: must not be negative, and 0 disables the cap", l.MaxConnsPerNet)
	case l.Lifetime < 0:
		return fmt.Errorf("pre-auth Lifetime is %s: must not be negative, and 0 disables the ceiling", l.Lifetime)
	}
	perReplica, err := dividePreAuthLimits(l, s.replicaCount)
	if err != nil {
		return err
	}
	s.preAuthLimits = l
	s.preAuth = newPreAuthLimiter(perReplica)
	return nil
}

// SetExchangeLimits replaces the bounds on anonymous key-exchange work. Call
// it before Serve. The database-backed network budget is shared and is not
// divided; the in-memory ceiling is divided across replicas.
func (s *Server) SetExchangeLimits(limits ExchangeLimits) error {
	perReplica, err := divideExchangeLimits(limits, s.replicaCount)
	if err != nil {
		return err
	}
	s.exchangeLimits = limits
	s.exchangeBudget = newKeyExchangeBudget(perReplica)
	return nil
}

// SetReplicaCount divides process-local deployment-wide budgets, including the
// key-exchange ceiling, across the configured deployment size. Shared Postgres
// budgets are not divided. Call it after all cap setters and before Serve.
func (s *Server) SetReplicaCount(n int) error {
	if n < 1 {
		return fmt.Errorf("replica count is %d: must be at least 1", n)
	}
	preAuth, err := dividePreAuthLimits(s.preAuthLimits, n)
	if err != nil {
		return err
	}
	keyExchange, err := divideExchangeLimits(s.exchangeLimits, n)
	if err != nil {
		return err
	}
	unboundKeyCap, err := divideLocalLimit(s.maxConnsPerUnboundKey, n, "unbound-key connection cap")
	if err != nil {
		return err
	}
	userConnCap, err := divideLocalLimit(MaxUserConns, n, "per-user connection cap")
	if err != nil {
		return err
	}
	if err := s.registry.setMaxUserConns(userConnCap); err != nil {
		return err
	}
	s.replicaCount = n
	s.preAuth = newPreAuthLimiter(preAuth)
	s.exchangeBudget = newKeyExchangeBudget(keyExchange)
	s.unboundKeys = newUnboundKeyLimiter(unboundKeyCap)
	return nil
}

func dividePreAuthLimits(l PreAuthLimits, replicas int) (PreAuthLimits, error) {
	maxConns, err := divideLocalLimit(l.MaxConns, replicas, "pre-auth connection cap")
	if err != nil {
		return PreAuthLimits{}, err
	}
	maxConnsPerNet, err := divideLocalLimit(l.MaxConnsPerNet, replicas, "per-network pre-auth connection cap")
	if err != nil {
		return PreAuthLimits{}, err
	}
	l.MaxConns = maxConns
	l.MaxConnsPerNet = maxConnsPerNet
	return l, nil
}

func divideLocalLimit(limit, replicas int, name string) (int, error) {
	if limit == 0 {
		return 0, nil
	}
	if replicas < 1 {
		return 0, fmt.Errorf("replica count is %d: must be at least 1", replicas)
	}
	if replicas > limit {
		return 0, fmt.Errorf("%s %d is below replica count %d", name, limit, replicas)
	}
	return limit / replicas, nil
}

// SetRPCDeadline replaces the per-request ceiling every dispatched RPC runs
// under. Call it before Serve.
//
// Zero turns the deadline off and negative is refused, for the reason
// SetPreAuthLimits gives: zero and negative say opposite things, and the
// failure a bound cannot afford is reading a typo as "off".
func (s *Server) SetRPCDeadline(d time.Duration) error {
	if d < 0 {
		return fmt.Errorf("rpc deadline is %s: must not be negative, and 0 disables the ceiling", d)
	}
	s.rpcDeadline = d
	return nil
}

// SetMaxConnsPerUnboundKey replaces the bound on the concurrent connections one
// auth key with no signed-in user may hold. Call it before Serve.
//
// Zero turns the bound off and negative is refused, for the reason
// SetPreAuthLimits gives: the two say opposite things, and reading a typo as
// "off" is the failure a bound cannot afford.
func (s *Server) SetMaxConnsPerUnboundKey(n int) error {
	if n < 0 {
		return fmt.Errorf("max conns per unbound auth key is %d: must not be negative, and 0 disables the cap", n)
	}
	perReplica, err := divideLocalLimit(n, s.replicaCount, "unbound-key connection cap")
	if err != nil {
		return err
	}
	s.maxConnsPerUnboundKey = n
	s.unboundKeys = newUnboundKeyLimiter(perReplica)
	return nil
}

// SetMaxPendingLoginConns replaces the shared bound on connections waiting for
// auth.checkPassword. Call it before Serve.
//
// Zero turns the bound off and negative is refused so a configuration typo
// cannot silently remove this protection.
func (s *Server) SetMaxPendingLoginConns(n int) error {
	if n < 0 {
		return fmt.Errorf("max pending login conns is %d: must not be negative, and 0 disables the cap", n)
	}
	s.pendingLogins = newPendingLoginLimiter(n)
	return nil
}

// New creates a Server that answers on dcID using key for the handshake, keys to
// persist auth keys, and handler for RPC requests.
func New(key exchange.PrivateKey, dcID int, keys AuthKeyStore, handler Handler, log *slog.Logger) *Server {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	c := clock.System
	leases, hasLeases := keys.(pendingLoginLeaseStore)
	if !hasLeases {
		leases = nil
	}
	discoveryStore, hasDiscoveryLimiter := keys.(discoveryRateLimitStore)
	if !hasDiscoveryLimiter {
		discoveryStore = nil
	}
	discovery := newDiscoveryLimiter(DefaultDiscoveryLimits())
	discovery.store = discoveryStore
	return &Server{
		dcID:                     dcID,
		key:                      key,
		keys:                     keys,
		handler:                  handler,
		registry:                 NewSessionRegistry(),
		shutdown:                 newServerShutdown(),
		peerCancels:              newPeerCancelBudget(time.Now, peerCancelMaxUserStates, peerCancelUserWindow, peerCancelGlobalRefillPeriod, peerCancelGlobalBurst),
		cipher:                   crypto.NewServerCipher(crypto.DefaultRand()),
		clock:                    c,
		msgID:                    proto.NewMessageIDGen(c.Now),
		checkMsgIDTime:           checkMsgIDTimeByDefault,
		readTimeout:              defaultReadTimeout,
		authenticatedReadTimeout: defaultAuthenticatedReadTimeout,
		writeTimeout:             defaultWriteTimeout,
		handshakeTimeout:         defaultHandshakeTimeout,
		rpcDeadline:              DefaultRPCDeadline,
		tcpListenerPath:          ListenerPathLimited,
		webSocketListenerPath:    ListenerPathLimited,
		preAuth:                  newPreAuthLimiter(DefaultPreAuthLimits()),
		preAuthLimits:            DefaultPreAuthLimits(),
		exchangeLimits:           DefaultExchangeLimits(),
		exchangeBudget:           newKeyExchangeBudget(DefaultExchangeLimits()),
		replicaCount:             1,
		discovery:                discovery,
		unboundKeys:              newUnboundKeyLimiter(DefaultMaxConnsPerUnboundKey),
		maxConnsPerUnboundKey:    DefaultMaxConnsPerUnboundKey,
		pendingLogins:            newPendingLoginLimiter(DefaultMaxPendingLoginConns),
		pendingLoginLeases:       leases,
		pendingLoginLifetime:     DefaultPendingLoginLifetime,
		log:                      log,
	}
}

// Registry returns the connected-session registry the server populates as auth
// keys resolve to users. The update-delivery listener reads it to push updates.
func (s *Server) Registry() *SessionRegistry {
	return s.registry
}

// Key returns the public key clients use to reach this server.
func (s *Server) Key() exchange.PublicKey {
	return s.key.Public()
}

// Serve accepts connections on l until ctx is cancelled or l is closed.
//
// Serving belongs to every client at once, so nothing a single connection does
// may end it: the accept loop only takes sockets off the listener, and
// everything that reads from one — transport negotiation included — happens in
// that connection's own goroutine. Serve returns when the listener is closed or
// fails permanently, and for no other reason.
//
// l is a plain net.Listener because the socket, not a negotiated connection, is
// what the accept path hands over: the client address is established from it and
// the codec detected from it, both per connection, in clientAddr and
// detectCodec.
//
// An address source other than the socket belongs there too, and not in a
// listener wrapping l. TrustProxyV2Headers is the one that exists, and it reads
// its header inside clientAddr for a reason worth keeping: a listener that read
// it at Accept would be reading client bytes on the accept path, which is the
// stall this structure exists to remove.
//
// One decision is the accept loop's own, and it is the global pre-auth cap: it
// is the only bound that can be applied to a socket nobody has read a byte from,
// and applying it anywhere later would mean paying for the connection in order
// to decide it was not wanted.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	s.shutdown.startServing()
	defer s.shutdown.finishServing()
	stopOnContext := context.AfterFunc(ctx, s.shutdown.beginDrain)
	defer stopOnContext()
	stopOnDrain := context.AfterFunc(s.shutdown.drainCtx, func() {
		if err := l.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			s.log.Info("close listener at shutdown", "err", err)
		}
	})
	defer stopOnDrain()

	var workers sync.WaitGroup
	var serveErr error
	var backoff time.Duration
acceptLoop:
	for !s.shutdown.draining() {
		sock, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || s.shutdown.draining() {
				break
			}
			if isTransientAccept(err) {
				backoff = nextAcceptBackoff(backoff)
				if backoff >= maxAcceptBackoff {
					s.log.Warn("accept still failing at maximum backoff", "err", err)
				} else {
					s.log.Info("accept failed, retrying", "err", err)
				}
				select {
				case <-s.shutdown.drainCtx.Done():
					break acceptLoop
				case <-time.After(backoff):
				}
				continue
			}
			serveErr = errors.Join(errors.New("accept"), err)
			break
		}
		backoff = 0
		connectionID := s.newConnectionID()
		openedAt := time.Now()
		if s.shutdown.draining() {
			s.dropRefused(sock, connectionID, openedAt)
			break
		}
		// The global pre-auth cap is applied here, before a socket costs a
		// goroutine, deadline, or read.
		slot, ok := s.preAuth.admitForPath(store.RateLimitListenerTailnet, s.tcpListenerPath)
		if !ok {
			s.dropRefused(sock, connectionID, openedAt)
			if dropped, allow := s.globalCapLog.allow(time.Now(), preAuthLogInterval); allow {
				attrs := connectionIdentityLogAttrs(connectionID, openedAt)
				attrs = append(attrs, "cap", s.preAuth.limits.MaxConns, "suppressed", dropped)
				s.log.Info("connection refused at the pre-auth cap", attrs...)
			}
			continue
		}
		workers.Go(func() { s.serveSocketWithIdentity(sock, slot, connectionID, openedAt) })
	}

	s.shutdown.beginDrain()
	if err := l.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		serveErr = errors.Join(serveErr, fmt.Errorf("close listener: %w", err))
	}
	workersDone := make(chan struct{})
	go func() {
		workers.Wait()
		close(workersDone)
	}()
	select {
	case <-workersDone:
	case <-s.shutdown.requestCtx.Done():
		// Closing transports cannot stop arbitrary handler code. Keep Serve alive
		// until those handlers finish so callers cannot close dependencies under
		// them; the process entrypoint owns any process-level hard cutoff.
		<-workersDone
	}
	return serveErr
}

func (s *Server) newConnectionID() string {
	return fmt.Sprintf("%x-%x", time.Now().UnixNano(), s.connectionIDs.Add(1))
}

func (s *Server) logConnectionOpened(transportName, connectionID string, openedAt time.Time) {
	dropped, ok := s.preAuthOpenLog.allow(time.Now(), preAuthLogInterval)
	if !ok {
		return
	}
	s.log.Info("transport connection opened",
		"transport", transportName,
		"connection_id", connectionID,
		"opened_at", openedAt,
		"suppressed", dropped,
	)
}

// serveSocket negotiates the transport of an accepted socket and then serves
// it. Every failure here is one connection's own — a peer that closed early,
// sent a transport nobody speaks, or sent nothing at all — so it ends that
// connection and is reported no further.
//
// slot is the connection's place in the pre-auth bounds, taken by the accept
// loop. It is given back here whatever ends the connection, and given back early
// by the frame that authenticates it.
func (s *Server) serveSocket(sock net.Conn, slot *preAuthSlot) {
	connectionID := s.newConnectionID()
	openedAt := time.Now()
	s.serveSocketWithIdentity(sock, slot, connectionID, openedAt)
}

func (s *Server) serveSocketWithIdentity(sock net.Conn, slot *preAuthSlot, connectionID string, openedAt time.Time) {
	closeDiagnostics := newTransportCloseDiagnostics(transportTCP, connectionID, openedAt)
	var closeErr error
	logCloseDiagnostics := true
	readCtx := s.shutdown.requestCtx
	var servingMu sync.Mutex
	var serving, preAuthClosing bool
	var lifecycleCloseCause error
	// A nil cause is an explicit server close, so track it separately from unset.
	var lifecycleCloseCauseSet bool
	defer func() {
		if logCloseDiagnostics {
			servingMu.Lock()
			if lifecycleCloseCauseSet {
				closeErr = lifecycleCloseCause
			}
			servingMu.Unlock()
			s.logTransportClose(closeDiagnostics, closeErr)
		}
	}()
	defer slot.clear()

	closePreAuth := func(cause error) bool {
		servingMu.Lock()
		if serving || preAuthClosing {
			servingMu.Unlock()
			return false
		}
		preAuthClosing = true
		lifecycleCloseCause = cause
		lifecycleCloseCauseSet = true
		servingMu.Unlock()
		return true
	}
	hardCutoffDone := make(chan struct{})
	stopHardCutoff := context.AfterFunc(s.shutdown.requestCtx, func() {
		defer close(hardCutoffDone)
		if !closePreAuth(nil) {
			return
		}
		if err := sock.Close(); err != nil && !isDisconnect(err) {
			attrs := append(connectionIDLogAttrs(closeDiagnostics), "err", err)
			s.log.Info("close connection at drain cutoff", attrs...)
		}
	})
	defer func() {
		if !stopHardCutoff() {
			<-hardCutoffDone
		}
	}()
	negotiationDone := make(chan struct{})
	stopNegotiation := context.AfterFunc(s.shutdown.drainCtx, func() {
		defer close(negotiationDone)
		if !closePreAuth(nil) {
			return
		}
		if err := sock.Close(); err != nil && !isDisconnect(err) {
			attrs := append(connectionIDLogAttrs(closeDiagnostics), "err", err)
			s.log.Info("close connection during negotiation drain", attrs...)
		}
	})
	var stopNegotiationOnce sync.Once
	var negotiationStopped bool
	stopNegotiationCallback := func() bool {
		stopNegotiationOnce.Do(func() {
			negotiationStopped = stopNegotiation()
		})
		return negotiationStopped
	}
	defer func() {
		if !stopNegotiationCallback() {
			<-negotiationDone
		}
	}()
	// Keep drain closure armed until serveConnWithContexts confirms an auth key.
	markServing := func() bool {
		servingMu.Lock()
		if preAuthClosing {
			servingMu.Unlock()
			return false
		}
		serving = true
		servingMu.Unlock()
		stopNegotiationCallback()
		return true
	}

	// The lifetime ceiling, armed before the first read of the connection and
	// disarmed by the frame that authenticates it. It closes the socket for the
	// same reason cancellation does, and it is the only bound that reaches a
	// peer staying inside every deadline: each read the server does resets its
	// own, so activity alone never ends a connection.
	slot.armLifetime(func() {
		if !closePreAuth(context.DeadlineExceeded) {
			return
		}
		if err := sock.Close(); err != nil && !isDisconnect(err) {
			attrs := append(connectionIDLogAttrs(closeDiagnostics), "err", err)
			s.log.Info("close connection at the pre-auth ceiling", attrs...)
		}
		if dropped, ok := s.ceilingLog.allow(time.Now(), preAuthLogInterval); ok {
			attrs := connectionIDLogAttrs(closeDiagnostics)
			attrs = append(attrs, "lifetime", s.preAuth.limits.Lifetime, "suppressed", dropped)
			s.log.Info("connection closed at the pre-auth lifetime ceiling", attrs...)
		}
	})

	handshakeDeadline := time.Now().Add(s.handshakeTimeout)
	addr, err := s.clientAddrUntil(sock, handshakeDeadline)
	if err != nil {
		closeErr = err
		if !s.shutdown.draining() {
			s.logNegotiation(err, closeDiagnostics)
		}
		return
	}
	// Before codec detection, which is the next thing that reads from this
	// peer: a bound that only applied once negotiation was done would leave the
	// negotiating population unbounded per network, which is the population a
	// flood consists of.
	if !slot.keyAddr(addr) {
		logCloseDiagnostics = false
		s.dropRefused(sock, connectionID, openedAt)
		if dropped, ok := s.netCapLog.allow(time.Now(), preAuthLogInterval); ok {
			attrs := connectionIDLogAttrs(closeDiagnostics)
			attrs = append(attrs, "client_addr", addr, "cap", s.preAuth.limits.MaxConnsPerNet, "suppressed", dropped)
			s.log.Info("connection refused at the per-network pre-auth cap", attrs...)
		}
		return
	}
	s.logConnectionOpened(transportTCP, connectionID, openedAt)
	probe, err := probePreflight(sock, handshakeDeadline)
	if err != nil {
		closeErr = err
		s.dropRefused(sock, connectionID, openedAt)
		s.logNegotiation(errors.Join(errors.New("detect discovery preflight"), err), closeDiagnostics)
		return
	}
	if probe.matched {
		logCloseDiagnostics = false
		discoveryCtx, cancel := context.WithDeadline(readCtx, handshakeDeadline)
		allowed, err := s.discovery.allowContextForPath(discoveryCtx, addr, slot.path)
		cancel()
		if err != nil {
			closeErr = err
			s.dropRefused(sock, connectionID, openedAt)
			attrs := append(connectionIDLogAttrs(closeDiagnostics), "err", err)
			s.log.Error("check discovery rate limit", attrs...)
			return
		}
		if !allowed {
			s.dropRefused(sock, connectionID, openedAt)
			if dropped, ok := s.discoveryLog.allow(time.Now(), preAuthLogInterval); ok {
				attrs := connectionIDLogAttrs(closeDiagnostics)
				attrs = append(attrs, "client_addr", addr, "suppressed", dropped)
				s.log.Info("discovery request refused at rate limit", attrs...)
			}
			return
		}
		closeErr = s.servePreflight(readCtx, sock, probe.nonce, handshakeDeadline, closeDiagnostics)
		if closeErr != nil && !isDisconnect(closeErr) && !s.shutdown.draining() {
			s.logNegotiation(errors.Join(errors.New("serve discovery preflight"), closeErr), closeDiagnostics)
		}
		return
	}
	if probe.malformed {
		s.dropRefused(sock, connectionID, openedAt)
		return
	}
	conn, err := s.detectCodec(probe.stream)
	if err != nil {
		closeErr = err
		if !s.shutdown.draining() {
			s.logNegotiation(err, closeDiagnostics)
		}
		return
	}
	closeErr = s.serveConnWithHandlerContextsAndTransportDiagnostics(
		readCtx, s.shutdown.requestCtx, conn, addr, slot, markServing, transportTCP, s.handler, closeDiagnostics,
	)
	if closeErr != nil && !isDisconnect(closeErr) {
		s.logConnectionFailure(closeErr, closeDiagnostics)
	}
}

func (s *Server) logConnectionFailure(err error, closeDiagnostics *transportCloseDiagnostics) {
	diagnostic, isWebSocketFailure := errors.AsType[*webSocketServeFailureError](err)
	isWebSocketFailure = isWebSocketFailure && diagnostic != nil
	if isWebSocketFailure && closeDiagnostics == nil {
		closeDiagnostics = diagnostic.diagnostics
	}
	if isWebSocketFailure && diagnostic.diagnostics == nil {
		diagnostic.diagnostics = closeDiagnostics
	}
	if closeDiagnostics != nil && closeDiagnostics.closedAt.IsZero() {
		closeDiagnostics.closedAt = time.Now()
	}
	if isWebSocketFailure {
		s.logWebSocketServeFailure(diagnostic)
		return
	}
	category := serverFailureRequest
	var details []any
	switch {
	case errors.Is(err, errIdleReadTimeout):
		category = serverFailureIdleTimeout
	case errors.Is(err, errAuthKeyLookupFailure):
		if dropped, ok := s.authKeyLookupErrorLog.allow(time.Now(), preAuthLogInterval); ok {
			attrs := make([]any, 0, 6)
			attrs = append(attrs, "category", string(serverFailureAuthKeyLookup), "suppressed", dropped)
			attrs = append(attrs, connectionIDLogAttrs(closeDiagnostics)...)
			s.log.Info("auth key lookup failed", attrs...)
		}
		return
	case errors.Is(err, errAuthKeyPersistenceFailure):
		category = serverFailureKeyPersistence
	case errors.Is(err, errAuthKeyExchangeFailure):
		category = serverFailureExchange
	case errors.Is(err, errRequestHandlingFailure):
		category = serverFailureRequest
	}
	if category == serverFailureExchange {
		if diagnostic, ok := errors.AsType[*exchangeFailureError](err); ok {
			details = []any{"stage", string(diagnostic.stage), "cause", string(diagnostic.cause)}
			if diagnostic.cause == exchangeCauseTimeout {
				if !diagnostic.stageStartedAt.IsZero() {
					details = append(details, "stage_started_at", diagnostic.stageStartedAt)
				}
				if !diagnostic.gaveUpAt.IsZero() {
					details = append(details, "gave_up_at", diagnostic.gaveUpAt)
				}
			}
			details = append(details, connectionIDLogAttrs(closeDiagnostics)...)
			details = append(details, closedAtLogAttrs(closeDiagnostics)...)
			s.logServerFailure(category, details...)
			return
		}
	}
	if category == serverFailureRequest {
		details = withSafeRPCErrorCode([]any{
			"rpc_method", UnknownRPCMethod,
			"cause", string(classifyRequestFailure(nil, err)),
			"error", safeRPCErrorName(err),
		}, err)
		if diagnostic, ok := errors.AsType[*rpcRequestError](err); ok {
			details = diagnostic.logAttrs()
		}
	}
	if category == serverFailureIdleTimeout {
		details = append(details, idleTimeoutLogAttrs(closeDiagnostics)...)
	} else {
		details = append(details, connectionIDLogAttrs(closeDiagnostics)...)
		details = append(details, closedAtLogAttrs(closeDiagnostics)...)
	}
	s.logServerFailure(category, details...)
}

func (s *Server) logWebSocketServeFailure(failure *webSocketServeFailureError) {
	details := []any{
		"operation", "websocket_serve_loop",
		"stage", failure.stage,
		"cause", failure.cause,
		"error", safeWebSocketErrorText(failure.err, failure.cause),
	}
	if diagnostic, ok := errors.AsType[*rpcRequestError](failure.err); ok && diagnostic != nil {
		details = append(details,
			"rpc_method", diagnostic.method,
			"request_id", diagnostic.requestID,
			"error_category", string(diagnostic.errorCategory),
		)
		details = withSafeRPCErrorCode(details, diagnostic.err)
	}
	category := serverFailureWebSocket
	if errors.Is(failure.err, errIdleReadTimeout) {
		category = serverFailureIdleTimeout
		details = append(details, connectionIDLogAttrs(failure.diagnostics)...)
		details = append(details, closedAtLogAttrs(failure.diagnostics)...)
		details = append(details, idleTimeoutContextLogAttrs(failure.diagnostics)...)
	} else {
		if failure.diagnostics != nil && failure.diagnostics.hasAuthKeyID {
			details = append(details, "auth_key_id", hex.EncodeToString(failure.diagnostics.authKeyID[:]))
		}
		details = append(details, connectionIDLogAttrs(failure.diagnostics)...)
		details = append(details, closedAtLogAttrs(failure.diagnostics)...)
	}
	s.logServerFailure(category, details...)
}

func (s *Server) logPendingLoginLeaseFailure(err error, transportName string) {
	if transportName == websocketPath {
		s.log.Error("maintain pending login limit lease", "error", safeWebSocketErrorText(err, "pending_login"))
		return
	}
	s.log.Error("maintain pending login limit lease", "err", err)
}

func newWebSocketServeFailure(stage string, err error, diagnostics *transportCloseDiagnostics) *webSocketServeFailureError {
	if exchangeErr, ok := errors.AsType[*exchangeFailureError](err); ok && exchangeErr != nil {
		stage = string(exchangeErr.stage)
	}
	return &webSocketServeFailureError{
		stage:       stage,
		cause:       classifyWebSocketServeCause(stage, err),
		err:         err,
		diagnostics: diagnostics,
	}
}

func classifyWebSocketServeCause(stage string, err error) string {
	switch {
	case errors.Is(err, errIdleReadTimeout), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, errAuthKeyLookupFailure):
		return "auth_key_lookup"
	case errors.Is(err, errAuthKeyPersistenceFailure):
		return "key_persistence"
	case errors.Is(err, errAuthKeyExchangeFailure):
		if diagnostic, ok := errors.AsType[*exchangeFailureError](err); ok && diagnostic != nil {
			switch diagnostic.cause {
			case exchangeCauseTimeout:
				return "timeout"
			case exchangeCausePeerClose:
				return "peer_close"
			case exchangeCauseUnexpected, exchangeCauseDecode:
				return "protocol_decode"
			case exchangeCauseWrite:
				return "transport"
			}
		}
		return "exchange"
	}
	if diagnostic, ok := errors.AsType[*rpcRequestError](err); ok && diagnostic != nil {
		if diagnostic.cause != requestFailureOther {
			return string(diagnostic.cause)
		}
		return "request_processing"
	}
	if diagnostic, ok := errors.AsType[*requestFailureCauseError](err); ok && diagnostic != nil && diagnostic.cause != requestFailureOther {
		return string(diagnostic.cause)
	}
	if errors.Is(err, errRequestHandlingFailure) {
		return "request_processing"
	}
	if isWebSocketProtocolDecodeError(err) {
		return "protocol_decode"
	}
	if networkErr, ok := errors.AsType[net.Error](err); ok {
		if networkErr.Timeout() {
			return "timeout"
		}
		return "transport"
	}
	switch stage {
	case "read_frame", "write_auth_key_not_found", "connection_cleanup":
		return "transport"
	case "read_auth_key_id", "validate_auth_key_id":
		return "protocol_decode"
	case "key_exchange":
		return "exchange"
	case "auth_key_lookup", "refresh_auth_key":
		return "auth_key_lookup"
	case "maintain_pending_login_lease":
		return "pending_login"
	case "dispatch_rpc":
		return "request_processing"
	default:
		return "internal"
	}
}

// safeWebSocketErrorText maps failures to fixed diagnostics so arbitrary error
// text cannot leak auth keys, payloads, tokens, or other request data.
func safeWebSocketErrorText(err error, cause string) string {
	switch {
	case errors.Is(err, errIdleReadTimeout):
		return "idle read timeout"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	case errors.Is(err, context.Canceled):
		return "operation canceled"
	case errors.Is(err, errAuthKeyLookupFailure):
		if detail := safeAuthKeyLookupErrorText(err); detail != "" {
			return detail
		}
		return "auth key lookup failed"
	case errors.Is(err, errAuthKeyPersistenceFailure):
		return "auth key persistence failed"
	case errors.Is(err, errAuthKeyExchangeFailure):
		return safeExchangeErrorText(err)
	case errors.Is(err, errRequestHandlingFailure):
		return "request handling failed"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "peer closed the connection"
	case errors.Is(err, net.ErrClosed), errors.Is(err, io.ErrClosedPipe):
		return "connection closed"
	}
	if unexpected, ok := errors.AsType[*bin.UnexpectedIDErr](err); ok && unexpected != nil {
		return "unexpected protocol constructor"
	}
	if invalidLength, ok := errors.AsType[*bin.InvalidLengthError](err); ok && invalidLength != nil {
		return "invalid protocol length"
	}
	if detail := safeTransportErrorText(err); detail != "" {
		return detail
	}
	switch cause {
	case "timeout":
		return "transport timeout"
	case "peer_close":
		return "peer closed the connection"
	case "transport":
		return "transport failure"
	case "protocol_decode":
		return "protocol decode failure"
	case "auth_key_lookup":
		return "auth key lookup failed"
	case "key_persistence":
		return "auth key persistence failed"
	case "exchange":
		return "key exchange failure"
	case "request_processing":
		return "request processing failure"
	case "pending_login":
		return "pending login state failure"
	default:
		return "internal error"
	}
}

func safeExchangeErrorText(err error) string {
	if detail := safeTransportErrorText(err); detail != "" {
		return detail
	}
	if errors.Is(err, errAuthKeyLookupFailure) {
		if detail := safeAuthKeyLookupErrorText(err); detail != "" {
			return detail
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "peer closed the connection"
	}
	if errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
		return "connection closed"
	}
	if unexpected, ok := errors.AsType[*bin.UnexpectedIDErr](err); ok && unexpected != nil {
		return "unexpected protocol constructor"
	}
	if invalidLength, ok := errors.AsType[*bin.InvalidLengthError](err); ok && invalidLength != nil {
		return "invalid protocol length"
	}
	if diagnostic, ok := errors.AsType[*exchangeFailureError](err); ok && diagnostic != nil {
		switch diagnostic.cause {
		case exchangeCauseTimeout:
			return "transport timeout"
		case exchangeCausePeerClose:
			return "peer closed the connection"
		case exchangeCauseUnexpected:
			return "unexpected protocol constructor"
		case exchangeCauseDecode:
			return "protocol decode failure"
		case exchangeCauseWrite:
			return "transport failure"
		}
	}
	return "auth key exchange failed"
}

func safeAuthKeyLookupErrorText(err error) string {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if ok && pgErr != nil {
		code := pgErr.Code
		if len(code) != 5 {
			code = "unknown"
		} else {
			for _, r := range code {
				if (r < '0' || r > '9') && (r < 'A' || r > 'Z') {
					code = "unknown"
					break
				}
			}
		}

		if category := safePostgreSQLStateCategory(code); category != "" {
			return "PostgreSQL " + category + " (SQLSTATE " + code + ")"
		}
		return "PostgreSQL error (SQLSTATE " + code + ")"
	}

	return safePostgreSQLConnectErrorText(err)
}

// authKeyLookupLogAttrs names the cause of a failed key lookup without logging
// the store's error text.
func authKeyLookupLogAttrs(err error) []any {
	cause := safeAuthKeyLookupErrorText(err)
	if cause == "" {
		root := err
		for next := errors.Unwrap(root); next != nil; next = errors.Unwrap(root) {
			root = next
		}
		cause = fmt.Sprintf("%T", root)
	}
	return []any{"error", safeRPCErrorName(err), "cause", cause}
}

func safePostgreSQLStateCategory(code string) string {
	switch code {
	case "08001", "08006":
		return "connection failure"
	case "40001":
		return "serialization failure"
	case "40P01":
		return "deadlock detected"
	case "57014":
		return "query canceled"
	case "22P02":
		return "invalid text representation"
	case "23503":
		return "foreign key violation"
	case "23505":
		return "unique constraint violation"
	case "28P01":
		return "authentication failure"
	case "42P01":
		return "undefined table"
	case "42703":
		return "undefined column"
	case "53300":
		return "connection limit reached"
	default:
		return ""
	}
}

func safePostgreSQLConnectErrorText(err error) string {
	connectErr, isConnectErr := errors.AsType[*pgconn.ConnectError](err)
	opErr, isOpErr := errors.AsType[*net.OpError](err)
	if (!isConnectErr || connectErr == nil) && (!isOpErr || opErr == nil) {
		return ""
	}

	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok && dnsErr != nil {
		return "PostgreSQL DNS lookup failed"
	}
	if detail := safeTransportErrorText(err); detail != "" {
		return "PostgreSQL " + detail
	}
	if networkErr, ok := errors.AsType[net.Error](err); ok && networkErr.Timeout() {
		return "PostgreSQL connection timed out"
	}
	return "PostgreSQL connection failure"
}

func safeTransportErrorText(err error) string {
	switch {
	case errors.Is(err, syscall.ECONNRESET):
		return "connection reset by peer"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, syscall.ECONNABORTED):
		return "connection aborted"
	case errors.Is(err, syscall.ETIMEDOUT):
		return "connection timed out"
	case errors.Is(err, syscall.EPIPE):
		return "broken pipe"
	case errors.Is(err, syscall.ENOTCONN):
		return "not connected"
	case errors.Is(err, syscall.ENETUNREACH):
		return "network unreachable"
	case errors.Is(err, syscall.EHOSTUNREACH):
		return "host unreachable"
	}
	return ""
}

func isWebSocketProtocolDecodeError(err error) bool {
	unexpected, hasUnexpected := errors.AsType[*bin.UnexpectedIDErr](err)
	invalidLength, hasInvalidLength := errors.AsType[*bin.InvalidLengthError](err)
	return hasUnexpected && unexpected != nil || hasInvalidLength && invalidLength != nil
}

func (s *Server) logTransportClose(diagnostics *transportCloseDiagnostics, err error) {
	if diagnostics.closedAt.IsZero() {
		diagnostics.closedAt = time.Now()
	}
	reason := classifyTransportCloseReason(err)
	if diagnostics.transport == websocketPath && reason != transportCloseReasonTimeout {
		if isWebSocketDisconnect(err) {
			reason = transportCloseReasonClientClose
		} else if err != nil && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
			reason = transportCloseReasonServerError
		}
	}
	attrs := []any{
		"transport", diagnostics.transport,
		"step", string(diagnostics.step),
		"reason", string(reason),
	}
	attrs = append(attrs, connectionIDLogAttrs(diagnostics)...)
	attrs = append(attrs, closedAtLogAttrs(diagnostics)...)
	if diagnostics.exchangeStage != "" {
		attrs = append(attrs, "stage", string(diagnostics.exchangeStage))
		if !diagnostics.exchangeStageStartedAt.IsZero() {
			attrs = append(attrs, "stage_started_at", diagnostics.exchangeStageStartedAt)
		}
		if !diagnostics.exchangeGaveUpAt.IsZero() {
			attrs = append(attrs, "gave_up_at", diagnostics.exchangeGaveUpAt)
		}
	}
	if diagnostics.transport == websocketPath && diagnostics.hasAuthKeyID {
		attrs = append(attrs, "auth_key_id", hex.EncodeToString(diagnostics.authKeyID[:]))
	}
	if diagnostics.step == transportCloseStepAuthorized && (reason == transportCloseReasonClientClose || reason == transportCloseReasonServerClose) {
		s.log.Debug("transport connection closed", attrs...)
		return
	}
	sampler := &s.preAuthCloseLog
	if diagnostics.step == transportCloseStepAuthorized {
		sampler = &s.authorizedCloseLog
	}
	dropped, ok := sampler.allow(time.Now(), preAuthLogInterval)
	if !ok {
		return
	}
	attrs = append(attrs, "suppressed", dropped)
	s.log.Log(context.Background(), slog.LevelInfo, "transport connection closed", attrs...)
}

func connectionIDLogAttrs(diagnostics *transportCloseDiagnostics) []any {
	if diagnostics == nil {
		return nil
	}
	return connectionIdentityLogAttrs(diagnostics.connectionID, diagnostics.openedAt)
}

func connectionIdentityLogAttrs(connectionID string, openedAt time.Time) []any {
	if connectionID == "" {
		return nil
	}
	attrs := []any{"connection_id", connectionID}
	if !openedAt.IsZero() {
		attrs = append(attrs, "opened_at", openedAt)
	}
	return attrs
}

func closedAtLogAttrs(diagnostics *transportCloseDiagnostics) []any {
	if diagnostics == nil || diagnostics.connectionID == "" || diagnostics.closedAt.IsZero() {
		return nil
	}
	return []any{"closed_at", diagnostics.closedAt}
}

func idleTimeoutLogAttrs(diagnostics *transportCloseDiagnostics) []any {
	if diagnostics == nil {
		return nil
	}
	attrs := connectionIDLogAttrs(diagnostics)
	attrs = append(attrs, closedAtLogAttrs(diagnostics)...)
	attrs = append(attrs, idleTimeoutContextLogAttrs(diagnostics)...)
	if diagnostics.exchangeStage != "" {
		attrs = append(attrs, "stage", string(diagnostics.exchangeStage))
		if !diagnostics.exchangeStageStartedAt.IsZero() {
			attrs = append(attrs, "stage_started_at", diagnostics.exchangeStageStartedAt)
		}
		if !diagnostics.exchangeGaveUpAt.IsZero() {
			attrs = append(attrs, "gave_up_at", diagnostics.exchangeGaveUpAt)
		}
	}
	return attrs
}

func idleTimeoutContextLogAttrs(diagnostics *transportCloseDiagnostics) []any {
	if diagnostics == nil {
		return nil
	}
	var attrs []any
	if diagnostics.hasAuthKeyID {
		attrs = append(attrs, "auth_key_id", hex.EncodeToString(diagnostics.authKeyID[:]))
	}
	if diagnostics.hasSessionID {
		attrs = append(attrs, "session_id", diagnostics.sessionID)
	}
	if !diagnostics.lastFrameReceivedAt.IsZero() {
		attrs = append(attrs, "last_frame_received_at", diagnostics.lastFrameReceivedAt)
	}
	if !diagnostics.readDeadline.IsZero() {
		attrs = append(attrs, "read_deadline", diagnostics.readDeadline)
	}
	if diagnostics.deadlineSource != "" {
		attrs = append(attrs, "deadline_source", diagnostics.deadlineSource)
	}
	return attrs
}

func (s *Server) logServerFailure(category serverFailureCategory, details ...any) {
	var sampler *logSampler
	switch category {
	case serverFailureKeyPersistence:
		sampler = &s.keyPersistenceErrorLog
	case serverFailureExchange:
		sampler = &s.exchangeErrorLog
	case serverFailureIdleTimeout:
		sampler = &s.idleTimeoutErrorLog
	case serverFailureWebSocket:
		sampler = &s.webSocketServeErrorLog
	case serverFailureRequest:
		sampler = &s.requestHandlingErrorLog
	default:
		return
	}
	if dropped, ok := sampler.allow(time.Now(), preAuthLogInterval); ok {
		attrs := make([]any, 0, 4+len(details))
		attrs = append(attrs, "category", string(category), "suppressed", dropped)
		attrs = append(attrs, details...)
		s.log.Warn("server operation failed", attrs...)
	}
}

func (s *Server) logAuthKeyNotFound(reason authKeyNotFoundReason, id [8]byte, peer netip.Addr) {
	var sampler *logSampler
	switch reason {
	case authKeyLookupMiss:
		sampler = &s.lookupMissLog
	case authKeyExchangeLookupMiss:
		sampler = &s.exchangeLookupMissLog
	default:
		return
	}
	now := time.Now()
	dropped, ok := sampler.allow(now, preAuthLogInterval)
	if !ok {
		return
	}
	s.log.Info("server rejected MTProto auth key",
		"reason", string(reason),
		"auth_key_id", hex.EncodeToString(id[:]),
		"peer_addr", peer.String(),
		"event_time", now,
		"suppressed", dropped,
	)
}

// logNegotiation reports a connection that never became one, sampled: a refused
// or malformed connection is driven by whoever can reach the port,
// unauthenticated, so a line each is a log an attacker writes as fast as it can
// open sockets. The line that does come out says how many it stands for, or the
// bound would turn a flood into silence.
func (s *Server) logNegotiation(err error, diagnostics *transportCloseDiagnostics) {
	if s.rpcTracer != nil {
		s.rpcTracer.recordTransportNegotiationError()
	}
	if isDisconnect(err) {
		return
	}
	if dropped, ok := s.negotiationLog.allow(time.Now(), negotiationLogInterval); ok {
		attrs := make([]any, 0, 6)
		attrs = append(attrs, "err", err, "suppressed", dropped)
		attrs = append(attrs, connectionIDLogAttrs(diagnostics)...)
		s.log.Info("transport negotiation error", attrs...)
	}
}

// dropRefused closes a socket refused by a pre-auth bound. Closing is the whole
// of a refusal: nothing is written back, because a peer past a cap is not owed
// an answer and writing one is work the refusal exists to avoid.
func (s *Server) dropRefused(sock net.Conn, connectionID string, openedAt time.Time) {
	if err := sock.Close(); err != nil && !isDisconnect(err) {
		attrs := make([]any, 0, 6)
		attrs = append(attrs, "err", err)
		attrs = append(attrs, connectionIdentityLogAttrs(connectionID, openedAt)...)
		s.log.Info("close refused connection", attrs...)
	}
}

// isDisconnect reports expected peer disconnects. Bounded read timeouts are
// sampled separately so they do not fall through as request-handling failures.
func isDisconnect(err error) bool {
	if errors.Is(err, errIdleReadTimeout) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, errPeerDisconnected) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && (opErr.Op == "read" || opErr.Op == "write") {
		return true
	}
	return false
}

// frameMsgID is the msg_id of a frame refused before dispatch, for its log line.
// A frame that does not verify under key reports 0.
func (s *Server) frameMsgID(key crypto.AuthKey, frame []byte) int64 {
	encrypted := &crypto.EncryptedMessage{}
	if err := encrypted.DecodeWithoutCopy(&bin.Buffer{Buf: frame}); err != nil {
		return 0
	}
	msg, err := s.cipher.Decrypt(key, encrypted)
	if err != nil {
		return 0
	}
	return msg.MessageID
}

// serveConn reads frames from conn: zero auth key ID starts key exchange, a
// known ID drives the RPC path, and an unknown non-zero ID gets an
// AuthKeyNotFound protocol error.
//
// clientAddr is the peer address of this socket, captured at accept. It travels
// with every request the connection produces and is never re-read from
// anything the client sends.
//
// slot is the connection's place in the pre-auth bounds, cleared by the first
// frame that decrypts under a key this server issued. It is nil for a connection
// that was never accepted through a listener.
func (s *Server) serveConn(ctx context.Context, tconn transport.Conn, clientAddr netip.Addr, slot *preAuthSlot) (rErr error) {
	return s.serveConnMode(ctx, ctx, tconn, clientAddr, slot, nil, false, transportTCP, s.handler)
}

func (s *Server) serveConnWithContexts(readCtx, requestCtx context.Context, tconn transport.Conn, clientAddr netip.Addr, slot *preAuthSlot, markServing func() bool) (rErr error) {
	return s.serveConnWithHandlerContexts(readCtx, requestCtx, tconn, clientAddr, slot, markServing, s.handler)
}

func (s *Server) serveConnWithHandlerContexts(readCtx, requestCtx context.Context, tconn transport.Conn, clientAddr netip.Addr, slot *preAuthSlot, markServing func() bool, handler Handler) (rErr error) {
	return s.serveConnWithHandlerContextsAndTransport(readCtx, requestCtx, tconn, clientAddr, slot, markServing, transportTCP, handler)
}

func (s *Server) serveConnWithHandlerContextsAndTransport(readCtx, requestCtx context.Context, tconn transport.Conn, clientAddr netip.Addr, slot *preAuthSlot, markServing func() bool, transportName string, handler Handler) (rErr error) {
	return s.serveConnMode(readCtx, requestCtx, tconn, clientAddr, slot, markServing, true, transportName, handler)
}

func (s *Server) serveConnMode(readCtx, requestCtx context.Context, tconn transport.Conn, clientAddr netip.Addr, slot *preAuthSlot, markServing func() bool, monitorPeer bool, transportName string, handler Handler) (rErr error) {
	closeDiagnostics := newTransportCloseDiagnostics(transportName, "", time.Time{})
	defer func() {
		s.logTransportClose(closeDiagnostics, rErr)
	}()
	return s.serveConnModeWithDiagnostics(readCtx, requestCtx, tconn, clientAddr, slot, markServing, monitorPeer, handler, closeDiagnostics)
}

func (s *Server) serveConnWithHandlerContextsAndTransportDiagnostics(readCtx, requestCtx context.Context, tconn transport.Conn, clientAddr netip.Addr, slot *preAuthSlot, markServing func() bool, transportName string, handler Handler, closeDiagnostics *transportCloseDiagnostics) (rErr error) {
	if closeDiagnostics == nil {
		closeDiagnostics = newTransportCloseDiagnostics(transportName, "", time.Time{})
	}
	return s.serveConnModeWithDiagnostics(readCtx, requestCtx, tconn, clientAddr, slot, markServing, true, handler, closeDiagnostics)
}

func (s *Server) serveConnModeWithDiagnostics(readCtx, requestCtx context.Context, tconn transport.Conn, clientAddr netip.Addr, slot *preAuthSlot, markServing func() bool, monitorPeer bool, handler Handler, closeDiagnostics *transportCloseDiagnostics) (rErr error) {
	if closeDiagnostics == nil {
		closeDiagnostics = newTransportCloseDiagnostics(transportTCP, "", time.Time{})
	}
	failureStage := "connection_cleanup"
	defer func() {
		if closeDiagnostics.transport != websocketPath || rErr == nil || isWebSocketDisconnect(rErr) {
			return
		}
		if diagnostic, ok := errors.AsType[*webSocketServeFailureError](rErr); ok && diagnostic != nil {
			return
		}
		rErr = newWebSocketServeFailure(failureStage, rErr, closeDiagnostics)
	}()

	connLog := s.log
	if closeDiagnostics.connectionID != "" {
		connLog = connLog.With(connectionIDLogAttrs(closeDiagnostics)...)
	}
	conn := newConn(tconn, s.cipher, s.msgID, s.clock, s.writeTimeout, connLog)
	conn.connectionID = closeDiagnostics.connectionID
	conn.openedAt = closeDiagnostics.openedAt
	conn.listenerPath = slot.listenerPath()
	conn.signUpClosed = !handlerAllowsSignUp(handler)
	conn.shutdown = s.shutdown
	conn.peerCancels = s.peerCancels
	conn.ackFailed = func(err error, rpcTypeIDs []uint32) {
		if !isDisconnect(err) {
			failure := requestFailureContext(nil, err)
			if failure.cause == requestFailureTransport {
				failure.errorCategory = RPCResultTransportFailure
			}
			details := append([]any{"operation", "msgs_ack"}, failure.logAttrs()...)
			if len(rpcTypeIDs) == 1 {
				details = append(details, "rpc_type_id", rpcTypeIDs[0])
			} else if len(rpcTypeIDs) > 1 {
				details = append(details, "rpc_type_ids", rpcTypeIDs)
			}
			details = append(details, connectionIDLogAttrs(closeDiagnostics)...)
			s.logServerFailure(serverFailureRequest, details...)
		}
	}
	var peerReader *peerFrameReader
	if monitorPeer {
		peerReader = &peerFrameReader{server: s, handler: handler, requestCtx: requestCtx, transport: tconn, conn: conn}
	}
	hardCutoffDone := make(chan struct{})
	stopHardCutoff := context.AfterFunc(requestCtx, func() {
		defer close(hardCutoffDone)
		// requestCtx already cancels every admitted RPC. Do not separately
		// cancel the child RPC context here: that could wake its handler before
		// the shared completion context has inherited the same hard cutoff.
		if err := conn.closeAtHardCutoff(); err != nil && !isDisconnect(err) {
			attrs := append(connectionIDLogAttrs(closeDiagnostics), "err", err)
			s.log.Info("close connection at drain cutoff", attrs...)
		}
	})
	defer func() {
		if !stopHardCutoff() {
			<-hardCutoffDone
		}
	}()
	defer func() {
		if err := conn.concurrentRPCs.wait(); err != nil {
			if rErr == nil {
				rErr = err
			} else {
				rErr = errors.Join(rErr, err)
			}
		}
		// A worker can still refuse a request until the wait above returns.
		conn.flushDroppedRequestLogs()
		conn.stopAcks()
		if err := conn.closeServer(); err != nil && rErr == nil && !isDisconnect(err) {
			failureStage = "connection_cleanup"
			rErr = err
		}
		if peerReader != nil {
			peerReader.join()
		}
	}()
	// The not-implemented sampler holds its suppressed count open until a later
	// line on this conn, and a conn that ends or goes quiet has no later line.
	// The drop writes whatever it owes, before the socket closes and never
	// under any counter lock the sampler would have — there is none.
	defer conn.FlushUnimplementedLog()
	b := new(bin.Buffer)
	var lastTouch touchState
	var exchangeAttempts int
	// registeredUser is the userID this conn is currently registered under
	// (0 = none). rebind and unbind are the only things that write it, so every
	// path that changes or drops the binding (rebind, unbind, renegotiation,
	// loop exit) goes through one of them.
	//
	// Ownership is dropped before the registry buckets change: Conns gives
	// delivery a snapshot and the update batch is built from the database before
	// anything is written, so a delivery for the previous user can already be in
	// flight. setOwner waits for that write to finish and makes every later one
	// fail its ownership check; moving the conn between buckets alone would not
	// stop it. setOwner also clears the push watermark, since the previous
	// owner's pts means nothing in the new owner's space. A new owner is taken
	// only after the registration has cleared the revocation watch.
	var registeredUser int64
	// registeredAuthKey is the permanent key the registration was admitted for.
	// Eviction and revocation are checked per key, so a switch to a temporary
	// key bound to another key of the same user must be admitted again.
	var registeredAuthKey int64
	// unbind disowns the conn and removes it from its user's bucket.
	unbind := func() {
		conn.setOwner(0)
		if registeredUser != 0 {
			if last, change := s.registry.RemoveWithStatus(registeredUser, conn); last {
				s.registry.NotifyStatusChange(requestCtx, change)
			}
			registeredUser = 0
		}
		registeredAuthKey = 0
	}
	// rebind registers the conn under userID and reports whether it is bound.
	// admit reads the key before the conn enters the bucket. A revocation that
	// commits after that read notifies this replica, and the notification is
	// either seen by the watch, which refuses the registration, or finds the conn
	// in the bucket and closes it. The owner is taken only after the watch clears,
	// so no push reaches a socket whose key was revoked meanwhile. A switch to
	// another key of the same user keeps the socket in its bucket: the slot and
	// the presence it carries are not released, and only the key is revalidated.
	rebind := func(userID, authKeyID int64, admit func() error) (bool, error) {
		if userID == registeredUser && (userID == 0 || authKeyID == registeredAuthKey) {
			return true, nil
		}
		if userID != 0 && userID == registeredUser {
			// Same user, another key: the socket keeps its slot, so the user's
			// presence does not flap and no other socket can take the slot while the
			// new key is revalidated. Pushes stop until the new key is confirmed.
			conn.setOwner(0)
			s.registry.beginRegistration(userID, authKeyID)
			if err := admit(); err != nil {
				s.registry.endRegistration(userID, authKeyID)
				unbind()
				return false, err
			}
			if s.registry.endRegistration(userID, authKeyID) {
				// Evicted while switching: the socket leaves, and its offline
				// transition is real because it was online.
				unbind()
				return false, errRegistrationRevoked
			}
			registeredAuthKey = authKeyID
			conn.setOwner(userID)
			return true, nil
		}
		unbind()
		if userID == 0 {
			return true, nil
		}
		s.registry.beginRegistration(userID, authKeyID)
		if err := admit(); err != nil {
			s.registry.endRegistration(userID, authKeyID)
			return false, err
		}
		added, evicted, change := s.registry.finishRegistration(userID, authKeyID, conn)
		if evicted {
			// Refused before it entered the bucket, so it owes no presence change.
			return false, errRegistrationRevoked
		}
		if !added {
			// The user already holds the maximum number of sockets here. The conn
			// stays disowned and the caller closes it, rather than serving a socket
			// the user's updates will never reach.
			return false, nil
		}
		registeredUser = userID
		registeredAuthKey = authKeyID
		conn.setOwner(userID)
		s.registry.NotifyStatusChange(requestCtx, change)
		return true, nil
	}
	// The registry only holds live sockets, and a delivery already holding this
	// conn in a snapshot writes nothing to it on the way out.
	defer unbind()
	// Where the pre-auth slot ends, this begins: the connection is out from
	// under the bounds on anonymous sockets the moment it proves a key, and
	// under the per-user cap only once someone signs in on that key. The hold is
	// what counts it in between, and it is given back whatever ends the
	// connection.
	path := conn.listenerPath
	hold := &unboundKeyHold{lim: s.unboundKeys, path: path}
	defer hold.release()
	pending := s.newPendingLoginHold(path)
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(requestCtx), 5*time.Second)
		defer cancel()
		if err := pending.release(releaseCtx); err != nil {
			s.log.Error("release pending login limit lease", "err", err)
		}
	}()
	var pendingLoginObserved bool
	var pendingLoginStart time.Time
	var pendingLoginStartSet bool
	var pendingLoginDeadline time.Time
	var frameAckAdmission *readAheadAckAdmission
	var frameAuthHold bool
	releaseFrameAuthBinding := func() {
		if frameAuthHold {
			frameAuthHold = false
			peerReader.prefetch(nil)
		}
	}
	if peerReader != nil {
		conn.onFrameAdmitted = func(hold *frameHold) {
			conn.admitAckBinding(s)
			// Every admitted frame rechecks the held ones: this one may have
			// registered a newly signed-in key, or an earlier one answered what
			// they wait on.
			peerReader.prefetch(hold)
			frameAuthHold = hold != nil
		}
	}
	readFrame := func(readDeadline time.Time, idleDeadline bool) error {
		releaseFrameAuthBinding()
		// The reader keeps the admission for its receipts. It must not keep what
		// was read out of the frame while the socket waits for the next one.
		if frameAckAdmission != nil {
			frameAckAdmission.inspection = nil
		}
		frameAckAdmission = nil
		if peerReader == nil {
			if err := s.readOrDrainWithTimeout(readCtx, tconn, b, readDeadline, s.readTimeout, idleDeadline); err != nil {
				return err
			}
			conn.frameReceivedAt = time.Now()
			return nil
		}
		frame, receivedAt, ackAdmission, err := peerReader.next(s.shutdown.drainCtx, readDeadline, idleDeadline)
		if frame != nil {
			b.ResetTo(frame.Buf)
			conn.frameReceivedAt = receivedAt
			frameAckAdmission = ackAdmission
			frameAuthHold = ackAdmission != nil && ackAdmission.authBinding && !ackAdmission.missingBinding
		}
		return err
	}
	firstFrame := true
	var pendingLoginTimer *time.Timer
	observePendingLogin := func(ctx context.Context, startedAt time.Time, remaining time.Duration) (bool, error) {
		if !pendingLoginObserved {
			acquired, err := pending.acquire(ctx)
			if err != nil {
				return false, err
			}
			if !acquired {
				// Not marked observed: a denied connection must not pass the
				// next frame's check as if it held the lease.
				if dropped, ok := s.pendingLoginCapLog.allow(time.Now(), preAuthLogInterval); ok {
					attrs := connectionIDLogAttrs(closeDiagnostics)
					attrs = append(attrs, "cap", s.pendingLogins.max, "suppressed", dropped)
					s.log.Info("connection closed at the pending-login cap", attrs...)
				}
				return false, nil
			}
			pendingLoginObserved = true
		}
		if pendingLoginStartSet && pendingLoginStart.Equal(startedAt) {
			return true, nil
		}
		if pendingLoginStartSet {
			if err := pending.renew(ctx); err != nil {
				return false, err
			}
		}

		conn.MarkPendingLogin(startedAt, remaining)
		pendingLoginStart = startedAt
		pendingLoginStartSet = true
		if pendingLoginTimer != nil {
			pendingLoginTimer.Stop()
			pendingLoginTimer = nil
		}
		pendingLoginDeadline = time.Now()
		if remaining > 0 {
			pendingLoginDeadline = pendingLoginDeadline.Add(remaining)
			pendingLoginTimer = time.AfterFunc(remaining, func() {
				if !conn.pendingLoginSince().Equal(startedAt) {
					return
				}
				if err := conn.Close(); err != nil && !isDisconnect(err) {
					attrs := append(connectionIDLogAttrs(closeDiagnostics), "err", err)
					s.log.Info("close connection at the pending-login ceiling", attrs...)
				}
				if dropped, ok := s.pendingLoginCeilingLog.allow(time.Now(), preAuthLogInterval); ok {
					attrs := connectionIDLogAttrs(closeDiagnostics)
					attrs = append(attrs, "lifetime", s.pendingLoginLifetime, "suppressed", dropped)
					s.log.Info("connection closed at the pending-login lifetime ceiling", attrs...)
				}
			})
		}
		return true, nil
	}
	// A container entry that binds this key continues as the permanent key. Its
	// connection cap and pending-login lease are charged here, before the next
	// entry dispatches, as a frame on that key would charge them. The lease
	// calls run under the container's RPC deadline, so a stalled lease store
	// cannot hold the container past it.
	conn.bindAdmission = func(admissionCtx context.Context, resolved AuthKeyResolution) error {
		if !hold.charge(resolved.AuthorizationKeyID(), resolved.userID) {
			return errUnboundKeyCap
		}
		if resolved.pending.UserID == 0 {
			return nil
		}
		failureStage = "maintain_pending_login_lease"
		admitted, err := observePendingLogin(admissionCtx, resolved.pending.StartedAt, resolved.pending.Remaining)
		if err != nil {
			s.logPendingLoginLeaseFailure(err, closeDiagnostics.transport)
			return errors.Join(errRequestHandlingFailure, markRequestFailureCause(requestFailurePendingLoginStore, err))
		}
		if !admitted {
			return errBindAdmissionRefused
		}
		return nil
	}
	defer func() {
		if pendingLoginTimer != nil {
			pendingLoginTimer.Stop()
		}
	}()
	retire := func() {
		s.shutdown.waitForRPCs()
		pushesDone := conn.stopPushAdmission()
		select {
		case <-pushesDone:
		case <-s.shutdown.outputCtx.Done():
			if err := conn.closeTransport(); err != nil && !isDisconnect(err) {
				attrs := append(connectionIDLogAttrs(closeDiagnostics), "err", err)
				s.log.Info("close connection after drain output deadline", attrs...)
			}
			<-pushesDone
		}
		unbind()
		s.shutdown.waitForRetirement(conn.transportClosed.Load())
	}
	for {
		if s.shutdown.draining() {
			retire()
			return nil
		}
		if firstFrame {
			closeDiagnostics.observeExchangeStage(exchangeStageReadReqPQ, time.Now())
		}
		deadlineSource := "default_timeout"
		readDeadline := conn.pingDelayDisconnectDeadline
		if readDeadline.IsZero() {
			readDeadline = conn.authenticatedReadDeadline
		} else {
			deadlineSource = "client_ping_delay_disconnect"
		}
		idleDeadline := !readDeadline.IsZero()
		if !pendingLoginDeadline.IsZero() && (readDeadline.IsZero() || pendingLoginDeadline.Before(readDeadline)) {
			readDeadline = pendingLoginDeadline
			idleDeadline = false
		} else if readDeadline.IsZero() && pendingLoginDeadline.IsZero() {
			idleDeadline = true
		}
		failureStage = "read_frame"
		readStarted := time.Now()
		if err := readFrame(readDeadline, idleDeadline); err != nil {
			if errors.Is(err, errServerDraining) || s.shutdown.draining() {
				retire()
				return nil
			}
			if peerReader == nil {
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errIdleReadTimeout) {
					if closeErr := conn.closeServer(); closeErr != nil && !isDisconnect(closeErr) {
						attrs := append(connectionIDLogAttrs(closeDiagnostics), "err", closeErr)
						s.log.Info("close connection at read deadline", attrs...)
					}
				} else {
					conn.observePeerDisconnect()
				}
			}
			if errors.Is(err, errIdleReadTimeout) {
				closedAt := time.Now()
				closeDiagnostics.closedAt = closedAt
				if closeDiagnostics.hasSessionID {
					closeDiagnostics.observeReadTimeout(readDeadline, deadlineSource, closedAt)
				} else if closeDiagnostics.exchangeStage != "" {
					closeDiagnostics.exchangeGaveUpAt = closedAt
				}
			}
			return err
		}
		closeDiagnostics.lastFrameReceivedAt = conn.frameReceivedAt
		firstFrame = false
		if s.shutdown.draining() {
			retire()
			return nil
		}

		var authKeyID [8]byte
		failureStage = "read_auth_key_id"
		if err := b.PeekN(authKeyID[:], len(authKeyID)); err != nil {
			return errors.Join(errors.New("peek id"), err)
		}
		if closeDiagnostics.transport == websocketPath {
			closeDiagnostics.observeAuthKeyID(authKeyID)
		}
		if authKeyID != ([8]byte{}) && closeDiagnostics.exchangeStage == exchangeStageReadReqPQ {
			closeDiagnostics.clearExchangeStage()
		}

		if authKeyID == ([8]byte{}) {
			// Key exchange never reaches s.keys.Get, so neither the resync below
			// nor the revoked-key check can run on a socket that sends only
			// handshakes. Left registered, such a socket would keep receiving the
			// user's updates for as long as it kept renegotiating, outliving both
			// a rebind and a logOut that unbinds the key, and bounded by nothing.
			// A renegotiating conn holds no established session anyway; it
			// re-registers on its first encrypted frame under the new key.
			//
			// Before runExchange, not after: gotd applies its own 60s
			// DefaultTimeout per handshake read, wider than the frame deadline.
			closeDiagnostics.observeExchangeStage(exchangeStageReadReqPQ, time.Now())
			unbind()
			exchangeTransport := tconn
			if peerReader != nil {
				exchangeTransport = peerQueueConn{Conn: tconn, reader: peerReader}
			}
			failureStage = "key_exchange"
			if err := s.runExchangeWithCloseDiagnosticsForPath(readCtx, exchangeTransport, b, clientAddr, closeDiagnostics, &exchangeAttempts, slot.rateLimitListener(), path); err != nil {
				if errors.Is(err, errKeyExchangeRejected) {
					return nil
				}
				if errors.Is(err, errKeyExchangeRateLimited) {
					return nil
				}
				unexpected, ok := errors.AsType[*exchange.UnexpectedEncryptedError](err)
				if !ok {
					return err
				}
				b.ResetTo(unexpected.Frame)
				authKeyID = unexpected.AuthKeyID
				if closeDiagnostics.transport == websocketPath {
					closeDiagnostics.observeAuthKeyID(authKeyID)
				}
			} else {
				continue
			}
		}

		failureStage = "auth_key_lookup"
		resolved, ok, err := resolveAuthKey(requestCtx, s.keys, authKeyID, s.pendingLoginLifetime)
		receipt := conn.claimReadAhead(frameAckAdmission)
		if err != nil {
			return errors.Join(errAuthKeyLookupFailure, errors.Join(errors.New("get auth key"), err))
		}
		if receipt != nil && (!ok || !receipt.matches(resolved) || receipt != conn.ackBinding.Load()) {
			attrs := append(connectionIDLogAttrs(closeDiagnostics),
				"msg_id", frameAckAdmission.messageID, "user_id", receipt.userID)
			s.log.Info("skipped dispatch because authorization changed after acknowledgement", attrs...)
			// Leave misses to the normal -404 path below so an unbound
			// client can renew its expired temporary key on this socket.
			if ok {
				return nil
			}
		}
		if ok && frameAckAdmission != nil && frameAckAdmission.missingBinding {
			// Its hold was released at prefetch. Never revive that rejected
			// operation after later frames have become eligible for receipts.
			attrs := append(connectionIDLogAttrs(closeDiagnostics), "msg_id", frameAckAdmission.messageID,
				"user_id", resolved.userID, "auth_key_id", hex.EncodeToString(authKeyID[:]))
			s.log.Info("skipped authorization change because auth key was missing at prefetch", attrs...)
			continue
		}
		if !ok {
			activeTemporaryKey := conn.temporaryKey.Load() && conn.CipherAuthKeyID() == AuthKeyIDInt64(authKeyID)
			closeAfterNotFound := registeredUser != 0
			// A key row that disappeared after a socket was registered means the
			// session was removed outside the normal unbind revocation paths. Drop
			// it from the registry and close the socket so it cannot keep receiving
			// pushes under its cached key. A missing row is the only -404 case;
			// registered active temporary keys receive that re-key signal before
			// they close, after the conn is disowned so queued pushes cannot race it.
			//
			// This stays the guarantee. The tg_evict NOTIFY closes a revoked
			// socket that sends nothing, but it is best-effort — not persisted,
			// and lost while a replica's listener is down — so a socket that
			// missed the signal is still caught here on its next frame, and
			// failing that by the read timeout.
			if closeAfterNotFound && !activeTemporaryKey {
				// The deferred cleanup deregisters and disowns the conn.
				return nil
			}
			if closeAfterNotFound {
				unbind()
			}
			failureStage = "write_auth_key_not_found"
			if err := s.sendProtoError(requestCtx, tconn, codec.CodeAuthKeyNotFound); err != nil {
				return err
			}
			s.logAuthKeyNotFound(authKeyLookupMiss, authKeyID, clientAddr)
			if closeAfterNotFound {
				return nil
			}
			continue
		}
		// The peer reader also receives frames while the serve loop is idle.
		// Those can resync an unbound key. A frame queued behind an earlier
		// request must not run as unbound even if logout suppressed its ACK.
		// The write of the answer ahead of it is the boundary, not this loop's
		// read: a read-ahead frame can arrive between the two. When that request
		// removed the user, as a logOut or a staged password login does, its own
		// answer is the boundary. With nothing answered yet, the read is.
		boundary := readStarted.UnixNano()
		if repliedAt := conn.serveReplyAt.Load(); repliedAt != 0 {
			boundary = repliedAt
		}
		if userRemovedAt := conn.lastUserRemovedResultAt.Load(); userRemovedAt != 0 {
			boundary = userRemovedAt
		}
		frameReceivedBeforeAnswer := conn.frameReceivedAt.UnixNano() < boundary
		if frameReceivedBeforeAnswer && registeredUser != 0 && resolved.userID == 0 &&
			conn.CipherAuthKeyID() == AuthKeyIDInt64(authKeyID) {
			attrs := append(connectionIDLogAttrs(closeDiagnostics),
				"msg_id", s.frameMsgID(resolved.key, b.Buf), "user_id", registeredUser)
			s.log.Info("connection closed before dispatch because queued frame lost its user", attrs...)
			return nil
		}
		key := resolved.key
		authorizationKeyID := resolved.authorizationKeyID
		userID := resolved.userID
		provisional := resolved.provisional
		pendingLogin := resolved.pending
		failureStage = "validate_auth_key_id"
		if key.ID != authKeyID {
			return errors.New("auth key ID mismatch")
		}
		if markServing != nil && !markServing() {
			return nil
		}

		if conn.CipherAuthKeyID() != key.IntID() || conn.AuthKeyID() != AuthKeyIDInt64(authorizationKeyID) {
			failureStage = "wait_concurrent_rpcs_for_auth_key_change"
			if err := conn.concurrentRPCs.wait(); err != nil {
				return err
			}
		}
		conn.setKeyWithIdentity(resolved)
		conn.observeAuthorizationOwner(userID)
		// A pending auth key can arrive on any replica after a reconnect. Charge
		// this socket against the shared pending-login cap and arm its
		// database-started lease before dispatching the first request.
		if pendingLogin.UserID != 0 {
			failureStage = "maintain_pending_login_lease"
			admitted, err := observePendingLogin(requestCtx, pendingLogin.StartedAt, pendingLogin.Remaining)
			if err != nil {
				s.logPendingLoginLeaseFailure(err, closeDiagnostics.transport)
				return errors.Join(errRequestHandlingFailure, markRequestFailureCause(requestFailurePendingLoginStore, err))
			}
			if !admitted {
				return nil
			}
		}
		// The slot is handed to rpcHandle, which clears it the instant the
		// frame's MAC verifies, and not at the registry bind below: a client
		// between key exchange and sign-in has no user to bind to and is waiting
		// on a human reading a code — it has already paid for a key exchange, and
		// closing it mid-login would be the bound taking legitimate sessions
		// rather than anonymous holds.
		// An unbound first frame reserves its hold in rpcHandle, after MAC
		// verification but before dispatch, because auth.signIn can mark the
		// connection pending from inside the handler. A hold already charged to
		// this key skips that reservation so the post-dispatch charge below still
		// observes a same-frame rebind. Signed-in sockets are also registered in
		// this callback, before the frame can be answered or reach its handler.
		conn.authorizationBindingRecorded = false
		// The next serve-loop check compares against this frame's answer.
		conn.lastUserRemovedResultAt.Store(0)
		failureStage = "dispatch_rpc"
		admitRegistration := func(expectedUserID, expectedAuthKeyID int64) error {
			current, ok, err := resolveAuthKey(requestCtx, s.keys, authKeyID, s.pendingLoginLifetime)
			if err != nil {
				return errors.Join(errors.New("read auth key for registration"), err)
			}
			if !ok {
				return errRegistrationRevoked
			}
			if current.userID != expectedUserID ||
				AuthKeyIDInt64(current.AuthorizationKeyID()) != expectedAuthKeyID {
				return errBindingMoved
			}
			return nil
		}
		var verifiedMsgID int64 // set once the frame's MAC has verified
		if err := s.rpcHandle(requestCtx, conn, b, userID, provisional, clientAddr, slot, frameAckAdmission, handler, func(msgID int64) error {
			verifiedMsgID = msgID
			if userID != 0 {
				closeDiagnostics.markAuthorized()
			}
			needsUnboundHold := !hold.signedIn && userID == 0 && (!hold.charged || hold.key != authorizationKeyID)
			if needsUnboundHold && !hold.charge(authorizationKeyID, userID) {
				return errUnboundKeyCap
			}
			// setKeyWithIdentity already stopped pushes for a changed owner.
			// Only a verified frame can move the registration or drop it
			// entirely when the key is now unbound.
			failureStage = "read_registration_auth_key"
			registered, err := rebind(userID, AuthKeyIDInt64(authorizationKeyID), func() error {
				return admitRegistration(userID, AuthKeyIDInt64(authorizationKeyID))
			})
			switch {
			case errors.Is(err, errRegistrationRevoked), errors.Is(err, errBindingMoved):
				return err
			case err != nil:
				return errors.Join(errAuthKeyLookupFailure, err)
			case !registered:
				return errRegistrationCap
			default:
				failureStage = "dispatch_rpc"
				return nil
			}
		}); err != nil {
			if errors.Is(err, errServerDraining) {
				retire()
				return nil
			}
			if errors.Is(err, errUnboundKeyCap) {
				if dropped, ok := s.unboundKeyLog.allow(time.Now(), preAuthLogInterval); ok {
					attrs := connectionIDLogAttrs(closeDiagnostics)
					attrs = append(attrs, "cap", s.unboundKeys.max, "suppressed", dropped)
					s.log.Info("connection closed at the cap on one unbound auth key", attrs...)
				}
				return nil
			}
			if errors.Is(err, errBindAdmissionRefused) {
				// The pending-login cap was logged when it refused the lease.
				return nil
			}
			refusalAttrs := func() []any {
				return append(connectionIDLogAttrs(closeDiagnostics),
					"msg_id", verifiedMsgID, "user_id", userID, "auth_key_id", hex.EncodeToString(authKeyID[:]))
			}
			if errors.Is(err, errRegistrationRevoked) {
				s.log.Info("connection closed before request: key revoked before registration", refusalAttrs()...)
				return nil
			}
			if errors.Is(err, errBindingMoved) {
				s.log.Info("connection closed before request: auth key binding moved", refusalAttrs()...)
				return nil
			}
			if errors.Is(err, errRegistrationCap) {
				s.log.Info("connection closed before request at user cap", refusalAttrs()...)
				return nil
			}
			return errors.Join(errRequestHandlingFailure, err)
		}
		closeDiagnostics.observeAuthenticatedFrame(conn.authKey.ID, conn.sessionID)
		// A successful fresh signIn is the only transition that can move the
		// pending start time forward. Its committed database timestamp has
		// already been placed on the connection by the API handler. Keep the
		// shared slot through the connection and extend it when this timestamp
		// moves forward.
		if conn.PendingLogin() {
			failureStage = "maintain_pending_login_lease"
			admitted, err := observePendingLogin(requestCtx, conn.pendingLoginSince(), conn.pendingLoginRemaining())
			if err != nil {
				s.logPendingLoginLeaseFailure(err, closeDiagnostics.transport)
				return errors.Join(errRequestHandlingFailure, markRequestFailureCause(requestFailurePendingLoginStore, err))
			}
			if !admitted {
				return nil
			}
		}

		// Every decrypted frame still gets this post-dispatch charge. A new
		// unbound key was reserved by the callback above before dispatch; a
		// committed binding recorded during this frame may let the charge release
		// an already-held slot after reading the database's current binding.
		//
		// Read the binding after dispatch only if a handler recorded a committed
		// binding on a frame whose key was unbound before dispatch. A socket that
		// has signed in before still reads it: a fresh key may bind on it, and its
		// registration must follow that bind. This also handles containers whose
		// later entries may return the key to an unbound pending-user state before
		// the frame finishes.
		var chargeUser = userID
		// bindUser is the user the socket is registered under after this frame.
		var bindUser = userID
		if userID == 0 && conn.authorizationBindingRecorded {
			var ok bool
			var err error
			failureStage = "refresh_auth_key"
			updated, ok, err := resolveAuthKey(requestCtx, s.keys, authKeyID, s.pendingLoginLifetime)
			if err != nil {
				return errors.Join(errAuthKeyLookupFailure, errors.Join(errors.New("get auth key"), err))
			}
			if !ok {
				// Key was revoked between dispatch and re-read; fall back to the
				// pre-dispatch binding for the charge. The frame already decrypted
				// under this key, so the connection is valid for this frame.
				s.log.Info("bound temporary key vanished before refresh", "auth_key_id", hex.EncodeToString(authKeyID[:]))
				chargeUser = userID
			} else {
				chargeUser = updated.userID
				if updated.temporary && updated.AuthorizationKeyID() != updated.key.ID {
					// A temporary key bound in this frame now answers for its
					// permanent key. Adopt that identity in this frame, so the
					// socket's pre-auth hold is charged to the permanent key even
					// before anyone signs in on it, and once it has a user the socket
					// is registered under that user and evictable by the permanent
					// key's logout, before its next frame.
					failureStage = "adopt_temporary_binding"
					if err := conn.concurrentRPCs.wait(); err != nil {
						return err
					}
					conn.setKeyWithIdentity(updated)
					conn.observeAuthorizationOwner(updated.userID)
					conn.claimBindResult(updated.userID)
					// The permanent key may already await its password. The bound socket
					// then holds that login's slot and lease from this frame on, as a
					// socket that arrived on the key does.
					if updated.pending.UserID != 0 {
						failureStage = "maintain_pending_login_lease"
						admitted, err := observePendingLogin(requestCtx, updated.pending.StartedAt, updated.pending.Remaining)
						if err != nil {
							s.logPendingLoginLeaseFailure(err, closeDiagnostics.transport)
							return errors.Join(errRequestHandlingFailure, markRequestFailureCause(requestFailurePendingLoginStore, err))
						}
						if !admitted {
							return nil
						}
					}
					authorizationKeyID = updated.AuthorizationKeyID()
					bindUser = updated.userID
				}
			}
		}
		if !hold.charge(authorizationKeyID, chargeUser) {
			// This cap log intentionally omits the auth key ID: the cap and
			// suppressed count show the pressure without identifying a client's
			// session. Sampled -404 diagnostics are a separate exception and
			// include the hex key ID.
			if dropped, ok := s.unboundKeyLog.allow(time.Now(), preAuthLogInterval); ok {
				attrs := connectionIDLogAttrs(closeDiagnostics)
				attrs = append(attrs, "cap", s.unboundKeys.max, "suppressed", dropped)
				s.log.Info("connection closed at the cap on one unbound auth key", attrs...)
			}
			return nil
		}
		if chargeUser != 0 || hold.signedIn {
			closeDiagnostics.markAuthorized()
		}
		// A signed-in socket was admitted before dispatch. Keep this rebind for a
		// frame that gives an unbound key a user: its binding did not exist until
		// the handler committed it. For an already admitted socket this is a no-op.
		failureStage = "read_registration_auth_key"
		registered, err := rebind(bindUser, AuthKeyIDInt64(authorizationKeyID), func() error {
			return admitRegistration(bindUser, AuthKeyIDInt64(authorizationKeyID))
		})
		switch {
		case errors.Is(err, errRegistrationRevoked):
			// Revoked after this frame's lookup and before the socket was
			// registered. The frame was answered; the socket is already out of the
			// registry and closes now, so the client re-keys.
			attrs := connectionIDLogAttrs(closeDiagnostics)
			s.log.Info("connection closed: key revoked before registration", attrs...)
			return nil
		case errors.Is(err, errBindingMoved):
			// The key moved to another binding after this frame's lookup. The
			// socket stays open unregistered, and its next frame resolves the new
			// binding and registers it, as after any rebind.
			attrs := connectionIDLogAttrs(closeDiagnostics)
			s.log.Info("connection kept unregistered: auth key binding moved before registration", attrs...)
		case err != nil:
			return errors.Join(errAuthKeyLookupFailure, err)
		case !registered:
			// Past the per-user connection cap. The frame just handled was
			// answered normally; the socket then closes on the way out, so a
			// client that keeps opening sockets is refused the new one instead
			// of costing the user a working one.
			attrs := connectionIDLogAttrs(closeDiagnostics)
			attrs = append(attrs, "user_id", userID)
			s.log.Info("connection refused at user cap", attrs...)
			return nil
		}
		releaseFrameAuthBinding()

		// Advance last-seen only after rpcHandle has decrypted and dispatched the
		// frame, so activity reflects MAC-authenticated traffic. A garbage frame
		// bearing a valid (cleartext) key id fails decryption in rpcHandle and
		// never reaches here, so it cannot spoof DateActive.
		var metadata *AuthorizationMetadata
		if conn.authorizationMetadataSet {
			current := conn.AuthorizationMetadata()
			metadata = &current
		}
		// Unlinked temporary keys have no permanent auth_keys row to touch.
		if !resolved.temporary || authorizationKeyID != key.ID {
			s.touch(requestCtx, authorizationKeyID, clientAddr, bindUser, metadata, conn.canRefreshAuthorizationDetails(bindUser), &lastTouch)
		}
	}
}

// touchState is one connection's activity-write bookkeeping.
type touchState struct {
	at time.Time
	// metadata is the device description last sent with this connection's
	// activity write, nil until one is sent. A failed write counts as sent, so it
	// is retried at touchInterval rather than on every frame.
	metadata *AuthorizationMetadata
}

// touch advances the auth key's last-seen time at most once per touchInterval
// per connection. It is best-effort: a failed update is logged, never fatal, so
// activity tracking cannot break an otherwise-healthy session.
//
// A device description that has not been written on this connection is written
// even inside the throttle window: initConnection can arrive after the
// connection's first touch, and its details must not wait for a later one.
// Later changes are not written early, so a client that keeps alternating them
// writes once per interval, with the latest description.
func (s *Server) touch(ctx context.Context, id [8]byte, clientAddr netip.Addr, expectedUserID int64, metadata *AuthorizationMetadata, refreshDetails bool, last *touchState) {
	now := s.clock.Now()
	toucher, withMetadata := s.keys.(AuthKeyMetadataToucher)
	withMetadata = withMetadata && refreshDetails
	firstMetadata := withMetadata && metadata != nil && last.metadata == nil
	if now.Sub(last.at) < touchInterval && !firstMetadata {
		return
	}
	last.at = now
	if withMetadata && metadata != nil {
		// Recorded before the write, so a failed write leaves the throttle window
		// in place instead of making every following frame write again.
		attempted := *metadata
		last.metadata = &attempted
	}
	var err error
	if withMetadata {
		err = toucher.TouchWithMetadata(ctx, id, clientAddr, expectedUserID, metadata)
	} else {
		err = s.keys.Touch(ctx, id)
	}
	if err != nil {
		s.logServerFailure(serverFailureKeyPersistence)
	}
}

// runExchange performs key exchange, replaying the already-read first frame, and
// persists the resulting auth key. A ServerExchangeError is reported to the
// client as a protocol error and ends the connection.
func (s *Server) runExchange(ctx context.Context, tconn transport.Conn, first *bin.Buffer, clientAddr netip.Addr) error {
	var attempts int
	err := s.runExchangeWithCloseDiagnostics(ctx, tconn, first, clientAddr, nil, &attempts, store.RateLimitListenerTailnet)
	if errors.Is(err, errKeyExchangeRejected) {
		return nil
	}
	return err
}

func (s *Server) runExchangeWithCloseDiagnostics(
	ctx context.Context,
	tconn transport.Conn,
	first *bin.Buffer,
	clientAddr netip.Addr,
	closeDiagnostics *transportCloseDiagnostics,
	attempts *int,
	listener store.RateLimitListener,
) error {
	return s.runExchangeWithCloseDiagnosticsForPath(ctx, tconn, first, clientAddr, closeDiagnostics, attempts, listener, ListenerPathLimited)
}

func (s *Server) runExchangeWithCloseDiagnosticsForPath(
	ctx context.Context,
	tconn transport.Conn,
	first *bin.Buffer,
	clientAddr netip.Addr,
	closeDiagnostics *transportCloseDiagnostics,
	attempts *int,
	listener store.RateLimitListener,
	path ListenerPath,
) error {
	bc := newBufferedConn(tconn)
	bc.Push(first)
	if layer, err := s.exchangeBudget.chargeForPath(ctx, s.keys, attempts, clientAddr, path, listener, time.Now()); layer != "" {
		if layer == "path" {
			attrs := make([]any, 0, 6)
			attrs = append(attrs, "path", path, "err", err)
			attrs = append(attrs, connectionIDLogAttrs(closeDiagnostics)...)
			s.log.Error("invalid key exchange listener path", attrs...)
			return fmt.Errorf("invalid key exchange listener path: %w", err)
		}
		s.logExchangeBudgetRefusal(layer, listener, err, closeDiagnostics)
		if sendErr := s.sendProtoError(ctx, bc, codec.CodeTransportFlood); sendErr != nil {
			return sendErr
		}
		return errKeyExchangeRateLimited
	}
	diagnostics := newExchangeDiagnostics()
	if closeDiagnostics != nil && closeDiagnostics.exchangeStage == diagnostics.stage && !closeDiagnostics.exchangeStageStartedAt.IsZero() {
		diagnostics.stageStartedAt = closeDiagnostics.exchangeStageStartedAt
	}

	result, err := s.exchange(ctx, exchangeConn{
		Conn: exchangeDiagnosticConn{
			Conn:        bc,
			diagnostics: diagnostics,
			closeState:  closeDiagnostics,
		},
		keys:            s.keys,
		pendingLifetime: s.pendingLoginLifetime,
		onLookupMiss: func(id [8]byte) {
			s.logAuthKeyNotFound(authKeyExchangeLookupMiss, id, clientAddr)
		},
	})
	if err != nil {
		if unexpected, ok := errors.AsType[*exchange.UnexpectedEncryptedError](err); ok {
			return unexpected
		}
		if exErr, ok := errors.AsType[*exchange.ServerExchangeError](err); ok {
			connectionAttrs := connectionIDLogAttrs(closeDiagnostics)
			attrs := make([]any, 0, 4+len(connectionAttrs))
			attrs = append(attrs, "code", exErr.Code, "err", exErr.Err)
			attrs = append(attrs, connectionAttrs...)
			s.log.DebugContext(ctx, "key exchange rejected", attrs...)
			if sendErr := s.sendProtoError(ctx, bc, exErr.Code); sendErr != nil {
				return sendErr
			}
			if _, ok := errors.AsType[*serverExchangeParameterError](exErr.Err); ok {
				return errKeyExchangeRejected
			}
			return nil
		}
		failure := errors.Join(errAuthKeyExchangeFailure, errors.Join(errors.New("key exchange"), err))
		cause := classifyExchangeFailure(err, diagnostics.operation)
		gaveUpAt := time.Now()
		if closeDiagnostics != nil {
			if cause == exchangeCauseTimeout {
				closeDiagnostics.observeExchangeFailure(diagnostics.stage, diagnostics.stageStartedAt, gaveUpAt)
			} else {
				closeDiagnostics.clearExchangeStage()
			}
		}
		return &exchangeFailureError{
			err:            failure,
			stage:          diagnostics.stage,
			cause:          cause,
			stageStartedAt: diagnostics.stageStartedAt,
			gaveUpAt:       gaveUpAt,
		}
	}
	if closeDiagnostics != nil {
		closeDiagnostics.markDHComplete()
	}

	if err := s.persistExchangeKey(ctx, result); err != nil {
		return errors.Join(errAuthKeyPersistenceFailure, errors.Join(errors.New("save auth key"), err))
	}
	return nil
}

func (s *Server) persistExchangeKey(ctx context.Context, result authKeyExchangeResult) error {
	if !result.temporary {
		return s.persistAuthKey(ctx, result.key)
	}
	store, ok := s.keys.(TemporaryAuthKeyStore)
	if !ok {
		return errors.New("temporary auth-key store is unavailable")
	}
	if err := store.SaveTemporary(ctx, result.key, result.expiresIn); err != nil {
		return err
	}
	if s.rpcTracer != nil {
		s.rpcTracer.recordAuthKeyCreated()
	}
	return nil
}

func (s *Server) logExchangeBudgetRefusal(layer string, listener store.RateLimitListener, err error, closeDiagnostics *transportCloseDiagnostics) {
	dropped, ok := s.exchangeBudgetLog.allow(time.Now(), preAuthLogInterval)
	if !ok {
		return
	}
	listenerName := "tailnet"
	if listener == store.RateLimitListenerPublic {
		listenerName = "public"
	}
	attrs := []any{"layer", layer, "listener", listenerName, "suppressed", dropped}
	attrs = append(attrs, connectionIDLogAttrs(closeDiagnostics)...)
	if err != nil {
		attrs = append(attrs, "err", err)
		s.log.Error("key exchange refused at budget", attrs...)
		return
	}
	s.log.Info("key exchange refused at budget", attrs...)
}

func (s *Server) persistAuthKey(ctx context.Context, key crypto.AuthKey) error {
	if err := s.keys.Save(ctx, key); err != nil {
		return err
	}
	if s.rpcTracer != nil {
		s.rpcTracer.recordAuthKeyCreated()
	}
	return nil
}

// read resets b and reads one frame from conn. An active authenticated-idle or
// pending-login deadline is absolute and replaces the normal per-frame timeout.
func (s *Server) read(ctx context.Context, conn transport.Conn, b *bin.Buffer, deadline time.Time) error {
	return s.readWithTimeout(ctx, conn, b, deadline, s.readTimeout, deadline.IsZero())
}

func (s *Server) readWithTimeout(ctx context.Context, conn transport.Conn, b *bin.Buffer, deadline time.Time, readTimeout time.Duration, idleDeadline bool) error {
	b.Reset()
	var cancel context.CancelFunc
	if deadline.IsZero() {
		ctx, cancel = context.WithTimeout(ctx, readTimeout)
	} else {
		ctx, cancel = context.WithDeadline(ctx, deadline)
	}
	defer cancel()
	err := conn.Recv(ctx, b)
	var netErr net.Error
	transportTimedOut := errors.As(err, &netErr) && netErr.Timeout()
	if idleDeadline && err != nil && (errors.Is(ctx.Err(), context.DeadlineExceeded) || transportTimedOut) {
		return fmt.Errorf("%w: %w", errIdleReadTimeout, err)
	}
	return err
}

// readOrDrain lets the connection loop retire on shutdown without interrupting
// a transport read. Some transports, including coder/websocket's net.Conn
// adapter, close the whole connection when an active read deadline expires.
// The blocked read is released when the caller closes the transport after
// admitted RPCs have finished.
func (s *Server) readOrDrain(ctx context.Context, conn transport.Conn, b *bin.Buffer, deadline time.Time) error {
	return s.readOrDrainWithTimeout(ctx, conn, b, deadline, s.readTimeout, deadline.IsZero())
}

func (s *Server) readOrDrainWithTimeout(ctx context.Context, conn transport.Conn, b *bin.Buffer, deadline time.Time, readTimeout time.Duration, idleDeadline bool) error {
	readDone := make(chan error, 1)
	go func() {
		readDone <- s.readWithTimeout(ctx, conn, b, deadline, readTimeout, idleDeadline)
	}()
	select {
	case err := <-readDone:
		if s.shutdown.draining() {
			s.preserveDrainReadDeadline(conn)
			return errServerDraining
		}
		return err
	case <-s.shutdown.drainCtx.Done():
		s.preserveDrainReadDeadline(conn)
		return errServerDraining
	}
}

func (s *Server) preserveDrainReadDeadline(conn transport.Conn) {
	preserver, ok := conn.(interface{ preserveReadDeadlineForDrain() error })
	if !ok {
		return
	}
	if err := preserver.preserveReadDeadlineForDrain(); err != nil && !isDisconnect(err) {
		s.log.Info("clear WebSocket read deadline at shutdown", "err", err)
	}
}

// sendProtoError writes a bare MTProto protocol error (negative int32 code).
func (s *Server) sendProtoError(ctx context.Context, conn transport.Conn, code int32) error {
	var buf bin.Buffer
	buf.PutInt32(-code)

	ctx, cancel := context.WithTimeout(ctx, s.writeTimeout)
	defer cancel()
	if err := conn.Send(ctx, &buf); err != nil {
		return errors.Join(errors.New("send proto error"), err)
	}
	return nil
}
