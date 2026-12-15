package api_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/pgtest"
)

type startupMethod struct {
	name           string
	request        func() bin.Encoder
	response       func() bin.Decoder
	responseTypeID uint32
	assert         func(*testing.T, bin.Decoder)
	repeatable     bool
}

func startupMethods() []startupMethod {
	return []startupMethod{
		{
			name:    "saved reaction tags",
			request: func() bin.Encoder { return &tg.MessagesGetSavedReactionTagsRequest{} },
			response: func() bin.Decoder {
				return &tg.MessagesSavedReactionTagsBox{}
			},
			assert: func(t *testing.T, response bin.Decoder) {
				t.Helper()
				box, ok := response.(*tg.MessagesSavedReactionTagsBox)
				if !ok {
					t.Fatalf("response = %T, want *tg.MessagesSavedReactionTagsBox", response)
				}
				got, ok := box.SavedReactionTags.(*tg.MessagesSavedReactionTags)
				if !ok {
					t.Fatalf("saved reaction tags = %T, want *tg.MessagesSavedReactionTags", box.SavedReactionTags)
				}
				if got.Hash != 0 || len(got.Tags) != 0 {
					t.Fatalf("saved reaction tags = hash %d, %d tags; want empty", got.Hash, len(got.Tags))
				}
			},
		},
		{
			name:    "attach menu bots",
			request: func() bin.Encoder { return &tg.MessagesGetAttachMenuBotsRequest{} },
			response: func() bin.Decoder {
				return &tg.AttachMenuBotsBox{}
			},
			assert: func(t *testing.T, response bin.Decoder) {
				t.Helper()
				box, ok := response.(*tg.AttachMenuBotsBox)
				if !ok {
					t.Fatalf("response = %T, want *tg.AttachMenuBotsBox", response)
				}
				got, ok := box.AttachMenuBots.(*tg.AttachMenuBots)
				if !ok {
					t.Fatalf("attach menu bots = %T, want *tg.AttachMenuBots", box.AttachMenuBots)
				}
				if got.Hash != 0 || len(got.Bots) != 0 || len(got.Users) != 0 {
					t.Fatalf("attach menu bots = hash %d, %d bots, %d users; want empty", got.Hash, len(got.Bots), len(got.Users))
				}
			},
		},
		{
			name:       "sticker set",
			repeatable: true,
			request: func() bin.Encoder {
				return &tg.MessagesGetStickerSetRequest{Stickerset: &tg.InputStickerSetShortName{ShortName: "twemoji_reactions"}}
			},
			response: func() bin.Decoder {
				return &tg.MessagesStickerSetBox{}
			},
			assert: func(t *testing.T, response bin.Decoder) {
				t.Helper()
				box, ok := response.(*tg.MessagesStickerSetBox)
				if !ok {
					t.Fatalf("response = %T, want *tg.MessagesStickerSetBox", response)
				}
				full, ok := box.StickerSet.(*tg.MessagesStickerSet)
				if !ok {
					t.Fatalf("sticker set = %T, want *tg.MessagesStickerSet", box.StickerSet)
				}
				if full.Set.ShortName != "twemoji_reactions" || full.Set.Count != 73 || len(full.Documents) != 73 || len(full.Packs) != 73 {
					t.Fatalf("sticker set = %q count %d, %d documents and %d packs; want the 73-sticker catalogue", full.Set.ShortName, full.Set.Count, len(full.Documents), len(full.Packs))
				}
			},
		},
		{
			name:     "all drafts",
			request:  func() bin.Encoder { return &tg.MessagesGetAllDraftsRequest{} },
			response: func() bin.Decoder { return &tg.UpdatesBox{} },
			assert: func(t *testing.T, response bin.Decoder) {
				t.Helper()
				box, ok := response.(*tg.UpdatesBox)
				if !ok {
					t.Fatalf("response = %T, want *tg.UpdatesBox", response)
				}
				got, ok := box.Updates.(*tg.Updates)
				if !ok {
					t.Fatalf("drafts = %T, want *tg.Updates", box.Updates)
				}
				if len(got.Updates) != 0 || len(got.Users) != 0 || len(got.Chats) != 0 || got.Seq != 0 {
					t.Fatalf("drafts = %d updates, %d users, %d chats, seq %d; want empty", len(got.Updates), len(got.Users), len(got.Chats), got.Seq)
				}
			},
		},
		{
			name:     "received messages",
			request:  func() bin.Encoder { return &tg.MessagesReceivedMessagesRequest{} },
			response: func() bin.Decoder { return &tg.ReceivedNotifyMessageVector{} },
			assert: func(t *testing.T, response bin.Decoder) {
				t.Helper()
				got, ok := response.(*tg.ReceivedNotifyMessageVector)
				if !ok {
					t.Fatalf("response = %T, want *tg.ReceivedNotifyMessageVector", response)
				}
				if len(got.Elems) != 0 {
					t.Fatalf("received messages = %d, want empty", len(got.Elems))
				}
			},
		},
		{
			name:     "joined communities",
			request:  func() bin.Encoder { return &tg.CommunitiesGetJoinedCommunitiesRequest{} },
			response: func() bin.Decoder { return &tg.MessagesChatsBox{} },
			assert: func(t *testing.T, response bin.Decoder) {
				t.Helper()
				box, ok := response.(*tg.MessagesChatsBox)
				if !ok {
					t.Fatalf("response = %T, want *tg.MessagesChatsBox", response)
				}
				got, ok := box.Chats.(*tg.MessagesChats)
				if !ok {
					t.Fatalf("joined communities = %T, want *tg.MessagesChats", box.Chats)
				}
				if len(got.Chats) != 0 {
					t.Fatalf("joined communities = %d, want empty", len(got.Chats))
				}
			},
		},
		{
			name:           "stickers",
			request:        func() bin.Encoder { return &tg.MessagesGetStickersRequest{Emoticon: "👍", Hash: 0} },
			responseTypeID: tg.MessagesStickersTypeID,
			repeatable:     true,
		},
		{
			name:           "all stickers",
			request:        func() bin.Encoder { return &tg.MessagesGetAllStickersRequest{Hash: 0} },
			responseTypeID: tg.MessagesAllStickersTypeID,
			repeatable:     true,
		},
		{
			name:           "recent stickers",
			request:        func() bin.Encoder { return &tg.MessagesGetRecentStickersRequest{Hash: 0} },
			responseTypeID: tg.MessagesRecentStickersTypeID,
			repeatable:     true,
		},
		{
			name:           "favorite stickers",
			request:        func() bin.Encoder { return &tg.MessagesGetFavedStickersRequest{Hash: 0} },
			responseTypeID: tg.MessagesFavedStickersTypeID,
			repeatable:     true,
		},
		{
			name:           "featured stickers",
			request:        func() bin.Encoder { return &tg.MessagesGetFeaturedStickersRequest{Hash: 0} },
			responseTypeID: tg.MessagesFeaturedStickersTypeID,
			repeatable:     true,
		},
		{
			name:           "emoji stickers",
			request:        func() bin.Encoder { return &tg.MessagesGetEmojiStickersRequest{Hash: 0} },
			responseTypeID: tg.MessagesAllStickersTypeID,
			repeatable:     true,
		},
		{
			name:           "featured emoji stickers",
			request:        func() bin.Encoder { return &tg.MessagesGetFeaturedEmojiStickersRequest{Hash: 0} },
			responseTypeID: tg.MessagesFeaturedStickersTypeID,
			repeatable:     true,
		},
		{
			name:           "saved GIFs",
			request:        func() bin.Encoder { return &tg.MessagesGetSavedGifsRequest{Hash: 0} },
			responseTypeID: tg.MessagesSavedGifsTypeID,
			repeatable:     true,
		},
		{
			name:           "emoji groups",
			request:        func() bin.Encoder { return &tg.MessagesGetEmojiGroupsRequest{Hash: 0} },
			responseTypeID: tg.MessagesEmojiGroupsTypeID,
			repeatable:     true,
		},
		{
			name:           "emoji keyword languages",
			request:        func() bin.Encoder { return &tg.MessagesGetEmojiKeywordsLanguagesRequest{LangCodes: []string{"en"}} },
			responseTypeID: bin.TypeVector,
			repeatable:     true,
		},
		{
			name:           "available reactions",
			request:        func() bin.Encoder { return &tg.MessagesGetAvailableReactionsRequest{Hash: 0} },
			responseTypeID: tg.MessagesAvailableReactionsTypeID,
			repeatable:     true,
		},
		{
			name:           "reaction notification settings",
			request:        func() bin.Encoder { return &tg.AccountGetReactionsNotifySettingsRequest{} },
			responseTypeID: tg.ReactionsNotifySettingsTypeID,
			repeatable:     true,
		},
		{
			name:           "top peers",
			request:        func() bin.Encoder { return &tg.ContactsGetTopPeersRequest{} },
			responseTypeID: tg.ContactsTopPeersDisabledTypeID,
			repeatable:     true,
		},
		{
			name:           "quick replies",
			request:        func() bin.Encoder { return &tg.MessagesGetQuickRepliesRequest{Hash: 0} },
			responseTypeID: tg.MessagesQuickRepliesTypeID,
			repeatable:     true,
		},
		{
			name:           "scheduled history",
			request:        func() bin.Encoder { return &tg.MessagesGetScheduledHistoryRequest{Peer: &tg.InputPeerSelf{}, Hash: 0} },
			responseTypeID: tg.MessagesMessagesTypeID,
			repeatable:     true,
		},
		{
			name:           "ephemeral welcome messages with no hash",
			request:        func() bin.Encoder { return &tg.EphemeralGetWelcomeMessagesRequest{Peer: &tg.InputPeerSelf{}, Hash: 0} },
			response:       func() bin.Decoder { return &tg.EphemeralWelcomeMessagesBox{} },
			responseTypeID: tg.EphemeralWelcomeMessagesTypeID,
			assert:         assertEmptyEphemeralWelcomeMessages,
			repeatable:     true,
		},
		{
			name: "ephemeral welcome messages with a mismatched hash",
			request: func() bin.Encoder {
				return &tg.EphemeralGetWelcomeMessagesRequest{Peer: &tg.InputPeerSelf{}, Hash: 123}
			},
			response:       func() bin.Decoder { return &tg.EphemeralWelcomeMessagesBox{} },
			responseTypeID: tg.EphemeralWelcomeMessagesTypeID,
			assert:         assertEmptyEphemeralWelcomeMessages,
			repeatable:     true,
		},
		{
			name:           "contact signup notification",
			request:        func() bin.Encoder { return &tg.AccountGetContactSignUpNotificationRequest{} },
			responseTypeID: tg.BoolFalseTypeID,
			repeatable:     true,
		},
		{
			name:           "premium promo",
			request:        func() bin.Encoder { return &tg.HelpGetPremiumPromoRequest{} },
			responseTypeID: tg.HelpPremiumPromoTypeID,
			repeatable:     true,
		},
		{
			name:           "all stories",
			request:        func() bin.Encoder { return &tg.StoriesGetAllStoriesRequest{} },
			responseTypeID: tg.StoriesAllStoriesTypeID,
			repeatable:     true,
		},
		{
			name:           "star gift active auctions",
			request:        func() bin.Encoder { return &tg.PaymentsGetStarGiftActiveAuctionsRequest{Hash: 0} },
			responseTypeID: tg.PaymentsStarGiftActiveAuctionsTypeID,
			repeatable:     true,
		},
		{
			name:           "timezone list",
			request:        func() bin.Encoder { return &tg.HelpGetTimezonesListRequest{Hash: 1} },
			response:       func() bin.Decoder { return &tg.HelpTimezonesListBox{} },
			responseTypeID: tg.HelpTimezonesListTypeID,
			repeatable:     true,
			assert: func(t *testing.T, response bin.Decoder) {
				t.Helper()
				box, ok := response.(*tg.HelpTimezonesListBox)
				if !ok {
					t.Fatalf("response = %T, want *tg.HelpTimezonesListBox", response)
				}
				got, ok := box.TimezonesList.(*tg.HelpTimezonesList)
				if !ok {
					t.Fatalf("timezones = %T, want *tg.HelpTimezonesList", box.TimezonesList)
				}
				if got.Hash != 0 || len(got.Timezones) != 0 {
					t.Fatalf("timezones = hash %d, %d entries; want empty", got.Hash, len(got.Timezones))
				}
			},
		},
		{
			name: "saved music",
			request: func() bin.Encoder {
				return &tg.UsersGetSavedMusicRequest{ID: &tg.InputUserSelf{}, Limit: 10, Hash: 1}
			},
			response:       func() bin.Decoder { return &tg.UsersSavedMusicBox{} },
			responseTypeID: tg.UsersSavedMusicTypeID,
			repeatable:     true,
			assert: func(t *testing.T, response bin.Decoder) {
				t.Helper()
				box, ok := response.(*tg.UsersSavedMusicBox)
				if !ok {
					t.Fatalf("response = %T, want *tg.UsersSavedMusicBox", response)
				}
				got, ok := box.SavedMusic.(*tg.UsersSavedMusic)
				if !ok {
					t.Fatalf("saved music = %T, want *tg.UsersSavedMusic", box.SavedMusic)
				}
				if got.Count != 0 || len(got.Documents) != 0 {
					t.Fatalf("saved music = count %d, %d documents; want empty", got.Count, len(got.Documents))
				}
			},
		},
		{
			name: "pinned stories",
			request: func() bin.Encoder {
				return &tg.StoriesGetPinnedStoriesRequest{Peer: &tg.InputPeerSelf{}, Limit: 10}
			},
			response:       func() bin.Decoder { return &tg.StoriesStories{} },
			responseTypeID: tg.StoriesStoriesTypeID,
			repeatable:     true,
			assert: func(t *testing.T, response bin.Decoder) {
				t.Helper()
				got, ok := response.(*tg.StoriesStories)
				if !ok {
					t.Fatalf("response = %T, want *tg.StoriesStories", response)
				}
				if got.Count != 0 || len(got.Stories) != 0 || len(got.PinnedToTop) != 0 || len(got.Chats) != 0 || len(got.Users) != 0 {
					t.Fatalf("pinned stories = count %d, %d stories, %d pinned IDs, %d chats, %d users; want empty", got.Count, len(got.Stories), len(got.PinnedToTop), len(got.Chats), len(got.Users))
				}
			},
		},
		{
			name: "saved star gifts",
			request: func() bin.Encoder {
				return &tg.PaymentsGetSavedStarGiftsRequest{Peer: &tg.InputPeerSelf{}, Limit: 10}
			},
			response:       func() bin.Decoder { return &tg.PaymentsSavedStarGifts{} },
			responseTypeID: tg.PaymentsSavedStarGiftsTypeID,
			repeatable:     true,
			assert: func(t *testing.T, response bin.Decoder) {
				t.Helper()
				got, ok := response.(*tg.PaymentsSavedStarGifts)
				if !ok {
					t.Fatalf("response = %T, want *tg.PaymentsSavedStarGifts", response)
				}
				if got.Count != 0 || len(got.Gifts) != 0 || got.NextOffset != "" || len(got.Chats) != 0 || len(got.Users) != 0 {
					t.Fatalf("saved gifts = count %d, %d gifts, offset %q, %d chats, %d users; want empty", got.Count, len(got.Gifts), got.NextOffset, len(got.Chats), len(got.Users))
				}
			},
		},
		{
			name:           "account TTL",
			request:        func() bin.Encoder { return &tg.AccountGetAccountTTLRequest{} },
			response:       func() bin.Decoder { return &tg.AccountDaysTTL{} },
			responseTypeID: tg.AccountDaysTTLTypeID,
			repeatable:     true,
			assert: func(t *testing.T, response bin.Decoder) {
				t.Helper()
				got, ok := response.(*tg.AccountDaysTTL)
				if !ok {
					t.Fatalf("response = %T, want *tg.AccountDaysTTL", response)
				}
				if got.Days != 365 {
					t.Fatalf("account TTL = %d days, want 365", got.Days)
				}
			},
		},
		{
			name:           "default history TTL",
			request:        func() bin.Encoder { return &tg.MessagesGetDefaultHistoryTTLRequest{} },
			response:       func() bin.Decoder { return &tg.DefaultHistoryTTL{} },
			responseTypeID: tg.DefaultHistoryTTLTypeID,
			repeatable:     true,
			assert: func(t *testing.T, response bin.Decoder) {
				t.Helper()
				got, ok := response.(*tg.DefaultHistoryTTL)
				if !ok {
					t.Fatalf("response = %T, want *tg.DefaultHistoryTTL", response)
				}
				if got.Period != 0 {
					t.Fatalf("default history TTL period = %d, want 0", got.Period)
				}
			},
		},
		{
			name: "message views",
			request: func() bin.Encoder {
				return &tg.MessagesGetMessagesViewsRequest{
					Peer:      &tg.InputPeerChannel{ChannelID: 1, AccessHash: 1},
					ID:        []int{11, 12},
					Increment: true,
				}
			},
			response:       func() bin.Decoder { return &tg.MessagesMessageViews{} },
			responseTypeID: tg.MessagesMessageViewsTypeID,
			repeatable:     true,
			assert: func(t *testing.T, response bin.Decoder) {
				t.Helper()
				got, ok := response.(*tg.MessagesMessageViews)
				if !ok {
					t.Fatalf("message views = %T, want *tg.MessagesMessageViews", response)
				}
				if len(got.Views) != 2 {
					t.Fatalf("message views count = %d, want 2", len(got.Views))
				}
				for i, view := range got.Views {
					if count, ok := view.GetViews(); !ok || count != 0 {
						t.Fatalf("message views[%d] = %d present=%v, want 0 present", i, count, ok)
					}
					if _, ok := view.GetForwards(); ok {
						t.Fatalf("message views[%d] has forwards; want omitted", i)
					}
					if _, ok := view.GetReplies(); ok {
						t.Fatalf("message views[%d] has replies; want omitted", i)
					}
				}
			},
		},
	}
}

