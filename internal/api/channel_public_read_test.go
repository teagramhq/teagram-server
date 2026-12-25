package api_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/store"
)

// publicChannelFixture is a public channel with posts, and an account that has
// never had anything to do with it.
type publicChannelFixture struct {
	s       *store.Store
	dsn     string
	blobs   blob.Store
	creator store.User
	reader  store.User
	channel store.Channel
}

func newPublicChannelFixture(t *testing.T, suffix string, megagroup bool) publicChannelFixture {
	t.Helper()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	creator, err := s.CreateUser(ctx, "+155566"+suffix+"1")
	if err != nil {
		t.Fatalf("create creator: %v", err)
	}
	reader, err := s.CreateUser(ctx, "+155566"+suffix+"2")
	if err != nil {
		t.Fatalf("create reader: %v", err)
	}
	f := publicChannelFixture{s: s, dsn: dsn, blobs: newBlobs(t), creator: creator, reader: reader}
	f.channel = f.publicChannel(t, "public"+suffix, megagroup)
	return f
}

func (f publicChannelFixture) publicChannel(t *testing.T, username string, megagroup bool) store.Channel {
	t.Helper()
	ctx := context.Background()
	channel, err := f.s.CreateChannel(ctx, f.creator.ID, username, "", megagroup)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	if err := f.s.EditChannelUsername(ctx, channel.ID, f.creator.ID, username); err != nil {
		t.Fatalf("set username: %v", err)
	}
	return channel
}

func (f publicChannelFixture) text(t *testing.T, channelID, authorID, randomID int64, text string) int {
	t.Helper()
	post, _, _, err := f.s.PostChannelMessage(context.Background(), channelID, authorID, text, randomID, nil, 0)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	return int(post.LocalID)
}

// document uploads body to the creator's own chat and puts that file in a
// channel post. Channels take no document upload of their own.
func (f publicChannelFixture) document(t *testing.T, channelID, uploadID int64, body []byte) (int, *tg.Document) {
	t.Helper()
	saveParts(t, f.s, f.creator.ID, uploadID, body)
	sent, err := api.SendMediaForTest(f.s, f.creator.ID, f.blobs, api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer:     api.InputPeerUser(f.creator.ID, f.creator.ID),
		Media:    uploadedDocument(uploadID, 1, "file.txt", "text/plain"),
		RandomID: uploadID,
	})
	if err != nil {
		t.Fatalf("send document: %v", err)
	}
	doc := documentOf(t, sent)
	return f.filePost(t, channelID, uploadID, doc.ID), doc
}

func (f publicChannelFixture) filePost(t *testing.T, channelID, randomID, fileID int64) int {
	t.Helper()
	post, _, _, err := f.s.PostChannelMessage(context.Background(), channelID, f.creator.ID, "", randomID, &fileID, 0)
	if err != nil {
		t.Fatalf("post file: %v", err)
	}
	return int(post.LocalID)
}

func (f publicChannelFixture) history(t *testing.T, channelID int64, req tg.MessagesGetHistoryRequest) (*tg.MessagesChannelMessages, error) {
	t.Helper()
	req.Peer = channelPeer(f.reader.ID, channelID)
	if req.Limit == 0 {
		req.Limit = 100
	}
	result, err := api.GetHistoryForTest(f.s, f.reader.ID, &req)
	if err != nil {
		return nil, err
	}
	return channelMessagesResult(t, result), nil
}

func (f publicChannelFixture) download(userID int64, location tg.InputFileLocationClass, offset int64) ([]byte, error) {
	result, err := api.GetFileForTest(f.s, userID, f.blobs, &tg.UploadGetFileRequest{
		Location: location, Offset: offset, Limit: 4096,
	})
	if err != nil {
		return nil, err
	}
	file, ok := result.(*tg.UploadFile)
	if !ok {
		return nil, fmt.Errorf("getFile result = %T", result)
	}
	return file.Bytes, nil
}

