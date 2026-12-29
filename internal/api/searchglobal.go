package api

import (
	"errors"
	"unicode/utf8"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

// handleSearchGlobal serves messages.searchGlobal: search across every dialog
// the caller is in, user, chat and channel peers in one reply. It accepts the
// empty filter, which needs a text, and the media filters messages.search
// accepts except polls, with or without a text.
//
// The result set is the union of two authorized sets and widens neither: owned
// rows for user and chat peers, membership-gated shared rows for channel peers.
// The store composes them; what this handler owns is the cursor, the quota and
// the hydration a client needs to render a hit in a peer it has no dialog open
// on.
//
// folder_id, min_date/max_date and the broadcasts/groups/users-only flags are
// accepted and ignored, the way messages.search ignores the offset fields it
// does not implement. Ignoring the "only" flags returns a superset of what the
// client asked to see, never more than the caller may read.
func (h *handlers) handleSearchGlobal(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.MessagesSearchGlobalRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	var mediaFilter store.MediaSearchFilter
	if _, ok := req.Filter.(*tg.InputMessagesFilterEmpty); !ok {
		filter, supported := mediaSearchFilterFromTL(req.Filter)
		if !supported || filter == store.MediaSearchFilterPoll {
			return nil, errInputFilterInvalid
		}
		mediaFilter = filter
	}
	if req.Q == "" && mediaFilter == 0 {
		return nil, errSearchQueryEmpty
	}
	if utf8.RuneCountInString(req.Q) > maxSearchQueryLen {
		return nil, errMessageTooLong
	}
	// Classifying the cursor's peer is the access_hash check and nothing else —
	// pure derivation, no database access — so it belongs above the quota with
	// the rest of the input validation, exactly where messages.search puts its
	// own peer.
	cursorPeerType, cursorPeerID, hasCursor, err := h.globalCursorPeer(req.OffsetPeer, r.UserID)
	if err != nil {
		return nil, err
	}
	// Charge before any lookup. Every call costs the same token whatever it
	// matches and whatever the caller is a member of, so the quota answers no
	// question about what exists.
	if err = h.checkRateLimit(r, "messages_search_global", h.rateLimitSearchGlobal); err != nil {
		return nil, err
	}
	// A cursor is re-authorized on every page rather than trusted because the
	// server issued it: membership can end between two pages, and the peer in
	// the cursor is client-supplied whatever its provenance. The predicate it is
	// re-authorized against is the one the arm that served the row uses, and
	// only that one.
	//
	// Channel posts are shared rows gated on membership, so a channel cursor is
	// refused the moment that membership ends. User and chat cursors name rows
	// the owned arm reaches through owner_id alone, and that arm's predicate
	// cannot be failed by a peer id: a peer the caller has nothing in only moves
	// the keyset within the caller's own rows. Gating a chat cursor on
	// requireMember instead would authorize nothing and would dead-end paging for
	// a caller who left the chat — page 1 serves their retained copy by design,
	// and page 2 would refuse the cursor derived from it, stranding every older
	// match in every other peer.
	if hasCursor && cursorPeerType == store.PeerTypeChannel {
		if _, err = h.requireChannelMember(r.Ctx, cursorPeerID, r.UserID); err != nil {
			return nil, err
		}
	}

	limit := req.Limit
	if limit <= 0 {
		limit = defaultHistoryLimit
	}
	if limit > maxHistoryLimit {
		limit = maxHistoryLimit
	}

	var cursor *store.GlobalSearchCursor
	if hasCursor {
		cursor = &store.GlobalSearchCursor{
			Rate:     int64(req.OffsetRate),
			PeerType: cursorPeerType,
			PeerID:   cursorPeerID,
			MsgID:    int64(req.OffsetID),
		}
	}
	var hits []store.GlobalSearchHit
	if mediaFilter != 0 {
		hits, err = h.store.SearchGlobalMedia(r.Ctx, r.UserID, mediaFilter, req.Q, cursor, limit)
	} else {
		hits, err = h.store.SearchGlobal(r.Ctx, r.UserID, req.Q, cursor, limit)
	}
	if err != nil {
		return nil, h.searchGlobalError(r.UserID, err)
	}
	return h.globalSearchSlice(r, hits)
}

// searchGlobalError maps a failed search onto the wire. Contention is the one
// case that must not become an empty page: a client reads that as exhaustion and
// stops, abandoning the authorized matches still behind its cursor, so the
// transient condition is reported as a transient failure instead.
func (h *handlers) searchGlobalError(userID int64, err error) error {
	if errors.Is(err, store.ErrSearchContended) {
		return errSearchRetry
	}
	h.log.Error("search global", "user_id", userID, "err", err)
	return errInternal
}

// globalCursorPeer classifies the offset_peer of a searchGlobal request. An
// empty peer is the first page and carries no cursor; anything else must be a
// peer whose access_hash was derived for this caller.
//
// offset_rate and offset_id are read only alongside a real peer. The cursor is
// the whole triple or it is nothing: a rate without the peer that produced it
// cannot resume a page, because the peer is what orders rows that share a
// second.
func (h *handlers) globalCursorPeer(peer tg.InputPeerClass, viewerID int64) (store.PeerType, int64, bool, error) {
	switch peer.(type) {
	case nil, *tg.InputPeerEmpty:
		return 0, 0, false, nil
	}
	peerType, peerID, err := h.inputPeer(peer, viewerID)
	if err != nil {
		return 0, 0, false, err
	}
	return peerType, peerID, true, nil
}

// searchCreateUsers loads the member list every chat-create service row on the
// page renders with, keyed by chat.
//
// A create row is reachable from a keyword search: createChat writes it with the
// chat title as its text (chats.go), so a query matching the title matches the
// row, and tg.MessageActionChatCreate carries the members. Without them the
// same row a client gets from messages.search with its participant list arrives
// here with an empty one. Only the batching is new here, because a global page
// spans chats.
//
// The member list is read from the page's snapshot, which also holds the
// caller's membership, and that membership check is the whole authorization on
// it. The row is the caller's retained copy, which they keep after leaving a
// chat by accepted design, but the roster is not part of that copy: a caller the
// snapshot does not show as a member gets an empty list. Served ungated, the
// chat's current membership would hand a removed member people who joined after
// they left, with a peer access hash derived for them. Ownership of the row does
// not extend to it, and getDialogs settled the same question the same way for
// the same event.
func searchCreateUsers(hits []store.GlobalSearchHit, snapshot store.ChatListInfoSnapshot) (map[int64][]int64, error) {
	out := map[int64][]int64{}
	for _, hit := range hits {
		if hit.Owned == nil || hit.Owned.Action != store.ChatActionCreate {
			continue
		}
		if _, done := out[hit.PeerID]; done {
			continue
		}
		users, err := createRowUsers(snapshot, hit.PeerID)
		if err != nil {
			return nil, err
		}
		out[hit.PeerID] = users
	}
	return out, nil
}

// searchCreateChatIDs lists the chats whose create row a page carries, so their
// member lists are read in the page's snapshot.
func searchCreateChatIDs(hits []store.GlobalSearchHit) map[int64]bool {
	out := map[int64]bool{}
	for _, hit := range hits {
		if hit.Owned != nil && hit.Owned.Action == store.ChatActionCreate {
			out[hit.PeerID] = true
		}
	}
	return out
}

// globalSearchSlice renders a cross-dialog page into messages.messagesSlice: the
// only reply shape that can carry hits from several peers at once plus the
// next_rate a client pages on.
//
// Count is the page, not the corpus, and Inexact says so. A true total would
// mean counting every match the caller may read on every call, which is
// unbounded work for a number no client needs to page.
//
// Users and Chats are collected off the returned rows alone, so a peer appears
// only when a row from it does.
func (h *handlers) globalSearchSlice(r *mtproto.Request, hits []store.GlobalSearchHit) (bin.Encoder, error) {
	var owned []store.Message
	var posts []store.ChannelMessage
	channelIDs := map[int64]bool{}
	chatIDs := map[int64]bool{}
	for _, hit := range hits {
		switch {
		case hit.Owned != nil:
			owned = append(owned, *hit.Owned)
			if hit.PeerType == store.PeerTypeChat {
				chatIDs[hit.PeerID] = true
			}
		case hit.Post != nil:
			posts = append(posts, *hit.Post)
			channelIDs[hit.PeerID] = true
		}
	}
	ownedFiles, err := h.loadFiles(r.Ctx, owned)
	if err != nil {
		h.log.Error("search global files", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	postFiles, err := h.loadChannelFiles(r.Ctx, posts)
	if err != nil {
		h.log.Error("search global post files", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	if err = h.attachChannelPollViewsAcross(r.Ctx, r.UserID, posts); err != nil {
		h.log.Error("search global channel polls", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	type channelPollKey struct{ channelID, localID int64 }
	channelPolls := make(map[channelPollKey]*store.Poll, len(posts))
	for _, post := range posts {
		if post.Poll != nil {
			poll := *post.Poll
			channelPolls[channelPollKey{channelID: post.ChannelID, localID: post.LocalID}] = &poll
		}
	}
	// The create rows' member lists and the Chats entries come from one snapshot,
	// so a removed viewer never gets a member list next to a ChatForbidden.
	chatSnapshot, err := h.store.ChatListInfoWithParticipantsForMemberSnapshot(r.Ctx, r.UserID, chatIDList(chatIDs), chatIDList(searchCreateChatIDs(hits)))
	if err != nil {
		h.log.Error("search global chat snapshot", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	createUsers, err := searchCreateUsers(hits, chatSnapshot)
	if err != nil {
		h.log.Error("search global create row roster", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	if h.searchGlobalAfterRostersHook != nil {
		h.searchGlobalAfterRostersHook()
	}
	pollViews, err := h.pollViewsForMessages(r.Ctx, r.UserID, owned)
	if err != nil {
		h.log.Error("search global polls", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	chats, err := h.loadChatsFromSnapshot(r.Ctx, chatIDList(chatIDs), r.UserID, chatSnapshot)
	if err != nil {
		h.log.Error("search global chats", "err", err)
		return nil, errInternal
	}
	channels, broadcasts, err := h.loadChannelsWithKinds(r.Ctx, channelIDs, r.UserID)
	if err != nil {
		h.log.Error("search global channels", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	for _, post := range posts {
		if _, ok := broadcasts[post.ChannelID]; !ok {
			h.log.Error("search global channel kind", "user_id", r.UserID, "channel_id", post.ChannelID, "err", errors.New("channel not found"))
			return nil, errInternal
		}
	}

	postRefs := make([]store.ChannelPostRef, len(posts))
	for i, post := range posts {
		postRefs[i] = store.ChannelPostRef{ChannelID: post.ChannelID, LocalID: post.LocalID}
	}
	postReactions, err := h.store.ChannelReactionsForPosts(r.Ctx, r.UserID, postRefs)
	if err != nil {
		h.log.Error("search global reactions", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	msgs := make([]tg.MessageClass, 0, len(hits))
	users := map[int64]bool{r.UserID: true}
	fwdChannels := make(map[int64]bool)
	for _, hit := range hits {
		switch {
		case hit.Post != nil:
			post := *hit.Post
			post.Poll = channelPolls[channelPollKey{channelID: post.ChannelID, localID: post.LocalID}]
			message, renderErr := h.channelMessageToTL(post, r.UserID, postFiles, broadcasts[post.ChannelID], h.dcID)
			if renderErr != nil {
				h.log.Error("render global channel poll description", "user_id", r.UserID, "channel_id", post.ChannelID, "local_id", post.LocalID, "err", renderErr)
				return nil, errInternal
			}
			ref := store.ChannelPostRef{ChannelID: post.ChannelID, LocalID: post.LocalID}
			setPostReactions(message, postReactions[ref], !broadcasts[post.ChannelID])
			msgs = append(msgs, message)
			if !broadcasts[post.ChannelID] {
				users[hit.Post.FromID] = true
			}
			addChannelForwardRefs(post, users, fwdChannels)
		case hit.Owned != nil:
			if poll, ok := pollViews[hit.Owned.LocalID]; ok {
				message, renderErr := messageToTLWithPoll(*hit.Owned, createUsers[hit.PeerID], ownedFiles, nil, poll)
				if renderErr != nil {
					h.log.Error("render global poll description", "user_id", r.UserID, "local_id", hit.Owned.LocalID, "err", renderErr)
					return nil, errInternal
				}
				msgs = append(msgs, message)
			} else {
				msgs = append(msgs, h.messageToTL(*hit.Owned, createUsers[hit.PeerID], ownedFiles, nil, h.dcID))
			}
			users[hit.Owned.FromID] = true
			// A service row names people the row itself does not author, and a
			// client renders none of them from an id alone.
			switch hit.Owned.Action {
			case store.ChatActionAddUser, store.ChatActionDeleteUser:
				users[hit.Owned.ActionUserID] = true
			case store.ChatActionCreate:
				for _, id := range createUsers[hit.PeerID] {
					users[id] = true
				}
			}
			if hit.PeerType != store.PeerTypeChat {
				users[hit.PeerID] = true
			}
		}
	}

	tlUsers, err := h.loadUsers(r.Ctx, users, r.UserID)
	if err != nil {
		h.log.Error("search global users", "err", err)
		return nil, errInternal
	}
	allChats, err := h.appendForwardChannels(r.Ctx, append(chats, channels...), fwdChannels, r.UserID)
	if err != nil {
		h.log.Error("search global forward channels", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	res := &tg.MessagesMessagesSlice{
		Inexact:  true,
		Count:    len(msgs),
		Messages: msgs,
		Chats:    allChats,
		Users:    tlUsers,
	}
	// next_rate is the date of the last row served, so the cursor a client sends
	// back is derived from a row it was actually given. An empty page ends the
	// sequence and offers no rate to resume from.
	if n := len(hits); n > 0 {
		res.SetNextRate(int(hits[n-1].Rate))
	}
	return res, nil
}
