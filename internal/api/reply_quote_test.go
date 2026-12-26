package api_test

import (
	"context"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/store"
)

const (
	quoteOriginal = "The quick brown fox"
	quotedPart    = "brown fox"
	quotedOffset  = 10
)

var quoteKinds = []string{"private", "group", "channel"}

// quoteRoom is one conversation between an author and a replier, seen through
// the RPCs a client uses.
type quoteRoom struct {
	t      *testing.T
	s      *store.Store
	dsn    string
	blobs  blob.Store
	kind   string
	author store.User
	// replier answers the author's messages.
	replier store.User
	chat    store.Chat
	channel store.Channel
	nextID  int64
}

func newQuoteRoom(t *testing.T, kind string) *quoteRoom {
	t.Helper()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	author, err := s.CreateUser(ctx, "+15553990001")
	if err != nil {
		t.Fatalf("create author: %v", err)
	}
	replier, err := s.CreateUser(ctx, "+15553990002")
	if err != nil {
		t.Fatalf("create replier: %v", err)
	}
	room := &quoteRoom{t: t, s: s, dsn: dsn, blobs: newBlobs(t), kind: kind, author: author, replier: replier, nextID: 7000}
	switch kind {
	case "group":
		if room.chat, err = s.CreateChat(ctx, author.ID, "Quotes", []int64{replier.ID}); err != nil {
			t.Fatalf("create chat: %v", err)
		}
	case "channel":
		if room.channel, err = s.CreateChannel(ctx, author.ID, "Quotes", "", true); err != nil {
			t.Fatalf("create megagroup: %v", err)
		}
		joinChannelByInvite(t, s, room.channel, replier.ID)
	}
	return room
}

func (q *quoteRoom) id() int64 {
	q.nextID++
	return q.nextID
}

func (q *quoteRoom) peer(viewer store.User) tg.InputPeerClass {
	switch q.kind {
	case "group":
		return &tg.InputPeerChat{ChatID: q.chat.ID}
	case "channel":
		return channelPeer(viewer.ID, q.channel.ID)
	}
	other := q.author
	if viewer.ID == q.author.ID {
		other = q.replier
	}
	return api.InputPeerUser(viewer.ID, other.ID)
}

// sentMessages returns the new messages a send result carries, in order.
func sentMessages(t *testing.T, enc bin.Encoder) []*tg.Message {
	t.Helper()
	updates, ok := enc.(*tg.Updates)
	if !ok {
		t.Fatalf("send result = %T, want *tg.Updates", enc)
	}
	return updateMessages(updates.Updates)
}

func updateMessages(updates []tg.UpdateClass) []*tg.Message {
	var out []*tg.Message
	for _, update := range updates {
		var message tg.MessageClass
		switch u := update.(type) {
		case *tg.UpdateNewMessage:
			message = u.Message
		case *tg.UpdateNewChannelMessage:
			message = u.Message
		case *tg.UpdateEditMessage:
			message = u.Message
		case *tg.UpdateEditChannelMessage:
			message = u.Message
		}
		if m, ok := message.(*tg.Message); ok {
			out = append(out, m)
		}
	}
	return out
}

func listedMessages(t *testing.T, enc bin.Encoder) []*tg.Message {
	t.Helper()
	var messages []tg.MessageClass
	switch response := enc.(type) {
	case *tg.MessagesMessages:
		messages = response.Messages
	case *tg.MessagesMessagesSlice:
		messages = response.Messages
	case *tg.MessagesChannelMessages:
		messages = response.Messages
	default:
		t.Fatalf("message list = %T", enc)
	}
	var out []*tg.Message
	for _, message := range messages {
		if m, ok := message.(*tg.Message); ok {
			out = append(out, m)
		}
	}
	return out
}

func (q *quoteRoom) history(viewer store.User) []*tg.Message {
	q.t.Helper()
	enc, err := api.GetHistoryForTest(q.s, viewer.ID, &tg.MessagesGetHistoryRequest{Peer: q.peer(viewer), Limit: 100})
	if err != nil {
		q.t.Fatalf("history: %v", err)
	}
	return listedMessages(q.t, enc)
}

// find returns the viewer's copy of the message with this text.
func (q *quoteRoom) find(viewer store.User, text string) *tg.Message {
	q.t.Helper()
	for _, m := range q.history(viewer) {
		if m.Message == text {
			return m
		}
	}
	q.t.Fatalf("user %d has no message %q", viewer.ID, text)
	return nil
}

func (q *quoteRoom) send(sender store.User, text string, replyTo *tg.InputReplyToMessage, entities ...tg.MessageEntityClass) (bin.Encoder, error) {
	req := &tg.MessagesSendMessageRequest{Peer: q.peer(sender), Message: text, RandomID: q.id(), Entities: entities}
	if replyTo != nil {
		req.SetReplyTo(replyTo)
	}
	return api.SendMessageForTest(q.s, sender.ID, req)
}

func (q *quoteRoom) mustSend(sender store.User, text string, replyTo *tg.InputReplyToMessage, entities ...tg.MessageEntityClass) *tg.Message {
	q.t.Helper()
	enc, err := q.send(sender, text, replyTo, entities...)
	if err != nil {
		q.t.Fatalf("send %q: %v", text, err)
	}
	messages := sentMessages(q.t, enc)
	if len(messages) != 1 {
		q.t.Fatalf("send %q returned %d messages", text, len(messages))
	}
	return messages[0]
}

func (q *quoteRoom) sendPhoto(sender store.User, caption string, replyTo *tg.InputReplyToMessage) (bin.Encoder, error) {
	q.t.Helper()
	return api.SendMediaForTest(q.s, sender.ID, q.blobs, api.TestMaxUserStorageBytes, q.photoRequest(sender, caption, replyTo))
}

