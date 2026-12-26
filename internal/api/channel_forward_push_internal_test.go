package api

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

// A forwarded batch is one notification, and a connected subscriber gets every
// post of it from that one, album items included.
func TestForwardIntoChannelPushesEveryPost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dsn := pgtest.DSN(t)
	s, err := store.Open(ctx, dsn, pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	user := func(phone string) store.User {
		t.Helper()
		u, err := s.CreateUser(ctx, phone)
		if err != nil {
			t.Fatalf("create user: %v", err)
		}
		return u
	}
	admin, other, subscriber := user("+15555662031"), user("+15555662032"), user("+15555662033")
	channel, err := s.CreateChannel(ctx, admin.ID, "Forward push", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	hash, err := s.CreateChannelInvite(ctx, channel.ID, admin.ID)
	if err != nil {
		t.Fatalf("create invite: %v", err)
	}
	if _, _, err = s.JoinChannelByInvite(ctx, hash, subscriber.ID); err != nil {
		t.Fatalf("join channel: %v", err)
	}

	if _, _, _, _, err = s.SendMessage(ctx, other.ID, admin.ID, "text", 1, 0, 0); err != nil {
		t.Fatalf("send text: %v", err)
	}
	items := make([]store.AlbumItem, 2)
	for i, text := range []string{"album one", "album two"} {
		file, _, err := s.AllocateAndCompletePhotoFileWithDerivativesAndUploadGrant(ctx, other.ID, 10, "image/jpeg", "photo.jpg", 1<<30, time.Hour,
			func(store.File) (store.PhotoAssembly, error) {
				digest := sha256.Sum256([]byte(text))
				return store.PhotoAssembly{Dimensions: store.PhotoDimensions{Width: 640, Height: 480}, ContentSHA256: digest[:]}, nil
			})
		if err != nil {
			t.Fatalf("store photo: %v", err)
		}
		items[i] = store.AlbumItem{FileID: file.ID, AccessHash: file.AccessHash, Photo: true, RandomID: int64(2 + i), Text: text}
	}
	if _, err = s.SendUserAlbum(ctx, admin.ID, store.AlbumSend{FromID: other.ID, Items: items, GroupedID: 4, GrantTTL: time.Hour}); err != nil {
		t.Fatalf("send album: %v", err)
	}
	history, err := s.History(ctx, admin.ID, store.PeerTypeUser, other.ID, 0, 10)
	if err != nil || len(history) != 3 {
		t.Fatalf("history = %d messages, %v", len(history), err)
	}
	ids := make([]int, 0, len(history))
	for _, m := range history {
		ids = append(ids, int(m.LocalID))
	}
	slices.Sort(ids)

	log := slog.New(slog.DiscardHandler)
	h := testHandlers(s)
	u := &Updater{h: h, log: log}
	conn := &fakePushConn{}
	delivered := make(chan struct{}, 8)
	_, stop, err := store.StartListener(ctx, dsn,
		func(context.Context, int64) {},
		func(context.Context, int64, int64) {},
		func(context.Context, int64, int64) {},
		func(ctx context.Context, channelID int64) {
			u.deliverChannelPost(ctx, channelID, []int64{subscriber.ID}, func(int64) []pushConn { return []pushConn{conn} })
			delivered <- struct{}{}
		},
		func(context.Context, int64, int64) {},
		func(context.Context, int64, bool) {},
		func(context.Context, int64, int) {},
		func(context.Context, int64, int64, int64) {},
		func(context.Context, store.PeerType, int64, int32) {},
		log,
	)
	if err != nil {
		t.Fatalf("start listener: %v", err)
	}
	t.Cleanup(func() {
		if err := stop(); err != nil {
			t.Errorf("stop listener: %v", err)
		}
	})

	req := &tg.MessagesForwardMessagesRequest{
		FromPeer: InputPeerUser(admin.ID, other.ID), ID: ids, RandomID: []int64{11, 12, 13},
		ToPeer: InputPeerChannel(admin.ID, channel.ID),
	}
	var buf bin.Buffer
	if err = req.Encode(&buf); err != nil {
		t.Fatalf("encode: %v", err)
	}
	if _, err = h.handleForwardMessages(&mtproto.Request{Ctx: ctx, UserID: admin.ID, Buf: &buf}); err != nil {
		t.Fatalf("forward: %v", err)
	}
	select {
	case <-delivered:
	case <-time.After(10 * time.Second):
		t.Fatal("no channel post delivery")
	}

	var texts []string
	for _, batch := range conn.got {
		for _, update := range batch.Updates {
			up, ok := update.(*tg.UpdateNewChannelMessage)
			if !ok {
				continue
			}
			message, ok := up.Message.(*tg.Message)
			if !ok {
				t.Fatalf("pushed %T", up.Message)
			}
			texts = append(texts, message.Message)
		}
	}
	if want := []string{"text", "album one", "album two"}; !slices.Equal(texts, want) || len(conn.got) != 1 {
		t.Fatalf("pushed %q in %d batches, want %q in one", texts, len(conn.got), want)
	}
	select {
	case <-delivered:
		t.Fatal("the batch was notified twice")
	case <-time.After(200 * time.Millisecond):
	}
}
