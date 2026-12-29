package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/tg"
	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

// reads runs the four requests a public channel serves to a non-member.
func (f publicChannelFixture) reads(channelID int64, postID int) map[string]bin.Encoder {
	input := api.InputChannel(f.reader.ID, channelID)
	return map[string]bin.Encoder{
		"getHistory": &tg.MessagesGetHistoryRequest{Peer: channelPeer(f.reader.ID, channelID), Limit: 10},
		"getMessages": &tg.ChannelsGetMessagesRequest{
			Channel: input, ID: []tg.InputMessageClass{&tg.InputMessageID{ID: postID}},
		},
		"getChannelDifference": &tg.UpdatesGetChannelDifferenceRequest{
			Channel: input, Filter: &tg.ChannelMessagesFilterEmpty{}, Pts: 1, Limit: 10,
		},
		"getPeerSettings": &tg.MessagesGetPeerSettingsRequest{Peer: channelPeer(f.reader.ID, channelID)},
	}
}

func (f publicChannelFixture) read(name string, req bin.Encoder) error {
	var err error
	if settings, ok := req.(*tg.MessagesGetPeerSettingsRequest); ok {
		_, err = api.GetPeerSettingsForTest(f.s, f.reader.ID, settings)
	} else {
		_, err = api.PublicChannelReadForTest(f.s, f.reader.ID, req, nil)
	}
	return err
}

func (f publicChannelFixture) assertRefused(t *testing.T, channelID int64, postID int) {
	t.Helper()
	for name, req := range f.reads(channelID, postID) {
		if err := f.read(name, req); err == nil {
			t.Errorf("%s answered, want PEER_ID_INVALID", name)
		} else {
			rpcError(t, err, "PEER_ID_INVALID")
		}
	}
}

func (f publicChannelFixture) assertNoDownload(t *testing.T, location tg.InputFileLocationClass) {
	t.Helper()
	if _, err := f.download(f.reader.ID, location, 0); err == nil {
		t.Errorf("%T downloaded, want LOCATION_INVALID", location)
	} else {
		rpcError(t, err, "LOCATION_INVALID")
	}
}

// photoWithSmallSize posts a photo and gives it an m derivative, the size that
// is served from the database rather than the blob store.
func (f publicChannelFixture) photoWithSmallSize(t *testing.T, channelID, uploadID int64, small []byte) (int, *tg.Photo) {
	t.Helper()
	ctx := context.Background()
	channelExec(t, ctx, f.dsn, fmt.Sprintf(`
CREATE FUNCTION test_seed_small_size() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.stored = false AND NEW.stored = true AND NEW.media_kind = 'photo' THEN
        INSERT INTO photo_derivatives (file_id, m_width, m_height, m_size, m_bytes, stripped)
        VALUES (NEW.id, 320, 240, %d, decode('%x', 'hex'), decode('010a0a', 'hex'));
    END IF;
    RETURN NEW;
END;
$$`, len(small), small))
	channelExec(t, ctx, f.dsn, `CREATE TRIGGER test_seed_small_size BEFORE UPDATE OF stored ON files
		FOR EACH ROW EXECUTE FUNCTION test_seed_small_size()`)
	body := jpegPhotoPayload(t, 640, 480)
	saveParts(t, f.s, f.creator.ID, uploadID, body)
	sent, err := sendPhotoToChannel(t, f.s, f.blobs, f.creator.ID, channelID, uploadID, body, "photo", uploadID)
	if err != nil {
		t.Fatalf("send photo: %v", err)
	}
	post, _ := channelPhotoPostOf(t, sent)
	return post.ID, photoOfMessage(t, post)
}

func photoLocation(photo *tg.Photo, size string) *tg.InputPhotoFileLocation {
	return &tg.InputPhotoFileLocation{ID: photo.ID, AccessHash: photo.AccessHash, ThumbSize: size}
}

func TestPublicChannelReadRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for i, tc := range []struct {
		name      string
		megagroup bool
		close     func(t *testing.T, f publicChannelFixture)
	}{
		{name: "private channel", close: func(t *testing.T, f publicChannelFixture) {
			t.Helper()
			if err := f.s.EditChannelUsername(ctx, f.channel.ID, f.creator.ID, ""); err != nil {
				t.Fatalf("remove username: %v", err)
			}
		}},
		{name: "deleted channel", close: func(t *testing.T, f publicChannelFixture) {
			t.Helper()
			if _, err := f.s.DeleteChannel(ctx, f.channel.ID, f.creator.ID); err != nil {
				t.Fatalf("delete channel: %v", err)
			}
		}},
		{name: "hidden earlier history", megagroup: true, close: func(t *testing.T, f publicChannelFixture) {
			t.Helper()
			channelExec(t, ctx, f.dsn, `UPDATE channels SET pre_history_hidden = true WHERE id = $1`, f.channel.ID)
		}},
		{name: "banned reader", close: func(t *testing.T, f publicChannelFixture) {
			t.Helper()
			joinChannelByInvite(t, f.s, f.channel, f.reader.ID)
			until := time.Now().Add(time.Hour)
			if err := f.s.SetChannelBan(ctx, f.channel.ID, f.creator.ID, f.reader.ID, &until, false); err != nil {
				t.Fatalf("ban: %v", err)
			}
		}},
		{name: "deleted account", close: func(t *testing.T, f publicChannelFixture) {
			t.Helper()
			channelExec(t, ctx, f.dsn, `UPDATE users SET deleted_at = now() WHERE id = $1`, f.reader.ID)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newPublicChannelFixture(t, []string{"201", "202", "203", "204", "205"}[i], tc.megagroup)
			docID, doc := f.document(t, f.channel.ID, 5201, []byte(downloadPayload))
			_, photo := f.photoWithSmallSize(t, f.channel.ID, 5202, []byte("small bytes"))

			// Readable first, so the refusals below come from the change alone.
			for name, req := range f.reads(f.channel.ID, docID) {
				if err := f.read(name, req); err != nil {
					t.Fatalf("%s before closing: %v", name, err)
				}
			}
			for _, location := range []tg.InputFileLocationClass{documentLocation(doc), photoLocation(photo, "x"), photoLocation(photo, "m")} {
				if _, err := f.download(f.reader.ID, location, 0); err != nil {
					t.Fatalf("download before closing: %v", err)
				}
			}

			tc.close(t, f)

			f.assertRefused(t, f.channel.ID, docID)
			f.assertNoDownload(t, documentLocation(doc))
			f.assertNoDownload(t, photoLocation(photo, "x"))
			f.assertNoDownload(t, photoLocation(photo, "m"))
		})
	}
}

