package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

func createStickerSetWithTestFingerprints(
	t *testing.T,
	ctx context.Context,
	s *store.Store,
	set store.UserStickerSet,
	items []store.UserStickerSetItem,
	files ...store.File,
) (store.UserStickerSet, error) {
	t.Helper()
	if len(items) != len(files) {
		t.Fatalf("sticker item count = %d, file count = %d", len(items), len(files))
	}
	fingerprints := make([]store.StickerFileFingerprint, 0, len(files))
	for _, file := range files {
		_, fingerprint, err := s.ReadStickerFileForSetWithFingerprint(ctx, file)
		if err != nil {
			t.Fatalf("read sticker file for set: %v", err)
		}
		fingerprints = append(fingerprints, fingerprint)
	}
	return s.CreateUserStickerSet(ctx, set, items, fingerprints)
}

func createPollCustomEmojiSet(
	t *testing.T,
	ctx context.Context,
	s *store.Store,
	owner store.User,
	title, shortName string,
	first, second store.File,
	additional ...store.File,
) store.UserStickerSet {
	t.Helper()
	files := append([]store.File{first, second}, additional...)
	emojis := []string{"⭐", "✨", "🌟"}
	items := make([]store.UserStickerSetItem, len(files))
	for i, file := range files {
		items[i] = store.UserStickerSetItem{
			FileID: file.ID, AccessHash: file.AccessHash, Size: file.Size,
			Emoji: emojis[i%len(emojis)], Format: "TGS", Width: 100, Height: 100,
		}
	}
	set, err := createStickerSetWithTestFingerprints(t, ctx, s, store.UserStickerSet{
		CreatorID: owner.ID, Title: title, ShortName: shortName, Kind: "emojis",
	}, items, files...)
	if err != nil {
		t.Fatalf("create poll custom emoji set: %v", err)
	}
	return set
}

func pollDraftWithCustomEmojiIDs(fileIDs ...int64) store.PollDraft {
	draft := ordinaryPollDraft()
	draft.DescriptionEntities = make([]store.PollDescriptionEntity, len(fileIDs))
	for i, fileID := range fileIDs {
		draft.DescriptionEntities[i] = store.PollDescriptionEntity{
			Type: store.PollDescriptionEntityCustomEmoji, Offset: i, Length: 1, Argument: fileID,
		}
	}
	return draft
}

func assertPollCustomEmojiReferences(t *testing.T, s *store.Store, ownerID int64, fileIDs []int64) {
	t.Helper()
	got, err := s.UserStickerSetMessageReferencedFileIDs(context.Background(), ownerID, fileIDs)
	if err != nil {
		t.Fatalf("resolve poll custom emoji references for %d: %v", ownerID, err)
	}
	if len(got) != len(fileIDs) {
		t.Errorf("poll custom emoji references for %d = %v, want %v", ownerID, got, fileIDs)
	}
	for _, fileID := range fileIDs {
		if _, ok := got[fileID]; !ok {
			t.Errorf("poll custom emoji document %d is not visible to %d", fileID, ownerID)
		}
	}
}

func assertPollCustomEmojiDownloads(t *testing.T, s *store.Store, ownerID int64, files []store.File, wantDownload bool) {
	t.Helper()
	for _, file := range files {
		_, err := s.FileForDownload(context.Background(), file.ID, file.AccessHash, ownerID)
		if wantDownload && err != nil {
			t.Errorf("download poll custom emoji %d as %d: %v", file.ID, ownerID, err)
		}
		if !wantDownload && !errors.Is(err, store.ErrFileNotFound) {
			t.Errorf("download poll custom emoji %d as %d = %v, want ErrFileNotFound", file.ID, ownerID, err)
		}
	}
}

func TestPollDescriptionCustomEmojiFollowsPrivateMessageVisibility(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING query StickerFilesForOwner")
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	owner := mustUser(t, s, "+15559202001")
	sender := mustUser(t, s, "+15559202002")
	recipient := mustUser(t, s, "+15559202003")
	stranger := mustUser(t, s, "+15559202008")

	removedItem := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	removedKeep := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	deletedItem := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	deletedKeep := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	createPollCustomEmojiSet(t, ctx, s, owner, "Removed", "poll_private_removed", removedItem, removedKeep)
	deletedSet := createPollCustomEmojiSet(t, ctx, s, owner, "Deleted", "poll_private_deleted", deletedItem, deletedKeep)

	fileIDs := []int64{removedItem.ID, deletedItem.ID}
	files := []store.File{removedItem, deletedItem}
	senderMessage, _, _, duplicate, err := s.SendUserPollMessage(
		ctx, sender.ID, recipient.ID, 92201, "poll", pollDraftWithCustomEmojiIDs(fileIDs...),
	)
	if err != nil || duplicate {
		t.Fatalf("send private poll: duplicate=%t err=%v", duplicate, err)
	}
	if _, err = s.RemoveUserStickerSetItem(ctx, owner.ID, removedItem.ID, removedItem.AccessHash); err != nil {
		t.Fatalf("remove poll emoji item: %v", err)
	}
	if err = s.DeleteUserStickerSet(ctx, owner.ID, deletedSet.ID); err != nil {
		t.Fatalf("delete poll emoji set: %v", err)
	}
	for _, viewerID := range []int64{sender.ID, recipient.ID} {
		assertPollCustomEmojiReferences(t, s, viewerID, fileIDs)
		assertPollCustomEmojiDownloads(t, s, viewerID, files, true)
	}
	assertNoPollCustomEmojiReferences(t, s, stranger.ID, fileIDs)
	assertPollCustomEmojiDownloads(t, s, stranger.ID, files, false)

	if _, err = s.DeleteMessages(ctx, sender.ID, []int64{senderMessage.LocalID}, true); err != nil {
		t.Fatalf("revoke private poll: %v", err)
	}
	for _, viewerID := range []int64{sender.ID, recipient.ID} {
		assertNoPollCustomEmojiReferences(t, s, viewerID, fileIDs)
		assertPollCustomEmojiDownloads(t, s, viewerID, files, false)
	}
}

