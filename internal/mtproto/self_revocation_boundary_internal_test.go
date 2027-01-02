package mtproto

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/teagramhq/teagram-server/internal/store"
)

type afterAnswerFrameConn struct {
	*heldEOFRegistrationFrameConn

	answerWritten       chan struct{}
	secondFrameRead     chan struct{}
	secondFrameGate     chan struct{}
	secondFrameAt       atomic.Int64
	afterSuccessfulSend func()
	answerWrittenOne    sync.Once
	secondReadOnce      sync.Once
}

func (c *afterAnswerFrameConn) Recv(ctx context.Context, b *bin.Buffer) error {
	if c.i == 1 {
		select {
		case <-c.answerWritten:
		case <-ctx.Done():
			return ctx.Err()
		}
		if c.secondFrameGate != nil {
			select {
			case <-c.secondFrameGate:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	err := c.heldEOFRegistrationFrameConn.Recv(ctx, b)
	if err == nil && c.i == 2 {
		c.secondFrameAt.Store(time.Now().UnixNano())
		c.secondReadOnce.Do(func() { close(c.secondFrameRead) })
	}
	return err
}

func (c *afterAnswerFrameConn) Send(ctx context.Context, b *bin.Buffer) error {
	if err := c.heldEOFRegistrationFrameConn.Send(ctx, b); err != nil {
		return err
	}
	if afterSend := c.afterSuccessfulSend; afterSend != nil {
		c.afterSuccessfulSend = nil
		afterSend()
	}
	return nil
}

func (c *afterAnswerFrameConn) markAnswerWritten() {
	c.answerWrittenOne.Do(func() { close(c.answerWritten) })
}

type selfRevocationBoundaryStore struct {
	*logoutReadAheadAckStore

	holdNextLookup atomic.Bool
	lookupStarted  chan struct{}
	releaseLookup  chan struct{}
}

func (s *selfRevocationBoundaryStore) Get(ctx context.Context, id [8]byte, lifetime time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	if s.holdNextLookup.CompareAndSwap(true, false) {
		close(s.lookupStarted)
		<-s.releaseLookup
	}
	return s.logoutReadAheadAckStore.Get(ctx, id, lifetime)
}

type selfRevocationConcurrentHandler struct {
	store             *selfRevocationBoundaryStore
	frames            *afterAnswerFrameConn
	counterStarted    chan struct{}
	releaseCounter    chan struct{}
	counterResultSent chan error
}

func (*selfRevocationConcurrentHandler) CanRunConcurrently(id uint32) bool {
	return id == tg.MessagesGetSearchCountersRequestTypeID
}

func (h *selfRevocationConcurrentHandler) OnMessage(c *Conn, req *Request) error {
	id, err := req.BodyBuffer().PeekID()
	if err != nil {
		return err
	}
	switch id {
	case tg.AuthLogOutRequestTypeID:
		h.store.user.Store(0)
		h.store.holdNextLookup.Store(true)
		err := c.SendResult(req, &tg.BoolTrue{})
		h.frames.markAnswerWritten()
		return err
	case tg.MessagesGetSearchCountersRequestTypeID:
		close(h.counterStarted)
		<-h.releaseCounter
		err := c.SendResult(req, &tg.BoolTrue{})
		h.counterResultSent <- err
		return err
	default:
		return c.SendErr(req, tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
	}
}

func TestRequestIsSelfRevocationForAccountResetAuthorization(t *testing.T) {
	t.Parallel()

	key := ackTestKey()
	keyID := AuthKeyIDInt64(key.ID)
	for _, tt := range []struct {
		name string
		hash int64
		wrap bool
		self bool
	}{
		{name: "current key", hash: keyID, self: true},
		{name: "other key", hash: keyID + 1},
		{name: "wrapped current key", hash: keyID, wrap: true, self: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var encoded bin.Buffer
			var request bin.Object = &tg.AccountResetAuthorizationRequest{Hash: tt.hash}
			if tt.wrap {
				request = &tg.InvokeWithLayerRequest{Layer: 233, Query: request}
			}
			if err := request.Encode(&encoded); err != nil {
				t.Fatalf("encode request: %v", err)
			}
			raw := encoded.Copy()
			body := &bin.Buffer{Buf: encoded.Copy()}
			if tt.wrap {
				var query peekIDObject
				if err := (&tg.InvokeWithLayerRequest{Query: &query}).Decode(body); err != nil {
					t.Fatalf("decode layer wrapper: %v", err)
				}
			}
			var decoded tg.AccountResetAuthorizationRequest
			if err := decoded.Decode(body); err != nil {
				t.Fatalf("decode account.resetAuthorization: %v", err)
			}

			req := &Request{
				AuthKeyID:    key.ID,
				Buf:          &bin.Buffer{Buf: raw},
				Body:         body,
				rpcTypeID:    tg.AccountResetAuthorizationRequestTypeID,
				rpcTypeIDSet: true,
			}
			if got := requestIsSelfRevocation(req); got != tt.self {
				t.Fatalf("requestIsSelfRevocation() = %t, want %t", got, tt.self)
			}
		})
	}
}

func TestFrameAfterSelfRevocationAnswerIsNotQueued(t *testing.T) {
	t.Parallel()
	for _, revocation := range []struct {
		name    string
		request func(crypto.AuthKey) bin.Encoder
	}{
		{name: "auth.logOut", request: func(crypto.AuthKey) bin.Encoder { return &tg.AuthLogOutRequest{} }},
		{name: "account.resetAuthorization", request: func(key crypto.AuthKey) bin.Encoder {
			return &tg.AccountResetAuthorizationRequest{Hash: key.IntID()}
		}},
	} {
		for _, tt := range []struct {
			name         string
			resendSameID bool
		}{
			{name: "same message ID", resendSameID: true},
			{name: "new message ID"},
		} {
			t.Run(revocation.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				// Created outside the bubble to run on the real clock: the fake one
				// cannot advance while the wait for the write boundary is spinning.
				stampCtx, cancelStamp := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancelStamp()
				synctest.Test(t, func(t *testing.T) {
					key := ackTestKey()
					store := &logoutReadAheadAckStore{key: key}
					store.user.Store(7)
					const logoutID int64 = 1 << 32
					resendID := logoutID + 4
					if tt.resendSameID {
						resendID = logoutID
					}
					resendRequest := bin.Encoder(&tg.HelpGetConfigRequest{})
					if tt.resendSameID {
						resendRequest = revocation.request(key)
					}
					frames := &afterAnswerFrameConn{
						heldEOFRegistrationFrameConn: newHeldEOFRegistrationFrameConn(
							ackTestFrame(t, key, logoutID, revocation.request(key)),
							ackTestFrame(t, key, resendID, resendRequest),
						),
						answerWritten:   make(chan struct{}),
						secondFrameRead: make(chan struct{}),
						secondFrameGate: make(chan struct{}),
					}
					deadlineCleanupPaused := make(chan struct{})
					var deadlineConn atomic.Pointer[Conn]
					var deadlineCleanupHeld atomic.Bool
					var allowSecondFrame sync.Once
					allowSecond := func() { allowSecondFrame.Do(func() { close(frames.secondFrameGate) }) }
					unlockDeadlineCleanup := func() {
						if deadlineCleanupHeld.CompareAndSwap(true, false) {
							deadlineConn.Load().activeRPCMu.Unlock()
						}
					}
					releaseLogout := make(chan struct{})
					var releaseLogoutOnce sync.Once
					release := func() { releaseLogoutOnce.Do(func() { close(releaseLogout) }) }
					t.Cleanup(func() {
						allowSecond()
						unlockDeadlineCleanup()
						release()
						frames.markAnswerWritten()
						frames.releaseEOF()
					})

					var revocationCalls, laterCalls atomic.Int32
					var laterUser atomic.Int64
					secondHandlerDone := make(chan struct{})
					dispatcher := NewDispatcher()
					revoke := func(c *Conn, req *Request) error {
						switch req.rpcTypeID {
						case tg.AuthLogOutRequestTypeID:
							var decoded tg.AuthLogOutRequest
							if err := decoded.Decode(req.BodyBuffer()); err != nil {
								return err
							}
						case tg.AccountResetAuthorizationRequestTypeID:
							var decoded tg.AccountResetAuthorizationRequest
							if err := decoded.Decode(req.BodyBuffer()); err != nil {
								return err
							}
						}
						if req.MsgID == logoutID {
							revocationCalls.Add(1)
							store.user.Store(0)
							frames.afterSuccessfulSend = func() {
								frames.markAnswerWritten()
								c.activeRPCMu.Lock()
								deadlineConn.Store(c)
								deadlineCleanupHeld.Store(true)
								close(deadlineCleanupPaused)
							}
							err := c.SendResult(req, &tg.BoolTrue{})
							frames.markAnswerWritten()
							<-releaseLogout
							return err
						}
						return nil
					}
					dispatcher.HandleFunc(tg.AuthLogOutRequestTypeID, revoke)
					dispatcher.HandleFunc(tg.AccountResetAuthorizationRequestTypeID, revoke)
					dispatcher.Fallback(HandlerFunc(func(c *Conn, req *Request) error {
						laterCalls.Add(1)
						laterUser.Store(req.UserID)
						close(secondHandlerDone)
						return c.SendErr(req, tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
					}))
					server := New(exchange.PrivateKey{}, 2, store, UnpackInvoke(dispatcher), nil)
					ctx := t.Context()
					served := make(chan error, 1)
					go func() {
						served <- server.serveConnModeWithDiagnostics(
							ctx, ctx, frames, netip.Addr{}, nil, nil, true, server.handler, nil,
						)
					}()

					select {
					case <-deadlineCleanupPaused:
					case <-time.After(5 * time.Second):
						t.Fatal("successful logout write did not pause in deadline cleanup")
					}
					conn := deadlineConn.Load()
					if conn == nil {
						t.Fatal("deadline cleanup did not capture the connection")
					}
					boundary := conn.lastUserRemovedResultAt.Load()
					for boundary == 0 && stampCtx.Err() == nil {
						runtime.Gosched()
						boundary = conn.lastUserRemovedResultAt.Load()
					}
					allowSecond()
					select {
					case <-frames.secondFrameRead:
					case <-time.After(5 * time.Second):
						t.Fatal("resend was not read during write-deadline cleanup")
					}
					frameAt := frames.secondFrameAt.Load()
					if boundary == 0 {
						t.Error("successful self-revocation write boundary was not captured before deadline cleanup")
					} else if frameAt == 0 || frameAt < boundary {
						t.Errorf("self-revocation boundary %d is after read-ahead frame time %d", boundary, frameAt)
					}
					unlockDeadlineCleanup()
					if server.Registry().TotalConns() != 1 {
						t.Fatalf("before releasing logout: registered sockets = %d, want 1", server.Registry().TotalConns())
					}
					// The handler holds the serve loop until the read-ahead goroutine has
					// queued this post-answer frame, so it arrives before the loop's next read.
					synctest.Wait()
					time.Sleep(time.Nanosecond)
					release()
					synctest.Wait()

					if frames.closed.Load() {
						t.Fatal("socket closed for a frame received after the logout answer")
					}
					if server.Registry().TotalConns() != 0 {
						t.Fatalf("registered sockets = %d, want the logged-out socket unregistered", server.Registry().TotalConns())
					}
					if revocationCalls.Load() != 1 {
						t.Fatalf("revocation handler ran %d times, want 1", revocationCalls.Load())
					}

					bodies := frames.sentBodies(t, key)
					var results []proto.Result
					for _, body := range bodies {
						var result proto.Result
						if err := result.Decode(&bin.Buffer{Buf: body}); err == nil && result.RequestMessageID == resendID {
							results = append(results, result)
						}
					}
					if tt.resendSameID {
						if laterCalls.Load() != 0 {
							t.Fatalf("same-ID resend ran the handler %d times, want 0 after the original call", laterCalls.Load())
						}
						if len(results) != 2 {
							t.Fatalf("same-ID resend got %d stored results, want 2", len(results))
						}
						for i, result := range results {
							var answer tg.BoolTrue
							if err := answer.Decode(&bin.Buffer{Buf: result.Result}); err != nil {
								t.Errorf("result %d is not the stored boolTrue answer: %v", i, err)
							}
						}
					} else {
						select {
						case <-secondHandlerDone:
						default:
							t.Fatal("new-ID frame was not dispatched")
						}
						if laterCalls.Load() != 1 || laterUser.Load() != 0 {
							t.Fatalf("new-ID handler calls/user = %d/%d, want 1/0", laterCalls.Load(), laterUser.Load())
						}
						if len(results) != 1 {
							t.Fatalf("new-ID request got %d results, want one", len(results))
						}
						var answer mt.RPCError
						if err := answer.Decode(&bin.Buffer{Buf: results[0].Result}); err != nil {
							t.Fatalf("decode unregistered-key result: %v", err)
						}
						if answer.ErrorCode != 401 || answer.ErrorMessage != "AUTH_KEY_UNREGISTERED" {
							t.Fatalf("new-ID result = (%d, %q), want (401, AUTH_KEY_UNREGISTERED)", answer.ErrorCode, answer.ErrorMessage)
						}
					}

					frames.releaseEOF()
					if err := <-served; !errors.Is(err, io.EOF) {
						t.Fatalf("ServeConn = %v, want io.EOF after releasing the scripted connection", err)
					}
				})
			})
		}
	}
}

// The client can get the answer, and send its next frame, before the write call
// returns on the server. That frame was not queued behind the revocation.
func TestFrameReadBeforeAnswerWriteReturnsIsNotQueued(t *testing.T) {
	t.Parallel()
	for name, resendSameID := range map[string]bool{"same message ID": true, "new message ID": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				store := &logoutReadAheadAckStore{key: key}
				store.user.Store(7)
				const logoutID int64 = 1 << 32
				resendID := logoutID
				var resend bin.Encoder = &tg.AuthLogOutRequest{}
				if !resendSameID {
					resendID, resend = logoutID+4, &tg.HelpGetConfigRequest{}
				}
				frames := &afterAnswerFrameConn{
					heldEOFRegistrationFrameConn: newHeldEOFRegistrationFrameConn(
						ackTestFrame(t, key, logoutID, &tg.AuthLogOutRequest{}),
						ackTestFrame(t, key, resendID, resend),
					),
					answerWritten:   make(chan struct{}),
					secondFrameRead: make(chan struct{}),
				}
				var logOuts, laterCalls atomic.Int32
				dispatcher := NewDispatcher()
				dispatcher.HandleFunc(tg.AuthLogOutRequestTypeID, func(c *Conn, req *Request) error {
					logOuts.Add(1)
					store.user.Store(0)
					frames.afterSuccessfulSend = func() {
						// The fake clock orders the write's start, the frame's
						// receipt and the write's return.
						time.Sleep(time.Nanosecond)
						frames.markAnswerWritten()
						<-frames.secondFrameRead
						time.Sleep(time.Nanosecond)
					}
					return c.SendResult(req, &tg.BoolTrue{})
				})
				dispatcher.Fallback(HandlerFunc(func(c *Conn, req *Request) error {
					laterCalls.Add(1)
					return c.SendErr(req, tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
				}))
				server := New(exchange.PrivateKey{}, 2, store, UnpackInvoke(dispatcher), nil)
				served := make(chan error, 1)
				go func() {
					served <- server.serveConnModeWithDiagnostics(
						t.Context(), t.Context(), frames, netip.Addr{}, nil, nil, true, server.handler, nil,
					)
				}()
				time.Sleep(time.Second)
				synctest.Wait()

				if frames.closed.Load() {
					t.Error("socket closed for a frame sent in answer to the logout result")
				}
				answers := 0
				for _, body := range frames.sentBodies(t, key) {
					var result proto.Result
					if result.Decode(&bin.Buffer{Buf: body}) == nil && result.RequestMessageID == resendID {
						answers++
					}
				}
				// The same ID gets the logOut's answer again; a new one gets its own.
				wantAnswers, wantLater := 1, int32(1)
				if resendSameID {
					wantAnswers, wantLater = 2, 0
				}
				if answers != wantAnswers || laterCalls.Load() != wantLater || logOuts.Load() != 1 {
					t.Errorf("answers = %d, later calls = %d, logOuts = %d, want %d, %d, 1",
						answers, laterCalls.Load(), logOuts.Load(), wantAnswers, wantLater)
				}

				frames.releaseEOF()
				if err := <-served; !errors.Is(err, io.EOF) {
					t.Errorf("serve = %v, want io.EOF", err)
				}
			})
		})
	}
}

