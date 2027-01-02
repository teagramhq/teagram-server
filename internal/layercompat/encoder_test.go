package layercompat_test

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/layercompat"
)

func encodeForTest(t *testing.T, enc bin.Encoder, layer int64, known bool) []byte {
	t.Helper()
	var b bin.Buffer
	if err := layercompat.ForLayer(enc, layer, known).Encode(&b); err != nil {
		t.Fatalf("encode layer %d: %v", layer, err)
	}
	return b.Raw()
}

func idAt(b []byte, offset int) uint32 {
	return binary.LittleEndian.Uint32(b[offset : offset+4])
}

func TestDependsOnLayer(t *testing.T) {
	message := &tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: 7}}
	update := &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: message}}}
	if layercompat.DependsOnLayer(update) {
		t.Fatal("plain message requires a layer declaration")
	}
	message.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: 2}
	if !layercompat.DependsOnLayer(update) {
		t.Fatal("nested reply header needs the declared layer's constructor")
	}
	// Constructors that changed after layer 231 only.
	for name, enc := range map[string]bin.Encoder{
		"updatePeerSettings": &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdatePeerSettings{Peer: &tg.PeerUser{UserID: 7}}}},
		"draftMessage":       &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateDraftMessage{Peer: &tg.PeerUser{UserID: 7}, Draft: &tg.DraftMessage{}}}},
		"users.userFull":     &tg.UsersUserFull{},
	} {
		if !layercompat.DependsOnLayer(enc) {
			t.Errorf("%s needs the declared layer's constructor", name)
		}
	}
}

func TestForLayerKeepsConstructorFormsPerConnection(t *testing.T) {
	channel := &tg.Channel{ID: 7, Photo: &tg.ChatPhotoEmpty{}}
	channelFull := &tg.ChannelFull{
		ID:             7,
		About:          "about",
		ChatPhoto:      &tg.PhotoEmpty{},
		NotifySettings: tg.PeerNotifySettings{},
	}
	userFull := &tg.UsersUserFull{FullUser: tg.UserFull{ID: 7, About: "about"}}
	replyHeader := &tg.MessageReplyHeader{ReplyToMsgID: 4}

	tests := []struct {
		name string
		enc  bin.Encoder
		old  uint32
		new  uint32
		// latest is the id from layer 235 where it differs from new.
		latest uint32
		off    int
	}{
		{name: "channel", enc: channel, old: 0xd49f34c6, new: 0x7ad15240, off: 0},
		{name: "channelFull", enc: channelFull, old: 0xa04e8d3a, new: 0xc4c4dd40, off: 0},
		{name: "userFull", enc: userFull, old: 0x06cbe645, new: 0xb90c2afd, latest: 0x12c774ad, off: 4},
		{name: "messageReplyHeader", enc: replyHeader, old: 0x1b97dd66, new: 0xddb5ab75, off: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, layer := range []int64{227, 228, 230} {
				old := encodeForTest(t, tt.enc, layer, true)
				if got := idAt(old, tt.off); got != tt.old {
					t.Fatalf("layer %d constructor = %#08x, want %#08x", layer, got, tt.old)
				}
			}

			for _, layer := range []int64{232, 233, 234} {
				newer := encodeForTest(t, tt.enc, layer, true)
				if got := idAt(newer, tt.off); got != tt.new {
					t.Fatalf("layer %d constructor = %#08x, want %#08x", layer, got, tt.new)
				}
			}

			undeclared := encodeForTest(t, tt.enc, 0, false)
			if got := idAt(undeclared, tt.off); got != tt.old {
				t.Fatalf("undeclared constructor = %#08x, want %#08x", got, tt.old)
			}

			future := encodeForTest(t, tt.enc, 10000, true)
			want := cmp.Or(tt.latest, tt.new)
			if got := idAt(future, tt.off); got != want {
				t.Fatalf("future constructor = %#08x, want %#08x", got, want)
			}
		})
	}
}

