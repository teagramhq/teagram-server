package store_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/demo"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

type forwardStatementCounter struct{ statements atomic.Int64 }

func (c *forwardStatementCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.statements.Add(1)
	return ctx
}

func (*forwardStatementCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// The destination's lock is held for the whole batch, so what a forward and its
// retry ask of the database does not grow with the number of posts, nor with
// the number of files they carry. The tracer sees PostgreSQL only; on SQLite
// this covers the batch itself.
func TestForwardChannelMessagesStatementsDoNotGrowWithPosts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	counter := &forwardStatementCounter{}
	dsn := pgtest.DSN(t)
	s, err := store.Open(ctx, dsn, pgtest.EncKey(), store.WithBlobStore(testBlobs(t)), store.WithQueryTracer(counter))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	owner := mustUser(t, s, "+15559320021")
	channel, err := s.CreateChannel(ctx, owner.ID, "cost", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}

	nextRandomID := int64(0)
	statements := func(size int, withFiles bool) [3]int64 {
		t.Helper()
		sources := make([]store.ForwardSource, size)
		randomIDs := make([]int64, size)
		for i := range sources {
			sources[i] = store.ForwardSource{FromID: owner.ID, Date: time.Now(), Text: fmt.Sprintf("note %d", i), SourceID: int64(i + 1)}
			if withFiles {
				sources[i].FileID = storedFile(t, s, owner.ID).ID
			}
			nextRandomID++
			randomIDs[i] = nextRandomID
		}
		var counts [3]int64
		counter.statements.Store(0)
		posts, err := s.ForwardChannelMessages(ctx, channel.ID, owner.ID, sources, randomIDs, store.ChannelForwardOptions{})
		counts[0] = counter.statements.Load()
		if err != nil || len(posts) != size {
			t.Fatalf("forward %d = %d posts, %v", size, len(posts), err)
		}
		for i, post := range posts {
			var fileID int64
			if post.Message.FileID != nil {
				fileID = *post.Message.FileID
			}
			if post.Duplicate || post.Message.Message != sources[i].Text || post.Pts != posts[0].Pts+i ||
				post.Message.LocalID != posts[0].Message.LocalID+int64(i) || fileID != sources[i].FileID {
				t.Fatalf("post %d of %d = %+v", i, size, post)
			}
		}
		counter.statements.Store(0)
		held, fresh, err := s.ChannelForwardRetry(ctx, channel.ID, owner.ID, randomIDs)
		counts[1] = counter.statements.Load()
		if err != nil || len(fresh) != 0 || len(held) != size || held[size-1].Pts != posts[size-1].Pts {
			t.Fatalf("retry %d = %d posts, %v, %v", size, len(held), fresh, err)
		}
		counter.statements.Store(0)
		again, err := s.ForwardChannelMessages(ctx, channel.ID, owner.ID, sources, randomIDs, store.ChannelForwardOptions{})
		counts[2] = counter.statements.Load()
		if err != nil || len(again) != size || !again[size-1].Duplicate || again[size-1].Pts != posts[size-1].Pts {
			t.Fatalf("write path retry %d = %d posts, %v", size, len(again), err)
		}
		return counts
	}

	for _, withFiles := range []bool{false, true} {
		one, hundred := statements(1, withFiles), statements(100, withFiles)
		if one != hundred {
			t.Fatalf("statements for forward, retry and write path retry with files %v = %v for 1 post, %v for 100", withFiles, one, hundred)
		}
		if !strings.HasPrefix(dsn, "sqlite:") && one[0] == 0 {
			t.Fatal("the tracer saw no statements")
		}
	}
}