// blockedWriteFrameConn holds a Send before it writes anything, as a transport
// waiting for a write lock does, or between the two writes of its message.
type blockedWriteFrameConn struct {
	*afterAnswerFrameConn

	beforeWrite  func()
	lengthIsSent bool
	atWrite      func()
}

func (c *blockedWriteFrameConn) watchWrites(hook func(), _ bool) bool {
	c.atWrite = hook
	return true
}

func (c *blockedWriteFrameConn) Send(ctx context.Context, b *bin.Buffer) error {
	started := func() {
		if c.atWrite != nil {
			c.atWrite()
		}
	}
	wait := c.beforeWrite
	c.beforeWrite = nil
	if wait != nil {
		if c.lengthIsSent {
			started()
			time.Sleep(time.Nanosecond)
		}
		wait()
	}
	started()
	return c.afterAnswerFrameConn.Send(ctx, b)
}

// A frame received before the last write of the answer starts cannot have been
// sent in reply to it, so it stays behind the revocation.
func TestFrameReadBeforeAnswerWriteStartsIsQueued(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct{ resendSameID, lengthIsSent bool }{
		"same message ID":                     {resendSameID: true},
		"new message ID":                      {},
		"same message ID, before the payload": {resendSameID: true, lengthIsSent: true},
		"new message ID, before the payload":  {lengthIsSent: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				store := &logoutReadAheadAckStore{key: key}
				store.user.Store(7)
				const logoutID int64 = 1 << 32
				resendID := logoutID
				var resend bin.Encoder = &tg.AuthLogOutRequest{}
				if !test.resendSameID {
					resendID, resend = logoutID+4, &tg.HelpGetConfigRequest{}
				}
				frames := &blockedWriteFrameConn{lengthIsSent: test.lengthIsSent, afterAnswerFrameConn: &afterAnswerFrameConn{
					heldEOFRegistrationFrameConn: newHeldEOFRegistrationFrameConn(
						ackTestFrame(t, key, logoutID, &tg.AuthLogOutRequest{}),
						ackTestFrame(t, key, resendID, resend),
					),
					answerWritten:   make(chan struct{}),
					secondFrameRead: make(chan struct{}),
				}}
				var later atomic.Int32
				dispatcher := NewDispatcher()
				dispatcher.HandleFunc(tg.AuthLogOutRequestTypeID, func(c *Conn, req *Request) error {
					store.user.Store(0)
					frames.beforeWrite = func() {
						// Deliver the second frame while the client cannot have the answer.
						time.Sleep(time.Nanosecond)
						frames.markAnswerWritten()
						<-frames.secondFrameRead
						time.Sleep(time.Nanosecond)
					}
					return c.SendResult(req, &tg.BoolTrue{})
				})
				dispatcher.Fallback(HandlerFunc(func(c *Conn, req *Request) error {
					later.Add(1)
					return c.SendErr(req, tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
				}))
				server := New(exchange.PrivateKey{}, 2, store, UnpackInvoke(dispatcher), nil)
				served := make(chan error, 1)
				go func() {
					served <- server.serveConnModeWithDiagnostics(
						t.Context(), t.Context(), frames, netip.Addr{}, nil, nil, true, server.handler, nil,
					)
				}()
				time.Sleep(time.Second)
				synctest.Wait()

				if !frames.closed.Load() {
					t.Error("socket kept for a frame received before the logout answer was written")
				}
				answers := 0
				for _, body := range frames.sentBodies(t, key) {
					var result proto.Result
					if result.Decode(&bin.Buffer{Buf: body}) == nil && result.RequestMessageID == resendID {
						answers++
					}
				}
				wantAnswers := 0
				if test.resendSameID {
					wantAnswers = 1 // the logOut's own answer
				}
				if answers != wantAnswers || later.Load() != 0 {
					t.Errorf("answers = %d, later calls = %d, want %d and 0", answers, later.Load(), wantAnswers)
				}

				frames.releaseEOF()
				if err := <-served; err != nil {
					t.Errorf("serve = %v, want nil", err)
				}
			})
		})
	}
}

