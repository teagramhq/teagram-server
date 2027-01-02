package mtproto_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/teagramhq/teagram-server/internal/mtproto"
)

// keyRingStore resolves every key it holds, bound to user, so one connection
// can switch auth keys between frames.
type keyRingStore struct {
	keys map[[8]byte]crypto.AuthKey
	user int64
}

func (s *keyRingStore) Save(context.Context, crypto.AuthKey) error { return nil }
func (s *keyRingStore) Touch(context.Context, [8]byte) error       { return nil }

func (s *keyRingStore) Get(_ context.Context, id [8]byte, _ time.Duration) (crypto.AuthKey, int64, bool, mtproto.PendingLogin, bool, error) {
	key, ok := s.keys[id]
	return key, s.user, false, mtproto.PendingLogin{}, ok, nil
}

// countingHandler counts handler invocations per request msg_id and answers
// each through reply.
type countingHandler struct {
	calls map[int64]int
	reply func(c *mtproto.Conn, req *mtproto.Request, call int) error
}

func (h *countingHandler) OnMessage(c *mtproto.Conn, req *mtproto.Request) error {
	if h.calls == nil {
		h.calls = map[int64]int{}
	}
	h.calls[req.MsgID]++
	return h.reply(c, req, h.calls[req.MsgID])
}

// serveReplayFrames serves frames on one connection and returns the server
// bodies decrypted under replyKey, or nil when replyKey is the zero key.
func serveReplayFrames(t *testing.T, keys mtproto.AuthKeyStore, h mtproto.Handler, replyKey crypto.AuthKey, frames ...[]byte) [][]byte {
	t.Helper()
	srv := mtproto.New(exchange.PrivateKey{}, 2, keys, h, nil)
	conn := &recordingFrameConn{frames: frames}
	if err := srv.ServeConn(context.Background(), conn); !errors.Is(err, io.EOF) {
		t.Fatalf("ServeConn = %v, want io.EOF once the script is exhausted", err)
	}
	if replyKey.Zero() {
		return nil
	}
	return conn.replies(t, replyKey)
}

// resultsFor returns every rpc_result payload addressed to msgID, in wire order.
func resultsFor(bodies [][]byte, msgID int64) [][]byte {
	var out [][]byte
	for _, body := range bodies {
		var res proto.Result
		if err := res.Decode(&bin.Buffer{Buf: body}); err != nil {
			continue
		}
		if res.RequestMessageID == msgID {
			out = append(out, res.Result)
		}
	}
	return out
}

func badMsgCodes(bodies [][]byte, msgID int64) []int {
	var out []int
	for _, body := range bodies {
		var bad mt.BadMsgNotification
		if err := bad.Decode(&bin.Buffer{Buf: body}); err != nil {
			continue
		}
		if bad.BadMsgID == msgID {
			out = append(out, bad.ErrorCode)
		}
	}
	return out
}

func encodeTL(t *testing.T, e bin.Encoder) []byte {
	t.Helper()
	var b bin.Buffer
	if err := e.Encode(&b); err != nil {
		t.Fatalf("encode %T: %v", e, err)
	}
	return b.Copy()
}

