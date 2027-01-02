package mtproto

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/teagramhq/teagram-server/internal/layercompat"
)

// Copies of one msg_id are queued separately and their deferred enqueues can
// land in either order. A receipt sent for one copy must count for all of them,
// or another copy runs under whatever identity the connection has by its turn.
func TestReadAheadReceiptCountsForEveryCopyOfMessage(t *testing.T) {
	t.Parallel()
	for _, secondWins := range []bool{false, true} {
		for _, container := range []bool{false, true} {
			t.Run(fmt.Sprintf("secondWins=%t/container=%t", secondWins, container), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					key := ackTestKey()
					wire := newRegistrationTestFrameConn()
					store := &logoutReadAheadAckStore{key: key}
					server := New(exchange.PrivateKey{}, 2, store, nil, nil)
					c := NewTestConn(wire, key)
					c.setSession(42)
					c.admitAckBinding(server)
					const msgID = 1 << 32
					var body bin.Encoder = &tg.HelpGetConfigRequest{}
					if container {
						inner := encodeDispatchTestBody(t, body)
						body = &proto.MessageContainer{Messages: []proto.Message{{ID: msgID, SeqNo: 1, Bytes: len(inner), Body: inner}}}
					}
					frame := ackTestFrame(t, key, msgID, body)
					reader := peerFrameReader{conn: c}
					queue := make([]peerFrameResult, 0, 2)
					queue = append(queue, readAheadTestFrame(c, frame))
					reader.resumeHeldAcks(queue)
					synctest.Wait()
					if secondWins {
						// Drop the first copy's entry so the second one's takes its place.
						c.writeMu.Lock()
						c.pendingAcks = nil
						c.writeMu.Unlock()
					}
					queue = append(queue, readAheadTestFrame(c, frame))
					reader.resumeHeldAcks(queue)
					synctest.Wait()
					time.Sleep(ackDelay)
					synctest.Wait()
					if !hasAckMessageID(t, wire, key, msgID) {
						t.Fatal("queued message was not acknowledged")
					}

					// The connection is reassigned before either copy's turn.
					admitted := c.ackBinding.Load()
					c.setSession(43)
					first := queue[0].ackAdmission
					if !reader.resumeHeldAcks(queue) || queue[0].ackAdmission != first {
						t.Error("first copy was reclassified after its msg_id was acknowledged")
					}
					for i := range queue {
						if got := c.claimReadAhead(queue[i].ackAdmission); got != admitted {
							t.Errorf("copy %d claimed receipt %p, want the admission %p that acknowledged its msg_id", i, got, admitted)
						}
					}
				})
			})
		}
	}
}

type queuedFrameConn struct {
	*registrationTestFrameConn

	in chan []byte
}

func (c *queuedFrameConn) Recv(ctx context.Context, b *bin.Buffer) error {
	select {
	case frame, ok := <-c.in:
		if !ok {
			return io.EOF
		}
		b.ResetTo(frame)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Once dispatch owns a msg_id, a copy of it read afterwards must not send an
// early receipt: the request may be about to run under a newer identity.
func TestReadAheadCopyOfDispatchingMessageSendsNoEarlyAck(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := ackTestKey()
		wire := &queuedFrameConn{registrationTestFrameConn: newRegistrationTestFrameConn(), in: make(chan []byte)}
		store := &logoutReadAheadAckStore{key: key}
		server := New(exchange.PrivateKey{}, 2, store, nil, nil)
		c := NewTestConn(wire, key)
		c.setSession(42)
		c.admitAckBinding(server)
		const msgID = 1 << 32
		frame := ackTestFrame(t, key, msgID, &tg.HelpGetConfigRequest{})
		reader := &peerFrameReader{server: server, requestCtx: t.Context(), transport: wire, conn: c}
		reader.prefetch(nil)
		wire.in <- frame
		_, _, admission, err := reader.next(t.Context(), time.Time{}, false)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		c.claimReadAhead(admission)
		c.writeMu.Lock()
		c.answeredLocked(msgID)
		c.writeMu.Unlock()

		wire.in <- frame
		synctest.Wait()
		time.Sleep(ackDelay)
		synctest.Wait()
		if hasAckMessageID(t, wire.registrationTestFrameConn, key, msgID) {
			t.Error("copy of a dispatching msg_id was acknowledged early")
		}
		close(wire.in)
		reader.join()
	})
}

type signUpPolicyHandler struct {
	Handler

	open bool
}

func (h signUpPolicyHandler) AllowsSignUp() bool { return h.open }

