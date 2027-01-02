package api

import (
	"errors"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

// editsAnotherIDSpace reports whether req names a scheduled or quick-reply
// message, by the presence of the field.
func editsAnotherIDSpace(req *tg.MessagesEditMessageRequest) bool {
	_, scheduled := req.GetScheduleDate()
	_, repeated := req.GetScheduleRepeatPeriod()
	_, shortcut := req.GetQuickReplyShortcutID()
	return scheduled || repeated || shortcut
}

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
	// An absent message is not an empty one: writing it would erase the text.
	text, sent := req.GetMessage()
	if !sent || !validText(text) {
		return nil, errMessageEmpty
	}
	// Over the message limit the store always refuses, naming the limit of the
	// locked row. Formatting is not prepared for text that cannot be written.
	var entities []store.PollDescriptionEntity
	if !textExceedsLimit(text, messageLengthMax) {
		var err error
		entities, err = h.encodeMessageEntitiesWithURLs(r.Ctx, r.UserID, text, req.Entities)
		if err != nil {
			return nil, err
		}
	}

	limits, newTextCharges, err := h.channelEditLimits(r, channelID, text)
	if err != nil {
		return nil, err
	}

	localID := int64(req.ID)
	edit, err := h.store.EditChannelMessage(r.Ctx, channelID, r.UserID, localID, text, entities, limits, newTextCharges...)
	if mapped, ok := h.demoGeneralChatRateLimitError(r, err); ok {
		return nil, mapped
	}
	switch {
	case errors.Is(err, store.ErrNotMember):
		return nil, errPeerIDInvalid
	case errors.Is(err, store.ErrMessageInvalid):
		return nil, errMessageIDInvalid
	case errors.Is(err, store.ErrPollTextEdit):
		return nil, errPollEdit
	case errors.Is(err, store.ErrChatWriteForbidden):
		return nil, errChatWriteForbidden
	case errors.Is(err, store.ErrTextTooLong):
		return nil, errMessageTooLong
	case errors.Is(err, store.ErrCaptionTooLong):
		return nil, errMediaCaptionTooLong
	case errors.Is(err, store.ErrMessageNotModified):
		return nil, errMessageNotModified
	case errors.Is(err, store.ErrMediaInvalid):
		return nil, errInputRequestInvalid
	case err != nil:
		h.log.Error("edit channel message", "user_id", r.UserID, "channel_id", channelID, "local_id", localID, "err", err)
		return nil, errInternal
	}
	if h.channelEditAfterCommitHook != nil {
		h.channelEditAfterCommitHook()
	}
	h.notifyChannelPost(r.Ctx, channelID, edit.Pts())

	// The reply renders this edit's own event and the row it committed, as a
	// difference renders them.
	batch, err := h.buildChannelUpdates(r.Ctx, channelID, r.UserID, edit.Log, 1, edit.Pts(), edit.Broadcast, 0)
	if err != nil {
		// The edit is saved, so it must not be reported as failed. The push and
		// getChannelDifference carry it.
		h.log.Error("render channel edit", "user_id", r.UserID, "channel_id", channelID, "local_id", localID, "err", err)
		return &tg.Updates{Date: int(h.now().Unix())}, nil
	}
	return &tg.Updates{Updates: batch.ups, Users: batch.users, Chats: batch.chats, Date: int(h.now().Unix())}, nil
}