// revokingReply answers the first execution with boolTrue and any later one
// the way a handler answers on a key that execution unbound.
func revokingReply(c *mtproto.Conn, req *mtproto.Request, call int) error {
	if call == 1 {
		return c.SendResult(req, &tg.BoolTrue{})
	}
	return c.SendErr(req, tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
}

// TestResentRequestIsAnsweredFromFirstExecution covers a client retransmitting
// a self-revoking RPC under the same msg_id. The first execution unbinds the
// key, so the resend arrives on an unbound key: it must get the first copy's
// boolTrue back, never run the handler a second time.
func TestResentRequestIsAnsweredFromFirstExecution(t *testing.T) {
	t.Parallel()
	key := rebindTestKey()
	// The first frame runs while the key is bound to 7; its resend finds the
	// key bound to nobody, after the revoking execution.
	var served int
	keys := &bindingKeyStore{key: key, users: []int64{7, 0}, frame: &served}
	h := &countingHandler{reply: revokingReply}

	const msgID = 1 << 32
	request := &tg.AccountResetAuthorizationRequest{Hash: mtproto.AuthKeyIDInt64(key.ID)}
	srv := mtproto.New(exchange.PrivateKey{}, 2, keys, h, nil)
	conn := &recordingFrameConn{
		frames: [][]byte{
			clientFrame(t, key, 42, msgID, request),
			clientFrame(t, key, 42, msgID, request),
		},
		before: func(n int) { served = n },
	}
	if err := srv.ServeConn(context.Background(), conn); !errors.Is(err, io.EOF) {
		t.Fatalf("ServeConn = %v, want io.EOF once the script is exhausted", err)
	}
	bodies := conn.replies(t, key)

	if got := h.calls[msgID]; got != 1 {
		t.Fatalf("handler ran %d times for one msg_id, want 1", got)
	}
	results := resultsFor(bodies, msgID)
	if len(results) != 2 {
		t.Fatalf("got %d results for the msg_id, want 2 (original and resend)", len(results))
	}
	want := encodeTL(t, &tg.BoolTrue{})
	for i, res := range results {
		if string(res) != string(want) {
			t.Fatalf("result %d = %x, want boolTrue %x", i, res, want)
		}
	}
}

// TestResentRequestIsNotAnsweredToAnotherUser covers one key and session moving
// from one user to another. A result produced for a signed-in user goes back
// only to that user or, on a key with nobody signed in, to a resend of the
// request that removed that user. One produced while nobody was signed in goes
// back to whoever holds the key and session.
func TestResentRequestIsNotAnsweredToAnotherUser(t *testing.T) {
	t.Parallel()
	key := rebindTestKey()
	const msgID = 1 << 32

	for _, tt := range []struct {
		name    string
		request bin.Encoder
		// users is the key's user at the original and at each resend.
		users []int64
		// signsIn is the user the original execution signs in, if any.
		signsIn int64
		// answers counts the original and the resends that get its result.
		answers int
	}{
		{
			name:    "ordinary request",
			request: &tg.HelpGetConfigRequest{},
			users:   []int64{7, 0, 9},
			answers: 1,
		},
		{
			name:    "self-revocation",
			request: &tg.AccountResetAuthorizationRequest{Hash: mtproto.AuthKeyIDInt64(key.ID)},
			users:   []int64{7, 0, 9},
			answers: 2,
		},
		{
			name:    "request run before anyone signed in",
			request: &tg.HelpGetConfigRequest{},
			users:   []int64{0, 7, 0, 9},
			answers: 4,
		},
		{
			name:    "sign-in",
			request: &tg.HelpGetConfigRequest{},
			users:   []int64{0, 7, 0, 9},
			signsIn: 7,
			answers: 2,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var served int
			keys := &bindingKeyStore{key: key, users: tt.users, frame: &served}
			h := &countingHandler{reply: func(c *mtproto.Conn, req *mtproto.Request, _ int) error {
				if tt.signsIn != 0 {
					req.RecordSignedInUser(tt.signsIn)
					c.RecordAuthorizationBinding(tt.signsIn)
				}
				return c.SendResult(req, &tg.BoolTrue{})
			}}
			conn := &recordingFrameConn{before: func(n int) { served = n }}
			for range tt.users {
				conn.frames = append(conn.frames, clientFrame(t, key, 42, msgID, tt.request))
			}
			srv := mtproto.New(exchange.PrivateKey{}, 2, keys, h, nil)
			if err := srv.ServeConn(context.Background(), conn); !errors.Is(err, io.EOF) {
				t.Fatalf("ServeConn = %v, want io.EOF once the script is exhausted", err)
			}
			if got := h.calls[msgID]; got != 1 {
				t.Fatalf("handler ran %d times for one msg_id, want 1", got)
			}
			if got := len(resultsFor(conn.replies(t, key), msgID)); got != tt.answers {
				t.Fatalf("got %d results for the msg_id, want %d", got, tt.answers)
			}
		})
	}
}

// TestContainerSignUpResultBelongsToSignedUpUser covers a container admitted
// for one user whose entries clear that user and sign up another. The signup's
// stored result answers the user it created, not the one the frame arrived as.
func TestContainerSignUpResultBelongsToSignedUpUser(t *testing.T) {
	t.Parallel()
	const signInID, signUpID = 1 << 32, 1<<32 + 4
	const userA, userB = 7, 9

	for _, tt := range []struct {
		name     string
		resendAs int64
		answers  int
	}{
		{name: "resent as the signed up user", resendAs: userB, answers: 2},
		{name: "resent as the previous user", resendAs: userA, answers: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			key := rebindTestKey()
			signIn := encodeTL(t, &tg.AuthSignInRequest{PhoneNumber: "b"})
			signUp := encodeTL(t, &tg.AuthSignUpRequest{PhoneNumber: "b"})
			container := &proto.MessageContainer{Messages: []proto.Message{
				{ID: signInID, SeqNo: 1, Bytes: len(signIn), Body: signIn},
				{ID: signUpID, SeqNo: 3, Bytes: len(signUp), Body: signUp},
			}}
			var served int
			keys := &bindingKeyStore{key: key, users: []int64{userA, tt.resendAs}, frame: &served}
			h := &countingHandler{reply: func(c *mtproto.Conn, req *mtproto.Request, _ int) error {
				if req.MsgID == signUpID {
					req.RecordSignedInUser(userB)
					c.RecordAuthorizationBinding(userB)
				}
				return c.SendResult(req, &tg.BoolTrue{})
			}}
			conn := &recordingFrameConn{
				frames: [][]byte{
					clientFrame(t, key, 42, signUpID+4, container),
					clientFrame(t, key, 42, signUpID, &tg.AuthSignUpRequest{PhoneNumber: "b"}),
				},
				before: func(n int) { served = n },
			}
			srv := mtproto.New(exchange.PrivateKey{}, 2, keys, h, nil)
			if err := srv.ServeConn(context.Background(), conn); !errors.Is(err, io.EOF) {
				t.Fatalf("ServeConn = %v, want io.EOF once the script is exhausted", err)
			}
			if got := h.calls[signUpID]; got != 1 {
				t.Fatalf("signup ran %d times, want 1", got)
			}
			if got := len(resultsFor(conn.replies(t, key), signUpID)); got != tt.answers {
				t.Fatalf("got %d signup results, want %d", got, tt.answers)
			}
		})
	}
}

