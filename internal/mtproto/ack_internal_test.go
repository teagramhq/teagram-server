package mtproto

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/gotd/td/bin"
	tdcrypto "github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/transport"
)

func isClientCloseError(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe)
}

func ackTestKey() tdcrypto.AuthKey {
	var raw tdcrypto.Key
	for i := range raw {
		raw[i] = byte(i + 7)
	}
	return raw.WithID()
}

// ackTestFrame encrypts one content message (odd seqno) from the client.
func ackTestFrame(t *testing.T, key tdcrypto.AuthKey, msgID int64, body bin.Encoder) []byte {
	t.Helper()
	return ackSessionFrame(t, key, 42, msgID, body)
}

func ackSessionFrame(t *testing.T, key tdcrypto.AuthKey, sessionID, msgID int64, body bin.Encoder) []byte {
	t.Helper()
	var b bin.Buffer
	if err := body.Encode(&b); err != nil {
		t.Fatalf("encode body: %v", err)
	}
	data := tdcrypto.EncryptedMessageData{
		SessionID:              sessionID,
		MessageID:              msgID,
		SeqNo:                  1,
		MessageDataLen:         int32(b.Len()), //nolint:gosec // small test body
		MessageDataWithPadding: b.Copy(),
	}
	if err := tdcrypto.NewClientCipher(tdcrypto.DefaultRand()).Encrypt(key, data, &b); err != nil {
		t.Fatalf("encrypt frame: %v", err)
	}
	return b.Copy()
}

func readAheadTestFrame(c *Conn, frame []byte) peerFrameResult {
	return peerFrameResult{
		frame:        &bin.Buffer{Buf: frame},
		ackAdmission: c.classifyReadAheadAcks(frame, c.ackBinding.Load(), true, nil),
	}
}

// A queued read-ahead goroutine must not restore old acknowledgements after a
// binding change cleared the queue. Hold writeMu until that change is complete
// so enqueue cannot win the race, for both standalone and container messages.
func TestReadAheadAcksDropStaleBinding(t *testing.T) {
	for _, container := range []bool{false, true} {
		for _, change := range []string{"session", "key", "pending authorization", "unchanged"} {
			t.Run(fmt.Sprintf("container=%t/%s", container, change), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					key := ackTestKey()
					wire := newRegistrationTestFrameConn()
					c := NewTestConn(wire, key)
					c.setSession(42)
					store := NewMemoryAuthKeyStore()
					if err := store.Save(t.Context(), key); err != nil {
						t.Fatal(err)
					}
					reader := peerFrameReader{conn: c}
					var queue []peerFrameResult
					if change == "pending authorization" {
						// The reader received a sign-in during registration, before
						// it could verify the frame against an admitted session.
						queue = append(queue, readAheadTestFrame(c, ackTestFrame(t, key, 100, &tg.AuthSignInRequest{})))
					}
					c.admitAckBinding(New(exchange.PrivateKey{}, 2, store, nil, nil))
					const staleID, freshID = 1 << 32, 2 << 32
					var body bin.Encoder = &tg.HelpGetNearestDCRequest{}
					if container {
						var inner bin.Buffer
						if err := body.Encode(&inner); err != nil {
							t.Fatal(err)
						}
						body = &proto.MessageContainer{Messages: []proto.Message{{ID: staleID, SeqNo: 1, Bytes: inner.Len(), Body: inner.Copy()}}}
					}
					frame := ackTestFrame(t, key, staleID, body)
					c.writeMu.Lock()
					reader.resumeHeldAcks(append(queue, readAheadTestFrame(c, frame)))
					// Reproduce the binding update and queue reset performed under
					// writeMu by setSession/setKey, before deferred enqueue can run.
					switch change {
					case "session":
						c.sessionID = 43
					case "key":
						raw := key.Value
						raw[0] ^= 1
						key = raw.WithID()
						c.authKey = key
					}
					c.pendingAcks = nil
					c.writeMu.Unlock()
					c.queueAcks(freshID)

					// Ordinary and prefetched receipts flush separately. Check every
					// ID on the wire, including any late stale enqueue.
					synctest.Wait()
					time.Sleep(ackDelay)
					synctest.Wait()
					got := make([]int64, 0, 2)
					for _, body := range wire.sentBodies(t, key) {
						var ack mt.MsgsAck
						if err := ack.Decode(&bin.Buffer{Buf: body}); err != nil {
							t.Fatal(err)
						}
						got = append(got, ack.MsgIDs...)
					}
					slices.Sort(got)
					want := []int64{freshID}
					if change == "unchanged" {
						want = []int64{staleID, freshID}
					}
					if !slices.Equal(got, want) {
						t.Fatalf("acknowledged %v, want %v after %s binding", got, want, change)
					}
				})
			})
		}
	}
}

