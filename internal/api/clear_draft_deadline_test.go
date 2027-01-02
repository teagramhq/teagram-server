package api_test

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"log/slog"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/tg"
	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/peerhash"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

// A draft delete that hangs past the RPC deadline and then fails must not turn a
// stored message into an error: nothing the reply needs may run after it.
func TestSlowDraftClearPastRPCDeadlineKeepsSendAccepted(t *testing.T) {
	t.Parallel()
	const rpcDeadline, deleteDelay = 2 * time.Second, "2.5"
	ctx := context.Background()
	blobs := newBlobs(t)
	s, dsn := openStoreDSNWithOptions(t, store.WithBlobStore(blobs))
	sender, err := s.CreateUser(ctx, "+15551056401")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := s.CreateUser(ctx, "+15551056402")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err = s.SendMessage(ctx, sender.ID, peer.ID, "seed", 1056400001, 0, 0); err != nil {
		t.Fatal(err)
	}
	group, err := s.CreateChat(ctx, sender.ID, "slow clear group", []int64{peer.ID})
	if err != nil {
		t.Fatal(err)
	}
	channel, err := s.CreateChannel(ctx, sender.ID, "slow clear channel", "", false)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := api.New(
		s, 2, &tg.Config{}, slog.New(slog.DiscardHandler), false,
		1<<20, blobs, api.TestMaxUserStorageBytes, pgtest.PeerDeriver(), pgtest.PhotoDeriver(),
		config.DefaultRateLimits(), config.RegistrationInvite,
	)
	call := func(t *testing.T, callCtx context.Context, req bin.Encoder) []byte {
		t.Helper()
		key := testKey()
		transport := &settingsDispatcherTransport{}
		var body bin.Buffer
		if err := req.Encode(&body); err != nil {
			t.Fatalf("encode request: %v", err)
		}
		const msgID = int64(1 << 32)
		conn := mtproto.NewTestConn(transport, key)
		declareCurrentLayer(t, conn)
		if err := dispatcher.OnMessage(conn, &mtproto.Request{
			KeyKind: mtproto.AuthKeyPermanent, AuthKeyID: key.ID, UserID: sender.ID,
			MsgID: msgID, Buf: &body, Ctx: callCtx,
		}); err != nil {
			t.Fatalf("dispatch: %v", err)
		}
		response := transport.result(t, key, msgID)
		rpc := &mt.RPCError{}
		if err := rpc.Decode(&bin.Buffer{Buf: response}); err == nil {
			t.Fatalf("rpc error %d %q", rpc.ErrorCode, rpc.ErrorMessage)
		}
		return response
	}

	privatePeer := &tg.InputPeerUser{UserID: peer.ID, AccessHash: pgtest.PeerDeriver().Derive(sender.ID, peerhash.KindUser, peer.ID)}
	channelPeer := &tg.InputPeerChannel{ChannelID: channel.ID, AccessHash: pgtest.PeerDeriver().Derive(sender.ID, peerhash.KindChannel, channel.ID)}

	var photo bytes.Buffer
	if err := jpeg.Encode(&photo, image.NewRGBA(image.Rect(0, 0, 64, 64)), nil); err != nil {
		t.Fatal(err)
	}
	album := make([]tg.InputSingleMedia, 2)
	for i := range album {
		fileID := int64(1056400100 + i)
		call(t, ctx, &tg.UploadSaveFilePartRequest{FileID: fileID, Bytes: photo.Bytes()})
		response := call(t, ctx, &tg.MessagesUploadMediaRequest{
			Peer:  channelPeer,
			Media: &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: fileID, Parts: 1, Name: "slow.jpg"}},
		})
		media, err := tg.DecodeMessageMedia(&bin.Buffer{Buf: response})
		if err != nil {
			t.Fatalf("decode uploadMedia: %v", err)
		}
		stored, ok := media.(*tg.MessageMediaPhoto)
		if !ok {
			t.Fatalf("uploadMedia = %T", media)
		}
		uploaded, ok := stored.Photo.(*tg.Photo)
		if !ok {
			t.Fatalf("uploadMedia photo = %T", stored.Photo)
		}
		album[i] = tg.InputSingleMedia{
			Media:    &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: uploaded.ID, AccessHash: uploaded.AccessHash}},
			RandomID: int64(1056400200 + i),
		}
	}

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	if _, err := conn.Exec(ctx, `
		CREATE FUNCTION stall_draft_delete() RETURNS trigger LANGUAGE plpgsql
		AS $$ BEGIN PERFORM pg_sleep(`+deleteDelay+`); RAISE EXCEPTION 'draft delete refused'; END $$;
		CREATE TRIGGER stall_draft_delete BEFORE DELETE ON cloud_drafts
		FOR EACH ROW EXECUTE FUNCTION stall_draft_delete();
	`); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		key     store.PeerDialogKey
		request bin.Encoder
	}{
		{
			name:    "sendMessage private",
			key:     store.PeerDialogKey{PeerType: store.PeerTypeUser, PeerID: peer.ID},
			request: &tg.MessagesSendMessageRequest{Peer: privatePeer, Message: "text", RandomID: 1056400002, ClearDraft: true},
		},
		{
			name:    "sendMessage group",
			key:     store.PeerDialogKey{PeerType: store.PeerTypeChat, PeerID: group.ID},
			request: &tg.MessagesSendMessageRequest{Peer: &tg.InputPeerChat{ChatID: group.ID}, Message: "text", RandomID: 1056400003, ClearDraft: true},
		},
		{
			name:    "sendMessage channel",
			key:     store.PeerDialogKey{PeerType: store.PeerTypeChannel, PeerID: channel.ID},
			request: &tg.MessagesSendMessageRequest{Peer: channelPeer, Message: "text", RandomID: 1056400004, ClearDraft: true},
		},
		{
			name: "sendMedia private",
			key:  store.PeerDialogKey{PeerType: store.PeerTypeUser, PeerID: peer.ID},
			request: &tg.MessagesSendMediaRequest{
				Peer: privatePeer, RandomID: 1056400005, ClearDraft: true,
				Media: &tg.InputMediaPoll{Poll: tg.Poll{
					Question: tg.TextWithEntities{Text: "question"},
					Answers: []tg.PollAnswerClass{
						&tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "yes"}},
						&tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "no"}},
					},
				}},
			},
		},
		{
			name:    "sendMultiMedia channel",
			key:     store.PeerDialogKey{PeerType: store.PeerTypeChannel, PeerID: channel.ID},
			request: &tg.MessagesSendMultiMediaRequest{Peer: channelPeer, MultiMedia: album, ClearDraft: true},
		},
	} {
		if _, _, err := s.SaveCloudDraft(ctx, sender.ID, tc.key.PeerType, tc.key.PeerID, "unsent", false, 0); err != nil {
			t.Fatalf("%s: save draft: %v", tc.name, err)
		}
		t.Run(tc.name, func(t *testing.T) {
			callCtx, cancel := context.WithTimeout(ctx, rpcDeadline)
			defer cancel()
			response := call(t, callCtx, tc.request)
			if callCtx.Err() == nil {
				t.Fatal("reply came before the deadline, so the delete never stalled")
			}
			if _, err := tg.DecodeUpdates(&bin.Buffer{Buf: response}); err != nil {
				t.Fatalf("decode reply: %v", err)
			}
		})
	}
}
