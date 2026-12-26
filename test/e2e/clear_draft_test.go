package e2e_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/store"
)

type draftChat struct {
	name  string
	input tg.InputPeerClass
	peer  tg.PeerClass
}

// TestSendClearsCloudDraft covers every place a send commits: each send kind
// has its own path for private chats, groups, channels and Saved Messages.
func TestSendClearsCloudDraft(t *testing.T) {
	t.Parallel()
	f := newSmokeFixture(t)
	const phoneA, phoneB = "+15551056271", "+15551056272"
	seedSmokeUsers(t, f, phoneA, phoneB)
	a1 := newSmokeClient(t, f, "clear draft sender", phoneA)
	a2 := newSmokeClient(t, f, "clear draft sender second session", phoneA)
	b := dialogPinUser(t, f, phoneB)
	seedDialogPinDM(t, f, a1.id, b.ID, 1056270001)
	seedDialogPinDM(t, f, a1.id, a1.id, 1056270002)
	group, err := f.store.CreateChat(f.ctx, a1.id, "clear draft group", []int64{b.ID})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	if _, _, _, err = f.store.SendChatMessage(f.ctx, store.FanOut{
		ChatID: group.ID, FromID: a1.id, Text: "group seed", RandomID: 1056270003,
	}); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	channel, err := f.store.CreateChannel(f.ctx, a1.id, "clear draft channel", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	chats := []draftChat{
		{name: "private", input: peerUser(a1.id, b.ID), peer: &tg.PeerUser{UserID: b.ID}},
		{name: "saved", input: peerUser(a1.id, a1.id), peer: &tg.PeerUser{UserID: a1.id}},
		{name: "group", input: &tg.InputPeerChat{ChatID: group.ID}, peer: &tg.PeerChat{ChatID: group.ID}},
		{name: "channel", input: peerChannel(a1.id, channel.ID), peer: &tg.PeerChannel{ChannelID: channel.ID}},
	}

	var sticker *tg.Document
	if err := a1.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
		result, err := api.MessagesGetStickerSet(ctx, &tg.MessagesGetStickerSetRequest{
			Stickerset: &tg.InputStickerSetShortName{ShortName: "twemoji_reactions"},
		})
		if err != nil {
			return err
		}
		set, ok := result.(*tg.MessagesStickerSet)
		if !ok || len(set.Documents) == 0 {
			return fmt.Errorf("getStickerSet = %T, want documents", result)
		}
		if sticker, ok = set.Documents[0].(*tg.Document); !ok {
			return fmt.Errorf("sticker = %T, want *tg.Document", set.Documents[0])
		}
		return nil
	}); err != nil {
		t.Fatalf("load sticker: %v", err)
	}

	nextID := int64(1056271000)
	newID := func() int64 { nextID++; return nextID }
	// Each kind returns one request, so a second invocation of it is an exact
	// transport retry.
	kinds := []struct {
		name    string
		request func(t *testing.T, chat draftChat) bin.Encoder
	}{
		{name: "text", request: func(_ *testing.T, chat draftChat) bin.Encoder {
			return &tg.MessagesSendMessageRequest{Peer: chat.input, Message: "hello", RandomID: newID(), ClearDraft: true}
		}},
		{name: "photo", request: func(t *testing.T, chat draftChat) bin.Encoder {
			t.Helper()
			return &tg.MessagesSendMediaRequest{
				Peer: chat.input, Media: uploadedDraftPhoto(t, f.ctx, a1, newID()),
				Message: "photo", RandomID: newID(), ClearDraft: true,
			}
		}},
		{name: "sticker", request: func(_ *testing.T, chat draftChat) bin.Encoder {
			return &tg.MessagesSendMediaRequest{
				Peer:     chat.input,
				Media:    &tg.InputMediaDocument{ID: &tg.InputDocument{ID: sticker.ID, AccessHash: sticker.AccessHash}},
				RandomID: newID(), ClearDraft: true,
			}
		}},
		{name: "poll", request: func(_ *testing.T, chat draftChat) bin.Encoder {
			return &tg.MessagesSendMediaRequest{
				Peer: chat.input, RandomID: newID(), ClearDraft: true,
				Media: &tg.InputMediaPoll{Poll: tg.Poll{
					Question: tg.TextWithEntities{Text: "question"},
					Answers: []tg.PollAnswerClass{
						&tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "yes"}},
						&tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "no"}},
					},
				}},
			}
		}},
		{name: "album", request: func(t *testing.T, chat draftChat) bin.Encoder {
			t.Helper()
			items := make([]tg.InputSingleMedia, 2)
			for i := range items {
				items[i] = tg.InputSingleMedia{
					Media:    storedDraftPhoto(t, f.ctx, a1, chat.input, newID()),
					RandomID: newID(), Message: "album",
				}
			}
			return &tg.MessagesSendMultiMediaRequest{Peer: chat.input, MultiMedia: items, ClearDraft: true}
		}},
	}

	for _, chat := range chats {
		for _, kind := range kinds {
			t.Run(chat.name+" "+kind.name, func(t *testing.T) {
				request := kind.request(t, chat)
				saveDraftOnBothSessions(t, f.ctx, a1, a2, chat, "hello")
				send := func() error {
					return a1.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
						var result tg.UpdatesBox
						return api.Invoker().Invoke(ctx, request, &result)
					})
				}

				if err := send(); err != nil {
					t.Fatalf("send: %v", err)
				}
				if message, ok := allDraftMessage(t, f.ctx, a2, chat.peer); ok {
					t.Fatalf("getAllDrafts after send still returns %q", message)
				}
				listed, err := getDialogs(a2, f.ctx, 0, 20, false)
				if err != nil {
					t.Fatalf("getDialogs after send: %v", err)
				}
				assertNoPeerDraftInDialogs(t, listed, chat.peer)
				for _, client := range []*smokeClient{a1, a2} {
					update := recvOrCtx(t, f.ctx, client.push.drafts, "draft clear push")
					if _, ok := update.Draft.(*tg.DraftMessageEmpty); !ok || !sameDraftPeer(update.Peer, chat.peer) {
						t.Fatalf("draft clear push = %T for %T, want *tg.DraftMessageEmpty", update.Draft, update.Peer)
					}
				}

				saveDraftOnBothSessions(t, f.ctx, a1, a2, chat, "written later")
				if err := send(); err != nil {
					t.Fatalf("retry send: %v", err)
				}
				if message, ok := allDraftMessage(t, f.ctx, a2, chat.peer); !ok || message != "written later" {
					t.Fatalf("draft after retry = %q (present %v), want %q", message, ok, "written later")
				}
				assertNoCloudDraftPush(t, f.ctx, a1, a2, "retried send")
			})
		}
	}
}