// A listener with registration closed refuses every auth.signUp, so it cannot
// change authorization and must not hold the receipts of later requests.
func TestClosedSignUpDoesNotHoldReadAheadAcks(t *testing.T) {
	t.Parallel()
	for _, open := range []bool{false, true} {
		for _, dispatching := range []bool{false, true} {
			t.Run(fmt.Sprintf("open=%t/dispatching=%t", open, dispatching), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					key := ackTestKey()
					const slowID, signUpID, nextID = 1 << 32, 2 << 32, 3 << 32
					bodies := [][]byte{ackTestFrame(t, key, signUpID, &tg.AuthSignUpRequest{}), ackTestFrame(t, key, nextID, &tg.HelpGetConfigRequest{})}
					blockedID := int64(signUpID)
					if !dispatching {
						bodies = append([][]byte{ackTestFrame(t, key, slowID, &tg.HelpGetConfigRequest{})}, bodies...)
						blockedID = slowID
					}
					frames := newHeldEOFRegistrationFrameConn(bodies...)
					release := make(chan struct{})
					next := UnpackInvokeWithAfterMsg(HandlerFunc(func(c *Conn, req *Request) error {
						if req.MsgID == blockedID {
							<-release
						}
						return c.SendResult(req, &tg.BoolTrue{})
					}), nil)
					handler := ConcurrentRPCBarriers(ConcurrentRPCs(signUpPolicyHandler{Handler: next, open: open}, tg.MessagesGetSearchCountersRequestTypeID), tg.AuthLogOutRequestTypeID)
					server := New(exchange.PrivateKey{}, 2, &logoutReadAheadAckStore{key: key}, handler, nil)
					served := make(chan error, 1)
					go func() {
						served <- server.serveConnWithContexts(t.Context(), t.Context(), frames, netip.Addr{}, nil, nil)
					}()
					synctest.Wait()
					time.Sleep(ackDelay)
					synctest.Wait()
					if got := hasAckMessageID(t, frames.registrationTestFrameConn, key, nextID); got == open {
						t.Errorf("request behind auth.signUp acknowledged by ackDelay = %t with registration open = %t", got, open)
					}
					close(release)
					synctest.Wait()
					frames.releaseEOF()
					if err := <-served; !isClientCloseError(err) {
						t.Errorf("serve = %v, want EOF", err)
					}
				})
			})
		}
	}
}

// Nesting past the inspection limit holds receipts only when the body there is
// itself another envelope. A leaf request is inspected like any other.
func TestNestedOrdinaryRequestDoesNotHoldReadAheadAck(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := ackTestKey()
		const slowID, nestedFrameID, nextID = 1 << 32, 6 << 32, 10 << 32
		body := encodeDispatchTestBody(t, &tg.HelpGetConfigRequest{})
		var nested *proto.MessageContainer
		for i := range 4 {
			nested = &proto.MessageContainer{Messages: []proto.Message{{
				ID: int64(2+i) << 32, SeqNo: 1, Bytes: len(body), Body: body,
			}}}
			body = encodeDispatchTestBody(t, nested)
		}
		frames := newHeldEOFRegistrationFrameConn(
			ackTestFrame(t, key, slowID, &tg.HelpGetConfigRequest{}),
			ackTestFrame(t, key, nestedFrameID, nested),
			ackTestFrame(t, key, nextID, &tg.HelpGetConfigRequest{}),
		)
		release := make(chan struct{})
		server := New(exchange.PrivateKey{}, 2, &logoutReadAheadAckStore{key: key}, HandlerFunc(func(c *Conn, req *Request) error {
			if req.MsgID == slowID {
				<-release
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}), nil)
		served := make(chan error, 1)
		go func() {
			served <- server.serveConnWithContexts(t.Context(), t.Context(), frames, netip.Addr{}, nil, nil)
		}()
		synctest.Wait()
		time.Sleep(ackDelay)
		synctest.Wait()
		if !hasAckMessageID(t, frames.registrationTestFrameConn, key, nextID) {
			t.Error("request behind a nested ordinary request was not acknowledged by ackDelay")
		}
		// One container more leaves an envelope unresolved at the limit.
		deeper := &proto.MessageContainer{Messages: []proto.Message{{ID: 7 << 32, SeqNo: 1, Bytes: len(body), Body: body}}}
		if !requestBindsAuthorization(&bin.Buffer{Buf: encodeDispatchTestBody(t, deeper)}, 0, 0) {
			t.Error("unresolved nesting did not hold receipts")
		}
		close(release)
		synctest.Wait()
		frames.releaseEOF()
		if err := <-served; !isClientCloseError(err) {
			t.Errorf("serve = %v, want EOF", err)
		}
	})
}