func TestForLayerRemovesOnlyNewFieldsFromLegacyForms(t *testing.T) {
	channel := &tg.Channel{
		ID:           7,
		Photo:        &tg.ChatPhotoEmpty{},
		InNews:       true,
		ForumSidebar: true,
		PinnedMsgID:  12,
	}
	channelFull := &tg.ChannelFull{
		ID:             7,
		About:          "full-about",
		ChatPhoto:      &tg.PhotoEmpty{},
		NotifySettings: tg.PeerNotifySettings{},
		ShareTheme:     &tg.ShareThemeDefault{},
	}
	userFull := &tg.UsersUserFull{FullUser: tg.UserFull{
		ID:         7,
		About:      "preserved",
		WalletCard: tg.WalletCard{Address: "omit-this-wallet"},
		ShareTheme: &tg.ShareThemeDefault{},
	}}
	replyHeader := &tg.MessageReplyHeader{
		ReplyToMsgID: 4,
		QuoteRich:    []tg.RichTextClass{&tg.TextPlain{Text: "omit-this-quote"}},
	}

	channelBytes := encodeForTest(t, channel, 230, true)
	if idAt(channelBytes, 0) != 0xd49f34c6 {
		t.Fatalf("legacy channel constructor = %#08x", idAt(channelBytes, 0))
	}
	channelFlags2 := binary.LittleEndian.Uint32(channelBytes[8:12])
	if channelFlags2&(1<<21|1<<22|1<<23) != 0 {
		t.Fatalf("legacy channel has new-only flags %#08x", channelFlags2)
	}
	if got := binary.LittleEndian.Uint64(channelBytes[12:20]); got != 7 {
		t.Fatalf("legacy channel id = %d, want 7", got)
	}
	if !channel.InNews || !channel.ForumSidebar || channel.PinnedMsgID != 12 {
		t.Fatal("legacy encoding mutated the shared channel")
	}

	channelFullBytes := encodeForTest(t, channelFull, 230, true)
	if got := binary.LittleEndian.Uint32(channelFullBytes[8:12]); got&(1<<25) != 0 {
		t.Fatalf("legacy channelFull has share_theme flag %#08x", got)
	}
	if !bytes.Contains(channelFullBytes, []byte("full-about")) || channelFull.ShareTheme == nil || channelFull.About != "full-about" {
		t.Fatal("legacy encoding mutated the shared channelFull")
	}

	userBytes := encodeForTest(t, userFull, 230, true)
	if got := binary.LittleEndian.Uint32(userBytes[12:16]); got&(1<<19|1<<27) != 0 {
		t.Fatalf("legacy userFull has new-only flags2 %#08x", got)
	}
	if !bytes.Contains(userBytes, []byte("preserved")) || bytes.Contains(userBytes, []byte("omit-this-wallet")) || userFull.FullUser.About != "preserved" || userFull.FullUser.WalletCard.Address != "omit-this-wallet" {
		t.Fatal("legacy userFull was not preserved or the source was mutated")
	}

	headerBytes := encodeForTest(t, replyHeader, 230, true)
	if got := binary.LittleEndian.Uint32(headerBytes[4:8]); got&(1<<14) != 0 {
		t.Fatalf("legacy reply header has quote_rich flag %#08x", got)
	}
	if got := binary.LittleEndian.Uint32(headerBytes[8:12]); got != 4 {
		t.Fatalf("legacy reply header message id = %d, want 4", got)
	}
	if bytes.Contains(headerBytes, []byte("omit-this-quote")) || replyHeader.QuoteRich == nil {
		t.Fatal("legacy encoding mutated the shared reply header")
	}
}

