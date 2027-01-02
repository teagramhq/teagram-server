package e2e_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestLaunchGetterResults(t *testing.T) {
	t.Parallel()
	f := newHelpPollingFixture(t)
	const phone = "+15551239982"
	seedUsernameUsers(t, f.ctx, f.store, phone)
	flow := auth.NewFlow(
		auth.Constant(smokeUsernameForPhone(phone), smokeUsernamePassword, auth.CodeAuthenticatorFunc(func(ctx context.Context, _ *tg.AuthSentCode) (string, error) {
			return f.codes.wait(ctx)
		})),
		auth.SendCodeOptions{},
	)
	client := f.newClient(&session.StorageMemory{})
	if err := client.Run(f.ctx, func(ctx context.Context) error {
		if err := client.Auth().IfNecessary(ctx, flow); err != nil {
			return fmt.Errorf("login: %w", err)
		}
		return checkLaunchGetterResults(ctx, client.API())
	}); err != nil {
		t.Fatalf("launch getter calls: %v", err)
	}

	unboundClient := f.newClient(&session.StorageMemory{})
	if err := unboundClient.Run(f.ctx, func(ctx context.Context) error {
		_, err := unboundClient.API().MessagesGetWebPagePreview(ctx, &tg.MessagesGetWebPagePreviewRequest{
			Message: "https://example.invalid/private-preview-text",
		})
		if err == nil {
			return errors.New("messages.getWebPagePreview for unbound key succeeded, want AUTH_KEY_UNREGISTERED")
		}
		if !tgerr.Is(err, "AUTH_KEY_UNREGISTERED") {
			return fmt.Errorf("messages.getWebPagePreview for unbound key = %w, want AUTH_KEY_UNREGISTERED", err)
		}
		_, err = unboundClient.API().MessagesGetArchivedStickers(ctx, &tg.MessagesGetArchivedStickersRequest{
			Masks: true, Emojis: true, OffsetID: 42, Limit: 10,
		})
		if err == nil {
			return errors.New("messages.getArchivedStickers for unbound key succeeded, want AUTH_KEY_UNREGISTERED")
		}
		if !tgerr.Is(err, "AUTH_KEY_UNREGISTERED") {
			return fmt.Errorf("messages.getArchivedStickers for unbound key = %w, want AUTH_KEY_UNREGISTERED", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("unbound launch getter: %v", err)
	}
}

func checkLaunchGetterResults(ctx context.Context, client *tg.Client) error {
	if err := checkThemeWallpaperResults(ctx, client); err != nil {
		return fmt.Errorf("theme and wallpaper getters: %w", err)
	}
	if err := checkMAIN2154WebStartupGetters(ctx, client); err != nil {
		return fmt.Errorf("saved music and emoji keyword getters: %w", err)
	}

	accountTTL, err := client.AccountGetAccountTTL(ctx)
	if err != nil {
		return fmt.Errorf("account.getAccountTTL: %w", err)
	}
	if accountTTL.Days != 365 {
		return fmt.Errorf("account.getAccountTTL days = %d, want 365", accountTTL.Days)
	}

	historyTTL, err := client.MessagesGetDefaultHistoryTTL(ctx)
	if err != nil {
		return fmt.Errorf("messages.getDefaultHistoryTTL: %w", err)
	}
	if historyTTL.Period != 0 {
		return fmt.Errorf("messages.getDefaultHistoryTTL period = %d, want 0", historyTTL.Period)
	}
	if err := checkWebPagePreviewResults(ctx, client); err != nil {
		return fmt.Errorf("messages.getWebPagePreview: %w", err)
	}

	for _, hash := range []int64{0, 1} {
		timezones, err := client.HelpGetTimezonesList(ctx, int(hash))
		if err != nil {
			return fmt.Errorf("help.getTimezonesList: %w", err)
		}
		if err := assertFullGetterVariant("help.getTimezonesList", timezones, &tg.HelpTimezonesList{}); err != nil {
			return err
		}
		if result, ok := timezones.(*tg.HelpTimezonesList); ok && (result.Hash != 0 || len(result.Timezones) != 0) {
			return fmt.Errorf("help.getTimezonesList = hash %d, %d timezones; want empty", result.Hash, len(result.Timezones))
		}

		topReactions, err := client.MessagesGetTopReactions(ctx, &tg.MessagesGetTopReactionsRequest{Limit: 20, Hash: hash})
		if err != nil {
			return fmt.Errorf("messages.getTopReactions: %w", err)
		}
		if err := assertEmptyReactionsGetter("messages.getTopReactions", hash, topReactions); err != nil {
			return err
		}

		recentReactions, err := client.MessagesGetRecentReactions(ctx, &tg.MessagesGetRecentReactionsRequest{Limit: 20, Hash: hash})
		if err != nil {
			return fmt.Errorf("messages.getRecentReactions: %w", err)
		}
		if err := assertEmptyReactionsGetter("messages.getRecentReactions", hash, recentReactions); err != nil {
			return err
		}

		defaultTagReactions, err := client.MessagesGetDefaultTagReactions(ctx, hash)
		if err != nil {
			return fmt.Errorf("messages.getDefaultTagReactions: %w", err)
		}
		if err := assertEmptyReactionsGetter("messages.getDefaultTagReactions", hash, defaultTagReactions); err != nil {
			return err
		}

		availableEffects, err := client.MessagesGetAvailableEffects(ctx, int(hash))
		if err != nil {
			return fmt.Errorf("messages.getAvailableEffects: %w", err)
		}
		if err := assertEmptyAvailableEffects("messages.getAvailableEffects", int(hash), availableEffects); err != nil {
			return err
		}

		emojiStickerGroups, err := client.MessagesGetEmojiStickerGroups(ctx, int(hash))
		if err != nil {
			return fmt.Errorf("messages.getEmojiStickerGroups: %w", err)
		}
		if err := assertEmptyEmojiStickerGroups("messages.getEmojiStickerGroups", int(hash), emojiStickerGroups); err != nil {
			return err
		}

		stickers, err := client.MessagesGetStickers(ctx, &tg.MessagesGetStickersRequest{Emoticon: "👍", Hash: hash})
		if err != nil {
			return fmt.Errorf("messages.getStickers: %w", err)
		}
		if err := assertFullGetterVariant("messages.getStickers", stickers, &tg.MessagesStickers{}); err != nil {
			return err
		}
		if result, ok := stickers.(*tg.MessagesStickers); ok && (result.Hash != 0 || len(result.Stickers) != 0) {
			return fmt.Errorf("messages.getStickers = hash %d, %d stickers; want empty", result.Hash, len(result.Stickers))
		}

		allStickers, err := client.MessagesGetAllStickers(ctx, hash)
		if err != nil {
			return fmt.Errorf("messages.getAllStickers: %w", err)
		}
		if err := assertFullGetterVariant("messages.getAllStickers", allStickers, &tg.MessagesAllStickers{}); err != nil {
			return err
		}
		if result, ok := allStickers.(*tg.MessagesAllStickers); ok && (result.Hash != 0 || len(result.Sets) != 0) {
			return fmt.Errorf("messages.getAllStickers = hash %d, %d sets; want empty", result.Hash, len(result.Sets))
		}

		archivedStickers, err := client.MessagesGetArchivedStickers(ctx, &tg.MessagesGetArchivedStickersRequest{
			Masks: hash == 0, Emojis: hash != 0, OffsetID: hash, Limit: 20,
		})
		if err != nil {
			return fmt.Errorf("messages.getArchivedStickers: %w", err)
		}
		if archivedStickers.Count != 0 || len(archivedStickers.Sets) != 0 {
			return fmt.Errorf("messages.getArchivedStickers = count %d, %d sets; want empty", archivedStickers.Count, len(archivedStickers.Sets))
		}

		recentStickers, err := client.MessagesGetRecentStickers(ctx, &tg.MessagesGetRecentStickersRequest{Hash: hash})
		if err != nil {
			return fmt.Errorf("messages.getRecentStickers: %w", err)
		}
		if err := assertFullGetterVariant("messages.getRecentStickers", recentStickers, &tg.MessagesRecentStickers{}); err != nil {
			return err
		}
		if result, ok := recentStickers.(*tg.MessagesRecentStickers); ok && (result.Hash != 0 || len(result.Packs) != 0 || len(result.Stickers) != 0 || len(result.Dates) != 0) {
			return errors.New("messages.getRecentStickers returned data for empty history")
		}

		favedStickers, err := client.MessagesGetFavedStickers(ctx, hash)
		if err != nil {
			return fmt.Errorf("messages.getFavedStickers: %w", err)
		}
		if err := assertFullGetterVariant("messages.getFavedStickers", favedStickers, &tg.MessagesFavedStickers{}); err != nil {
			return err
		}
		if result, ok := favedStickers.(*tg.MessagesFavedStickers); ok && (result.Hash != 0 || len(result.Packs) != 0 || len(result.Stickers) != 0) {
			return errors.New("messages.getFavedStickers returned data for empty favorites")
		}

		featuredStickers, err := client.MessagesGetFeaturedStickers(ctx, hash)
		if err != nil {
			return fmt.Errorf("messages.getFeaturedStickers: %w", err)
		}
		if err := assertFullGetterVariant("messages.getFeaturedStickers", featuredStickers, &tg.MessagesFeaturedStickers{}); err != nil {
			return err
		}
		result, ok := featuredStickers.(*tg.MessagesFeaturedStickers)
		if !ok {
			return fmt.Errorf("messages.getFeaturedStickers = %T, want *tg.MessagesFeaturedStickers", featuredStickers)
		}
		if result.Hash == 0 || result.Count != 1 || len(result.Sets) != 1 || len(result.Unread) != 0 {
			return fmt.Errorf("messages.getFeaturedStickers = hash %d, count %d, %d sets and %d unread; want the Twemoji catalogue", result.Hash, result.Count, len(result.Sets), len(result.Unread))
		}
		covered, ok := result.Sets[0].(*tg.StickerSetCovered)
		if !ok || covered.Set.ShortName != "twemoji_reactions" || covered.Set.Count != 73 {
			return fmt.Errorf("messages.getFeaturedStickers cover = %T; want twemoji_reactions with 73 stickers", result.Sets[0])
		}
		if _, ok := covered.Cover.(*tg.Document); !ok {
			return fmt.Errorf("messages.getFeaturedStickers cover document = %T; want *tg.Document", covered.Cover)
		}

		emojiStickers, err := client.MessagesGetEmojiStickers(ctx, hash)
		if err != nil {
			return fmt.Errorf("messages.getEmojiStickers: %w", err)
		}
		if err := assertFullGetterVariant("messages.getEmojiStickers", emojiStickers, &tg.MessagesAllStickers{}); err != nil {
			return err
		}
		if result, ok := emojiStickers.(*tg.MessagesAllStickers); ok && (result.Hash != 0 || len(result.Sets) != 0) {
			return fmt.Errorf("messages.getEmojiStickers = hash %d, %d sets; want empty", result.Hash, len(result.Sets))
		}

		featuredEmoji, err := client.MessagesGetFeaturedEmojiStickers(ctx, hash)
		if err != nil {
			return fmt.Errorf("messages.getFeaturedEmojiStickers: %w", err)
		}
		if err := assertFullGetterVariant("messages.getFeaturedEmojiStickers", featuredEmoji, &tg.MessagesFeaturedStickers{}); err != nil {
			return err
		}
		result, ok = featuredEmoji.(*tg.MessagesFeaturedStickers)
		if !ok || result == nil {
			return fmt.Errorf("messages.getFeaturedEmojiStickers = %T, want *tg.MessagesFeaturedStickers", featuredEmoji)
		}
		if result.Hash == 0 || result.Count != 1 || len(result.Sets) != 1 || len(result.Unread) != 0 {
			return fmt.Errorf("messages.getFeaturedEmojiStickers = hash %d, count %d, %d sets and %d unread; want the Twemoji custom emoji set", result.Hash, result.Count, len(result.Sets), len(result.Unread))
		}
		covered, ok = result.Sets[0].(*tg.StickerSetCovered)
		if !ok || covered.Set.ShortName != "twemoji_custom_emojis" || covered.Set.Count != 73 || !covered.Set.GetEmojis() {
			return fmt.Errorf("messages.getFeaturedEmojiStickers cover = %T; want twemoji_custom_emojis with 73 emojis", result.Sets[0])
		}
		if _, ok := covered.Cover.(*tg.Document); !ok {
			return fmt.Errorf("messages.getFeaturedEmojiStickers cover document = %T; want *tg.Document", covered.Cover)
		}

		savedGifs, err := client.MessagesGetSavedGifs(ctx, hash)
		if err != nil {
			return fmt.Errorf("messages.getSavedGifs: %w", err)
		}
		if err := assertFullGetterVariant("messages.getSavedGifs", savedGifs, &tg.MessagesSavedGifs{}); err != nil {
			return err
		}
		if result, ok := savedGifs.(*tg.MessagesSavedGifs); ok && (result.Hash != 0 || len(result.Gifs) != 0) {
			return fmt.Errorf("messages.getSavedGifs = hash %d, %d GIFs; want empty", result.Hash, len(result.Gifs))
		}

		savedMusic, err := client.UsersGetSavedMusic(ctx, &tg.UsersGetSavedMusicRequest{
			ID:    &tg.InputUserSelf{},
			Limit: 10,
			Hash:  hash,
		})
		if err != nil {
			return fmt.Errorf("users.getSavedMusic: %w", err)
		}
		if err := assertFullGetterVariant("users.getSavedMusic", savedMusic, &tg.UsersSavedMusic{}); err != nil {
			return err
		}
		if result, ok := savedMusic.(*tg.UsersSavedMusic); ok && (result.Count != 0 || len(result.Documents) != 0) {
			return fmt.Errorf("users.getSavedMusic = count %d, %d documents; want empty", result.Count, len(result.Documents))
		}

		emojiGroups, err := client.MessagesGetEmojiGroups(ctx, int(hash))
		if err != nil {
			return fmt.Errorf("messages.getEmojiGroups: %w", err)
		}
		if err := assertFullGetterVariant("messages.getEmojiGroups", emojiGroups, &tg.MessagesEmojiGroups{}); err != nil {
			return err
		}
		if result, ok := emojiGroups.(*tg.MessagesEmojiGroups); ok && (result.Hash != 0 || len(result.Groups) != 0) {
			return fmt.Errorf("messages.getEmojiGroups = hash %d, %d groups; want empty", result.Hash, len(result.Groups))
		}

		availableReactions, err := client.MessagesGetAvailableReactions(ctx, int(hash))
		if err != nil {
			return fmt.Errorf("messages.getAvailableReactions: %w", err)
		}
		if err := assertFullGetterVariant("messages.getAvailableReactions", availableReactions, &tg.MessagesAvailableReactions{}); err != nil {
			return err
		}
		if result, ok := availableReactions.(*tg.MessagesAvailableReactions); ok && (result.Hash == 0 || len(result.Reactions) == 0) {
			return fmt.Errorf("messages.getAvailableReactions = hash %d, %d reactions; want non-empty", result.Hash, len(result.Reactions))
		}

		quickReplies, err := client.MessagesGetQuickReplies(ctx, hash)
		if err != nil {
			return fmt.Errorf("messages.getQuickReplies: %w", err)
		}
		if err := assertFullGetterVariant("messages.getQuickReplies", quickReplies, &tg.MessagesQuickReplies{}); err != nil {
			return err
		}
		if result, ok := quickReplies.(*tg.MessagesQuickReplies); ok && (len(result.QuickReplies) != 0 || len(result.Messages) != 0 || len(result.Chats) != 0 || len(result.Users) != 0) {
			return errors.New("messages.getQuickReplies returned data for empty shortcuts")
		}

		scheduled, err := client.MessagesGetScheduledHistory(ctx, &tg.MessagesGetScheduledHistoryRequest{Peer: &tg.InputPeerSelf{}, Hash: hash})
		if err != nil {
			return fmt.Errorf("messages.getScheduledHistory: %w", err)
		}
		if err := assertFullGetterVariant("messages.getScheduledHistory", scheduled, &tg.MessagesMessages{}); err != nil {
			return err
		}
		if result, ok := scheduled.(*tg.MessagesMessages); ok && (len(result.Messages) != 0 || len(result.Topics) != 0 || len(result.Chats) != 0 || len(result.Users) != 0) {
			return errors.New("messages.getScheduledHistory returned data for empty schedule")
		}

		auctions, err := client.PaymentsGetStarGiftActiveAuctions(ctx, hash)
		if err != nil {
			return fmt.Errorf("payments.getStarGiftActiveAuctions: %w", err)
		}
		if err := assertFullGetterVariant("payments.getStarGiftActiveAuctions", auctions, &tg.PaymentsStarGiftActiveAuctions{}); err != nil {
			return err
		}
		if result, ok := auctions.(*tg.PaymentsStarGiftActiveAuctions); ok && (len(result.Auctions) != 0 || len(result.Users) != 0 || len(result.Chats) != 0) {
			return errors.New("payments.getStarGiftActiveAuctions returned data for empty auctions")
		}
	}

	languages, err := client.MessagesGetEmojiKeywordsLanguages(ctx, []string{"en"})
	if err != nil {
		return fmt.Errorf("messages.getEmojiKeywordsLanguages: %w", err)
	}
	if len(languages) != 0 {
		return fmt.Errorf("messages.getEmojiKeywordsLanguages = %d languages, want empty", len(languages))
	}

	notify, err := client.AccountGetReactionsNotifySettings(ctx)
	if err != nil {
		return fmt.Errorf("account.getReactionsNotifySettings: %w", err)
	}
	if _, ok := notify.MessagesNotifyFrom.(*tg.ReactionNotificationsFromContacts); !ok {
		return fmt.Errorf("account.getReactionsNotifySettings messages source = %T, want contacts", notify.MessagesNotifyFrom)
	}
	if _, ok := notify.StoriesNotifyFrom.(*tg.ReactionNotificationsFromContacts); !ok {
		return fmt.Errorf("account.getReactionsNotifySettings stories source = %T, want contacts", notify.StoriesNotifyFrom)
	}
	if notify.PollVotesNotifyFrom != nil || notify.ShowPreviews {
		return fmt.Errorf("account.getReactionsNotifySettings = poll source %T, previews %v; want defaults", notify.PollVotesNotifyFrom, notify.ShowPreviews)
	}
	if _, ok := notify.Sound.(*tg.NotificationSoundDefault); !ok {
		return fmt.Errorf("account.getReactionsNotifySettings sound = %T, want default", notify.Sound)
	}

	topPeers, err := client.ContactsGetTopPeers(ctx, &tg.ContactsGetTopPeersRequest{})
	if err != nil {
		return fmt.Errorf("contacts.getTopPeers: %w", err)
	}
	if _, ok := topPeers.(*tg.ContactsTopPeersDisabled); !ok {
		return fmt.Errorf("contacts.getTopPeers = %T, want disabled", topPeers)
	}

	contactSignup, err := client.AccountGetContactSignUpNotification(ctx)
	if err != nil {
		return fmt.Errorf("account.getContactSignUpNotification: %w", err)
	}
	if contactSignup {
		return errors.New("account.getContactSignUpNotification = true, want false")
	}

	promo, err := client.HelpGetPremiumPromo(ctx)
	if err != nil {
		return fmt.Errorf("help.getPremiumPromo: %w", err)
	}
	if promo.StatusText != "" || len(promo.StatusEntities) != 0 || len(promo.VideoSections) != 0 || len(promo.Videos) != 0 || len(promo.PeriodOptions) != 0 || len(promo.Users) != 0 {
		return errors.New("help.getPremiumPromo returned data in empty promo")
	}

	stories, err := client.StoriesGetAllStories(ctx, &tg.StoriesGetAllStoriesRequest{})
	if err != nil {
		return fmt.Errorf("stories.getAllStories: %w", err)
	}
	if result, ok := stories.(*tg.StoriesAllStories); !ok {
		return fmt.Errorf("stories.getAllStories = %T, want empty stories", stories)
	} else if result.HasMore || result.Count != 0 || result.State != "" || len(result.PeerStories) != 0 || len(result.Chats) != 0 || len(result.Users) != 0 {
		return errors.New("stories.getAllStories returned data for empty story list")
	}
	if err := checkMAIN1505StaticGetters(ctx, client); err != nil {
		return err
	}

	pinnedStories, err := client.StoriesGetPinnedStories(ctx, &tg.StoriesGetPinnedStoriesRequest{
		Peer:  &tg.InputPeerSelf{},
		Limit: 10,
	})
	if err != nil {
		return fmt.Errorf("stories.getPinnedStories: %w", err)
	}
	if pinnedStories.Count != 0 || len(pinnedStories.Stories) != 0 || len(pinnedStories.PinnedToTop) != 0 || len(pinnedStories.Chats) != 0 || len(pinnedStories.Users) != 0 {
		return errors.New("stories.getPinnedStories returned data for empty pinned story list")
	}

	savedGifts, err := client.PaymentsGetSavedStarGifts(ctx, &tg.PaymentsGetSavedStarGiftsRequest{
		Peer:  &tg.InputPeerSelf{},
		Limit: 10,
	})
	if err != nil {
		return fmt.Errorf("payments.getSavedStarGifts: %w", err)
	}
	if savedGifts.Count != 0 || len(savedGifts.Gifts) != 0 || savedGifts.NextOffset != "" || len(savedGifts.Chats) != 0 || len(savedGifts.Users) != 0 {
		return errors.New("payments.getSavedStarGifts returned data for empty saved gift list")
	}

	if err := checkMAIN1719WebStartupGetters(ctx, client); err != nil {
		return err
	}

	return nil
}

func checkWebPagePreviewResults(ctx context.Context, client *tg.Client) error {
	var networkRequests atomic.Int32
	previewServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		networkRequests.Add(1)
	}))
	defer previewServer.Close()
	previewURL := previewServer.URL + "/preview?token=private-preview-token"

	for _, withEntities := range []bool{false, true} {
		request := &tg.MessagesGetWebPagePreviewRequest{Message: previewURL}
		if withEntities {
			request.SetEntities([]tg.MessageEntityClass{
				&tg.MessageEntityURL{Offset: 0, Length: len(previewURL)},
			})
		}
		result, err := client.MessagesGetWebPagePreview(ctx, request)
		if err != nil {
			return fmt.Errorf("call with entities=%v: %w", withEntities, err)
		}
		if _, ok := result.Media.(*tg.MessageMediaEmpty); !ok {
			return fmt.Errorf("call with entities=%v media = %T, want *tg.MessageMediaEmpty", withEntities, result.Media)
		}
		if len(result.Chats) != 0 || len(result.Users) != 0 {
			return fmt.Errorf("call with entities=%v returned %d chats and %d users, want empty", withEntities, len(result.Chats), len(result.Users))
		}
		if count := networkRequests.Load(); count != 0 {
			return fmt.Errorf("call with entities=%v made %d outbound URL requests, want none", withEntities, count)
		}
	}

	messageText := "link message " + previewURL
	sent, err := client.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
		Peer:     &tg.InputPeerSelf{},
		Message:  messageText,
		RandomID: 18670001,
	})
	if err != nil {
		return fmt.Errorf("send message containing URL: %w", err)
	}
	updates, ok := sent.(*tg.Updates)
	if !ok {
		return fmt.Errorf("send message containing URL result = %T, want *tg.Updates", sent)
	}
	found := false
	for _, update := range updates.Updates {
		newMessage, ok := update.(*tg.UpdateNewMessage)
		if !ok {
			continue
		}
		message, ok := newMessage.Message.(*tg.Message)
		if ok && message.Out && message.Message == messageText {
			found = true
			break
		}
	}
	if !found {
		return errors.New("send message containing URL did not return the original outgoing text")
	}
	if count := networkRequests.Load(); count != 0 {
		return fmt.Errorf("sending message containing URL made %d outbound URL requests, want none", count)
	}
	return nil
}