// TestSignInDoesNotClaimLaterFrames covers a request served on an unbound key
// after a sign-in: its answer belongs to nobody, so its resend is answered.
func TestSignInDoesNotClaimLaterFrames(t *testing.T) {
	t.Parallel()
	key := rebindTestKey()
	const signInID, laterID = 1 << 32, 1<<32 + 4
	h := &countingHandler{reply: func(c *mtproto.Conn, req *mtproto.Request, _ int) error {
		if req.MsgID == signInID {
			c.RecordAuthorizationBinding(7)
		}
		return c.SendResult(req, &tg.BoolTrue{})
	}}
	bodies := serveReplayFrames(t, &bindingKeyStore{key: key, users: []int64{0}}, h, key,
		clientFrame(t, key, 42, signInID, &tg.HelpGetConfigRequest{}),
		clientFrame(t, key, 42, laterID, &tg.HelpGetConfigRequest{}),
		clientFrame(t, key, 42, laterID, &tg.HelpGetConfigRequest{}),
	)
	if got := len(resultsFor(bodies, laterID)); got != 2 {
		t.Fatalf("got %d results for the later request, want 2", got)
	}
}

func TestResentRequestUsesCurrentDeclaredLayer(t *testing.T) {
	t.Parallel()
	key := rebindTestKey()
	const (
		sessionID = 42
		firstID   = 1 << 32
	)
	keys := &bindingKeyStore{key: key, users: []int64{7}}
	h := &countingHandler{reply: sendLayeredReplayReply}
	srv := mtproto.New(exchange.PrivateKey{}, 2, keys, mtproto.UnpackInvoke(h), nil)
	conn := &recordingFrameConn{frames: [][]byte{
		clientFrame(t, key, sessionID, firstID, &tg.InvokeWithLayerRequest{Layer: 228, Query: &tg.HelpGetConfigRequest{}}),
		clientFrame(t, key, sessionID, firstID+4, &tg.InvokeWithLayerRequest{Layer: 233, Query: &tg.HelpGetConfigRequest{}}),
		clientFrame(t, key, sessionID, firstID, &tg.InvokeWithLayerRequest{Layer: 228, Query: &tg.HelpGetConfigRequest{}}),
	}}
	if err := srv.ServeConn(context.Background(), conn); !errors.Is(err, io.EOF) {
		t.Fatalf("ServeConn = %v, want io.EOF once the script is exhausted", err)
	}
	bodies := conn.replies(t, key)
	if got := h.calls[firstID]; got != 1 {
		t.Fatalf("handler ran %d times for one msg_id, want 1", got)
	}
	results := resultsFor(bodies, firstID)
	if len(results) != 2 {
		t.Fatalf("got %d results for the msg_id, want original and replay", len(results))
	}
	assertReplyHeaderResultLayer(t, results[0], 0x1b97dd66)
	assertReplyHeaderResultLayer(t, results[1], tg.MessageReplyHeaderTypeID)
}

func TestChangedLayerReplayOutsideSourceWindowIsDropped(t *testing.T) {
	t.Parallel()
	key := rebindTestKey()
	const (
		sessionID = 42
		firstID   = 1 << 32
	)
	h := &countingHandler{reply: sendLayeredReplayReply}
	frames := [][]byte{
		clientFrame(t, key, sessionID, firstID, &tg.InvokeWithLayerRequest{Layer: 228, Query: &tg.HelpGetConfigRequest{}}),
	}
	// More than the bounded source-encoder window passes between the original
	// answer and the layer switch. Its cached wire response remains available
	// for same-layer retries, but a cross-layer retry must not use that schema.
	for i := 1; i <= 33; i++ {
		frames = append(frames, clientFrame(t, key, sessionID, firstID+int64(i)*4, &tg.InvokeWithLayerRequest{Layer: 228, Query: &tg.HelpGetConfigRequest{}}))
	}
	frames = append(frames,
		clientFrame(t, key, sessionID, firstID, &tg.InvokeWithLayerRequest{Layer: 228, Query: &tg.HelpGetConfigRequest{}}),
		clientFrame(t, key, sessionID, firstID+34*4, &tg.InvokeWithLayerRequest{Layer: 233, Query: &tg.HelpGetConfigRequest{}}),
		clientFrame(t, key, sessionID, firstID, &tg.InvokeWithLayerRequest{Layer: 228, Query: &tg.HelpGetConfigRequest{}}),
	)
	srv := mtproto.New(exchange.PrivateKey{}, 2, &bindingKeyStore{key: key, users: []int64{7}}, mtproto.UnpackInvoke(h), nil)
	conn := &recordingFrameConn{frames: frames}
	if err := srv.ServeConn(context.Background(), conn); !errors.Is(err, io.EOF) {
		t.Fatalf("ServeConn = %v, want io.EOF once the script is exhausted", err)
	}
	bodies := conn.replies(t, key)
	if got := h.calls[firstID]; got != 1 {
		t.Fatalf("handler ran %d times for one msg_id, want 1", got)
	}
	results := resultsFor(bodies, firstID)
	if len(results) != 2 {
		t.Fatalf("got %d results for the original and same-layer replay, want 2", len(results))
	}
	assertReplyHeaderResultLayer(t, results[0], 0x1b97dd66)
	assertReplyHeaderResultLayer(t, results[1], 0x1b97dd66)
	if codes := badMsgCodes(bodies, firstID); len(codes) != 0 {
		t.Fatalf("bad_msg codes for cross-layer replay = %v, want none", codes)
	}
}