// photoRequest uploads a photo and builds the send that carries it.
func (q *quoteRoom) photoRequest(sender store.User, caption string, replyTo *tg.InputReplyToMessage) *tg.MessagesSendMediaRequest {
	q.t.Helper()
	fileID := q.id()
	body := jpegPhotoPayload(q.t, 64, 48)
	saveParts(q.t, q.s, sender.ID, fileID, body)
	req := &tg.MessagesSendMediaRequest{
		Peer: q.peer(sender), Media: uploadedPhoto(fileID, 1, "quote.jpg", jpegPhotoMD5(body)),
		Message: caption, RandomID: q.id(),
	}
	if replyTo != nil {
		req.SetReplyTo(replyTo)
	}
	return req
}

// albumRequest uploads two photos and builds the album that carries them, with
// the first item holding the caption.
func (q *quoteRoom) albumRequest(sender store.User, caption string, replyTo *tg.InputReplyToMessage) *tg.MessagesSendMultiMediaRequest {
	q.t.Helper()
	req := &tg.MessagesSendMultiMediaRequest{Peer: q.peer(sender)}
	for _, text := range []string{caption, caption + " second"} {
		fileID := q.id()
		body := jpegPhotoPayload(q.t, 64, 48)
		saveParts(q.t, q.s, sender.ID, fileID, body)
		uploaded, err := api.UploadMediaForTest(q.s, sender.ID, q.blobs, &tg.MessagesUploadMediaRequest{
			Peer: q.peer(sender), Media: uploadedPhoto(fileID, 1, "album.jpg", jpegPhotoMD5(body)),
		})
		if err != nil {
			q.t.Fatalf("upload album photo: %v", err)
		}
		media, ok := uploaded.(*tg.MessageMediaPhoto)
		if !ok {
			q.t.Fatalf("uploaded media = %T", uploaded)
		}
		photo, ok := media.Photo.(*tg.Photo)
		if !ok {
			q.t.Fatalf("uploaded photo = %T", media.Photo)
		}
		req.MultiMedia = append(req.MultiMedia, tg.InputSingleMedia{
			RandomID: q.id(), Message: text,
			Media: &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: photo.ID, AccessHash: photo.AccessHash, FileReference: photo.FileReference}},
		})
	}
	if replyTo != nil {
		req.SetReplyTo(replyTo)
	}
	return req
}

func (q *quoteRoom) sendAlbum(sender store.User, caption string, replyTo *tg.InputReplyToMessage) (bin.Encoder, error) {
	q.t.Helper()
	return api.SendMultiMediaForTestWithDemoGeneralChat(q.s, sender.ID, q.albumRequest(sender, caption, replyTo))
}

// sendPoll sends a poll whose description is the given text.
func (q *quoteRoom) sendPoll(sender store.User, description string, replyTo *tg.InputReplyToMessage, entities ...tg.MessageEntityClass) (bin.Encoder, error) {
	return api.SendMediaForTest(q.s, sender.ID, q.blobs, api.TestMaxUserStorageBytes, q.pollRequest(sender, description, replyTo, entities...))
}

func (q *quoteRoom) pollRequest(sender store.User, description string, replyTo *tg.InputReplyToMessage, entities ...tg.MessageEntityClass) *tg.MessagesSendMediaRequest {
	req := &tg.MessagesSendMediaRequest{
		Peer: q.peer(sender), Media: fixedPollMedia("Which option?", "one", "two"),
		Message: description, RandomID: q.id(), Entities: entities,
	}
	if replyTo != nil {
		req.SetReplyTo(replyTo)
	}
	return req
}

// pts is the point a later difference call reads from.
func (q *quoteRoom) pts(viewer store.User) int {
	q.t.Helper()
	if q.kind == "channel" {
		state, err := q.s.ChannelState(context.Background(), q.channel.ID)
		if err != nil {
			q.t.Fatalf("channel state: %v", err)
		}
		return state
	}
	state, err := q.s.State(context.Background(), viewer.ID)
	if err != nil {
		q.t.Fatalf("state: %v", err)
	}
	return state.Pts
}

// difference is what a live push makes the viewer's client fetch.
func (q *quoteRoom) difference(viewer store.User, pts int) []*tg.Message {
	q.t.Helper()
	if q.kind != "channel" {
		updates, _, _, err := api.BuildUpdatesForTest(q.s, viewer.ID, pts)
		if err != nil {
			q.t.Fatalf("difference: %v", err)
		}
		return updateMessages(updates)
	}
	enc, err := api.GetChannelDifferenceForTest(q.s, viewer.ID, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: &tg.InputChannel{ChannelID: q.channel.ID, AccessHash: channelAccessHash(q.t, q.peer(viewer))},
		Filter:  &tg.ChannelMessagesFilterEmpty{}, Pts: pts, Limit: 100,
	})
	if err != nil {
		q.t.Fatalf("channel difference: %v", err)
	}
	diff, ok := enc.(*tg.UpdatesChannelDifference)
	if !ok {
		q.t.Fatalf("channel difference = %T", enc)
	}
	out := updateMessages(diff.OtherUpdates)
	for _, message := range diff.NewMessages {
		if m, ok := message.(*tg.Message); ok {
			out = append(out, m)
		}
	}
	return out
}

func channelAccessHash(t *testing.T, peer tg.InputPeerClass) int64 {
	t.Helper()
	channel, ok := peer.(*tg.InputPeerChannel)
	if !ok {
		t.Fatalf("peer = %T, want *tg.InputPeerChannel", peer)
	}
	return channel.AccessHash
}

func (q *quoteRoom) search(viewer store.User, query string) []*tg.Message {
	q.t.Helper()
	enc, err := api.SearchForTest(q.s, viewer.ID, &tg.MessagesSearchRequest{
		Peer: q.peer(viewer), Q: query, Filter: &tg.InputMessagesFilterEmpty{}, Limit: 100,
	})
	if err != nil {
		q.t.Fatalf("search %q: %v", query, err)
	}
	return listedMessages(q.t, enc)
}

