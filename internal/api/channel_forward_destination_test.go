package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/demo"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

// forwardCast is a destination channel with everybody a forward into it
// concerns: its creator, an admin, a plain member and an outsider.
type forwardCast struct {
	s                              *store.Store
	owner, admin, member, outsider store.User
	channel                        store.Channel
	nextRandomID                   int64
}

func newForwardCast(t *testing.T, s *store.Store, megagroup bool) *forwardCast {
	t.Helper()
	ctx := context.Background()
	c := &forwardCast{
		s:            s,
		owner:        mustUser(t, s, "+15555662001"),
		admin:        mustUser(t, s, "+15555662002"),
		member:       mustUser(t, s, "+15555662003"),
		outsider:     mustUser(t, s, "+15555662004"),
		nextRandomID: 566200000,
	}
	var err error
	if c.channel, err = s.CreateChannel(ctx, c.owner.ID, "destination", "", megagroup); err != nil {
		t.Fatalf("create destination: %v", err)
	}
	joinByInvite(t, s, c.channel, c.admin.ID)
	joinByInvite(t, s, c.channel, c.member.ID)
	if err = s.SetChannelRole(ctx, c.channel.ID, c.owner.ID, c.admin.ID, 1); err != nil {
		t.Fatalf("promote admin: %v", err)
	}
	return c
}

func joinByInvite(t *testing.T, s *store.Store, channel store.Channel, userID int64) {
	t.Helper()
	ctx := context.Background()
	hash, err := s.CreateChannelInvite(ctx, channel.ID, channel.CreatorID)
	if err != nil {
		t.Fatalf("create invite: %v", err)
	}
	if _, _, err = s.JoinChannelByInvite(ctx, hash, userID); err != nil {
		t.Fatalf("join channel: %v", err)
	}
}

// assertRefusal is rpcError, except that a want of FLOOD_WAIT takes whatever is
// left of General's 30 second duplicate window.
func assertRefusal(t *testing.T, err error, want string) {
	t.Helper()
	if want != "FLOOD_WAIT" {
		rpcError(t, err, want)
		return
	}
	if wait, ok := tgerr.AsFloodWait(err); !ok || wait < time.Second || wait > 30*time.Second {
		t.Fatalf("got %v, want a flood wait of 1 to 30 seconds", err)
	}
}

// chatText is a text in a 1:1 chat from author to viewer, returning viewer's id
// for it.
func chatText(t *testing.T, s *store.Store, viewerID, authorID, randomID int64, text string, fileID int64) int {
	t.Helper()
	ctx := context.Background()
	if _, _, _, _, err := s.SendMessage(ctx, authorID, viewerID, text, randomID, fileID, 0); err != nil {
		t.Fatalf("send %q: %v", text, err)
	}
	history := oldestFirstHistory(t, s, viewerID, api.InputPeerUser(viewerID, authorID))
	return history[len(history)-1].ID
}

// request forwards ids from a peer into the destination under fresh random ids.
func (c *forwardCast) request(userID int64, from tg.InputPeerClass, ids ...int) *tg.MessagesForwardMessagesRequest {
	req := &tg.MessagesForwardMessagesRequest{FromPeer: from, ID: ids, ToPeer: api.InputPeerChannel(userID, c.channel.ID)}
	for range ids {
		c.nextRandomID++
		req.RandomID = append(req.RandomID, c.nextRandomID)
	}
	return req
}

func (c *forwardCast) forward(userID int64, req *tg.MessagesForwardMessagesRequest) (*tg.Updates, error) {
	enc, err := api.ForwardMessagesForTest(c.s, userID, req)
	if err != nil {
		return nil, err
	}
	updates, ok := enc.(*tg.Updates)
	if !ok {
		return nil, fmt.Errorf("forward answered %T", enc)
	}
	return updates, nil
}

func (c *forwardCast) pts(t *testing.T) int {
	t.Helper()
	pts, err := c.s.ChannelState(context.Background(), c.channel.ID)
	if err != nil {
		t.Fatalf("channel pts: %v", err)
	}
	return pts
}

// posted returns the ids of the posts an answer carries, checking that each
// takes exactly the next pts step.
func posted(t *testing.T, updates *tg.Updates, after int) []int {
	t.Helper()
	var ids []int
	for _, update := range updates.Updates {
		up, ok := update.(*tg.UpdateNewChannelMessage)
		if !ok {
			continue
		}
		message, ok := up.Message.(*tg.Message)
		if !ok {
			t.Fatalf("posted update = %T", up.Message)
		}
		if up.PtsCount != 1 || up.Pts != after+len(ids)+1 {
			t.Fatalf("post %d pts = %d count %d, want %d count 1", len(ids), up.Pts, up.PtsCount, after+len(ids)+1)
		}
		ids = append(ids, message.ID)
	}
	return ids
}

func channelDifference(t *testing.T, s *store.Store, userID, channelID int64, pts int) *tg.UpdatesChannelDifference {
	t.Helper()
	enc, err := api.GetChannelDifferenceForTest(s, userID, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: api.InputChannel(userID, channelID), Filter: &tg.ChannelMessagesFilterEmpty{}, Pts: pts, Limit: 100,
	})
	if err != nil {
		t.Fatalf("channel difference: %v", err)
	}
	difference, ok := enc.(*tg.UpdatesChannelDifference)
	if !ok {
		t.Fatalf("channel difference = %T", enc)
	}
	return difference
}

func plainMessages(classes []tg.MessageClass) []*tg.Message {
	var out []*tg.Message
	for _, class := range classes {
		if message, ok := class.(*tg.Message); ok {
			out = append(out, message)
		}
	}
	return out
}

func refUserIDs(users []tg.UserClass) []int64 {
	ids := make([]int64, 0, len(users))
	for _, user := range users {
		ids = append(ids, user.GetID())
	}
	return ids
}

func chatIDsOf(chats []tg.ChatClass) []int64 {
	ids := make([]int64, 0, len(chats))
	for _, chat := range chats {
		ids = append(ids, chat.GetID())
	}
	return ids
}

func TestForwardIntoChannelFromEverySource(t *testing.T) {
	t.Parallel()
	for _, megagroup := range []bool{false, true} {
		t.Run(fmt.Sprintf("megagroup=%v", megagroup), func(t *testing.T) {
			t.Parallel()
			runForwardIntoChannelFromEverySource(t, megagroup)
		})
	}
}

