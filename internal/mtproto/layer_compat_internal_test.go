package mtproto

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/layercompat"
)

type layerCompatTransport struct {
	frames [][]byte
}

func (t *layerCompatTransport) Send(_ context.Context, b *bin.Buffer) error {
	t.frames = append(t.frames, slices.Clone(b.Raw()))
	return nil
}

func (*layerCompatTransport) Recv(context.Context, *bin.Buffer) error { return io.EOF }
func (*layerCompatTransport) Close() error                            { return nil }

func layerCompatTestKey() crypto.AuthKey {
	var key crypto.Key
	for i := range key {
		key[i] = byte(i + 11)
	}
	return key.WithID()
}

func pushedBody(t *testing.T, frame []byte, key crypto.AuthKey) []byte {
	t.Helper()
	message := &crypto.EncryptedMessage{}
	if err := message.DecodeWithoutCopy(&bin.Buffer{Buf: frame}); err != nil {
		t.Fatalf("decode pushed frame: %v", err)
	}
	decoded, err := crypto.NewClientCipher(crypto.DefaultRand()).Decrypt(key, message)
	if err != nil {
		t.Fatalf("decrypt pushed frame: %v", err)
	}
	return slices.Clone(decoded.Data())
}

func TestPushToUsesDeclaredLayerConstructorForms(t *testing.T) {
	key := layerCompatTestKey()
	response := &tg.UsersUserFull{FullUser: tg.UserFull{
		ID:             7,
		Settings:       tg.PeerSettings{},
		NotifySettings: tg.PeerNotifySettings{},
	}}
	for _, test := range []struct {
		name   string
		layer  int
		known  bool
		wantID uint32
	}{
		{name: "layer 228", layer: 228, known: true, wantID: 0x06cbe645},
		{name: "layer 230", layer: 230, known: true, wantID: 0x06cbe645},
		{name: "layer 233", layer: 233, known: true, wantID: 0xb90c2afd},
		{name: "layer 234", layer: 234, known: true, wantID: 0xb90c2afd},
		{name: "layer 235", layer: 235, known: true, wantID: 0x12c774ad},
		{name: "undeclared", known: false, wantID: 0x06cbe645},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport := &layerCompatTransport{}
			conn := NewTestConn(transport, key)
			conn.SetOwner(7)
			if test.known {
				conn.setDeclaredLayer(test.layer)
			}
			pushed, err := conn.PushTo(context.Background(), 7, response, 0)
			if err != nil || !pushed {
				t.Fatalf("PushTo = (%t, %v), want successful write", pushed, err)
			}
			if len(transport.frames) != 1 {
				t.Fatalf("captured %d frames, want 1", len(transport.frames))
			}
			body := pushedBody(t, transport.frames[0], key)
			if got := binary.LittleEndian.Uint32(body[4:8]); got != test.wantID {
				t.Fatalf("pushed userFull constructor = %#08x, want %#08x", got, test.wantID)
			}
		})
	}
}

func TestRefusedInvokeAfterMsgPreservesPushLayer(t *testing.T) {
	t.Parallel()
	key := layerCompatTestKey()
	wire := &layerCompatTransport{}
	conn := NewTestConn(wire, key)
	conn.SetOwner(7)
	conn.setDeclaredLayer(230)
	body := encodeDispatchTestBody(t, &tg.InvokeAfterMsgRequest{
		MsgID: 1 << 32,
		Query: &tg.InvokeWithLayerRequest{Layer: 233, Query: &tg.HelpGetConfigRequest{}},
	})
	refused := false
	handler := UnpackInvokeWithAfterMsg(HandlerFunc(func(*Conn, *Request) error {
		t.Fatal("nested layer reached the handler")
		return nil
	}), func(_ *Conn, _ *Request, _ uint32, _ InvokeAfterMsgRefusal, _ UnimplementedVerdict) error {
		refused = true
		return nil
	})
	server := New(exchange.PrivateKey{}, 2, nil, handler, nil)
	req := &Request{Ctx: t.Context(), Buf: &bin.Buffer{Buf: body}, SessionID: 123, MsgID: 2 << 32, UserID: 7, conn: conn}
	if err := server.handleWithHandler(conn, req, handler); err != nil || !refused {
		t.Fatalf("refused = %t, err = %v", refused, err)
	}
	if pushed, err := conn.PushTo(t.Context(), 7, &tg.UsersUserFull{FullUser: tg.UserFull{ID: 7}}, 0); err != nil || !pushed {
		t.Fatalf("PushTo = (%t, %v)", pushed, err)
	}
	push := pushedBody(t, wire.frames[0], key)
	if got := binary.LittleEndian.Uint32(push[4:8]); got != 0x06cbe645 {
		t.Errorf("pushed userFull constructor = %#x, want layer 230", got)
	}
}