func (q *quoteRoom) getMessage(viewer store.User, id int) []*tg.Message {
	q.t.Helper()
	ids := []tg.InputMessageClass{&tg.InputMessageID{ID: id}}
	var enc bin.Encoder
	var err error
	if q.kind == "channel" {
		enc, err = api.GetChannelMessagesForTest(q.s, viewer.ID, &tg.ChannelsGetMessagesRequest{
			Channel: &tg.InputChannel{ChannelID: q.channel.ID, AccessHash: channelAccessHash(q.t, q.peer(viewer))}, ID: ids,
		})
	} else {
		enc, err = api.GetMessagesForTest(q.s, viewer.ID, &tg.MessagesGetMessagesRequest{ID: ids})
	}
	if err != nil {
		q.t.Fatalf("get message %d: %v", id, err)
	}
	return listedMessages(q.t, enc)
}

func quoteOf(replyID int, text string) *tg.InputReplyToMessage {
	reply := &tg.InputReplyToMessage{ReplyToMsgID: replyID}
	reply.SetQuoteText(text)
	return reply
}

func replyHeader(t *testing.T, message *tg.Message, where string) *tg.MessageReplyHeader {
	t.Helper()
	reply, ok := message.GetReplyTo()
	if !ok {
		t.Fatalf("%s: %q has no reply header", where, message.Message)
	}
	header, ok := reply.(*tg.MessageReplyHeader)
	if !ok {
		t.Fatalf("%s: reply header = %T", where, reply)
	}
	return header
}

func assertQuote(t *testing.T, message *tg.Message, replyID int, text string, offset int, where string) {
	t.Helper()
	header := replyHeader(t, message, where)
	if id, ok := header.GetReplyToMsgID(); !ok || id != replyID {
		t.Fatalf("%s: reply_to_msg_id = %d (set=%t), want %d", where, id, ok, replyID)
	}
	got, ok := header.GetQuoteText()
	gotOffset, hasOffset := header.GetQuoteOffset()
	if !header.Quote || !ok || got != text || !hasOffset || gotOffset != offset {
		t.Fatalf("%s: quote = %t %q at %d (set=%t), want %q at %d", where, header.Quote, got, gotOffset, hasOffset, text, offset)
	}
}

func assertNoQuote(t *testing.T, message *tg.Message, where string) {
	t.Helper()
	reply, ok := message.GetReplyTo()
	if !ok {
		return
	}
	header, ok := reply.(*tg.MessageReplyHeader)
	if !ok {
		t.Fatalf("%s: reply header = %T", where, reply)
	}
	_, hasText := header.GetQuoteText()
	_, hasOffset := header.GetQuoteOffset()
	_, hasEntities := header.GetQuoteEntities()
	if header.Quote || hasText || hasOffset || hasEntities {
		t.Fatalf("%s: unexpected quote in %+v", where, header)
	}
}

func byText(t *testing.T, messages []*tg.Message, text, where string) *tg.Message {
	t.Helper()
	for _, m := range messages {
		if m.Message == text {
			return m
		}
	}
	t.Fatalf("%s: no message %q among %d", where, text, len(messages))
	return nil
}

func TestReplyQuoteShownToBothSidesLiveAndAfterReload(t *testing.T) {
	t.Parallel()
	q := newQuoteRoom(t, "private")
	q.mustSend(q.author, quoteOriginal, nil)
	original := q.find(q.replier, quoteOriginal)
	authorOriginal := q.find(q.author, quoteOriginal)
	before := q.pts(q.author)

	sent := q.mustSend(q.replier, "so fast", quoteOf(original.ID, quotedPart))

	assertQuote(t, sent, original.ID, quotedPart, quotedOffset, "sender's send result")
	assertQuote(t, byText(t, q.difference(q.author, before), "so fast", "live"), authorOriginal.ID, quotedPart, quotedOffset, "recipient's live update")
	assertQuote(t, q.find(q.replier, "so fast"), original.ID, quotedPart, quotedOffset, "sender after reload")
	assertQuote(t, q.find(q.author, "so fast"), authorOriginal.ID, quotedPart, quotedOffset, "recipient after reload")
}

func TestReplyQuoteOnEveryKindAndReadPath(t *testing.T) {
	t.Parallel()
	for _, kind := range quoteKinds {
		for _, form := range []string{"text", "photo", "album", "poll"} {
			t.Run(kind+" "+form, func(t *testing.T) {
				t.Parallel()
				q := newQuoteRoom(t, kind)
				// The original is a caption, so the quote is matched against captions too.
				enc, err := q.sendPhoto(q.author, quoteOriginal, nil)
				if err != nil {
					t.Fatalf("send original: %v", err)
				}
				if len(sentMessages(t, enc)) != 1 {
					t.Fatalf("original send = %+v", enc)
				}
				original := q.find(q.replier, quoteOriginal)
				authorOriginal := q.find(q.author, quoteOriginal)
				before := q.pts(q.author)

				captions := []string{"answering"}
				switch form {
				case "text":
					enc, err = q.send(q.replier, "answering", quoteOf(original.ID, quotedPart))
				case "photo":
					enc, err = q.sendPhoto(q.replier, "answering", quoteOf(original.ID, quotedPart))
				case "album":
					captions = []string{"answering", "answering second"}
					enc, err = q.sendAlbum(q.replier, "answering", quoteOf(original.ID, quotedPart))
				case "poll":
					enc, err = q.sendPoll(q.replier, "answering", quoteOf(original.ID, quotedPart))
				}
				if err != nil {
					t.Fatalf("send reply: %v", err)
				}
				sent := sentMessages(t, enc)
				if len(sent) != len(captions) {
					t.Fatalf("send returned %d messages, want %d", len(sent), len(captions))
				}
				live := q.difference(q.author, before)
				for i, caption := range captions {
					assertQuote(t, sent[i], original.ID, quotedPart, quotedOffset, "send result")
					assertQuote(t, byText(t, live, caption, "difference"), authorOriginal.ID, quotedPart, quotedOffset, "difference")
					for _, viewer := range []struct {
						user store.User
						want int
						name string
					}{{q.replier, original.ID, "replier"}, {q.author, authorOriginal.ID, "author"}} {
						stored := q.find(viewer.user, caption)
						assertQuote(t, stored, viewer.want, quotedPart, quotedOffset, viewer.name+" history")
						assertQuote(t, byText(t, q.getMessage(viewer.user, stored.ID), caption, "getMessages"), viewer.want, quotedPart, quotedOffset, viewer.name+" getMessages")
					}
				}
				assertQuote(t, byText(t, q.search(q.author, "answering"), "answering", "search"), authorOriginal.ID, quotedPart, quotedOffset, "search")
				for _, hit := range q.search(q.author, "brown") {
					if hit.Message != quoteOriginal {
						t.Fatalf("search for quoted words found the reply %q", hit.Message)
					}
				}
				if kind != "channel" {
					global, err := api.SearchGlobalForTest(q.s, q.author.ID, &tg.MessagesSearchGlobalRequest{
						Q: "answering", Filter: &tg.InputMessagesFilterEmpty{}, OffsetPeer: &tg.InputPeerEmpty{}, Limit: 100,
					})
					if err != nil {
						t.Fatalf("global search: %v", err)
					}
					assertQuote(t, byText(t, listedMessages(t, global), "answering", "global search"), authorOriginal.ID, quotedPart, quotedOffset, "global search")
				}
			})
		}
	}
}