// An admin forwards into a broadcast channel, a plain member into a supergroup.
func runForwardIntoChannelFromEverySource(t *testing.T, megagroup bool) {
	t.Helper()
	ctx := context.Background()
	s := openStore(t)
	c := newForwardCast(t, s, megagroup)
	forwarder := c.admin
	if megagroup {
		forwarder = c.member
	}
	other := mustUser(t, s, "+15555662005")

	stickerSet := getStickerSet(t, fullChannelDispatcher(s), other.ID, &tg.InputStickerSetShortName{ShortName: "twemoji_reactions"}, 0)
	stickerDocument, ok := stickerSet.Documents[0].(*tg.Document)
	if !ok {
		t.Fatalf("sticker document = %T", stickerSet.Documents[0])
	}
	sticker := stickerDocument.ID

	// Private chat.
	photo, file := savedForwardFile(t, s, other.ID, true), savedForwardFile(t, s, other.ID, false)
	chatText(t, s, forwarder.ID, other.ID, 101, "private text", 0)
	chatText(t, s, forwarder.ID, other.ID, 102, "private photo", photo.ID)
	chatText(t, s, forwarder.ID, other.ID, 103, "private file", file.ID)
	if _, _, _, _, err := s.SendStickerMessageWithEntities(ctx, other.ID, forwarder.ID, "", 104, sticker, 0, nil, store.QuoteRequest{}); err != nil {
		t.Fatalf("send private sticker: %v", err)
	}
	if _, err := s.SendUserAlbum(ctx, forwarder.ID, savedForwardAlbum(t, s, other.ID, 110)); err != nil {
		t.Fatalf("send private album: %v", err)
	}
	// Group.
	chat, err := s.CreateChat(ctx, other.ID, "source group", []int64{forwarder.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	for i, f := range []store.FanOut{
		{Text: "group text"},
		{Text: "group photo", FileID: savedForwardFile(t, s, other.ID, true).ID},
		{Text: "group file", FileID: savedForwardFile(t, s, other.ID, false).ID},
		{StickerDocumentID: &sticker},
	} {
		f.ChatID, f.FromID, f.RandomID = chat.ID, other.ID, 200+int64(i)
		if _, _, _, err := s.SendChatMessage(ctx, f); err != nil {
			t.Fatalf("send group: %v", err)
		}
	}
	if _, err := s.SendChatAlbum(ctx, chat.ID, savedForwardAlbum(t, s, other.ID, 210)); err != nil {
		t.Fatalf("send group album: %v", err)
	}
	// Another channel.
	source, err := s.CreateChannel(ctx, other.ID, "source channel", "", false)
	if err != nil {
		t.Fatalf("create source channel: %v", err)
	}
	joinByInvite(t, s, source, forwarder.ID)
	if _, _, _, err = s.PostChannelMessage(ctx, source.ID, other.ID, "channel text", 300, nil, 0); err != nil {
		t.Fatalf("post text: %v", err)
	}
	if _, _, _, err = s.PostChannelPhotoAs(ctx, source.ID, other.ID, 301, "channel photo", savedForwardFile(t, s, other.ID, true).ID, 0); err != nil {
		t.Fatalf("post photo: %v", err)
	}
	channelFile := savedForwardFile(t, s, other.ID, false).ID
	if _, _, _, err = s.PostChannelMessage(ctx, source.ID, other.ID, "channel file", 302, &channelFile, 0); err != nil {
		t.Fatalf("post file: %v", err)
	}
	if _, _, _, err = s.PostChannelStickerAsWithEntities(ctx, source.ID, other.ID, "", 303, sticker, 0, nil, store.QuoteRequest{}); err != nil {
		t.Fatalf("post sticker: %v", err)
	}
	if _, err = s.PostChannelAlbumAs(ctx, source.ID, savedForwardAlbum(t, s, other.ID, 310)); err != nil {
		t.Fatalf("post album: %v", err)
	}

	before := c.pts(t)
	var want []savedCopy
	var postedIDs []int
	for _, batch := range []struct {
		name string
		from tg.InputPeerClass
	}{
		{"private", api.InputPeerUser(forwarder.ID, other.ID)},
		{"group", api.InputPeerChat(forwarder.ID, chat.ID)},
		{"channel", api.InputPeerChannel(forwarder.ID, source.ID)},
	} {
		sources := oldestFirstHistory(t, s, forwarder.ID, batch.from)
		if len(sources) != 6 {
			t.Fatalf("%s sources = %d, want 6", batch.name, len(sources))
		}
		var ids []int
		for _, m := range sources {
			ids = append(ids, m.ID)
			copied := savedCopy{content: messageContent(t, m), header: fwdHeader(&tg.PeerUser{UserID: other.ID}, m.Date, 0, "")}
			if batch.name == "channel" {
				copied.header = fwdHeader(&tg.PeerChannel{ChannelID: source.ID}, m.Date, m.ID, "")
			}
			if groupedID, ok := m.GetGroupedID(); ok {
				copied.album, copied.sourceGroupedID = batch.name, groupedID
			}
			want = append(want, copied)
		}
		at := c.pts(t)
		updates, err := c.forward(forwarder.ID, c.request(forwarder.ID, batch.from, ids...))
		if err != nil {
			t.Fatalf("forward from %s: %v", batch.name, err)
		}
		got := posted(t, updates, at)
		if len(got) != len(ids) {
			t.Fatalf("forward from %s posted %v, want %d posts", batch.name, got, len(ids))
		}
		postedIDs = append(postedIDs, got...)
		answered := refUserIDs(updates.Users)
		if !megagroup && slices.Contains(answered, forwarder.ID) {
			t.Fatalf("broadcast answer names the admin: %v", answered)
		}
		if batch.name == "channel" {
			if !slices.Contains(chatIDsOf(updates.Chats), source.ID) {
				t.Fatalf("answer chats %v lack the source channel", chatIDsOf(updates.Chats))
			}
		} else if !slices.Contains(answered, other.ID) {
			t.Fatalf("answer users %v lack the original sender", answered)
		}
	}

	subscriber := c.owner
	peer := api.InputPeerChannel(subscriber.ID, c.channel.ID)
	difference := channelDifference(t, s, subscriber.ID, c.channel.ID, before)
	live := plainMessages(difference.NewMessages)
	assertCopies(t, "live", live, want)
	history := oldestFirstHistory(t, s, subscriber.ID, peer)
	assertCopies(t, "reload", history, want)
	for _, messages := range [][]*tg.Message{live, history} {
		for i, m := range messages {
			from, hasFrom := m.GetFromID()
			if m.ID != postedIDs[i] || m.Post == megagroup || hasFrom != megagroup {
				t.Fatalf("post %d = id %d post %v from %v", i, m.ID, m.Post, from)
			}
		}
	}
	if !slices.Contains(refUserIDs(difference.Users), other.ID) || !slices.Contains(chatIDsOf(difference.Chats), source.ID) {
		t.Fatalf("difference refs: users %v chats %v", refUserIDs(difference.Users), chatIDsOf(difference.Chats))
	}
	if !megagroup && slices.Contains(refUserIDs(difference.Users), forwarder.ID) {
		t.Fatalf("broadcast difference names the admin: %v", refUserIDs(difference.Users))
	}
	assertForwardRefsInReads(t, s, subscriber.ID, c.channel.ID, other.ID, source.ID)

	enc, err := api.GetPeerDialogsForTest(s, subscriber.ID, &tg.MessagesGetPeerDialogsRequest{
		Peers: []tg.InputDialogPeerClass{&tg.InputDialogPeer{Peer: peer}},
	})
	if err != nil {
		t.Fatalf("peer dialogs: %v", err)
	}
	dialogs, ok := enc.(*tg.MessagesPeerDialogs)
	if !ok || len(dialogs.Dialogs) != 1 {
		t.Fatalf("peer dialogs = %#v", enc)
	}
	dialog, ok := dialogs.Dialogs[0].(*tg.Dialog)
	if !ok || dialog.UnreadCount != len(want) || dialog.TopMessage != postedIDs[len(postedIDs)-1] {
		t.Fatalf("subscriber dialog = %+v, want %d unread", dialogs.Dialogs[0], len(want))
	}
}

// assertForwardRefsInReads checks that every other read of the channel's top
// post, a forward from the source channel, carries what its header names, and
// that a forward from a person carries that person.
func assertForwardRefsInReads(t *testing.T, s *store.Store, viewerID, channelID, senderID, sourceID int64) {
	t.Helper()
	peer := api.InputPeerChannel(viewerID, channelID)
	history := func() ([]tg.UserClass, []tg.ChatClass) {
		enc, err := api.GetHistoryForTest(s, viewerID, &tg.MessagesGetHistoryRequest{Peer: peer, Limit: 100})
		if err != nil {
			t.Fatalf("history: %v", err)
		}
		res, ok := enc.(*tg.MessagesChannelMessages)
		if !ok {
			t.Fatalf("history = %T", enc)
		}
		return res.Users, res.Chats
	}
	users, chats := history()
	if !slices.Contains(refUserIDs(users), senderID) || !slices.Contains(chatIDsOf(chats), sourceID) {
		t.Fatalf("history refs: users %v chats %v", refUserIDs(users), chatIDsOf(chats))
	}

	enc, err := api.GetDialogsForTest(s, viewerID)
	if err != nil {
		t.Fatalf("dialogs: %v", err)
	}
	dialogs, ok := enc.(*tg.MessagesDialogs)
	if !ok || !slices.Contains(chatIDsOf(dialogs.Chats), sourceID) {
		t.Fatalf("dialogs = %#v, want the source channel", enc)
	}
	enc, err = api.GetPeerDialogsForTest(s, viewerID, &tg.MessagesGetPeerDialogsRequest{
		Peers: []tg.InputDialogPeerClass{&tg.InputDialogPeer{Peer: peer}},
	})
	if err != nil {
		t.Fatalf("peer dialogs: %v", err)
	}
	peerDialogs, ok := enc.(*tg.MessagesPeerDialogs)
	if !ok || !slices.Contains(chatIDsOf(peerDialogs.Chats), sourceID) {
		t.Fatalf("peer dialogs = %#v, want the source channel", enc)
	}
}

// restrict sets a supergroup's default banned rights.
func (c *forwardCast) restrict(t *testing.T, rights ...string) {
	t.Helper()
	if _, _, err := c.s.SetChannelDefaultBannedRights(context.Background(), c.channel.ID, c.owner.ID, rights); err != nil {
		t.Fatalf("set default rights %v: %v", rights, err)
	}
}

// assertRefused forwards and requires the wire error and an unchanged channel.
func (c *forwardCast) assertRefused(t *testing.T, userID int64, req *tg.MessagesForwardMessagesRequest, want string) {
	t.Helper()
	before := c.pts(t)
	_, err := c.forward(userID, req)
	rpcError(t, err, want)
	if after := c.pts(t); after != before {
		t.Fatalf("refused forward moved the channel pts from %d to %d", before, after)
	}
}

func TestForwardIntoChannelRefusesWhoMayNotPost(t *testing.T) {
	t.Parallel()
	for _, megagroup := range []bool{false, true} {
		t.Run(fmt.Sprintf("megagroup=%v", megagroup), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s := openStore(t)
			c := newForwardCast(t, s, megagroup)
			former := mustUser(t, s, "+15555662006")
			banned := mustUser(t, s, "+15555662007")
			other := mustUser(t, s, "+15555662008")
			joinByInvite(t, s, c.channel, former.ID)
			joinByInvite(t, s, c.channel, banned.ID)
			if err := s.SetChannelRole(ctx, c.channel.ID, c.owner.ID, former.ID, 1); err != nil {
				t.Fatalf("promote: %v", err)
			}
			if err := s.SetChannelRole(ctx, c.channel.ID, c.owner.ID, former.ID, 0); err != nil {
				t.Fatalf("demote: %v", err)
			}
			if err := s.SetChannelBan(ctx, c.channel.ID, c.owner.ID, banned.ID, nil, true); err != nil {
				t.Fatalf("ban: %v", err)
			}

			refused := []store.User{banned, c.outsider}
			if !megagroup {
				// In a broadcast channel a subscriber and a former admin may not post.
				refused = append(refused, c.member, former)
			}
			for _, user := range refused {
				id := chatText(t, s, user.ID, other.ID, user.ID, "hello", 0)
				req := c.request(user.ID, api.InputPeerUser(user.ID, other.ID), id)
				c.assertRefused(t, user.ID, req, "PEER_ID_INVALID")
				_, err := api.SendMessageForTest(s, user.ID, &tg.MessagesSendMessageRequest{
					Peer: req.ToPeer, Message: "typed", RandomID: req.RandomID[0],
				})
				rpcError(t, err, "PEER_ID_INVALID")
			}
		})
	}
}

func TestForwardIntoSupergroupAppliesDefaultRestrictions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	c := newForwardCast(t, s, true)
	other := mustUser(t, s, "+15555662009")
	stickerSet := getStickerSet(t, fullChannelDispatcher(s), other.ID, &tg.InputStickerSetShortName{ShortName: "twemoji_reactions"}, 0)
	sticker, ok := stickerSet.Documents[0].(*tg.Document)
	if !ok {
		t.Fatalf("sticker document = %T", stickerSet.Documents[0])
	}
	from := api.InputPeerUser(c.member.ID, other.ID)
	text := chatText(t, s, c.member.ID, other.ID, 1, "text", 0)
	photo := chatText(t, s, c.member.ID, other.ID, 2, "photo", savedForwardFile(t, s, other.ID, true).ID)
	// A document upload records an empty subtype list; a file that recorded
	// none at all is refused under any subtype ban.
	document, err := s.AllocateAndCompleteFileWithUploadGrant(ctx, other.ID, 10, "text/plain", "notes.txt", 1<<30,
		[]string{}, nil, time.Hour, func(store.File) error { return nil })
	if err != nil {
		t.Fatalf("store document: %v", err)
	}
	file := chatText(t, s, c.member.ID, other.ID, 3, "file", document.ID)
	if _, _, _, _, err := s.SendStickerMessageWithEntities(ctx, other.ID, c.member.ID, "", 4, sticker.ID, 0, nil, store.QuoteRequest{}); err != nil {
		t.Fatalf("send sticker: %v", err)
	}
	history := oldestFirstHistory(t, s, c.member.ID, from)
	stickerID := history[len(history)-1].ID

	c.restrict(t, "send_media")
	for _, id := range []int{photo, file, stickerID} {
		c.assertRefused(t, c.member.ID, c.request(c.member.ID, from, id), "CHAT_WRITE_FORBIDDEN")
	}
	// The text ahead of the forbidden photo is not stored either.
	c.assertRefused(t, c.member.ID, c.request(c.member.ID, from, text, photo), "CHAT_WRITE_FORBIDDEN")
	if _, err := c.forward(c.member.ID, c.request(c.member.ID, from, text)); err != nil {
		t.Fatalf("text under a media ban: %v", err)
	}

	// Each subtype ban reads the stored media's own right: what it does not name
	// still goes through, and a batch holding what it names stores nothing.
	ids := map[string]int{"text": text, "photo": photo, "file": file, "sticker": stickerID}
	for right, banned := range map[string]string{"send_photos": "photo", "send_stickers": "sticker", "send_plain": "text"} {
		c.restrict(t, right)
		c.assertRefused(t, c.member.ID, c.request(c.member.ID, from, ids[banned]), "CHAT_WRITE_FORBIDDEN")
		for kind, id := range ids {
			if kind == banned {
				continue
			}
			c.assertRefused(t, c.member.ID, c.request(c.member.ID, from, id, ids[banned]), "CHAT_WRITE_FORBIDDEN")
			if _, err := c.forward(c.member.ID, c.request(c.member.ID, from, id)); err != nil {
				t.Fatalf("%s under a %s ban: %v", kind, right, err)
			}
		}
	}

	c.restrict(t, "send_messages")
	for _, id := range []int{text, photo, file, stickerID} {
		c.assertRefused(t, c.member.ID, c.request(c.member.ID, from, id), "CHAT_WRITE_FORBIDDEN")
	}
	adminFrom := api.InputPeerUser(c.admin.ID, other.ID)
	adminText := chatText(t, s, c.admin.ID, other.ID, 5, "for the admin", 0)
	if _, err := c.forward(c.admin.ID, c.request(c.admin.ID, adminFrom, adminText)); err != nil {
		t.Fatalf("admin under a send ban: %v", err)
	}
}

