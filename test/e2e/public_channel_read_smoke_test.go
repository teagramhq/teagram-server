package e2e_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/gotd/td/tg"
)

func TestPublicChannelReadBeforeJoining(t *testing.T) {
	t.Parallel()
	testSmokePublicChannelRead(t)
}

func testSmokePublicChannelRead(t *testing.T) {
	t.Helper()
	f := newSmokeFixture(t)
	const phoneCreator, phoneReader = "+15552256601", "+15552256602"
	seedSmokeUsers(t, f, phoneCreator, phoneReader)
	creator := newSmokeClient(t, f, "public channel creator", phoneCreator)
	reader := newSmokeClient(t, f, "public channel reader", phoneReader)

	const username = "publicpreview"
	channelID := createBroadcastChannel(t, f.ctx, creator.cmds, "Public preview")
	post := func(text string, randomID int64) {
		t.Helper()
		if err := creator.call(f.ctx, func(ctx context.Context, client *tg.Client) error {
			_, err := client.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
				Peer: peerChannel(creator.id, channelID), Message: text, RandomID: randomID,
			})
			return err
		}); err != nil {
			t.Fatalf("send %q: %v", text, err)
		}
	}
	if err := creator.call(f.ctx, func(ctx context.Context, client *tg.Client) error {
		_, err := client.ChannelsUpdateUsername(ctx, &tg.ChannelsUpdateUsernameRequest{
			Channel: inputChannel(creator.id, channelID), Username: username,
		})
		return err
	}); err != nil {
		t.Fatalf("set username: %v", err)
	}
	post("public-first", 2256601)
	body := smokeJPEGAtUploadSize(t, smokePhotoPartCount)
	if err := uploadSmokeGroupParts(creator, 2256602, body, smokePhotoPartCount); err != nil {
		t.Fatalf("upload photo: %v", err)
	}
	if err := creator.call(f.ctx, func(ctx context.Context, client *tg.Client) error {
		media := &tg.InputMediaUploadedPhoto{
			File: &tg.InputFile{ID: 2256602, Parts: smokePhotoPartCount, Name: "post.jpg", MD5Checksum: smokePhotoMD5(body)},
		}
		_, err := client.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
			Peer: peerChannel(creator.id, channelID), Media: media, Message: "public-photo", RandomID: 2256602,
		})
		return err
	}); err != nil {
		t.Fatalf("send photo: %v", err)
	}

	// The reader arrives by the link and never joins.
	var input *tg.InputChannel
	var peer *tg.InputPeerChannel
	var photo *tg.Photo
	var pts, photoPostID int
	if err := reader.call(f.ctx, func(ctx context.Context, client *tg.Client) error {
		resolved, err := client.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: username})
		if err != nil {
			return err
		}
		if len(resolved.Chats) != 1 {
			return fmt.Errorf("resolved chats = %d", len(resolved.Chats))
		}
		channel, ok := resolved.Chats[0].(*tg.Channel)
		if !ok {
			return fmt.Errorf("resolved chat = %T", resolved.Chats[0])
		}
		input = &tg.InputChannel{ChannelID: channel.ID, AccessHash: channel.AccessHash}
		peer = &tg.InputPeerChannel{ChannelID: channel.ID, AccessHash: channel.AccessHash}

		if _, err := client.MessagesGetPeerSettings(ctx, peer); err != nil {
			return fmt.Errorf("getPeerSettings: %w", err)
		}
		history, err := client.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: peer, Limit: 20})
		if err != nil {
			return fmt.Errorf("getHistory: %w", err)
		}
		page, ok := history.(*tg.MessagesChannelMessages)
		if !ok {
			return fmt.Errorf("getHistory = %T", history)
		}
		pts = page.Pts
		var texts []string
		for _, class := range page.Messages {
			message, ok := class.(*tg.Message)
			if !ok {
				continue
			}
			texts = append(texts, message.Message)
			if media, ok := message.Media.(*tg.MessageMediaPhoto); ok {
				photo, ok = media.Photo.(*tg.Photo)
				if !ok {
					return errors.New("photo post carries no photo")
				}
				photoPostID = message.ID
			}
		}
		if !slices.Equal(texts, []string{"public-photo", "public-first"}) || photo == nil {
			return fmt.Errorf("getHistory texts = %v, photo %v", texts, photo != nil)
		}

		byID, err := client.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
			Channel: input, ID: []tg.InputMessageClass{&tg.InputMessageID{ID: photoPostID}},
		})
		if err != nil {
			return fmt.Errorf("channels.getMessages: %w", err)
		}
		found, ok := byID.(*tg.MessagesChannelMessages)
		if !ok || len(found.Messages) != 1 {
			return fmt.Errorf("channels.getMessages = %T", byID)
		}
		if message, ok := found.Messages[0].(*tg.Message); !ok || message.Message != "public-photo" {
			return fmt.Errorf("channels.getMessages post = %#v", found.Messages[0])
		}

		size, ok := photo.Sizes[len(photo.Sizes)-1].(*tg.PhotoSize)
		if !ok {
			return fmt.Errorf("original photo size = %T", photo.Sizes[len(photo.Sizes)-1])
		}
		result, err := client.UploadGetFile(ctx, &tg.UploadGetFileRequest{
			Location: &tg.InputPhotoFileLocation{ID: photo.ID, AccessHash: photo.AccessHash, ThumbSize: size.Type},
			Limit:    1 << 20,
		})
		if err != nil {
			return fmt.Errorf("getFile: %w", err)
		}
		if file, ok := result.(*tg.UploadFile); !ok || !bytes.Equal(file.Bytes, body) {
			return fmt.Errorf("getFile returned other bytes: %T", result)
		}
		return nil
	}); err != nil {
		t.Fatalf("read before joining: %v", err)
	}

	expectNew := func(text string) {
		t.Helper()
		if err := reader.call(f.ctx, func(ctx context.Context, client *tg.Client) error {
			result, err := client.UpdatesGetChannelDifference(ctx, &tg.UpdatesGetChannelDifferenceRequest{
				Channel: input, Filter: &tg.ChannelMessagesFilterEmpty{}, Pts: pts, Limit: 20,
			})
			if err != nil {
				return err
			}
			difference, ok := result.(*tg.UpdatesChannelDifference)
			if !ok || len(difference.NewMessages) != 1 {
				return fmt.Errorf("difference = %#v", result)
			}
			if message, ok := difference.NewMessages[0].(*tg.Message); !ok || message.Message != text {
				return fmt.Errorf("difference post = %#v", difference.NewMessages[0])
			}
			pts = difference.Pts
			return nil
		}); err != nil {
			t.Fatalf("difference for %q: %v", text, err)
		}
	}
	post("public-second", 2256603)
	expectNew("public-second")

	if err := reader.call(f.ctx, func(ctx context.Context, client *tg.Client) error {
		result, err := client.MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{OffsetPeer: &tg.InputPeerEmpty{}, Limit: 20})
		if err != nil {
			return err
		}
		dialogs, ok := result.(*tg.MessagesDialogs)
		if !ok || len(dialogs.Dialogs) != 0 {
			return fmt.Errorf("reading left a dialog: %#v", result)
		}
		_, err = client.ChannelsJoinChannel(ctx, &tg.ChannelsJoinChannelRequest{Channel: input})
		return err
	}); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	assertPreHistoryMessages(t, f.ctx, reader, channelID, []string{"public-first", "public-photo", "public-second"})
	post("public-third", 2256604)
	expectNew("public-third")
}
