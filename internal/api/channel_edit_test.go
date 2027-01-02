package api_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/demo"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

type channelEditFixture struct {
	s                           *store.Store
	dsn                         string
	creator, admin, member, out store.User
	channel                     store.Channel
}

// newChannelEditFixture is one channel or supergroup with its creator, one
// admin, one ordinary member and an account that never joined.
func newChannelEditFixture(t *testing.T, megagroup bool, applicationName string) channelEditFixture {
	t.Helper()
	ctx := context.Background()
	dsn := pgtest.DSN(t)
	s := openStoreWithApplicationName(t, dsn, applicationName)
	users := make([]store.User, 4)
	for i, phone := range []string{"+15556490001", "+15556490002", "+15556490003", "+15556490004"} {
		user, err := s.CreateUser(ctx, phone)
		if err != nil {
			t.Fatalf("create user %s: %v", phone, err)
		}
		users[i] = user
	}
	channel, err := s.CreateChannel(ctx, users[0].ID, "Edited channel", "", megagroup)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	joinChannelByInvite(t, s, channel, users[1].ID)
	joinChannelByInvite(t, s, channel, users[2].ID)
	if err = s.SetChannelRole(ctx, channel.ID, users[0].ID, users[1].ID, 1); err != nil {
		t.Fatalf("promote admin: %v", err)
	}
	return channelEditFixture{s: s, dsn: dsn, creator: users[0], admin: users[1], member: users[2], out: users[3], channel: channel}
}

func (f channelEditFixture) post(t *testing.T, fromID int64, text string, randomID int64) store.ChannelMessage {
	t.Helper()
	post, _, duplicate, err := f.s.PostChannelMessage(context.Background(), f.channel.ID, fromID, text, randomID, nil, 0)
	if err != nil || duplicate {
		t.Fatalf("post %q: duplicate=%v err=%v", text, duplicate, err)
	}
	return post
}

func (f channelEditFixture) videoPost(t *testing.T, fromID int64, caption string, randomID int64) store.ChannelMessage {
	t.Helper()
	ctx := context.Background()
	file, err := f.s.AllocateAndCompleteFile(
		ctx, fromID, 7, "video/mp4", "clip.mp4", api.TestMaxUserStorageBytes,
		[]string{"send_videos"}, nil, func(store.File) error { return nil },
	)
	if err != nil {
		t.Fatalf("allocate video: %v", err)
	}
	fileID := file.ID
	post, _, duplicate, err := f.s.PostChannelMessage(ctx, f.channel.ID, fromID, caption, randomID, &fileID, 0)
	if err != nil || duplicate {
		t.Fatalf("post video: duplicate=%v err=%v", duplicate, err)
	}
	return post
}

func (f channelEditFixture) request(userID, localID int64, text string, entities ...tg.MessageEntityClass) *tg.MessagesEditMessageRequest {
	req := &tg.MessagesEditMessageRequest{
		Peer: api.InputPeerChannel(userID, f.channel.ID),
		ID:   int(localID),
	}
	req.SetMessage(text)
	if len(entities) > 0 {
		req.SetEntities(entities)
	}
	return req
}

func (f channelEditFixture) edit(userID, localID int64, text string, entities ...tg.MessageEntityClass) (*tg.Updates, error) {
	enc, err := api.EditMessageForTest(f.s, userID, f.request(userID, localID, text, entities...))
	if err != nil {
		return nil, err
	}
	updates, ok := enc.(*tg.Updates)
	if !ok {
		return nil, errors.New("edit reply is not *tg.Updates")
	}
	return updates, nil
}

func (f channelEditFixture) state(t *testing.T) int {
	t.Helper()
	pts, err := f.s.ChannelState(context.Background(), f.channel.ID)
	if err != nil {
		t.Fatalf("channel state: %v", err)
	}
	return pts
}

func (f channelEditFixture) stored(t *testing.T, localID int64) store.ChannelMessage {
	t.Helper()
	messages, err := f.s.ChannelMessages(context.Background(), f.channel.ID, []int64{localID})
	if err != nil {
		t.Fatalf("load post %d: %v", localID, err)
	}
	return messages[localID]
}

// difference returns the other updates userID is given for the channel after pts.
func (f channelEditFixture) difference(t *testing.T, userID int64, pts int) []tg.UpdateClass {
	t.Helper()
	enc, err := api.GetChannelDifferenceForTest(f.s, userID, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: api.InputChannel(userID, f.channel.ID),
		Filter:  &tg.ChannelMessagesFilterEmpty{}, Pts: pts, Limit: 100,
	})
	if err != nil {
		t.Fatalf("get channel difference: %v", err)
	}
	if _, empty := enc.(*tg.UpdatesChannelDifferenceEmpty); empty {
		return nil
	}
	difference, ok := enc.(*tg.UpdatesChannelDifference)
	if !ok {
		t.Fatalf("difference = %T, want *tg.UpdatesChannelDifference", enc)
	}
	return difference.OtherUpdates
}

func editedChannelMessage(t *testing.T, updates []tg.UpdateClass) (*tg.UpdateEditChannelMessage, *tg.Message) {
	t.Helper()
	if len(updates) != 1 {
		t.Fatalf("updates = %d, want one channel edit: %#v", len(updates), updates)
	}
	edit, ok := updates[0].(*tg.UpdateEditChannelMessage)
	if !ok {
		t.Fatalf("update = %T, want *tg.UpdateEditChannelMessage", updates[0])
	}
	message, ok := edit.Message.(*tg.Message)
	if !ok {
		t.Fatalf("edited message = %T, want *tg.Message", edit.Message)
	}
	return edit, message
}

func TestEditChannelPostDeliversNewText(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newChannelEditFixture(t, false, "channel_edit_deliver")
	if _, _, err := f.s.SetChannelSignatures(ctx, f.channel.ID, f.creator.ID, true); err != nil {
		t.Fatalf("turn signatures on: %v", err)
	}
	channelExec(t, ctx, f.dsn, `UPDATE users SET first_name = 'Ada' WHERE id = $1`, f.creator.ID)
	post := f.post(t, f.creator.ID, "Helo", 5649001)
	if _, err := f.s.SetChannelMessageReaction(ctx, f.channel.ID, f.member.ID, post.LocalID, "👍"); err != nil {
		t.Fatalf("react to post: %v", err)
	}
	pinned := int32(post.LocalID) //nolint:gosec // G115: a fresh channel's post id
	if _, _, err := f.s.SetChannelPinnedMessage(ctx, f.channel.ID, f.creator.ID, &pinned); err != nil {
		t.Fatalf("pin post: %v", err)
	}
	post = f.stored(t, post.LocalID)
	before := f.state(t)

	result, err := f.edit(f.admin.ID, post.LocalID, "Hello")
	if err != nil {
		t.Fatalf("admin edit: %v", err)
	}
	if after := f.state(t); after != before+1 {
		t.Fatalf("channel pts = %d, want %d", after, before+1)
	}
	if len(result.Users) != 0 {
		t.Fatalf("broadcast edit reply names users: %#v", result.Users)
	}
	offline := f.difference(t, f.member.ID, before)
	for name, updates := range map[string][]tg.UpdateClass{"reply": result.Updates, "difference": offline} {
		edit, message := editedChannelMessage(t, updates)
		if edit.Pts != before+1 || edit.PtsCount != 1 {
			t.Fatalf("%s: pts = %d/%d, want %d/1", name, edit.Pts, edit.PtsCount, before+1)
		}
		if message.Message != "Hello" || message.EditDate == 0 {
			t.Fatalf("%s: message = %q edit date %d, want edited Hello", name, message.Message, message.EditDate)
		}
		if int64(message.ID) != post.LocalID || message.Date != int(post.Date.Unix()) || !message.Post {
			t.Fatalf("%s: identity = %d at %d post=%v, want unchanged", name, message.ID, message.Date, message.Post)
		}
		if _, named := message.GetFromID(); named {
			t.Fatalf("%s: broadcast edit names a sender", name)
		}
		if author, ok := message.GetPostAuthor(); !ok || post.PostAuthor == nil || author != *post.PostAuthor {
			t.Fatalf("%s: signature = %q, want the original", name, author)
		}
		reactions, ok := message.GetReactions()
		if !ok || len(reactions.Results) != 1 || reactions.Results[0].Count != 1 {
			t.Fatalf("%s: reactions = %#v, want the post's one reaction", name, reactions)
		}
	}
	// The viewer's own reaction is marked on their copy and on nobody else's.
	_, mine := editedChannelMessage(t, offline)
	if _, chosen := mine.Reactions.Results[0].GetChosenOrder(); !chosen {
		t.Fatal("reactor's difference does not mark their reaction as chosen")
	}
	channel, ok, err := f.s.ChannelByID(ctx, f.channel.ID)
	if err != nil || !ok || channel.PinnedMessageID == nil || *channel.PinnedMessageID != pinned {
		t.Fatalf("pinned post after edit = %v err %v, want %d", channel.PinnedMessageID, err, pinned)
	}
}