// A sticker whose set was deleted is answered as a send of it is.
func TestForwardIntoChannelRefusesDeletedStickerSet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	blobs := testBlobs(t)
	s := openStickerStore(t, blobs, pgtest.DSN(t))
	c := newForwardCast(t, s, false)
	other := mustUser(t, s, "+15555662011")
	h := fullChannelDispatcher(s)
	setID := createInstalledUserStickerSets(t, s, h, blobs, other.ID, "forward_deleted5662")[0]
	set := getStickerSet(t, h, other.ID, &tg.InputStickerSetShortName{ShortName: "forward_deleted5662"}, 0)
	sticker, ok := set.Documents[0].(*tg.Document)
	if !ok {
		t.Fatalf("sticker document = %T", set.Documents[0])
	}
	if _, _, _, _, err := s.SendStickerMessageWithEntities(ctx, other.ID, c.admin.ID, "", 1, sticker.ID, 0, nil, store.QuoteRequest{}); err != nil {
		t.Fatalf("send sticker: %v", err)
	}
	from := api.InputPeerUser(c.admin.ID, other.ID)
	history := oldestFirstHistory(t, s, c.admin.ID, from)
	if err := s.DeleteUserStickerSet(ctx, other.ID, setID); err != nil {
		t.Fatalf("delete sticker set: %v", err)
	}

	req := c.request(c.admin.ID, from, history[len(history)-1].ID)
	c.assertRefused(t, c.admin.ID, req, "MEDIA_INVALID")
	_, err := api.SendMediaForTest(s, c.admin.ID, blobs, api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: req.ToPeer, Media: &tg.InputMediaDocument{ID: sticker.AsInput()}, RandomID: req.RandomID[0],
	})
	rpcError(t, err, "MEDIA_INVALID")
}

func TestForwardIntoChannelRefusesUnreadableSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	c := newForwardCast(t, s, false)
	other := mustUser(t, s, "+15555662010")

	chat, err := s.CreateChat(ctx, other.ID, "not the admin's", []int64{c.outsider.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	c.assertRefused(t, c.admin.ID, c.request(c.admin.ID, api.InputPeerChat(c.admin.ID, chat.ID), 1), "PEER_ID_INVALID")

	public, err := s.CreateChannel(ctx, other.ID, "public source", "", false)
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	if err = s.EditChannelUsername(ctx, public.ID, other.ID, "forwardsource5662"); err != nil {
		t.Fatalf("set username: %v", err)
	}
	post, _, _, err := s.PostChannelMessage(ctx, public.ID, other.ID, "public text", 1, nil, 0)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	// Never joined.
	from := api.InputPeerChannel(c.admin.ID, public.ID)
	c.assertRefused(t, c.admin.ID, c.request(c.admin.ID, from, int(post.LocalID)), "PEER_ID_INVALID")

	joinByInvite(t, s, public, c.admin.ID)
	if _, _, err = s.DeleteChannelMessages(ctx, public.ID, other.ID, []int64{post.LocalID}); err != nil {
		t.Fatalf("delete post: %v", err)
	}
	c.assertRefused(t, c.admin.ID, c.request(c.admin.ID, from, int(post.LocalID)), "MESSAGE_ID_INVALID")

	// Posted before the admin joined, with the earlier history hidden.
	hidden, err := s.CreateChannel(ctx, other.ID, "hidden history source", "", true)
	if err != nil {
		t.Fatalf("create hidden source: %v", err)
	}
	if _, _, _, err = s.SetChannelPreHistoryHidden(ctx, hidden.ID, other.ID, true); err != nil {
		t.Fatalf("hide earlier history: %v", err)
	}
	earlier, _, _, err := s.PostChannelMessage(ctx, hidden.ID, other.ID, "before the admin", 2, nil, 0)
	if err != nil {
		t.Fatalf("post hidden: %v", err)
	}
	joinByInvite(t, s, hidden, c.admin.ID)
	from = api.InputPeerChannel(c.admin.ID, hidden.ID)
	c.assertRefused(t, c.admin.ID, c.request(c.admin.ID, from, int(earlier.LocalID)), "MESSAGE_ID_INVALID")
}

func TestForwardIntoChannelRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	c := newForwardCast(t, s, false)
	other := mustUser(t, s, "+15555662011")
	from := api.InputPeerUser(c.admin.ID, other.ID)
	first := chatText(t, s, c.admin.ID, other.ID, 1, "first", 0)
	second := chatText(t, s, c.admin.ID, other.ID, 2, "second", savedForwardFile(t, s, other.ID, false).ID)

	req := c.request(c.admin.ID, from, first, second)
	// The same random_id in one of the admin's chats must not answer for the channel.
	saved := *req
	saved.ToPeer = &tg.InputPeerSelf{}
	saved.ID, saved.RandomID = req.ID[:1], req.RandomID[:1]
	if _, err := api.ForwardMessagesForTest(s, c.admin.ID, &saved); err != nil {
		t.Fatalf("forward to self: %v", err)
	}
	// The two tokens go one to each item, and a retry takes none.
	limit := store.RateLimitConfig{Limit: 2, Window: time.Hour}
	limited := func(req *tg.MessagesForwardMessagesRequest) (*tg.Updates, error) {
		enc, err := api.ForwardMessagesForTestWithLimits(s, c.admin.ID, limit, req)
		if err != nil {
			return nil, err
		}
		updates, ok := enc.(*tg.Updates)
		if !ok {
			return nil, fmt.Errorf("forward answered %T", enc)
		}
		return updates, nil
	}
	before := c.pts(t)
	updates, err := limited(req)
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	want := posted(t, updates, before)
	if len(want) != 2 {
		t.Fatalf("posted %v, want two posts", want)
	}
	for range 2 {
		retried, err := limited(req)
		if err != nil {
			t.Fatalf("retry: %v", err)
		}
		if got := posted(t, retried, before); !slices.Equal(got, want) || c.pts(t) != before+2 {
			t.Fatalf("retry = %v at pts %d, want %v and nothing added", got, c.pts(t), want)
		}
		assertContainsMessageID(t, retried, req.RandomID, want)
	}
	_, err = limited(c.request(c.admin.ID, from, first))
	if _, ok := tgerr.AsFloodWait(err); !ok || c.pts(t) != before+2 {
		t.Fatalf("third item = %v at pts %d, want a flood wait at %d", err, c.pts(t), before+2)
	}

	// Another author's random_id is never answered with their post.
	ownerText := chatText(t, s, c.owner.ID, other.ID, 3, "owner's", 0)
	stolen := c.request(c.owner.ID, api.InputPeerUser(c.owner.ID, other.ID), ownerText)
	stolen.RandomID = req.RandomID[:1]
	c.assertRefused(t, c.owner.ID, stolen, "RANDOM_ID_DUPLICATE")

	if err = s.SetChannelRole(ctx, c.channel.ID, c.owner.ID, c.admin.ID, 0); err != nil {
		t.Fatalf("demote: %v", err)
	}
	c.assertRefused(t, c.admin.ID, req, "PEER_ID_INVALID")
}

// A batch that repeats a random_id answers the one post twice, each with its
// reactions counted once.
func TestForwardIntoChannelRetryOfRepeatedRandomIDCountsReactionsOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	c := newForwardCast(t, s, false)
	other := mustUser(t, s, "+15555662012")
	text := chatText(t, s, c.admin.ID, other.ID, 1, "once", 0)
	req := c.request(c.admin.ID, api.InputPeerUser(c.admin.ID, other.ID), text, text)
	req.RandomID[1] = req.RandomID[0]

	before := c.pts(t)
	updates, err := c.forward(c.admin.ID, req)
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	var localID int
	for _, update := range updates.Updates {
		if up, ok := update.(*tg.UpdateNewChannelMessage); ok {
			localID = up.Message.GetID()
		}
	}
	if _, err = s.SetChannelMessageReaction(ctx, c.channel.ID, c.member.ID, int64(localID), "\U0001f44d"); err != nil {
		t.Fatalf("react: %v", err)
	}

	retried, err := c.forward(c.admin.ID, req)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	var counts []int
	for _, update := range retried.Updates {
		up, ok := update.(*tg.UpdateNewChannelMessage)
		if !ok {
			continue
		}
		message, ok := up.Message.(*tg.Message)
		if !ok || len(message.Reactions.Results) != 1 {
			t.Fatalf("retried post = %v, want one reaction", up.Message)
		}
		counts = append(counts, message.Reactions.Results[0].Count)
	}
	if !slices.Equal(counts, []int{1, 1}) || c.pts(t) != before+1 {
		t.Fatalf("reaction counts = %v at pts %d, want [1 1] at %d", counts, c.pts(t), before+1)
	}
}

func assertContainsMessageID(t *testing.T, updates *tg.Updates, randomIDs []int64, ids []int) {
	t.Helper()
	got := map[int64]int{}
	for _, update := range updates.Updates {
		if up, ok := update.(*tg.UpdateMessageID); ok {
			got[up.RandomID] = up.ID
		}
	}
	for i, randomID := range randomIDs {
		if got[randomID] != ids[i] {
			t.Fatalf("random_id %d answered %d, want %d", randomID, got[randomID], ids[i])
		}
	}
}

