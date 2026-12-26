//go:build linux

package api_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/photothumb"
	"github.com/teagramhq/teagram-server/internal/store"
)

const previewPartSize = 512 << 10

type previewHarness struct {
	*mediaAssemblyHarness

	recorder  photoWorkerRecorder
	recipient store.User
	nextID    int64
}

func newPreviewHarness(t *testing.T) *previewHarness {
	t.Helper()
	h := newMediaAssemblyHarness(t)
	recipient, err := h.store.CreateUser(context.Background(), "+15551990201")
	if err != nil {
		t.Fatalf("create recipient: %v", err)
	}
	return &previewHarness{mediaAssemblyHarness: h, recorder: newPhotoWorkerRecorder(t), recipient: recipient, nextID: 7_000_000}
}

func (p *previewHarness) id() int64 {
	p.nextID++
	return p.nextID
}

// upload saves body as upload parts and returns the input file naming them.
func (p *previewHarness) upload(t *testing.T, body []byte, name string) *tg.InputFile {
	t.Helper()
	id := p.id()
	parts := make([][]byte, 0, len(body)/previewPartSize+1)
	for start := 0; start < len(body); start += previewPartSize {
		parts = append(parts, body[start:min(start+previewPartSize, len(body))])
	}
	saveParts(t, p.store, p.user.ID, id, parts...)
	return &tg.InputFile{ID: id, Parts: len(parts), Name: name}
}

// video uploads a video body and, unless thumb is nil, its thumbnail.
func (p *previewHarness) video(t *testing.T, thumb tg.InputFileClass, attributes ...tg.DocumentAttributeClass) *tg.InputMediaUploadedDocument {
	t.Helper()
	media := &tg.InputMediaUploadedDocument{
		File: p.upload(t, []byte("synthetic mp4 body"), "clip.mp4"), MimeType: "video/mp4",
		Attributes: append([]tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{W: 640, H: 360, Duration: 5}}, attributes...),
	}
	if thumb != nil {
		media.SetThumb(thumb)
	}
	return media
}

func (p *previewHarness) send(peer tg.InputPeerClass, media tg.InputMediaClass, randomID int64) (bin.Encoder, error) {
	return api.SendMediaForTestWithPhotoThumbs(p.store, p.user.ID, p.local, api.TestMaxUserStorageBytes, p.recorder.supervisor,
		&tg.MessagesSendMediaRequest{Peer: peer, Media: media, RandomID: randomID})
}

func (p *previewHarness) sendToRecipient(t *testing.T, media tg.InputMediaClass) (*tg.Message, *tg.Document) {
	t.Helper()
	result, err := p.send(api.InputPeerUser(p.user.ID, p.recipient.ID), media, p.id())
	if err != nil {
		t.Fatalf("send document: %v", err)
	}
	message := messageOf(t, result)
	return message, documentOfMessage(t, message)
}

func documentOfMessage(t *testing.T, message *tg.Message) *tg.Document {
	t.Helper()
	media, ok := message.Media.(*tg.MessageMediaDocument)
	if !ok {
		t.Fatalf("message media = %T, want *tg.MessageMediaDocument", message.Media)
	}
	document, ok := media.Document.(*tg.Document)
	if !ok {
		t.Fatalf("document = %T, want *tg.Document", media.Document)
	}
	return document
}

// recipientDocument reads the document as the recipient's history renders it.
func (p *previewHarness) recipientDocument(t *testing.T, documentID int64) *tg.Document {
	t.Helper()
	result, err := api.GetHistoryForTest(p.store, p.recipient.ID, &tg.MessagesGetHistoryRequest{
		Peer: api.InputPeerUser(p.recipient.ID, p.user.ID), Limit: 50,
	})
	if err != nil {
		t.Fatalf("recipient history: %v", err)
	}
	history, ok := result.(*tg.MessagesMessages)
	if !ok {
		t.Fatalf("recipient history = %T", result)
	}
	for _, class := range history.Messages {
		if message, ok := class.(*tg.Message); ok && message.Media != nil {
			if document := documentOfMessage(t, message); document.ID == documentID {
				return document
			}
		}
	}
	t.Fatalf("recipient history omitted document %d", documentID)
	return nil
}

