package api_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/srp"
	"github.com/teagramhq/teagram-server/internal/store"
)

// photoAnswers is a person with a current photo and someone who meets them in a
// private chat, a basic group and a supergroup.
type photoAnswers struct {
	*galleryFixture

	chatID         int64
	groupID        int64
	viewerLocalID  int
	broadcastPosts int64
}

func newPhotoAnswers(t *testing.T, s *store.Store, dsn, ownerPhone, viewerPhone string) *photoAnswers {
	t.Helper()
	ctx := context.Background()
	w := &photoAnswers{galleryFixture: newGalleryFixtureWithStore(t, s, dsn, ownerPhone, viewerPhone)}
	w.selectCurrentPhoto(t, w.owner, w.photoID)

	chat, err := s.CreateChat(ctx, w.owner, "Crew", []int64{w.viewer})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	group, err := s.CreateChannel(ctx, w.owner, "Club", "", true)
	if err != nil {
		t.Fatalf("create supergroup: %v", err)
	}
	if _, err := s.AddChannelMembers(ctx, group.ID, w.owner, []int64{w.viewer}); err != nil {
		t.Fatalf("add supergroup member: %v", err)
	}
	w.chatID, w.groupID = chat.ID, group.ID
	w.viewerLocalID = w.post(t, w.owner)
	return w
}

// post makes author write to the viewer in all three places and returns the
// viewer's id for the private message.
func (w *photoAnswers) post(t *testing.T, author int64) int {
	t.Helper()
	ctx := context.Background()
	message, _, _, duplicate, err := w.s.SendMessage(ctx, author, w.viewer, "private", w.random(), 0, 0)
	if err != nil {
		t.Fatalf("send private message: %v", err)
	}
	if duplicate {
		t.Fatal("private message was taken for a repeat")
	}
	if _, err := api.SendMessageForTest(w.s, author, &tg.MessagesSendMessageRequest{
		Peer: api.InputPeerChat(author, w.chatID), Message: "basic group", RandomID: w.random(),
	}); err != nil {
		t.Fatalf("send basic group message: %v", err)
	}
	w.broadcastPosts++
	if _, _, _, err := w.s.PostChannelMessageAs(ctx, w.groupID, author, "supergroup", w.broadcastPosts, nil, 0); err != nil {
		t.Fatalf("post to supergroup: %v", err)
	}
	return int(message.PeerLocalID)
}

type photoAnswer struct {
	name string
	call func(t *testing.T) ([]tg.UserClass, error)
}