func TestForwardIntoSlowModeSupergroup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	c := newForwardCast(t, s, true)
	other := mustUser(t, s, "+15555662012")
	from := api.InputPeerUser(c.member.ID, other.ID)
	first := chatText(t, s, c.member.ID, other.ID, 1, "first", 0)
	second := chatText(t, s, c.member.ID, other.ID, 2, "second", 0)
	if _, err := s.SendUserAlbum(ctx, c.member.ID, savedForwardAlbum(t, s, other.ID, 10)); err != nil {
		t.Fatalf("send album: %v", err)
	}
	history := oldestFirstHistory(t, s, c.member.ID, from)
	album := []int{history[len(history)-2].ID, history[len(history)-1].ID}
	if _, _, err := s.SetChannelSlowMode(ctx, c.channel.ID, c.owner.ID, 60); err != nil {
		t.Fatalf("set slow mode: %v", err)
	}

	c.assertRefused(t, c.member.ID, c.request(c.member.ID, from, first, second), "SLOWMODE_MULTI_MSGS_DISABLED")
	c.assertRefused(t, c.member.ID, c.request(c.member.ID, from, append(slices.Clone(album), first)...), "SLOWMODE_MULTI_MSGS_DISABLED")
	// An album's ids repeated are not one album.
	repeated := append(slices.Clone(album), album...)
	c.assertRefused(t, c.member.ID, c.request(c.member.ID, from, repeated...), "SLOWMODE_MULTI_MSGS_DISABLED")

	req := c.request(c.member.ID, from, album...)
	if _, err := c.forward(c.member.ID, req); err != nil {
		t.Fatalf("forward one album: %v", err)
	}
	// The forward counts as the member's last post.
	next := c.request(c.member.ID, from, first)
	before := c.pts(t)
	_, err := c.forward(c.member.ID, next)
	var rpc *tgerr.Error
	if !errors.As(err, &rpc) || rpc.Code != 420 || rpc.Type != "SLOWMODE_WAIT" {
		t.Fatalf("forward inside the window = %v, want 420 SLOWMODE_WAIT", err)
	}
	_, err = api.SendMessageForTest(s, c.member.ID, &tg.MessagesSendMessageRequest{
		Peer: next.ToPeer, Message: "typed", RandomID: 99,
	})
	if !errors.As(err, &rpc) || rpc.Type != "SLOWMODE_WAIT" || c.pts(t) != before {
		t.Fatalf("send after forward = %v, want 420 SLOWMODE_WAIT", err)
	}
	// A retry of what is stored is not a new post.
	if _, err = c.forward(c.member.ID, req); err != nil {
		t.Fatalf("retry inside the window: %v", err)
	}

	adminFirst := chatText(t, s, c.admin.ID, other.ID, 3, "admin one", 0)
	adminSecond := chatText(t, s, c.admin.ID, other.ID, 4, "admin two", 0)
	adminReq := c.request(c.admin.ID, api.InputPeerUser(c.admin.ID, other.ID), adminFirst, adminSecond)
	if _, err = c.forward(c.admin.ID, adminReq); err != nil {
		t.Fatalf("admin under slow mode: %v", err)
	}
}

func TestForwardIntoSignedChannelAndPrivateSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	c := newForwardCast(t, s, false)
	if _, err := api.UpdateProfileForTest(s, c.admin.ID, &tg.AccountUpdateProfileRequest{FirstName: "Ada", LastName: "Admin"}); err != nil {
		t.Fatalf("name admin: %v", err)
	}
	if _, _, err := s.SetChannelSignatures(ctx, c.channel.ID, c.owner.ID, true); err != nil {
		t.Fatalf("enable signatures: %v", err)
	}
	other := mustUser(t, s, "+15555662013")
	source, err := s.CreateChannel(ctx, other.ID, "private source", "", false)
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	joinByInvite(t, s, source, c.admin.ID)
	post, _, _, err := s.PostChannelMessage(ctx, source.ID, other.ID, "private post", 1, nil, 0)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	if _, err = c.forward(c.admin.ID, c.request(c.admin.ID, api.InputPeerChannel(c.admin.ID, source.ID), int(post.LocalID))); err != nil {
		t.Fatalf("forward: %v", err)
	}
	enc, err := api.GetHistoryForTest(s, c.member.ID, &tg.MessagesGetHistoryRequest{
		Peer: api.InputPeerChannel(c.member.ID, c.channel.ID), Limit: 10,
	})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	res, ok := enc.(*tg.MessagesChannelMessages)
	if !ok {
		t.Fatalf("history = %T", enc)
	}
	messages := plainMessages(res.Messages)
	if len(messages) != 1 {
		t.Fatalf("posts = %d, want 1", len(messages))
	}
	if author, _ := messages[0].GetPostAuthor(); author != "Ada Admin" {
		t.Fatalf("post_author = %q, want the forwarder's signature", author)
	}
	fwd, ok := messages[0].GetFwdFrom()
	if !ok {
		t.Fatal("no forward header")
	}
	if from, _ := fwd.GetFromID(); from.String() != (&tg.PeerChannel{ChannelID: source.ID}).String() {
		t.Fatalf("header from = %v, want the source channel", from)
	}
	for _, chat := range res.Chats {
		if chat.GetID() != source.ID {
			continue
		}
		var buf bin.Buffer
		if err := chat.Encode(&buf); err != nil {
			t.Fatalf("encode source chat: %v", err)
		}
		if strings.Contains(string(buf.Buf), "private source") {
			t.Fatalf("a stranger sees the private source's title: %#v", chat)
		}
	}
	if slices.Contains(refUserIDs(res.Users), other.ID) {
		t.Fatalf("broadcast source author reached users: %v", refUserIDs(res.Users))
	}
}

func TestForwardedPostCannotBeEdited(t *testing.T) {
	t.Parallel()
	for name, megagroup := range map[string]bool{"channel": false, "supergroup": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s := openStore(t)
			c := newForwardCast(t, s, megagroup)
			forwarder := c.admin
			if megagroup {
				forwarder = c.member
			}
			author := mustUser(t, s, "+15555662015")
			file, err := s.AllocateAndCompleteFile(
				ctx, author.ID, 7, "video/mp4", "clip.mp4", api.TestMaxUserStorageBytes,
				[]string{"send_videos"}, nil, func(store.File) error { return nil },
			)
			if err != nil {
				t.Fatalf("allocate video: %v", err)
			}
			from := api.InputPeerUser(forwarder.ID, author.ID)
			text := chatText(t, s, forwarder.ID, author.ID, 1, "forwarded text", 0)
			captioned := chatText(t, s, forwarder.ID, author.ID, 2, "forwarded caption", file.ID)
			before := c.pts(t)
			updates, err := c.forward(forwarder.ID, c.request(forwarder.ID, from, text, captioned))
			if err != nil {
				t.Fatalf("forward: %v", err)
			}
			ids := posted(t, updates, before)
			if len(ids) != 2 {
				t.Fatalf("posts = %d, want 2", len(ids))
			}
			localIDs := []int64{int64(ids[0]), int64(ids[1])}
			stored, err := s.ChannelMessages(ctx, c.channel.ID, localIDs)
			if err != nil {
				t.Fatalf("load posts: %v", err)
			}
			pts := c.pts(t)

			editors := map[string]int64{"creator": c.owner.ID, "admin": c.admin.ID, "forwarder": forwarder.ID}
			for who, userID := range editors {
				for _, id := range ids {
					req := &tg.MessagesEditMessageRequest{Peer: api.InputPeerChannel(userID, c.channel.ID), ID: id}
					req.SetMessage("rewritten")
					_, err := api.EditMessageForTest(s, userID, req)
					var rpcErr *tgerr.Error
					if !errors.As(err, &rpcErr) || rpcErr.Code != 400 || rpcErr.Message != "MESSAGE_ID_INVALID" {
						t.Errorf("%s edit of post %d: err = %v, want 400 MESSAGE_ID_INVALID", who, id, err)
					}
				}
			}

			after, err := s.ChannelMessages(ctx, c.channel.ID, localIDs)
			if err != nil {
				t.Fatalf("reload posts: %v", err)
			}
			if !reflect.DeepEqual(after, stored) {
				t.Errorf("refused edits changed the posts: %+v, want %+v", after, stored)
			}
			if got := c.pts(t); got != pts {
				t.Errorf("refused edits moved the channel pts from %d to %d", pts, got)
			}
		})
	}
}

// Somebody reading a public channel without joining gets the forward header and
// what it names, as a stranger to them, and may not forward into the channel.
func TestForwardedPostsReachPublicReaderAsStrangers(t *testing.T) {
	t.Parallel()
	for _, megagroup := range []bool{false, true} {
		t.Run(fmt.Sprintf("megagroup=%v", megagroup), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s := openStore(t)
			c := newForwardCast(t, s, megagroup)
			other := mustUser(t, s, "+15555662020")
			if _, err := api.UpdateProfileForTest(s, other.ID, &tg.AccountUpdateProfileRequest{FirstName: "Unmet Sender"}); err != nil {
				t.Fatalf("name sender: %v", err)
			}
			if err := s.EditChannelUsername(ctx, c.channel.ID, c.owner.ID, fmt.Sprintf("forwardpublic5662%v", megagroup)); err != nil {
				t.Fatalf("set username: %v", err)
			}
			source, err := s.CreateChannel(ctx, other.ID, "unlisted origin", "", false)
			if err != nil {
				t.Fatalf("create source: %v", err)
			}
			joinByInvite(t, s, source, c.admin.ID)
			post, _, _, err := s.PostChannelMessage(ctx, source.ID, other.ID, "from the source", 1, nil, 0)
			if err != nil {
				t.Fatalf("post: %v", err)
			}
			text := chatText(t, s, c.admin.ID, other.ID, 2, "from the sender", 0)
			before := c.pts(t)
			ids := make([]int, 0, 2)
			for _, req := range []*tg.MessagesForwardMessagesRequest{
				c.request(c.admin.ID, api.InputPeerUser(c.admin.ID, other.ID), text),
				c.request(c.admin.ID, api.InputPeerChannel(c.admin.ID, source.ID), int(post.LocalID)),
			} {
				at := c.pts(t)
				updates, err := c.forward(c.admin.ID, req)
				if err != nil {
					t.Fatalf("forward: %v", err)
				}
				ids = append(ids, posted(t, updates, at)...)
			}

			reader := c.outsider
			assertRefs := func(read string, messages []tg.MessageClass, users []tg.UserClass, chats []tg.ChatClass) {
				t.Helper()
				forwards := 0
				for _, m := range plainMessages(messages) {
					if _, ok := m.GetFwdFrom(); ok {
						forwards++
					}
				}
				if forwards != 2 {
					t.Fatalf("%s forwards = %d, want 2", read, forwards)
				}
				if !slices.Contains(refUserIDs(users), other.ID) || !slices.Contains(chatIDsOf(chats), source.ID) {
					t.Fatalf("%s refs: users %v chats %v", read, refUserIDs(users), chatIDsOf(chats))
				}
				var buf bin.Buffer
				for _, user := range users {
					if err := user.Encode(&buf); err != nil {
						t.Fatalf("encode user: %v", err)
					}
				}
				for _, chat := range chats {
					if err := chat.Encode(&buf); err != nil {
						t.Fatalf("encode chat: %v", err)
					}
				}
				for _, hidden := range []string{"Unmet Sender", "unlisted origin"} {
					if strings.Contains(string(buf.Buf), hidden) {
						t.Fatalf("%s shows %q to a stranger: %#v %#v", read, hidden, users, chats)
					}
				}
			}
			peer := api.InputPeerChannel(reader.ID, c.channel.ID)
			requested := make([]tg.InputMessageClass, len(ids))
			for i, id := range ids {
				requested[i] = &tg.InputMessageID{ID: id}
			}
			for name, req := range map[string]bin.Encoder{
				"history": &tg.MessagesGetHistoryRequest{Peer: peer, Limit: 10},
				"by id":   &tg.ChannelsGetMessagesRequest{Channel: api.InputChannel(reader.ID, c.channel.ID), ID: requested},
			} {
				enc, err := api.PublicChannelReadForTest(s, reader.ID, req, nil)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				res, ok := enc.(*tg.MessagesChannelMessages)
				if !ok {
					t.Fatalf("%s = %T", name, enc)
				}
				assertRefs(name, res.Messages, res.Users, res.Chats)
			}
			difference := channelDifference(t, s, reader.ID, c.channel.ID, before)
			assertRefs("difference", difference.NewMessages, difference.Users, difference.Chats)

			id := chatText(t, s, reader.ID, other.ID, 3, "uninvited", 0)
			c.assertRefused(t, reader.ID, c.request(reader.ID, api.InputPeerUser(reader.ID, other.ID), id), "PEER_ID_INVALID")
		})
	}
}

