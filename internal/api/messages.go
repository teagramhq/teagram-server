package api

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

const (
	defaultHistoryLimit  = 20
	maxHistoryLimit      = 100
	maxTypingActionBytes = 5000

	defaultDialogsLimit = 20
	maxDialogsLimit     = 100

	// maxSearchQueryLen bounds user-supplied search text before it reaches a
	// backing query. A query past this cap is rejected with errMessageTooLong.
	// 500 matches Telegram's own cap on fulltext search terms.
	maxSearchQueryLen = 500

	// maxForwardMessagesPerCall bounds the source messages one forward may name.
	// It keeps the transaction's fan-out work proportional to a bounded request.
	maxForwardMessagesPerCall = 100
)

var defaultSetTypingRateLimit = store.RateLimitConfig{Limit: 60, Window: time.Minute}

// notify emits the cross-replica update nudge for userID (best-effort).
func (h *handlers) notify(ctx context.Context, userID int64) {
	notifyCtx, cancel := senderNotifyContext(ctx)
	defer cancel()
	h.notifyWithContext(notifyCtx, userID)
}

func (h *handlers) notifyWithContext(ctx context.Context, userID int64) {
	if err := h.store.Notify(ctx, store.ChannelUpdates, strconv.FormatInt(userID, 10)); err != nil {
		h.log.Error("notify updates", "user_id", userID, "err", err)
	}
}

// notifyUsers shares one detached notification budget across a post-commit
// fan-out.
func (h *handlers) notifyUsers(ctx context.Context, userIDs []int64) {
	notifyCtx, cancel := senderNotifyContext(ctx)
	defer cancel()
	for _, userID := range userIDs {
		h.notifyWithContext(notifyCtx, userID)
	}
}

// notifyOwners notifies every owner in a post-commit fan-out. skipUserID is
// zero when no owner should be skipped.
func (h *handlers) notifyOwners(ctx context.Context, perOwner map[int64]int, skipUserID int64) {
	notifyCtx, cancel := senderNotifyContext(ctx)
	defer cancel()
	for userID := range perOwner {
		if skipUserID != 0 && userID == skipUserID {
			continue
		}
		h.notifyWithContext(notifyCtx, userID)
	}
}

// notifyChannelMemberships asks every replica to push each invited user's own
// view of a channel after the admission transaction commits.
func (h *handlers) notifyChannelMemberships(ctx context.Context, channelID int64, userIDs []int64) {
	notifyChannelMembershipFanout(ctx, channelID, userIDs, h.notifyChannelMembershipWithContext)
}

func notifyChannelMembershipFanout(
	ctx context.Context,
	channelID int64,
	userIDs []int64,
	notify func(context.Context, int64, int64),
) {
	if len(userIDs) == 0 {
		return
	}
	notifyCtx, cancel := senderNotifyContext(ctx)
	defer cancel()
	for _, userID := range userIDs {
		notify(notifyCtx, userID, channelID)
	}
}

func (h *handlers) notifyChannelMembershipWithContext(ctx context.Context, userID, channelID int64) {
	if err := h.store.Notify(ctx, store.ChannelUpdates, store.ChannelMembershipPayload(userID, channelID)); err != nil {
		h.log.Error("notify channel membership", "user_id", userID, "channel_id", channelID, "err", err)
	}
}

// notifyChannelRemoval asks every replica to refresh the removed user's view
// of the channel after the membership mutation commits.
func (h *handlers) notifyChannelRemoval(ctx context.Context, userID, channelID int64) {
	notifyCtx, cancel := senderNotifyContext(ctx)
	defer cancel()
	if err := h.store.Notify(notifyCtx, store.ChannelUpdates, store.ChannelRemovalPayload(userID, channelID)); err != nil {
		h.log.Error("notify channel removal", "user_id", userID, "channel_id", channelID, "err", err)
	}
}

// notifySend records which authenticated key receives the sender's new-message
// update in the sendMessage RPC result, so that key can skip only that live echo.
func (h *handlers) notifySend(ctx context.Context, userID, authKeyID int64, pts int) {
	if authKeyID == 0 || pts <= 0 {
		h.notifyWithContext(ctx, userID)
		return
	}
	payload := strconv.FormatInt(userID, 10) + "|" + strconv.FormatInt(authKeyID, 10) + "|" + strconv.Itoa(pts)
	if err := h.store.Notify(ctx, store.ChannelUpdates, payload); err != nil {
		h.log.Error("notify updates", "user_id", userID, "err", err)
	}
}

func senderNotifyContext(parent context.Context) (context.Context, context.CancelFunc) {
	return store.NotificationContext(parent)
}

func (h *handlers) notifySendAfterReply(r *mtproto.Request, pts int) {
	ctx, cancel := senderNotifyContext(r.Ctx)
	defer cancel()
	h.notifySend(ctx, r.UserID, mtproto.AuthKeyIDInt64(r.AuthKeyID), pts)
}

func (h *handlers) notifySendAfterFailure(r *mtproto.Request) {
	ctx, cancel := senderNotifyContext(r.Ctx)
	defer cancel()
	h.notifyWithContext(ctx, r.UserID)
}

type senderRPCAttempt struct {
	conn        *mtproto.Conn
	reservation mtproto.RPCUpdateReservation
}

func beginSenderRPC(c *mtproto.Conn, r *mtproto.Request) senderRPCAttempt {
	return beginSenderRPCAt(c, r, 0)
}

func beginSenderRPCAt(c *mtproto.Conn, r *mtproto.Request, pts int) senderRPCAttempt {
	if c == nil {
		return senderRPCAttempt{}
	}
	reservation, _ := c.BeginRPCUpdateAttempt(r.UserID, mtproto.AuthKeyIDInt64(r.AuthKeyID), pts)
	return senderRPCAttempt{conn: c, reservation: reservation}
}

func setSenderRPCPts(attempt senderRPCAttempt, pts int) {
	if attempt.conn != nil {
		attempt.conn.SetRPCUpdatePtsAttempt(attempt.reservation, pts)
	}
}

func clearSenderRPC(attempt senderRPCAttempt) {
	if attempt.conn != nil {
		attempt.conn.ClearRPCUpdateAttempt(attempt.reservation)
	}
}

func (h *handlers) clearSenderAndNotify(attempt senderRPCAttempt, r *mtproto.Request) {
	clearSenderRPC(attempt)
	h.notifySendAfterFailure(r)
}

func (h *handlers) clearSenderAfterStoreFailure(attempt senderRPCAttempt, r *mtproto.Request, cause error) {
	clearSenderRPC(attempt)
	if !errors.Is(cause, store.ErrOwnerStateExhausted) {
		h.notifySendAfterFailure(r)
	}
}

// retryReplyAfterSuccess restores the sender-keyed notification for a stored
// 1:1 retry. A retry can be the first request whose RPC result reaches the
// client after the original committed its message, so it needs the same
// post-reply push as a new send. Chat retries keep their existing fan-out
// notification behaviour and therefore do not return sender metadata here.
func (h *handlers) retryReplyAfterSuccess(attempt senderRPCAttempt, r *mtproto.Request, peerType store.PeerType, pts int) (*replyUpdate, func()) {
	if peerType != store.PeerTypeUser {
		return nil, nil
	}
	update := &replyUpdate{
		owner:   r.UserID,
		authKey: mtproto.AuthKeyIDInt64(r.AuthKeyID),
		pts:     pts,
		onFailure: func() {
			h.clearSenderAndNotify(attempt, r)
		},
	}
	afterReply := func() {
		h.notifySendAfterReply(r, pts)
	}
	return update, afterReply
}

// notifyTyping emits the transient typing action for the named peer.
func (h *handlers) notifyTyping(ctx context.Context, peerType store.PeerType, peerID, fromID int64, action []byte) {
	payload := store.TypingEventPayload(peerType, peerID, fromID, action)
	if err := h.store.Notify(ctx, store.ChannelTyping, payload); err != nil {
		h.log.Error("notify typing", "peer_type", peerType, "peer_id", peerID, "err", err)
	}
}

// notifyEvict announces that authKeyID, bound to userID, has been revoked, so
// every replica closes the sockets still holding it. Emitted only after the
// delete has committed: a client whose socket is closed first reconnects with
// the same cached key, finds the row still there, re-registers, and the evict is
// spent.
func (h *handlers) notifyEvict(ctx context.Context, userID, authKeyID int64) {
	notifyCtx, cancel := senderNotifyContext(ctx)
	defer cancel()
	if err := h.store.Notify(notifyCtx, store.ChannelEvict, store.EvictPayload(userID, authKeyID)); err != nil {
		h.log.Error("notify evict", "user_id", userID, "err", err)
	}
}

// notifyChannelPost emits the cross-replica nudge for committed changes to
// channelID, which start at pts firstPts. Naming the start means a later
// notification that replaces this one in the queue still delivers them.
func (h *handlers) notifyChannelPost(ctx context.Context, channelID int64, firstPts int) {
	notifyCtx, cancel := senderNotifyContext(ctx)
	defer cancel()
	if err := h.store.Notify(notifyCtx, store.ChannelPost, store.ChannelPostBatchPayload(channelID, firstPts-1)); err != nil {
		h.log.Error("notify channel post", "channel_id", channelID, "err", err)
	}
}

// notifyEncryptedMsg emits the cross-replica nudge for a new encrypted message
// for recipientID at qts. Emitted after commit.
func (h *handlers) notifyEncryptedMsg(ctx context.Context, recipientID int64, qts int) {
	notifyCtx, cancel := senderNotifyContext(ctx)
	defer cancel()
	if err := h.store.Notify(notifyCtx, store.ChannelEncryptedMsg, store.EncryptedMsgPayload(recipientID, qts)); err != nil {
		h.log.Error("notify encrypted msg", "recipient_id", recipientID, "qts", qts, "err", err)
	}
}

// twoUsers hydrates the caller and another user using the standard live-edge
// entitlement gate. Request-validated direct peers use loadUsersForUserPeer at
// the read path that validated them.
func (h *handlers) twoUsers(ctx context.Context, selfID, peerID int64) ([]tg.UserClass, error) {
	return h.loadUsers(ctx, map[int64]bool{selfID: true, peerID: true}, selfID)
}

// loadFiles hydrates the files referenced by a batch of message rows into wire
// media. Rows with no media, and files whose bytes were never stored, are
// simply absent from the map — messageToTL renders those as plain messages.
//
// The id list is derived from the caller's own rows and never from anything
// client-supplied: store.FilesByIDs checks no entitlement (the download gate
// lives in FileForDownload alone), so this list is the boundary on this path.
//
// A batch with no media skips the query and returns an empty map, so no call
// site needs a nil check or a branch of its own.
func (h *handlers) loadFiles(ctx context.Context, msgs []store.Message) (*messageMedia, error) {
	var ids []int64
	var stickerIDs []int64
	for _, m := range msgs {
		if m.FileID != 0 {
			ids = append(ids, m.FileID)
		}
		if m.StickerDocumentID != nil && *m.StickerDocumentID > 0 {
			stickerIDs = append(stickerIDs, *m.StickerDocumentID)
		}
	}
	fileMedia, err := h.fileMedia(ctx, ids)
	if err != nil {
		return nil, err
	}
	stickerMedia := make(map[int64]tg.MessageMediaClass)
	if err = h.addUserStickerMedia(ctx, stickerMedia, stickerIDs); err != nil {
		return nil, err
	}
	return &messageMedia{files: fileMedia, userStickers: stickerMedia}, nil
}

// loadChannelFiles is loadFiles for channel posts. It is a separate collector
// for the sentinel alone: channel_messages.file_id is a nullable column, where
// messages.file_id uses 0 for "no media". A tombstone names no file, so its
// reference is not hydrated even when the files row still exists.
func (h *handlers) loadChannelFiles(ctx context.Context, msgs []store.ChannelMessage) (*messageMedia, error) {
	var ids []int64
	var stickerIDs []int64
	for _, m := range msgs {
		if !m.Deleted && m.FileID != nil {
			ids = append(ids, *m.FileID)
		}
		if !m.Deleted && m.StickerDocumentID != nil && *m.StickerDocumentID > 0 {
			stickerIDs = append(stickerIDs, *m.StickerDocumentID)
		}
	}
	fileMedia, err := h.fileMedia(ctx, ids)
	if err != nil {
		return nil, err
	}
	stickerMedia := make(map[int64]tg.MessageMediaClass)
	if err = h.addUserStickerMedia(ctx, stickerMedia, stickerIDs); err != nil {
		return nil, err
	}
	return &messageMedia{files: fileMedia, userStickers: stickerMedia}, nil
}

// fileMedia hydrates file ids into wire media, by stored kind: a photo row
// becomes messageMediaPhoto and a document row messageMediaDocument. See
// loadFiles for why the id list may only ever be derived from the caller's own
// rows.
func (h *handlers) fileMedia(ctx context.Context, ids []int64) (map[int64]tg.MessageMediaClass, error) {
	if len(ids) == 0 {
		return map[int64]tg.MessageMediaClass{}, nil
	}
	files, err := h.store.FilesByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	media := make(map[int64]tg.MessageMediaClass, len(files))
	for id, f := range files {
		media[id] = h.fileMediaToTL(f)
	}
	return media, nil
}

// validText rejects client text Postgres cannot store: a NUL byte or an invalid
// UTF-8 sequence. Both reach the driver intact and fail the INSERT, turning a
// client bug into a 500 and a log line.
func validText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func textExceedsLimit(s string, limit int) bool {
	return utf8.RuneCountInString(s) > limit
}

type unsupportedSendOptions interface {
	GetScheduleDate() (int, bool)
	GetScheduleRepeatPeriod() (int, bool)
	GetQuickReplyShortcut() (tg.InputQuickReplyShortcutClass, bool)
	GetSuggestedPost() (tg.SuggestedPost, bool)
}

