package api_test

import (
	"context"
	"math"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

// defaultRightsGroup is one basic group or supergroup with a creator, addressed
// the way messages.editChatDefaultBannedRights addresses it.
type defaultRightsGroup struct {
	s       *store.Store
	h       mtproto.Handler
	creator store.User
	chat    store.Chat
	channel store.Channel
	super   bool
}

func newDefaultRightsGroup(t *testing.T, s *store.Store, super bool, n int, members ...store.User) defaultRightsGroup {
	t.Helper()
	ctx := context.Background()
	g := defaultRightsGroup{s: s, h: fullChannelDispatcher(s), creator: chatUser(t, s, n), super: super}
	if !super {
		ids := make([]int64, len(members))
		for i, m := range members {
			ids[i] = m.ID
		}
		chat, err := s.CreateChat(ctx, g.creator.ID, "Forever rights", ids)
		if err != nil {
			t.Fatalf("create chat: %v", err)
		}
		g.chat = chat
		return g
	}
	channel, err := s.CreateChannel(ctx, g.creator.ID, "Forever rights", "", true)
	if err != nil {
		t.Fatalf("create megagroup: %v", err)
	}
	g.channel = channel
	for _, m := range members {
		joinChannelByInvite(t, s, channel, m.ID)
	}
	return g
}

func (g defaultRightsGroup) peer(viewerID int64) tg.InputPeerClass {
	if g.super {
		return api.InputPeerChannel(viewerID, g.channel.ID)
	}
	return api.InputPeerChat(viewerID, g.chat.ID)
}

// save returns the RPC error message, or "" with the rights the answer carries.
func (g defaultRightsGroup) save(t *testing.T, userID int64, rights tg.ChatBannedRights) (tg.ChatBannedRights, string) {
	t.Helper()
	updates, rpc := editChannelDefaultRights(t, g.h, userID, g.peer(userID), rights)
	if rpc != nil {
		return tg.ChatBannedRights{}, rpc.ErrorMessage
	}
	if len(updates.Updates) != 1 {
		t.Fatalf("updates = %d, want one rights update", len(updates.Updates))
	}
	changed, ok := updates.Updates[0].(*tg.UpdateChatDefaultBannedRights)
	if !ok {
		t.Fatalf("update = %T, want *tg.UpdateChatDefaultBannedRights", updates.Updates[0])
	}
	return changed.DefaultBannedRights, ""
}

// reload reads the group again as userID, as a client does after a restart.
func (g defaultRightsGroup) reload(t *testing.T, userID int64) tg.ChatBannedRights {
	t.Helper()
	name, req := "messages.getChats", bin.Encoder(&tg.MessagesGetChatsRequest{ID: []int64{g.chat.ID}})
	if g.super {
		name, req = "channels.getChannels", &tg.ChannelsGetChannelsRequest{
			ID: []tg.InputChannelClass{api.InputChannel(userID, g.channel.ID)},
		}
	}
	var chats tg.MessagesChats
	if err := chats.Decode(&bin.Buffer{Buf: dispatchChatMethod(t, g.h, userID, name, req)}); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	if len(chats.Chats) != 1 {
		t.Fatalf("%s returned %d chats, want 1", name, len(chats.Chats))
	}
	if g.super {
		channel, ok := chats.Chats[0].(*tg.Channel)
		if !ok {
			t.Fatalf("chat = %T, want *tg.Channel", chats.Chats[0])
		}
		return channelDefaultRightsFromResponse(t, channel, g.channel.ID)
	}
	chat, ok := chats.Chats[0].(*tg.Chat)
	if !ok {
		t.Fatalf("chat = %T, want *tg.Chat", chats.Chats[0])
	}
	return chatRightsFromResponse(t, chat, g.chat.ID)
}

// version moves on every stored change of the group.
func (g defaultRightsGroup) version(t *testing.T) int {
	t.Helper()
	ctx := context.Background()
	if g.super {
		channel, found, err := g.s.ChannelByID(ctx, g.channel.ID)
		if err != nil || !found {
			t.Fatalf("load channel: found=%v err=%v", found, err)
		}
		return channel.Version
	}
	chat, found, err := g.s.ChatByID(ctx, g.chat.ID)
	if err != nil || !found {
		t.Fatalf("load chat: found=%v err=%v", found, err)
	}
	return chat.Version
}

var defaultRightsGroupKinds = []struct {
	name  string
	super bool
}{{name: "basic group"}, {name: "supergroup", super: true}}

func TestEditChatDefaultBannedRightsReadsTheForeverDateAsNoEnd(t *testing.T) {
	t.Parallel()
	for _, kind := range defaultRightsGroupKinds {
		for _, date := range []struct {
			name  string
			until int
		}{{name: "zero", until: 0}, {name: "max int32", until: math.MaxInt32}} {
			t.Run(kind.name+" "+date.name, func(t *testing.T) {
				t.Parallel()
				s := openStore(t)
				member := chatUser(t, s, 9102)
				g := newDefaultRightsGroup(t, s, kind.super, 9101, member)

				saved, rpc := g.save(t, g.creator.ID, tg.ChatBannedRights{SendPhotos: true, UntilDate: date.until})
				if rpc != "" {
					t.Fatalf("save: %s", rpc)
				}
				if !saved.SendPhotos || saved.UntilDate != 0 {
					t.Fatalf("saved rights = %+v, want SendPhotos with no date", saved)
				}
				for _, viewer := range []int64{g.creator.ID, member.ID} {
					if got := g.reload(t, viewer); !got.SendPhotos || got.SendMessages || got.UntilDate != 0 {
						t.Fatalf("rights after reload by %d = %+v, want SendPhotos alone with no date", viewer, got)
					}
				}
			})
		}
	}
}

func TestEditChatDefaultBannedRightsRefusesOtherDatesAndRights(t *testing.T) {
	t.Parallel()
	for _, kind := range defaultRightsGroupKinds {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t)
			g := newDefaultRightsGroup(t, s, kind.super, 9201, chatUser(t, s, 9202))
			if _, rpc := g.save(t, g.creator.ID, tg.ChatBannedRights{SendPolls: true}); rpc != "" {
				t.Fatalf("save previous rights: %s", rpc)
			}
			before, version := g.reload(t, g.creator.ID), g.version(t)

			refused := []tg.ChatBannedRights{
				{SendPhotos: true, UntilDate: 1893456000},
				{SendPhotos: true, UntilDate: math.MaxInt32 - 1},
				{SendPhotos: true, UntilDate: 1},
				{SendPhotos: true, UntilDate: -1},
				{ViewMessages: true, UntilDate: math.MaxInt32},
				{EditRank: true, UntilDate: math.MaxInt32},
				{SendReactions: true, UntilDate: math.MaxInt32},
				{ManageLinkedPeers: true, UntilDate: math.MaxInt32},
				{Flags: bin.Fields(1 << 30), UntilDate: math.MaxInt32},
			}
			for _, rights := range refused {
				if _, rpc := g.save(t, g.creator.ID, rights); rpc != "BANNED_RIGHTS_INVALID" {
					t.Errorf("save %+v = %q, want BANNED_RIGHTS_INVALID", rights, rpc)
				}
			}
			after, gotVersion := g.reload(t, g.creator.ID), g.version(t)
			if after != before || gotVersion != version {
				t.Fatalf("after refused saves = %+v version %d, want %+v version %d", after, gotVersion, before, version)
			}
		})
	}
}