// TestReadAheadFrameIsAcknowledgedDuringSlowRPC sends four requests in
// separate frames while the first one's handler is still running. The serve
// loop dispatches the queued requests only after the first finishes, so they must be
// acknowledged from the frame read ahead, or a client resends it.
func TestReadAheadFrameIsAcknowledgedDuringSlowRPC(t *testing.T) {
	t.Parallel()

	key := ackTestKey()
	store := NewMemoryAuthKeyStore()
	if err := store.Save(context.Background(), key); err != nil {
		t.Fatalf("save key: %v", err)
	}
	const slowID, nextID, thirdID, fourthID = 1 << 32, 2 << 32, 3 << 32, 4 << 32
	handler := HandlerFunc(func(c *Conn, req *Request) error {
		if req.MsgID == slowID {
			time.Sleep(2500 * time.Millisecond)
		}
		return c.SendResult(req, &tg.NearestDC{Country: "NL", ThisDC: 2, NearestDC: 2})
	})
	srv := New(exchange.PrivateKey{}, 2, store, handler, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, server := transport.Intermediate.Pipe()
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	served := make(chan error, 1)
	go func() {
		served <- srv.serveConnWithContexts(ctx, ctx, server, netip.Addr{}, nil, nil)
	}()

	// The pipe is synchronous, so the client reads on its own goroutine while
	// it sends.
	cipher := tdcrypto.NewClientCipher(tdcrypto.DefaultRand())
	bodies := make(chan []byte, 16)
	go func() {
		defer close(bodies)
		for {
			var b bin.Buffer
			if err := client.Recv(ctx, &b); err != nil {
				return
			}
			msg, err := cipher.DecryptFromBuffer(key, &b)
			if err != nil {
				return
			}
			bodies <- slices.Clone(msg.Data())
		}
	}()
	for _, f := range [][]byte{
		ackTestFrame(t, key, slowID, &tg.HelpGetNearestDCRequest{}),
		ackTestFrame(t, key, nextID, &tg.HelpGetNearestDCRequest{}),
		ackTestFrame(t, key, thirdID, &tg.HelpGetNearestDCRequest{}),
		ackTestFrame(t, key, fourthID, &tg.HelpGetNearestDCRequest{}),
	} {
		if err := client.Send(ctx, &bin.Buffer{Buf: f}); err != nil {
			t.Fatalf("send frame: %v", err)
		}
	}

	var acked []int64
	for answered := false; !answered; {
		body, ok := <-bodies
		if !ok {
			t.Fatal("connection ended before the slow request was answered")
		}
		var ack mt.MsgsAck
		if err := ack.Decode(&bin.Buffer{Buf: body}); err == nil {
			acked = append(acked, ack.MsgIDs...)
			continue
		}
		var res proto.Result
		if err := res.Decode(&bin.Buffer{Buf: body}); err == nil {
			if res.RequestMessageID != slowID {
				t.Fatalf("first result answers %d, want the slow request %d", res.RequestMessageID, slowID)
			}
			answered = true
		}
	}
	for _, id := range []int64{slowID, nextID, thirdID, fourthID} {
		if !slices.Contains(acked, id) {
			t.Fatalf("acknowledged %v before the slow request finished, want %d among them", acked, id)
		}
	}

	for _, want := range []int64{nextID, thirdID, fourthID} {
		for {
			body, ok := <-bodies
			if !ok {
				t.Fatal("connection ended before all queued replies")
			}
			var result proto.Result
			if err := result.Decode(&bin.Buffer{Buf: body}); err != nil {
				continue
			}
			if result.RequestMessageID != want {
				t.Fatalf("reply order: got %d, want %d", result.RequestMessageID, want)
			}
			break
		}
	}

	if err := client.Close(); err != nil {
		t.Fatalf("close client: %v", err)
	}
	for range bodies {
	}
	if err := <-served; !isClientCloseError(err) {
		t.Errorf("serve after client close = %v, want EOF or closed pipe", err)
	}
}

func TestOtherAuthorizationResetDoesNotHoldReadAheadAcks(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := ackTestKey()
		store := &logoutReadAheadAckStore{key: key}
		store.user.Store(7)
		const slowID, resetID, laterID = 1 << 32, 2 << 32, 3 << 32
		frames := &thirdFrameReadConn{
			heldEOFRegistrationFrameConn: newHeldEOFRegistrationFrameConn(
				ackTestFrame(t, key, slowID, &tg.HelpGetConfigRequest{}),
				ackTestFrame(t, key, resetID, &tg.AccountResetAuthorizationRequest{
					Hash: AuthKeyIDInt64(key.ID) + 1,
				}),
				ackTestFrame(t, key, laterID, &tg.HelpGetConfigRequest{}),
			),
			thirdFrameRead: make(chan struct{}),
		}
		releaseSlow := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseSlow) }) }
		t.Cleanup(func() {
			release()
			frames.releaseEOF()
		})
		var handled atomic.Int32
		slowStarted := make(chan struct{})
		server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
			handled.Add(1)
			if req.MsgID == slowID {
				close(slowStarted)
				<-releaseSlow
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}), nil)
		ctx := t.Context()
		served := make(chan error, 1)
		go func() {
			served <- server.serveConnWithContexts(ctx, ctx, frames, netip.Addr{}, nil, nil)
		}()
		synctest.Wait()
		select {
		case <-slowStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("first RPC did not start")
		}
		select {
		case <-frames.thirdFrameRead:
		case <-time.After(5 * time.Second):
			t.Fatal("the two read-ahead frames were not received")
		}
		time.Sleep(ackDelay)
		synctest.Wait()
		if got := handled.Load(); got != 1 {
			t.Fatalf("handled %d requests by the ACK deadline, want only the blocked first RPC", got)
		}
		for _, id := range []int64{resetID, laterID} {
			if !hasAckMessageID(t, frames.registrationTestFrameConn, key, id) {
				t.Errorf("request %d was not acknowledged by ackDelay while the first RPC remained blocked", id)
			}
		}

		release()
		synctest.Wait()
		frames.releaseEOF()
		if err := <-served; !isClientCloseError(err) {
			t.Fatalf("serveConnWithContexts = %v, want EOF after all requests", err)
		}
		if got := handled.Load(); got != 3 {
			t.Errorf("handled %d requests, want all three", got)
		}
	})
}

func TestRefusedInvokeAfterWrappersDoNotHoldReadAheadAcks(t *testing.T) {
	t.Parallel()
	for _, refused := range []struct {
		name string
		body bin.Encoder
	}{
		{name: "invokeAfterMsgs", body: &tg.InvokeAfterMsgsRequest{MsgIDs: []int64{1 << 32}, Query: &tg.AuthLogOutRequest{}}},
		{name: "invalid invokeAfterMsg", body: &tg.InvokeAfterMsgRequest{MsgID: 0, Query: &tg.AuthLogOutRequest{}}},
	} {
		t.Run(refused.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				store := &logoutReadAheadAckStore{key: key}
				store.user.Store(7)
				const slowID, refusedID, laterID = 1 << 32, 2 << 32, 3 << 32
				frames := &thirdFrameReadConn{
					heldEOFRegistrationFrameConn: newHeldEOFRegistrationFrameConn(
						ackTestFrame(t, key, slowID, &tg.HelpGetConfigRequest{}),
						ackTestFrame(t, key, refusedID, refused.body),
						ackTestFrame(t, key, laterID, &tg.HelpGetConfigRequest{}),
					),
					thirdFrameRead: make(chan struct{}),
				}
				releaseSlow := make(chan struct{})
				var releaseOnce sync.Once
				release := func() { releaseOnce.Do(func() { close(releaseSlow) }) }
				t.Cleanup(func() {
					release()
					frames.releaseEOF()
				})
				var handled atomic.Int32
				slowStarted := make(chan struct{})
				handler := UnpackInvokeWithAfterMsg(HandlerFunc(func(c *Conn, req *Request) error {
					handled.Add(1)
					if req.MsgID == slowID {
						close(slowStarted)
						<-releaseSlow
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}), nil)
				server := New(exchange.PrivateKey{}, 2, store, handler, nil)
				ctx := t.Context()
				served := make(chan error, 1)
				go func() {
					served <- server.serveConnWithContexts(ctx, ctx, frames, netip.Addr{}, nil, nil)
				}()
				synctest.Wait()
				select {
				case <-slowStarted:
				case <-time.After(5 * time.Second):
					t.Fatal("first RPC did not start")
				}
				select {
				case <-frames.thirdFrameRead:
				case <-time.After(5 * time.Second):
					t.Fatal("the refused wrapper and following request were not read ahead")
				}

				time.Sleep(ackDelay)
				synctest.Wait()
				if got := handled.Load(); got != 1 {
					t.Fatalf("handled %d requests by the ACK deadline, want only the blocked first RPC", got)
				}
				for _, id := range []int64{refusedID, laterID} {
					if !hasAckMessageID(t, frames.registrationTestFrameConn, key, id) {
						t.Errorf("request %d was not acknowledged by ackDelay while the first RPC remained blocked", id)
					}
				}

				release()
				synctest.Wait()
				frames.releaseEOF()
				if err := <-served; !isClientCloseError(err) {
					t.Fatalf("serveConnWithContexts = %v, want EOF after all requests", err)
				}
				if got := handled.Load(); got != 2 {
					t.Errorf("handled %d requests, want the slow and following ordinary requests", got)
				}
			})
		})
	}
}