func TestPushToUsesDeclaredLayerReplyHeaderForm(t *testing.T) {
	key := layerCompatTestKey()
	response := &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{
		Message: &tg.Message{
			ID:      5,
			PeerID:  &tg.PeerUser{UserID: 8},
			Message: "reply",
			ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 3},
		},
		Pts:      1,
		PtsCount: 1,
	}}, Date: 1, Seq: 1}
	oldHeader := []byte{0x66, 0xdd, 0x97, 0x1b}
	newHeader := []byte{0x75, 0xab, 0xb5, 0xdd}
	for _, test := range []struct {
		name    string
		layer   int
		known   bool
		wantOld bool
	}{
		{name: "layer 228", layer: 228, known: true, wantOld: true},
		{name: "layer 230", layer: 230, known: true, wantOld: true},
		{name: "layer 233", layer: 233, known: true},
		{name: "undeclared", wantOld: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport := &layerCompatTransport{}
			conn := NewTestConn(transport, key)
			conn.SetOwner(7)
			if test.known {
				conn.setDeclaredLayer(test.layer)
			}
			pushed, err := conn.PushTo(context.Background(), 7, response, 0)
			if err != nil || !pushed {
				t.Fatalf("PushTo = (%t, %v), want successful write", pushed, err)
			}
			body := pushedBody(t, transport.frames[0], key)
			if gotOld := bytes.Contains(body, oldHeader); gotOld != test.wantOld {
				t.Fatalf("push has old reply header = %v, want %v", gotOld, test.wantOld)
			}
			if gotNew := bytes.Contains(body, newHeader); gotNew == test.wantOld {
				t.Fatalf("push has new reply header = %v, want %v", gotNew, !test.wantOld)
			}
		})
	}
}

func TestPushDialogFilterRecoveryWaitsForSessionCreated(t *testing.T) {
	key := layerCompatTestKey()
	transport := &layerCompatTransport{}
	conn := NewTestConn(transport, key)
	conn.SetOwner(7)
	conn.setSession(123)
	conn.setDeclaredLayer(233)
	conn.EnsureDialogFilterRecoveryBinding(7, 123, 0)
	if !conn.MarkDialogFilterRecovery(7, 123, 1, 0) || !conn.AcknowledgeDialogFilterDifference(7, 123, true) {
		t.Fatal("could not prepare a pending recovery push")
	}
	claimID, claimed := conn.ClaimDialogFilterRecoveryAttempt(7, 123, 0, time.Unix(1000, 0))
	if !claimed {
		t.Fatal("could not claim recovery push")
	}

	firstBarrier := conn.setSessionForDispatch(123)
	encoder := &layerChangeBlockingEncoder{entered: make(chan struct{}), release: make(chan struct{}), once: new(sync.Once)}
	var releaseOnce sync.Once
	releaseEncoder := func() { releaseOnce.Do(func() { close(encoder.release) }) }
	t.Cleanup(releaseEncoder)
	result := make(chan struct {
		pushed bool
		err    error
	}, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		pushed, err := conn.PushDialogFilterRecovery(ctx, 7, 123, claimID, encoder)
		result <- struct {
			pushed bool
			err    error
		}{pushed, err}
	}()
	select {
	case <-encoder.entered:
		t.Fatal("recovery push encoded before new_session_created completed")
	case <-time.After(50 * time.Millisecond):
	}
	if len(transport.frames) != 0 {
		t.Fatalf("captured %d recovery writes before session creation", len(transport.frames))
	}

	conn.setDeclaredLayer(230)
	if err := conn.completeSessionCreated(firstBarrier, nil); err != nil {
		t.Fatalf("complete first session-created barrier: %v", err)
	}
	select {
	case <-encoder.entered:
	case <-ctx.Done():
		t.Fatal("recovery push did not encode after session creation")
	}
	secondBarrier := conn.setSessionForDispatch(123)
	releaseEncoder()
	select {
	case got := <-result:
		t.Fatalf("recovery push finished before the replacement session barrier: (%t, %v)", got.pushed, got.err)
	case <-time.After(50 * time.Millisecond):
	}
	if len(transport.frames) != 0 {
		t.Fatalf("captured %d recovery writes before the replacement session barrier", len(transport.frames))
	}
	if err := conn.completeSessionCreated(secondBarrier, nil); err != nil {
		t.Fatalf("complete replacement session-created barrier: %v", err)
	}
	select {
	case got := <-result:
		if got.err != nil || !got.pushed {
			t.Fatalf("recovery push = (%t, %v), want successful write", got.pushed, got.err)
		}
	case <-ctx.Done():
		t.Fatal("recovery push did not finish after replacement barrier")
	}
	if len(transport.frames) != 1 {
		t.Fatalf("captured %d recovery frames, want one", len(transport.frames))
	}
	body := pushedBody(t, transport.frames[0], key)
	if !bytes.Contains(body, []byte{0x66, 0xdd, 0x97, 0x1b}) || bytes.Contains(body, []byte{0x75, 0xab, 0xb5, 0xdd}) {
		t.Fatalf("recovery push used the pre-InvokeWithLayer schema: %x", body)
	}
}

