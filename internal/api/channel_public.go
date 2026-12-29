package api

import (
	"context"
	"errors"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

// A signed-in account may read a public channel it never joined, through
// messages.getHistory, messages.getPeerSettings, channels.getMessages,
// updates.getChannelDifference and the download of the files in those posts.
// Nothing here writes, and every other channel method keeps asking for a
// membership. The rule itself lives in the store.

// rereadOnce runs a channel read again when it was refused. The member or
// non-member path is chosen before its read, so joining or leaving in between
// makes the chosen one refuse an account the other serves. read must choose
// again each time it runs.
func rereadOnce(read func() (bin.Encoder, error)) (bin.Encoder, error) {
	result, err := read()
	if errors.Is(err, errPeerIDInvalid) {
		return read()
	}
	return result, err
}

// channelReadAccess gates the reads a public channel also serves to a
// non-member. With a participant row, banned or not, only the member rule
// applies; without one, public reports that the channel may be read as a
// non-member. Everything else is errPeerIDInvalid.
func (h *handlers) channelReadAccess(ctx context.Context, channelID, userID int64) (public bool, err error) {
	member, found, err := h.store.ChannelMemberOf(ctx, channelID, userID)
	if err != nil {
		h.log.Error("channel membership", "channel_id", channelID, "user_id", userID, "err", err)
		return false, errInternal
	}
	if found {
		if member.Banned(time.Now()) {
			return false, errPeerIDInvalid
		}
		return false, nil
	}
	ok, err := h.store.IsPublicChannelReader(ctx, channelID, userID)
	if err != nil {
		h.log.Error("public channel reader", "channel_id", channelID, "user_id", userID, "err", err)
		return false, errInternal
	}
	if !ok {
		return false, errPeerIDInvalid
	}
	if h.publicChannelReadHook != nil {
		h.publicChannelReadHook()
	}
	return true, nil
}

func (h *handlers) publicChannelError(channelID, userID int64, err error) error {
	if errors.Is(err, store.ErrNotMember) {
		return errPeerIDInvalid
	}
	h.log.Error("public channel read", "channel_id", channelID, "user_id", userID, "err", err)
	return errInternal
}

func (h *handlers) publicChannelChats(read store.PublicChannelRead, viewerID int64) []tg.ChatClass {
	return []tg.ChatClass{h.channelToTLPublic(read.Channel, int64(read.Participants), viewerID)}
}

func (h *handlers) publicChannelPeerSettings(r *mtproto.Request, channelID int64) (bin.Encoder, error) {
	read, err := h.store.PublicChannel(r.Ctx, channelID, r.UserID)
	if err != nil {
		return nil, h.publicChannelError(channelID, r.UserID, err)
	}
	return &tg.MessagesPeerSettings{
		Settings: tg.PeerSettings{},
		Chats:    h.publicChannelChats(read, r.UserID),
		Users:    []tg.UserClass{},
	}, nil
}

func (h *handlers) publicChannelHistory(r *mtproto.Request, channelID int64, req *tg.MessagesGetHistoryRequest, limit int) (bin.Encoder, error) {
	read, err := h.store.PublicChannelHistory(
		r.Ctx,
		channelID,
		r.UserID,
		int64(req.OffsetID),
		int64(req.OffsetDate),
		int64(req.AddOffset),
		int64(req.MaxID),
		int64(req.MinID),
		limit,
	)
	if err != nil {
		return nil, h.publicChannelError(channelID, r.UserID, err)
	}
	return h.publicChannelReply(r, read, read.Count)
}

func (h *handlers) publicChannelMessages(r *mtproto.Request, channelID int64, localIDs []int64) (bin.Encoder, error) {
	read, err := h.store.PublicChannelMessages(r.Ctx, channelID, r.UserID, localIDs)
	if err != nil {
		return nil, h.publicChannelError(channelID, r.UserID, err)
	}
	return h.publicChannelReply(r, read, len(read.Messages))
}

// publicChannelReply is messages.channelMessages for a non-member. It names the
// authors of the posts returned in a supergroup, nobody in a broadcast channel,
// and offers no reaction list.
func (h *handlers) publicChannelReply(r *mtproto.Request, read store.PublicChannelRead, count int) (bin.Encoder, error) {
	channelID := read.Channel.ID
	broadcast := !read.Channel.Megagroup
	files, err := h.loadChannelFiles(r.Ctx, read.Messages)
	if err != nil {
		h.log.Error("public channel files", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	messages, err := h.channelMessageListToTL(r.UserID, read.Messages, files, read.Reactions, broadcast, false)
	if err != nil {
		h.log.Error("render public channel message", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	authors := map[int64]bool{}
	fwdUsers := make(map[int64]bool)
	fwdChannels := make(map[int64]bool)
	for _, m := range read.Messages {
		addChannelForwardRefs(m, fwdUsers, fwdChannels)
		if !broadcast && !m.Deleted {
			authors[m.FromID] = true
		}
	}
	// The posts returned are what admits their authors; a non-member shares no
	// chat or channel with them that would.
	users, err := h.loadUsersForChannelParticipants(r.Ctx, authors, r.UserID)
	if err != nil {
		h.log.Error("public channel authors", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	// A forward header admits nobody: whom it names is loaded as a stranger.
	users, err = h.appendForwardUsers(r.Ctx, users, fwdUsers, r.UserID)
	if err != nil {
		h.log.Error("public channel forward users", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	chats, err := h.appendForwardChannels(r.Ctx, h.publicChannelChats(read, r.UserID), fwdChannels, r.UserID)
	if err != nil {
		h.log.Error("public channel forward chats", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	return &tg.MessagesChannelMessages{
		Pts:      read.Pts,
		Count:    count,
		Messages: messages,
		Chats:    chats,
		Users:    users,
	}, nil
}

// channelMessageListToTL renders one batch of a channel's posts.
func (h *handlers) channelMessageListToTL(
	viewerID int64,
	msgs []store.ChannelMessage,
	files *messageMedia,
	reactions map[int64][]store.ChannelReactionCount,
	broadcast, canListReactions bool,
) ([]tg.MessageClass, error) {
	out := make([]tg.MessageClass, len(msgs))
	for i, m := range msgs {
		message, err := h.channelMessageToTL(m, viewerID, files, broadcast, h.dcID)
		if err != nil {
			return nil, err
		}
		if rendered, ok := message.(*tg.Message); ok && m.Action == store.ChannelMessageActionNone {
			rendered.SetReactions(channelReactionsToTL(reactions[m.LocalID], canListReactions))
		}
		out[i] = message
	}
	return out, nil
}

// publicChannelDifference serves updates.getChannelDifference to a non-member.
// The access decision, the position, the events and the posts come from one
// snapshot, so access lost mid-request refuses it rather than skipping posts
// and moving the position past them.
func (h *handlers) publicChannelDifference(r *mtproto.Request, channelID int64, req *tg.UpdatesGetChannelDifferenceRequest) (bin.Encoder, error) {
	public, err := h.channelReadAccess(r.Ctx, channelID, r.UserID)
	if err != nil {
		return nil, err
	}
	if !public {
		return nil, errPeerIDInvalid
	}
	fromPts := max(req.Pts, 0)
	limit := max(1, min(req.Limit, maxDiffEvents))
	read, err := h.store.PublicChannelDifference(r.Ctx, channelID, r.UserID, fromPts, limit)
	if err != nil {
		return nil, h.publicChannelError(channelID, r.UserID, err)
	}

	b := channelBatch{currentPts: read.Pts}
	events := read.Events
	if len(events) > limit {
		events = events[:limit]
		b.more = true
	}
	peers, err := h.addChannelEvents(r.Ctx, &b, channelID, r.UserID, events, events, read.EventMessages, read.Reactions, !read.Channel.Megagroup, false)
	if err != nil {
		h.log.Error("public channel difference", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	b.users, err = h.loadUsersForChannelParticipants(r.Ctx, peers, r.UserID)
	if err != nil {
		h.log.Error("public channel difference authors", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	fwdUsers := make(map[int64]bool)
	fwdChannels := make(map[int64]bool)
	addChannelEventForwardRefs(events, read.EventMessages, fwdUsers, fwdChannels)
	b.users, err = h.appendForwardUsers(r.Ctx, b.users, fwdUsers, r.UserID)
	if err != nil {
		h.log.Error("public channel difference forward users", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	b.chats, err = h.appendForwardChannels(r.Ctx, h.publicChannelChats(read, r.UserID), fwdChannels, r.UserID)
	if err != nil {
		h.log.Error("public channel difference forward chats", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	return channelDifferenceResponse(b), nil
}
