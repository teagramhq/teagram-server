package e2e_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/gotd/td/tg"
)

// testSmokeForwardIntoChannel forwards a message into a broadcast channel as its
// creator and into a supergroup as a member, and reads both back as the other
// account.
func testSmokeForwardIntoChannel(t *testing.T) {
	t.Helper()
	f := newSmokeFixture(t)
	const phoneA, phoneB = "+15551056621", "+15551056622"
	seedSmokeUsers(t, f, phoneA, phoneB)
	a := newSmokeClientWithRequests(t, f, "forward into channel owner", phoneA, &clientRequestRecorder{})
	b := newSmokeClientWithRequests(t, f, "forward into channel member", phoneB, &clientRequestRecorder{})

	const text = "forwarded into a channel"
	for _, sender := range []struct {
		from, to *smokeClient
		randomID int64
	}{{a, b, 1056621}, {b, a, 1056622}} {
		if err := sender.from.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
			_, err := api.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
				Peer: peerUser(sender.from.id, sender.to.id), Message: text, RandomID: sender.randomID,
			})
			return err
		}); err != nil {
			t.Fatalf("send forward source: %v", err)
		}
	}
	broadcast := smokeCreateChannel(t, f, a, "Forward smoke channel", true, false)
	smokeJoinChannel(t, f, broadcast, a.id, b.id)
	megagroup := smokeCreateChannel(t, f, a, "Forward smoke group", false, true)
	smokeJoinChannel(t, f, megagroup, a.id, b.id)

	for _, c := range []struct {
		name              string
		forwarder, reader *smokeClient
		channelID         int64
		randomID          int64
		fixture           string
	}{
		{"broadcast", a, b, broadcast, 1056623, "messages_forwardMessages.channel.1"},
		{"supergroup", b, a, megagroup, 1056624, ""},
	} {
		peer := peerUser(c.forwarder.id, c.reader.id)
		sourceID := 0
		if err := c.forwarder.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
			history, err := api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: peer, Limit: 10})
			if err != nil {
				return err
			}
			messages, ok := history.AsModified()
			if !ok || len(messages.GetMessages()) == 0 {
				return fmt.Errorf("history = %T", history)
			}
			sourceID = messages.GetMessages()[0].GetID()
			return nil
		}); err != nil {
			t.Fatalf("%s: read source: %v", c.name, err)
		}

		var posted tg.UpdatesClass
		forward := func(ctx context.Context, api *tg.Client) error {
			var err error
			posted, err = api.MessagesForwardMessages(ctx, &tg.MessagesForwardMessagesRequest{
				FromPeer: peer, ID: []int{sourceID}, RandomID: []int64{c.randomID},
				ToPeer: peerChannel(c.forwarder.id, c.channelID),
			})
			return err
		}
		var err error
		if c.fixture != "" {
			err = fixtureClientCall(t, c.forwarder, c.fixture, forward)
		} else {
			err = c.forwarder.call(f.ctx, forward)
		}
		if err != nil {
			t.Fatalf("%s: forward: %v", c.name, err)
		}
		updates, ok := posted.(*tg.Updates)
		if !ok {
			t.Fatalf("%s: forward answer = %T", c.name, posted)
		}
		postID := 0
		for _, update := range updates.Updates {
			if up, ok := update.(*tg.UpdateNewChannelMessage); ok {
				postID = up.Message.GetID()
			}
		}

		var history tg.MessagesMessagesClass
		if err := c.reader.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
			var err error
			history, err = api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
				Peer: peerChannel(c.reader.id, c.channelID), Limit: 10,
			})
			return err
		}); err != nil {
			t.Fatalf("%s: read channel: %v", c.name, err)
		}
		page, ok := history.(*tg.MessagesChannelMessages)
		if !ok {
			t.Fatalf("%s: channel history = %T", c.name, history)
		}
		var post *tg.Message
		for _, class := range page.Messages {
			if m, ok := class.(*tg.Message); ok && m.ID == postID {
				post = m
			}
		}
		if post == nil || post.Message != text {
			t.Fatalf("%s: post %d = %+v, want %q", c.name, postID, post, text)
		}
		header, ok := post.GetFwdFrom()
		if !ok {
			t.Fatalf("%s: post has no forward header", c.name)
		}
		// b sent the newest message, so both forwards are of b's.
		if from, ok := header.FromID.(*tg.PeerUser); !ok || from.UserID != b.id {
			t.Fatalf("%s: forward header from = %v, want user %d", c.name, header.FromID, b.id)
		}
	}
}