func TestRefusedWrappedAuthorizationRequestsDoNotHoldReadAheadAcks(t *testing.T) {
	for _, test := range []struct {
		name string
		body bin.Encoder
	}{
		{
			name: "invokeWithReCaptcha auth.signIn",
			body: &tg.InvokeWithReCaptchaRequest{Query: &tg.AuthSignInRequest{}},
		},
		{
			name: "disabled invokeWithReCaptcha auth.checkPassword",
			body: &tg.InvokeWithReCaptchaRequest{Query: &tg.AuthCheckPasswordRequest{
				Password: &tg.InputCheckPasswordSRP{},
			}},
		},
		{
			name: "disabled invokeWithReCaptcha auth.signUp",
			body: &tg.InvokeWithReCaptchaRequest{Query: &tg.AuthSignUpRequest{}},
		},
		{
			name: "invokeAfterMsg invokeWithLayer auth.logOut",
			body: &tg.InvokeAfterMsgRequest{MsgID: 1 << 32, Query: &tg.InvokeWithLayerRequest{
				Layer: 228, Query: &tg.AuthLogOutRequest{},
			}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				store := &logoutReadAheadAckStore{key: key}
				store.user.Store(7)
				const slowID, refusedID, laterID = 1 << 32, 2 << 32, 3 << 32
				frames := &thirdFrameReadConn{
					heldEOFRegistrationFrameConn: newHeldEOFRegistrationFrameConn(
						ackTestFrame(t, key, slowID, &tg.HelpGetConfigRequest{}),
						ackTestFrame(t, key, refusedID, test.body),
						ackTestFrame(t, key, laterID, &tg.HelpGetConfigRequest{}),
					),
					thirdFrameRead: make(chan struct{}),
				}
				releaseSlow := make(chan struct{})
				var releaseOnce sync.Once
				release := func() { releaseOnce.Do(func() { close(releaseSlow) }) }
				t.Cleanup(func() {
					release()
					frames.releaseEOF()
				})
				var handled atomic.Int32
				slowStarted := make(chan struct{})
				handler := UnpackInvokeWithAfterMsg(HandlerFunc(func(c *Conn, req *Request) error {
					handled.Add(1)
					if req.MsgID == slowID {
						close(slowStarted)
						<-releaseSlow
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}), nil)
				server := New(exchange.PrivateKey{}, 2, store, handler, nil)
				ctx := t.Context()
				served := make(chan error, 1)
				go func() {
					served <- server.serveConnWithContexts(ctx, ctx, frames, netip.Addr{}, nil, nil)
				}()
				synctest.Wait()
				select {
				case <-slowStarted:
				case <-time.After(5 * time.Second):
					t.Fatal("first RPC did not start")
				}
				select {
				case <-frames.thirdFrameRead:
				case <-time.After(5 * time.Second):
					t.Fatal("the refused wrapper and following request were not read ahead")
				}

				time.Sleep(ackDelay)
				synctest.Wait()
				if got := handled.Load(); got != 1 {
					t.Fatalf("handled %d requests by the ACK deadline, want only the blocked first RPC", got)
				}
				if !hasAckMessageID(t, frames.registrationTestFrameConn, key, laterID) {
					t.Errorf("following request %d was not acknowledged by ackDelay while the first RPC remained blocked", laterID)
				}

				release()
				synctest.Wait()
				frames.releaseEOF()
				if err := <-served; !isClientCloseError(err) {
					t.Fatalf("serveConnWithContexts = %v, want EOF after all requests", err)
				}
				if got := handled.Load(); got != 2 {
					t.Errorf("handled %d requests, want the slow and following ordinary requests", got)
				}
			})
		})
	}
}

func TestNestedLogoutHoldsReadAheadAckPastInspectionLimit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := ackTestKey()
		store := &logoutReadAheadAckStore{key: key}
		store.user.Store(7)
		const firstID, logoutID, logoutFrameID, queuedID = 1 << 32, 2 << 32, 6 << 32, 10 << 32
		body := encodeDispatchTestBody(t, &tg.AuthLogOutRequest{})
		var nested *proto.MessageContainer
		for i := range 4 {
			messageID := logoutID + int64(i)*1<<32
			nested = &proto.MessageContainer{Messages: []proto.Message{{
				ID: messageID, SeqNo: 1, Bytes: len(body), Body: body,
			}}}
			body = encodeDispatchTestBody(t, nested)
		}
		frames := &thirdFrameReadConn{
			heldEOFRegistrationFrameConn: newHeldEOFRegistrationFrameConn(
				ackTestFrame(t, key, firstID, &tg.HelpGetConfigRequest{}),
				ackTestFrame(t, key, logoutFrameID, nested),
				ackTestFrame(t, key, queuedID, &tg.HelpGetConfigRequest{}),
			),
			thirdFrameRead: make(chan struct{}),
		}
		releaseLogout := make(chan struct{})
		logoutStarted := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseLogout) }) }
		t.Cleanup(func() {
			release()
			frames.releaseEOF()
		})
		var queuedHandled atomic.Int32
		server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
			switch req.MsgID {
			case logoutID:
				close(logoutStarted)
				<-releaseLogout
				store.revoked.Store(true)
			case queuedID:
				queuedHandled.Add(1)
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}), nil)
		ctx := t.Context()
		served := make(chan error, 1)
		go func() {
			served <- server.serveConnWithContexts(ctx, ctx, frames, netip.Addr{}, nil, nil)
		}()
		synctest.Wait()
		select {
		case <-logoutStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("nested logout handler did not start")
		}
		select {
		case <-frames.thirdFrameRead:
		case <-time.After(5 * time.Second):
			t.Fatal("post-logout frame was not read ahead")
		}

		time.Sleep(ackDelay + 200*time.Millisecond)
		synctest.Wait()
		if hasAckMessageID(t, frames.registrationTestFrameConn, key, queuedID) {
			t.Fatalf("post-logout frame %d was acknowledged before nested logout completed", queuedID)
		}

		release()
		synctest.Wait()
		frames.releaseEOF()
		if err := <-served; err != nil {
			t.Fatalf("serveConnWithContexts = %v, want clean revoked-key close", err)
		}
		if got := queuedHandled.Load(); got != 0 {
			t.Fatalf("post-logout handler calls = %d, want 0", got)
		}
		if hasAckMessageID(t, frames.registrationTestFrameConn, key, queuedID) {
			t.Fatalf("post-logout frame %d was acknowledged after its key was revoked", queuedID)
		}
	})
}

type signInRegistrationAckStore struct {
	key              tdcrypto.AuthKey
	permanent        tdcrypto.AuthKey
	bound            atomic.Bool
	server           *Server
	registrationRead chan struct{}
	releaseRead      chan struct{}
	releaseOnce      sync.Once
}

func (s *signInRegistrationAckStore) Save(context.Context, tdcrypto.AuthKey) error { return nil }

func (s *signInRegistrationAckStore) Get(context.Context, [8]byte, time.Duration) (tdcrypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	return s.key, 0, false, PendingLogin{}, true, nil
}

func (s *signInRegistrationAckStore) Resolve(_ context.Context, id [8]byte, _ time.Duration) (AuthKeyResolution, bool, error) {
	if id != s.key.ID {
		return AuthKeyResolution{}, false, nil
	}
	if !s.bound.Load() {
		return NewPermanentAuthKeyResolution(s.key, 0, false, PendingLogin{}), true, nil
	}
	if registrationWatchCount(s.server) != 0 {
		close(s.registrationRead)
		<-s.releaseRead
	}
	return NewPermanentAuthKeyResolution(s.key, 7, false, PendingLogin{}), true, nil
}

func (s *signInRegistrationAckStore) Touch(context.Context, [8]byte) error { return nil }

func (s *signInRegistrationAckStore) releaseRegistrationRead() {
	s.releaseOnce.Do(func() { close(s.releaseRead) })
}

