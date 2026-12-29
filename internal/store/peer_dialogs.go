package store

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// PeerDialogKey identifies one peer in the namespace accepted by
// messages.getPeerDialogs. PeerType is part of the key because user, chat, and
// channel ids are independent namespaces.
type PeerDialogKey struct {
	PeerType PeerType
	PeerID   int64
}

// PeerDialog is one selected dialog and the top row that belongs to it. A
// channel has a channel message instead of an owner-scoped Message and carries
// its channel pts separately.
type PeerDialog struct {
	Dialog         Dialog
	Pts            int
	Message        *Message
	ChannelMessage *ChannelMessage
	// ChannelReactions are ChannelMessage's reactions as the owner sees them.
	ChannelReactions []ChannelReactionCount
}

// PeerDialogsSnapshot is the complete read set needed to render one
// messages.peerDialogs response. It is assembled in one repeatable-read,
// read-only transaction so selection, entitlement, hydration, and state all
// describe the same database snapshot.
type PeerDialogsSnapshot struct {
	Dialogs            []PeerDialog
	CloudDrafts        map[PeerDialogKey]CloudDraft
	State              State
	Users              map[int64]User
	EntitledUsers      map[int64]bool
	ExplicitUserPeers  map[int64]bool
	Chats              map[int64]Chat
	ChatMembers        map[int64][]Participant
	ChatMembership     map[int64]bool
	Channels           map[int64]Channel
	ChannelMembers     map[int64]ChannelMember
	Files              map[int64]File
	ReactionsByLocalID map[int64][]Reaction
}

// SetPeerDialogsSnapshotHook installs the test-only synchronization seam used
// by API concurrency tests. Production callers leave it nil, so it has no
// effect on the read path outside tests.
func SetPeerDialogsSnapshotHook(s *Store, fn func()) { s.peerDialogsSnapshotHook = fn }

// PeerDialogsSnapshot selects and hydrates the requested peers for ownerID.
// The caller has already validated the input constructors and access hashes.
// User peers from that set may receive a public profile by the validated hash;
// user ids derived from selected dialog rows remain subject to live entitlement.
func (s *Store) PeerDialogsSnapshot(ctx context.Context, ownerID int64, peers []PeerDialogKey) (PeerDialogsSnapshot, error) {
	var activeTx Tx
	defer func() {
		if activeTx != nil {
			_ = activeTx.Rollback(ctx) //nolint:errcheck // best-effort cleanup while returning the original error
		}
	}()
	restarts := 0
	for {
		generation := s.userStatusGeneration()
		tx, err := s.beginTx(ctx, pgx.TxOptions{
			IsoLevel:   pgx.RepeatableRead,
			AccessMode: pgx.ReadOnly,
		})
		if err != nil {
			return PeerDialogsSnapshot{}, fmt.Errorf("begin peer dialogs snapshot: %w", err)
		}
		activeTx = tx
		retry := false
		snapshot, err := s.peerDialogsSnapshotInTx(ctx, tx, ownerID, peers, false, generation, &retry)
		if err != nil {
			return PeerDialogsSnapshot{}, err
		}
		if retry {
			if err := tx.Rollback(ctx); err != nil {
				activeTx = nil
				return PeerDialogsSnapshot{}, fmt.Errorf("rollback stale peer dialogs snapshot: %w", err)
			}
			activeTx = nil
			if err := restartUserStatusSnapshot(&restarts); err != nil {
				return PeerDialogsSnapshot{}, err
			}
			continue
		}
		if err := tx.Commit(ctx); err != nil {
			return PeerDialogsSnapshot{}, fmt.Errorf("commit peer dialogs snapshot: %w", err)
		}
		activeTx = nil
		return snapshot, nil
	}
}