// answers lists every RPC and live push that describes the owner to viewer.
func (w *photoAnswers) answers(viewer int64) []photoAnswer {
	users := func(result bin.Encoder, err error) ([]tg.UserClass, error) {
		if err != nil {
			return nil, err
		}
		page, ok := result.(interface{ GetUsers() []tg.UserClass })
		if !ok {
			return nil, fmt.Errorf("answer %T has no users", result)
		}
		return page.GetUsers(), nil
	}
	history := func(peer tg.InputPeerClass) func(*testing.T) ([]tg.UserClass, error) {
		return func(*testing.T) ([]tg.UserClass, error) {
			return users(api.GetHistoryForTest(w.s, viewer, &tg.MessagesGetHistoryRequest{Peer: peer, Limit: 100}))
		}
	}
	answers := []photoAnswer{
		{"messages.getDialogs", func(*testing.T) ([]tg.UserClass, error) {
			return users(api.GetDialogsForTest(w.s, viewer))
		}},
		{"messages.getPeerDialogs", func(*testing.T) ([]tg.UserClass, error) {
			return users(api.GetPeerDialogsForTest(w.s, viewer, &tg.MessagesGetPeerDialogsRequest{
				Peers: []tg.InputDialogPeerClass{&tg.InputDialogPeer{Peer: api.InputPeerUser(viewer, w.owner)}},
			}))
		}},
		{"messages.getHistory private", history(api.InputPeerUser(viewer, w.owner))},
		{"messages.getHistory basic group", history(api.InputPeerChat(viewer, w.chatID))},
		{"messages.getHistory supergroup", history(channelPeer(viewer, w.groupID))},
		{"messages.getFullChat", func(t *testing.T) ([]tg.UserClass, error) {
			t.Helper()
			body := dispatchChatMethod(t, fullChannelDispatcher(w.s), viewer, "messages.getFullChat",
				&tg.MessagesGetFullChatRequest{ChatID: w.chatID})
			var full tg.MessagesChatFull
			if err := full.Decode(&bin.Buffer{Buf: body}); err == nil {
				return full.Users, nil
			}
			var refusal mt.RPCError
			if err := refusal.Decode(&bin.Buffer{Buf: body}); err != nil {
				t.Fatalf("decode getFullChat result: %v", err)
			}
			return nil, tgerr.New(refusal.ErrorCode, refusal.ErrorMessage)
		}},
		{"channels.getParticipants", func(*testing.T) ([]tg.UserClass, error) {
			return users(api.GetChannelParticipantsForTest(w.s, viewer, &tg.ChannelsGetParticipantsRequest{
				Channel: api.InputChannel(viewer, w.groupID), Filter: &tg.ChannelParticipantsRecent{}, Limit: 100,
			}))
		}},
		{"updates.getDifference", func(*testing.T) ([]tg.UserClass, error) {
			return users(api.GetDifferenceForTest(w.s, viewer, &tg.UpdatesGetDifferenceRequest{Date: 1}))
		}},
		{"updates.getChannelDifference", func(*testing.T) ([]tg.UserClass, error) {
			return users(api.GetChannelDifferenceForTest(w.s, viewer, &tg.UpdatesGetChannelDifferenceRequest{
				Channel: api.InputChannel(viewer, w.groupID), Filter: &tg.ChannelMessagesFilterEmpty{}, Pts: 1, Limit: 100,
			}))
		}},
		{"messages.getPeerSettings", func(*testing.T) ([]tg.UserClass, error) {
			return users(api.GetPeerSettingsForTest(w.s, viewer, &tg.MessagesGetPeerSettingsRequest{
				Peer: api.InputPeerUser(viewer, w.owner),
			}))
		}},
		{"users.getFullUser", func(*testing.T) ([]tg.UserClass, error) {
			return users(api.GetFullUserForTest(w.s, viewer, &tg.UsersGetFullUserRequest{
				ID: api.InputUser(viewer, w.owner),
			}))
		}},
		{"live private update", func(t *testing.T) ([]tg.UserClass, error) {
			t.Helper()
			return w.pushed(t, viewer, func(u *api.Updater) { u.Deliver(context.Background(), viewer) })
		}},
		{"live channel post", func(t *testing.T) ([]tg.UserClass, error) {
			t.Helper()
			return w.pushed(t, viewer, func(u *api.Updater) { u.DeliverChannelPost(context.Background(), w.groupID) })
		}},
	}
	// messages.getMessages reads the viewer's own box, so it is asked only for
	// the fixture's viewer, whose message id is known.
	if viewer == w.viewer {
		answers = append(answers, photoAnswer{"messages.getMessages", func(*testing.T) ([]tg.UserClass, error) {
			return users(api.GetMessagesForTest(w.s, viewer, &tg.MessagesGetMessagesRequest{
				ID: []tg.InputMessageClass{&tg.InputMessageID{ID: w.viewerLocalID}},
			}))
		}})
	}
	return answers
}

