package api

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

var errSlowModeMultiMessages = rpcErr(400, "SLOWMODE_MULTI_MSGS_DISABLED")

// forwardToChannel is messages.forwardMessages into a channel or supergroup.
// Who may post there is the store's decision, and every refusal for it is the
// error a send there returns.
func (h *handlers) forwardToChannel(
	r *mtproto.Request, req *tg.MessagesForwardMessagesRequest,
) (bin.Encoder, *replyUpdate, error) {
	_, channelID, err := h.inputPeer(req.ToPeer, r.UserID)
	if err != nil {
		return nil, nil, err
	}

	// A full retry answers without a rate limit token, after the rights check.
	posts, complete, err := h.store.ChannelForwardRetry(r.Ctx, channelID, r.UserID, req.RandomID)
	if err != nil {
		return nil, nil, h.channelForwardError(r, channelID, err)
	}
	if complete {
		return h.channelForwardReply(r, channelID, posts, req.RandomID)
	}

	if err := h.checkRateLimitCost(r, "message_send", h.rateLimitMessageSend, len(req.ID)); err != nil {
		return nil, nil, err
	}
	_, sources, err := h.forwardSources(r, req)
	if err != nil {
		return nil, nil, err
	}
	opts, err := h.channelForwardOptions(r, channelID)
	if err != nil {
		return nil, nil, err
	}
	posts, err = h.store.ForwardChannelMessages(r.Ctx, channelID, r.UserID, sources, req.RandomID, opts)
	if err != nil {
		return nil, nil, h.channelForwardError(r, channelID, err)
	}
	for _, post := range posts {
		if !post.Duplicate {
			h.notifyChannelPost(r.Ctx, channelID)
			break
		}
	}
	return h.channelForwardReply(r, channelID, posts, req.RandomID)
}

// channelForwardOptions applies the demo General chat's limits to a forward
// into it, to every item, as the send handlers apply them to a send.
func (h *handlers) channelForwardOptions(r *mtproto.Request, channelID int64) (store.ChannelForwardOptions, error) {
	if !h.demoGeneralChatEnabled {
		return store.ChannelForwardOptions{}, nil
	}
	isGeneral, err := h.isDemoGeneralChat(r.Ctx, channelID)
	if err != nil {
		h.log.Error("resolve demo General chat for forward policy", "channel_id", channelID, "err", err)
		return store.ChannelForwardOptions{}, errInternal
	}
	if !isGeneral {
		return store.ChannelForwardOptions{}, nil
	}
	admit := func(items []store.ChannelForwardItem) ([]store.RateLimitCharge, error) {
		texts := make([]string, len(items))
		identities := make([]string, len(items))
		for i, item := range items {
			texts[i] = item.Text
			switch {
			case item.StickerDocumentID != 0:
				identities[i] = fmt.Sprintf("sticker:%d", item.StickerDocumentID)
			case item.FileKind == store.FileKindPhoto:
				if len(item.ContentSHA256) > 0 {
					identities[i] = fmt.Sprintf("photo:%x", item.ContentSHA256)
				}
			}
			if textExceedsLimit(item.Text, demoGeneralChatMessageMax) {
				if item.FileKind != "" || item.StickerDocumentID != 0 {
					return nil, errMediaCaptionTooLong
				}
				return nil, errMessageTooLong
			}
		}
		if err := h.preflightDemoGeneralChatRateLimits(r, texts, len(items), identities...); err != nil {
			return nil, err
		}
		return h.demoGeneralChatRateLimitCharges(r, texts, len(items), identities...), nil
	}
	return store.ChannelForwardOptions{DemoGeneralStickers: true, RefuseFiles: true, Admit: admit}, nil
}

// channelForwardError maps a refused channel forward to the wire. Admit's
// errors are already wire errors and pass through.
func (h *handlers) channelForwardError(r *mtproto.Request, channelID int64, err error) error {
	if slowModeWait, ok := errors.AsType[*store.SlowModeWaitError](err); ok {
		return rpcErr(420, slowModeWait.Error())
	}
	if mapped, ok := h.demoGeneralChatRateLimitError(r, err); ok {
		return mapped
	}
	if wire, ok := errors.AsType[*tgerr.Error](err); ok {
		return wire
	}
	switch {
	case errors.Is(err, store.ErrNotMember):
		return errPeerIDInvalid
	case errors.Is(err, store.ErrChatWriteForbidden):
		return errChatWriteForbidden
	case errors.Is(err, store.ErrSlowModeMultiMessages):
		return errSlowModeMultiMessages
	case errors.Is(err, store.ErrRandomIDDuplicate), errors.Is(err, store.ErrRandomIDExpired):
		return errRandomIDDuplicate
	case errors.Is(err, store.ErrMessageInvalid), errors.Is(err, store.ErrFileMissing), errors.Is(err, store.ErrMediaInvalid):
		return errMessageIDInvalid
	}
	h.log.Error("forward to channel", "user_id", r.UserID, "channel_id", channelID, "err", err)
	return errInternal
}