func documentLocation(doc *tg.Document) *tg.InputDocumentFileLocation {
	return &tg.InputDocumentFileLocation{ID: doc.ID, AccessHash: doc.AccessHash}
}

// An account that never joined reads a public channel: MAIN-5661.
func TestPublicChannelIsReadBeforeJoining(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPublicChannelFixture(t, "101", false)
	first := f.text(t, f.channel.ID, f.creator.ID, 1, "first")
	docID, doc := f.document(t, f.channel.ID, 5101, []byte(downloadPayload))

	body := jpegPhotoPayload(t, 640, 480)
	saveParts(t, f.s, f.creator.ID, 5102, body)
	sent, err := sendPhotoToChannel(t, f.s, f.blobs, f.creator.ID, f.channel.ID, 5102, body, "photo", 5102)
	if err != nil {
		t.Fatalf("send photo: %v", err)
	}
	photoPost, _ := channelPhotoPostOf(t, sent)
	membersBefore, err := f.s.CountChannelParticipants(ctx, f.channel.ID)
	if err != nil {
		t.Fatalf("count members: %v", err)
	}

	all, err := f.history(t, f.channel.ID, tg.MessagesGetHistoryRequest{})
	if err != nil {
		t.Fatalf("getHistory: %v", err)
	}
	ids := channelMessageIDs(t, all.Messages)
	// The newest post first, down to the channel-create service message.
	want := []int{photoPost.ID, docID, first, 1}
	if !slices.Equal(ids, want) || all.Count != len(want) {
		t.Fatalf("getHistory ids = %v count %d, want %v", ids, all.Count, want)
	}
	if len(all.Users) != 0 {
		t.Errorf("broadcast history names %d users, want none", len(all.Users))
	}
	for _, class := range all.Messages {
		if message, ok := class.(*tg.Message); ok {
			if _, ok := message.GetFromID(); ok || !message.Post || message.Out {
				t.Errorf("post %d names an author: %+v", message.ID, message)
			}
		}
	}
	channel, ok := all.Chats[0].(*tg.Channel)
	if !ok || !channel.Left || channel.Username != "public101" || channel.Creator {
		t.Fatalf("getHistory chat = %#v, want the public view", all.Chats[0])
	}

	for name, page := range map[string]struct {
		req  tg.MessagesGetHistoryRequest
		want []int
	}{
		"first page":  {tg.MessagesGetHistoryRequest{Limit: 2}, []int{photoPost.ID, docID}},
		"next page":   {tg.MessagesGetHistoryRequest{OffsetID: docID, Limit: 2}, []int{first, 1}},
		"around":      {tg.MessagesGetHistoryRequest{OffsetID: docID, AddOffset: -1, Limit: 2}, []int{docID, first}},
		"by max":      {tg.MessagesGetHistoryRequest{MaxID: photoPost.ID, MinID: 1}, []int{docID, first}},
		"by add":      {tg.MessagesGetHistoryRequest{AddOffset: 1, Limit: 2}, []int{docID, first}},
		"by the date": {tg.MessagesGetHistoryRequest{OffsetDate: 2147483647, Limit: 2}, []int{photoPost.ID, docID}},
	} {
		got, err := f.history(t, f.channel.ID, page.req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if ids := channelMessageIDs(t, got.Messages); !slices.Equal(ids, page.want) {
			t.Errorf("%s ids = %v, want %v", name, ids, page.want)
		}
	}

	byID, err := api.GetChannelMessagesForTest(f.s, f.reader.ID, &tg.ChannelsGetMessagesRequest{
		Channel: api.InputChannel(f.reader.ID, f.channel.ID),
		ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: first}},
	})
	if err != nil {
		t.Fatalf("channels.getMessages: %v", err)
	}
	if ids := channelMessageIDs(t, channelMessagesResult(t, byID).Messages); !slices.Equal(ids, []int{first}) {
		t.Errorf("channels.getMessages ids = %v, want [%d]", ids, first)
	}

	settings, err := api.GetPeerSettingsForTest(f.s, f.reader.ID, &tg.MessagesGetPeerSettingsRequest{
		Peer: channelPeer(f.reader.ID, f.channel.ID),
	})
	if err != nil {
		t.Fatalf("getPeerSettings: %v", err)
	}
	peerSettings, ok := settings.(*tg.MessagesPeerSettings)
	if !ok || len(peerSettings.Chats) != 1 || len(peerSettings.Users) != 0 {
		t.Fatalf("getPeerSettings = %#v", settings)
	}
	if shown, ok := peerSettings.Chats[0].(*tg.Channel); !ok || !shown.Left {
		t.Errorf("getPeerSettings chat = %#v, want the public view", peerSettings.Chats[0])
	}

	difference, err := api.GetChannelDifferenceForTest(f.s, f.reader.ID, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: api.InputChannel(f.reader.ID, f.channel.ID), Filter: &tg.ChannelMessagesFilterEmpty{}, Pts: 1, Limit: 100,
	})
	if err != nil {
		t.Fatalf("getChannelDifference: %v", err)
	}
	diff, ok := difference.(*tg.UpdatesChannelDifference)
	if !ok || !diff.Final || diff.Pts != all.Pts || len(diff.Users) != 0 {
		t.Fatalf("getChannelDifference = %#v", difference)
	}
	if got := channelMessageIDs(t, diff.NewMessages); !slices.Contains(got, photoPost.ID) || !slices.Contains(got, first) {
		t.Errorf("difference posts = %v", got)
	}

	if got, err := f.download(f.reader.ID, documentLocation(doc), 0); err != nil || string(got) != downloadPayload {
		t.Errorf("document download = %q, %v", got, err)
	}
	photo := photoOfMessage(t, photoPost)
	assertChannelPhotoDownload(t, f.s, f.blobs, f.reader.ID, photo, body, "x")

	// Reading left nothing behind.
	if _, found, err := f.s.ChannelMemberOf(ctx, f.channel.ID, f.reader.ID); err != nil || found {
		t.Fatalf("reader has a participant row: found=%v err=%v", found, err)
	}
	if after, err := f.s.CountChannelParticipants(ctx, f.channel.ID); err != nil || after != membersBefore {
		t.Errorf("participant count = %d, %v, want %d", after, err, membersBefore)
	}
	delivery, _, err := f.s.ChannelDeliverySnapshotForUsers(ctx, f.channel.ID, []int64{f.reader.ID})
	if err != nil || len(delivery) != 0 {
		t.Errorf("reader is on the live delivery list: %v, %v", delivery, err)
	}
	assertNoChannelTrace(t, f.dsn, f.channel.ID, f.reader.ID)

	// Subscribing keeps the posts, and a new one arrives through the difference.
	joinChannelByInvite(t, f.s, f.channel, f.reader.ID)
	joined, err := f.history(t, f.channel.ID, tg.MessagesGetHistoryRequest{})
	if err != nil {
		t.Fatalf("history after join: %v", err)
	}
	if got := channelMessageIDs(t, joined.Messages); !slices.Equal(got, want) {
		t.Errorf("history after join = %v, want %v", got, want)
	}
	later := f.text(t, f.channel.ID, f.creator.ID, 2, "later")
	next, err := api.GetChannelDifferenceForTest(f.s, f.reader.ID, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: api.InputChannel(f.reader.ID, f.channel.ID), Filter: &tg.ChannelMessagesFilterEmpty{}, Pts: joined.Pts, Limit: 100,
	})
	if err != nil {
		t.Fatalf("difference after join: %v", err)
	}
	nextDiff, ok := next.(*tg.UpdatesChannelDifference)
	if !ok || !slices.Equal(channelMessageIDs(t, nextDiff.NewMessages), []int{later}) {
		t.Errorf("difference after join = %#v, want post %d", next, later)
	}
}