func TestEditChannelPostCaptionAndFormatting(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, false, "channel_edit_caption")
	post := f.videoPost(t, f.creator.ID, "old caption", 5649002)

	result, err := f.edit(f.creator.ID, post.LocalID, "new caption", &tg.MessageEntityBold{Length: 3})
	if err != nil {
		t.Fatalf("edit caption: %v", err)
	}
	_, message := editedChannelMessage(t, result.Updates)
	if message.Message != "new caption" || len(message.Entities) != 1 {
		t.Fatalf("message = %q entities %#v, want bold new caption", message.Message, message.Entities)
	}
	if _, ok := message.Media.(*tg.MessageMediaDocument); !ok {
		t.Fatalf("media = %T, want the original document", message.Media)
	}
	before := f.state(t)
	// Formatting alone is a change.
	result, err = f.edit(f.creator.ID, post.LocalID, "new caption", &tg.MessageEntityItalic{Length: 3})
	if err != nil {
		t.Fatalf("edit formatting only: %v", err)
	}
	_, message = editedChannelMessage(t, result.Updates)
	if _, ok := message.Entities[0].(*tg.MessageEntityItalic); !ok || f.state(t) != before+1 {
		t.Fatalf("formatting edit = %#v pts %d, want italic at %d", message.Entities, f.state(t), before+1)
	}
}

func TestEditChannelPostInSupergroupNamesAuthor(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, true, "channel_edit_group_author")
	post := f.post(t, f.member.ID, "helo group", 5649003)
	before := f.state(t)

	result, err := f.edit(f.member.ID, post.LocalID, "hello group")
	if err != nil {
		t.Fatalf("author edit: %v", err)
	}
	_, message := editedChannelMessage(t, result.Updates)
	from, ok := message.FromID.(*tg.PeerUser)
	if !ok || from.UserID != f.member.ID || message.Message != "hello group" || !message.Out {
		t.Fatalf("reply message = %#v, want the author's own edited post", message)
	}
	_, message = editedChannelMessage(t, f.difference(t, f.admin.ID, before))
	if message.Message != "hello group" || message.Out {
		t.Fatalf("admin difference = %#v, want the member's edited post", message)
	}
}

func TestEditChannelPostRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name      string
		megagroup bool
		want      string
		// arrange returns the caller and the post to edit.
		arrange func(t *testing.T, f channelEditFixture) (int64, int64)
	}{
		{"subscriber", false, "MESSAGE_ID_INVALID", func(t *testing.T, f channelEditFixture) (int64, int64) {
			t.Helper()
			return f.member.ID, f.post(t, f.creator.ID, "original", 1).LocalID
		}},
		{"former admin on own post", false, "MESSAGE_ID_INVALID", func(t *testing.T, f channelEditFixture) (int64, int64) {
			t.Helper()
			post := f.post(t, f.admin.ID, "original", 1)
			if err := f.s.SetChannelRole(ctx, f.channel.ID, f.creator.ID, f.admin.ID, 0); err != nil {
				t.Fatalf("demote: %v", err)
			}
			return f.admin.ID, post.LocalID
		}},
		{"banned admin", false, "PEER_ID_INVALID", func(t *testing.T, f channelEditFixture) (int64, int64) {
			t.Helper()
			post := f.post(t, f.admin.ID, "original", 1)
			if err := f.s.SetChannelBan(ctx, f.channel.ID, f.creator.ID, f.admin.ID, nil, true); err != nil {
				t.Fatalf("ban: %v", err)
			}
			return f.admin.ID, post.LocalID
		}},
		{"banned author in supergroup", true, "PEER_ID_INVALID", func(t *testing.T, f channelEditFixture) (int64, int64) {
			t.Helper()
			post := f.post(t, f.member.ID, "original", 1)
			if err := f.s.SetChannelBan(ctx, f.channel.ID, f.creator.ID, f.member.ID, nil, true); err != nil {
				t.Fatalf("ban: %v", err)
			}
			return f.member.ID, post.LocalID
		}},
		{"author who left the supergroup", true, "PEER_ID_INVALID", func(t *testing.T, f channelEditFixture) (int64, int64) {
			t.Helper()
			post := f.post(t, f.member.ID, "original", 1)
			if _, err := f.s.LeaveChannel(ctx, f.channel.ID, f.member.ID); err != nil {
				t.Fatalf("leave: %v", err)
			}
			return f.member.ID, post.LocalID
		}},
		{"outsider", false, "PEER_ID_INVALID", func(t *testing.T, f channelEditFixture) (int64, int64) {
			t.Helper()
			return f.out.ID, f.post(t, f.creator.ID, "original", 1).LocalID
		}},
		{"missing post", false, "MESSAGE_ID_INVALID", func(_ *testing.T, f channelEditFixture) (int64, int64) {
			return f.creator.ID, 999999
		}},
		{"deleted post", false, "MESSAGE_ID_INVALID", func(t *testing.T, f channelEditFixture) (int64, int64) {
			t.Helper()
			post := f.post(t, f.creator.ID, "original", 1)
			if _, _, err := f.s.DeleteChannelMessages(ctx, f.channel.ID, f.creator.ID, []int64{post.LocalID}); err != nil {
				t.Fatalf("delete: %v", err)
			}
			return f.creator.ID, post.LocalID
		}},
		{"expired post", false, "MESSAGE_ID_INVALID", func(t *testing.T, f channelEditFixture) (int64, int64) {
			t.Helper()
			post := f.post(t, f.creator.ID, "original", 1)
			channelExec(t, ctx, f.dsn,
				`UPDATE channel_messages SET expires_at = now() - interval '1 second' WHERE channel_id = $1 AND local_id = $2`,
				f.channel.ID, post.LocalID)
			return f.creator.ID, post.LocalID
		}},
		{"post below the readable start", false, "MESSAGE_ID_INVALID", func(t *testing.T, f channelEditFixture) (int64, int64) {
			t.Helper()
			post := f.post(t, f.creator.ID, "original", 1)
			channelExec(t, ctx, f.dsn,
				`UPDATE channel_participants SET available_min_id = $3 WHERE channel_id = $1 AND user_id = $2`,
				f.channel.ID, f.admin.ID, post.LocalID)
			return f.admin.ID, post.LocalID
		}},
		{"service message", false, "MESSAGE_ID_INVALID", func(_ *testing.T, f channelEditFixture) (int64, int64) {
			// The channel-create service message is the first post.
			return f.creator.ID, 1
		}},
		{"admin on a member's supergroup message", true, "MESSAGE_ID_INVALID", func(t *testing.T, f channelEditFixture) (int64, int64) {
			t.Helper()
			return f.admin.ID, f.post(t, f.member.ID, "original", 1).LocalID
		}},
		{"creator on a member's supergroup message", true, "MESSAGE_ID_INVALID", func(t *testing.T, f channelEditFixture) (int64, int64) {
			t.Helper()
			return f.creator.ID, f.post(t, f.member.ID, "original", 1).LocalID
		}},
		{"member on another's supergroup message", true, "MESSAGE_ID_INVALID", func(t *testing.T, f channelEditFixture) (int64, int64) {
			t.Helper()
			return f.member.ID, f.post(t, f.admin.ID, "original", 1).LocalID
		}},
		{"muted member's own text", true, "CHAT_WRITE_FORBIDDEN", func(t *testing.T, f channelEditFixture) (int64, int64) {
			t.Helper()
			post := f.post(t, f.member.ID, "original", 1)
			f.restrict(t, "send_messages")
			return f.member.ID, post.LocalID
		}},
		{"muted member's own caption", true, "CHAT_WRITE_FORBIDDEN", func(t *testing.T, f channelEditFixture) (int64, int64) {
			t.Helper()
			post := f.videoPost(t, f.member.ID, "original", 1)
			f.restrict(t, "send_messages")
			return f.member.ID, post.LocalID
		}},
		{"caption without the media's right", true, "CHAT_WRITE_FORBIDDEN", func(t *testing.T, f channelEditFixture) (int64, int64) {
			t.Helper()
			post := f.videoPost(t, f.member.ID, "original", 1)
			f.restrict(t, "send_videos")
			return f.member.ID, post.LocalID
		}},
		{"text without the text right", true, "CHAT_WRITE_FORBIDDEN", func(t *testing.T, f channelEditFixture) (int64, int64) {
			t.Helper()
			post := f.post(t, f.member.ID, "original", 1)
			f.restrict(t, "send_plain")
			return f.member.ID, post.LocalID
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newChannelEditFixture(t, tc.megagroup, "channel_edit_refusal")
			userID, localID := tc.arrange(t, f)
			before := f.stored(t, localID)
			pts := f.state(t)

			_, err := f.edit(userID, localID, "changed")
			rpcError(t, err, tc.want)

			after := f.stored(t, localID)
			if after.Message != before.Message || after.EditDate != nil || f.state(t) != pts {
				t.Fatalf("refused edit changed the post: %q edited %v pts %d, want %q pts %d",
					after.Message, after.EditDate, f.state(t), before.Message, pts)
			}
		})
	}
}

