package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"log/slog"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/peerhash"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

func TestNormalizeLegacyInputReplyToMessage(t *testing.T) {
	request := &tg.MessagesSendMessageRequest{
		Peer:    &tg.InputPeerSelf{},
		ReplyTo: &tg.InputReplyToMessage{ReplyToMsgID: 42},
		Message: "reply body",
	}
	var encoded bin.Buffer
	if err := request.Encode(&encoded); err != nil {
		t.Fatalf("encode current request: %v", err)
	}
	newID := make([]byte, 4)
	binary.LittleEndian.PutUint32(newID, newInputReplyToMessageTypeID)
	offset := bytes.Index(encoded.Raw()[4:], newID) + 4
	if offset < 4 {
		t.Fatal("encoded request does not contain inputReplyToMessage")
	}

	legacy := append([]byte(nil), encoded.Raw()...)
	binary.LittleEndian.PutUint32(legacy[offset:offset+4], oldInputReplyToMessageTypeID)
	var before tg.MessagesSendMessageRequest
	if err := before.Decode(&bin.Buffer{Buf: append([]byte(nil), legacy...)}); err == nil {
		t.Fatal("new schema unexpectedly decoded the old inputReplyToMessage constructor")
	}

	body := &bin.Buffer{Buf: legacy}
	normalizeLegacyInputReplyTo(body)
	want := append([]byte(nil), encoded.Raw()...)
	if !bytes.Equal(body.Raw(), want) {
		for i := range want {
			if body.Raw()[i] != want[i] {
				t.Fatalf("normalization differs at byte %d: got %x want %x", i, body.Raw(), want)
			}
		}
		t.Fatal("normalization changed request length")
	}

	var decoded tg.MessagesSendMessageRequest
	if err := decoded.Decode(&bin.Buffer{Buf: body.Raw()}); err != nil {
		t.Fatalf("decode normalized request: %v", err)
	}
	reply, ok := decoded.ReplyTo.(*tg.InputReplyToMessage)
	if !ok || reply.ReplyToMsgID != 42 || decoded.Message != "reply body" {
		t.Fatalf("decoded reply = %#v, message = %q", decoded.ReplyTo, decoded.Message)
	}
}

func TestNormalizeLegacyInputReplyToRequestVariants(t *testing.T) {
	requests := []struct {
		name string
		enc  bin.Encoder
		dec  bin.Decoder
	}{
		{
			name: "send media",
			enc: &tg.MessagesSendMediaRequest{
				Peer:    &tg.InputPeerSelf{},
				ReplyTo: &tg.InputReplyToMessage{ReplyToMsgID: 42},
				Media:   &tg.InputMediaEmpty{},
			},
			dec: &tg.MessagesSendMediaRequest{},
		},
		{
			name: "send multi media",
			enc: &tg.MessagesSendMultiMediaRequest{
				Peer:    &tg.InputPeerSelf{},
				ReplyTo: &tg.InputReplyToMessage{ReplyToMsgID: 42},
			},
			dec: &tg.MessagesSendMultiMediaRequest{},
		},
		{
			name: "save draft",
			enc: &tg.MessagesSaveDraftRequest{
				Peer:    &tg.InputPeerSelf{},
				ReplyTo: &tg.InputReplyToMessage{ReplyToMsgID: 42},
			},
			dec: &tg.MessagesSaveDraftRequest{},
		},
		{
			name: "forward messages",
			enc: &tg.MessagesForwardMessagesRequest{
				FromPeer: &tg.InputPeerSelf{},
				ID:       []int{1},
				RandomID: []int64{2},
				ToPeer:   &tg.InputPeerSelf{},
				ReplyTo:  &tg.InputReplyToMessage{ReplyToMsgID: 42},
			},
			dec: &tg.MessagesForwardMessagesRequest{},
		},
	}
	for _, test := range requests {
		t.Run(test.name, func(t *testing.T) {
			var encoded bin.Buffer
			if err := test.enc.Encode(&encoded); err != nil {
				t.Fatalf("encode request: %v", err)
			}
			offset, ok := inputReplyToConstructorOffset(encoded.Raw())
			if !ok || binary.LittleEndian.Uint32(encoded.Raw()[offset:offset+4]) != newInputReplyToMessageTypeID {
				t.Fatalf("reply constructor offset = %d, found = %v", offset, ok)
			}
			want := append([]byte(nil), encoded.Raw()...)
			legacy := append([]byte(nil), want...)
			binary.LittleEndian.PutUint32(legacy[offset:offset+4], oldInputReplyToMessageTypeID)
			body := &bin.Buffer{Buf: legacy}
			normalizeLegacyInputReplyTo(body)
			if !bytes.Equal(body.Raw(), want) {
				t.Fatalf("normalized request differs from the current encoding")
			}
			if err := test.dec.Decode(&bin.Buffer{Buf: body.Raw()}); err != nil {
				t.Fatalf("decode normalized request: %v", err)
			}
		})
	}
}

