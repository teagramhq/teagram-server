package mtproto

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type holdReleaseSocket struct {
	t      *testing.T
	key    crypto.AuthKey
	wire   *queuedFrameConn
	served chan error
}

func serveHoldRelease(t *testing.T, store *logoutReadAheadAckStore, handler Handler) *holdReleaseSocket {
	t.Helper()
	return serveStoreHoldRelease(t, store.key, store, handler)
}

func serveStoreHoldRelease(t *testing.T, key crypto.AuthKey, store AuthKeyStore, handler Handler) *holdReleaseSocket {
	t.Helper()
	return startHoldRelease(t, key, New(exchange.PrivateKey{}, 2, store, handler, nil))
}

// serveCheckedHoldRelease keeps the msg_id time check the server runs in
// production.
func serveCheckedHoldRelease(t *testing.T, key crypto.AuthKey, store AuthKeyStore, handler Handler) *holdReleaseSocket {
	t.Helper()
	server := New(exchange.PrivateKey{}, 2, store, handler, nil)
	server.checkMsgIDTime = true
	return startHoldRelease(t, key, server)
}

func startHoldRelease(t *testing.T, key crypto.AuthKey, server *Server) *holdReleaseSocket {
	t.Helper()
	s := &holdReleaseSocket{
		t:      t,
		key:    key,
		wire:   &queuedFrameConn{registrationTestFrameConn: newRegistrationTestFrameConn(), in: make(chan []byte)},
		served: make(chan error, 1),
	}
	go func() {
		diagnostics := newTransportCloseDiagnostics(transportTCP, "hold-release", time.Now())
		s.served <- server.serveConnModeWithDiagnostics(t.Context(), t.Context(), s.wire, netip.Addr{}, nil, nil, true, server.handler, diagnostics)
	}()
	return s
}

func (s *holdReleaseSocket) send(msgID int64, body bin.Encoder) {
	s.t.Helper()
	s.wire.in <- ackTestFrame(s.t, s.key, msgID, body)
	synctest.Wait()
}

func (s *holdReleaseSocket) ackedAtDeadline(msgID int64) bool {
	s.t.Helper()
	time.Sleep(ackDelay)
	synctest.Wait()
	return hasAckMessageID(s.t, s.wire.registrationTestFrameConn, s.key, msgID)
}

func (s *holdReleaseSocket) close() {
	s.t.Helper()
	synctest.Wait()
	close(s.wire.in)
	if err := <-s.served; !isClientCloseError(err) {
		s.t.Errorf("serve = %v, want clean EOF", err)
	}
}

// A resend queued behind the sign-in it repeats is unresolved only until that
// sign-in is answered, even when the answer leaves the binding unchanged.
func TestResendOfFailedSignInStopsHoldingAcksOnceAnswered(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const signInID, slowID, lastID = 1 << 32, 2 << 32, 3 << 32
		signIn, slow := make(chan struct{}), make(chan struct{})
		var signIns atomic.Int32
		s := serveHoldRelease(t, &logoutReadAheadAckStore{key: ackTestKey()}, HandlerFunc(func(c *Conn, req *Request) error {
			switch req.MsgID {
			case signInID:
				signIns.Add(1)
				<-signIn
				return c.SendErr(req, tgerr.New(400, "PHONE_CODE_INVALID"))
			case slowID:
				<-slow
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}))

		s.send(signInID, &tg.AuthSignInRequest{})
		s.send(slowID, &tg.HelpGetConfigRequest{})
		s.send(signInID, &tg.AuthSignInRequest{})
		s.send(lastID, &tg.HelpGetConfigRequest{})
		if s.ackedAtDeadline(lastID) {
			t.Error("acknowledged a request behind an unanswered sign-in")
		}

		close(signIn)
		synctest.Wait()
		if !s.ackedAtDeadline(lastID) {
			t.Error("request behind the answered resend was not acknowledged while the slow request ran")
		}

		close(slow)
		s.close()
		if got := signIns.Load(); got != 1 {
			t.Errorf("signIn ran %d times, want 1", got)
		}
	})
}

// Registering the socket replaces the ACK binding. The replay cache still
// holds the password check's answer, so its resend must not hold ACKs.
func TestResendOfPasswordCheckAfterRegistrationDoesNotHoldAcks(t *testing.T) {
	t.Parallel()
	for name, container := range map[string]bool{"separate frames": false, "container": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testResendOfPasswordCheckAfterRegistration(t, container)
		})
	}
}

func testResendOfPasswordCheckAfterRegistration(t *testing.T, container bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		const passwordID, slowID, containerID, lastID = 1 << 32, 2 << 32, 3 << 32, 4 << 32
		store := &logoutReadAheadAckStore{key: ackTestKey()}
		slow := make(chan struct{})
		var checks atomic.Int32
		s := serveHoldRelease(t, store, HandlerFunc(func(c *Conn, req *Request) error {
			switch req.MsgID {
			case passwordID:
				checks.Add(1)
				store.user.Store(7)
				c.MarkAuthorizationBinding()
			case slowID:
				<-slow
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}))
		password := &tg.AuthCheckPasswordRequest{Password: &tg.InputCheckPasswordSRP{}}

		s.send(passwordID, password)
		if container {
			// The container is the first signed-in frame, so it registers the
			// socket itself.
			s.send(containerID, &proto.MessageContainer{Messages: []proto.Message{
				containerMessage(t, slowID, &tg.HelpGetConfigRequest{}),
				containerMessage(t, passwordID, password),
			}})
		} else {
			s.send(slowID, &tg.HelpGetConfigRequest{})
			s.send(passwordID, password)
		}
		s.send(lastID, &tg.HelpGetConfigRequest{})
		if !s.ackedAtDeadline(lastID) {
			t.Error("request behind the resend was not acknowledged while the slow request ran")
		}

		close(slow)
		s.close()
		if got := checks.Load(); got != 1 {
			t.Errorf("checkPassword ran %d times, want 1", got)
		}
	})
}