func (f channelEditFixture) restrict(t *testing.T, rights ...string) {
	t.Helper()
	if _, _, err := f.s.SetChannelDefaultBannedRights(context.Background(), f.channel.ID, f.creator.ID, rights); err != nil {
		t.Fatalf("restrict %v: %v", rights, err)
	}
}

func TestEditChannelPostRestrictionsExemptAdmins(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, true, "channel_edit_exempt")
	adminPost := f.post(t, f.admin.ID, "admin original", 5649004)
	f.restrict(t, "send_messages")

	if _, err := f.edit(f.admin.ID, adminPost.LocalID, "admin changed"); err != nil {
		t.Fatalf("muted-by-default admin edit: %v", err)
	}
	if got := f.stored(t, adminPost.LocalID).Message; got != "admin changed" {
		t.Fatalf("admin post = %q", got)
	}
}

func TestEditChannelPostRejectsPollsAndMedia(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, false, "channel_edit_media")
	sent, err := api.SendMediaForTest(f.s, f.creator.ID, newBlobs(t), api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: api.InputPeerChannel(f.creator.ID, f.channel.ID), Media: fixedPollMedia("Keep this?", "A", "B"), RandomID: 5649005,
	})
	if err != nil {
		t.Fatalf("send poll: %v", err)
	}
	poll := channelMessageFromSendResult(t, sent)
	post := f.post(t, f.creator.ID, "original", 5649006)
	before := f.state(t)

	_, err = f.edit(f.creator.ID, int64(poll.ID), "changed question")
	rpcError(t, err, "MESSAGE_EDIT_FORBIDDEN")
	// A caller without the right learns nothing about the post's kind.
	_, err = f.edit(f.member.ID, int64(poll.ID), "changed question")
	rpcError(t, err, "MESSAGE_ID_INVALID")

	for name, media := range map[string]tg.InputMediaClass{
		"photo": &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 1, Parts: 1, Name: "new.jpg"}},
		"empty": &tg.InputMediaEmpty{},
	} {
		req := f.request(f.creator.ID, post.LocalID, "changed with media")
		req.SetMedia(media)
		_, err = api.EditMessageForTest(f.s, f.creator.ID, req)
		if !tgerr.Is(err, "MESSAGE_ID_INVALID") {
			t.Fatalf("replace with %s media = %v, want MESSAGE_ID_INVALID", name, err)
		}
	}
	if got := f.stored(t, post.LocalID); got.Message != "original" || got.FileID != nil || f.state(t) != before {
		t.Fatalf("refused edits changed the channel: %#v pts %d, want %d", got, f.state(t), before)
	}
}

// The handler's membership read passes, then a demotion or a ban commits before
// the write transaction takes the participant row.
func TestEditChannelPostRechecksAuthorityUnderLock(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, application, mutation, want string }{
		{
			name: "demotion", application: "channel_edit_demote_wait", want: "MESSAGE_ID_INVALID",
			mutation: `UPDATE channel_participants SET role = 0 WHERE channel_id = $1 AND user_id = $2`,
		},
		{
			name: "ban", application: "channel_edit_ban_wait", want: "PEER_ID_INVALID",
			mutation: `UPDATE channel_participants SET banned_until = now() + interval '1 hour' WHERE channel_id = $1 AND user_id = $2`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newChannelEditFixture(t, false, tc.application)
			post := f.post(t, f.creator.ID, "original", 5649007)
			before := f.state(t)
			blocker, blockerPID := beginForwardRaceTransaction(t, ctx, f.dsn, tc.mutation, f.channel.ID, f.admin.ID)

			done := make(chan error, 1)
			go func() {
				_, err := f.edit(f.admin.ID, post.LocalID, "changed")
				done <- err
			}()
			observer, err := pgx.Connect(ctx, f.dsn)
			if err != nil {
				t.Fatalf("connect lock observer: %v", err)
			}
			defer func() {
				if err := observer.Close(ctx); err != nil {
					t.Errorf("close lock observer: %v", err)
				}
			}()
			waitForChannelLockWaiter(t, ctx, observer, tc.application, blockerPID, blockerPID)
			if err := blocker.Commit(ctx); err != nil {
				t.Fatalf("commit %s: %v", tc.name, err)
			}
			rpcError(t, <-done, tc.want)
			if got := f.stored(t, post.LocalID); got.Message != "original" || f.state(t) != before {
				t.Fatalf("post = %q pts %d, want unchanged at %d", got.Message, f.state(t), before)
			}
		})
	}
}