func TestFrameBetweenLogoutAnswersUsesFirstBoundary(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name         string
		resendSameID bool
		firstFails   bool
	}{
		{name: "same message ID", resendSameID: true},
		{name: "new message ID"},
		{name: "new message ID after failed logout", firstFails: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				store := &logoutReadAheadAckStore{key: key}
				store.user.Store(7)
				const logoutID int64 = 1 << 32
				secondLogoutID := logoutID + 4
				containerID := logoutID + 8
				resendID := containerID + 4
				var resend bin.Encoder = &tg.HelpGetConfigRequest{}
				if tt.resendSameID {
					resendID = logoutID
					resend = &tg.AuthLogOutRequest{}
				}
				firstBody := encodeDispatchTestBody(t, &tg.AuthLogOutRequest{})
				secondBody := encodeDispatchTestBody(t, &tg.AuthLogOutRequest{})
				container := &proto.MessageContainer{Messages: []proto.Message{
					{ID: logoutID, SeqNo: 1, Bytes: len(firstBody), Body: firstBody},
					{ID: secondLogoutID, SeqNo: 3, Bytes: len(secondBody), Body: secondBody},
				}}
				frames := &afterAnswerFrameConn{
					heldEOFRegistrationFrameConn: newHeldEOFRegistrationFrameConn(
						ackTestFrame(t, key, containerID, container),
						ackTestFrame(t, key, resendID, resend),
					),
					answerWritten:   make(chan struct{}),
					secondFrameRead: make(chan struct{}),
				}
				releaseFirst := make(chan struct{})
				var releaseOnce sync.Once
				release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
				t.Cleanup(func() {
					release()
					frames.markAnswerWritten()
					frames.releaseEOF()
				})

				var firstCalls, secondCalls, laterCalls atomic.Int32
				var laterUser atomic.Int64
				dispatcher := NewDispatcher()
				dispatcher.HandleFunc(tg.AuthLogOutRequestTypeID, func(c *Conn, req *Request) error {
					switch req.MsgID {
					case logoutID:
						firstCalls.Add(1)
						var err error
						if tt.firstFails {
							err = c.SendErr(req, tgerr.New(400, "LOGOUT_FAILED"))
						} else {
							store.user.Store(0)
							err = c.SendResult(req, &tg.BoolTrue{})
						}
						frames.markAnswerWritten()
						<-releaseFirst
						return err
					case secondLogoutID:
						secondCalls.Add(1)
						store.user.Store(0)
						return c.SendResult(req, &tg.BoolTrue{})
					default:
						return c.SendErr(req, tgerr.New(400, "UNEXPECTED_LOGOUT_ID"))
					}
				})
				dispatcher.Fallback(HandlerFunc(func(c *Conn, req *Request) error {
					laterCalls.Add(1)
					laterUser.Store(req.UserID)
					return c.SendErr(req, tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
				}))
				server := New(exchange.PrivateKey{}, 2, store, UnpackInvoke(dispatcher), nil)
				ctx := t.Context()
				served := make(chan error, 1)
				go func() {
					served <- server.serveConnModeWithDiagnostics(
						ctx, ctx, frames, netip.Addr{}, nil, nil, true, server.handler, nil,
					)
				}()

				synctest.Wait()
				select {
				case <-frames.secondFrameRead:
				case <-time.After(5 * time.Second):
					t.Fatal("resend was not read between the logout answers")
				}
				if firstCalls.Load() != 1 || secondCalls.Load() != 0 {
					t.Fatalf("before releasing first logout: handler calls = %d/%d, want 1/0", firstCalls.Load(), secondCalls.Load())
				}
				// Keep the read timestamp strictly between the two logout answers.
				time.Sleep(time.Nanosecond)
				release()
				synctest.Wait()

				if got := frames.closed.Load(); got != tt.firstFails {
					t.Fatalf("socket closed after the frame between logout answers = %t, want %t", got, tt.firstFails)
				}
				if server.Registry().TotalConns() != 0 {
					t.Fatalf("registered sockets = %d, want the logged-out socket unregistered", server.Registry().TotalConns())
				}
				if firstCalls.Load() != 1 || secondCalls.Load() != 1 {
					t.Fatalf("logout handler calls = %d/%d, want 1/1", firstCalls.Load(), secondCalls.Load())
				}

				bodies := frames.sentBodies(t, key)
				var failedLogoutResults, resendResults, secondLogoutResults []proto.Result
				for _, body := range bodies {
					var result proto.Result
					if err := result.Decode(&bin.Buffer{Buf: body}); err != nil {
						continue
					}
					switch result.RequestMessageID {
					case logoutID:
						if tt.resendSameID {
							resendResults = append(resendResults, result)
						} else {
							failedLogoutResults = append(failedLogoutResults, result)
						}
					case resendID:
						resendResults = append(resendResults, result)
					case secondLogoutID:
						secondLogoutResults = append(secondLogoutResults, result)
					}
				}
				if len(secondLogoutResults) != 1 {
					t.Fatalf("second no-op logout got %d results, want one", len(secondLogoutResults))
				}
				switch {
				case tt.firstFails:
					if len(failedLogoutResults) != 1 {
						t.Fatalf("failed first logout got %d results, want one", len(failedLogoutResults))
					}
					var failure mt.RPCError
					if err := failure.Decode(&bin.Buffer{Buf: failedLogoutResults[0].Result}); err != nil {
						t.Fatalf("decode failed first logout result: %v", err)
					}
					if failure.ErrorCode != 400 || failure.ErrorMessage != "LOGOUT_FAILED" {
						t.Fatalf("first logout result = (%d, %q), want (400, LOGOUT_FAILED)", failure.ErrorCode, failure.ErrorMessage)
					}
					if laterCalls.Load() != 0 {
						t.Fatalf("frame between failed and successful logout ran the handler %d times, want none", laterCalls.Load())
					}
					if len(resendResults) != 0 || hasAckMessageID(t, frames.registrationTestFrameConn, key, resendID) {
						t.Fatalf("frame between failed and successful logout got %d RPC results or an ACK", len(resendResults))
					}
				case tt.resendSameID:
					if laterCalls.Load() != 0 {
						t.Fatalf("same-ID resend ran the fallback %d times, want 0", laterCalls.Load())
					}
					if len(resendResults) != 2 {
						t.Fatalf("same-ID resend got %d stored results, want 2", len(resendResults))
					}
				default:
					if laterCalls.Load() != 1 || laterUser.Load() != 0 {
						t.Fatalf("new-ID handler calls/user = %d/%d, want 1/0", laterCalls.Load(), laterUser.Load())
					}
					if len(resendResults) != 1 {
						t.Fatalf("new-ID request got %d results, want one", len(resendResults))
					}
					var answer mt.RPCError
					if err := answer.Decode(&bin.Buffer{Buf: resendResults[0].Result}); err != nil {
						t.Fatalf("decode unregistered-key result: %v", err)
					}
					if answer.ErrorCode != 401 || answer.ErrorMessage != "AUTH_KEY_UNREGISTERED" {
						t.Fatalf("new-ID result = (%d, %q), want (401, AUTH_KEY_UNREGISTERED)", answer.ErrorCode, answer.ErrorMessage)
					}
				}

				frames.releaseEOF()
				err := <-served
				switch {
				case tt.firstFails && err != nil:
					t.Fatalf("ServeConn = %v, want a silent close after the pre-revocation frame", err)
				case !tt.firstFails && !errors.Is(err, io.EOF):
					t.Fatalf("ServeConn = %v, want io.EOF after releasing the scripted connection", err)
				}
			})
		})
	}
}