// The header of a forwarded post comes back from every read of the channel.
func TestForwardChannelMessagesStoresHeaderForEveryRead(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	author := mustUser(t, s, "+15559320001")
	admin := mustUser(t, s, "+15559320002")
	first := "Ada"
	if err := s.UpdateProfile(ctx, author.ID, &first, nil); err != nil {
		t.Fatalf("name author: %v", err)
	}
	source, err := s.CreateChannel(ctx, author.ID, "source", "", false)
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	seat(t, s, source, author.ID, admin.ID, 0)
	destination, err := s.CreateChannel(ctx, admin.ID, "destination", "", false)
	if err != nil {
		t.Fatalf("create destination: %v", err)
	}
	if _, _, err = s.SetChannelSignatures(ctx, source.ID, author.ID, true); err != nil {
		t.Fatalf("sign source: %v", err)
	}
	file := storedFile(t, s, author.ID)
	post, _, _, err := s.PostChannelMessageAs(ctx, source.ID, author.ID, "forwarded words", 1, &file.ID, 0)
	if err != nil {
		t.Fatalf("post source: %v", err)
	}
	date := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)
	sources := []store.ForwardSource{{ChannelID: source.ID, ChannelPost: testChannelPostID(post.LocalID), SourceID: post.LocalID}}
	posts, err := s.ForwardChannelMessages(ctx, destination.ID, admin.ID, sources, []int64{2}, store.ChannelForwardOptions{})
	if err != nil {
		t.Fatalf("forward channel source: %v", err)
	}
	mine, err := s.ForwardChannelMessages(ctx, destination.ID, admin.ID,
		[]store.ForwardSource{{FromID: author.ID, Date: date, Text: "from a chat", SourceID: 1}},
		[]int64{3}, store.ChannelForwardOptions{})
	if err != nil {
		t.Fatalf("forward chat source: %v", err)
	}
	if len(posts) != 1 || len(mine) != 1 || mine[0].Pts != posts[0].Pts+1 {
		t.Fatalf("posts = %+v then %+v, want one pts step each", posts, mine)
	}
	got := mine[0].Message
	if got.FwdFromID != author.ID || !got.FwdDate.Equal(date) || got.FwdChannelID != 0 || got.Message != "from a chat" {
		t.Fatalf("chat forward header = %+v", got)
	}

	channelPost := posts[0].Message
	assertHeader := func(read string, m store.ChannelMessage) {
		t.Helper()
		// From a broadcast channel no user id is stored.
		if m.FwdFromID != 0 || m.FwdChannelID != source.ID || m.FwdChannelPost != testChannelPostID(post.LocalID) ||
			!m.FwdDate.Equal(post.Date) || m.FwdPostAuthor == nil || post.PostAuthor == nil || *m.FwdPostAuthor != *post.PostAuthor {
			t.Fatalf("%s header = from %d channel %d post %d at %v by %v", read, m.FwdFromID, m.FwdChannelID, m.FwdChannelPost, m.FwdDate, m.FwdPostAuthor)
		}
		if m.FileID == nil || *m.FileID != file.ID || m.Message != "forwarded words" {
			t.Fatalf("%s content = %q file %v", read, m.Message, m.FileID)
		}
	}
	find := func(read string, messages []store.ChannelMessage, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", read, err)
		}
		for _, m := range messages {
			if m.LocalID == channelPost.LocalID {
				assertHeader(read, m)
				return
			}
		}
		t.Fatalf("%s lacks post %d", read, channelPost.LocalID)
	}
	assertHeader("answer", channelPost)

	history, err := s.ChannelHistory(ctx, destination.ID, 0, 10)
	find("history", history, err)
	page, _, err := s.ChannelHistoryWithOffset(ctx, destination.ID, admin.ID, 0, 0, 0, 0, 0, 10)
	find("history page", page, err)
	byDate, _, err := s.ChannelHistoryWithOffset(ctx, destination.ID, admin.ID, 0, time.Now().Add(time.Hour).Unix(), 0, 0, 0, 10)
	find("history by date", byDate, err)
	around, _, err := s.ChannelHistoryWithOffset(ctx, destination.ID, admin.ID, mine[0].Message.LocalID, 0, -5, 0, 0, 10)
	find("history around", around, err)
	found, err := s.SearchChannelPosts(ctx, admin.ID, destination.ID, "forwarded", 0, 10)
	find("search", found, err)
	members, err := s.ChannelMessagesForMember(ctx, destination.ID, admin.ID, []int64{channelPost.LocalID})
	if err != nil {
		t.Fatalf("member read: %v", err)
	}
	assertHeader("member read", members[channelPost.LocalID])
	hits, err := s.SearchGlobalMedia(ctx, admin.ID, store.MediaSearchFilterDocument, "forwarded", nil, 10)
	if err != nil {
		t.Fatalf("media search: %v", err)
	}
	var media []store.ChannelMessage
	for _, hit := range hits {
		if hit.Post != nil && hit.Post.ChannelID == destination.ID {
			media = append(media, *hit.Post)
		}
	}
	find("media search", media, nil)

	// Make the channel forward the top post for the dialog reads.
	if _, _, err = s.DeleteChannelMessages(ctx, destination.ID, admin.ID, []int64{mine[0].Message.LocalID}); err != nil {
		t.Fatalf("delete newer post: %v", err)
	}
	dialogs, err := s.ChannelDialogsForUser(ctx, admin.ID)
	if err != nil {
		t.Fatalf("dialogs: %v", err)
	}
	var tops []store.ChannelMessage
	for _, dialog := range dialogs {
		if dialog.Channel.ID == destination.ID && dialog.Top != nil {
			tops = append(tops, *dialog.Top)
		}
	}
	find("dialogs", tops, nil)
}