func checkMAIN1719WebStartupGetters(ctx context.Context, client *tg.Client) error {
	peerStories, err := client.StoriesGetPeerStories(ctx, &tg.InputPeerSelf{})
	if err != nil {
		return fmt.Errorf("stories.getPeerStories: %w", err)
	}
	if peerStories.Stories.Peer == nil || len(peerStories.Stories.Stories) != 0 || len(peerStories.Chats) != 0 || len(peerStories.Users) != 0 {
		return errors.New("stories.getPeerStories returned data or omitted the peer")
	}

	birthdays, err := client.ContactsGetBirthdays(ctx)
	if err != nil {
		return fmt.Errorf("contacts.getBirthdays: %w", err)
	}
	if len(birthdays.Contacts) != 0 || len(birthdays.Users) != 0 {
		return errors.New("contacts.getBirthdays returned data for an empty birthday list")
	}

	privacyResult, err := client.MessagesGetPaidReactionPrivacy(ctx)
	if err != nil {
		return fmt.Errorf("messages.getPaidReactionPrivacy: %w", err)
	}
	privacyUpdates, ok := privacyResult.(*tg.UpdateShort)
	if !ok {
		return fmt.Errorf("messages.getPaidReactionPrivacy = %T, want *tg.UpdateShort", privacyResult)
	}
	privacyUpdate, ok := privacyUpdates.Update.(*tg.UpdatePaidReactionPrivacy)
	if !ok {
		return fmt.Errorf("messages.getPaidReactionPrivacy payload = %T, want *tg.UpdatePaidReactionPrivacy", privacyUpdates.Update)
	}
	if _, ok := privacyUpdate.Private.(*tg.PaidReactionPrivacyDefault); !ok {
		return fmt.Errorf("messages.getPaidReactionPrivacy privacy = %T, want default", privacyUpdate.Private)
	}

	stars, err := client.PaymentsGetStarsStatus(ctx, &tg.PaymentsGetStarsStatusRequest{Peer: &tg.InputPeerSelf{}})
	if err != nil {
		return fmt.Errorf("payments.getStarsStatus: %w", err)
	}
	balance, ok := stars.Balance.(*tg.StarsAmount)
	if !ok || balance.Amount != 0 || balance.Nanos != 0 || len(stars.Subscriptions) != 0 || len(stars.History) != 0 {
		return fmt.Errorf("payments.getStarsStatus = %#v, want zero balance and empty lists", stars)
	}

	searchCounters, err := client.MessagesGetSearchCounters(ctx, &tg.MessagesGetSearchCountersRequest{
		Peer:    &tg.InputPeerSelf{},
		Filters: []tg.MessagesFilterClass{&tg.InputMessagesFilterEmpty{}, &tg.InputMessagesFilterPhotos{}},
	})
	if err != nil {
		return fmt.Errorf("messages.getSearchCounters: %w", err)
	}
	if len(searchCounters) != 2 || searchCounters[0].Count != 0 || searchCounters[1].Count != 0 {
		return fmt.Errorf("messages.getSearchCounters = %#v, want two zero counts", searchCounters)
	}
	if _, ok := searchCounters[0].Filter.(*tg.InputMessagesFilterEmpty); !ok {
		return fmt.Errorf("messages.getSearchCounters first filter = %T, want empty filter", searchCounters[0].Filter)
	}
	if _, ok := searchCounters[1].Filter.(*tg.InputMessagesFilterPhotos); !ok {
		return fmt.Errorf("messages.getSearchCounters second filter = %T, want photo filter", searchCounters[1].Filter)
	}

	savedHistory, err := client.MessagesGetSavedHistory(ctx, &tg.MessagesGetSavedHistoryRequest{
		Peer:  &tg.InputPeerSelf{},
		Limit: 10,
	})
	if err != nil {
		return fmt.Errorf("messages.getSavedHistory: %w", err)
	}
	if history, ok := savedHistory.(*tg.MessagesMessages); !ok || len(history.Messages) != 0 || len(history.Topics) != 0 || len(history.Chats) != 0 || len(history.Users) != 0 {
		return fmt.Errorf("messages.getSavedHistory = %#v, want empty messages", savedHistory)
	}

	connectedBots, err := client.AccountGetConnectedBots(ctx)
	if err != nil {
		return fmt.Errorf("account.getConnectedBots: %w", err)
	}
	if len(connectedBots.ConnectedBots) != 0 || len(connectedBots.Users) != 0 {
		return errors.New("account.getConnectedBots returned connected bots")
	}

	passkeys, err := client.AccountGetPasskeys(ctx)
	if err != nil {
		return fmt.Errorf("account.getPasskeys: %w", err)
	}
	if len(passkeys.Passkeys) != 0 {
		return errors.New("account.getPasskeys returned passkeys")
	}

	webAuthorizations, err := client.AccountGetWebAuthorizations(ctx)
	if err != nil {
		return fmt.Errorf("account.getWebAuthorizations: %w", err)
	}
	if len(webAuthorizations.Authorizations) != 0 || len(webAuthorizations.Users) != 0 {
		return errors.New("account.getWebAuthorizations returned authorizations")
	}

	return nil
}