// pushed returns the users of the one update deliver writes to a new connection
// of viewer. Delivery returns only after its writes, so a connection with
// nothing on it by then was sent no update, which is an error.
func (w *photoAnswers) pushed(t *testing.T, viewer int64, deliver func(*api.Updater)) ([]tg.UserClass, error) {
	t.Helper()
	registry := mtproto.NewSessionRegistry()
	updater := api.NewUpdater(w.s, 2, registry, nil, pgtest.PeerDeriver())
	_, transport := newConnFor(t, registry, viewer)
	deliver(updater)
	if transport.sentMessages() == 0 {
		return nil, errors.New("no update was pushed")
	}
	var updates tg.Updates
	if err := updates.Decode(&bin.Buffer{Buf: decryptPushedFrame(t, transport.lastSentMessage())}); err != nil {
		t.Fatalf("decode pushed update: %v", err)
	}
	return updates.Users, nil
}

func resultAs[T any](t *testing.T, result bin.Encoder) T {
	t.Helper()
	typed, ok := result.(T)
	if !ok {
		t.Fatalf("result = %T, want %T", result, typed)
	}
	return typed
}

// getUsersPhoto is the reference: the photo id users.getUsers shows viewer for
// the owner, or 0 for none.
func (w *photoAnswers) getUsersPhoto(t *testing.T, viewer int64) int64 {
	t.Helper()
	result, err := api.GetUsersForTestWithRequest(w.s, viewer, &tg.UsersGetUsersRequest{
		ID: []tg.InputUserClass{api.InputUser(viewer, w.owner)},
	})
	if err != nil {
		t.Fatalf("users.getUsers: %v", err)
	}
	return userPhoto(t, resultAs[*tg.UserClassVector](t, result).Elems, w.owner)
}

// userPhoto returns the photo id the full user id carries, or 0 for none. Only
// the id and data centre may be sent, so a thumbnail fails the test.
func userPhoto(t *testing.T, users []tg.UserClass, id int64) int64 {
	t.Helper()
	user, ok := loadUsersWire(t, users, id).(*tg.User)
	if !ok {
		t.Fatalf("user %d is empty", id)
	}
	class, has := user.GetPhoto()
	if !has {
		return 0
	}
	photo, ok := class.(*tg.UserProfilePhoto)
	if !ok {
		t.Fatalf("user %d photo = %T, want *tg.UserProfilePhoto", id, class)
	}
	if len(photo.StrippedThumb) != 0 {
		t.Errorf("user %d photo carries a thumbnail", id)
	}
	return photo.PhotoID
}

func (w *photoAnswers) assertAnswers(t *testing.T, state string, viewer, want int64) {
	t.Helper()
	for _, answer := range w.answers(viewer) {
		t.Run(state+"/"+answer.name, func(t *testing.T) {
			users, err := answer.call(t)
			if err != nil {
				t.Fatal(err)
			}
			if got := userPhoto(t, users, w.owner); got != want {
				t.Errorf("owner photo = %d, want %d", got, want)
			}
		})
	}
}

func TestEveryAnswerCarriesTheOwnersPhotoForThatViewer(t *testing.T) {
	t.Parallel()
	s, dsn := openStoreDSN(t)
	w := newPhotoAnswers(t, s, dsn, "+15551564301", "+15551564302")

	visible := w.getUsersPhoto(t, w.viewer)
	if visible != w.photoID {
		t.Fatalf("users.getUsers photo = %d, want %d", visible, w.photoID)
	}
	w.assertAnswers(t, "visible", w.viewer, visible)

	w.block(t, w.viewer, w.owner)
	w.assertAnswers(t, "viewer blocked the owner", w.viewer, visible)
	w.unblock(t, w.viewer, w.owner)

	w.block(t, w.owner, w.viewer)
	if got := w.getUsersPhoto(t, w.viewer); got != 0 {
		t.Fatalf("users.getUsers shows a blocked viewer photo %d", got)
	}
	w.assertAnswers(t, "owner blocked the viewer", w.viewer, 0)
	w.unblock(t, w.owner, w.viewer)

	channelExec(t, t.Context(), dsn, "UPDATE profile_photo_state SET current_file_id = NULL WHERE user_id = $1", w.owner)
	w.assertAnswers(t, "photo removed", w.viewer, 0)
}

