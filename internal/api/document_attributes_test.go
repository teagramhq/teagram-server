package api_test

import (
	"bytes"
	"context"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/store"
)

type documentCase struct {
	name       string
	uploadName string
	mimeType   string
	attributes []tg.DocumentAttributeClass
	want       []tg.DocumentAttributeClass
}

func fileName(name string) *tg.DocumentAttributeFilename {
	return &tg.DocumentAttributeFilename{FileName: name}
}

func documentUsers(t *testing.T, s *store.Store, phones ...string) []store.User {
	t.Helper()
	users := make([]store.User, len(phones))
	for i, phone := range phones {
		user, err := s.CreateUser(context.Background(), phone)
		if err != nil {
			t.Fatalf("create user %s: %v", phone, err)
		}
		users[i] = user
	}
	return users
}

// wireAttributes compares attributes as the client reads them: encoded, which
// also settles the conditional flags, and independent of their order.
func wireAttributes(t *testing.T, attributes []tg.DocumentAttributeClass) []string {
	t.Helper()
	encoded := make([]string, len(attributes))
	for i, attribute := range attributes {
		var buf bin.Buffer
		if err := attribute.Encode(&buf); err != nil {
			t.Fatalf("encode attribute %T: %v", attribute, err)
		}
		encoded[i] = string(buf.Buf)
	}
	slices.Sort(encoded)
	return encoded
}

func assertDocumentAttributes(t *testing.T, label string, document *tg.Document, want []tg.DocumentAttributeClass) {
	t.Helper()
	if !slices.Equal(wireAttributes(t, document.Attributes), wireAttributes(t, want)) {
		t.Errorf("%s attributes = %v, want %v", label, document.Attributes, want)
	}
}

func documentsIn(classes []tg.MessageClass) []*tg.Document {
	var documents []*tg.Document
	for _, class := range classes {
		message, ok := class.(*tg.Message)
		if !ok {
			continue
		}
		media, ok := message.Media.(*tg.MessageMediaDocument)
		if !ok {
			continue
		}
		if document, ok := media.Document.(*tg.Document); ok {
			documents = append(documents, document)
		}
	}
	return documents
}

func documentsInUpdates(updates []tg.UpdateClass) []*tg.Document {
	var messages []tg.MessageClass
	for _, update := range updates {
		switch u := update.(type) {
		case *tg.UpdateNewMessage:
			messages = append(messages, u.Message)
		case *tg.UpdateNewChannelMessage:
			messages = append(messages, u.Message)
		}
	}
	return documentsIn(messages)
}

func documentsInReply(t *testing.T, label string, reply bin.Encoder) []*tg.Document {
	t.Helper()
	assertEncodes(t, reply)
	switch r := reply.(type) {
	case *tg.Updates:
		return documentsInUpdates(r.Updates)
	case *tg.MessagesMessages:
		return documentsIn(r.Messages)
	case *tg.MessagesMessagesSlice:
		return documentsIn(r.Messages)
	case *tg.UpdatesDifference:
		return documentsIn(r.NewMessages)
	case *tg.MessagesDialogs:
		return documentsIn(r.Messages)
	case *tg.MessagesDialogsSlice:
		return documentsIn(r.Messages)
	case *tg.MessagesSavedGifs:
		var documents []*tg.Document
		for _, gif := range r.Gifs {
			if document, ok := gif.(*tg.Document); ok {
				documents = append(documents, document)
			}
		}
		return documents
	default:
		t.Fatalf("%s reply = %T", label, reply)
		return nil
	}
}

func assertReplyDocuments(t *testing.T, label string, reply bin.Encoder, err error, count int, want []tg.DocumentAttributeClass) []*tg.Document {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	documents := documentsInReply(t, label, reply)
	if len(documents) != count {
		t.Fatalf("%s has %d documents, want %d", label, len(documents), count)
	}
	for _, document := range documents {
		assertDocumentAttributes(t, label, document, want)
	}
	return documents
}