func checkMAIN1505StaticGetters(ctx context.Context, client *tg.Client) error {
	archive, err := client.StoriesGetStoriesArchive(ctx, &tg.StoriesGetStoriesArchiveRequest{
		Peer: &tg.InputPeerSelf{}, OffsetID: 0, Limit: 20,
	})
	if err != nil {
		return fmt.Errorf("stories.getStoriesArchive: %w", err)
	}
	if archive.Count != 0 || len(archive.Stories) != 0 || len(archive.Chats) != 0 || len(archive.Users) != 0 {
		return fmt.Errorf("stories.getStoriesArchive returned %d stories, want empty", archive.Count)
	}

	for _, hash := range []int64{0, 1} {
		colors, err := client.HelpGetPeerColors(ctx, int(hash))
		if err != nil {
			return fmt.Errorf("help.getPeerColors: %w", err)
		}
		if err := assertEmptyPeerColorsResult("help.getPeerColors", colors); err != nil {
			return err
		}

		profileColors, err := client.HelpGetPeerProfileColors(ctx, int(hash))
		if err != nil {
			return fmt.Errorf("help.getPeerProfileColors: %w", err)
		}
		if err := assertEmptyPeerColorsResult("help.getPeerProfileColors", profileColors); err != nil {
			return err
		}

		tones, err := client.AicomposeGetTones(ctx, hash)
		if err != nil {
			return fmt.Errorf("aicompose.getTones: %w", err)
		}
		result, ok := tones.(*tg.AicomposeTones)
		if !ok || result.Hash != 0 || len(result.Tones) != 0 || len(result.Users) != 0 {
			return fmt.Errorf("aicompose.getTones = %#v, want full empty tones", tones)
		}

		statuses, err := client.AccountGetDefaultEmojiStatuses(ctx, hash)
		if err != nil {
			return fmt.Errorf("account.getDefaultEmojiStatuses: %w", err)
		}
		statusResult, ok := statuses.(*tg.AccountEmojiStatuses)
		if !ok || statusResult.Hash != 0 || len(statusResult.Statuses) != 0 {
			return fmt.Errorf("account.getDefaultEmojiStatuses = %#v, want full empty statuses", statuses)
		}
		if err := checkCollectibleEmojiStatuses(ctx, client, hash); err != nil {
			return err
		}
	}
	return nil
}