// rejectUnsupportedSendOptions checks TL field presence, including scalar
// fields explicitly set to zero. Suggested posts are wholly unsupported, so
// their nested schedule date is rejected with the outer field as well.
func rejectUnsupportedSendOptions(req unsupportedSendOptions) error {
	if _, ok := req.GetScheduleDate(); ok {
		return errInputRequestInvalid
	}
	if _, ok := req.GetScheduleRepeatPeriod(); ok {
		return errInputRequestInvalid
	}
	if _, ok := req.GetQuickReplyShortcut(); ok {
		return errInputRequestInvalid
	}
	if _, ok := req.GetSuggestedPost(); ok {
		return errInputRequestInvalid
	}
	return nil
}

// replyToMessageID resolves a send's reply target to the local post id it
// names. sendMessage and sendMedia share it so the same request is not accepted
// by one and silently stripped by the other: a replyToPeerID that is not
// the destination is MESSAGE_ID_INVALID, and a non-channel send must name a
// message id. A channel send may carry a reply form with no message id, which
// means "reply to this channel" and stores no parent.
func replyToMessageID(replyTo tg.InputReplyToClass, present bool, peerType store.PeerType, toID, selfID int64) (int64, error) {
	if !present {
		return 0, nil
	}
	rep, ok := replyTo.(*tg.InputReplyToMessage)
	if !ok {
		if peerType == store.PeerTypeChannel {
			return 0, nil
		}
		return 0, errMessageIDInvalid
	}
	if peerType != store.PeerTypeChannel || rep.ReplyToMsgID > 0 {
		if peer, ok := rep.GetReplyToPeerID(); ok && !replyPeerIsDest(peer, peerType, toID, selfID) {
			return 0, errMessageIDInvalid
		}
	}
	if peerType != store.PeerTypeChannel && rep.ReplyToMsgID <= 0 {
		return 0, errMessageIDInvalid
	}
	if rep.ReplyToMsgID > 0 {
		return int64(rep.ReplyToMsgID), nil
	}
	return 0, nil
}

// replyQuote reads which part of the reply target the client selected. Its
// quote_entities are never read: the stored quote takes the target's own
// formatting, so nobody can put a link on someone else's words.
func replyQuote(replyTo tg.InputReplyToClass) store.QuoteRequest {
	rep, ok := replyTo.(*tg.InputReplyToMessage)
	if !ok {
		return store.QuoteRequest{}
	}
	return store.QuoteRequest{Text: rep.QuoteText, Offset: rep.QuoteOffset}
}

// handleSendMessage is the direct handler entry used by tests and callers that
// do not write an RPC result. The dispatcher uses handleSendMessageAfterReply
// so the sender notification is published only after that result reaches the
// originating connection.
func (h *handlers) handleSendMessage(r *mtproto.Request) (bin.Encoder, error) {
	res, _, _, err := h.handleSendMessageAfterReply(r)
	return res, err
}

// handleSendMessageAfterReply serves messages.sendMessage: it persists both
// sides, nudges recipient sessions, and returns sender reply metadata for the
// atomic watermark update plus a hook that notifies other sessions after the
// RPC result is written.
func (h *handlers) handleSendMessageAfterReply(r *mtproto.Request) (bin.Encoder, *replyUpdate, func(), error) {
	return h.handleSendMessageAfterReplyOnConn(nil, r)
}

func (h *handlers) handleSendMessageAfterReplyOnConn(c *mtproto.Conn, r *mtproto.Request) (bin.Encoder, *replyUpdate, func(), error) {
	var req tg.MessagesSendMessageRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, nil, nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, nil, nil, errAuthKeyUnreg
	}
	if err := rejectUnsupportedSendOptions(&req); err != nil {
		return nil, nil, nil, err
	}
	// Validate text and resolve peer before any write.
	if !validText(req.Message) {
		return nil, nil, nil, errMessageEmpty
	}
	if textExceedsLimit(req.Message, messageLengthMax) {
		return nil, nil, nil, errMessageTooLong
	}
	messageEntities, err := h.encodeMessageEntitiesWithURLsUnchecked(r.UserID, req.Message, req.Entities)
	if err != nil {
		return nil, nil, nil, err
	}
	peerType, toID, err := h.inputPeer(req.Peer, r.UserID)
	if err != nil {
		return nil, nil, nil, err
	}
	replyTo, hasReplyTo := req.GetReplyTo()
	replyToMsgID, err := replyToMessageID(replyTo, hasReplyTo, peerType, toID, r.UserID)
	if err != nil {
		return nil, nil, nil, err
	}
	h.rememberSentDraft(r, req.ClearDraft, peerType, toID)
	defer h.clearSentDraft(r)
	if peerType == store.PeerTypeChannel {
		res, err := h.sendChannelMessage(r, toID, &req, replyToMsgID, messageEntities)
		return res, nil, nil, err
	}

	if peerType == store.PeerTypeChat {
		return h.sendChatMessageAfterReplyOnConn(c, r, toID, &req, replyToMsgID, messageEntities)
	}

	// Check for a transport retry (already-stored random_id) before the rate
	// limit so that a resend returns the stored message, never FLOOD_WAIT.
	if req.RandomID != 0 {
		if existing, ok, err := h.store.MessageByRandomID(r.Ctx, r.UserID, req.RandomID); err == nil && ok {
			// Retry of a delivered message: return the sender's row at the pts
			// it occupies, without writing or rate-limiting. Never the sender's
			// current pts — see store.ErrPtsUnknown for what that costs.
			pts, err := h.store.MessagePts(r.Ctx, r.UserID, existing.LocalID)
			if err != nil {
				h.log.Error("read stored message pts on retry", "user_id", r.UserID, "err", err)
				return nil, nil, nil, errInternal
			}
			if existing.PeerType == store.PeerTypeUser {
				h.logDirectMessageOutcome(
					r.UserID, existing.PeerID, existing.LocalID, 0,
					directRecipientCopyStored(r.UserID, existing.PeerID, existing), true,
				)
			}
			attempt := beginSenderRPCAt(c, r, pts)
			users, err := h.twoUsers(r.Ctx, r.UserID, toID)
			if err != nil {
				h.log.Error("load users on retry", "user_id", r.UserID, "err", err)
				h.clearSenderAndNotify(attempt, r)
				return nil, nil, nil, errInternal
			}
			res := &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateMessageID{ID: int(existing.LocalID), RandomID: req.RandomID},
					&tg.UpdateNewMessage{Message: h.messageToTL(existing, nil, nil, nil, h.dcID), Pts: pts, PtsCount: 1},
				},
				Users: users,
				Date:  int(existing.Date.Unix()),
			}
			setSenderRPCPts(attempt, pts)
			update, afterReply := h.retryReplyAfterSuccess(attempt, r, peerType, pts)
			return res, update, afterReply, nil
		} else if errors.Is(err, store.ErrRandomIDExpired) {
			return nil, nil, nil, errRandomIDDuplicate
		} else if err != nil {
			h.log.Error("random_id lookup", "user_id", r.UserID, "err", err)
			return nil, nil, nil, errInternal
		}
	}
	if err := h.validateCustomEmojiDocumentReferences(r.UserID, messageEntities); err != nil {
		return nil, nil, nil, err
	}

	// Rate limit: new message, consume a token from the shared send budget.
	if err := h.checkRateLimit(r, "message_send", h.rateLimitMessageSend); err != nil {
		return nil, nil, nil, err
	}

	attempt := beginSenderRPC(c, r)
	sender, senderPts, recipientPts, duplicate, err := h.store.SendMessageWithEntities(r.Ctx, r.UserID, toID, req.Message, req.RandomID, 0, replyToMsgID, messageEntities, replyQuote(replyTo))
	if err != nil {
		if errors.Is(err, store.ErrRandomIDExpired) {
			clearSenderRPC(attempt)
			return nil, nil, nil, errRandomIDDuplicate
		}
		if errors.Is(err, store.ErrMediaInvalid) {
			clearSenderRPC(attempt)
			return nil, nil, nil, errInputRequestInvalid
		}
		if errors.Is(err, store.ErrMessageInvalid) {
			clearSenderRPC(attempt)
			return nil, nil, nil, errMessageIDInvalid
		}
		if errors.Is(err, store.ErrQuoteTextInvalid) {
			clearSenderRPC(attempt)
			return nil, nil, nil, errQuoteTextInvalid
		}
		if errors.Is(err, store.ErrUserDeleted) {
			clearSenderRPC(attempt)
			return nil, nil, nil, errPeerIDInvalid
		}
		if errors.Is(err, store.ErrYouBlockedUser) {
			clearSenderRPC(attempt)
			return nil, nil, nil, errYouBlockedUser
		}
		h.clearSenderAfterStoreFailure(attempt, r, err)
		h.log.Error("send message", "user_id", r.UserID, "err", err)
		return nil, nil, nil, errInternal
	}
	setSenderRPCPts(attempt, senderPts)
	if h.afterSenderCommit != nil {
		h.afterSenderCommit()
	}

	// recipientPts is 0 when the send was withheld from a recipient who
	// blocked the sender: there is nothing for them to fetch.
	if sender.PeerType == store.PeerTypeUser {
		logRecipientPts := recipientPts
		if duplicate {
			logRecipientPts = 0
		}
		h.logDirectMessageOutcome(
			r.UserID, sender.PeerID, sender.LocalID, logRecipientPts,
			directRecipientCopyStored(r.UserID, sender.PeerID, sender), duplicate,
		)
	}
	if toID != r.UserID && recipientPts > 0 {
		h.notify(r.Ctx, toID)
	}
	commitSentDraft(r, !duplicate)

	users, err := h.twoUsers(r.Ctx, r.UserID, toID)
	if err != nil {
		h.log.Error("send message users", "err", err)
		h.clearSenderAndNotify(attempt, r)
		return nil, nil, nil, errInternal
	}
	res := &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateMessageID{ID: int(sender.LocalID), RandomID: req.RandomID},
			// sendMessage never carries media; the media send path builds its own reply.
			&tg.UpdateNewMessage{Message: h.messageToTL(sender, nil, nil, nil, h.dcID), Pts: senderPts, PtsCount: 1},
		},
		Users: users,
		Date:  int(sender.Date.Unix()),
	}
	update := &replyUpdate{
		owner:   r.UserID,
		authKey: mtproto.AuthKeyIDInt64(r.AuthKeyID),
		pts:     senderPts,
		onFailure: func() {
			h.clearSenderAndNotify(attempt, r)
		},
	}
	afterReply := func() {
		h.notifySendAfterReply(r, senderPts)
	}
	return res, update, afterReply, nil
}

func (h *handlers) logDirectMessageOutcome(senderID, recipientID, messageID int64, recipientPts int, recipientCopyStored, duplicate bool) {
	copyStatus := "stored"
	if !recipientCopyStored {
		copyStatus = "withheld"
	}
	attrs := []any{
		"sender_id", senderID,
		"recipient_id", recipientID,
		"message_id", messageID,
		"recipient_copy", copyStatus,
		"recipient_pts", recipientPts,
		"duplicate", duplicate,
	}
	if !recipientCopyStored {
		attrs = append(attrs, "recipient_copy_reason", "recipient_blocked_sender")
	}
	h.log.Info("direct message outcome", attrs...)
}

func directRecipientCopyStored(senderID, recipientID int64, message store.Message) bool {
	return recipientID == senderID || message.PeerLocalID > 0
}

// requireMember is the authorization boundary for a client-supplied chat id.
// An unknown chat and a chat the caller is not in report the identical error, so
// a caller cannot probe which ids exist over a dense BIGSERIAL id space. It takes
// no lock and writes nothing on the rejecting path.
//
// It is an early error, not the boundary that holds: it runs in a different
// transaction from the write that follows, so the store re-checks membership
// under the chats row lock.
func (h *handlers) requireMember(ctx context.Context, chatID, userID int64) error {
	member, err := h.store.IsMember(ctx, chatID, userID)
	if err != nil {
		h.log.Error("chat membership", "chat_id", chatID, "user_id", userID, "err", err)
		return errInternal
	}
	if !member {
		return errPeerIDInvalid
	}
	return nil
}