func TestReplyQuoteRefused(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", 1025)
	for _, kind := range quoteKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			q := newQuoteRoom(t, kind)
			q.mustSend(q.author, quoteOriginal, nil)
			q.mustSend(q.author, long, nil)
			original := q.find(q.replier, quoteOriginal).ID
			longOriginal := q.find(q.replier, long).ID
			before := len(q.history(q.author))

			for name, reply := range map[string]*tg.InputReplyToMessage{
				"not in the original": quoteOf(original, "brown dog"),
				"different case":      quoteOf(original, "Brown fox"),
				"extra space":         quoteOf(original, "brown fox "),
				"over the limit":      quoteOf(longOriginal, long),
			} {
				_, err := q.send(q.replier, name, reply)
				rpcError(t, err, "QUOTE_TEXT_INVALID")
				_, err = q.sendPhoto(q.replier, name, reply)
				rpcError(t, err, "QUOTE_TEXT_INVALID")
				_, err = q.sendAlbum(q.replier, name, reply)
				rpcError(t, err, "QUOTE_TEXT_INVALID")
				_, err = q.sendPoll(q.replier, name, reply)
				rpcError(t, err, "QUOTE_TEXT_INVALID")
			}
			if after := len(q.history(q.author)); after != before {
				t.Fatalf("refused sends wrote %d messages", after-before)
			}

			limit := strings.Repeat("é", 1024)
			sent := q.mustSend(q.replier, "at the limit", quoteOf(longOriginal, limit))
			assertQuote(t, sent, longOriginal, limit, 0, "1024 characters")

			// An empty quote is a reply without a quote.
			empty := q.mustSend(q.replier, "empty quote", quoteOf(original, ""))
			assertNoQuote(t, empty, "empty quote")
			if id, ok := replyHeader(t, empty, "empty quote").GetReplyToMsgID(); !ok || id != original {
				t.Fatalf("empty quote reply_to_msg_id = %d", id)
			}
		})
	}
}

func TestReplyWithoutQuoteIsUnchanged(t *testing.T) {
	t.Parallel()
	for _, kind := range quoteKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			q := newQuoteRoom(t, kind)
			q.mustSend(q.author, quoteOriginal, nil)
			original := q.find(q.replier, quoteOriginal).ID
			sent := q.mustSend(q.replier, "plain", &tg.InputReplyToMessage{ReplyToMsgID: original})
			want := new(tg.MessageReplyHeader)
			want.SetReplyToMsgID(original)
			want.SetReplyToPeerID(replyHeader(t, sent, kind).ReplyToPeerID)
			for where, message := range map[string]*tg.Message{"send": sent, "history": q.find(q.replier, "plain")} {
				var got, expected bin.Buffer
				if err := replyHeader(t, message, where).Encode(&got); err != nil {
					t.Fatal(err)
				}
				if err := want.Encode(&expected); err != nil {
					t.Fatal(err)
				}
				if string(got.Buf) != string(expected.Buf) {
					t.Fatalf("%s header = %+v, want %+v", where, replyHeader(t, message, where), want)
				}
			}
		})
	}
}

func TestReplyQuoteKeepsOnlyTheOriginalFormatting(t *testing.T) {
	t.Parallel()
	for _, kind := range quoteKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			q := newQuoteRoom(t, kind)
			// "The quick brown fox": bold over "quick brown", a link over "brown
			// fox", a spoiler over "fox", italic over "The".
			q.mustSend(q.author, quoteOriginal, nil,
				&tg.MessageEntityBold{Offset: 4, Length: 11},
				&tg.MessageEntityTextURL{Offset: 10, Length: 9, URL: "https://example.com/original"},
				&tg.MessageEntitySpoiler{Offset: 16, Length: 3},
				&tg.MessageEntityItalic{Offset: 0, Length: 3},
			)
			original := q.find(q.replier, quoteOriginal).ID

			reply := quoteOf(original, quotedPart)
			reply.SetQuoteEntities([]tg.MessageEntityClass{
				&tg.MessageEntityTextURL{Offset: 0, Length: 9, URL: "https://example.com/forged"},
				&tg.MessageEntityUnderline{Offset: 0, Length: 9},
				&tg.MessageEntityBold{Offset: 500, Length: 9},
			})
			sent := q.mustSend(q.replier, "formatted", reply)

			want := []tg.MessageEntityClass{
				&tg.MessageEntityBold{Offset: 0, Length: 5},
				&tg.MessageEntitySpoiler{Offset: 6, Length: 3},
			}
			for where, message := range map[string]*tg.Message{
				"send result": sent, "author history": q.find(q.author, "formatted"), "replier history": q.find(q.replier, "formatted"),
			} {
				entities, _ := replyHeader(t, message, where).GetQuoteEntities()
				assertEntities(t, entities, want, where)
			}
		})
	}
}