func checkCollectibleEmojiStatuses(ctx context.Context, client *tg.Client, hash int64) error {
	statuses, err := client.AccountGetCollectibleEmojiStatuses(ctx, hash)
	if err != nil {
		return fmt.Errorf("account.getCollectibleEmojiStatuses: %w", err)
	}
	if hash == 0 {
		if _, ok := statuses.(*tg.AccountEmojiStatusesNotModified); !ok {
			return fmt.Errorf("account.getCollectibleEmojiStatuses = %#v, want not modified", statuses)
		}
		return nil
	}
	statusResult, ok := statuses.(*tg.AccountEmojiStatuses)
	if !ok || statusResult.Hash != 0 || len(statusResult.Statuses) != 0 {
		return fmt.Errorf("account.getCollectibleEmojiStatuses = %#v, want full empty statuses", statuses)
	}
	return nil
}

func checkMAIN2154WebStartupGetters(ctx context.Context, client *tg.Client) error {
	savedMusicIDs, err := client.AccountGetSavedMusicIDs(ctx, 0)
	if err != nil {
		return fmt.Errorf("account.getSavedMusicIds: %w", err)
	}
	ids, ok := savedMusicIDs.(*tg.AccountSavedMusicIDs)
	if !ok || len(ids.IDs) != 0 {
		return fmt.Errorf("account.getSavedMusicIds = %#v, want empty IDs", savedMusicIDs)
	}

	emojiKeywords, err := client.MessagesGetEmojiKeywordsDifference(ctx, &tg.MessagesGetEmojiKeywordsDifferenceRequest{
		LangCode:    "en",
		FromVersion: 0,
	})
	if err != nil {
		return fmt.Errorf("messages.getEmojiKeywordsDifference: %w", err)
	}
	if emojiKeywords.LangCode != "en" || emojiKeywords.FromVersion != 0 || emojiKeywords.Version != 0 || len(emojiKeywords.Keywords) != 0 {
		return fmt.Errorf("messages.getEmojiKeywordsDifference = %+v, want an empty en result at version 0", emojiKeywords)
	}
	return nil
}