// A request that was acknowledged or answered must not run again for another
// user. A session switch empties the replay cache, so the copy is refused by its
// receipt or by the record of who the request ran for, including for a frame
// the reader never classified, such as the first on a socket or of a session.
func TestCopyIsNotExecutedAgainAcrossReassignment(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                           string
		readAhead, container, switched bool
		// newSession puts the request first in a session of its own.
		newSession bool
		// answered answers the request before its ACK is due and reassigns the
		// key while the frame between it and its copy runs.
		answered bool
	}{
		{name: "first frame"},
		{name: "first frame behind session switch", switched: true},
		{name: "first frame container behind session switch", container: true, switched: true},
		{name: "first frame answered before its ACK", switched: true, answered: true},
		{name: "first frame of a new session", newSession: true, switched: true},
		{name: "read ahead", readAhead: true},
		{name: "read ahead container", readAhead: true, container: true},
		{name: "read ahead behind session switch", readAhead: true, switched: true},
		{name: "read ahead container behind session switch", readAhead: true, container: true, switched: true},
		{name: "read ahead answered before its ACK", readAhead: true, switched: true, answered: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				store := &logoutReadAheadAckStore{key: key}
				store.user.Store(7)
				const leadID, msgID, switchID = 1 << 32, 3 << 32, 4 << 32
				session, other := int64(42), int64(43)
				if test.newSession {
					session, other = other, session
				}
				executedID := int64(msgID)
				var body bin.Encoder = &tg.HelpGetConfigRequest{}
				if test.container {
					executedID = msgID - 4
					inner := encodeDispatchTestBody(t, body)
					body = &proto.MessageContainer{Messages: []proto.Message{{ID: executedID, SeqNo: 1, Bytes: len(inner), Body: inner}}}
				}
				frame := ackSessionFrame(t, key, session, msgID, body)
				var sent [][]byte
				if test.readAhead || test.newSession {
					sent = append(sent, ackTestFrame(t, key, leadID, &tg.HelpGetConfigRequest{}))
				}
				sent = append(sent, frame)
				if test.switched {
					sent = append(sent, ackSessionFrame(t, key, other, switchID, &tg.HelpGetConfigRequest{}))
				}
				frames := newHeldEOFRegistrationFrameConn(append(sent, frame)...)
				lead, slow, between := make(chan struct{}), make(chan struct{}), make(chan struct{})
				var executed atomic.Int32
				server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case leadID:
						<-lead
					case executedID:
						if executed.Add(1) == 1 {
							<-slow
						}
					case switchID:
						if test.answered {
							<-between
						}
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}), nil)
				served := make(chan error, 1)
				go func() {
					served <- server.serveConnWithContexts(t.Context(), t.Context(), frames, netip.Addr{}, nil, nil)
				}()
				synctest.Wait()
				close(lead)
				synctest.Wait()
				if test.answered {
					close(slow)
					synctest.Wait()
					if hasAckMessageID(t, frames.registrationTestFrameConn, key, executedID) {
						t.Fatal("request was acknowledged before its answer")
					}
					store.user.Store(8)
					close(between)
				} else {
					time.Sleep(ackDelay)
					synctest.Wait()
					if !hasAckMessageID(t, frames.registrationTestFrameConn, key, executedID) {
						t.Fatal("slow request was not acknowledged")
					}
					store.user.Store(8)
					close(slow)
				}
				synctest.Wait()
				frames.releaseEOF()
				// A copy whose receipt is bound closes the socket; any other is
				// dropped and leaves it open.
				if err := <-served; err != nil && !isClientCloseError(err) {
					t.Errorf("serve = %v, want the copy refused", err)
				}
				if got := executed.Load(); got != 1 {
					t.Errorf("acknowledged request executed %d times, want once", got)
				}
			})
		})
	}
}

// A request answered off the serve loop is still running while the loop waits to
// switch sessions, and a copy of it can arrive during that wait.
func TestCopyArrivingWhileSessionSwitchWaitsIsNotExecutedAgain(t *testing.T) {
	t.Parallel()
	for _, readAhead := range []bool{false, true} {
		t.Run(fmt.Sprintf("readAhead=%t", readAhead), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				wire := &queuedFrameConn{registrationTestFrameConn: newRegistrationTestFrameConn(), in: make(chan []byte)}
				store := &logoutReadAheadAckStore{key: key}
				store.user.Store(7)
				const leadID, msgID, switchID = 1 << 32, 3 << 32, 4 << 32
				slow := make(chan struct{})
				var executed atomic.Int32
				handler := ConcurrentRPCs(HandlerFunc(func(c *Conn, req *Request) error {
					if req.MsgID == msgID && executed.Add(1) == 1 {
						<-slow
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}), tg.MessagesGetSearchCountersRequestTypeID)
				server := New(exchange.PrivateKey{}, 2, store, handler, nil)
				served := make(chan error, 1)
				go func() {
					served <- server.serveConnWithContexts(t.Context(), t.Context(), wire, netip.Addr{}, nil, nil)
				}()
				if readAhead {
					wire.in <- ackTestFrame(t, key, leadID, &tg.HelpGetConfigRequest{})
				}
				frame := ackTestFrame(t, key, msgID, &tg.MessagesGetSearchCountersRequest{Peer: &tg.InputPeerEmpty{}})
				wire.in <- frame
				wire.in <- ackSessionFrame(t, key, 43, switchID, &tg.HelpGetConfigRequest{})
				synctest.Wait()
				wire.in <- frame
				time.Sleep(ackDelay)
				synctest.Wait()
				if !hasAckMessageID(t, wire.registrationTestFrameConn, key, msgID) {
					t.Fatal("running request was not acknowledged")
				}
				store.user.Store(8)
				close(slow)
				synctest.Wait()
				close(wire.in)
				if err := <-served; err != nil && !isClientCloseError(err) {
					t.Errorf("serve = %v, want the copy refused", err)
				}
				if got := executed.Load(); got != 1 {
					t.Errorf("acknowledged request executed %d times, want once", got)
				}
			})
		})
	}
}

