package mtproto_test

import (
	"testing"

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