func assertEmptyEphemeralWelcomeMessages(t *testing.T, response bin.Decoder) {
	t.Helper()
	box, ok := response.(*tg.EphemeralWelcomeMessagesBox)
	if !ok {
		t.Fatalf("response = %T, want *tg.EphemeralWelcomeMessagesBox", response)
	}
	got, ok := box.WelcomeMessages.(*tg.EphemeralWelcomeMessages)
	if !ok {
		t.Fatalf("welcome messages = %T, want *tg.EphemeralWelcomeMessages", box.WelcomeMessages)
	}
	if got.Hash != 0 || len(got.Messages) != 0 {
		t.Fatalf("welcome messages = hash %d with %d messages; want empty", got.Hash, len(got.Messages))
	}
}

type startupDispatcherTransport struct {
	mu   sync.Mutex
	sent [][]byte
}

func (t *startupDispatcherTransport) Send(_ context.Context, b *bin.Buffer) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sent = append(t.sent, slices.Clone(b.Buf))
	return nil
}

func (*startupDispatcherTransport) Recv(context.Context, *bin.Buffer) error { return io.EOF }
func (*startupDispatcherTransport) Close() error                            { return nil }

func (transport *startupDispatcherTransport) result(t *testing.T, key crypto.AuthKey, msgID int64) []byte {
	t.Helper()
	transport.mu.Lock()
	frames := slices.Clone(transport.sent)
	transport.mu.Unlock()

	cipher := crypto.NewClientCipher(crypto.DefaultRand())
	for _, frame := range frames {
		message := &crypto.EncryptedMessage{}
		if err := message.DecodeWithoutCopy(&bin.Buffer{Buf: frame}); err != nil {
			t.Fatalf("decode server frame: %v", err)
		}
		decrypted, err := cipher.Decrypt(key, message)
		if err != nil {
			t.Fatalf("decrypt server frame: %v", err)
		}
		var result proto.Result
		if err := result.Decode(&bin.Buffer{Buf: decrypted.Data()}); err != nil {
			continue
		}
		if result.RequestMessageID == msgID {
			return slices.Clone(result.Result)
		}
	}
	t.Fatalf("no RPC result for msg id %d in %d replies", msgID, len(frames))
	return nil
}

