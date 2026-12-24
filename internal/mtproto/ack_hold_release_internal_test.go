package mtproto

import (
	"net/netip"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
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
	s := &holdReleaseSocket{
		t:      t,
		key:    store.key,
		wire:   &queuedFrameConn{registrationTestFrameConn: newRegistrationTestFrameConn(), in: make(chan []byte)},
		served: make(chan error, 1),
	}
	server := New(exchange.PrivateKey{}, 2, store, handler, nil)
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
	synctest.Test(t, func(t *testing.T) {
		const passwordID, slowID, lastID = 1 << 32, 2 << 32, 3 << 32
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
		s.send(slowID, &tg.HelpGetConfigRequest{})
		s.send(passwordID, password)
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