func assertEntities(t *testing.T, got, want []tg.MessageEntityClass, where string) {
	t.Helper()
	encode := func(entities []tg.MessageEntityClass) string {
		var b bin.Buffer
		for _, entity := range entities {
			if err := entity.Encode(&b); err != nil {
				t.Fatal(err)
			}
		}
		return string(b.Buf)
	}
	if encode(got) != encode(want) {
		t.Fatalf("%s: quote entities = %v, want %v", where, got, want)
	}
}

func TestReplyQuoteOffsetOnlyPicksAnOccurrence(t *testing.T) {
	t.Parallel()
	q := newQuoteRoom(t, "private")
	// Offsets count UTF-16 units: the emoji takes two, so "ab" starts at 3, 6 and 9.
	const text = "😀 ab ab ab"
	q.mustSend(q.author, text, nil)
	original := q.find(q.replier, text).ID

	for _, test := range []struct {
		name string
		set  bool
		sent int
		want int
	}{
		{name: "absent", want: 3},
		{name: "exact", set: true, sent: 6, want: 6},
		{name: "nearest", set: true, sent: 8, want: 9},
		{name: "negative", set: true, sent: -2147483648, want: 3},
		{name: "huge", set: true, sent: 2147483647, want: 9},
	} {
		reply := quoteOf(original, "ab")
		if test.set {
			reply.SetQuoteOffset(test.sent)
		}
		sent := q.mustSend(q.replier, test.name, reply)
		assertQuote(t, sent, original, "ab", test.want, test.name)
		assertQuote(t, q.find(q.replier, test.name), original, "ab", test.want, test.name+" history")
	}
}

func TestReplyQuoteUnreadableTargetIsNoOracle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	guesses := []string{quotedPart, "wrong guess"}
	assertNoOracle := func(t *testing.T, q *quoteRoom, target int, what string) {
		t.Helper()
		for _, guess := range guesses {
			_, err := q.send(q.replier, "probe", quoteOf(target, guess))
			rpcError(t, err, "MESSAGE_ID_INVALID")
			_, err = q.sendPhoto(q.replier, "probe", quoteOf(target, guess))
			rpcError(t, err, "MESSAGE_ID_INVALID")
			_, err = q.sendAlbum(q.replier, "probe", quoteOf(target, guess))
			rpcError(t, err, "MESSAGE_ID_INVALID")
			_, err = q.sendPoll(q.replier, "probe", quoteOf(target, guess))
			rpcError(t, err, "MESSAGE_ID_INVALID")
		}
		if t.Failed() {
			t.Fatalf("%s target is distinguishable", what)
		}
	}
	exec := func(t *testing.T, q *quoteRoom, sql string, args ...any) {
		t.Helper()
		conn, err := pgx.Connect(ctx, q.dsn)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		defer func() {
			if err := conn.Close(ctx); err != nil {
				t.Errorf("close: %v", err)
			}
		}()
		tag, err := conn.Exec(ctx, sql, args...)
		if err != nil || tag.RowsAffected() == 0 {
			t.Fatalf("%s: rows=%d err=%v", sql, tag.RowsAffected(), err)
		}
	}
	for _, kind := range quoteKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			q := newQuoteRoom(t, kind)
			q.mustSend(q.author, quoteOriginal, nil)
			target := q.find(q.replier, quoteOriginal).ID
			assertNoOracle(t, q, target+1000, "missing")

			table, owner, ownerID := "messages", "owner_id", q.replier.ID
			if kind == "channel" {
				table, owner, ownerID = "channel_messages", "channel_id", q.channel.ID
			}
			where := " WHERE " + owner + " = $1 AND local_id = $2"
			exec(t, q, "UPDATE "+table+" SET expires_at = now() - interval '1 minute'"+where, ownerID, target)
			assertNoOracle(t, q, target, "expired")
			exec(t, q, "UPDATE "+table+" SET expires_at = NULL, deleted = true"+where, ownerID, target)
			assertNoOracle(t, q, target, "deleted")
			if kind == "channel" {
				exec(t, q, "UPDATE "+table+" SET deleted = false"+where, ownerID, target)
				exec(t, q, "UPDATE channel_participants SET available_min_id = $3 WHERE channel_id = $1 AND user_id = $2",
					q.channel.ID, q.replier.ID, target)
				assertNoOracle(t, q, target, "hidden history")
				return
			}
			// A message of another conversation the sender can read.
			other, err := q.s.CreateUser(ctx, "+15553990003")
			if err != nil {
				t.Fatalf("create other: %v", err)
			}
			foreign, _, _, _, err := q.s.SendMessage(ctx, q.replier.ID, other.ID, quoteOriginal, q.id(), 0, 0)
			if err != nil {
				t.Fatalf("send foreign message: %v", err)
			}
			assertNoOracle(t, q, int(foreign.LocalID), "foreign")
		})
	}
}