// invokeAfterMsg on a failed dependency is refused, so the logOut inside it
// cannot run and must not hold ACKs. An unanswered or successful one still can.
func TestInvokeAfterMsgLogOutHoldFollowsDependencyOutcome(t *testing.T) {
	t.Parallel()
	const dependencyID, slowID, logOutID, lastID = 1 << 32, 2 << 32, 3 << 32, 4 << 32
	for _, test := range []struct {
		name        string
		fails       bool
		queued      bool // the logOut arrives before the dependency is answered
		dependsOn   int64
		wantAck     bool
		wantLogOuts int32
	}{
		{name: "failed before arrival", fails: true, dependsOn: dependencyID, wantAck: true},
		{name: "failed while queued", fails: true, queued: true, dependsOn: dependencyID, wantAck: true},
		{name: "succeeded", dependsOn: dependencyID, wantLogOuts: 1},
		{name: "unresolved", fails: true, dependsOn: slowID, wantLogOuts: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				dependency, slow := make(chan struct{}), make(chan struct{})
				var logOuts atomic.Int32
				s := serveHoldRelease(t, &logoutReadAheadAckStore{key: ackTestKey()}, UnpackInvokeWithAfterMsg(HandlerFunc(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case dependencyID:
						<-dependency
						if test.fails {
							return c.SendErr(req, tgerr.New(400, "PEER_ID_INVALID"))
						}
					case slowID:
						<-slow
					case logOutID:
						logOuts.Add(1)
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}), nil))

				if !test.queued {
					close(dependency)
				}
				s.send(dependencyID, &tg.HelpGetConfigRequest{})
				s.send(slowID, &tg.HelpGetConfigRequest{})
				s.send(logOutID, &tg.InvokeAfterMsgRequest{MsgID: test.dependsOn, Query: &tg.AuthLogOutRequest{}})
				s.send(lastID, &tg.HelpGetConfigRequest{})
				if test.queued {
					close(dependency)
					synctest.Wait()
				}
				if got := s.ackedAtDeadline(lastID); got != test.wantAck {
					t.Errorf("acknowledged behind the logOut = %t, want %t", got, test.wantAck)
				}

				close(slow)
				s.close()
				if got := logOuts.Load(); got != test.wantLogOuts {
					t.Errorf("logOut ran %d times, want %d", got, test.wantLogOuts)
				}
			})
		})
	}
}

// A queued logOut waiting on a concurrent request stops holding ACKs as soon
// as that request fails, though no frame is admitted or received meanwhile.
// That holds while the serve loop still waits for another concurrent request.
func TestConcurrentDependencyFailureReleasesHeldAcks(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name             string
		lastArrivesAfter bool
		otherRunning     bool // a second concurrent request outlives the failure
	}{
		{name: "queued"},
		{name: "arrives after", lastArrivesAfter: true},
		{name: "queued behind another concurrent request", otherRunning: true},
		{name: "arrives after with another concurrent request", lastArrivesAfter: true, otherRunning: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const countersID, otherID, logOutID, lastID = 1 << 32, 2 << 32, 3 << 32, 4 << 32
				counters, other := make(chan struct{}), make(chan struct{})
				var logOuts atomic.Int32
				s := serveHoldRelease(t, &logoutReadAheadAckStore{key: ackTestKey()}, concurrentCounters(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case countersID:
						<-counters
						return c.SendErr(req, tgerr.New(400, "PEER_ID_INVALID"))
					case otherID:
						<-other
					case logOutID:
						logOuts.Add(1)
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}))

				search := &tg.MessagesGetSearchCountersRequest{Peer: &tg.InputPeerEmpty{}}
				s.send(countersID, search)
				if test.otherRunning {
					s.send(otherID, search)
				} else {
					s.send(otherID, &tg.HelpGetConfigRequest{})
				}
				s.send(logOutID, &tg.InvokeAfterMsgRequest{MsgID: countersID, Query: &tg.AuthLogOutRequest{}})
				if !test.lastArrivesAfter {
					s.send(lastID, &tg.HelpGetConfigRequest{})
				}
				close(counters)
				synctest.Wait()
				if test.lastArrivesAfter {
					s.send(lastID, &tg.HelpGetConfigRequest{})
				}
				if !s.ackedAtDeadline(lastID) {
					t.Error("request behind the refused logOut was not acknowledged while the other request ran")
				}
				// With nothing else running the logOut is answered at once.
				if test.otherRunning && !hasAckMessageID(t, s.wire.registrationTestFrameConn, s.key, logOutID) {
					t.Error("the refused logOut was not acknowledged while it waited")
				}
				if got := logOuts.Load(); got != 0 {
					t.Errorf("logOut ran %d times, want 0", got)
				}

				close(other)
				s.close()
				if got := logOuts.Load(); got != 0 {
					t.Errorf("logOut ran %d times, want 0", got)
				}
			})
		})
	}
}

// A container holds later ACKs only while one of its entries can still change
// the authorization. A refused entry no longer can, nor can a sign-in answered
// with signUpRequired; one that succeeded otherwise, asked for the password or
// failed with an unknown outcome still may have.
func TestRefusedContainerEntryReleasesHeldAcks(t *testing.T) {
	t.Parallel()
	signIn := &tg.AuthSignInRequest{}
	invalid := tgerr.New(400, "PHONE_CODE_INVALID")
	for _, test := range []struct {
		name    string
		answer  *tgerr.Error // nil answers the sign-in with a result
		result  bin.Encoder  // nil answers boolTrue
		second  bin.Encoder
		wantAck bool
	}{
		{name: "refused", answer: invalid, second: &tg.HelpGetConfigRequest{}, wantAck: true},
		{name: "rate limited", answer: tgerr.New(420, "FLOOD_WAIT_30"), second: &tg.HelpGetConfigRequest{}, wantAck: true},
		{name: "succeeded", second: &tg.HelpGetConfigRequest{}},
		{name: "sign up required", result: &tg.AuthAuthorizationSignUpRequired{}, second: &tg.HelpGetConfigRequest{}, wantAck: true},
		{name: "password required", answer: tgerr.New(401, "SESSION_PASSWORD_NEEDED"), second: &tg.HelpGetConfigRequest{}},
		{name: "internal error", answer: tgerr.New(500, "INTERNAL"), second: &tg.HelpGetConfigRequest{}},
		{name: "refused before another change", answer: invalid, second: &tg.AuthLogOutRequest{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const signInID, secondID, containerID, lastID = 1 << 32, 2 << 32, 3 << 32, 4 << 32
				second := make(chan struct{})
				s := serveHoldRelease(t, &logoutReadAheadAckStore{key: ackTestKey()}, HandlerFunc(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case signInID:
						if test.answer != nil {
							return c.SendErr(req, test.answer)
						}
						if test.result != nil {
							return c.SendResult(req, test.result)
						}
					case secondID:
						<-second
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}))

				s.send(containerID, &proto.MessageContainer{Messages: []proto.Message{
					containerMessage(t, signInID, signIn),
					containerMessage(t, secondID, test.second),
				}})
				s.send(lastID, &tg.HelpGetConfigRequest{})
				if got := s.ackedAtDeadline(lastID); got != test.wantAck {
					t.Errorf("acknowledged behind the container = %t, want %t", got, test.wantAck)
				}

				close(second)
				s.close()
			})
		})
	}
}

