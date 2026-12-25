package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/store"
)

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
	group, err := s.CreateChannel(ctx, owner.ID, "group", "", true)
	if err != nil {
		t.Fatalf("create supergroup: %v", err)
	}
	seat(t, s, group, owner.ID, member.ID, 0)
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
		Admit: func([]store.ChannelForwardItem) ([]store.RateLimitCharge, error) { return nil, refused },
	})
	if !errors.Is(err, refused) {
		t.Fatalf("refused batch = %v", err)
	}
	assertState(before)

	posts, err := s.ForwardChannelMessages(ctx, group.ID, member.ID, two, []int64{11, 12}, options)
	if err != nil || len(posts) != 2 {
		t.Fatalf("forward = %+v, %v", posts, err)
	}
	retried, complete, err := s.ChannelForwardRetry(ctx, group.ID, member.ID, []int64{11, 12})
	if err != nil || !complete || len(retried) != 2 || retried[0].Pts != posts[0].Pts || retried[1].Message.LocalID != posts[1].Message.LocalID {
		t.Fatalf("retry = %+v, %v, %v", retried, complete, err)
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