// TestResentDifferenceUsesReceivingLayerForm pins that one stored
// updates.difference is replayed in the form of the layer the connection
// declares when it resends.
func TestResentDifferenceUsesReceivingLayerForm(t *testing.T) {
	t.Parallel()
	key := rebindTestKey()
	const (
		sessionID = 42
		firstID   = 1 << 32
	)
	h := &countingHandler{reply: sendDifferenceReplayReply}
	declare := func(msgID int64, layer int) []byte {
		return clientFrame(t, key, sessionID, msgID, &tg.InvokeWithLayerRequest{Layer: layer, Query: &tg.HelpGetConfigRequest{}})
	}
	srv := mtproto.New(exchange.PrivateKey{}, 2, &bindingKeyStore{key: key, users: []int64{7}}, mtproto.UnpackInvoke(h), nil)
	conn := &recordingFrameConn{frames: [][]byte{
		declare(firstID, 233),
		declare(firstID+4, 234),
		declare(firstID, 234),
		declare(firstID+8, 231),
		declare(firstID, 231),
	}}
	if err := srv.ServeConn(context.Background(), conn); !errors.Is(err, io.EOF) {
		t.Fatalf("ServeConn = %v, want io.EOF once the script is exhausted", err)
	}
	if got := h.calls[firstID]; got != 1 {
		t.Fatalf("handler ran %d times for one msg_id, want 1", got)
	}
	results := resultsFor(conn.replies(t, key), firstID)
	want := []uint32{0x00f49ca0, 0xb78fca40, 0x00f49ca0}
	if len(results) != len(want) {
		t.Fatalf("got %d results, want %d", len(results), len(want))
	}
	for i, result := range results {
		if got := binary.LittleEndian.Uint32(result); got != want[i] {
			t.Errorf("result %d constructor = %#08x, want %#08x", i, got, want[i])
		}
	}
}

// TestLayer233ReplayOutsideSourceWindowIsDropped pins that a 233-form result
// whose source aged out is never sent to the connection after it declares 234.
func TestLayer233ReplayOutsideSourceWindowIsDropped(t *testing.T) {
	t.Parallel()
	key := rebindTestKey()
	const (
		sessionID = 42
		firstID   = 1 << 32
	)
	h := &countingHandler{reply: sendDifferenceReplayReply}
	frames := make([][]byte, 0, 36)
	for i := range 34 {
		frames = append(frames, clientFrame(t, key, sessionID, firstID+int64(i)*4, &tg.InvokeWithLayerRequest{Layer: 233, Query: &tg.HelpGetConfigRequest{}}))
	}
	frames = append(frames,
		clientFrame(t, key, sessionID, firstID+34*4, &tg.InvokeWithLayerRequest{Layer: 234, Query: &tg.HelpGetConfigRequest{}}),
		clientFrame(t, key, sessionID, firstID, &tg.InvokeWithLayerRequest{Layer: 234, Query: &tg.HelpGetConfigRequest{}}),
	)
	srv := mtproto.New(exchange.PrivateKey{}, 2, &bindingKeyStore{key: key, users: []int64{7}}, mtproto.UnpackInvoke(h), nil)
	conn := &recordingFrameConn{frames: frames}
	if err := srv.ServeConn(context.Background(), conn); !errors.Is(err, io.EOF) {
		t.Fatalf("ServeConn = %v, want io.EOF once the script is exhausted", err)
	}
	if got := h.calls[firstID]; got != 1 {
		t.Fatalf("handler ran %d times for one msg_id, want 1", got)
	}
	if results := resultsFor(conn.replies(t, key), firstID); len(results) != 1 {
		t.Fatalf("got %d results, want only the original", len(results))
	}
}

func sendDifferenceReplayReply(c *mtproto.Conn, req *mtproto.Request, _ int) error {
	return c.SendResult(req, &tg.UpdatesDifference{})
}

func sendLayeredReplayReply(c *mtproto.Conn, req *mtproto.Request, _ int) error {
	return c.SendResult(req, &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateNewMessage{
			Message: &tg.Message{
				PeerID:  &tg.PeerUser{UserID: 7},
				Date:    1_700_000_000,
				Message: "replay test",
				ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 55},
			},
		}},
	})
}

