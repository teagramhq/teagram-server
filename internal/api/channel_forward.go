package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/teagramhq/teagram-server/internal/blob"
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
	posts, fresh, err := h.store.ChannelForwardRetry(r.Ctx, channelID, r.UserID, req.RandomID)
	if err != nil {
		return nil, nil, h.channelForwardError(r, channelID, err)
	}
	if len(fresh) == 0 {
		return h.channelForwardReply(r, channelID, posts, req.RandomID)
	}

	if err := h.checkRateLimitCost(r, "message_send", h.rateLimitMessageSend, len(req.ID)); err != nil {
		return nil, nil, err
	}
	_, sources, err := h.forwardSources(r, req)
	if err != nil {
		return nil, nil, err
	}
	opts, err := h.channelForwardOptions(r, channelID, sources, fresh)
	if err != nil {
		return nil, nil, err
	}
	posts, err = h.store.ForwardChannelMessages(r.Ctx, channelID, r.UserID, sources, req.RandomID, opts)
	if err != nil {
		return nil, nil, h.channelForwardError(r, channelID, err)
	}
	h.notifyChannelForward(r.Ctx, channelID, posts)
	return h.channelForwardReply(r, channelID, posts, req.RandomID)
}

// notifyChannelForward sends one notification for the posts a forward stored.
// Their pts are consecutive and ascend with their place in the batch.
func (h *handlers) notifyChannelForward(ctx context.Context, channelID int64, posts []store.ChannelForwardedPost) {
	for _, post := range posts {
		if !post.Duplicate {
			h.notifyChannelPost(ctx, channelID, post.Pts)
			return
		}
	}
}

// channelForwardOptions carries the demo General chat's limits, which the write
// applies to every item if the destination is General.
func (h *handlers) channelForwardOptions(
	r *mtproto.Request, channelID int64, sources []store.ForwardSource, fresh []int,
) (store.ChannelForwardOptions, error) {
	if !h.demoGeneralChatEnabled {
		return store.ChannelForwardOptions{}, nil
	}
	// The cached lookup only decides whether to hash photos ahead of the write.
	isGeneral, err := h.isDemoGeneralChat(r.Ctx, channelID)
	if err != nil {
		h.log.Error("resolve demo General chat for forward policy", "channel_id", channelID, "err", err)
		return store.ChannelForwardOptions{}, errInternal
	}
	var digests map[int64][]byte
	if isGeneral {
		if digests, err = h.forwardPhotoDigests(r, sources, fresh); err != nil {
			return store.ChannelForwardOptions{}, err
		}
	}
	return store.ChannelForwardOptions{
		DemoGeneralAdmit: demoGeneralForwardAdmit(h.demoGeneralChatPolicy, r.Tailnet(), r.UserID, digests, h.log),
	}, nil
}

// demoGeneralForwardAdmit is the demo General chat's DemoGeneralAdmit. It runs inside the
// forward's write transaction, so it takes values only and cannot reach the
// store.
func demoGeneralForwardAdmit(
	policy demoGeneralChatPolicy, tailnet bool, userID int64, digests map[int64][]byte, log *slog.Logger,
) func([]store.ChannelForwardItem) ([]store.RateLimitCharge, error) {
	return func(items []store.ChannelForwardItem) ([]store.RateLimitCharge, error) {
		texts := make([]string, len(items))
		identities := make([]string, len(items))
		for i, item := range items {
			texts[i] = item.Text
			switch {
			case item.StickerDocumentID != 0:
				identities[i] = fmt.Sprintf("sticker:%d", item.StickerDocumentID)
			case item.FileKind == store.FileKindPhoto:
				digest := item.ContentSHA256
				if len(digest) != sha256.Size {
					digest = digests[item.FileID]
				}
				if len(digest) == sha256.Size {
					identities[i] = fmt.Sprintf("photo:%x", digest)
				} else if !tailnet {
					// Not hashed ahead: the source changed, or the channel
					// became General after the lookup. Nothing is stored.
					log.Error("forwarded photo has no content digest", "user_id", userID, "file_id", item.FileID)
					return nil, errInternal
				}
			}
			if textExceedsLimit(item.Text, demoGeneralChatMessageMax) {
				if item.FileKind != "" || item.StickerDocumentID != 0 {
					return nil, errMediaCaptionTooLong
				}
				return nil, errMessageTooLong
			}
		}
		if err := policy.preflight(tailnet, texts, len(items), identities...); err != nil {
			return nil, err
		}
		return policy.charges(tailnet, texts, len(items), identities...), nil
	}
}

// forwardPhotoDigests hashes the photos among the fresh sources whose file rows
// carry no content digest and records it, so each is read once. It runs ahead of
// the write, which holds the destination's lock. It reads nothing when a fresh
// item is a file, which the write refuses.
func (h *handlers) forwardPhotoDigests(
	r *mtproto.Request, sources []store.ForwardSource, fresh []int,
) (map[int64][]byte, error) {
	digests := make(map[int64][]byte)
	// The duplicate limit that needs them does not apply to the tailnet.
	if r.Tailnet() {
		return digests, nil
	}
	var fileIDs []int64
	for _, i := range fresh {
		if id := sources[i].FileID; id != 0 {
			fileIDs = append(fileIDs, id)
		}
	}
	if len(fileIDs) == 0 {
		return digests, nil
	}
	files, err := h.store.FilesByIDs(r.Ctx, fileIDs)
	if err != nil {
		h.log.Error("load forwarded photos", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	var missing []store.File
	for _, file := range files {
		if file.Kind != store.FileKindPhoto {
			return digests, nil
		}
		if len(file.ContentSHA256) != sha256.Size {
			missing = append(missing, file)
		}
	}
	// More photos than a minute allows are refused without reading them.
	if err := staticDemoGeneralChatRateLimitError(h.demoGeneralChatPolicy.perMinute, len(missing)); err != nil {
		return nil, err
	}
	for _, file := range missing {
		data, err := h.blobs.ReadAt(r.Ctx, blob.Key(file.ID), 0, file.Size)
		if err != nil || int64(len(data)) != file.Size {
			h.log.Error("read forwarded photo", "user_id", r.UserID, "file_id", file.ID, "bytes", len(data), "err", err)
			return nil, errInternal
		}
		digest := sha256.Sum256(data)
		digests[file.ID] = digest[:]
		if err := h.store.SetFileContentSHA256(r.Ctx, file.ID, digest[:]); err != nil {
			h.log.Error("record forwarded photo digest", "user_id", r.UserID, "file_id", file.ID, "err", err)
			return nil, errInternal
		}
	}
	return digests, nil
}

// channelForwardError maps a refused channel forward to the wire. DemoGeneralAdmit's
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
	case errors.Is(err, store.ErrMessageInvalid), errors.Is(err, store.ErrFileMissing):
		return errMessageIDInvalid
	case errors.Is(err, store.ErrMediaInvalid):
		return errMediaInvalid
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