func TestLegacyInputReplyToDispatcherStoresReplyAndPushesHeader(t *testing.T) {
	ctx := context.Background()
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("blob store: %v", err)
	}
	s, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithBlobStore(blobs))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	sender, err := s.CreateUser(ctx, "+15551296401")
	if err != nil {
		t.Fatalf("sender: %v", err)
	}
	recipient, err := s.CreateUser(ctx, "+15551296402")
	if err != nil {
		t.Fatalf("recipient: %v", err)
	}
	other, err := s.CreateUser(ctx, "+15551296403")
	if err != nil {
		t.Fatalf("other user: %v", err)
	}
	if _, _, _, duplicate, err := s.SendMessage(ctx, other.ID, sender.ID, "prior sender event", 9940100, 0, 0); err != nil || duplicate {
		t.Fatalf("store prior sender event: duplicate=%v err=%v", duplicate, err)
	}
	target, _, _, duplicate, err := s.SendMessage(ctx, sender.ID, recipient.ID, "reply target", 9940101, 0, 0)
	if err != nil || duplicate {
		t.Fatalf("store reply target: duplicate=%v err=%v", duplicate, err)
	}
	recipientTarget, ok, err := s.MessageByOwnerLocal(ctx, recipient.ID, target.PeerLocalID)
	if err != nil || !ok {
		t.Fatalf("recipient reply target: ok=%v err=%v", ok, err)
	}
	registry := mtproto.NewSessionRegistry()
	transports := []*recordingNotifyTransport{{}, {}}
	keys := []crypto.AuthKey{retryTestKey(41), retryTestKey(42)}
	for i, layer := range []int{228, 233} {
		conn := mtproto.NewTestConn(transports[i], keys[i])
		conn.SetOwner(recipient.ID)
		declareLayerForTest(t, conn, layer)
		if !registry.Add(recipient.ID, conn) {
			t.Fatalf("register layer %d recipient connection", layer)
		}
		t.Cleanup(func() { registry.Remove(recipient.ID, conn) })
	}
	updater := NewUpdater(s, 2, registry, nil, pgtest.PeerDeriver())
	updater.Deliver(ctx, recipient.ID)
	pushStarts := []int{len(transports[0].framesFrom(0)), len(transports[1].framesFrom(0))}
	h := testHandlers(s)
	request := &tg.MessagesSendMessageRequest{
		Peer: &tg.InputPeerUser{
			UserID:     recipient.ID,
			AccessHash: h.peers.Derive(sender.ID, peerhash.KindUser, recipient.ID),
		},
		ReplyTo:  &tg.InputReplyToMessage{ReplyToMsgID: int(target.LocalID)},
		Message:  "legacy reply",
		RandomID: 9940102,
	}
	var encoded bin.Buffer
	if err := request.Encode(&encoded); err != nil {
		t.Fatalf("encode reply request: %v", err)
	}
	offset, ok := inputReplyToConstructorOffset(encoded.Raw())
	if !ok || binary.LittleEndian.Uint32(encoded.Raw()[offset:offset+4]) != newInputReplyToMessageTypeID {
		t.Fatalf("reply constructor offset = %d, found = %v", offset, ok)
	}
	legacy := append([]byte(nil), encoded.Raw()...)
	binary.LittleEndian.PutUint32(legacy[offset:offset+4], oldInputReplyToMessageTypeID)
	body := &bin.Buffer{Buf: legacy}

	key := retryTestKey(39)
	transport := &recordingNotifyTransport{}
	conn := mtproto.NewTestConn(transport, key)
	conn.SetOwner(sender.ID)
	dispatcher := New(s, 2, &tg.Config{}, slog.New(slog.DiscardHandler), false, TestMaxFileBytes, blobs, TestMaxUserStorageBytes, h.peers, h.photos, config.RateLimitsConfig{}, config.RegistrationClosed)
	declareLayerForTest(t, conn, 228)
	if err := dispatcher.OnMessage(conn, &mtproto.Request{
		KeyKind:   mtproto.AuthKeyPermanent,
		AuthKeyID: key.ID, UserID: sender.ID, SessionID: 1, MsgID: 1 << 32, Buf: body, Ctx: ctx,
	}); err != nil {
		t.Fatalf("dispatch legacy reply: %v", err)
	}
	sendFrames := transport.framesFrom(0)
	if len(sendFrames) != 1 {
		t.Fatalf("legacy reply wrote %d frames, want one RPC result", len(sendFrames))
	}
	assertLayerCompatRPCReplyHeader(t, "legacy send RPC", key, sendFrames, 1<<32, int(target.LocalID))

	if target.LocalID == recipientTarget.LocalID {
		t.Fatalf("test requires distinct sender and recipient local IDs, both are %d", target.LocalID)
	}
	updater.Deliver(ctx, recipient.ID)
	assertLayerCompatReplyPush(t, "layer 228 live reply fan-out", keys[0], transports[0].framesFrom(pushStarts[0]), 0x1b97dd66, int(recipientTarget.LocalID))
	assertLayerCompatReplyPush(t, "layer 233 live reply fan-out", keys[1], transports[1].framesFrom(pushStarts[1]), tg.MessageReplyHeaderTypeID, int(recipientTarget.LocalID))

	historyStart := transport.count()
	historyReq := &tg.MessagesGetHistoryRequest{
		Peer:  &tg.InputPeerUser{UserID: recipient.ID, AccessHash: h.peers.Derive(sender.ID, peerhash.KindUser, recipient.ID)},
		Limit: 10,
	}
	var historyBody bin.Buffer
	if err := historyReq.Encode(&historyBody); err != nil {
		t.Fatalf("encode messages.getHistory: %v", err)
	}
	const historyRequestID = 1<<32 + 4
	if err := dispatcher.OnMessage(conn, &mtproto.Request{
		KeyKind:   mtproto.AuthKeyPermanent,
		AuthKeyID: key.ID, UserID: sender.ID, SessionID: 1, MsgID: historyRequestID, Buf: &historyBody, Ctx: ctx,
	}); err != nil {
		t.Fatalf("dispatch messages.getHistory: %v", err)
	}
	historyFrames := transport.framesFrom(historyStart)
	if len(historyFrames) != 1 {
		t.Fatalf("messages.getHistory wrote %d frames, want one RPC result", len(historyFrames))
	}
	assertLayerCompatHistoryReplyHeader(t, key, historyFrames, historyRequestID, int(target.LocalID), "legacy reply")

	messages, err := s.History(ctx, sender.ID, store.PeerTypeUser, recipient.ID, 0, 10)
	if err != nil {
		t.Fatalf("read sender history: %v", err)
	}
	for _, message := range messages {
		if message.RandomID == request.RandomID {
			if int64(message.ReplyToMsgID) != target.LocalID {
				t.Fatalf("stored reply target = %d, want %d", message.ReplyToMsgID, target.LocalID)
			}
			return
		}
	}
	t.Fatalf("sender history omitted legacy reply %d", request.RandomID)
}