func TestSendKeepsCloudDraft(t *testing.T) {
	t.Parallel()
	f := newSmokeFixture(t)
	const phoneA, phoneB = "+15551056281", "+15551056282"
	seedSmokeUsers(t, f, phoneA, phoneB)
	a1 := newSmokeClient(t, f, "keep draft sender", phoneA)
	a2 := newSmokeClient(t, f, "keep draft sender second session", phoneA)
	b := dialogPinUser(t, f, phoneB)
	seedDialogPinDM(t, f, a1.id, b.ID, 1056280001)
	seedDialogPinDM(t, f, a1.id, a1.id, 1056280002)
	private := draftChat{input: peerUser(a1.id, b.ID), peer: &tg.PeerUser{UserID: b.ID}}
	saved := draftChat{input: peerUser(a1.id, a1.id), peer: &tg.PeerUser{UserID: a1.id}}

	channel, err := f.store.CreateChannel(f.ctx, b.ID, "keep draft channel", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	invite, err := f.store.CreateChannelInvite(f.ctx, channel.ID, b.ID)
	if err != nil {
		t.Fatalf("create invite: %v", err)
	}
	if _, _, err = f.store.JoinChannelByInvite(f.ctx, invite, a1.id); err != nil {
		t.Fatalf("join channel: %v", err)
	}
	readOnly := draftChat{input: peerChannel(a1.id, channel.ID), peer: &tg.PeerChannel{ChannelID: channel.ID}}

	send := func(request *tg.MessagesSendMessageRequest) error {
		return a1.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
			_, err := api.MessagesSendMessage(ctx, request)
			return err
		})
	}
	wantDraft := func(t *testing.T, ownerID int64, peerType store.PeerType, peerID int64, want string) {
		t.Helper()
		drafts, err := f.store.CloudDraftsForPeers(f.ctx, ownerID, []store.PeerDialogKey{{PeerType: peerType, PeerID: peerID}})
		if err != nil {
			t.Fatalf("read draft: %v", err)
		}
		if got := drafts[store.PeerDialogKey{PeerType: peerType, PeerID: peerID}].Message; got != want {
			t.Fatalf("draft of %d for peer %d = %q, want %q", ownerID, peerID, got, want)
		}
	}

	saveDraftOnBothSessions(t, f.ctx, a1, a2, private, "unsent")
	if err := send(&tg.MessagesSendMessageRequest{Peer: private.input, Message: "other text", RandomID: 1056280003}); err != nil {
		t.Fatalf("send without clear_draft: %v", err)
	}
	wantDraft(t, a1.id, store.PeerTypeUser, b.ID, "unsent")
	assertNoCloudDraftPush(t, f.ctx, a1, a2, "send without clear_draft")

	badReply := &tg.MessagesSendMessageRequest{Peer: private.input, Message: "refused", RandomID: 1056280004, ClearDraft: true}
	badReply.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: 999999})
	assertRPCError(t, send(badReply), "MESSAGE_ID_INVALID")
	wantDraft(t, a1.id, store.PeerTypeUser, b.ID, "unsent")

	saveDraftOnBothSessions(t, f.ctx, a1, a2, readOnly, "may not post")
	if err := send(&tg.MessagesSendMessageRequest{Peer: readOnly.input, Message: "refused", RandomID: 1056280005, ClearDraft: true}); err == nil {
		t.Fatal("subscriber posted to a broadcast channel, want refusal")
	}
	wantDraft(t, a1.id, store.PeerTypeChannel, channel.ID, "may not post")
	assertNoCloudDraftPush(t, f.ctx, a1, a2, "refused send")

	// Only the sender's draft for the target chat goes.
	saveDraftOnBothSessions(t, f.ctx, a1, a2, saved, "note to self")
	if _, _, err := f.store.SaveCloudDraft(f.ctx, b.ID, store.PeerTypeUser, a1.id, "peer's own draft", false, 0); err != nil {
		t.Fatalf("save peer draft: %v", err)
	}
	// Spend the whole draft-save budget: a clear through a send must not need it.
	for i := 0; ; i++ {
		_, _, err := f.store.SaveCloudDraft(f.ctx, a1.id, store.PeerTypeUser, b.ID, "unsent", false, 0)
		if errors.Is(err, store.ErrCloudDraftRateLimited) {
			break
		}
		if err != nil {
			t.Fatalf("spend draft save budget: %v", err)
		}
		if i > 1000 {
			t.Fatal("draft save budget never ran out")
		}
	}
	if err := saveCloudDraft(a1, f.ctx, &tg.MessagesSaveDraftRequest{Peer: private.input, Message: "over budget"}); err == nil {
		t.Fatal("saveDraft over budget succeeded, want FLOOD_WAIT")
	}
	if err := send(&tg.MessagesSendMessageRequest{Peer: private.input, Message: "unsent", RandomID: 1056280006, ClearDraft: true}); err != nil {
		t.Fatalf("send with clear_draft: %v", err)
	}
	wantDraft(t, a1.id, store.PeerTypeUser, b.ID, "")
	wantDraft(t, a1.id, store.PeerTypeUser, a1.id, "note to self")
	wantDraft(t, a1.id, store.PeerTypeChannel, channel.ID, "may not post")
	wantDraft(t, b.ID, store.PeerTypeUser, a1.id, "peer's own draft")
}