// assertNoChannelTrace fails when reading the channel left a row for userID.
func assertNoChannelTrace(t *testing.T, dsn string, channelID, userID int64) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() {
		if err := conn.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	}()
	for name, query := range map[string]string{
		"participant": `SELECT count(*) FROM channel_participants WHERE channel_id = $1 AND user_id = $2`,
		"read state":  `SELECT count(*) FROM channel_read_state WHERE channel_id = $1 AND user_id = $2`,
		"dialog":      `SELECT count(*) FROM dialogs WHERE peer_id = $1 AND owner_id = $2`,
	} {
		var rows int
		if err := conn.QueryRow(ctx, query, channelID, userID).Scan(&rows); err != nil {
			t.Fatalf("count %s rows: %v", name, err)
		}
		if rows != 0 {
			t.Errorf("reading left %d %s rows", rows, name)
		}
	}
}

// A client keeps the history it previewed and its pts when it joins, so the
// difference from that pts has to carry what was posted before the join.
func TestPublicChannelJoiningLosesNoPost(t *testing.T) {
	t.Parallel()
	f := newPublicChannelFixture(t, "295", false)
	f.text(t, f.channel.ID, f.creator.ID, 1, "previewed")

	result, err := api.PublicChannelReadForTest(f.s, f.reader.ID, &tg.MessagesGetHistoryRequest{
		Peer: channelPeer(f.reader.ID, f.channel.ID), Limit: 10,
	}, nil)
	if err != nil {
		t.Fatalf("read before joining: %v", err)
	}
	history, ok := result.(*tg.MessagesChannelMessages)
	if !ok {
		t.Fatalf("history = %T", result)
	}

	between := f.text(t, f.channel.ID, f.creator.ID, 2, "posted before the join")
	joinChannelByInvite(t, f.s, f.channel, f.reader.ID)

	diff := f.difference(t, history.Pts, 10)
	if ids := channelMessageIDs(t, diff.NewMessages); !slices.Equal(ids, []int{between}) {
		t.Errorf("new posts after joining = %v, want [%d]", ids, between)
	}
	if diff.Pts != history.Pts+1 {
		t.Errorf("pts = %d, want %d", diff.Pts, history.Pts+1)
	}
}

