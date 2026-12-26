package api

import (
	"errors"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

// editChannelMessage serves messages.editMessage for the text of a channel
// post. The membership read is an early refusal; EditChannelMessage decides
// who may edit what under its own locks.
func (h *handlers) editChannelMessage(r *mtproto.Request, channelID int64, req *tg.MessagesEditMessageRequest) (bin.Encoder, error) {
	if _, err := h.requireChannelMember(r.Ctx, channelID, r.UserID); err != nil {
		return nil, err
	}
	if err := h.checkRateLimit(r, "message_send", h.rateLimitMessageSend); err != nil {
		return nil, err
	}
	// Media cannot be replaced; ignoring it would report a change that never happened.
	if req.Media != nil {
		return nil, errMessageIDInvalid
	}
	if !validText(req.Message) {
		return nil, errMessageEmpty
	}
	if textExceedsLimit(req.Message, messageLengthMax) {
		return nil, errMessageTooLong
	}
	entities, err := h.encodeMessageEntitiesWithURLs(r.Ctx, r.UserID, req.Message, req.Entities)
	if err != nil {
		return nil, err
	}

	pts, err := h.store.EditChannelMessage(r.Ctx, channelID, r.UserID, int64(req.ID), req.Message, entities, captionLengthMax)
	switch {
	case errors.Is(err, store.ErrNotMember):
		return nil, errPeerIDInvalid
	case errors.Is(err, store.ErrMessageInvalid):
		return nil, errMessageIDInvalid
	case errors.Is(err, store.ErrPollTextEdit):
		return nil, errPollEdit
	case errors.Is(err, store.ErrChatWriteForbidden):
		return nil, errChatWriteForbidden
	case errors.Is(err, store.ErrCaptionTooLong):
		return nil, errMediaCaptionTooLong
	case errors.Is(err, store.ErrMessageNotModified):
		return nil, errMessageNotModified
	case errors.Is(err, store.ErrMediaInvalid):
		return nil, errInputRequestInvalid
	case err != nil:
		h.log.Error("edit channel message", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	h.notifyChannelPost(r.Ctx, channelID)

	// The reply is this edit's own event, rendered as a difference renders it.
	broadcast, err := h.channelIsBroadcast(r.Ctx, channelID)
	if err != nil {
		h.log.Error("load edited channel kind", "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	batch, err := h.buildChannelUpdates(r.Ctx, channelID, r.UserID, pts-1, 1, pts, broadcast, 0)
	if err != nil {
		h.log.Error("render channel edit", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	return &tg.Updates{Updates: batch.ups, Users: batch.users, Chats: batch.chats, Date: int(h.now().Unix())}, nil
}