func TestSendSucceedsWhenDraftClearFails(t *testing.T) {
	t.Parallel()
	f := newSmokeFixture(t)
	const phoneA, phoneB = "+15551056291", "+15551056292"
	seedSmokeUsers(t, f, phoneA, phoneB)
	a := newSmokeClient(t, f, "failing clear sender", phoneA)
	b := dialogPinUser(t, f, phoneB)
	seedDialogPinDM(t, f, a.id, b.ID, 1056290001)
	if _, _, err := f.store.SaveCloudDraft(f.ctx, a.id, store.PeerTypeUser, b.ID, "stuck", false, 0); err != nil {
		t.Fatalf("save draft: %v", err)
	}
	conn, err := pgx.Connect(f.ctx, f.dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() {
		if err := conn.Close(f.ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	}()
	if _, err := conn.Exec(f.ctx, `
		CREATE FUNCTION refuse_draft_delete() RETURNS trigger LANGUAGE plpgsql
		AS $$ BEGIN RAISE EXCEPTION 'draft delete refused'; END $$;
		CREATE TRIGGER refuse_draft_delete BEFORE DELETE ON cloud_drafts
		FOR EACH ROW EXECUTE FUNCTION refuse_draft_delete();
	`); err != nil {
		t.Fatalf("make draft deletes fail: %v", err)
	}

	var result tg.UpdatesClass
	if err := a.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
		var err error
		result, err = api.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
			Peer: peerUser(a.id, b.ID), Message: "stuck", RandomID: 1056290002, ClearDraft: true,
		})
		return err
	}); err != nil {
		t.Fatalf("send while the draft cannot be cleared: %v", err)
	}
	if updates, ok := result.(*tg.Updates); !ok || len(updates.Updates) != 2 {
		t.Fatalf("send result = %#v, want the sent message", result)
	}
	if message, ok := allDraftMessage(t, f.ctx, a, &tg.PeerUser{UserID: b.ID}); !ok || message != "stuck" {
		t.Fatalf("draft = %q (present %v), want it kept", message, ok)
	}
}