func TestPublicChannelReadRefusesUnknownChannel(t *testing.T) {
	t.Parallel()
	f := newPublicChannelFixture(t, "211", false)
	f.assertRefused(t, f.channel.ID+1, 1)
}

// A file in a private channel stays refused until a public post carries it too,
// and again once that post is gone.
func TestPublicChannelFileFollowsItsPublicPost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPublicChannelFixture(t, "221", false)
	private, err := f.s.CreateChannel(ctx, f.creator.ID, "private", "", false)
	if err != nil {
		t.Fatalf("create private channel: %v", err)
	}
	_, doc := f.document(t, private.ID, 5221, []byte(downloadPayload))
	f.assertNoDownload(t, documentLocation(doc))

	postID := f.filePost(t, f.channel.ID, 5222, doc.ID)
	if got, err := f.download(f.reader.ID, documentLocation(doc), 0); err != nil || string(got) != downloadPayload {
		t.Fatalf("download through the public post = %q, %v", got, err)
	}

	if _, _, err := f.s.DeleteChannelMessages(ctx, f.channel.ID, f.creator.ID, []int64{int64(postID)}); err != nil {
		t.Fatalf("delete post: %v", err)
	}
	f.assertNoDownload(t, documentLocation(doc))
}

// Publicness is decided with what is read, not by the check before it.
func TestPublicChannelUsernameRemovedDuringRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for i, name := range []string{"getHistory", "getMessages", "getChannelDifference"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPublicChannelFixture(t, []string{"231", "232", "233"}[i], false)
			postID := f.text(t, f.channel.ID, f.creator.ID, 1, "post")
			hooked := false
			result, err := api.PublicChannelReadForTest(f.s, f.reader.ID, f.reads(f.channel.ID, postID)[name], func() {
				hooked = true
				if err := f.s.EditChannelUsername(ctx, f.channel.ID, f.creator.ID, ""); err != nil {
					t.Errorf("remove username: %v", err)
				}
			})
			if !hooked {
				t.Fatal("the read never passed its access check")
			}
			if err == nil {
				t.Fatalf("read answered %T after the username was removed", result)
			}
			rpcError(t, err, "PEER_ID_INVALID")
		})
	}
}

func TestPublicChannelUsernameRemovedBetweenFileChunks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPublicChannelFixture(t, "241", false)
	body := bytes.Repeat([]byte("chunk"), 2000)
	_, doc := f.document(t, f.channel.ID, 5241, body)
	_, photo := f.photoWithSmallSize(t, f.channel.ID, 5242, bytes.Repeat([]byte("m"), 8000))

	for _, location := range []tg.InputFileLocationClass{documentLocation(doc), photoLocation(photo, "m")} {
		if got, err := f.download(f.reader.ID, location, 0); err != nil || len(got) != 4096 {
			t.Fatalf("first chunk = %d bytes, %v", len(got), err)
		}
	}
	if err := f.s.EditChannelUsername(ctx, f.channel.ID, f.creator.ID, ""); err != nil {
		t.Fatalf("remove username: %v", err)
	}
	for _, location := range []tg.InputFileLocationClass{documentLocation(doc), photoLocation(photo, "m")} {
		if _, err := f.download(f.reader.ID, location, 4096); err == nil {
			t.Errorf("%T second chunk served", location)
		} else {
			rpcError(t, err, "LOCATION_INVALID")
		}
	}
}

func sortedUserIDs(users []tg.UserClass) []int64 {
	ids := make([]int64, 0, len(users))
	for _, user := range users {
		ids = append(ids, user.GetID())
	}
	slices.Sort(ids)
	return ids
}