func assertEmptyPeerColorsResult(name string, got tg.HelpPeerColorsClass) error {
	result, ok := got.(*tg.HelpPeerColors)
	if !ok || result.Hash != 0 || len(result.Colors) != 0 {
		return fmt.Errorf("%s = %#v, want full empty colors", name, got)
	}
	return nil
}

func testMAIN1505PeerGetters(ctx context.Context, client *tg.Client, userID, chatID, channelID int64) error {
	recommendationRequest := &tg.ChannelsGetChannelRecommendationsRequest{}
	recommendationRequest.SetChannel(inputChannel(userID, channelID))
	recommendations, err := client.ChannelsGetChannelRecommendations(ctx, recommendationRequest)
	if err != nil {
		return fmt.Errorf("channels.getChannelRecommendations: %w", err)
	}
	chats, ok := recommendations.(*tg.MessagesChats)
	if !ok || len(chats.Chats) != 0 {
		return fmt.Errorf("channels.getChannelRecommendations = %#v, want empty chats", recommendations)
	}

	inviteRequest := &tg.MessagesGetExportedChatInvitesRequest{
		Peer: &tg.InputPeerChat{ChatID: chatID}, AdminID: &tg.InputUserSelf{},
		OffsetDate: 123, OffsetLink: "cursor", Limit: 20,
	}
	inviteRequest.SetRevoked(true)
	inviteRequest.SetOffsetDate(123)
	inviteRequest.SetOffsetLink("cursor")
	invites, err := client.MessagesGetExportedChatInvites(ctx, inviteRequest)
	if err != nil {
		return fmt.Errorf("messages.getExportedChatInvites: %w", err)
	}
	if invites.Count != 0 || len(invites.Invites) != 0 || len(invites.Users) != 0 {
		return fmt.Errorf("messages.getExportedChatInvites = count %d, %d invites, %d users; want empty", invites.Count, len(invites.Invites), len(invites.Users))
	}
	return nil
}