func rpcResultPayload(t *testing.T, key crypto.AuthKey, frames [][]byte, requestID int64) []byte {
	t.Helper()
	cipher := crypto.NewClientCipher(crypto.DefaultRand())
	for _, frame := range frames {
		data, err := cipher.DecryptFromBuffer(key, &bin.Buffer{Buf: frame})
		if err != nil {
			t.Fatalf("decrypt RPC frame: %v", err)
		}
		var result proto.Result
		if err := result.Decode(&bin.Buffer{Buf: data.Data()}); err == nil && result.RequestMessageID == requestID {
			return append([]byte(nil), result.Result...)
		}
	}
	t.Fatalf("no RPC result for request %d", requestID)
	return nil
}

func normalizeLegacyReplyHeaderForTest(body []byte) []byte {
	normalized := append([]byte(nil), body...)
	for offset := 0; offset+4 <= len(normalized); offset++ {
		if binary.LittleEndian.Uint32(normalized[offset:offset+4]) == 0x1b97dd66 {
			binary.LittleEndian.PutUint32(normalized[offset:offset+4], tg.MessageReplyHeaderTypeID)
		}
	}
	return normalized
}

func assertLayerCompatRPCReplyHeader(t *testing.T, path string, key crypto.AuthKey, frames [][]byte, requestID int64, wantID int) {
	t.Helper()
	body := rpcResultPayload(t, key, frames, requestID)
	if !bytes.Contains(body, []byte{0x66, 0xdd, 0x97, 0x1b}) || bytes.Contains(body, []byte{0x75, 0xab, 0xb5, 0xdd}) {
		t.Fatalf("%s wire result has the wrong reply header family", path)
	}
	updates := &tg.Updates{}
	if err := updates.Decode(&bin.Buffer{Buf: normalizeLegacyReplyHeaderForTest(body)}); err != nil {
		t.Fatalf("%s decode updates: %v", path, err)
	}
	assertLayerCompatReplyHeader(t, path, updates.Updates, wantID)
}