func TestChannelPostCarriesThePhotoEachRecipientMaySee(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	w := newPhotoAnswers(t, s, dsn, "+15551564303", "+15551564304")
	blocked := mustUser(t, s, "+15551564305").ID
	if _, err := s.AddChannelMembers(ctx, w.groupID, w.owner, []int64{blocked}); err != nil {
		t.Fatalf("add second member: %v", err)
	}
	w.block(t, w.owner, blocked)
	w.post(t, w.owner)

	registry := mtproto.NewSessionRegistry()
	updater := api.NewUpdater(s, 2, registry, nil, pgtest.PeerDeriver())
	_, seen := newConnFor(t, registry, w.viewer)
	_, hidden := newConnFor(t, registry, blocked)
	updater.DeliverChannelPost(ctx, w.groupID)

	for _, recipient := range []struct {
		viewer    int64
		transport *fakeTransport
		want      int64
	}{
		{w.viewer, seen, w.photoID},
		{blocked, hidden, 0},
	} {
		if !waitSent(recipient.transport) {
			t.Fatalf("no post pushed to %d", recipient.viewer)
		}
		var updates tg.Updates
		if err := updates.Decode(&bin.Buffer{Buf: decryptPushedFrame(t, recipient.transport.lastSentMessage())}); err != nil {
			t.Fatalf("decode pushed post: %v", err)
		}
		if got := userPhoto(t, updates.Users, w.owner); got != recipient.want {
			t.Errorf("recipient %d: owner photo = %d, want %d", recipient.viewer, got, recipient.want)
		}
	}
}

func TestAnswersForADeletedOwnerCarryNoPhoto(t *testing.T) {
	t.Parallel()
	s, dsn := openStoreDSN(t)
	w := newPhotoAnswers(t, s, dsn, "+15551564306", "+15551564307")
	answers := w.answers(w.viewer)
	channelExec(t, t.Context(), dsn, "UPDATE users SET deleted_at = now() WHERE id = $1", w.owner)

	for _, answer := range answers {
		t.Run(answer.name, func(t *testing.T) {
			users, err := answer.call(t)
			if err != nil {
				t.Fatal(err)
			}
			for _, class := range users {
				if user, ok := class.(*tg.User); ok && user.ID == w.owner {
					if photo, has := user.GetPhoto(); has {
						t.Errorf("deleted owner photo = %v, want none", photo)
					}
				}
			}
		})
	}
}

func TestDeletedOwnersPhotosCannotBeListedOrDownloaded(t *testing.T) {
	t.Parallel()
	f := newGalleryFixture(t, "+15551564308", "+15551564309")
	current := f.addStoredPhotoWithDerivative(t, f.owner, galleryPayload, []byte("preview"))
	f.addEntry(t, f.owner, current)
	f.selectCurrentPhoto(t, f.owner, current)

	list := &tg.PhotosGetUserPhotosRequest{UserID: api.InputUser(f.viewer, f.owner), Limit: 10}
	result, err := api.GetUserPhotosForTest(f.s, f.viewer, list)
	if err != nil {
		t.Fatalf("list before deletion: %v", err)
	}
	listed := listedProfilePhotos(t, resultAs[tg.PhotosPhotosClass](t, result))
	if len(listed) != 2 {
		t.Fatalf("listed %d photos before deletion, want 2", len(listed))
	}
	channelExec(t, t.Context(), f.dsn, "UPDATE users SET deleted_at = now() WHERE id = $1", f.owner)

	result, err = api.GetUserPhotosForTest(f.s, f.viewer, list)
	if err != nil {
		t.Fatalf("list after deletion: %v", err)
	}
	if after := listedProfilePhotos(t, resultAs[tg.PhotosPhotosClass](t, result)); len(after) != 0 {
		t.Errorf("listed %d photos of a deleted account, want none", len(after))
	}
	for _, photo := range listed {
		assertGalleryLocationInvalid(t, f.s, f.blobs, f.viewer, galleryPhotoLocation(photo, ""), "gallery original")
		if photo.ID == current {
			assertGalleryLocationInvalid(t, f.s, f.blobs, f.viewer, galleryPhotoLocation(photo, "m"), "gallery smaller size")
		}
	}
	for _, big := range []bool{true, false} {
		assertPeerPhotoLocationInvalid(t, f, &tg.InputPeerPhotoFileLocation{
			Peer: api.InputPeerUser(f.viewer, f.owner), PhotoID: current, Big: big,
		}, "current photo")
	}
}