func previewSize(t *testing.T, document *tg.Document) *tg.PhotoSize {
	t.Helper()
	thumbs, ok := document.GetThumbs()
	if !ok || len(thumbs) != 2 {
		t.Fatalf("document thumbs = %#v, want stripped and m", thumbs)
	}
	stripped, ok := thumbs[0].(*tg.PhotoStrippedSize)
	if !ok || stripped.Type != "i" || len(stripped.Bytes) < 4 {
		t.Fatalf("stripped thumb = %#v", thumbs[0])
	}
	m, ok := thumbs[1].(*tg.PhotoSize)
	if !ok || m.Type != "m" || m.Size < 1 || m.Size > 65536 {
		t.Fatalf("m thumb = %#v", thumbs[1])
	}
	return m
}

func assertNoPreview(t *testing.T, document *tg.Document) {
	t.Helper()
	if thumbs, ok := document.GetThumbs(); ok {
		t.Fatalf("document thumbs = %#v, want none", thumbs)
	}
}

func (p *previewHarness) download(viewerID int64, document *tg.Document, thumbSize string) ([]byte, error) {
	result, err := api.GetFileForTest(p.store, viewerID, p.local, &tg.UploadGetFileRequest{
		Location: &tg.InputDocumentFileLocation{ID: document.ID, AccessHash: document.AccessHash, ThumbSize: thumbSize},
		Limit:    api.MaxDownloadChunk,
	})
	if err != nil {
		return nil, err
	}
	file, ok := result.(*tg.UploadFile)
	if !ok {
		return nil, errMediaNotFile
	}
	return file.Bytes, nil
}

var errMediaNotFile = errors.New("download result is not upload.file")

func (p *previewHarness) assertPreviewDownload(t *testing.T, viewerID int64, document *tg.Document, width, height int, uploaded []byte) {
	t.Helper()
	m := previewSize(t, document)
	if m.W != width || m.H != height {
		t.Fatalf("preview = %dx%d, want %dx%d", m.W, m.H, width, height)
	}
	body, err := p.download(viewerID, document, "m")
	if err != nil {
		t.Fatalf("download preview: %v", err)
	}
	if len(body) != m.Size {
		t.Fatalf("preview bytes = %d, advertised %d", len(body), m.Size)
	}
	if bytes.Equal(body, uploaded) {
		t.Fatal("served preview is the uploaded thumbnail")
	}
	decoded, err := jpeg.Decode(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if got := decoded.Bounds(); got.Dx() != width || got.Dy() != height {
		t.Fatalf("preview pixels = %dx%d, want %dx%d", got.Dx(), got.Dy(), width, height)
	}
}

func (p *previewHarness) assertNoUploadParts(t *testing.T, files ...tg.InputFileClass) {
	t.Helper()
	for _, file := range files {
		input, ok := file.(*tg.InputFile)
		if !ok {
			t.Fatalf("input file = %T", file)
		}
		count, _, _, err := p.store.UploadPartsSummary(context.Background(), p.user.ID, input.ID)
		if err != nil || count != 0 {
			t.Fatalf("upload %d still has %d parts, err %v", input.ID, count, err)
		}
	}
}

// reencodeStableJPEG is a thumbnail that decoding and re-encoding at the
// worker's quality reproduces byte for byte.
func reencodeStableJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	source := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			source.SetRGBA(x, y, color.RGBA{R: 128, G: 128, B: 128, A: 255})
		}
	}
	var current image.Image = source
	var previous []byte
	for range 8 {
		var encoded bytes.Buffer
		if err := jpeg.Encode(&encoded, current, &jpeg.Options{Quality: 85}); err != nil {
			t.Fatalf("encode stable JPEG: %v", err)
		}
		if bytes.Equal(previous, encoded.Bytes()) {
			return previous
		}
		previous = encoded.Bytes()
		decoded, err := jpeg.Decode(bytes.NewReader(previous))
		if err != nil {
			t.Fatalf("decode stable JPEG: %v", err)
		}
		current = decoded
	}
	t.Fatal("JPEG did not reach a fixed point")
	return nil
}

