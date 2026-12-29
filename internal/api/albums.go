package api

import (
	"context"
	"encoding/hex"
	"errors"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

// handleSendMultiMediaAfterReplyOnConn serves messages.sendMultiMedia: 2 to
// store.MaxAlbumItems files the caller stored with uploadMedia, sent to one
// peer as one album in one transaction.
//
// Every reference resolves only through an upload grant the caller owns, and
// the store consumes those grants in the send transaction. Unknown ids, wrong
// hashes, other accounts' grants, expired or consumed grants, erased files,
// and files the caller received or sent and deleted all hold no grant for the
// caller and answer the same MEDIA_INVALID, so the reference check is not an
// oracle for anyone's files. The grouped_id is drawn here, never taken from the
// client.
func (h *handlers) handleSendMultiMediaAfterReplyOnConn(c *mtproto.Conn, r *mtproto.Request) (bin.Encoder, *replyUpdate, func(), error) {
	var req tg.MessagesSendMultiMediaRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, nil, nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, nil, nil, errAuthKeyUnreg
	}
	if _, ok := req.GetScheduleDate(); ok {
		return nil, nil, nil, errInputRequestInvalid
	}
	if _, ok := req.GetQuickReplyShortcut(); ok {
		return nil, nil, nil, errInputRequestInvalid
	}
	if len(req.MultiMedia) > store.MaxAlbumItems {
		return nil, nil, nil, errMultiMediaTooLong
	}
	if len(req.MultiMedia) < 2 {
		return nil, nil, nil, errMediaInvalid
	}
	for _, single := range req.MultiMedia {
		if !validText(single.Message) {
			return nil, nil, nil, errMessageEmpty
		}
		if textExceedsLimit(single.Message, captionLengthMax) {
			return nil, nil, nil, errMediaCaptionTooLong
		}
	}
	peerType, toID, err := h.inputPeer(req.Peer, r.UserID)
	if err != nil {
		return nil, nil, nil, err
	}
	items, err := albumItems(r.Ctx, h, r.UserID, req.MultiMedia)
	if err != nil {
		return nil, nil, nil, err
	}
	// A channel album carries photos only, exactly as a channel sendMedia does,
	// and with the same PEER_ID_INVALID a non-member gets.
	if peerType == store.PeerTypeChannel {
		for _, item := range items {
			if !item.Photo {
				return nil, nil, nil, errPeerIDInvalid
			}
		}
	}
	if peerType == store.PeerTypeChat {
		if err = h.requireMember(r.Ctx, toID, r.UserID); err != nil {
			return nil, nil, nil, err
		}
	}
	replyTo, hasReplyTo := req.GetReplyTo()
	replyToMsgID, err := replyToMessageID(replyTo, hasReplyTo, peerType, toID, r.UserID)
	if err != nil {
		return nil, nil, nil, err
	}

	h.rememberSentDraft(r, req.ClearDraft, peerType, toID)
	defer h.clearSentDraft(r)

	randomIDs := make([]int64, len(items))
	for i, item := range items {
		randomIDs[i] = item.RandomID
	}
	replayAfterRefusal := func(refusal error) (bin.Encoder, *replyUpdate, func(), error) {
		if peerType == store.PeerTypeChannel {
			if replay, ok := h.retryCommittedChannelAlbum(r, toID, randomIDs); ok {
				return h.channelAlbumResponse(r, toID, replay)
			}
		}
		return nil, nil, nil, refusal
	}
	// Dedup runs before any charge and before any grant is touched; the send
	// transaction repeats it under its locks. A channel retry checks posting
	// rights under the channel state lock first, as a channel photo retry does.
	if peerType == store.PeerTypeChannel {
		replay, retryErr := h.store.ChannelAlbumRetryAs(r.Ctx, toID, r.UserID, randomIDs)
		if retryErr != nil {
			return nil, nil, nil, h.channelAlbumError(r, toID, retryErr)
		}
		if replay.Duplicate {
			return h.channelAlbumResponse(r, toID, replay)
		}
	} else {
		replay, retryErr := h.store.UserAlbumRetry(r.Ctx, r.UserID, peerType, toID, randomIDs)
		if errors.Is(retryErr, store.ErrRandomIDExpired) {
			return nil, nil, nil, errRandomIDDuplicate
		}
		if errors.Is(retryErr, store.ErrMediaInvalid) {
			return nil, nil, nil, errMediaInvalid
		}
		if retryErr != nil {
			h.log.Error("album random_id lookup", "user_id", r.UserID, "err", retryErr)
			return nil, nil, nil, errInternal
		}
		if replay.Duplicate {
			if peerType == store.PeerTypeUser {
				h.logDirectAlbumReplay(r, toID, replay)
			}
			return h.userAlbumReplay(c, r, peerType, toID, replay)
		}
	}
	for _, item := range items {
		if err = h.validateCustomEmojiDocumentReferences(r.UserID, item.Entities); err != nil {
			return nil, nil, nil, err
		}
	}

	if err = h.checkRateLimitCost(r, "message_send", h.rateLimitMessageSend, len(items)); err != nil {
		return replayAfterRefusal(err)
	}
	var demoGeneralChatRateLimitCharges []store.RateLimitCharge
	if peerType == store.PeerTypeChannel {
		texts := make([]string, len(req.MultiMedia))
		for i, item := range req.MultiMedia {
			texts[i] = item.Message
		}
		var mediaIdentities []string
		demoGeneralChat, err := h.checkDemoGeneralChatMessages(r, toID, texts, len(items), errMediaCaptionTooLong)
		if err != nil {
			return replayAfterRefusal(err)
		}
		if demoGeneralChat {
			mediaIdentities, err = h.demoGeneralChatAlbumPhotoIdentities(r.Ctx, r.UserID, items)
			if err != nil {
				return replayAfterRefusal(err)
			}
			if err := h.preflightDemoGeneralChatRateLimits(r, nil, 0, mediaIdentities...); err != nil {
				return replayAfterRefusal(err)
			}
			if err := h.checkDemoGeneralChatRateLimitBudgets(r, nil, 0, mediaIdentities...); err != nil {
				return replayAfterRefusal(err)
			}
			demoGeneralChatRateLimitCharges = h.demoGeneralChatRateLimitCharges(r, texts, len(items), mediaIdentities...)
		}
	}
	groupedID, err := store.NewGroupedID()
	if err != nil {
		h.log.Error("album grouped id", "err", err)
		return nil, nil, nil, errInternal
	}
	album := store.AlbumSend{
		FromID: r.UserID, Items: items, GroupedID: groupedID, GrantTTL: h.uploadGrantTTL,
		ReplyToMsgID: replyToMsgID, Quote: replyQuote(replyTo),
	}

	if peerType == store.PeerTypeChannel {
		result, postErr := h.store.PostChannelAlbumAs(r.Ctx, toID, album, demoGeneralChatRateLimitCharges...)
		if postErr != nil {
			if replay, ok := h.retryCommittedChannelAlbum(r, toID, randomIDs); ok {
				return h.channelAlbumResponse(r, toID, replay)
			}
			return nil, nil, nil, h.channelAlbumError(r, toID, postErr)
		}
		if !result.Duplicate {
			h.notifyChannelPost(r.Ctx, toID, result.Pts[0])
		}
		commitSentDraft(r, !result.Duplicate)
		return h.channelAlbumResponse(r, toID, result)
	}

	attempt := beginSenderRPC(c, r)
	var result store.AlbumResult
	if peerType == store.PeerTypeChat {
		result, err = h.store.SendChatAlbum(r.Ctx, toID, album)
	} else {
		result, err = h.store.SendUserAlbum(r.Ctx, toID, album)
	}
	if err != nil {
		h.clearSenderAfterStoreFailure(attempt, r, err)
		switch {
		case errors.Is(err, store.ErrRandomIDExpired):
			return nil, nil, nil, errRandomIDDuplicate
		case errors.Is(err, store.ErrMediaInvalid), errors.Is(err, store.ErrFileMissing):
			return nil, nil, nil, errMediaInvalid
		case errors.Is(err, store.ErrNotMember), errors.Is(err, store.ErrUserDeleted):
			return nil, nil, nil, errPeerIDInvalid
		case errors.Is(err, store.ErrChatWriteForbidden):
			return nil, nil, nil, errChatWriteForbidden
		case errors.Is(err, store.ErrMessageInvalid):
			return nil, nil, nil, errMessageIDInvalid
		case errors.Is(err, store.ErrQuoteTextInvalid):
			return nil, nil, nil, errQuoteTextInvalid
		case errors.Is(err, store.ErrYouBlockedUser):
			return nil, nil, nil, errYouBlockedUser
		}
		h.log.Error("send album", "user_id", r.UserID, "peer_type", peerType, "peer_id", toID, "err", err)
		return nil, nil, nil, errInternal
	}
	if result.Duplicate {
		// A concurrent send with the same tokens committed first.
		clearSenderRPC(attempt)
		if peerType == store.PeerTypeUser {
			h.logDirectAlbumReplay(r, toID, result)
		}
		return h.userAlbumReplay(c, r, peerType, toID, result)
	}
	senderPts := result.Pts[len(result.Pts)-1]
	setSenderRPCPts(attempt, senderPts)
	if h.afterSenderCommit != nil {
		h.afterSenderCommit()
	}
	if peerType == store.PeerTypeUser {
		recipientFinalPts, recipientDelivered := result.PerOwner[toID]
		for i, message := range result.Messages {
			recipientPts := 0
			recipientCopyStored := toID == r.UserID
			if recipientCopyStored {
				recipientPts = result.Pts[i]
			} else if recipientDelivered {
				recipientCopyStored = true
				recipientPts = recipientFinalPts - len(result.Messages) + i + 1
			}
			h.logDirectMessageOutcome(r.UserID, toID, message.LocalID, recipientPts, recipientCopyStored, false)
		}
	}
	notifyCommitted := func() {
		clearSenderRPC(attempt)
		h.notifyOwners(r.Ctx, result.PerOwner, 0)
	}
	if peerType == store.PeerTypeUser {
		// A withheld album leaves the recipient out of PerOwner.
		if _, delivered := result.PerOwner[toID]; delivered && toID != r.UserID {
			h.notify(r.Ctx, toID)
		}
		notifyCommitted = func() { h.clearSenderAndNotify(attempt, r) }
	}
	commitSentDraft(r, true)

	res, err := h.userAlbumUpdates(r, peerType, toID, result)
	if err != nil {
		notifyCommitted()
		return nil, nil, nil, err
	}
	update := &replyUpdate{
		owner:     r.UserID,
		authKey:   mtproto.AuthKeyIDInt64(r.AuthKeyID),
		pts:       senderPts,
		onFailure: notifyCommitted,
	}
	afterReply := func() {
		if peerType == store.PeerTypeChat {
			h.notifyOwners(r.Ctx, result.PerOwner, r.UserID)
		}
		h.notifySendAfterReply(r, senderPts)
	}
	return res, update, afterReply, nil
}