// An entry that changes authorization keeps its container from any early
// receipt. The requests beside it must still not run again for another user.
func TestRequestBesideAuthorizationChangeIsNotExecutedAgain(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                    string
		mixedFirst, mixedSecond bool
	}{
		{name: "container and its copy", mixedFirst: true, mixedSecond: true},
		{name: "container then the request alone", mixedFirst: true},
		{name: "request then a container holding it", mixedSecond: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				store := &logoutReadAheadAckStore{key: key}
				store.user.Store(7)
				const leadID, msgID, signInID, containerID, switchID = 1 << 32, 2 << 32, 3 << 32, 4 << 32, 5 << 32
				ordinary := encodeDispatchTestBody(t, &tg.HelpGetConfigRequest{})
				signIn := encodeDispatchTestBody(t, &tg.AuthSignInRequest{})
				mixed := ackTestFrame(t, key, containerID, &proto.MessageContainer{Messages: []proto.Message{
					{ID: msgID, SeqNo: 1, Bytes: len(ordinary), Body: ordinary},
					{ID: signInID, SeqNo: 1, Bytes: len(signIn), Body: signIn},
				}})
				alone := ackTestFrame(t, key, msgID, &tg.HelpGetConfigRequest{})
				first, second := alone, alone
				if test.mixedFirst {
					first = mixed
				}
				if test.mixedSecond {
					second = mixed
				}
				frames := newHeldEOFRegistrationFrameConn(
					ackTestFrame(t, key, leadID, &tg.HelpGetConfigRequest{}),
					first,
					ackSessionFrame(t, key, 43, switchID, &tg.HelpGetConfigRequest{}),
					second,
				)
				slow := make(chan struct{})
				var executed atomic.Int32
				server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case msgID:
						if executed.Add(1) == 1 {
							<-slow
						}
					case signInID:
						return c.SendErr(req, tgerr.New(400, "PHONE_CODE_INVALID"))
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}), nil)
				served := make(chan error, 1)
				go func() {
					served <- server.serveConnWithContexts(t.Context(), t.Context(), frames, netip.Addr{}, nil, nil)
				}()
				synctest.Wait()
				time.Sleep(ackDelay)
				synctest.Wait()
				if !hasAckMessageID(t, frames.registrationTestFrameConn, key, msgID) {
					t.Fatal("slow request was not acknowledged")
				}
				store.user.Store(8)
				close(slow)
				synctest.Wait()
				frames.releaseEOF()
				if err := <-served; err != nil && !isClientCloseError(err) {
					t.Errorf("serve = %v, want the copy refused", err)
				}
				if got := executed.Load(); got != 1 {
					t.Errorf("acknowledged request executed %d times, want once", got)
				}
			})
		})
	}
}

// The ledger is bounded. A request it has forgotten must not pass as new for
// anyone but the owner the forgotten requests had.
func TestRPCOwnerLedgerRefusesForgottenRequestForAnotherOwner(t *testing.T) {
	t.Parallel()
	var ledger rpcOwnerLedger
	first, second := rpcOwner{userID: 7, authKeyID: 1}, rpcOwner{userID: 8, authKeyID: 1}
	msg := func(id int) rpcMessage {
		return rpcMessage{scope: rpcScope{authKey: 1, session: 42}, msgID: int64(id)}
	}
	for id := 1; id <= rpcReplayMaxEntries+1; id++ {
		if !ledger.claim(msg(id), first) {
			t.Fatalf("new request %d refused", id)
		}
	}
	if len(ledger.owners) != rpcReplayMaxEntries || len(ledger.order) != rpcReplayMaxEntries {
		t.Fatalf("ledger holds %d owners, %d ids, want %d", len(ledger.owners), len(ledger.order), rpcReplayMaxEntries)
	}
	if ledger.claim(msg(1), second) {
		t.Error("forgotten request passed for another owner")
	}
	if !ledger.claim(msg(rpcReplayMaxEntries+2), second) {
		t.Error("request newer than every forgotten one refused")
	}
	// The second owner's request pushed out another of the first's; push out
	// enough to forget the second's too, after which neither owner is safe.
	for id := rpcReplayMaxEntries + 3; id <= 2*rpcReplayMaxEntries+2; id++ {
		ledger.claim(msg(id), first)
	}
	if ledger.claim(msg(1), first) || ledger.claim(msg(1), second) {
		t.Error("forgotten request passed after requests of two owners were forgotten")
	}
}

