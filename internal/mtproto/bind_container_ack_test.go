package mtproto_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
)

// TestBindInContainerKeepsOwedAcksDuringSlowRPC proves a bind that adopts the
// permanent key mid-container does not drop the acknowledgements still owed to
// the entries after it. The slow RPC outlasts the ack delay, so the queued RPC
// must be named in a msgs_ack sent while the slow one is still running.
func TestBindInContainerKeepsOwedAcksDuringSlowRPC(t *testing.T) {
	t.Parallel()
	temp := distinctTempKey(t)
	perm := rebindTestKey()
	const user int64 = 7
	store := newTempBindKeyStore(perm.IntID(), user, temp)

	const bindID, slowID, queuedID, containerID = 1 << 32, 2 << 32, 3 << 32, 4 << 32
	handler := mtproto.HandlerFunc(func(c *mtproto.Conn, req *mtproto.Request) error {
		if req.MsgID == bindID {
			store.bind(c.CipherAuthKeyID())
			c.RecordAuthorizationBinding(user)
			return c.SendResult(req, &tg.BoolTrue{})
		}
		if req.MsgID == slowID {
			time.Sleep(1500 * time.Millisecond)
		}
		return c.SendResult(req, &tg.NearestDC{Country: "NL", ThisDC: 2, NearestDC: 2})
	})
	srv := mtproto.New(exchange.PrivateKey{}, 2, store, handler, nil)
	conn := &recordingFrameConn{frames: [][]byte{seqClientFrame(t, temp, 42, ackEntry{
		msgID: containerID,
		seqNo: 7,
		body: ackContainer{
			{msgID: bindID, seqNo: 1, body: &tg.HelpGetConfigRequest{}},
			{msgID: slowID, seqNo: 3, body: &tg.HelpGetNearestDCRequest{}},
			{msgID: queuedID, seqNo: 5, body: &tg.HelpGetNearestDCRequest{}},
		},
	})}}
	if err := srv.ServeConn(context.Background(), conn); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("ServeConn = %v, want nil or io.EOF", err)
	}

	bodies := conn.replies(t, temp)
	acks, at := serverAcks(bodies)
	slowAt := -1
	for i, body := range bodies {
		var res proto.Result
		if err := res.Decode(&bin.Buffer{Buf: body}); err == nil && res.RequestMessageID == slowID {
			slowAt = i
			break
		}
	}
	if slowAt < 0 {
		t.Fatal("the slow RPC produced no result")
	}
	for i, ids := range acks {
		if at[i] < slowAt && slices.Contains(ids, slowID) && slices.Contains(ids, queuedID) {
			findResult(t, bodies, queuedID)
			return
		}
	}
	t.Fatalf("msgs_ack sent before the slow RPC's result (at reply %d) names %v, want both the slow RPC and the queued RPC %d", slowAt, acks, queuedID)
}