func TestReadAheadAckWaitsForPostSignInRegistration(t *testing.T) {
	t.Parallel()

	key := ackTestKey()
	permanent := switchTestKey(0x20)
	store := &signInRegistrationAckStore{
		key: key, permanent: permanent, registrationRead: make(chan struct{}), releaseRead: make(chan struct{}),
	}
	priorID, firstID, readAheadID := int64(1<<32), int64(2<<32), int64(3<<32)
	frames := newHeldEOFRegistrationFrameConn(
		authorizationFrame(t, key, 42, priorID, &tg.HelpGetConfigRequest{}),
		authorizationFrame(t, key, 42, firstID, &tg.AuthSignUpRequest{}),
		ackTestFrame(t, key, readAheadID, &tg.HelpGetConfigRequest{}),
	)
	t.Cleanup(func() {
		store.releaseRegistrationRead()
		frames.releaseEOF()
	})
	server := New(exchange.PrivateKey{}, 2, store, UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		if req.MsgID == firstID {
			store.bound.Store(true)
			c.MarkAuthorizationBinding()
		}
		return c.SendResult(req, &tg.BoolTrue{})
	})), nil)
	store.server = server
	if err := server.Registry().setMaxUserConns(1); err != nil {
		t.Fatalf("set user connection cap: %v", err)
	}
	existing := NewTestConn(newRegistrationTestFrameConn(), permanent)
	if !server.Registry().Add(7, existing) {
		t.Fatal("could not occupy user's only socket slot")
	}
	t.Cleanup(func() { server.Registry().Remove(7, existing) })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	served := make(chan error, 1)
	go func() {
		served <- server.serveConnWithContexts(ctx, ctx, frames, netip.Addr{}, nil, nil)
	}()
	select {
	case <-store.registrationRead:
	case <-ctx.Done():
		t.Fatal("post-sign-in registration read did not block")
	}
	select {
	case <-time.After(ackDelay + 200*time.Millisecond):
	case <-ctx.Done():
		t.Fatal("timed out waiting for the read-ahead acknowledgement delay")
	}
	if hasAckMessageID(t, frames.registrationTestFrameConn, key, readAheadID) {
		t.Fatalf("read-ahead message %d was acknowledged before registration admission", readAheadID)
	}

	store.releaseRegistrationRead()
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serveConnWithContexts = %v, want clean cap refusal", err)
		}
	case <-ctx.Done():
		t.Fatal("serveConnWithContexts did not finish after registration was refused")
	}
	if hasAckMessageID(t, frames.registrationTestFrameConn, key, readAheadID) {
		t.Fatalf("refused read-ahead message %d was acknowledged", readAheadID)
	}
}

func hasAckMessageID(t *testing.T, conn *registrationTestFrameConn, key tdcrypto.AuthKey, messageID int64) bool {
	t.Helper()
	for _, body := range conn.sentBodies(t, key) {
		var ack mt.MsgsAck
		if err := ack.Decode(&bin.Buffer{Buf: body}); err != nil {
			continue
		}
		if slices.Contains(ack.MsgIDs, messageID) {
			return true
		}
	}
	return false
}

type logoutReadAheadAckStore struct {
	user    atomic.Int64
	key     tdcrypto.AuthKey
	revoked atomic.Bool
}

func (s *logoutReadAheadAckStore) Save(context.Context, tdcrypto.AuthKey) error { return nil }

func (s *logoutReadAheadAckStore) Get(_ context.Context, id [8]byte, _ time.Duration) (tdcrypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	if id != s.key.ID || s.revoked.Load() {
		return tdcrypto.AuthKey{}, 0, false, PendingLogin{}, false, nil
	}
	return s.key, s.user.Load(), false, PendingLogin{}, true, nil
}

func (s *logoutReadAheadAckStore) Touch(context.Context, [8]byte) error { return nil }

type thirdFrameReadConn struct {
	*heldEOFRegistrationFrameConn

	thirdFrameRead chan struct{}
	readOnce       sync.Once
}

func (c *thirdFrameReadConn) Recv(ctx context.Context, b *bin.Buffer) error {
	err := c.heldEOFRegistrationFrameConn.Recv(ctx, b)
	if err == nil && c.i == 3 {
		c.readOnce.Do(func() { close(c.thirdFrameRead) })
	}
	return err
}

func TestReadAheadAckWaitsAcrossLogout(t *testing.T) {
	t.Parallel()

	key := ackTestKey()
	store := &logoutReadAheadAckStore{key: key}
	store.user.Store(7)
	firstID, logoutID, queuedID := int64(1<<32), int64(2<<32), int64(3<<32)
	frames := &thirdFrameReadConn{
		heldEOFRegistrationFrameConn: newHeldEOFRegistrationFrameConn(
			authorizationFrame(t, key, 42, firstID, &tg.HelpGetConfigRequest{}),
			authorizationFrame(t, key, 42, logoutID, &tg.AuthLogOutRequest{}),
			ackTestFrame(t, key, queuedID, &tg.HelpGetConfigRequest{}),
		),
		thirdFrameRead: make(chan struct{}),
	}
	t.Cleanup(frames.releaseEOF)

	logoutStarted := make(chan struct{})
	releaseLogout := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseLogout) }) }
	t.Cleanup(release)
	var queuedHandled atomic.Int32
	server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
		switch req.MsgID {
		case logoutID:
			close(logoutStarted)
			<-releaseLogout
			store.revoked.Store(true)
		case queuedID:
			queuedHandled.Add(1)
		}
		return c.SendResult(req, &tg.BoolTrue{})
	}), nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	served := make(chan error, 1)
	go func() {
		served <- server.serveConnWithContexts(ctx, ctx, frames, netip.Addr{}, nil, nil)
	}()
	select {
	case <-logoutStarted:
	case <-ctx.Done():
		t.Fatal("logout handler did not start")
	}
	select {
	case <-frames.thirdFrameRead:
	case <-ctx.Done():
		t.Fatal("peer reader did not queue the post-logout frame")
	}
	select {
	case <-time.After(ackDelay + 200*time.Millisecond):
	case <-ctx.Done():
		t.Fatal("timed out waiting for a read-ahead ACK")
	}
	if hasAckMessageID(t, frames.registrationTestFrameConn, key, queuedID) {
		t.Fatalf("post-logout frame %d was acknowledged before logout completed", queuedID)
	}

	release()
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serveConnWithContexts = %v, want clean revoked-key close", err)
		}
	case <-ctx.Done():
		t.Fatal("serveConnWithContexts did not close after logout revoked the key")
	}
	if got := queuedHandled.Load(); got != 0 {
		t.Fatalf("post-logout handler calls = %d, want 0", got)
	}
	if hasAckMessageID(t, frames.registrationTestFrameConn, key, queuedID) {
		t.Fatalf("post-logout frame %d was acknowledged after its key was revoked", queuedID)
	}
}

func TestReadAheadAckAfterSessionSwitch(t *testing.T) {
	t.Parallel()
	t.Run("same session", func(t *testing.T) { testReadAheadAckAfterSessionSwitch(t, false) })
	t.Run("switch back", func(t *testing.T) { testReadAheadAckAfterSessionSwitch(t, true) })
}