// A resend of an answered request is answered from the stored result and never
// runs again, so it cannot change authorization. Queued behind a slow request,
// it must not hold the receipts of the requests after it.
func TestResentAnsweredSignInDoesNotHoldReadAheadAck(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		contained bool
		// since is how many requests are answered after the sign-in. From
		// rpcReplayMaxEntries on, only the replay low-water mark remembers it.
		since int
	}{
		{name: "standalone"},
		{name: "container", contained: true},
		{name: "standalone after rollover", since: rpcReplayMaxEntries},
		{name: "container after rollover", contained: true, since: rpcReplayMaxEntries},
	} {
		contained := test.contained
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				wire := &queuedFrameConn{registrationTestFrameConn: newRegistrationTestFrameConn(), in: make(chan []byte)}
				store := &logoutReadAheadAckStore{key: key}
				const firstID, signInID, slowID, containerID, laterID = 1 << 32, 2 << 32, 3 << 32, 4 << 32, 5 << 32
				release := make(chan struct{})
				var signIns atomic.Int32
				server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case signInID:
						signIns.Add(1)
						return c.SendErr(req, tgerr.New(400, "PHONE_CODE_INVALID"))
					case slowID:
						<-release
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}), nil)

				served := make(chan error, 1)
				go func() {
					diagnostics := newTransportCloseDiagnostics(transportTCP, "answered-resend", time.Now())
					served <- server.serveConnModeWithDiagnostics(t.Context(), t.Context(), wire, netip.Addr{}, nil, nil, true, server.handler, diagnostics)
				}()
				send := func(frame []byte) {
					wire.in <- frame
					synctest.Wait()
				}

				resend := ackTestFrame(t, key, signInID, &tg.AuthSignInRequest{})
				if contained {
					var body bin.Buffer
					if err := (&tg.AuthSignInRequest{}).Encode(&body); err != nil {
						t.Fatal(err)
					}
					resend = ackTestFrame(t, key, containerID, &proto.MessageContainer{Messages: []proto.Message{
						{ID: signInID, SeqNo: 1, Bytes: body.Len(), Body: body.Copy()},
					}})
				}

				send(ackTestFrame(t, key, firstID, &tg.HelpGetConfigRequest{}))
				send(ackTestFrame(t, key, signInID, &tg.AuthSignInRequest{}))
				for i := range int64(test.since) {
					send(ackTestFrame(t, key, signInID+4*(i+1), &tg.HelpGetConfigRequest{}))
				}
				send(ackTestFrame(t, key, slowID, &tg.HelpGetConfigRequest{}))
				send(resend)
				send(ackTestFrame(t, key, laterID, &tg.HelpGetConfigRequest{}))
				time.Sleep(ackDelay)
				synctest.Wait()
				if !hasAckMessageID(t, wire.registrationTestFrameConn, key, laterID) {
					t.Error("request behind the resend was not acknowledged while the slow request ran")
				}

				close(release)
				synctest.Wait()
				close(wire.in)
				if err := <-served; !isClientCloseError(err) {
					t.Errorf("serve = %v, want clean EOF", err)
				}
				if got := signIns.Load(); got != 1 {
					t.Errorf("signIn ran %d times, want 1", got)
				}
			})
		})
	}
}

// A msg_id repeated in one frame is acknowledged through its first receipt.
func TestRepeatedMessageIDKeepsItsFirstReceipt(t *testing.T) {
	t.Parallel()
	c := NewTestConn(newRegistrationTestFrameConn(), ackTestKey())
	first, second := &readAheadReceipt{messageID: 4}, &readAheadReceipt{messageID: 4}
	admission := &readAheadAckAdmission{receipts: []*readAheadReceipt{first, second}}
	c.queueAckRecords(admission, queuedAck{messageID: 4})
	c.queueAckRecords(admission, queuedAck{messageID: 4})

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.ackTimer.Stop()
	if len(c.pendingAcks) != 1 || c.pendingAcks[0].readAhead != first {
		t.Errorf("pending = %d, want one acknowledgement through the first receipt", len(c.pendingAcks))
	}
}

func TestFrameMismatchLogNamesBothMessages(t *testing.T) {
	t.Parallel()
	const msgID, admittedID = int64(1 << 32), int64(2 << 32)
	key := ackTestKey()
	c := NewTestConn(newRegistrationTestFrameConn(), key)
	sink := &serverErrorLogSink{}
	c.SetLog(slog.New(sink))
	server := New(exchange.PrivateKey{}, 2, nil, nil, nil)
	frame := &bin.Buffer{Buf: ackTestFrame(t, key, msgID, &tg.HelpGetConfigRequest{})}
	admission := &readAheadAckAdmission{binding: &readAheadAckBinding{}, messageID: admittedID}
	if err := server.rpcHandle(t.Context(), c, frame, 0, false, netip.Addr{}, nil, admission, nil, nil); err == nil {
		t.Fatal("rpcHandle accepted a frame other than the admitted one")
	}
	requireLogAttrs(t, sink, "frame mismatch", map[string]any{"msg_id": msgID, "admitted_msg_id": admittedID})
}

const droppedMsgID, droppedSession, droppedFirstUser, droppedSecondUser = int64(1 << 32), int64(123), int64(7), int64(8)

// droppedRequestCases holds, per log line, the history that gets req dropped,
// and what has to happen before a copy of req writes that line again.
var droppedRequestCases = map[string]struct {
	earlier func(t *testing.T, c *Conn, req Request)
	again   func(c *Conn)
	level   slog.Level
}{
	"already ran under another authorization": {
		earlier: func(_ *testing.T, c *Conn, req Request) {
			c.rpcOwners.claim(
				rpcMessage{scope: rpcScope{authKey: requestCipherKeyID(&req), session: droppedSession}, msgID: droppedMsgID},
				rpcOwner{userID: droppedFirstUser, authKeyID: requestAuthKeyID(&req)},
			)
		},
		// The replay cache drops later copies without a line until a session
		// switch clears it.
		again: func(c *Conn) { c.rpcReplay.reset(0, 0) },
		level: slog.LevelInfo,
	},
	"too old to tell whether it ran": {
		// One more request than the ledger remembers, all newer than req, so
		// req never ran and is at or below what was forgotten.
		earlier: func(_ *testing.T, c *Conn, req Request) {
			for i := range int64(rpcReplayMaxEntries + 1) {
				c.rpcOwners.claim(
					rpcMessage{scope: rpcScope{authKey: requestCipherKeyID(&req), session: droppedSession}, msgID: droppedMsgID + 4*(i+1)},
					rpcOwner{userID: droppedFirstUser, authKeyID: requestAuthKeyID(&req)},
				)
			}
		},
		again: func(c *Conn) { c.rpcReplay.reset(0, 0) },
		level: slog.LevelWarn,
	},
	"resend of a result produced for another user": {
		earlier: func(t *testing.T, c *Conn, req Request) {
			t.Helper()
			req.UserID = droppedFirstUser
			if execute, err := c.admitContentRPC(&req); err != nil || !execute {
				t.Fatalf("admit first request = (%t, %v), want it executed", execute, err)
			}
			c.rpcReplay.record(requestCipherKeyID(&req), droppedSession, droppedMsgID, rpcReplayResult{userID: droppedFirstUser, wire: []byte{1}, tier: layercompat.TierLayer231})
		},
		again: func(*Conn) {},
		level: slog.LevelInfo,
	},
}