func TestDocumentThumbnailBecomesServerPreview(t *testing.T) {
	t.Parallel()
	p := newPreviewHarness(t)
	for _, tc := range []struct {
		name          string
		thumb         []byte
		width, height int
	}{
		{name: "larger than 320", thumb: jpegPhotoPayload(t, 640, 360), width: 320, height: 180},
		{name: "320 or less keeps its size", thumb: jpegPhotoPayload(t, 200, 112), width: 200, height: 112},
		{name: "stable under re-encoding", thumb: reencodeStableJPEG(t, 64, 64), width: 64, height: 64},
	} {
		thumb := p.upload(t, tc.thumb, "thumb.jpg")
		media := p.video(t, thumb)
		_, sent := p.sendToRecipient(t, media)
		if m := previewSize(t, sent); m.W != tc.width || m.H != tc.height {
			t.Fatalf("%s: sender preview = %dx%d", tc.name, m.W, m.H)
		}
		received := p.recipientDocument(t, sent.ID)
		p.assertPreviewDownload(t, p.recipient.ID, received, tc.width, tc.height, tc.thumb)
		original, err := p.download(p.recipient.ID, received, "")
		if err != nil || string(original) != "synthetic mp4 body" {
			t.Fatalf("%s: original download = %q, %v", tc.name, original, err)
		}
		for _, size := range []string{"i", "s", "x", "mm"} {
			if _, err := p.download(p.recipient.ID, received, size); mediaAssemblyRPCCode(err) != "LOCATION_INVALID" {
				t.Fatalf("%s: size %q = %v, want LOCATION_INVALID", tc.name, size, err)
			}
		}
		p.assertNoUploadParts(t, media.File, thumb)
	}
}

func TestSentGIFCanBeSavedWithItsPreview(t *testing.T) {
	t.Parallel()
	p := newPreviewHarness(t)
	thumb := jpegPhotoPayload(t, 320, 240)
	_, sent := p.sendToRecipient(t, p.video(t, p.upload(t, thumb, "thumb.jpg"), &tg.DocumentAttributeAnimated{}))
	received := p.recipientDocument(t, sent.ID)
	p.assertPreviewDownload(t, p.recipient.ID, received, 320, 240, thumb)

	if _, err := api.SaveGifForTest(p.store, p.recipient.ID, &tg.MessagesSaveGifRequest{
		ID: &tg.InputDocument{ID: received.ID, AccessHash: received.AccessHash},
	}); err != nil {
		t.Fatalf("save GIF: %v", err)
	}
	result, err := api.GetSavedGifsForTest(p.store, p.recipient.ID)
	if err != nil {
		t.Fatalf("get saved GIFs: %v", err)
	}
	saved, ok := result.(*tg.MessagesSavedGifs)
	if !ok || len(saved.Gifs) != 1 {
		t.Fatalf("saved GIFs = %#v, want one", result)
	}
	listed, ok := saved.Gifs[0].(*tg.Document)
	if !ok || listed.ID != sent.ID {
		t.Fatalf("saved GIF = %#v, want %d", saved.Gifs[0], sent.ID)
	}
	p.assertPreviewDownload(t, p.recipient.ID, listed, 320, 240, thumb)
}

func TestVideoAlbumKeepsCaptionAndPreviews(t *testing.T) {
	t.Parallel()
	p := newPreviewHarness(t)
	peer := api.InputPeerUser(p.user.ID, p.recipient.ID)
	thumb := jpegPhotoPayload(t, 640, 360)
	multi := make([]tg.InputSingleMedia, 0, 2)
	for i := range 2 {
		media := p.video(t, p.upload(t, thumb, "thumb.jpg"))
		media.SetVideoCover(&tg.InputPhoto{ID: 999_999, AccessHash: 1})
		result, err := api.UploadMediaForTestWithPhotoThumbs(p.store, p.user.ID, p.local, p.recorder.supervisor,
			&tg.MessagesUploadMediaRequest{Peer: peer, Media: media})
		if err != nil {
			t.Fatalf("upload video %d: %v", i, err)
		}
		stored, ok := result.(*tg.MessageMediaDocument)
		if !ok {
			t.Fatalf("uploaded media = %T", result)
		}
		document, ok := stored.Document.(*tg.Document)
		if !ok {
			t.Fatalf("uploaded document = %T", stored.Document)
		}
		previewSize(t, document)
		input := &tg.InputMediaDocument{ID: &tg.InputDocument{ID: document.ID, AccessHash: document.AccessHash}}
		input.SetVideoCover(&tg.InputPhoto{ID: 999_999, AccessHash: 1})
		single := tg.InputSingleMedia{Media: input, RandomID: p.id()}
		if i == 0 {
			single.Message = "two videos"
		}
		multi = append(multi, single)
	}
	result, err := api.SendMultiMediaForTestWithDemoGeneralChat(p.store, p.user.ID,
		&tg.MessagesSendMultiMediaRequest{Peer: peer, MultiMedia: multi})
	if err != nil {
		t.Fatalf("send album: %v", err)
	}
	updates, ok := result.(*tg.Updates)
	if !ok {
		t.Fatalf("album result = %T", result)
	}
	var messages []*tg.Message
	for _, update := range updates.Updates {
		if added, ok := update.(*tg.UpdateNewMessage); ok {
			message, ok := added.Message.(*tg.Message)
			if !ok {
				t.Fatalf("album message = %T", added.Message)
			}
			messages = append(messages, message)
		}
	}
	if len(messages) != 2 || messages[0].GroupedID == 0 || messages[0].GroupedID != messages[1].GroupedID || messages[0].Message != "two videos" {
		t.Fatalf("album messages = %#v", messages)
	}
	for _, message := range messages {
		received := p.recipientDocument(t, documentOfMessage(t, message).ID)
		p.assertPreviewDownload(t, p.recipient.ID, received, 320, 180, thumb)
	}
}

