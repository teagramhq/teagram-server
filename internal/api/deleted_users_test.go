package api_test

import (
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/store"
)

func TestCreateChatDeletedInvitee(t *testing.T) {
	t.Parallel()
	s, dsn := openStoreDSN(t)
	ctx := t.Context()
	a := mustUser(t, s, "+15551509201")
	b := mustUser(t, s, "+15551509202")
	c := mustUser(t, s, "+15551509203")
	channelExec(t, ctx, dsn, "UPDATE users SET deleted_at = now() WHERE id = $1", b.ID)
	enc, err := api.CreateChatForTest(s, a.ID, &tg.MessagesCreateChatRequest{Users: inputUsers(a.ID, b.ID, c.ID), Title: "mixed"})
	if err != nil {
		t.Fatal(err)
	}
	assertEncodes(t, enc)
	result, ok := enc.(*tg.MessagesInvitedUsers)
	if !ok {
		t.Fatalf("create chat returned %T", enc)
	}
	if len(result.MissingInvitees) != 1 || result.MissingInvitees[0].UserID != b.ID {
		t.Fatalf("missing = %v", result.MissingInvitees)
	}
	ups, ok := result.Updates.(*tg.Updates)
	if !ok || len(ups.Chats) != 1 {
		t.Fatalf("create chat updates = %+v", result.Updates)
	}
	chat, ok := ups.Chats[0].(*tg.Chat)
	if !ok {
		t.Fatalf("created chat = %T", ups.Chats[0])
	}
	if chat.ParticipantsCount != 2 || len(ups.Users) != 2 {
		t.Fatalf("participants = %d, users = %v", chat.ParticipantsCount, ups.Users)
	}
	events, err := s.EventsSince(ctx, b.ID, 0)
	if err != nil || len(events) > 0 {
		t.Errorf("deleted invitee events = %v, %v", events, err)
	}
	copies, err := s.History(ctx, b.ID, store.PeerTypeChat, chat.ID, 0, 10)
	if err != nil || len(copies) > 0 {
		t.Errorf("deleted invitee history = %v, %v", copies, err)
	}
	for id, want := range map[int64]int{a.ID: 1, b.ID: 0, c.ID: 1} {
		member, err := s.IsMember(ctx, chat.ID, id)
		if err != nil || member != (want == 1) {
			t.Errorf("membership %d = %v, %v", id, member, err)
		}
		state, err := s.State(ctx, id)
		if err != nil || state.Pts != want {
			t.Errorf("state %d = %+v, %v", id, state, err)
		}
	}
}

func TestRenameChatDeletedMemberMatchesReplay(t *testing.T) {
	t.Parallel()
	s, dsn := openStoreDSN(t)
	creator := mustUser(t, s, "+15551509212")
	member := mustUser(t, s, "+15551509213")
	deleted := mustUser(t, s, "+15551509214")
	chatID := createChatForTest(t, s, creator.ID, "before", member.ID, deleted.ID)
	channelExec(t, t.Context(), dsn, "UPDATE users SET deleted_at = now() WHERE id = $1", deleted.ID)
	enc, err := api.EditChatTitleForTest(s, creator.ID, &tg.MessagesEditChatTitleRequest{ChatID: chatID, Title: "after"})
	if err != nil {
		t.Fatal(err)
	}
	reply, ok := enc.(*tg.Updates)
	if !ok {
		t.Fatalf("rename reply = %T", enc)
	}
	diff, err := api.GetDifferenceForTest(s, creator.ID, &tg.UpdatesGetDifferenceRequest{Pts: 1})
	if err != nil {
		t.Fatal(err)
	}
	replay, ok := diff.(*tg.UpdatesDifference)
	if !ok || len(replay.NewMessages) != 1 {
		t.Fatalf("rename replay = %+v", diff)
	}
	for label, chats := range map[string][]tg.ChatClass{"reply": reply.Chats, "replay": replay.Chats} {
		if len(chats) != 1 {
			t.Fatalf("%s chats = %v", label, chats)
		}
		if chat, ok := chats[0].(*tg.Chat); !ok || chat.ID != chatID || chat.Title != "after" || chat.ParticipantsCount != 3 {
			t.Errorf("%s chat = %+v", label, chats[0])
		}
	}
	if state, err := s.State(t.Context(), deleted.ID); err != nil || state.Pts != 1 {
		t.Errorf("deleted member state = %+v, %v", state, err)
	}
}