func TestReplyQuoteLivesWithTheReply(t *testing.T) {
	t.Parallel()
	for _, kind := range quoteKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			q := newQuoteRoom(t, kind)
			q.mustSend(q.author, quoteOriginal, nil)
			original := q.find(q.replier, quoteOriginal).ID
			authorOriginal := q.find(q.author, quoteOriginal).ID
			replyID := q.id()
			req := &tg.MessagesSendMessageRequest{Peer: q.peer(q.replier), Message: "reply", RandomID: replyID}
			req.SetReplyTo(quoteOf(original, quotedPart))
			enc, err := api.SendMessageForTest(q.s, q.replier.ID, req)
			if err != nil {
				t.Fatalf("send reply: %v", err)
			}
			reply := sentMessages(t, enc)[0]

			// Text messages of a channel cannot be edited on this server.
			editable := kind != "channel"
			current := "reply"
			// Editing the original leaves the quote as sent.
			if editable {
				if _, err = api.EditMessageForTest(q.s, q.author.ID, &tg.MessagesEditMessageRequest{
					Peer: q.peer(q.author), ID: authorOriginal, Message: "rewritten",
				}); err != nil {
					t.Fatalf("edit original: %v", err)
				}
				assertQuote(t, q.find(q.replier, current), original, quotedPart, quotedOffset, "after original edit")
			}
			// A repeated send answers with the stored message, although its quote
			// no longer occurs in the original.
			retried, err := api.SendMessageForTest(q.s, q.replier.ID, req)
			if err != nil {
				t.Fatalf("retry: %v", err)
			}
			assertQuote(t, sentMessages(t, retried)[0], original, quotedPart, quotedOffset, "retry")

			if editable {
				current = "reply edited"
				editEnc, err := api.EditMessageForTest(q.s, q.replier.ID, &tg.MessagesEditMessageRequest{
					Peer: q.peer(q.replier), ID: reply.ID, Message: current,
				})
				if err != nil {
					t.Fatalf("edit reply: %v", err)
				}
				updates, ok := editEnc.(*tg.Updates)
				if !ok {
					t.Fatalf("edit result = %T", editEnc)
				}
				assertQuote(t, byText(t, updateMessages(updates.Updates), current, "edit"), original, quotedPart, quotedOffset, "edit result")
				assertQuote(t, q.find(q.replier, current), original, quotedPart, quotedOffset, "after reply edit")
			}

			authorID := q.find(q.author, current).ID
			q.deleteMessage(q.author, authorOriginal)
			assertQuote(t, q.find(q.author, current), authorOriginal, quotedPart, quotedOffset, "after original delete")

			q.deleteMessage(q.replier, reply.ID)
			for _, viewer := range []store.User{q.author, q.replier} {
				for _, m := range q.history(viewer) {
					if m.Message == current {
						t.Fatal("deleted reply is still in history")
					}
				}
			}
			if got := q.getMessage(q.author, authorID); len(got) != 0 {
				t.Fatalf("deleted reply still served: %+v", got)
			}
			for _, m := range q.difference(q.author, 1) {
				if m.Message == current {
					t.Fatal("deleted reply is still in the difference")
				}
			}
		})
	}
}

func TestReplyQuoteNotServedByResendAfterDelete(t *testing.T) {
	t.Parallel()
	for _, kind := range quoteKinds {
		for _, form := range []string{"text", "photo", "album", "poll"} {
			t.Run(kind+" "+form, func(t *testing.T) {
				t.Parallel()
				q := newQuoteRoom(t, kind)
				q.mustSend(q.author, quoteOriginal, nil)
				replyTo := quoteOf(q.find(q.replier, quoteOriginal).ID, quotedPart)

				// resend repeats one request, random_id included.
				var resend func() (bin.Encoder, error)
				switch form {
				case "text":
					req := &tg.MessagesSendMessageRequest{Peer: q.peer(q.replier), Message: "answering", RandomID: q.id()}
					req.SetReplyTo(replyTo)
					resend = func() (bin.Encoder, error) { return api.SendMessageForTest(q.s, q.replier.ID, req) }
				case "album":
					req := q.albumRequest(q.replier, "answering", replyTo)
					resend = func() (bin.Encoder, error) {
						return api.SendMultiMediaForTestWithDemoGeneralChat(q.s, q.replier.ID, req)
					}
				default:
					var req *tg.MessagesSendMediaRequest
					if form == "photo" {
						req = q.photoRequest(q.replier, "answering", replyTo)
					} else {
						req = q.pollRequest(q.replier, "answering", replyTo)
					}
					resend = func() (bin.Encoder, error) {
						return api.SendMediaForTest(q.s, q.replier.ID, q.blobs, api.TestMaxUserStorageBytes, req)
					}
				}
				enc, err := resend()
				if err != nil {
					t.Fatalf("send reply: %v", err)
				}
				for _, sent := range sentMessages(t, enc) {
					q.deleteMessage(q.replier, sent.ID)
				}

				// Only a text message of a private chat or group is still answered
				// with once deleted; the other resends are refused.
				enc, err = resend()
				if form != "text" || kind == "channel" {
					if err == nil {
						t.Fatalf("resend after delete answered: %+v", enc)
					}
					return
				}
				if err != nil {
					t.Fatalf("resend after delete: %v", err)
				}
				stored := sentMessages(t, enc)
				if len(stored) != 1 {
					t.Fatalf("resend returned %d messages, want 1", len(stored))
				}
				assertNoQuote(t, stored[0], "resend after delete")
			})
		}
	}
}

func (q *quoteRoom) deleteMessage(by store.User, id int) {
	q.t.Helper()
	ctx := context.Background()
	var err error
	if q.kind == "channel" {
		_, _, err = q.s.DeleteChannelMessages(ctx, q.channel.ID, by.ID, []int64{int64(id)})
	} else {
		_, err = q.s.DeleteMessages(ctx, by.ID, []int64{int64(id)}, true)
	}
	if err != nil {
		q.t.Fatalf("delete message %d: %v", id, err)
	}
}

func TestReplyQuoteStaysWithMembersWhoHadTheOriginal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	q := newQuoteRoom(t, "group")
	q.mustSend(q.author, quoteOriginal, nil)
	original := q.find(q.replier, quoteOriginal).ID
	late, err := q.s.CreateUser(ctx, "+15553990004")
	if err != nil {
		t.Fatalf("create late member: %v", err)
	}
	if _, _, _, err = q.s.AddChatUser(ctx, q.chat.ID, late.ID, q.author.ID); err != nil {
		t.Fatalf("add late member: %v", err)
	}
	before := q.pts(late)
	q.mustSend(q.replier, "reply", quoteOf(original, quotedPart))

	for where, message := range map[string]*tg.Message{
		"history": q.find(late, "reply"), "difference": byText(t, q.difference(late, before), "reply", "difference"),
	} {
		if _, ok := message.GetReplyTo(); ok {
			t.Fatalf("%s: member without the original got %+v", where, message.ReplyTo)
		}
	}

	forwarded, err := api.ForwardMessagesForTest(q.s, q.replier.ID, &tg.MessagesForwardMessagesRequest{
		FromPeer: q.peer(q.replier), ID: []int{q.find(q.replier, "reply").ID}, RandomID: []int64{q.id()},
		ToPeer: api.InputPeerUser(q.replier.ID, late.ID),
	})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	sent := sentMessages(t, forwarded)
	if len(sent) != 1 || sent[0].Message != "reply" {
		t.Fatalf("forward result = %+v", sent)
	}
	assertNoQuote(t, sent[0], "forward")
	if _, ok := sent[0].GetReplyTo(); ok {
		t.Fatalf("forward carries a reply header: %+v", sent[0].ReplyTo)
	}
}