func TestFrameAfterSelfRevocationIgnoresLaterConcurrentResult(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name         string
		resendSameID bool
	}{
		{name: "same message ID", resendSameID: true},
		{name: "new message ID"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				store := &selfRevocationBoundaryStore{
					logoutReadAheadAckStore: &logoutReadAheadAckStore{key: key},
					lookupStarted:           make(chan struct{}),
					releaseLookup:           make(chan struct{}),
				}
				store.user.Store(7)
				const logoutID int64 = 1 << 32
				counterID := logoutID + 4
				containerID := logoutID + 8
				resendID := containerID + 4
				resendRequest := bin.Encoder(&tg.HelpGetConfigRequest{})
				if tt.resendSameID {
					resendID = logoutID
					resendRequest = &tg.AuthLogOutRequest{}
				}
				logoutBody := encodeDispatchTestBody(t, &tg.AuthLogOutRequest{})
				counterBody := encodeDispatchTestBody(t, &tg.MessagesGetSearchCountersRequest{Peer: &tg.InputPeerEmpty{}})
				container := &proto.MessageContainer{Messages: []proto.Message{
					{ID: logoutID, SeqNo: 1, Bytes: len(logoutBody), Body: logoutBody},
					{ID: counterID, SeqNo: 3, Bytes: len(counterBody), Body: counterBody},
				}}
				frames := &afterAnswerFrameConn{
					heldEOFRegistrationFrameConn: newHeldEOFRegistrationFrameConn(
						ackTestFrame(t, key, containerID, container),
						ackTestFrame(t, key, resendID, resendRequest),
					),
					answerWritten:   make(chan struct{}),
					secondFrameRead: make(chan struct{}),
				}
				handler := &selfRevocationConcurrentHandler{
					store:             store,
					frames:            frames,
					counterStarted:    make(chan struct{}),
					releaseCounter:    make(chan struct{}),
					counterResultSent: make(chan error, 1),
				}
				var releaseLookupOnce sync.Once
				releaseLookup := func() { releaseLookupOnce.Do(func() { close(store.releaseLookup) }) }
				var releaseCounterOnce sync.Once
				releaseCounter := func() { releaseCounterOnce.Do(func() { close(handler.releaseCounter) }) }
				t.Cleanup(func() {
					releaseCounter()
					releaseLookup()
					frames.markAnswerWritten()
					frames.releaseEOF()
				})

				server := New(exchange.PrivateKey{}, 2, store, handler, nil)
				ctx := t.Context()
				served := make(chan error, 1)
				go func() {
					served <- server.serveConnModeWithDiagnostics(
						ctx, ctx, frames, netip.Addr{}, nil, nil, true, handler, nil,
					)
				}()

				select {
				case <-handler.counterStarted:
				case <-time.After(5 * time.Second):
					t.Fatal("container counter RPC was not dispatched concurrently")
				}
				select {
				case <-frames.secondFrameRead:
				case <-time.After(5 * time.Second):
					t.Fatal("post-answer frame was not read ahead")
				}
				select {
				case <-store.lookupStarted:
				case <-time.After(5 * time.Second):
					t.Fatal("post-answer auth-key lookup did not reach its gate")
				}

				// Hold the frame after its receipt timestamp was captured, then let a
				// later concurrent RPC write its response before dispatch resumes.
				time.Sleep(time.Nanosecond)
				releaseCounter()
				select {
				case err := <-handler.counterResultSent:
					if err != nil {
						t.Fatalf("send concurrent RPC result: %v", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("concurrent RPC result was not sent")
				}
				releaseLookup()
				synctest.Wait()

				if frames.closed.Load() {
					t.Fatal("socket closed because a later concurrent result replaced the logout answer boundary")
				}
				if server.Registry().TotalConns() != 0 {
					t.Fatalf("registered sockets = %d, want the logged-out socket unregistered", server.Registry().TotalConns())
				}
				bodies := frames.sentBodies(t, key)
				var results []proto.Result
				for _, body := range bodies {
					var result proto.Result
					if err := result.Decode(&bin.Buffer{Buf: body}); err == nil && result.RequestMessageID == resendID {
						results = append(results, result)
					}
				}
				if tt.resendSameID {
					if len(results) != 2 {
						t.Fatalf("same-ID resend got %d stored results, want 2", len(results))
					}
					for i, result := range results {
						var answer tg.BoolTrue
						if err := answer.Decode(&bin.Buffer{Buf: result.Result}); err != nil {
							t.Errorf("result %d is not the stored boolTrue answer: %v", i, err)
						}
					}
				} else {
					if len(results) != 1 {
						t.Fatalf("new-ID request got %d results, want one", len(results))
					}
					var answer mt.RPCError
					if err := answer.Decode(&bin.Buffer{Buf: results[0].Result}); err != nil {
						t.Fatalf("decode unregistered-key result: %v", err)
					}
					if answer.ErrorCode != 401 || answer.ErrorMessage != "AUTH_KEY_UNREGISTERED" {
						t.Fatalf("new-ID result = (%d, %q), want (401, AUTH_KEY_UNREGISTERED)", answer.ErrorCode, answer.ErrorMessage)
					}
				}

				frames.releaseEOF()
				if err := <-served; !errors.Is(err, io.EOF) {
					t.Fatalf("ServeConn = %v, want io.EOF after releasing the scripted connection", err)
				}
			})
		})
	}
}