func assertEmptyReactionsGetter(name string, hash int64, got tg.MessagesReactionsClass) error {
	result, ok := got.(*tg.MessagesReactions)
	if !ok {
		return fmt.Errorf("%s with hash %d = %T, want full empty reactions", name, hash, got)
	}
	if result.Hash != 0 || len(result.Reactions) != 0 {
		return fmt.Errorf("%s = hash %d, %d reactions; want empty", name, result.Hash, len(result.Reactions))
	}
	return nil
}

func checkThemeWallpaperResults(ctx context.Context, client *tg.Client) error {
	wallPapers, err := client.AccountGetWallPapers(ctx, 0)
	if err != nil {
		return fmt.Errorf("account.getWallPapers: %w", err)
	}
	wallPapersFull, ok := wallPapers.(*tg.AccountWallPapers)
	if !ok {
		return fmt.Errorf("account.getWallPapers with hash 0 = %T, want full empty wallpapers", wallPapers)
	}
	if wallPapersFull.Hash == 0 || len(wallPapersFull.Wallpapers) != 0 {
		return fmt.Errorf("account.getWallPapers = hash %d, %d wallpapers; want nonzero hash and empty list", wallPapersFull.Hash, len(wallPapersFull.Wallpapers))
	}
	wallPapersUnchanged, err := client.AccountGetWallPapers(ctx, wallPapersFull.Hash)
	if err != nil {
		return fmt.Errorf("account.getWallPapers with returned hash: %w", err)
	}
	if _, ok := wallPapersUnchanged.(*tg.AccountWallPapersNotModified); !ok {
		return fmt.Errorf("account.getWallPapers with returned hash = %T, want not modified", wallPapersUnchanged)
	}

	chatThemes, err := client.AccountGetChatThemes(ctx, 0)
	if err != nil {
		return fmt.Errorf("account.getChatThemes: %w", err)
	}
	chatThemesFull, ok := chatThemes.(*tg.AccountThemes)
	if !ok {
		return fmt.Errorf("account.getChatThemes with hash 0 = %T, want full empty themes", chatThemes)
	}
	if chatThemesFull.Hash == 0 || len(chatThemesFull.Themes) != 0 {
		return fmt.Errorf("account.getChatThemes = hash %d, %d themes; want nonzero hash and empty list", chatThemesFull.Hash, len(chatThemesFull.Themes))
	}
	chatThemesUnchanged, err := client.AccountGetChatThemes(ctx, chatThemesFull.Hash)
	if err != nil {
		return fmt.Errorf("account.getChatThemes with returned hash: %w", err)
	}
	if _, ok := chatThemesUnchanged.(*tg.AccountThemesNotModified); !ok {
		return fmt.Errorf("account.getChatThemes with returned hash = %T, want not modified", chatThemesUnchanged)
	}
	return nil
}