func TestForwardServiceMessageIsRefusedEverywhere(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	c := newForwardCast(t, s, false)
	other := mustUser(t, s, "+15555662014")
	chat, err := s.CreateChat(ctx, c.admin.ID, "service source", []int64{other.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	if _, _, _, err = s.SendChatMessage(ctx, store.FanOut{
		ChatID: chat.ID, FromID: c.admin.ID, Text: "service source", Action: store.ChatActionCreate,
	}); err != nil {
		t.Fatalf("group created message: %v", err)
	}
	photo, err := s.AllocateAndCompletePhotoFile(ctx, c.admin.ID, 19, "image/jpeg", "group.jpg", api.TestMaxUserStorageBytes,
		func(store.File) (store.PhotoDimensions, error) {
			return store.PhotoDimensions{Width: 640, Height: 480}, nil
		})
	if err != nil {
		t.Fatalf("assemble photo: %v", err)
	}
	if _, _, _, _, err = s.SetChatPhoto(ctx, chat.ID, c.admin.ID, photo.ID); err != nil {
		t.Fatalf("set chat photo: %v", err)
	}
	if _, _, _, err = s.SendChatMessage(ctx, store.FanOut{ChatID: chat.ID, FromID: c.admin.ID, RandomID: 1, Text: "real"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	from := api.InputPeerChat(c.admin.ID, chat.ID)
	enc, err := api.GetHistoryForTest(s, c.admin.ID, &tg.MessagesGetHistoryRequest{Peer: from, Limit: 10})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	var services []int
	var ordinary int
	switch res := enc.(type) {
	case *tg.MessagesMessages:
		for _, class := range res.Messages {
			switch m := class.(type) {
			case *tg.MessageService:
				services = append(services, m.ID)
			case *tg.Message:
				ordinary = m.ID
			}
		}
	default:
		t.Fatalf("history = %T", enc)
	}
	if len(services) != 2 || ordinary == 0 {
		t.Fatalf("services = %v ordinary = %d", services, ordinary)
	}
	destinationChat, err := s.CreateChat(ctx, c.admin.ID, "service destination", []int64{other.ID})
	if err != nil {
		t.Fatalf("create destination chat: %v", err)
	}

	before := c.pts(t)
	randomID := int64(1000)
	for _, to := range []tg.InputPeerClass{
		&tg.InputPeerSelf{},
		api.InputPeerUser(c.admin.ID, other.ID),
		api.InputPeerChat(c.admin.ID, destinationChat.ID),
		api.InputPeerChannel(c.admin.ID, c.channel.ID),
	} {
		for _, ids := range [][]int{{services[0]}, {services[1]}, {ordinary, services[0]}} {
			state := ownerUpdateState(t, s, c.admin.ID)
			req := &tg.MessagesForwardMessagesRequest{FromPeer: from, ID: ids, ToPeer: to}
			for range ids {
				randomID++
				req.RandomID = append(req.RandomID, randomID)
			}
			_, err := api.ForwardMessagesForTest(s, c.admin.ID, req)
			rpcError(t, err, "MESSAGE_ID_INVALID")
			if after := ownerUpdateState(t, s, c.admin.ID); after.Pts != state.Pts || c.pts(t) != before {
				t.Fatalf("refused forward to %T stored something", to)
			}
		}
	}
}

func TestForwardIntoDemoGeneralChat(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	general := createGeneralChat(t, s)
	other := mustUser(t, s, "+15555662015")
	newMember := func(phone string) store.User {
		t.Helper()
		user := mustUser(t, s, phone)
		if _, _, err := s.JoinChannelByUsername(ctx, general.ID, user.ID); err != nil {
			t.Fatalf("join General: %v", err)
		}
		return user
	}
	randomID := int64(5000)
	forward := func(userID int64, ids ...int) error {
		req := &tg.MessagesForwardMessagesRequest{
			FromPeer: api.InputPeerUser(userID, other.ID), ID: ids, ToPeer: api.InputPeerChannel(userID, general.ID),
		}
		for range ids {
			randomID++
			req.RandomID = append(req.RandomID, randomID)
		}
		_, err := api.ForwardMessagesForTestWithDemoGeneralChat(s, userID, req, nil)
		return err
	}
	pts := func() int {
		t.Helper()
		value, err := s.ChannelState(ctx, general.ID)
		if err != nil {
			t.Fatalf("General pts: %v", err)
		}
		return value
	}
	refused := func(userID int64, want string, ids ...int) {
		t.Helper()
		before := pts()
		assertRefusal(t, forward(userID, ids...), want)
		if pts() != before {
			t.Fatalf("refused forward with %s stored a post", want)
		}
	}

	// A file is refused for everybody, the creator included.
	document := savedForwardFile(t, s, other.ID, false)
	for _, userID := range []int64{general.CreatorID, newMember("+15555662016").ID} {
		text := chatText(t, s, userID, other.ID, userID*10+1, "ahead of the file", 0)
		file := chatText(t, s, userID, other.ID, userID*10+2, "file", document.ID)
		refused(userID, "PEER_ID_INVALID", file)
		refused(userID, "PEER_ID_INVALID", text, file)
	}

	member := newMember("+15555662017")
	long := chatText(t, s, member.ID, other.ID, 1, strings.Repeat("x", 1001), 0)
	refused(member.ID, "MESSAGE_TOO_LONG", long)
	same := chatText(t, s, member.ID, other.ID, 2, "same note", 0)
	refused(member.ID, "FLOOD_WAIT_30", same, same)
	if err := forward(member.ID, same); err != nil {
		t.Fatalf("first forward: %v", err)
	}
	refused(member.ID, "FLOOD_WAIT", same)

	// Five a minute, counted per item.
	limited := newMember("+15555662018")
	notes := make([]int, 0, 6)
	for i := range 6 {
		notes = append(notes, chatText(t, s, limited.ID, other.ID, int64(100+i), fmt.Sprintf("note %d", i), 0))
	}
	if err := forward(limited.ID, notes[:5]...); err != nil {
		t.Fatalf("five forwards: %v", err)
	}
	before := pts()
	var rpc *tgerr.Error
	if err := forward(limited.ID, notes[5]); !errors.As(err, &rpc) || rpc.Type != "FLOOD_WAIT" || pts() != before {
		t.Fatalf("sixth forward = %v, want FLOOD_WAIT", err)
	}
}

// A demotion or ban that commits while a forward's write transaction waits for
// the caller's participant row refuses the forward. It drives the write itself:
// the handler's retry lookup takes the same lock first and would hide its loss.
func TestForwardIntoChannelSeesRightsLostWhileItRuns(t *testing.T) {
	t.Parallel()
	for name, mutation := range map[string]string{
		"demotion": `UPDATE channel_participants SET role = 0 WHERE channel_id = $1 AND user_id = $2`,
		"ban":      `UPDATE channel_participants SET banned_until = now() + interval '1 hour' WHERE channel_id = $1 AND user_id = $2`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			dsn := pgtest.DSN(t)
			applicationName := "forward_into_channel_" + name
			s := openStoreWithApplicationName(t, dsn, applicationName)
			c := newForwardCast(t, s, false)
			other := mustUser(t, s, "+15555662019")
			sources := []store.ForwardSource{{FromID: other.ID, Date: time.Now(), Text: "text", SourceID: 1}}
			posts := func() int {
				t.Helper()
				history, err := s.ChannelHistory(ctx, c.channel.ID, 0, 100)
				if err != nil {
					t.Fatalf("history: %v", err)
				}
				return len(history)
			}
			beforePosts, beforePts := posts(), c.pts(t)
			blocker, blockerPID := beginForwardRaceTransaction(t, ctx, dsn, mutation, c.channel.ID, c.admin.ID)

			done := make(chan error, 1)
			go func() {
				_, err := s.ForwardChannelMessages(ctx, c.channel.ID, c.admin.ID, sources, []int64{1}, store.ChannelForwardOptions{})
				done <- err
			}()
			observer, err := pgx.Connect(ctx, dsn)
			if err != nil {
				t.Fatalf("connect observer: %v", err)
			}
			defer func() {
				if err := observer.Close(ctx); err != nil {
					t.Errorf("close observer: %v", err)
				}
			}()
			waitForChannelLockWaiter(t, ctx, observer, applicationName, blockerPID, blockerPID)
			if err := blocker.Commit(ctx); err != nil {
				t.Fatalf("commit %s: %v", name, err)
			}
			if err := <-done; !errors.Is(err, store.ErrNotMember) {
				t.Fatalf("forward after %s = %v, want ErrNotMember", name, err)
			}
			if afterPosts, afterPts := posts(), c.pts(t); afterPosts != beforePosts || afterPts != beforePts {
				t.Fatalf("forward after %s left %d posts at pts %d, want %d at %d", name, afterPosts, afterPts, beforePosts, beforePts)
			}
		})
	}
}

// A poll in a channel is linked to its post and does not travel with it, so a
// batch that holds one is refused whole.
func TestForwardChannelPollIntoChannelIsRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	c := newForwardCast(t, s, false)
	other := mustUser(t, s, "+15555662020")
	source, err := s.CreateChannel(ctx, other.ID, "poll source", "", false)
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	joinByInvite(t, s, source, c.admin.ID)
	text, _, _, err := s.PostChannelMessage(ctx, source.ID, other.ID, "ahead of the poll", 1, nil, 0)
	if err != nil {
		t.Fatalf("post text: %v", err)
	}
	poll, _, pts, duplicate, err := s.PostChannelPollAs(ctx, source.ID, other.ID, 2, "caption", store.PollDraft{
		Question: []byte("Which?"),
		Answers:  []store.PollAnswer{{Option: []byte("a"), Text: []byte("A")}, {Option: []byte("b"), Text: []byte("B")}},
	}, 0, store.QuoteRequest{})
	if err != nil || duplicate || pts == 0 {
		t.Fatalf("post poll: pts %d, duplicate %v, %v", pts, duplicate, err)
	}
	before := c.pts(t)
	from := api.InputPeerChannel(c.admin.ID, source.ID)
	for name, ids := range map[string][]int{
		"alone": {int(poll.LocalID)},
		"mixed": {int(text.LocalID), int(poll.LocalID)},
	} {
		_, err = c.forward(c.admin.ID, c.request(c.admin.ID, from, ids...))
		rpcError(t, err, "MESSAGE_ID_INVALID")
		if c.pts(t) != before {
			t.Fatalf("%s: a refused poll forward stored a post", name)
		}
	}
}

// A photo sent outside General is stored without a content digest. General
// still knows its bytes, whichever upload and random_id bring them.
func TestForwardIntoDemoGeneralChatRefusesRepeatedPhotoWithoutDigest(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("blob store: %v", err)
	}
	general := createGeneralChat(t, s)
	other := mustUser(t, s, "+15555662021")
	member := mustUser(t, s, "+15555662022")
	if _, _, err = s.JoinChannelByUsername(ctx, general.ID, member.ID); err != nil {
		t.Fatalf("join General: %v", err)
	}
	randomID := int64(7000)
	photo := func(content string, keepBytes bool) int {
		t.Helper()
		file, _, err := s.AllocateAndCompletePhotoFileWithDerivatives(ctx, other.ID, int64(len(content)), "image/jpeg", "photo.jpg", 1<<30,
			func(store.File) (store.PhotoAssembly, error) {
				return store.PhotoAssembly{Dimensions: store.PhotoDimensions{Width: 640, Height: 480}}, nil
			})
		if err != nil || len(file.ContentSHA256) != 0 {
			t.Fatalf("store photo = digest %x, %v", file.ContentSHA256, err)
		}
		if keepBytes {
			if _, err = blobs.Put(ctx, blob.Key(file.ID), strings.NewReader(content)); err != nil {
				t.Fatalf("store photo bytes: %v", err)
			}
		}
		randomID++
		return chatText(t, s, member.ID, other.ID, randomID, "", file.ID)
	}
	forward := func(ids ...int) error {
		req := &tg.MessagesForwardMessagesRequest{
			FromPeer: api.InputPeerUser(member.ID, other.ID), ID: ids, ToPeer: api.InputPeerChannel(member.ID, general.ID),
		}
		for range ids {
			randomID++
			req.RandomID = append(req.RandomID, randomID)
		}
		_, err := api.ForwardMessagesForTestWithDemoGeneralChat(s, member.ID, req, blobs)
		return err
	}
	refused := func(want string, ids ...int) {
		t.Helper()
		before, err := s.ChannelState(ctx, general.ID)
		if err != nil {
			t.Fatalf("General pts: %v", err)
		}
		assertRefusal(t, forward(ids...), want)
		if after, err := s.ChannelState(ctx, general.ID); err != nil || after != before {
			t.Fatalf("refused forward with %s moved pts %d to %d: %v", want, before, after, err)
		}
	}

	first, again := photo("one picture", true), photo("one picture", true)
	refused("FLOOD_WAIT_30", first, again)
	if err = forward(first); err != nil {
		t.Fatalf("first forward: %v", err)
	}
	refused("FLOOD_WAIT", first)
	refused("FLOOD_WAIT", again)
	refused("INTERNAL", photo("lost bytes", false))
	if err = forward(photo("another picture", true)); err != nil {
		t.Fatalf("another photo: %v", err)
	}
}

