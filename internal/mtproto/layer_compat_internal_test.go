package mtproto

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"slices"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/tg"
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
		{name: "unknown", known: false, wantID: 0xb90c2afd},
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
		{name: "unknown uses latest", wantOld: false},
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
		{name: "unknown uses latest", wantOld: false},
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