func saveDraftOnBothSessions(t *testing.T, ctx context.Context, a1, a2 *smokeClient, chat draftChat, message string) {
	t.Helper()
	if err := saveCloudDraft(a1, ctx, &tg.MessagesSaveDraftRequest{Peer: chat.input, Message: message}); err != nil {
		t.Fatalf("save draft %q: %v", message, err)
	}
	for _, client := range []*smokeClient{a1, a2} {
		assertCloudDraftUpdateForPeer(t, recvOrCtx(t, ctx, client.push.drafts, "saved draft push"), chat.peer, message)
	}
}

func allDraftMessage(t *testing.T, ctx context.Context, client *smokeClient, peer tg.PeerClass) (string, bool) {
	t.Helper()
	var result tg.UpdatesClass
	if err := client.call(ctx, func(ctx context.Context, api *tg.Client) error {
		var err error
		result, err = api.MessagesGetAllDrafts(ctx)
		return err
	}); err != nil {
		t.Fatalf("getAllDrafts: %v", err)
	}
	updates, ok := result.(*tg.Updates)
	if !ok {
		t.Fatalf("getAllDrafts = %T, want *tg.Updates", result)
	}
	for _, raw := range updates.Updates {
		update, ok := raw.(*tg.UpdateDraftMessage)
		if !ok || !sameDraftPeer(update.Peer, peer) {
			continue
		}
		if draft, ok := update.Draft.(*tg.DraftMessage); ok {
			return draft.Message, true
		}
	}
	return "", false
}

func uploadedDraftPhoto(t *testing.T, ctx context.Context, client *smokeClient, fileID int64) *tg.InputMediaUploadedPhoto {
	t.Helper()
	var body bytes.Buffer
	if err := jpeg.Encode(&body, image.NewRGBA(image.Rect(0, 0, 64, 64)), nil); err != nil {
		t.Fatalf("encode photo: %v", err)
	}
	parts := uploadSmokeMediaParts(t, ctx, client, fileID, body.Bytes(), 1<<19)
	return &tg.InputMediaUploadedPhoto{File: &tg.InputFile{
		ID: fileID, Parts: parts, Name: "draft.jpg", MD5Checksum: smokePhotoMD5(body.Bytes()),
	}}
}

func storedDraftPhoto(t *testing.T, ctx context.Context, client *smokeClient, peer tg.InputPeerClass, fileID int64) *tg.InputMediaPhoto {
	t.Helper()
	media := uploadedDraftPhoto(t, ctx, client, fileID)
	var result tg.MessageMediaClass
	if err := client.call(ctx, func(ctx context.Context, api *tg.Client) error {
		var err error
		result, err = api.MessagesUploadMedia(ctx, &tg.MessagesUploadMediaRequest{Peer: peer, Media: media})
		return err
	}); err != nil {
		t.Fatalf("uploadMedia: %v", err)
	}
	stored, ok := result.(*tg.MessageMediaPhoto)
	if !ok {
		t.Fatalf("uploadMedia = %T, want *tg.MessageMediaPhoto", result)
	}
	photo, ok := stored.Photo.(*tg.Photo)
	if !ok {
		t.Fatalf("uploadMedia photo = %T, want *tg.Photo", stored.Photo)
	}
	return &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: photo.ID, AccessHash: photo.AccessHash, FileReference: photo.FileReference}}
}