// sendChatMessageAfterReplyOnConn fans one message out to every member of
// chatID and returns the sender-side Updates. The reply is the 1:1 shape plus
// the chat itself. With a connection, the sender's own notification is keyed
// and held until the RPC result has been written.
func (h *handlers) sendChatMessageAfterReplyOnConn(c *mtproto.Conn, r *mtproto.Request, chatID int64, req *tg.MessagesSendMessageRequest, replyToMsgID int64, entities []store.PollDescriptionEntity) (bin.Encoder, *replyUpdate, func(), error) {
	if err := h.requireMember(r.Ctx, chatID, r.UserID); err != nil {
		return nil, nil, nil, err
	}

	// Check for a transport retry before the rate limit.
	if req.RandomID != 0 {
		if existing, ok, err := h.store.MessageByRandomID(r.Ctx, r.UserID, req.RandomID); err == nil && ok {
			// Retry: return the stored message, at the pts it occupies, without
			// rate-limiting.
			pts, err := h.store.MessagePts(r.Ctx, r.UserID, existing.LocalID)
			if err != nil {
				h.log.Error("read stored message pts on retry", "user_id", r.UserID, "err", err)
				return nil, nil, nil, errInternal
			}
			chats, err := h.loadChats(r.Ctx, map[int64]bool{chatID: true}, r.UserID)
			if err != nil {
				h.log.Error("load chats on retry", "err", err)
				return nil, nil, nil, errInternal
			}
			users, err := h.loadUsers(r.Ctx, map[int64]bool{r.UserID: true}, r.UserID)
			if err != nil {
				h.log.Error("load users on retry", "err", err)
				return nil, nil, nil, errInternal
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateMessageID{ID: int(existing.LocalID), RandomID: req.RandomID},
					&tg.UpdateNewMessage{Message: h.messageToTL(existing, nil, nil, nil, h.dcID), Pts: pts, PtsCount: 1},
				},
				Users: users,
				Chats: chats,
				Date:  int(existing.Date.Unix()),
			}, nil, nil, nil
		} else if errors.Is(err, store.ErrRandomIDExpired) {
			return nil, nil, nil, errRandomIDDuplicate
		} else if err != nil {
			h.log.Error("random_id lookup", "user_id", r.UserID, "err", err)
			return nil, nil, nil, errInternal
		}
	}
	if err := h.validateCustomEmojiDocumentReferences(r.UserID, entities); err != nil {
		return nil, nil, nil, err
	}

	// Rate limit: new message, consume a token.
	if err := h.checkRateLimit(r, "message_send", h.rateLimitMessageSend); err != nil {
		return nil, nil, nil, err
	}

	attempt := beginSenderRPC(c, r)
	sender, perOwner, duplicate, err := h.store.SendChatMessage(r.Ctx, store.FanOut{
		ChatID: chatID, FromID: r.UserID, Text: req.Message, RandomID: req.RandomID,
		ReplyToMsgID: replyToMsgID, Quote: replyQuote(req.ReplyTo), Entities: entities,
	})
	if errors.Is(err, store.ErrNotMember) {
		clearSenderRPC(attempt)
		return nil, nil, nil, errPeerIDInvalid
	}
	if errors.Is(err, store.ErrRandomIDExpired) {
		clearSenderRPC(attempt)
		return nil, nil, nil, errRandomIDDuplicate
	}
	if errors.Is(err, store.ErrMediaInvalid) {
		clearSenderRPC(attempt)
		return nil, nil, nil, errInputRequestInvalid
	}
	if errors.Is(err, store.ErrMessageInvalid) {
		clearSenderRPC(attempt)
		return nil, nil, nil, errMessageIDInvalid
	}
	if errors.Is(err, store.ErrQuoteTextInvalid) {
		clearSenderRPC(attempt)
		return nil, nil, nil, errQuoteTextInvalid
	}
	if errors.Is(err, store.ErrChatWriteForbidden) {
		clearSenderRPC(attempt)
		return nil, nil, nil, errChatWriteForbidden
	}
	if err != nil {
		h.clearSenderAfterStoreFailure(attempt, r, err)
		h.log.Error("send chat message", "user_id", r.UserID, "chat_id", chatID, "err", err)
		return nil, nil, nil, errInternal
	}
	senderPts := perOwner[r.UserID]
	setSenderRPCPts(attempt, senderPts)
	if h.afterSenderCommit != nil {
		h.afterSenderCommit()
	}
	skipSender := int64(0)
	if c != nil {
		skipSender = r.UserID
	}
	h.notifyOwners(r.Ctx, perOwner, skipSender)
	commitSentDraft(r, !duplicate)

	recipients := make(map[int64]bool, len(perOwner))
	for uid := range perOwner {
		recipients[uid] = true
	}
	users, err := h.loadUsers(r.Ctx, recipients, r.UserID)
	if err != nil {
		h.log.Error("send chat message users", "err", err)
		if c != nil {
			h.clearSenderAndNotify(attempt, r)
		}
		return nil, nil, nil, errInternal
	}
	chats, err := h.loadChats(r.Ctx, map[int64]bool{chatID: true}, r.UserID)
	if err != nil {
		h.log.Error("send chat message chats", "err", err)
		if c != nil {
			h.clearSenderAndNotify(attempt, r)
		}
		return nil, nil, nil, errInternal
	}
	result := &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateMessageID{ID: int(sender.LocalID), RandomID: req.RandomID},
			// sendMessage never carries media; the media send path builds its own reply.
			&tg.UpdateNewMessage{Message: h.messageToTL(sender, nil, nil, nil, h.dcID), Pts: senderPts, PtsCount: 1},
		},
		Users: users,
		Chats: chats,
		Date:  int(sender.Date.Unix()),
	}
	if c == nil {
		return result, nil, nil, nil
	}
	update := &replyUpdate{
		owner:   r.UserID,
		authKey: mtproto.AuthKeyIDInt64(r.AuthKeyID),
		pts:     senderPts,
		onFailure: func() {
			h.clearSenderAndNotify(attempt, r)
		},
	}
	afterReply := func() {
		h.notifySendAfterReply(r, senderPts)
	}
	return result, update, afterReply, nil
}

// handleGetMessageReadParticipants serves persisted first-read dates only to a
// current sender who owns the requested live outgoing copy.
func (h *handlers) handleGetMessageReadParticipants(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.MessagesGetMessageReadParticipantsRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	if req.MsgID <= 0 {
		return nil, errPeerIDInvalid
	}
	peerType, peerID, err := h.inputPeer(req.Peer, r.UserID)
	if err != nil {
		return nil, err
	}
	if peerType != store.PeerTypeChat {
		return nil, errPeerIDInvalid
	}
	found, participants, err := h.store.ChatReadParticipantsForMessage(r.Ctx, r.UserID, peerID, int64(req.MsgID))
	if err != nil {
		h.log.Error("get message read participants", "user_id", r.UserID, "chat_id", peerID, "msg_id", req.MsgID, "err", err)
		return nil, errInternal
	}
	if !found {
		return nil, errPeerIDInvalid
	}
	elems := make([]tg.ReadParticipantDate, 0, len(participants))
	for _, participant := range participants {
		elems = append(elems, tg.ReadParticipantDate{
			UserID: participant.UserID,
			Date:   int(participant.ReadAt.Unix()),
		})
	}
	return &tg.ReadParticipantDateVector{Elems: elems}, nil
}

// handleReportReadMetrics acknowledges client-side channel read metrics only
// for a caller who is still a member of the target channel.
func (h *handlers) handleReportReadMetrics(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.MessagesReportReadMetricsRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	peerType, channelID, err := h.inputPeer(req.Peer, r.UserID)
	if err != nil {
		return nil, err
	}
	if peerType != store.PeerTypeChannel {
		return nil, errPeerIDInvalid
	}
	if _, err = h.requireChannelMember(r.Ctx, channelID, r.UserID); err != nil {
		return nil, err
	}
	return &tg.BoolTrue{}, nil
}

// clampHistoryLimit maps a requested page size onto the range a history page
// serves: defaultHistoryLimit when unset, at most maxHistoryLimit.
func clampHistoryLimit(limit int) int32 {
	if limit <= 0 {
		return defaultHistoryLimit
	}
	if limit > maxHistoryLimit {
		return maxHistoryLimit
	}
	return int32(limit)
}