func TestEveryAnswerFailsWhenThePhotoCannotBeLookedUp(t *testing.T) {
	t.Parallel()
	s, dsn := openStoreDSN(t)
	w := newPhotoAnswers(t, s, dsn, "+15551564310", "+15551564311")
	answers := w.answers(w.viewer)
	channelExec(t, t.Context(), dsn, "ALTER TABLE profile_photo_state RENAME TO profile_photo_state_gone")

	// For a live answer the error means that nothing was written.
	for _, answer := range answers {
		t.Run(answer.name, func(t *testing.T) {
			if users, err := answer.call(t); err == nil {
				t.Errorf("answered with %d users, want an error", len(users))
			}
		})
	}
}

func TestPhotoLookupsDoNotGrowWithTheNumberOfUsers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tracer := &historyQueryCounter{}
	s, dsn := openStoreDSNWithOptions(t, store.WithQueryTracer(tracer))
	w := newPhotoAnswers(t, s, dsn, "+15551564312", "+15551564313")

	addAuthor := func(phone string) {
		t.Helper()
		author := mustUser(t, s, phone).ID
		photo := w.addStoredPhoto(t, author)
		w.addEntry(t, author, photo)
		w.selectCurrentPhoto(t, author, photo)
		if _, _, _, err := s.AddChatUser(ctx, w.chatID, author, w.owner); err != nil {
			t.Fatalf("add chat member: %v", err)
		}
		if _, err := s.AddChannelMembers(ctx, w.groupID, w.owner, []int64{author}); err != nil {
			t.Fatalf("add supergroup member: %v", err)
		}
		w.post(t, author)
	}
	statements := func() map[string]int {
		t.Helper()
		counts := map[string]int{}
		for _, answer := range w.answers(w.viewer) {
			tracer.reset()
			if _, err := answer.call(t); err != nil {
				t.Fatalf("%s: %v", answer.name, err)
			}
			counts[answer.name] = tracer.total()
		}
		return counts
	}

	addAuthor("+15551564314")
	few := statements()
	for _, phone := range []string{"+15551564315", "+15551564316", "+15551564317", "+15551564318", "+15551564319"} {
		addAuthor(phone)
	}
	many := statements()
	if !reflect.DeepEqual(few, many) {
		t.Errorf("statements grew with the number of users: few=%v many=%v", few, many)
	}
}