func TestEditChatDefaultBannedRightsForeverDateKeepsWhoMayWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, kind := range defaultRightsGroupKinds {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t)
			member := chatUser(t, s, 9302)
			demoted := chatUser(t, s, 9303)
			banned := chatUser(t, s, 9304)
			members := []store.User{member}
			if kind.super {
				members = append(members, demoted, banned)
			}
			g := newDefaultRightsGroup(t, s, kind.super, 9301, members...)
			denied := []store.User{member}
			if kind.super {
				if err := s.SetChannelRole(ctx, g.channel.ID, g.creator.ID, demoted.ID, 1); err != nil {
					t.Fatalf("promote: %v", err)
				}
				if err := s.SetChannelRole(ctx, g.channel.ID, g.creator.ID, demoted.ID, 0); err != nil {
					t.Fatalf("demote: %v", err)
				}
				if err := s.SetChannelBan(ctx, g.channel.ID, g.creator.ID, banned.ID, nil, true); err != nil {
					t.Fatalf("ban: %v", err)
				}
				denied = append(denied, demoted, banned)
			}
			before, version := g.reload(t, g.creator.ID), g.version(t)

			for _, user := range denied {
				rights := tg.ChatBannedRights{SendPhotos: true, UntilDate: math.MaxInt32}
				if _, rpc := g.save(t, user.ID, rights); rpc != "PEER_ID_INVALID" {
					t.Errorf("save by %d = %q, want PEER_ID_INVALID", user.ID, rpc)
				}
			}
			after, gotVersion := g.reload(t, g.creator.ID), g.version(t)
			if after != before || gotVersion != version {
				t.Fatalf("after denied saves = %+v version %d, want %+v version %d", after, gotVersion, before, version)
			}
		})
	}
}