func TestUnusableThumbnailSendsDocumentWithoutPreview(t *testing.T) {
	t.Parallel()
	p := newPreviewHarness(t)
	valid := jpegPhotoPayload(t, 640, 360)
	// A valid JPEG past the 1 MiB thumbnail bound, padded with comment segments.
	oversized := valid
	for len(oversized) <= 1<<20 {
		oversized = jpegWithComment(t, oversized, strings.Repeat("x", 65_000))
	}
	forged := bytes.Clone(valid)
	sof := bytes.Index(forged, []byte{0xff, 0xc0})
	if sof < 0 {
		t.Fatal("fixture has no SOF0 marker")
	}
	binary.BigEndian.PutUint32(forged[sof+5:], 0xfffffff0)

	cases := []struct {
		name  string
		thumb func() tg.InputFileClass
	}{
		{"not a JPEG", func() tg.InputFileClass { return p.upload(t, []byte("GIF89a not a JPEG"), "t.jpg") }},
		{"truncated", func() tg.InputFileClass { return p.upload(t, valid[:len(valid)/2], "t.jpg") }},
		{"over 1 MiB", func() tg.InputFileClass { return p.upload(t, oversized, "t.jpg") }},
		{"too many pixels", func() tg.InputFileClass { return p.upload(t, jpegPhotoPayload(t, 1601, 1600), "t.jpg") }},
		{"forged huge dimensions", func() tg.InputFileClass { return p.upload(t, forged, "t.jpg") }},
		{"missing part", func() tg.InputFileClass {
			file := p.upload(t, valid, "t.jpg")
			file.Parts = 2
			return file
		}},
		{"never uploaded", func() tg.InputFileClass { return &tg.InputFile{ID: p.id(), Parts: 1, Name: "t.jpg"} }},
		{"no part count", func() tg.InputFileClass { return &tg.InputFile{ID: p.id(), Name: "t.jpg"} }},
		{"zero part count", func() tg.InputFileClass {
			file := p.upload(t, valid, "t.jpg")
			file.Parts = 0
			return file
		}},
		{"negative part count", func() tg.InputFileClass {
			file := p.upload(t, valid, "t.jpg")
			file.Parts = -1
			return file
		}},
		{"wrong checksum", func() tg.InputFileClass {
			file := p.upload(t, valid, "t.jpg")
			file.MD5Checksum = strings.Repeat("0", 32)
			return file
		}},
	}
	for _, tc := range cases {
		thumb := tc.thumb()
		media := p.video(t, thumb)
		_, sent := p.sendToRecipient(t, media)
		assertNoPreview(t, sent)
		if _, err := p.download(p.recipient.ID, sent, "m"); mediaAssemblyRPCCode(err) != "LOCATION_INVALID" {
			t.Fatalf("%s: preview download = %v, want LOCATION_INVALID", tc.name, err)
		}
		p.assertNoUploadParts(t, thumb)
	}
	if calls := p.recorder.calls(t); calls != 0 {
		t.Fatalf("unusable thumbnails started %d worker runs", calls)
	}

	for _, account := range []int64{900_001, 900_002} {
		lease, reason := p.recorder.supervisor.TryAcquire(account)
		if reason != photothumb.FailureNone {
			t.Fatalf("fill worker slot: %v", reason)
		}
		defer lease.Close()
	}
	thumb := p.upload(t, valid, "t.jpg")
	media := p.video(t, thumb)
	_, sent := p.sendToRecipient(t, media)
	assertNoPreview(t, sent)
	p.assertNoUploadParts(t, media.File, thumb)
	if calls := p.recorder.calls(t); calls != 0 {
		t.Fatalf("busy slots started %d worker runs", calls)
	}
}