func TestEditChannelPostAppliesPrivateEditTextRules(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, false, "channel_edit_limits")
	text := f.post(t, f.creator.ID, "original", 5649008)
	video := f.videoPost(t, f.creator.ID, "caption", 5649009)
	before := f.state(t)

	for _, tc := range []struct {
		name, want string
		localID    int64
		text       string
		entities   []tg.MessageEntityClass
	}{
		{name: "text too long", want: "MESSAGE_TOO_LONG", localID: text.LocalID, text: strings.Repeat("a", 4097)},
		{name: "caption too long", want: "MEDIA_CAPTION_TOO_LONG", localID: video.LocalID, text: strings.Repeat("a", 1025)},
		{name: "caption over the message limit", want: "MEDIA_CAPTION_TOO_LONG", localID: video.LocalID, text: strings.Repeat("a", 4097)},
		{name: "NUL byte", want: "MESSAGE_EMPTY", localID: text.LocalID, text: "a\x00b"},
		{
			name: "entity past the end", want: "ENTITY_BOUNDS_INVALID", localID: text.LocalID, text: "short",
			entities: []tg.MessageEntityClass{&tg.MessageEntityBold{Length: 40}},
		},
	} {
		_, err := f.edit(f.creator.ID, tc.localID, tc.text, tc.entities...)
		if !tgerr.Is(err, tc.want) {
			t.Fatalf("%s = %v, want %s", tc.name, err, tc.want)
		}
	}
	if f.state(t) != before {
		t.Fatalf("refused edits moved channel pts to %d, want %d", f.state(t), before)
	}
	for localID, longest := range map[int64]string{
		text.LocalID:  strings.Repeat("é", 4096),
		video.LocalID: strings.Repeat("é", 1024),
	} {
		if _, err := f.edit(f.creator.ID, localID, longest); err != nil {
			t.Fatalf("edit at the limit: %v", err)
		}
	}
}

// Formatting the database cannot hold is refused before anything is written.
func TestEditChannelPostRefusesEntityTextItCannotStore(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, false, "channel_edit_entity_text")
	post := f.post(t, f.creator.ID, "original", 5649050)
	pts := f.state(t)

	// The longest link target whose formatting fits alone, so that marking the
	// plain URL next to it goes over the limit.
	link := store.PollDescriptionEntity{Type: store.PollDescriptionEntityTextURL, Length: 4, Text: "a"}
	encoded, err := store.EncodeMessageEntities([]store.PollDescriptionEntity{link})
	if err != nil {
		t.Fatalf("encode link: %v", err)
	}
	longest := strings.Repeat("a", 1<<20-len(encoded)+1)

	for _, tc := range []struct {
		name, text string
		entity     tg.MessageEntityClass
	}{
		{name: "NUL in link target", text: "link", entity: &tg.MessageEntityTextURL{Length: 4, URL: "https://example.com/\x00"}},
		{name: "NUL in code language", text: "code", entity: &tg.MessageEntityPre{Length: 4, Language: "go\x00"}},
		{name: "detected URL past the size limit", text: "link https://example.com", entity: &tg.MessageEntityTextURL{Length: 4, URL: longest}},
	} {
		_, err = f.edit(f.creator.ID, post.LocalID, tc.text, tc.entity)
		if !tgerr.Is(err, "INPUT_REQUEST_INVALID") {
			t.Fatalf("%s = %v, want INPUT_REQUEST_INVALID", tc.name, err)
		}
		after := f.stored(t, post.LocalID)
		if after.Message != "original" || after.EditDate != nil || f.state(t) != pts {
			t.Fatalf("%s changed the post: %q edited %v pts %d, want pts %d", tc.name, after.Message, after.EditDate, f.state(t), pts)
		}
	}

	// At the limit itself the link is saved and read back, although PostgreSQL
	// returns its JSONB with spaces added.
	atLimit := &tg.MessageEntityTextURL{Length: 4, URL: longest}
	updates, err := f.edit(f.creator.ID, post.LocalID, "link", atLimit)
	if err != nil {
		t.Fatalf("edit with formatting at the size limit: %v", err)
	}
	_, edited := editedChannelMessage(t, updates.Updates)
	if len(edited.Entities) != 1 {
		t.Fatalf("reply carries %d entities, want the link", len(edited.Entities))
	}
	if got, ok := edited.Entities[0].(*tg.MessageEntityTextURL); !ok || got.URL != longest {
		t.Fatalf("reply entity is %T, want the saved link", edited.Entities[0])
	}
	if got := store.DecodeMessageEntities([]byte(f.stored(t, post.LocalID).Entities)); len(got) != 1 || got[0].Text != longest {
		t.Fatalf("stored row reads back %d entities, want the link", len(got))
	}
	pts = f.state(t)
	_, err = f.edit(f.creator.ID, post.LocalID, "link", atLimit)
	rpcError(t, err, "MESSAGE_NOT_MODIFIED")
	if got := f.state(t); got != pts {
		t.Fatalf("identical retry moved pts to %d, want %d", got, pts)
	}
}

// Demo General admits stickers under its document ban, for a caption edit as
// for the send.
func TestEditChannelPostDemoGeneralStickerCaption(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStoreWithApplicationName(t, pgtest.DSN(t), "channel_edit_general_sticker")
	creator, err := s.CreateUser(ctx, "+15556490011")
	if err != nil {
		t.Fatalf("create creator: %v", err)
	}
	member, err := s.CreateUser(ctx, "+15556490012")
	if err != nil {
		t.Fatalf("create member: %v", err)
	}
	if err = s.ClaimUsername(ctx, creator.ID, demo.SeedOwnerUsername); err != nil {
		t.Fatalf("claim demo seed owner username: %v", err)
	}
	channel, err := s.CreateChannel(ctx, creator.ID, "General", "", true)
	if err != nil {
		t.Fatalf("create General: %v", err)
	}
	if err = s.ClaimChannelUsername(ctx, channel.ID, demo.GeneralChatHandle); err != nil {
		t.Fatalf("claim General handle: %v", err)
	}
	joinChannelByInvite(t, s, channel, member.ID)
	f := channelEditFixture{s: s, creator: creator, member: member, channel: channel}
	f.restrict(t, "send_docs")
	post, _, _, err := s.PostDemoGeneralChannelStickerAsWithEntities(ctx, channel.ID, member.ID, "original", 5649051, -5649, 0, nil, store.QuoteRequest{})
	if err != nil {
		t.Fatalf("post sticker: %v", err)
	}

	_, err = f.edit(member.ID, post.LocalID, "changed")
	rpcError(t, err, "CHAT_WRITE_FORBIDDEN")
	if _, err = api.EditMessageForTestWithDemoGeneralChat(s, member.ID, f.request(member.ID, post.LocalID, "changed")); err != nil {
		t.Fatalf("edit sticker caption under send_docs: %v", err)
	}
	if got := f.stored(t, post.LocalID).Message; got != "changed" {
		t.Fatalf("caption = %q, want %q", got, "changed")
	}

	f.restrict(t, "send_docs", "send_stickers")
	pts := f.state(t)
	_, err = api.EditMessageForTestWithDemoGeneralChat(s, member.ID, f.request(member.ID, post.LocalID, "again"))
	rpcError(t, err, "CHAT_WRITE_FORBIDDEN")
	if got := f.stored(t, post.LocalID).Message; got != "changed" || f.state(t) != pts {
		t.Fatalf("refused edit changed the post: %q pts %d, want pts %d", got, f.state(t), pts)
	}
}

func TestEditChannelPostNotModified(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, false, "channel_edit_unchanged")
	plain := f.post(t, f.creator.ID, "same text", 5649010)
	formatted := f.post(t, f.creator.ID, "original", 5649011)
	bold := &tg.MessageEntityBold{Length: 4}
	if _, err := f.edit(f.creator.ID, formatted.LocalID, "see example.com", bold); err != nil {
		t.Fatalf("format post: %v", err)
	}
	before := f.state(t)

	_, err := f.edit(f.creator.ID, plain.LocalID, "same text")
	rpcError(t, err, "MESSAGE_NOT_MODIFIED")
	// The server added a link entity to the stored post; resending the same
	// text and formatting is still no change.
	_, err = f.edit(f.creator.ID, formatted.LocalID, "see example.com", bold)
	rpcError(t, err, "MESSAGE_NOT_MODIFIED")

	if f.state(t) != before || f.stored(t, plain.LocalID).EditDate != nil {
		t.Fatalf("unchanged edit added an update: pts %d, want %d", f.state(t), before)
	}
	if updates := f.difference(t, f.member.ID, before); len(updates) != 0 {
		t.Fatalf("unchanged edit delivered %#v", updates)
	}
}