func assertEmptyAvailableEffects(name string, hash int, got tg.MessagesAvailableEffectsClass) error {
	result, ok := got.(*tg.MessagesAvailableEffects)
	if !ok {
		return fmt.Errorf("%s with hash %d = %T, want full empty effects", name, hash, got)
	}
	if result.Hash != 0 || len(result.Effects) != 0 || len(result.Documents) != 0 {
		return fmt.Errorf("%s = hash %d, %d effects and %d documents; want empty", name, result.Hash, len(result.Effects), len(result.Documents))
	}
	return nil
}

func assertEmptyEmojiStickerGroups(name string, hash int, got tg.MessagesEmojiGroupsClass) error {
	result, ok := got.(*tg.MessagesEmojiGroups)
	if !ok {
		return fmt.Errorf("%s with hash %d = %T, want full empty groups", name, hash, got)
	}
	if result.Hash != 0 || len(result.Groups) != 0 {
		return fmt.Errorf("%s = hash %d, %d groups; want empty", name, result.Hash, len(result.Groups))
	}
	return nil
}

func assertFullGetterVariant(name string, got, want any) error {
	if reflect.TypeOf(got) != reflect.TypeOf(want) {
		return fmt.Errorf("%s = %T, want %T", name, got, want)
	}
	return nil
}

func testSmokeLaunchGetters(t *testing.T) {
	t.Helper()
	f := newSmokeFixture(t)
	const phone = "+15551046003"
	seedSmokeUsers(t, f, phone)
	client := newSmokeClient(t, f, "launch-getters", phone)
	if err := client.call(f.ctx, checkLaunchGetterResults); err != nil {
		t.Fatalf("launch getter calls: %v", err)
	}
	if err := client.call(f.ctx, checkMAIN5344StartupCalls); err != nil {
		t.Fatalf("startup and chat list calls: %v", err)
	}
	chat, err := f.store.CreateChat(f.ctx, client.id, "Smoke manage", nil)
	if err != nil {
		t.Fatalf("create getter group fixture: %v", err)
	}
	channelID := createBroadcastChannel(t, f.ctx, client.cmds, "Smoke recommendations")
	if err := client.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
		return testMAIN1505PeerGetters(ctx, api, client.id, chat.ID, channelID)
	}); err != nil {
		t.Fatalf("group manage and channel getter calls: %v", err)
	}
	if err := client.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
		return testMAIN1646ChannelOpenGetters(ctx, api, client.id, channelID)
	}); err != nil {
		t.Fatalf("channel-open getter calls: %v", err)
	}
	if err := client.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
		return testMAIN1326MessageViews(ctx, api, client.id, channelID)
	}); err != nil {
		t.Fatalf("channel message views getter: %v", err)
	}
}