// pendingLoginBoundaryStore stages a pending login on demand and holds the
// lease acquisition that follows it.
type pendingLoginBoundaryStore struct {
	*logoutReadAheadAckStore

	staged         atomic.Bool
	startedAt      time.Time
	leaseRequested chan struct{}
	releaseLease   chan struct{}
}

func (s *pendingLoginBoundaryStore) Get(ctx context.Context, id [8]byte, lifetime time.Duration) (crypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	key, user, provisional, pending, ok, err := s.logoutReadAheadAckStore.Get(ctx, id, lifetime)
	if s.staged.Load() {
		pending = PendingLogin{UserID: 7, StartedAt: s.startedAt, Remaining: time.Minute}
	}
	return key, user, provisional, pending, ok, err
}

func (s *pendingLoginBoundaryStore) TryAcquireLimitLease(context.Context, int64, string, int, time.Duration) (*store.LimitLease, *store.RateLimitResult, error) {
	close(s.leaseRequested)
	<-s.releaseLease
	return &store.LimitLease{}, nil, nil
}

func (*pendingLoginBoundaryStore) RenewLimitLease(context.Context, *store.LimitLease, time.Duration) error {
	return nil
}

func (*pendingLoginBoundaryStore) ReleaseLimitLease(context.Context, *store.LimitLease) error {
	return nil
}