func testReadAheadAckAfterSessionSwitch(t *testing.T, switchBack bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		key := ackTestKey()
		store := &logoutReadAheadAckStore{key: key}
		store.user.Store(7)
		const firstID, switchID, slowID, prefetchedID, queuedID = 1 << 32, 2 << 32, 3 << 32, 4 << 32, 5 << 32
		prefetched := ackTestFrame(t, key, prefetchedID, &tg.HelpGetConfigRequest{})
		if switchBack {
			// Even a frame that needs no ACK can change the session again.
			prefetched = authorizationFrame(t, key, 41, prefetchedID, &tg.HelpGetConfigRequest{})
		}
		frames := newHeldEOFRegistrationFrameConn(
			authorizationFrame(t, key, 41, firstID, &tg.HelpGetConfigRequest{}),
			authorizationFrame(t, key, 42, switchID, &tg.HelpGetConfigRequest{}),
			ackTestFrame(t, key, slowID, &tg.HelpGetConfigRequest{}),
			prefetched,
			ackTestFrame(t, key, queuedID, &tg.HelpGetConfigRequest{}),
		)
		// Prefetch three frames while session 41 is busy. Only
		// queuedID arrives after the slow handler starts on session 42.
		first, queued := make(chan struct{}), make(chan struct{})
		frames.before = func(served int) {
			if served == 4 {
				<-queued
			}
		}
		release := make(chan struct{})
		var handled []int64
		server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
			handled = append(handled, req.MsgID)
			switch req.MsgID {
			case firstID:
				<-first
			case slowID:
				<-release
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}), nil)
		ctx := t.Context()
		served := make(chan error, 1)
		go func() {
			served <- server.serveConnWithContexts(ctx, ctx, frames, netip.Addr{}, nil, nil)
		}()
		synctest.Wait()
		if frames.i != 4 || !slices.Equal(handled, []int64{firstID}) {
			t.Errorf("read %d frames and handled %v, want three frames prefetched", frames.i, handled)
		}
		time.Sleep(ackDelay)
		synctest.Wait()
		for _, id := range []int64{switchID, slowID, prefetchedID} {
			if hasAckMessageID(t, frames.registrationTestFrameConn, key, id) {
				t.Errorf("acknowledged %d before session 42 was admitted", id)
			}
		}
		close(first)
		synctest.Wait()
		if !slices.Equal(handled, []int64{firstID, switchID, slowID}) {
			t.Errorf("handled %v before queued request, want slow RPC running", handled)
		}
		close(queued)
		synctest.Wait()
		time.Sleep(ackDelay)
		synctest.Wait()
		if !slices.Equal(handled, []int64{firstID, switchID, slowID}) {
			t.Errorf("handled before release = %v, want the slow RPC blocked after the switch", handled)
		}
		wantAck := !switchBack
		for _, id := range []int64{prefetchedID, queuedID} {
			if got := hasAckMessageID(t, frames.registrationTestFrameConn, key, id); got != wantAck {
				t.Errorf("request %d acknowledged at deadline = %t, want %t", id, got, wantAck)
			}
		}
		close(release)
		synctest.Wait()
		frames.releaseEOF()
		if err := <-served; !isClientCloseError(err) || !slices.Equal(handled, []int64{firstID, switchID, slowID, prefetchedID, queuedID}) {
			t.Errorf("handled %v, serve = %v, want all five requests once in order and EOF", handled, err)
		}
	})
}

func requireQueuedFrameLog(t *testing.T, sink *serverErrorLogSink, diagnostics *transportCloseDiagnostics, reason string) {
	t.Helper()
	for _, record := range sink.snapshot() {
		if record.level != slog.LevelInfo || !strings.Contains(record.message, reason) {
			continue
		}
		openedAt, ok := record.attrs["opened_at"].(time.Time)
		if record.attrs["connection_id"] == diagnostics.connectionID && ok && openedAt.Equal(diagnostics.openedAt) {
			return
		}
	}
	t.Errorf("missing Info log with %q and connection identity for %s", reason, diagnostics.connectionID)
}

// requireLogAttrs checks the first record whose message contains reason.
func requireLogAttrs(t *testing.T, sink *serverErrorLogSink, reason string, want map[string]any) {
	t.Helper()
	for _, record := range sink.snapshot() {
		if !strings.Contains(record.message, reason) {
			continue
		}
		for name, value := range want {
			if record.attrs[name] != value {
				t.Errorf("%q log %s = %v, want %v", reason, name, record.attrs[name], value)
			}
		}
		return
	}
	t.Errorf("missing log with %q", reason)
}

func TestQueuedFrameReceiptAndDispatch(t *testing.T) {
	const (
		unchanged = iota
		revoke
		logout
		rebind
		unbind
	)
	for _, tt := range []struct {
		name        string
		user        int64
		change      int
		beforeFlush bool
	}{
		{name: "revoked before flush", user: 7, change: revoke, beforeFlush: true},
		{name: "revoked after receipt", user: 7, change: revoke},
		{name: "logged out before flush", user: 7, change: logout, beforeFlush: true},
		{name: "logged out after receipt", user: 7, change: logout},
		{name: "reassigned after receipt", user: 7, change: rebind},
		{name: "unbound before flush", user: 7, change: unbind, beforeFlush: true},
		{name: "unbound after receipt", user: 7, change: unbind},
		{name: "signed in", user: 7},
		{name: "unbound"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				key := ackTestKey()
				store := &logoutReadAheadAckStore{key: key}
				store.user.Store(tt.user)
				const slowID, queuedID, revokeID = 1 << 32, 2 << 32, 3 << 32
				frames := newHeldEOFRegistrationFrameConn(
					ackTestFrame(t, key, slowID, &tg.HelpGetConfigRequest{}),
					ackTestFrame(t, key, queuedID, &tg.HelpGetConfigRequest{}),
				)
				release := make(chan struct{})
				var handled []int64
				sink := &serverErrorLogSink{}
				server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
					if req.MsgID == revokeID {
						// No eviction notification reaches the blocked connection.
						switch tt.change {
						case revoke:
							store.revoked.Store(true)
						case logout:
							store.user.Store(0)
						case rebind:
							store.user.Store(8)
						}
					} else {
						handled = append(handled, req.MsgID)
						if req.MsgID == slowID {
							<-release
						}
					}
					return c.SendResult(req, &tg.BoolTrue{})
				}), slog.New(sink))
				ctx := t.Context()
				diagnostics := newTransportCloseDiagnostics(transportTCP, "queued-receipt", time.Now())
				served := make(chan error, 1)
				go func() {
					served <- server.serveConnModeWithDiagnostics(ctx, ctx, frames, netip.Addr{}, nil, nil, true, server.handler, diagnostics)
				}()
				// Drain all runnable work, including read-ahead, before advancing the ACK timer.
				synctest.Wait()
				wantRegistered := 0
				if tt.user != 0 {
					wantRegistered = 1
				}
				if frames.i != 2 || !slices.Equal(handled, []int64{slowID}) || server.Registry().TotalConns() != wantRegistered {
					t.Errorf("before flush: read %d frames, handled %v, registered %d", frames.i, handled, server.Registry().TotalConns())
				}
				change := func() {
					// An unbind with no logOut, as a staged password login does.
					if tt.change == unbind {
						store.user.Store(0)
						return
					}
					other := newRegistrationTestFrameConn(authorizationFrame(t, key, 43, revokeID, &tg.AuthLogOutRequest{}))
					if err := server.serveConn(ctx, other, netip.Addr{}, nil); !errors.Is(err, io.EOF) {
						t.Errorf("second connection: %v", err)
					}
				}
				if tt.beforeFlush {
					change()
				}
				time.Sleep(ackDelay)
				synctest.Wait()
				if !hasAckMessageID(t, frames.registrationTestFrameConn, key, slowID) {
					t.Error("missing ACK for the running request")
				}
				wantReceipt := !tt.beforeFlush
				if got := hasAckMessageID(t, frames.registrationTestFrameConn, key, queuedID); got != wantReceipt {
					t.Errorf("queued receipt at deadline = %v, want %v", got, wantReceipt)
				}
				if tt.change != unchanged && !tt.beforeFlush {
					change()
				}
				close(release)
				synctest.Wait()
				refused := tt.change != unchanged
				if refused && !frames.closed.Load() {
					t.Error("refused socket stayed open")
				}
				frames.releaseEOF()
				err := <-served
				if !frames.closed.Load() || server.Registry().TotalConns() != 0 {
					t.Error("socket was not closed and removed")
				}
				if !refused {
					if !isClientCloseError(err) || !slices.Equal(handled, []int64{slowID, queuedID}) {
						t.Errorf("handled %v, serve = %v, want both requests once in order and EOF", handled, err)
					}
					return
				}
				if err != nil || !slices.Equal(handled, []int64{slowID}) {
					t.Errorf("handled %v, serve = %v, want only first request and clean close", handled, err)
				}
				lost := map[string]any{"msg_id": int64(queuedID), "user_id": tt.user}
				if wantReceipt {
					requireQueuedFrameLog(t, sink, diagnostics, "after acknowledgement")
					requireLogAttrs(t, sink, "after acknowledgement", lost)
				} else if tt.change == logout || tt.change == unbind {
					requireLogAttrs(t, sink, "queued frame lost its user", lost)
				}
				for _, body := range frames.sentBodies(t, key) {
					var result proto.Result
					var created mt.NewSessionCreated
					if result.Decode(&bin.Buffer{Buf: body}) == nil && result.RequestMessageID == queuedID {
						t.Error("sent RPC result for refused request")
					}
					if created.Decode(&bin.Buffer{Buf: body}) == nil && created.FirstMsgID == queuedID {
						t.Error("created session for refused request")
					}
				}
				if !wantReceipt && hasAckMessageID(t, frames.registrationTestFrameConn, key, queuedID) {
					t.Error("revoked request appeared in a wire ACK")
				}
			})
		})
	}
}

