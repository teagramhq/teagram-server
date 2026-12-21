package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/peerhash"
	"github.com/teagramhq/teagram-server/internal/store"
)

func (h *handlers) checkAndChargePhoneLookup(r *mtproto.Request, phone string) error {
	if r.Tailnet() {
		return nil
	}
	return h.store.CheckAndChargeLookup(r.Ctx, r.UserID, phone)
}

func (h *handlers) checkAndChargeUsernameLookup(r *mtproto.Request, username string) error {
	if r.Tailnet() {
		return nil
	}
	return h.store.CheckAndChargeUsernameLookup(r.Ctx, r.UserID, username)
}

// handleResolvePhone serves contacts.resolvePhone: resolve a phone number to a
// peer. Only authorized callers may use it; half-authorized (pending 2FA) keys
// are refused. Quota is checked before the phone is looked up; on miss the same
// error is returned as on any target-side refusal (indistinguishability).
func (h *handlers) handleResolvePhone(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ContactsResolvePhoneRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}

	if err := validatePhone(req.Phone); err != nil {
		return nil, err
	}

	phone := store.NormalizePhone(req.Phone)

	if err := h.checkAndChargePhoneLookup(r, phone); err != nil {
		if errors.Is(err, store.ErrLookupQuotaExceeded) {
			return nil, errLookupFloodWait
		}
		h.log.Error("resolve phone: quota", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	user, ok, err := h.store.UserByPhone(r.Ctx, phone)
	if err != nil {
		h.log.Error("resolve phone: lookup", "user_id", r.UserID, "err", err)
		return nil, storeReadRPCError(err)
	}
	if !ok {
		return nil, errPhoneNotOccupied
	}
	wireUsers, err := h.usersToTL(r.Ctx, []store.User{user}, r.UserID, false)
	if err != nil {
		h.log.Error("resolve phone: render user", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	return &tg.ContactsResolvedPeer{
		Peer:  &tg.PeerUser{UserID: user.ID},
		Users: []tg.UserClass{wireUsers[0]},
	}, nil
}

// handleResolveUsername serves contacts.resolveUsername: resolve a @username to
// a user or channel peer. Only authorized callers may use it. Quota is checked
// before the lookup executes; on miss the same error is returned (indistinguishability).
//
// A leading @ is stripped before lookup. Lookup is case-insensitive.
//
// For channels, title, photo, and participant count are returned even to
// non-members — but not membership details. The phone field is never emitted.
func (h *handlers) handleResolveUsername(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ContactsResolveUsernameRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}

	username := strings.TrimPrefix(req.Username, "@")
	username = strings.ToLower(username)
	if username == "" {
		return nil, errUsernameNotOccupied
	}

	// Charge quota before the lookup — identically on hit and miss.
	if err := h.checkAndChargeUsernameLookup(r, username); err != nil {
		if errors.Is(err, store.ErrUsernameLookupQuotaExceeded) {
			return nil, errUsernameLookupFloodWait
		}
		h.log.Error("resolve username: quota", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	resolution, ok, err := h.store.UsernameByHandle(r.Ctx, username)
	if err != nil {
		h.log.Error("resolve username: lookup", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	if !ok {
		return nil, errUsernameNotOccupied
	}

	switch resolution.Kind {
	case store.UsernameKindUser:
		wireUsers, err := h.usersToTL(r.Ctx, []store.User{resolution.User}, r.UserID, false)
		if err != nil {
			h.log.Error("resolve username: render user", "user_id", r.UserID, "err", err)
			return nil, errInternal
		}
		return &tg.ContactsResolvedPeer{
			Peer:  &tg.PeerUser{UserID: resolution.User.ID},
			Users: []tg.UserClass{wireUsers[0]},
		}, nil
	case store.UsernameKindChannel:
		ch := resolution.Channel

		// Public rendering for all callers — regardless of membership.
		// contacts.resolveUsername always returns the same public view so the
		// response does not leak membership state.
		chat, err := h.channelToTLForResolve(r.Ctx, ch, r.UserID)
		if err != nil {
			h.log.Error("resolve username: render", "user_id", r.UserID, "err", err)
			return nil, errInternal
		}

		return &tg.ContactsResolvedPeer{
			Peer:  &tg.PeerChannel{ChannelID: ch.ID},
			Chats: []tg.ChatClass{chat},
		}, nil
	default:
		return nil, errInternal
	}
}

// checkUsernameClaimQuota charges a valid non-empty claim against the same
// per-account budget used by contacts.resolveUsername before the claim executes.
func (h *handlers) checkUsernameClaimQuota(r *mtproto.Request, handle string) error {
	if err := h.checkAndChargeUsernameLookup(r, strings.ToLower(handle)); err != nil {
		if errors.Is(err, store.ErrUsernameLookupQuotaExceeded) {
			return errUsernameLookupFloodWait
		}
		h.log.Error("username claim: quota", "user_id", r.UserID, "err", err)
		return errInternal
	}
	return nil
}

// channelToTLForResolve renders a channel for contacts.resolveUsername.
// All callers see the same public view — membership is never checked.
func (h *handlers) channelToTLForResolve(ctx context.Context, c store.Channel, viewerID int64) (tg.ChatClass, error) {
	count, err := h.store.CountChannelParticipants(ctx, c.ID)
	if err != nil {
		return nil, fmt.Errorf("count participants: %w", err)
	}
	return h.channelToTLPublic(c, count, viewerID), nil
}

// channelToTLPublic is the public view of a channel: what an account that is
// not a member may be told about one, on resolveUsername and on the discovery
// arm of contacts.search alike. Title, an empty photo constructor, participant
// count, username and kind flags; no membership details, and Left is set because
// the viewer is not a member as far as this rendering knows.
//
// AccessHash is derived for (viewerID, c.ID). Handing it to a non-member is
// what makes the result usable — the hash names a peer and authorizes nothing,
// and every peer-taking RPC still runs its own membership check.
//
// The participant count is passed in rather than read here: the search arm
// already has it from the query that matched, and a per-row count query on a
// search page is the kind of extra work the M14 threat model asks this path not
// to grow.
func (h *handlers) channelToTLPublic(c store.Channel, participants int64, viewerID int64) *tg.Channel {
	ch := &tg.Channel{
		ID:                c.ID,
		Title:             c.Title,
		AccessHash:        h.peers.Derive(viewerID, peerhash.KindChannel, c.ID),
		Date:              int(c.Date.Unix()),
		Megagroup:         c.Megagroup,
		Broadcast:         !c.Megagroup,
		Left:              true,
		Photo:             &tg.ChatPhotoEmpty{},
		ParticipantsCount: int(participants),
	}
	if c.Username != nil {
		ch.Username = *c.Username
	}
	ch.SetSignatures(c.Signatures)
	return ch
}

// handleContactsSearch serves contacts.search: find users and channels by name.
// Only authorized callers may use it.
//
// An empty query returns SEARCH_QUERY_EMPTY. The limit defaults to 10 when
// zero and is capped at 50. It bounds each returned vector: MyResults spends
// one budget across the two arms it unions, and Results has its own.
//
// Four arms, each with its own predicate and none relaxed to match another:
//
//   - MyResults users — users the caller has an existing 1:1 dialog with. No
//     global user search, no cross-dialog leak.
//   - MyResults channels — channels the caller is an unbanned member of,
//     private ones included, since membership is what entitles them.
//   - Results channels — channels holding a public username. This arm takes no
//     viewer at all: public discovery is the same answer for every account, so
//     nothing in it varies with the caller and can be read back. A channel
//     without a username is filtered inside the SQL, before the LIMIT, so it
//     never occupies a row that a caller could count as evidence it exists.
//   - Results users — the owner of a syntactically valid exact username query,
//     if a quota-charged lookup resolves it to a user. Prefix and pattern
//     search is deliberately not part of this arm.
//
// A channel that is both public and the caller's own matches two arms and is
// named in both peer vectors, but is rendered once in Chats, as the member view
// — a client indexes Chats by id and cannot hold two renderings of one channel.
// Which vector named it does not decide that rendering and neither does the
// budget: membership does, so a caller is never handed their own channel marked
// Left because a page boundary fell in the wrong place.
//
// The rate limit is charged once for the whole call, before any arm runs, so
// one query costs one quota unit whatever it matches.
func (h *handlers) handleContactsSearch(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.ContactsSearchRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}

	if req.Q == "" {
		return nil, errSearchQueryEmpty
	}
	const maxContactsSearchQuery = 256
	if len(req.Q) > maxContactsSearchQuery {
		return nil, errSearchQueryTooLong
	}

	limit := int32(req.Limit) //nolint:gosec // limit is a small validated page size
	if limit <= 0 {
		limit = 10
	}
	const maxContactsSearchLimit = 50
	if limit > maxContactsSearchLimit {
		limit = maxContactsSearchLimit
	}

	// Charge the contacts.search call identically whether or not the query
	// matches, so this rate limit cannot be read as an existence oracle.
	if err := h.checkRateLimit(r, "contacts_search", h.rateLimitSearchContacts); err != nil {
		return nil, err
	}

	username := strings.ToLower(strings.TrimPrefix(req.Q, "@"))
	var exactUser *store.User
	var usernameQuotaErr error
	var usernameLookupErr error
	var contacts []store.User
	var contactsErr error
	var myChannels []store.MemberChannelMatch
	var memberChannelsErr error
	var publicChannels []store.PublicChannelMatch
	var publicChannelsErr error

	// These reads are independent. Run them together so account-sized search
	// work overlaps, while keeping the username quota ahead of its lookup.
	var searches sync.WaitGroup
	searches.Go(func() {
		contacts, contactsErr = h.store.SearchContacts(r.Ctx, r.UserID, req.Q, limit)
	})
	searches.Go(func() {
		myChannels, memberChannelsErr = h.store.SearchMemberChannels(r.Ctx, r.UserID, req.Q, limit)
	})
	searches.Go(func() {
		publicChannels, publicChannelsErr = h.store.SearchPublicChannels(r.Ctx, req.Q, limit)
	})
	if validateUsername(username) {
		searches.Go(func() {
			// Share resolveUsername's per-account distinct-handle and burst budgets.
			// Charge before any username lookup, even when this resolves to a channel
			// or misses, so contacts.search cannot buy a second lookup path.
			if err := h.checkAndChargeUsernameLookup(r, username); err != nil {
				if !errors.Is(err, store.ErrUsernameLookupQuotaExceeded) {
					usernameQuotaErr = err
				}
				return
			}
			resolution, ok, err := h.store.UsernameByHandle(r.Ctx, username)
			if err != nil {
				usernameLookupErr = err
				return
			}
			if ok && resolution.Kind == store.UsernameKindUser {
				exactUser = &resolution.User
			}
		})
	}
	searches.Wait()
	if usernameQuotaErr != nil {
		h.log.Error("contacts.search: username quota", "user_id", r.UserID, "err", usernameQuotaErr)
		return nil, errInternal
	}
	if usernameLookupErr != nil {
		h.log.Error("contacts.search: username lookup", "user_id", r.UserID, "err", usernameLookupErr)
		return nil, errInternal
	}
	if contactsErr != nil {
		h.log.Error("contacts.search: store query", "user_id", r.UserID, "err", contactsErr)
		return nil, storeReadRPCError(contactsErr)
	}
	if memberChannelsErr != nil {
		h.log.Error("contacts.search: member channels", "user_id", r.UserID, "err", memberChannelsErr)
		return nil, errInternal
	}
	if publicChannelsErr != nil {
		h.log.Error("contacts.search: public channels", "user_id", r.UserID, "err", publicChannelsErr)
		return nil, errInternal
	}

	// Nothing matched anywhere: one empty response, the same one a query naming
	// a private channel produces. "No match", "a private channel matched" and
	// "no such channel" must not be three answers.
	if len(contacts) == 0 && len(myChannels) == 0 && len(publicChannels) == 0 && exactUser == nil {
		return &tg.ContactsFound{}, nil
	}

	// Results has one limit shared by the exact user and public channels. Put
	// the exact handle match first so title matches cannot crowd it out; the
	// channel arm keeps its original order within the remaining budget.
	resultChannels := publicChannels
	if exactUser != nil && len(resultChannels) >= int(limit) {
		resultChannels = resultChannels[:int(limit)-1]
	}

	// MyResults unions two arms, so the limit is one budget across both rather
	// than one each: each store call is capped at limit on its own, and
	// concatenating them would return up to twice what the caller asked for and
	// twice what M13 promised. Users are taken first and channels fill what is
	// left, which is a rule rather than a preference — both arms come back
	// ordered by id, so the surviving page is the same on every identical
	// search. The cost is that a caller whose contacts already fill the budget
	// sees none of their channels for that query; raising the limit is the
	// client's lever, and it is capped at 50.
	//
	// This budget is MyResults's alone. Results is a separate vector with its
	// own limit: sharing one budget across both would let the caller's own
	// memberships shrink public discovery, which is caller-independent by
	// construction.
	// Membership is decided from every member match, not from the ones that
	// survive the budget. The budget shortens the peer vector; it says nothing
	// about whether the caller is in a channel, so it must not reach the
	// rendering. A public channel the caller belongs to that is squeezed out of
	// MyResults is still named in Results, and rendering it from the truncated
	// set served the caller their own channel as Left, which a client caches as
	// one they left.
	memberOf := make(map[int64]store.ChannelMember, len(myChannels))
	for _, m := range myChannels {
		memberOf[m.Channel.ID] = m.Member
	}

	// The member arm is itself capped at limit, so a caller in more matching
	// channels than that has memberships it never returned — and a public match
	// outside its page would render as Left for a channel the caller is in, the
	// same defect one level down. Resolve every public result through one viewer
	// snapshot so current membership and its channel metadata stay coherent.
	//
	// Discovery remains caller-independent. The viewer snapshot is used only
	// while rendering the already-selected public result rows.
	resultChannelIDs := make([]int64, 0, len(resultChannels))
	for _, p := range resultChannels {
		resultChannelIDs = append(resultChannelIDs, p.Channel.ID)
	}
	viewerChannels, err := h.store.ChannelsForViewer(r.Ctx, resultChannelIDs, r.UserID)
	if err != nil {
		h.log.Error("contacts.search: channel viewer snapshot", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	channelForViewer := make(map[int64]store.Channel, len(viewerChannels))
	for _, snapshot := range viewerChannels {
		channelForViewer[snapshot.Channel.ID] = snapshot.Channel
		if snapshot.HasMember && !snapshot.Member.Banned(time.Now()) {
			memberOf[snapshot.Channel.ID] = snapshot.Member
		} else {
			delete(memberOf, snapshot.Channel.ID)
		}
	}

	budget := max(int(limit)-len(contacts), 0)
	namedChannels := myChannels
	if len(namedChannels) > budget {
		namedChannels = namedChannels[:budget]
	}

	myResults := make([]tg.PeerClass, 0, len(contacts)+len(namedChannels))
	userRecords := make([]store.User, 0, len(contacts)+1)
	for _, c := range contacts {
		myResults = append(myResults, &tg.PeerUser{UserID: c.ID})
		userRecords = append(userRecords, c)
	}

	// Only a channel some vector names is rendered, and each is rendered once.
	chats := make([]tg.ChatClass, 0, len(namedChannels)+len(resultChannels))
	rendered := make(map[int64]bool, len(namedChannels)+len(resultChannels))
	for _, m := range namedChannels {
		myResults = append(myResults, &tg.PeerChannel{ChannelID: m.Channel.ID})
		chats = append(chats, h.channelToTL(m.Channel, m.Member, true, r.UserID))
		rendered[m.Channel.ID] = true
	}

	results := make([]tg.PeerClass, 0, len(resultChannels)+1)
	userIDs := make(map[int64]bool, len(contacts)+1)
	for _, c := range contacts {
		userIDs[c.ID] = true
	}
	if exactUser != nil {
		results = append(results, &tg.PeerUser{UserID: exactUser.ID})
		if !userIDs[exactUser.ID] {
			userRecords = append(userRecords, *exactUser)
		}
	}
	for _, p := range resultChannels {
		results = append(results, &tg.PeerChannel{ChannelID: p.Channel.ID})
		if rendered[p.Channel.ID] {
			continue
		}
		rendered[p.Channel.ID] = true
		if m, ok := memberOf[p.Channel.ID]; ok {
			channel := p.Channel
			if snapshot, exists := channelForViewer[p.Channel.ID]; exists {
				channel = snapshot
			}
			chats = append(chats, h.channelToTL(channel, m, true, r.UserID))
			continue
		}
		chats = append(chats, h.channelToTLPublic(p.Channel, p.ParticipantsCount, r.UserID))
	}
	wireUsers, err := h.usersToTL(r.Ctx, userRecords, r.UserID, true)
	if err != nil {
		h.log.Error("contacts.search: render users", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	users := make([]tg.UserClass, len(wireUsers))
	for i, user := range wireUsers {
		users[i] = user
	}

	return &tg.ContactsFound{
		MyResults: myResults,
		Results:   results,
		Chats:     chats,
		Users:     users,
	}, nil
}

// handleGetUsers serves users.getUsers. Each requested input user must carry a
// reference authorized for this viewer before any account rows are read. The
// per-viewer hash is the authorization: a reference returned by search can be
// refreshed before a dialog exists, while a bare id cannot enumerate users.
func (h *handlers) handleGetUsers(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.UsersGetUsersRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	if len(req.ID) > maxPeerDialogs {
		return nil, errLimitInvalid
	}

	ids := make([]int64, len(req.ID))
	uniqueIDs := make([]int64, 0, len(req.ID))
	seen := make(map[int64]bool, len(req.ID))
	for i, input := range req.ID {
		id, err := h.inputUserID(input, r.UserID)
		if err != nil {
			return nil, err
		}
		ids[i] = id
		if !seen[id] {
			seen[id] = true
			uniqueIDs = append(uniqueIDs, id)
		}
	}

	users, err := h.store.UsersByID(r.Ctx, uniqueIDs)
	if err != nil {
		h.log.Error("get users: load requested users", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	if seen[r.UserID] {
		if _, ok := users[r.UserID]; !ok {
			return nil, errAuthKeyUnreg
		}
	}
	contactStates, err := h.contactStatesForUsers(r.Ctx, r.UserID, uniqueIDs)
	if err != nil {
		h.log.Error("get users: load contact state", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	owners := make([]store.User, 0, len(users))
	for _, id := range uniqueIDs {
		if user, ok := users[id]; ok {
			owners = append(owners, user)
		}
	}
	visibility, err := h.lastSeenVisibilityForUsers(r.Ctx, owners, r.UserID)
	if err != nil {
		h.log.Error("get users: evaluate status privacy", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	out := make([]tg.UserClass, len(ids))
	renderedOwners := make([]store.User, 0, len(ids))
	renderedUsers := make([]*tg.User, 0, len(ids))
	for i, id := range ids {
		user, ok := users[id]
		if !ok {
			out[i] = &tg.UserEmpty{ID: id}
			continue
		}
		rendered := h.userToTL(user, r.UserID, id == r.UserID, contactStates[id], visibility[id])
		out[i] = rendered
		renderedOwners = append(renderedOwners, user)
		renderedUsers = append(renderedUsers, rendered)
	}
	if err := h.attachCurrentProfilePhotos(r.Ctx, r.UserID, renderedOwners, renderedUsers); err != nil {
		h.log.Error("get users: load profile photos", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}
	return &tg.UserClassVector{Elems: out}, nil
}

// handleGetFullUser serves users.getFullUser: the minimal truthful profile
// a client needs to render a peer. The caller-scoped access hash is the whole
// authorization, exactly as in users.getUsers, so a peer reached only through
// search is readable before any dialog exists and a bare id enumerates nothing.
// A stored bio is shown when non-empty, and a phone number rides only on the
// caller's own record. The common-chat count comes from the same membership
// query as messages.getCommonChats; a self profile reports zero.
func (h *handlers) handleGetFullUser(r *mtproto.Request) (bin.Encoder, error) {
	// The session is checked before the payload is inspected: an unbound auth key
	// is owed AUTH_KEY_UNREGISTERED whatever it sends, so a malformed body cannot
	// make an unauthenticated probe answer differently.
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	var req tg.UsersGetFullUserRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	target, err := h.inputUserID(req.ID, r.UserID)
	if err != nil {
		return nil, err
	}
	self := target == r.UserID

	// One snapshot carries the target, the dialog, and the caller's own contact
	// and block edges, so the profile cannot disagree with the peer-settings bar
	// the same client reads a moment later.
	snapshot, found, err := h.store.PeerSettingsForViewer(r.Ctx, r.UserID, store.PeerDialogKey{
		PeerType: store.PeerTypeUser,
		PeerID:   target,
	})
	if err != nil {
		h.log.Error("get full user", "user_id", r.UserID, "peer_id", target, "err", err)
		return nil, errInternal
	}
	if !found {
		// A session with no account row is not authenticated. Every other miss is
		// byte-identical to a forged hash, so this stays shut as an id oracle.
		if self {
			return nil, errAuthKeyUnreg
		}
		return nil, errPeerIDInvalid
	}

	visibility, err := h.lastSeenVisibilityForUsers(r.Ctx, []store.User{snapshot.User}, r.UserID)
	if err != nil {
		h.log.Error("get full user: evaluate status privacy", "user_id", r.UserID, "peer_id", target, "err", err)
		return nil, errInternal
	}
	notifySettings, err := h.notifySettingsForPeer(r.Ctx, r.UserID, store.PeerTypeUser, target, store.NotifySettingsScopeUsers)
	if err != nil {
		h.log.Error("get full user notify settings", "user_id", r.UserID, "peer_id", target, "err", err)
		return nil, errInternal
	}
	commonChatsCount := int64(0)
	if !self {
		commonChats, err := h.store.CommonChatsForUsers(r.Ctx, r.UserID, target, 0, 1)
		if err != nil {
			h.log.Error("get full user common chats", "user_id", r.UserID, "peer_id", target, "err", err)
			return nil, errInternal
		}
		commonChatsCount = commonChats.Count
	}

	var about string
	if !snapshot.User.IsDeleted() {
		about, err = h.store.UserAbout(r.Ctx, target)
		if err != nil {
			h.log.Error("get full user: load profile about", "user_id", r.UserID, "peer_id", target, "err", err)
			return nil, errInternal
		}
	}
	ttlPeriod, err := h.store.UserHistoryTTL(r.Ctx, r.UserID, target)
	if err != nil {
		h.log.Error("get full user: load history TTL", "user_id", r.UserID, "peer_id", target, "err", err)
		return nil, errInternal
	}
	fullUser := tg.UserFull{
		ID:               target,
		Blocked:          snapshot.Blocked,
		Settings:         userPeerSettingsBar(snapshot, r.UserID, target),
		NotifySettings:   notifySettings,
		CommonChatsCount: int(commonChatsCount),
	}
	fullUser.SetTTLPeriod(ttlPeriod)
	if !snapshot.User.IsDeleted() && snapshot.User.Kind == store.UserKindBot {
		fullUser.SetBotInfo(tg.BotInfo{})
	}
	if about != "" {
		fullUser.SetAbout(about)
	}
	wireUser := h.userToTL(snapshot.User, r.UserID, self, viewerContactEdge(snapshot, target), visibility[target])
	if err := h.attachCurrentProfilePhotos(r.Ctx, r.UserID, []store.User{snapshot.User}, []*tg.User{wireUser}); err != nil {
		h.log.Error("get full user: load profile photo", "user_id", r.UserID, "peer_id", target, "err", err)
		return nil, errInternal
	}
	return &tg.UsersUserFull{
		FullUser: fullUser,
		Chats:    []tg.ChatClass{},
		Users:    []tg.UserClass{wireUser},
	}, nil
}
