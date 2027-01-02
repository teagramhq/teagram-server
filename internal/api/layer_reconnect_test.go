package api_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/peerhash"
	"github.com/teagramhq/teagram-server/internal/pgtest"
)

// TestReconnectWithoutDeclaredLayerKeepsLegacyForms closes a layer-229 socket
// and opens a second one on the same key that never declares a layer, as the web
// client does. Its results, replayed results and pushes keep the 228-231 forms.
func TestReconnectWithoutDeclaredLayerKeepsLegacyForms(t *testing.T) {
	t.Parallel()
	const (
		differenceID  = 0x00f49ca0
		replyHeaderID = 0x1b97dd66
	)
	ctx := context.Background()
	blobs := testBlobs(t)
	s := openStore(t)
	viewer, err := s.CreateUser(ctx, "+15551296421")
	if err != nil {
		t.Fatalf("viewer: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551296422")
	if err != nil {
		t.Fatalf("peer: %v", err)
	}
	target, _, _, duplicate, err := s.SendMessage(ctx, viewer.ID, peer.ID, "reply target", 9940120, 0, 0)
	if err != nil || duplicate {
		t.Fatalf("store reply target: duplicate=%v err=%v", duplicate, err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, peer.ID, viewer.ID, "earlier reply", 9940121, 0, target.PeerLocalID); err != nil {
		t.Fatalf("store earlier reply: %v", err)
	}

	key := unhandledGatedServeTestKey()
	keys := &unhandledGatedServeKeyStore{key: key, userID: viewer.ID}
	handler := api.New(s, 2, api.DefaultConfig(2, "127.0.0.1", 0), slog.New(slog.DiscardHandler), false, 100<<20, blobs, 2<<30, pgtest.PeerDeriver(), pgtest.PhotoDeriver(), config.RateLimitsConfig{}, config.RegistrationClosed)
	server := mtproto.New(exchange.PrivateKey{}, 2, keys, handler, nil)
	updater := api.NewUpdater(s, 2, server.Registry(), nil, pgtest.PeerDeriver())
	base := int64(proto.NewMessageID(time.Now(), proto.MessageFromClient)) &^ 3

	first := serveReconnectSocket(t, server)
	first.send(t, key, base+1<<20, &tg.InvokeWithLayerRequest{Layer: 229, Query: &tg.UpdatesGetDifferenceRequest{Date: 1}})
	if got := binary.LittleEndian.Uint32(first.result(t, key, base+1<<20)); got != differenceID {
		t.Fatalf("declared layer 229 updates.getDifference = %#08x, want %#08x", got, differenceID)
	}
	first.close(t)

	second := serveReconnectSocket(t, server)
	// call sends an unwrapped request, then resends the same msg_id so the second
	// answer comes from the replay cache.
	call := func(path string, msgID int64, request bin.Encoder, wantID []byte) {
		t.Helper()
		for _, attempt := range []string{"result", "replayed result"} {
			second.send(t, key, msgID, request)
			body := second.result(t, key, msgID)
			if !bytes.Contains(body, wantID) {
				t.Fatalf("%s %s does not contain %x: %x", path, attempt, wantID, body)
			}
			if bytes.Contains(body, binary.LittleEndian.AppendUint32(nil, tg.MessageReplyHeaderTypeID)) {
				t.Fatalf("%s %s carries the current reply header: %x", path, attempt, body)
			}
		}
	}
	call("updates.getDifference", base+2<<20, &tg.UpdatesGetDifferenceRequest{Date: 1},
		binary.LittleEndian.AppendUint32(nil, differenceID))
	history := &tg.MessagesGetHistoryRequest{
		Peer:  &tg.InputPeerUser{UserID: peer.ID, AccessHash: pgtest.PeerDeriver().Derive(viewer.ID, peerhash.KindUser, peer.ID)},
		Limit: 10,
	}
	call("messages.getHistory", base+3<<20, history, binary.LittleEndian.AppendUint32(nil, replyHeaderID))

	if _, _, _, _, err := s.SendMessage(ctx, peer.ID, viewer.ID, "pushed reply", 9940122, 0, target.PeerLocalID); err != nil {
		t.Fatalf("store pushed reply: %v", err)
	}
	updater.Deliver(ctx, viewer.ID)
	push := second.frameContaining(t, key, []byte("pushed reply"))
	if !bytes.Contains(push, binary.LittleEndian.AppendUint32(nil, replyHeaderID)) {
		t.Fatalf("pushed reply does not carry messageReplyHeader#%08x: %x", uint32(replyHeaderID), push)
	}
	if bytes.Contains(push, binary.LittleEndian.AppendUint32(nil, tg.MessageReplyHeaderTypeID)) {
		t.Fatalf("pushed reply carries the current reply header: %x", push)
	}

	// Declaring a layer takes effect from then on, replays included.
	second.send(t, key, base+4<<20, &tg.InvokeWithLayerRequest{Layer: 234, Query: &tg.UpdatesGetDifferenceRequest{Date: 1}})
	if got := binary.LittleEndian.Uint32(second.result(t, key, base+4<<20)); got != tg.UpdatesDifferenceTypeID {
		t.Fatalf("declared layer 234 updates.getDifference = %#08x, want %#08x", got, tg.UpdatesDifferenceTypeID)
	}
	second.send(t, key, base+3<<20, history)
	if body := second.result(t, key, base+3<<20); !bytes.Contains(body, binary.LittleEndian.AppendUint32(nil, tg.MessageReplyHeaderTypeID)) {
		t.Fatalf("replayed history after declaring 234 lacks the current reply header: %x", body)
	}
	second.close(t)
}

// reconnectSocket is one transport connection that stays open until the test
// closes it, so the server can push to it between requests.
type reconnectSocket struct {
	in     chan []byte
	out    chan []byte
	served chan error
	closed chan struct{}
	once   sync.Once
}

func serveReconnectSocket(t *testing.T, server *mtproto.Server) *reconnectSocket {
	t.Helper()
	c := &reconnectSocket{
		in:     make(chan []byte, 1),
		out:    make(chan []byte, 64),
		served: make(chan error, 1),
		closed: make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { c.served <- server.ServeConn(ctx, c) }()
	return c
}

func (c *reconnectSocket) Recv(ctx context.Context, b *bin.Buffer) error {
	select {
	case frame, ok := <-c.in:
		if !ok {
			return io.EOF
		}
		b.ResetTo(frame)
		return nil
	case <-c.closed:
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *reconnectSocket) Send(ctx context.Context, b *bin.Buffer) error {
	select {
	case c.out <- slices.Clone(b.Buf):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *reconnectSocket) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *reconnectSocket) send(t *testing.T, key crypto.AuthKey, msgID int64, request bin.Encoder) {
	t.Helper()
	c.in <- unhandledGatedServeClientFrame(t, key, msgID, request)
}

// close ends the client side and waits for the serve loop to release the
// connection.
func (c *reconnectSocket) close(t *testing.T) {
	t.Helper()
	close(c.in)
	select {
	case err := <-c.served:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("serve loop: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("serve loop did not return after the socket closed")
	}
}

func (c *reconnectSocket) next(t *testing.T, key crypto.AuthKey) []byte {
	t.Helper()
	select {
	case frame := <-c.out:
		return unhandledGatedServeReplies(t, [][]byte{frame}, key)[0]
	case <-time.After(30 * time.Second):
		t.Fatal("server wrote no frame")
		return nil
	}
}

func (c *reconnectSocket) result(t *testing.T, key crypto.AuthKey, requestID int64) []byte {
	t.Helper()
	for {
		if result := unhandledGatedServeResult([][]byte{c.next(t, key)}, requestID); result != nil {
			return result.Result
		}
	}
}

func (c *reconnectSocket) frameContaining(t *testing.T, key crypto.AuthKey, want []byte) []byte {
	t.Helper()
	for {
		if body := c.next(t, key); bytes.Contains(body, want) {
			return body
		}
	}
}