type queuedTemporaryKeyConn struct {
	*heldEOFRegistrationFrameConn

	protoErrors chan int32
}

func (c *queuedTemporaryKeyConn) Send(ctx context.Context, b *bin.Buffer) error {
	if b.Len() == 4 {
		code, err := b.Int32()
		if err != nil {
			return err
		}
		select {
		case c.protoErrors <- code:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return c.heldEOFRegistrationFrameConn.Send(ctx, b)
}

func TestQueuedTemporaryKeyExpiresAfterReceipt(t *testing.T) {
	t.Parallel()
	t.Run("registered", func(t *testing.T) { testQueuedTemporaryKeyExpiresAfterReceipt(t, true) })
	t.Run("unbound", func(t *testing.T) { testQueuedTemporaryKeyExpiresAfterReceipt(t, false) })
}

func testQueuedTemporaryKeyExpiresAfterReceipt(t *testing.T, registered bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		perm, key := tempBindTestKeys()
		expires := time.Now().Add(2 * ackDelay)
		temp := memoryTemporaryAuthKey{key: key, authorizationID: key.ID, expiresAt: expires}
		if registered {
			temp.authorizationID = perm.ID
			temp.userID = 7
		}
		store := &memoryAuthKeyStore{
			keys:          map[[8]byte]tdcrypto.AuthKey{perm.ID: perm},
			temporaryKeys: map[[8]byte]memoryTemporaryAuthKey{key.ID: temp},
		}
		const slowID, queuedID, retryID = 1 << 32, 2 << 32, 3 << 32
		frames := &queuedTemporaryKeyConn{
			heldEOFRegistrationFrameConn: newHeldEOFRegistrationFrameConn(
				ackTestFrame(t, key, slowID, &tg.HelpGetConfigRequest{}),
				ackTestFrame(t, key, queuedID, &tg.HelpGetConfigRequest{}),
			),
			protoErrors: make(chan int32),
		}
		retry := make(chan struct{})
		if !registered {
			frames.frames = append(frames.frames, ackTestFrame(t, key, retryID, &tg.HelpGetConfigRequest{}))
			frames.before = func(served int) {
				if served == 2 {
					<-retry
				}
			}
		}
		release := make(chan struct{})
		var handled []int64
		server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
			handled = append(handled, req.MsgID)
			if req.MsgID == slowID {
				<-release
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}), nil)
		ctx := t.Context()
		served := make(chan error, 1)
		go func() { served <- server.serveConnWithContexts(ctx, ctx, frames, netip.Addr{}, nil, nil) }()
		synctest.Wait()
		time.Sleep(ackDelay)
		synctest.Wait()
		if !hasAckMessageID(t, frames.registrationTestFrameConn, key, queuedID) {
			t.Error("missing queued receipt before expiry")
		}
		if got := len(server.Registry().Conns(7)) == 1; got != registered {
			t.Errorf("registered before expiry = %t, want %t", got, registered)
		}
		time.Sleep(time.Until(expires))
		close(release)
		expectNotFound := func() {
			t.Helper()
			synctest.Wait()
			if frames.closed.Load() || server.Registry().TotalConns() != 0 {
				t.Error("socket must be open and unregistered during the -404 write")
			}
			select {
			case code := <-frames.protoErrors:
				if code != -404 {
					t.Errorf("transport error = %d, want -404", code)
				}
			default:
				t.Error("missing -404 for expired temporary key")
			}
			synctest.Wait()
		}
		expectNotFound()
		if !registered {
			close(retry)
			expectNotFound()
		}
		if frames.closed.Load() != registered {
			t.Errorf("socket closed after -404 = %t, want %t", frames.closed.Load(), registered)
		}
		frames.releaseEOF()
		if err := <-served; (registered && err != nil) || (!registered && !isClientCloseError(err)) {
			t.Errorf("unexpected serve error: %v", err)
		}
		if !slices.Equal(handled, []int64{slowID}) {
			t.Errorf("handled %v, want only first request", handled)
		}
	})
}

type readAheadHoldReleaseStore struct {
	key     tdcrypto.AuthKey
	lookups atomic.Int32
}

func (s *readAheadHoldReleaseStore) Save(context.Context, tdcrypto.AuthKey) error { return nil }

func (s *readAheadHoldReleaseStore) Get(context.Context, [8]byte, time.Duration) (tdcrypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	return s.key, 0, false, PendingLogin{}, true, nil
}

func (s *readAheadHoldReleaseStore) Resolve(_ context.Context, id [8]byte, _ time.Duration) (AuthKeyResolution, bool, error) {
	if id != s.key.ID {
		return AuthKeyResolution{}, false, nil
	}
	if s.lookups.Add(1) == 2 {
		// The bind frame's temporary key disappeared before dispatch; the
		// following read-ahead frame resolves against the current valid key.
		return AuthKeyResolution{}, false, nil
	}
	return NewTemporaryAuthKeyResolution(s.key, s.key.IntID(), 0, false, PendingLogin{}, time.Now().Add(time.Hour)), true, nil
}

func (s *readAheadHoldReleaseStore) Touch(context.Context, [8]byte) error { return nil }

func TestMissingBindingFrameDoesNotBlockLaterReadAheadAck(t *testing.T) {
	t.Parallel()

	key := ackTestKey()
	store := &readAheadHoldReleaseStore{key: key}
	firstID, bindingID, laterID := int64(1<<32), int64(2<<32), int64(3<<32)
	frames := &thirdFrameReadConn{
		heldEOFRegistrationFrameConn: newHeldEOFRegistrationFrameConn(
			authorizationFrame(t, key, 42, firstID, &tg.HelpGetConfigRequest{}),
			ackTestFrame(t, key, bindingID, &tg.AuthBindTempAuthKeyRequest{}),
			ackTestFrame(t, key, laterID, &tg.HelpGetConfigRequest{}),
		),
		thirdFrameRead: make(chan struct{}),
	}
	t.Cleanup(frames.releaseEOF)

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	t.Cleanup(release)
	laterHandled := make(chan struct{})
	var bindingHandled atomic.Int32
	sink := &serverErrorLogSink{}
	server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
		switch req.MsgID {
		case firstID:
			close(firstStarted)
			<-releaseFirst
		case bindingID:
			bindingHandled.Add(1)
		case laterID:
			close(laterHandled)
		}
		return c.SendResult(req, &tg.BoolTrue{})
	}), slog.New(sink))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	diagnostics := newTransportCloseDiagnostics(transportTCP, "missing-binding", time.Now())
	served := make(chan error, 1)
	go func() {
		served <- server.serveConnModeWithDiagnostics(ctx, ctx, frames, netip.Addr{}, nil, nil, true, server.handler, diagnostics)
	}()
	select {
	case <-firstStarted:
	case <-ctx.Done():
		t.Fatal("slow RPC did not start")
	}
	select {
	case <-frames.thirdFrameRead:
	case <-ctx.Done():
		t.Fatal("peer reader did not receive the later frame")
	}
	select {
	case <-time.After(ackDelay + 200*time.Millisecond):
	case <-ctx.Done():
		t.Fatal("timed out waiting for the later read-ahead ACK")
	}
	if !hasAckMessageID(t, frames.registrationTestFrameConn, key, laterID) {
		t.Fatalf("later frame %d was not acknowledged while the slow RPC was running", laterID)
	}

	release()
	select {
	case <-laterHandled:
	case <-ctx.Done():
		t.Fatal("later frame was not dispatched after the missing-key frame")
	}
	frames.releaseEOF()
	select {
	case err := <-served:
		if !isClientCloseError(err) {
			t.Fatalf("serveConnWithContexts = %v, want clean EOF", err)
		}
	case <-ctx.Done():
		t.Fatal("serveConnWithContexts did not finish")
	}
	if got := bindingHandled.Load(); got != 0 {
		t.Fatalf("missing-key binding handler calls = %d, want 0", got)
	}
	requireQueuedFrameLog(t, sink, diagnostics, "missing at prefetch")
	requireLogAttrs(t, sink, "missing at prefetch", map[string]any{
		"msg_id": bindingID, "user_id": int64(0), "auth_key_id": hex.EncodeToString(key.ID[:]),
	})
}