func TestForLayerAdaptsNestedConstructorInterfaces(t *testing.T) {
	channel := &tg.Channel{ID: 7, Photo: &tg.ChatPhotoEmpty{}}
	channels := &tg.MessagesChats{Chats: []tg.ChatClass{channel}}
	channelBytes := encodeForTest(t, channels, 228, true)
	if got := idAt(channelBytes, 12); got != 0xd49f34c6 {
		t.Fatalf("nested channel constructor = %#08x, want %#08x", got, uint32(0xd49f34c6))
	}
	userFull := &tg.UsersUserFull{
		FullUser: tg.UserFull{ID: 7},
		Chats:    []tg.ChatClass{channel},
	}
	userFullBytes := encodeForTest(t, userFull, 228, true)
	oldChannel := []byte{0xc6, 0x34, 0x9f, 0xd4}
	newChannel := []byte{0x40, 0x52, 0xd1, 0x7a}
	if !bytes.Contains(userFullBytes, oldChannel) || bytes.Contains(userFullBytes, newChannel) {
		t.Fatal("nested users.userFull chat did not use only the legacy channel constructor")
	}

	channelFull := &tg.ChannelFull{
		ID:             7,
		ChatPhoto:      &tg.PhotoEmpty{},
		NotifySettings: tg.PeerNotifySettings{},
	}
	fullResponse := &tg.MessagesChatFull{FullChat: channelFull}
	fullBytes := encodeForTest(t, fullResponse, 228, true)
	if got := idAt(fullBytes, 4); got != 0xa04e8d3a {
		t.Fatalf("nested channelFull constructor = %#08x, want %#08x", got, uint32(0xa04e8d3a))
	}

	header := &tg.MessageReplyHeader{ReplyToMsgID: 4}
	message := &tg.Message{ID: 8, PeerID: &tg.PeerUser{UserID: 7}, ReplyTo: header}
	messages := &tg.MessagesMessages{Messages: []tg.MessageClass{message}}
	messageBytes := encodeForTest(t, messages, 228, true)
	oldHeader := []byte{0x66, 0xdd, 0x97, 0x1b}
	newHeader := []byte{0x75, 0xab, 0xb5, 0xdd}
	if !bytes.Contains(messageBytes, oldHeader) || bytes.Contains(messageBytes, newHeader) {
		t.Fatal("nested reply header did not use only the legacy constructor")
	}
	updateBytes := encodeForTest(t, &tg.UpdateNewMessage{Message: message}, 228, true)
	if !bytes.Contains(updateBytes, oldHeader) || bytes.Contains(updateBytes, newHeader) {
		t.Fatal("getDifference message reply did not use only the legacy constructor")
	}
}

func TestForLayerAdaptsReplyTargetInDrafts(t *testing.T) {
	const olderID, newerID = 0x3bd4b7c2, 0x75c1ad70

	reply := &tg.InputReplyToMessage{
		ReplyToMsgID: 3,
		QuoteRich:    []tg.RichTextClass{&tg.TextPlain{Text: "omit-this-quote"}},
	}
	reply.SetQuoteText("kept-quote")
	draft := &tg.DraftMessage{ReplyTo: reply, Message: "draft text", Date: 1}
	dialogs := &tg.MessagesDialogs{Dialogs: []tg.DialogClass{
		&tg.Dialog{Peer: &tg.PeerUser{UserID: 7}, Draft: draft},
	}}
	update := &tg.UpdateDraftMessage{Peer: &tg.PeerUser{UserID: 7}, Draft: draft}
	results := map[string]bin.Encoder{
		"dialogs":    dialogs,
		"difference": &tg.UpdatesDifference{OtherUpdates: []tg.UpdateClass{update}},
		"push":       &tg.Updates{Updates: []tg.UpdateClass{update}},
	}

	olderTag := binary.LittleEndian.AppendUint32(nil, olderID)
	newerTag := binary.LittleEndian.AppendUint32(nil, newerID)
	for name, result := range results {
		t.Run(name, func(t *testing.T) {
			for _, layer := range []int64{228, 231} {
				encoded := encodeForTest(t, result, layer, true)
				at := bytes.Index(encoded, olderTag)
				if at < 0 || bytes.Contains(encoded, newerTag) {
					t.Fatalf("layer %d reply target did not use only the older constructor", layer)
				}
				if flags := idAt(encoded, at+4); flags&(1<<8) != 0 {
					t.Fatalf("layer %d reply target has quote_rich flag %#08x", layer, flags)
				}
				if bytes.Contains(encoded, []byte("omit-this-quote")) || !bytes.Contains(encoded, []byte("kept-quote")) {
					t.Fatalf("layer %d reply target has the wrong quote fields", layer)
				}
			}
			for _, layer := range []int64{232, 233, 234} {
				encoded := encodeForTest(t, result, layer, true)
				if !bytes.Contains(encoded, newerTag) || bytes.Contains(encoded, olderTag) {
					t.Fatalf("layer %d reply target did not use only the current constructor", layer)
				}
				if !bytes.Contains(encoded, []byte("omit-this-quote")) {
					t.Fatalf("layer %d reply target lost quote_rich", layer)
				}
			}
		})
	}
	if draft.ReplyTo != reply || len(reply.QuoteRich) != 1 || !reply.Flags.Has(8) {
		t.Fatal("older encoding changed the shared draft reply target")
	}
}

