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