func TestFailedThumbnailWorkerSendsDocumentWithoutPreview(t *testing.T) {
	t.Parallel()
	p := newPreviewHarness(t)
	p.recorder = newPhotoWorkerRecorderWithFirstFailure(t, "worker")
	_, sent := p.sendToRecipient(t, p.video(t, p.upload(t, jpegPhotoPayload(t, 640, 360), "t.jpg")))
	assertNoPreview(t, sent)
}

func TestDocumentPreviewGivesWayToStorageQuota(t *testing.T) {
	t.Parallel()
	p := newPreviewHarness(t)
	peer := api.InputPeerUser(p.user.ID, p.recipient.ID)
	thumb := jpegPhotoPayload(t, 640, 360)
	send := func(maxBytes int64) (bin.Encoder, error) {
		media := p.video(t, p.upload(t, thumb, "t.jpg"))
		return api.SendMediaForTestWithPhotoThumbs(p.store, p.user.ID, p.local, maxBytes, p.recorder.supervisor,
			&tg.MessagesSendMediaRequest{Peer: peer, Media: media, RandomID: p.id()})
	}
	result, err := send(int64(len("synthetic mp4 body")) + 100)
	if err != nil {
		t.Fatalf("send with room for the document only: %v", err)
	}
	assertNoPreview(t, documentOfMessage(t, messageOf(t, result)))
	if _, err := send(1); err == nil {
		t.Fatal("send past the storage quota succeeded")
	}
	if calls := p.recorder.calls(t); calls != 0 {
		t.Fatalf("over-quota sends started %d worker runs", calls)
	}
}

func TestRefusedOrRepeatedDocumentSendStartsNoWorker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := newPreviewHarness(t)
	peer := api.InputPeerUser(p.user.ID, p.recipient.ID)
	media := p.video(t, p.upload(t, jpegPhotoPayload(t, 640, 360), "t.jpg"))
	randomID := p.id()
	for range 2 {
		if _, err := p.send(peer, media, randomID); err != nil {
			t.Fatalf("send and repeat: %v", err)
		}
	}
	if calls := p.recorder.calls(t); calls != 1 {
		t.Fatalf("worker runs after a repeated send = %d, want 1", calls)
	}

	if _, err := p.store.BlockUser(ctx, p.user.ID, p.recipient.ID); err != nil {
		t.Fatalf("block recipient: %v", err)
	}
	blocked := p.video(t, p.upload(t, jpegPhotoPayload(t, 640, 360), "t.jpg"))
	if _, err := p.send(peer, blocked, p.id()); err == nil {
		t.Fatal("send to a blocked recipient succeeded")
	}
	missing := p.video(t, p.upload(t, jpegPhotoPayload(t, 640, 360), "t.jpg"))
	missing.File = &tg.InputFile{ID: p.id(), Parts: 1, Name: "clip.mp4"}
	if _, err := p.send(api.InputPeerUser(p.user.ID, p.user.ID), missing, p.id()); mediaAssemblyRPCCode(err) != "MEDIA_INVALID" {
		t.Fatalf("send with no document parts = %v, want MEDIA_INVALID", err)
	}
	if calls := p.recorder.calls(t); calls != 1 {
		t.Fatalf("worker runs after refused sends = %d, want 1", calls)
	}
}