// An entry can grow too old to execute while it waits for the one ahead of it.
// It is refused with a bad_msg_notification, which releases the hold as well.
func TestExpiredContainerEntryReleasesHeldAcks(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// A second short of too old when the container arrives.
		now := time.Now().Add(-msgIDMaxPast + time.Second).Unix()
		firstID, signInID, secondID := now<<32, now<<32+4, (time.Now().Unix()<<32)+8
		containerID, lastID := secondID+4, secondID+8
		first, second := make(chan struct{}), make(chan struct{})
		var signIns atomic.Int32
		store := &logoutReadAheadAckStore{key: ackTestKey()}
		s := serveCheckedHoldRelease(t, store.key, store, HandlerFunc(func(c *Conn, req *Request) error {
			switch req.MsgID {
			case firstID:
				<-first
			case signInID:
				signIns.Add(1)
			case secondID:
				<-second
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}))

		s.send(containerID, &proto.MessageContainer{Messages: []proto.Message{
			containerMessage(t, firstID, &tg.HelpGetConfigRequest{}),
			containerMessage(t, signInID, &tg.AuthSignInRequest{}),
			containerMessage(t, secondID, &tg.HelpGetConfigRequest{}),
		}})
		s.send(lastID, &tg.HelpGetConfigRequest{})
		time.Sleep(2 * time.Second)
		close(first)
		synctest.Wait()
		if !s.ackedAtDeadline(lastID) {
			t.Error("request behind the expired sign-in was not acknowledged while the slow request ran")
		}

		close(second)
		s.close()
		if got := signIns.Load(); got != 0 {
			t.Errorf("signIn ran %d times, want 0", got)
		}
	})
}

// An authorization change that grows too old to execute holds nothing from
// then on: the next arrival is acknowledged though nothing has been refused yet.
// One already running keeps its hold.
func TestExpiredAuthorizationChangeReleasesHeldAcks(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		// frames are sent in order; the request running through the expiry is
		// the one blockedID names.
		frames    func(t *testing.T, slowID, logOutID int64) []sentFrame
		blockLog  bool // block the logOut itself instead of the slow request
		wantAck   bool
		wantCalls int32
	}{
		{
			name: "queued frame",
			frames: func(_ *testing.T, slowID, logOutID int64) []sentFrame {
				return []sentFrame{{slowID, &tg.HelpGetConfigRequest{}}, {logOutID, &tg.AuthLogOutRequest{}}}
			},
			wantAck: true,
		},
		{
			name: "later container entry",
			frames: func(t *testing.T, slowID, logOutID int64) []sentFrame {
				t.Helper()
				return []sentFrame{{slowID + 4, &proto.MessageContainer{Messages: []proto.Message{
					containerMessage(t, slowID, &tg.HelpGetConfigRequest{}),
					containerMessage(t, logOutID, &tg.AuthLogOutRequest{}),
				}}}}
			},
			wantAck: true,
		},
		{
			name: "running change",
			frames: func(_ *testing.T, _, logOutID int64) []sentFrame {
				return []sentFrame{{logOutID, &tg.AuthLogOutRequest{}}}
			},
			blockLog:  true,
			wantCalls: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				// The logOut has a second left when it arrives.
				slowID := time.Now().Unix() << 32
				logOutID := time.Now().Add(-msgIDMaxPast+time.Second).Unix()<<32 + 4
				lastID := slowID + 2<<32 + 8
				block := make(chan struct{})
				var logOuts atomic.Int32
				store := &logoutReadAheadAckStore{key: ackTestKey()}
				s := serveCheckedHoldRelease(t, store.key, store, HandlerFunc(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case logOutID:
						logOuts.Add(1)
						if test.blockLog {
							<-block
						}
					case slowID:
						<-block
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}))

				for _, frame := range test.frames(t, slowID, logOutID) {
					s.send(frame.msgID, frame.body)
				}
				time.Sleep(2 * time.Second)
				s.send(lastID, &tg.HelpGetConfigRequest{})
				if got := s.ackedAtDeadline(lastID); got != test.wantAck {
					t.Errorf("acknowledged after the logOut expired = %t, want %t", got, test.wantAck)
				}

				close(block)
				s.close()
				if got := logOuts.Load(); got != test.wantCalls {
					t.Errorf("logOut ran %d times, want %d", got, test.wantCalls)
				}
			})
		})
	}
}

// Dispatch can take up a change between the reader loading the pending msg_id
// and sampling the clock. A running change keeps its hold however old it is.
func TestChangeStartedDuringExpiryCheckKeepsHold(t *testing.T) {
	t.Parallel()
	const session = 42
	key := ackTestKey()
	c := NewTestConn(newRegistrationTestFrameConn(), key)
	c.setSession(session)
	now := time.Unix(1<<30, 0)
	var whileSampling func()
	oldest := func() time.Time {
		if run := whileSampling; run != nil {
			whileSampling = nil
			run()
		}
		return now.Add(-msgIDMaxPast)
	}
	msgID := now.Add(-msgIDMaxPast+time.Second).Unix() << 32
	req := &Request{SessionID: session, MsgID: msgID, Buf: encodedBody(t, &tg.AuthLogOutRequest{})}
	hold := c.holdFrameAcks(req, true, oldest)

	whileSampling = func() {
		c.startHeldChange(req)
		now = now.Add(2 * time.Second)
	}
	if hold.active() == nil {
		t.Fatal("released the hold of a logOut that started while the expiry was checked")
	}
}

// Refusing a running change can leave only changes that lapse by age, so the
// reader must be woken to schedule that.
func TestRefusingOneOfSeveralChangesWakesReader(t *testing.T) {
	t.Parallel()
	const session, signInID, logOutID = 42, 1 << 32, 2 << 32
	c := NewTestConn(newRegistrationTestFrameConn(), ackTestKey())
	c.setSession(session)
	body := encodedBody(t, &proto.MessageContainer{Messages: []proto.Message{
		containerMessage(t, signInID, &tg.AuthSignInRequest{}),
		containerMessage(t, logOutID, &tg.AuthLogOutRequest{}),
	}})
	c.holdFrameAcks(&Request{SessionID: session, MsgID: 3 << 32, Buf: body}, true, func() time.Time { return time.Time{} })
	signIn := &Request{SessionID: session, MsgID: signInID}
	c.startHeldChange(signIn)
	c.releaseUnanswered(signIn)

	select {
	case <-c.answerSignal:
	default:
		t.Fatal("reader was not woken for the remaining change")
	}
}