func TestReplyQuoteAlbumRetryReturnsStoredQuote(t *testing.T) {
	t.Parallel()
	for _, kind := range quoteKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			q := newQuoteRoom(t, kind)
			q.mustSend(q.author, quoteOriginal, nil)
			original := q.find(q.replier, quoteOriginal).ID
			req := q.albumRequest(q.replier, "album", quoteOf(original, quotedPart))
			for attempt := range 2 {
				enc, err := api.SendMultiMediaForTestWithDemoGeneralChat(q.s, q.replier.ID, req)
				if err != nil {
					t.Fatalf("attempt %d: %v", attempt, err)
				}
				sent := sentMessages(t, enc)
				if len(sent) != 2 {
					t.Fatalf("attempt %d returned %d messages", attempt, len(sent))
				}
				for _, m := range sent {
					assertQuote(t, m, original, quotedPart, quotedOffset, "album attempt")
				}
			}
		})
	}
}

func TestReplyQuoteDropsRemovedCustomEmoji(t *testing.T) {
	t.Parallel()
	fixture := newCustomEmojiActionFixture(t)
	q := &quoteRoom{t: t, s: fixture.s, dsn: fixture.dsn, kind: "private", author: fixture.pair.a, replier: fixture.pair.b, nextID: 7000}
	documentID := fixture.doc.ID
	const text = "a 😀 b"
	q.mustSend(q.author, text, nil,
		&tg.MessageEntityCustomEmoji{Offset: 2, Length: 2, DocumentID: documentID},
		&tg.MessageEntityBold{Offset: 0, Length: 6},
	)
	original := q.find(q.replier, text).ID

	kept := q.mustSend(q.replier, "with emoji", quoteOf(original, "😀 b"))
	entities, _ := replyHeader(t, kept, "kept").GetQuoteEntities()
	assertEntities(t, entities, []tg.MessageEntityClass{
		&tg.MessageEntityCustomEmoji{Offset: 0, Length: 2, DocumentID: documentID},
		&tg.MessageEntityBold{Offset: 0, Length: 4},
	}, "live emoji")

	setCustomEmojiSetLive(t, fixture, false)
	sent := q.mustSend(q.replier, "without emoji", quoteOf(original, "😀 b"))
	assertQuote(t, sent, original, "😀 b", 2, "removed emoji")
	entities, _ = replyHeader(t, sent, "removed emoji").GetQuoteEntities()
	assertEntities(t, entities, []tg.MessageEntityClass{&tg.MessageEntityBold{Offset: 0, Length: 4}}, "removed emoji")
}

func TestReplyQuoteOnSavedMessagesPoll(t *testing.T) {
	t.Parallel()
	q := newQuoteRoom(t, "private")
	saved := &tg.InputPeerSelf{}
	enc, err := api.SendMessageForTest(q.s, q.author.ID, &tg.MessagesSendMessageRequest{Peer: saved, Message: quoteOriginal, RandomID: q.id()})
	if err != nil {
		t.Fatalf("send original: %v", err)
	}
	original := sentMessages(t, enc)[0].ID
	req := &tg.MessagesSendMediaRequest{Peer: saved, Media: fixedPollMedia("Which option?", "one", "two"), Message: "saved poll", RandomID: q.id()}
	req.SetReplyTo(quoteOf(original, quotedPart))
	// The second send is a transport retry and answers with the stored poll.
	for _, where := range []string{"send", "retry"} {
		enc, err = api.SendMediaForTest(q.s, q.author.ID, q.blobs, api.TestMaxUserStorageBytes, req)
		if err != nil {
			t.Fatalf("%s poll: %v", where, err)
		}
		assertQuote(t, sentMessages(t, enc)[0], original, quotedPart, quotedOffset, where)
	}
}

// A poll keeps its description's formatting on the poll rather than the message
// row, and a quote of the description takes it from there.
func TestReplyQuoteTakesPollDescriptionFormatting(t *testing.T) {
	t.Parallel()
	for _, kind := range quoteKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			q := newQuoteRoom(t, kind)
			if _, err := q.sendPoll(q.author, quoteOriginal, nil, &tg.MessageEntityBold{Offset: 4, Length: 11}); err != nil {
				t.Fatalf("send poll: %v", err)
			}
			original := q.find(q.replier, quoteOriginal).ID
			sent := q.mustSend(q.replier, "about the poll", quoteOf(original, quotedPart))
			assertQuote(t, sent, original, quotedPart, quotedOffset, "poll target")
			entities, _ := replyHeader(t, sent, "poll target").GetQuoteEntities()
			assertEntities(t, entities, []tg.MessageEntityClass{&tg.MessageEntityBold{Offset: 0, Length: 5}}, "poll target")
		})
	}
}