func newDroppedRequestConn(t *testing.T) (*Conn, *serverErrorLogSink, Request) {
	t.Helper()
	key := ackTestKey()
	c := NewTestConn(newRegistrationTestFrameConn(), key)
	sink := &serverErrorLogSink{}
	c.SetLog(slog.New(sink))
	return c, sink, Request{
		Ctx: t.Context(), AuthKeyID: key.ID, cipherAuthKeyID: key.IntID(),
		SessionID: droppedSession, MsgID: droppedMsgID, UserID: droppedSecondUser,
	}
}

func requireSuppressedCounts(t *testing.T, sink *serverErrorLogSink, reason string, want ...int64) {
	t.Helper()
	var got []int64
	for _, record := range sink.snapshot() {
		if !strings.Contains(record.message, reason) {
			continue
		}
		suppressed, ok := record.attrs["suppressed"].(int64)
		if !ok {
			t.Fatalf("%q log has no suppressed count: %v", reason, record.attrs)
		}
		got = append(got, suppressed)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%q lines carry suppressed counts %v, want %v", reason, got, want)
	}
}

// A dropped request gets no rpc_result, so its log line is all that ties the
// client's wait to a cause.
func TestDroppedRequestLogNamesRequest(t *testing.T) {
	t.Parallel()
	for reason, tt := range droppedRequestCases {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			c, sink, req := newDroppedRequestConn(t)
			tt.earlier(t, c, req)
			if execute, err := c.admitContentRPC(&req); err != nil || execute {
				t.Fatalf("admit = (%t, %v), want the request dropped", execute, err)
			}
			requireLogAttrs(t, sink, reason, map[string]any{
				"msg_id": droppedMsgID, "user_id": droppedSecondUser, "auth_key_id": ackTestKey().IntID(),
			})
			for _, record := range sink.snapshot() {
				if record.level != tt.level {
					t.Errorf("%q logged at %s, want %s", record.message, record.level, tt.level)
				}
			}
		})
	}
}

// A client repeats a msg_id at will, so a burst of copies costs one line per
// interval, and the line says how many it stands for.
func TestRepeatedDroppedRequestLogsOncePerInterval(t *testing.T) {
	t.Parallel()
	for reason, tt := range droppedRequestCases {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			c, sink, req := newDroppedRequestConn(t)
			clk := &fixedAuthorizationClock{now: time.Unix(1_800_000_000, 0)}
			c.SetClock(clk)
			tt.earlier(t, c, req)
			burst := func() {
				t.Helper()
				for range 100 {
					if execute, err := c.admitContentRPC(&req); err != nil || execute {
						t.Fatalf("admit = (%t, %v), want the request dropped", execute, err)
					}
					tt.again(c)
				}
			}
			burst()
			requireSuppressedCounts(t, sink, reason, 0)
			clk.now = clk.now.Add(preAuthLogInterval)
			burst()
			requireSuppressedCounts(t, sink, reason, 0, 99)
		})
	}
}

// A connection that ends has no later line to carry the count.
func TestConnectionDropReportsSuppressedRequestLogs(t *testing.T) {
	t.Parallel()
	const firstID, repeatedID = droppedMsgID, droppedMsgID + 4
	key := ackTestKey()
	store := &logoutReadAheadAckStore{key: key}
	store.user.Store(droppedSecondUser)
	repeated := ackTestFrame(t, key, repeatedID, &tg.HelpGetConfigRequest{})
	frames := [][]byte{ackTestFrame(t, key, firstID, &tg.HelpGetConfigRequest{}), repeated, repeated, repeated}
	// The first request leaves a result for another user under the msg_id the
	// later frames repeat.
	handler := HandlerFunc(func(c *Conn, req *Request) error {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		c.rpcReplay.begin(requestCipherKeyID(req), req.SessionID, repeatedID, layercompat.TierLayer231)
		c.rpcReplay.record(requestCipherKeyID(req), req.SessionID, repeatedID, rpcReplayResult{userID: droppedFirstUser, wire: []byte{1}, tier: layercompat.TierLayer231})
		return nil
	})
	sink := &serverErrorLogSink{}
	server := New(exchange.PrivateKey{}, 2, store, handler, slog.New(sink))

	err := server.serveConn(t.Context(), newRegistrationTestFrameConn(frames...), netip.MustParseAddr("203.0.113.7"), nil)
	if err != nil && !isDisconnect(err) {
		t.Fatal(err)
	}
	requireSuppressedCounts(t, sink, "resend of a result produced for another user", 0, 2)
}