// A public supergroup names the authors of the posts returned and nobody else.
func TestPublicSupergroupNamesOnlyTheAuthorsReturned(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPublicChannelFixture(t, "251", true)
	poster, err := f.s.CreateUser(ctx, "+1555662519")
	if err != nil {
		t.Fatalf("create poster: %v", err)
	}
	lurker, err := f.s.CreateUser(ctx, "+1555662518")
	if err != nil {
		t.Fatalf("create lurker: %v", err)
	}
	joinChannelByInvite(t, f.s, f.channel, poster.ID)
	joinChannelByInvite(t, f.s, f.channel, lurker.ID)
	fromPoster := f.text(t, f.channel.ID, poster.ID, 1, "from the poster")
	f.text(t, f.channel.ID, f.creator.ID, 2, "from the creator")

	assertUsers := func(label string, users []tg.UserClass, want ...int64) {
		t.Helper()
		slices.Sort(want)
		if got := sortedUserIDs(users); !slices.Equal(got, want) {
			t.Errorf("%s users = %v, want %v", label, got, want)
		}
		for _, class := range users {
			user, ok := class.(*tg.User)
			if !ok {
				t.Errorf("%s user = %T, want the author rendered", label, class)
				continue
			}
			if phone, set := user.GetPhone(); set && phone != "" {
				t.Errorf("%s shows a phone number", label)
			}
		}
	}

	all, err := f.history(t, f.channel.ID, tg.MessagesGetHistoryRequest{})
	if err != nil {
		t.Fatalf("getHistory: %v", err)
	}
	assertUsers("history", all.Users, f.creator.ID, poster.ID)

	one, err := api.GetChannelMessagesForTest(f.s, f.reader.ID, &tg.ChannelsGetMessagesRequest{
		Channel: api.InputChannel(f.reader.ID, f.channel.ID),
		ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: fromPoster}},
	})
	if err != nil {
		t.Fatalf("getMessages: %v", err)
	}
	assertUsers("getMessages", channelMessagesResult(t, one).Users, poster.ID)

	difference, err := api.GetChannelDifferenceForTest(f.s, f.reader.ID, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: api.InputChannel(f.reader.ID, f.channel.ID), Filter: &tg.ChannelMessagesFilterEmpty{}, Pts: 1, Limit: 1,
	})
	if err != nil {
		t.Fatalf("difference: %v", err)
	}
	page, ok := difference.(*tg.UpdatesChannelDifference)
	if !ok || page.Final || len(page.NewMessages) != 1 {
		t.Fatalf("difference = %#v, want one post and more to come", difference)
	}
	assertUsers("difference", page.Users, poster.ID)
}

// The channel's picture stays with its members, in the post announcing it too.
func TestPublicChannelWithholdsChannelPicture(t *testing.T) {
	t.Parallel()
	f := newPublicChannelFixture(t, "261", false)
	body := jpegPhotoPayload(t, 640, 480)
	saveParts(t, f.s, f.creator.ID, 5261, body)
	if _, err := api.EditChannelPhotoForTest(f.s, f.creator.ID, f.blobs, api.TestMaxUserStorageBytes, &tg.ChannelsEditPhotoRequest{
		Channel: api.InputChannel(f.creator.ID, f.channel.ID),
		Photo:   &tg.InputChatUploadedPhoto{File: &tg.InputFile{ID: 5261, Parts: 1, Name: "p.jpg"}},
	}); err != nil {
		t.Fatalf("edit photo: %v", err)
	}

	photoAction := func(userID int64) tg.PhotoClass {
		t.Helper()
		result, err := api.GetHistoryForTest(f.s, userID, &tg.MessagesGetHistoryRequest{Peer: channelPeer(userID, f.channel.ID), Limit: 10})
		if err != nil {
			t.Fatalf("history: %v", err)
		}
		for _, class := range channelMessagesResult(t, result).Messages {
			service, ok := class.(*tg.MessageService)
			if !ok {
				continue
			}
			if action, ok := service.Action.(*tg.MessageActionChatEditPhoto); ok {
				return action.Photo
			}
		}
		t.Fatal("no photo service message")
		return nil
	}
	members, ok := photoAction(f.creator.ID).(*tg.Photo)
	if !ok {
		t.Fatal("the creator does not see the picture")
	}
	if shown, ok := photoAction(f.reader.ID).(*tg.PhotoEmpty); !ok {
		t.Errorf("non-member's service message carries %T", shown)
	}
	f.assertNoDownload(t, photoLocation(members, "x"))
}