// stickerRequest builds a send of a catalog sticker.
func (q *quoteRoom) stickerRequest(sender store.User, caption string, replyTo *tg.InputReplyToMessage) *tg.MessagesSendMediaRequest {
	q.t.Helper()
	h := fullChannelDispatcher(q.s)
	set := getStickerSet(q.t, h, sender.ID, &tg.InputStickerSetShortName{ShortName: "twemoji_reactions"}, 0).Set
	full := getStickerSet(q.t, h, sender.ID, &tg.InputStickerSetID{ID: set.ID, AccessHash: set.AccessHash}, 0)
	document, ok := full.Documents[0].(*tg.Document)
	if !ok {
		q.t.Fatalf("sticker document = %T", full.Documents[0])
	}
	req := &tg.MessagesSendMediaRequest{
		Peer:    q.peer(sender),
		Media:   &tg.InputMediaDocument{ID: &tg.InputDocument{ID: document.ID, AccessHash: document.AccessHash}},
		Message: caption, RandomID: q.id(),
	}
	if replyTo != nil {
		req.SetReplyTo(replyTo)
	}
	return req
}

// fileRequest uploads a file and builds the send that carries it.
func (q *quoteRoom) fileRequest(sender store.User, caption string, replyTo *tg.InputReplyToMessage) *tg.MessagesSendMediaRequest {
	q.t.Helper()
	fileID := q.id()
	saveParts(q.t, q.s, sender.ID, fileID, []byte("quoted file"))
	req := &tg.MessagesSendMediaRequest{
		Peer: q.peer(sender), Media: uploadedDocument(fileID, 1, "quote.txt", "text/plain"),
		Message: caption, RandomID: q.id(),
	}
	if replyTo != nil {
		req.SetReplyTo(replyTo)
	}
	return req
}

func TestReplyQuoteWithoutATargetPostIsRefused(t *testing.T) {
	t.Parallel()
	q := newQuoteRoom(t, "channel")
	q.mustSend(q.author, quoteOriginal, nil)
	pts, posts := q.pts(q.replier), len(q.history(q.author))

	sendMedia := func(req *tg.MessagesSendMediaRequest) error {
		_, err := api.SendMediaForTest(q.s, q.replier.ID, q.blobs, api.TestMaxUserStorageBytes, req)
		return err
	}
	for _, target := range []int{0, -1} {
		reply := quoteOf(target, quotedPart)
		for form, send := range map[string]func() error{
			"text":    func() error { _, err := q.send(q.replier, "probe", reply); return err },
			"photo":   func() error { return sendMedia(q.photoRequest(q.replier, "probe", reply)) },
			"sticker": func() error { return sendMedia(q.stickerRequest(q.replier, "probe", reply)) },
			"album":   func() error { _, err := q.sendAlbum(q.replier, "probe", reply); return err },
			"poll":    func() error { return sendMedia(q.pollRequest(q.replier, "probe", reply)) },
		} {
			t.Logf("%s quoting post %d", form, target)
			rpcError(t, send(), "MESSAGE_ID_INVALID")
		}
	}
	if got := q.pts(q.replier); got != pts {
		t.Errorf("channel pts = %d after refused sends, want %d", got, pts)
	}
	if got := len(q.history(q.author)); got != posts {
		t.Errorf("channel holds %d posts after refused sends, want %d", got, posts)
	}
}

// Every kind of media keeps its reply, with a quote or without one, and each
// account reads the reply against its own id of the original.
func TestReplyQuoteOnMediaRepliesPerAccount(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"private", "group"} {
		for _, form := range []string{"sticker", "file", "photo", "album"} {
			t.Run(kind+" "+form, func(t *testing.T) {
				t.Parallel()
				q := newQuoteRoom(t, kind)
				// Shift the replier's ids, so the two accounts number the original differently.
				if _, err := api.SendMessageForTest(q.s, q.replier.ID, &tg.MessagesSendMessageRequest{
					Peer: &tg.InputPeerSelf{}, Message: "note", RandomID: q.id(),
				}); err != nil {
					t.Fatalf("send note: %v", err)
				}
				q.mustSend(q.author, quoteOriginal, nil)
				original := q.find(q.replier, quoteOriginal).ID
				authorOriginal := q.find(q.author, quoteOriginal).ID
				if original == authorOriginal {
					t.Fatalf("both accounts number the original %d", original)
				}

				for _, test := range []struct {
					caption string
					replyTo *tg.InputReplyToMessage
					quoted  bool
				}{
					{caption: "quoted", replyTo: quoteOf(original, quotedPart), quoted: true},
					{caption: "plain", replyTo: &tg.InputReplyToMessage{ReplyToMsgID: original}},
				} {
					captions := []string{test.caption}
					var err error
					switch form {
					case "album":
						captions = append(captions, test.caption+" second")
						_, err = q.sendAlbum(q.replier, test.caption, test.replyTo)
					case "photo":
						_, err = q.sendPhoto(q.replier, test.caption, test.replyTo)
					default:
						req := q.stickerRequest
						if form == "file" {
							req = q.fileRequest
						}
						_, err = api.SendMediaForTest(q.s, q.replier.ID, q.blobs, api.TestMaxUserStorageBytes, req(q.replier, test.caption, test.replyTo))
					}
					if err != nil {
						t.Fatalf("send %s reply: %v", test.caption, err)
					}
					for _, caption := range captions {
						for _, viewer := range []struct {
							user store.User
							want int
							name string
						}{{q.replier, original, "replier"}, {q.author, authorOriginal, "author"}} {
							where := viewer.name + " " + caption
							stored := q.find(viewer.user, caption)
							if form == "sticker" || form == "file" {
								if got := hasStickerAttribute(documentOfMessage(t, stored)); got != (form == "sticker") {
									t.Fatalf("%s: sticker = %t", where, got)
								}
							} else if _, ok := stored.Media.(*tg.MessageMediaPhoto); !ok {
								t.Fatalf("%s: media = %T", where, stored.Media)
							}
							if test.quoted {
								assertQuote(t, stored, viewer.want, quotedPart, quotedOffset, where)
								continue
							}
							if id, ok := replyHeader(t, stored, where).GetReplyToMsgID(); !ok || id != viewer.want {
								t.Fatalf("%s: reply_to_msg_id = %d (set=%t), want %d", where, id, ok, viewer.want)
							}
							assertNoQuote(t, stored, where)
						}
					}
				}
			})
		}
	}
}
