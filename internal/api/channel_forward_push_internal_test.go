package api

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/jackc/pgx/v5"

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

// forwardPushFixture is a channel of admin with one connected subscriber.
func forwardPushFixture(t *testing.T, opts ...store.Option) (s *store.Store, dsn string, admin, subscriber store.User, channel store.Channel) {
	t.Helper()
	ctx := context.Background()
	dsn = pgtest.DSN(t)
	s, err := store.Open(ctx, dsn, pgtest.EncKey(), append(opts, store.WithoutBlobStore())...)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	if admin, err = s.CreateUser(ctx, "+15555662041"); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if subscriber, err = s.CreateUser(ctx, "+15555662042"); err != nil {
		t.Fatalf("create subscriber: %v", err)
	}
	if channel, err = s.CreateChannel(ctx, admin.ID, "Forward push", "", false); err != nil {
		t.Fatalf("create channel: %v", err)
	}
	hash, err := s.CreateChannelInvite(ctx, channel.ID, admin.ID)
	if err != nil {
		t.Fatalf("create invite: %v", err)
	}
	if _, _, err = s.JoinChannelByInvite(ctx, hash, subscriber.ID); err != nil {
		t.Fatalf("join channel: %v", err)
	}
	return s, dsn, admin, subscriber, channel
}

func pushedPostPts(batches []*tg.Updates) []int {
	var pts []int
	for _, batch := range batches {
		for _, update := range batch.Updates {
			if up, ok := update.(*tg.UpdateNewChannelMessage); ok {
				pts = append(pts, up.Pts)
			}
		}
	}
	return pts
}

func callHandler(
	t *testing.T, handle func(*mtproto.Request) (bin.Encoder, error), userID int64, req bin.Encoder,
) bin.Encoder {
	t.Helper()
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		t.Fatalf("encode %T: %v", req, err)
	}
	result, err := handle(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf})
	if err != nil {
		t.Fatalf("%T: %v", req, err)
	}
	return result
}