func dispatchStartup(t *testing.T, h mtproto.Handler, method startupMethod, userID int64, provisional bool) []byte {
	t.Helper()
	key := testKey()
	transport := &startupDispatcherTransport{}
	conn := mtproto.NewTestConn(transport, key)
	var body bin.Buffer
	if err := method.request().Encode(&body); err != nil {
		t.Fatalf("encode %s request: %v", method.name, err)
	}
	const msgID = int64(1 << 32)
	if err := h.OnMessage(conn, &mtproto.Request{
		KeyKind:     mtproto.AuthKeyPermanent,
		AuthKeyID:   key.ID,
		UserID:      userID,
		Provisional: provisional,
		MsgID:       msgID,
		Buf:         &body,
		Ctx:         context.Background(),
	}); err != nil {
		t.Fatalf("dispatch %s: %v", method.name, err)
	}
	return transport.result(t, key, msgID)
}

func dispatchStartupError(t *testing.T, h mtproto.Handler, method startupMethod, userID int64) error {
	t.Helper()
	key := testKey()
	var body bin.Buffer
	if err := method.request().Encode(&body); err != nil {
		t.Fatalf("encode %s request: %v", method.name, err)
	}
	return h.OnMessage(mtproto.NewTestConn(&startupDispatcherTransport{}, key), &mtproto.Request{
		KeyKind:   mtproto.AuthKeyPermanent,
		AuthKeyID: key.ID,
		UserID:    userID,
		MsgID:     int64(1 << 32),
		Buf:       &body,
		Ctx:       context.Background(),
	})
}