func TestPollDescriptionCustomEmojiFollowsChannelVisibility(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING query StickerFilesForOwner")
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	owner := mustUser(t, s, "+15559202004")
	sender := mustUser(t, s, "+15559202005")
	member := mustUser(t, s, "+15559202006")
	outsider := mustUser(t, s, "+15559202007")

	removedItem := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	removedKeep := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	deletedItem := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	deletedKeep := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	createPollCustomEmojiSet(t, ctx, s, owner, "Removed", "poll_channel_removed", removedItem, removedKeep)
	deletedSet := createPollCustomEmojiSet(t, ctx, s, owner, "Deleted", "poll_channel_deleted", deletedItem, deletedKeep)

	fileIDs := []int64{removedItem.ID, deletedItem.ID}
	files := []store.File{removedItem, deletedItem}
	channel, _, err := store.SeedChannelWithMember(ctx, s, sender.ID, member.ID)
	if err != nil {
		t.Fatalf("seed poll channel: %v", err)
	}
	deleted := mustUser(t, s, "+15559202008")
	if _, err := s.AddChannelMembers(ctx, channel.ID, sender.ID, []int64{deleted.ID}); err != nil {
		t.Fatal(err)
	}
	post, _, _, duplicate, err := s.PostChannelPollAs(
		ctx, channel.ID, sender.ID, 92202, "poll", pollDraftWithCustomEmojiIDs(fileIDs...),
	)
	if err != nil || duplicate {
		t.Fatalf("post channel poll: duplicate=%t err=%v", duplicate, err)
	}
	if _, err = s.RemoveUserStickerSetItem(ctx, owner.ID, removedItem.ID, removedItem.AccessHash); err != nil {
		t.Fatalf("remove poll emoji item: %v", err)
	}
	if err = s.DeleteUserStickerSet(ctx, owner.ID, deletedSet.ID); err != nil {
		t.Fatalf("delete poll emoji set: %v", err)
	}
	for _, viewerID := range []int64{sender.ID, member.ID} {
		assertPollCustomEmojiReferences(t, s, viewerID, fileIDs)
		assertPollCustomEmojiDownloads(t, s, viewerID, files, true)
	}
	assertNoPollCustomEmojiReferences(t, s, outsider.ID, fileIDs)
	assertPollCustomEmojiDownloads(t, s, outsider.ID, files, false)

	assertPollCustomEmojiReferences(t, s, deleted.ID, fileIDs)
	tombstoneUser(t, s, deleted.ID)
	assertNoPollCustomEmojiReferences(t, s, deleted.ID, fileIDs)
	assertPollCustomEmojiDownloads(t, s, deleted.ID, files, false)

	left, err := s.LeaveChannel(ctx, channel.ID, member.ID)
	if err != nil || !left {
		t.Fatalf("member leave channel: left=%t err=%v", left, err)
	}
	assertNoPollCustomEmojiReferences(t, s, member.ID, fileIDs)
	assertPollCustomEmojiDownloads(t, s, member.ID, files, false)
	assertPollCustomEmojiReferences(t, s, sender.ID, fileIDs)
	assertPollCustomEmojiDownloads(t, s, sender.ID, files, true)

	if _, _, err = s.DeleteChannelMessages(ctx, channel.ID, sender.ID, []int64{post.LocalID}); err != nil {
		t.Fatalf("revoke channel poll: %v", err)
	}
	assertNoPollCustomEmojiReferences(t, s, sender.ID, fileIDs)
	assertPollCustomEmojiDownloads(t, s, sender.ID, files, false)
}

