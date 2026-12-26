package mtproto_test

import (
	"slices"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
)

// TestCapturedPreBindRequestIsNotRerunAfterBind proves a pre-bind request
// captured on a temporary key cannot run again once the key is bound. Binding
// changes the key's authorization identity but not its cipher key or session,
// so the replay cache must survive it: a resend of the captured msg_id after
// the bind is never dispatched a second time, and the result produced before
// anyone was signed in is not sent to the user the bind brought.
func TestCapturedPreBindRequestIsNotRerunAfterBind(t *testing.T) {
	t.Parallel()
	const user int64 = 7
	temp := distinctTempKey(t)
	perm := rebindTestKey()
	store := newTempBindKeyStore(perm.IntID(), user, temp)

	const (
		preBindMsgID = 1 << 32
		bindMsgID    = 2 << 32
	)
	h := &countingHandler{reply: func(c *mtproto.Conn, req *mtproto.Request, _ int) error {
		if req.MsgID == bindMsgID {
			store.bind(c.CipherAuthKeyID())
			c.RecordAuthorizationBinding(user)
		}
		return c.SendResult(req, &tg.BoolTrue{})
	}}

	preBind := &tg.AuthSendCodeRequest{}
	bodies := serveReplayFrames(t, store, h, temp,
		clientFrame(t, temp, 42, preBindMsgID, preBind),
		clientFrame(t, temp, 42, bindMsgID, &tg.AccountResetAuthorizationRequest{Hash: 1}),
		clientFrame(t, temp, 42, preBindMsgID, preBind),
	)

	if got := h.calls[preBindMsgID]; got != 1 {
		t.Fatalf("pre-bind handler ran %d times across the bind, want 1", got)
	}
	if got := h.calls[bindMsgID]; got != 1 {
		t.Fatalf("bind handler ran %d times, want 1", got)
	}
	if results := resultsFor(bodies, preBindMsgID); len(results) != 1 {
		t.Fatalf("got %d results for the pre-bind msg_id, want 1 (the original only)", len(results))
	}
}

// TestTemporaryBindResultIsReplayedToTheBoundUser: a bind that adopts a signed-in
// permanent key answers for that user, so its resend gets the result again.
// What ran before anyone was signed in stays unanswered.
func TestTemporaryBindResultIsReplayedToTheBoundUser(t *testing.T) {
	t.Parallel()
	const user int64 = 7
	const preBindMsgID, bindMsgID = 1 << 32, 2 << 32
	bind := &tg.AuthBindTempAuthKeyRequest{}

	for name, inContainer := range map[string]bool{"direct": false, "container": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			temp := distinctTempKey(t)
			perm := rebindTestKey()
			store := newTempBindKeyStore(perm.IntID(), user, temp)
			h := &countingHandler{reply: func(c *mtproto.Conn, req *mtproto.Request, _ int) error {
				if req.MsgID == bindMsgID {
					store.bind(c.CipherAuthKeyID())
					// Like the bind handler, which does not learn the owner.
					c.MarkAuthorizationBinding()
				}
				return c.SendResult(req, &tg.BoolTrue{})
			}}

			var first bin.Encoder = bind
			firstMsgID := int64(bindMsgID)
			if inContainer {
				body := encodeTL(t, bind)
				first = &proto.MessageContainer{Messages: []proto.Message{
					{ID: bindMsgID, SeqNo: 1, Bytes: len(body), Body: body},
				}}
				firstMsgID += 4
			}
			preBind := &tg.AuthSendCodeRequest{}
			bodies := serveReplayFrames(t, store, h, temp,
				clientFrame(t, temp, 42, preBindMsgID, preBind),
				clientFrame(t, temp, 42, firstMsgID, first),
				clientFrame(t, temp, 42, bindMsgID, bind),
				clientFrame(t, temp, 42, preBindMsgID, preBind),
			)

			if got := h.calls[bindMsgID]; got != 1 {
				t.Fatalf("bind handler ran %d times, want 1", got)
			}
			if results := resultsFor(bodies, bindMsgID); len(results) != 2 {
				t.Errorf("got %d results for the bind, want 2 (original and resend)", len(results))
			}
			if results := resultsFor(bodies, preBindMsgID); len(results) != 1 {
				t.Errorf("got %d results for the pre-bind msg_id, want 1 (the original only)", len(results))
			}
		})
	}
}

// TestUnownedBindResultIsNotGivenToALaterUser: a bind that adopts a permanent
// key nobody is signed in on answers for nobody, and a later sign-in on that key
// does not make its result that user's.
func TestUnownedBindResultIsNotGivenToALaterUser(t *testing.T) {
	t.Parallel()
	const user int64 = 7
	const bindMsgID, signInMsgID = 1 << 32, 2 << 32
	bind, signIn := &tg.AuthBindTempAuthKeyRequest{}, &tg.AuthSignInRequest{}

	for name, together := range map[string]bool{"later frame": false, "same container": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			temp := distinctTempKey(t)
			perm := rebindTestKey()
			store := newTempBindKeyStore(perm.IntID(), 0, temp)
			h := &countingHandler{reply: func(c *mtproto.Conn, req *mtproto.Request, _ int) error {
				switch req.MsgID {
				case bindMsgID:
					store.bind(c.CipherAuthKeyID())
					c.MarkAuthorizationBinding()
				case signInMsgID:
					store.signIn(user)
					req.RecordSignedInUser(user)
					c.RecordAuthorizationBinding(user)
				}
				return c.SendResult(req, &tg.BoolTrue{})
			}}

			frames := [][]byte{
				clientFrame(t, temp, 42, bindMsgID, bind),
				clientFrame(t, temp, 42, signInMsgID, signIn),
			}
			if together {
				bindBody, signInBody := encodeTL(t, bind), encodeTL(t, signIn)
				frames = [][]byte{clientFrame(t, temp, 42, signInMsgID+4, &proto.MessageContainer{Messages: []proto.Message{
					{ID: bindMsgID, SeqNo: 1, Bytes: len(bindBody), Body: bindBody},
					{ID: signInMsgID, SeqNo: 3, Bytes: len(signInBody), Body: signInBody},
				}})}
			}
			resend := [][]byte{clientFrame(t, temp, 42, bindMsgID, bind)}
			bodies := serveReplayFrames(t, store, h, temp, slices.Concat(frames, resend)...)

			if got := h.calls[signInMsgID]; got != 1 {
				t.Fatalf("sign-in ran %d times, want 1", got)
			}
			if results := resultsFor(bodies, bindMsgID); len(results) != 1 {
				t.Errorf("got %d results for the bind, want 1 (the original only)", len(results))
			}
		})
	}
}