func TestViewOnceDocumentIsRefused(t *testing.T) {
	t.Parallel()
	p := newPreviewHarness(t)
	peer := api.InputPeerUser(p.user.ID, p.recipient.ID)
	for _, withThumb := range []bool{false, true} {
		var thumb tg.InputFileClass
		if withThumb {
			thumb = p.upload(t, jpegPhotoPayload(t, 640, 360), "t.jpg")
		}
		media := p.video(t, thumb)
		media.SetTTLSeconds(2147483647)
		if _, err := p.send(peer, media, p.id()); mediaAssemblyRPCCode(err) != "MEDIA_INVALID" {
			t.Fatalf("view-once send (thumb %v) = %v, want MEDIA_INVALID", withThumb, err)
		}
		_, err := api.UploadMediaForTestWithPhotoThumbs(p.store, p.user.ID, p.local, p.recorder.supervisor,
			&tg.MessagesUploadMediaRequest{Peer: peer, Media: media})
		if mediaAssemblyRPCCode(err) != "MEDIA_INVALID" {
			t.Fatalf("view-once upload (thumb %v) = %v, want MEDIA_INVALID", withThumb, err)
		}
	}
	if got := countFiles(t, context.Background(), p.dsn); got != 0 {
		t.Fatalf("view-once requests stored %d files", got)
	}
	history, err := p.store.History(context.Background(), p.recipient.ID, store.PeerTypeUser, p.user.ID, 0, 10)
	if err != nil || len(history) != 0 {
		t.Fatalf("view-once requests sent %d messages, err %v", len(history), err)
	}
	if calls := p.recorder.calls(t); calls != 0 {
		t.Fatalf("view-once requests started %d worker runs", calls)
	}
}

func TestVideoCoverIsIgnored(t *testing.T) {
	t.Parallel()
	p := newPreviewHarness(t)
	owner, err := p.store.CreateUser(context.Background(), "+15551990202")
	if err != nil {
		t.Fatalf("create cover owner: %v", err)
	}
	coverBody := jpegPhotoPayload(t, 800, 600)
	const coverUpload = int64(7_900_001)
	saveParts(t, p.store, owner.ID, coverUpload, coverBody)
	coverResult, err := api.SendMediaForTest(p.store, owner.ID, p.local, api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: api.InputPeerUser(owner.ID, owner.ID), Media: uploadedPhoto(coverUpload, 1, "c.jpg", jpegPhotoMD5(coverBody)), RandomID: 7_900_002,
	})
	if err != nil {
		t.Fatalf("send cover photo: %v", err)
	}
	cover := photoOfMessage(t, messageOf(t, coverResult))

	thumb := jpegPhotoPayload(t, 640, 360)
	media := p.video(t, p.upload(t, thumb, "t.jpg"))
	media.SetVideoCover(&tg.InputPhoto{ID: cover.ID, AccessHash: cover.AccessHash})
	message, sent := p.sendToRecipient(t, media)
	mediaDocument, ok := message.Media.(*tg.MessageMediaDocument)
	if !ok {
		t.Fatalf("media = %T", message.Media)
	}
	if got, ok := mediaDocument.GetVideoCover(); ok {
		t.Fatalf("message carries video cover %#v", got)
	}
	p.assertPreviewDownload(t, p.recipient.ID, p.recipientDocument(t, sent.ID), 320, 180, thumb)
}

// assertRefusedBoth requires the preview to answer exactly as the document does.
func (p *previewHarness) assertRefusedBoth(t *testing.T, who string, viewerID int64, document *tg.Document) {
	t.Helper()
	for _, size := range []string{"", "m"} {
		if _, err := p.download(viewerID, document, size); mediaAssemblyRPCCode(err) != "LOCATION_INVALID" {
			t.Fatalf("%s: size %q = %v, want LOCATION_INVALID", who, size, err)
		}
	}
}

