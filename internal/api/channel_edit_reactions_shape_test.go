package api_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/store"
)

// postedChannelMessage returns the post the one new-post update among updates carries.
func postedChannelMessage(t *testing.T, updates []tg.UpdateClass) *tg.Message {
	t.Helper()
	for _, update := range updates {
		if u, ok := update.(*tg.UpdateNewChannelMessage); ok {
			if message, ok := u.Message.(*tg.Message); ok {
				return message
			}
		}
	}
	t.Fatalf("no updateNewChannelMessage in %#v", updates)
	return nil
}

func sameReactions(t *testing.T, name string, posted, edited *tg.Message) {
	t.Helper()
	before, hadBefore := posted.GetReactions()
	after, hasAfter := edited.GetReactions()
	if !hadBefore || !hasAfter || !reflect.DeepEqual(before, after) {
		t.Errorf("%s reactions: new post = %v (%+v), edit = %v (%+v)", name, hadBefore, before, hasAfter, after)
	}
}

// requireEmptyReactions fails unless message carries a reactions list with
// nothing in it.
func requireEmptyReactions(t *testing.T, name string, message *tg.Message) {
	t.Helper()
	if reactions, ok := message.GetReactions(); !ok || len(reactions.Results) != 0 {
		t.Errorf("%s reactions = %v (%+v), want an empty list", name, ok, reactions)
	}
}

// historyPost returns the post with id as userID reads it in the channel history.
func historyPost(t *testing.T, f channelEditFixture, userID int64, id int) *tg.Message {
	t.Helper()
	enc, err := api.GetHistoryForTest(f.s, userID, &tg.MessagesGetHistoryRequest{
		Peer: api.InputPeerChannel(userID, f.channel.ID), Limit: 10,
	})
	if err != nil {
		t.Fatalf("get history: %v", err)
	}
	history, ok := enc.(*tg.MessagesChannelMessages)
	if !ok {
		t.Fatalf("history = %T", enc)
	}
	for _, m := range history.Messages {
		if message, ok := m.(*tg.Message); ok && message.ID == id {
			return message
		}
	}
	t.Fatalf("history has no post %d: %#v", id, history.Messages)
	return nil
}

// postedInDifference returns the one new post userID's difference after pts holds.
func postedInDifference(t *testing.T, s *store.Store, userID, channelID int64, pts int) *tg.Message {
	t.Helper()
	enc, err := api.GetChannelDifferenceForTest(s, userID, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: api.InputChannel(userID, channelID),
		Filter:  &tg.ChannelMessagesFilterEmpty{}, Pts: pts, Limit: 100,
	})
	if err != nil {
		t.Fatalf("get channel difference: %v", err)
	}
	difference, ok := enc.(*tg.UpdatesChannelDifference)
	if !ok || len(difference.NewMessages) != 1 {
		t.Fatalf("difference = %#v, want one new post", enc)
	}
	message, ok := difference.NewMessages[0].(*tg.Message)
	if !ok {
		t.Fatalf("new post = %T, want *tg.Message", difference.NewMessages[0])
	}
	return message
}

// An open app keeps the post as the new-post update delivered it. teagram-web
// reads a difference in message.reactions as a reactions-only change and does
// not redraw the text, so a post without reactions must have the same reactions
// shape in the update that announces it and in the update that edits it.
func TestEditChannelPostReactionsShapeMatchesNewPost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		megagroup bool
	}{{"broadcast", false}, {"supergroup", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newChannelEditFixture(t, tc.megagroup, "edit-reactions-shape-"+tc.name)
			pts := f.state(t)
			enc, err := api.SendMessageForTest(f.s, f.creator.ID, &tg.MessagesSendMessageRequest{
				Peer: api.InputPeerChannel(f.creator.ID, f.channel.ID), Message: "Helo", RandomID: 5916,
			})
			if err != nil {
				t.Fatalf("send: %v", err)
			}
			reply, ok := enc.(*tg.Updates)
			if !ok {
				t.Fatalf("send reply = %T, want *tg.Updates", enc)
			}
			sent := postedChannelMessage(t, reply.Updates)
			received := postedInDifference(t, f.s, f.member.ID, f.channel.ID, pts)
			pts = f.state(t)
			updates, err := f.edit(f.creator.ID, int64(sent.ID), "Hello")
			if err != nil {
				t.Fatalf("edit: %v", err)
			}
			_, edited := editedChannelMessage(t, updates.Updates)
			sameReactions(t, "author", sent, edited)
			_, delivered := editedChannelMessage(t, f.difference(t, f.member.ID, pts))
			sameReactions(t, "member", received, delivered)
			for name, message := range map[string]*tg.Message{
				"sent": sent, "received": received, "edit reply": edited, "delivered edit": delivered,
				"history": historyPost(t, f, f.member.ID, sent.ID),
			} {
				requireEmptyReactions(t, name, message)
			}
		})
	}
}