func assertReplyHeaderResultLayer(t *testing.T, result []byte, wantConstructor uint32) {
	t.Helper()
	constructor := make([]byte, 4)
	binary.LittleEndian.PutUint32(constructor, wantConstructor)
	if !bytes.Contains(result, constructor) {
		t.Fatalf("reply header constructor %#08x is absent from %x", wantConstructor, result)
	}
	decoded := slices.Clone(result)
	for offset := 0; offset+4 <= len(decoded); offset++ {
		if binary.LittleEndian.Uint32(decoded[offset:offset+4]) == 0x1b97dd66 {
			binary.LittleEndian.PutUint32(decoded[offset:offset+4], tg.MessageReplyHeaderTypeID)
		}
	}
	var updates tg.Updates
	if err := updates.Decode(&bin.Buffer{Buf: decoded}); err != nil {
		t.Fatalf("decode replay result with normalized reply header: %v", err)
	}
	for _, update := range updates.Updates {
		if messageUpdate, ok := update.(*tg.UpdateNewMessage); ok {
			message, ok := messageUpdate.Message.(*tg.Message)
			if !ok {
				t.Fatalf("message = %T, want *tg.Message", messageUpdate.Message)
			}
			header, ok := message.ReplyTo.(*tg.MessageReplyHeader)
			if !ok || header.ReplyToMsgID != 55 {
				t.Fatalf("reply header = %#v, want reply id 55", message.ReplyTo)
			}
			return
		}
	}
	t.Fatal("result has no new-message update")
}

// TestResentRequestScopedToKeyAndSession pins that a remembered result never
// answers a request from another session or another auth key.
func TestResentRequestScopedToKeyAndSession(t *testing.T) {
	t.Parallel()
	const msgID = 1 << 32
	request := &tg.HelpGetConfigRequest{}

	t.Run("another session", func(t *testing.T) {
		t.Parallel()
		key := rebindTestKey()
		h := &countingHandler{reply: revokingReply}
		bodies := serveReplayFrames(t, &bindingKeyStore{key: key, users: []int64{7}}, h, key,
			clientFrame(t, key, 42, msgID, request),
			clientFrame(t, key, 43, msgID, request),
		)
		if got := h.calls[msgID]; got != 2 {
			t.Fatalf("handler ran %d times across two sessions, want 2", got)
		}
		results := resultsFor(bodies, msgID)
		if len(results) != 2 || string(results[0]) == string(results[1]) {
			t.Fatalf("second session was answered from the first session's result: %x", results)
		}
	})

	t.Run("another key", func(t *testing.T) {
		t.Parallel()
		keyA, keyB := rebindTestKey(), makeTestKey(0x22)
		keys := &keyRingStore{keys: map[[8]byte]crypto.AuthKey{keyA.ID: keyA, keyB.ID: keyB}, user: 7}
		h := &countingHandler{reply: revokingReply}
		serveReplayFrames(t, keys, h, crypto.AuthKey{},
			clientFrame(t, keyA, 42, msgID, request),
			clientFrame(t, keyB, 42, msgID, request),
		)
		if got := h.calls[msgID]; got != 2 {
			t.Fatalf("handler ran %d times across two keys, want 2", got)
		}
	})

	t.Run("another key after the first is forgotten", func(t *testing.T) {
		t.Parallel()
		keyA, keyB := rebindTestKey(), makeTestKey(0x22)
		keys := &keyRingStore{keys: map[[8]byte]crypto.AuthKey{keyA.ID: keyA, keyB.ID: keyB}, user: 7}
		h := &countingHandler{reply: revokingReply}
		frames := make([][]byte, 0, mtproto.RPCReplayMaxEntries+2)
		for i := range mtproto.RPCReplayMaxEntries + 1 {
			frames = append(frames, clientFrame(t, keyA, 42, msgID+int64(i)*4, request))
		}
		frames = append(frames, clientFrame(t, keyB, 42, msgID, request))
		serveReplayFrames(t, keys, h, crypto.AuthKey{}, frames...)
		if got := h.calls[msgID]; got != 2 {
			t.Fatalf("handler ran %d times across two keys, want 2", got)
		}
	})
}