// Everything outside the five reads keeps asking for a membership, and a poll in
// a public post can be seen but not voted in.
func TestPublicChannelNonMemberStaysRefused(t *testing.T) {
	t.Parallel()
	f := newPublicChannelFixture(t, "271", true)
	poll := tg.Poll{
		Question: tg.TextWithEntities{Text: "Which"},
		Answers: []tg.PollAnswerClass{
			&tg.PollAnswer{Text: tg.TextWithEntities{Text: "A"}, Option: []byte("a")},
			&tg.PollAnswer{Text: tg.TextWithEntities{Text: "B"}, Option: []byte("b")},
		},
	}
	poll.SetPublicVoters(true)
	if _, err := api.SendMediaForTest(f.s, f.creator.ID, f.blobs, api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: channelPeer(f.creator.ID, f.channel.ID), Media: &tg.InputMediaPoll{Poll: poll}, RandomID: 5271,
	}); err != nil {
		t.Fatalf("send poll: %v", err)
	}
	all, err := f.history(t, f.channel.ID, tg.MessagesGetHistoryRequest{Limit: 1})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	post, ok := all.Messages[0].(*tg.Message)
	if !ok {
		t.Fatalf("newest post = %T", all.Messages[0])
	}
	if media, ok := post.Media.(*tg.MessageMediaPoll); !ok || len(media.Poll.Answers) != 2 {
		t.Fatalf("poll post media = %#v, want the poll", post.Media)
	}
	replyRoot := f.text(t, f.channel.ID, f.creator.ID, 1, "root words")

	handler := api.New(f.s, 2, &tg.Config{}, slog.New(slog.DiscardHandler), false, api.TestMaxFileBytes, f.blobs,
		api.TestMaxUserStorageBytes, pgtest.PeerDeriver(), pgtest.PhotoDeriver(),
		config.RateLimitsConfig{}, config.RegistrationInvite)
	peer := channelPeer(f.reader.ID, f.channel.ID)
	input := api.InputChannel(f.reader.ID, f.channel.ID)
	for name, req := range map[string]bin.Encoder{
		"forward": &tg.MessagesForwardMessagesRequest{
			FromPeer: peer, ID: []int{replyRoot}, RandomID: []int64{9}, ToPeer: &tg.InputPeerSelf{},
		},
		"search":        &tg.MessagesSearchRequest{Peer: peer, Q: "root", Filter: &tg.InputMessagesFilterEmpty{}, Limit: 10},
		"replies":       &tg.MessagesGetRepliesRequest{Peer: peer, MsgID: replyRoot, Limit: 10},
		"reaction list": &tg.MessagesGetMessageReactionsListRequest{Peer: peer, ID: replyRoot, Limit: 10},
		"vote":          &tg.MessagesSendVoteRequest{Peer: peer, MsgID: post.ID, Options: [][]byte{[]byte("a")}},
		"poll results":  &tg.MessagesGetPollResultsRequest{Peer: peer, MsgID: post.ID},
		"poll votes":    &tg.MessagesGetPollVotesRequest{Peer: peer, ID: post.ID, Limit: 10},
		"read history":  &tg.ChannelsReadHistoryRequest{Channel: input, MaxID: replyRoot},
		"message link":  &tg.ChannelsExportMessageLinkRequest{Channel: input, ID: replyRoot},
		"participants":  &tg.ChannelsGetParticipantsRequest{Channel: input, Filter: &tg.ChannelParticipantsRecent{}, Limit: 10},
	} {
		body := dispatchRegisteredSend(t, handler, f.reader.ID, false, req)
		var refused mt.RPCError
		if err := refused.Decode(&bin.Buffer{Buf: body}); err != nil {
			t.Errorf("%s answered a non-member", name)
			continue
		}
		if refused.ErrorCode != 400 {
			t.Errorf("%s = %d %s, want a 400 refusal", name, refused.ErrorCode, refused.ErrorMessage)
		}
	}
}

// beforeQuery runs hook once, before the next statement of the named query.
type beforeQuery struct {
	name string
	hook func()
}

func (b *beforeQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if hook := b.hook; hook != nil && strings.Contains(data.SQL, "-- name: "+b.name+" ") {
		b.hook = nil
		hook()
	}
	return ctx
}

func (*beforeQuery) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A member who loses access between the gate and the read is not answered as a
// member: refused, or, having left a public channel, shown what anyone is.
func TestPublicChannelMemberLosingAccessDuringHistoryIsRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	trace := &beforeQuery{name: "CountChannelHistory"}
	s, _ := openStoreDSNWithOptions(t, store.WithQueryTracer(trace))
	blobs := newBlobs(t)
	creator, err := s.CreateUser(ctx, "+15556628101")
	if err != nil {
		t.Fatalf("create creator: %v", err)
	}
	leave := func(channelID, userID int64) error {
		_, err := s.LeaveChannel(ctx, channelID, userID)
		return err
	}
	ban := func(channelID, userID int64) error {
		until := time.Now().Add(time.Hour)
		return s.SetChannelBan(ctx, channelID, creator.ID, userID, &until, false)
	}
	for i, tc := range []struct {
		name   string
		public bool
		lose   func(channelID, userID int64) error
		served bool
	}{
		{name: "left", lose: leave},
		{name: "banned", lose: ban},
		{name: "bannedpublic", public: true, lose: ban},
		{name: "leftpublic", public: true, lose: leave, served: true},
	} {
		member, err := s.CreateUser(ctx, fmt.Sprintf("+1555662811%d", i))
		if err != nil {
			t.Fatalf("create member: %v", err)
		}
		channel, err := s.CreateChannel(ctx, creator.ID, tc.name, "", false)
		if err != nil {
			t.Fatalf("create channel: %v", err)
		}
		if tc.public {
			if err := s.EditChannelUsername(ctx, channel.ID, creator.ID, "losing"+tc.name); err != nil {
				t.Fatalf("set username: %v", err)
			}
			uploadID := int64(8100 + i)
			saveParts(t, s, creator.ID, uploadID, jpegPhotoPayload(t, 640, 480))
			if _, err := api.EditChannelPhotoForTest(s, creator.ID, blobs, api.TestMaxUserStorageBytes, &tg.ChannelsEditPhotoRequest{
				Channel: api.InputChannel(creator.ID, channel.ID),
				Photo:   &tg.InputChatUploadedPhoto{File: &tg.InputFile{ID: uploadID, Parts: 1, Name: "p.jpg"}},
			}); err != nil {
				t.Fatalf("edit photo: %v", err)
			}
		}
		joinChannelByInvite(t, s, channel, member.ID)
		lost := false
		trace.hook = func() {
			lost = true
			if err := tc.lose(channel.ID, member.ID); err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
		}
		result, err := api.GetHistoryForTest(s, member.ID, &tg.MessagesGetHistoryRequest{Peer: channelPeer(member.ID, channel.ID), Limit: 10})
		if !lost {
			t.Fatalf("%s: the history was never counted", tc.name)
		}
		if !tc.served {
			if err == nil {
				t.Errorf("%s: history answered %T, want PEER_ID_INVALID", tc.name, result)
				continue
			}
			rpcError(t, err, "PEER_ID_INVALID")
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		assertPublicViewWithoutPicture(t, tc.name, channelMessagesResult(t, result))
	}
}