// Who may post, the random_id answer and the batch are decided the same way on
// every backend.
func TestForwardChannelMessagesRightsRetryAndBatch(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15559320011")
	member := mustUser(t, s, "+15559320012")
	outsider := mustUser(t, s, "+15559320013")
	// General, so that the policy below is applied.
	group, err := s.CreateChannel(ctx, owner.ID, "General", "", true)
	if err != nil {
		t.Fatalf("create supergroup: %v", err)
	}
	seat(t, s, group, owner.ID, member.ID, 0)
	if err = s.ClaimUsername(ctx, owner.ID, demo.SeedOwnerUsername); err != nil {
		t.Fatalf("claim demo seed owner username: %v", err)
	}
	if err = s.ClaimChannelUsername(ctx, group.ID, demo.GeneralChatHandle); err != nil {
		t.Fatalf("claim General handle: %v", err)
	}
	source := func(id int64, text string) store.ForwardSource {
		return store.ForwardSource{FromID: owner.ID, Date: time.Now(), Text: text, SourceID: id}
	}
	two := []store.ForwardSource{source(1, "one"), source(2, "two")}
	options := store.ChannelForwardOptions{}
	before, err := s.ChannelState(ctx, group.ID)
	if err != nil {
		t.Fatalf("state: %v", err)
	}
	assertState := func(want int) {
		t.Helper()
		got, err := s.ChannelState(ctx, group.ID)
		if err != nil || got != want {
			t.Fatalf("pts = %d, %v, want %d", got, err, want)
		}
	}

	_, err = s.ForwardChannelMessages(ctx, group.ID, outsider.ID, two, []int64{11, 12}, options)
	if !errors.Is(err, store.ErrNotMember) {
		t.Fatalf("outsider forward = %v, want ErrNotMember", err)
	}
	if _, _, err = s.ChannelForwardRetry(ctx, group.ID, outsider.ID, []int64{11}); !errors.Is(err, store.ErrNotMember) {
		t.Fatalf("outsider retry = %v, want ErrNotMember", err)
	}
	refused := errors.New("refused by policy")
	_, err = s.ForwardChannelMessages(ctx, group.ID, member.ID, two, []int64{11, 12}, store.ChannelForwardOptions{
		DemoGeneralAdmit: func([]store.ChannelForwardItem) ([]store.RateLimitCharge, error) { return nil, refused },
	})
	if !errors.Is(err, refused) {
		t.Fatalf("refused batch = %v", err)
	}
	assertState(before)

	posts, err := s.ForwardChannelMessages(ctx, group.ID, member.ID, two, []int64{11, 12}, options)
	if err != nil || len(posts) != 2 {
		t.Fatalf("forward = %+v, %v", posts, err)
	}
	retried, fresh, err := s.ChannelForwardRetry(ctx, group.ID, member.ID, []int64{11, 12})
	if err != nil || len(fresh) != 0 || len(retried) != 2 || retried[0].Pts != posts[0].Pts || retried[1].Message.LocalID != posts[1].Message.LocalID {
		t.Fatalf("retry = %+v, %v, %v", retried, fresh, err)
	}
	again, err := s.ForwardChannelMessages(ctx, group.ID, member.ID, two, []int64{11, 12}, options)
	if err != nil || len(again) != 2 || !again[0].Duplicate || !again[1].Duplicate {
		t.Fatalf("concurrent retry path = %+v, %v", again, err)
	}
	assertState(before + 2)
	if _, _, err = s.ChannelForwardRetry(ctx, group.ID, owner.ID, []int64{11}); !errors.Is(err, store.ErrRandomIDDuplicate) {
		t.Fatalf("another author's random_id = %v, want ErrRandomIDDuplicate", err)
	}
	if _, _, _, err = s.PostChannelMessageAs(ctx, group.ID, member.ID, "typed", 13, nil, 0); err != nil {
		t.Fatalf("post: %v", err)
	}
	if _, _, err = s.ChannelForwardRetry(ctx, group.ID, member.ID, []int64{13}); !errors.Is(err, store.ErrRandomIDDuplicate) {
		t.Fatalf("a typed post's random_id = %v, want ErrRandomIDDuplicate", err)
	}

	if _, _, err = s.SetChannelSlowMode(ctx, group.ID, owner.ID, 60); err != nil {
		t.Fatalf("slow mode: %v", err)
	}
	_, err = s.ForwardChannelMessages(ctx, group.ID, member.ID, two, []int64{14, 15}, options)
	if !errors.Is(err, store.ErrSlowModeMultiMessages) {
		t.Fatalf("two messages in slow mode = %v", err)
	}
	_, err = s.ForwardChannelMessages(ctx, group.ID, member.ID, two[:1], []int64{14}, options)
	if _, ok := errors.AsType[*store.SlowModeWaitError](err); !ok {
		t.Fatalf("forward inside the window = %v, want a slow mode wait", err)
	}
	assertState(before + 3)
}