// Someone the viewer no longer shares anything with stays userEmpty wherever an
// answer still names them, photo or not.
func TestAnswersKeepAnUnrelatedUserEmpty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	w := newPhotoAnswers(t, s, dsn, "+15551564322", "+15551564323")

	former := mustUser(t, s, "+15551564324").ID
	photo := w.addStoredPhoto(t, former)
	w.addEntry(t, former, photo)
	w.selectCurrentPhoto(t, former, photo)
	if _, _, _, err := s.AddChatUser(ctx, w.chatID, former, w.owner); err != nil {
		t.Fatalf("add chat member: %v", err)
	}
	if _, err := s.AddChannelMembers(ctx, w.groupID, w.owner, []int64{former}); err != nil {
		t.Fatalf("add supergroup member: %v", err)
	}
	if _, err := api.SendMessageForTest(s, former, &tg.MessagesSendMessageRequest{
		Peer: api.InputPeerChat(former, w.chatID), Message: "leaving", RandomID: w.random(),
	}); err != nil {
		t.Fatalf("send basic group message: %v", err)
	}
	w.broadcastPosts++
	if _, _, _, err := s.PostChannelMessageAs(ctx, w.groupID, former, "leaving", w.broadcastPosts, nil, 0); err != nil {
		t.Fatalf("post to supergroup: %v", err)
	}
	if _, _, _, err := s.RemoveChatUser(ctx, w.chatID, former, w.owner); err != nil {
		t.Fatalf("remove chat member: %v", err)
	}
	if _, err := s.LeaveChannel(ctx, w.groupID, former); err != nil {
		t.Fatalf("leave supergroup: %v", err)
	}

	named := map[string]bool{}
	for _, answer := range w.answers(w.viewer) {
		t.Run(answer.name, func(t *testing.T) {
			users, err := answer.call(t)
			if err != nil {
				t.Fatal(err)
			}
			for _, class := range users {
				if class.GetID() != former {
					continue
				}
				named[answer.name] = true
				if _, ok := class.(*tg.UserEmpty); !ok {
					t.Errorf("former member = %T, want *tg.UserEmpty", class)
				}
			}
		})
	}
	for _, name := range []string{
		"messages.getDialogs", "messages.getHistory basic group", "messages.getHistory supergroup",
		"updates.getDifference", "updates.getChannelDifference", "live private update",
	} {
		if !named[name] {
			t.Errorf("%s did not name the former member", name)
		}
	}
}

func TestBasicGroupHistoryReadsPhotosWithItsUsers(t *testing.T) {
	t.Parallel()
	s, dsn := openStoreDSN(t)
	w := newPhotoAnswers(t, s, dsn, "+15551564327", "+15551564328")
	// The page and its users come from one snapshot, so a photo removed while it
	// is being read is still the one that goes with them.
	store.SetChatHistorySnapshotHook(s, func() {
		store.SetChatHistorySnapshotHook(s, nil)
		channelExec(t, t.Context(), dsn, "UPDATE profile_photo_state SET current_file_id = NULL WHERE user_id = $1", w.owner)
	})
	t.Cleanup(func() { store.SetChatHistorySnapshotHook(s, nil) })

	result, err := api.GetHistoryForTest(s, w.viewer, &tg.MessagesGetHistoryRequest{
		Peer: api.InputPeerChat(w.viewer, w.chatID), Limit: 100,
	})
	if err != nil {
		t.Fatalf("messages.getHistory: %v", err)
	}
	users := resultAs[*tg.MessagesMessages](t, result).Users
	if got := userPhoto(t, users, w.owner); got != w.photoID {
		t.Errorf("owner photo = %d, want %d from the history snapshot", got, w.photoID)
	}
}

// An answer built from six statements or fewer cannot take one more for the
// photo, so these are held to the counts they had before it was sent.
func TestSmallAnswersTakeNoStatementForThePhoto(t *testing.T) {
	t.Parallel()
	tracer := &historyQueryCounter{}
	s, dsn := openStoreDSNWithOptions(t, store.WithQueryTracer(tracer))
	f := newGalleryFixtureWithStore(t, s, dsn, "+15551564329", "+15551564330")
	f.selectCurrentPhoto(t, f.owner, f.photoID)

	answer := func(name string, statements int, call func() (bin.Encoder, error)) bin.Encoder {
		t.Helper()
		tracer.reset()
		result, err := call()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := tracer.total(); got != statements {
			t.Errorf("%s took %d statements, want %d", name, got, statements)
		}
		return result
	}

	result := answer("messages.getPeerSettings of self", 4, func() (bin.Encoder, error) {
		return api.GetPeerSettingsForTest(s, f.owner, &tg.MessagesGetPeerSettingsRequest{Peer: &tg.InputPeerSelf{}})
	})
	users := resultAs[*tg.MessagesPeerSettings](t, result).Users
	if got := userPhoto(t, users, f.owner); got != f.photoID {
		t.Errorf("own photo = %d, want %d", got, f.photoID)
	}
	for name, lookup := range map[string]struct {
		ids        []tg.InputMessageClass
		statements int
	}{
		"messages.getMessages of nothing":           {nil, 0},
		"messages.getMessages of a missing message": {[]tg.InputMessageClass{&tg.InputMessageID{ID: 999999}}, 3},
	} {
		answer(name, lookup.statements, func() (bin.Encoder, error) {
			return api.GetMessagesForTest(s, f.viewer, &tg.MessagesGetMessagesRequest{ID: lookup.ids})
		})
	}
}