func TestForLayerAdaptsReplyHeadersInShortUpdates(t *testing.T) {
	oldHeader := []byte{0x66, 0xdd, 0x97, 0x1b}
	newHeader := []byte{0x75, 0xab, 0xb5, 0xdd}
	tests := []struct {
		name string
		enc  bin.Encoder
	}{
		{
			name: "short message",
			enc:  &tg.UpdateShortMessage{ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 4}},
		},
		{
			name: "short chat message",
			enc:  &tg.UpdateShortChatMessage{ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 4}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encoded := encodeForTest(t, tt.enc, 228, true)
			if !bytes.Contains(encoded, oldHeader) || bytes.Contains(encoded, newHeader) {
				t.Fatal("short update reply did not use only the legacy constructor")
			}
		})
	}
}

type observingEncoder struct {
	Chat    tg.ChatClass
	File    tg.UploadFileClass
	Scalar  int
	Values  []int32
	observe func(tg.ChatClass, tg.UploadFileClass, int, []int32)
}

func (e *observingEncoder) Encode(*bin.Buffer) error {
	e.observe(e.Chat, e.File, e.Scalar, e.Values)
	return nil
}

func TestForLayerPreservesUntouchedPayloadWhileAdaptingTLObject(t *testing.T) {
	payload := make([]byte, 1<<20)
	values := []int32{3, 5, 8}
	file := &tg.UploadFile{Bytes: payload}
	channel := &tg.Channel{ID: 7, Photo: &tg.ChatPhotoEmpty{}}

	var gotChat tg.ChatClass
	var gotFile tg.UploadFileClass
	var gotScalar int
	var gotValues []int32
	enc := &observingEncoder{
		Chat:   channel,
		File:   file,
		Scalar: 42,
		Values: values,
		observe: func(chat tg.ChatClass, upload tg.UploadFileClass, scalar int, numbers []int32) {
			gotChat, gotFile, gotScalar, gotValues = chat, upload, scalar, numbers
		},
	}
	if err := layercompat.ForLayer(enc, 230, true).Encode(&bin.Buffer{}); err != nil {
		t.Fatalf("encode legacy response: %v", err)
	}

	if gotChat == nil || gotChat.TypeID() != 0xd49f34c6 {
		t.Fatalf("legacy channel constructor = %v, want %#08x", gotChat, uint32(0xd49f34c6))
	}
	if gotFile != file {
		t.Fatal("legacy adaptation copied an unchanged upload.file object")
	}
	gotUpload, ok := gotFile.(*tg.UploadFile)
	if !ok || len(gotUpload.Bytes) != len(payload) || &gotUpload.Bytes[0] != &payload[0] {
		t.Fatal("legacy adaptation copied unchanged upload.file bytes")
	}
	if gotScalar != 42 {
		t.Fatalf("unrelated scalar = %d, want 42", gotScalar)
	}
	if len(gotValues) != len(values) || &gotValues[0] != &values[0] {
		t.Fatal("legacy adaptation copied an unrelated scalar slice")
	}
}