// A member who was away is given the post as new after others reacted to it: the
// list is empty only for a post nobody reacted to.
func TestChannelDifferenceNewPostCarriesItsReactions(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, true, "new_post_reactions")
	pts := f.state(t)
	post := f.post(t, f.creator.ID, "Helo", 5649018)
	if _, err := f.s.SetChannelMessageReaction(context.Background(), f.channel.ID, f.admin.ID, post.LocalID, "👍"); err != nil {
		t.Fatalf("react: %v", err)
	}
	reactions, ok := postedInDifference(t, f.s, f.member.ID, f.channel.ID, pts).GetReactions()
	if !ok || len(reactions.Results) != 1 || reactions.Results[0].Count != 1 {
		t.Fatalf("new post reactions = %v (%+v), want the one reaction", ok, reactions)
	}
}

// A reader who never joined a public supergroup is offered no list of who
// reacted, on the new post as on its edit.
func TestEditChannelPostReactionsShapeForPublicReader(t *testing.T) {
	t.Parallel()
	f := newPublicChannelFixture(t, "4902", true)
	state := func() int {
		pts, err := f.s.ChannelState(context.Background(), f.channel.ID)
		if err != nil {
			t.Fatalf("channel state: %v", err)
		}
		return pts
	}
	before := state()
	localID := f.text(t, f.channel.ID, f.creator.ID, 5649017, "Helo")
	if _, err := f.s.SetChannelMessageReaction(context.Background(), f.channel.ID, f.creator.ID, int64(localID), "👍"); err != nil {
		t.Fatalf("react: %v", err)
	}
	posted := postedInDifference(t, f.s, f.reader.ID, f.channel.ID, before)
	if reactions, ok := posted.GetReactions(); !ok || len(reactions.Results) != 1 || reactions.CanSeeList {
		t.Fatalf("new post reactions = %v (%+v), want the one reaction and no list", ok, reactions)
	}
	before = state()
	req := &tg.MessagesEditMessageRequest{Peer: api.InputPeerChannel(f.creator.ID, f.channel.ID), ID: localID}
	req.SetMessage("Hello")
	if _, err := api.EditMessageForTest(f.s, f.creator.ID, req); err != nil {
		t.Fatalf("edit: %v", err)
	}
	enc, err := api.GetChannelDifferenceForTest(f.s, f.reader.ID, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: api.InputChannel(f.reader.ID, f.channel.ID),
		Filter:  &tg.ChannelMessagesFilterEmpty{}, Pts: before, Limit: 100,
	})
	if err != nil {
		t.Fatalf("public difference: %v", err)
	}
	difference, ok := enc.(*tg.UpdatesChannelDifference)
	if !ok {
		t.Fatalf("difference = %T", enc)
	}
	_, edited := editedChannelMessage(t, difference.OtherUpdates)
	sameReactions(t, "public reader", posted, edited)
}