func TestSendResultUsesDeclaredLayerReplyHeaderForm(t *testing.T) {
	key := layerCompatTestKey()
	response := &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{
		Message: &tg.Message{
			ID:      5,
			PeerID:  &tg.PeerUser{UserID: 8},
			Message: "reply",
			ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 3},
		},
		Pts:      1,
		PtsCount: 1,
	}}, Date: 1, Seq: 1}
	oldHeader := []byte{0x66, 0xdd, 0x97, 0x1b}
	newHeader := []byte{0x75, 0xab, 0xb5, 0xdd}
	for _, test := range []struct {
		name    string
		layer   int
		known   bool
		wantOld bool
	}{
		{name: "layer 228", layer: 228, known: true, wantOld: true},
		{name: "layer 230", layer: 230, known: true, wantOld: true},
		{name: "layer 233", layer: 233, known: true},
		{name: "undeclared", wantOld: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport := &layerCompatTransport{}
			conn := NewTestConn(transport, key)
			if test.known {
				conn.setDeclaredLayer(test.layer)
			}
			err := conn.SendResult(&Request{Ctx: context.Background(), MsgID: 1, SessionID: 123}, response)
			if err != nil {
				t.Fatalf("SendResult: %v", err)
			}
			if len(transport.frames) != 1 {
				t.Fatalf("captured %d frames, want 1", len(transport.frames))
			}
			body := pushedBody(t, transport.frames[0], key)
			if gotOld := bytes.Contains(body, oldHeader); gotOld != test.wantOld {
				t.Fatalf("RPC result has old reply header = %v, want %v", gotOld, test.wantOld)
			}
			if gotNew := bytes.Contains(body, newHeader); gotNew == test.wantOld {
				t.Fatalf("RPC result has new reply header = %v, want %v", gotNew, !test.wantOld)
			}
		})
	}
}

