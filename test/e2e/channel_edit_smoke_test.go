package e2e_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/gotd/td/tg"
)

// editedChannelPost returns the post an edit reply carries.
func editedChannelPost(t *testing.T, result tg.UpdatesClass) *tg.Message {
	t.Helper()
	updates, ok := result.(*tg.Updates)
	if !ok {
		t.Fatalf("edit result = %T, want *tg.Updates", result)
	}
	for _, update := range updates.Updates {
		if edit, ok := update.(*tg.UpdateEditChannelMessage); ok {
			if message, ok := edit.Message.(*tg.Message); ok {
				return message
			}
		}
	}
	t.Fatalf("edit result omitted the channel edit: %+v", updates.Updates)
	return nil
}

// An admin's edit of another's post reaches the open apps of the author and a
// subscriber without a reload.
func testSmokeChannelEditPost(t *testing.T) {
	t.Helper()
	f := newSmokeFixture(t)
	const phoneAlice, phoneBob, phoneCarol = "+15551049011", "+15551049012", "+15551049013"
	seedSmokeUsers(t, f, phoneAlice, phoneBob, phoneCarol)
	alice := newSmokeClient(t, f, "post author", phoneAlice)
	bob := newSmokeClient(t, f, "editing admin", phoneBob)
	carol := newSmokeClient(t, f, "subscriber", phoneCarol)

	channelID := createBroadcastChannel(t, f.ctx, alice.cmds, "Edit me channel")
	hash := exportChannelInvite(t, f.ctx, alice.id, alice.cmds, channelID)
	for _, client := range []*smokeClient{bob, carol} {
		if joinedID := importChannelInvite(t, f.ctx, client.cmds, hash); joinedID != channelID {
			t.Fatalf("%s joined channel %d, want %d", client.label, joinedID, channelID)
		}
	}
	if err := alice.call(f.ctx, func(ctx context.Context, client *tg.Client) error {
		_, err := client.ChannelsEditAdmin(ctx, &tg.ChannelsEditAdminRequest{
			Channel:     inputChannel(alice.id, channelID),
			UserID:      inputUser(alice.id, bob.id),
			AdminRights: tg.ChatAdminRights{ChangeInfo: true, EditMessages: true},
		})
		return err
	}); err != nil {
		t.Fatalf("promote Bob: %v", err)
	}
	if err := alice.call(f.ctx, func(ctx context.Context, client *tg.Client) error {
		_, err := client.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
			Peer: peerChannel(alice.id, channelID), Message: "Helo", RandomID: 1049011,
		})
		return err
	}); err != nil {
		t.Fatalf("post: %v", err)
	}
	var postID int
	for postID == 0 {
		posted := recvOrCtx(t, f.ctx, carol.seen.newChannelMsg, "Carol new post")
		if posted.Msg.Message == "Helo" {
			postID = posted.Msg.ID
		}
	}

	// Desktop offers Edit on Alice's post only once Bob is told of the right.
	if err := bob.call(f.ctx, func(ctx context.Context, client *tg.Client) error {
		result, err := client.ChannelsGetChannels(ctx, []tg.InputChannelClass{inputChannel(bob.id, channelID)})
		if err != nil {
			return err
		}
		chats, ok := result.(*tg.MessagesChats)
		if !ok || len(chats.Chats) != 1 {
			return fmt.Errorf("channels = %T", result)
		}
		channel, ok := chats.Chats[0].(*tg.Channel)
		if !ok {
			return fmt.Errorf("channel = %T", chats.Chats[0])
		}
		rights, _ := channel.GetAdminRights()
		want := tg.ChatAdminRights{ChangeInfo: true, Other: true, EditMessages: true}
		want.SetFlags()
		rights.SetFlags()
		if rights != want {
			return fmt.Errorf("admin rights = %+v, want %+v", rights, want)
		}
		return nil
	}); err != nil {
		t.Fatalf("Bob's channel: %v", err)
	}

	var result tg.UpdatesClass
	if err := bob.call(f.ctx, func(ctx context.Context, client *tg.Client) error {
		var err error
		result, err = client.MessagesEditMessage(ctx, &tg.MessagesEditMessageRequest{
			Peer: peerChannel(bob.id, channelID), ID: postID, Message: "Hello",
		})
		return err
	}); err != nil {
		t.Fatalf("edit post: %v", err)
	}
	if edited := editedChannelPost(t, result); edited.ID != postID || edited.Message != "Hello" || edited.EditDate == 0 {
		t.Fatalf("Bob's edit reply = %+v, want edited Hello", edited)
	}
	for _, client := range []*smokeClient{alice, carol} {
		live := recvOrCtx(t, f.ctx, client.seen.editChannelMsg, client.label+" live edit")
		if live.Msg.ID != postID || live.Msg.Message != "Hello" || live.Msg.EditDate == 0 {
			t.Fatalf("%s live edit = %+v, want edited Hello", client.label, live.Msg)
		}
	}
}