// channelForwardReply answers a forward with what a subscriber gets for the
// posts, plus the random_id mapping the sender needs.
func (h *handlers) channelForwardReply(
	r *mtproto.Request, channelID int64, posts []store.ChannelForwardedPost, randomIDs []int64,
) (bin.Encoder, *replyUpdate, error) {
	broadcast, err := h.channelIsBroadcast(r.Ctx, channelID)
	if err != nil {
		h.log.Error("load channel kind for forward", "channel_id", channelID, "err", err)
		return nil, nil, errInternal
	}
	userRefs := make(map[int64]bool)
	channelRefs := map[int64]bool{channelID: true}
	// A broadcast channel's posts do not name who posted them.
	if !broadcast {
		userRefs[r.UserID] = true
	}
	messages := make([]store.ChannelMessage, len(posts))
	for i, post := range posts {
		messages[i] = post.Message
		addChannelForwardRefs(post.Message, userRefs, channelRefs)
	}
	files, err := h.loadChannelFiles(r.Ctx, messages)
	if err != nil {
		h.log.Error("forward to channel files", "channel_id", channelID, "err", err)
		return nil, nil, errInternal
	}
	users, err := h.loadUsers(r.Ctx, userRefs, r.UserID)
	if err != nil {
		h.log.Error("forward to channel users", "channel_id", channelID, "err", err)
		return nil, nil, errInternal
	}
	chats, err := h.loadChannels(r.Ctx, channelRefs, r.UserID)
	if err != nil {
		h.log.Error("forward to channel chats", "channel_id", channelID, "err", err)
		return nil, nil, errInternal
	}
	updates := make([]tg.UpdateClass, 0, len(posts)*2)
	for i, post := range posts {
		message, err := h.channelMessageToTL(post.Message, r.UserID, files, broadcast, h.dcID)
		if err != nil {
			h.log.Error("render forwarded post", "channel_id", channelID, "local_id", post.Message.LocalID, "err", err)
			return nil, nil, errInternal
		}
		updates = append(updates,
			&tg.UpdateMessageID{ID: int(post.Message.LocalID), RandomID: randomIDs[i]},
			&tg.UpdateNewChannelMessage{Message: message, Pts: post.Pts, PtsCount: 1},
		)
	}
	date := int(time.Now().Unix())
	if len(messages) > 0 {
		date = int(messages[0].Date.Unix())
	}
	return &tg.Updates{Updates: updates, Users: users, Chats: chats, Date: date}, nil, nil
}

// appendForwardChannels adds to chats the channels in refs that it does not
// hold yet, rendered for viewerID. Basic chats have their own id space.
func (h *handlers) appendForwardChannels(
	ctx context.Context, chats []tg.ChatClass, refs map[int64]bool, viewerID int64,
) ([]tg.ChatClass, error) {
	missing := maps.Clone(refs)
	for _, chat := range chats {
		switch channel := chat.(type) {
		case *tg.Channel:
			delete(missing, channel.ID)
		case *tg.ChannelForbidden:
			delete(missing, channel.ID)
		}
	}
	if len(missing) == 0 {
		return chats, nil
	}
	loaded, err := h.loadChannels(ctx, missing, viewerID)
	if err != nil {
		return nil, err
	}
	return append(chats, loaded...), nil
}

// appendForwardUsers adds to users those in refs that it does not hold yet,
// rendered for viewerID.
func (h *handlers) appendForwardUsers(
	ctx context.Context, users []tg.UserClass, refs map[int64]bool, viewerID int64,
) ([]tg.UserClass, error) {
	missing := maps.Clone(refs)
	for _, user := range users {
		delete(missing, user.GetID())
	}
	if len(missing) == 0 {
		return users, nil
	}
	loaded, err := h.loadUsers(ctx, missing, viewerID)
	if err != nil {
		return nil, err
	}
	return append(users, loaded...), nil
}

// addChannelEventForwardRefs collects what the forward headers of the posts
// these events carry name.
func addChannelEventForwardRefs(
	events []store.ChannelEvent, msgs map[int64]store.ChannelMessage, users, channels map[int64]bool,
) {
	for _, ev := range events {
		if ev.Type == store.EventNewMessage || ev.Type == store.EventEdit {
			addChannelForwardRefs(msgs[ev.LocalID], users, channels)
		}
	}
}

// addChannelForwardRefs collects the user and channel a post's forward header
// names, so the reply that carries the post carries them too.
func addChannelForwardRefs(m store.ChannelMessage, users, channels map[int64]bool) {
	switch {
	case m.FwdChannelID != 0:
		channels[m.FwdChannelID] = true
	case m.FwdFromID != 0:
		users[m.FwdFromID] = true
	}
}