// With nothing else arriving, the expiry of a change is what ends its hold.
func TestExpiryAloneReleasesHeldAcks(t *testing.T) {
	t.Parallel()
	const left = 3 * time.Second
	for _, test := range []struct {
		name string
		// frames are sent in order; the slow request blocks and the last frame
		// is the one whose acknowledgement is checked.
		frames func(t *testing.T, slowID, logOutID, lastID int64) []sentFrame
	}{
		{
			name: "queued frames",
			frames: func(_ *testing.T, slowID, logOutID, lastID int64) []sentFrame {
				return []sentFrame{
					{slowID, &tg.HelpGetConfigRequest{}},
					{logOutID, &tg.AuthLogOutRequest{}},
					{lastID, &tg.HelpGetConfigRequest{}},
				}
			},
		},
		{
			name: "queued container",
			frames: func(t *testing.T, slowID, logOutID, lastID int64) []sentFrame {
				t.Helper()
				return []sentFrame{
					{slowID, &tg.HelpGetConfigRequest{}},
					{slowID + 4, &proto.MessageContainer{Messages: []proto.Message{
						containerMessage(t, logOutID, &tg.AuthLogOutRequest{}),
					}}},
					{lastID, &tg.HelpGetConfigRequest{}},
				}
			},
		},
		{
			name: "container entries",
			frames: func(t *testing.T, slowID, logOutID, lastID int64) []sentFrame {
				t.Helper()
				return []sentFrame{
					{slowID + 4, &proto.MessageContainer{Messages: []proto.Message{
						containerMessage(t, slowID, &tg.HelpGetConfigRequest{}),
						containerMessage(t, logOutID, &tg.AuthLogOutRequest{}),
					}}},
					{lastID, &tg.HelpGetConfigRequest{}},
				}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				slowID := time.Now().Unix() << 32
				logOutID := time.Now().Add(-msgIDMaxPast+left).Unix()<<32 + 4
				lastID := slowID + 8
				slow := make(chan struct{})
				store := &logoutReadAheadAckStore{key: ackTestKey()}
				var logOuts atomic.Int32
				s := serveCheckedHoldRelease(t, store.key, store, HandlerFunc(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case slowID:
						<-slow
					case logOutID:
						logOuts.Add(1)
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}))

				for _, frame := range test.frames(t, slowID, logOutID, lastID) {
					s.send(frame.msgID, frame.body)
				}
				time.Sleep(left - time.Millisecond)
				synctest.Wait()
				if hasAckMessageID(t, s.wire.registrationTestFrameConn, s.key, lastID) {
					t.Error("acknowledged behind a logOut that could still run")
				}
				time.Sleep(ackDelay + 2*time.Millisecond)
				synctest.Wait()
				if !hasAckMessageID(t, s.wire.registrationTestFrameConn, s.key, lastID) {
					t.Error("not acknowledged within ackDelay of the logOut expiring")
				}

				close(slow)
				s.close()
				if got := logOuts.Load(); got != 0 {
					t.Errorf("logOut ran %d times, want 0", got)
				}
			})
		})
	}
}

// Repeating the password check for the user already on the key binds nothing
// new, so it stops holding ACKs once answered. Any other success keeps them.
func TestSameUserPasswordCheckReleasesHeldAcks(t *testing.T) {
	t.Parallel()
	const user = 7
	for name, test := range map[string]struct {
		signedIn int64
		wantAck  bool
	}{
		"same user":    {signedIn: user, wantAck: true},
		"another user": {signedIn: user + 1},
		"unrecorded":   {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const passwordID, slowID, containerID, lastID = 1 << 32, 2 << 32, 3 << 32, 4 << 32
				slow := make(chan struct{})
				store := &logoutReadAheadAckStore{key: ackTestKey()}
				store.user.Store(user)
				s := serveHoldRelease(t, store, HandlerFunc(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case passwordID:
						req.RecordSignedInUser(test.signedIn)
					case slowID:
						<-slow
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}))

				s.send(containerID, &proto.MessageContainer{Messages: []proto.Message{
					containerMessage(t, passwordID, &tg.AuthCheckPasswordRequest{Password: &tg.InputCheckPasswordSRP{}}),
					containerMessage(t, slowID, &tg.HelpGetConfigRequest{}),
				}})
				s.send(lastID, &tg.HelpGetConfigRequest{})
				if got := s.ackedAtDeadline(lastID); got != test.wantAck {
					t.Errorf("acknowledged behind the password check = %t, want %t", got, test.wantAck)
				}

				close(slow)
				s.close()
			})
		})
	}
}

func encodedBody(t *testing.T, body bin.Encoder) *bin.Buffer {
	t.Helper()
	var b bin.Buffer
	if err := body.Encode(&b); err != nil {
		t.Fatalf("encode body: %v", err)
	}
	return &b
}

type sentFrame struct {
	msgID int64
	body  bin.Encoder
}

// A concurrent answer must not end the hold of an authorization change that
// the serve loop has taken but not finished, whether it is still being admitted
// or already in its handler.
func TestConcurrentAnswerKeepsHoldOfRunningAuthorizationChange(t *testing.T) {
	t.Parallel()
	for name, inLookup := range map[string]bool{"in the handler": false, "in the key lookup": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const countersID, logOutID, lastID = 1 << 32, 2 << 32, 3 << 32
				counters, logOut := make(chan struct{}), make(chan struct{})
				store := &gatedKeyStore{logoutReadAheadAckStore: &logoutReadAheadAckStore{key: ackTestKey()}}
				s := serveStoreHoldRelease(t, store.key, store, concurrentCounters(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case countersID:
						<-counters
					case logOutID:
						<-logOut
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}))

				s.send(countersID, &tg.MessagesGetSearchCountersRequest{Peer: &tg.InputPeerEmpty{}})
				lookup := make(chan struct{})
				if inLookup {
					// The reader reads the key for the logOut first; the serve
					// loop's read is the one to stall.
					store.pass.Store(1)
					store.gate.Store(&lookup)
				}
				s.send(logOutID, &tg.AuthLogOutRequest{})
				s.send(lastID, &tg.HelpGetConfigRequest{})
				close(counters)
				synctest.Wait()
				if s.ackedAtDeadline(lastID) {
					t.Error("acknowledged a request behind an unanswered logOut")
				}

				store.gate.Store(nil)
				close(lookup)
				close(logOut)
				s.close()
			})
		})
	}
}

// The serve loop takes a logOut that can still run and stalls on its key
// lookup. The logOut's expiry still ends the wait of the frames behind it.
func TestExpiryReleasesHeldAcksDuringDispatchLookup(t *testing.T) {
	t.Parallel()
	const left = 3 * time.Second
	for name, arrivesAfter := range map[string]bool{"queued before the expiry": false, "arriving after the expiry": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				firstID := time.Now().Unix() << 32
				logOutID := time.Now().Add(-msgIDMaxPast+left).Unix()<<32 + 4
				lastID := firstID + 8
				var logOuts atomic.Int32
				store := &gatedKeyStore{logoutReadAheadAckStore: &logoutReadAheadAckStore{key: ackTestKey()}}
				s := serveCheckedHoldRelease(t, store.key, store, HandlerFunc(func(c *Conn, req *Request) error {
					if req.MsgID == logOutID {
						logOuts.Add(1)
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}))

				// The first request starts the read-ahead.
				s.send(firstID, &tg.HelpGetConfigRequest{})
				lookup := make(chan struct{})
				// The reader reads the key for the logOut first; the serve loop's
				// read is the one to stall.
				store.pass.Store(1)
				store.gate.Store(&lookup)
				s.send(logOutID, &tg.AuthLogOutRequest{})
				if arrivesAfter {
					time.Sleep(left + time.Millisecond)
					synctest.Wait()
					s.send(lastID, &tg.HelpGetConfigRequest{})
				} else {
					s.send(lastID, &tg.HelpGetConfigRequest{})
					time.Sleep(left - time.Millisecond)
					synctest.Wait()
					if hasAckMessageID(t, s.wire.registrationTestFrameConn, s.key, lastID) {
						t.Error("acknowledged behind a logOut that could still run")
					}
					time.Sleep(2 * time.Millisecond)
				}
				if !s.ackedAtDeadline(lastID) {
					t.Error("not acknowledged within ackDelay while the expired logOut's lookup is stalled")
				}

				store.gate.Store(nil)
				close(lookup)
				s.close()
				if got := logOuts.Load(); got != 0 {
					t.Errorf("logOut ran %d times, want 0", got)
				}
			})
		})
	}
}

