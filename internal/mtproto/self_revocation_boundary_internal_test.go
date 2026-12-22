package mtproto

import (
	"context"
	"errors"
	"io"
	"net/netip"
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
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type afterAnswerFrameConn struct {
	*heldEOFRegistrationFrameConn

	answerWritten    chan struct{}
	secondFrameRead  chan struct{}
	answerWrittenOne sync.Once
	secondReadOnce   sync.Once
}

func (c *afterAnswerFrameConn) Recv(ctx context.Context, b *bin.Buffer) error {
	if c.i == 1 {
		select {
		case <-c.answerWritten:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	err := c.heldEOFRegistrationFrameConn.Recv(ctx, b)
	if err == nil && c.i == 2 {
		c.secondReadOnce.Do(func() { close(c.secondFrameRead) })
	}
	return err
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

func TestFrameAfterSelfRevocationAnswerIsNotQueued(t *testing.T) {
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
				store := &logoutReadAheadAckStore{key: key}
				store.user.Store(7)
				const logoutID int64 = 1 << 32
				resendID := logoutID + 4
				if tt.resendSameID {
					resendID = logoutID
				}
				resendRequest := bin.Encoder(&tg.HelpGetConfigRequest{})
				if tt.resendSameID {
					resendRequest = &tg.AuthLogOutRequest{}
				}
				frames := &afterAnswerFrameConn{
					heldEOFRegistrationFrameConn: newHeldEOFRegistrationFrameConn(
						ackTestFrame(t, key, logoutID, &tg.AuthLogOutRequest{}),
						ackTestFrame(t, key, resendID, resendRequest),
					),
					answerWritten:   make(chan struct{}),
					secondFrameRead: make(chan struct{}),
				}
				releaseLogout := make(chan struct{})
				var releaseLogoutOnce sync.Once
				release := func() { releaseLogoutOnce.Do(func() { close(releaseLogout) }) }
				t.Cleanup(func() {
					release()
					frames.markAnswerWritten()
					frames.releaseEOF()
				})

				var logoutCalls, laterCalls atomic.Int32
				var laterUser atomic.Int64
				secondHandlerDone := make(chan struct{})
				server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
					if req.MsgID == logoutID {
						logoutCalls.Add(1)
						store.user.Store(0)
						err := c.SendResult(req, &tg.BoolTrue{})
						frames.markAnswerWritten()
						<-releaseLogout
						return err
					}
					laterCalls.Add(1)
					laterUser.Store(req.UserID)
					close(secondHandlerDone)
					return c.SendErr(req, tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
				}), nil)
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
					t.Fatal("resend was not read after the logout answer")
				}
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
				if logoutCalls.Load() != 1 {
					t.Fatalf("logout handler ran %d times, want 1", logoutCalls.Load())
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