func TestSavedSendPhotosRestrictionRefusesMemberPhotos(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, kind := range defaultRightsGroupKinds {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t)
			blobs := newBlobs(t)
			member := chatUser(t, s, 9402)
			g := newDefaultRightsGroup(t, s, kind.super, 9401, member)
			peer := g.peer(member.ID)
			body := jpegPhotoPayload(t, 32, 32)

			// Album items are uploaded before the restriction, so the refusal
			// comes from the album send itself.
			albumIDs := []int64{94001, 94002}
			album := make([]tg.InputSingleMedia, 0, len(albumIDs))
			for _, id := range albumIDs {
				saveParts(t, s, member.ID, id, body)
				reply, err := api.UploadMediaForTest(s, member.ID, blobs, &tg.MessagesUploadMediaRequest{
					Peer: peer, Media: uploadedPhoto(id, 1, "p.jpg", jpegPhotoMD5(body)),
				})
				if err != nil {
					t.Fatalf("upload album item: %v", err)
				}
				media, ok := reply.(*tg.MessageMediaPhoto)
				if !ok {
					t.Fatalf("upload reply = %T", reply)
				}
				photo, ok := media.Photo.(*tg.Photo)
				if !ok {
					t.Fatalf("uploaded photo = %T", media.Photo)
				}
				album = append(album, tg.InputSingleMedia{
					RandomID: id,
					Media:    &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: photo.ID, AccessHash: photo.AccessHash}},
				})
			}

			saveParts(t, s, member.ID, 94003, body)
			direct, err := api.SendMediaForTest(s, member.ID, blobs, api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
				Peer:     api.InputPeerUser(member.ID, g.creator.ID),
				Media:    uploadedPhoto(94003, 1, "p.jpg", jpegPhotoMD5(body)),
				RandomID: 94003,
			})
			if err != nil {
				t.Fatalf("send forward source: %v", err)
			}
			sourceID := messageOf(t, direct).ID

			rights := tg.ChatBannedRights{SendPhotos: true, UntilDate: math.MaxInt32}
			if _, rpc := g.save(t, g.creator.ID, rights); rpc != "" {
				t.Fatalf("save: %s", rpc)
			}

			saveParts(t, s, member.ID, 94004, body)
			_, err = api.SendMediaForTest(s, member.ID, blobs, api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
				Peer: peer, Media: uploadedPhoto(94004, 1, "p.jpg", jpegPhotoMD5(body)), RandomID: 94004,
			})
			rpcError(t, err, "CHAT_WRITE_FORBIDDEN")
			_, err = api.SendMultiMediaForTestWithDemoGeneralChat(s, member.ID, &tg.MessagesSendMultiMediaRequest{
				Peer: peer, MultiMedia: album,
			})
			rpcError(t, err, "CHAT_WRITE_FORBIDDEN")

			if !kind.super {
				rpcError(t, forwardUserMediaToChat(s, member, g.creator.ID, g.chat.ID, sourceID, 94005), "CHAT_WRITE_FORBIDDEN")
				history, err := s.History(ctx, g.creator.ID, store.PeerTypeChat, g.chat.ID, 0, 20)
				if err != nil {
					t.Fatalf("history: %v", err)
				}
				for _, message := range history {
					if message.FileID != 0 && message.Action == store.ChatActionNone {
						t.Fatalf("refused photo was stored: %+v", message)
					}
				}
			}
			if _, err = api.SendMessageForTest(s, member.ID, &tg.MessagesSendMessageRequest{
				Peer: peer, Message: "text still allowed", RandomID: 94006,
			}); err != nil {
				t.Fatalf("text send with only photos off: %v", err)
			}
		})
	}
}