func TestDeletedUserProfilePhotoReply(t *testing.T) {
	t.Parallel()
	f := newGalleryFixture(t, "+15551509219", "+15551509220")
	f.selectCurrentPhoto(t, f.owner, f.photoID)
	if _, err := f.writer().Exec(t.Context(), "UPDATE users SET deleted_at = now() WHERE id = $1", f.owner); err != nil {
		t.Fatal(err)
	}
	result, err := api.UpdateProfilePhotoForTest(f.s, f.owner, &tg.PhotosUpdateProfilePhotoRequest{
		ID: &tg.InputPhoto{ID: f.photoID, AccessHash: f.credential(f.owner, f.owner, f.photoID)},
	})
	if err != nil {
		t.Fatal(err)
	}
	reply, ok := result.(*tg.PhotosPhoto)
	if !ok || len(reply.Users) != 1 || !reflect.DeepEqual(reply.Users[0], &tg.User{
		ID: f.owner, AccessHash: api.DeriveUserHash(f.owner, f.owner), Deleted: true,
	}) {
		t.Errorf("profile response = %+v", result)
	}
}

func TestDeletedCallerRPCRefusals(t *testing.T) {
	t.Parallel()
	s, dsn := openStoreDSN(t)
	user := mustUser(t, s, "+15551509217")
	peer := mustUser(t, s, "+15551509218")
	channelExec(t, t.Context(), dsn, "UPDATE users SET deleted_at = now() WHERE id = $1", user.ID)

	_, err := api.ReadHistoryForTest(s, user.ID, &tg.MessagesReadHistoryRequest{
		Peer: api.InputPeerUser(user.ID, peer.ID), MaxID: 1,
	})
	if !tgerr.Is(err, "PEER_ID_INVALID") {
		t.Errorf("read history: %v", err)
	}
	_, err = api.SendMediaForTest(s, user.ID, newBlobs(t), api.TestMaxUserStorageBytes, &tg.MessagesSendMediaRequest{
		Peer: &tg.InputPeerSelf{}, Media: fixedPollMedia("Choose", "A", "B"), RandomID: 123,
	})
	if !tgerr.Is(err, "PEER_ID_INVALID") {
		t.Errorf("saved poll: %v", err)
	}
	_, err = api.CreateChannelForTest(s, user.ID, &tg.ChannelsCreateChannelRequest{Title: "Group", Megagroup: true})
	if !tgerr.Is(err, "PEER_ID_INVALID") {
		t.Errorf("create channel: %v", err)
	}
}