// The top post of a dialog list and a global search hit are what an open app
// holds for a chat it has not opened, so they carry what an edit will.
func TestChannelTopAndSearchPostsCarryTheirReactions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newChannelEditFixture(t, true, "top_post_reactions")
	post := f.post(t, f.creator.ID, "shapeword", 5649019)
	// A second channel whose top post has the same message id, to show that
	// each post gets its own reactions and no other channel's.
	other, err := f.s.CreateChannel(ctx, f.member.ID, "Other channel", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	otherPost, _, _, err := f.s.PostChannelMessage(ctx, other.ID, f.member.ID, "shapeword", 5649020, nil, 0)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	if otherPost.LocalID != post.LocalID {
		t.Fatalf("post ids = %d and %d, want equal", post.LocalID, otherPost.LocalID)
	}
	for _, r := range []struct {
		userID, channelID int64
		emoji             string
	}{{f.member.ID, f.channel.ID, "👍"}, {f.admin.ID, f.channel.ID, "❤"}, {f.member.ID, other.ID, "🔥"}} {
		if _, err = f.s.SetChannelMessageReaction(ctx, r.channelID, r.userID, post.LocalID, r.emoji); err != nil {
			t.Fatalf("react: %v", err)
		}
	}

	topPosts := func(name string, messages []tg.MessageClass) map[int64]*tg.Message {
		t.Helper()
		byChannel := map[int64]*tg.Message{}
		for _, m := range messages {
			if message, ok := m.(*tg.Message); ok {
				if peer, ok := message.PeerID.(*tg.PeerChannel); ok {
					byChannel[peer.ChannelID] = message
				}
			}
		}
		if byChannel[f.channel.ID] == nil || byChannel[other.ID] == nil {
			t.Fatalf("%s: posts = %#v, want one of each channel", name, messages)
		}
		return byChannel
	}
	enc, err := api.GetDialogsForTest(f.s, f.member.ID)
	if err != nil {
		t.Fatalf("get dialogs: %v", err)
	}
	dialogs, ok := enc.(*tg.MessagesDialogs)
	if !ok {
		t.Fatalf("dialogs = %T", enc)
	}
	enc, err = api.GetPeerDialogsForTest(f.s, f.member.ID, &tg.MessagesGetPeerDialogsRequest{Peers: []tg.InputDialogPeerClass{
		&tg.InputDialogPeer{Peer: api.InputPeerChannel(f.member.ID, f.channel.ID)},
		&tg.InputDialogPeer{Peer: api.InputPeerChannel(f.member.ID, other.ID)},
	}})
	if err != nil {
		t.Fatalf("get peer dialogs: %v", err)
	}
	peerDialogs, ok := enc.(*tg.MessagesPeerDialogs)
	if !ok {
		t.Fatalf("peer dialogs = %T", enc)
	}
	enc, err = api.SearchGlobalForTest(f.s, f.member.ID, &tg.MessagesSearchGlobalRequest{
		Q: "shapeword", Filter: &tg.InputMessagesFilterEmpty{}, OffsetPeer: &tg.InputPeerEmpty{}, Limit: 10,
	})
	if err != nil {
		t.Fatalf("search global: %v", err)
	}
	found := globalSlice(t, enc)
	shown := map[string]map[int64]*tg.Message{
		"getDialogs":     topPosts("getDialogs", dialogs.Messages),
		"getPeerDialogs": topPosts("getPeerDialogs", peerDialogs.Messages),
		"searchGlobal":   topPosts("searchGlobal", found.Messages),
	}

	pts := f.state(t)
	if _, err = f.edit(f.creator.ID, post.LocalID, "shapeword edited"); err != nil {
		t.Fatalf("edit: %v", err)
	}
	_, edited := editedChannelMessage(t, f.difference(t, f.member.ID, pts))
	for name, byChannel := range shown {
		sameReactions(t, name, byChannel[f.channel.ID], edited)
		reactions, ok := byChannel[other.ID].GetReactions()
		if !ok || len(reactions.Results) != 1 || reactions.CanSeeList {
			t.Errorf("%s other channel reactions = %v (%+v), want its own one and no list", name, ok, reactions)
			continue
		}
		if _, chosen := reactions.Results[0].GetChosenOrder(); !chosen {
			t.Errorf("%s other channel reaction is not marked as the viewer's", name)
		}
	}
}

// postsInReply returns the posts the new-post updates of a send reply carry.
func postsInReply(t *testing.T, enc bin.Encoder) []*tg.Message {
	t.Helper()
	updates, ok := enc.(*tg.Updates)
	if !ok {
		t.Fatalf("send reply = %T, want *tg.Updates", enc)
	}
	var posts []*tg.Message
	for _, update := range updates.Updates {
		if u, ok := update.(*tg.UpdateNewChannelMessage); ok {
			if message, ok := u.Message.(*tg.Message); ok {
				posts = append(posts, message)
			}
		}
	}
	return posts
}

// A send whose reply was lost is sent again, by when others may have reacted:
// the reply replaces the post in the sender's app, so it carries the reactions.
func TestRetriedChannelSendRepliesCarryReactions(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, true, "retry_reactions")
	retryChannelSends(t, f, f.creator.ID, nil, 1)
}

// A sender who left and rejoined a supergroup with hidden history cannot read
// their earlier posts, so a retry must not show them who reacted since.
func TestRetriedChannelSendRepliesHideReactionsBelowTheHistoryFloor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newChannelEditFixture(t, true, "retry_reactions_rejoin")
	if _, _, _, err := f.s.SetChannelPreHistoryHidden(ctx, f.channel.ID, f.creator.ID, true); err != nil {
		t.Fatalf("hide earlier history: %v", err)
	}
	retryChannelSends(t, f, f.member.ID, func() {
		if _, err := f.s.LeaveChannel(ctx, f.channel.ID, f.member.ID); err != nil {
			t.Fatalf("leave: %v", err)
		}
		joinChannelByInvite(t, f.s, f.channel, f.member.ID)
	}, 0)
}