// A logOut that found no user on its key changed no authorization, so it stops
// holding ACKs once answered, while the rest of its container still runs.
func TestLogOutRemovingNoUserReleasesHeldAcks(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		noUser bool
		// second is the entry that stays blocked behind the logOut.
		second  bin.Encoder
		wantAck bool
	}{
		"no user":                      {noUser: true, second: &tg.HelpGetConfigRequest{}, wantAck: true},
		"removed a user":               {second: &tg.HelpGetConfigRequest{}},
		"another change still pending": {noUser: true, second: &tg.AuthSignInRequest{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const logOutID, secondID, containerID, lastID = 1 << 32, 2 << 32, 3 << 32, 4 << 32
				blocked := make(chan struct{})
				store := &logoutReadAheadAckStore{key: ackTestKey()}
				s := serveHoldRelease(t, store, HandlerFunc(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case logOutID:
						if test.noUser {
							req.RecordNoUserRemoved()
						}
					case secondID:
						<-blocked
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}))

				s.send(containerID, &proto.MessageContainer{Messages: []proto.Message{
					containerMessage(t, logOutID, &tg.AuthLogOutRequest{}),
					containerMessage(t, secondID, test.second),
				}})
				s.send(lastID, &tg.HelpGetConfigRequest{})
				if got := s.ackedAtDeadline(lastID); got != test.wantAck {
					t.Errorf("acknowledged behind the logOut = %t, want %t", got, test.wantAck)
				}

				close(blocked)
				s.close()
			})
		})
	}
}

// A body that does not decode cannot be listed, so a frame behind it gets no
// early ACK while it is still waiting for dispatch to refuse it.
func TestUndecodableFrameHoldsReadAheadAck(t *testing.T) {
	t.Parallel()
	logOut := encodedBody(t, &tg.AuthLogOutRequest{}).Buf
	packed := encodedBody(t, proto.GZIP{Data: logOut}).Buf
	contained := encodedBody(t, &proto.MessageContainer{Messages: []proto.Message{
		containerMessage(t, 2<<32-4, &tg.AuthLogOutRequest{}),
	}}).Buf
	wrapped := encodedBody(t, &tg.InvokeWithLayerRequest{Layer: 230, Query: &tg.AuthLogOutRequest{}}).Buf
	for name, body := range map[string][]byte{
		"truncated gzip":      packed[:len(packed)-12],
		"truncated container": contained[:len(contained)-4],
		"truncated wrapper":   wrapped[:8],
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const slowID, malformedID, lastID = 1 << 32, 2 << 32, 3 << 32
				slow := make(chan struct{})
				store := &logoutReadAheadAckStore{key: ackTestKey()}
				store.user.Store(7)
				s := serveHoldRelease(t, store, UnpackInvokeWithAfterMsg(HandlerFunc(func(c *Conn, req *Request) error {
					if req.MsgID == slowID {
						<-slow
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}), nil))

				s.send(slowID, &tg.HelpGetConfigRequest{})
				s.send(malformedID, rawBody(body))
				s.send(lastID, &tg.HelpGetConfigRequest{})
				if s.ackedAtDeadline(lastID) {
					t.Error("acknowledged a request behind an undecodable one")
				}

				close(slow)
				synctest.Wait()
				close(s.wire.in)
				if err := <-s.served; err == nil || isClientCloseError(err) {
					t.Errorf("serve = %v, want dispatch to refuse the undecodable body", err)
				}
			})
		})
	}
}

// rawBody is a message body sent as is, well formed or not.
type rawBody []byte

func (r rawBody) Encode(b *bin.Buffer) error {
	b.Put(r)
	return nil
}

// gatedKeyStore stalls one key read while gate is set, the one after pass
// others. Later reads go through, so an ACK flush can still check the key.
type gatedKeyStore struct {
	*logoutReadAheadAckStore

	gate atomic.Pointer[chan struct{}]
	pass atomic.Int32
}

func (s *gatedKeyStore) Get(ctx context.Context, id [8]byte, lifetime time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	if gate := s.gate.Load(); gate != nil && s.pass.Add(-1) == -1 {
		<-*gate
	}
	return s.logoutReadAheadAckStore.Get(ctx, id, lifetime)
}

func concurrentCounters(handle func(*Conn, *Request) error) Handler {
	return ConcurrentRPCs(UnpackInvokeWithAfterMsg(HandlerFunc(handle), nil), tg.MessagesGetSearchCountersRequestTypeID)
}

// A refused change stops holding the entries behind it at once, even while the
// next entry runs. Those behind a change that is still unresolved, or that may
// have taken effect, keep waiting. A nested container keeps its entries' place
// in that order.
func TestContainerEntriesAreAcknowledgedOnceAChangeAheadIsRefused(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		answer  *tgerr.Error // nil answers the sign-in with a result
		wantAck bool
	}{
		{name: "refused", answer: tgerr.New(400, "PHONE_CODE_INVALID"), wantAck: true},
		{name: "succeeded"},
		{name: "password required", answer: tgerr.New(401, "SESSION_PASSWORD_NEEDED")},
	} {
		for _, nesting := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("%s/nesting=%d", test.name, nesting), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					const signInID, slowID, thirdID, nextID, logOutID, lastID = 1 << 32, 2 << 32, 3 << 32, 4 << 32, 5 << 32, 6 << 32
					const containerID, nestedID = 7 << 32, 9 << 32
					slow := make(chan struct{})
					s := serveHoldRelease(t, &logoutReadAheadAckStore{key: ackTestKey()}, HandlerFunc(func(c *Conn, req *Request) error {
						switch req.MsgID {
						case signInID:
							if test.answer != nil {
								return c.SendErr(req, test.answer)
							}
						case slowID:
							<-slow
						}
						return c.SendResult(req, &tg.BoolTrue{})
					}))

					config := &tg.HelpGetConfigRequest{}
					first := []proto.Message{
						containerMessage(t, signInID, &tg.AuthSignInRequest{}),
						containerMessage(t, slowID, config),
						containerMessage(t, thirdID, config),
					}
					for depth := range nesting {
						first = []proto.Message{containerMessage(t, nestedID+int64(depth)<<32, &proto.MessageContainer{Messages: first})}
					}
					s.send(containerID, &proto.MessageContainer{Messages: slices.Concat(first, []proto.Message{
						containerMessage(t, nextID, config),
						containerMessage(t, logOutID, &tg.AuthLogOutRequest{}),
						containerMessage(t, lastID, config),
					})})
					time.Sleep(ackDelay)
					synctest.Wait()
					for _, id := range []int64{thirdID, nextID} {
						if got := hasAckMessageID(t, s.wire.registrationTestFrameConn, s.key, id); got != test.wantAck {
							t.Errorf("entry %d acknowledged = %t, want %t", id>>32, got, test.wantAck)
						}
					}
					for _, id := range []int64{logOutID, lastID} {
						if hasAckMessageID(t, s.wire.registrationTestFrameConn, s.key, id) {
							t.Errorf("entry %d at or behind the unresolved logOut was acknowledged", id>>32)
						}
					}

					close(slow)
					s.close()
				})
			})
		}
	}
}

