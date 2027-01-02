package layercompat_test

import (
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

// Every value here uses only fields layer 233 has: testdata/layer233 holds these
// objects as encoded by gotd v0.166.1, the last layer-233 release.

type layer233Fixture struct {
	name   string
	object bin.Encoder
}

func layer233Fixtures() []layer233Fixture {
	return []layer233Fixture{
		{name: "messagesDialogs", object: &tg.MessagesDialogs{
			Dialogs:  fixtureDialogs(),
			Messages: fixtureMessages(),
			Chats:    fixtureChats(),
			Users:    fixtureUsers(),
		}},
		{name: "messagesDialogsSlice", object: &tg.MessagesDialogsSlice{
			Count:    41,
			Dialogs:  fixtureDialogs(),
			Messages: fixtureMessages(),
			Chats:    fixtureChats(),
			Users:    fixtureUsers(),
		}},
		{name: "messagesPeerDialogs", object: &tg.MessagesPeerDialogs{
			Dialogs:  fixtureDialogs(),
			Messages: fixtureMessages(),
			Chats:    fixtureChats(),
			Users:    fixtureUsers(),
			State:    fixtureState(),
		}},
		{name: "updatesDifference", object: &tg.UpdatesDifference{
			NewMessages:          fixtureMessages(),
			NewEncryptedMessages: []tg.EncryptedMessageClass{&tg.EncryptedMessageService{RandomID: 5, ChatID: 6, Date: 7, Bytes: []byte("secret")}},
			OtherUpdates:         fixtureUpdates(),
			Chats:                fixtureChats(),
			Users:                fixtureUsers(),
			State:                fixtureState(),
		}},
		{name: "updatesDifferenceSlice", object: &tg.UpdatesDifferenceSlice{
			NewMessages:          fixtureMessages(),
			NewEncryptedMessages: []tg.EncryptedMessageClass{&tg.EncryptedMessageService{RandomID: 5, ChatID: 6, Date: 7, Bytes: []byte("secret")}},
			OtherUpdates:         fixtureUpdates(),
			Chats:                fixtureChats(),
			Users:                fixtureUsers(),
			IntermediateState:    fixtureState(),
		}},
		{name: "updatesChannelDifference", object: &tg.UpdatesChannelDifference{
			Final:        true,
			Pts:          12,
			Timeout:      30,
			NewMessages:  fixtureMessages(),
			OtherUpdates: fixtureUpdates(),
			Chats:        fixtureChats(),
			Users:        fixtureUsers(),
		}},
		{name: "draftMessage", object: fixtureDraft()},
		{name: "draftMessageEmpty", object: &tg.DraftMessageEmpty{Date: 1_700_000_003}},
		{name: "updates", object: &tg.Updates{Updates: fixtureUpdates(), Date: 8, Seq: 9}},
		{name: "messagesPeerSettings", object: &tg.MessagesPeerSettings{
			Settings: fixturePeerSettings(),
			Chats:    fixtureChats(),
			Users:    fixtureUsers(),
		}},
		{name: "updatePeerSettings", object: &tg.UpdatePeerSettings{
			Peer:     &tg.PeerUser{UserID: 7},
			Settings: fixturePeerSettings(),
		}},
		{name: "usersUserFull", object: &tg.UsersUserFull{
			FullUser: tg.UserFull{
				ID:             7,
				About:          "about the fixture user",
				Settings:       fixturePeerSettings(),
				NotifySettings: tg.PeerNotifySettings{},
			},
			Chats: fixtureChats(),
			Users: fixtureUsers(),
		}},
		// With no about text, the settings sit earlier in the body.
		{name: "usersUserFullNoAbout", object: &tg.UsersUserFull{
			FullUser: tg.UserFull{
				ID:             7,
				Settings:       fixturePeerSettings(),
				NotifySettings: tg.PeerNotifySettings{},
			},
			Chats: fixtureChats(),
			Users: fixtureUsers(),
		}},
	}
}

func fixtureDraft() *tg.DraftMessage {
	return &tg.DraftMessage{
		NoWebpage:     true,
		InvertMedia:   true,
		ReplyTo:       &tg.InputReplyToMessage{ReplyToMsgID: 3},
		Message:       "draft text",
		Entities:      []tg.MessageEntityClass{&tg.MessageEntityBold{Offset: 0, Length: 5}},
		Media:         &tg.InputMediaDice{Emoticon: "dice"},
		Date:          1_700_000_002,
		Effect:        99,
		SuggestedPost: tg.SuggestedPost{Accepted: true, ScheduleDate: 4},
		RichMessage:   tg.RichMessage{Blocks: []tg.PageBlockClass{&tg.PageBlockDivider{}}},
	}
}

func fixtureDialogs() []tg.DialogClass {
	return []tg.DialogClass{
		&tg.Dialog{
			Peer:           &tg.PeerUser{UserID: 7},
			TopMessage:     8,
			NotifySettings: tg.PeerNotifySettings{},
			Draft:          fixtureDraft(),
		},
		&tg.Dialog{
			Peer:           &tg.PeerChannel{ChannelID: 10},
			TopMessage:     8,
			NotifySettings: tg.PeerNotifySettings{},
			Draft:          &tg.DraftMessageEmpty{Date: 1_700_000_003},
		},
	}
}

func fixtureMessages() []tg.MessageClass {
	return []tg.MessageClass{&tg.Message{
		ID:      8,
		PeerID:  &tg.PeerUser{UserID: 7},
		Date:    1_700_000_000,
		Message: "fixture message",
		ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 3},
	}}
}

func fixtureChats() []tg.ChatClass {
	return []tg.ChatClass{&tg.Channel{ID: 10, Title: "fixture channel", Photo: &tg.ChatPhotoEmpty{}, Date: 2}}
}

func fixtureUsers() []tg.UserClass {
	return []tg.UserClass{&tg.User{ID: 7, FirstName: "Fixture"}}
}

func fixtureState() tg.UpdatesState {
	return tg.UpdatesState{Pts: 1, Qts: 2, Date: 3, Seq: 4, UnreadCount: 5}
}

func fixtureUpdates() []tg.UpdateClass {
	return []tg.UpdateClass{
		&tg.UpdateDraftMessage{Peer: &tg.PeerUser{UserID: 7}, Draft: fixtureDraft()},
		&tg.UpdateDraftMessage{Peer: &tg.PeerUser{UserID: 7}, Draft: &tg.DraftMessageEmpty{Date: 1_700_000_003}},
		&tg.UpdatePeerSettings{Peer: &tg.PeerUser{UserID: 7}, Settings: fixturePeerSettings()},
	}
}

func fixturePeerSettings() tg.PeerSettings {
	return tg.PeerSettings{
		ReportSpam:             true,
		AddContact:             true,
		BlockContact:           true,
		ShareContact:           true,
		NeedContactsException:  true,
		ReportGeo:              true,
		Autoarchived:           true,
		InviteMembers:          true,
		RequestChatBroadcast:   true,
		BusinessBotPaused:      true,
		BusinessBotCanReply:    true,
		GeoDistance:            6,
		RequestChatTitle:       "requested chat",
		RequestChatDate:        9,
		BusinessBotID:          13,
		BusinessBotManageURL:   "https://example.invalid/manage",
		ChargePaidMessageStars: 14,
		RegistrationMonth:      "01.2026",
		PhoneCountry:           "BY",
		NameChangeDate:         17,
		PhotoChangeDate:        18,
	}
}