// Reading the sources of a forward from a chat takes the same statements for
// one message as for sixty.
func TestForwardIntoChannelSourceReadsDoNotGrowWithMessages(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	counter := &statementCounter{}
	s, dsn := openStoreDSNWithOptions(t, store.WithQueryTracer(counter))
	c := newForwardCast(t, s, false)
	chat, err := s.CreateChat(ctx, c.owner.ID, "source", []int64{c.member.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	for i := range 60 {
		if _, _, _, _, err = s.SendMessage(ctx, c.member.ID, c.owner.ID, "private", int64(i+1), 0, 0); err != nil {
			t.Fatalf("send private: %v", err)
		}
		if _, _, _, err = s.SendChatMessage(ctx, store.FanOut{
			FromID: c.member.ID, ChatID: chat.ID, Text: "group", RandomID: int64(1000 + i),
		}); err != nil {
			t.Fatalf("send group: %v", err)
		}
	}

	for name, from := range map[string]tg.InputPeerClass{
		"private": api.InputPeerUser(c.owner.ID, c.member.ID),
		"group":   &tg.InputPeerChat{ChatID: chat.ID},
	} {
		var ids []int
		for _, message := range oldestFirstHistory(t, s, c.owner.ID, from) {
			ids = append(ids, message.ID)
		}
		if name == "group" {
			// The oldest is the service message of the group's creation.
			ids = ids[len(ids)-60:]
		}
		if len(ids) != 60 {
			t.Fatalf("%s history = %d messages", name, len(ids))
		}
		statements := func(n int) int64 {
			t.Helper()
			req := c.request(c.owner.ID, from, ids[:n]...)
			counter.statements.Store(0)
			updates, err := c.forward(c.owner.ID, req)
			count := counter.statements.Load()
			if err != nil {
				t.Fatalf("%s: forward %d: %v", name, n, err)
			}
			if got := len(posted(t, updates, c.pts(t)-n)); got != n {
				t.Fatalf("%s: forward %d posted %d", name, n, got)
			}
			return count
		}
		one, sixty := statements(1), statements(60)
		if one != sixty {
			t.Errorf("%s: statements = %d for one message, %d for 60", name, one, sixty)
		}
		if !strings.HasPrefix(dsn, "sqlite:") && one == 0 {
			t.Fatal("the tracer saw no statements")
		}
	}
}

type readCountingBlobs struct {
	blob.Store

	reads atomic.Int64
}

func (b *readCountingBlobs) ReadAt(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	b.reads.Add(1)
	return b.Store.ReadAt(ctx, key, offset, length)
}

// photoWithoutDigest is a stored photo row that no upload hashed.
func photoWithoutDigest(t *testing.T, s *store.Store, ownerID, size int64) store.File {
	t.Helper()
	file, _, err := s.AllocateAndCompletePhotoFileWithDerivatives(context.Background(), ownerID, size, "image/jpeg", "photo.jpg", 1<<30,
		func(store.File) (store.PhotoAssembly, error) {
			return store.PhotoAssembly{Dimensions: store.PhotoDimensions{Width: 640, Height: 480}}, nil
		})
	if err != nil || len(file.ContentSHA256) != 0 {
		t.Fatalf("store photo = digest %x, %v", file.ContentSHA256, err)
	}
	return file
}

// Photos another request posts while a forward runs are neither hashed for it
// nor counted against General's budget.
func TestForwardIntoDemoGeneralChatHashesOnlyWhatItStillPosts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// The sources are read between the retry lookup and the write.
	overlap := &beforeQuery{name: "MessagesByOwnerLocalIDs"}
	s, _ := openStoreDSNWithOptions(t, store.WithQueryTracer(overlap))
	general := createGeneralChat(t, s)
	other := mustUser(t, s, "+15555662104")
	member := mustUser(t, s, "+15555662105")
	if _, _, err := s.JoinChannelByUsername(ctx, general.ID, member.ID); err != nil {
		t.Fatalf("join General: %v", err)
	}
	blobs := &readCountingBlobs{Store: newBlobs(t)}
	ids, randomIDs := make([]int, 0, 6), make([]int64, 0, 6)
	for i := range 6 {
		content := fmt.Sprintf("picture %d", i)
		file := photoWithoutDigest(t, s, other.ID, int64(len(content)))
		if _, err := blobs.Put(ctx, blob.Key(file.ID), strings.NewReader(content)); err != nil {
			t.Fatalf("store photo bytes: %v", err)
		}
		ids = append(ids, chatText(t, s, member.ID, other.ID, int64(1+i), "", file.ID))
		randomIDs = append(randomIDs, int64(9301+i))
	}
	request := func(n int) *tg.MessagesForwardMessagesRequest {
		return &tg.MessagesForwardMessagesRequest{
			FromPeer: api.InputPeerUser(member.ID, other.ID), ToPeer: api.InputPeerChannel(member.ID, general.ID),
			ID: ids[:n], RandomID: randomIDs[:n],
		}
	}
	// General's limits do not apply to the tailnet, so five go through unhashed.
	var tailnetErr error
	tailnetForward := func() {
		_, tailnetErr = api.ForwardMessagesForTestWithDemoGeneralChatFromTailnet(s, member.ID, request(5), blobs)
	}
	before, err := s.ChannelState(ctx, general.ID)
	if err != nil {
		t.Fatalf("General pts: %v", err)
	}

	overlap.hook = tailnetForward
	_, err = api.ForwardMessagesForTestWithDemoGeneralChat(s, member.ID, request(6), blobs)
	if overlap.hook != nil || tailnetErr != nil {
		t.Fatalf("overlapping forward: not run %t, %v", overlap.hook != nil, tailnetErr)
	}
	if err != nil {
		t.Fatalf("forward with one photo left to post: %v", err)
	}
	if got := blobs.reads.Load(); got != 1 {
		t.Errorf("blob reads = %d, want 1", got)
	}
	if after, err := s.ChannelState(ctx, general.ID); err != nil || after != before+6 {
		t.Fatalf("pts = %d, %v, want five from the tailnet and one more than %d", after, err, before)
	}
}

// A channel's service message is refused before General reads any photo of the
// batch.
func TestForwardChannelServiceMessageIntoGeneralReadsNoBlob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	general := createGeneralChat(t, s)
	author := mustUser(t, s, "+15555662023")
	member := mustUser(t, s, "+15555662024")
	if _, _, err := s.JoinChannelByUsername(ctx, general.ID, member.ID); err != nil {
		t.Fatalf("join General: %v", err)
	}
	source, err := s.CreateChannel(ctx, author.ID, "photo source", "", false)
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	joinByInvite(t, s, source, member.ID)
	// Neither photo has bytes in the blob store, so any read of one fails.
	posted := photoWithoutDigest(t, s, author.ID, 10)
	post, _, _, err := s.PostChannelMessage(ctx, source.ID, author.ID, "", 1, &posted.ID, 0)
	if err != nil {
		t.Fatalf("post photo: %v", err)
	}
	avatar := photoWithoutDigest(t, s, author.ID, 10)
	changed, _, service, _, err := s.SetChannelPhoto(ctx, source.ID, author.ID, avatar.ID)
	if err != nil || !changed {
		t.Fatalf("set channel photo: %v", err)
	}
	before, err := s.ChannelState(ctx, general.ID)
	if err != nil {
		t.Fatalf("General pts: %v", err)
	}

	blobs := &readCountingBlobs{Store: newBlobs(t)}
	_, err = api.ForwardMessagesForTestWithDemoGeneralChat(s, member.ID, &tg.MessagesForwardMessagesRequest{
		FromPeer: api.InputPeerChannel(member.ID, source.ID), ToPeer: api.InputPeerChannel(member.ID, general.ID),
		ID: []int{int(post.LocalID), int(service.LocalID)}, RandomID: []int64{8001, 8002},
	}, blobs)
	rpcError(t, err, "MESSAGE_ID_INVALID")
	if got := blobs.reads.Load(); got != 0 {
		t.Errorf("blob reads = %d, want 0", got)
	}
	if after, err := s.ChannelState(ctx, general.ID); err != nil || after != before {
		t.Fatalf("refused forward moved pts %d to %d: %v", before, after, err)
	}
}