// runDocumentCases sends each case from one account to another and checks what
// the sender is answered and what the recipient reads back from history.
func runDocumentCases(t *testing.T, senderPhone, recipientPhone string, cases []documentCase) {
	t.Helper()
	s := openStore(t)
	blobs := newBlobs(t)
	users := documentUsers(t, s, senderPhone, recipientPhone)
	a, b := users[0], users[1]
	for i, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			clientFileID := int64(5600 + i)
			saveParts(t, s, a.ID, clientFileID, []byte("document"))
			media := uploadedDocument(clientFileID, 1, tt.uploadName, tt.mimeType)
			media.Attributes = tt.attributes
			reply, err := api.SendMediaForTest(s, a.ID, blobs, api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
				Peer: api.InputPeerUser(a.ID, b.ID), Media: media, RandomID: int64(5650 + i),
			})
			sent := assertReplyDocuments(t, "send result", reply, err, 1, tt.want)

			history, err := api.GetHistoryForTest(s, b.ID, &tg.MessagesGetHistoryRequest{Peer: api.InputPeerUser(b.ID, a.ID), Limit: 1})
			read := assertReplyDocuments(t, "recipient history", history, err, 1, tt.want)
			if read[0].ID != sent[0].ID {
				t.Fatalf("recipient history document = %d, want %d", read[0].ID, sent[0].ID)
			}
		})
	}
}

func TestSentDocumentKeepsNameAndAttributes(t *testing.T) {
	t.Parallel()
	waveform := []byte{1, 2, 3, 4, 5}
	runDocumentCases(t, "+15551562301", "+15551562302", []documentCase{
		{
			name: "text file", uploadName: "document.plain", mimeType: "text/plain",
			attributes: []tg.DocumentAttributeClass{fileName("w5597.txt")},
			want:       []tg.DocumentAttributeClass{fileName("w5597.txt")},
		},
		{
			name: "image sent as a file", uploadName: "document.png", mimeType: "image/png",
			attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeImageSize{W: 40, H: 30}, fileName("w5597.png")},
			want:       []tg.DocumentAttributeClass{&tg.DocumentAttributeImageSize{W: 40, H: 30}, fileName("w5597.png")},
		},
		{
			name: "upload name when there is no file name attribute", uploadName: "notes.txt", mimeType: "text/plain",
			want: []tg.DocumentAttributeClass{fileName("notes.txt")},
		},
		{
			name: "unusable file name attribute", uploadName: "document.plain", mimeType: "text/plain",
			attributes: []tg.DocumentAttributeClass{fileName("evil\u202etxt.exe")},
		},
		{
			name: "music", uploadName: "audio.mp3", mimeType: "audio/mpeg",
			attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeAudio{Duration: 12, Title: "Twelve", Performer: "The Seconds"}, fileName("song.mp3"),
			},
			want: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeAudio{Duration: 12, Title: "Twelve", Performer: "The Seconds"}, fileName("song.mp3"),
			},
		},
		{
			name: "voice message", uploadName: "voice.ogg", mimeType: "audio/ogg",
			attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true, Duration: 3, Waveform: waveform}},
			want:       []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true, Duration: 3, Waveform: waveform}, fileName("voice.ogg")},
		},
		{
			name: "video", uploadName: "video.mp4", mimeType: "video/mp4",
			attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{W: 320, H: 240, Duration: 4.5, SupportsStreaming: true}, fileName("clip.mp4"),
			},
			want: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{W: 320, H: 240, Duration: 4.5, SupportsStreaming: true}, fileName("clip.mp4"),
			},
		},
		{
			name: "silent round video", uploadName: "round.mp4", mimeType: "video/mp4",
			attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{RoundMessage: true, Nosound: true, W: 384, H: 384, Duration: 2}},
			want: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{RoundMessage: true, Nosound: true, W: 384, H: 384, Duration: 2}, fileName("round.mp4"),
			},
		},
		{
			name: "gif", uploadName: "animation.mp4", mimeType: "video/mp4",
			attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeAnimated{}, &tg.DocumentAttributeVideo{W: 100, H: 50, Duration: 1}, fileName("loop.mp4"),
			},
			want: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{W: 100, H: 50, Duration: 1}, &tg.DocumentAttributeAnimated{}, fileName("loop.mp4"),
			},
		},
	})
}