// retryChannelSends sends each kind of post as senderID, runs between, has the
// admin react, and sends it again. Each replayed post must carry want reactions.
func retryChannelSends(t *testing.T, f channelEditFixture, senderID int64, between func(), want int) {
	t.Helper()
	ctx := context.Background()
	blobs := newBlobs(t)
	peer := api.InputPeerChannel(senderID, f.channel.ID)
	sendMedia := func(media tg.InputMediaClass, randomID int64) func() (bin.Encoder, error) {
		req := &tg.MessagesSendMediaRequest{Peer: peer, Media: media, RandomID: randomID}
		return func() (bin.Encoder, error) {
			return api.SendMediaForTest(f.s, senderID, blobs, api.TestMaxUserStorageBytes, req)
		}
	}
	albumItem := func(fileID int64) tg.InputSingleMedia {
		t.Helper()
		body := jpegPhotoPayload(t, 32, 32)
		saveParts(t, f.s, senderID, fileID, body)
		uploaded, err := api.UploadMediaForTest(f.s, senderID, blobs, &tg.MessagesUploadMediaRequest{
			Peer: peer, Media: uploadedPhoto(fileID, 1, "album.jpg", jpegPhotoMD5(body)),
		})
		if err != nil {
			t.Fatalf("upload album photo: %v", err)
		}
		media, ok := uploaded.(*tg.MessageMediaPhoto)
		if !ok {
			t.Fatalf("upload reply = %T", uploaded)
		}
		photo, ok := media.Photo.(*tg.Photo)
		if !ok {
			t.Fatalf("uploaded photo = %T", media.Photo)
		}
		return tg.InputSingleMedia{
			RandomID: fileID, Media: &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: photo.ID, AccessHash: photo.AccessHash}},
		}
	}
	photoBody := jpegPhotoPayload(t, 32, 32)
	saveParts(t, f.s, senderID, 5649101, photoBody)
	album := &tg.MessagesSendMultiMediaRequest{
		Peer: peer, MultiMedia: []tg.InputSingleMedia{albumItem(5649102), albumItem(5649103)},
	}
	text := &tg.MessagesSendMessageRequest{Peer: peer, Message: "retried", RandomID: 5649104}
	saved := &tg.MessagesSendMessageRequest{Peer: &tg.InputPeerSelf{}, Message: "forwarded", RandomID: 5649107}
	if _, err := api.SendMessageForTest(f.s, senderID, saved); err != nil {
		t.Fatalf("save the source: %v", err)
	}
	forward := &tg.MessagesForwardMessagesRequest{
		FromPeer: &tg.InputPeerSelf{}, ToPeer: peer, RandomID: []int64{5649108},
		ID: []int{oldestFirstHistory(t, f.s, senderID, &tg.InputPeerSelf{})[0].ID},
	}

	for _, tc := range []struct {
		name  string
		posts int
		send  func() (bin.Encoder, error)
	}{
		{"text", 1, func() (bin.Encoder, error) { return api.SendMessageForTest(f.s, senderID, text) }},
		{"photo", 1, sendMedia(uploadedPhoto(5649101, 1, "photo.jpg", jpegPhotoMD5(photoBody)), 5649105)},
		{"album", 2, func() (bin.Encoder, error) {
			return api.SendMultiMediaForTestWithDemoGeneralChat(f.s, senderID, album)
		}},
		{"poll", 1, sendMedia(fixedPollMedia("Retry?", "A", "B"), 5649106)},
		{"forward", 1, func() (bin.Encoder, error) { return api.ForwardMessagesForTest(f.s, senderID, forward) }},
	} {
		enc, err := tc.send()
		if err != nil {
			t.Fatalf("%s send: %v", tc.name, err)
		}
		sent := postsInReply(t, enc)
		if len(sent) != tc.posts {
			t.Fatalf("%s reply has %d posts, want %d", tc.name, len(sent), tc.posts)
		}
		if between != nil {
			between()
		}
		for _, post := range sent {
			if _, err = f.s.SetChannelMessageReaction(ctx, f.channel.ID, f.admin.ID, int64(post.ID), "👍"); err != nil {
				t.Fatalf("%s react: %v", tc.name, err)
			}
		}
		enc, err = tc.send()
		if err != nil {
			t.Fatalf("%s retry: %v", tc.name, err)
		}
		retried := postsInReply(t, enc)
		if len(retried) != tc.posts {
			t.Fatalf("%s retry has %d posts, want %d", tc.name, len(retried), tc.posts)
		}
		for i, post := range retried {
			reactions, ok := post.GetReactions()
			if post.ID != sent[i].ID || !ok || len(reactions.Results) != want || !reactions.CanSeeList {
				t.Errorf("%s retry post %d reactions = %v (%+v), want %d for post %d",
					tc.name, post.ID, ok, reactions, want, sent[i].ID)
			}
		}
	}
}