func assertLayerCompatHistoryReplyHeader(t *testing.T, key crypto.AuthKey, frames [][]byte, requestID int64, wantID int, wantText string) {
	t.Helper()
	body := rpcResultPayload(t, key, frames, requestID)
	if !bytes.Contains(body, []byte{0x66, 0xdd, 0x97, 0x1b}) || bytes.Contains(body, []byte{0x75, 0xab, 0xb5, 0xdd}) {
		t.Fatal("messages.getHistory wire result has the wrong reply header family")
	}
	var history tg.MessagesMessages
	if err := history.Decode(&bin.Buffer{Buf: normalizeLegacyReplyHeaderForTest(body)}); err != nil {
		t.Fatalf("decode messages.getHistory: %v", err)
	}
	for _, candidate := range history.Messages {
		message, ok := candidate.(*tg.Message)
		if !ok || message.Message != wantText {
			continue
		}
		reply, ok := message.GetReplyTo()
		if !ok {
			t.Fatal("messages.getHistory message has no reply header")
		}
		header, ok := reply.(*tg.MessageReplyHeader)
		if !ok {
			t.Fatalf("messages.getHistory reply header = %T, want *tg.MessageReplyHeader", reply)
		}
		gotID, ok := header.GetReplyToMsgID()
		if !ok || gotID != wantID {
			t.Fatalf("messages.getHistory reply id = %d present=%v, want %d", gotID, ok, wantID)
		}
		return
	}
	t.Fatalf("messages.getHistory omitted reply message %q", wantText)
}