// The refusal can come from off the serve loop, while the loop waits at a
// barrier for another concurrent request.
func TestContainerEntriesAreAcknowledgedOnceADependencyFails(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const countersID, otherID, logOutID, lastID, containerID = 1 << 32, 2 << 32, 3 << 32, 4 << 32, 5 << 32
		counters, other := make(chan struct{}), make(chan struct{})
		s := serveHoldRelease(t, &logoutReadAheadAckStore{key: ackTestKey()}, concurrentCounters(func(c *Conn, req *Request) error {
			switch req.MsgID {
			case countersID:
				<-counters
				return c.SendErr(req, tgerr.New(400, "PEER_ID_INVALID"))
			case otherID:
				<-other
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}))

		search := &tg.MessagesGetSearchCountersRequest{Peer: &tg.InputPeerEmpty{}}
		s.send(containerID, &proto.MessageContainer{Messages: []proto.Message{
			containerMessage(t, countersID, search),
			containerMessage(t, otherID, search),
			containerMessage(t, logOutID, &tg.InvokeAfterMsgRequest{MsgID: countersID, Query: &tg.AuthLogOutRequest{}}),
			containerMessage(t, lastID, &tg.HelpGetConfigRequest{}),
		}})
		close(counters)
		synctest.Wait()
		if !s.ackedAtDeadline(lastID) {
			t.Error("entry behind the refused logOut was not acknowledged while the loop waited")
		}
		if !hasAckMessageID(t, s.wire.registrationTestFrameConn, s.key, logOutID) {
			t.Error("the refused logOut was not acknowledged while it waited")
		}

		close(other)
		s.close()
	})
}

// An unbound key can only bind, so its frame holds for the bind alone. Once the
// connection has adopted the bound identity, the entries left are judged again.
func TestContainerChangeAfterAdoptedBindIsNotAcknowledgedBeforeItsTurn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const bindID, countersID, logOutID, containerID = 1 << 32, 2 << 32, 3 << 32, 4 << 32
		perm, temp := tempBindTestKeys()
		store := &tempBindStore{perm: perm, temp: temp, boundUser: 9}
		counters := make(chan struct{})
		var logOuts atomic.Int32
		handler := ConcurrentRPCBarriers(concurrentCounters(func(c *Conn, req *Request) error {
			switch req.MsgID {
			case bindID:
				store.commitBindOn(c)
			case countersID:
				<-counters
			case logOutID:
				logOuts.Add(1)
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}), tg.AuthLogOutRequestTypeID)
		s := serveStoreHoldRelease(t, temp, store, handler)

		s.send(containerID, &proto.MessageContainer{Messages: []proto.Message{
			containerMessage(t, bindID, &tg.AuthBindTempAuthKeyRequest{}),
			containerMessage(t, countersID, &tg.MessagesGetSearchCountersRequest{Peer: &tg.InputPeerEmpty{}}),
			containerMessage(t, logOutID, &tg.AuthLogOutRequest{}),
		}})
		if s.ackedAtDeadline(logOutID) {
			t.Error("logOut was acknowledged while it waited for the search")
		}
		if got := logOuts.Load(); got != 0 {
			t.Errorf("logOut ran %d times before the search finished", got)
		}

		close(counters)
		s.close()
		if got := logOuts.Load(); got != 1 {
			t.Errorf("logOut ran %d times, want 1", got)
		}
	})
}

// A change in a container that grows too old to execute stops holding the
// entries behind it, though the entry ahead of it is still running. A later
// change that can still run keeps holding.
func TestExpiredContainerChangeReleasesEntriesBehindIt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().Unix() << 32
		// The first logOut has a second left when it arrives.
		oldLogOutID := time.Now().Add(-msgIDMaxPast+time.Second).Unix()<<32 + 4
		slowID, freshID, logOutID, lastID, containerID := now, now+8, now+12, now+16, now+20
		slow := make(chan struct{})
		store := &logoutReadAheadAckStore{key: ackTestKey()}
		s := serveCheckedHoldRelease(t, store.key, store, HandlerFunc(func(c *Conn, req *Request) error {
			if req.MsgID == slowID {
				<-slow
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}))

		s.send(containerID, &proto.MessageContainer{Messages: []proto.Message{
			containerMessage(t, slowID, &tg.HelpGetConfigRequest{}),
			containerMessage(t, oldLogOutID, &tg.AuthLogOutRequest{}),
			containerMessage(t, freshID, &tg.HelpGetConfigRequest{}),
			containerMessage(t, logOutID, &tg.AuthLogOutRequest{}),
			containerMessage(t, lastID, &tg.HelpGetConfigRequest{}),
		}})
		if s.ackedAtDeadline(freshID) {
			t.Error("acknowledged behind a logOut that could still run")
		}
		time.Sleep(time.Second)
		if !s.ackedAtDeadline(freshID) {
			t.Error("entry behind the expired logOut was not acknowledged while the first one ran")
		}
		for _, id := range []int64{logOutID, lastID} {
			if hasAckMessageID(t, s.wire.registrationTestFrameConn, s.key, id) {
				t.Errorf("acknowledged %d, at or behind the logOut that can still run", id-now)
			}
		}

		close(slow)
		s.close()
	})
}

// A change held behind a concurrent request that grows too old to execute is
// acknowledged, with what follows it, though the request is still running.
func TestExpiredChangeAtABarrierIsAcknowledged(t *testing.T) {
	t.Parallel()
	for name, container := range map[string]bool{"separate frames": false, "container": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				now := time.Now().Unix() << 32
				// The logOut has two seconds left when it arrives.
				logOutID := time.Now().Add(-msgIDMaxPast+2*time.Second).Unix()<<32 + 4
				searchID, freshID, containerID := now, now+8, now+12
				search := make(chan struct{})
				var logOuts atomic.Int32
				store := &logoutReadAheadAckStore{key: ackTestKey()}
				s := serveCheckedHoldRelease(t, store.key, store, ConcurrentRPCBarriers(concurrentCounters(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case searchID:
						<-search
					case logOutID:
						logOuts.Add(1)
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}), tg.AuthLogOutRequestTypeID))

				frames := []sentFrame{
					{searchID, &tg.MessagesGetSearchCountersRequest{Peer: &tg.InputPeerEmpty{}}},
					{logOutID, &tg.AuthLogOutRequest{}},
					{freshID, &tg.HelpGetConfigRequest{}},
				}
				if container {
					messages := make([]proto.Message, len(frames))
					for i, frame := range frames {
						messages[i] = containerMessage(t, frame.msgID, frame.body)
					}
					frames = []sentFrame{{containerID, &proto.MessageContainer{Messages: messages}}}
				}
				for _, frame := range frames {
					s.send(frame.msgID, frame.body)
				}

				if s.ackedAtDeadline(logOutID) {
					t.Error("acknowledged a logOut that could still run")
				}
				time.Sleep(2 * time.Second)
				if !s.ackedAtDeadline(logOutID) {
					t.Error("the expired logOut was not acknowledged while the search ran")
				}
				if !hasAckMessageID(t, s.wire.registrationTestFrameConn, s.key, freshID) {
					t.Error("the request behind the expired logOut was not acknowledged while the search ran")
				}

				close(search)
				s.close()
				if got := logOuts.Load(); got != 0 {
					t.Errorf("logOut ran %d times, want 0", got)
				}
			})
		})
	}
}