// The hits are read before their reactions, so a viewer banned in between gets
// none of what was added since.
func TestSearchGlobalHidesReactionsFromAViewerBannedDuringTheSearch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newChannelEditFixture(t, true, "search_reactions_ban")
	post := f.post(t, f.creator.ID, "shapeword", 5649201)

	enc, err := api.SearchGlobalForTestWithAfterRostersHook(f.s, f.member.ID, &tg.MessagesSearchGlobalRequest{
		Q: "shapeword", Filter: &tg.InputMessagesFilterEmpty{}, OffsetPeer: &tg.InputPeerEmpty{}, Limit: 10,
	}, func() {
		if err := f.s.SetChannelBan(ctx, f.channel.ID, f.creator.ID, f.member.ID, nil, true); err != nil {
			t.Errorf("ban: %v", err)
		}
		if _, err := f.s.SetChannelMessageReaction(ctx, f.channel.ID, f.admin.ID, post.LocalID, "👍"); err != nil {
			t.Errorf("react: %v", err)
		}
	})
	if err != nil {
		t.Fatalf("search global: %v", err)
	}
	found := globalSlice(t, enc)
	if len(found.Messages) != 1 {
		t.Fatalf("search hits = %d, want the post read before the ban", len(found.Messages))
	}
	message, ok := found.Messages[0].(*tg.Message)
	if !ok {
		t.Fatalf("hit = %T, want *tg.Message", found.Messages[0])
	}
	requireEmptyReactions(t, "banned viewer", message)
}

// A saved poll close is not reported as failed, and reaches subscribers, when
// its reply cannot be built.
func TestCloseChannelPollSucceedsWhenItsReplyCannotBeBuilt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newChannelEditFixture(t, false, "poll_close_no_reply")
	enc, err := api.SendMediaForTest(f.s, f.creator.ID, newBlobs(t), api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: api.InputPeerChannel(f.creator.ID, f.channel.ID), Media: fixedPollMedia("Close?", "A", "B"), RandomID: 5649202,
	})
	if err != nil {
		t.Fatalf("send poll: %v", err)
	}
	post := channelMessageFromSendResult(t, enc)
	before := f.state(t)

	observer, err := pgx.Connect(ctx, f.dsn)
	if err != nil {
		t.Fatalf("connect observer: %v", err)
	}
	t.Cleanup(func() {
		if err := observer.Close(ctx); err != nil {
			t.Errorf("close observer: %v", err)
		}
	})
	// Only the reaction read needs this table, so it alone fails.
	if _, err = observer.Exec(ctx, "ALTER TABLE channel_message_reactions RENAME TO channel_message_reactions_away"); err != nil {
		t.Fatalf("break the reaction read: %v", err)
	}
	if _, err = observer.Exec(ctx, "LISTEN "+store.ChannelPost); err != nil {
		t.Fatalf("listen: %v", err)
	}

	closed := fixedPollMedia("ignored", "ignored A", "ignored B")
	closed.Poll.SetClosed(true)
	enc, err = api.EditMessageForTest(f.s, f.creator.ID, &tg.MessagesEditMessageRequest{
		Peer: api.InputPeerChannel(f.creator.ID, f.channel.ID), ID: post.ID, Media: closed,
	})
	if err != nil {
		t.Fatalf("close poll: %v", err)
	}
	if reply, ok := enc.(*tg.Updates); !ok || len(reply.Updates) != 0 {
		t.Fatalf("reply = %#v, want empty updates", enc)
	}
	if got := f.state(t); got != before+1 {
		t.Fatalf("channel pts = %d, want the close at %d", got, before+1)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	notification, err := observer.WaitForNotification(waitCtx)
	if err != nil {
		t.Fatalf("wait for the channel post notification: %v", err)
	}
	if want := store.ChannelPostBatchPayload(f.channel.ID, before); notification.Payload != want {
		t.Fatalf("notification = %q, want %q", notification.Payload, want)
	}
}