func TestPushAndResultUseDeclaredLayer234Boundary(t *testing.T) {
	key := layerCompatTestKey()
	push := &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateDraftMessage{
		Peer:  &tg.PeerUser{UserID: 8},
		Draft: &tg.DraftMessage{Message: "draft", Date: 1},
	}}}
	dialogs := &tg.MessagesDialogs{Dialogs: []tg.DialogClass{&tg.Dialog{
		Peer:  &tg.PeerUser{UserID: 8},
		Draft: &tg.DraftMessage{Message: "draft", Date: 1},
	}}}
	id := func(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }
	for _, test := range []struct {
		name           string
		layer          int
		dialogs, draft uint32
	}{
		{name: "layer 231", layer: 231, dialogs: 0x15ba6c40, draft: 0x60fe3294},
		{name: "layer 233", layer: 233, dialogs: 0x15ba6c40, draft: 0x60fe3294},
		{name: "layer 234", layer: 234, dialogs: 0x2dfdd993, draft: 0x9cb1d4fa},
		{name: "undeclared", dialogs: 0x15ba6c40, draft: 0x60fe3294},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport := &layerCompatTransport{}
			conn := NewTestConn(transport, key)
			conn.SetOwner(7)
			if test.layer != 0 {
				conn.setDeclaredLayer(test.layer)
			}
			if pushed, err := conn.PushTo(context.Background(), 7, push, 0); err != nil || !pushed {
				t.Fatalf("PushTo = (%t, %v), want successful write", pushed, err)
			}
			if err := conn.SendResult(&Request{Ctx: context.Background(), MsgID: 1 << 32, SessionID: 123}, dialogs); err != nil {
				t.Fatalf("SendResult: %v", err)
			}
			if len(transport.frames) != 2 {
				t.Fatalf("captured %d frames, want 2", len(transport.frames))
			}
			if body := pushedBody(t, transport.frames[0], key); !bytes.Contains(body, id(test.draft)) {
				t.Errorf("push lacks draft constructor %#08x: %x", test.draft, body)
			}
			// rpc_result: constructor, request msg_id, then the result.
			body := pushedBody(t, transport.frames[1], key)
			if got := binary.LittleEndian.Uint32(body[12:16]); got != test.dialogs {
				t.Errorf("result constructor = %#08x, want %#08x", got, test.dialogs)
			}
			if !bytes.Contains(body, id(test.draft)) {
				t.Errorf("result lacks draft constructor %#08x: %x", test.draft, body)
			}
		})
	}
}

type layerChangeBlockingEncoder struct {
	entered chan struct{}
	release chan struct{}
	once    *sync.Once
	layer   int64
	known   bool
}

func (e *layerChangeBlockingEncoder) ForLayer(layer int64, known bool) bin.Encoder {
	return &layerChangeBlockingEncoder{
		entered: e.entered,
		release: e.release,
		once:    e.once,
		layer:   layer,
		known:   known,
	}
}

func (e *layerChangeBlockingEncoder) Encode(b *bin.Buffer) error {
	e.once.Do(func() { close(e.entered) })
	<-e.release
	return layercompat.ForLayer(&tg.MessageReplyHeader{ReplyToMsgID: 55}, e.layer, e.known).Encode(b)
}