// handleGetHistory serves messages.getHistory, selecting ordinal pages from
// newest-first history with offset_id or offset_date and add_offset.
func (h *handlers) handleGetHistory(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.MessagesGetHistoryRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	peerType, toID, err := h.inputPeer(req.Peer, r.UserID)
	if err != nil {
		return nil, err
	}

	limit := int(clampHistoryLimit(req.Limit))

	// A channel keeps one row per post rather than one per member, so it has its
	// own read path and its own reply type; store.History reads the caller's own
	// message rows and has nothing to return for a channel peer.
	if peerType == store.PeerTypeChannel {
		return rereadOnce(func() (bin.Encoder, error) {
			public, err := h.channelReadAccess(r.Ctx, toID, r.UserID)
			if err != nil {
				return nil, err
			}
			if public {
				return h.publicChannelHistory(r, toID, &req, limit)
			}
			return h.channelHistory(r, toID, &req, limit)
		})
	}
	if peerType == store.PeerTypeChat {
		snapshot, serr := h.store.ChatHistoryForMemberSnapshot(r.Ctx, r.UserID, toID, req.OffsetID, req.OffsetDate, req.AddOffset, limit)
		if errors.Is(serr, store.ErrNotMember) {
			return nil, errPeerIDInvalid
		}
		if serr != nil {
			h.log.Error("get chat history snapshot", "user_id", r.UserID, "chat_id", toID, "err", serr)
			return nil, storeReadRPCError(serr)
		}
		return h.chatHistory(r, snapshot)
	}

	var msgs []store.Message
	if req.OffsetID == 0 && req.OffsetDate > 0 {
		msgs, err = h.store.HistoryWithDate(r.Ctx, r.UserID, peerType, toID, req.OffsetDate, req.AddOffset, limit)
	} else {
		msgs, err = h.store.HistoryWithOffset(r.Ctx, r.UserID, peerType, toID, req.OffsetID, req.AddOffset, limit)
	}
	if err != nil {
		h.log.Error("get history", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	files, err := h.loadFiles(r.Ctx, msgs)
	if err != nil {
		h.log.Error("get history files", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	localIDs := make([]int64, len(msgs))
	for i, message := range msgs {
		localIDs[i] = message.LocalID
	}
	reactionsByMsg, err := h.store.ReactionsByOwnerLocalIDs(r.Ctx, r.UserID, localIDs)
	if err != nil {
		h.log.Error("get history reactions", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	pollViews, err := h.pollViewsForMessages(r.Ctx, r.UserID, msgs)
	if err != nil {
		h.log.Error("get history polls", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	tlMsgs := make([]tg.MessageClass, len(msgs))
	for i, m := range msgs {
		if poll, ok := pollViews[m.LocalID]; ok {
			tlMessage, pollErr := messageToTLWithPoll(m, nil, files, reactionsByMsg[m.LocalID], poll)
			if pollErr != nil {
				h.log.Error("render history poll description", "user_id", r.UserID, "local_id", m.LocalID, "err", pollErr)
				return nil, errInternal
			}
			tlMsgs[i] = tlMessage
		} else {
			tlMsgs[i] = h.messageToTL(m, nil, files, reactionsByMsg[m.LocalID], h.dcID)
		}
	}
	var users []tg.UserClass
	if peerType == store.PeerTypeUser {
		users, err = h.loadUsersForUserPeer(r.Ctx, r.UserID, toID)
	} else {
		users, err = h.loadUsers(r.Ctx, map[int64]bool{r.UserID: true, toID: true}, r.UserID)
	}
	if err != nil {
		h.log.Error("get history users", "err", err)
		return nil, errInternal
	}
	return &tg.MessagesMessages{Messages: tlMsgs, Users: users}, nil
}

// handleGetMessages serves messages.getMessages from the caller's local message
// ID space. Reply references are resolved only through a trusted link on an
// active source message in that same owner-local space.
func (h *handlers) handleGetMessages(r *mtproto.Request) (bin.Encoder, error) {
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	if err := h.checkRateLimitWindow(r, "messages_get_messages", h.rateLimitGetMessages); err != nil {
		return nil, err
	}
	var req tg.MessagesGetMessagesRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errInputRequestInvalid
	}
	if len(req.ID) > maxHistoryLimit {
		return nil, errLimitInvalid
	}
	type lookupKey struct {
		id      int
		replyTo bool
	}
	lookups := make([]store.MessageLookup, 0, len(req.ID))
	seen := make(map[lookupKey]bool, len(req.ID))
	for _, input := range req.ID {
		var id int
		var replyTo bool
		switch message := input.(type) {
		case *tg.InputMessageID:
			if message == nil {
				return nil, errInputRequestInvalid
			}
			id = message.ID
		case *tg.InputMessageReplyTo:
			if message == nil {
				return nil, errInputRequestInvalid
			}
			id, replyTo = message.ID, true
		default:
			return nil, errMethodNotImpl
		}
		key := lookupKey{id: id, replyTo: replyTo}
		if !seen[key] {
			lookups = append(lookups, store.MessageLookup{ID: int64(id), ReplyTo: replyTo})
			seen[key] = true
		}
	}

	snapshot, err := h.store.MessagesForLookupSnapshot(r.Ctx, r.UserID, lookups)
	if err != nil {
		h.log.Error("get messages snapshot", "user_id", r.UserID, "err", err)
		return nil, storeReadRPCError(err)
	}
	selectedMessages := make([]store.Message, 0, len(snapshot.Results))
	for _, result := range snapshot.Results {
		if result.Message != nil {
			selectedMessages = append(selectedMessages, *result.Message)
		}
	}
	media, err := h.messageReadMedia(r.Ctx, snapshot.Files, selectedMessages, nil)
	if err != nil {
		h.log.Error("get messages: hydrate media", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	users, err := renderMessagesReadUsers(r.Ctx, snapshot, r.UserID, h)
	if err != nil {
		h.log.Error("get messages: render users", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	chats, err := h.renderMessagesReadChats(r.Ctx, snapshot, r.UserID)
	if err != nil {
		h.log.Error("get messages: render chats", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	tlMessages := make([]tg.MessageClass, len(snapshot.Results))
	for i, result := range snapshot.Results {
		if result.Message == nil {
			tlMessages[i] = &tg.MessageEmpty{ID: int(result.RequestedID)}
			continue
		}
		message := *result.Message
		createUsers := snapshot.CreateUsersByLocalID[message.LocalID]
		if poll, ok := snapshot.Polls[message.LocalID]; ok {
			tlMessage, renderErr := messageToTLWithPoll(message, createUsers, media, snapshot.ReactionsByLocalID[message.LocalID], poll)
			if renderErr != nil {
				h.log.Error("render get message poll", "user_id", r.UserID, "local_id", message.LocalID, "err", renderErr)
				return nil, errInternal
			}
			tlMessages[i] = tlMessage
		} else {
			tlMessages[i] = h.messageToTL(message, createUsers, media, snapshot.ReactionsByLocalID[message.LocalID], h.dcID)
		}
	}
	return &tg.MessagesMessages{Messages: tlMessages, Users: users, Chats: chats}, nil
}

func renderMessagesReadUsers(ctx context.Context, snapshot store.MessagesReadSnapshot, viewerID int64, h *handlers) ([]tg.UserClass, error) {
	visibleUsers := make([]store.User, 0, len(snapshot.Users))
	for id, user := range snapshot.Users {
		if id == viewerID || snapshot.EntitledUserIDs[id] {
			visibleUsers = append(visibleUsers, user)
		}
	}
	visibility, err := h.lastSeenVisibilityForUsers(ctx, visibleUsers, viewerID)
	if err != nil {
		return nil, err
	}
	users := make([]tg.UserClass, 0, len(snapshot.Users))
	for id, user := range snapshot.Users {
		if id != viewerID && !snapshot.EntitledUserIDs[id] {
			users = append(users, &tg.UserEmpty{ID: id})
			continue
		}
		users = append(users, h.userToTL(user, viewerID, id == viewerID, snapshot.Contacts[id], visibility[id]))
	}
	if err := h.attachUserListPhotos(ctx, viewerID, users); err != nil {
		return nil, err
	}
	return users, nil
}

func (h *handlers) renderMessagesReadChats(ctx context.Context, snapshot store.MessagesReadSnapshot, viewerID int64) ([]tg.ChatClass, error) {
	chats := make([]tg.ChatClass, 0, len(snapshot.Chats))
	for id, chat := range snapshot.Chats {
		wireChat, err := h.chatToTL(ctx, chat, snapshot.ChatParticipantCounts[id], viewerID)
		if err != nil {
			return nil, fmt.Errorf("render chat %d: %w", id, err)
		}
		chats = append(chats, wireChat)
	}
	return chats, nil
}

// messageReadMedia maps the snapshot's file rows to wire media and separately
// hydrates live user-set sticker references from the selected message and
// channel-message rows. The snapshot hydrates files through FilesByIDs, which
// keeps only rows whose bytes were committed, so an unrenderable file is simply
// absent here and its message renders plain. No object-store probe: getHistory
// renders the same rows without one, and a read per media row would let storage
// availability take quote resolution down while staying outside the
// upload.getFile download ceilings that already answer a missing body as a
// server fault.
func (h *handlers) messageReadMedia(
	ctx context.Context,
	files map[int64]store.File,
	messages []store.Message,
	channelMessages []store.ChannelMessage,
) (*messageMedia, error) {
	media := &messageMedia{
		files:        make(map[int64]tg.MessageMediaClass, len(files)),
		userStickers: make(map[int64]tg.MessageMediaClass),
	}
	for id, file := range files {
		media.files[id] = h.fileMediaToTL(file)
	}
	stickerIDs := make([]int64, 0, len(messages))
	for _, message := range messages {
		if message.StickerDocumentID != nil {
			stickerIDs = append(stickerIDs, *message.StickerDocumentID)
		}
	}
	for _, message := range channelMessages {
		if message.StickerDocumentID != nil {
			stickerIDs = append(stickerIDs, *message.StickerDocumentID)
		}
	}
	if err := h.addUserStickerMedia(ctx, media.userStickers, stickerIDs); err != nil {
		return nil, err
	}
	return media, nil
}

// chatHistory renders one page of a chat's history from the membership and
// hydration snapshot that authorized the caller.
func (h *handlers) chatHistory(r *mtproto.Request, snapshot store.ChatHistorySnapshot) (bin.Encoder, error) {
	msgs := snapshot.Messages
	// A page has as many authors as the chat has members, and a service row names
	// further users in its action, so the user list is collected from the page
	// itself; twoUsers is a 1:1 helper and would omit every author but the caller.
	// createUsers is the member set from the same snapshot as the history page.
	var createUsers []int64
	for _, m := range msgs {
		if m.Action == store.ChatActionCreate {
			createUsers = make([]int64, len(snapshot.Participants))
			for i, participant := range snapshot.Participants {
				createUsers[i] = participant.UserID
			}
			break
		}
	}

	files, err := h.loadFiles(r.Ctx, msgs)
	if err != nil {
		h.log.Error("get history files", "user_id", r.UserID, "chat_id", snapshot.Chat.ID, "err", err)
		return nil, errInternal
	}
	localIDs := make([]int64, len(msgs))
	for i, message := range msgs {
		localIDs[i] = message.LocalID
	}
	reactionsByMsg, err := h.store.ReactionsByOwnerLocalIDs(r.Ctx, r.UserID, localIDs)
	if err != nil {
		h.log.Error("get history reactions", "user_id", r.UserID, "chat_id", snapshot.Chat.ID, "err", err)
		return nil, errInternal
	}
	pollViews, err := h.pollViewsForMessages(r.Ctx, r.UserID, msgs)
	if err != nil {
		h.log.Error("get chat history polls", "user_id", r.UserID, "chat_id", snapshot.Chat.ID, "err", err)
		return nil, errInternal
	}
	tlMsgs := make([]tg.MessageClass, len(msgs))
	for i, m := range msgs {
		if poll, ok := pollViews[m.LocalID]; ok {
			tlMessage, pollErr := messageToTLWithPoll(m, createUsers, files, reactionsByMsg[m.LocalID], poll)
			if pollErr != nil {
				h.log.Error("render chat history poll description", "user_id", r.UserID, "local_id", m.LocalID, "err", pollErr)
				return nil, errInternal
			}
			tlMsgs[i] = tlMessage
		} else {
			tlMsgs[i] = h.messageToTL(m, createUsers, files, reactionsByMsg[m.LocalID], h.dcID)
		}
	}
	users, err := h.renderUsers(r.Ctx, snapshot.Users, r.UserID, snapshot.EntitledUsers, nil)
	if err != nil {
		h.log.Error("get history users", "err", err)
		return nil, errInternal
	}
	chat, err := h.chatToTL(r.Ctx, snapshot.Chat, len(snapshot.Participants), r.UserID)
	if err != nil {
		h.log.Error("get chat history photo", "user_id", r.UserID, "chat_id", snapshot.Chat.ID, "err", err)
		return nil, errInternal
	}
	return &tg.MessagesMessages{Messages: tlMsgs, Users: users, Chats: []tg.ChatClass{chat}}, nil
}

// handleReadHistory serves messages.readHistory: advances read state, nudges
// event owners, and returns the caller's affected pts.
func (h *handlers) handleReadHistory(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.MessagesReadHistoryRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	if chat, ok := req.Peer.(*tg.InputPeerChat); ok {
		if chat.ChatID == 0 {
			return nil, errPeerIDInvalid
		}
		result, err := h.store.ReadChatHistory(r.Ctx, r.UserID, chat.ChatID, int64(req.MaxID))
		if errors.Is(err, store.ErrNotMember) {
			return nil, errPeerIDInvalid
		}
		if err != nil {
			h.log.Error("read chat history", "user_id", r.UserID, "chat_id", chat.ChatID, "err", err)
			return nil, errInternal
		}
		h.notifyUsers(r.Ctx, result.NotifyUserIDs)
		return &tg.MessagesAffectedMessages{Pts: result.Pts, PtsCount: result.PtsCount}, nil
	}
	toID, err := h.peerUserID(req.Peer, r.UserID)
	if err != nil {
		return nil, err
	}

	readerPts, peerPts, err := h.store.ReadHistory(r.Ctx, r.UserID, toID, int64(req.MaxID))
	if errors.Is(err, store.ErrUserDeleted) {
		return nil, errPeerIDInvalid
	}
	if err != nil {
		h.log.Error("read history", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	userIDs := []int64{r.UserID}
	if toID != r.UserID && peerPts != 0 {
		userIDs = append(userIDs, toID)
	}
	h.notifyUsers(r.Ctx, userIDs)
	return &tg.MessagesAffectedMessages{Pts: readerPts, PtsCount: 1}, nil
}

// handleEditMessage serves messages.editMessage: edits both sides and returns
// the updateEditMessage envelope.
func (h *handlers) handleEditMessage(r *mtproto.Request) (bin.Encoder, error) {
	res, _, afterReply, err := h.handleEditMessageAfterReplyOnConn(nil, r)
	if err == nil && afterReply != nil {
		afterReply()
	}
	return res, err
}

func (h *handlers) handleEditMessageAfterReplyOnConn(c *mtproto.Conn, r *mtproto.Request) (bin.Encoder, *replyUpdate, func(), error) {
	var req tg.MessagesEditMessageRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, nil, nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, nil, nil, errAuthKeyUnreg
	}
	peerType, peerID, err := h.inputPeer(req.Peer, r.UserID)
	if err != nil {
		return nil, nil, nil, err
	}
	if peerType == store.PeerTypeChannel {
		// Scheduled and quick-reply messages number their own id spaces, so their
		// ids must not reach the published post with the same number.
		if editsAnotherIDSpace(&req) {
			return nil, nil, nil, errInputRequestInvalid
		}
		// Rich text, a caption's placement and buttons are not stored; ignoring
		// one would report a change that never happened.
		_, rich := req.GetRichMessage()
		_, markup := req.GetReplyMarkup()
		if rich || markup || req.GetInvertMedia() {
			return nil, nil, nil, errInputRequestInvalid
		}
		pollMedia, isPoll := req.Media.(*tg.InputMediaPoll)
		if !isPoll {
			res, err := h.editChannelMessage(r, peerID, &req)
			return res, nil, nil, err
		}
		if !pollMedia.Poll.Closed {
			return nil, nil, nil, errPollInvalid
		}
		return h.handleClosePollAfterReplyOnConn(c, r, peerType, peerID, int64(req.ID))
	}
	message, ok, err := h.store.MessageByOwnerLocal(r.Ctx, r.UserID, int64(req.ID))
	if err != nil {
		h.log.Error("load message for edit", "user_id", r.UserID, "err", err)
		return nil, nil, nil, errInternal
	}
	if !ok || message.Deleted || !message.Out || message.PeerType != peerType || message.PeerID != peerID {
		return nil, nil, nil, errMessageIDInvalid
	}
	if pollMedia, isPoll := req.Media.(*tg.InputMediaPoll); isPoll {
		if !pollMedia.Poll.Closed {
			return nil, nil, nil, errPollInvalid
		}
		return h.handleClosePollAfterReplyOnConn(c, r, peerType, peerID, int64(req.ID))
	}
	isPoll, pollErr := h.store.HasPollMessageCopy(r.Ctx, r.UserID, store.PollMessageRef{
		PeerType: peerType, PeerID: peerID, LocalID: int64(req.ID),
	})
	if pollErr != nil {
		h.log.Error("check edited poll message", "user_id", r.UserID, "local_id", req.ID, "err", pollErr)
		return nil, nil, nil, errInternal
	}
	if isPoll {
		return nil, nil, nil, errPollEdit
	}
	if !validText(req.Message) {
		return nil, nil, nil, errMessageEmpty
	}
	if message.FileID != 0 || message.StickerDocumentID != nil {
		if textExceedsLimit(req.Message, captionLengthMax) {
			return nil, nil, nil, errMediaCaptionTooLong
		}
	} else if textExceedsLimit(req.Message, messageLengthMax) {
		return nil, nil, nil, errMessageTooLong
	}
	messageEntities, err := h.encodeMessageEntitiesWithURLs(r.Ctx, r.UserID, req.Message, req.Entities)
	if err != nil {
		return nil, nil, nil, err
	}

	var attempt senderRPCAttempt
	if peerType == store.PeerTypeUser {
		attempt = beginSenderRPC(c, r)
	}
	peerID, newPts, err := h.store.EditMessageWithEntities(r.Ctx, r.UserID, int64(req.ID), req.Message, messageEntities)
	if errors.Is(err, store.ErrMessageInvalid) {
		if peerType == store.PeerTypeUser {
			h.clearSenderAfterStoreFailure(attempt, r, err)
		}
		return nil, nil, nil, errMessageIDInvalid
	}
	if errors.Is(err, store.ErrMediaInvalid) {
		if peerType == store.PeerTypeUser {
			h.clearSenderAfterStoreFailure(attempt, r, err)
		}
		return nil, nil, nil, errInputRequestInvalid
	}
	// Only a basic-group edit is restricted, so there is no sender state to clear.
	if errors.Is(err, store.ErrChatWriteForbidden) {
		return nil, nil, nil, errChatWriteForbidden
	}
	if err != nil {
		if peerType == store.PeerTypeUser {
			h.clearSenderAfterStoreFailure(attempt, r, err)
		}
		h.log.Error("edit message", "user_id", r.UserID, "err", err)
		return nil, nil, nil, errInternal
	}
	if peerType == store.PeerTypeUser {
		setSenderRPCPts(attempt, newPts)
		if h.afterSenderCommit != nil {
			h.afterSenderCommit()
		}
		// A withheld send has no mirror (peer_local_id 0, fixed at insert), so
		// its edit gave the peer nothing to fetch.
		if peerID != r.UserID && message.PeerLocalID != 0 {
			h.notify(r.Ctx, peerID)
		}
	} else {
		userIDs := []int64{r.UserID}
		if peerID != r.UserID {
			userIDs = append(userIDs, peerID)
		}
		h.notifyUsers(r.Ctx, userIDs)
	}

	edited, ok, err := h.store.MessageByOwnerLocal(r.Ctx, r.UserID, int64(req.ID))
	if err != nil || !ok {
		h.log.Error("reload edited message", "user_id", r.UserID, "err", err)
		if peerType == store.PeerTypeUser {
			h.clearSenderAndNotify(attempt, r)
		}
		return nil, nil, nil, errInternal
	}
	files, err := h.loadFiles(r.Ctx, []store.Message{edited})
	if err != nil {
		h.log.Error("edit message files", "user_id", r.UserID, "err", err)
		if peerType == store.PeerTypeUser {
			h.clearSenderAndNotify(attempt, r)
		}
		return nil, nil, nil, errInternal
	}
	users, err := h.twoUsers(r.Ctx, r.UserID, peerID)
	if err != nil {
		h.log.Error("edit message users", "err", err)
		if peerType == store.PeerTypeUser {
			h.clearSenderAndNotify(attempt, r)
		}
		return nil, nil, nil, errInternal
	}
	res := &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateEditMessage{Message: h.messageToTL(edited, nil, files, nil, h.dcID), Pts: newPts, PtsCount: 1},
		},
		Users: users,
		Date:  int(time.Now().Unix()),
	}
	if peerType != store.PeerTypeUser {
		return res, nil, nil, nil
	}
	update := &replyUpdate{
		owner:   r.UserID,
		authKey: mtproto.AuthKeyIDInt64(r.AuthKeyID),
		pts:     newPts,
		onFailure: func() {
			h.clearSenderAndNotify(attempt, r)
		},
	}
	afterReply := func() {
		if attempt.conn == nil {
			h.notify(r.Ctx, r.UserID)
			return
		}
		h.notifySendAfterReply(r, newPts)
	}
	return res, update, afterReply, nil
}

// handleDeleteMessages serves messages.deleteMessages: marks the caller's ids
// deleted, nudges every affected user, and returns affected pts. The client's
// revoke flag decides the scope: false deletes only the caller's copy of each
// message (for a chat message that is the caller's own fan-out row, for a
// user-peer message their own row), true deletes for everyone the message
// reaches (both 1:1 sides, or every current member's chat copy, author or chat
// creator only).
func (h *handlers) handleDeleteMessages(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.MessagesDeleteMessagesRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}

	ids := make([]int64, len(req.ID))
	for i, v := range req.ID {
		ids[i] = int64(v)
	}
	perOwner, err := h.store.DeleteMessages(r.Ctx, r.UserID, ids, req.Revoke)
	if errors.Is(err, store.ErrMessageInvalid) {
		return nil, errMessageIDInvalid
	}
	if err != nil {
		h.log.Error("delete messages", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	h.notifyOwners(r.Ctx, perOwner, 0)
	return &tg.MessagesAffectedMessages{Pts: perOwner[r.UserID], PtsCount: len(req.ID)}, nil
}

// handleDeleteHistory serves one bounded messages.deleteHistory batch. Revoke
// applies only to private chats; callers repeat while the response offset is
// positive.
func (h *handlers) handleDeleteHistory(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.MessagesDeleteHistoryRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	if _, ok := req.GetMinDate(); ok {
		return nil, errPeerIDInvalid
	}
	if _, ok := req.GetMaxDate(); ok {
		return nil, errPeerIDInvalid
	}
	if _, ok := req.Peer.(*tg.InputPeerChannel); ok {
		return nil, errPeerIDInvalid
	}
	maxID := req.GetMaxID()
	if maxID < 0 {
		return nil, errMessageIDInvalid
	}
	peerType, peerID, err := h.inputPeer(req.Peer, r.UserID)
	if err != nil {
		return nil, errPeerIDInvalid
	}
	if peerType == store.PeerTypeChannel || (peerType == store.PeerTypeChat && req.GetRevoke()) {
		return nil, errPeerIDInvalid
	}
	result, err := h.store.DeleteHistoryBatch(
		r.Ctx, r.UserID, peerType, peerID, int64(maxID), req.GetRevoke(), req.GetJustClear(),
	)
	if errors.Is(err, store.ErrMessageInvalid) {
		return nil, errMessageIDInvalid
	}
	if err != nil {
		h.log.Error("delete history", "user_id", r.UserID, "peer_type", peerType, "peer_id", peerID, "err", err)
		return nil, errInternal
	}
	h.notifyOwners(r.Ctx, result.PerOwner, 0)
	return &tg.MessagesAffectedHistory{
		Pts: result.Pts, PtsCount: result.PtsCount, Offset: result.Offset,
	}, nil
}

// handleSetTyping serves messages.setTyping for user, basic-chat, and channel
// peers. Typing is transient and never persisted.
func (h *handlers) handleSetTyping(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.MessagesSetTypingRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	action, err := encodeTypingAction(req.Action)
	if err != nil {
		return nil, err
	}
	if err := h.checkRateLimit(r, store.TypingRateLimitSurface, h.rateLimitSetTyping); err != nil {
		return nil, err
	}
	var peerType store.PeerType
	var peerID int64
	switch peer := req.Peer.(type) {
	case *tg.InputPeerChat:
		if peer.ChatID <= 0 {
			return nil, errPeerIDInvalid
		}
		if err := h.requireMember(r.Ctx, peer.ChatID, r.UserID); err != nil {
			return nil, err
		}
		peerType, peerID = store.PeerTypeChat, peer.ChatID
	case *tg.InputPeerChannel:
		_, peerID, err = h.inputPeer(peer, r.UserID)
		if err != nil {
			return nil, err
		}
		channel, found, err := h.store.ChannelByID(r.Ctx, peerID)
		if err != nil {
			h.log.Error("load typing channel", "user_id", r.UserID, "channel_id", peerID, "err", err)
			return nil, errInternal
		}
		if !found {
			return nil, errPeerIDInvalid
		}
		member, err := h.requireChannelMember(r.Ctx, peerID, r.UserID)
		if err != nil {
			return nil, err
		}
		if !channel.Megagroup && member.Role < channelRoleAdmin {
			return nil, errPeerIDInvalid
		}
		peerType = store.PeerTypeChannel
	default:
		peerID, err = h.peerUserID(req.Peer, r.UserID)
		if err != nil {
			return nil, err
		}
		peerType = store.PeerTypeUser
		blocked, err := h.typingBlocked(r.Ctx, r.UserID, peerID)
		if err != nil {
			h.log.Error("check typing block", "user_id", r.UserID, "peer_id", peerID, "err", err)
			return nil, errInternal
		}
		// A block in either direction drops the update but answers as
		// delivered: refusing typing protects nothing and would reveal it.
		if blocked {
			return &tg.BoolTrue{}, nil
		}
	}
	h.notifyTyping(r.Ctx, peerType, peerID, r.UserID, action)
	return &tg.BoolTrue{}, nil
}

// typingBlocked reports whether either user has blocked the other. Typing
// stores nothing, so a pool read outside the pair lock is enough.
func (h *handlers) typingBlocked(ctx context.Context, userID, peerID int64) (bool, error) {
	if userID == peerID {
		return false, nil
	}
	blocked, err := h.store.IsBlocked(ctx, userID, peerID)
	if err != nil || blocked {
		return blocked, err
	}
	return h.store.IsBlocked(ctx, peerID, userID)
}

func encodeTypingAction(action tg.SendMessageActionClass) ([]byte, error) {
	if action == nil {
		return nil, errInputRequestInvalid
	}
	var buf bin.Buffer
	if err := action.Encode(&buf); err != nil || buf.Len() == 0 || buf.Len() > maxTypingActionBytes {
		return nil, errInputRequestInvalid
	}
	return buf.Copy(), nil
}

// handleForwardMessages serves messages.forwardMessages: forwards one or more
// messages the caller may read to a 1:1 peer, a group chat, a supergroup or a
// channel. Each forwarded message is a new message or post with FwdFrom
// populated.
func (h *handlers) handleForwardMessages(r *mtproto.Request) (bin.Encoder, error) {
	res, _, afterReply, err := h.handleForwardMessagesAfterReplyOnConn(nil, r)
	if err == nil && afterReply != nil {
		afterReply()
	}
	return res, err
}

func (h *handlers) handleForwardMessagesAfterReplyOnConn(c *mtproto.Conn, r *mtproto.Request) (bin.Encoder, *replyUpdate, func(), error) {
	var req tg.MessagesForwardMessagesRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, nil, nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, nil, nil, errAuthKeyUnreg
	}
	if err := rejectUnsupportedSendOptions(&req); err != nil {
		return nil, nil, nil, err
	}
	// Check the cap before retry lookup, peer resolution, or any other store
	// call. An oversized request must report the same client error regardless of
	// whether its ids exist or the caller may see them.
	if len(req.ID) > maxForwardMessagesPerCall {
		return nil, nil, nil, errLimitInvalid
	}
	if len(req.ID) == 0 || len(req.RandomID) != len(req.ID) {
		return nil, nil, nil, errPeerIDInvalid
	}

	// A channel keeps its own random_id space, so it is resolved before the
	// lookup below: an id used in a chat must not answer for a channel.
	if _, ok := req.ToPeer.(*tg.InputPeerChannel); ok {
		res, ru, err := h.forwardToChannel(r, &req)
		return res, ru, nil, err
	}

	// Check for a full retry: if every random_id is already stored, return
	// the forwarded messages without consuming a token.
	allDup := true
	var dupMsgs []store.Message
	for _, rid := range req.RandomID {
		if rid == 0 {
			allDup = false
			break
		}
		existing, ok, err := h.store.MessageByRandomID(r.Ctx, r.UserID, rid)
		if errors.Is(err, store.ErrRandomIDExpired) {
			return nil, nil, nil, errRandomIDDuplicate
		}
		if err != nil {
			h.log.Error("random_id lookup", "user_id", r.UserID, "err", err)
			return nil, nil, nil, errInternal
		}
		if !ok {
			allDup = false
			break
		}
		dupMsgs = append(dupMsgs, existing)
	}
	if allDup {
		// Full retry: return stored messages without rate-limiting. Each one
		// carries the pts it occupies; a batch spans several, so one shared
		// current pts would put every message but the last in a wrong slot.
		perOwner := make(map[int64]int)
		sentMsgs := make([]store.ForwardedMessage, 0, len(dupMsgs))
		for _, m := range dupMsgs {
			pts, err := h.store.MessagePts(r.Ctx, r.UserID, m.LocalID)
			if err != nil {
				h.log.Error("read stored message pts on retry", "user_id", r.UserID, "err", err)
				return nil, nil, nil, errInternal
			}
			sentMsgs = append(sentMsgs, store.ForwardedMessage{Message: m, Pts: pts, Duplicate: true})
			perOwner[m.OwnerID] = pts
			// A forward withheld from a recipient who blocked the sender has
			// no mirror (peer_local_id 0), so its retry gives them nothing.
			if m.PeerType == store.PeerTypeUser && m.PeerID != m.OwnerID && m.PeerLocalID != 0 {
				perOwner[m.PeerID] = pts
			}
		}
		destPeerType, destPeerID, err := h.inputPeer(req.ToPeer, r.UserID)
		if err != nil {
			return nil, nil, nil, err
		}
		srcPeerType, _, err := h.inputPeer(req.FromPeer, r.UserID)
		if err != nil {
			return nil, nil, nil, err
		}
		h.logDirectForwardOutcomes(r.UserID, destPeerType, sentMsgs)
		pts, suppress := forwardSenderPts(r.UserID, destPeerType, srcPeerType, sentMsgs)
		var attempt senderRPCAttempt
		if suppress {
			attempt = beginSenderRPCAt(c, r, pts)
		}
		return h.finishForwardReply(r, destPeerType, destPeerID, srcPeerType, perOwner, sentMsgs, req.RandomID, attempt)
	}

	// Rate limit: charge one token per source message requested.
	if err := h.checkRateLimitCost(r, "message_send", h.rateLimitMessageSend, len(req.ID)); err != nil {
		return nil, nil, nil, err
	}

	// Resolve destination peer.
	destPeerType, destPeerID, err := h.inputPeer(req.ToPeer, r.UserID)
	if err != nil {
		return nil, nil, nil, err
	}
	if destPeerType == store.PeerTypeChat {
		if err = h.requireMember(r.Ctx, destPeerID, r.UserID); err != nil {
			return nil, nil, nil, err
		}
	}

	srcPeerType, sources, err := h.forwardSources(r, &req)
	if err != nil {
		return nil, nil, nil, err
	}

	randomIDs := make([]int64, len(req.RandomID))
	copy(randomIDs, req.RandomID)
	var attempt senderRPCAttempt
	if destPeerType == store.PeerTypeUser && srcPeerType == store.PeerTypeUser && len(req.ID) == 1 {
		attempt = beginSenderRPC(c, r)
	}
	perOwner, sentMsgs, err := h.store.ForwardMessages(r.Ctx, r.UserID, destPeerType, destPeerID, sources, randomIDs)
	if errors.Is(err, store.ErrRandomIDExpired) {
		if attempt.conn != nil {
			h.clearSenderAfterStoreFailure(attempt, r, err)
		}
		return nil, nil, nil, errRandomIDDuplicate
	}
	// A source whose file row is gone is a source that can no longer be
	// forwarded, and it reports as the same invalid message id an already
	// deleted one does — the caller learns nothing new about a file it was
	// entitled to a moment ago.
	if errors.Is(err, store.ErrMessageInvalid) || errors.Is(err, store.ErrFileMissing) {
		if attempt.conn != nil {
			h.clearSenderAfterStoreFailure(attempt, r, err)
		}
		return nil, nil, nil, errMessageIDInvalid
	}
	if errors.Is(err, store.ErrUserDeleted) || errors.Is(err, store.ErrNotMember) {
		if attempt.conn != nil {
			h.clearSenderAfterStoreFailure(attempt, r, err)
		}
		return nil, nil, nil, errPeerIDInvalid
	}
	if errors.Is(err, store.ErrChatWriteForbidden) {
		if attempt.conn != nil {
			h.clearSenderAfterStoreFailure(attempt, r, err)
		}
		return nil, nil, nil, errChatWriteForbidden
	}
	if errors.Is(err, store.ErrYouBlockedUser) {
		if attempt.conn != nil {
			h.clearSenderAfterStoreFailure(attempt, r, err)
		}
		return nil, nil, nil, errYouBlockedUser
	}
	if err != nil {
		if attempt.conn != nil {
			h.clearSenderAfterStoreFailure(attempt, r, err)
		}
		h.log.Error("forward messages", "user_id", r.UserID, "err", err)
		return nil, nil, nil, errInternal
	}
	if pts, suppress := forwardSenderPts(r.UserID, destPeerType, srcPeerType, sentMsgs); suppress {
		setSenderRPCPts(attempt, pts)
		if h.afterSenderCommit != nil {
			h.afterSenderCommit()
		}
	} else if attempt.conn != nil {
		clearSenderRPC(attempt)
	}
	h.logDirectForwardOutcomes(r.UserID, destPeerType, sentMsgs)
	return h.finishForwardReply(r, destPeerType, destPeerID, srcPeerType, perOwner, sentMsgs, randomIDs, attempt)
}

// forwardSources resolves the messages a forward names, as far as the caller
// may read them.
func (h *handlers) forwardSources(r *mtproto.Request, req *tg.MessagesForwardMessagesRequest) (store.PeerType, []store.ForwardSource, error) {
	srcPeerType, srcPeerID, err := h.inputPeer(req.FromPeer, r.UserID)
	if err != nil {
		return 0, nil, err
	}
	localIDs := make([]int64, len(req.ID))
	for i, v := range req.ID {
		localIDs[i] = int64(v)
	}
	sources := make([]store.ForwardSource, 0, len(req.ID))

	// Secret chats are not supported sources.
	if srcPeerType == store.PeerTypeChannel {
		// Channel source: resolve each message from the channel.
		if _, err = h.requireChannelMember(r.Ctx, srcPeerID, r.UserID); err != nil {
			return 0, nil, err
		}
		chMsgs, err := h.store.ChannelMessagesForMember(r.Ctx, srcPeerID, r.UserID, localIDs)
		if err != nil {
			h.log.Error("forward channel messages", "user_id", r.UserID, "err", err)
			return 0, nil, errInternal
		}
		for _, id := range localIDs {
			m, ok := chMsgs[id]
			// A service message has no content to carry. It is refused here, before
			// General reads the batch's photos.
			if !ok || m.Action != store.ChannelMessageActionNone {
				return 0, nil, errMessageIDInvalid
			}
			fileID := int64(0)
			if m.FileID != nil {
				fileID = *m.FileID
			}
			stickerDocumentID := int64(0)
			if m.StickerDocumentID != nil {
				stickerDocumentID = *m.StickerDocumentID
			}
			post := int32(m.LocalID) //nolint:gosec // G115: local_id fits int32
			sources = append(sources, store.ForwardSource{
				FromID:            m.FromID,
				Date:              m.Date,
				Text:              m.Message,
				ChannelID:         m.ChannelID,
				ChannelPost:       post,
				PostAuthor:        m.PostAuthor,
				FileID:            fileID,
				StickerDocumentID: stickerDocumentID,
				SourceID:          id,
			})
		}
		return srcPeerType, sources, nil
	}

	// User or chat source: resolve each message from the messages table and
	// validate ownership of each.
	msgs, err := h.store.MessagesByOwnerLocalIDs(r.Ctx, r.UserID, localIDs)
	if err != nil {
		h.log.Error("forward lookup sources", "user_id", r.UserID, "err", err)
		return 0, nil, errInternal
	}
	pollIDs, err := h.store.PollMessageCopiesByOwnerLocalIDs(r.Ctx, r.UserID, localIDs)
	if err != nil {
		h.log.Error("check forwarded poll sources", "user_id", r.UserID, "err", err)
		return 0, nil, errInternal
	}
	polls := make(map[int64]bool, len(pollIDs))
	for _, id := range pollIDs {
		polls[id] = true
	}
	for _, id := range localIDs {
		m, ok := msgs[id]
		if !ok || m.Deleted {
			return 0, nil, errPeerIDInvalid
		}
		// The row must belong to the dialog the caller named in FromPeer.
		if m.PeerType != srcPeerType || m.PeerID != srcPeerID {
			return 0, nil, errPeerIDInvalid
		}
		// A service message has no content to carry.
		if m.Action != store.ChatActionNone {
			return 0, nil, errMessageIDInvalid
		}
		if polls[id] {
			return 0, nil, errMessageIDInvalid
		}
		stickerDocumentID := int64(0)
		if m.StickerDocumentID != nil {
			stickerDocumentID = *m.StickerDocumentID
		}
		groupedID := int64(0)
		if m.GroupedID != nil {
			groupedID = *m.GroupedID
		}
		sources = append(sources, store.ForwardSource{
			FromID:            m.FromID,
			Date:              m.Date,
			Text:              m.Text,
			FileID:            m.FileID,
			StickerDocumentID: stickerDocumentID,
			GroupedID:         groupedID,
			SourceID:          id,
		})
	}
	return srcPeerType, sources, nil
}

func (h *handlers) logDirectForwardOutcomes(
	senderID int64,
	destPeerType store.PeerType,
	sentMsgs []store.ForwardedMessage,
) {
	if destPeerType != store.PeerTypeUser {
		return
	}
	for _, forwarded := range sentMsgs {
		if forwarded.Message.PeerType != store.PeerTypeUser {
			continue
		}
		recipientID := forwarded.Message.PeerID
		recipientPts := forwarded.RecipientPts
		recipientCopyStored := recipientPts > 0
		if forwarded.Duplicate {
			recipientPts = 0
			recipientCopyStored = directRecipientCopyStored(senderID, recipientID, forwarded.Message)
		}
		h.logDirectMessageOutcome(
			senderID, recipientID, forwarded.Message.LocalID, recipientPts, recipientCopyStored, forwarded.Duplicate,
		)
	}
}

func forwardSenderPts(userID int64, destPeerType, srcPeerType store.PeerType, sentMsgs []store.ForwardedMessage) (int, bool) {
	if destPeerType != store.PeerTypeUser || srcPeerType != store.PeerTypeUser || len(sentMsgs) != 1 {
		return 0, false
	}
	fm := sentMsgs[0]
	if fm.Message.OwnerID != userID || fm.Message.PeerType != store.PeerTypeUser || fm.Pts <= 0 {
		return 0, false
	}
	return fm.Pts, true
}

func (h *handlers) finishForwardReply(
	r *mtproto.Request,
	destPeerType store.PeerType,
	destPeerID int64,
	srcPeerType store.PeerType,
	perOwner map[int64]int,
	sentMsgs []store.ForwardedMessage,
	randomIDs []int64,
	attempt senderRPCAttempt,
) (bin.Encoder, *replyUpdate, func(), error) {
	_, suppress := forwardSenderPts(r.UserID, destPeerType, srcPeerType, sentMsgs)
	skipUserID := int64(0)
	if suppress {
		skipUserID = r.UserID
	}
	h.notifyOwners(r.Ctx, perOwner, skipUserID)
	res, err := h.forwardReply(r, destPeerType, destPeerID, perOwner, sentMsgs, randomIDs)
	if err != nil {
		if suppress {
			h.clearSenderAndNotify(attempt, r)
		}
		return nil, nil, nil, err
	}
	if !suppress {
		return res, nil, nil, nil
	}
	pts := sentMsgs[0].Pts
	update := &replyUpdate{
		owner:   r.UserID,
		authKey: mtproto.AuthKeyIDInt64(r.AuthKeyID),
		pts:     pts,
		onFailure: func() {
			h.clearSenderAndNotify(attempt, r)
		},
	}
	afterReply := func() {
		if attempt.conn == nil {
			h.notify(r.Ctx, r.UserID)
			return
		}
		h.notifySendAfterReply(r, pts)
	}
	return res, update, afterReply, nil
}

// handleSendReaction serves messages.sendReaction: it records the caller's
// reaction (or clears it) and pushes updateMessageReactions to all parties.
func (h *handlers) handleSendReaction(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.MessagesSendReactionRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	peerType, peerID, err := h.inputPeer(req.Peer, r.UserID)
	if err != nil {
		return nil, err
	}
	localID := int64(req.MsgID)
	reactions, hasReactions := req.GetReaction()
	if peerType == store.PeerTypeChannel {
		reaction := ""
		customDocumentID := int64(0)
		if hasReactions && len(reactions) > 0 {
			if len(reactions) != 1 {
				return nil, errReactionInvalid
			}
			var ok bool
			reaction, customDocumentID, ok = reactionValueFromTL(reactions[0])
			if !ok {
				return nil, errReactionInvalid
			}
			if customDocumentID < 0 {
				live, err := h.liveCustomEmojiDocument(r.Ctx, r.UserID, customDocumentID)
				if err != nil {
					return nil, err
				}
				if !live {
					return nil, errReactionInvalid
				}
			}
		}
		if _, err := h.requireChannelMember(r.Ctx, peerID, r.UserID); err != nil {
			return nil, err
		}
		broadcast, err := h.channelIsBroadcast(r.Ctx, peerID)
		if err != nil {
			h.log.Error("load channel kind for reaction", "user_id", r.UserID, "channel_id", peerID, "err", err)
			return nil, errInternal
		}
		var counts []store.ChannelReactionCount
		if customDocumentID != 0 {
			counts, err = h.store.SetChannelCustomEmojiReaction(r.Ctx, peerID, r.UserID, localID, customDocumentID)
		} else {
			counts, err = h.store.SetChannelMessageReaction(r.Ctx, peerID, r.UserID, localID, reaction)
		}
		switch {
		case errors.Is(err, store.ErrMessageInvalid):
			return nil, errMessageIDInvalid
		case errors.Is(err, store.ErrNotMember):
			return nil, errPeerIDInvalid
		case errors.Is(err, store.ErrReactionInvalid):
			return nil, errReactionInvalid
		case err != nil:
			h.log.Error("send channel reaction", "user_id", r.UserID, "channel_id", peerID, "err", err)
			return nil, errInternal
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateMessageReactions{
				Peer:      &tg.PeerChannel{ChannelID: peerID},
				MsgID:     req.MsgID,
				Reactions: channelReactionsToTL(counts, !broadcast),
			}},
			Date: int(time.Now().Unix()),
		}, nil
	}
	if peerType == store.PeerTypeChat {
		if err = h.requireMember(r.Ctx, peerID, r.UserID); err != nil {
			return nil, err
		}
	}

	var affected []store.ReactionTarget
	if !hasReactions || len(reactions) == 0 {
		// Clear reaction.
		affected, err = h.store.ClearReaction(r.Ctx, r.UserID, localID)
	} else {
		// One standard or custom emoji is the only reaction this server can
		// store per user.
		if len(reactions) != 1 {
			return nil, errReactionInvalid
		}
		value, customDocumentID, ok := reactionValueFromTL(reactions[0])
		if !ok {
			return nil, errReactionInvalid
		}
		if customDocumentID < 0 {
			live, liveErr := h.liveCustomEmojiDocument(r.Ctx, r.UserID, customDocumentID)
			if liveErr != nil {
				return nil, liveErr
			}
			if !live {
				return nil, errReactionInvalid
			}
		}
		if customDocumentID != 0 {
			affected, err = h.store.SendCustomEmojiReaction(r.Ctx, r.UserID, localID, customDocumentID)
		} else {
			affected, err = h.store.SendReaction(r.Ctx, r.UserID, localID, value)
		}
	}
	if errors.Is(err, store.ErrMessageInvalid) {
		return nil, errMessageIDInvalid
	}
	if errors.Is(err, store.ErrUserDeleted) || errors.Is(err, store.ErrNotMember) {
		return nil, errPeerIDInvalid
	}
	if errors.Is(err, store.ErrYouBlockedUser) {
		return nil, errYouBlockedUser
	}
	if errors.Is(err, store.ErrReactionInvalid) {
		return nil, errReactionInvalid
	}
	if err != nil {
		h.log.Error("send reaction", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	// Notify all affected message copies (transient push, no pts) within one
	// post-commit budget.
	h.notifyReactionTargets(r.Ctx, affected)

	// messages.sendReaction returns Updates per the Telegram schema.
	return &tg.Updates{Date: int(time.Now().Unix())}, nil
}

// maxReactionMessagesPerCall caps the ids one messages.getMessagesReactions may
// name, matching the channels.getMessages cap.
const maxReactionMessagesPerCall = 100

// handleGetMessagesReactions serves messages.getMessagesReactions: it returns
// reaction updates for the named, readable messages. It is a read — no pts
// advance, no event-log write, nothing pushed.
//
// User and chat messages are resolved in the caller's own message-id space;
// channel posts use the channel's shared id space. Unreadable peers are refused,
// while absent or deleted message ids are omitted so they cannot be probed.
func (h *handlers) handleGetMessagesReactions(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.MessagesGetMessagesReactionsRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	// Ordered before peer resolution and before any entitlement check on
	// purpose: the cap is decided on the caller's own input alone, so an
	// oversized list is refused identically whether or not the caller may read
	// the peer they named. Checking it later would make LIMIT_INVALID versus
	// PEER_ID_INVALID an answer to "am I a member of this chat", on a peer type
	// that carries no access hash to hold the caller back.
	if len(req.ID) > maxReactionMessagesPerCall {
		return nil, errLimitInvalid
	}
	peerType, peerID, err := h.inputPeer(req.Peer, r.UserID)
	if err != nil {
		return nil, err
	}
	if peerType == store.PeerTypeChannel {
		if _, err = h.requireChannelMember(r.Ctx, peerID, r.UserID); err != nil {
			return nil, err
		}
	}
	if peerType == store.PeerTypeChat {
		if err = h.requireMember(r.Ctx, peerID, r.UserID); err != nil {
			return nil, err
		}
	}

	// Deduplicate after the cap, never before, so repeating one id cannot buy
	// work past it.
	localIDs := make([]int64, 0, len(req.ID))
	seen := make(map[int64]bool, len(req.ID))
	for _, id := range req.ID {
		localID := int64(id)
		if seen[localID] {
			continue
		}
		seen[localID] = true
		localIDs = append(localIDs, localID)
	}
	if peerType == store.PeerTypeChannel {
		broadcast, err := h.channelIsBroadcast(r.Ctx, peerID)
		if err != nil {
			h.log.Error("load channel kind for message reactions", "user_id", r.UserID, "channel_id", peerID, "err", err)
			return nil, errInternal
		}
		msgs, err := h.store.ChannelMessagesForMember(r.Ctx, peerID, r.UserID, localIDs)
		if err != nil {
			h.log.Error("get channel message reactions", "user_id", r.UserID, "channel_id", peerID, "err", err)
			return nil, errInternal
		}
		visibleIDs := make([]int64, 0, len(msgs))
		for _, localID := range localIDs {
			if m, ok := msgs[localID]; ok && !m.Deleted {
				visibleIDs = append(visibleIDs, m.LocalID)
			}
		}
		byMessage, err := h.store.ChannelMessageReactionsByMessageIDs(r.Ctx, peerID, r.UserID, visibleIDs)
		if err != nil {
			h.log.Error("load channel reaction counts", "user_id", r.UserID, "channel_id", peerID, "err", err)
			return nil, errInternal
		}
		updates := make([]tg.UpdateClass, 0, len(localIDs))
		for _, localID := range localIDs {
			m, ok := msgs[localID]
			if !ok || m.Deleted {
				continue
			}
			updates = append(updates, &tg.UpdateMessageReactions{
				Peer:      &tg.PeerChannel{ChannelID: peerID},
				MsgID:     int(m.LocalID),
				Reactions: channelReactionsToTL(byMessage[m.LocalID], !broadcast),
			})
		}
		return &tg.Updates{Updates: updates, Date: int(time.Now().Unix())}, nil
	}

	msgs, err := h.store.MessagesByOwnerLocalIDs(r.Ctx, r.UserID, localIDs)
	if err != nil {
		h.log.Error("get messages reactions", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	// Everything the reply will not mention is dropped here, before any
	// reaction is loaded, so the work the call does stays proportional to what
	// the reply already reveals. The peer is an applied filter and not
	// decoration: a message the caller owns in another conversation is not the
	// named peer's and is dropped like an id they cannot read.
	visible := make([]store.Message, 0, len(localIDs))
	for _, localID := range localIDs {
		m, ok := msgs[localID]
		if !ok || m.Deleted || m.PeerType != peerType || m.PeerID != peerID {
			continue
		}
		visible = append(visible, m)
	}
	if len(visible) == 0 {
		return &tg.Updates{Updates: []tg.UpdateClass{}, Date: int(time.Now().Unix())}, nil
	}

	visibleIDs := make([]int64, len(visible))
	for i, m := range visible {
		visibleIDs[i] = m.LocalID
	}
	byMessage, err := h.store.ReactionsByOwnerLocalIDs(r.Ctx, r.UserID, visibleIDs)
	if err != nil {
		h.log.Error("get messages reactions load", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	updates := make([]tg.UpdateClass, len(visible))
	for i, m := range visible {
		updates[i] = &tg.UpdateMessageReactions{
			// Derived from the stored row, never echoed from the request.
			Peer:      peerToTL(m.PeerType, m.PeerID),
			MsgID:     int(m.LocalID),
			Reactions: reactionsToTL(byMessage[m.LocalID], r.UserID, peerType == store.PeerTypeChat),
		}
	}
	// No users: the reply names no reactor, so there is no one to hydrate.
	return &tg.Updates{Updates: updates, Date: int(time.Now().Unix())}, nil
}

// notifyReactionTargets emits the cross-replica reaction nudges for each
// affected message copy within a shared post-commit budget.
func (h *handlers) notifyReactionTargets(ctx context.Context, targets []store.ReactionTarget) {
	notifyCtx, cancel := senderNotifyContext(ctx)
	defer cancel()
	for _, target := range targets {
		h.notifyReactionWithContext(notifyCtx, target.OwnerID, target.LocalID)
	}
}

func (h *handlers) notifyReactionWithContext(ctx context.Context, userID, localID int64) {
	if err := h.store.Notify(ctx, store.ChannelReactions, store.ReactionPayload(userID, localID, userID)); err != nil {
		h.log.Error("notify reaction", "user_id", userID, "err", err)
	}
}

// forwardReply builds the UpdatesClass reply for a forward.
func (h *handlers) forwardReply(r *mtproto.Request, destPeerType store.PeerType, destPeerID int64, perOwner map[int64]int, sentMsgs []store.ForwardedMessage, randomIDs []int64) (bin.Encoder, error) {
	// Collect user, chat and channel references from forwarded messages.
	userRefs := make(map[int64]bool)
	basicChatRefs := make(map[int64]bool)
	channelRefs := make(map[int64]bool)
	for _, fm := range sentMsgs {
		m := fm.Message
		if m.PeerType == store.PeerTypeChat {
			basicChatRefs[m.PeerID] = true
		} else {
			userRefs[m.PeerID] = true
		}
		userRefs[m.FromID] = true
		if m.FwdFromID != 0 && m.FwdChannelID == 0 {
			userRefs[m.FwdFromID] = true
		}
		if m.FwdChannelID != 0 {
			channelRefs[m.FwdChannelID] = true
		}
	}

	// Every basic chat the reply names, including the destination, is rendered
	// from one snapshot: membership, metadata and counts are read once, so the
	// destination and each reference agree on whether the viewer is still in it.
	snapshotChatIDs := map[int64]bool{}
	for chid := range basicChatRefs {
		snapshotChatIDs[chid] = true
	}
	if destPeerType == store.PeerTypeChat {
		snapshotChatIDs[destPeerID] = true
	}
	chatSnapshot, err := h.store.ChatListInfoForMemberSnapshot(r.Ctx, r.UserID, chatIDList(snapshotChatIDs))
	if err != nil {
		h.log.Error("forward reply chat snapshot", "err", err)
		return nil, errInternal
	}

	var users []tg.UserClass
	var chats []tg.ChatClass
	if destPeerType == store.PeerTypeUser {
		users, err = h.twoUsers(r.Ctx, r.UserID, destPeerID)
		userRefs[r.UserID] = true
		userRefs[destPeerID] = true
	} else {
		recipients := make(map[int64]bool, len(perOwner))
		for uid := range perOwner {
			recipients[uid] = true
			userRefs[uid] = true
		}
		basicChatRefs[destPeerID] = true
		users, err = h.loadUsers(r.Ctx, recipients, r.UserID)
		if err == nil {
			chats, err = h.loadChatsFromSnapshot(r.Ctx, []int64{destPeerID}, r.UserID, chatSnapshot)
		}
	}
	if err != nil {
		h.log.Error("forward reply", "err", err)
		return nil, errInternal
	}
	// Load extra user references from fwd heads that the send/load did not cover.
	extraUsers := make([]store.User, 0, len(userRefs))
	for uid := range userRefs {
		if uid != r.UserID {
			u, ok, uerr := h.store.UserByID(r.Ctx, uid)
			if uerr != nil {
				h.log.Error("forward reply fwd user", "err", uerr)
				return nil, errInternal
			}
			if ok {
				extraUsers = append(extraUsers, u)
			}
		}
	}
	wireExtraUsers, err := h.usersToTL(r.Ctx, extraUsers, r.UserID, false)
	if err != nil {
		h.log.Error("forward reply fwd user contact state", "err", err)
		return nil, errInternal
	}
	for _, user := range wireExtraUsers {
		users = append(users, user)
	}
	// Load basic chat references from the reply's snapshot.
	refChats, err := h.loadChatsFromSnapshot(r.Ctx, chatIDList(basicChatRefs), r.UserID, chatSnapshot)
	if err != nil {
		h.log.Error("forward reply fwd chat", "err", err)
		return nil, errInternal
	}
	chats = append(chats, refChats...)
	// Load channel references with viewer-aware loader.
	if len(channelRefs) > 0 {
		channelTL, cerr := h.loadChannels(r.Ctx, channelRefs, r.UserID)
		if cerr != nil {
			h.log.Error("forward reply fwd channel", "err", cerr)
			return nil, errInternal
		}
		chats = append(chats, channelTL...)
	}
	// Load files for forwarded messages.
	msgs := make([]store.Message, len(sentMsgs))
	for i, fm := range sentMsgs {
		msgs[i] = fm.Message
	}
	files, err := h.loadFiles(r.Ctx, msgs)
	if err != nil {
		h.log.Error("forward reply files", "err", err)
		return nil, errInternal
	}

	updates := make([]tg.UpdateClass, 0, len(sentMsgs)*2)
	for i, fm := range sentMsgs {
		updates = append(updates,
			&tg.UpdateMessageID{ID: int(fm.Message.LocalID), RandomID: randomIDs[i]},
			&tg.UpdateNewMessage{Message: h.messageToTL(fm.Message, nil, files, nil, h.dcID), Pts: fm.Pts, PtsCount: 1},
		)
	}
	date := time.Now().Unix()
	if len(sentMsgs) > 0 {
		date = sentMsgs[0].Message.Date.Unix()
	}
	return &tg.Updates{Updates: updates, Users: users, Chats: chats, Date: int(date)}, nil
}

// handleUpdatePinnedMessage serves messages.updatePinnedMessage: it pins or
// unpins a message in a group chat or channel, stores the pinned message id
// durably, and records the change as a pts event every member's difference
// replays.
//
// For chats, current default rights authorize members and exempt the creator.
// For channels, only an admin (role >= 1) may pin. Denied members receive
// CHAT_ADMIN_REQUIRED.
//
// Pinning the currently pinned message, or unpinning when nothing is pinned,
// returns success and advances no pts.
func (h *handlers) handleUpdatePinnedMessage(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.MessagesUpdatePinnedMessageRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	peerType, peerID, err := h.inputPeer(req.Peer, r.UserID)
	if err != nil {
		return nil, err
	}

	if peerType == store.PeerTypeChat {
		res, _, err := h.pinChatMessage(r, peerID, &req)
		return res, err
	}
	if peerType == store.PeerTypeChannel {
		res, _, err := h.pinChannelMessage(r, peerID, &req)
		return res, err
	}
	return nil, errPeerIDInvalid
}

// requestedPin maps an updatePinnedMessage request to the pin state it asks
// for: nil clears the pin.
func requestedPin(req *tg.MessagesUpdatePinnedMessageRequest) *int32 {
	// Both Unpin=true and ID=0 clear the pin.
	if req.Unpin || req.ID == 0 {
		return nil
	}
	msgID := int32(req.ID) //nolint:gosec // G115: message id fits int32 wire space
	return &msgID
}

// pinChatMessage pins or unpins a message in a group chat. The store checks
// current default rights. It returns the RPC result and the caller's pts
// for the recorded event, zero when the caller recorded none (no change, or
// no live copy of the affected message).
func (h *handlers) pinChatMessage(r *mtproto.Request, chatID int64, req *tg.MessagesUpdatePinnedMessageRequest) (*tg.Updates, int, error) {
	pinnedID := requestedPin(req)
	chat, change, err := h.store.SetChatPinnedMessage(r.Ctx, chatID, r.UserID, pinnedID)
	if errors.Is(err, store.ErrNotMember) {
		return nil, 0, errPeerIDInvalid
	}
	if errors.Is(err, store.ErrChatAdminRequired) {
		return nil, 0, errChatAdminRequired
	}
	if errors.Is(err, store.ErrMessageInvalid) {
		return nil, 0, errMessageIDInvalid
	}
	if err != nil {
		h.log.Error("pin chat", "chat_id", chatID, "user_id", r.UserID, "err", err)
		return nil, 0, errInternal
	}
	if !change.Changed {
		return &tg.Updates{Date: int(time.Now().Unix())}, 0, nil
	}
	h.notifyOwners(r.Ctx, change.OwnerPts, 0)

	chats, err := h.loadChats(r.Ctx, map[int64]bool{chat.ID: true}, r.UserID)
	if err != nil {
		h.log.Error("pin chat render", "chat_id", chat.ID, "err", err)
		return nil, 0, errInternal
	}
	res := &tg.Updates{Chats: chats, Date: int(time.Now().Unix())}
	pts, recorded := change.OwnerPts[r.UserID]
	if !recorded {
		return res, 0, nil
	}
	// Both pin and unpin replies name the caller's own affected copy.
	res.Updates = []tg.UpdateClass{&tg.UpdatePinnedMessages{
		Pinned:   pinnedID != nil,
		Peer:     &tg.PeerChat{ChatID: chat.ID},
		Messages: []int{int(change.OwnerMessageIDs[r.UserID])},
		Pts:      pts,
		PtsCount: 1,
	}}
	return res, pts, nil
}

// pinChannelMessage pins or unpins a message in a channel. Only admins may pin.
// It returns the RPC result and the channel pts of the recorded event, zero
// when nothing changed.
//
// The handler-level role check is a cheap early filter. The authoritative check
// runs inside SetChannelPinnedMessage under the channel row lock, where it
// re-reads the caller's participant row and verifies role >= 1 and not banned.
func (h *handlers) pinChannelMessage(r *mtproto.Request, channelID int64, req *tg.MessagesUpdatePinnedMessageRequest) (*tg.Updates, int, error) {
	// Check membership and admin rights.
	member, err := h.requireChannelMember(r.Ctx, channelID, r.UserID)
	if err != nil {
		return nil, 0, err
	}
	if member.Role < 1 {
		return nil, 0, errChatAdminRequired
	}

	pinnedID := requestedPin(req)
	ch, change, err := h.store.SetChannelPinnedMessage(r.Ctx, channelID, r.UserID, pinnedID)
	if errors.Is(err, store.ErrNotMember) {
		return nil, 0, errPeerIDInvalid
	}
	if errors.Is(err, store.ErrMessageInvalid) {
		return nil, 0, errMessageIDInvalid
	}
	if err != nil {
		h.log.Error("pin channel", "channel_id", channelID, "user_id", r.UserID, "err", err)
		return nil, 0, errInternal
	}
	if !change.Changed {
		return &tg.Updates{Date: int(time.Now().Unix())}, 0, nil
	}
	h.notifyChannelPost(r.Ctx, channelID, change.Pts)

	channels, err := h.loadChannels(r.Ctx, map[int64]bool{ch.ID: true}, r.UserID)
	if err != nil {
		h.log.Error("pin channel render", "channel_id", ch.ID, "err", err)
		return nil, 0, errInternal
	}
	messageIDs := []int{int(change.MessageID)}
	if int64(change.MessageID) <= change.AvailableMinID {
		messageIDs = nil
	}
	return &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdatePinnedChannelMessages{
			Pinned:    pinnedID != nil,
			ChannelID: ch.ID,
			Messages:  messageIDs,
			Pts:       change.Pts,
			PtsCount:  1,
		}},
		Chats: channels,
		Date:  int(time.Now().Unix()),
	}, change.Pts, nil
}

// handleUnpinAllMessages serves messages.unpinAllMessages. A chat holds at most
// one pin, so this is the unpin branch of messages.updatePinnedMessage: same
// authorisation, idempotency and event. The result carries the pts of the
// recorded event with pts_count 1, or, when nothing changed, the current pts
// of the caller (chat) or channel with pts_count 0. Forum topics and monoforum
// peers are refused before any change.
func (h *handlers) handleUnpinAllMessages(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.MessagesUnpinAllMessagesRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	if _, ok := req.GetTopMsgID(); ok {
		return nil, errMessageIDInvalid
	}
	if _, ok := req.GetSavedPeerID(); ok {
		return nil, errPeerIDInvalid
	}
	peerType, peerID, err := h.inputPeer(req.Peer, r.UserID)
	if err != nil {
		return nil, err
	}

	unpin := &tg.MessagesUpdatePinnedMessageRequest{Unpin: true}
	switch peerType {
	case store.PeerTypeChat:
		_, pts, err := h.pinChatMessage(r, peerID, unpin)
		if err != nil {
			return nil, err
		}
		if pts != 0 {
			return &tg.MessagesAffectedHistory{Pts: pts, PtsCount: 1}, nil
		}
		state, err := h.store.StateWithoutUnread(r.Ctx, r.UserID)
		if err != nil {
			h.log.Error("unpin all chat state", "user_id", r.UserID, "err", err)
			return nil, errInternal
		}
		return &tg.MessagesAffectedHistory{Pts: state.Pts}, nil
	case store.PeerTypeChannel:
		_, pts, err := h.pinChannelMessage(r, peerID, unpin)
		if err != nil {
			return nil, err
		}
		if pts != 0 {
			return &tg.MessagesAffectedHistory{Pts: pts, PtsCount: 1}, nil
		}
		pts, err = h.store.ChannelState(r.Ctx, peerID)
		if err != nil {
			h.log.Error("unpin all channel state", "channel_id", peerID, "err", err)
			return nil, errInternal
		}
		return &tg.MessagesAffectedHistory{Pts: pts}, nil
	}
	return nil, errPeerIDInvalid
}

func mediaSearchFilterFromTL(filter tg.MessagesFilterClass) (store.MediaSearchFilter, bool) {
	switch filter.(type) {
	case *tg.InputMessagesFilterDocument:
		return store.MediaSearchFilterDocument, true
	case *tg.InputMessagesFilterPhotos:
		return store.MediaSearchFilterPhoto, true
	case *tg.InputMessagesFilterURL:
		return store.MediaSearchFilterURL, true
	case *tg.InputMessagesFilterVideo:
		return store.MediaSearchFilterVideo, true
	case *tg.InputMessagesFilterGif:
		return store.MediaSearchFilterGif, true
	case *tg.InputMessagesFilterPoll:
		return store.MediaSearchFilterPoll, true
	case *tg.InputMessagesFilterRoundVoice:
		return store.MediaSearchFilterRoundVoice, true
	case *tg.InputMessagesFilterMusic:
		return store.MediaSearchFilterMusic, true
	case *tg.InputMessagesFilterPhotoVideo:
		return store.MediaSearchFilterPhotoVideo, true
	default:
		return 0, false
	}
}

// handleSearch serves messages.search: keyword, pinned, or supported shared-media
// search within a dialog. Results are the caller's messages (both directions) in
// the named peer, ordered newest-first. A channel peer searches the channel's
// shared posts instead and applies the caller's membership, ban and floor.
func (h *handlers) handleSearch(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.MessagesSearchRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	if req.Q != "" && utf8.RuneCountInString(req.Q) > maxSearchQueryLen {
		return nil, errMessageTooLong
	}
	filterPinned := false
	filterChatPhotos := false
	var mediaFilter store.MediaSearchFilter
	switch req.Filter.(type) {
	case *tg.InputMessagesFilterEmpty:
	case *tg.InputMessagesFilterPinned:
		filterPinned = true
	case *tg.InputMessagesFilterChatPhotos:
		filterChatPhotos = true
	default:
		var supported bool
		mediaFilter, supported = mediaSearchFilterFromTL(req.Filter)
		if !supported {
			return nil, errInputFilterInvalid
		}
	}
	mediaSearch := mediaFilter != 0
	if req.Q == "" && !filterPinned && !filterChatPhotos && !mediaSearch {
		return nil, errSearchQueryEmpty
	}
	peerType, peerID, err := h.inputPeer(req.Peer, r.UserID)
	if err != nil {
		return nil, err
	}
	// Rate limit before any lookup: the membership probe below is a database
	// query, so charging after it would leave a non-member's chat-peer probe
	// uncharged and unbounded. Charging here also keeps the quota uniform —
	// neither membership nor what the query matches changes what the caller is
	// charged, so the quota cannot be read as an oracle. Everything above is
	// pure input validation with no database access.
	if err := h.checkRateLimit(r, "messages_search", h.rateLimitSearchMessages); err != nil {
		return nil, err
	}

	// Chat peers require membership.
	if peerType == store.PeerTypeChat {
		if err = h.requireMember(r.Ctx, peerID, r.UserID); err != nil {
			return nil, err
		}
	}
	if h.searchAfterMembershipHook != nil {
		h.searchAfterMembershipHook()
	}
	if filterChatPhotos {
		switch peerType {
		case store.PeerTypeChannel:
			if _, err = h.requireChannelMember(r.Ctx, peerID, r.UserID); err != nil {
				return nil, err
			}
			// Channels do not store profile-photo service messages. Returning an
			// empty channel page keeps a valid ChatPhotos query distinct from an
			// unrecognised filter without exposing channel state to non-members.
			return h.channelMessagesWithCount(r, peerID, nil, 0)
		case store.PeerTypeChat:
			return h.chatSearch(r, peerID, nil, nil, 0, false)
		case store.PeerTypeUser:
			users, err := h.twoUsers(r.Ctx, r.UserID, peerID)
			if err != nil {
				h.log.Error("search chat photos users", "user_id", r.UserID, "err", err)
				return nil, errInternal
			}
			return &tg.MessagesMessages{Messages: []tg.MessageClass{}, Users: users}, nil
		}
	}

	limit := req.Limit
	if mediaSearch {
		if limit < 0 {
			limit = defaultHistoryLimit
		}
	} else if limit <= 0 {
		limit = defaultHistoryLimit
	}
	if limit > maxHistoryLimit {
		limit = maxHistoryLimit
	}

	// A channel keeps one shared row per post rather than one per member, so it
	// searches its own rows and returns its own reply type, the same split
	// getHistory makes. store.SearchMessages reads the caller's own message rows
	// and has nothing to return for a channel peer.
	if peerType == store.PeerTypeChannel {
		if _, err = h.requireChannelMember(r.Ctx, peerID, r.UserID); err != nil {
			return nil, err
		}
		if filterPinned {
			return h.channelPinnedSearch(r, peerID, req.Q, int64(req.OffsetID), limit)
		}
		if mediaSearch {
			msgs, count, searchErr := h.store.SearchFilteredChannelPosts(
				r.Ctx, r.UserID, peerID, req.Q, mediaFilter, int64(req.OffsetID), limit,
			)
			if errors.Is(searchErr, store.ErrNotMember) {
				return nil, errPeerIDInvalid
			}
			if searchErr != nil {
				h.log.Error("search filtered channel posts", "user_id", r.UserID, "channel_id", peerID, "err", searchErr)
				return nil, errInternal
			}
			return h.channelMessagesWithCount(r, peerID, msgs, count)
		}
		return h.channelSearch(r, peerID, req.Q, int64(req.OffsetID), limit)
	}

	var msgs []store.Message
	count := 0
	switch {
	case filterPinned:
		if peerType == store.PeerTypeChat {
			msgs, err = h.store.SearchPinnedChatMessageForOwner(r.Ctx, peerID, r.UserID, req.Q, int64(req.OffsetID), limit)
			if err != nil {
				h.log.Error("search pinned chat message", "user_id", r.UserID, "chat_id", peerID, "err", err)
				return nil, errInternal
			}
		}
	case mediaSearch:
		msgs, count, err = h.store.SearchFilteredMessages(
			r.Ctx, r.UserID, peerType, peerID, req.Q, mediaFilter,
			int64(req.OffsetID), int64(req.AddOffset), int64(req.MinID), int64(req.MaxID), limit,
		)
		if errors.Is(err, store.ErrNotMember) {
			return nil, errPeerIDInvalid
		}
		if err != nil {
			h.log.Error("search filtered messages", "user_id", r.UserID, "err", err)
			return nil, errInternal
		}
	default:
		msgs, err = h.store.SearchMessages(r.Ctx, r.UserID, peerType, peerID, req.Q, req.OffsetID, limit)
		if err != nil {
			h.log.Error("search messages", "user_id", r.UserID, "err", err)
			return nil, errInternal
		}
	}
	if !mediaSearch {
		count = len(msgs)
	}

	files, err := h.loadFiles(r.Ctx, msgs)
	if err != nil {
		h.log.Error("search messages files", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	if peerType == store.PeerTypeChat {
		return h.chatSearch(r, peerID, msgs, files, count, mediaSearch)
	}
	pollViews, err := h.pollViewsForMessages(r.Ctx, r.UserID, msgs)
	if err != nil {
		h.log.Error("search message polls", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	tlMsgs := make([]tg.MessageClass, len(msgs))
	for i, m := range msgs {
		if poll, ok := pollViews[m.LocalID]; ok {
			tlMessage, pollErr := messageToTLWithPoll(m, nil, files, nil, poll)
			if pollErr != nil {
				h.log.Error("render search poll description", "user_id", r.UserID, "local_id", m.LocalID, "err", pollErr)
				return nil, errInternal
			}
			tlMsgs[i] = tlMessage
		} else {
			tlMsgs[i] = h.messageToTL(m, nil, files, nil, h.dcID)
		}
	}

	users, err := h.twoUsers(r.Ctx, r.UserID, peerID)
	if err != nil {
		h.log.Error("search messages users", "err", err)
		return nil, errInternal
	}

	if mediaSearch {
		return &tg.MessagesMessagesSlice{Count: count, Messages: tlMsgs, Users: users}, nil
	}
	return &tg.MessagesMessages{Messages: tlMsgs, Users: users}, nil
}

// chatSearch renders search results for a chat peer. It collects all authors
// from the result set (plus the caller) and loads the chat metadata.
func (h *handlers) chatSearch(
	r *mtproto.Request,
	chatID int64,
	msgs []store.Message,
	files *messageMedia,
	count int,
	mediaSearch bool,
) (bin.Encoder, error) {
	// The create row's member list and the Chats entry come from one snapshot that
	// also holds the viewer's membership, mirroring chatHistory. A non-member gets
	// neither the list nor a live chat.
	var createChatIDs []int64
	for _, m := range msgs {
		if m.Action == store.ChatActionCreate {
			createChatIDs = []int64{chatID}
			break
		}
	}
	chatSnapshot, err := h.store.ChatListInfoWithParticipantsForMemberSnapshot(r.Ctx, r.UserID, []int64{chatID}, createChatIDs)
	if err != nil {
		h.log.Error("search messages chat snapshot", "chat_id", chatID, "err", err)
		return nil, errInternal
	}
	var createUsers []int64
	if createChatIDs != nil {
		createUsers, err = createRowUsers(chatSnapshot, chatID)
		if err != nil {
			h.log.Error("search messages create row roster", "chat_id", chatID, "err", err)
			return nil, errInternal
		}
	}

	tlMsgs := make([]tg.MessageClass, len(msgs))
	pollViews, err := h.pollViewsForMessages(r.Ctx, r.UserID, msgs)
	if err != nil {
		h.log.Error("search chat polls", "user_id", r.UserID, "chat_id", chatID, "err", err)
		return nil, errInternal
	}
	authors := map[int64]bool{r.UserID: true}
	for i, m := range msgs {
		if poll, ok := pollViews[m.LocalID]; ok {
			tlMessage, pollErr := messageToTLWithPoll(m, createUsers, files, nil, poll)
			if pollErr != nil {
				h.log.Error("render chat search poll description", "user_id", r.UserID, "local_id", m.LocalID, "err", pollErr)
				return nil, errInternal
			}
			tlMsgs[i] = tlMessage
		} else {
			tlMsgs[i] = h.messageToTL(m, createUsers, files, nil, h.dcID)
		}
		authors[m.FromID] = true
		switch m.Action {
		case store.ChatActionAddUser, store.ChatActionDeleteUser:
			authors[m.ActionUserID] = true
		case store.ChatActionCreate:
			for _, id := range createUsers {
				authors[id] = true
			}
		}
	}
	users, err := h.loadUsers(r.Ctx, authors, r.UserID)
	if err != nil {
		h.log.Error("search messages users", "err", err)
		return nil, errInternal
	}
	chats, err := h.loadChatsFromSnapshot(r.Ctx, []int64{chatID}, r.UserID, chatSnapshot)
	if err != nil {
		h.log.Error("search messages chats", "err", err)
		return nil, errInternal
	}
	if mediaSearch {
		return &tg.MessagesMessagesSlice{Count: count, Messages: tlMsgs, Users: users, Chats: chats}, nil
	}
	return &tg.MessagesMessages{Messages: tlMsgs, Users: users, Chats: chats}, nil
}