// A photo the source group's hidden history keeps from the caller is refused
// before General reads it.
func TestForwardHiddenPhotoIntoGeneralReadsNoBlob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	general := createGeneralChat(t, s)
	author := mustUser(t, s, "+15555662027")
	member := mustUser(t, s, "+15555662028")
	if _, _, err := s.JoinChannelByUsername(ctx, general.ID, member.ID); err != nil {
		t.Fatalf("join General: %v", err)
	}
	source, err := s.CreateChannel(ctx, author.ID, "hidden photo source", "", true)
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	if _, _, _, err = s.SetChannelPreHistoryHidden(ctx, source.ID, author.ID, true); err != nil {
		t.Fatalf("hide earlier history: %v", err)
	}
	// The photo has no bytes in the blob store, so any read of it fails.
	photo := photoWithoutDigest(t, s, author.ID, 10)
	post, _, _, err := s.PostChannelMessage(ctx, source.ID, author.ID, "", 1, &photo.ID, 0)
	if err != nil {
		t.Fatalf("post photo: %v", err)
	}
	joinByInvite(t, s, source, member.ID)
	before, err := s.ChannelState(ctx, general.ID)
	if err != nil {
		t.Fatalf("General pts: %v", err)
	}

	blobs := &readCountingBlobs{Store: newBlobs(t)}
	_, err = api.ForwardMessagesForTestWithDemoGeneralChat(s, member.ID, &tg.MessagesForwardMessagesRequest{
		FromPeer: api.InputPeerChannel(member.ID, source.ID), ToPeer: api.InputPeerChannel(member.ID, general.ID),
		ID: []int{int(post.LocalID)}, RandomID: []int64{8101},
	}, blobs)
	rpcError(t, err, "MESSAGE_ID_INVALID")
	if got := blobs.reads.Load(); got != 0 {
		t.Errorf("blob reads = %d, want 0", got)
	}
	if after, err := s.ChannelState(ctx, general.ID); err != nil || after != before {
		t.Fatalf("refused forward moved pts %d to %d: %v", before, after, err)
	}
}

// A photo stored without a digest is read once; the repeats General refuses as
// duplicates read nothing.
func TestForwardIntoDemoGeneralChatHashesAPhotoOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	general := createGeneralChat(t, s)
	other := mustUser(t, s, "+15555662025")
	member := mustUser(t, s, "+15555662026")
	if _, _, err := s.JoinChannelByUsername(ctx, general.ID, member.ID); err != nil {
		t.Fatalf("join General: %v", err)
	}
	blobs := &readCountingBlobs{Store: newBlobs(t)}
	content := "one picture"
	file := photoWithoutDigest(t, s, other.ID, int64(len(content)))
	if _, err := blobs.Put(ctx, blob.Key(file.ID), strings.NewReader(content)); err != nil {
		t.Fatalf("store photo bytes: %v", err)
	}
	id := chatText(t, s, member.ID, other.ID, 1, "", file.ID)
	forward := func(randomID int64) error {
		_, err := api.ForwardMessagesForTestWithDemoGeneralChat(s, member.ID, &tg.MessagesForwardMessagesRequest{
			FromPeer: api.InputPeerUser(member.ID, other.ID), ToPeer: api.InputPeerChannel(member.ID, general.ID),
			ID: []int{id}, RandomID: []int64{randomID},
		}, blobs)
		return err
	}
	if err := forward(9001); err != nil {
		t.Fatalf("first forward: %v", err)
	}
	if blobs.reads.Load() == 0 {
		t.Fatal("the first forward did not hash the photo")
	}
	blobs.reads.Store(0)
	for randomID := int64(9002); randomID < 9005; randomID++ {
		assertRefusal(t, forward(randomID), "FLOOD_WAIT")
	}
	if got := blobs.reads.Load(); got != 0 {
		t.Fatalf("repeats read the blob %d times, want 0", got)
	}
	files, err := s.FilesByIDs(ctx, []int64{file.ID})
	want := sha256.Sum256([]byte(content))
	if err != nil || !bytes.Equal(files[file.ID].ContentSHA256, want[:]) {
		t.Fatalf("cached digest = %+v, %v", files, err)
	}
}

// Every photo upload records its digest, so General never has to read it back.
func TestUploadedPhotoRecordsItsDigest(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	sender := mustUser(t, s, "+15555662027")
	recipient := mustUser(t, s, "+15555662028")
	payload := reencodeStableJPEG(t, 32, 32)
	saveParts(t, s, sender.ID, 5662, payload)
	if _, err := api.SendMediaForTest(s, sender.ID, newBlobs(t), api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: api.InputPeerUser(sender.ID, recipient.ID), Media: uploadedPhoto(5662, 1, "photo.jpg", ""), RandomID: 1,
	}); err != nil {
		t.Fatalf("send photo: %v", err)
	}
	history, err := s.History(ctx, sender.ID, store.PeerTypeUser, recipient.ID, 0, 10)
	if err != nil || len(history) != 1 {
		t.Fatalf("history = %d, %v", len(history), err)
	}
	files, err := s.FilesByIDs(ctx, []int64{history[0].FileID})
	want := sha256.Sum256(payload)
	if err != nil || !bytes.Equal(files[history[0].FileID].ContentSHA256, want[:]) {
		t.Fatalf("uploaded photo digest = %+v, %v", files, err)
	}
}

// General refuses a batch with a new file before it reads any photo of it. A
// file the channel already holds under its random_id is not new, so the photos
// beside it are still hashed.
func TestForwardFileAndPhotoIntoDemoGeneralChatReadsNoBlob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	general := createGeneralChat(t, s)
	other := mustUser(t, s, "+15555662025")
	creator := general.CreatorID
	blobs := &readCountingBlobs{Store: newBlobs(t)}
	document := savedForwardFile(t, s, other.ID, false)
	file := chatText(t, s, creator, other.ID, 1, "file", document.ID)
	// The first photo has no bytes in the blob store, so any read of it fails.
	lost := photoWithoutDigest(t, s, other.ID, 10)
	lostPhoto := chatText(t, s, creator, other.ID, 2, "", lost.ID)
	kept := photoWithoutDigest(t, s, other.ID, 10)
	if _, err := blobs.Put(ctx, blob.Key(kept.ID), strings.NewReader("ten bytes!")); err != nil {
		t.Fatalf("store photo bytes: %v", err)
	}
	keptPhoto := chatText(t, s, creator, other.ID, 3, "", kept.ID)
	request := func(randomIDs []int64, ids ...int) *tg.MessagesForwardMessagesRequest {
		return &tg.MessagesForwardMessagesRequest{
			FromPeer: api.InputPeerUser(creator, other.ID), ID: ids, RandomID: randomIDs,
			ToPeer: api.InputPeerChannel(creator, general.ID),
		}
	}
	pts := func() int {
		t.Helper()
		value, err := s.ChannelState(ctx, general.ID)
		if err != nil {
			t.Fatalf("General pts: %v", err)
		}
		return value
	}

	before := pts()
	_, err := api.ForwardMessagesForTestWithDemoGeneralChat(s, creator, request([]int64{9001, 9002}, file, lostPhoto), blobs)
	rpcError(t, err, "PEER_ID_INVALID")
	if got := blobs.reads.Load(); got != 0 {
		t.Errorf("blob reads = %d, want 0", got)
	}
	if after := pts(); after != before {
		t.Fatalf("refused forward moved pts %d to %d", before, after)
	}

	// Stored while General's limits were off.
	if _, err = api.ForwardMessagesForTest(s, creator, request([]int64{9003}, file)); err != nil {
		t.Fatalf("forward file: %v", err)
	}
	before = pts()
	_, err = api.ForwardMessagesForTestWithDemoGeneralChat(s, creator, request([]int64{9003, 9004}, file, keptPhoto), blobs)
	if err != nil {
		t.Fatalf("retry with a new photo: %v", err)
	}
	if after := pts(); after != before+1 {
		t.Fatalf("retry with a new photo moved pts %d to %d, want one step", before, after)
	}
}

// Posts a retry already holds are not hashed, so they neither read a blob nor
// count against General's minute limit.
func TestForwardRetryIntoDemoGeneralChatHashesOnlyNewItems(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	general := createGeneralChat(t, s)
	other := mustUser(t, s, "+15555662029")
	member := mustUser(t, s, "+15555662030")
	if _, _, err := s.JoinChannelByUsername(ctx, general.ID, member.ID); err != nil {
		t.Fatalf("join General: %v", err)
	}
	// No photo has bytes in the blob store, so any read of one fails.
	ids := make([]int, 0, 7)
	for i := range int64(6) {
		ids = append(ids, chatText(t, s, member.ID, other.ID, i+1, "", photoWithoutDigest(t, s, other.ID, 10).ID))
	}
	req := &tg.MessagesForwardMessagesRequest{
		FromPeer: api.InputPeerUser(member.ID, other.ID), ToPeer: api.InputPeerChannel(member.ID, general.ID),
		ID: ids, RandomID: []int64{9101, 9102, 9103, 9104, 9105, 9106},
	}
	blobs := &readCountingBlobs{Store: newBlobs(t)}
	if _, err := api.ForwardMessagesForTestWithDemoGeneralChatFromTailnet(s, member.ID, req, blobs); err != nil {
		t.Fatalf("forward over the tailnet: %v", err)
	}
	before, err := s.ChannelState(ctx, general.ID)
	if err != nil {
		t.Fatalf("General pts: %v", err)
	}

	req.ID = append(req.ID, chatText(t, s, member.ID, other.ID, 7, "one new text", 0))
	req.RandomID = append(req.RandomID, 9107)
	if _, err = api.ForwardMessagesForTestWithDemoGeneralChat(s, member.ID, req, blobs); err != nil {
		t.Fatalf("retry with one new text: %v", err)
	}
	if got := blobs.reads.Load(); got != 0 {
		t.Errorf("blob reads = %d, want 0", got)
	}
	if after, err := s.ChannelState(ctx, general.ID); err != nil || after != before+1 {
		t.Fatalf("retry moved pts %d to %d, want one step: %v", before, after, err)
	}
}