func TestContainerGetStateCanAcquireDeliveryBarrierWhilePushRetriesSession(t *testing.T) {
	key := layerCompatTestKey()
	wire := newRegistrationTestFrameConn()
	conn := NewTestConn(wire, key)
	conn.SetOwner(7)
	conn.writeTimeout = 500 * time.Millisecond
	t.Cleanup(func() {
		conn.stopAcks()
		conn.writeMu.Lock()
		if conn.ackTimer != nil {
			conn.ackTimer.Stop()
		}
		conn.writeMu.Unlock()
	})

	encoder := &layerChangeBlockingEncoder{entered: make(chan struct{}), release: make(chan struct{}), once: new(sync.Once)}
	var releaseOnce sync.Once
	releaseEncoder := func() { releaseOnce.Do(func() { close(encoder.release) }) }
	t.Cleanup(releaseEncoder)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	type pushResult struct {
		pushed bool
		err    error
	}
	pushDone := make(chan pushResult, 1)
	go func() {
		pushed, err := conn.PushTo(ctx, 7, encoder, 0)
		pushDone <- pushResult{pushed: pushed, err: err}
	}()
	select {
	case <-encoder.entered:
	case <-ctx.Done():
		t.Fatal("push did not enter encoding")
	}

	barrier := conn.setSessionForDispatch(123)
	stateBody := encodeDispatchTestBody(t, &tg.UpdatesGetStateRequest{})
	layerBody := encodeDispatchTestBody(t, &tg.InvokeWithLayerRequest{
		Layer: 228, Query: &tg.HelpGetConfigRequest{},
	})
	containerBody := encodeDispatchTestBody(t, &proto.MessageContainer{Messages: []proto.Message{
		{ID: 1 << 32, SeqNo: 1, Bytes: len(stateBody), Body: stateBody},
		{ID: 2 << 32, SeqNo: 1, Bytes: len(layerBody), Body: layerBody},
	}})
	stateAttempted := make(chan struct{})
	stateEntered := make(chan struct{})
	layerEntered := make(chan struct{})
	handler := UnpackInvoke(HandlerFunc(func(c *Conn, req *Request) error {
		id, err := req.BodyBuffer().PeekID()
		if err != nil {
			return err
		}
		switch id {
		case tg.UpdatesGetStateRequestTypeID:
			close(stateAttempted)
			release := c.BeginPushDeliveryBarrier()
			defer release()
			close(stateEntered)
			return c.SendResult(req, &tg.BoolTrue{})
		case tg.HelpGetConfigRequestTypeID:
			close(layerEntered)
			return c.SendResult(req, &tg.BoolTrue{})
		default:
			return fmt.Errorf("unexpected container child %#x", id)
		}
	}))
	server := New(exchange.PrivateKey{}, 2, nil, nil, nil)
	req := &Request{
		Buf:                   &bin.Buffer{Buf: containerBody},
		Ctx:                   ctx,
		MsgID:                 3 << 32,
		SessionID:             123,
		UserID:                7,
		conn:                  conn,
		sessionCreatedBarrier: barrier,
	}
	handlerDone := make(chan error, 1)
	go func() { handlerDone <- server.handleWithHandler(conn, req, handler) }()
	select {
	case <-stateAttempted:
	case <-ctx.Done():
		t.Fatal("updates.getState did not attempt its delivery barrier")
	}
	releaseEncoder()
	select {
	case <-stateEntered:
	case <-ctx.Done():
		t.Fatal("updates.getState remained blocked behind the push")
	}
	select {
	case <-layerEntered:
	case <-ctx.Done():
		t.Fatal("layered child did not run after updates.getState")
	}
	select {
	case err := <-handlerDone:
		if err != nil {
			t.Fatalf("container handler = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("container handler did not finish")
	}
	select {
	case got := <-pushDone:
		if got.err != nil || !got.pushed {
			t.Fatalf("push = (%t, %v), want successful write", got.pushed, got.err)
		}
	case <-ctx.Done():
		t.Fatal("push did not retry after the session barrier completed")
	}
}

func TestPushRetriesAfterLayerChangesDuringEncode(t *testing.T) {
	key := layerCompatTestKey()
	transport := &layerCompatTransport{}
	conn := NewTestConn(transport, key)
	conn.SetOwner(7)
	conn.setDeclaredLayer(233)

	encoder := &layerChangeBlockingEncoder{entered: make(chan struct{}), release: make(chan struct{}), once: new(sync.Once)}
	type pushResult struct {
		pushed bool
		stale  bool
		err    error
	}
	result := make(chan pushResult, 1)
	go func() {
		pushed, stale, err := conn.PushToAtWatermark(context.Background(), 7, 0, encoder, 1)
		result <- pushResult{pushed: pushed, stale: stale, err: err}
	}()
	<-encoder.entered
	conn.setDeclaredLayer(228)
	close(encoder.release)
	got := <-result
	if got.err != nil || !got.pushed || got.stale {
		t.Fatalf("PushToAtWatermark = (%t, %t, %v), want successful non-stale write", got.pushed, got.stale, got.err)
	}
	if len(transport.frames) != 1 {
		t.Fatalf("captured %d frames, want one", len(transport.frames))
	}
	body := pushedBody(t, transport.frames[0], key)
	if !bytes.Contains(body, []byte{0x66, 0xdd, 0x97, 0x1b}) || bytes.Contains(body, []byte{0x75, 0xab, 0xb5, 0xdd}) {
		t.Fatalf("push used stale constructor family: %x", body)
	}
	if got := conn.lastPushedPts.Load(); got != 1 {
		t.Fatalf("lastPushedPts = %d, want 1 after successful current-layer write", got)
	}
}

func TestOtherPushPathsRetryAfterLayerChangesDuringEncode(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func(*testing.T, *Conn) func(bin.Encoder) (bool, error)
	}{
		{
			name: "PushTo",
			prepare: func(_ *testing.T, conn *Conn) func(bin.Encoder) (bool, error) {
				return func(enc bin.Encoder) (bool, error) {
					return conn.PushTo(context.Background(), 7, enc, 0)
				}
			},
		},
		{
			name: "PushDialogFilterRecovery",
			prepare: func(t *testing.T, conn *Conn) func(bin.Encoder) (bool, error) {
				t.Helper()
				conn.setSession(123)
				conn.EnsureDialogFilterRecoveryBinding(7, 123, 0)
				if !conn.MarkDialogFilterRecovery(7, 123, 1, 0) || !conn.AcknowledgeDialogFilterDifference(7, 123, true) {
					t.Fatal("could not prepare a pending recovery push")
				}
				claimID, claimed := conn.ClaimDialogFilterRecoveryAttempt(7, 123, 0, time.Unix(1000, 0))
				if !claimed {
					t.Fatal("could not claim recovery push")
				}
				return func(enc bin.Encoder) (bool, error) {
					return conn.PushDialogFilterRecovery(context.Background(), 7, 123, claimID, enc)
				}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			key := layerCompatTestKey()
			transport := &layerCompatTransport{}
			conn := NewTestConn(transport, key)
			conn.SetOwner(7)
			conn.setDeclaredLayer(233)
			push := test.prepare(t, conn)

			encoder := &layerChangeBlockingEncoder{entered: make(chan struct{}), release: make(chan struct{}), once: new(sync.Once)}
			result := make(chan struct {
				pushed bool
				err    error
			}, 1)
			go func() {
				pushed, err := push(encoder)
				result <- struct {
					pushed bool
					err    error
				}{pushed: pushed, err: err}
			}()
			<-encoder.entered
			conn.setDeclaredLayer(228)
			close(encoder.release)
			got := <-result
			if got.err != nil || !got.pushed {
				t.Fatalf("push = (%t, %v), want successful write", got.pushed, got.err)
			}
			if len(transport.frames) != 1 {
				t.Fatalf("captured %d frames, want one", len(transport.frames))
			}
			body := pushedBody(t, transport.frames[0], key)
			if !bytes.Contains(body, []byte{0x66, 0xdd, 0x97, 0x1b}) || bytes.Contains(body, []byte{0x75, 0xab, 0xb5, 0xdd}) {
				t.Fatalf("push used stale constructor family: %x", body)
			}
		})
	}
}

type layerChangingEncoderState struct {
	conn        *Conn
	changeEvery bool
	encodes     int
}

type layerChangingEncoder struct {
	state *layerChangingEncoderState
	layer int64
	known bool
}

func (e *layerChangingEncoder) ForLayer(layer int64, known bool) bin.Encoder {
	return &layerChangingEncoder{state: e.state, layer: layer, known: known}
}

func (e *layerChangingEncoder) Encode(b *bin.Buffer) error {
	e.state.encodes++
	if e.state.changeEvery || e.state.encodes == 1 {
		current, _ := e.state.conn.DeclaredLayer()
		next := int64(228)
		if current == next {
			next = 233
		}
		e.state.conn.setDeclaredLayer(int(next))
	}
	return layercompat.ForLayer(&tg.MessageReplyHeader{ReplyToMsgID: 55}, e.layer, e.known).Encode(b)
}

func TestLayerWriteRetriesAreBounded(t *testing.T) {
	type result struct {
		pushed bool
		stale  bool
		err    error
	}
	for _, path := range []struct {
		name    string
		prepare func(*testing.T, *Conn) func(bin.Encoder) result
	}{
		{
			name: "pushTo",
			prepare: func(_ *testing.T, conn *Conn) func(bin.Encoder) result {
				return func(enc bin.Encoder) result {
					pushed, err := conn.PushTo(context.Background(), 7, enc, 0)
					return result{pushed: pushed, err: err}
				}
			},
		},
		{
			name: "PushToAtWatermark",
			prepare: func(_ *testing.T, conn *Conn) func(bin.Encoder) result {
				return func(enc bin.Encoder) result {
					pushed, stale, err := conn.PushToAtWatermark(context.Background(), 7, 0, enc, 1)
					return result{pushed: pushed, stale: stale, err: err}
				}
			},
		},
		{
			name: "PushDialogFilterRecovery",
			prepare: func(t *testing.T, conn *Conn) func(bin.Encoder) result {
				t.Helper()
				conn.setSession(123)
				conn.EnsureDialogFilterRecoveryBinding(7, 123, 0)
				if !conn.MarkDialogFilterRecovery(7, 123, 1, 0) || !conn.AcknowledgeDialogFilterDifference(7, 123, true) {
					t.Fatal("could not prepare a pending recovery push")
				}
				claimID, claimed := conn.ClaimDialogFilterRecoveryAttempt(7, 123, 0, time.Unix(1000, 0))
				if !claimed {
					t.Fatal("could not claim recovery push")
				}
				return func(enc bin.Encoder) result {
					pushed, err := conn.PushDialogFilterRecovery(context.Background(), 7, 123, claimID, enc)
					return result{pushed: pushed, err: err}
				}
			},
		},
		{
			name: "sendResult",
			prepare: func(_ *testing.T, conn *Conn) func(bin.Encoder) result {
				return func(enc bin.Encoder) result {
					err := conn.SendResult(&Request{Ctx: context.Background(), MsgID: 1 << 32, SessionID: 123}, enc)
					return result{pushed: err == nil, err: err}
				}
			},
		},
	} {
		for _, changeEvery := range []bool{false, true} {
			name := "changes once"
			if changeEvery {
				name = "changes on every encode"
			}
			t.Run(path.name+"/"+name, func(t *testing.T) {
				key := layerCompatTestKey()
				transport := &layerCompatTransport{}
				conn := NewTestConn(transport, key)
				conn.SetOwner(7)
				conn.setDeclaredLayer(233)
				call := path.prepare(t, conn)
				state := &layerChangingEncoderState{conn: conn, changeEvery: changeEvery}
				got := call(&layerChangingEncoder{state: state})
				if state.encodes > 2 {
					t.Fatalf("encoder ran %d times, want at most 2", state.encodes)
				}
				if changeEvery {
					if state.encodes != 2 || got.err == nil || len(transport.frames) != 0 {
						t.Fatalf("unstable layer result = encodes %d, pushed %v, stale %v, err %v, frames %d", state.encodes, got.pushed, got.stale, got.err, len(transport.frames))
					}
					return
				}
				if state.encodes != 2 || got.err != nil || !got.pushed || got.stale {
					t.Fatalf("stable retry result = encodes %d, pushed %v, stale %v, err %v", state.encodes, got.pushed, got.stale, got.err)
				}
				if len(transport.frames) != 1 {
					t.Fatalf("captured %d frames, want one", len(transport.frames))
				}
				body := pushedBody(t, transport.frames[0], key)
				if !bytes.Contains(body, []byte{0x66, 0xdd, 0x97, 0x1b}) || bytes.Contains(body, []byte{0x75, 0xab, 0xb5, 0xdd}) {
					t.Fatalf("frame did not use final layer %d constructor family: %x", conn.declaredLayer.Load(), body)
				}
			})
		}
	}
}

func TestSendResultRetriesAfterLayerChangesDuringEncode(t *testing.T) {
	key := layerCompatTestKey()
	transport := &layerCompatTransport{}
	conn := NewTestConn(transport, key)
	conn.setDeclaredLayer(233)

	encoder := &layerChangeBlockingEncoder{entered: make(chan struct{}), release: make(chan struct{}), once: new(sync.Once)}
	result := make(chan error, 1)
	go func() {
		result <- conn.SendResult(&Request{Ctx: context.Background(), MsgID: 1, SessionID: 123}, encoder)
	}()
	<-encoder.entered
	conn.setDeclaredLayer(228)
	close(encoder.release)
	if err := <-result; err != nil {
		t.Fatalf("SendResult: %v", err)
	}
	if len(transport.frames) != 1 {
		t.Fatalf("captured %d frames, want one", len(transport.frames))
	}
	body := pushedBody(t, transport.frames[0], key)
	if !bytes.Contains(body, []byte{0x66, 0xdd, 0x97, 0x1b}) || bytes.Contains(body, []byte{0x75, 0xab, 0xb5, 0xdd}) {
		t.Fatalf("RPC result used stale constructor family: %x", body)
	}
}