func TestFrameAroundPasswordNeededAnswer(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name         string
		signIn       bin.Encoder
		beforeAnswer bool
	}{
		{name: "after the answer", signIn: &tg.AuthSignInRequest{}},
		{name: "after a wrapped request's answer", signIn: &tg.InvokeWithLayerRequest{Layer: 228, Query: &tg.AuthSignInRequest{}}},
		{name: "before the answer", signIn: &tg.AuthSignInRequest{}, beforeAnswer: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				keys := &pendingLoginBoundaryStore{
					logoutReadAheadAckStore: &logoutReadAheadAckStore{key: key},
					startedAt:               time.Now(),
					leaseRequested:          make(chan struct{}),
					releaseLease:            make(chan struct{}),
				}
				keys.user.Store(7)
				frames := &afterAnswerFrameConn{
					heldEOFRegistrationFrameConn: newHeldEOFRegistrationFrameConn(
						ackTestFrame(t, key, 1<<32, tt.signIn),
						ackTestFrame(t, key, 2<<32, &tg.AccountGetPasswordRequest{}),
					),
					answerWritten:   make(chan struct{}),
					secondFrameRead: make(chan struct{}),
				}
				var passwordCalls, passwordUser atomic.Int64
				dispatcher := NewDispatcher()
				dispatcher.HandleFunc(tg.AuthSignInRequestTypeID, func(c *Conn, req *Request) error {
					keys.user.Store(0)
					keys.staged.Store(true)
					c.MarkPendingLogin(keys.startedAt, time.Minute)
					if tt.beforeAnswer {
						frames.markAnswerWritten()
						<-frames.secondFrameRead
						time.Sleep(time.Nanosecond)
					}
					err := c.SendErr(req, tgerr.New(401, "SESSION_PASSWORD_NEEDED"))
					time.Sleep(time.Nanosecond)
					frames.markAnswerWritten()
					return err
				})
				dispatcher.HandleFunc(tg.AccountGetPasswordRequestTypeID, func(c *Conn, req *Request) error {
					passwordCalls.Add(1)
					passwordUser.Store(req.UserID)
					return c.SendResult(req, &tg.BoolTrue{})
				})
				server := New(exchange.PrivateKey{}, 2, keys, UnpackInvoke(dispatcher), nil)
				served := make(chan error, 1)
				go func() {
					served <- server.serveConnModeWithDiagnostics(
						t.Context(), t.Context(), frames, netip.Addr{}, nil, nil, true, server.handler, nil,
					)
				}()

				<-keys.leaseRequested
				<-frames.secondFrameRead
				// The loop's next read must start after the frame arrived.
				time.Sleep(time.Nanosecond)
				close(keys.releaseLease)
				synctest.Wait()

				wantCalls := int64(1)
				if tt.beforeAnswer {
					wantCalls = 0
				}
				if got := passwordCalls.Load(); got != wantCalls {
					t.Errorf("account.getPassword ran %d times, want %d", got, wantCalls)
				}
				if got := passwordUser.Load(); got != 0 {
					t.Errorf("account.getPassword ran as user %d, want no user", got)
				}
				if got := frames.closed.Load(); got != tt.beforeAnswer {
					t.Errorf("socket closed = %t, want %t", got, tt.beforeAnswer)
				}
				if got := server.Registry().TotalConns(); got != 0 {
					t.Errorf("registered sockets = %d, want 0", got)
				}

				frames.releaseEOF()
				if err := <-served; err != nil && !errors.Is(err, io.EOF) {
					t.Errorf("serve = %v", err)
				}
			})
		})
	}
}

// blockedTouchStore holds the serve loop between a reply and its next read.
type blockedTouchStore struct {
	*logoutReadAheadAckStore

	release chan struct{}
}

func (s *blockedTouchStore) Touch(context.Context, [8]byte) error {
	<-s.release
	return nil
}

// Another connection can remove the key's user while the serve loop is still
// finishing an answered request. A frame received after that answer was written
// is dispatched with no user; one received before it was queued behind it.
func TestFrameBoundaryIsTheSerialReplyWrite(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		first       bin.Encoder
		beforeReply bool // the frame arrives while the first request still runs
		ackBetween  bool // a msgs_ack, which gets no answer, arrives first
		wantClosed  bool
	}{
		{name: "after an rpc_result", first: &tg.HelpGetConfigRequest{}},
		{name: "after an rpc_result and a msgs_ack", first: &tg.HelpGetConfigRequest{}, ackBetween: true},
		{name: "after a pong", first: &mt.PingRequest{PingID: 1}},
		{name: "before the rpc_result", first: &tg.HelpGetConfigRequest{}, beforeReply: true, wantClosed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const firstID, ackID, nextID = 1 << 32, 2 << 32, 3 << 32
				store := &blockedTouchStore{
					logoutReadAheadAckStore: &logoutReadAheadAckStore{key: ackTestKey()},
					release:                 make(chan struct{}),
				}
				store.user.Store(7)
				reply := make(chan struct{})
				if !tt.beforeReply {
					close(reply)
				}
				var nextCalls atomic.Int32
				var nextUser atomic.Int64
				s := serveStoreHoldRelease(t, store.key, store, HandlerFunc(func(c *Conn, req *Request) error {
					switch req.MsgID {
					case firstID:
						<-reply
					case nextID:
						nextCalls.Add(1)
						nextUser.Store(req.UserID)
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}))

				s.send(firstID, tt.first)
				time.Sleep(time.Nanosecond)
				if tt.ackBetween {
					s.send(ackID, &mt.MsgsAck{MsgIDs: []int64{1}})
				}
				// Another connection unbinds the key; no eviction reaches this one.
				store.user.Store(0)
				s.send(nextID, &tg.HelpGetConfigRequest{})
				time.Sleep(time.Nanosecond)
				if tt.beforeReply {
					close(reply)
					synctest.Wait()
				}
				close(store.release)
				synctest.Wait()

				if got := s.wire.closed.Load(); got != tt.wantClosed {
					t.Errorf("socket closed = %t, want %t", got, tt.wantClosed)
				}
				close(s.wire.in)
				err := <-s.served
				if tt.wantClosed {
					if err != nil {
						t.Errorf("serve = %v, want a silent close", err)
					}
					if got := nextCalls.Load(); got != 0 {
						t.Errorf("queued frame ran %d times, want 0", got)
					}
					return
				}
				if !isClientCloseError(err) {
					t.Errorf("serve = %v, want clean EOF", err)
				}
				if got, user := nextCalls.Load(), nextUser.Load(); got != 1 || user != 0 {
					t.Errorf("next frame calls/user = %d/%d, want 1/0", got, user)
				}
			})
		})
	}
}

// slowAnswerConn holds the Send of the first answer, the socket's second message
// after new_session_created: before its write starts, as a transport waiting for
// a lock does, or after the message is delivered.
type slowAnswerConn struct {
	*queuedFrameConn

	holdReturn    bool
	held, release chan struct{}
	shut          chan struct{} // closed by the first Close
	shutOnce      sync.Once
	atWrite       func()
	sends         atomic.Int32
}