// failedPrefetchStore fails the second lookup, which is the reader's prefetch of
// the bind frame behind a running request.
type failedPrefetchStore struct {
	readAheadHoldReleaseStore
}

func (s *failedPrefetchStore) Resolve(_ context.Context, _ [8]byte, _ time.Duration) (AuthKeyResolution, bool, error) {
	if s.lookups.Add(1) == 2 {
		return AuthKeyResolution{}, false, &pgconn.PgError{Code: "08006", Message: "private store detail"}
	}
	return NewTemporaryAuthKeyResolution(s.key, s.key.IntID(), 0, false, PendingLogin{}, time.Now().Add(time.Hour)), true, nil
}

func TestFailedBindingPrefetchKeepsReadAheadFramesUnacknowledged(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := ackTestKey()
		store := &failedPrefetchStore{readAheadHoldReleaseStore{key: key}}
		firstID, bindingID, laterID := int64(1<<32), int64(2<<32), int64(3<<32)
		frames := newHeldEOFRegistrationFrameConn(
			ackTestFrame(t, key, firstID, &tg.HelpGetConfigRequest{}),
			ackTestFrame(t, key, bindingID, &tg.AuthBindTempAuthKeyRequest{}),
			ackTestFrame(t, key, laterID, &tg.HelpGetConfigRequest{}),
		)
		releaseFirst := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
		t.Cleanup(func() {
			release()
			frames.releaseEOF()
		})
		var handled []int64
		sink := &serverErrorLogSink{}
		server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
			handled = append(handled, req.MsgID)
			if req.MsgID == firstID {
				<-releaseFirst
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}), slog.New(sink))
		served := make(chan error, 1)
		go func() {
			served <- server.serveConnWithContexts(t.Context(), t.Context(), frames, netip.Addr{}, nil, nil)
		}()

		time.Sleep(2 * ackDelay)
		synctest.Wait()
		if got := store.lookups.Load(); got != 2 {
			t.Fatalf("key reads = %d, want the first frame's and the failed prefetch", got)
		}
		if !hasAckMessageID(t, frames.registrationTestFrameConn, key, firstID) {
			t.Error("running request was not acknowledged")
		}
		for _, id := range []int64{bindingID, laterID} {
			if hasAckMessageID(t, frames.registrationTestFrameConn, key, id) {
				t.Errorf("frame %d was acknowledged after the failed prefetch", id)
			}
		}
		requireLogAttrs(t, sink, "binding prefetch auth key lookup failed", map[string]any{
			"error": "internal", "cause": "PostgreSQL connection failure (SQLSTATE 08006)",
		})

		release()
		synctest.Wait()
		frames.releaseEOF()
		if err := <-served; !isClientCloseError(err) {
			t.Fatalf("serveConnWithContexts = %v, want clean EOF", err)
		}
		if want := []int64{firstID, bindingID, laterID}; !slices.Equal(handled, want) {
			t.Errorf("handled %v, want %v", handled, want)
		}
	})
}

type movedRegistrationAckStore struct {
	key              tdcrypto.AuthKey
	lookups          atomic.Int32
	registrationRead chan struct{}
	releaseRead      chan struct{}
	releaseOnce      sync.Once
}

func (s *movedRegistrationAckStore) Save(context.Context, tdcrypto.AuthKey) error { return nil }

func (s *movedRegistrationAckStore) Get(context.Context, [8]byte, time.Duration) (tdcrypto.AuthKey, int64, bool, PendingLogin, bool, error) {
	return s.key, 0, false, PendingLogin{}, true, nil
}

func (s *movedRegistrationAckStore) Resolve(_ context.Context, id [8]byte, _ time.Duration) (AuthKeyResolution, bool, error) {
	if id != s.key.ID {
		return AuthKeyResolution{}, false, nil
	}
	switch s.lookups.Add(1) {
	case 1, 2:
		return NewPermanentAuthKeyResolution(s.key, 7, false, PendingLogin{}), true, nil
	case 3:
		return NewPermanentAuthKeyResolution(s.key, 8, false, PendingLogin{}), true, nil
	case 4:
		close(s.registrationRead)
		<-s.releaseRead
		return NewPermanentAuthKeyResolution(s.key, 9, false, PendingLogin{}), true, nil
	default:
		return NewPermanentAuthKeyResolution(s.key, 9, false, PendingLogin{}), true, nil
	}
}

func (s *movedRegistrationAckStore) Touch(context.Context, [8]byte) error { return nil }

func (s *movedRegistrationAckStore) releaseRegistrationRead() {
	s.releaseOnce.Do(func() { close(s.releaseRead) })
}

func TestReadAheadAckWaitsForItsFrameRegistration(t *testing.T) {
	for _, container := range []bool{false, true} {
		name := "standalone"
		if container {
			name = "container"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			key := ackTestKey()
			store := &movedRegistrationAckStore{
				key: key, registrationRead: make(chan struct{}), releaseRead: make(chan struct{}),
			}
			firstID, readAheadID := int64(2<<32), int64(3<<32)
			var readAheadBody bin.Encoder = &tg.HelpGetConfigRequest{}
			wantAckID := readAheadID
			if container {
				var inner bin.Buffer
				if err := readAheadBody.Encode(&inner); err != nil {
					t.Fatalf("encode container request: %v", err)
				}
				wantAckID = 4 << 32
				readAheadBody = &proto.MessageContainer{Messages: []proto.Message{{
					ID: wantAckID, SeqNo: 1, Bytes: inner.Len(), Body: inner.Copy(),
				}}}
			}
			frames := newHeldEOFRegistrationFrameConn(
				authorizationFrame(t, key, 42, firstID, &tg.HelpGetConfigRequest{}),
				ackTestFrame(t, key, readAheadID, readAheadBody),
			)
			t.Cleanup(func() {
				store.releaseRegistrationRead()
				frames.releaseEOF()
			})
			var handled atomic.Int32
			server := New(exchange.PrivateKey{}, 2, store, HandlerFunc(func(c *Conn, req *Request) error {
				handled.Add(1)
				return c.SendResult(req, &tg.BoolTrue{})
			}), nil)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			served := make(chan error, 1)
			go func() {
				served <- server.serveConnWithContexts(ctx, ctx, frames, netip.Addr{}, nil, nil)
			}()
			select {
			case <-store.registrationRead:
			case <-ctx.Done():
				t.Fatal("moved-binding registration read did not block")
			}
			select {
			case <-time.After(ackDelay + 200*time.Millisecond):
			case <-ctx.Done():
				t.Fatal("timed out waiting for the read-ahead acknowledgement delay")
			}
			if hasAckMessageID(t, frames.registrationTestFrameConn, key, wantAckID) {
				t.Fatalf("read-ahead message %d was acknowledged before its registration decision", wantAckID)
			}

			store.releaseRegistrationRead()
			select {
			case err := <-served:
				if err != nil {
					t.Fatalf("serveConnWithContexts = %v, want clean binding-move refusal", err)
				}
			case <-ctx.Done():
				t.Fatal("serveConnWithContexts did not finish after registration was refused")
			}
			if got := handled.Load(); got != 1 {
				t.Fatalf("handler calls = %d, want only the registered first frame", got)
			}
			if hasAckMessageID(t, frames.registrationTestFrameConn, key, wantAckID) {
				t.Fatalf("refused read-ahead message %d was acknowledged", wantAckID)
			}
		})
	}
}