func TestEditChannelPostIsSearchable(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, false, "channel_edit_search")
	post := f.post(t, f.creator.ID, "walrus news", 5649012)
	if _, err := f.edit(f.creator.ID, post.LocalID, "narwhal news"); err != nil {
		t.Fatalf("edit: %v", err)
	}
	for query, want := range map[string]int{"walrus": 0, "narwhal": 1} {
		inChannel, err := searchChannel(f.s, f.member.ID, f.channel.ID, query, 0, 20)
		if err != nil {
			t.Fatalf("search channel %q: %v", query, err)
		}
		if ids := channelSearchIDs(t, inChannel); len(ids) != want {
			t.Fatalf("channel search %q = %v, want %d posts", query, ids, want)
		}
		global, err := api.SearchGlobalForTest(f.s, f.member.ID, &tg.MessagesSearchGlobalRequest{
			Q: query, Filter: &tg.InputMessagesFilterEmpty{}, OffsetPeer: &tg.InputPeerEmpty{}, Limit: 20,
		})
		if err != nil {
			t.Fatalf("global search %q: %v", query, err)
		}
		found, ok := global.(tg.ModifiedMessagesMessages)
		if !ok {
			t.Fatalf("global search %q reply = %T", query, global)
		}
		if got := len(found.GetMessages()); got != want {
			t.Fatalf("global search %q = %d messages, want %d", query, got, want)
		}
	}
}

func TestEditChannelPostChargesSendLimit(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, false, "channel_edit_limit")
	post := f.post(t, f.creator.ID, "original", 5649013)
	h := fullChannelDispatcherWithRateLimits(f.s, config.RateLimitsConfig{
		MessageSend: store.RateLimitConfig{Limit: 1, Window: time.Hour},
	})

	body := dispatchChatMethod(t, h, f.creator.ID, "messages.editMessage", f.request(f.creator.ID, post.LocalID, "first"))
	var updates tg.Updates
	if err := updates.Decode(&bin.Buffer{Buf: body}); err != nil {
		t.Fatalf("first edit reply: %v", err)
	}
	body = dispatchChatMethod(t, h, f.creator.ID, "messages.editMessage", f.request(f.creator.ID, post.LocalID, "second"))
	var rpc mt.RPCError
	if err := rpc.Decode(&bin.Buffer{Buf: body}); err != nil || !strings.HasPrefix(rpc.ErrorMessage, "FLOOD_WAIT_") {
		t.Fatalf("edit over the limit = %v %v, want FLOOD_WAIT", rpc.ErrorMessage, err)
	}
	if got := f.stored(t, post.LocalID).Message; got != "first" {
		t.Fatalf("post = %q, want the edit over the limit refused", got)
	}
}

// Edits racing posts, deletions and other edits each take their own step of
// the channel sequence.
func TestEditChannelPostKeepsChannelOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newChannelEditFixture(t, false, "channel_edit_order")
	const rounds = 8
	edited, deleted := make([]int64, 0, rounds), make([]int64, 0, rounds)
	for i := range int64(rounds) {
		edited = append(edited, f.post(t, f.creator.ID, "edit me", 100+i).LocalID)
		deleted = append(deleted, f.post(t, f.creator.ID, "delete me", 200+i).LocalID)
	}
	before := f.state(t)

	var wg sync.WaitGroup
	errs := make(chan error, 4*rounds)
	for i := range rounds {
		for _, run := range []func() error{
			func() error { _, err := f.edit(f.creator.ID, edited[i], "by creator"); return err },
			func() error { _, err := f.edit(f.admin.ID, edited[i], "by admin"); return err },
			func() error {
				_, _, _, err := f.s.PostChannelMessage(ctx, f.channel.ID, f.creator.ID, "new", int64(300+i), nil, 0)
				return err
			},
			func() error {
				_, _, err := f.s.DeleteChannelMessages(ctx, f.channel.ID, f.creator.ID, []int64{deleted[i]})
				return err
			},
		} {
			wg.Go(func() { errs <- run() })
		}
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("concurrent channel writes did not finish")
	}
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent channel write: %v", err)
		}
	}

	events, err := f.s.ChannelEventsWindow(ctx, f.channel.ID, before, f.state(t), 100)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	if f.state(t) != before+4*rounds || len(events) != 4*rounds {
		t.Fatalf("pts %d with %d events, want %d with %d", f.state(t), len(events), before+4*rounds, 4*rounds)
	}
	var edits []int64
	for i, ev := range events {
		if ev.Pts != before+i+1 {
			t.Fatalf("event %d pts = %d, want %d", i, ev.Pts, before+i+1)
		}
		if ev.Type == store.EventEdit {
			edits = append(edits, ev.LocalID)
		}
	}
	slices.Sort(edits)
	want := slices.Concat(edited, edited)
	slices.Sort(want)
	if !slices.Equal(edits, want) {
		t.Fatalf("edit events = %v, want two per edited post %v", edits, want)
	}
}

// A reader who never joined a public channel gets the edit too, without the
// list of who reacted.
func TestEditChannelPostReachesPublicReader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPublicChannelFixture(t, "4901", false)
	localID := f.text(t, f.channel.ID, f.creator.ID, 5649014, "Helo")
	if _, err := f.s.SetChannelMessageReaction(ctx, f.channel.ID, f.creator.ID, int64(localID), "👍"); err != nil {
		t.Fatalf("react: %v", err)
	}
	before, err := f.s.ChannelState(ctx, f.channel.ID)
	if err != nil {
		t.Fatalf("channel state: %v", err)
	}
	req := &tg.MessagesEditMessageRequest{Peer: api.InputPeerChannel(f.creator.ID, f.channel.ID), ID: localID}
	req.SetMessage("Hello")
	if _, err = api.EditMessageForTest(f.s, f.creator.ID, req); err != nil {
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
	_, message := editedChannelMessage(t, difference.OtherUpdates)
	reactions, ok := message.GetReactions()
	if message.Message != "Hello" || !ok || len(reactions.Results) != 1 || reactions.CanSeeList {
		t.Fatalf("public edit = %q reactions %#v, want Hello with one reaction and no list", message.Message, reactions)
	}
}