func (c *slowAnswerConn) Close() error {
	c.shutOnce.Do(func() { close(c.shut) })
	return c.queuedFrameConn.Close()
}

func (c *slowAnswerConn) watchWrites(hook func(), _ bool) bool {
	c.atWrite = hook
	return true
}

func (c *slowAnswerConn) Send(ctx context.Context, b *bin.Buffer) error {
	answer := c.sends.Add(1) == 2
	if answer && !c.holdReturn {
		close(c.held)
		<-c.release
	}
	if c.atWrite != nil {
		c.atWrite()
	}
	err := c.queuedFrameConn.Send(ctx, b)
	if answer && c.holdReturn {
		close(c.held)
		<-c.release
	}
	return err
}

// The client can have an answer, and send its next frame, before the Send that
// wrote it returns. That frame is not queued behind the answer; one received
// before the write starts is. This runs on the real clock: a synctest bubble
// cannot advance time while the reader's ACK waits for writeMu.
func TestFrameBoundaryIsTheSerialReplyWriteStart(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		first      bin.Encoder
		holdReturn bool
		wantClosed bool
	}{
		{name: "after an rpc_result, before Send returns", first: &tg.HelpGetConfigRequest{}, holdReturn: true},
		{name: "after a pong, before Send returns", first: &mt.PingRequest{PingID: 1}, holdReturn: true},
		{name: "before the rpc_result is written", first: &tg.HelpGetConfigRequest{}, wantClosed: true},
		{name: "before the pong is written", first: &mt.PingRequest{PingID: 1}, wantClosed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			const firstID, nextID, ackID = 1 << 32, 2 << 32, 3 << 32
			key := ackTestKey()
			store := &logoutReadAheadAckStore{key: key}
			store.user.Store(7)
			wire := &slowAnswerConn{
				queuedFrameConn: &queuedFrameConn{registrationTestFrameConn: newRegistrationTestFrameConn(), in: make(chan []byte)},
				holdReturn:      tt.holdReturn,
				held:            make(chan struct{}),
				release:         make(chan struct{}),
				shut:            make(chan struct{}),
			}
			ran := make(chan int64, 1) // the user the next frame ran as
			server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
				err := c.SendResult(req, &tg.BoolTrue{})
				if req.MsgID == nextID {
					if err != nil {
						t.Errorf("answer the next frame: %v", err)
					}
					ran <- req.UserID // answered on a socket that was still open
				}
				return err
			}), nil)
			served := make(chan error, 1)
			go func() {
				served <- server.serveConnModeWithDiagnostics(
					t.Context(), t.Context(), wire, netip.Addr{}, nil, nil, true, server.handler, nil,
				)
			}()

			wire.in <- ackTestFrame(t, key, firstID, tt.first)
			<-wire.held
			// Another connection unbinds the key; no eviction reaches this one.
			store.user.Store(0)
			wire.in <- ackTestFrame(t, key, nextID, &tg.HelpGetConfigRequest{})
			// The reader takes this only once it has stamped the frame above.
			wire.in <- ackTestFrame(t, key, ackID, &mt.MsgsAck{MsgIDs: []int64{1}})
			close(wire.release)

			if tt.wantClosed {
				close(wire.in)
				if err := <-served; err != nil {
					t.Errorf("serve = %v, want a silent close", err)
				}
				if !wire.closed.Load() {
					t.Error("socket kept for a frame received before the answer was written")
				}
				if len(ran) != 0 {
					t.Error("queued frame ran")
				}
				return
			}
			select {
			case user := <-ran:
				if user != 0 {
					t.Errorf("next frame ran as user %d, want no user", user)
				}
				if wire.closed.Load() {
					t.Error("socket closed for a frame sent after the answer was delivered")
				}
			case <-wire.shut:
				t.Error("socket closed for a frame sent after the answer was delivered")
			}
			close(wire.in)
			// The end of input can race the request's cleanup.
			if err := <-served; err != nil {
				t.Logf("serve after the input ended: %v", err)
			}
		})
	}
}

// An answer stalls partway through its write when the peer is not reading. The
// client cannot act on it before its last byte, so a frame received meanwhile
// is queued behind it, and does not run once the key lost its user: to the
// answered request itself, or to another connection meanwhile.
func TestFrameReadWhileAnswerWriteStallsIsQueued(t *testing.T) {
	t.Parallel()
	for name, first := range map[string]bin.Encoder{
		"logOut":     &tg.AuthLogOutRequest{},
		"rpc_result": &tg.HelpGetNearestDCRequest{},
		"pong":       &mt.PingRequest{PingID: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testFrameReadWhileAnswerWriteStalls(t, first)
		})
	}
}

func testFrameReadWhileAnswerWriteStalls(t *testing.T, first bin.Encoder) {
	t.Helper()
	const firstID, nextID, ackID = 1 << 32, 2 << 32, 3 << 32
	key := ackTestKey()
	store := &logoutReadAheadAckStore{key: key}
	store.user.Store(7)
	var later atomic.Int32
	dispatcher := NewDispatcher()
	dispatcher.HandleFunc(tg.AuthLogOutRequestTypeID, func(c *Conn, req *Request) error {
		store.user.Store(0)
		return c.SendResult(req, &tg.BoolTrue{})
	})
	dispatcher.Fallback(HandlerFunc(func(c *Conn, req *Request) error {
		if req.MsgID == nextID {
			later.Add(1)
		}
		return c.SendResult(req, &tg.BoolTrue{})
	}))
	server := New(exchange.PrivateKey{}, 2, store, UnpackInvoke(dispatcher), nil)

	client, serverSide := net.Pipe()
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close client: %v", err)
		}
	})
	if err := client.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	served := make(chan error, 1)
	go func() {
		conn, err := server.detectCodec(serverSide)
		if err != nil {
			served <- err
			return
		}
		served <- server.serveConnModeWithDiagnostics(
			t.Context(), t.Context(), conn, netip.Addr{}, nil, nil, true, server.handler, nil,
		)
	}()
	send := func(msgID int64, body bin.Encoder) {
		t.Helper()
		if err := (codec.Intermediate{}).Write(client, &bin.Buffer{Buf: ackTestFrame(t, key, msgID, body)}); err != nil {
			t.Fatalf("send %d: %v", msgID, err)
		}
	}
	if _, err := client.Write(codec.IntermediateClientStart[:]); err != nil {
		t.Fatalf("send codec tag: %v", err)
	}
	send(firstID, first)
	var created bin.Buffer
	if err := (codec.Intermediate{}).Read(client, &created); err != nil {
		t.Fatalf("read new_session_created: %v", err)
	}

	// Take the answer's length and the first byte of its payload, then stop.
	var head [5]byte
	if _, err := io.ReadFull(client, head[:]); err != nil {
		t.Fatalf("read the start of the answer: %v", err)
	}
	// Another connection unbinds the key, if the request did not; no eviction
	// reaches this one.
	store.user.Store(0)
	send(nextID, &tg.HelpGetConfigRequest{})
	// The reader takes this only once it has stamped the frame above.
	send(ackID, &mt.MsgsAck{MsgIDs: []int64{1}})
	if _, err := io.ReadFull(client, make([]byte, binary.LittleEndian.Uint32(head[:4])-1)); err != nil {
		t.Fatalf("read the rest of the answer: %v", err)
	}

	cipher := crypto.NewClientCipher(crypto.DefaultRand())
	for {
		var b bin.Buffer
		if err := (codec.Intermediate{}).Read(client, &b); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("read after the answer: %v, want the socket closed", err)
			}
			break
		}
		message, err := cipher.DecryptFromBuffer(key, &b)
		if err != nil {
			t.Fatalf("decrypt server frame: %v", err)
		}
		var result proto.Result
		if result.Decode(&bin.Buffer{Buf: message.Data()}) == nil && result.RequestMessageID == nextID {
			t.Fatal("the frame received during the stalled write was answered")
		}
	}
	if err := <-served; err != nil {
		t.Errorf("serve = %v, want a silent close", err)
	}
	if got := later.Load(); got != 0 {
		t.Errorf("queued frame ran %d times, want 0", got)
	}
}