func TestReadHistoryDeletedSenderNotifiesOnlyReader(t *testing.T) {
	t.Parallel()
	s, dsn := openStoreDSN(t)
	sender := mustUser(t, s, "+15551509215")
	reader := mustUser(t, s, "+15551509216")
	if _, _, _, _, err := s.SendMessage(t.Context(), sender.ID, reader.ID, "before", 1, 0, 0); err != nil {
		t.Fatal(err)
	}
	channelExec(t, t.Context(), dsn, "UPDATE users SET deleted_at = now() WHERE id = $1", sender.ID)
	listener := notificationListener(t, dsn)
	if _, err := api.ReadHistoryForTest(s, reader.ID, &tg.MessagesReadHistoryRequest{
		Peer: api.InputPeerUser(reader.ID, sender.ID), MaxID: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if got := waitForReadHistoryNotification(t, listener).Payload; got != strconv.FormatInt(reader.ID, 10) {
		t.Errorf("reader notification = %q", got)
	}
	assertNoReadHistoryNotification(t, listener)
}

func TestGetFullChatDeletedMember(t *testing.T) {
	t.Parallel()
	s, dsn := openStoreDSN(t)
	ctx := t.Context()
	creator := mustUser(t, s, "+15551509208")
	member := mustUser(t, s, "+15551509209")
	chat, err := s.CreateChat(ctx, creator.ID, "group", []int64{member.ID})
	if err != nil {
		t.Fatal(err)
	}
	channelExec(t, ctx, dsn, "UPDATE users SET first_name='Former', is_online=true, deleted_at=now() WHERE id=$1", member.ID)

	full := getFullChat(t, fullChannelDispatcher(s), creator.ID, chat.ID)
	want := &tg.User{ID: member.ID, AccessHash: api.DeriveUserHash(creator.ID, member.ID), Deleted: true}
	want.SetFlags()
	if got := loadUsersWire(t, full.Users, member.ID); !reflect.DeepEqual(got, want) {
		t.Errorf("deleted chat member = %+v, want %+v", got, want)
	}
}

func TestGetFullChatHidesDeletedFormerInviterWithoutLiveEdge(t *testing.T) {
	t.Parallel()
	s, dsn := openStoreDSN(t)
	ctx := t.Context()
	creator := mustUser(t, s, "+15551509210")
	viewer := mustUser(t, s, "+15551509211")
	formerInviter := mustUser(t, s, "+15551509215")
	invitee := mustUser(t, s, "+15551509216")
	chat, err := s.CreateChat(ctx, creator.ID, "group", []int64{viewer.ID, formerInviter.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	if _, _, _, err := s.AddChatUser(ctx, chat.ID, invitee.ID, formerInviter.ID); err != nil {
		t.Fatalf("add invitee: %v", err)
	}
	if _, _, _, err := s.RemoveChatUser(ctx, chat.ID, formerInviter.ID, creator.ID); err != nil {
		t.Fatalf("remove former inviter: %v", err)
	}
	channelExec(t, ctx, dsn, "UPDATE users SET deleted_at = now() WHERE id = $1", formerInviter.ID)

	full := getFullChat(t, fullChannelDispatcher(s), viewer.ID, chat.ID)
	if empty, ok := loadUsersWire(t, full.Users, formerInviter.ID).(*tg.UserEmpty); !ok || empty.ID != formerInviter.ID {
		t.Fatalf("former inviter = %T, want userEmpty %d", loadUsersWire(t, full.Users, formerInviter.ID), formerInviter.ID)
	}
}

func TestDeletedUserContactAndProfile(t *testing.T) {
	t.Parallel()
	s, dsn := openStoreDSN(t)
	ctx := t.Context()
	a := mustUser(t, s, "+15551509204")
	b := mustUser(t, s, "+15551509205")
	if err := s.ClaimUsername(ctx, b.ID, "oldmember"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddContact(ctx, a.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, b.ID, a.ID, "before", 15, 0, 0); err != nil {
		t.Fatal(err)
	}
	channelExec(t, ctx, dsn, "UPDATE users SET first_name='Oldmember', about='about', is_online=true, deleted_at=now() WHERE id=$1", b.ID)
	if _, err := api.ResolvePhoneForTest(s, a.ID, &tg.ContactsResolvePhoneRequest{Phone: "+15551509205"}); !tgerr.Is(err, "PHONE_NOT_OCCUPIED") {
		t.Errorf("resolve phone: %v", err)
	}
	if _, err := api.ResolveUsernameForTest(s, a.ID, &tg.ContactsResolveUsernameRequest{Username: "oldmember"}); !tgerr.Is(err, "USERNAME_NOT_OCCUPIED") {
		t.Errorf("resolve username: %v", err)
	}
	if found := contactsSearchUsernames(t, s, a.ID, "oldmember"); len(found.Users) > 0 || len(found.MyResults) > 0 || len(found.Results) > 0 {
		t.Errorf("search = %+v", found)
	}
	contacts, err := api.GetContactsForTest(s, a.ID, &tg.ContactsGetContactsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	full, err := api.GetFullUserForTest(s, a.ID, &tg.UsersGetFullUserRequest{ID: api.InputUser(a.ID, b.ID)})
	if err != nil {
		t.Fatal(err)
	}
	profile, ok := full.(*tg.UsersUserFull)
	if !ok {
		t.Fatalf("full user = %T", full)
	}
	list, ok := contacts.(*tg.ContactsContacts)
	if !ok {
		t.Fatalf("contacts = %T", contacts)
	}
	if profile.FullUser.About != "" {
		t.Error("deleted profile includes about")
	}
	for _, users := range [][]tg.UserClass{list.Users, profile.Users} {
		if len(users) != 1 || !reflect.DeepEqual(users[0], &tg.User{
			ID: b.ID, AccessHash: api.DeriveUserHash(a.ID, b.ID), Deleted: true,
		}) {
			t.Errorf("deleted user = %+v", users)
		}
	}
	assertEncodes(t, full)
	assertEncodes(t, contacts)
}

func TestDeletedChannelCreatorHasNoRights(t *testing.T) {
	t.Parallel()
	s, dsn := openStoreDSN(t)
	ctx := t.Context()
	a := mustUser(t, s, "+15551509206")
	b := mustUser(t, s, "+15551509207")
	ch, err := s.CreateChannel(ctx, a.ID, "group", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddChannelMembers(ctx, ch.ID, a.ID, []int64{b.ID}); err != nil {
		t.Fatal(err)
	}
	channelExec(t, ctx, dsn, "UPDATE users SET deleted_at=now() WHERE id=$1", a.ID)
	h := fullChannelDispatcher(s)
	channel := api.InputChannel(b.ID, ch.ID)
	page, rpc := getParticipantsViaDispatcher(t, h, b.ID, false, channel, &tg.ChannelParticipantsRecent{}, 0, 10)
	if rpc != nil {
		t.Fatal(rpc)
	}
	for _, part := range page.Participants {
		if _, creator := part.(*tg.ChannelParticipantCreator); creator {
			t.Error("deleted owner still shown as creator")
		}
	}
	one, rpc := getParticipantViaDispatcher(t, h, b.ID, false, channel, api.InputPeerUser(b.ID, a.ID))
	if rpc != nil {
		t.Fatal(rpc)
	}
	if _, left := one.Participant.(*tg.ChannelParticipantLeft); !left {
		t.Errorf("participant = %T", one.Participant)
	}
	for _, users := range [][]tg.UserClass{page.Users, one.Users} {
		found := false
		for _, u := range users {
			if user, ok := u.(*tg.User); ok && user.ID == a.ID && user.Deleted && user.FirstName == "" && user.Status == nil {
				found = true
			}
		}
		if !found {
			t.Errorf("missing tombstone in %v", users)
		}
	}
}

func TestDeletedChannelCreatorDoesNotReceiveRetainedDraft(t *testing.T) {
	t.Parallel()
	s, dsn := openStoreDSN(t)
	ctx := t.Context()
	creator := mustUser(t, s, "+15551509240")
	channel, err := s.CreateChannel(ctx, creator.ID, "Draft after deletion", "", true)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	key := store.PeerDialogKey{PeerType: store.PeerTypeChannel, PeerID: channel.ID}
	changed, _, err := s.SaveCloudDraft(ctx, creator.ID, key.PeerType, key.PeerID, "private channel draft", false, 0)
	if err != nil || !changed {
		t.Fatalf("save channel draft: changed=%v err=%v", changed, err)
	}
	if _, found, err := s.CloudDraftStateForPeer(ctx, creator.ID, key); err != nil || !found {
		t.Fatalf("queued draft lookup before deletion: found=%v err=%v", found, err)
	}
	channelExec(t, ctx, dsn, "UPDATE users SET deleted_at = now() WHERE id = $1", creator.ID)

	if change, found, err := s.CloudDraftStateForPeer(ctx, creator.ID, key); err != nil || found {
		t.Errorf("queued draft lookup after deletion = (%+v, found=%v, err=%v), want no visible change", change, found, err)
	}
	changes, err := s.CloudDraftChangesForOwnerSince(ctx, creator.ID, time.Time{})
	if err != nil || len(changes) != 0 {
		t.Errorf("draft recovery changes after deletion = %v, err %v; want none", changes, err)
	}
	state, err := s.StateWithoutChannelUnread(ctx, creator.ID)
	if err != nil {
		t.Fatalf("read creator update state: %v", err)
	}
	difference, err := api.GetDifferenceForTest(s, creator.ID, &tg.UpdatesGetDifferenceRequest{Pts: state.Pts, Qts: state.Qts})
	if err != nil {
		t.Fatalf("get difference after deletion: %v", err)
	}
	var updates []tg.UpdateClass
	switch result := difference.(type) {
	case *tg.UpdatesDifference:
		updates = result.OtherUpdates
	case *tg.UpdatesDifferenceSlice:
		updates = result.OtherUpdates
	case *tg.UpdatesDifferenceEmpty:
	default:
		t.Fatalf("difference = %T, want a difference response", difference)
	}
	for _, update := range updates {
		if _, ok := update.(*tg.UpdateDraftMessage); ok {
			t.Fatalf("getDifference replayed a deleted owner's channel draft: %T", update)
		}
	}
}

func TestDeletedChannelCreatorGetsUserEmptyForOldForwardedChannelAuthor(t *testing.T) {
	t.Parallel()
	s, dsn := openStoreDSN(t)
	ctx := t.Context()
	creator := mustUser(t, s, "+15551509241")
	author := mustUser(t, s, "+15551509242")
	channel, err := s.CreateChannel(ctx, creator.ID, "Forwarded author entitlement", "", true)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	if _, err := s.AddChannelMembers(ctx, channel.ID, creator.ID, []int64{author.ID}); err != nil {
		t.Fatalf("add channel author: %v", err)
	}
	if err := s.SetChannelRole(ctx, channel.ID, creator.ID, author.ID, 1); err != nil {
		t.Fatalf("promote channel author: %v", err)
	}
	post, _, _, err := s.PostChannelMessage(ctx, channel.ID, author.ID, "forwarded source", 9159242, nil, 0)
	if err != nil {
		t.Fatalf("post as channel author: %v", err)
	}
	forwardedResult, err := api.ForwardMessagesForTest(s, author.ID, &tg.MessagesForwardMessagesRequest{
		FromPeer: api.InputPeerChannel(author.ID, channel.ID),
		ID:       []int{int(post.LocalID)},
		RandomID: []int64{9159243},
		ToPeer:   api.InputPeerUser(author.ID, creator.ID),
	})
	if err != nil {
		t.Fatalf("forward channel post: %v", err)
	}
	if _, ok := forwardedResult.(*tg.Updates); !ok {
		t.Fatalf("forward response = %T, want *tg.Updates", forwardedResult)
	}
	stored, err := s.History(ctx, creator.ID, store.PeerTypeUser, author.ID, 0, 10)
	if err != nil || len(stored) != 1 || stored[0].FwdFromID != author.ID || stored[0].FromID != author.ID {
		t.Fatalf("stored forward = %+v, err=%v; want source author %d", stored, err, author.ID)
	}
	request := &tg.MessagesGetMessagesRequest{ID: []tg.InputMessageClass{&tg.InputMessageID{ID: int(stored[0].LocalID)}}}
	result, err := api.GetMessagesForTest(s, creator.ID, request)
	if err != nil {
		t.Fatalf("get forwarded message with direct dialog: %v", err)
	}
	response, ok := result.(*tg.MessagesMessages)
	if !ok {
		t.Fatalf("getMessages response = %T, want *tg.MessagesMessages", result)
	}
	if _, ok := loadUsersWire(t, response.Users, author.ID).(*tg.User); !ok {
		t.Fatalf("live creator sees channel author as %T, want *tg.User", loadUsersWire(t, response.Users, author.ID))
	}
	channelExec(t, ctx, dsn, `DELETE FROM dialogs
WHERE (owner_id = $1 AND peer_type = 1 AND peer_id = $2)
   OR (owner_id = $2 AND peer_type = 1 AND peer_id = $1)`, creator.ID, author.ID)
	result, err = api.GetMessagesForTest(s, creator.ID, request)
	if err != nil {
		t.Fatalf("get forwarded message with channel membership only: %v", err)
	}
	response, ok = result.(*tg.MessagesMessages)
	if !ok {
		t.Fatalf("getMessages response without direct dialog = %T, want *tg.MessagesMessages", result)
	}
	if _, ok := loadUsersWire(t, response.Users, author.ID).(*tg.User); !ok {
		t.Fatalf("live creator sees channel author as %T without a direct dialog, want *tg.User", loadUsersWire(t, response.Users, author.ID))
	}
	channelExec(t, ctx, dsn, "UPDATE users SET deleted_at = now() WHERE id = $1", creator.ID)

	result, err = api.GetMessagesForTest(s, creator.ID, request)
	if err != nil {
		t.Fatalf("get forwarded message after creator deletion: %v", err)
	}
	response, ok = result.(*tg.MessagesMessages)
	if !ok {
		t.Fatalf("getMessages response after deletion = %T, want *tg.MessagesMessages", result)
	}
	if empty, ok := loadUsersWire(t, response.Users, author.ID).(*tg.UserEmpty); !ok || empty.ID != author.ID {
		t.Fatalf("deleted creator sees forwarded author as %T, want userEmpty %d", loadUsersWire(t, response.Users, author.ID), author.ID)
	}
}

func TestAcceptEncryptionDeletedParty(t *testing.T) {
	t.Parallel()
	for _, party := range []string{"initiator", "responder"} {
		t.Run(party, func(t *testing.T) {
			t.Parallel()
			s, dsn := openStoreDSN(t)
			a, b := twoUsersFor(t, s, "+15551509231", "+15551509232")
			waiting := requestChat(t, s, a, b)
			id := int32(waiting.ID) //nolint:gosec // server-allocated int32 id
			deleted := a
			if party == "responder" {
				deleted = b
			}
			channelExec(t, t.Context(), dsn, "UPDATE users SET deleted_at = now() WHERE id = $1", deleted)
			listener := notificationListener(t, dsn)
			if _, err := listener.Exec(t.Context(), "LISTEN "+store.ChannelEncryption); err != nil {
				t.Fatal(err)
			}
			_, err := api.AcceptEncryptionForTest(s, b, &tg.MessagesAcceptEncryptionRequest{
				Peer: api.InputEncryptedChat(b, id), GB: validGB(), KeyFingerprint: 12,
			})
			if err == nil || rpcMessage(t, err) != "ENCRYPTION_ID_INVALID" {
				t.Errorf("accept returned %v, want ENCRYPTION_ID_INVALID", err)
			}
			chat, err := s.SecretChatByID(t.Context(), id)
			if err != nil || chat.State != store.SecretChatRequested || chat.KeyFingerprint != 0 {
				t.Errorf("request state = %q, fingerprint = %d, err = %v", chat.State, chat.KeyFingerprint, err)
			}
			assertNoReadHistoryNotification(t, listener)
		})
	}
}