func TestChannelCustomEmojiReferencesRespectMemberHistoryFloor(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING query StickerFilesForOwner")
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	sender := mustUser(t, s, "+15559202009")
	member := mustUser(t, s, "+15559202010")
	beforeFloor := stickerSetFileWithBytes(t, s, sender, []byte("hello world"))
	atFloor := stickerSetFileWithBytes(t, s, sender, []byte("hello world"))
	afterFloor := stickerSetFileWithBytes(t, s, sender, []byte("hello world"))
	set := createPollCustomEmojiSet(t, ctx, s, sender, "History", "poll_channel_history_floor", beforeFloor, atFloor, afterFloor)

	channel, _, err := store.SeedChannelWithMember(ctx, s, sender.ID, member.ID)
	if err != nil {
		t.Fatalf("seed history-floor channel: %v", err)
	}
	secondChannel, _, err := store.SeedChannelWithMember(ctx, s, sender.ID, member.ID)
	if err != nil {
		t.Fatalf("seed second visible channel with an unraised history floor: %v", err)
	}
	secondChannelBeforeFloor := stickerSetFileWithBytes(t, s, sender, []byte("hello world"))
	secondChannelAfterFloor := stickerSetFileWithBytes(t, s, sender, []byte("hello world"))
	secondSet := createPollCustomEmojiSet(
		t, ctx, s, sender, "Second history", "poll_channel_history_floor_second",
		secondChannelBeforeFloor, secondChannelAfterFloor,
	)
	postWithEmoji := func(channelID, randomID int64, file store.File) store.ChannelMessage {
		t.Helper()
		entities := []store.PollDescriptionEntity{{
			Type: store.PollDescriptionEntityCustomEmoji, Offset: 0, Length: 1, Argument: file.ID,
		}}
		post, _, duplicate, postErr := s.PostChannelMessageAsWithEntities(
			ctx, channelID, sender.ID, "⭐", randomID, nil, 0, entities,
		)
		if postErr != nil || duplicate {
			t.Fatalf("post channel custom emoji %d: duplicate=%t err=%v", file.ID, duplicate, postErr)
		}
		return post
	}
	oldPost := postWithEmoji(channel.ID, 92206, beforeFloor)
	barrier := postWithEmoji(channel.ID, 92207, atFloor)
	newPost := postWithEmoji(channel.ID, 92208, afterFloor)
	if oldPost.LocalID >= barrier.LocalID || newPost.LocalID <= barrier.LocalID {
		t.Fatalf("post order = old %d, barrier %d, new %d; want old < barrier < new",
			oldPost.LocalID, barrier.LocalID, newPost.LocalID)
	}
	secondOldPost := postWithEmoji(secondChannel.ID, 92209, secondChannelBeforeFloor)
	secondBarrier, _, duplicate, err := s.PostChannelMessageAs(ctx, secondChannel.ID, sender.ID, "second history floor", 92210, nil, 0)
	if err != nil || duplicate {
		t.Fatalf("post second channel history-floor barrier: duplicate=%t err=%v", duplicate, err)
	}
	secondNewPost := postWithEmoji(secondChannel.ID, 92211, secondChannelAfterFloor)
	if secondOldPost.LocalID >= secondBarrier.LocalID || secondNewPost.LocalID <= secondBarrier.LocalID {
		t.Fatalf("second channel post order = old %d, barrier %d, new %d; want old < barrier < new",
			secondOldPost.LocalID, secondBarrier.LocalID, secondNewPost.LocalID)
	}
	if err = s.DeleteUserStickerSet(ctx, sender.ID, set.ID); err != nil {
		t.Fatalf("delete custom emoji set: %v", err)
	}
	if err = s.DeleteUserStickerSet(ctx, sender.ID, secondSet.ID); err != nil {
		t.Fatalf("delete second custom emoji set: %v", err)
	}

	if _, err = store.StorePool(s).Exec(ctx,
		`UPDATE channel_participants SET available_min_id=$1 WHERE channel_id=$2 AND user_id=$3`,
		barrier.LocalID, channel.ID, member.ID,
	); err != nil {
		t.Fatalf("raise member history floor: %v", err)
	}
	var secondChannelFloor int64
	if err = store.StorePool(s).QueryRow(ctx,
		`SELECT available_min_id FROM channel_participants WHERE channel_id=$1 AND user_id=$2`,
		secondChannel.ID, member.ID,
	).Scan(&secondChannelFloor); err != nil {
		t.Fatalf("read second channel history floor: %v", err)
	}
	if secondOldPost.LocalID <= secondChannelFloor {
		t.Fatalf("second channel old post %d is not above its unraised floor %d", secondOldPost.LocalID, secondChannelFloor)
	}
	fileIDs := []int64{beforeFloor.ID, atFloor.ID, afterFloor.ID, secondChannelBeforeFloor.ID, secondChannelAfterFloor.ID}
	got, err := s.UserStickerSetMessageReferencedFileIDs(ctx, member.ID, fileIDs)
	if err != nil {
		t.Fatalf("resolve custom emoji above member history floor: %v", err)
	}
	if _, found := got[beforeFloor.ID]; found {
		t.Errorf("custom emoji %d from channel post %d resolved below member floor %d",
			beforeFloor.ID, oldPost.LocalID, barrier.LocalID)
	}
	if _, found := got[atFloor.ID]; found {
		t.Errorf("custom emoji %d from barrier post %d resolved at member floor %d",
			atFloor.ID, barrier.LocalID, barrier.LocalID)
	}
	if _, found := got[afterFloor.ID]; !found {
		t.Errorf("custom emoji %d from channel post %d was not resolved above member floor %d",
			afterFloor.ID, newPost.LocalID, barrier.LocalID)
	}
	if _, found := got[secondChannelBeforeFloor.ID]; !found {
		t.Errorf("custom emoji %d from second channel post %d below its floor %d was not resolved",
			secondChannelBeforeFloor.ID, secondOldPost.LocalID, secondChannelFloor)
	}
	if _, found := got[secondChannelAfterFloor.ID]; !found {
		t.Errorf("custom emoji %d from second channel post %d above its floor was not resolved",
			secondChannelAfterFloor.ID, secondNewPost.LocalID)
	}
	if len(got) != 3 {
		t.Errorf("resolved custom emoji IDs = %v, want only the post-floor first-channel ID and both second-channel IDs", got)
	}
}