// assertPublicViewWithoutPicture fails unless page is what a non-member is
// shown of a channel that has had its photo changed.
func assertPublicViewWithoutPicture(t *testing.T, label string, page *tg.MessagesChannelMessages) {
	t.Helper()
	if len(page.Chats) != 1 {
		t.Fatalf("%s chats = %d", label, len(page.Chats))
	}
	if channel, ok := page.Chats[0].(*tg.Channel); !ok || !channel.Left {
		t.Errorf("%s chat = %#v, want the public view", label, page.Chats[0])
	}
	for _, class := range page.Messages {
		service, ok := class.(*tg.MessageService)
		if !ok {
			continue
		}
		if action, ok := service.Action.(*tg.MessageActionChatEditPhoto); ok {
			if _, empty := action.Photo.(*tg.PhotoEmpty); !empty {
				t.Errorf("%s service message carries %T", label, action.Photo)
			}
			return
		}
	}
	t.Errorf("%s: no photo service message in %d messages", label, len(page.Messages))
}

// Subscribing while a non-member read is on its way serves the new member rather
// than refusing them, and the next post reaches them.
func TestPublicChannelJoiningDuringReadIsServed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	trace := &beforeQuery{}
	s, dsn := openStoreDSNWithOptions(t, store.WithQueryTracer(trace))
	creator, err := s.CreateUser(ctx, "+15556628501")
	if err != nil {
		t.Fatalf("create creator: %v", err)
	}
	f := publicChannelFixture{s: s, dsn: dsn, creator: creator}
	n := 0
	// window names the statement the join commits before; "" is the hook between
	// the access check and the read.
	for _, window := range []string{"", "IsPublicChannelReader", "PublicChannelForReader"} {
		for _, name := range []string{"getHistory", "getMessages", "getChannelDifference", "getPeerSettings"} {
			// getPeerSettings decides in its snapshot, with no separate check.
			if name == "getPeerSettings" && window != "PublicChannelForReader" {
				continue
			}
			label := name + " joining before " + window
			n++
			f.channel = f.publicChannel(t, fmt.Sprintf("joining%d", n), false)
			if f.reader, err = s.CreateUser(ctx, fmt.Sprintf("+155566286%02d", n)); err != nil {
				t.Fatalf("create reader: %v", err)
			}
			postID := f.text(t, f.channel.ID, creator.ID, int64(n*10), "before")
			joined := false
			join := func() {
				joined = true
				joinChannelByInvite(t, s, f.channel, f.reader.ID)
			}
			var hook func()
			if window == "" {
				hook = join
			} else {
				trace.name, trace.hook = window, join
			}
			req := f.reads(f.channel.ID, postID)[name]
			var result bin.Encoder
			if settings, ok := req.(*tg.MessagesGetPeerSettingsRequest); ok {
				result, err = api.GetPeerSettingsForTest(s, f.reader.ID, settings)
			} else {
				result, err = api.PublicChannelReadForTest(s, f.reader.ID, req, hook)
			}
			if !joined {
				t.Fatalf("%s: never joined", label)
			}
			if err != nil {
				t.Errorf("%s: %v", label, err)
				continue
			}
			difference, ok := result.(interface{ GetPts() int })
			if name != "getChannelDifference" || !ok {
				continue
			}
			next := f.text(t, f.channel.ID, creator.ID, int64(n*10+1), "after")
			later, err := api.GetChannelDifferenceForTest(s, f.reader.ID, &tg.UpdatesGetChannelDifferenceRequest{
				Channel: api.InputChannel(f.reader.ID, f.channel.ID), Filter: &tg.ChannelMessagesFilterEmpty{},
				Pts: difference.GetPts(), Limit: 10,
			})
			if err != nil {
				t.Fatalf("%s: next difference: %v", label, err)
			}
			page, ok := later.(*tg.UpdatesChannelDifference)
			if !ok || !slices.Equal(channelMessageIDs(t, page.NewMessages), []int{next}) {
				t.Errorf("%s: next difference = %#v, want post %d", label, later, next)
			}
		}
	}
}

