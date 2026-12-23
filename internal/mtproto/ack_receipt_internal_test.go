package mtproto

import (
	"context"
	"fmt"
	"io"
	"net/netip"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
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
		reader.prefetch(false)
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

// The ACK or the answer dispatch writes for a request binds the queued copies
// of it as an early receipt would: none may run once the identity has moved.
// A session switch between the two empties the replay cache, so only the
// receipt stands between the copy and a second execution. That holds for a
// frame the reader never classified, such as the first on a socket or the
// first of another session.
func TestDispatchReceiptBindsQueuedCopyAcrossReassignment(t *testing.T) {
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
				if err := <-served; err != nil {
					t.Errorf("serve = %v, want the copy refused and the socket closed", err)
				}
				if got := executed.Load(); got != 1 {
					t.Errorf("acknowledged request executed %d times, want once", got)
				}
			})
		})
	}
}