// heldReturnConn delivers the last byte of the second split write, which ends
// the logOut answer, and then holds that Write.
type heldReturnConn struct {
	net.Conn

	single  atomic.Int32
	release chan struct{}
}

func (c *heldReturnConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if len(p) == 1 && c.single.Add(1) == 2 {
		<-c.release
	}
	return n, err
}

// The client can have the whole logOut answer, and send again, before the Write
// of its last byte returns. That frame is not queued behind the answer.
func TestFrameSentBeforeLogOutAnswerWriteReturnsIsNotQueued(t *testing.T) {
	t.Parallel()
	const logoutID, nextID, ackID = 1 << 32, 2 << 32, 3 << 32
	key := ackTestKey()
	store := &logoutReadAheadAckStore{key: key}
	store.user.Store(7)
	dispatcher := NewDispatcher()
	dispatcher.HandleFunc(tg.AuthLogOutRequestTypeID, func(c *Conn, req *Request) error {
		store.user.Store(0)
		return c.SendResult(req, &tg.BoolTrue{})
	})
	dispatcher.Fallback(HandlerFunc(func(c *Conn, req *Request) error {
		return c.SendErr(req, tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
	}))
	server := New(exchange.PrivateKey{}, 2, store, UnpackInvoke(dispatcher), nil)

	client, serverSide := net.Pipe()
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close client: %v", err)
		}
	})
	if err := client.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	release := make(chan struct{})
	served := make(chan error, 1)
	go func() {
		conn, err := server.detectCodec(&heldReturnConn{Conn: serverSide, release: release})
		if err != nil {
			served <- err
			return
		}
		served <- server.serveConnModeWithDiagnostics(
			t.Context(), t.Context(), conn, netip.Addr{}, nil, nil, true, server.handler, nil,
		)
	}()
	send := func(msgID int64, body bin.Encoder) {
		t.Helper()
		if err := (codec.Intermediate{}).Write(client, &bin.Buffer{Buf: ackTestFrame(t, key, msgID, body)}); err != nil {
			t.Fatalf("send %d: %v", msgID, err)
		}
	}
	if _, err := client.Write(codec.IntermediateClientStart[:]); err != nil {
		t.Fatalf("send codec tag: %v", err)
	}
	send(logoutID, &tg.AuthLogOutRequest{})
	// new_session_created, then the whole answer.
	for range 2 {
		var b bin.Buffer
		if err := (codec.Intermediate{}).Read(client, &b); err != nil {
			t.Fatalf("read: %v", err)
		}
	}
	send(nextID, &tg.HelpGetConfigRequest{})
	// The reader takes this only once it has stamped the frame above.
	send(ackID, &mt.MsgsAck{MsgIDs: []int64{1}})
	close(release)

	cipher := crypto.NewClientCipher(crypto.DefaultRand())
	for {
		var b bin.Buffer
		if err := (codec.Intermediate{}).Read(client, &b); err != nil {
			t.Fatalf("socket closed for a frame sent after the answer was received: %v", err)
		}
		message, err := cipher.DecryptFromBuffer(key, &b)
		if err != nil {
			t.Fatalf("decrypt server frame: %v", err)
		}
		var result proto.Result
		if result.Decode(&bin.Buffer{Buf: message.Data()}) == nil && result.RequestMessageID == nextID {
			break
		}
	}
	if err := client.Close(); err != nil {
		t.Errorf("close client: %v", err)
	}
	// The end of input can race the request's cleanup.
	if err := <-served; err != nil {
		t.Logf("serve after the input ended: %v", err)
	}
}

// Only the logOut that removed the user may be answered again on the unbound
// key: a second one in the same container removed nobody.
func TestSecondLogOutInContainerIsNotResentWithoutUser(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := ackTestKey()
		store := &logoutReadAheadAckStore{key: key}
		store.user.Store(7)
		const firstID, secondID, containerID = 1 << 32, 2 << 32, 3 << 32
		logOut := encodeDispatchTestBody(t, &tg.AuthLogOutRequest{})
		wire := &queuedFrameConn{registrationTestFrameConn: newRegistrationTestFrameConn(), in: make(chan []byte)}
		var executed atomic.Int32
		server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
			executed.Add(1)
			if store.user.Swap(0) == 0 {
				req.RecordNoUserRemoved()
			}
			return c.SendResult(req, &tg.AuthLoggedOut{})
		}), nil)
		served := make(chan error, 1)
		go func() {
			served <- server.serveConnWithContexts(t.Context(), t.Context(), wire, netip.Addr{}, nil, nil)
		}()
		wire.in <- ackTestFrame(t, key, containerID, &proto.MessageContainer{Messages: []proto.Message{
			{ID: firstID, SeqNo: 1, Bytes: len(logOut), Body: logOut},
			{ID: secondID, SeqNo: 3, Bytes: len(logOut), Body: logOut},
		}})
		synctest.Wait()
		for _, msgID := range []int64{firstID, secondID} {
			// The frame must be read after the answers ahead of it were written.
			time.Sleep(time.Nanosecond)
			wire.in <- ackTestFrame(t, key, msgID, &tg.AuthLogOutRequest{})
			synctest.Wait()
		}
		close(wire.in)
		if err := <-served; !errors.Is(err, io.EOF) {
			t.Fatalf("serve = %v, want io.EOF", err)
		}
		if got := executed.Load(); got != 2 {
			t.Fatalf("logOut ran %d times, want once per msg_id", got)
		}
		results := map[int64]int{}
		for _, body := range wire.sentBodies(t, key) {
			var result proto.Result
			if err := result.Decode(&bin.Buffer{Buf: body}); err == nil {
				results[result.RequestMessageID]++
			}
		}
		if results[firstID] != 2 || results[secondID] != 1 {
			t.Errorf("results = %d for the logOut that removed the user and %d for the other, want 2 and 1",
				results[firstID], results[secondID])
		}
	})
}