func TestHistoricalCustomEmojiChannelMessagesRespectHistoryFloor(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING query StickerFilesForOwner")
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	owner := mustUser(t, s, "+15559202009")
	sender := mustUser(t, s, "+15559202010")
	member := mustUser(t, s, "+15559202011")
	hiddenItem := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	visibleItem := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	set := createPollCustomEmojiSet(t, ctx, s, owner, "History", "emoji_history_floor", hiddenItem, visibleItem)

	channel, err := s.CreateChannel(ctx, sender.ID, "emoji history floor", "", true)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	post := func(randomID int64, text string, documentID int64) store.ChannelMessage {
		t.Helper()
		entities := []store.PollDescriptionEntity(nil)
		if documentID != 0 {
			entities = []store.PollDescriptionEntity{{
				Type: store.PollDescriptionEntityCustomEmoji, Offset: 0, Length: 1, Argument: documentID,
			}}
		}
		message, _, duplicate, err := s.PostChannelMessageAsWithEntities(
			ctx, channel.ID, sender.ID, text, randomID, nil, 0, entities,
		)
		if err != nil || duplicate {
			t.Fatalf("post channel message %d: duplicate=%t err=%v", randomID, duplicate, err)
		}
		return message
	}
	hiddenPost := post(92301, "⭐", hiddenItem.ID)
	post(92302, "history boundary", 0)
	if _, _, changed, err := s.SetChannelPreHistoryHidden(ctx, channel.ID, sender.ID, true); err != nil || !changed {
		t.Fatalf("hide pre-join channel history: changed=%t err=%v", changed, err)
	}
	invite, err := s.CreateChannelInvite(ctx, channel.ID, sender.ID)
	if err != nil {
		t.Fatalf("create channel invite: %v", err)
	}
	if _, _, err := s.JoinChannelByInvite(ctx, invite, member.ID); err != nil {
		t.Fatalf("join channel: %v", err)
	}
	membership, ok, err := s.ChannelMemberOf(ctx, channel.ID, member.ID)
	if err != nil || !ok || membership.AvailableMinID <= hiddenPost.LocalID {
		t.Fatalf("member history floor = %+v, ok=%t, err=%v; want above pre-floor post %d",
			membership, ok, err, hiddenPost.LocalID)
	}
	visiblePost := post(92303, "✨", visibleItem.ID)
	if visiblePost.LocalID <= membership.AvailableMinID {
		t.Fatalf("visible post local id = %d, want above member floor %d", visiblePost.LocalID, membership.AvailableMinID)
	}
	if err := s.DeleteUserStickerSet(ctx, owner.ID, set.ID); err != nil {
		t.Fatalf("delete emoji set: %v", err)
	}

	referenced, err := s.UserStickerSetMessageReferencedFileIDs(ctx, member.ID, []int64{hiddenItem.ID, visibleItem.ID})
	if err != nil {
		t.Fatalf("resolve historical custom emoji references: %v", err)
	}
	if _, found := referenced[hiddenItem.ID]; found {
		t.Errorf("pre-floor custom emoji %d resolved for member %d", hiddenItem.ID, member.ID)
	}
	if _, found := referenced[visibleItem.ID]; !found {
		t.Errorf("post-floor custom emoji %d did not resolve for member %d", visibleItem.ID, member.ID)
	}
}

func assertNoPollCustomEmojiReferences(t *testing.T, s *store.Store, ownerID int64, fileIDs []int64) {
	t.Helper()
	got, err := s.UserStickerSetMessageReferencedFileIDs(context.Background(), ownerID, fileIDs)
	if err != nil {
		t.Fatalf("resolve revoked poll custom emoji references for %d: %v", ownerID, err)
	}
	if len(got) != 0 {
		t.Errorf("revoked poll custom emoji references for %d = %v, want none", ownerID, got)
	}
}