// albumItems reads the client's album entries. Only a stored-file reference
// with no extra options is accepted: uploaded media must go through
// uploadMedia first, and spoilers, timers and live photos are not served. A
// timer of 0 is no timer: the web client puts it on every item. A video cover
// is ignored without looking up the photo it names. Every item needs its own non-zero random_id, and no file may appear
// twice.
func albumItems(ctx context.Context, h *handlers, viewerID int64, multi []tg.InputSingleMedia) ([]store.AlbumItem, error) {
	items := make([]store.AlbumItem, 0, len(multi))
	seenFiles := make(map[int64]bool, len(multi))
	seenRandom := make(map[int64]bool, len(multi))
	for _, single := range multi {
		entities, err := h.encodeMessageEntitiesWithURLsUnchecked(viewerID, single.Message, single.Entities)
		if err != nil {
			return nil, err
		}
		item := store.AlbumItem{RandomID: single.RandomID, Text: single.Message, Entities: entities}
		switch media := single.Media.(type) {
		case *tg.InputMediaPhoto:
			photo, ok := media.ID.(*tg.InputPhoto)
			if !ok || photo == nil || media.Spoiler || media.LivePhoto || media.Video != nil {
				return nil, errMediaInvalid
			}
			if media.TTLSeconds != 0 {
				return nil, errMediaInvalid
			}
			item.FileID, item.AccessHash, item.Photo = photo.ID, photo.AccessHash, true
		case *tg.InputMediaDocument:
			document, ok := media.ID.(*tg.InputDocument)
			if !ok || document == nil || media.Spoiler || media.Query != "" {
				return nil, errMediaInvalid
			}
			if _, ok := media.GetVideoTimestamp(); ok {
				return nil, errMediaInvalid
			}
			if media.TTLSeconds != 0 {
				return nil, errMediaInvalid
			}
			item.FileID, item.AccessHash = document.ID, document.AccessHash
		default:
			return nil, errMediaInvalid
		}
		if item.FileID == 0 || item.RandomID == 0 || seenFiles[item.FileID] || seenRandom[item.RandomID] {
			return nil, errMediaInvalid
		}
		seenFiles[item.FileID], seenRandom[item.RandomID] = true, true
		items = append(items, item)
	}
	return items, nil
}