func TestSentDocumentDropsOutOfBoundsValues(t *testing.T) {
	t.Parallel()
	const week = 7 * 24 * 60 * 60
	longest := strings.Repeat("n", 255)
	cases := []documentCase{
		{
			name: "audio values at their limits are kept",
			attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeAudio{Duration: week, Title: longest, Performer: longest, Waveform: bytes.Repeat([]byte{7}, 128)},
			},
			want: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeAudio{Duration: week, Title: longest, Performer: longest, Waveform: bytes.Repeat([]byte{7}, 128)},
			},
		},
		{
			name: "audio values over their limits",
			attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeAudio{Duration: week + 1, Title: longest + "n", Performer: "a\u202eb", Waveform: bytes.Repeat([]byte{7}, 129)},
			},
			want: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{}},
		},
		{
			name:       "negative audio duration",
			attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true, Duration: -1, Title: "nul\x00"}},
			want:       []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true}},
		},
		{
			name:       "video values at their limits are kept",
			attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{W: 1, H: 10000, Duration: week}},
			want:       []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{W: 1, H: 10000, Duration: week}},
		},
		{
			name:       "video values outside their limits",
			attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{W: 10001, H: -1, Duration: week + 0.5}},
			want:       []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{}},
		},
		{
			name:       "negative video duration",
			attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{W: 8, H: 8, Duration: -0.5}},
			want:       []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{W: 8, H: 8}},
		},
		{
			name:       "video duration that is not a number",
			attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{W: 8, H: 8, Duration: math.NaN()}},
			want:       []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{W: 8, H: 8}},
		},
		{
			name:       "infinite video duration",
			attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{W: 8, H: 8, Duration: math.Inf(1)}},
			want:       []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{W: 8, H: 8}},
		},
		{
			name:       "image width over the limit",
			attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeImageSize{W: 10001, H: 5}},
		},
		{
			name:       "image height of zero",
			attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeImageSize{W: 5, H: 0}},
		},
	}
	for i := range cases {
		cases[i].uploadName, cases[i].mimeType = "file.bin", "application/octet-stream"
		cases[i].want = append(cases[i].want, fileName("file.bin"))
	}
	runDocumentCases(t, "+15551562311", "+15551562312", cases)
}

func TestSentDocumentAttributesOnEveryReadPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	blobs := s.PartBlobs()
	users := documentUsers(t, s, "+15551562321", "+15551562322", "+15551562323")
	a, b, c := users[0], users[1], users[2]
	music := []tg.DocumentAttributeClass{
		&tg.DocumentAttributeAudio{Duration: 12, Title: "Twelve", Performer: "The Seconds"}, fileName("song.mp3"),
	}
	upload := func(clientFileID int64, mimeType string, attributes []tg.DocumentAttributeClass) *tg.InputMediaUploadedDocument {
		saveParts(t, s, a.ID, clientFileID, []byte("document"))
		media := uploadedDocument(clientFileID, 1, "audio.mp3", mimeType)
		media.Attributes = attributes
		return media
	}

	reply, err := api.SendMediaForTest(s, a.ID, blobs, api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: api.InputPeerUser(a.ID, b.ID), Media: upload(5701, "audio/mpeg", music), RandomID: 5751,
	})
	sent := assertReplyDocuments(t, "send result", reply, err, 1, music)
	reply, err = api.SendMediaForTest(s, a.ID, blobs, api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: api.InputPeerUser(a.ID, b.ID), Media: upload(5701, "audio/mpeg", music), RandomID: 5751,
	})
	assertReplyDocuments(t, "retried send result", reply, err, 1, music)

	updates, _, _, err := api.BuildUpdatesForTest(s, b.ID, 0)
	if err != nil {
		t.Fatalf("live update: %v", err)
	}
	live := documentsInUpdates(updates)
	if len(live) != 1 {
		t.Fatalf("live update documents = %d, want 1", len(live))
	}
	assertDocumentAttributes(t, "live update", live[0], music)

	history, err := api.GetHistoryForTest(s, b.ID, &tg.MessagesGetHistoryRequest{Peer: api.InputPeerUser(b.ID, a.ID), Limit: 10})
	assertReplyDocuments(t, "history", history, err, 1, music)
	difference, err := api.GetDifferenceForTest(s, b.ID, &tg.UpdatesGetDifferenceRequest{Pts: 0})
	assertReplyDocuments(t, "difference", difference, err, 1, music)
	dialogs, err := api.GetDialogsForTest(s, b.ID)
	assertReplyDocuments(t, "dialogs", dialogs, err, 1, music)
	found, err := api.SearchForTest(s, b.ID, &tg.MessagesSearchRequest{
		Peer: api.InputPeerUser(b.ID, a.ID), Filter: &tg.InputMessagesFilterMusic{}, Limit: 10,
	})
	assertReplyDocuments(t, "music search", found, err, 1, music)
	counted, err := api.SearchCountersForTest(s, b.ID, &tg.MessagesGetSearchCountersRequest{
		Peer: api.InputPeerUser(b.ID, a.ID), Filters: []tg.MessagesFilterClass{&tg.InputMessagesFilterMusic{}},
	})
	if err != nil {
		t.Fatalf("music counter: %v", err)
	}
	counters, ok := counted.(*tg.MessagesSearchCounterVector)
	if !ok || len(counters.Elems) != 1 || counters.Elems[0].Count != 1 {
		t.Fatalf("music counter = %#v, want 1", counted)
	}

	inbox, ok := history.(*tg.MessagesMessages)
	if !ok {
		t.Fatalf("history = %T", history)
	}
	forwarded, err := api.ForwardMessagesForTest(s, b.ID, &tg.MessagesForwardMessagesRequest{
		FromPeer: api.InputPeerUser(b.ID, a.ID), ToPeer: api.InputPeerUser(b.ID, c.ID),
		ID: []int{inbox.Messages[0].GetID()}, RandomID: []int64{5752},
	})
	assertReplyDocuments(t, "forward result", forwarded, err, 1, music)
	history, err = api.GetHistoryForTest(s, c.ID, &tg.MessagesGetHistoryRequest{Peer: api.InputPeerUser(c.ID, b.ID), Limit: 10})
	assertReplyDocuments(t, "forwarded history", history, err, 1, music)

	chat, err := s.CreateChat(ctx, a.ID, "documents", []int64{b.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	reply, err = api.SendMediaForTest(s, a.ID, blobs, api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: api.InputPeerChat(a.ID, chat.ID), Media: upload(5702, "audio/mpeg", music), RandomID: 5753,
	})
	assertReplyDocuments(t, "group send result", reply, err, 1, music)
	history, err = api.GetHistoryForTest(s, b.ID, &tg.MessagesGetHistoryRequest{Peer: api.InputPeerChat(b.ID, chat.ID), Limit: 1})
	assertReplyDocuments(t, "group history", history, err, 1, music)

	multi := make([]tg.InputSingleMedia, 2)
	for i := range multi {
		uploaded, err := api.UploadMediaForTest(s, a.ID, blobs, &tg.MessagesUploadMediaRequest{
			Peer: api.InputPeerUser(a.ID, c.ID), Media: upload(int64(5703+i), "audio/mpeg", music),
		})
		if err != nil {
			t.Fatalf("uploadMedia %d: %v", i, err)
		}
		media, ok := uploaded.(*tg.MessageMediaDocument)
		if !ok {
			t.Fatalf("uploadMedia = %T", uploaded)
		}
		document, ok := media.Document.(*tg.Document)
		if !ok {
			t.Fatalf("uploadMedia document = %T", media.Document)
		}
		assertDocumentAttributes(t, "uploadMedia", document, music)
		multi[i] = tg.InputSingleMedia{
			Media:    &tg.InputMediaDocument{ID: &tg.InputDocument{ID: document.ID, AccessHash: document.AccessHash}},
			RandomID: int64(5754 + i),
		}
	}
	album, err := api.SendMultiMediaForTestWithDemoGeneralChat(s, a.ID, &tg.MessagesSendMultiMediaRequest{
		Peer: api.InputPeerUser(a.ID, c.ID), MultiMedia: multi,
	})
	assertReplyDocuments(t, "album result", album, err, 2, music)
	history, err = api.GetHistoryForTest(s, c.ID, &tg.MessagesGetHistoryRequest{Peer: api.InputPeerUser(c.ID, a.ID), Limit: 10})
	assertReplyDocuments(t, "album history", history, err, 2, music)

	gif := []tg.DocumentAttributeClass{
		&tg.DocumentAttributeAnimated{}, &tg.DocumentAttributeVideo{W: 100, H: 50, Duration: 1}, fileName("loop.mp4"),
	}
	sentGIF := []tg.DocumentAttributeClass{gif[1], gif[0], gif[2]}
	reply, err = api.SendMediaForTest(s, a.ID, blobs, api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: api.InputPeerUser(a.ID, b.ID), Media: upload(5705, "video/mp4", gif), RandomID: 5756,
	})
	animation := assertReplyDocuments(t, "gif send result", reply, err, 1, sentGIF)[0]
	if animation.ID == sent[0].ID {
		t.Fatal("gif reused the music document")
	}
	if _, err := api.SaveGifForTest(s, b.ID, &tg.MessagesSaveGifRequest{
		ID: &tg.InputDocument{ID: animation.ID, AccessHash: animation.AccessHash},
	}); err != nil {
		t.Fatalf("save gif: %v", err)
	}
	saved, err := api.GetSavedGifsForTest(s, b.ID)
	assertReplyDocuments(t, "saved gifs", saved, err, 1, sentGIF)
}