func TestRemoveStickerSetThumbnailItemClearsReferenceAndChangesHash(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING query StickerFilesForOwner")
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	owner := mustUser(t, s, "+15559201001")
	thumbnailItem := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	remainingItem := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))

	items := []store.UserStickerSetItem{
		{FileID: thumbnailItem.ID, AccessHash: thumbnailItem.AccessHash, Size: thumbnailItem.Size, Emoji: "⭐", Format: "TGS", Width: 100, Height: 100},
		{FileID: remainingItem.ID, AccessHash: remainingItem.AccessHash, Size: remainingItem.Size, Emoji: "✨", Format: "TGS", Width: 100, Height: 100},
	}
	set, err := createStickerSetWithTestFingerprints(t, ctx, s, store.UserStickerSet{
		CreatorID: owner.ID, Title: "Emoji", ShortName: "emoji_thumb", Kind: "emojis",
	}, items, thumbnailItem, remainingItem)
	if err != nil {
		t.Fatalf("create emoji sticker set: %v", err)
	}
	set, err = s.SetUserStickerSetThumb(ctx, owner.ID, set.ID, nil, thumbnailItem.ID)
	if err != nil {
		t.Fatalf("set emoji thumbnail item: %v", err)
	}
	beforeHash := set.Hash
	beforeThumbVersion := set.ThumbVersion

	updated, err := s.RemoveUserStickerSetItem(ctx, owner.ID, thumbnailItem.ID, thumbnailItem.AccessHash)
	if err != nil {
		t.Fatalf("remove emoji thumbnail item: %v", err)
	}
	if updated.ThumbDocumentID != 0 {
		t.Fatalf("removed thumbnail document ID = %d, want 0", updated.ThumbDocumentID)
	}
	if updated.ThumbVersion != beforeThumbVersion+1 {
		t.Fatalf("thumbnail version = %d, want %d", updated.ThumbVersion, beforeThumbVersion+1)
	}
	if updated.Hash == beforeHash {
		t.Fatalf("sticker set hash stayed %d after removing its thumbnail item", beforeHash)
	}

	persisted, err := s.UserStickerSetByID(ctx, set.ID, set.AccessHash)
	if err != nil {
		t.Fatalf("reload emoji sticker set: %v", err)
	}
	if persisted.ThumbDocumentID != 0 || persisted.ThumbVersion != updated.ThumbVersion || persisted.Hash != updated.Hash {
		t.Fatalf("persisted thumbnail state = id %d, version %d, hash %d; want id 0, version %d, hash %d",
			persisted.ThumbDocumentID, persisted.ThumbVersion, persisted.Hash, updated.ThumbVersion, updated.Hash)
	}
}

func TestRemovedCustomEmojiCannotBeReferencedByMessagesOrChannelPosts(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING query StickerFilesForOwner")
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	owner := mustUser(t, s, "+15559201002")
	sender := mustUser(t, s, "+15559201003")
	recipient := mustUser(t, s, "+15559201004")
	removedItem := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	remainingItem := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	items := []store.UserStickerSetItem{
		{FileID: removedItem.ID, AccessHash: removedItem.AccessHash, Size: removedItem.Size, Emoji: "⭐", Format: "TGS", Width: 100, Height: 100},
		{FileID: remainingItem.ID, AccessHash: remainingItem.AccessHash, Size: remainingItem.Size, Emoji: "✨", Format: "TGS", Width: 100, Height: 100},
	}
	_, err := createStickerSetWithTestFingerprints(t, ctx, s, store.UserStickerSet{
		CreatorID: owner.ID, Title: "Emoji", ShortName: "emoji_removed_reference", Kind: "emojis",
	}, items, removedItem, remainingItem)
	if err != nil {
		t.Fatalf("create emoji sticker set: %v", err)
	}
	channel := mustChannel(t, s, sender.ID, "emoji reference")
	entities := []store.PollDescriptionEntity{{
		Type: store.PollDescriptionEntityCustomEmoji, Offset: 0, Length: 1, Argument: removedItem.ID,
	}}
	firstMessage, _, _, duplicate, err := s.SendMessageWithEntities(ctx, sender.ID, recipient.ID, "⭐", 92000, 0, 0, entities)
	if err != nil || duplicate {
		t.Fatalf("send custom emoji message: duplicate=%t err=%v", duplicate, err)
	}
	firstPost, _, duplicate, err := s.PostChannelMessageAsWithEntities(ctx, channel.ID, sender.ID, "⭐", 92001, nil, 0, entities)
	if err != nil || duplicate {
		t.Fatalf("post custom emoji channel message: duplicate=%t err=%v", duplicate, err)
	}
	if _, err = s.RemoveUserStickerSetItem(ctx, owner.ID, removedItem.ID, removedItem.AccessHash); err != nil {
		t.Fatalf("remove emoji item: %v", err)
	}
	retriedMessage, _, _, duplicate, err := s.SendMessageWithEntities(ctx, sender.ID, recipient.ID, "⭐", 92000, 0, 0, entities)
	if err != nil || !duplicate || retriedMessage.LocalID != firstMessage.LocalID {
		t.Fatalf("retry removed emoji message = id %d duplicate=%t err=%v, want original id %d", retriedMessage.LocalID, duplicate, err, firstMessage.LocalID)
	}
	retriedPost, _, duplicate, err := s.PostChannelMessageAsWithEntities(ctx, channel.ID, sender.ID, "⭐", 92001, nil, 0, entities)
	if err != nil || !duplicate || retriedPost.LocalID != firstPost.LocalID {
		t.Fatalf("retry removed emoji channel post = id %d duplicate=%t err=%v, want original id %d", retriedPost.LocalID, duplicate, err, firstPost.LocalID)
	}
	if _, _, _, _, err = s.SendMessageWithEntities(ctx, sender.ID, recipient.ID, "⭐", 92002, 0, 0, entities); !errors.Is(err, store.ErrMediaInvalid) {
		t.Fatalf("send message referencing removed emoji = %v, want ErrMediaInvalid", err)
	}
	if _, _, _, err = s.PostChannelMessageAsWithEntities(ctx, channel.ID, sender.ID, "⭐", 92003, nil, 0, entities); !errors.Is(err, store.ErrMediaInvalid) {
		t.Fatalf("post channel message referencing removed emoji = %v, want ErrMediaInvalid", err)
	}
}

