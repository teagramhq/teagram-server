package api

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/transport"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

type typingLayerTestKeys struct {
	key    crypto.AuthKey
	userID int64
}

func (s typingLayerTestKeys) Save(context.Context, crypto.AuthKey) error { return nil }
func (typingLayerTestKeys) Touch(context.Context, [8]byte) error         { return nil }
func (s typingLayerTestKeys) Get(_ context.Context, id [8]byte, _ time.Duration) (crypto.AuthKey, int64, bool, mtproto.PendingLogin, bool, error) {
	return s.key, s.userID, false, mtproto.PendingLogin{}, id == s.key.ID, nil
}

type typingLayerTestTransport struct {
	frames [][]byte
	next   int
	sent   chan []byte
	closed chan struct{}
	once   sync.Once
}

func newTypingLayerTestTransport(frame []byte) *typingLayerTestTransport {
	return &typingLayerTestTransport{
		frames: [][]byte{frame},
		sent:   make(chan []byte, 8),
		closed: make(chan struct{}),
	}
}

func (c *typingLayerTestTransport) Send(ctx context.Context, b *bin.Buffer) error {
	frame := b.Copy()
	select {
	case c.sent <- frame:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *typingLayerTestTransport) Recv(ctx context.Context, b *bin.Buffer) error {
	if c.next < len(c.frames) {
		b.ResetTo(c.frames[c.next])
		c.next++
		return nil
	}
	select {
	case <-c.closed:
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *typingLayerTestTransport) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

var _ transport.Conn = (*typingLayerTestTransport)(nil)

func TestDeliverTypingPassesPendingLayerDeclarationAfterSessionCreated(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	typist, err := s.CreateUser(ctx, "+15557000001")
	if err != nil {
		t.Fatalf("create typist: %v", err)
	}
	recipient, err := s.CreateUser(ctx, "+15557000002")
	if err != nil {
		t.Fatalf("create recipient: %v", err)
	}
	userID := recipient.ID

	var rawKey crypto.Key
	for i := range rawKey {
		rawKey[i] = byte(i + 1)
	}
	key := rawKey.WithID()
	containerID := int64(proto.NewMessageID(time.Now(), proto.MessageFromClient))
	firstID := containerID - 8
	layerID := containerID - 4
	frame := typingLayerClientFrame(t, key, containerID, firstID, layerID)
	wire := newTypingLayerTestTransport(frame)

	firstRPCEntered := make(chan struct{})
	releaseFirstRPC := make(chan struct{})
	var releaseOnce sync.Once
	handler := mtproto.HandlerFunc(func(c *mtproto.Conn, req *mtproto.Request) error {
		if req.MsgID == firstID {
			close(firstRPCEntered)
			select {
			case <-releaseFirstRPC:
			case <-req.Ctx.Done():
				return req.Ctx.Err()
			}
		}
		return c.SendResult(req, &tg.BoolTrue{})
	})
	server := mtproto.New(exchange.PrivateKey{}, 2, typingLayerTestKeys{key: key, userID: userID}, handler, nil)
	const writeTimeout = 250 * time.Millisecond
	server.SetWriteTimeout(writeTimeout)
	updater := NewUpdater(s, 2, server.Registry(), nil, nil)

	serveCtx, cancelServe := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- server.ServeConn(serveCtx, wire) }()
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(releaseFirstRPC) })
		if err := wire.Close(); err != nil {
			t.Errorf("close scripted transport: %v", err)
		}
		select {
		case err := <-served:
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
				t.Errorf("serve connection: %v", err)
			}
		case <-time.After(5 * time.Second):
			cancelServe()
			t.Error("serve connection did not stop")
		}
		cancelServe()
	})

	select {
	case <-firstRPCEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("first RPC did not start")
	}
	createdFrame := receiveTypingLayerFrame(t, wire.sent, "new_session_created")
	createdData, err := crypto.NewClientCipher(crypto.DefaultRand()).DecryptFromBuffer(key, &bin.Buffer{Buf: createdFrame})
	if err != nil {
		t.Fatalf("decrypt session creation: %v", err)
	}
	var created mt.NewSessionCreated
	if err := created.Decode(&bin.Buffer{Buf: createdData.Data()}); err != nil {
		t.Fatalf("first server frame is not new_session_created: %v", err)
	}

	// The first RPC stays blocked throughout, so a push held behind it cannot
	// pass however long this deadline is; it also covers the recipient lookup.
	typingCtx, cancelTyping := context.WithTimeout(ctx, 5*time.Second)
	defer cancelTyping()
	typingDone := make(chan struct{})
	go func() {
		updater.DeliverTyping(typingCtx, userID, typist.ID)
		close(typingDone)
	}()

	select {
	case <-typingDone:
	case <-time.After(10 * time.Second):
		t.Fatal("DeliverTyping did not finish")
	}
	var updateFrame []byte
	select {
	case updateFrame = <-wire.sent:
	default:
		t.Fatal("Updater.DeliverTyping did not reach the wire while the first RPC was blocked")
	}
	updateData, err := crypto.NewClientCipher(crypto.DefaultRand()).DecryptFromBuffer(key, &bin.Buffer{Buf: updateFrame})
	if err != nil {
		t.Fatalf("decrypt typing push: %v", err)
	}
	var update tg.UpdateShort
	if err := update.Decode(&bin.Buffer{Buf: updateData.Data()}); err != nil {
		t.Fatalf("decode typing push: %v", err)
	}
	if _, ok := update.Update.(*tg.UpdateUserTyping); !ok {
		t.Fatalf("wire update = %T, want *tg.UpdateUserTyping", update.Update)
	}
	select {
	case <-releaseFirstRPC:
		t.Fatal("test released the first RPC before checking the push")
	default:
	}
	releaseOnce.Do(func() { close(releaseFirstRPC) })
}

func typingLayerClientFrame(t *testing.T, key crypto.AuthKey, containerID, firstID, layerID int64) []byte {
	t.Helper()

	var firstBody bin.Buffer
	if err := (&tg.HelpGetConfigRequest{}).Encode(&firstBody); err != nil {
		t.Fatalf("encode first RPC: %v", err)
	}
	var layerBody bin.Buffer
	if err := (&tg.InvokeWithLayerRequest{Layer: 230, Query: &tg.HelpGetConfigRequest{}}).Encode(&layerBody); err != nil {
		t.Fatalf("encode layer declaration: %v", err)
	}
	container := &proto.MessageContainer{Messages: []proto.Message{
		{ID: firstID, SeqNo: 1, Bytes: firstBody.Len(), Body: firstBody.Copy()},
		{ID: layerID, SeqNo: 3, Bytes: layerBody.Len(), Body: layerBody.Copy()},
	}}
	var body bin.Buffer
	if err := container.Encode(&body); err != nil {
		t.Fatalf("encode RPC container: %v", err)
	}
	data := crypto.EncryptedMessageData{
		SessionID:              42,
		MessageID:              containerID,
		MessageDataLen:         int32(body.Len()), //nolint:gosec // Test request bodies are bounded well below MaxInt32.
		MessageDataWithPadding: body.Copy(),
	}
	var frame bin.Buffer
	if err := crypto.NewClientCipher(crypto.DefaultRand()).Encrypt(key, data, &frame); err != nil {
		t.Fatalf("encrypt RPC container: %v", err)
	}
	return frame.Copy()
}

func receiveTypingLayerFrame(t *testing.T, frames <-chan []byte, what string) []byte {
	t.Helper()
	select {
	case frame := <-frames:
		return frame
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return nil
	}
}