func declareLayerForTest(t *testing.T, conn *mtproto.Conn, layer int) {
	t.Helper()
	var body bin.Buffer
	if err := (&tg.InvokeWithLayerRequest{Layer: layer, Query: &tg.HelpGetConfigRequest{}}).Encode(&body); err != nil {
		t.Fatalf("encode layer %d declaration: %v", layer, err)
	}
	setLayer := mtproto.UnpackInvoke(mtproto.HandlerFunc(func(*mtproto.Conn, *mtproto.Request) error { return nil }))
	if err := setLayer.OnMessage(conn, &mtproto.Request{KeyKind: mtproto.AuthKeyPermanent, Buf: &body, Ctx: context.Background()}); err != nil {
		t.Fatalf("declare layer %d: %v", layer, err)
	}
	if got, known := conn.DeclaredLayer(); !known || got != int64(layer) {
		t.Fatalf("DeclaredLayer() = %d, %v; want %d, true", got, known, layer)
	}
}

func assertLayerCompatReplyPush(t *testing.T, path string, key crypto.AuthKey, frames [][]byte, wantConstructor uint32, wantID int) {
	t.Helper()
	if len(frames) != 1 {
		t.Fatalf("%s frames = %d, want one push", path, len(frames))
	}
	cipher := crypto.NewClientCipher(crypto.DefaultRand())
	message, err := cipher.DecryptFromBuffer(key, &bin.Buffer{Buf: frames[0]})
	if err != nil {
		t.Fatalf("%s decrypt push: %v", path, err)
	}
	body := message.Data()
	wantIDBytes := make([]byte, 4)
	binary.LittleEndian.PutUint32(wantIDBytes, wantConstructor)
	otherConstructor := uint32(tg.MessageReplyHeaderTypeID)
	if wantConstructor == otherConstructor {
		otherConstructor = 0x1b97dd66
	}
	otherIDBytes := make([]byte, 4)
	binary.LittleEndian.PutUint32(otherIDBytes, otherConstructor)
	if !bytes.Contains(body, wantIDBytes) || bytes.Contains(body, otherIDBytes) {
		t.Fatalf("%s wire constructors include wanted %#08x=%t, other %#08x=%t", path, wantConstructor, bytes.Contains(body, wantIDBytes), otherConstructor, bytes.Contains(body, otherIDBytes))
	}
	decoded := append([]byte(nil), body...)
	if wantConstructor == 0x1b97dd66 {
		for offset := 0; offset+4 <= len(decoded); offset++ {
			if binary.LittleEndian.Uint32(decoded[offset:offset+4]) == wantConstructor {
				binary.LittleEndian.PutUint32(decoded[offset:offset+4], tg.MessageReplyHeaderTypeID)
			}
		}
	}
	updates := &tg.Updates{}
	if err := updates.Decode(&bin.Buffer{Buf: decoded}); err != nil {
		t.Fatalf("%s decode updates: %v", path, err)
	}
	assertLayerCompatReplyHeader(t, path, updates.Updates, wantID)
}

func assertLayerCompatReplyHeader(t *testing.T, path string, updates []tg.UpdateClass, wantID int) {
	t.Helper()
	for _, update := range updates {
		var message *tg.Message
		switch update := update.(type) {
		case *tg.UpdateNewMessage:
			if candidate, ok := update.Message.(*tg.Message); ok {
				message = candidate
			}
		case *tg.UpdateNewChannelMessage:
			if candidate, ok := update.Message.(*tg.Message); ok {
				message = candidate
			}
		}
		if message == nil {
			continue
		}
		reply, ok := message.GetReplyTo()
		if !ok {
			t.Fatalf("%s message has no reply header", path)
		}
		header, ok := reply.(*tg.MessageReplyHeader)
		if !ok {
			t.Fatalf("%s reply header = %T, want *tg.MessageReplyHeader", path, reply)
		}
		gotID, ok := header.GetReplyToMsgID()
		if !ok || gotID != wantID {
			t.Fatalf("%s reply id = %d present=%v, want %d", path, gotID, ok, wantID)
		}
		return
	}
	t.Fatalf("%s has no new-message update", path)
}

