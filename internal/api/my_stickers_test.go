package api_test

import (
	"context"
	"slices"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

func TestGetMyStickersListsOnlyTheCallersLiveSets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	blobs := testBlobs(t)
	s := openStickerStore(t, blobs)
	owner, err := s.CreateUser(ctx, "+15551819301")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	other, err := s.CreateUser(ctx, "+15551819302")
	if err != nil {
		t.Fatalf("create other: %v", err)
	}
	h := fullChannelDispatcher(s)

	if got := stickerRPCError(t, dispatchChatMethod(t, h, 0, "messages.getMyStickers", &tg.MessagesGetMyStickersRequest{Limit: 30})); got != "AUTH_KEY_UNREGISTERED" {
		t.Fatalf("getMyStickers without a session = %q, want AUTH_KEY_UNREGISTERED", got)
	}
	if empty := getMyStickers(t, h, owner.ID, 0, 30); empty.Count != 0 || len(empty.Sets) != 0 {
		t.Fatalf("getMyStickers before any set = %+v, want empty", empty)
	}

	firstRequest := createStickerRequest("mine_first", storedStickerDocument(t, s, blobs, owner.ID, validStickerTGS(t)), false, false)
	secondSticker := storedStickerDocument(t, s, blobs, owner.ID, validStickerTGS(t))
	firstRequest.Stickers = append(firstRequest.Stickers, tg.InputStickerSetItem{
		Document: &tg.InputDocument{ID: secondSticker.ID, AccessHash: secondSticker.AccessHash}, Emoji: "⭐",
	})
	first := createStickerSet(t, h, owner.ID, firstRequest)
	second := createStickerSet(t, h, owner.ID, createStickerRequest("mine_second",
		storedStickerDocument(t, s, blobs, owner.ID, validStickerTGSSize(t, 100, 100)), false, true))
	foreign := createStickerSet(t, h, other.ID, createStickerRequest("theirs",
		storedStickerDocument(t, s, blobs, other.ID, validStickerTGS(t)), false, false))
	// Installing another account's set does not make it one the caller created.
	if got := installStickerSet(t, h, owner.ID, &tg.InputStickerSetID{ID: foreign.Set.ID, AccessHash: foreign.Set.AccessHash}); got != "success" {
		t.Fatalf("install foreign set = %q", got)
	}
	if got := installStickerSet(t, h, owner.ID, &tg.InputStickerSetID{ID: first.Set.ID, AccessHash: first.Set.AccessHash}); got != "success" {
		t.Fatalf("install own set = %q", got)
	}

	// Mask sets are neither sticker nor emoji sets, so they are not listed or counted.
	createStickerSet(t, h, owner.ID, createStickerRequest("mine_mask",
		storedStickerDocument(t, s, blobs, owner.ID, validStickerTGS(t)), true, false))

	assertPage := func(label string, userID, offsetID int64, limit, wantCount int, wantIDs ...int64) *tg.MessagesMyStickers {
		t.Helper()
		page := getMyStickers(t, h, userID, offsetID, limit)
		ids := make([]int64, 0, len(page.Sets))
		for _, result := range page.Sets {
			covered := coveredStickerSet(t, result)
			if !covered.Set.Creator {
				t.Errorf("%s: set %d lacks the creator flag", label, covered.Set.ID)
			}
			ids = append(ids, covered.Set.ID)
		}
		if page.Count != wantCount || !slices.Equal(ids, wantIDs) {
			t.Fatalf("%s: count %d sets %v, want count %d sets %v", label, page.Count, ids, wantCount, wantIDs)
		}
		return page
	}

	all := assertPage("first page", owner.ID, 0, 30, 2, second.Set.ID, first.Set.ID)
	assertPage("limit of one", owner.ID, 0, 1, 2, second.Set.ID)
	assertPage("unset limit", owner.ID, 0, 0, 2, second.Set.ID, first.Set.ID)
	assertPage("after newest", owner.ID, second.Set.ID, 30, 2, first.Set.ID)
	assertPage("after oldest", owner.ID, first.Set.ID, 30, 2)
	assertPage("foreign offset", owner.ID, foreign.Set.ID, 30, 2, second.Set.ID, first.Set.ID)
	assertPage("negative offset", owner.ID, -1, 30, 2)
	assertPage("other account", other.ID, 0, 30, 1, foreign.Set.ID)
	assertPage("other account at a foreign offset", other.ID, second.Set.ID, 30, 1)

	emojiSet, regularSet := coveredStickerSet(t, all.Sets[0]), coveredStickerSet(t, all.Sets[1])
	if !emojiSet.Set.Emojis || regularSet.Set.Emojis || regularSet.Set.Count != 2 {
		t.Fatalf("set flags = %+v and %+v, want an emoji set and a two-sticker regular set", emojiSet.Set, regularSet.Set)
	}
	if _, installed := regularSet.Set.GetInstalledDate(); !installed {
		t.Error("installed own set lacks installed_date")
	}
	if _, installed := emojiSet.Set.GetInstalledDate(); installed {
		t.Error("own set that is not installed carries installed_date")
	}
	wantCover := func(label string, set *tg.StickerSetCovered, documentID int64) {
		t.Helper()
		if cover, ok := set.Cover.(*tg.Document); !ok || cover.ID != documentID {
			t.Fatalf("%s cover = %#v, want document %d", label, set.Cover, documentID)
		}
	}
	wantCover("regular set", regularSet, first.Documents[0].GetID())
	wantCover("emoji set", emojiSet, second.Documents[0].GetID())

	moved, ok := first.Documents[1].(*tg.Document)
	if !ok {
		t.Fatalf("second sticker = %T, want *tg.Document", first.Documents[1])
	}
	dispatchChatMethod(t, h, owner.ID, "stickers.changeStickerPosition", &tg.StickersChangeStickerPositionRequest{
		Sticker: &tg.InputDocument{ID: moved.ID, AccessHash: moved.AccessHash}, Position: 0,
	})
	wantCover("reordered set", coveredStickerSet(t, getMyStickers(t, h, owner.ID, second.Set.ID, 30).Sets[0]), moved.ID)

	ref, err := store.StickerSetAdminRefByID(second.Set.ID)
	if err != nil {
		t.Fatalf("build takedown reference: %v", err)
	}
	if _, err = s.TakedownUserStickerSet(ctx, ref, "test takedown", make([]byte, 32)); err != nil {
		t.Fatalf("take down set: %v", err)
	}
	assertPage("after takedown", owner.ID, 0, 30, 1, first.Set.ID)
	// A client that already holds the removed set's id keeps paging from it.
	assertPage("offset at a taken-down set", owner.ID, second.Set.ID, 30, 1, first.Set.ID)

	dispatchChatMethod(t, h, owner.ID, "stickers.deleteStickerSet", &tg.StickersDeleteStickerSetRequest{
		Stickerset: &tg.InputStickerSetID{ID: first.Set.ID, AccessHash: first.Set.AccessHash},
	})
	assertPage("after delete", owner.ID, 0, 30, 0)
}

func coveredStickerSet(t *testing.T, result tg.StickerSetCoveredClass) *tg.StickerSetCovered {
	t.Helper()
	covered, ok := result.(*tg.StickerSetCovered)
	if !ok {
		t.Fatalf("set = %T, want *tg.StickerSetCovered", result)
	}
	return covered
}

func getMyStickers(t *testing.T, h mtproto.Handler, userID, offsetID int64, limit int) *tg.MessagesMyStickers {
	t.Helper()
	body := dispatchChatMethod(t, h, userID, "messages.getMyStickers", &tg.MessagesGetMyStickersRequest{OffsetID: offsetID, Limit: limit})
	var result tg.MessagesMyStickers
	if err := result.Decode(&bin.Buffer{Buf: body}); err != nil {
		t.Fatalf("decode getMyStickers: %v", err)
	}
	return &result
}
