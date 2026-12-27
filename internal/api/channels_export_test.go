package api

import (
	"context"
	"log/slog"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

// CreateChannelForTest encodes req and invokes handleCreateChannel for the caller.
func CreateChannelForTest(s *store.Store, userID int64, req *tg.ChannelsCreateChannelRequest) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	return testHandlers(s).handleCreateChannel(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// CreateChannelForTestWithLimits encodes req and invokes handleCreateChannel with a
// custom create channel rate limit config.
func CreateChannelForTestWithLimits(s *store.Store, userID int64, rateLimit store.RateLimitConfig, req *tg.ChannelsCreateChannelRequest) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	h := testHandlers(s)
	h.rateLimitCreateChannel = rateLimit
	return h.handleCreateChannel(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// GetChannelsForTest encodes req and invokes handleGetChannels for the caller.
func GetChannelsForTest(s *store.Store, userID int64, req *tg.ChannelsGetChannelsRequest) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	return testHandlers(s).handleGetChannels(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// GetAdminedPublicChannelsForTest invokes handleGetAdminedPublicChannels for
// the caller.
func GetAdminedPublicChannelsForTest(s *store.Store, userID int64) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := (&tg.ChannelsGetAdminedPublicChannelsRequest{}).Encode(&buf); err != nil {
		return nil, err
	}
	return testHandlers(s).handleGetAdminedPublicChannels(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// JoinChannelForTest encodes req and invokes handleJoinChannel for the caller.
func JoinChannelForTest(s *store.Store, userID int64, req *tg.ChannelsJoinChannelRequest) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	return testHandlers(s).handleJoinChannel(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// GetChannelParticipantsForTest encodes req and invokes handleGetParticipants.
func GetChannelParticipantsForTest(s *store.Store, userID int64, req *tg.ChannelsGetParticipantsRequest) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	return testHandlers(s).handleGetParticipants(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// GetChannelParticipantForTest encodes req and invokes handleGetParticipant.
func GetChannelParticipantForTest(s *store.Store, userID int64, req *tg.ChannelsGetParticipantRequest) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	return testHandlers(s).handleGetParticipant(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// TogglePreHistoryHiddenForTest encodes req and invokes handleTogglePreHistoryHidden.
func TogglePreHistoryHiddenForTest(s *store.Store, userID int64, req *tg.ChannelsTogglePreHistoryHiddenRequest) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	return testHandlers(s).handleTogglePreHistoryHidden(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// LeaveChannelForTest encodes req and invokes handleLeaveChannel for the caller.
func LeaveChannelForTest(s *store.Store, userID int64, req *tg.ChannelsLeaveChannelRequest) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	return testHandlers(s).handleLeaveChannel(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// ExportChatInviteForTest encodes req and invokes handleExportChatInvite for the caller.
func ExportChatInviteForTest(s *store.Store, userID int64, req *tg.MessagesExportChatInviteRequest, linkPrefixes ...string) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	return testHandlers(s, linkPrefixes...).handleExportChatInvite(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// ExportChatInviteWithFragmentLinkHostForTest encodes req and invokes the
// channel invite handler with an explicit v1 link host.
func ExportChatInviteWithFragmentLinkHostForTest(s *store.Store, userID int64, req *tg.MessagesExportChatInviteRequest, linkPrefix, fragmentLinkHost string) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	h := testHandlers(s, linkPrefix)
	h.fragmentLinkHost = fragmentLinkHost
	return h.handleExportChatInvite(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// CheckChatInviteForTest encodes req and invokes handleCheckChatInvite for the caller.
func CheckChatInviteForTest(s *store.Store, userID int64, req *tg.MessagesCheckChatInviteRequest, linkPrefixes ...string) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	return testHandlers(s, linkPrefixes...).handleCheckChatInvite(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// ImportChatInviteForTest encodes req and invokes handleImportChatInvite for the caller.
func ImportChatInviteForTest(s *store.Store, userID int64, req *tg.MessagesImportChatInviteRequest, linkPrefixes ...string) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	return testHandlers(s, linkPrefixes...).handleImportChatInvite(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// EditAdminForTest encodes req and invokes handleEditAdmin for the caller.
func EditAdminForTest(s *store.Store, userID int64, req *tg.ChannelsEditAdminRequest) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	return testHandlers(s).handleEditAdmin(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// EditBannedForTest encodes req and invokes handleEditBanned for the caller.
func EditBannedForTest(s *store.Store, userID int64, req *tg.ChannelsEditBannedRequest) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	return testHandlers(s).handleEditBanned(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// InviteToChannelForTest encodes req and invokes handleInviteToChannel.
func InviteToChannelForTest(s *store.Store, userID int64, req *tg.ChannelsInviteToChannelRequest) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	return testHandlers(s).handleInviteToChannel(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// InviteToChannelForTestWithLimits invokes handleInviteToChannel with the
// account's add-user budget set to rateLimit.
func InviteToChannelForTestWithLimits(s *store.Store, userID int64, rateLimit store.RateLimitConfig, req *tg.ChannelsInviteToChannelRequest) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	h := testHandlers(s)
	h.rateLimitAddChatUser = rateLimit
	return h.handleInviteToChannel(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// InviteToChannelForTestWithLimitsAndMetrics invokes handleInviteToChannel with
// a custom add-user budget and denial recorder.
func InviteToChannelForTestWithLimitsAndMetrics(
	s *store.Store, metrics *store.NotificationMetrics, userID int64,
	rateLimit store.RateLimitConfig, req *tg.ChannelsInviteToChannelRequest,
) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	h := testHandlers(s)
	h.rateLimitAddChatUser = rateLimit
	h.rateLimitMetrics = metrics
	return h.handleInviteToChannel(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// GetChannelDifferenceForTest encodes req and invokes handleGetChannelDifference
// for the caller.
func GetChannelDifferenceForTest(s *store.Store, userID int64, req *tg.UpdatesGetChannelDifferenceRequest) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	return testHandlers(s).handleGetChannelDifference(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// GetChannelDifferenceForTestWithAfterSnapshotHook pauses after membership
// and the event ceiling are read together.
func GetChannelDifferenceForTestWithAfterSnapshotHook(
	s *store.Store,
	userID int64,
	req *tg.UpdatesGetChannelDifferenceRequest,
	hook func(),
) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	h := testHandlers(s)
	h.channelDifferenceAfterSnapshotHook = hook
	return h.handleGetChannelDifference(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// EditMessageForTestWithAfterCommitHook pauses a channel edit after it commits
// and before its reply is built.
func EditMessageForTestWithAfterCommitHook(
	ctx context.Context,
	s *store.Store,
	userID int64,
	req *tg.MessagesEditMessageRequest,
	hook func(),
) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	h := testHandlers(s)
	h.channelEditAfterCommitHook = hook
	return h.handleEditMessage(&mtproto.Request{Ctx: ctx, UserID: userID, Buf: &buf})
}

// BuildChannelUpdatesForTest renders the next channel update batch the live
// push path builds for a member.
func BuildChannelUpdatesForTest(s *store.Store, userID, channelID int64, fromPts, limit int) (bin.Encoder, error) {
	h := testHandlers(s)
	ctx := context.Background()
	broadcast, err := h.channelIsBroadcast(ctx, channelID)
	if err != nil {
		return nil, err
	}
	read, err := s.ReadChannelUpdates(ctx, channelID, []int64{userID}, time.Now(),
		func([]store.ChannelMember, int) (int, int) { return fromPts, limit + 1 })
	if err != nil {
		return nil, err
	}
	if len(read.Members) == 0 {
		return nil, store.ErrNotMember
	}
	batch, err := h.buildChannelUpdates(ctx, channelID, userID, read.Log, limit, read.Pts, broadcast, read.Members[0].AvailableMinID)
	if err != nil {
		return nil, err
	}
	return &tg.Updates{Updates: batch.ups, Users: batch.users, Chats: batch.chats}, nil
}

// RevokeExportedChatInviteForTest invokes handleRevokeExportedChatInvite for the caller.
func RevokeExportedChatInviteForTest(s *store.Store, userID, channelID int64, hash string, linkPrefixes ...string) (bin.Encoder, error) {
	return revokeExportedChatInviteForTest(testHandlers(s, linkPrefixes...), userID, channelID, hash)
}

// RevokeExportedChatInviteWithFragmentLinkHostForTest invokes the revoke
// handler with an explicit v1 link host.
func RevokeExportedChatInviteWithFragmentLinkHostForTest(s *store.Store, userID, channelID int64, hash, linkPrefix, fragmentLinkHost string) (bin.Encoder, error) {
	h := testHandlers(s, linkPrefix)
	h.fragmentLinkHost = fragmentLinkHost
	return revokeExportedChatInviteForTest(h, userID, channelID, hash)
}

// RevokeExportedChatInviteWithLoggerForTest invokes the revoke handler with a
// test logger so failures can be checked for credential disclosure.
func RevokeExportedChatInviteWithLoggerForTest(s *store.Store, userID, channelID int64, hash string, logger *slog.Logger, linkPrefixes ...string) (bin.Encoder, error) {
	h := testHandlers(s, linkPrefixes...)
	h.log = logger
	return revokeExportedChatInviteForTest(h, userID, channelID, hash)
}

func revokeExportedChatInviteForTest(h *handlers, userID, channelID int64, hash string) (bin.Encoder, error) {
	var buf bin.Buffer
	buf.PutID(revokeExportedChatInviteTypeID)
	peer := &tg.InputPeerChannel{ChannelID: channelID, AccessHash: DeriveChannelHash(userID, channelID)}
	if err := peer.Encode(&buf); err != nil {
		return nil, err
	}
	buf.PutString(hash)
	return h.handleRevokeExportedChatInvite(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}

// MaxGetChannels exposes the getChannels input cap to the api_test package.
const MaxGetChannels = maxGetChannels

// EditChannelUsernameForTest encodes req and invokes handleEditChannelUsername for the caller.
func EditChannelUsernameForTest(s *store.Store, userID int64, req *tg.ChannelsUpdateUsernameRequest) (bin.Encoder, error) {
	return editChannelUsernameForTest(s, userID, req, false)
}

// EditChannelUsernameForTestWithDemoGeneralChat invokes the handler with the
// demo General handle reservation enabled.
func EditChannelUsernameForTestWithDemoGeneralChat(s *store.Store, userID int64, req *tg.ChannelsUpdateUsernameRequest) (bin.Encoder, error) {
	return editChannelUsernameForTest(s, userID, req, true)
}

func editChannelUsernameForTest(s *store.Store, userID int64, req *tg.ChannelsUpdateUsernameRequest, demoGeneralChat bool) (bin.Encoder, error) {
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	h := testHandlers(s)
	h.demoGeneralChatEnabled = demoGeneralChat
	return h.handleEditChannelUsername(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
}