// Leaving a public channel while channels.getMessages is on its way answers as
// for anyone who is not a member.
func TestPublicChannelLeavingDuringGetMessagesIsServed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	trace := &beforeQuery{name: "ChannelMessagesForMember"}
	s, dsn := openStoreDSNWithOptions(t, store.WithQueryTracer(trace))
	creator, err := s.CreateUser(ctx, "+15556628701")
	if err != nil {
		t.Fatalf("create creator: %v", err)
	}
	reader, err := s.CreateUser(ctx, "+15556628702")
	if err != nil {
		t.Fatalf("create reader: %v", err)
	}
	f := publicChannelFixture{s: s, dsn: dsn, creator: creator, reader: reader}
	f.channel = f.publicChannel(t, "leavingbyid", false)
	postID := f.text(t, f.channel.ID, creator.ID, 1, "post")
	joinChannelByInvite(t, s, f.channel, reader.ID)
	trace.hook = func() {
		if _, err := s.LeaveChannel(ctx, f.channel.ID, reader.ID); err != nil {
			t.Errorf("leave: %v", err)
		}
	}
	result, err := api.PublicChannelReadForTest(s, reader.ID, f.reads(f.channel.ID, postID)["getMessages"], nil)
	if err != nil {
		t.Fatalf("getMessages: %v", err)
	}
	page := channelMessagesResult(t, result)
	if ids := channelMessageIDs(t, page.Messages); !slices.Equal(ids, []int{postID}) {
		t.Errorf("ids = %v, want [%d]", ids, postID)
	}
	if channel, ok := page.Chats[0].(*tg.Channel); !ok || !channel.Left {
		t.Errorf("chat = %#v, want the public view", page.Chats[0])
	}
}

type capturedQuery struct {
	name string
	sql  string
	args []any
}

func (c *capturedQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "-- name: "+c.name+" ") {
		c.sql, c.args = data.SQL, append([]any(nil), data.Args...)
	}
	return ctx
}

func (*capturedQuery) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type participantPlan struct {
	Relation string            `json:"Relation Name"`
	Rows     float64           `json:"Actual Rows"`
	Loops    float64           `json:"Actual Loops"`
	Plans    []participantPlan `json:"Plans"`
}

func (p participantPlan) participantRows() float64 {
	var rows float64
	if p.Relation == "channel_participants" {
		rows = p.Rows * p.Loops
	}
	for _, child := range p.Plans {
		rows += child.participantRows()
	}
	return rows
}

// Every public read starts here, down to an empty difference poll, so it must
// not read the channel's members to count them.
func TestPublicChannelAccessDoesNotReadTheMembers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	captured := &capturedQuery{name: "PublicChannelForReader"}
	s, dsn := openStoreDSNWithOptions(t, store.WithQueryTracer(captured))
	creator, err := s.CreateUser(ctx, "+15556628801")
	if err != nil {
		t.Fatalf("create creator: %v", err)
	}
	reader, err := s.CreateUser(ctx, "+15556628802")
	if err != nil {
		t.Fatalf("create reader: %v", err)
	}
	f := publicChannelFixture{s: s, dsn: dsn, creator: creator, reader: reader}
	f.channel = f.publicChannel(t, "manymembers", false)
	for i := range 5 {
		member, err := s.CreateUser(ctx, fmt.Sprintf("+1555662881%d", i))
		if err != nil {
			t.Fatalf("create member: %v", err)
		}
		joinChannelByInvite(t, s, f.channel, member.ID)
	}
	read, err := s.PublicChannel(ctx, f.channel.ID, reader.ID)
	if err != nil {
		t.Fatalf("public channel: %v", err)
	}
	if read.Participants != 6 {
		t.Errorf("participants = %d, want 6", read.Participants)
	}

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() {
		if err := conn.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	}()
	var raw []byte
	if err := conn.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+captured.sql, captured.args...).Scan(&raw); err != nil {
		t.Fatalf("explain: %v", err)
	}
	var plans []struct {
		Plan participantPlan `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
		t.Fatalf("decode plan: %v", err)
	}
	if rows := plans[0].Plan.participantRows(); rows != 0 {
		t.Errorf("access check read %v participant rows of 6 members: %s", rows, raw)
	}
}

// Leaving removes the participant row, so a former member reads like anyone who
// never joined and leaves nothing more behind.
func TestPublicChannelFormerMemberReadsAsNonMember(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPublicChannelFixture(t, "291", false)
	postID := f.text(t, f.channel.ID, f.creator.ID, 1, "post")
	never := f
	var err error
	if never.reader, err = f.s.CreateUser(ctx, "+1555662919"); err != nil {
		t.Fatalf("create never-joined account: %v", err)
	}
	joinChannelByInvite(t, f.s, f.channel, f.reader.ID)
	if left, err := f.s.LeaveChannel(ctx, f.channel.ID, f.reader.ID); err != nil || !left {
		t.Fatalf("leave: left=%v err=%v", left, err)
	}
	before := readerRows(t, f.dsn, f.channel.ID, f.reader.ID)

	answers := func(who publicChannelFixture) map[string]string {
		t.Helper()
		out := map[string]string{}
		for name, req := range who.reads(f.channel.ID, postID) {
			var result bin.Encoder
			var err error
			if settings, ok := req.(*tg.MessagesGetPeerSettingsRequest); ok {
				result, err = api.GetPeerSettingsForTest(who.s, who.reader.ID, settings)
			} else {
				result, err = api.PublicChannelReadForTest(who.s, who.reader.ID, req, nil)
			}
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			var chats []tg.ChatClass
			var messages []tg.MessageClass
			var users []tg.UserClass
			switch r := result.(type) {
			case *tg.MessagesChannelMessages:
				chats, messages, users = r.Chats, r.Messages, r.Users
			case *tg.UpdatesChannelDifference:
				chats, messages, users = r.Chats, r.NewMessages, r.Users
			case *tg.MessagesPeerSettings:
				chats, users = r.Chats, r.Users
			default:
				t.Fatalf("%s = %T", name, result)
			}
			channel, ok := chats[0].(*tg.Channel)
			if !ok {
				t.Fatalf("%s chat = %T", name, chats[0])
			}
			out[name] = fmt.Sprintf("left=%v posts=%v users=%d", channel.Left, channelMessageIDs(t, messages), len(users))
		}
		return out
	}
	if former, stranger := answers(f), answers(never); !maps.Equal(former, stranger) {
		t.Errorf("former member got %v, a never-joined account %v", former, stranger)
	}

	after := readerRows(t, f.dsn, f.channel.ID, f.reader.ID)
	if after != before || after.participants != 0 || after.dialogs != 0 {
		t.Errorf("rows after reading = %+v, before = %+v", after, before)
	}
}

type channelReaderRows struct {
	participants, dialogs, readStates, readMaxID int
}

func readerRows(t *testing.T, dsn string, channelID, userID int64) channelReaderRows {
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
	var rows channelReaderRows
	if err := conn.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM channel_participants WHERE channel_id = $1 AND user_id = $2),
		(SELECT count(*) FROM dialogs WHERE peer_id = $1 AND owner_id = $2),
		(SELECT count(*) FROM channel_read_state WHERE channel_id = $1 AND user_id = $2),
		(SELECT coalesce(max(read_max_id), 0) FROM channel_read_state WHERE channel_id = $1 AND user_id = $2)`,
		channelID, userID,
	).Scan(&rows.participants, &rows.dialogs, &rows.readStates, &rows.readMaxID); err != nil {
		t.Fatalf("count reader rows: %v", err)
	}
	return rows
}