// A dependency can fail while dispatch still looks up the key for the frame
// that waits on it. What that frame held for is then judged again.
func TestDependencyFailingDuringDispatchLookupReleasesHeldAcks(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct{ fails, container bool }{
		"fails":                 {fails: true},
		"succeeds":              {},
		"fails in container":    {fails: true, container: true},
		"succeeds in container": {container: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const countersID, slowID, logOutID, lastID = 1 << 32, 2 << 32, 3 << 32, 4 << 32
				const configID, containerID = logOutID + 4, logOutID + 8
				key := ackTestKey()
				store := &blockedDispatchStore{
					logoutReadAheadAckStore: &logoutReadAheadAckStore{key: key},
					started:                 make(chan struct{}),
					release:                 make(chan struct{}),
				}
				counters, slow := make(chan struct{}), make(chan struct{})
				s := serveStoreHoldRelease(t, key, store, concurrentCounters(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case countersID:
						<-counters
						if test.fails {
							return c.SendErr(req, tgerr.New(400, "PEER_ID_INVALID"))
						}
					case slowID:
						<-slow
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}))

				s.send(countersID, &tg.MessagesGetSearchCountersRequest{Peer: &tg.InputPeerEmpty{}})
				s.send(slowID, &tg.HelpGetConfigRequest{})
				logOut := &tg.InvokeAfterMsgRequest{MsgID: countersID, Query: &tg.AuthLogOutRequest{}}
				// What the waiting frame carries, each owed a receipt of its own.
				waiting := []int64{logOutID}
				if test.container {
					waiting = append(waiting, configID)
					s.send(containerID, &proto.MessageContainer{Messages: []proto.Message{
						containerMessage(t, logOutID, logOut),
						containerMessage(t, configID, &tg.HelpGetConfigRequest{}),
					}})
				} else {
					s.send(logOutID, logOut)
				}
				// The logOut has been read ahead, so the next lookup is dispatch's.
				store.blockNext.Store(true)
				close(slow)
				synctest.Wait()
				select {
				case <-store.started:
				default:
					t.Fatal("the dispatch lookup for the logOut did not start")
				}
				s.send(lastID, &tg.HelpGetConfigRequest{})
				if s.ackedAtDeadline(lastID) {
					t.Error("acknowledged behind a logOut that could still run")
				}

				close(counters)
				synctest.Wait()
				if got := s.ackedAtDeadline(lastID); got != test.fails {
					t.Errorf("acknowledged once the dependency finished = %t, want %t", got, test.fails)
				}
				for _, id := range waiting {
					if got := hasAckMessageID(t, s.wire.registrationTestFrameConn, s.key, id); got != test.fails {
						t.Errorf("waiting request %#x acknowledged = %t, want %t", id, got, test.fails)
					}
				}

				close(store.release)
				s.close()
			})
		})
	}
}

// Dispatch works through a container under writeMu, which replies and pushes
// wait for, so what one entry costs there must not grow with the container.
func TestLargeHeldContainerIsNotRescannedPerEntry(t *testing.T) {
	t.Parallel()
	const session, entries, containerID, nestedID = 42, 50_000, 1 << 50, 1 << 51
	for name, nested := range map[string]bool{"auth requests": false, "ahead of a nested change": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := NewTestConn(newRegistrationTestFrameConn(), ackTestKey())
			c.setSession(session)
			c.stopAcks()
			var request bin.Encoder = &tg.AuthSignInRequest{}
			if nested {
				request = &tg.HelpGetConfigRequest{}
			}
			body := containerMessage(t, 0, request)
			messages := make([]proto.Message, entries)
			for i := range messages {
				messages[i] = body
				messages[i].ID = int64(i+1) << 32
			}
			dispatched := messages
			if nested {
				inner := make([]proto.Message, 0, entries+1)
				inner = append(inner, containerMessage(t, int64(entries+1)<<32, &tg.AuthLogOutRequest{}))
				for i := range entries {
					m := body
					m.ID = int64(entries+2+i) << 32
					inner = append(inner, m)
				}
				last := containerMessage(t, nestedID, &proto.MessageContainer{Messages: inner})
				messages = slices.Concat(messages, []proto.Message{last})
			}
			req := &Request{SessionID: session, MsgID: containerID, Buf: encodedBody(t, &proto.MessageContainer{Messages: messages})}
			c.holdFrameAcks(req, true, func() time.Time { return time.Time{} })

			start := time.Now()
			c.queueContainerAcks(nil, containerID, messages)
			for _, m := range dispatched {
				entry := &Request{SessionID: session, MsgID: m.ID}
				c.takeContainerEntry(m.ID)
				c.startHeldChange(entry)
				c.releaseUnanswered(entry)
				if elapsed := time.Since(start); elapsed > 20*time.Second {
					t.Fatalf("still at entry %d of %d after %s", m.ID>>32, entries, elapsed)
				}
			}
		})
	}
}

// A concurrent request finishing does not acknowledge what is behind a change
// dispatch is still holding for another one.
func TestFinishedRequestDoesNotAcknowledgePastAChangeAtABarrier(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const firstID, secondID, logOutID, lastID, containerID = 1 << 32, 2 << 32, 3 << 32, 4 << 32, 5 << 32
		first, second := make(chan struct{}), make(chan struct{})
		s := serveHoldRelease(t, &logoutReadAheadAckStore{key: ackTestKey()}, ConcurrentRPCBarriers(concurrentCounters(func(c *Conn, req *Request) error {
			switch req.MsgID {
			case firstID:
				<-first
			case secondID:
				<-second
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}), tg.AuthLogOutRequestTypeID))

		search := &tg.MessagesGetSearchCountersRequest{Peer: &tg.InputPeerEmpty{}}
		s.send(containerID, &proto.MessageContainer{Messages: []proto.Message{
			containerMessage(t, firstID, search),
			containerMessage(t, secondID, search),
			containerMessage(t, logOutID, &tg.AuthLogOutRequest{}),
			containerMessage(t, lastID, &tg.HelpGetConfigRequest{}),
		}})
		close(first)
		synctest.Wait()
		if s.ackedAtDeadline(lastID) {
			t.Error("acknowledged a request behind the logOut while the logOut waited")
		}

		close(second)
		s.close()
	})
}