// beforeQueryTracer runs a hook once, ahead of the first statement naming query.
type beforeQueryTracer struct {
	query string
	hook  atomic.Pointer[func()]
}

func (b *beforeQueryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "name: "+b.query+" ") {
		if hook := b.hook.Swap(nil); hook != nil {
			(*hook)()
		}
	}
	return ctx
}

func (*beforeQueryTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A post that expires between the two random_id lookups of a mixed retry still
// holds its random_id.
func TestForwardChannelMessagesPostExpiringDuringRetryLookup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dsn := pgtest.DSN(t)
	if strings.HasPrefix(dsn, "sqlite:") {
		t.Skip("the race is set up through the PostgreSQL query tracer")
	}
	tracer := &beforeQueryTracer{query: "ChannelMessagesByRandomIDs"}
	s, err := store.Open(ctx, dsn, pgtest.EncKey(), store.WithoutBlobStore(), store.WithQueryTracer(tracer))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	owner := mustUser(t, s, "+15559320031")
	channel, err := s.CreateChannel(ctx, owner.ID, "expiry", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	sources := []store.ForwardSource{
		{FromID: owner.ID, Date: time.Now(), Text: "held", SourceID: 1},
		{FromID: owner.ID, Date: time.Now(), Text: "new", SourceID: 2},
	}
	if _, err = s.ForwardChannelMessages(ctx, channel.ID, owner.ID, sources[:1], []int64{1}, store.ChannelForwardOptions{}); err != nil {
		t.Fatalf("forward: %v", err)
	}
	before, err := s.ChannelState(ctx, channel.ID)
	if err != nil {
		t.Fatalf("channel pts: %v", err)
	}

	// The post has to be live at the expired lookup and expired at the live one.
	// Setting that now keeps the hook from writing under the forward's locks.
	tag, err := store.StoreDBTXForTest(s).Exec(ctx, `UPDATE channel_messages
		SET expires_at = statement_timestamp() + interval '3 seconds' WHERE channel_id = $1 AND random_id = 1`, channel.ID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("set post expiry = %v, %v", tag, err)
	}
	expired := false
	expire := func() {
		if _, err := store.StoreDBTXForTest(s).Exec(ctx, `SELECT pg_sleep_until(expires_at) FROM channel_messages
			WHERE channel_id = $1 AND random_id = 1`, channel.ID); err != nil {
			t.Errorf("wait for post expiry: %v", err)
			return
		}
		expired = true
	}
	tracer.hook.Store(&expire)
	_, err = s.ForwardChannelMessages(ctx, channel.ID, owner.ID, sources, []int64{1, 2}, store.ChannelForwardOptions{})
	if !expired {
		t.Fatal("the post did not expire between the lookups")
	}
	if !errors.Is(err, store.ErrRandomIDDuplicate) {
		t.Fatalf("mixed retry = %v, want ErrRandomIDDuplicate", err)
	}
	after, err := s.ChannelState(ctx, channel.ID)
	if err != nil || after != before {
		t.Fatalf("channel pts = %d, %v, want %d", after, err, before)
	}
}

// The destination's lock is held while the sticker sets are locked, so that
// does not take a statement per set.
func TestForwardChannelMessagesStatementsDoNotGrowWithStickerSets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	counter := &forwardStatementCounter{}
	dsn := pgtest.DSN(t)
	s, err := store.Open(ctx, dsn, pgtest.EncKey(), store.WithBlobStore(testBlobs(t)), store.WithQueryTracer(counter))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	owner := mustUser(t, s, "+15559320032")
	channel, err := s.CreateChannel(ctx, owner.ID, "sets", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}

	made := 0
	creator := owner
	statements := func(sets int) int64 {
		t.Helper()
		sources := make([]store.ForwardSource, sets)
		randomIDs := make([]int64, sets)
		for i := range sources {
			// An account may create only so many sets.
			if made%store.MaxUserStickerSetsPerAccount == 0 {
				creator = mustUser(t, s, fmt.Sprintf("+1555933%04d", made))
			}
			made++
			data := []byte("hello world")
			file := stickerSetFileWithBytes(t, s, creator, data)
			if _, err := createOneFileStickerSet(ctx, s, creator, file, "Set", fmt.Sprintf("forward_cost_%d", made), data); err != nil {
				t.Fatalf("create sticker set: %v", err)
			}
			sources[i] = store.ForwardSource{FromID: owner.ID, Date: time.Now(), StickerDocumentID: file.ID, SourceID: int64(i + 1)}
			randomIDs[i] = int64(made)
		}
		counter.statements.Store(0)
		posts, err := s.ForwardChannelMessages(ctx, channel.ID, owner.ID, sources, randomIDs, store.ChannelForwardOptions{})
		count := counter.statements.Load()
		if err != nil || len(posts) != sets {
			t.Fatalf("forward from %d sets = %d posts, %v", sets, len(posts), err)
		}
		return count
	}

	one, hundred := statements(1), statements(100)
	if one != hundred {
		t.Fatalf("statements = %d for one sticker set, %d for 100", one, hundred)
	}
	if !strings.HasPrefix(dsn, "sqlite:") && one == 0 {
		t.Fatal("the tracer saw no statements")
	}
}