// TestResentRequestIsRememberedAcrossSwitches: leaving a key and session does
// not forget what ran there, so a resend after coming back runs nothing.
func TestResentRequestIsRememberedAcrossSwitches(t *testing.T) {
	t.Parallel()
	const msgID, otherID = 1 << 32, 2 << 32
	request := &tg.HelpGetConfigRequest{}
	keyA, keyB := rebindTestKey(), makeTestKey(0x22)

	for name, test := range map[string]struct {
		// between are the frames that run before the resend.
		between func(t *testing.T) [][]byte
		// results is how many the request gets in all.
		results int
	}{
		"another session": {
			between: func(t *testing.T) [][]byte {
				t.Helper()
				return [][]byte{clientFrame(t, keyA, 43, otherID, request)}
			},
			results: 2,
		},
		"another key": {
			between: func(t *testing.T) [][]byte {
				t.Helper()
				return [][]byte{clientFrame(t, keyB, 42, otherID, request)}
			},
			results: 2,
		},
		"as many sessions as are kept": {
			between: func(t *testing.T) (frames [][]byte) {
				t.Helper()
				for i := range int64(mtproto.RPCReplayMaxParked) {
					frames = append(frames, clientFrame(t, keyA, 43+i, otherID+4*i, request))
				}
				return frames
			},
			results: 2,
		},
		// The session is forgotten by now, so the resend gets no answer.
		"more sessions than are kept": {
			between: func(t *testing.T) (frames [][]byte) {
				t.Helper()
				for i := range int64(mtproto.RPCReplayMaxParked + 1) {
					frames = append(frames, clientFrame(t, keyA, 43+i, otherID+4*i, request))
				}
				return frames
			},
			results: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			keys := &keyRingStore{keys: map[[8]byte]crypto.AuthKey{keyA.ID: keyA, keyB.ID: keyB}, user: 7}
			h := &countingHandler{reply: revokingReply}
			frames := slices.Concat(
				[][]byte{clientFrame(t, keyA, 42, msgID, request)},
				test.between(t),
				[][]byte{clientFrame(t, keyA, 42, msgID, request)},
			)
			conn := &recordingFrameConn{frames: frames}
			srv := mtproto.New(exchange.PrivateKey{}, 2, keys, h, nil)
			if err := srv.ServeConn(context.Background(), conn); !errors.Is(err, io.EOF) {
				t.Fatalf("ServeConn = %v, want io.EOF once the script is exhausted", err)
			}
			// The request's answers are all under its own key.
			conn.sent = slices.DeleteFunc(conn.sent, func(frame []byte) bool {
				return !bytes.HasPrefix(frame, keyA.ID[:])
			})
			bodies := conn.replies(t, keyA)

			if got := h.calls[msgID]; got != 1 {
				t.Fatalf("handler ran %d times, want 1", got)
			}
			results := resultsFor(bodies, msgID)
			if len(results) != test.results {
				t.Fatalf("got %d results, want %d", len(results), test.results)
			}
			if len(results) == 2 && !slices.Equal(results[0], results[1]) {
				t.Errorf("resend was not answered from the first execution: %x", results)
			}
		})
	}
}

// TestResentRequestStillRunningIsDropped covers a duplicate whose first copy
// has not produced a result: it must neither execute nor be answered.
func TestResentRequestStillRunningIsDropped(t *testing.T) {
	t.Parallel()
	key := rebindTestKey()
	h := &countingHandler{reply: func(*mtproto.Conn, *mtproto.Request, int) error { return nil }}

	const msgID = 1 << 32
	request := &tg.HelpGetConfigRequest{}
	bodies := serveReplayFrames(t, &bindingKeyStore{key: key, users: []int64{7}}, h, key,
		clientFrame(t, key, 42, msgID, request),
		clientFrame(t, key, 42, msgID, request),
	)
	if got := h.calls[msgID]; got != 1 {
		t.Fatalf("handler ran %d times, want 1", got)
	}
	if results := resultsFor(bodies, msgID); len(results) != 0 {
		t.Fatalf("unanswered request produced %d results, want 0", len(results))
	}
}

// TestDuplicateInsideContainerRunsOnce covers the same msg_id twice in one
// container: the second copy is answered with the first copy's result.
func TestDuplicateInsideContainerRunsOnce(t *testing.T) {
	t.Parallel()
	key := rebindTestKey()
	keys := &bindingKeyStore{key: key, users: []int64{7}}
	h := &countingHandler{reply: revokingReply}

	const msgID = 1 << 32
	body := encodeTL(t, &tg.HelpGetConfigRequest{})
	container := &proto.MessageContainer{Messages: []proto.Message{
		{ID: msgID, SeqNo: 1, Bytes: len(body), Body: body},
		{ID: msgID, SeqNo: 1, Bytes: len(body), Body: body},
	}}
	bodies := serveReplayFrames(t, keys, h, key, clientFrame(t, key, 42, msgID+4, container))

	if got := h.calls[msgID]; got != 1 {
		t.Fatalf("handler ran %d times, want 1", got)
	}
	results := resultsFor(bodies, msgID)
	if len(results) != 2 || string(results[0]) != string(results[1]) {
		t.Fatalf("container duplicate results = %x, want two identical", results)
	}
}

// TestServiceMessagesAreNotDeduplicated pins that only content RPCs go through
// the duplicate check: a repeated ping is answered every time.
func TestServiceMessagesAreNotDeduplicated(t *testing.T) {
	t.Parallel()
	key := rebindTestKey()
	h := &countingHandler{reply: revokingReply}

	const msgID = 1 << 32
	bodies := serveReplayFrames(t, &bindingKeyStore{key: key, users: []int64{7}}, h, key,
		clientFrame(t, key, 42, msgID, &mt.PingRequest{PingID: 1}),
		clientFrame(t, key, 42, msgID, &mt.PingRequest{PingID: 1}),
	)
	pongs := 0
	for _, body := range bodies {
		var pong mt.Pong
		if pong.Decode(&bin.Buffer{Buf: body}) == nil && pong.MsgID == msgID {
			pongs++
		}
	}
	if pongs != 2 {
		t.Fatalf("got %d pongs for two pings, want 2", pongs)
	}
}