type constructorOnlyRequest uint32

func (r constructorOnlyRequest) Encode(b *bin.Buffer) error {
	b.PutID(uint32(r))
	return nil
}

func TestStartupMethodsThroughDispatcher(t *testing.T) {
	s := openStore(t)
	h := api.New(
		s,
		2,
		&tg.Config{},
		slog.New(slog.DiscardHandler),
		false,
		1,
		nil,
		1,
		pgtest.PeerDeriver(), pgtest.PhotoDeriver(),
		config.RateLimitsConfig{},
		config.RegistrationInvite,
	)

	for _, method := range startupMethods() {
		t.Run(method.name, func(t *testing.T) {
			t.Run("authorized", func(t *testing.T) {
				body := dispatchStartup(t, h, method, 1, false)
				if method.responseTypeID != 0 {
					buffer := &bin.Buffer{Buf: body}
					got, err := buffer.PeekID()
					if err != nil {
						t.Fatalf("read authorized response type: %v", err)
					}
					if got != method.responseTypeID {
						t.Fatalf("authorized response type = %#x, want %#x", got, method.responseTypeID)
					}
				}
				if method.response != nil {
					response := method.response()
					if err := response.Decode(&bin.Buffer{Buf: body}); err != nil {
						t.Fatalf("decode authorized response: %v", err)
					}
					method.assert(t, response)
				}
			})

			if method.repeatable {
				t.Run("repeated", func(t *testing.T) {
					first := dispatchStartup(t, h, method, 1, false)
					second := dispatchStartup(t, h, method, 1, false)
					if !bytes.Equal(first, second) {
						t.Fatalf("repeated response changed: %x != %x", first, second)
					}
				})
			}

			for _, session := range []struct {
				name        string
				userID      int64
				provisional bool
			}{
				{name: "unauthenticated"},
				{name: "provisional", userID: 1, provisional: true},
			} {
				t.Run(session.name, func(t *testing.T) {
					body := dispatchStartup(t, h, method, session.userID, session.provisional)
					rpc := &mt.RPCError{}
					if err := rpc.Decode(&bin.Buffer{Buf: body}); err != nil {
						t.Fatalf("decode rejection: %v", err)
					}
					if rpc.ErrorCode != 401 || rpc.ErrorMessage != "AUTH_KEY_UNREGISTERED" {
						t.Fatalf("rejection = %d %q, want 401 AUTH_KEY_UNREGISTERED", rpc.ErrorCode, rpc.ErrorMessage)
					}
				})
			}
		})
	}
}