// An edit that carries no message asks for no new text. Reading the absent
// field as empty would erase the post.
func TestEditChannelPostKeepsTextWhenNoneIsSent(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, false, "channel_edit_omitted")
	post := f.post(t, f.creator.ID, "original", 5649015)
	video := f.videoPost(t, f.creator.ID, "caption", 5649016)
	if _, err := f.edit(f.creator.ID, post.LocalID, "kept text", &tg.MessageEntityBold{Length: 4}); err != nil {
		t.Fatalf("format post: %v", err)
	}
	stored := f.stored(t, post.LocalID)

	bare := func() *tg.MessagesEditMessageRequest {
		return &tg.MessagesEditMessageRequest{Peer: api.InputPeerChannel(f.creator.ID, f.channel.ID), ID: int(post.LocalID)}
	}
	rich := bare()
	rich.SetRichMessage(&tg.InputRichMessageHTML{HTML: "<b>new</b>"})
	richWithText := f.request(f.creator.ID, post.LocalID, "new text")
	richWithText.SetRichMessage(&tg.InputRichMessageHTML{HTML: "<b>new</b>"})
	// Closing a poll takes a path of its own, which must refuse rich text too.
	sent, err := api.SendMediaForTest(f.s, f.creator.ID, newBlobs(t), api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: api.InputPeerChannel(f.creator.ID, f.channel.ID), Media: fixedPollMedia("Still open?", "A", "B"), RandomID: 5649023,
	})
	if err != nil {
		t.Fatalf("send poll: %v", err)
	}
	closed := fixedPollMedia("ignored", "a", "b")
	closed.Poll.SetClosed(true)
	richClose := &tg.MessagesEditMessageRequest{
		Peer: api.InputPeerChannel(f.creator.ID, f.channel.ID), ID: channelMessageFromSendResult(t, sent).ID, Media: closed,
	}
	richClose.SetRichMessage(&tg.InputRichMessageHTML{HTML: "<b>new</b>"})
	invertClose := &tg.MessagesEditMessageRequest{Peer: richClose.Peer, ID: richClose.ID, Media: closed}
	invertClose.SetInvertMedia(true)
	invertWithText := f.request(f.creator.ID, video.LocalID, "new caption")
	invertWithText.SetInvertMedia(true)
	invertAlone := f.request(f.creator.ID, video.LocalID, "caption")
	invertAlone.SetInvertMedia(true)
	markup := f.request(f.creator.ID, post.LocalID, "new text")
	markup.SetReplyMarkup(&tg.ReplyInlineMarkup{})
	emptyLink := f.request(f.creator.ID, post.LocalID, "new text", &tg.MessageEntityTextURL{Length: 1})
	before := f.state(t)
	entitiesOnly := bare()
	entitiesOnly.SetEntities([]tg.MessageEntityClass{&tg.MessageEntityItalic{Length: 4}})
	for _, tc := range []struct {
		name, want string
		req        *tg.MessagesEditMessageRequest
	}{
		{"rich message", "INPUT_REQUEST_INVALID", rich},
		{"rich message with text", "INPUT_REQUEST_INVALID", richWithText},
		{"rich message with a poll close", "INPUT_REQUEST_INVALID", richClose},
		{"inverted media with a new caption", "INPUT_REQUEST_INVALID", invertWithText},
		{"inverted media alone", "INPUT_REQUEST_INVALID", invertAlone},
		{"inverted media with a poll close", "INPUT_REQUEST_INVALID", invertClose},
		{"reply markup", "INPUT_REQUEST_INVALID", markup},
		{"link without a target", "INPUT_REQUEST_INVALID", emptyLink},
		{"no fields", "MESSAGE_EMPTY", bare()},
		{"entities without text", "MESSAGE_EMPTY", entitiesOnly},
	} {
		if _, err := api.EditMessageForTest(f.s, f.creator.ID, tc.req); !tgerr.Is(err, tc.want) {
			t.Fatalf("%s = %v, want %s", tc.name, err, tc.want)
		}
	}
	if got := f.stored(t, post.LocalID); got.Message != stored.Message || got.Entities != stored.Entities || f.state(t) != before {
		t.Fatalf("refused edits changed the post: %q %q pts %d, want %d", got.Message, got.Entities, f.state(t), before)
	}
	if got := f.stored(t, video.LocalID); got.Message != "caption" || got.EditDate != nil {
		t.Fatalf("refused edits changed the caption: %q", got.Message)
	}

	// Sending the empty string clears a caption.
	if _, err := f.edit(f.creator.ID, video.LocalID, ""); err != nil {
		t.Fatalf("clear caption: %v", err)
	}
	if got := f.stored(t, video.LocalID); got.Message != "" || got.FileID == nil || got.EditDate == nil {
		t.Fatalf("cleared caption = %q file %v", got.Message, got.FileID)
	}
}

// Scheduled and quick-reply messages have their own id spaces: their ids must
// not reach the published post with the same number.
func TestEditChannelPostRefusesOtherIDSpaces(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, false, "channel_edit_scheduled")
	post := f.post(t, f.creator.ID, "published", 5649017)
	sent, err := api.SendMediaForTest(f.s, f.creator.ID, newBlobs(t), api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: api.InputPeerChannel(f.creator.ID, f.channel.ID), Media: fixedPollMedia("Still open?", "A", "B"), RandomID: 5649018,
	})
	if err != nil {
		t.Fatalf("send poll: %v", err)
	}
	poll := channelMessageFromSendResult(t, sent)
	before := f.state(t)
	closed := fixedPollMedia("ignored", "a", "b")
	closed.Poll.SetClosed(true)

	for name, set := range map[string]func(*tg.MessagesEditMessageRequest){
		"schedule date":   func(req *tg.MessagesEditMessageRequest) { req.SetScheduleDate(1 << 30) },
		"schedule repeat": func(req *tg.MessagesEditMessageRequest) { req.SetScheduleRepeatPeriod(86400) },
		"quick reply":     func(req *tg.MessagesEditMessageRequest) { req.SetQuickReplyShortcutID(1) },
	} {
		text := f.request(f.creator.ID, post.LocalID, "from another id space")
		set(text)
		if _, err := api.EditMessageForTest(f.s, f.creator.ID, text); !tgerr.Is(err, "INPUT_REQUEST_INVALID") {
			t.Fatalf("%s text edit = %v, want INPUT_REQUEST_INVALID", name, err)
		}
		closeReq := &tg.MessagesEditMessageRequest{
			Peer: api.InputPeerChannel(f.creator.ID, f.channel.ID), ID: poll.ID, Media: closed,
		}
		set(closeReq)
		if _, err := api.EditMessageForTest(f.s, f.creator.ID, closeReq); !tgerr.Is(err, "INPUT_REQUEST_INVALID") {
			t.Fatalf("%s poll close = %v, want INPUT_REQUEST_INVALID", name, err)
		}
	}
	if got := f.stored(t, post.LocalID); got.Message != "published" || got.EditDate != nil || f.state(t) != before {
		t.Fatalf("refused edits changed the channel: %q pts %d, want %d", got.Message, f.state(t), before)
	}
}

// Desktop offers Edit on another author's post only to an admin told they hold
// the right. A client replaces the rights it holds with those of each channel
// object, so every reply that carries one states the same full set.
func TestEditChannelPostRightReachesBroadcastAdmins(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		megagroup, changeInfo bool
	}{{false, true}, {false, false}, {true, true}} {
		f := newChannelEditFixture(t, tc.megagroup, "channel_edit_right")
		if err := f.s.ClaimChannelUsername(ctx, f.channel.ID, "editedrights"); err != nil {
			t.Fatalf("claim username: %v", err)
		}
		// The fixture's admin holds no change_info, and the store refuses a
		// change that changes nothing.
		if tc.changeInfo {
			if err := f.s.SetChannelRoleWithRights(ctx, f.channel.ID, f.creator.ID, f.admin.ID, 1, true); err != nil {
				t.Fatalf("set admin rights: %v", err)
			}
		}

		want := tg.ChatAdminRights{ChangeInfo: tc.changeInfo, Other: true, EditMessages: !tc.megagroup}
		participant := channelAdminRightsFromParticipant(t, f, f.admin.ID)
		if !sameAdminRights(participant, want) {
			t.Fatalf("megagroup=%v participant rights = %+v, want %+v", tc.megagroup, participant, want)
		}

		// In a supergroup only the author edits, so its channel object stays as
		// it was: no rights.
		if tc.megagroup {
			want = tg.ChatAdminRights{}
		}
		for surface, chats := range channelObjects(t, f, f.admin.ID) {
			if got := adminRightsOf(t, chats, f.channel.ID); !sameAdminRights(got, want) {
				t.Errorf("megagroup=%v %s admin rights = %+v, want %+v", tc.megagroup, surface, got, want)
			}
		}
		for name, userID := range map[string]int64{"member": f.member.ID, "creator": f.creator.ID} {
			enc, err := api.GetChannelsForTest(f.s, userID, &tg.ChannelsGetChannelsRequest{
				ID: []tg.InputChannelClass{api.InputChannel(userID, f.channel.ID)},
			})
			if err != nil {
				t.Fatalf("get channel as %s: %v", name, err)
			}
			if got := adminRightsOf(t, chatsOf(t, enc), f.channel.ID); !sameAdminRights(got, tg.ChatAdminRights{}) {
				t.Fatalf("megagroup=%v %s admin rights = %+v, want none", tc.megagroup, name, got)
			}
		}
	}
}