// TestEvictedRequestIsDropped covers the bound on remembered requests: once
// the oldest entry is evicted, its resend is silently dropped rather than
// executed again or told to retry with a new msg_id.
func TestEvictedRequestIsDropped(t *testing.T) {
	t.Parallel()
	request := &tg.HelpGetConfigRequest{}

	t.Run("entry count", func(t *testing.T) {
		t.Parallel()
		key := rebindTestKey()
		h := &countingHandler{reply: revokingReply}
		const first = 1 << 32
		frames := make([][]byte, 0, mtproto.RPCReplayMaxEntries+2)
		for i := range mtproto.RPCReplayMaxEntries + 1 {
			frames = append(frames, clientFrame(t, key, 42, first+int64(i)*4, request))
		}
		frames = append(frames, clientFrame(t, key, 42, first, request))
		bodies := serveReplayFrames(t, &bindingKeyStore{key: key, users: []int64{7}}, h, key, frames...)

		if got := h.calls[first]; got != 1 {
			t.Fatalf("evicted request ran %d times, want 1", got)
		}
		if codes := badMsgCodes(bodies, first); len(codes) != 0 {
			t.Fatalf("bad_msg codes for evicted resend = %v, want none", codes)
		}
		if results := resultsFor(bodies, first); len(results) != 1 {
			t.Fatalf("evicted request got %d results, want 1", len(results))
		}
	})

	t.Run("total bytes", func(t *testing.T) {
		t.Parallel()
		key := rebindTestKey()
		large := strings.Repeat("x", mtproto.RPCReplayMaxEntryBytes/2)
		h := &countingHandler{reply: func(c *mtproto.Conn, req *mtproto.Request, _ int) error {
			return c.SendResult(req, &mt.RPCError{ErrorCode: 400, ErrorMessage: large})
		}}
		const first = 1 << 32
		n := mtproto.RPCReplayMaxBytes/len(large) + 2
		frames := make([][]byte, 0, n+1)
		for i := range n {
			frames = append(frames, clientFrame(t, key, 42, first+int64(i)*4, request))
		}
		frames = append(frames, clientFrame(t, key, 42, first, request))
		bodies := serveReplayFrames(t, &bindingKeyStore{key: key, users: []int64{7}}, h, key, frames...)

		if got := h.calls[first]; got != 1 {
			t.Fatalf("evicted request ran %d times, want 1", got)
		}
		if codes := badMsgCodes(bodies, first); len(codes) != 0 {
			t.Fatalf("bad_msg codes for evicted resend = %v, want none", codes)
		}
	})
}

func TestUnseenRequestBelowLowWaterGetsTooLow(t *testing.T) {
	t.Parallel()
	key := rebindTestKey()
	h := &countingHandler{reply: revokingReply}
	const first int64 = 1 << 32
	unseen := first - 4
	frames := make([][]byte, 0, mtproto.RPCReplayMaxEntries+2)
	for i := range mtproto.RPCReplayMaxEntries + 1 {
		frames = append(frames, clientFrame(t, key, 42, first+int64(i)*4, &tg.HelpGetConfigRequest{}))
	}
	frames = append(frames, clientFrame(t, key, 42, unseen, &tg.HelpGetConfigRequest{}))
	bodies := serveReplayFrames(t, &bindingKeyStore{key: key, users: []int64{7}}, h, key, frames...)

	if got := h.calls[unseen]; got != 0 {
		t.Fatalf("unseen low-water request ran %d times, want 0", got)
	}
	if codes := badMsgCodes(bodies, unseen); len(codes) != 1 || codes[0] != 16 {
		t.Fatalf("bad_msg codes for unseen low-water request = %v, want [16]", codes)
	}
	if results := resultsFor(bodies, unseen); len(results) != 0 {
		t.Fatalf("unseen low-water request got %d rpc_results, want none", len(results))
	}
}

type rateLimitSeedHandler struct {
	calls []int64
}

func (h *rateLimitSeedHandler) OnMessage(c *mtproto.Conn, req *mtproto.Request) error {
	h.calls = append(h.calls, req.MsgID)
	if len(h.calls) == 1 {
		mtproto.SeedRPCReplayRateLimitForTest(c, req, time.Minute)
	}
	return nil
}

func TestRPCReplayRateLimitIsReturnedOnWire(t *testing.T) {
	t.Parallel()
	key := rebindTestKey()
	h := &rateLimitSeedHandler{}
	const first int64 = 1 << 32
	const limited = first + 4
	bodies := serveReplayFrames(t, &bindingKeyStore{key: key, users: []int64{7}}, h, key,
		clientFrame(t, key, 42, first, &tg.HelpGetConfigRequest{}),
		clientFrame(t, key, 42, limited, &tg.HelpGetConfigRequest{}),
	)

	if len(h.calls) != 1 || h.calls[0] != first {
		t.Fatalf("handler calls = %v, want only priming request %d", h.calls, first)
	}
	results := resultsFor(bodies, limited)
	if len(results) != 1 {
		t.Fatalf("rate-limited request got %d rpc_results, want one", len(results))
	}
	var rpcErr mt.RPCError
	if err := rpcErr.Decode(&bin.Buffer{Buf: results[0]}); err != nil {
		t.Fatalf("decode rate-limit result: %v", err)
	}
	if rpcErr.ErrorCode != 420 || rpcErr.ErrorMessage != "FLOOD_WAIT_60" {
		t.Fatalf("rate-limit error = (%d, %q), want (420, FLOOD_WAIT_60)", rpcErr.ErrorCode, rpcErr.ErrorMessage)
	}
}