// lockedLogSink records slog records from any goroutine.
type lockedLogSink struct {
	mu      sync.Mutex
	records []serverErrorLogRecord
}

func (*lockedLogSink) Enabled(context.Context, slog.Level) bool { return true }

func (s *lockedLogSink) Handle(_ context.Context, record slog.Record) error {
	attrs := make(map[string]any)
	record.Attrs(func(attr slog.Attr) bool {
		attrs[attr.Key] = attr.Value.Any()
		return true
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, serverErrorLogRecord{message: record.Message, level: record.Level, attrs: attrs})
	return nil
}

func (s *lockedLogSink) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s *lockedLogSink) WithGroup(string) slog.Handler      { return s }

// failAfterConn delivers its frames, accepts the first ok sends and fails every
// later one, while Close always succeeds.
type failAfterConn struct {
	frames  [][]byte
	ok      int
	sendErr error

	mu    sync.Mutex
	sends int
}

func (c *failAfterConn) Recv(_ context.Context, b *bin.Buffer) error {
	if len(c.frames) == 0 {
		return io.EOF
	}
	b.ResetTo(slices.Clone(c.frames[0]))
	c.frames = c.frames[1:]
	return nil
}

func (c *failAfterConn) Send(context.Context, *bin.Buffer) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sends++
	if c.sends > c.ok {
		return c.sendErr
	}
	return nil
}

func (*failAfterConn) Close() error { return nil }

type failAckEncryptionReader struct {
	reads int
	err   error
}

func (r *failAckEncryptionReader) Read(p []byte) (int, error) {
	if r.reads >= 2 {
		return 0, r.err
	}
	r.reads++
	clear(p)
	return len(p), nil
}

// TestFailedAckLogPreservesSendClassification verifies that a failed ack
// retains its RPC type without turning an encryption failure into a transport
// failure. Only an error returned by the socket write is transport-classified.
func TestFailedAckLogPreservesSendClassification(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name              string
		writeErr          error
		encryptErr        error
		wantCause         requestFailureCause
		wantError         string
		wantErrorCategory RPCResultClass
		wantSends         int
	}{
		{
			name:              "write deadline",
			writeErr:          os.ErrDeadlineExceeded,
			wantCause:         requestFailureTransport,
			wantError:         "transport",
			wantErrorCategory: RPCResultTransportFailure,
			wantSends:         3,
		},
		{
			name:              "encryption failure",
			encryptErr:        errors.New("PRIVATE-ACK-ENCRYPT-DETAIL"),
			wantCause:         requestFailureOther,
			wantError:         "internal",
			wantErrorCategory: RPCResultInternal,
			wantSends:         1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			const rawWriteError = "PRIVATE-ACK-WRITE-DETAIL"
			const rawEncryptError = "PRIVATE-ACK-ENCRYPT-DETAIL"

			key := ackTestKey()
			store := NewMemoryAuthKeyStore()
			if err := store.Save(context.Background(), key); err != nil {
				t.Fatalf("save key: %v", err)
			}
			handler := HandlerFunc(func(c *Conn, req *Request) error {
				time.Sleep(ackDelay + 250*time.Millisecond)
				return c.SendResult(req, &tg.NearestDC{Country: "NL", ThisDC: 2, NearestDC: 2})
			})
			sink := &lockedLogSink{}
			srv := New(exchange.PrivateKey{}, 2, store, handler, slog.New(sink))
			if test.encryptErr != nil {
				srv.cipher = tdcrypto.NewServerCipher(&failAckEncryptionReader{err: test.encryptErr})
			}
			conn := &failAfterConn{
				frames:  [][]byte{ackTestFrame(t, key, 1<<32, &tg.HelpGetNearestDCRequest{})},
				ok:      1,
				sendErr: test.writeErr,
			}
			if err := srv.ServeConn(context.Background(), conn); err == nil {
				t.Fatal("ServeConn returned nil after its writes failed")
			}
			conn.mu.Lock()
			sends := conn.sends
			conn.mu.Unlock()
			if sends != test.wantSends {
				t.Fatalf("transport sends = %d, want %d", sends, test.wantSends)
			}

			sink.mu.Lock()
			defer sink.mu.Unlock()
			for _, r := range sink.records {
				if r.message != "server operation failed" || r.attrs["operation"] != "msgs_ack" {
					continue
				}
				if r.attrs["category"] != string(serverFailureRequest) {
					t.Fatalf("msgs_ack failure category = %v, want %s", r.attrs["category"], serverFailureRequest)
				}
				for key, want := range map[string]any{
					"rpc_method":     UnknownRPCMethod,
					"rpc_type_id":    uint64(tg.HelpGetNearestDCRequestTypeID),
					"request_id":     int64(0),
					"error_category": string(test.wantErrorCategory),
					"cause":          string(test.wantCause),
					"error":          test.wantError,
				} {
					if got := r.attrs[key]; got != want {
						t.Errorf("msgs_ack %s = %v, want %v", key, got, want)
					}
				}
				if strings.Contains(r.message+fmt.Sprint(r.attrs), rawWriteError) ||
					strings.Contains(r.message+fmt.Sprint(r.attrs), rawEncryptError) {
					t.Errorf("msgs_ack failure log exposed raw error: %+v", r)
				}
				return
			}
			t.Fatalf("no server failure logged for the failed msgs_ack write: %+v", sink.records)
		})
	}
}

func TestLateReadAheadAckKeepsDispatchedLeafType(t *testing.T) {
	t.Parallel()

	key := ackTestKey()
	const messageID = 1 << 32
	c := &Conn{authKey: key, sessionID: 42}
	t.Cleanup(func() {
		c.stopAcks()
		c.writeMu.Lock()
		if c.ackTimer != nil {
			c.ackTimer.Stop()
		}
		c.writeMu.Unlock()
	})

	// handleWithHandler records the top-level ID, then dispatch unwraps to the
	// leaf. A delayed read-ahead enqueue must not restore that outer wrapper.
	req := &Request{MsgID: messageID}
	c.queueInitialRPCAck(req, tg.InvokeWithLayerRequestTypeID)
	c.queueRPCAck(req, tg.AuthSignUpRequestTypeID)
	c.queueBoundAckRecords(key.ID, 42, queuedAck{
		messageID:   messageID,
		rpcTypeID:   tg.InvokeWithLayerRequestTypeID,
		typeIDKnown: true,
	})

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if len(c.pendingAcks) != 1 {
		t.Fatalf("pending acks = %+v, want one ack", c.pendingAcks)
	}
	if got, want := c.pendingAcks[0].rpcTypeID, uint32(tg.AuthSignUpRequestTypeID); got != want {
		t.Fatalf("RPC type ID = %#x, want dispatched leaf %#x", got, want)
	}
}
