package e2e_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/config"
)

// TestEraseAccount erases B, who shares a dialog and a basic chat B created
// with A, holds a username and is signed in twice.
func TestEraseAccount(t *testing.T) {
	t.Parallel()
	f := newSmokeFixtureWithSetup(t, config.RegistrationClosed, func(f *smokeFixture) {
		f.rateLimits = config.DefaultRateLimits()
	})
	const phoneA, phoneB, phoneC = "+15551518601", "+15551518602", "+15551518603"
	seedSmokeUsers(t, f, phoneA, phoneB, phoneC)
	a := newSmokeClient(t, f, "Erase A", phoneA)
	b := newSmokeClient(t, f, "Erase B", phoneB)
	bSecond := newSmokeClient(t, f, "Erase B second device", phoneB)
	c := newSmokeClient(t, f, "Erase C", phoneC)
	handle := smokeUsernameForPhone(phoneB)

	var chatID int64
	if err := b.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
		if _, err := api.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
			Peer: &tg.InputPeerUser{UserID: a.id, AccessHash: inputUser(b.id, a.id).AccessHash}, Message: "dialog from b", RandomID: 1518601,
		}); err != nil {
			return err
		}
		created, err := api.MessagesCreateChat(ctx, &tg.MessagesCreateChatRequest{
			Title: "b's chat", Users: []tg.InputUserClass{inputUser(b.id, a.id)},
		})
		if err != nil {
			return err
		}
		updates, ok := created.Updates.(*tg.Updates)
		if !ok || len(updates.Chats) != 1 {
			return fmt.Errorf("createChat result = %T", created.Updates)
		}
		chatID = updates.Chats[0].GetID()
		_, err = api.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
			Peer: &tg.InputPeerChat{ChatID: chatID}, Message: "chat from b", RandomID: 1518602,
		})
		return err
	}); err != nil {
		t.Fatalf("set up b's dialog and chat: %v", err)
	}
	// Both devices go quiet before the erase: their keys are checked from the
	// stored sessions afterwards.
	sessions := []*session.StorageMemory{b.session, bSecond.session}
	b.stopClient(t)
	bSecond.stopClient(t)

	if err := f.store.EraseAccount(f.ctx, b.id, time.Now()); err != nil {
		t.Fatalf("erase b: %v", err)
	}

	deletedB := func(users []tg.UserClass) error {
		for _, entry := range users {
			if u, ok := entry.(*tg.User); ok && u.ID == b.id {
				if !u.Deleted || u.FirstName != "" || u.LastName != "" || u.Username != "" || u.Phone != "" {
					return fmt.Errorf("b is not shown as deleted: %+v", u)
				}
				return nil
			}
		}
		return fmt.Errorf("b (%d) missing from users", b.id)
	}
	history, err := getSmokeHistory(a, f.ctx, &tg.InputPeerUser{UserID: b.id, AccessHash: inputUser(a.id, b.id).AccessHash})
	if err != nil {
		t.Fatal(err)
	}
	if len(history.Messages) != 1 {
		t.Fatalf("dialog history length = %d, want a's copy", len(history.Messages))
	}
	if msg, ok := history.Messages[0].(*tg.Message); !ok || msg.Message != "dialog from b" {
		t.Fatalf("dialog history = %v", history.Messages)
	}
	if err := deletedB(history.Users); err != nil {
		t.Fatalf("dialog: %v", err)
	}
	chatHistory, err := getSmokeHistory(a, f.ctx, &tg.InputPeerChat{ChatID: chatID})
	if err != nil {
		t.Fatal(err)
	}
	if err := deletedB(chatHistory.Users); err != nil {
		t.Fatalf("chat history: %v", err)
	}
	if err := a.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
		full, err := api.MessagesGetFullChat(ctx, chatID)
		if err != nil {
			return err
		}
		if err := deletedB(full.Users); err != nil {
			return fmt.Errorf("full chat: %w", err)
		}
		_, err = api.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
			Peer: &tg.InputPeerChat{ChatID: chatID}, Message: "still here", RandomID: 1518603,
		})
		return err
	}); err != nil {
		t.Fatalf("a in the orphaned chat: %v", err)
	}
	// The creator is gone and nobody inherits the role.
	assertChannelRPCError(t, f.ctx, a.cmds, "CHAT_ADMIN_REQUIRED", func(ctx context.Context, api *tg.Client) error {
		_, err := api.MessagesDeleteChat(ctx, chatID)
		return err
	})

	for i, sess := range sessions {
		client := f.savedSessionClient(sess)
		if err := client.Run(f.ctx, func(ctx context.Context) error {
			_, err := client.API().UsersGetUsers(ctx, []tg.InputUserClass{&tg.InputUserSelf{}})
			if !isRPCMessage(err, "AUTH_KEY_UNREGISTERED") {
				return fmt.Errorf("revoked key: %w", errors.Join(err, errors.New("want AUTH_KEY_UNREGISTERED")))
			}
			return nil
		}); err != nil {
			t.Fatalf("b device %d: %v", i+1, err)
		}
	}

	var channel *tg.Channel
	if err := c.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
		created, err := api.ChannelsCreateChannel(ctx, &tg.ChannelsCreateChannelRequest{Title: "claimer", Broadcast: true})
		if err != nil {
			return err
		}
		updates, ok := created.(*tg.Updates)
		if !ok || len(updates.Chats) != 1 {
			return fmt.Errorf("createChannel result = %T", created)
		}
		channel, ok = updates.Chats[0].(*tg.Channel)
		if !ok {
			return fmt.Errorf("created chat = %T", updates.Chats[0])
		}
		return nil
	}); err != nil {
		t.Fatalf("c: %v", err)
	}
	if err := c.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
		free, err := api.ChannelsCheckUsername(ctx, &tg.ChannelsCheckUsernameRequest{
			Channel: &tg.InputChannel{ChannelID: channel.ID, AccessHash: channel.AccessHash}, Username: handle,
		})
		if err == nil && free {
			return errors.New("held handle reported free")
		}
		return err
	}); err != nil {
		t.Fatalf("check held handle: %v", err)
	}
	assertChannelRPCError(t, f.ctx, c.cmds, "USERNAME_OCCUPIED", func(ctx context.Context, api *tg.Client) error {
		_, err := api.ChannelsUpdateUsername(ctx, &tg.ChannelsUpdateUsernameRequest{
			Channel: &tg.InputChannel{ChannelID: channel.ID, AccessHash: channel.AccessHash}, Username: handle,
		})
		return err
	})
}