func (s *Store) peerDialogsSnapshotInTx(ctx context.Context, tx Tx, ownerID int64, peers []PeerDialogKey, includeMembershipOnlyChats bool, generation uint64, retry *bool) (PeerDialogsSnapshot, error) {
	snapshot := PeerDialogsSnapshot{
		CloudDrafts:       map[PeerDialogKey]CloudDraft{},
		Users:             map[int64]User{},
		EntitledUsers:     map[int64]bool{},
		ExplicitUserPeers: map[int64]bool{},
		Chats:             map[int64]Chat{},
		ChatMembers:       map[int64][]Participant{},
		ChatMembership:    map[int64]bool{},
		Channels:          map[int64]Channel{},
		ChannelMembers:    map[int64]ChannelMember{},
		Files:             map[int64]File{},
	}

	if s.peerDialogsSnapshotHook != nil {
		s.peerDialogsSnapshotHook()
	}
	qtx := s.queriesForTx(tx)

	userIDs, chatIDs, channelIDs := peerIDLists(peers)
	dialogRows, err := qtx.PeerDialogsForOwner(ctx, db.PeerDialogsForOwnerParams{
		OwnerID: ownerID,
		UserIds: userIDs,
		ChatIds: chatIDs,
	})
	if err != nil {
		return PeerDialogsSnapshot{}, fmt.Errorf("peer dialogs: %w", err)
	}

	selected := make(map[PeerDialogKey]PeerDialog, len(dialogRows)+len(channelIDs))
	localIDs := make([]int64, 0, len(dialogRows))
	for _, row := range dialogRows {
		d := Dialog{
			OwnerID:         row.OwnerID,
			PeerType:        PeerType(row.PeerType),
			PeerID:          row.PeerID,
			TopMessage:      row.TopMessage,
			UnreadCount:     int(row.UnreadCount),
			ReadInboxMaxID:  row.ReadInboxMaxID,
			ReadOutboxMaxID: row.ReadOutboxMaxID,
		}
		selected[PeerDialogKey{PeerType: d.PeerType, PeerID: d.PeerID}] = PeerDialog{Dialog: d}
		localIDs = append(localIDs, d.TopMessage)
	}
	if includeMembershipOnlyChats && len(chatIDs) > 0 {
		// Pin visibility follows live membership, so a current member may have no
		// dialogs row yet. Synthesize that dialog only in the pin response snapshot.
		memberChatIDs, err := qtx.DialogFilterChatMemberships(ctx, db.DialogFilterChatMembershipsParams{
			UserID: ownerID, ChatIds: uniqueInt64s(chatIDs),
		})
		if err != nil {
			return PeerDialogsSnapshot{}, fmt.Errorf("membership-only peer dialog chats: %w", err)
		}
		for _, chatID := range memberChatIDs {
			key := PeerDialogKey{PeerType: PeerTypeChat, PeerID: chatID}
			if _, ok := selected[key]; ok {
				continue
			}
			selected[key] = PeerDialog{Dialog: Dialog{
				OwnerID: ownerID, PeerType: PeerTypeChat, PeerID: chatID,
			}}
		}
	}

	messageRows, err := qtx.MessagesByOwnerLocals(ctx, db.MessagesByOwnerLocalsParams{
		OwnerID:  ownerID,
		LocalIds: localIDs,
	})
	if err != nil {
		return PeerDialogsSnapshot{}, fmt.Errorf("peer dialog messages: %w", err)
	}
	messages := make(map[int64]Message, len(messageRows))
	reactionIDs := make([]int64, 0, len(messageRows))
	for _, row := range messageRows {
		messages[row.LocalID] = messageFromRow(row)
		reactionIDs = append(reactionIDs, row.LocalID)
	}
	snapshot.ReactionsByLocalID, err = reactionsByOwnerLocalIDs(ctx, qtx, ownerID, reactionIDs)
	if err != nil {
		return PeerDialogsSnapshot{}, fmt.Errorf("peer dialog reactions: %w", err)
	}
	for key, d := range selected {
		if m, ok := messages[d.Dialog.TopMessage]; ok {
			mCopy := m
			d.Message = &mCopy
		} else {
			// Do not return a deleted row's id as a dialog top message.
			d.Dialog.TopMessage = 0
		}
		selected[key] = d
	}

	channelRows, err := qtx.PeerChannelDialogsForOwner(ctx, db.PeerChannelDialogsForOwnerParams{
		OwnerID:    ownerID,
		ChannelIds: channelIDs,
	})
	if err != nil {
		return PeerDialogsSnapshot{}, fmt.Errorf("peer channel dialogs: %w", err)
	}
	for _, row := range channelRows {
		exactUnread, err := channelPostUnreadSummaryCount(
			row.SummaryEntitled,
			row.SummaryStatusExists,
			row.SummaryVersion,
			row.SummaryReady,
			row.SummaryTotalLive,
			row.SummaryAuthorLive,
		)
		if err != nil {
			return PeerDialogsSnapshot{}, fmt.Errorf("peer channel %d unread summary: %w", row.ChannelID, err)
		}
		if int64(row.UnreadCount) != int64(saturatedChannelPostUnreadCount(exactUnread)) {
			return PeerDialogsSnapshot{}, fmt.Errorf("%w: peer channel %d unread count disagrees with summary", ErrChannelPostSummaryCorrupt, row.ChannelID)
		}
		channel := channelFromPeerDialogRow(row)
		member := channelMemberFromPeerDialogRow(row, ownerID)
		var post *ChannelMessage
		if row.TopLocalID != 0 {
			message := channelMessageFromPeerDialogRow(row)
			post = &message
		}
		d := Dialog{
			OwnerID:        ownerID,
			PeerType:       PeerTypeChannel,
			PeerID:         channel.ID,
			TopMessage:     row.TopLocalID,
			ReadInboxMaxID: row.ReadInboxMaxID,
			UnreadCount:    int(row.UnreadCount),
		}
		selected[PeerDialogKey{PeerType: PeerTypeChannel, PeerID: channel.ID}] = PeerDialog{
			Dialog:         d,
			Pts:            int(row.ChannelPts),
			ChannelMessage: post,
		}
		snapshot.Channels[channel.ID] = channel
		snapshot.ChannelMembers[channel.ID] = member
	}
	topPosts := make([]ChannelPostRef, 0, len(channelRows))
	for _, row := range channelRows {
		if row.TopLocalID != 0 {
			topPosts = append(topPosts, ChannelPostRef{row.ChannelID, row.TopLocalID})
		}
	}
	topReactions, err := channelReactionsForPosts(ctx, qtx, ownerID, topPosts)
	if err != nil {
		return PeerDialogsSnapshot{}, err
	}
	for _, post := range topPosts {
		key := PeerDialogKey{PeerType: PeerTypeChannel, PeerID: post.ChannelID}
		d := selected[key]
		d.ChannelReactions = topReactions[post]
		selected[key] = d
	}
	channelPhotoIDs := make([]int64, 0, len(channelRows))
	for _, row := range channelRows {
		if row.ChannelCurrentPhotoFileID != nil {
			channelPhotoIDs = append(channelPhotoIDs, *row.ChannelCurrentPhotoFileID)
		}
	}
	channelPhotos, err := filesByIDs(ctx, qtx, channelPhotoIDs)
	if err != nil {
		return PeerDialogsSnapshot{}, fmt.Errorf("peer channel photos: %w", err)
	}
	for _, row := range channelRows {
		if row.ChannelCurrentPhotoFileID == nil {
			continue
		}
		channel := snapshot.Channels[row.ChannelID]
		photo, ok := channelPhotos[*row.ChannelCurrentPhotoFileID]
		if !ok || photo.Kind != FileKindPhoto || row.ChannelCurrentPhotoUploaderID == nil || photo.UploaderID != *row.ChannelCurrentPhotoUploaderID {
			return PeerDialogsSnapshot{}, fmt.Errorf("peer channel %d current photo %d is unavailable", row.ChannelID, *row.ChannelCurrentPhotoFileID)
		}
		channel.CurrentPhoto = &photo
		snapshot.Channels[row.ChannelID] = channel
	}

	snapshot.Dialogs = make([]PeerDialog, 0, len(peers))
	for _, peer := range peers {
		if d, ok := selected[peer]; ok {
			snapshot.Dialogs = append(snapshot.Dialogs, d)
		}
	}
	draftPeers := make([]PeerDialogKey, 0, len(snapshot.Dialogs))
	for _, dialog := range snapshot.Dialogs {
		draftPeers = append(draftPeers, PeerDialogKey{PeerType: dialog.Dialog.PeerType, PeerID: dialog.Dialog.PeerID})
	}
	snapshot.CloudDrafts, err = cloudDraftsForPeers(ctx, qtx, ownerID, draftPeers)
	if err != nil {
		return PeerDialogsSnapshot{}, fmt.Errorf("peer dialog drafts: %w", err)
	}

	chatIDs = selectedChatIDs(snapshot.Dialogs)
	chatRows, err := qtx.ChatsByIDs(ctx, chatIDs)
	if err != nil {
		return PeerDialogsSnapshot{}, fmt.Errorf("peer dialog chats: %w", err)
	}
	for _, row := range chatRows {
		snapshot.Chats[row.ID] = chatFromRow(row)
	}
	participantRows, err := qtx.ChatParticipantsByChatIDs(ctx, chatIDs)
	if err != nil {
		return PeerDialogsSnapshot{}, fmt.Errorf("peer dialog chat members: %w", err)
	}
	for _, row := range participantRows {
		snapshot.ChatMembers[row.ChatID] = append(snapshot.ChatMembers[row.ChatID], Participant{
			UserID:    row.UserID,
			InviterID: row.InviterID,
			Date:      row.Date.Time,
			Admin:     row.IsAdmin,
		})
	}
	for chatID := range snapshot.Chats {
		for _, member := range snapshot.ChatMembers[chatID] {
			if member.UserID == ownerID {
				snapshot.ChatMembership[chatID] = true
				break
			}
		}
	}

	for _, peer := range peers {
		if peer.PeerType == PeerTypeUser {
			snapshot.ExplicitUserPeers[peer.PeerID] = true
		}
	}
	userIDs = peerDialogUserIDs(ownerID, snapshot.Dialogs, snapshot.ChatMembers, snapshot.ChatMembership, snapshot.Channels, peers)
	userRows, err := qtx.UsersByID(ctx, userIDs)
	if err != nil {
		return PeerDialogsSnapshot{}, fmt.Errorf("peer dialog users: %w", err)
	}
	returnedUserIDs := make([]int64, len(userRows))
	for i, row := range userRows {
		returnedUserIDs[i] = row.ID
	}
	statusSnapshot, current := s.userStatusSnapshotForGenerationIfCurrent(returnedUserIDs, generation)
	if !current {
		*retry = true
		return PeerDialogsSnapshot{}, nil
	}
	for _, row := range userRows {
		snapshot.Users[row.ID] = s.userFromDB(db.UserByIDRow(row), statusSnapshot)
	}
	entitledRows, err := qtx.EntitledUserIDs(ctx, db.EntitledUserIDsParams{ViewerID: ownerID, Ids: userIDs})
	if err != nil {
		return PeerDialogsSnapshot{}, fmt.Errorf("peer dialog user entitlement: %w", err)
	}
	for i, row := range entitledRows {
		id, ok := row.(int64)
		if !ok {
			return PeerDialogsSnapshot{}, fmt.Errorf("peer dialog user entitlement: unexpected type %T at row %d", row, i)
		}
		snapshot.EntitledUsers[id] = true
	}

	fileIDs := peerDialogFileIDs(snapshot.Dialogs)
	files, err := filesByIDs(ctx, qtx, fileIDs)
	if err != nil {
		return PeerDialogsSnapshot{}, fmt.Errorf("peer dialog files: %w", err)
	}
	maps.Copy(snapshot.Files, files)

	stateRow, err := qtx.GetState(ctx, ownerID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// Fresh accounts have the zero state until their first update row.
	case err != nil:
		return PeerDialogsSnapshot{}, fmt.Errorf("peer dialog state: %w", err)
	default:
		snapshot.State.Pts = int(stateRow.Pts)
		snapshot.State.Qts = int(stateRow.Qts)
		snapshot.State.Seq = int(stateRow.Seq)
		snapshot.State.Date = int(stateRow.Date.Time.Unix())
	}
	unread, err := qtx.UnreadCountForOwner(ctx, ownerID)
	if err != nil {
		return PeerDialogsSnapshot{}, fmt.Errorf("peer dialog unread count: %w", err)
	}
	snapshot.State.UnreadCount, err = channelOwnerUnreadCount(unread)
	if err != nil {
		return PeerDialogsSnapshot{}, fmt.Errorf("peer dialog unread count: %w", err)
	}

	return snapshot, nil
}