// With a hidden earlier history an old pts still starts at join_pts. A reply of
// one event tells the two apart: from the old pts it would be spent on a hidden
// post, returning nothing and not final.
func TestChannelDifferenceHiddenHistoryStartsAtJoinPts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPublicChannelFixture(t, "296", true)
	f.text(t, f.channel.ID, f.creator.ID, 1, "hidden one")
	f.text(t, f.channel.ID, f.creator.ID, 2, "hidden two")
	// Only a chat without a public username can hide its history.
	if err := f.s.EditChannelUsername(ctx, f.channel.ID, f.creator.ID, ""); err != nil {
		t.Fatalf("remove username: %v", err)
	}
	if _, _, _, err := f.s.SetChannelPreHistoryHidden(ctx, f.channel.ID, f.creator.ID, true); err != nil {
		t.Fatalf("hide history: %v", err)
	}
	joinChannelByInvite(t, f.s, f.channel, f.reader.ID)
	after := f.text(t, f.channel.ID, f.creator.ID, 3, "after the join")

	diff := f.difference(t, 1, 1)
	if ids := channelMessageIDs(t, diff.NewMessages); !slices.Equal(ids, []int{after}) || !diff.Final {
		t.Errorf("new posts = %v final %t, want [%d] and final", ids, diff.Final, after)
	}
}

// difference is the reader's updates.getChannelDifference from pts.
func (f publicChannelFixture) difference(t *testing.T, pts, limit int) *tg.UpdatesChannelDifference {
	t.Helper()
	result, err := api.GetChannelDifferenceForTest(f.s, f.reader.ID, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: api.InputChannel(f.reader.ID, f.channel.ID), Filter: &tg.ChannelMessagesFilterEmpty{}, Pts: pts, Limit: limit,
	})
	if err != nil {
		t.Fatalf("difference from pts %d: %v", pts, err)
	}
	diff, ok := result.(*tg.UpdatesChannelDifference)
	if !ok {
		t.Fatalf("difference from pts %d = %T", pts, result)
	}
	return diff
}
