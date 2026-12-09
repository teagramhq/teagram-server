package api_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/gotd/td/bin"

	"github.com/teagramhq/teagram-server/internal/mtproto"
)

// bindRegistryConn replays frames like unhandledGatedServeFrameConn, and runs
// beforeNext on the read that follows the first frame, while the serve loop is
// between that frame's dispatch and the next one.
type bindRegistryConn struct {
	unhandledGatedServeFrameConn

	beforeNext func()
}

func (c *bindRegistryConn) Recv(ctx context.Context, b *bin.Buffer) error {
	if c.next == 1 && c.beforeNext != nil {
		c.beforeNext()
		c.beforeNext = nil
	}
	return c.unhandledGatedServeFrameConn.Recv(ctx, b)
}

// TestBindTempAuthKeyRegistersSocketUnderPermanentUserBeforeNextFrame drives the
// real bind handler through the server. The committed bind must move the socket
// into the permanent user's registry before the next frame, so a logout of that
// user can evict it there.
func TestBindTempAuthKeyRegistersSocketUnderPermanentUserBeforeNextFrame(t *testing.T) {
	f := newBindFixture(t)
	bindID := newMsgID()
	server := bindTestServer(t, f.store)

	var bucket []*mtproto.Conn
	conn := &bindRegistryConn{}
	conn.frames = [][]byte{unhandledGatedServeClientFrame(t, f.temp, bindID, f.validParts(bindID).request(t, f.perm))}
	conn.beforeNext = func() { bucket = server.Registry().Conns(f.userID) }

	if err := server.ServeConn(context.Background(), conn); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("serve bind frame: %v", err)
	}
	requireBindAccepted(t, unhandledGatedServeReplies(t, conn.sent, f.temp), bindID)

	if len(bucket) != 1 {
		t.Fatalf("bound temporary socket in the permanent user's bucket = %d, want 1 before its next frame", len(bucket))
	}
	if got := bucket[0].AuthKeyID(); got != f.perm.IntID() {
		t.Fatalf("socket authorization key = %d, want the permanent key %d", got, f.perm.IntID())
	}
}