func TestOtherEphemeralMethodsRemainUnimplemented(t *testing.T) {
	h := api.New(
		nil,
		2,
		&tg.Config{},
		slog.New(slog.DiscardHandler),
		false,
		1,
		nil,
		1,
		pgtest.PeerDeriver(), pgtest.PhotoDeriver(),
		config.RateLimitsConfig{},
		config.RegistrationInvite,
	)

	for _, method := range []struct {
		name string
		id   uint32
	}{
		{name: "ephemeral.sendMessage", id: tg.EphemeralSendMessageRequestTypeID},
		{name: "ephemeral.deleteMessage", id: tg.EphemeralDeleteMessageRequestTypeID},
		{name: "ephemeral.reportMessage", id: tg.EphemeralReportMessageRequestTypeID},
		{name: "ephemeral.getCallbackAnswer", id: tg.EphemeralGetCallbackAnswerRequestTypeID},
		{name: "ephemeral.editMessage", id: tg.EphemeralEditMessageRequestTypeID},
		{name: "ephemeral.deleteWelcomeMessage", id: tg.EphemeralDeleteWelcomeMessageRequestTypeID},
		{name: "ephemeral.deleteAllWelcomeMessages", id: tg.EphemeralDeleteAllWelcomeMessagesRequestTypeID},
	} {
		t.Run(method.name, func(t *testing.T) {
			request := startupMethod{
				name: method.name,
				request: func() bin.Encoder {
					return constructorOnlyRequest(method.id)
				},
			}
			err := dispatchStartupError(t, h, request, 1)
			rpc := mustRPCError(t, err)
			if rpc.Code != 400 || rpc.Message != "INPUT_METHOD_INVALID" {
				t.Fatalf("rejection = %d %q, want 400 INPUT_METHOD_INVALID", rpc.Code, rpc.Message)
			}
		})
	}
}