// TestSendKeepsDraftSavedWhileSending rewrites the draft as the message is
// stored, standing in for another device that saves while the send is finishing.
// One case per send method.
func TestSendKeepsDraftSavedWhileSending(t *testing.T) {
	t.Parallel()
	f := newSmokeFixture(t)
	const phoneA, phoneB = "+15551056301", "+15551056302"
	seedSmokeUsers(t, f, phoneA, phoneB)
	a1 := newSmokeClient(t, f, "racing draft sender", phoneA)
	a2 := newSmokeClient(t, f, "racing draft sender second session", phoneA)
	b := dialogPinUser(t, f, phoneB)
	seedDialogPinDM(t, f, a1.id, b.ID, 1056300001)
	group, err := f.store.CreateChat(f.ctx, a1.id, "racing draft group", []int64{b.ID})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	if _, _, _, err = f.store.SendChatMessage(f.ctx, store.FanOut{
		ChatID: group.ID, FromID: a1.id, Text: "group seed", RandomID: 1056300002,
	}); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	channel, err := f.store.CreateChannel(f.ctx, a1.id, "racing draft channel", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	conn, err := pgx.Connect(f.ctx, f.dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() {
		if err := conn.Close(f.ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	}()
	if _, err := conn.Exec(f.ctx, `
		CREATE FUNCTION rewrite_draft() RETURNS trigger LANGUAGE plpgsql
		AS $$ BEGIN
			UPDATE cloud_drafts SET message = 'saved while sending', updated_at = clock_timestamp();
			RETURN NEW;
		END $$;
		CREATE TRIGGER rewrite_draft AFTER INSERT ON messages FOR EACH ROW EXECUTE FUNCTION rewrite_draft();
		CREATE TRIGGER rewrite_draft AFTER INSERT ON channel_messages FOR EACH ROW EXECUTE FUNCTION rewrite_draft();
	`); err != nil {
		t.Fatalf("rewrite drafts on send: %v", err)
	}

	cases := []struct {
		chat    draftChat
		request func() bin.Encoder
	}{
		{
			chat: draftChat{name: "sendMessage private", input: peerUser(a1.id, b.ID), peer: &tg.PeerUser{UserID: b.ID}},
			request: func() bin.Encoder {
				return &tg.MessagesSendMessageRequest{Peer: peerUser(a1.id, b.ID), Message: "hello", RandomID: 1056300003, ClearDraft: true}
			},
		},
		{
			chat: draftChat{name: "sendMedia group", input: &tg.InputPeerChat{ChatID: group.ID}, peer: &tg.PeerChat{ChatID: group.ID}},
			request: func() bin.Encoder {
				return &tg.MessagesSendMediaRequest{
					Peer: &tg.InputPeerChat{ChatID: group.ID}, Media: uploadedDraftPhoto(t, f.ctx, a1, 1056300004),
					Message: "photo", RandomID: 1056300005, ClearDraft: true,
				}
			},
		},
		{
			chat: draftChat{name: "sendMultiMedia channel", input: peerChannel(a1.id, channel.ID), peer: &tg.PeerChannel{ChannelID: channel.ID}},
			request: func() bin.Encoder {
				peer := peerChannel(a1.id, channel.ID)
				return &tg.MessagesSendMultiMediaRequest{Peer: peer, ClearDraft: true, MultiMedia: []tg.InputSingleMedia{
					{Media: storedDraftPhoto(t, f.ctx, a1, peer, 1056300006), RandomID: 1056300007},
					{Media: storedDraftPhoto(t, f.ctx, a1, peer, 1056300008), RandomID: 1056300009},
				}}
			},
		},
	}
	for _, tc := range cases {
		request := tc.request()
		saveDraftOnBothSessions(t, f.ctx, a1, a2, tc.chat, "hello")
		if err := a1.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
			var result tg.UpdatesBox
			return api.Invoker().Invoke(ctx, request, &result)
		}); err != nil {
			t.Fatalf("%s: %v", tc.chat.name, err)
		}
		if message, ok := allDraftMessage(t, f.ctx, a2, tc.chat.peer); !ok || message != "saved while sending" {
			t.Errorf("%s: draft after send = %q (present %v), want %q", tc.chat.name, message, ok, "saved while sending")
		}
		assertNoCloudDraftPush(t, f.ctx, a1, a2, tc.chat.name)
	}
}