// channelObjects returns the chats of each reply that renders userID's channel
// from its own read of the membership.
func channelObjects(t *testing.T, f channelEditFixture, userID int64) map[string][]tg.ChatClass {
	t.Helper()
	replies := map[string]func() (bin.Encoder, error){
		"getChannels": func() (bin.Encoder, error) {
			return api.GetChannelsForTest(f.s, userID, &tg.ChannelsGetChannelsRequest{
				ID: []tg.InputChannelClass{api.InputChannel(userID, f.channel.ID)},
			})
		},
		"getDialogs": func() (bin.Encoder, error) { return api.GetDialogsForTest(f.s, userID) },
		"getPeerDialogs": func() (bin.Encoder, error) {
			return api.GetPeerDialogsForTest(f.s, userID, &tg.MessagesGetPeerDialogsRequest{
				Peers: []tg.InputDialogPeerClass{&tg.InputDialogPeer{Peer: api.InputPeerChannel(userID, f.channel.ID)}},
			})
		},
		"getAdminedPublicChannels": func() (bin.Encoder, error) {
			return api.GetAdminedPublicChannelsForTest(f.s, userID)
		},
		"contacts.search": func() (bin.Encoder, error) {
			return api.ContactsSearchForTest(f.s, userID, &tg.ContactsSearchRequest{Q: "Edited", Limit: 10})
		},
	}
	chats := make(map[string][]tg.ChatClass, len(replies))
	for surface, call := range replies {
		enc, err := call()
		if err != nil {
			t.Fatalf("%s: %v", surface, err)
		}
		chats[surface] = chatsOf(t, enc)
	}
	return chats
}

func chatsOf(t *testing.T, enc bin.Encoder) []tg.ChatClass {
	t.Helper()
	reply, ok := enc.(interface{ GetChats() []tg.ChatClass })
	if !ok {
		t.Fatalf("reply %T carries no chats", enc)
	}
	return reply.GetChats()
}

func adminRightsOf(t *testing.T, chats []tg.ChatClass, channelID int64) tg.ChatAdminRights {
	t.Helper()
	for _, chat := range chats {
		if channel, ok := chat.(*tg.Channel); ok && channel.ID == channelID {
			rights, _ := channel.GetAdminRights()
			return rights
		}
	}
	t.Fatalf("channel %d is not among %d chats", channelID, len(chats))
	return tg.ChatAdminRights{}
}

func channelAdminRightsFromParticipant(t *testing.T, f channelEditFixture, userID int64) tg.ChatAdminRights {
	t.Helper()
	enc, err := api.GetChannelParticipantForTest(f.s, userID, &tg.ChannelsGetParticipantRequest{
		Channel:     api.InputChannel(userID, f.channel.ID),
		Participant: &tg.InputPeerSelf{},
	})
	if err != nil {
		t.Fatalf("get participant: %v", err)
	}
	reply, ok := enc.(*tg.ChannelsChannelParticipant)
	if !ok {
		t.Fatalf("participant reply = %T", enc)
	}
	admin, ok := reply.Participant.(*tg.ChannelParticipantAdmin)
	if !ok {
		t.Fatalf("participant = %T, want an admin", reply.Participant)
	}
	return admin.AdminRights
}

func sameAdminRights(a, b tg.ChatAdminRights) bool {
	a.SetFlags()
	b.SetFlags()
	return a == b
}

// Catch-up carries the text of the snapshot its pts and membership came from.
func TestEditChannelPostDifferenceCarriesItsSnapshot(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, false, "channel_edit_snapshot")
	post := f.post(t, f.creator.ID, "original", 5649019)
	before := f.state(t)
	if _, err := f.edit(f.creator.ID, post.LocalID, "first edit"); err != nil {
		t.Fatalf("first edit: %v", err)
	}
	enc, err := api.GetChannelDifferenceForTestWithAfterSnapshotHook(f.s, f.member.ID, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: api.InputChannel(f.member.ID, f.channel.ID),
		Filter:  &tg.ChannelMessagesFilterEmpty{}, Pts: before, Limit: 100,
	}, func() {
		if _, err := f.edit(f.creator.ID, post.LocalID, "second edit"); err != nil {
			t.Errorf("second edit: %v", err)
		}
	})
	if err != nil {
		t.Fatalf("difference: %v", err)
	}
	difference, ok := enc.(*tg.UpdatesChannelDifference)
	if !ok {
		t.Fatalf("difference = %T", enc)
	}
	edit, message := editedChannelMessage(t, difference.OtherUpdates)
	if edit.Pts != before+1 || message.Message != "first edit" {
		t.Fatalf("difference = pts %d %q, want pts %d with the first edit", edit.Pts, message.Message, before+1)
	}
}

// The reply renders what its own edit wrote, even when another edit commits
// before the reply is built.
func TestEditChannelPostRepliesWithItsOwnEdit(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, false, "channel_edit_replies")
	post := f.post(t, f.creator.ID, "original", 5649020)
	before := f.state(t)

	enc, err := api.EditMessageForTestWithAfterCommitHook(context.Background(), f.s, f.creator.ID,
		f.request(f.creator.ID, post.LocalID, "first edit"), func() {
			if _, err := f.edit(f.admin.ID, post.LocalID, "second edit"); err != nil {
				t.Errorf("second edit: %v", err)
			}
		})
	if err != nil {
		t.Fatalf("first edit: %v", err)
	}
	reply, ok := enc.(*tg.Updates)
	if !ok {
		t.Fatalf("reply = %T", enc)
	}
	edit, message := editedChannelMessage(t, reply.Updates)
	if edit.Pts != before+1 || message.Message != "first edit" {
		t.Fatalf("reply = pts %d %q, want pts %d with the first edit", edit.Pts, message.Message, before+1)
	}
	if got := f.state(t); got != before+2 {
		t.Fatalf("channel pts = %d, want %d with the second edit", got, before+2)
	}
}

// A saved edit is not reported as failed when its reply cannot be built.
func TestEditChannelPostSucceedsWhenItsReplyCannotBeBuilt(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, false, "channel_edit_no_reply")
	post := f.post(t, f.creator.ID, "original", 5649035)
	before := f.state(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	enc, err := api.EditMessageForTestWithAfterCommitHook(ctx, f.s, f.creator.ID,
		f.request(f.creator.ID, post.LocalID, "edited"), cancel)
	if err != nil {
		t.Fatalf("edit: %v", err)
	}
	if reply, ok := enc.(*tg.Updates); !ok || len(reply.Updates) != 0 {
		t.Fatalf("reply = %#v, want empty updates", enc)
	}
	if got := f.stored(t, post.LocalID); got.Message != "edited" || f.state(t) != before+1 {
		t.Fatalf("post = %q pts %d, want the edit at %d", got.Message, f.state(t), before+1)
	}
}

// The same spans in another order are the same formatting.
func TestEditChannelPostIgnoresEntityOrder(t *testing.T) {
	t.Parallel()
	f := newChannelEditFixture(t, false, "channel_edit_entity_order")
	post := f.post(t, f.creator.ID, "original", 5649021)
	bold, italic := &tg.MessageEntityBold{Length: 3}, &tg.MessageEntityItalic{Offset: 4, Length: 3}
	if _, err := f.edit(f.creator.ID, post.LocalID, "one two", bold, italic); err != nil {
		t.Fatalf("format: %v", err)
	}
	before := f.state(t)

	_, err := f.edit(f.creator.ID, post.LocalID, "one two", italic, bold)
	rpcError(t, err, "MESSAGE_NOT_MODIFIED")
	if f.state(t) != before {
		t.Fatalf("reordering moved channel pts to %d, want %d", f.state(t), before)
	}
}

