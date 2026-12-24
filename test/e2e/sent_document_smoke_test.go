package e2e_test

import (
	"context"
	"testing"

	"github.com/gotd/td/tg"
)

// testSmokeSentDocument: A sends B an MP3 the way a client does, under an
// upload name that is not the file's name. B's live push and history carry the
// file's name, duration and title.
func testSmokeSentDocument(t *testing.T) {
	t.Helper()
	f := newSmokeFixture(t)
	const phoneA, phoneB = "+15551056231", "+15551056232"
	seedSmokeUsers(t, f, phoneA, phoneB)
	a, b := newSmokeClient(t, f, "document sender", phoneA), newSmokeClient(t, f, "document recipient", phoneB)

	const fileID = int64(1056231)
	body := []byte("sent document smoke payload")
	parts := uploadSmokeMediaParts(t, f.ctx, a, fileID, body, len(body))
	if err := a.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
		_, err := api.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
			Peer: peerUser(a.id, b.id),
			Media: &tg.InputMediaUploadedDocument{
				File:     &tg.InputFile{ID: fileID, Parts: parts, Name: "audio.mp3"},
				MimeType: "audio/mpeg",
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeAudio{Duration: 12, Title: "Twelve"},
					&tg.DocumentAttributeFilename{FileName: "song.mp3"},
				},
			},
			RandomID: 1056232,
		})
		return err
	}); err != nil {
		t.Fatalf("send music: %v", err)
	}

	assertSmokeSentDocument(t, "live push", documentOf(t, recvOrCtx(t, f.ctx, b.push.newMsg, "music live push")))

	var history tg.MessagesMessagesClass
	if err := b.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
		var err error
		history, err = api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: peerUser(b.id, a.id), Limit: 1})
		return err
	}); err != nil {
		t.Fatalf("music history: %v", err)
	}
	page, ok := history.(*tg.MessagesMessages)
	if !ok || len(page.Messages) != 1 {
		t.Fatalf("music history = %#v, want one message", history)
	}
	message, ok := page.Messages[0].(*tg.Message)
	if !ok {
		t.Fatalf("music history message = %T, want *tg.Message", page.Messages[0])
	}
	assertSmokeSentDocument(t, "history", documentOf(t, message))
}

func assertSmokeSentDocument(t *testing.T, label string, document *tg.Document) {
	t.Helper()
	var name, title string
	var duration int
	for _, attribute := range document.Attributes {
		switch value := attribute.(type) {
		case *tg.DocumentAttributeFilename:
			name = value.FileName
		case *tg.DocumentAttributeAudio:
			duration, title = value.Duration, value.Title
		}
	}
	if name != "song.mp3" || title != "Twelve" || duration != 12 {
		t.Fatalf("%s document = (%q, %q, %d), want song.mp3 titled Twelve lasting 12s", label, name, title, duration)
	}
}