func testMAIN1646ChannelOpenGetters(ctx context.Context, client *tg.Client, userID, channelID int64) error {
	peer := peerChannel(userID, channelID)
	sendAs, err := client.ChannelsGetSendAs(ctx, &tg.ChannelsGetSendAsRequest{Peer: peer})
	if err != nil {
		return fmt.Errorf("channels.getSendAs: %w", err)
	}
	if len(sendAs.Peers) != 0 || len(sendAs.Chats) != 0 || len(sendAs.Users) != 0 {
		return fmt.Errorf("channels.getSendAs = %d peers, %d chats, %d users; want empty", len(sendAs.Peers), len(sendAs.Chats), len(sendAs.Users))
	}

	sponsored, err := client.MessagesGetSponsoredMessages(ctx, &tg.MessagesGetSponsoredMessagesRequest{Peer: peer})
	if err != nil {
		return fmt.Errorf("messages.getSponsoredMessages: %w", err)
	}
	if _, ok := sponsored.(*tg.MessagesSponsoredMessagesEmpty); !ok {
		return fmt.Errorf("messages.getSponsoredMessages = %T, want empty sponsored messages", sponsored)
	}
	return nil
}

func testMAIN1326MessageViews(ctx context.Context, client *tg.Client, userID, channelID int64) error {
	const postText = "launch getter views"
	peer := peerChannel(userID, channelID)
	result, err := client.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
		Peer:     peer,
		Message:  postText,
		RandomID: 4653321,
	})
	if err != nil {
		return fmt.Errorf("messages.sendMessage: %w", err)
	}
	updates, ok := result.(*tg.Updates)
	if !ok {
		return fmt.Errorf("messages.sendMessage result = %T, want *tg.Updates", result)
	}
	var postID int
	for _, update := range updates.Updates {
		newPost, ok := update.(*tg.UpdateNewChannelMessage)
		if !ok {
			continue
		}
		post, ok := newPost.Message.(*tg.Message)
		if !ok {
			return fmt.Errorf("messages.sendMessage post = %T, want *tg.Message", newPost.Message)
		}
		if post.Message == postText {
			postID = post.ID
			break
		}
	}
	if postID == 0 {
		return errors.New("messages.sendMessage returned no channel post")
	}

	views, err := client.MessagesGetMessagesViews(ctx, &tg.MessagesGetMessagesViewsRequest{
		Peer:      peer,
		ID:        []int{postID},
		Increment: true,
	})
	if err != nil {
		return fmt.Errorf("messages.getMessagesViews: %w", err)
	}
	if len(views.Views) != 1 {
		return fmt.Errorf("messages.getMessagesViews returned %d entries, want 1", len(views.Views))
	}
	if count, ok := views.Views[0].GetViews(); !ok || count != 0 {
		return fmt.Errorf("messages.getMessagesViews count = %d present=%v, want 0 present", count, ok)
	}
	if _, ok := views.Views[0].GetForwards(); ok {
		return errors.New("messages.getMessagesViews included forwards; want omitted")
	}
	if _, ok := views.Views[0].GetReplies(); ok {
		return errors.New("messages.getMessagesViews included replies; want omitted")
	}
	return nil
}

func checkMAIN5344StartupCalls(ctx context.Context, client *tg.Client) error {
	result, err := client.HelpGetAppConfig(ctx, 0)
	if err != nil {
		return fmt.Errorf("help.getAppConfig: %w", err)
	}
	appConfig, ok := result.(*tg.HelpAppConfig)
	if !ok {
		return fmt.Errorf("help.getAppConfig = %T, want full config", result)
	}
	object, ok := appConfig.Config.(*tg.JSONObject)
	if !ok {
		return fmt.Errorf("help.getAppConfig config = %T, want JSON object", appConfig.Config)
	}
	var newsFeed string
	for _, value := range object.Value {
		if text, ok := value.Value.(*tg.JSONString); ok && value.Key == "news_feed" {
			newsFeed = text.Value
		}
	}
	if newsFeed != "disabled" {
		return fmt.Errorf("app config news_feed = %q, want disabled", newsFeed)
	}

	event := tg.InputFeedEvent{
		Peer:  &tg.InputPeerChannel{ChannelID: 1, AccessHash: 2},
		MsgID: 3, Action: "list_view", Surface: "chat_list",
	}
	event.SetDurationMs(1500)
	event.SetEventTime(1_800_000_000)
	event.SetRandomID(4)
	reported, err := client.MessagesReportFeedEvents(ctx, []tg.InputFeedEvent{event})
	if err != nil {
		return fmt.Errorf("messages.reportFeedEvents: %w", err)
	}
	if !reported {
		return errors.New("messages.reportFeedEvents = false, want true")
	}
	transcription, err := client.MessagesGetTranscriptionModels(ctx, 1)
	if err != nil {
		return fmt.Errorf("messages.getTranscriptionModels: %w", err)
	}
	if len(transcription) != 0 {
		return fmt.Errorf("messages.getTranscriptionModels = %v, want none", transcription)
	}
	voip, err := client.MessagesGetVoipModels(ctx, 1)
	if err != nil {
		return fmt.Errorf("messages.getVoipModels: %w", err)
	}
	if len(voip) != 0 {
		return fmt.Errorf("messages.getVoipModels = %v, want none", voip)
	}
	return checkRecentEmojiStatuses(ctx, client)
}

func checkRecentEmojiStatuses(ctx context.Context, client *tg.Client) error {
	statuses, err := client.AccountGetRecentEmojiStatuses(ctx, 0)
	if err != nil {
		return fmt.Errorf("account.getRecentEmojiStatuses: %w", err)
	}
	full, ok := statuses.(*tg.AccountEmojiStatuses)
	if !ok || full.Hash != 0 || len(full.Statuses) != 0 {
		return fmt.Errorf("account.getRecentEmojiStatuses = %#v, want full empty statuses", statuses)
	}
	return nil
}
