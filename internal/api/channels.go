package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/fragmentlink"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/peerhash"
	"github.com/teagramhq/teagram-server/internal/store"
)

const (
	// maxChannelAbout bounds the description a client may set. channels.about is
	// an unbounded TEXT column and the store does not validate it, so the bound
	// belongs here: without one a single request can park most of a 16 MB frame
	// in one row, once per channel the account is allowed to create.
	maxChannelAbout = 255
	// maxGetChannels caps channels.getChannels' input vector. Each id costs two
	// store round trips inside loadChannels, and a Vector<InputChannel> carries
	// ~650k ids inside gotd's 16 MB frame, so an uncapped vector is free
	// amplification. 100 is Telegram's own documented limit for the method.
	maxGetChannels = 100
	// maxChannelReadMessageContentsIDs bounds client-controlled work for the
	// acknowledgement RPC, even though this server currently has no per-content
	// read state to update.
	maxChannelReadMessageContentsIDs = 100
	// maxChannelDeleteMessages bounds the post-summary work one channel takedown
	// can perform while holding the channel state lock.
	maxChannelDeleteMessages = 100
	// maxChannelInviteTargets bounds request work and the target-count cost
	// charged to the shared add-user rate limit.
	maxChannelInviteTargets         = 100
	defaultChannelDifferenceTimeout = 30
)

func (h *handlers) channelIsBroadcast(ctx context.Context, channelID int64) (bool, error) {
	channel, ok, err := h.store.ChannelByID(ctx, channelID)
	if err != nil {
		return false, fmt.Errorf("load channel %d: %w", channelID, err)
	}
	if !ok {
		return false, fmt.Errorf("channel %d not found", channelID)
	}
	return !channel.Megagroup, nil
}

// slowModeSecondsValue maps a client interval to the database representation.
func slowModeSecondsValue(seconds int) (int16, bool) {
	switch seconds {
	case 0:
		return 0, true
	case 10:
		return 10, true
	case 30:
		return 30, true
	case 60:
		return 60, true
	case 300:
		return 300, true
	case 900:
		return 900, true
	case 3600:
		return 3600, true
	default:
		return 0, false
	}
}

// The coarse participant roles M7 stores, mirroring internal/store's own
// unexported constants. There is no bitfield: a member either holds admin
// rights or does not.
const (
	channelRoleMember  = 0
	channelRoleAdmin   = 1
	channelRoleCreator = 2
)

// channelAbout validates a client-supplied channel description and returns the
// trimmed form that gets stored. An empty about is legal — unlike a title, a
// channel without a description is a normal channel.
//
// Text the server cannot store and an over-length description share
// errChatTitleInvalid with the title guard rather than getting an error of their
// own: both are "the metadata you sent is not storable", the client's fix is the
// same either way, and a new error string here would be one more thing for a
// client to special-case for no gain.
func channelAbout(raw string) (string, error) {
	about := strings.TrimSpace(raw)
	if !validText(about) || utf8.RuneCountInString(about) > maxChannelAbout {
		return "", errChatTitleInvalid
	}
	return about, nil
}

func channelAboutForEdit(raw string) (string, error) {
	about := strings.TrimSpace(raw)
	if !validText(about) {
		return "", errChatTitleInvalid
	}
	if utf8.RuneCountInString(about) > maxChannelAbout {
		return "", errChatAboutTooLong
	}
	return about, nil
}

// inputChannelID resolves a client-supplied InputChannel to a channel id.
// Channel access_hash must be derived for (viewerID, channelID). M1 placeholder
// (access_hash == id) is rejected. InputChannelEmpty and InputChannelFromMessage
// are PEER_ID_INVALID.
func (h *handlers) inputChannelID(c tg.InputChannelClass, viewerID int64) (int64, error) {
	v, ok := c.(*tg.InputChannel)
	if !ok {
		return 0, errPeerIDInvalid
	}
	if v.ChannelID == 0 {
		return 0, errPeerIDInvalid
	}
	wantHash := h.peers.Derive(viewerID, peerhash.KindChannel, v.ChannelID)
	if v.AccessHash != wantHash {
		return 0, errPeerIDInvalid
	}
	return v.ChannelID, nil
}

// handleCreateChannel serves channels.createChannel.
//
// The creator is the channel's first member, so the channel-create service
// message is written as the first channel event and returned in this reply.
func (h *handlers) handleCreateChannel(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsCreateChannelRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	// Rate limit before any write.
	if err := h.checkRateLimit(r, "create_channel", h.rateLimitCreateChannel); err != nil {
		return nil, err
	}
	title, err := chatTitle(req.Title)
	if err != nil {
		return nil, err
	}
	about, err := channelAbout(req.About)
	if err != nil {
		return nil, err
	}
	// Exactly one of the two flags decides the kind. Neither set leaves the kind
	// unstated and both set states two, and guessing either way writes a channel
	// the client did not ask for — a broadcast and a megagroup differ in who may
	// post, so the wrong guess is a permissions decision made for the caller.
	if req.Megagroup == req.Broadcast {
		return nil, errPeerIDInvalid
	}

	ch, createMessage, pts, err := h.store.CreateChannelWithServiceMessage(r.Ctx, r.UserID, title, about, req.Megagroup)
	// The per-account channel cap reuses USERS_TOO_MUCH, the same wire error the
	// chat path returns for its participant cap (internal/api/chats.go:150). It
	// is the closest existing sentinel, and a distinct one would tell a caller
	// exactly when an account is at its limit — a fact about that account which
	// no legitimate client behaviour depends on.
	if errors.Is(err, store.ErrTooManyChannels) {
		return nil, errUsersTooMuch
	}
	if errors.Is(err, store.ErrNotMember) {
		return nil, errPeerIDInvalid
	}
	if err != nil {
		h.log.Error("create channel", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	h.notifyChannelPost(r.Ctx, ch.ID, pts)

	chats, err := h.loadChannels(r.Ctx, map[int64]bool{ch.ID: true}, r.UserID)
	if err != nil {
		h.log.Error("create channel render", "channel_id", ch.ID, "err", err)
		return nil, errInternal
	}
	users, err := h.loadUsers(r.Ctx, map[int64]bool{r.UserID: true}, r.UserID)
	if err != nil {
		h.log.Error("create channel users", "channel_id", ch.ID, "err", err)
		return nil, errInternal
	}
	message, err := h.channelMessageToTL(createMessage, r.UserID, nil, !ch.Megagroup, h.dcID)
	if err != nil {
		h.log.Error("render channel create message", "channel_id", ch.ID, "local_id", createMessage.LocalID, "err", err)
		return nil, errInternal
	}
	return &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateNewChannelMessage{Message: message, Pts: pts, PtsCount: 1},
			&tg.UpdateChannel{ChannelID: ch.ID},
		},
		Chats: chats,
		Users: users,
		Date:  int(createMessage.Date.Unix()),
	}, nil
}