// A post can expire while its edit waits for a custom emoji's sticker set.
func TestEditChannelPostRefusesAPostThatExpiredWhileWaiting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	blobs := testBlobs(t)
	dsn := pgtest.DSN(t)
	s := openStickerStore(t, blobs, dsn)
	owner, err := s.CreateUser(ctx, "+15556490201")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	emoji, setID := seedReportableEmojiSet(t, ctx, s, blobs, fullChannelDispatcher(s), owner.ID, "edit_expiry_set")
	channel, err := s.CreateChannel(ctx, owner.ID, "Expiring", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	f := channelEditFixture{s: s, dsn: dsn, creator: owner, channel: channel}
	post := f.post(t, owner.ID, "original", 5649022)
	before := f.state(t)
	blocker, _ := beginForwardRaceTransaction(t, ctx, dsn, `SELECT id FROM user_created_sticker_sets WHERE id = $1 FOR UPDATE`, setID)
	channelExec(t, ctx, dsn,
		`UPDATE channel_messages SET expires_at = clock_timestamp() + interval '3 seconds' WHERE channel_id = $1 AND local_id = $2`,
		channel.ID, post.LocalID)

	done := make(chan error, 1)
	go func() {
		_, err := f.edit(owner.ID, post.LocalID, "x", &tg.MessageEntityCustomEmoji{Length: 1, DocumentID: emoji.ID})
		done <- err
	}()
	observer, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect lock observer: %v", err)
	}
	defer func() {
		if err := observer.Close(ctx); err != nil {
			t.Errorf("close lock observer: %v", err)
		}
	}()
	waitForChannelLockWaiters(t, ctx, observer, 1)
	channelExec(t, ctx, dsn, `SELECT pg_sleep(3.2)`)
	if err := blocker.Commit(ctx); err != nil {
		t.Fatalf("release sticker set: %v", err)
	}
	rpcError(t, <-done, "MESSAGE_ID_INVALID")
	if f.state(t) != before {
		t.Fatalf("expired post edit moved channel pts to %d, want %d", f.state(t), before)
	}
}

type contentQueryCounter struct{ n atomic.Int64 }

func (c *contentQueryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	for _, table := range []string{"channel_events", "channel_messages", "channel_message_reactions"} {
		if strings.Contains(data.SQL, table) {
			c.n.Add(1)
			break
		}
	}
	return ctx
}

func (*contentQueryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A banned reader is refused on the participant row alone, before any event,
// post or reaction is read for them.
func TestChannelDifferenceReadsNoContentForABannedReader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	counter := &contentQueryCounter{}
	s, _ := openStoreDSNWithOptions(t, store.WithQueryTracer(counter))
	users := make([]store.User, 2)
	for i, phone := range []string{"+15556490301", "+15556490302"} {
		user, err := s.CreateUser(ctx, phone)
		if err != nil {
			t.Fatalf("create user %s: %v", phone, err)
		}
		users[i] = user
	}
	channel, err := s.CreateChannel(ctx, users[0].ID, "Banned reader", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	joinChannelByInvite(t, s, channel, users[1].ID)
	f := channelEditFixture{s: s, creator: users[0], member: users[1], channel: channel}
	post := f.post(t, f.creator.ID, "original", 5649030)
	before := f.state(t)
	if _, err = f.edit(f.creator.ID, post.LocalID, "edited"); err != nil {
		t.Fatalf("edit: %v", err)
	}
	difference := func() (int64, error) {
		queries := counter.n.Load()
		_, err := api.GetChannelDifferenceForTest(s, f.member.ID, &tg.UpdatesGetChannelDifferenceRequest{
			Channel: api.InputChannel(f.member.ID, channel.ID),
			Filter:  &tg.ChannelMessagesFilterEmpty{}, Pts: before, Limit: 100,
		})
		return counter.n.Load() - queries, err
	}
	if queries, err := difference(); err != nil || queries == 0 {
		t.Fatalf("difference before the ban: %d content queries, err %v, want some", queries, err)
	}
	if err = s.SetChannelBan(ctx, channel.ID, f.creator.ID, f.member.ID, nil, true); err != nil {
		t.Fatalf("ban: %v", err)
	}
	queries, err := difference()
	rpcError(t, err, "PEER_ID_INVALID")
	if queries != 0 {
		t.Fatalf("banned reader ran %d content queries, want 0", queries)
	}
}

// Demo General caps a guest's text and refuses a repeat of it, by edit as by send.
func TestEditChannelPostKeepsDemoGeneralLimits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	channel := createGeneralChat(t, s)
	guest, err := s.CreateUser(ctx, "+15556490303")
	if err != nil {
		t.Fatalf("create guest: %v", err)
	}
	if _, _, err = s.JoinChannelByUsername(ctx, channel.ID, guest.ID); err != nil {
		t.Fatalf("join General: %v", err)
	}
	f := channelEditFixture{s: s, creator: guest, channel: channel}
	send := func(text string, randomID int64) (store.ChannelMessage, error) {
		sent, err := api.SendMessageForTestWithDemoGeneralChat(s, guest.ID, &tg.MessagesSendMessageRequest{
			Peer: api.InputPeerChannel(guest.ID, channel.ID), Message: text, RandomID: randomID,
		})
		if err != nil {
			return store.ChannelMessage{}, err
		}
		return f.stored(t, int64(channelMessageFromSendResult(t, sent).ID)), nil
	}
	edit := func(localID int64, text string, entities ...tg.MessageEntityClass) error {
		_, err := api.EditMessageForTestWithDemoGeneralChat(s, guest.ID, f.request(guest.ID, localID, text, entities...))
		return err
	}
	if _, err = send("first note", 5649031); err != nil {
		t.Fatalf("send first note: %v", err)
	}
	second, err := send("second note", 5649032)
	if err != nil {
		t.Fatalf("send second note: %v", err)
	}
	body := jpegPhotoPayload(t, 64, 48)
	saveParts(t, s, guest.ID, 5649033, body)
	sent, err := api.SendMediaForTestWithDemoGeneralChat(s, guest.ID, newBlobs(t), api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer:  api.InputPeerChannel(guest.ID, channel.ID),
		Media: uploadedPhoto(5649033, 1, "photo.jpg", jpegPhotoMD5(body)), Message: "caption", RandomID: 5649033,
	})
	if err != nil {
		t.Fatalf("send photo: %v", err)
	}
	posted, _ := channelPhotoPostOf(t, sent)
	photo := f.stored(t, int64(posted.ID))

	before := f.state(t)
	long := strings.Repeat("x", 1001)
	rpcError(t, edit(second.LocalID, long), "MESSAGE_TOO_LONG")
	rpcError(t, edit(photo.LocalID, long), "MEDIA_CAPTION_TOO_LONG")
	rpcError(t, edit(second.LocalID, "first note"), "FLOOD_WAIT_30")
	rpcError(t, edit(photo.LocalID, "first note"), "FLOOD_WAIT_30")
	for localID, want := range map[int64]string{second.LocalID: "second note", photo.LocalID: "caption"} {
		if got := f.stored(t, localID); got.Message != want || got.EditDate != nil {
			t.Fatalf("refused edit changed post %d to %q", localID, got.Message)
		}
	}
	if got := f.state(t); got != before {
		t.Fatalf("refused edits moved channel pts to %d, want %d", got, before)
	}

	// Reformatting repeats no text.
	if err = edit(second.LocalID, "second note", &tg.MessageEntityBold{Length: 6}); err != nil {
		t.Fatalf("reformat: %v", err)
	}
	if err = edit(photo.LocalID, long[:1000]); err != nil {
		t.Fatalf("caption at the cap: %v", err)
	}
	if err = edit(second.LocalID, "third note"); err != nil {
		t.Fatalf("new text: %v", err)
	}
	_, err = send("third note", 5649034)
	rpcError(t, err, "FLOOD_WAIT_30")
}