// A batch General's minute limit can never take is refused before any photo of
// it is read.
func TestForwardOverMinuteLimitIntoDemoGeneralChatReadsNoBlob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	general := createGeneralChat(t, s)
	other := mustUser(t, s, "+15555662106")
	member := mustUser(t, s, "+15555662107")
	if _, _, err := s.JoinChannelByUsername(ctx, general.ID, member.ID); err != nil {
		t.Fatalf("join General: %v", err)
	}
	ids, randomIDs := make([]int, 0, 6), make([]int64, 0, 6)
	for i := range int64(5) {
		ids = append(ids, chatText(t, s, member.ID, other.ID, i+1, fmt.Sprintf("text %d", i), 0))
		randomIDs = append(randomIDs, 9401+i)
	}
	// The photo has no bytes in the blob store, so any read of it fails.
	ids = append(ids, chatText(t, s, member.ID, other.ID, 6, "", photoWithoutDigest(t, s, other.ID, 10).ID))
	randomIDs = append(randomIDs, 9406)
	before, err := s.ChannelState(ctx, general.ID)
	if err != nil {
		t.Fatalf("General pts: %v", err)
	}

	blobs := &readCountingBlobs{Store: newBlobs(t)}
	_, err = api.ForwardMessagesForTestWithDemoGeneralChat(s, member.ID, &tg.MessagesForwardMessagesRequest{
		FromPeer: api.InputPeerUser(member.ID, other.ID), ToPeer: api.InputPeerChannel(member.ID, general.ID),
		ID: ids, RandomID: randomIDs,
	}, blobs)
	rpcError(t, err, "FLOOD_WAIT_60")
	if got := blobs.reads.Load(); got != 0 {
		t.Errorf("blob reads = %d, want 0", got)
	}
	if after, err := s.ChannelState(ctx, general.ID); err != nil || after != before {
		t.Fatalf("refused forward moved pts %d to %d: %v", before, after, err)
	}
}

// A photo General's spent minute budget cannot take is refused before it is
// read.
func TestForwardPastSpentMinuteBudgetIntoDemoGeneralChatReadsNoBlob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	general := createGeneralChat(t, s)
	other := mustUser(t, s, "+15555662108")
	member := mustUser(t, s, "+15555662109")
	if _, _, err := s.JoinChannelByUsername(ctx, general.ID, member.ID); err != nil {
		t.Fatalf("join General: %v", err)
	}
	blobs := &readCountingBlobs{Store: newBlobs(t)}
	forward := func(randomIDs []int64, ids ...int) error {
		_, err := api.ForwardMessagesForTestWithDemoGeneralChat(s, member.ID, &tg.MessagesForwardMessagesRequest{
			FromPeer: api.InputPeerUser(member.ID, other.ID), ToPeer: api.InputPeerChannel(member.ID, general.ID),
			ID: ids, RandomID: randomIDs,
		}, blobs)
		return err
	}
	ids, randomIDs := make([]int, 0, 5), make([]int64, 0, 5)
	for i := range int64(5) {
		ids = append(ids, chatText(t, s, member.ID, other.ID, i+1, fmt.Sprintf("text %d", i), 0))
		randomIDs = append(randomIDs, 9501+i)
	}
	if err := forward(randomIDs, ids...); err != nil {
		t.Fatalf("five forwards: %v", err)
	}
	// The photo has no bytes in the blob store, so any read of it fails.
	photo := chatText(t, s, member.ID, other.ID, 6, "", photoWithoutDigest(t, s, other.ID, 10).ID)
	before, err := s.ChannelState(ctx, general.ID)
	if err != nil {
		t.Fatalf("General pts: %v", err)
	}

	err = forward([]int64{9506}, photo)
	if wait, ok := tgerr.AsFloodWait(err); !ok || wait < time.Second || wait > time.Minute {
		t.Fatalf("sixth forward = %v, want a flood wait of 1 to 60 seconds", err)
	}
	if got := blobs.reads.Load(); got != 0 {
		t.Errorf("blob reads = %d, want 0", got)
	}
	if after, err := s.ChannelState(ctx, general.ID); err != nil || after != before {
		t.Fatalf("refused forward moved pts %d to %d: %v", before, after, err)
	}
}

// General's sticker exception goes with its reserved handle, for a forward as
// for a send, while the replica still takes the channel for General.
func TestForwardStickerAfterGeneralLosesItsHandle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, blobs, creator, member, _ := downloadFixture(t, "+15555662101", "+15555662102")
	set := getStickerSet(t, fullChannelDispatcher(s), member.ID, &tg.InputStickerSetShortName{ShortName: "twemoji_reactions"}, 0)
	general := createGeneralChat(t, s)
	if _, _, err := s.JoinChannelByUsername(ctx, general.ID, member.ID); err != nil {
		t.Fatalf("join General: %v", err)
	}
	// One sticker each, so no refusal below is the duplicate limit's.
	documents, sources := make([]*tg.Document, 0, 4), make([]int, 0, 4)
	for i := range 4 {
		document, ok := set.Documents[i].(*tg.Document)
		if !ok {
			t.Fatalf("sticker document = %T", set.Documents[i])
		}
		if _, _, _, _, err := s.SendStickerMessageWithEntities(ctx, member.ID, creator.ID, "", int64(1+i), document.ID, 0, nil, store.QuoteRequest{}); err != nil {
			t.Fatalf("send private sticker: %v", err)
		}
		history := oldestFirstHistory(t, s, member.ID, api.InputPeerUser(member.ID, creator.ID))
		documents, sources = append(documents, document), append(sources, history[len(history)-1].ID)
	}
	h := api.SharedDemoGeneralHandlersForTest(s, blobs)
	forward := func(source int, randomID int64) error {
		_, err := api.HandleForwardMessages(h, member.ID, &tg.MessagesForwardMessagesRequest{
			FromPeer: api.InputPeerUser(member.ID, creator.ID), ToPeer: api.InputPeerChannel(member.ID, general.ID),
			ID: []int{source}, RandomID: []int64{randomID},
		})
		return err
	}
	send := func(document *tg.Document, randomID int64) error {
		_, err := api.HandleSendMedia(h, member.ID, &tg.MessagesSendMediaRequest{
			Peer:     api.InputPeerChannel(member.ID, general.ID),
			Media:    &tg.InputMediaDocument{ID: &tg.InputDocument{ID: document.ID, AccessHash: document.AccessHash}},
			RandomID: randomID,
		})
		return err
	}
	if err := forward(sources[0], 9101); err != nil {
		t.Fatalf("forward a sticker into General: %v", err)
	}
	if err := send(documents[3], 9104); err != nil {
		t.Fatalf("send a sticker to General: %v", err)
	}

	if err := s.EditChannelUsername(ctx, general.ID, general.CreatorID, "not_general_any_more"); err != nil {
		t.Fatalf("move General off its reserved handle: %v", err)
	}
	before, err := s.ChannelState(ctx, general.ID)
	if err != nil {
		t.Fatalf("General pts: %v", err)
	}
	rpcError(t, forward(sources[1], 9102), "CHAT_WRITE_FORBIDDEN")
	rpcError(t, send(documents[2], 9103), "CHAT_WRITE_FORBIDDEN")
	if after, err := s.ChannelState(ctx, general.ID); err != nil || after != before {
		t.Fatalf("refused requests moved pts %d to %d: %v", before, after, err)
	}
}

// General's limits start with its reserved handle, also while the replica's
// lookup still says the channel is not General.
func TestForwardAfterGeneralGainsItsHandle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	general := createGeneralChat(t, s)
	creator := general.CreatorID
	other := mustUser(t, s, "+15555662103")
	file := chatText(t, s, creator, other.ID, 1, "", savedForwardFile(t, s, other.ID, false).ID)
	text := chatText(t, s, creator, other.ID, 2, "hello", 0)
	blobs := newBlobs(t)
	content := "an old picture"
	stored := photoWithoutDigest(t, s, other.ID, int64(len(content)))
	if _, err := blobs.Put(ctx, blob.Key(stored.ID), strings.NewReader(content)); err != nil {
		t.Fatalf("store photo bytes: %v", err)
	}
	photo := chatText(t, s, creator, other.ID, 3, "", stored.ID)
	if err := s.EditChannelUsername(ctx, general.ID, creator, "not_general_yet"); err != nil {
		t.Fatalf("move General off its reserved handle: %v", err)
	}
	h := api.SharedDemoGeneralHandlersForTest(s, blobs)
	forward := func(source int, randomID int64) error {
		_, err := api.HandleForwardMessages(h, creator, &tg.MessagesForwardMessagesRequest{
			FromPeer: api.InputPeerUser(creator, other.ID), ToPeer: api.InputPeerChannel(creator, general.ID),
			ID: []int{source}, RandomID: []int64{randomID},
		})
		return err
	}
	if err := forward(file, 9201); err != nil {
		t.Fatalf("forward a file before the channel is General: %v", err)
	}

	if err := s.EditChannelUsername(ctx, general.ID, creator, demo.GeneralChatHandles()[1]); err != nil {
		t.Fatalf("give General a reserved handle: %v", err)
	}
	before, err := s.ChannelState(ctx, general.ID)
	if err != nil {
		t.Fatalf("General pts: %v", err)
	}
	rpcError(t, forward(file, 9202), "PEER_ID_INVALID")
	if after, err := s.ChannelState(ctx, general.ID); err != nil || after != before {
		t.Fatalf("refused file moved pts %d to %d: %v", before, after, err)
	}
	if err := forward(text, 9203); err != nil {
		t.Fatalf("forward a text into General: %v", err)
	}
	// A photo stored without a digest is hashed, so its repeats are counted.
	if err := forward(photo, 9204); err != nil {
		t.Fatalf("forward a photo without a digest into General: %v", err)
	}
	// The seconds left depend on how long the first ones took.
	for i, source := range []int{text, photo} {
		repeat := forward(source, 9205+int64(i))
		if _, limited := tgerr.AsFloodWait(repeat); !limited {
			t.Fatalf("repeat of message %d = %v, want a flood wait", source, repeat)
		}
	}
	if after, err := s.ChannelState(ctx, general.ID); err != nil || after != before+2 {
		t.Fatalf("pts = %d, %v, want %d", after, err, before+2)
	}
}