// handleEditChannelTitle serves channels.editTitle. The store checks current
// membership and change_info authority while it updates the channel and appends
// the title service message to the channel difference stream.
func (h *handlers) handleEditChannelTitle(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsEditTitleRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}
	title, err := chatTitle(req.Title)
	if err != nil {
		return nil, err
	}

	channel, service, pts, err := h.store.SetChannelTitle(r.Ctx, channelID, r.UserID, title)
	switch {
	case errors.Is(err, store.ErrNotMember):
		return nil, errPeerIDInvalid
	case errors.Is(err, store.ErrChatAdminRequired):
		return nil, errChatAdminRequired
	case errors.Is(err, store.ErrChannelTitleNotModified):
		return nil, errChatNotModified
	case err != nil:
		h.log.Error("edit channel title", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	h.notifyChannelPost(r.Ctx, channelID, pts)

	chats, err := h.loadChannels(r.Ctx, map[int64]bool{channelID: true}, r.UserID)
	if err != nil {
		h.log.Error("edit channel title render", "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	users, err := h.loadUsers(r.Ctx, map[int64]bool{r.UserID: true}, r.UserID)
	if err != nil {
		h.log.Error("edit channel title users", "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	message, err := h.channelMessageToTL(service, r.UserID, nil, !channel.Megagroup, h.dcID)
	if err != nil {
		h.log.Error("render channel title service message", "channel_id", channelID, "local_id", service.LocalID, "err", err)
		return nil, errInternal
	}
	return &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateNewChannelMessage{Message: message, Pts: pts, PtsCount: 1},
			&tg.UpdateChannel{ChannelID: channelID},
		},
		Chats: chats,
		Users: users,
		Date:  int(service.Date.Unix()),
	}, nil
}

func (h *handlers) handleEditChannelPhoto(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsEditPhotoRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if h.uploadsDisabled {
		if _, ok := req.Photo.(*tg.InputChatUploadedPhoto); ok {
			return nil, errUploadsDisabled
		}
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}
	var fileID, clientFileID int64
	var uploadParts int
	var uploadName, uploadChecksum string
	var hasUpload bool
	switch photo := req.Photo.(type) {
	case *tg.InputChatPhotoEmpty:
	case *tg.InputChatUploadedPhoto:
		if photo.Flags != 1 {
			return nil, errInputRequestInvalid
		}
		input, ok := photo.GetFile()
		if !ok || input == nil {
			return nil, errMediaInvalid
		}
		clientFileID, uploadParts, uploadName, uploadChecksum, err = inputPhotoFileParts(input)
		if err != nil {
			return nil, err
		}
		if int64(uploadParts) > (maxPhotoJPEGBytes+store.MaxPartBytes-1)/store.MaxPartBytes {
			return nil, errFilePartInvalid
		}
		if uploadName = sanitizeFileName(uploadName); uploadName == "" {
			uploadName = "channel.jpg"
		}
		hasUpload = true
	default:
		return nil, errInputRequestInvalid
	}
	if err := h.checkRateLimit(r, "update_profile", h.rateLimitUpdateProfile); err != nil {
		return nil, err
	}
	if err := h.store.CheckChannelPhotoEditPermission(r.Ctx, channelID, r.UserID); err != nil {
		switch {
		case errors.Is(err, store.ErrNotMember):
			return nil, errPeerIDInvalid
		case errors.Is(err, store.ErrChatAdminRequired):
			return nil, errChatAdminRequired
		default:
			h.log.Error("check channel photo permission", "channel_id", channelID, "user_id", r.UserID, "err", err)
			return nil, errInternal
		}
	}
	if hasUpload {
		file, assembleErr := h.assemblePhotoFile(r.Ctx, r.UserID, clientFileID, uploadParts, uploadName, uploadChecksum)
		if assembleErr != nil {
			return nil, assembleErr
		}
		fileID = file.ID
	}
	changed, channel, service, pts, err := h.store.SetChannelPhoto(r.Ctx, channelID, r.UserID, fileID)
	if errors.Is(err, store.ErrNotMember) {
		return nil, errPeerIDInvalid
	}
	if errors.Is(err, store.ErrChatAdminRequired) {
		return nil, errChatAdminRequired
	}
	if errors.Is(err, store.ErrChannelPhotoUnavailable) {
		return nil, errMediaInvalid
	}
	if err != nil {
		h.log.Error("edit channel photo", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	if !changed {
		return &tg.Updates{Updates: []tg.UpdateClass{}, Date: int(h.now().Unix())}, nil
	}
	h.notifyChannelPost(r.Ctx, channelID, pts)
	chats, err := h.loadChannels(r.Ctx, map[int64]bool{channelID: true}, r.UserID)
	if err != nil {
		h.log.Error("edit channel photo render", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	users, err := h.loadUsers(r.Ctx, map[int64]bool{r.UserID: true}, r.UserID)
	if err != nil {
		h.log.Error("edit channel photo users", "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	files, err := h.loadChannelFiles(r.Ctx, []store.ChannelMessage{service})
	if err != nil {
		h.log.Error("edit channel photo file", "channel_id", channelID, "local_id", service.LocalID, "err", err)
		return nil, errInternal
	}
	message, err := h.channelMessageToTL(service, r.UserID, files, !channel.Megagroup, h.dcID)
	if err != nil {
		h.log.Error("render channel photo service message", "channel_id", channelID, "local_id", service.LocalID, "err", err)
		return nil, errInternal
	}
	return &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateNewChannelMessage{Message: message, Pts: pts, PtsCount: 1},
			&tg.UpdateChannel{ChannelID: channelID},
		},
		Chats: chats,
		Users: users,
		Date:  int(service.Date.Unix()),
	}, nil
}

// handleGetFullChannel serves channels.getFullChannel. The store reads channel
// visibility, membership and full-info metadata from one snapshot so a leave or
// ban during hydration cannot combine an old authorization decision with a new
// membership state.
func (h *handlers) handleGetFullChannel(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsGetFullChannelRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}
	if err := h.checkChannelUnreadCountRateLimit(r); err != nil {
		return nil, err
	}

	snapshot, found, err := h.store.ChannelFullInfoForViewer(r.Ctx, channelID, r.UserID)
	if err != nil {
		h.log.Error("get full channel", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	if !found {
		return nil, errPeerIDInvalid
	}

	member := snapshot.HasMember && !snapshot.Member.Banned(time.Now())
	if snapshot.HasMember && !member {
		return nil, errPeerIDInvalid
	}
	if !member && snapshot.Channel.Username == nil {
		return nil, errPeerIDInvalid
	}
	scope := store.NotifySettingsScopeBroadcasts
	if snapshot.Channel.Megagroup {
		scope = store.NotifySettingsScopeChats
	}
	notifySettings, err := h.notifySettingsForPeer(r.Ctx, r.UserID, store.PeerTypeChannel, channelID, scope)
	if err != nil {
		h.log.Error("get full channel notify settings", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	full := &tg.ChannelFull{
		ID:             snapshot.Channel.ID,
		About:          snapshot.Channel.About,
		ChatPhoto:      &tg.PhotoEmpty{},
		NotifySettings: notifySettings,
	}
	availableReactions, err := chatAvailableReactionsToTL(snapshot.AvailableReactions)
	if err != nil {
		h.log.Error("get full channel available reactions", "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	full.SetAvailableReactions(availableReactions)
	if member && snapshot.CurrentPhoto != nil {
		full.ChatPhoto = h.photoToTL(*snapshot.CurrentPhoto)
	}
	full.SetTTLPeriod(snapshot.Channel.TTLPeriod)
	if pinnedMessageID := snapshot.Channel.PinnedMessageID; pinnedMessageID != nil {
		full.SetPinnedMsgID(int(*pinnedMessageID))
	}
	full.SetParticipantsCount(int(snapshot.ParticipantsCount))
	canViewParticipants := member && (snapshot.Channel.Megagroup || snapshot.Member.Role >= channelRoleAdmin)
	full.SetCanViewParticipants(canViewParticipants)
	full.SetHiddenPrehistory(snapshot.Channel.PreHistoryHidden)
	if member {
		full.Pts = snapshot.Pts
		full.ReadInboxMaxID = int(snapshot.ReadInboxMaxID)
		full.UnreadCount = snapshot.UnreadCount
		full.SetSlowmodeSeconds(int(snapshot.Channel.SlowmodeSeconds))
	}

	var users []tg.UserClass
	if member && snapshot.Member.Role >= channelRoleAdmin {
		full.SetAdminsCount(int(snapshot.AdminsCount))
		// ChannelFull uses one flag for both counts. This server does not retain
		// removed-participant history, so there is no independent kicked count.
		full.SetBannedCount(int(snapshot.BannedCount))
		if snapshot.HasInvite {
			inviteLink, err := h.channelInviteFragmentLink(snapshot.InviteHash)
			if err != nil {
				h.log.Error("encode channel invite snapshot link", "channel_id", channelID, "err", err)
				return nil, errInternal
			}
			full.SetExportedInvite(&tg.ChatInviteExported{
				Link:      inviteLink,
				AdminID:   snapshot.InviteCreatorID,
				Date:      int(snapshot.InviteDate.Unix()),
				Permanent: true,
			})
			users, err = h.loadUsers(r.Ctx, map[int64]bool{snapshot.InviteCreatorID: true}, r.UserID)
			if err != nil {
				h.log.Error("get full channel invite user", "channel_id", channelID, "err", err)
				return nil, errInternal
			}
		}
	}

	var chat tg.ChatClass
	if member {
		chat = h.channelToTL(snapshot.Channel, snapshot.Member, true, r.UserID)
		if channel, ok := chat.(*tg.Channel); ok && snapshot.Channel.Username != nil {
			channel.Username = *snapshot.Channel.Username
		}
	} else {
		chat = h.channelToTLPublic(snapshot.Channel, snapshot.ParticipantsCount, r.UserID)
	}
	return &tg.MessagesChatFull{
		FullChat: full,
		Chats:    []tg.ChatClass{chat},
		Users:    users,
	}, nil
}

// handleChannelReadHistory serves channels.readHistory. Read state is scoped
// to the authenticated member and does not emit an update or read receipt.
func (h *handlers) handleChannelReadHistory(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsReadHistoryRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	if req.MaxID < 0 {
		return nil, errMessageIDInvalid
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}
	if err := h.store.ReadChannelHistory(r.Ctx, channelID, r.UserID, int64(req.MaxID)); errors.Is(err, store.ErrNotMember) {
		return nil, errPeerIDInvalid
	} else if errors.Is(err, store.ErrMessageInvalid) {
		return nil, errMessageIDInvalid
	} else if err != nil {
		h.log.Error("read channel history", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	return &tg.BoolTrue{}, nil
}

// handleChannelReadMessageContents acknowledges a current member's request.
// The server has no per-content read or mention state, so message IDs are
// intentionally ignored and this method emits no update or notification.
func (h *handlers) handleChannelReadMessageContents(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsReadMessageContentsRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	if len(req.ID) > maxChannelReadMessageContentsIDs {
		return nil, errLimitInvalid
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}
	member, found, err := h.store.ChannelMemberOf(r.Ctx, channelID, r.UserID)
	if err != nil {
		h.log.Error("read channel message contents", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	if !found || member.Banned(time.Now()) {
		return nil, errPeerIDInvalid
	}
	return &tg.BoolTrue{}, nil
}

// handleToggleSlowMode serves channels.toggleSlowMode. The store checks current
// admin authority and writes the interval under LockChannel, serializing the save
// with concurrent demotions without touching committed post markers.
func (h *handlers) handleToggleSlowMode(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsToggleSlowModeRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	seconds, valid := slowModeSecondsValue(req.Seconds)
	if !valid {
		return nil, errSecondsInvalid
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}
	_, changed, err := h.store.SetChannelSlowMode(r.Ctx, channelID, r.UserID, seconds)
	if errors.Is(err, store.ErrNotMember) {
		return nil, errPeerIDInvalid
	}
	if err != nil {
		h.log.Error("toggle channel slow mode", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	if !changed {
		return nil, errChatNotModified
	}
	return &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: channelID}},
		Date:    int(time.Now().Unix()),
	}, nil
}

// handleTogglePreHistoryHidden serves channels.togglePreHistoryHidden. The
// store serializes this visibility boundary with admissions and returns the
// updated channel from the same transaction.
func (h *handlers) handleTogglePreHistoryHidden(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsTogglePreHistoryHiddenRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}
	channel, member, changed, err := h.store.SetChannelPreHistoryHidden(r.Ctx, channelID, r.UserID, req.Enabled)
	switch {
	case errors.Is(err, store.ErrNotMember):
		return nil, errPeerIDInvalid
	case errors.Is(err, store.ErrChatAdminRequired):
		return nil, errChatAdminRequired
	case errors.Is(err, store.ErrChatLinkExists):
		return nil, errChatLinkExists
	case err != nil:
		h.log.Error("toggle channel prehistory visibility", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	if !changed {
		return nil, errChatNotModified
	}
	return &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: channelID}},
		Chats:   []tg.ChatClass{h.channelToTL(channel, member, true, r.UserID)},
		Date:    int(time.Now().Unix()),
	}, nil
}

// handleToggleSignatures serves channels.toggleSignatures. The store checks
// broadcast kind and current change_info authority in its transaction.
func (h *handlers) handleToggleSignatures(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsToggleSignaturesRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	if req.ProfilesEnabled {
		return nil, errMethodNotImpl
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}
	channel, member, err := h.store.SetChannelSignatures(r.Ctx, channelID, r.UserID, req.SignaturesEnabled)
	switch {
	case errors.Is(err, store.ErrNotMember):
		return nil, errPeerIDInvalid
	case errors.Is(err, store.ErrChatAdminRequired):
		return nil, errChatAdminRequired
	case err != nil:
		h.log.Error("toggle channel signatures", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	updatedChannel := h.channelToTL(channel, member, true, r.UserID)
	return &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: channelID}},
		Chats:   []tg.ChatClass{updatedChannel},
		Date:    int(time.Now().Unix()),
	}, nil
}

// handleGetChannels serves channels.getChannels. Rendering goes through
// loadChannels with the caller as viewer, which is the whole authorization
// boundary: a non-member or banned caller gets tg.ChannelForbidden and never a
// title, and an id with no channel row is dropped rather than distinguished.
func (h *handlers) handleGetChannels(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsGetChannelsRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	if len(req.ID) > maxGetChannels {
		return nil, errUsersTooMuch
	}
	ids := make(map[int64]bool, len(req.ID))
	for _, c := range req.ID {
		id, err := h.inputChannelID(c, r.UserID)
		if err != nil {
			return nil, err
		}
		ids[id] = true
	}

	chats, err := h.loadChannels(r.Ctx, ids, r.UserID)
	if err != nil {
		h.log.Error("get channels", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	return &tg.MessagesChats{Chats: chats}, nil
}

// handleInviteToChannel serves channels.inviteToChannel. Direct admission is
// restricted to creator/admin callers by the store transaction; all peer hashes
// are checked here against the requester's own view before any write.
func (h *handlers) handleInviteToChannel(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsInviteToChannelRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	if len(req.Users) > maxChannelInviteTargets {
		return nil, errUsersTooMuch
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}

	targetIDs := make([]int64, len(req.Users))
	for i, input := range req.Users {
		if _, ok := input.(*tg.InputUser); !ok {
			return nil, errPeerIDInvalid
		}
		targetID, err := h.inputUserID(input, r.UserID)
		if err != nil {
			return nil, err
		}
		target, found, err := h.store.UserByID(r.Ctx, targetID)
		if err != nil {
			h.log.Error("invite channel target", "user_id", r.UserID, "err", err)
			return nil, errInternal
		}
		if !found || target.IsDeleted() {
			return nil, errPeerIDInvalid
		}
		if target.Kind == store.UserKindBot {
			return nil, errBotGroupsBlocked
		}
		targetIDs[i] = targetID
	}
	added, err := h.store.AddChannelMembersWithRateLimit(
		r.Ctx, channelID, r.UserID, targetIDs, callerRateLimitForRequest(r, h.rateLimitAddChatUser),
	)
	if rateLimited, ok := errors.AsType[*store.RateLimitedError](err); ok {
		h.recordRateLimitDenial(rateLimited.Surface)
		return nil, FloodWaitError(int(rateLimited.Wait / time.Second))
	}
	if errors.Is(err, store.ErrNotMember) {
		return nil, errPeerIDInvalid
	}
	if err != nil {
		h.log.Error("invite channel members", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	h.notifyChannelMemberships(r.Ctx, channelID, added)

	chats, err := h.loadChannels(r.Ctx, map[int64]bool{channelID: true}, r.UserID)
	if err != nil {
		h.log.Error("invite channel render", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	return &tg.MessagesInvitedUsers{
		Updates: &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: channelID}},
			Chats:   chats,
			Date:    int(time.Now().Unix()),
		},
		MissingInvitees: []tg.MissingInvitee{},
	}, nil
}

// handleLeaveChannel serves channels.leaveChannel.
//
// The creator may leave, which the store already permits. M7 has no ownership
// transfer, so a channel whose creator left keeps its remaining admins and all
// of its content and simply has no creator — a deliberate acceptance, not an
// oversight: refusing would strand the creator in every channel they ever made.
func (h *handlers) handleLeaveChannel(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsLeaveChannelRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	id, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}
	// JoinChannelByInvite (internal/store/channels.go:281) admits any account that
	// has none, so without this check leave-then-rejoin is a ban reset for anyone
	// still holding the invite hash. It is the same errPeerIDInvalid a non-member
	// gets, so it tells a banned caller nothing new: loadChannels already renders
	// them channelForbidden, which is what a stranger sees too.
	//
	// The check and the delete are two statements, so a ban landing between them
	// still slips through. Closing that means the store's delete carrying the ban
	// predicate in its WHERE clause, which is a store change and belongs with the
	// editBanned ticket that introduces the only writer of banned_until — M7 has
	// no RPC that sets a ban, so today nothing races this.
	member, found, err := h.store.ChannelMemberOf(r.Ctx, id, r.UserID)
	if err != nil {
		h.log.Error("leave channel membership", "channel_id", id, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	if !found || member.Banned(time.Now()) {
		return nil, errPeerIDInvalid
	}

	left, err := h.store.LeaveChannel(r.Ctx, id, r.UserID)
	if err != nil {
		h.log.Error("leave channel", "channel_id", id, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	// No participant row and no channel at all are one error on purpose, the way
	// the chat path collapses them (internal/api/chatusers.go:35): a
	// distinguishable not-found answers "does this channel exist" for every id a
	// caller can name, and the id is never what admits anyone.
	if !left {
		return nil, errPeerIDInvalid
	}
	h.notifyChannelRemoval(r.Ctx, r.UserID, id)

	// Rendered after the delete, so the caller is no longer a member and this is
	// tg.ChannelForbidden — the client's signal to drop the channel's metadata.
	chats, err := h.loadChannels(r.Ctx, map[int64]bool{id: true}, r.UserID)
	if err != nil {
		h.log.Error("leave channel render", "channel_id", id, "err", err)
		return nil, errInternal
	}
	return &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: id}},
		Chats:   chats,
	}, nil
}

// handleDeleteChannel removes a channel from every participant's account and
// revokes its admission paths. Content cleanup runs later in resumable batches;
// the store commit already makes every read unauthorized.
func (h *handlers) handleDeleteChannel(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsDeleteChannelRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}
	memberIDs, err := h.store.DeleteChannel(r.Ctx, channelID, r.UserID)
	switch {
	case errors.Is(err, store.ErrChannelCreatorRequired):
		return nil, errChatAdminRequired
	case errors.Is(err, store.ErrNotMember):
		return nil, errPeerIDInvalid
	case err != nil:
		h.log.Error("delete channel", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	for _, memberID := range memberIDs {
		h.notifyChannelRemoval(r.Ctx, memberID, channelID)
	}

	chats, err := h.loadChannels(r.Ctx, map[int64]bool{channelID: true}, r.UserID)
	if err != nil {
		h.log.Error("delete channel render", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	return &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: channelID}},
		Chats:   chats,
		Date:    int(time.Now().Unix()),
	}, nil
}

// maxChannelMessagesPerCall caps the ids one channels.getMessages may name, so
// a single call cannot ask the server to hydrate an unbounded batch.
const maxChannelMessagesPerCall = 100

// requireChannelMember is the read gate for a client-supplied channel id: the
// caller must hold a participant row that is not banned as of now. An unknown
// channel, a channel the caller never joined and a banned member all report
// errPeerIDInvalid, so the error cannot be read as an answer to "does this
// channel exist", and a ban is not merely cosmetic.
//
// Unlike the post path, whose authoritative check lives inside the store's
// write transaction under the channel_state row lock, a read has no write to
// order against: this check and the read that follows are the whole of it.
func (h *handlers) requireChannelMember(ctx context.Context, channelID, userID int64) (store.ChannelMember, error) {
	member, found, err := h.store.ChannelMemberOf(ctx, channelID, userID)
	if err != nil {
		h.log.Error("channel membership", "channel_id", channelID, "user_id", userID, "err", err)
		return store.ChannelMember{}, errInternal
	}
	if !found || member.Banned(time.Now()) {
		return store.ChannelMember{}, errPeerIDInvalid
	}
	return member, nil
}

// sendChannelMessage posts to a channel and returns the poster-side Updates.
//
// There is no membership or post-rights check here on purpose, and it is the
// same reasoning handleEditChatTitle records for chats: the store re-checks
// both inside its own transaction under the channel_state row lock, and that is
// the authorization boundary. A check here would run in a different transaction
// and the gap between the two is exactly what a member banned mid-call would
// ride. store.ErrNotMember covers "not a member", "banned", "may not post in a
// broadcast" and "no such channel" alike, and all four must stay one wire error
// so channel ids are not enumerable.
func (h *handlers) sendChannelMessage(r *mtproto.Request, channelID int64, req *tg.MessagesSendMessageRequest, replyToMsgID int64, entities []store.PollDescriptionEntity) (bin.Encoder, error) {
	// Check for a transport retry before the rate limit.
	if req.RandomID != 0 {
		existing, pts, duplicate, err := h.store.ChannelTextMessageRetryAs(r.Ctx, channelID, r.UserID, req.RandomID)
		if errors.Is(err, store.ErrNotMember) {
			return nil, errPeerIDInvalid
		}
		if errors.Is(err, store.ErrRandomIDDuplicate) {
			return nil, errRandomIDDuplicate
		}
		if err != nil {
			h.log.Error("channel text retry", "user_id", r.UserID, "channel_id", channelID, "err", err)
			return nil, errInternal
		}
		if duplicate {
			broadcast, kindErr := h.channelIsBroadcast(r.Ctx, channelID)
			if kindErr != nil {
				h.log.Error("load channel kind for retry", "user_id", r.UserID, "channel_id", channelID, "err", kindErr)
				return nil, errInternal
			}
			// Retry: return the stored post, at the pts it occupies, without
			// rate-limiting. Never the channel's current pts — see
			// store.ErrPtsUnknown for what a subscriber loses to that.
			channels, err := h.loadChannels(r.Ctx, map[int64]bool{channelID: true}, r.UserID)
			if err != nil {
				h.log.Error("load channels on retry", "err", err)
				return nil, errInternal
			}
			users, err := h.loadUsers(r.Ctx, map[int64]bool{r.UserID: true}, r.UserID)
			if err != nil {
				h.log.Error("load users on retry", "err", err)
				return nil, errInternal
			}
			message, err := h.channelMessageToTL(existing, r.UserID, nil, broadcast, h.dcID)
			if err != nil {
				h.log.Error("render channel retry message", "channel_id", channelID, "local_id", existing.LocalID, "err", err)
				return nil, errInternal
			}
			if err = h.loadPostReactions(r.Ctx, channelID, r.UserID, !broadcast, message); err != nil {
				h.log.Error("load channel retry reactions", "channel_id", channelID, "local_id", existing.LocalID, "err", err)
				return nil, errInternal
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateMessageID{ID: int(existing.LocalID), RandomID: req.RandomID},
					&tg.UpdateNewChannelMessage{Message: message, Pts: pts, PtsCount: 1},
				},
				Users: users,
				Chats: channels,
				Date:  int(existing.Date.Unix()),
			}, nil
		}
	}
	if err := h.validateCustomEmojiDocumentReferences(r.UserID, entities); err != nil {
		return nil, err
	}

	// Rate limit: new message, consume a token.
	if err := h.checkRateLimit(r, "message_send", h.rateLimitMessageSend); err != nil {
		return nil, err
	}
	demoGeneralChat, err := h.checkDemoGeneralChatMessages(r, channelID, []string{req.Message}, 1, errMessageTooLong)
	if err != nil {
		return nil, err
	}
	var rateLimitCharges []store.RateLimitCharge
	if demoGeneralChat {
		rateLimitCharges = h.demoGeneralChatRateLimitCharges(r, []string{req.Message}, 1)
	}

	// PostChannelMessageAs, never PostChannelMessage: the latter is the
	// unchecked primitive and trusts its caller to have decided post rights.
	msg, pts, dup, err := h.store.PostChannelMessageAsWithEntities(r.Ctx, channelID, r.UserID, req.Message, req.RandomID, nil, replyToMsgID, entities, replyQuote(req.ReplyTo), rateLimitCharges...)
	if slowModeWait, ok := errors.AsType[*store.SlowModeWaitError](err); ok {
		return nil, rpcErr(420, slowModeWait.Error())
	}
	if mapped, ok := h.demoGeneralChatRateLimitError(r, err); ok {
		return nil, mapped
	}
	if errors.Is(err, store.ErrChatWriteForbidden) {
		return nil, errChatWriteForbidden
	}
	if errors.Is(err, store.ErrNotMember) {
		return nil, errPeerIDInvalid
	}
	if errors.Is(err, store.ErrMediaInvalid) {
		return nil, errInputRequestInvalid
	}
	if errors.Is(err, store.ErrMessageInvalid) {
		return nil, errMessageIDInvalid
	}
	if errors.Is(err, store.ErrQuoteTextInvalid) {
		return nil, errQuoteTextInvalid
	}
	if errors.Is(err, store.ErrRandomIDDuplicate) {
		return nil, errRandomIDDuplicate
	}
	if err != nil {
		h.log.Error("send channel message", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	// Only notify when the post is new. A duplicate means another caller
	// already committed the same random_id and fired the notify.
	if !dup {
		h.notifyChannelPost(r.Ctx, channelID, pts)
	}
	commitSentDraft(r, !dup)
	broadcast, kindErr := h.channelIsBroadcast(r.Ctx, channelID)
	if kindErr != nil {
		h.log.Error("load channel kind for send", "user_id", r.UserID, "channel_id", channelID, "err", kindErr)
		return nil, errInternal
	}

	channels, err := h.loadChannels(r.Ctx, map[int64]bool{channelID: true}, r.UserID)
	if err != nil {
		h.log.Error("send channel message channels", "err", err)
		return nil, errInternal
	}
	users, err := h.loadUsers(r.Ctx, map[int64]bool{r.UserID: true}, r.UserID)
	if err != nil {
		h.log.Error("send channel message users", "err", err)
		return nil, errInternal
	}
	message, err := h.channelMessageToTL(msg, r.UserID, nil, broadcast, h.dcID)
	if err != nil {
		h.log.Error("render channel message", "channel_id", channelID, "local_id", msg.LocalID, "err", err)
		return nil, errInternal
	}
	if dup {
		if err = h.loadPostReactions(r.Ctx, channelID, r.UserID, !broadcast, message); err != nil {
			h.log.Error("load channel message reactions", "channel_id", channelID, "local_id", msg.LocalID, "err", err)
			return nil, errInternal
		}
	}
	return &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateMessageID{ID: int(msg.LocalID), RandomID: req.RandomID},
			// sendMessage never carries media, so the post has no file to hydrate.
			&tg.UpdateNewChannelMessage{Message: message, Pts: pts, PtsCount: 1},
		},
		Chats: channels,
		Users: users,
		Date:  int(msg.Date.Unix()),
	}, nil
}

// handleGetChannelDifference serves updates.getChannelDifference.
//
// ponytail: channelDifferenceTooLong is not implemented. Nothing trims
// channel_events, so no pts can fall off the log yet and the too-long path
// would be unreachable code. It rides with the event-log GC decision in
// ROADMAP.md under "Known deferrals & tech debt", in the
// "message_events GC + updates.differenceTooLong" item.
func (h *handlers) handleGetChannelDifference(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.UpdatesGetChannelDifferenceRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}
	return rereadOnce(func() (bin.Encoder, error) {
		return h.channelDifference(r, channelID, &req)
	})
}

// channelDifference answers updates.getChannelDifference for a member or, with
// no participant row, for a reader of a public channel.
func (h *handlers) channelDifference(r *mtproto.Request, channelID int64, req *tg.UpdatesGetChannelDifferenceRequest) (bin.Encoder, error) {
	// Clamp req.Limit into [1, maxDiffEvents].
	limit := max(1, min(req.Limit, maxDiffEvents))

	// The membership, the pts, the events and their posts come from one
	// snapshot, so nothing written after access ends reaches this reply.
	//
	// A client that previewed the channel keeps that history and its pts when it
	// joins, so a member with no history floor continues from the pts it sends,
	// even one below join_pts. Without a pts, or with a floor, the difference
	// starts at join_pts at the earliest (G5 cost control). This is NOT a
	// confidentiality control: getHistory serves the full history to such a
	// member, and the floor filters events whatever the starting pts.
	var fromPts int
	// One instant for the read and the refusal: a ban expiring between two
	// would move the reader's pts past events that were never read.
	now := time.Now()
	read, err := h.store.ReadChannelUpdates(r.Ctx, channelID, []int64{r.UserID}, now,
		func(members []store.ChannelMember, _ int) (int, int) {
			fromPts = req.Pts
			if req.Pts <= 0 || members[0].AvailableMinID > 0 {
				fromPts = max(req.Pts, members[0].JoinPts)
			}
			return fromPts, limit + 1
		})
	if err != nil {
		h.log.Error("channel difference snapshot", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	members, currentPts := read.Members, read.Pts
	if len(members) == 0 {
		return h.publicChannelDifference(r, channelID, req)
	}
	if len(members) != 1 || members[0].UserID != r.UserID || members[0].Banned(now) {
		return nil, errPeerIDInvalid
	}
	member := members[0]
	if h.channelDifferenceAfterSnapshotHook != nil {
		h.channelDifferenceAfterSnapshotHook()
	}

	// Client pts above server's current pts: clamp to empty (same as
	// handleGetDifference for the per-account stream).
	if fromPts >= currentPts {
		empty := &tg.UpdatesChannelDifferenceEmpty{Pts: currentPts, Final: true}
		setDefaultChannelDifferenceTimeout(empty)
		return empty, nil
	}

	broadcast, err := h.channelIsBroadcast(r.Ctx, channelID)
	if err != nil {
		h.log.Error("load channel kind for difference", "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	b, err := h.buildChannelUpdates(r.Ctx, channelID, r.UserID, read.Log, limit, currentPts, broadcast, member.AvailableMinID)
	if err != nil {
		h.log.Error("channel difference build", "channel_id", channelID, "err", err)
		return nil, errInternal
	}

	return channelDifferenceResponse(b), nil
}

// channelDifferenceResponse shapes one hydrated batch as the reply to
// updates.getChannelDifference.
func channelDifferenceResponse(b channelBatch) bin.Encoder {
	// Channel differences carry posts in NewMessages and edits/read markers in
	// OtherUpdates. Poll closure is a durable edit event in the same pts stream.
	var newMessages []tg.MessageClass
	var otherUpdates []tg.UpdateClass
	for _, u := range b.ups {
		if nuc, ok := u.(*tg.UpdateNewChannelMessage); ok {
			newMessages = append(newMessages, nuc.Message)
		} else {
			otherUpdates = append(otherUpdates, u)
		}
	}

	if b.more {
		difference := &tg.UpdatesChannelDifference{
			Final:        false,
			Pts:          b.currentPts,
			NewMessages:  newMessages,
			OtherUpdates: otherUpdates,
			Chats:        b.chats,
			Users:        b.users,
		}
		setDefaultChannelDifferenceTimeout(difference)
		return difference
	}
	if len(b.ups) == 0 {
		empty := &tg.UpdatesChannelDifferenceEmpty{Pts: b.currentPts, Final: true}
		setDefaultChannelDifferenceTimeout(empty)
		return empty
	}
	difference := &tg.UpdatesChannelDifference{
		Final:        true,
		Pts:          b.currentPts,
		NewMessages:  newMessages,
		OtherUpdates: otherUpdates,
		Chats:        b.chats,
		Users:        b.users,
	}
	setDefaultChannelDifferenceTimeout(difference)
	return difference
}

func setDefaultChannelDifferenceTimeout(response bin.Encoder) {
	switch difference := response.(type) {
	case *tg.UpdatesChannelDifferenceEmpty:
		difference.SetTimeout(defaultChannelDifferenceTimeout)
	case *tg.UpdatesChannelDifferenceTooLong:
		difference.SetTimeout(defaultChannelDifferenceTimeout)
	case *tg.UpdatesChannelDifference:
		difference.SetTimeout(defaultChannelDifferenceTimeout)
	}
}

// handleGetChannelMessages serves channels.getMessages: the named posts of one
// channel, for a caller who is currently an unbanned member of it.
func (h *handlers) handleGetChannelMessages(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsGetMessagesRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}
	return rereadOnce(func() (bin.Encoder, error) {
		return h.channelMessagesByID(r, channelID, req.ID)
	})
}

// channelMessagesByID answers channels.getMessages for a member or a reader of
// a public channel.
func (h *handlers) channelMessagesByID(r *mtproto.Request, channelID int64, ids []tg.InputMessageClass) (bin.Encoder, error) {
	public, err := h.channelReadAccess(r.Ctx, channelID, r.UserID)
	if err != nil {
		return nil, err
	}
	if len(ids) > maxChannelMessagesPerCall {
		ids = ids[:maxChannelMessagesPerCall]
	}
	localIDs := make([]int64, 0, len(ids))
	for _, id := range ids {
		v, ok := id.(*tg.InputMessageID)
		if !ok {
			// The other input-message forms name a message by reply or by pinned
			// position, neither of which M7 resolves.
			return nil, errMessageIDInvalid
		}
		localIDs = append(localIDs, int64(v.ID))
	}

	if public {
		return h.publicChannelMessages(r, channelID, localIDs)
	}
	found, err := h.store.ChannelMessagesForMemberIncludingTombstones(r.Ctx, channelID, r.UserID, localIDs)
	if err != nil {
		h.log.Error("channel messages", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	if len(found) == 0 {
		// The query answers a membership lost since the check above with no rows;
		// that is a refusal, not an empty result.
		if _, err = h.requireChannelMember(r.Ctx, channelID, r.UserID); err != nil {
			return nil, err
		}
	}
	// Preserve the caller's order and drop ids with no row, the way the wire
	// expects: a client asks for what it is missing and gets back what exists.
	msgs := make([]store.ChannelMessage, 0, len(localIDs))
	for _, id := range localIDs {
		if m, ok := found[id]; ok {
			msgs = append(msgs, m)
		}
	}
	return h.channelMessages(r, channelID, msgs)
}

// handleDeleteChannelMessages serves channels.deleteMessages. The membership
// read is a cheap precheck; DeleteChannelMessages rechecks role and membership
// under the ordered transaction locks before changing any post.
func (h *handlers) handleDeleteChannelMessages(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsDeleteMessagesRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	if len(req.ID) == 0 {
		return nil, errMessageIDInvalid
	}
	if len(req.ID) > maxChannelDeleteMessages {
		return nil, errLimitInvalid
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}
	if _, err = h.requireChannelMember(r.Ctx, channelID, r.UserID); err != nil {
		return nil, err
	}
	if err = h.checkRateLimitCost(r, "message_send", h.rateLimitMessageSend, len(req.ID)); err != nil {
		return nil, err
	}
	localIDs := make([]int64, 0, len(req.ID))
	for _, id := range req.ID {
		if id > 0 {
			localIDs = append(localIDs, int64(id))
		}
	}

	pts, count, err := h.store.DeleteChannelMessages(r.Ctx, channelID, r.UserID, localIDs)
	switch {
	case errors.Is(err, store.ErrNotMember):
		return nil, errPeerIDInvalid
	case errors.Is(err, store.ErrChannelMessageDeleteForbidden):
		return nil, errMessageDeleteForbidden
	case err != nil:
		h.log.Error("delete channel messages", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	if count > 0 {
		// The deletions take count consecutive pts ending at pts.
		h.notifyChannelPost(r.Ctx, channelID, pts-count+1)
	}
	return &tg.MessagesAffectedMessages{Pts: pts, PtsCount: count}, nil
}

// handleExportMessageLink returns an address only for a message that the
// caller can currently read through channels.getMessages. The store checks the
// caller's membership, ban state and history floor with the post read.
func (h *handlers) handleExportMessageLink(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsExportMessageLinkRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}
	if _, err := h.requireChannelMember(r.Ctx, channelID, r.UserID); err != nil {
		return nil, err
	}
	if req.ID <= 0 {
		return nil, errPeerIDInvalid
	}

	messages, err := h.store.ChannelMessagesForMemberIncludingTombstones(r.Ctx, channelID, r.UserID, []int64{int64(req.ID)})
	if err != nil {
		h.log.Error("export channel message link", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	message, found := messages[int64(req.ID)]
	if !found || message.Deleted {
		return nil, errPeerIDInvalid
	}

	channel, found, err := h.store.ChannelByID(r.Ctx, channelID)
	if err != nil {
		h.log.Error("export channel message link channel", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	if !found {
		return nil, errPeerIDInvalid
	}

	target := fragmentlink.Link{
		Type:      fragmentlink.TypePrivateChannelMessage,
		ChannelID: uint64(channelID), //nolint:gosec // G115: requireChannelMember verified a persisted positive ID.
		MessageID: uint64(req.ID),
	}
	if channel.Username != nil && *channel.Username != "" {
		target.Type = fragmentlink.TypePublicMessage
		target.Username = *channel.Username
		target.ChannelID = 0
	}
	link, err := h.fragmentLink(target)
	if err != nil {
		h.log.Error("encode exported message link", "channel_id", channelID, "message_id", req.ID, "err", err)
		return nil, errInternal
	}
	return &tg.ExportedMessageLink{Link: link}, nil
}

// channelHistory renders one page of a channel's history. The store reads the
// caller's active participant row and history floor in each page and count query.
func (h *handlers) channelHistory(r *mtproto.Request, channelID int64, req *tg.MessagesGetHistoryRequest, limit int) (bin.Encoder, error) {
	msgs, count, err := h.store.ChannelHistoryWithOffset(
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
	if errors.Is(err, store.ErrNotMember) {
		return nil, errPeerIDInvalid
	}
	if err != nil {
		h.log.Error("channel history", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	return h.channelMessagesWithCount(r, channelID, msgs, count)
}

// channelSearch renders one page of keyword matches above the caller's history
// floor. The store rechecks membership, ban state and floor with the post read.
func (h *handlers) channelSearch(r *mtproto.Request, channelID int64, query string, offsetID int64, limit int) (bin.Encoder, error) {
	msgs, err := h.store.SearchChannelPosts(r.Ctx, r.UserID, channelID, query, offsetID, limit)
	if err != nil {
		h.log.Error("channel search", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	return h.channelMessages(r, channelID, msgs)
}

// channelPinnedSearch serves the active pinned post after the caller's channel
// membership has been checked. The store query rechecks the participant row in
// the same statement that reads the shared post.
func (h *handlers) channelPinnedSearch(r *mtproto.Request, channelID int64, query string, offsetID int64, limit int) (bin.Encoder, error) {
	msgs, err := h.store.SearchPinnedChannelPost(r.Ctx, r.UserID, channelID, query, offsetID, limit)
	if err != nil {
		h.log.Error("channel pinned search", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	return h.channelMessages(r, channelID, msgs)
}

// channelMessages renders a batch of one channel's posts into the wire reply
// every channel read path returns. It is messages.channelMessages and not
// messages.messagesSlice: a client needs the channel's pts to know where the
// batch sits in that channel's own update stream.
func (h *handlers) channelMessages(r *mtproto.Request, channelID int64, msgs []store.ChannelMessage) (bin.Encoder, error) {
	return h.channelMessagesWithCount(r, channelID, msgs, len(msgs))
}

func (h *handlers) channelMessagesWithCount(
	r *mtproto.Request,
	channelID int64,
	msgs []store.ChannelMessage,
	count int,
) (bin.Encoder, error) {
	return h.channelMessagesWithCountAndCaller(r, channelID, msgs, count, true)
}

func (h *handlers) channelRepliesWithCount(
	r *mtproto.Request,
	channelID int64,
	msgs []store.ChannelMessage,
	count int,
) (bin.Encoder, error) {
	return h.channelMessagesWithCountAndCaller(r, channelID, msgs, count, false)
}

func (h *handlers) channelMessagesWithCountAndCaller(
	r *mtproto.Request,
	channelID int64,
	msgs []store.ChannelMessage,
	count int,
	includeCaller bool,
) (bin.Encoder, error) {
	broadcast, err := h.channelIsBroadcast(r.Ctx, channelID)
	if err != nil {
		h.log.Error("load channel kind for messages", "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	if err := h.attachChannelPollViews(r.Ctx, r.UserID, channelID, msgs); err != nil {
		h.log.Error("channel poll messages", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	files, err := h.loadChannelFiles(r.Ctx, msgs)
	if err != nil {
		h.log.Error("channel messages files", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	reactionIDs := make([]int64, 0, len(msgs))
	for _, m := range msgs {
		if !m.Deleted && m.Action == store.ChannelMessageActionNone {
			reactionIDs = append(reactionIDs, m.LocalID)
		}
	}
	channelReactions := map[int64][]store.ChannelReactionCount{}
	if len(reactionIDs) > 0 {
		channelReactions, err = h.store.ChannelMessageReactionsByMessageIDs(r.Ctx, channelID, r.UserID, reactionIDs)
		if err != nil {
			h.log.Error("channel message reactions", "user_id", r.UserID, "channel_id", channelID, "err", err)
			return nil, errInternal
		}
	}
	// A page has as many authors as the channel has posters, so the user list is
	// collected off the batch itself. getReplies includes only authors of returned
	// replies; channel history also includes the caller as before.
	authors := make(map[int64]bool, len(msgs)+1)
	if includeCaller {
		authors[r.UserID] = true
	}
	tlMsgs, err := h.channelMessageListToTL(r.UserID, msgs, files, channelReactions, broadcast, !broadcast)
	if err != nil {
		h.log.Error("render channel history message", "user_id", r.UserID, "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	fwdUsers := make(map[int64]bool)
	channelRefs := map[int64]bool{channelID: true}
	for _, m := range msgs {
		addChannelForwardRefs(m, fwdUsers, channelRefs)
		if !broadcast && !m.Deleted {
			authors[m.FromID] = true
		}
	}

	pts, err := h.store.ChannelState(r.Ctx, channelID)
	if err != nil {
		h.log.Error("channel messages pts", "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	var users []tg.UserClass
	if includeCaller {
		users, err = h.channelHistoryUsers(r.Ctx, authors, r.UserID)
	} else {
		users, err = h.loadUsers(r.Ctx, authors, r.UserID)
	}
	if err != nil {
		h.log.Error("channel messages users", "err", err)
		return nil, errInternal
	}
	users, err = h.appendForwardUsers(r.Ctx, users, fwdUsers, r.UserID)
	if err != nil {
		h.log.Error("channel messages forward users", "err", err)
		return nil, errInternal
	}
	channels, err := h.loadChannels(r.Ctx, channelRefs, r.UserID)
	if err != nil {
		h.log.Error("channel messages channels", "err", err)
		return nil, errInternal
	}
	return &tg.MessagesChannelMessages{
		Pts:      pts,
		Count:    count,
		Messages: tlMsgs,
		Chats:    channels,
		Users:    users,
	}, nil
}

func (h *handlers) channelHistoryUsers(ctx context.Context, ids map[int64]bool, viewerID int64) ([]tg.UserClass, error) {
	userIDs := make([]int64, 0, len(ids))
	for id := range ids {
		userIDs = append(userIDs, id)
	}
	users, err := h.store.ChannelHistoryUsersForViewer(ctx, viewerID, userIDs)
	if err != nil {
		return nil, err
	}

	result := make([]tg.UserClass, 0, len(users))
	for _, pageUser := range users {
		if pageUser.User.ID != viewerID && !pageUser.Entitled {
			result = append(result, &tg.UserEmpty{ID: pageUser.User.ID})
			continue
		}
		result = append(result, h.userToTL(
			pageUser.User,
			viewerID,
			pageUser.User.ID == viewerID,
			pageUser.Contact,
			pageUser.Visibility,
		))
	}
	if err := h.attachUserListPhotos(ctx, viewerID, result); err != nil {
		return nil, err
	}
	return result, nil
}

// legacyInviteLinkPrefix is accepted only when revoking links issued before
// public links used the configured origin.
const legacyInviteLinkPrefix = "https://t.me/+"

// revokeExportedChatInviteTypeID is the constructor id of
// messages.revokeExportedChatInvite (0x13db322c). gotd v0.161.0 does not
// generate this type, so the handler decodes the two fields (peer, hash)
// directly from the buffer.
const revokeExportedChatInviteTypeID = 0x13db322c

// The configured link prefix is at most 262 bytes; leave generous headroom for
// generated v1 and legacy links while bounding string conversion and parsing.
const maxRevokeExportedChatInviteInputBytes = 4096

// revokeExportedChatInviteRequest carries the decoded request for
// messages.revokeExportedChatInvite.
type revokeExportedChatInviteRequest struct {
	Peer        tg.InputPeerClass
	Hash        []byte
	HashTooLong bool
}

func (r *revokeExportedChatInviteRequest) Decode(b *bin.Buffer) error {
	if err := b.ConsumeID(revokeExportedChatInviteTypeID); err != nil {
		return err
	}
	peer, err := tg.DecodeInputPeer(b)
	if err != nil {
		return err
	}
	r.Peer = peer
	hash, tooLong, err := decodeRevokeExportedChatInviteHash(b)
	if err != nil {
		return err
	}
	r.Hash = hash
	r.HashTooLong = tooLong
	return nil
}

func decodeRevokeExportedChatInviteHash(b *bin.Buffer) ([]byte, bool, error) {
	data := b.Buf
	if len(data) == 0 {
		return nil, false, io.ErrUnexpectedEOF
	}
	headerLength := 1
	length := int(data[0])
	if data[0] == 254 {
		headerLength = 4
		if len(data) < headerLength {
			return nil, false, io.ErrUnexpectedEOF
		}
		length = int(data[1]) | int(data[2])<<8 | int(data[3])<<16
	} else if length > 253 {
		if len(data) < length+1 {
			return nil, false, io.ErrUnexpectedEOF
		}
		return nil, false, &bin.InvalidLengthError{Length: length, Where: "string"}
	}

	valueLength := headerLength + length
	encodedLength := (valueLength + 3) &^ 3
	if len(data) < encodedLength {
		return nil, false, io.ErrUnexpectedEOF
	}
	b.Skip(encodedLength)
	if length > maxRevokeExportedChatInviteInputBytes {
		return nil, true, nil
	}
	return data[headerLength:valueLength], false, nil
}

// handleExportChatInvite serves messages.exportChatInvite for a channel.
//
// Every rejection returns errPeerIDInvalid: no channel row, no participant row,
// role 0, or a live ban. They are ONE error deliberately: a distinguishable
// "not a member" would confirm to any account that a channel with that id
// exists, and the invite hash is the only thing standing between an account and
// admission.
//
// Role 1 is the floor because an invite is a bearer credential for the whole
// channel: a role-0 member able to mint one would put every member in charge of
// the channel's admission boundary.
//
// Every call mints a NEW hash and no call retires an old one: M7 has no
// revocation, so an admin exporting twice has permanently issued two independent
// bearer credentials to the channel and can withdraw neither. That fan-out is
// unbounded and is not closed by returning the existing invite instead —
// revocation is what closes it, and it is out of M7 scope. Until then, every
// hash an admin has ever exported admits forever.
//
// req.ExpireDate, req.UsageLimit, req.RequestNeeded, req.LegacyRevokePermanent
// and req.Title are accepted and IGNORED. M7 stores none of them, so the invite
// this returns never expires, has no usage limit and needs no approval — the
// reply says so with Permanent. Accepting and ignoring is the posture M6 took
// for fwd_limit; it is stated here because a silently-dropped expiry is the kind
// of thing a reader assumes works.
func (h *handlers) handleExportChatInvite(r *mtproto.Request) (bin.Encoder, error) {
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	var req tg.MessagesExportChatInviteRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	peerType, channelID, err := h.inputPeer(req.Peer, r.UserID)
	if err != nil {
		return nil, err
	}
	// Chats keep having no invites in M7, and a user peer never had any.
	if peerType != store.PeerTypeChannel {
		return nil, errPeerIDInvalid
	}

	member, found, err := h.store.ChannelMemberOf(r.Ctx, channelID, r.UserID)
	if err != nil {
		h.log.Error("export chat invite membership", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	if !found || member.Role < 1 || member.Banned(time.Now()) {
		return nil, errPeerIDInvalid
	}

	hash, err := h.store.CreateChannelInvite(r.Ctx, channelID, r.UserID)
	if err != nil {
		if errors.Is(err, store.ErrNotMember) {
			return nil, errPeerIDInvalid
		}
		h.log.Error("export chat invite create", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	link, err := h.channelInviteFragmentLink(hash)
	if err != nil {
		h.log.Error("encode exported chat invite link", "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	return &tg.ChatInviteExported{
		Link:      link,
		AdminID:   r.UserID,
		Date:      int(time.Now().Unix()),
		Permanent: true,
	}, nil
}

// handleGetExportedChatInvites authorizes an administrator read but returns no
// invite data. The admin filter is deliberately ignored: it cannot cause user
// lookup or widen the caller's access.
func (h *handlers) handleGetExportedChatInvites(r *mtproto.Request) (bin.Encoder, error) {
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	var req tg.MessagesGetExportedChatInvitesRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	peerType, peerID, err := h.inputPeer(req.Peer, r.UserID)
	if err != nil {
		return nil, err
	}
	switch peerType {
	case store.PeerTypeChat:
		member, err := h.store.IsMember(r.Ctx, peerID, r.UserID)
		if err != nil {
			h.log.Error("get exported chat invites membership", "chat_id", peerID, "user_id", r.UserID, "err", err)
			return nil, errInternal
		}
		if !member {
			return nil, errPeerIDInvalid
		}
		chat, found, err := h.store.ChatByID(r.Ctx, peerID)
		if err != nil {
			h.log.Error("get exported chat invites chat", "chat_id", peerID, "err", err)
			return nil, errInternal
		}
		if !found {
			return nil, errPeerIDInvalid
		}
		if chat.CreatorID != r.UserID {
			participants, err := h.store.Participants(r.Ctx, peerID)
			if err != nil {
				h.log.Error("get exported chat invites participants", "chat_id", peerID, "err", err)
				return nil, errInternal
			}
			admin := false
			for _, participant := range participants {
				if participant.UserID == r.UserID {
					admin = participant.Admin
					break
				}
			}
			if !admin {
				return nil, errChatAdminRequired
			}
		}
	case store.PeerTypeChannel:
		member, found, err := h.store.ChannelMemberOf(r.Ctx, peerID, r.UserID)
		if err != nil {
			h.log.Error("get exported chat invites channel membership", "channel_id", peerID, "user_id", r.UserID, "err", err)
			return nil, errPeerIDInvalid
		}
		if !found || member.Banned(time.Now()) {
			return nil, errPeerIDInvalid
		}
		if member.Role < 1 {
			return nil, errChatAdminRequired
		}
	default:
		return nil, errPeerIDInvalid
	}
	return &tg.MessagesExportedChatInvites{
		Count:   0,
		Invites: []tg.ExportedChatInviteClass{},
		Users:   []tg.UserClass{},
	}, nil
}

// handleRevokeExportedChatInvite serves messages.revokeExportedChatInvite.
// gotd v0.161.0 does not generate this request type, so the handler decodes
// it manually (peer, hash) and registers the constructor id directly.
//
// Authorization failures return errPeerIDInvalid: no channel row, no participant
// row, role 0, or a live ban. Unknown hashes and links with unrecognized origins
// revoke nothing and still return success, so invite existence is not disclosed.
//
// Role 1 is the floor for the same reason export requires it: a role-0 member
// able to revoke would be able to confirm which hashes belong to the channel.
//
// Revoke is idempotent: a second revoke of the same hash is a no-op. The store
// writes nothing new and returns success.
func (h *handlers) handleRevokeExportedChatInvite(r *mtproto.Request) (bin.Encoder, error) {
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	var req revokeExportedChatInviteRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	peerType, channelID, err := h.inputPeer(req.Peer, r.UserID)
	if err != nil {
		return nil, err
	}
	if peerType != store.PeerTypeChannel {
		return nil, errPeerIDInvalid
	}

	member, found, err := h.store.ChannelMemberOf(r.Ctx, channelID, r.UserID)
	if err != nil {
		h.log.Error("revoke exported chat invite membership", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	if !found || member.Role < 1 || member.Banned(time.Now()) {
		return nil, errPeerIDInvalid
	}
	if req.HashTooLong {
		return &tg.BoolTrue{}, nil
	}

	hash := string(req.Hash)
	if fragmentHash, ok := h.channelInviteHashFromLink(hash); ok {
		hash = fragmentHash
	} else {
		// Other origins remain part of the hash and cannot revoke an invite.
		prefixes := append([]string{h.cfg.MeURLPrefix}, h.previousPublicLinkPrefixes...)
		prefixes = append(prefixes, strings.TrimSuffix(legacyInviteLinkPrefix, "+"))
		for _, prefix := range prefixes {
			if prefix != "" {
				if configuredHash, ok := strings.CutPrefix(hash, prefix+"+"); ok {
					hash = configuredHash
					break
				}
			}
		}
	}

	if err = h.store.RevokeChannelInvite(r.Ctx, hash, channelID); err != nil {
		h.log.Error("revoke exported chat invite", "channel_id", channelID, "err", err)
		return nil, errInternal
	}

	return &tg.BoolTrue{}, nil
}

// channelMemberUpdate is the reply both membership-editing RPCs return: the
// channel as the CALLER may now see it, plus the two accounts involved. No
// service message and no pts move — M7 writes no channel service messages, and
// a role or ban change is not a post.
func (h *handlers) channelMemberUpdate(r *mtproto.Request, channelID, targetID int64) (bin.Encoder, error) {
	chats, err := h.loadChannels(r.Ctx, map[int64]bool{channelID: true}, r.UserID)
	if err != nil {
		h.log.Error("channel member update channels", "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	users, err := h.loadUsers(r.Ctx, map[int64]bool{r.UserID: true, targetID: true}, r.UserID)
	if err != nil {
		h.log.Error("channel member update users", "channel_id", channelID, "err", err)
		return nil, errInternal
	}
	return &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: channelID}},
		Chats:   chats,
		Users:   users,
		Date:    int(time.Now().Unix()),
	}, nil
}

// channelRoleUnchanged reports whether the store.ErrNotMember SetChannelRole
// just returned was only "the target already holds this role".
//
// SetChannelRole is deliberately not idempotent: G3 lists two transitions and a
// no-op is not one of them, so it fails closed with the same error a rights
// rejection returns. MTProto clients retry, and a retried promotion that has
// already committed must not come back as PEER_ID_INVALID. This re-read is the
// ONE thing the handler is allowed to decide about the rule set, and it decides
// nothing the caller could not already see: it converts a failure into a
// success only when the caller is an unbanned creator — the one role the store
// would have let through — and the target already sits at the requested role.
// A caller who is not that gets the identical error either way.
func (h *handlers) channelRoleUnchanged(
	ctx context.Context, channelID, callerID, targetID int64, role int, changeInfo bool,
) (bool, error) {
	caller, found, err := h.store.ChannelMemberOf(ctx, channelID, callerID)
	if err != nil {
		return false, err
	}
	if !found || caller.Role != channelRoleCreator || caller.Banned(time.Now()) {
		return false, nil
	}
	target, found, err := h.store.ChannelMemberOf(ctx, channelID, targetID)
	if err != nil {
		return false, err
	}
	return found && target.Role == role && target.AdminChangeInfo == changeInfo, nil
}

// handleEditAdmin serves channels.editAdmin.
//
// There is no rights check here on purpose, the same reasoning
// handleEditChatTitle records for chats: the store re-checks caller and target
// inside its own transaction under the channels row lock, and that is the
// authorization boundary. A copy of the rule set here would run in a different
// transaction, and the gap between the two is exactly what a concurrent
// demotion would ride.
//
// req.AdminRights is still collapsed to the coarse role for existing channel
// operations. ChangeInfo is also retained because channel title and description
// edits must distinguish admins who hold that right. req.Rank remains ignored.
//
// store.ErrNotMember is the only mapping, and every rejection it covers — not a
// member, not the creator, target is the creator, target has no row, self as
// target, no such channel — returns the identical errPeerIDInvalid. A
// distinguishable "you may not do that" would confirm both that the channel
// exists and what the target's role is.
func (h *handlers) handleEditAdmin(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsEditAdminRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}
	targetID, err := h.inputUserID(req.UserID, r.UserID)
	if err != nil {
		return nil, err
	}

	role := channelRoleMember
	if !req.AdminRights.Zero() {
		role = channelRoleAdmin
	}

	changeInfo := role == channelRoleAdmin && req.AdminRights.ChangeInfo
	err = h.store.SetChannelRoleWithRights(r.Ctx, channelID, r.UserID, targetID, role, changeInfo)
	if errors.Is(err, store.ErrNotMember) {
		unchanged, rerr := h.channelRoleUnchanged(r.Ctx, channelID, r.UserID, targetID, role, changeInfo)
		if rerr != nil {
			h.log.Error("edit admin recheck", "channel_id", channelID, "user_id", r.UserID, "err", rerr)
			return nil, errInternal
		}
		if !unchanged {
			return nil, errPeerIDInvalid
		}
	} else if err != nil {
		h.log.Error("edit admin", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	return h.channelMemberUpdate(r, channelID, targetID)
}

// handleEditBanned serves channels.editBanned. It is the same thin shape as
// handleEditAdmin and for the same reason: the store owns the rule set.
//
// ViewMessages is the only flag M7 reads. Set, it is a ban; an until_date of 0
// means forever and anything else is that instant. The ZERO value — and only
// the zero value — is the unban.
//
// A rights struct that revokes something other than ViewMessages is rejected
// rather than ignored. M7 has no partial restriction to store, so ignoring the
// flags would land such a request on the unban path: a caller tightening a
// restriction on a currently-banned member would clear that member's ban and be
// told the edit applied, which is the write moving opposite to the request.
//
// An until_date already in the past is rejected instead of written. It would
// otherwise commit a ban that ChannelMember.Banned reports as already lapsed,
// so the caller would be told a member was banned who is not.
func (h *handlers) handleEditBanned(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsEditBannedRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}
	// Only a user may be banned. A chat or channel peer here names no
	// participant row.
	targetID, err := h.peerUserID(req.Participant, r.UserID)
	if err != nil {
		return nil, err
	}

	// Decided on the client's own rights struct, before any channel or
	// participant row is read — the same ordering errUntilDateInvalid keeps
	// below. It is reachable without any channel existing, so it is not a
	// distinguishable outcome an attacker can play off errPeerIDInvalid, and the
	// post-read collapse to that one error is untouched.
	if !req.BannedRights.ViewMessages && !req.BannedRights.Zero() {
		return nil, errBannedRightsInvalid
	}

	var (
		until   *time.Time
		forever bool
	)
	if req.BannedRights.ViewMessages {
		if req.BannedRights.UntilDate == 0 {
			forever = true
		} else {
			ts := time.Unix(int64(req.BannedRights.UntilDate), 0)
			if !ts.After(time.Now()) {
				return nil, errUntilDateInvalid
			}
			until = &ts
		}
	}

	// A repeated ban and an unban of an unbanned member both succeed here, so
	// unlike editAdmin this needs no retry re-read.
	err = h.store.SetChannelBan(r.Ctx, channelID, r.UserID, targetID, until, forever)
	if errors.Is(err, store.ErrNotMember) {
		return nil, errPeerIDInvalid
	}
	if err != nil {
		h.log.Error("edit banned", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	if req.BannedRights.ViewMessages {
		h.notifyChannelRemoval(r.Ctx, targetID, channelID)
	}
	return h.channelMemberUpdate(r, channelID, targetID)
}

// handleCheckChatInvite serves messages.checkChatInvite. It writes nothing: the
// hash is looked up, the caller's membership is read, and that is all.
//
// The hash is the only input. Every failure — unknown hash, an invite whose
// channel is gone, a malformed hash — returns errPeerIDInvalid, the same value
// export and import return. 128 bits of entropy only buys an unwalkable invite
// space if failures inside it are indistinguishable from one another.
func (h *handlers) handleCheckChatInvite(r *mtproto.Request) (bin.Encoder, error) {
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	var req tg.MessagesCheckChatInviteRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}

	ch, err := h.store.ChannelByInvite(r.Ctx, req.Hash)
	switch {
	case errors.Is(err, store.ErrInviteInvalid):
		return nil, errPeerIDInvalid
	case err != nil:
		h.log.Error("check chat invite lookup", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	snapshots, err := h.store.ChannelsForViewer(r.Ctx, []int64{ch.ID}, r.UserID)
	if err != nil {
		h.log.Error("check chat invite viewer snapshot", "channel_id", ch.ID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	if len(snapshots) == 0 {
		return nil, errPeerIDInvalid
	}
	snapshot := snapshots[0]
	ch = snapshot.Channel
	if snapshot.HasMember {
		// A banned member holds a participant row, so it is still "already" — but
		// the channel it gets back is the forbidden form, the same answer
		// loadChannels gives. A ban that still served the live title would be
		// cosmetic.
		return &tg.ChatInviteAlready{Chat: h.channelToTL(ch, snapshot.Member, !snapshot.Member.Banned(time.Now()), r.UserID)}, nil
	}
	// No participants and no photo: M7 stores neither, and a preview naming who
	// is inside a private channel would give away more than the title does.
	return &tg.ChatInvite{
		Title:     ch.Title,
		About:     ch.About,
		Photo:     &tg.PhotoEmpty{},
		Channel:   true,
		Broadcast: !ch.Megagroup,
		Megagroup: ch.Megagroup,
	}, nil
}

// handleImportChatInvite serves messages.importChatInvite: the only way an
// account acquires a channel participant row.
//
// store.ErrInviteInvalid maps to errPeerIDInvalid, byte-identical to what export
// and check return, so the invite space stays unprobeable. The two cap errors
// may be distinct from it and from each other — reaching either needs a hash the
// caller already holds, so neither says anything about whether an invite exists.
//
// No NOTIFY is emitted and no pts moves: joining is not a channel event, and the
// joiner's join_pts was set inside the store's transaction under the channel's
// state row lock.
func (h *handlers) handleImportChatInvite(r *mtproto.Request) (bin.Encoder, error) {
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	var req tg.MessagesImportChatInviteRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}

	ch, member, err := h.store.JoinChannelByInvite(r.Ctx, req.Hash, r.UserID)
	switch {
	case errors.Is(err, store.ErrInviteInvalid):
		return nil, errPeerIDInvalid
	case errors.Is(err, store.ErrChannelFull):
		return nil, errUsersTooMuch
	case errors.Is(err, store.ErrTooManyChannels):
		return nil, errChannelsTooMuch
	case err != nil:
		h.log.Error("import chat invite join", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	users, err := h.loadUsers(r.Ctx, map[int64]bool{r.UserID: true}, r.UserID)
	if err != nil {
		h.log.Error("import chat invite render users", "channel_id", ch.ID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	// gotd v0.161.0 maps messages.importChatInvite to MessagesChatInviteJoinResultClass
	// (type id 0x445663a7), NOT bare Updates (0x74ae4240). Returning bare Updates would
	// cause the client to fail decoding with an unexpected type id error.
	return &tg.MessagesChatInviteJoinResultOk{
		Updates: &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
			Users:   users,
			// A re-join by a banned member returns that member's untouched row, and
			// it must not hand back metadata the ban revoked.
			Chats: []tg.ChatClass{h.channelToTL(ch, member, !member.Banned(time.Now()), r.UserID)},
			Date:  int(time.Now().Unix()),
		},
	}, nil
}

// handleJoinChannel serves channels.joinChannel: join a public channel by
// username. The caller first resolves the channel via contacts.resolveUsername,
// which returns the channel's access_hash. They then call channels.joinChannel
// with that peer.
//
// The access_hash is an addressing guard, not an admission credential. The
// admission decision is the re-read of channels.username IS NOT NULL inside
// the store's transaction. A wrong access_hash is caught by inputChannelID
// before the store is reached.
//
// Every rejection — private channel, unknown channel, banned caller — returns
// errPeerIDInvalid. A distinguishable rejection turns the refusal into an
// existence oracle for every id an attacker can name.
func (h *handlers) handleJoinChannel(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsJoinChannelRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}

	ch, member, err := h.store.JoinChannelByUsername(r.Ctx, channelID, r.UserID)
	switch {
	case errors.Is(err, store.ErrNotMember):
		return nil, errPeerIDInvalid
	case errors.Is(err, store.ErrChannelFull):
		return nil, errUsersTooMuch
	case errors.Is(err, store.ErrTooManyChannels):
		return nil, errChannelsTooMuch
	case err != nil:
		h.log.Error("join channel", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	users, err := h.loadUsers(r.Ctx, map[int64]bool{r.UserID: true}, r.UserID)
	if err != nil {
		h.log.Error("join channel render users", "channel_id", ch.ID, "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	// A re-join by a banned member returns that member's untouched row, and
	// it must not hand back metadata the ban revoked.
	//
	// Wrap in MessagesChatInviteJoinResultOk so the gotd client can decode the
	// response: ChannelsJoinChannel expects MessagesChatInviteJoinResultClass,
	// not bare Updates.
	return &tg.MessagesChatInviteJoinResultOk{
		Updates: &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
			Users:   users,
			Chats:   []tg.ChatClass{h.channelToTL(ch, member, !member.Banned(time.Now()), r.UserID)},
			Date:    int(time.Now().Unix()),
		},
	}, nil
}

// handleEditChannelUsername serves channels.updateUsername. An authenticated
// channel admin sets or clears the channel's public username. An empty string
// clears the current username. A non-empty string must pass validation
// (length, character set, first char, blocklist) before the store is consulted.
//
// Non-members get errPeerIDInvalid (same as every other channel read/write).
// Members who are not admins get errChatAdminRequired. The store re-checks both
// inside its own transaction under the channels row lock, so the handler-level
// check is an optimisation — it keeps a clearly-unauthorized caller from taking
// a row lock and holding it while waiting.
//
// Validation errors (bad format, reserved handle) are errUsernameInvalid.
// Username already taken is errUsernameOccupied.
// Rate limit exceeded is errUsernameFloodWait.
func (h *handlers) handleEditChannelUsername(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsUpdateUsernameRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	channelID, err := h.inputChannelID(req.Channel, r.UserID)
	if err != nil {
		return nil, err
	}

	username := req.Username
	// Non-empty usernames must pass validation before any DB access.
	if username != "" {
		if !validateUsername(username) {
			return nil, errUsernameInvalid
		}
		if isReservedUsername(username) {
			return nil, errUsernameInvalid
		}
	}

	// Check membership and admin rights before the store transaction.
	member, err := h.requireChannelMember(r.Ctx, channelID, r.UserID)
	if err != nil {
		return nil, err
	}
	if member.Role < 1 {
		return nil, errChatAdminRequired
	}
	if username != "" {
		if err := h.checkDemoGeneralHandleClaim(r.Ctx, r.UserID, username); err != nil {
			return nil, err
		}
		if err := h.checkUsernameClaimQuota(r, username); err != nil {
			return nil, err
		}
	}

	if err := h.store.EditChannelUsername(r.Ctx, channelID, r.UserID, username); err != nil {
		switch {
		case errors.Is(err, store.ErrChatAdminRequired):
			return nil, errChatAdminRequired
		case errors.Is(err, store.ErrNotMember):
			// Store re-check failed (demotion/ban between handler check and
			// transaction). Same wire error as the handler-level check.
			return nil, errPeerIDInvalid
		case errors.Is(err, store.ErrUsernameOccupied):
			return nil, errUsernameOccupied
		case errors.Is(err, store.ErrUsernameFloodWait):
			return nil, errUsernameFloodWait
		default:
			h.log.Error("edit channel username", "channel_id", channelID, "user_id", r.UserID, "err", err)
			return nil, errInternal
		}
	}
	return &tg.BoolTrue{}, nil
}

// handleCheckChannelUsername reports whether a valid username is available.
// InputChannelEmpty is used while creating a channel; a concrete channel may
// only be checked by one of its non-banned admins. Every authorized, valid
// check consumes the shared username lookup budget before the namespace lookup.
func (h *handlers) handleCheckChannelUsername(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsCheckUsernameRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	if !validateUsername(req.Username) || isReservedUsername(req.Username) {
		return nil, errUsernameInvalid
	}
	username := strings.ToLower(req.Username)

	switch req.Channel.(type) {
	case *tg.InputChannelEmpty:
		// A signed-in account may check a name before it has created a channel.
	case *tg.InputChannel:
		channelID, err := h.inputChannelID(req.Channel, r.UserID)
		if err != nil {
			return nil, err
		}
		member, err := h.requireChannelMember(r.Ctx, channelID, r.UserID)
		if err != nil {
			return nil, err
		}
		if member.Role < 1 {
			return nil, errChatAdminRequired
		}
	default:
		return nil, errPeerIDInvalid
	}

	if err := h.checkAndChargeUsernameLookup(r, username); err != nil {
		if errors.Is(err, store.ErrUsernameLookupQuotaExceeded) {
			return nil, errUsernameLookupFloodWait
		}
		h.log.Error("check channel username: quota", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	occupied, err := h.store.UsernameHandleTaken(r.Ctx, username)
	if err != nil {
		h.log.Error("check channel username: lookup", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	if occupied {
		return &tg.BoolFalse{}, nil
	}
	return &tg.BoolTrue{}, nil
}

// handleGetAdminedPublicChannels returns the caller's own public channels where
// they remain a non-banned admin or creator. Store filtering is caller-scoped;
// each returned peer is rendered with the caller's access hash.
func (h *handlers) handleGetAdminedPublicChannels(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ChannelsGetAdminedPublicChannelsRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}

	admined, err := h.store.AdminedPublicChannels(r.Ctx, r.UserID)
	if err != nil {
		h.log.Error("get administered public channels", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	chats := make([]tg.ChatClass, len(admined))
	for i, entry := range admined {
		chats[i] = h.channelToTL(entry.Channel, store.ChannelMember{
			UserID:          r.UserID,
			Role:            entry.Role,
			AdminChangeInfo: entry.AdminChangeInfo,
		}, true, r.UserID)
	}
	return &tg.MessagesChats{Chats: chats}, nil
}