// A stored custom emoji entity keeps its document downloadable for the caller
// who can see the message, after the item is removed or its set is deleted.
// The sticker_document_id and file_id download branches never see these
// references, so FileForDownload must find them in the entities themselves.
func TestCustomEmojiEntityKeepsRemovedDocumentDownloadable(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING query StickerFilesForOwner")
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	owner := mustUser(t, s, "+15559201011")
	sender := mustUser(t, s, "+15559201012")
	recipient := mustUser(t, s, "+15559201013")
	stranger := mustUser(t, s, "+15559201014")
	removedItem := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	removedKept := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	deletedItem := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	deletedKept := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	emojiItem := func(f store.File) store.UserStickerSetItem {
		return store.UserStickerSetItem{FileID: f.ID, AccessHash: f.AccessHash, Size: f.Size, Emoji: "⭐", Format: "TGS", Width: 100, Height: 100}
	}
	removedItems := []store.UserStickerSetItem{emojiItem(removedItem), emojiItem(removedKept)}
	_, err := createStickerSetWithTestFingerprints(t, ctx, s, store.UserStickerSet{
		CreatorID: owner.ID, Title: "Removed", ShortName: "emoji_entity_removed", Kind: "emojis",
	}, removedItems, removedItem, removedKept)
	if err != nil {
		t.Fatalf("create removed emoji set: %v", err)
	}
	deletedItems := []store.UserStickerSetItem{emojiItem(deletedItem), emojiItem(deletedKept)}
	deletedSet, err := createStickerSetWithTestFingerprints(t, ctx, s, store.UserStickerSet{
		CreatorID: owner.ID, Title: "Deleted", ShortName: "emoji_entity_deleted", Kind: "emojis",
	}, deletedItems, deletedItem, deletedKept)
	if err != nil {
		t.Fatalf("create deleted emoji set: %v", err)
	}
	channel := mustChannel(t, s, sender.ID, "emoji entity download")
	removedEntities := []store.PollDescriptionEntity{{
		Type: store.PollDescriptionEntityCustomEmoji, Offset: 0, Length: 1, Argument: removedItem.ID,
	}}
	deletedEntities := []store.PollDescriptionEntity{{
		Type: store.PollDescriptionEntityCustomEmoji, Offset: 0, Length: 1, Argument: deletedItem.ID,
	}}
	sentRemoved, _, _, duplicate, err := s.SendMessageWithEntities(ctx, sender.ID, recipient.ID, "⭐", 92100, 0, 0, removedEntities)
	if err != nil || duplicate {
		t.Fatalf("send removed emoji message: duplicate=%t err=%v", duplicate, err)
	}
	if _, _, _, duplicate, err = s.SendMessageWithEntities(ctx, sender.ID, recipient.ID, "⭐", 92101, 0, 0, deletedEntities); err != nil || duplicate {
		t.Fatalf("send deleted emoji message: duplicate=%t err=%v", duplicate, err)
	}
	if _, _, duplicate, err = s.PostChannelMessageAsWithEntities(ctx, channel.ID, sender.ID, "⭐", 92102, nil, 0, removedEntities); err != nil || duplicate {
		t.Fatalf("post removed emoji channel message: duplicate=%t err=%v", duplicate, err)
	}
	if _, err = s.RemoveUserStickerSetItem(ctx, owner.ID, removedItem.ID, removedItem.AccessHash); err != nil {
		t.Fatalf("remove emoji item: %v", err)
	}
	if err = s.DeleteUserStickerSet(ctx, owner.ID, deletedSet.ID); err != nil {
		t.Fatalf("delete emoji set: %v", err)
	}

	for _, f := range []store.File{removedItem, deletedItem} {
		if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, recipient.ID); err != nil {
			t.Fatalf("recipient download of file %d: %v", f.ID, err)
		}
		if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, sender.ID); err != nil {
			t.Fatalf("sender download of file %d: %v", f.ID, err)
		}
		if _, err := s.FileForDownload(ctx, f.ID, f.AccessHash, stranger.ID); !errors.Is(err, store.ErrFileNotFound) {
			t.Fatalf("stranger download of file %d: want ErrFileNotFound, got %v", f.ID, err)
		}
	}

	// Revoking the private message leaves the channel post as the only route,
	// so the sender keeps the document through channel visibility alone.
	if _, err = s.DeleteMessages(ctx, sender.ID, []int64{sentRemoved.LocalID}, true); err != nil {
		t.Fatalf("delete private emoji message: %v", err)
	}
	if _, err := s.FileForDownload(ctx, removedItem.ID, removedItem.AccessHash, recipient.ID); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("recipient after revoke: want ErrFileNotFound, got %v", err)
	}
	if _, err := s.FileForDownload(ctx, removedItem.ID, removedItem.AccessHash, sender.ID); err != nil {
		t.Fatalf("sender download through channel post: %v", err)
	}
}