func TestSignInAnswerCarriesTheCurrentPhoto(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newGalleryFixture(t, "+15551564325", "+15551564326")
	f.selectCurrentPhoto(t, f.owner, f.photoID)

	const password = "photo password"
	algo := &tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow{
		Salt1: make([]byte, 32), Salt2: make([]byte, 32), G: srp.G, P: srp.PBytes(),
	}
	verifier, err := auth.NewPasswordHash([]byte(password), algo)
	if err != nil {
		t.Fatalf("make verifier: %v", err)
	}
	if err := f.s.UpsertPassword(ctx, store.UserPassword{
		UserID: f.owner, Salt1: algo.Salt1, Salt2: algo.Salt2, Verifier: verifier,
	}); err != nil {
		t.Fatalf("store password: %v", err)
	}
	authKeyID := [8]byte{7: 0x49}
	keyID := mtproto.AuthKeyIDInt64(authKeyID)
	if err := f.s.SaveAuthKey(ctx, keyID, []byte("test auth key")); err != nil {
		t.Fatalf("save auth key: %v", err)
	}
	if err := f.s.SetPendingUser(ctx, keyID, f.owner); err != nil {
		t.Fatalf("set pending user: %v", err)
	}

	handlers := api.SharedHandlersForTest(f.s)
	request := func(body bin.Encoder) *mtproto.Request {
		t.Helper()
		var buf bin.Buffer
		if err := body.Encode(&buf); err != nil {
			t.Fatalf("encode request: %v", err)
		}
		return &mtproto.Request{Ctx: ctx, AuthKeyID: authKeyID, Buf: &buf}
	}
	checkPassword := func() (bin.Encoder, error) {
		t.Helper()
		result, err := api.HandleGetPassword(handlers, request(&tg.AccountGetPasswordRequest{}))
		if err != nil {
			t.Fatalf("account.getPassword: %v", err)
		}
		state := resultAs[*tg.AccountPassword](t, result)
		proof, err := auth.PasswordHash([]byte(password), state.SRPID, state.SRPB, state.SecureRandom, state.CurrentAlgo)
		if err != nil {
			t.Fatalf("make SRP proof: %v", err)
		}
		return api.HandleCheckPassword(handlers, request(&tg.AuthCheckPasswordRequest{Password: proof}))
	}

	channelExec(t, ctx, f.dsn, "ALTER TABLE profile_photo_state RENAME TO profile_photo_state_gone")
	_, err = checkPassword()
	if got := rpcMessage(t, err); got != "INTERNAL" {
		t.Fatalf("auth.checkPassword without the photo lookup = %s, want INTERNAL", got)
	}
	// A refused sign-in authorizes nothing: the login stays pending.
	key, found, err := f.s.AuthKeyByID(ctx, keyID)
	if err != nil || !found {
		t.Fatalf("load auth key: found=%t err=%v", found, err)
	}
	if key.UserID != 0 {
		t.Fatalf("auth key is bound to %d after a refused sign-in, want unbound", key.UserID)
	}
	channelExec(t, ctx, f.dsn, "ALTER TABLE profile_photo_state_gone RENAME TO profile_photo_state")

	result, err := checkPassword()
	if err != nil {
		t.Fatalf("auth.checkPassword: %v", err)
	}
	signedIn := []tg.UserClass{resultAs[*tg.AuthAuthorization](t, result).User}
	if got := userPhoto(t, signedIn, f.owner); got != f.photoID {
		t.Errorf("sign-in photo = %d, want %d", got, f.photoID)
	}
}