// A duplicate of a request that has no result to send again gets no answer, so
// the log is what tells a stalled client's request from a lost one.
func TestDroppedDuplicateRequestsAreLogged(t *testing.T) {
	t.Parallel()
	const firstID, repeatedID = droppedMsgID, droppedMsgID + 4
	key := ackTestKey()
	store := &logoutReadAheadAckStore{key: key}
	store.user.Store(droppedSecondUser)
	repeated := ackTestFrame(t, key, repeatedID, &tg.HelpGetConfigRequest{})
	frames := [][]byte{ackTestFrame(t, key, firstID, &tg.HelpGetConfigRequest{}), repeated, repeated, repeated}
	// The first request leaves the msg_id the later frames repeat as running.
	handler := HandlerFunc(func(c *Conn, req *Request) error {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		c.rpcReplay.begin(requestCipherKeyID(req), req.SessionID, repeatedID, layercompat.TierLayer231)
		return nil
	})
	sink := &serverErrorLogSink{}
	server := New(exchange.PrivateKey{}, 2, store, handler, slog.New(sink))

	err := server.serveConn(t.Context(), newRegistrationTestFrameConn(frames...), netip.MustParseAddr("203.0.113.7"), nil)
	if err != nil && !isDisconnect(err) {
		t.Fatal(err)
	}
	requireSuppressedCounts(t, sink, "skipped duplicate request", 0, 2)
	requireLogAttrs(t, sink, "skipped duplicate request", map[string]any{
		"msg_id": repeatedID, "user_id": droppedSecondUser,
	})
}

// A worker can refuse a queued request after the serve loop has already ended.
func TestConnectionDropReportsRequestRefusedByRunningWorker(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const firstID, repeatedID, queuedID = droppedMsgID, droppedMsgID + 4, droppedMsgID + 16
		key := ackTestKey()
		store := &logoutReadAheadAckStore{key: key}
		store.user.Store(droppedSecondUser)
		counters := &tg.MessagesGetSearchCountersRequest{Peer: &tg.InputPeerEmpty{}}
		// The server ends the connection over a frame it cannot decrypt. A
		// client that hangs up instead stops the queued request before the
		// refusal.
		broken := ackTestFrame(t, key, droppedMsgID+20, &tg.HelpGetConfigRequest{})
		broken[len(broken)-1] ^= 1
		frames := [][]byte{
			ackTestFrame(t, key, firstID, &tg.HelpGetConfigRequest{}),
			ackTestFrame(t, key, repeatedID, &tg.HelpGetConfigRequest{}),
			// Two requests take both workers, so the third waits in the queue.
			ackTestFrame(t, key, droppedMsgID+8, counters),
			ackTestFrame(t, key, droppedMsgID+12, counters),
			ackTestFrame(t, key, queuedID, counters),
			broken,
		}
		release := make(chan struct{})
		handler := ConcurrentRPCs(HandlerFunc(func(c *Conn, req *Request) error {
			if req.MsgID != firstID {
				<-release
				return nil
			}
			c.writeMu.Lock()
			defer c.writeMu.Unlock()
			for _, msgID := range []int64{repeatedID, queuedID} {
				c.rpcReplay.begin(requestCipherKeyID(req), req.SessionID, msgID, layercompat.TierLayer231)
				c.rpcReplay.record(requestCipherKeyID(req), req.SessionID, msgID, rpcReplayResult{userID: droppedFirstUser, wire: []byte{1}, tier: layercompat.TierLayer231})
			}
			return nil
		}), tg.MessagesGetSearchCountersRequestTypeID)
		sink := &serverErrorLogSink{}
		server := New(exchange.PrivateKey{}, 2, store, handler, slog.New(sink))

		done := make(chan error, 1)
		go func() {
			done <- server.serveConn(t.Context(), newRegistrationTestFrameConn(frames...), netip.MustParseAddr("203.0.113.7"), nil)
		}()
		synctest.Wait()
		requireSuppressedCounts(t, sink, otherUserResultMessage, 0)
		close(release)
		if err := <-done; err == nil || !strings.Contains(err.Error(), "decrypt message") {
			t.Fatalf("serve = %v, want the broken frame to end the connection", err)
		}
		requireSuppressedCounts(t, sink, otherUserResultMessage, 0, 1)
	})
}

// Past the bound on per-session floors, the oldest ones merge into a floor that
// covers every session, so a client cannot shed history by changing sessions.
func TestRPCOwnerLedgerOverflowRefusesForgottenRequest(t *testing.T) {
	t.Parallel()
	var ledger rpcOwnerLedger
	first, second := rpcOwner{userID: 7, authKeyID: 1}, rpcOwner{userID: 8, authKeyID: 1}
	msg := func(session int) rpcMessage {
		return rpcMessage{scope: rpcScope{authKey: 1, session: int64(session)}, msgID: int64(session)}
	}
	const sessions = rpcReplayMaxEntries + 2
	for session := 1; session <= sessions; session++ {
		ledger.claim(msg(session), first)
	}
	for len(ledger.order) > 0 {
		ledger.forgetOldest()
	}
	if ledger.overflow == nil || len(ledger.floors) != rpcReplayMaxEntries {
		t.Fatalf("ledger holds %d floors, overflow %v, want %d and an overflow floor", len(ledger.floors), ledger.overflow, rpcReplayMaxEntries)
	}
	if _, ok := ledger.floors[msg(1).scope]; ok {
		t.Fatal("the first session still has its own floor")
	}
	if ledger.claim(msg(1), second) {
		t.Error("forgotten request of a dropped session passed for another owner")
	}
	if !ledger.claim(msg(1), first) {
		t.Error("forgotten request of a dropped session refused for its own owner")
	}
}