func TestMessageEditsRejectOnlyNewRemovedCustomEmojiReferences(t *testing.T) {
	pgtest.SkipSQLite(t, "calls SQLite PENDING query StickerFilesForOwner")
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	owner := mustUser(t, s, "+15559201005")
	sender := mustUser(t, s, "+15559201006")
	recipient := mustUser(t, s, "+15559201007")
	priorItem := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	removedItem := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	remainingItem := stickerSetFileWithBytes(t, s, owner, []byte("hello world"))
	items := []store.UserStickerSetItem{
		{FileID: priorItem.ID, AccessHash: priorItem.AccessHash, Size: priorItem.Size, Emoji: "⭐", Format: "TGS", Width: 100, Height: 100},
		{FileID: removedItem.ID, AccessHash: removedItem.AccessHash, Size: removedItem.Size, Emoji: "✨", Format: "TGS", Width: 100, Height: 100},
		{FileID: remainingItem.ID, AccessHash: remainingItem.AccessHash, Size: remainingItem.Size, Emoji: "🌙", Format: "TGS", Width: 100, Height: 100},
	}
	_, err := createStickerSetWithTestFingerprints(t, ctx, s, store.UserStickerSet{
		CreatorID: owner.ID, Title: "Emoji", ShortName: "emoji_edit_removed_reference", Kind: "emojis",
	}, items, priorItem, removedItem, remainingItem)
	if err != nil {
		t.Fatalf("create emoji sticker set: %v", err)
	}
	priorEntities := []store.PollDescriptionEntity{{
		Type: store.PollDescriptionEntityCustomEmoji, Offset: 0, Length: 1, Argument: priorItem.ID,
	}}
	directMessage, _, _, duplicate, err := s.SendMessageWithEntities(ctx, sender.ID, recipient.ID, "⭐", 92004, 0, 0, priorEntities)
	if err != nil || duplicate {
		t.Fatalf("send direct message with live emoji: duplicate=%t err=%v", duplicate, err)
	}
	chat, err := s.CreateChat(ctx, sender.ID, "emoji edit", []int64{recipient.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	chatMessage, _, _, err := s.SendChatMessage(ctx, store.FanOut{
		ChatID: chat.ID, FromID: sender.ID, Text: "⭐", RandomID: 92005, Entities: priorEntities,
	})
	if err != nil {
		t.Fatalf("send chat message with live emoji: %v", err)
	}
	if _, err = s.RemoveUserStickerSetItem(ctx, owner.ID, priorItem.ID, priorItem.AccessHash); err != nil {
		t.Fatalf("remove prior emoji item: %v", err)
	}
	if _, err = s.RemoveUserStickerSetItem(ctx, owner.ID, removedItem.ID, removedItem.AccessHash); err != nil {
		t.Fatalf("remove newly referenced emoji item: %v", err)
	}
	if _, _, err = s.EditMessageWithEntities(ctx, sender.ID, directMessage.LocalID, "⭐", priorEntities); err != nil {
		t.Errorf("retain an existing removed-set emoji in a direct message edit: %v", err)
	}
	if _, _, err = s.EditMessageWithEntities(ctx, sender.ID, chatMessage.LocalID, "⭐", priorEntities); err != nil {
		t.Errorf("retain an existing removed-set emoji in a chat message edit: %v", err)
	}
	newEntities := []store.PollDescriptionEntity{{
		Type: store.PollDescriptionEntityCustomEmoji, Offset: 0, Length: 1, Argument: removedItem.ID,
	}}
	if _, _, err = s.EditMessageWithEntities(ctx, sender.ID, directMessage.LocalID, "✨", newEntities); !errors.Is(err, store.ErrMediaInvalid) {
		t.Errorf("add removed emoji to direct message edit = %v, want ErrMediaInvalid", err)
	}
	if _, _, err = s.EditMessageWithEntities(ctx, sender.ID, chatMessage.LocalID, "✨", newEntities); !errors.Is(err, store.ErrMediaInvalid) {
		t.Errorf("add removed emoji to chat message edit = %v, want ErrMediaInvalid", err)
	}
	addedOccurrenceEntities := []store.PollDescriptionEntity{
		{Type: store.PollDescriptionEntityCustomEmoji, Offset: 0, Length: 1, Argument: priorItem.ID},
		{Type: store.PollDescriptionEntityCustomEmoji, Offset: 1, Length: 1, Argument: priorItem.ID},
	}
	if _, _, err = s.EditMessageWithEntities(ctx, sender.ID, directMessage.LocalID, "⭐⭐", addedOccurrenceEntities); !errors.Is(err, store.ErrMediaInvalid) {
		t.Errorf("add a second occurrence of removed emoji to direct edit = %v, want ErrMediaInvalid", err)
	}
	if _, _, err = s.EditMessageWithEntities(ctx, sender.ID, chatMessage.LocalID, "⭐⭐", addedOccurrenceEntities); !errors.Is(err, store.ErrMediaInvalid) {
		t.Errorf("add a second occurrence of removed emoji to chat edit = %v, want ErrMediaInvalid", err)
	}
}

func TestUserStickerSetMessageReferencedFileIDsUsesVisibleMessageEntities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	owner := mustUser(t, s, "+15559202021")
	stranger := mustUser(t, s, "+15559202022")
	const visibleID int64 = 990021
	const deletedID int64 = 990022
	const strangerID int64 = 990023
	const privatePollID int64 = 990024
	const channelMessageID int64 = 990025
	const channelPollID int64 = 990026

	insertMessage := func(userID, localID, documentID int64, deleted bool) {
		t.Helper()
		entities, err := store.EncodeMessageEntities([]store.PollDescriptionEntity{{
			Type: store.PollDescriptionEntityCustomEmoji, Offset: 0, Length: 1, Argument: documentID,
		}})
		if err != nil {
			t.Fatalf("encode message entities: %v", err)
		}
		if err := store.ExecStoreSQLForTest(ctx, s, `
			INSERT INTO messages (owner_id, local_id, peer_id, from_id, message, "out", deleted, peer_type, entities)
			VALUES ($1, $2, $1, $1, '⭐', true, $3, 1, $4)
		`, userID, localID, deleted, entities); err != nil {
			t.Fatalf("insert message entity for %d: %v", documentID, err)
		}
	}
	insertMessage(owner.ID, 1, visibleID, false)
	insertMessage(owner.ID, 2, deletedID, true)
	insertMessage(stranger.ID, 1, strangerID, false)
	if err := store.ExecStoreSQLForTest(ctx, s, `
		INSERT INTO messages (owner_id, local_id, peer_id, from_id, message, "out", peer_type)
		VALUES ($1, 3, $1, $1, 'poll copy', true, 1)
	`, owner.ID); err != nil {
		t.Fatalf("insert poll-copy message: %v", err)
	}
	insertPoll := func(pollID, localID, documentID int64) {
		t.Helper()
		descriptionEntities, err := store.EncodeMessageEntities([]store.PollDescriptionEntity{{
			Type: store.PollDescriptionEntityCustomEmoji, Offset: 0, Length: 1, Argument: documentID,
		}})
		if err != nil {
			t.Fatalf("encode poll description entities: %v", err)
		}
		if err := store.ExecStoreSQLForTest(ctx, s,
			`INSERT INTO polls (id, creator_id, source_local_id, question, description_entities) VALUES ($1, $2, $3, $4, $5)`,
			pollID, owner.ID, localID, []byte("q"), descriptionEntities); err != nil {
			t.Fatalf("insert poll %d: %v", pollID, err)
		}
	}
	insertPoll(990027, 3, privatePollID)
	if err := store.ExecStoreSQLForTest(ctx, s, `
		INSERT INTO poll_message_copies (owner_id, local_id, poll_id)
		VALUES ($1, 3, $2)
	`, owner.ID, int64(990027)); err != nil {
		t.Fatalf("insert private poll copy: %v", err)
	}

	const channelID int64 = 990030
	const channelLocalID int64 = 1
	channelEntities, err := store.EncodeMessageEntities([]store.PollDescriptionEntity{{
		Type: store.PollDescriptionEntityCustomEmoji, Offset: 0, Length: 1, Argument: channelMessageID,
	}})
	if err != nil {
		t.Fatalf("encode channel message entities: %v", err)
	}
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{query: `INSERT INTO channels (id, title, creator_id) VALUES ($1, 'emoji references', $2)`, args: []any{channelID, owner.ID}},
		{query: `INSERT INTO channel_state (channel_id) VALUES ($1)`, args: []any{channelID}},
		{query: `INSERT INTO channel_participants (channel_id, user_id) VALUES ($1, $2), ($1, $3)`, args: []any{channelID, owner.ID, stranger.ID}},
		{query: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, entities) VALUES ($1, $2, $3, '⭐', $4)`, args: []any{channelID, channelLocalID, owner.ID, channelEntities}},
	} {
		if err := store.ExecStoreSQLForTest(ctx, s, statement.query, statement.args...); err != nil {
			t.Fatalf("seed channel emoji reference: %v", err)
		}
	}
	insertPoll(990029, channelLocalID, channelPollID)
	if err := store.ExecStoreSQLForTest(ctx, s, `
		INSERT INTO channel_poll_messages (channel_id, local_id, poll_id)
		VALUES ($1, $2, $3)
	`, channelID, channelLocalID, int64(990029)); err != nil {
		t.Fatalf("insert channel poll copy: %v", err)
	}

	got, err := s.UserStickerSetMessageReferencedFileIDs(ctx, owner.ID, []int64{
		visibleID, deletedID, strangerID, privatePollID, channelMessageID, channelPollID,
	})
	if err != nil {
		t.Fatalf("find visible message entities: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("referenced document IDs = %v, want the two message entities and two poll copies", got)
	}
	for _, fileID := range []int64{visibleID, privatePollID, channelMessageID, channelPollID} {
		if _, ok := got[fileID]; !ok {
			t.Errorf("visible document %d was not retained", fileID)
		}
	}
	channelRefs, err := s.UserStickerSetMessageReferencedFileIDs(ctx, stranger.ID, []int64{channelMessageID, channelPollID})
	if err != nil || len(channelRefs) != 2 {
		t.Fatalf("member channel references = %v, err %v; want both visible IDs", channelRefs, err)
	}
	if err := store.ExecStoreSQLForTest(ctx, s,
		`UPDATE channel_participants SET available_min_id = $1 WHERE channel_id = $2 AND user_id = $3`,
		channelLocalID, channelID, stranger.ID); err != nil {
		t.Fatalf("raise member history floor: %v", err)
	}
	channelRefs, err = s.UserStickerSetMessageReferencedFileIDs(ctx, stranger.ID, []int64{channelMessageID, channelPollID})
	if err != nil || len(channelRefs) != 0 {
		t.Fatalf("member references at history floor = %v, err %v; want none", channelRefs, err)
	}
}