// Sends and forwards share a channel's random_id space, and neither replays
// the other's post.
func TestChannelSendsAndForwardsDoNotReplayEachOther(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15559320041")
	channel, err := s.CreateChannel(ctx, owner.ID, "collisions", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	pts := func() int {
		t.Helper()
		value, err := s.ChannelState(ctx, channel.ID)
		if err != nil {
			t.Fatalf("channel pts: %v", err)
		}
		return value
	}
	source := func(fileID, groupedID int64, sourceID int64) store.ForwardSource {
		return store.ForwardSource{
			FromID: owner.ID, Date: time.Now(), Text: "forwarded", FileID: fileID, GroupedID: groupedID, SourceID: sourceID,
		}
	}
	document := []store.File{storedFile(t, s, owner.ID), storedFile(t, s, owner.ID)}
	photo := savedForwardPhoto(t, s, owner.ID)
	if _, err = s.ForwardChannelMessages(ctx, channel.ID, owner.ID, []store.ForwardSource{
		source(0, 0, 1), source(photo.ID, 0, 2), source(document[0].ID, 7, 3), source(document[1].ID, 7, 4),
	}, []int64{1, 2, 3, 4}, store.ChannelForwardOptions{}); err != nil {
		t.Fatalf("forward: %v", err)
	}
	before := pts()

	album := store.AlbumSend{FromID: owner.ID, GroupedID: 9, GrantTTL: time.Hour}
	for _, randomID := range []int64{3, 4} {
		file := savedForwardPhoto(t, s, owner.ID)
		album.Items = append(album.Items, store.AlbumItem{
			FileID: file.ID, AccessHash: file.AccessHash, Photo: true, RandomID: randomID,
		})
	}
	newPhoto := savedForwardPhoto(t, s, owner.ID)
	for name, send := range map[string]func() error{
		"album": func() error { _, err := s.PostChannelAlbumAs(ctx, channel.ID, album); return err },
		"album retry": func() error {
			_, err := s.ChannelAlbumRetryAs(ctx, channel.ID, owner.ID, []int64{3, 4})
			return err
		},
		"text": func() error {
			_, _, _, err := s.PostChannelMessageAs(ctx, channel.ID, owner.ID, "typed", 1, nil, 0)
			return err
		},
		"text retry": func() error {
			_, _, _, err := s.ChannelTextMessageRetryAs(ctx, channel.ID, owner.ID, 1)
			return err
		},
		"photo": func() error {
			_, _, _, err := s.PostChannelPhotoAs(ctx, channel.ID, owner.ID, 2, "", newPhoto.ID, 0)
			return err
		},
		"photo retry": func() error {
			_, _, _, err := s.ChannelPhotoRetryAs(ctx, channel.ID, owner.ID, 2)
			return err
		},
	} {
		if err := send(); !errors.Is(err, store.ErrRandomIDDuplicate) {
			t.Errorf("%s reusing a forward's random_id = %v, want ErrRandomIDDuplicate", name, err)
		}
	}
	if after := pts(); after != before {
		t.Fatalf("colliding sends moved pts %d to %d", before, after)
	}

	if _, _, _, err = s.PostChannelMessageAs(ctx, channel.ID, owner.ID, "typed", 5, nil, 0); err != nil {
		t.Fatalf("post: %v", err)
	}
	before = pts()
	_, err = s.ForwardChannelMessages(ctx, channel.ID, owner.ID, []store.ForwardSource{source(0, 0, 5)}, []int64{5}, store.ChannelForwardOptions{})
	if !errors.Is(err, store.ErrRandomIDDuplicate) || pts() != before {
		t.Fatalf("forward reusing a send's random_id = %v at pts %d, want ErrRandomIDDuplicate at %d", err, pts(), before)
	}
}

// savedForwardPhoto is a stored photo ownerID holds an upload grant for.
func savedForwardPhoto(t *testing.T, s *store.Store, ownerID int64) store.File {
	t.Helper()
	file, _, err := s.AllocateAndCompletePhotoFileWithDerivativesAndUploadGrant(
		context.Background(), ownerID, 10, "image/jpeg", "photo.jpg", 1<<30, time.Hour,
		func(store.File) (store.PhotoAssembly, error) {
			digest := sha256.Sum256([]byte("jpeg bytes"))
			return store.PhotoAssembly{
				Dimensions: store.PhotoDimensions{Width: 640, Height: 480}, ContentSHA256: digest[:],
			}, nil
		})
	if err != nil {
		t.Fatalf("store photo: %v", err)
	}
	return file
}

// One account forwarding two channels into each other holds a participant row
// in each. Both forwards take the rows by ascending channel id, so neither
// waits for a row the other holds.
func TestForwardChannelMessagesBetweenTwoChannelsDoesNotDeadlock(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dsn := pgtest.DSN(t)
	if strings.HasPrefix(dsn, "sqlite:") {
		t.Skip("the race is set up through PostgreSQL row locks")
	}
	s, err := store.Open(ctx, dsn, pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	admin := mustUser(t, s, "+15559320051")
	var channels [2]store.Channel
	for i := range channels {
		if channels[i], err = s.CreateChannel(ctx, admin.ID, fmt.Sprintf("channel %d", i), "", false); err != nil {
			t.Fatalf("create channel: %v", err)
		}
	}
	if channels[0].ID > channels[1].ID {
		channels[0], channels[1] = channels[1], channels[0]
	}
	var sources [2]store.ForwardSource
	for i, channel := range channels {
		post, _, _, err := s.PostChannelMessage(ctx, channel.ID, admin.ID, fmt.Sprintf("post %d", i), 1, nil, 0)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		sources[i] = store.ForwardSource{
			ChannelID: channel.ID, ChannelPost: testChannelPostID(post.LocalID), SourceID: post.LocalID,
		}
	}

	// Holding the lower channel's row parks both forwards at it, the one into
	// that channel first, so it is also the one woken first.
	blocker, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect blocker: %v", err)
	}
	t.Cleanup(func() {
		if err := blocker.Close(context.Background()); err != nil {
			t.Errorf("close blocker: %v", err)
		}
	})
	tx, err := blocker.Begin(ctx)
	if err != nil {
		t.Fatalf("begin blocker: %v", err)
	}
	if _, err = tx.Exec(ctx, `SELECT 1 FROM channel_participants WHERE channel_id = $1 AND user_id = $2 FOR UPDATE`,
		channels[0].ID, admin.ID); err != nil {
		t.Fatalf("lock participant: %v", err)
	}
	observer, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect observer: %v", err)
	}
	t.Cleanup(func() {
		if err := observer.Close(context.Background()); err != nil {
			t.Errorf("close observer: %v", err)
		}
	})

	var done [2]chan error
	for into := range channels {
		done[into] = make(chan error, 1)
		go func() {
			_, err := s.ForwardChannelMessages(ctx, channels[into].ID, admin.ID,
				[]store.ForwardSource{sources[1-into]}, []int64{2}, store.ChannelForwardOptions{})
			done[into] <- err
		}()
		for waiting := 0; waiting != into+1; {
			if err := observer.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
				t.Fatalf("wait for forward %d to block: %v", into, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatalf("release participant: %v", err)
	}
	for into, result := range done {
		if err := <-result; err != nil {
			t.Errorf("forward into channel %d: %v", into, err)
		}
	}
	for into, channel := range channels {
		history, err := s.ChannelHistory(ctx, channel.ID, 0, 10)
		if err != nil {
			t.Fatalf("history: %v", err)
		}
		// The channel's creation message, its post and the forward.
		if len(history) != 3 || history[0].Message != fmt.Sprintf("post %d", 1-into) {
			t.Fatalf("channel %d history = %+v, want its post and one forward", into, history)
		}
	}
}

// The demo General chat's one flag both refuses a file and lets a sticker
// through a send_docs ban.
func TestForwardChannelMessagesDemoGeneralPolicy(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15559320061")
	member := mustUser(t, s, "+15559320062")
	group, err := s.CreateChannel(ctx, owner.ID, "General", "", true)
	if err != nil {
		t.Fatalf("create supergroup: %v", err)
	}
	seat(t, s, group, owner.ID, member.ID, 0)
	if err = s.ClaimUsername(ctx, owner.ID, demo.SeedOwnerUsername); err != nil {
		t.Fatalf("claim demo seed owner username: %v", err)
	}
	if err = s.ClaimChannelUsername(ctx, group.ID, demo.GeneralChatHandle); err != nil {
		t.Fatalf("claim General handle: %v", err)
	}
	data := []byte("hello world")
	sticker := stickerSetFileWithBytes(t, s, owner, data)
	if _, err = createOneFileStickerSet(ctx, s, owner, sticker, "Set", "forward_general", data); err != nil {
		t.Fatalf("create sticker set: %v", err)
	}
	if _, _, err = s.SetChannelDefaultBannedRights(ctx, group.ID, owner.ID, []string{"send_docs"}); err != nil {
		t.Fatalf("ban documents: %v", err)
	}
	general := store.ChannelForwardOptions{
		DemoGeneralAdmit: func([]store.ChannelForwardItem) ([]store.RateLimitCharge, error) { return nil, nil },
	}
	stickers := []store.ForwardSource{{FromID: owner.ID, Date: time.Now(), StickerDocumentID: sticker.ID, SourceID: 1}}

	_, err = s.ForwardChannelMessages(ctx, group.ID, member.ID, stickers, []int64{1}, store.ChannelForwardOptions{})
	if !errors.Is(err, store.ErrChatWriteForbidden) {
		t.Fatalf("sticker outside General = %v, want ErrChatWriteForbidden", err)
	}
	if _, err = s.ForwardChannelMessages(ctx, group.ID, member.ID, stickers, []int64{1}, general); err != nil {
		t.Fatalf("sticker into General: %v", err)
	}
	// Ahead of the channel's permissions, which exempt the creator.
	file := []store.ForwardSource{{FromID: owner.ID, Date: time.Now(), FileID: storedFile(t, s, owner.ID).ID, SourceID: 2}}
	if _, err = s.ForwardChannelMessages(ctx, group.ID, owner.ID, file, []int64{2}, general); !errors.Is(err, store.ErrNotMember) {
		t.Fatalf("file into General = %v, want ErrNotMember", err)
	}
}