// TestOversizedResultIsNotReplayed covers a result over the per-entry cap: it
// is remembered as answered without a body, so its duplicate is dropped.
func TestOversizedResultIsNotReplayed(t *testing.T) {
	t.Parallel()
	key := rebindTestKey()
	huge := strings.Repeat("x", mtproto.RPCReplayMaxEntryBytes+1)
	h := &countingHandler{reply: func(c *mtproto.Conn, req *mtproto.Request, _ int) error {
		return c.SendResult(req, &mt.RPCError{ErrorCode: 400, ErrorMessage: huge})
	}}

	const msgID = 1 << 32
	request := &tg.HelpGetConfigRequest{}
	bodies := serveReplayFrames(t, &bindingKeyStore{key: key, users: []int64{7}}, h, key,
		clientFrame(t, key, 42, msgID, request),
		clientFrame(t, key, 42, msgID, request),
	)
	if got := h.calls[msgID]; got != 1 {
		t.Fatalf("handler ran %d times, want 1", got)
	}
	if results := resultsFor(bodies, msgID); len(results) != 1 {
		t.Fatalf("oversized result answered %d times, want 1", len(results))
	}
}

// Leaving a scope keeps its source encoder, so a resend after coming back is
// answered even when another scope declared a newer layer in between.
func TestResentRequestFollowsLayerDeclaredInAnotherSession(t *testing.T) {
	t.Parallel()
	key := rebindTestKey()
	const msgID, otherID = 1 << 32, 2 << 32
	h := &countingHandler{reply: sendLayeredReplayReply}
	request := clientFrame(t, key, 42, msgID, &tg.InvokeWithLayerRequest{Layer: 228, Query: &tg.HelpGetConfigRequest{}})
	bodies := serveReplayFrames(t, &bindingKeyStore{key: key, users: []int64{7}}, mtproto.UnpackInvoke(h), key,
		request,
		clientFrame(t, key, 43, otherID, &tg.InvokeWithLayerRequest{Layer: 233, Query: &tg.HelpGetConfigRequest{}}),
		request,
	)
	if got := h.calls[msgID]; got != 1 {
		t.Fatalf("handler ran %d times for one msg_id, want 1", got)
	}
	results := resultsFor(bodies, msgID)
	if len(results) != 2 {
		t.Fatalf("got %d results, want the original and the resend", len(results))
	}
	assertReplyHeaderResultLayer(t, results[0], 0x1b97dd66)
	assertReplyHeaderResultLayer(t, results[1], tg.MessageReplyHeaderTypeID)
}

// TestResentUserFullUsesReceivingLayerForm pins that one stored users.userFull
// is replayed in the userFull form of the layer the connection declares when it
// resends, across the layer-235 boundary.
func TestResentUserFullUsesReceivingLayerForm(t *testing.T) {
	t.Parallel()
	key := rebindTestKey()
	const (
		sessionID = 42
		firstID   = 1 << 32
	)
	h := &countingHandler{reply: func(c *mtproto.Conn, req *mtproto.Request, _ int) error {
		return c.SendResult(req, &tg.UsersUserFull{FullUser: tg.UserFull{ID: 7}})
	}}
	declare := func(msgID int64, layer int) []byte {
		return clientFrame(t, key, sessionID, msgID, &tg.InvokeWithLayerRequest{Layer: layer, Query: &tg.HelpGetConfigRequest{}})
	}
	srv := mtproto.New(exchange.PrivateKey{}, 2, &bindingKeyStore{key: key, users: []int64{7}}, mtproto.UnpackInvoke(h), nil)
	conn := &recordingFrameConn{frames: [][]byte{
		declare(firstID, 234),
		declare(firstID+4, 235),
		declare(firstID, 235),
		declare(firstID+8, 234),
		declare(firstID, 234),
	}}
	if err := srv.ServeConn(context.Background(), conn); !errors.Is(err, io.EOF) {
		t.Fatalf("ServeConn = %v, want io.EOF once the script is exhausted", err)
	}
	if got := h.calls[firstID]; got != 1 {
		t.Fatalf("handler ran %d times for one msg_id, want 1", got)
	}
	results := resultsFor(conn.replies(t, key), firstID)
	want := []uint32{0xb90c2afd, 0x12c774ad, 0xb90c2afd}
	if len(results) != len(want) {
		t.Fatalf("got %d results, want %d", len(results), len(want))
	}
	for i, result := range results {
		// users.userFull id, then the userFull it holds.
		if got := binary.LittleEndian.Uint32(result[4:]); got != want[i] {
			t.Errorf("result %d userFull = %#08x, want %#08x", i, got, want[i])
		}
	}
}