func TestCustomConstructorsDoNotCollideWithLayer237(t *testing.T) {
	types := tg.TypesMap()
	for _, constructor := range []struct {
		name string
		id   uint32
	}{
		{name: "create user invite", id: createUserInviteRequestTypeID},
		{name: "list user invites", id: listUserInvitesRequestTypeID},
		{name: "revoke user invite", id: revokeUserInviteRequestTypeID},
		{name: "user invite link", id: userInviteLinkTypeID},
		{name: "user invite", id: userInviteTypeID},
		{name: "user invites", id: userInvitesTypeID},
		{name: "revoke exported chat invite", id: revokeExportedChatInviteTypeID},
	} {
		if name, exists := types[constructor.id]; exists {
			t.Errorf("custom constructor %s (%#08x) collides with Telegram type %q", constructor.name, constructor.id, name)
		}
	}
}

// TestLayer233ConnectionLoadsDialogsAndDifference drives a layer-233 and a
// layer-234 connection of one account through dialog load, getDifference, a
// resent getDifference and a draft push.
func TestLayer233ConnectionLoadsDialogsAndDifference(t *testing.T) {
	ctx := context.Background()
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("blob store: %v", err)
	}
	s, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithBlobStore(blobs))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	viewer, err := s.CreateUser(ctx, "+15551296411")
	if err != nil {
		t.Fatalf("viewer: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551296412")
	if err != nil {
		t.Fatalf("peer: %v", err)
	}
	if _, _, _, duplicate, err := s.SendMessage(ctx, peer.ID, viewer.ID, "incoming", 9940110, 0, 0); err != nil || duplicate {
		t.Fatalf("store message: duplicate=%v err=%v", duplicate, err)
	}

	h := testHandlers(s)
	registry := mtproto.NewSessionRegistry()
	dispatcher := New(s, 2, &tg.Config{}, slog.New(slog.DiscardHandler), false, TestMaxFileBytes, blobs, TestMaxUserStorageBytes, h.peers, h.photos, config.RateLimitsConfig{}, config.RegistrationClosed)
	type client struct {
		layer     int
		conn      *mtproto.Conn
		key       crypto.AuthKey
		transport *recordingNotifyTransport
	}
	layers := []int{233, 234}
	clients := make([]client, 0, len(layers))
	for i, layer := range layers {
		c := client{layer: layer, key: retryTestKey(byte(43 + i)), transport: &recordingNotifyTransport{}}
		c.conn = mtproto.NewTestConn(c.transport, c.key)
		c.conn.SetOwner(viewer.ID)
		declareLayerForTest(t, c.conn, layer)
		if !registry.Add(viewer.ID, c.conn) {
			t.Fatalf("register layer %d connection", layer)
		}
		t.Cleanup(func() { registry.Remove(viewer.ID, c.conn) })
		clients = append(clients, c)
	}

	call := func(c client, msgID int64, request bin.Encoder) []byte {
		t.Helper()
		var body bin.Buffer
		if err := request.Encode(&body); err != nil {
			t.Fatalf("encode %T: %v", request, err)
		}
		start := c.transport.count()
		if err := dispatcher.OnMessage(c.conn, &mtproto.Request{
			KeyKind:   mtproto.AuthKeyPermanent,
			AuthKeyID: c.key.ID, UserID: viewer.ID, SessionID: 1, MsgID: msgID, Buf: &body, Ctx: ctx,
		}); err != nil {
			t.Fatalf("layer %d dispatch %T: %v", c.layer, request, err)
		}
		return rpcResultPayload(t, c.key, c.transport.framesFrom(start), msgID)
	}
	call(clients[1], 1<<32, &tg.MessagesSaveDraftRequest{
		Peer:    &tg.InputPeerUser{UserID: peer.ID, AccessHash: h.peers.Derive(viewer.ID, peerhash.KindUser, peer.ID)},
		Message: "unsent draft",
	})

	id := func(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }
	assertDraftForm := func(path string, layer int, body []byte) {
		t.Helper()
		want, other := uint32(tg.DraftMessageTypeID), uint32(0x60fe3294)
		if layer == 233 {
			want, other = other, want
		}
		if !bytes.Contains(body, id(want)) || bytes.Contains(body, id(other)) {
			t.Fatalf("layer %d %s: draft is not %#08x: %x", layer, path, want, body)
		}
		if !bytes.Contains(body, []byte("unsent draft")) {
			t.Fatalf("layer %d %s lost the draft text", layer, path)
		}
	}
	// decode233 rewrites a layer-233 body into the layer-234 schema that this
	// build can decode: a new empty flags word and the newer draft id.
	decode233 := func(body []byte, current uint32) []byte {
		upgraded := append(id(current), 0, 0, 0, 0)
		upgraded = append(upgraded, body[4:]...)
		return bytes.ReplaceAll(upgraded, id(0x60fe3294), id(tg.DraftMessageTypeID))
	}

	for _, c := range clients {
		dialogsBody := call(c, 1<<32+4, &tg.MessagesGetDialogsRequest{OffsetPeer: &tg.InputPeerEmpty{}, Limit: 20})
		assertDraftForm("messages.getDialogs", c.layer, dialogsBody)
		wantDialogs, wantDifference := uint32(tg.MessagesDialogsTypeID), uint32(tg.UpdatesDifferenceTypeID)
		if c.layer == 233 {
			wantDialogs, wantDifference = 0x15ba6c40, 0x00f49ca0
		}
		if got := binary.LittleEndian.Uint32(dialogsBody); got != wantDialogs {
			t.Fatalf("layer %d messages.getDialogs = %#08x, want %#08x", c.layer, got, wantDialogs)
		}
		if c.layer == 233 {
			dialogsBody = decode233(dialogsBody, tg.MessagesDialogsTypeID)
		}
		var dialogs tg.MessagesDialogs
		if err := dialogs.Decode(&bin.Buffer{Buf: dialogsBody}); err != nil {
			t.Fatalf("layer %d decode dialogs: %v", c.layer, err)
		}
		if len(dialogs.Dialogs) != 1 || len(dialogs.Messages) != 1 || len(dialogs.Users) == 0 {
			t.Fatalf("layer %d dialogs = %d, messages = %d, users = %d", c.layer, len(dialogs.Dialogs), len(dialogs.Messages), len(dialogs.Users))
		}

		differenceBody := call(c, 1<<32+8, &tg.UpdatesGetDifferenceRequest{Date: 1})
		if got := binary.LittleEndian.Uint32(differenceBody); got != wantDifference {
			t.Fatalf("layer %d updates.getDifference = %#08x, want %#08x", c.layer, got, wantDifference)
		}
		assertDraftForm("updates.getDifference", c.layer, differenceBody)
		if c.layer == 233 {
			differenceBody = decode233(differenceBody, tg.UpdatesDifferenceTypeID)
		}
		var difference tg.UpdatesDifference
		if err := difference.Decode(&bin.Buffer{Buf: differenceBody}); err != nil {
			t.Fatalf("layer %d decode difference: %v", c.layer, err)
		}
		if len(difference.NewMessages) != 1 {
			t.Fatalf("layer %d difference has %d new messages, want 1", c.layer, len(difference.NewMessages))
		}
	}

	updater := NewUpdater(s, 2, registry, nil, pgtest.PeerDeriver())
	starts := []int{clients[0].transport.count(), clients[1].transport.count()}
	updater.DeliverCloudDraft(ctx, viewer.ID, store.PeerDialogKey{PeerType: store.PeerTypeUser, PeerID: peer.ID})
	for i, c := range clients {
		frames := c.transport.framesFrom(starts[i])
		if len(frames) != 1 {
			t.Fatalf("layer %d draft push frames = %d, want 1", c.layer, len(frames))
		}
		message, err := crypto.NewClientCipher(crypto.DefaultRand()).DecryptFromBuffer(c.key, &bin.Buffer{Buf: frames[0]})
		if err != nil {
			t.Fatalf("layer %d decrypt draft push: %v", c.layer, err)
		}
		assertDraftForm("draft push", c.layer, message.Data())
	}
}
