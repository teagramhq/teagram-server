package api_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/gotd/td/tg"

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
	if hadBefore != hasAfter || !reflect.DeepEqual(before, after) {
		t.Errorf("%s reactions: new post = %v (%+v), edit = %v (%+v)", name, hadBefore, before, hasAfter, after)
	}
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
	posted := postedInDifference(t, f.s, f.reader.ID, f.channel.ID, before)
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