func (p *previewHarness) derivativeRows(t *testing.T, fileID int64) int {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, p.dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() {
		if err := conn.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	}()
	var rows int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM photo_derivatives WHERE file_id = $1`, fileID).Scan(&rows); err != nil {
		t.Fatalf("count preview rows: %v", err)
	}
	return rows
}

func TestDocumentPreviewFollowsDocumentAccess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := newPreviewHarness(t)
	others := make([]store.User, 0, 2)
	for _, phone := range []string{"+15551990203", "+15551990204"} {
		user, err := p.store.CreateUser(ctx, phone)
		if err != nil {
			t.Fatalf("create %s: %v", phone, err)
		}
		others = append(others, user)
	}
	outsider, removed := others[0], others[1]
	thumb := jpegPhotoPayload(t, 640, 360)

	chat, err := p.store.CreateChat(ctx, p.user.ID, "preview group", []int64{p.recipient.ID, removed.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	if ok, _, _, err := p.store.RemoveChatUser(ctx, chat.ID, removed.ID, p.user.ID); err != nil || !ok {
		t.Fatalf("remove member: %v, %v", ok, err)
	}
	result, err := p.send(api.InputPeerChat(p.user.ID, chat.ID), p.video(t, p.upload(t, thumb, "t.jpg")), p.id())
	if err != nil {
		t.Fatalf("send to chat: %v", err)
	}
	groupDocument := documentOfMessage(t, messageOf(t, result))
	p.assertPreviewDownload(t, p.recipient.ID, groupDocument, 320, 180, thumb)
	p.assertRefusedBoth(t, "outsider", outsider.ID, groupDocument)
	p.assertRefusedBoth(t, "removed member", removed.ID, groupDocument)

	_, private := p.sendToRecipient(t, p.video(t, p.upload(t, thumb, "t.jpg")))
	p.assertPreviewDownload(t, p.recipient.ID, private, 320, 180, thumb)
	wrongHash := *private
	wrongHash.AccessHash ^= 1
	p.assertRefusedBoth(t, "wrong access hash", p.recipient.ID, &wrongHash)
	history, err := p.store.History(ctx, p.user.ID, store.PeerTypeUser, p.recipient.ID, 0, 10)
	if err != nil || len(history) != 1 {
		t.Fatalf("sender history = %d, %v", len(history), err)
	}
	if _, err := p.store.DeleteMessages(ctx, p.user.ID, []int64{history[0].LocalID}, true); err != nil {
		t.Fatalf("delete for both: %v", err)
	}
	p.assertRefusedBoth(t, "recipient after deletion", p.recipient.ID, private)
	p.assertRefusedBoth(t, "sender after deletion", p.user.ID, private)
	if rows := p.derivativeRows(t, private.ID); rows != 1 {
		t.Fatalf("preview rows before erasure = %d, want 1", rows)
	}
	if _, err := p.store.SweepMediaErasure(ctx, time.Now().Add(time.Hour), store.ErasureScanBatch); err != nil {
		t.Fatalf("erase media: %v", err)
	}
	if rows := p.derivativeRows(t, private.ID); rows != 0 {
		t.Fatalf("preview rows after erasure = %d, want 0", rows)
	}
}

func TestDocumentPreviewIsRefusedAfterStickerSetTakedown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := newPreviewHarness(t)
	thumb := jpegPhotoPayload(t, 320, 320)
	media := &tg.InputMediaUploadedDocument{File: p.upload(t, validStickerTGS(t), "s.tgs"), MimeType: "application/x-tgsticker"}
	media.SetThumb(p.upload(t, thumb, "t.jpg"))
	result, err := api.UploadMediaForTestWithPhotoThumbs(p.store, p.user.ID, p.local, p.recorder.supervisor,
		&tg.MessagesUploadMediaRequest{Peer: api.InputPeerUser(p.user.ID, p.user.ID), Media: media})
	if err != nil {
		t.Fatalf("upload sticker document: %v", err)
	}
	stored, ok := result.(*tg.MessageMediaDocument)
	if !ok {
		t.Fatalf("uploaded media = %T", result)
	}
	document, ok := stored.Document.(*tg.Document)
	if !ok {
		t.Fatalf("uploaded document = %T", stored.Document)
	}
	created := createStickerSet(t, fullChannelDispatcher(p.store), p.user.ID,
		createStickerRequest("preview_takedown", store.File{ID: document.ID, AccessHash: document.AccessHash}, false, false))
	p.assertPreviewDownload(t, p.recipient.ID, document, 320, 320, thumb)

	ref, err := store.StickerSetAdminRefByID(created.Set.ID)
	if err != nil {
		t.Fatalf("takedown reference: %v", err)
	}
	if _, err := p.store.TakedownUserStickerSet(ctx, ref, "test takedown", make([]byte, 32)); err != nil {
		t.Fatalf("take down set: %v", err)
	}
	p.assertRefusedBoth(t, "uploader after takedown", p.user.ID, document)
	p.assertRefusedBoth(t, "other after takedown", p.recipient.ID, document)
}