// A poll post that expires between two statements of one read is shown without
// its poll, as to a member, instead of failing the whole read.
func TestPublicChannelPollExpiringDuringRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	trace := &beforeQuery{name: "PollsByChannelMessages"}
	s, dsn := openStoreDSNWithOptions(t, store.WithQueryTracer(trace))
	creator, err := s.CreateUser(ctx, "+15556628301")
	if err != nil {
		t.Fatalf("create creator: %v", err)
	}
	reader, err := s.CreateUser(ctx, "+15556628302")
	if err != nil {
		t.Fatalf("create reader: %v", err)
	}
	f := publicChannelFixture{s: s, dsn: dsn, creator: creator, reader: reader}
	f.channel = f.publicChannel(t, "publicexpiringpoll", false)
	post, poll, _, _, err := s.PostChannelPollAs(ctx, f.channel.ID, creator.ID, 1, "poll", store.PollDraft{
		Question: []byte("Which?"),
		Answers:  []store.PollAnswer{{Option: []byte("a"), Text: []byte("A")}, {Option: []byte("b"), Text: []byte("B")}},
	}, 0, store.QuoteRequest{})
	if err != nil || poll.ID == 0 {
		t.Fatalf("post poll %d: %v", poll.ID, err)
	}
	postID := int(post.LocalID)

	for _, name := range []string{"getHistory", "getMessages", "getChannelDifference"} {
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		var expiresAt time.Time
		err = conn.QueryRow(ctx,
			`UPDATE channel_messages SET ttl_period = 86400, expires_at = clock_timestamp() + interval '3 seconds'
			 WHERE channel_id = $1 AND local_id = $2 RETURNING expires_at`,
			f.channel.ID, post.LocalID,
		).Scan(&expiresAt)
		if closeErr := conn.Close(ctx); err != nil || closeErr != nil {
			t.Fatalf("%s: set expiry: %v, %v", name, err, closeErr)
		}
		expired := false
		trace.hook = func() {
			expired = true
			time.Sleep(time.Until(expiresAt) + 500*time.Millisecond)
		}
		result, err := api.PublicChannelReadForTest(s, reader.ID, f.reads(f.channel.ID, postID)[name], nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !expired {
			t.Fatalf("%s: the post was not read before it expired", name)
		}
		var messages []tg.MessageClass
		switch r := result.(type) {
		case *tg.MessagesChannelMessages:
			messages = r.Messages
		case *tg.UpdatesChannelDifference:
			messages = r.NewMessages
		default:
			t.Fatalf("%s = %T", name, result)
		}
		found := false
		for _, class := range messages {
			if message, ok := class.(*tg.Message); ok && message.ID == postID {
				found = true
				if message.Media != nil {
					t.Errorf("%s: expired poll still attached: %T", name, message.Media)
				}
			}
		}
		if !found {
			t.Errorf("%s: the post is missing", name)
		}
	}
}

type statementCounter struct{ statements atomic.Int64 }

func (c *statementCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.statements.Add(1)
	return ctx
}