// Every channel post notification names where its events start, so whichever
// one replaces it in the queue still delivers them.
func TestChannelNotificationsNameTheirFirstPts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn, admin, _, channel := forwardPushFixture(t)
	log := slog.New(slog.DiscardHandler)
	h := testHandlers(s)
	started := make(chan int, 16)
	_, stop, err := store.StartListener(ctx, dsn,
		func(context.Context, int64) {},
		func(context.Context, int64, int64) {},
		func(context.Context, int64, int64) {},
		func(ctx context.Context, channelID int64) {
			afterPts, ok := store.ChannelPostBatchFromContext(ctx)
			if !ok {
				afterPts = -1
			}
			started <- afterPts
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

	notified := func(what string, commit func()) {
		t.Helper()
		before, err := s.ChannelState(ctx, channel.ID)
		if err != nil {
			t.Fatalf("channel pts: %v", err)
		}
		commit()
		select {
		case got := <-started:
			if got != before {
				t.Errorf("%s: notification starts after pts %d, want %d", what, got, before)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: no notification", what)
		}
	}
	input := InputChannel(admin.ID, channel.ID)
	peer := InputPeerChannel(admin.ID, channel.ID)
	var ids []int
	for i := range 3 {
		notified("send", func() {
			updates, ok := callHandler(t, h.handleSendMessage, admin.ID, &tg.MessagesSendMessageRequest{
				Peer: peer, Message: "post", RandomID: int64(i + 1),
			}).(*tg.Updates)
			if !ok {
				t.Fatal("send answered no updates")
			}
			for _, update := range updates.Updates {
				if up, ok := update.(*tg.UpdateMessageID); ok {
					ids = append(ids, up.ID)
				}
			}
		})
	}
	if len(ids) != 3 {
		t.Fatalf("sent ids = %v", ids)
	}
	notified("pin", func() {
		callHandler(t, h.handleUpdatePinnedMessage, admin.ID, &tg.MessagesUpdatePinnedMessageRequest{Peer: peer, ID: ids[0]})
	})
	notified("delete of two", func() {
		callHandler(t, h.handleDeleteChannelMessages, admin.ID, &tg.ChannelsDeleteMessagesRequest{Channel: input, ID: ids[1:]})
	})
	notified("title", func() {
		callHandler(t, h.handleEditChannelTitle, admin.ID, &tg.ChannelsEditTitleRequest{Channel: input, Title: "renamed"})
	})
	notified("about", func() {
		callHandler(t, h.handleEditChatAbout, admin.ID, &tg.MessagesEditChatAboutRequest{Peer: peer, About: "about"})
	})
	for range 2 {
		if _, _, _, err = s.PostChannelMessage(ctx, channel.ID, admin.ID, "expiring", 0, nil, 0); err != nil {
			t.Fatalf("post: %v", err)
		}
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() {
		if err := conn.Close(context.Background()); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	if _, err = conn.Exec(ctx, `UPDATE channel_messages SET expires_at = statement_timestamp()
		WHERE channel_id = $1 AND message = 'expiring'`, channel.ID); err != nil {
		t.Fatalf("expire posts: %v", err)
	}
	notified("expiry sweep of two", func() {
		if deleted, _, err := s.SweepExpiredChannelPosts(ctx, 100); err != nil || deleted != 2 {
			t.Fatalf("sweep = %d, %v", deleted, err)
		}
	})
}

// A batch's notification that replaces a pending single forward, or a pending
// ordinary post, still delivers that post.
func TestForwardIntoChannelSingleSurvivesCoalescingWithBatch(t *testing.T) {
	t.Parallel()
	for _, first := range []string{"forward", "send"} {
		t.Run(first, func(t *testing.T) {
			t.Parallel()
			runSinglePostSurvivesBatch(t, first)
		})
	}
}

func runSinglePostSurvivesBatch(t *testing.T, first string) {
	t.Helper()
	ctx := context.Background()
	s, dsn, admin, subscriber, channel := forwardPushFixture(t)
	other, err := s.CreateUser(ctx, "+15555662043")
	if err != nil {
		t.Fatalf("create other: %v", err)
	}
	for i := range 3 {
		if _, _, _, _, err = s.SendMessage(ctx, other.ID, admin.ID, "text", int64(i+1), 0, 0); err != nil {
			t.Fatalf("send text: %v", err)
		}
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
	blocked, release := make(chan struct{}), make(chan struct{})
	scheduled, delivered := make(chan struct{}, 1), make(chan struct{}, 8)
	calls := 0 // one channel's callbacks never run concurrently
	_, stop, err := store.StartListener(ctx, dsn,
		func(context.Context, int64) {},
		func(context.Context, int64, int64) {},
		func(context.Context, int64, int64) { scheduled <- struct{}{} },
		func(ctx context.Context, channelID int64) {
			calls++
			if calls == 1 {
				close(blocked)
				// stop cancels ctx, so a failed test does not hang in cleanup.
				select {
				case <-release:
				case <-ctx.Done():
				}
				return
			}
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
	wait := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatal("no " + what)
		}
	}

	// Hold the channel's delivery so both forwards' notifications queue.
	if err = s.Notify(ctx, store.ChannelPost, store.ChannelPostPayload(channel.ID)); err != nil {
		t.Fatalf("notify: %v", err)
	}
	wait(blocked, "first delivery")
	before, err := s.ChannelState(ctx, channel.ID)
	if err != nil {
		t.Fatalf("channel pts: %v", err)
	}
	forward := func(randomID int64, part []int) {
		t.Helper()
		req := &tg.MessagesForwardMessagesRequest{
			FromPeer: InputPeerUser(admin.ID, other.ID), ID: part, ToPeer: InputPeerChannel(admin.ID, channel.ID),
		}
		for j := range part {
			req.RandomID = append(req.RandomID, randomID+int64(j))
		}
		callHandler(t, h.handleForwardMessages, admin.ID, req)
	}
	if first == "send" {
		callHandler(t, h.handleSendMessage, admin.ID, &tg.MessagesSendMessageRequest{
			Peer: InputPeerChannel(admin.ID, channel.ID), Message: "typed", RandomID: 100,
		})
	} else {
		forward(100, ids[:1])
	}
	forward(200, ids[1:])
	// Notifications arrive in order, so both posts are queued once this one is.
	if err = s.Notify(ctx, store.ChannelEvict, store.EvictPayload(admin.ID, 1)); err != nil {
		t.Fatalf("notify: %v", err)
	}
	wait(scheduled, "eviction notification")
	close(release)
	wait(delivered, "channel post delivery")

	if got, want := pushedPostPts(conn.got), []int{before + 1, before + 2, before + 3}; !slices.Equal(got, want) {
		t.Fatalf("pushed pts %v, want %v", got, want)
	}
}

// Each write publishes after its own commit, so an earlier write's notification
// can arrive after a later one was pushed. The connection must never be sent
// an older pts after a newer one.
func TestDeliverChannelPostNeverGoesBackOnALateNotification(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		deliveredBefore bool
		// Another channel, whose id differs by a power of two, is delivered
		// before the batch or before the late notification.
		otherBeforeBatch bool
		otherBeforeLate  bool
		// The batch commits before the single post, and notifies after it.
		lateBatch bool
		want      []int // pts pushed, counted from the channel's pts at the start
	}{
		// The replica knows where it stopped, so the batch carries the post.
		"after an earlier delivery": {deliveredBefore: true, want: []int{1, 2, 3, 3}},
		// It does not, so the client pulls the post over the gap.
		"first delivery": {want: []int{2, 3, 3}},
		// Each channel keeps its own progress.
		"another channel before the batch":             {otherBeforeBatch: true, want: []int{2, 3, 3}},
		"another channel before the late notification": {otherBeforeLate: true, want: []int{2, 3, 3}},
		// Its posts went out with the later one, so only the newest repeats.
		"a late batch after an earlier delivery": {deliveredBefore: true, lateBatch: true, want: []int{1, 2, 3, 3}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s, _, admin, subscriber, channel := forwardPushFixture(t)
			h := testHandlers(s)
			u := &Updater{h: h, log: slog.New(slog.DiscardHandler)}
			conn := &fakePushConn{}
			deliver := func(ctx context.Context) {
				u.deliverChannelPost(ctx, channel.ID, []int64{subscriber.ID}, func(int64) []pushConn { return []pushConn{conn} })
			}
			state, err := s.ChannelState(ctx, channel.ID)
			if err != nil {
				t.Fatalf("channel pts: %v", err)
			}
			start := state
			if c.deliveredBefore {
				deliver(ctx)
			}

			// No listener runs: the notifications are delivered by hand below.
			send := func() {
				callHandler(t, h.handleSendMessage, admin.ID, &tg.MessagesSendMessageRequest{
					Peer: InputPeerChannel(admin.ID, channel.ID), Message: "typed", RandomID: 1,
				})
			}
			forward := func() {
				sources := make([]store.ForwardSource, 2)
				for i := range sources {
					sources[i] = store.ForwardSource{FromID: admin.ID, Date: time.Now(), Text: "forwarded", SourceID: int64(i + 1)}
				}
				if _, err := s.ForwardChannelMessages(ctx, channel.ID, admin.ID, sources, []int64{2, 3}, store.ChannelForwardOptions{}); err != nil {
					t.Fatalf("forward: %v", err)
				}
			}
			// Where each notification's posts start: the later write's arrives
			// first.
			first, late := start+1, start
			if c.lateBatch {
				forward()
				send()
				first = start + 2
			} else {
				send()
				forward()
			}
			other := channel.ID + 1<<14
			if c.otherBeforeBatch {
				u.rememberChannelPushed(other, 1)
			}
			deliver(store.WithChannelPostBatch(ctx, first))
			if c.otherBeforeLate {
				u.rememberChannelPushed(other, 1)
			}
			deliver(store.WithChannelPostBatch(ctx, late))

			want := make([]int, len(c.want))
			for i, offset := range c.want {
				want[i] = start + offset
			}
			if got := pushedPostPts(conn.got); !slices.Equal(got, want) {
				t.Fatalf("pushed pts %v, want %v", got, want)
			}
		})
	}
}

// A batch longer than one window goes out as its last window, in one fan-out:
// subscribers that stop reading share its deadline and cost the others nothing.
func TestDeliverChannelPostSharesOneDeadlineAcrossSubscribers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _, admin, subscriber, channel := forwardPushFixture(t)
	hash, err := s.CreateChannelInvite(ctx, channel.ID, admin.ID)
	if err != nil {
		t.Fatalf("create invite: %v", err)
	}
	ids := make([]int64, 1, 3)
	ids[0] = subscriber.ID
	for _, phone := range []string{"+15555662043", "+15555662044"} {
		user, userErr := s.CreateUser(ctx, phone)
		if userErr != nil {
			t.Fatalf("create subscriber: %v", userErr)
		}
		if _, _, err = s.JoinChannelByInvite(ctx, hash, user.ID); err != nil {
			t.Fatalf("join channel: %v", err)
		}
		ids = append(ids, user.ID)
	}
	before, err := s.ChannelState(ctx, channel.ID)
	if err != nil {
		t.Fatalf("channel pts: %v", err)
	}
	const posts = maxDiffEvents + 1
	forwardTextPosts(t, s, channel.ID, admin.ID, posts)

	healthy := &fakePushConn{}
	blocked := []*blockedPushConn{{}, {}}
	conns := map[int64]pushConn{ids[0]: blocked[0], ids[1]: blocked[1], ids[2]: healthy}
	u := &Updater{h: testHandlers(s), log: slog.New(slog.DiscardHandler)}
	u.deliverChannelPost(store.WithChannelPostBatch(ctx, before), channel.ID, ids,
		func(userID int64) []pushConn { return []pushConn{conns[userID]} })

	want := make([]int, maxDiffEvents)
	for i := range want {
		want[i] = before + posts - maxDiffEvents + i + 1
	}
	if got := pushedPostPts(healthy.got); !slices.Equal(got, want) {
		t.Fatalf("pushed %d posts in %d batches, want the last %d", len(got), len(healthy.got), maxDiffEvents)
	}
	for i, conn := range blocked {
		if len(conn.deadlines) != 1 {
			t.Fatalf("blocked subscriber %d was written to %d times, want once", i, len(conn.deadlines))
		}
	}
	if !blocked[0].deadlines[0].Equal(blocked[1].deadlines[0]) {
		t.Fatalf("blocked subscribers got deadlines %v and %v, want one", blocked[0].deadlines[0], blocked[1].deadlines[0])
	}
}

// blockedPushConn is a subscriber that stopped reading: a write to it lasts
// until its deadline.
type blockedPushConn struct {
	fakePushConn

	deadlines []time.Time
}

func (*blockedPushConn) WriteTimeout() time.Duration { return time.Second }

func (b *blockedPushConn) PushTo(ctx context.Context, _ int64, _ bin.Encoder, _ int) (bool, error) {
	deadline, _ := ctx.Deadline()
	b.deadlines = append(b.deadlines, deadline)
	<-ctx.Done()
	return false, ctx.Err()
}

// Delivering poll posts that coalesced with a forward takes the same
// statements for one poll as for a hundred.
func TestDeliverChannelPostPollReadsDoNotGrowWithPolls(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	deliver := func(polls int) int64 {
		t.Helper()
		tracer := &statementTally{}
		s, dsn, admin, subscriber, channel := forwardPushFixture(t, store.WithQueryTracer(tracer))
		before, err := s.ChannelState(ctx, channel.ID)
		if err != nil {
			t.Fatalf("channel pts: %v", err)
		}
		draft := store.PollDraft{Question: []byte("Ready?"), Answers: []store.PollAnswer{
			{Option: []byte("a"), Text: []byte("Yes")}, {Option: []byte("b"), Text: []byte("No")},
		}}
		for i := range polls {
			if _, _, _, _, err = s.PostChannelPollAs(ctx, channel.ID, admin.ID, int64(1000+i), "", draft, 0, store.QuoteRequest{}); err != nil {
				t.Fatalf("post poll: %v", err)
			}
		}
		forwardTextPosts(t, s, channel.ID, admin.ID, 1)

		conn := &fakePushConn{}
		u := &Updater{h: testHandlers(s), log: slog.New(slog.DiscardHandler)}
		tracer.statements.Store(0)
		u.deliverChannelPost(store.WithChannelPostBatch(ctx, before), channel.ID, []int64{subscriber.ID},
			func(int64) []pushConn { return []pushConn{conn} })
		statements := tracer.statements.Load()

		shown := 0
		for _, batch := range conn.got {
			for _, update := range batch.Updates {
				up, ok := update.(*tg.UpdateNewChannelMessage)
				if !ok {
					continue
				}
				message, ok := up.Message.(*tg.Message)
				if !ok {
					continue
				}
				if media, ok := message.Media.(*tg.MessageMediaPoll); ok && len(media.Poll.Answers) == 2 {
					shown++
				}
			}
		}
		if got := len(pushedPostPts(conn.got)); got != polls+1 || shown != polls {
			t.Fatalf("pushed %d posts with %d polls, want %d with %d", got, shown, polls+1, polls)
		}
		if !strings.HasPrefix(dsn, "sqlite:") && statements == 0 {
			t.Fatal("the tracer saw no statements")
		}
		return statements
	}

	if one, hundred := deliver(1), deliver(100); one != hundred {
		t.Fatalf("delivery statements = %d for one poll, %d for 100", one, hundred)
	}
}

type statementTally struct{ statements atomic.Int64 }

func (c *statementTally) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.statements.Add(1)
	return ctx
}

func (*statementTally) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A channel's mark outlives delivery of others, and is dropped only once the
// cache has turned over twice without it.
func TestChannelPushedMarksAreBounded(t *testing.T) {
	t.Parallel()
	u := &Updater{}
	const active, idle = 1, 2
	u.rememberChannelPushed(idle, 7)
	for i := range 3 * channelPushedGeneration {
		u.rememberChannelPushed(active, i)
		u.rememberChannelPushed(int64(i+3), 1)
	}
	if pts, ok := u.channelPushedPts(active); !ok || pts != 3*channelPushedGeneration-1 {
		t.Fatalf("active channel mark = %d, %v", pts, ok)
	}
	if _, ok := u.channelPushedPts(idle); ok {
		t.Fatal("idle channel is still remembered")
	}
}

// A replica that fell more than one window behind replays only the last window,
// whatever the batch names; the client pulls the rest.
func TestDeliverChannelPostBoundsABurstAfterADelivery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _, admin, subscriber, channel := forwardPushFixture(t)
	before, err := s.ChannelState(ctx, channel.ID)
	if err != nil {
		t.Fatalf("channel pts: %v", err)
	}
	u := &Updater{h: testHandlers(s), log: slog.New(slog.DiscardHandler)}
	conn := &fakePushConn{}
	deliver := func(ctx context.Context) {
		u.deliverChannelPost(ctx, channel.ID, []int64{subscriber.ID}, func(int64) []pushConn { return []pushConn{conn} })
	}
	deliver(ctx)

	const posts = maxDiffEvents + 100
	forwardTextPosts(t, s, channel.ID, admin.ID, posts)
	deliver(store.WithChannelPostBatch(ctx, before))

	want := make([]int, maxDiffEvents)
	for i := range want {
		want[i] = before + posts - maxDiffEvents + i + 1
	}
	if got := pushedPostPts(conn.got); !slices.Equal(got, want) {
		t.Fatalf("pushed %d posts in %d batches, want the last %d", len(got), len(conn.got), maxDiffEvents)
	}
}

// forwardTextPosts stores n posts in channelID without publishing them.
func forwardTextPosts(t *testing.T, s *store.Store, channelID, adminID int64, n int) {
	t.Helper()
	for sent := 0; sent < n; {
		batch := min(100, n-sent)
		sources := make([]store.ForwardSource, batch)
		randomIDs := make([]int64, batch)
		for i := range sources {
			sources[i] = store.ForwardSource{FromID: adminID, Date: time.Now(), Text: "post", SourceID: int64(i + 1)}
			randomIDs[i] = int64(sent + i + 1)
		}
		if _, err := s.ForwardChannelMessages(context.Background(), channelID, adminID, sources, randomIDs, store.ChannelForwardOptions{}); err != nil {
			t.Fatalf("forward: %v", err)
		}
		sent += batch
	}
}