// A concurrent request can finish between dispatch taking up a nested container
// and opening it. What the container carries still holds what follows it.
func TestNestedContainerHoldsLaterEntriesUntilItIsOpened(t *testing.T) {
	t.Parallel()
	const session, logOutID, lastID, nestedID, containerID, otherID = 42, 1 << 32, 2 << 32, 3 << 32, 4 << 32, 5 << 32
	c := NewTestConn(newRegistrationTestFrameConn(), ackTestKey())
	c.setSession(session)
	entries := []proto.Message{
		containerMessage(t, nestedID, &proto.MessageContainer{Messages: []proto.Message{
			containerMessage(t, logOutID, &tg.AuthLogOutRequest{}),
		}}),
		containerMessage(t, lastID, &tg.HelpGetConfigRequest{}),
	}
	req := &Request{SessionID: session, MsgID: containerID, Buf: encodedBody(t, &proto.MessageContainer{Messages: entries})}
	c.holdFrameAcks(req, true, func() time.Time { return time.Time{} })
	c.queueContainerAcks(nil, containerID, entries)
	c.takeContainerEntry(nestedID)
	c.releaseUnanswered(&Request{SessionID: session, MsgID: otherID})

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if len(c.pendingAcks) != 0 {
		t.Errorf("owed %d acknowledgements behind an unopened container, want none", len(c.pendingAcks))
	}
}

// A nested container holds back what follows it only when it carries a change.
func TestOrdinaryNestedContainerDoesNotHoldLaterEntries(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const slowID, nestedEntryID, secondID, logOutID, nestedID, containerID = 1 << 32, 2 << 32, 3 << 32, 4 << 32, 5 << 32, 6 << 32
		slow := make(chan struct{})
		s := serveHoldRelease(t, &logoutReadAheadAckStore{key: ackTestKey()}, HandlerFunc(func(c *Conn, req *Request) error {
			if req.MsgID == slowID {
				<-slow
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}))

		config := &tg.HelpGetConfigRequest{}
		s.send(containerID, &proto.MessageContainer{Messages: []proto.Message{
			containerMessage(t, slowID, config),
			containerMessage(t, nestedID, &proto.MessageContainer{Messages: []proto.Message{
				containerMessage(t, nestedEntryID, config),
			}}),
			containerMessage(t, secondID, config),
			containerMessage(t, logOutID, &tg.AuthLogOutRequest{}),
		}})
		if !s.ackedAtDeadline(secondID) {
			t.Error("entry behind an ordinary nested container was not acknowledged while the first one ran")
		}
		if hasAckMessageID(t, s.wire.registrationTestFrameConn, s.key, logOutID) {
			t.Error("the logOut was acknowledged before its turn")
		}

		close(slow)
		s.close()
	})
}

// Within a container, an entry that can change the authorization is not
// acknowledged before its turn, and neither is anything behind it.
func TestContainerEntriesBehindAChangeAreNotAcknowledgedUpfront(t *testing.T) {
	t.Parallel()
	const aheadID, changeID, behindID, containerID, nestedID = 1 << 32, 2 << 32, 3 << 32, 4 << 32, 5 << 32
	for _, test := range []struct {
		name   string
		change bin.Encoder
		nested bool
	}{
		{name: "sign in", change: &tg.AuthSignInRequest{}},
		{name: "log out", change: &tg.AuthLogOutRequest{}},
		{name: "nested container", change: &tg.AuthLogOutRequest{}, nested: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ahead, change := make(chan struct{}), make(chan struct{})
				store := &logoutReadAheadAckStore{key: ackTestKey()}
				store.user.Store(7)
				s := serveHoldRelease(t, store, HandlerFunc(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case aheadID:
						<-ahead
					case changeID:
						<-change
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}))

				entry := containerMessage(t, changeID, test.change)
				if test.nested {
					entry = containerMessage(t, nestedID, &proto.MessageContainer{Messages: []proto.Message{entry}})
				}
				s.send(containerID, &proto.MessageContainer{Messages: []proto.Message{
					containerMessage(t, aheadID, &tg.HelpGetConfigRequest{}),
					entry,
					containerMessage(t, behindID, &tg.HelpGetConfigRequest{}),
				}})

				if !s.ackedAtDeadline(aheadID) {
					t.Error("the entry ahead of the change missed its ACK deadline")
				}
				for _, id := range []int64{changeID, behindID} {
					if hasAckMessageID(t, s.wire.registrationTestFrameConn, s.key, id) {
						t.Errorf("entry %d was acknowledged before the change's turn", id>>32)
					}
				}
				close(ahead)
				if !s.ackedAtDeadline(changeID) {
					t.Error("the running change missed its ACK deadline")
				}
				if hasAckMessageID(t, s.wire.registrationTestFrameConn, s.key, behindID) {
					t.Error("the entry behind the running change was acknowledged")
				}
				close(change)
				s.close()
			})
		})
	}
}

// A change waiting for concurrent requests is acknowledged only once that wait
// ends and dispatch takes it up.
func TestChangeWaitingForConcurrentRPCIsNotAcknowledged(t *testing.T) {
	t.Parallel()
	const countersID, changeID, containerID = 1 << 32, 2 << 32, 3 << 32
	key := ackTestKey()
	for _, test := range []struct {
		name      string
		change    bin.Encoder
		container bool
	}{
		{name: "log out", change: &tg.AuthLogOutRequest{}},
		{name: "log out in a container", change: &tg.AuthLogOutRequest{}, container: true},
		{name: "reset own authorization", change: &tg.AccountResetAuthorizationRequest{Hash: key.IntID()}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				counters, change := make(chan struct{}), make(chan struct{})
				store := &logoutReadAheadAckStore{key: key}
				store.user.Store(7)
				handler := ConcurrentRPCBarriers(ConcurrentRPCs(HandlerFunc(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case countersID:
						<-counters
					case changeID:
						<-change
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}), tg.MessagesGetSearchCountersRequestTypeID),
					tg.AuthLogOutRequestTypeID, tg.AccountResetAuthorizationRequestTypeID)
				s := serveHoldRelease(t, store, handler)

				search := &tg.MessagesGetSearchCountersRequest{Peer: &tg.InputPeerEmpty{}}
				if test.container {
					s.send(containerID, &proto.MessageContainer{Messages: []proto.Message{
						containerMessage(t, countersID, search),
						containerMessage(t, changeID, test.change),
					}})
				} else {
					s.send(countersID, search)
					s.send(changeID, test.change)
				}

				if s.ackedAtDeadline(changeID) {
					t.Error("acknowledged while waiting for the concurrent request")
				}
				close(counters)
				if !s.ackedAtDeadline(changeID) {
					t.Error("the running change missed its ACK deadline")
				}
				close(change)
				s.close()
			})
		})
	}
}

func containerMessage(t *testing.T, msgID int64, body bin.Encoder) proto.Message {
	t.Helper()
	var b bin.Buffer
	if err := body.Encode(&b); err != nil {
		t.Fatalf("encode container entry: %v", err)
	}
	return proto.Message{ID: msgID, SeqNo: 1, Bytes: b.Len(), Body: b.Raw()}
}