func (*statementCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A non-member's read has no rate limit, so its statement count must not grow
// with the number of polls on the page.
func TestPublicChannelPollStatementsDoNotGrowWithPolls(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	counter := &statementCounter{}
	s, dsn := openStoreDSNWithOptions(t, store.WithQueryTracer(counter))
	creator, err := s.CreateUser(ctx, "+15556628401")
	if err != nil {
		t.Fatalf("create creator: %v", err)
	}
	reader, err := s.CreateUser(ctx, "+15556628402")
	if err != nil {
		t.Fatalf("create reader: %v", err)
	}
	f := publicChannelFixture{s: s, dsn: dsn, creator: creator, reader: reader}

	statements := func(username string, polls int) map[string]int64 {
		t.Helper()
		f.channel = f.publicChannel(t, username, false)
		for i := range polls {
			if _, _, _, _, err := s.PostChannelPollAs(ctx, f.channel.ID, creator.ID, int64(polls*100+i), "poll", store.PollDraft{
				Question: []byte("Which?"),
				Answers:  []store.PollAnswer{{Option: []byte("a"), Text: []byte("A")}, {Option: []byte("b"), Text: []byte("B")}},
			}, 0, store.QuoteRequest{}); err != nil {
				t.Fatalf("post poll: %v", err)
			}
		}
		counts := map[string]int64{}
		for name, req := range f.reads(f.channel.ID, 2) {
			if name == "getPeerSettings" || name == "getMessages" {
				continue
			}
			counter.statements.Store(0)
			result, err := api.PublicChannelReadForTest(s, reader.ID, req, nil)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			counts[name] = counter.statements.Load()
			var messages []tg.MessageClass
			switch r := result.(type) {
			case *tg.MessagesChannelMessages:
				messages = r.Messages
			case *tg.UpdatesChannelDifference:
				messages = r.NewMessages
			}
			shown := 0
			for _, class := range messages {
				if message, ok := class.(*tg.Message); ok {
					if _, ok := message.Media.(*tg.MessageMediaPoll); ok {
						shown++
					}
				}
			}
			if shown == 0 || (name == "getHistory" && shown != polls) {
				t.Fatalf("%s showed %d of %d polls", name, shown, polls)
			}
		}
		return counts
	}

	one, many := statements("publiconepoll", 1), statements("publicmanypolls", 9)
	t.Logf("statements with 1 poll %v, with 9 polls %v", one, many)
	if !maps.Equal(one, many) {
		t.Errorf("statements grow with polls: %v with 1, %v with 9", one, many)
	}
}

type reactionQueryCounter struct{ queries atomic.Int64 }

func (c *reactionQueryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	for _, name := range []string{"ChannelReactionCountsByMessageIDs", "ChannelOwnReactionsByMessageIDs"} {
		if strings.Contains(data.SQL, "-- name: "+name+" ") {
			c.queries.Add(1)
		}
	}
	return ctx
}

func (*reactionQueryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Every read that returns a post counts its reactions once. A non-member polls
// the difference every few seconds with no rate limit, so a poll that has no
// new events must count nothing.
func TestPublicChannelReactionsAreCountedOnlyForReturnedPosts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	counter := &reactionQueryCounter{}
	s, dsn := openStoreDSNWithOptions(t, store.WithQueryTracer(counter))
	creator, err := s.CreateUser(ctx, "+15556628901")
	if err != nil {
		t.Fatalf("create creator: %v", err)
	}
	reader, err := s.CreateUser(ctx, "+15556628902")
	if err != nil {
		t.Fatalf("create reader: %v", err)
	}
	f := publicChannelFixture{s: s, dsn: dsn, creator: creator, reader: reader}
	f.channel = f.publicChannel(t, "publicreactionreads", false)
	postID := f.text(t, f.channel.ID, creator.ID, 1, "post")

	want := map[string]int64{"getHistory": 2, "getMessages": 2, "getChannelDifference": 2}
	got := map[string]int64{}
	for name, req := range f.reads(f.channel.ID, postID) {
		if name == "getPeerSettings" {
			continue
		}
		counter.queries.Store(0)
		result, err := api.PublicChannelReadForTest(s, reader.ID, req, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got[name] = counter.queries.Load()
		var messages []tg.MessageClass
		switch r := result.(type) {
		case *tg.MessagesChannelMessages:
			messages = r.Messages
		case *tg.UpdatesChannelDifference:
			messages = r.NewMessages
		}
		if ids := channelMessageIDs(t, messages); !slices.Contains(ids, postID) {
			t.Fatalf("%s returned posts %v, want %d", name, ids, postID)
		}
	}
	if !maps.Equal(got, want) {
		t.Errorf("reaction queries = %v, want %v", got, want)
	}

	head, err := s.ChannelState(ctx, f.channel.ID)
	if err != nil {
		t.Fatalf("channel state: %v", err)
	}
	counter.queries.Store(0)
	if _, err = api.PublicChannelReadForTest(s, reader.ID, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: api.InputChannel(reader.ID, f.channel.ID),
		Filter:  &tg.ChannelMessagesFilterEmpty{}, Pts: head, Limit: 10,
	}, nil); err != nil {
		t.Fatalf("difference at the head: %v", err)
	}
	if polled := counter.queries.Load(); polled != 0 {
		t.Errorf("a difference with no new events ran %d reaction queries, want none", polled)
	}
}