func peerIDLists(peers []PeerDialogKey) (users, chats, channels []int64) {
	for _, peer := range peers {
		switch peer.PeerType {
		case PeerTypeUser:
			users = append(users, peer.PeerID)
		case PeerTypeChat:
			chats = append(chats, peer.PeerID)
		case PeerTypeChannel:
			channels = append(channels, peer.PeerID)
		}
	}
	return users, chats, channels
}

func selectedChatIDs(dialogs []PeerDialog) []int64 {
	seen := make(map[int64]bool)
	ids := make([]int64, 0, len(dialogs))
	for _, d := range dialogs {
		if d.Dialog.PeerType != PeerTypeChat || seen[d.Dialog.PeerID] {
			continue
		}
		seen[d.Dialog.PeerID] = true
		ids = append(ids, d.Dialog.PeerID)
	}
	return ids
}

func peerDialogUserIDs(ownerID int64, dialogs []PeerDialog, chatMembers map[int64][]Participant, chatMembership map[int64]bool, channels map[int64]Channel, requestedPeers []PeerDialogKey) []int64 {
	seen := map[int64]bool{ownerID: true}
	ids := []int64{ownerID}
	add := func(id int64) {
		if id != 0 && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, peer := range requestedPeers {
		if peer.PeerType == PeerTypeUser {
			add(peer.PeerID)
		}
	}
	for _, d := range dialogs {
		switch d.Dialog.PeerType {
		case PeerTypeUser:
			add(d.Dialog.PeerID)
		case PeerTypeChat:
			if d.Message == nil {
				continue
			}
			add(d.Message.FromID)
			switch d.Message.Action {
			case ChatActionAddUser, ChatActionDeleteUser:
				add(d.Message.ActionUserID)
			case ChatActionCreate:
				if chatMembership[d.Dialog.PeerID] {
					for _, member := range chatMembers[d.Dialog.PeerID] {
						add(member.UserID)
					}
				}
			}
		case PeerTypeChannel:
			if d.ChannelMessage != nil && channels[d.Dialog.PeerID].Megagroup {
				add(d.ChannelMessage.FromID)
			}
		}
	}
	return ids
}

func peerDialogFileIDs(dialogs []PeerDialog) []int64 {
	seen := map[int64]bool{}
	ids := make([]int64, 0, len(dialogs))
	add := func(id int64) {
		if id != 0 && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, d := range dialogs {
		if d.Message != nil {
			add(d.Message.FileID)
		}
		if d.ChannelMessage != nil && d.ChannelMessage.FileID != nil {
			add(*d.ChannelMessage.FileID)
		}
	}
	return ids
}

func channelFromPeerDialogRow(row db.PeerChannelDialogsForOwnerRow) Channel {
	return Channel{
		ID:                     row.ChannelID,
		Title:                  row.ChannelTitle,
		About:                  row.ChannelAbout,
		CreatorID:              row.ChannelCreatorID,
		Megagroup:              row.ChannelMegagroup,
		Signatures:             row.ChannelSignatures,
		Version:                int(row.ChannelVersion),
		TTLPeriod:              int(row.ChannelTtlPeriod),
		Date:                   row.ChannelDate.Time,
		PinnedMessageID:        row.ChannelPinnedMessageID,
		Username:               row.ChannelUsername,
		DefaultBannedRights:    row.ChannelDefaultBannedRights,
		CurrentPhotoFileID:     row.ChannelCurrentPhotoFileID,
		CurrentPhotoUploaderID: row.ChannelCurrentPhotoUploaderID,
	}
}

func channelMemberFromPeerDialogRow(row db.PeerChannelDialogsForOwnerRow, ownerID int64) ChannelMember {
	return channelMemberFromRow(db.ChannelParticipant{
		ChannelID:       row.ChannelID,
		UserID:          ownerID,
		Role:            row.MemberRole,
		AdminChangeInfo: row.MemberAdminChangeInfo,
		BannedUntil:     row.MemberBannedUntil,
		JoinPts:         row.MemberJoinPts,
	})
}

func channelMessageFromPeerDialogRow(row db.PeerChannelDialogsForOwnerRow) ChannelMessage {
	return channelMessageFromFields(channelMsgFields{
		ChannelID:         row.ChannelID,
		LocalID:           row.TopLocalID,
		FromID:            row.TopFromID,
		Date:              row.TopDate,
		Message:           row.TopMessage,
		EditDate:          row.TopEditDate,
		Deleted:           false,
		RandomID:          row.TopRandomID,
		GroupedID:         row.TopGroupedID,
		FileID:            row.TopFileID,
		StickerDocumentID: row.TopStickerDocumentID,
		ReplyToMsgID:      row.TopReplyToMsgID,
		ActionType:        row.TopActionType,
		TtlPeriod:         row.TopTtlPeriod,
		PostAuthor:        row.TopPostAuthor,
		QuoteText:         row.TopQuoteText,
		QuoteEntities:     row.TopQuoteEntities,
		QuoteOffset:       row.TopQuoteOffset,
		FwdFromID:         row.TopFwdFromID,
		FwdDate:           row.TopFwdDate,
		FwdChannelID:      row.TopFwdChannelID,
		FwdChannelPost:    row.TopFwdChannelPost,
		FwdPostAuthor:     row.TopFwdPostAuthor,
	})
}