func (h *handlers) retryCommittedChannelAlbum(
	r *mtproto.Request, channelID int64, randomIDs []int64,
) (store.ChannelAlbumResult, bool) {
	replay, err := h.store.ChannelAlbumRetryAs(r.Ctx, channelID, r.UserID, randomIDs)
	if err != nil {
		h.log.Error("recheck channel album retry after refusal", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return store.ChannelAlbumResult{}, false
	}
	return replay, replay.Duplicate
}

func (h *handlers) demoGeneralChatAlbumPhotoIdentities(ctx context.Context, ownerID int64, items []store.AlbumItem) ([]string, error) {
	files, err := h.store.AlbumPhotoFilesForUpload(ctx, ownerID, items, h.uploadGrantTTL)
	if errors.Is(err, store.ErrMediaInvalid) {
		return nil, errMediaInvalid
	}
	if err != nil {
		h.log.Error("resolve General album photo upload grants", "user_id", ownerID, "err", err)
		return nil, errInternal
	}
	identities := make([]string, len(items))
	for i, item := range items {
		file, ok := files[item.FileID]
		if !ok || len(file.ContentSHA256) != 32 {
			return nil, errMediaInvalid
		}
		identities[i] = "photo:" + hex.EncodeToString(file.ContentSHA256)
	}
	return identities, nil
}

func (h *handlers) channelAlbumError(r *mtproto.Request, channelID int64, err error) error {
	if slowModeWait, ok := errors.AsType[*store.SlowModeWaitError](err); ok {
		return rpcErr(420, slowModeWait.Error())
	}
	if mapped, ok := h.demoGeneralChatRateLimitError(r, err); ok {
		return mapped
	}
	switch {
	case errors.Is(err, store.ErrNotMember):
		return errPeerIDInvalid
	case errors.Is(err, store.ErrChatWriteForbidden):
		return errChatWriteForbidden
	case errors.Is(err, store.ErrMessageInvalid):
		return errMessageIDInvalid
	case errors.Is(err, store.ErrQuoteTextInvalid):
		return errQuoteTextInvalid
	case errors.Is(err, store.ErrMediaInvalid), errors.Is(err, store.ErrFileMissing), errors.Is(err, store.ErrRandomIDDuplicate):
		return errMediaInvalid
	}
	h.log.Error("send channel album", "user_id", r.UserID, "channel_id", channelID, "err", err)
	return errInternal
}

func (h *handlers) logDirectAlbumReplay(r *mtproto.Request, recipientID int64, replay store.AlbumResult) {
	for _, message := range replay.Messages {
		h.logDirectMessageOutcome(
			r.UserID, recipientID, message.LocalID, 0,
			directRecipientCopyStored(r.UserID, recipientID, message), true,
		)
	}
}

// userAlbumReplay answers a resend of a whole committed album with the stored
// rows at the pts they occupy, as a sendMedia retry does for one message.
func (h *handlers) userAlbumReplay(
	c *mtproto.Conn, r *mtproto.Request, peerType store.PeerType, toID int64, replay store.AlbumResult,
) (bin.Encoder, *replyUpdate, func(), error) {
	lastPts := 0
	for _, pts := range replay.Pts {
		lastPts = max(lastPts, pts)
	}
	attempt := senderRPCAttempt{}
	if peerType == store.PeerTypeUser {
		attempt = beginSenderRPCAt(c, r, lastPts)
	}
	res, err := h.userAlbumUpdates(r, peerType, toID, replay)
	if err != nil {
		if peerType == store.PeerTypeUser {
			h.clearSenderAndNotify(attempt, r)
		}
		return nil, nil, nil, err
	}
	if peerType == store.PeerTypeUser {
		setSenderRPCPts(attempt, lastPts)
	}
	update, afterReply := h.retryReplyAfterSuccess(attempt, r, peerType, lastPts)
	return res, update, afterReply, nil
}

func (h *handlers) userAlbumUpdates(r *mtproto.Request, peerType store.PeerType, toID int64, album store.AlbumResult) (*tg.Updates, error) {
	files, err := h.loadFiles(r.Ctx, album.Messages)
	if err != nil {
		h.log.Error("load album files", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	res := &tg.Updates{Date: int(album.Messages[0].Date.Unix())}
	for i, message := range album.Messages {
		res.Updates = append(res.Updates, &tg.UpdateMessageID{ID: int(message.LocalID), RandomID: message.RandomID})
		res.Updates = append(res.Updates, &tg.UpdateNewMessage{
			Message: h.messageToTL(message, nil, files, nil, h.dcID), Pts: album.Pts[i], PtsCount: 1,
		})
	}
	if peerType == store.PeerTypeChat {
		if res.Chats, err = h.loadChats(r.Ctx, map[int64]bool{toID: true}, r.UserID); err != nil {
			h.log.Error("load album chat", "chat_id", toID, "err", err)
			return nil, errInternal
		}
		recipients := make(map[int64]bool, len(album.PerOwner)+1)
		recipients[r.UserID] = true
		for uid := range album.PerOwner {
			recipients[uid] = true
		}
		if res.Users, err = h.loadUsers(r.Ctx, recipients, r.UserID); err != nil {
			h.log.Error("load album users", "chat_id", toID, "err", err)
			return nil, errInternal
		}
		return res, nil
	}
	if res.Users, err = h.twoUsers(r.Ctx, r.UserID, toID); err != nil {
		h.log.Error("load album users", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	return res, nil
}

// channelAlbumResponse builds the poster-side Updates for a channel album or
// its replay, hydrated from the stored posts.
func (h *handlers) channelAlbumResponse(
	r *mtproto.Request, channelID int64, album store.ChannelAlbumResult,
) (bin.Encoder, *replyUpdate, func(), error) {
	channels, err := h.loadChannels(r.Ctx, map[int64]bool{channelID: true}, r.UserID)
	if err != nil {
		h.log.Error("load channel album channel", "channel_id", channelID, "err", err)
		return nil, nil, nil, errInternal
	}
	users, err := h.loadUsers(r.Ctx, map[int64]bool{r.UserID: true}, r.UserID)
	if err != nil {
		h.log.Error("load channel album sender", "user_id", r.UserID, "err", err)
		return nil, nil, nil, errInternal
	}
	files, err := h.loadChannelFiles(r.Ctx, album.Messages)
	if err != nil {
		h.log.Error("load channel album files", "channel_id", channelID, "err", err)
		return nil, nil, nil, errInternal
	}
	broadcast, err := h.channelIsBroadcast(r.Ctx, channelID)
	if err != nil {
		h.log.Error("load channel album kind", "channel_id", channelID, "err", err)
		return nil, nil, nil, errInternal
	}
	res := &tg.Updates{Chats: channels, Users: users, Date: int(album.Messages[0].Date.Unix())}
	posts := make([]tg.MessageClass, 0, len(album.Messages))
	for i, message := range album.Messages {
		messageTL, renderErr := h.channelMessageToTL(message, r.UserID, files, broadcast, h.dcID)
		if renderErr != nil {
			h.log.Error("render channel album message", "channel_id", channelID, "local_id", message.LocalID, "err", renderErr)
			return nil, nil, nil, errInternal
		}
		posts = append(posts, messageTL)
		res.Updates = append(res.Updates,
			&tg.UpdateMessageID{ID: int(message.LocalID), RandomID: message.RandomID},
			&tg.UpdateNewChannelMessage{Message: messageTL, Pts: album.Pts[i], PtsCount: 1},
		)
	}
	if album.Duplicate {
		if err := h.loadPostReactions(r.Ctx, channelID, r.UserID, !broadcast, posts...); err != nil {
			h.log.Error("load channel album reactions", "channel_id", channelID, "err", err)
			return nil, nil, nil, errInternal
		}
	}
	return res, nil, nil, nil
}