// nestedContainer wraps body, sent as msgID, in depth containers.
func nestedContainer(t *testing.T, msgID int64, body bin.Encoder, depth int) bin.Encoder {
	t.Helper()
	for i := range depth {
		inner := encodeDispatchTestBody(t, body)
		seqNo := 0
		if i == 0 {
			seqNo = 1
		}
		body = &proto.MessageContainer{Messages: []proto.Message{{ID: msgID, SeqNo: seqNo, Bytes: len(inner), Body: inner}}}
		msgID += 4
	}
	return body
}

// A request nested in containers is as much a copy of itself as one sent alone:
// once either is acknowledged, neither may run for another user.
func TestNestedCopyIsNotExecutedAfterReassignment(t *testing.T) {
	t.Parallel()
	const leadID, msgID, wrapperID int64 = 1 << 32, 2 << 32, 3 << 32
	for _, test := range []struct {
		name  string
		depth int
		alone bool
	}{
		{name: "two containers, then alone", depth: 2, alone: true},
		{name: "two containers", depth: 2},
		{name: "four containers", depth: 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				store := &logoutReadAheadAckStore{key: key}
				store.user.Store(7)
				// The wrappers sit above the request's msg_id, the outermost last.
				wrapped := nestedContainer(t, msgID, &tg.HelpGetConfigRequest{}, test.depth)
				sent := [][]byte{
					ackTestFrame(t, key, leadID, &tg.HelpGetConfigRequest{}),
					ackTestFrame(t, key, wrapperID, wrapped),
				}
				if test.alone {
					sent = append(sent, ackTestFrame(t, key, msgID, &tg.HelpGetConfigRequest{}))
				}
				frames := newHeldEOFRegistrationFrameConn(sent...)
				lead := make(chan struct{})
				var executed atomic.Int32
				server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case leadID:
						<-lead
					case msgID:
						executed.Add(1)
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}), nil)
				served := make(chan error, 1)
				go func() {
					served <- server.serveConnWithContexts(t.Context(), t.Context(), frames, netip.Addr{}, nil, nil)
				}()
				synctest.Wait()
				time.Sleep(ackDelay)
				synctest.Wait()
				if !hasAckMessageID(t, frames.registrationTestFrameConn, key, msgID) {
					t.Error("queued request was not acknowledged")
				}
				store.user.Store(8)
				close(lead)
				synctest.Wait()
				frames.releaseEOF()
				if err := <-served; err != nil && !isClientCloseError(err) {
					t.Errorf("serve = %v, want the frame refused", err)
				}
				if got := executed.Load(); got != 0 {
					t.Errorf("acknowledged request executed %d times after reassignment, want none", got)
				}
			})
		})
	}
}

// A nested entry's receipt goes with it into dispatch: one that fell due while
// an entry ahead of it ran is sent as soon as its container is opened.
func TestNestedEntryKeepsItsDueReceiptInDispatch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := ackTestKey()
		store := &logoutReadAheadAckStore{key: key}
		store.user.Store(7)
		const leadID, slowID, msgID, nestedID, containerID = 1 << 32, 2 << 32, 3 << 32, 4 << 32, 5 << 32
		slowBody := encodeDispatchTestBody(t, &tg.HelpGetConfigRequest{})
		nested := encodeDispatchTestBody(t, nestedContainer(t, msgID, &tg.HelpGetConfigRequest{}, 1))
		frames := newHeldEOFRegistrationFrameConn(
			ackTestFrame(t, key, leadID, &tg.HelpGetConfigRequest{}),
			ackTestFrame(t, key, containerID, &proto.MessageContainer{Messages: []proto.Message{
				{ID: slowID, SeqNo: 1, Bytes: len(slowBody), Body: slowBody},
				{ID: nestedID, Bytes: len(nested), Body: nested},
			}}),
		)
		lead, slow, last := make(chan struct{}), make(chan struct{}), make(chan struct{})
		server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
			switch req.MsgID {
			case leadID:
				<-lead
			case slowID:
				<-slow
			case msgID:
				<-last
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}), nil)
		served := make(chan error, 1)
		go func() {
			served <- server.serveConnWithContexts(t.Context(), t.Context(), frames, netip.Addr{}, nil, nil)
		}()
		// The container is read ahead, and dispatched before its receipts are due.
		synctest.Wait()
		close(lead)
		synctest.Wait()
		time.Sleep(ackDelay)
		synctest.Wait()
		close(slow)
		synctest.Wait()
		if !hasAckMessageID(t, frames.registrationTestFrameConn, key, msgID) {
			t.Error("nested request waited for a second ACK delay")
		}
		close(last)
		synctest.Wait()
		frames.releaseEOF()
		if err := <-served; err != nil && !isClientCloseError(err) {
			t.Errorf("serve = %v", err)
		}
	})
}
