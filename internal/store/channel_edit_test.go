package store_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

var editLimits = store.ChannelEditLimits{Text: 4096, Caption: 1024}

type channelEditStore struct {
	s                      *store.Store
	creator, admin, member store.User
	outsider               store.User
	channel                store.Channel
}

func newChannelEditStore(t *testing.T, megagroup bool) channelEditStore {
	t.Helper()
	ctx := context.Background()
	s := openStore(t, pgtest.DSN(t))
	f := channelEditStore{
		s:        s,
		creator:  mustUser(t, s, "+15556490101"),
		admin:    mustUser(t, s, "+15556490102"),
		member:   mustUser(t, s, "+15556490103"),
		outsider: mustUser(t, s, "+15556490104"),
	}
	channel, err := s.CreateChannel(ctx, f.creator.ID, "Edited channel", "", megagroup)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	f.channel = channel
	f.join(t, f.admin.ID)
	f.join(t, f.member.ID)
	if err = s.SetChannelRole(ctx, channel.ID, f.creator.ID, f.admin.ID, 1); err != nil {
		t.Fatalf("promote admin: %v", err)
	}
	return f
}

func (f channelEditStore) join(t *testing.T, userID int64) {
	t.Helper()
	ctx := context.Background()
	hash, err := f.s.CreateChannelInvite(ctx, f.channel.ID, f.creator.ID)
	if err != nil {
		t.Fatalf("create invite: %v", err)
	}
	if _, _, err = f.s.JoinChannelByInvite(ctx, hash, userID); err != nil {
		t.Fatalf("join channel: %v", err)
	}
}

func (f channelEditStore) post(t *testing.T, fromID int64, text string, randomID int64) int64 {
	t.Helper()
	post, _, duplicate, err := f.s.PostChannelMessage(context.Background(), f.channel.ID, fromID, text, randomID, nil, 0)
	if err != nil || duplicate {
		t.Fatalf("post %q: duplicate=%v err=%v", text, duplicate, err)
	}
	return post.LocalID
}

func (f channelEditStore) read(t *testing.T, localID int64) (store.ChannelMessage, int) {
	t.Helper()
	ctx := context.Background()
	messages, err := f.s.ChannelMessages(ctx, f.channel.ID, []int64{localID})
	if err != nil {
		t.Fatalf("load post %d: %v", localID, err)
	}
	pts, err := f.s.ChannelState(ctx, f.channel.ID)
	if err != nil {
		t.Fatalf("channel state: %v", err)
	}
	return messages[localID], pts
}

func TestEditChannelMessageReplacesTextInOneStep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newChannelEditStore(t, false)
	localID := f.post(t, f.creator.ID, "walrus news", 1)
	before, pts := f.read(t, localID)

	bold := []store.PollDescriptionEntity{{Type: store.PollDescriptionEntityBold, Length: 7}}
	edit, err := f.s.EditChannelMessage(ctx, f.channel.ID, f.admin.ID, localID, "narwhal news", bold, editLimits)
	if err != nil {
		t.Fatalf("edit: %v", err)
	}
	after, afterPts := f.read(t, localID)
	if edit.Pts() != pts+1 || afterPts != pts+1 {
		t.Fatalf("edit pts = %d, channel pts = %d, want %d", edit.Pts(), afterPts, pts+1)
	}
	if after.Message != "narwhal news" || after.Entities == "" || after.EditDate == nil {
		t.Fatalf("post = %q entities %q edited %v", after.Message, after.Entities, after.EditDate)
	}
	if after.FromID != before.FromID || !after.Date.Equal(before.Date) || after.RandomID != before.RandomID {
		t.Fatalf("edit changed the post's identity: %#v, was %#v", after, before)
	}
	events, err := f.s.ChannelEventsWindow(ctx, f.channel.ID, pts, afterPts, 10)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 1 || events[0].Type != store.EventEdit || events[0].LocalID != localID {
		t.Fatalf("events = %#v, want one edit of %d", events, localID)
	}

	for query, want := range map[string]int{"walrus": 0, "narwhal": 1} {
		posts, err := f.s.SearchChannelPosts(ctx, f.member.ID, f.channel.ID, query, 0, 10)
		if err != nil {
			t.Fatalf("search channel %q: %v", query, err)
		}
		hits, err := f.s.SearchGlobal(ctx, f.member.ID, query, nil, 10)
		if err != nil {
			t.Fatalf("global search %q: %v", query, err)
		}
		if len(posts) != want || len(hits) != want {
			t.Fatalf("search %q = %d in channel, %d global, want %d", query, len(posts), len(hits), want)
		}
	}
}

// A repeated span, a link target and a mentioned user are all formatting.
func TestEditChannelMessageAppliesSameSpanFormattingChanges(t *testing.T) {
	t.Parallel()
	span := func(kind store.PollDescriptionEntityType) store.PollDescriptionEntity {
		return store.PollDescriptionEntity{Type: kind, Length: 4}
	}
	link := func(url string) store.PollDescriptionEntity {
		return store.PollDescriptionEntity{Type: store.PollDescriptionEntityTextURL, Length: 4, Text: url}
	}
	mention := func(userID int64) store.PollDescriptionEntity {
		return store.PollDescriptionEntity{Type: store.PollDescriptionEntityMentionName, Length: 4, Argument: userID}
	}
	bold, italic := span(store.PollDescriptionEntityBold), span(store.PollDescriptionEntityItalic)
	for _, tc := range []struct {
		name     string
		from, to []store.PollDescriptionEntity
	}{
		{
			"duplicates",
			[]store.PollDescriptionEntity{bold, bold, italic},
			[]store.PollDescriptionEntity{bold, italic, italic},
		},
		{
			"text",
			[]store.PollDescriptionEntity{link("https://example.com/old")},
			[]store.PollDescriptionEntity{link("https://example.com/new")},
		},
		{
			"argument",
			[]store.PollDescriptionEntity{mention(1)},
			[]store.PollDescriptionEntity{mention(2)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newChannelEditStore(t, false)
			localID := f.post(t, f.creator.ID, "original", 1)
			if _, err := f.s.EditChannelMessage(ctx, f.channel.ID, f.creator.ID, localID, "original", tc.from, editLimits); err != nil {
				t.Fatalf("format: %v", err)
			}
			_, pts := f.read(t, localID)

			if _, err := f.s.EditChannelMessage(ctx, f.channel.ID, f.creator.ID, localID, "original", tc.to, editLimits); err != nil {
				t.Fatalf("reformat: %v", err)
			}
			after, afterPts := f.read(t, localID)
			if got := store.DecodeMessageEntities([]byte(after.Entities)); !slices.Equal(got, tc.to) || afterPts != pts+1 {
				t.Fatalf("entities = %#v pts %d, want %#v pts %d", got, afterPts, tc.to, pts+1)
			}
		})
	}
}

// The same spans in another order change nothing.
func TestEditChannelMessageIgnoresEntityOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newChannelEditStore(t, false)
	localID := f.post(t, f.creator.ID, "one two", 1)
	bold := store.PollDescriptionEntity{Type: store.PollDescriptionEntityBold, Length: 3}
	italic := store.PollDescriptionEntity{Type: store.PollDescriptionEntityItalic, Offset: 4, Length: 3}
	if _, err := f.s.EditChannelMessage(ctx, f.channel.ID, f.creator.ID, localID, "one two",
		[]store.PollDescriptionEntity{bold, italic}, editLimits); err != nil {
		t.Fatalf("format: %v", err)
	}
	before, pts := f.read(t, localID)

	_, err := f.s.EditChannelMessage(ctx, f.channel.ID, f.creator.ID, localID, "one two",
		[]store.PollDescriptionEntity{italic, bold}, editLimits)
	if !errors.Is(err, store.ErrMessageNotModified) {
		t.Fatalf("reorder = %v, want ErrMessageNotModified", err)
	}
	after, afterPts := f.read(t, localID)
	if after.Entities != before.Entities || !after.EditDate.Equal(*before.EditDate) || afterPts != pts {
		t.Fatalf("refused edit changed the post: %q pts %d, want %q pts %d", after.Entities, afterPts, before.Entities, pts)
	}
}

// Formatting saved at the size limit is read back, so the same edit sent again
// changes nothing.
func TestEditChannelMessageReadsBackFormattingAtSizeLimit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newChannelEditStore(t, false)
	localID := f.post(t, f.creator.ID, "original", 1)

	link := store.PollDescriptionEntity{Type: store.PollDescriptionEntityTextURL, Length: 4, Text: "a"}
	encoded, err := store.EncodeMessageEntities([]store.PollDescriptionEntity{link})
	if err != nil {
		t.Fatalf("encode link: %v", err)
	}
	link.Text = strings.Repeat("a", 1<<20-len(encoded)+1)
	entities := []store.PollDescriptionEntity{link}

	if _, err = f.s.EditChannelMessage(ctx, f.channel.ID, f.creator.ID, localID, "link", entities, editLimits); err != nil {
		t.Fatalf("edit: %v", err)
	}
	after, pts := f.read(t, localID)
	if got := store.DecodeMessageEntities([]byte(after.Entities)); !slices.Equal(got, entities) {
		t.Fatalf("stored row reads back %d entities, want the link", len(got))
	}
	_, err = f.s.EditChannelMessage(ctx, f.channel.ID, f.creator.ID, localID, "link", entities, editLimits)
	if !errors.Is(err, store.ErrMessageNotModified) {
		t.Fatalf("identical edit = %v, want ErrMessageNotModified", err)
	}
	if _, afterPts := f.read(t, localID); afterPts != pts {
		t.Fatalf("identical edit moved pts to %d, want %d", afterPts, pts)
	}
}

// A caption is refused under the right its stored media needs.
func TestEditChannelMessageRefusesCaptionUnderMediaRestriction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newChannelEditStore(t, true)
	file, err := f.s.AllocateAndCompleteFile(
		ctx, f.member.ID, 7, "video/mp4", "clip.mp4", 1<<20,
		[]string{"send_videos"}, nil, func(store.File) error { return nil },
	)
	if err != nil {
		t.Fatalf("allocate video: %v", err)
	}
	post, _, _, err := f.s.PostChannelMessage(ctx, f.channel.ID, f.member.ID, "original", 1, &file.ID, 0)
	if err != nil {
		t.Fatalf("post video: %v", err)
	}
	if _, _, err = f.s.SetChannelDefaultBannedRights(ctx, f.channel.ID, f.creator.ID, []string{"send_videos"}); err != nil {
		t.Fatalf("ban videos: %v", err)
	}
	_, pts := f.read(t, post.LocalID)

	_, err = f.s.EditChannelMessage(ctx, f.channel.ID, f.member.ID, post.LocalID, "changed", nil, editLimits)
	if !errors.Is(err, store.ErrChatWriteForbidden) {
		t.Fatalf("edit = %v, want ErrChatWriteForbidden", err)
	}
	after, afterPts := f.read(t, post.LocalID)
	if after.Message != "original" || after.EditDate != nil || afterPts != pts {
		t.Fatalf("refused edit changed the post: %q pts %d, want pts %d", after.Message, afterPts, pts)
	}
}

func TestEditChannelMessageRefusesForwardedPost(t *testing.T) {
	t.Parallel()
	for name, megagroup := range map[string]bool{"channel": false, "supergroup": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newChannelEditStore(t, megagroup)
			forwarder := f.admin.ID
			if megagroup {
				forwarder = f.member.ID
			}
			posts, err := f.s.ForwardChannelMessages(ctx, f.channel.ID, forwarder,
				[]store.ForwardSource{{FromID: f.outsider.ID, Date: time.Now(), Text: "forwarded", SourceID: 1}},
				[]int64{1}, store.ChannelForwardOptions{})
			if err != nil || len(posts) != 1 {
				t.Fatalf("forward = %d posts, %v", len(posts), err)
			}
			localID := posts[0].Message.LocalID
			before, pts := f.read(t, localID)

			for _, userID := range []int64{f.creator.ID, f.admin.ID, forwarder} {
				_, err = f.s.EditChannelMessage(ctx, f.channel.ID, userID, localID, "rewritten", nil, editLimits)
				if !errors.Is(err, store.ErrMessageInvalid) {
					t.Errorf("edit by %d: err = %v, want ErrMessageInvalid", userID, err)
				}
			}

			after, afterPts := f.read(t, localID)
			if !reflect.DeepEqual(after, before) || afterPts != pts {
				t.Errorf("refused edits left post %+v at pts %d, want %+v at %d", after, afterPts, before, pts)
			}
		})
	}
}

func TestEditChannelMessageRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cases := []struct {
		name      string
		megagroup bool
		want      error
		arrange   func(t *testing.T, f channelEditStore) (userID, localID int64)
	}{
		{"subscriber", false, store.ErrMessageInvalid, func(t *testing.T, f channelEditStore) (int64, int64) {
			t.Helper()
			return f.member.ID, f.post(t, f.creator.ID, "original", 1)
		}},
		{"outsider", false, store.ErrNotMember, func(t *testing.T, f channelEditStore) (int64, int64) {
			t.Helper()
			return f.outsider.ID, f.post(t, f.creator.ID, "original", 1)
		}},
		{"banned admin", false, store.ErrNotMember, func(t *testing.T, f channelEditStore) (int64, int64) {
			t.Helper()
			localID := f.post(t, f.admin.ID, "original", 1)
			if err := f.s.SetChannelBan(ctx, f.channel.ID, f.creator.ID, f.admin.ID, nil, true); err != nil {
				t.Fatalf("ban: %v", err)
			}
			return f.admin.ID, localID
		}},
		{"deleted post", false, store.ErrMessageInvalid, func(t *testing.T, f channelEditStore) (int64, int64) {
			t.Helper()
			localID := f.post(t, f.creator.ID, "original", 1)
			if _, _, err := f.s.DeleteChannelMessages(ctx, f.channel.ID, f.creator.ID, []int64{localID}); err != nil {
				t.Fatalf("delete: %v", err)
			}
			return f.creator.ID, localID
		}},
		{"service message", false, store.ErrMessageInvalid, func(_ *testing.T, f channelEditStore) (int64, int64) {
			return f.creator.ID, 1
		}},
		{"own post hidden after rejoining", true, store.ErrMessageInvalid, func(t *testing.T, f channelEditStore) (int64, int64) {
			t.Helper()
			if _, _, _, err := f.s.SetChannelPreHistoryHidden(ctx, f.channel.ID, f.creator.ID, true); err != nil {
				t.Fatalf("hide earlier history: %v", err)
			}
			localID := f.post(t, f.member.ID, "original", 1)
			if _, err := f.s.LeaveChannel(ctx, f.channel.ID, f.member.ID); err != nil {
				t.Fatalf("leave: %v", err)
			}
			f.join(t, f.member.ID)
			return f.member.ID, localID
		}},
		{"admin on a member's supergroup message", true, store.ErrMessageInvalid, func(t *testing.T, f channelEditStore) (int64, int64) {
			t.Helper()
			return f.admin.ID, f.post(t, f.member.ID, "original", 1)
		}},
		{"muted member", true, store.ErrChatWriteForbidden, func(t *testing.T, f channelEditStore) (int64, int64) {
			t.Helper()
			localID := f.post(t, f.member.ID, "original", 1)
			if _, _, err := f.s.SetChannelDefaultBannedRights(ctx, f.channel.ID, f.creator.ID, []string{"send_messages"}); err != nil {
				t.Fatalf("mute: %v", err)
			}
			return f.member.ID, localID
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newChannelEditStore(t, tc.megagroup)
			userID, localID := tc.arrange(t, f)
			before, pts := f.read(t, localID)
			_, err := f.s.EditChannelMessage(ctx, f.channel.ID, userID, localID, "changed", nil, editLimits)
			if !errors.Is(err, tc.want) {
				t.Fatalf("edit = %v, want %v", err, tc.want)
			}
			after, afterPts := f.read(t, localID)
			if after.Message != before.Message || after.EditDate != nil || afterPts != pts {
				t.Fatalf("refused edit changed the post: %q pts %d, want %q pts %d", after.Message, afterPts, before.Message, pts)
			}
		})
	}
}

func TestEditChannelMessageRefusesCustomEmojiThatIsNotLive(t *testing.T) {
	t.Parallel()
	f := newChannelEditStore(t, false)
	localID := f.post(t, f.creator.ID, "original", 1)
	_, pts := f.read(t, localID)

	emoji := []store.PollDescriptionEntity{{Type: store.PollDescriptionEntityCustomEmoji, Length: 1, Argument: 987654321}}
	_, err := f.s.EditChannelMessage(context.Background(), f.channel.ID, f.creator.ID, localID, "changed", emoji, editLimits)
	if !errors.Is(err, store.ErrMediaInvalid) {
		t.Fatalf("edit = %v, want ErrMediaInvalid", err)
	}
	if after, afterPts := f.read(t, localID); after.Message != "original" || afterPts != pts {
		t.Fatalf("refused edit changed the post: %q pts %d, want pts %d", after.Message, afterPts, pts)
	}
}

// A non-member's difference reads the reactions of new and edited posts in the
// same snapshot as the posts.
func TestPublicChannelDifferenceReadsPostReactions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newChannelEditStore(t, false)
	if err := f.s.EditChannelUsername(ctx, f.channel.ID, f.creator.ID, "editedpublic"); err != nil {
		t.Fatalf("set username: %v", err)
	}
	localID := f.post(t, f.creator.ID, "original", 1)
	if _, err := f.s.SetChannelMessageReaction(ctx, f.channel.ID, f.member.ID, localID, "👍"); err != nil {
		t.Fatalf("react: %v", err)
	}
	// The window that holds only the new post carries its reactions too.
	posted, err := f.s.PublicChannelDifference(ctx, f.channel.ID, f.outsider.ID, 0, 100)
	if err != nil {
		t.Fatalf("public difference of the new post: %v", err)
	}
	if got := posted.Reactions[localID]; len(got) != 1 || got[0].Count != 1 {
		t.Fatalf("reactions read with the new post = %#v, want one", got)
	}
	_, before := f.read(t, localID)
	if _, err := f.s.EditChannelMessage(ctx, f.channel.ID, f.creator.ID, localID, "changed", nil, editLimits); err != nil {
		t.Fatalf("edit: %v", err)
	}
	read, err := f.s.PublicChannelDifference(ctx, f.channel.ID, f.outsider.ID, before, 10)
	if err != nil {
		t.Fatalf("public difference: %v", err)
	}
	if got := read.Reactions[localID]; len(got) != 1 || got[0].Count != 1 {
		t.Fatalf("reactions read with the difference = %#v, want one", got)
	}
}

// One read serves every viewer of a delivery: the same post and counts, each
// viewer's own choices marked.
func TestReadChannelUpdatesMarksEachViewersReactions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newChannelEditStore(t, false)
	localID := f.post(t, f.creator.ID, "original", 1)
	for userID, reaction := range map[int64]string{f.member.ID: "👍", f.admin.ID: "❤"} {
		if _, err := f.s.SetChannelMessageReaction(ctx, f.channel.ID, userID, localID, reaction); err != nil {
			t.Fatalf("react: %v", err)
		}
	}
	if _, err := f.s.EditChannelMessage(ctx, f.channel.ID, f.creator.ID, localID, "changed", nil, editLimits); err != nil {
		t.Fatalf("edit: %v", err)
	}
	read, err := f.s.ReadChannelUpdates(ctx, f.channel.ID, []int64{f.member.ID, f.admin.ID, f.outsider.ID}, time.Now(),
		func(_ []store.ChannelMember, pts int) (int, int) { return pts - 1, 10 })
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	post, _ := read.Log.Message(localID)
	if len(read.Members) != 2 || len(read.Log.Events()) != 1 || post.Message != "changed" {
		t.Fatalf("read = %d members, events %#v, post %q", len(read.Members), read.Log.Events(), post.Message)
	}
	for userID, want := range map[int64]string{f.member.ID: "👍", f.admin.ID: "❤", f.creator.ID: ""} {
		counts := read.Log.ReactionsFor(userID)[localID]
		var chosen []string
		for _, count := range counts {
			if count.Chosen {
				chosen = append(chosen, count.Reaction)
			}
		}
		if len(counts) != 2 || strings.Join(chosen, "") != want {
			t.Fatalf("viewer %d reactions = %#v, want two with %q chosen", userID, counts, want)
		}
	}
	if got := read.Log.After(read.Pts).Events(); len(got) != 0 {
		t.Fatalf("events after the head = %#v", got)
	}
}

func TestZeroChannelEditHasNoPts(t *testing.T) {
	t.Parallel()
	var edit store.ChannelEdit
	if got := edit.Pts(); got != 0 {
		t.Fatalf("zero edit pts = %d, want 0", got)
	}
}

// A dialog list reads the reactions of one post in each of several channels at
// once: each post gets its own, by position, with the viewer's choice marked.
func TestChannelTopPostReactionsAreReadPerChannel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newChannelEditStore(t, true)
	localID := f.post(t, f.creator.ID, "first", 1)
	other, err := f.s.CreateChannel(ctx, f.member.ID, "Other channel", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	otherPost, _, _, err := f.s.PostChannelMessage(ctx, other.ID, f.member.ID, "second", 2, nil, 0)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	if otherPost.LocalID != localID {
		t.Fatalf("post ids = %d and %d, want equal", localID, otherPost.LocalID)
	}
	for _, r := range []struct {
		userID, channelID int64
		emoji             string
	}{{f.member.ID, f.channel.ID, "👍"}, {f.admin.ID, f.channel.ID, "👍"}, {f.member.ID, other.ID, "🔥"}} {
		if _, err = f.s.SetChannelMessageReaction(ctx, r.channelID, r.userID, localID, r.emoji); err != nil {
			t.Fatalf("react: %v", err)
		}
	}
	want := map[int64][]store.ChannelReactionCount{
		f.channel.ID: {{Reaction: "👍", Count: 2, Chosen: true}},
		other.ID:     {{Reaction: "🔥", Count: 1, Chosen: true}},
	}

	posts := []store.ChannelPostRef{{ChannelID: other.ID, LocalID: localID}, {ChannelID: f.channel.ID, LocalID: localID}}
	read, err := f.s.ChannelReactionsForPosts(ctx, f.member.ID, posts)
	if err != nil {
		t.Fatalf("read reactions: %v", err)
	}
	for _, post := range posts {
		if !reflect.DeepEqual(read[post], want[post.ChannelID]) {
			t.Fatalf("channel %d reactions = %#v, want %#v", post.ChannelID, read[post], want[post.ChannelID])
		}
	}

	dialogs, err := f.s.ChannelDialogsForUser(ctx, f.member.ID)
	if err != nil {
		t.Fatalf("channel dialogs: %v", err)
	}
	if len(dialogs) != len(want) {
		t.Fatalf("channel dialogs = %d, want %d", len(dialogs), len(want))
	}
	for _, dialog := range dialogs {
		if !reflect.DeepEqual(dialog.TopReactions, want[dialog.Channel.ID]) {
			t.Fatalf("dialog %d reactions = %#v, want %#v", dialog.Channel.ID, dialog.TopReactions, want[dialog.Channel.ID])
		}
	}

	snapshot, err := f.s.PeerDialogsSnapshot(ctx, f.member.ID, []store.PeerDialogKey{
		{PeerType: store.PeerTypeChannel, PeerID: f.channel.ID}, {PeerType: store.PeerTypeChannel, PeerID: other.ID},
	})
	if err != nil {
		t.Fatalf("peer dialogs: %v", err)
	}
	if len(snapshot.Dialogs) != len(want) {
		t.Fatalf("peer dialogs = %d, want %d", len(snapshot.Dialogs), len(want))
	}
	for _, dialog := range snapshot.Dialogs {
		if !reflect.DeepEqual(dialog.ChannelReactions, want[dialog.Dialog.PeerID]) {
			t.Fatalf("peer dialog %d reactions = %#v, want %#v", dialog.Dialog.PeerID, dialog.ChannelReactions, want[dialog.Dialog.PeerID])
		}
	}
}

// Callers check membership before they read reactions, so the read checks it
// again: a viewer banned, gone or above whose history floor the post sits gets
// none.
func TestChannelPostReactionsAreHiddenFromAViewerWhoCannotReadThePost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newChannelEditStore(t, true)
	if _, _, _, err := f.s.SetChannelPreHistoryHidden(ctx, f.channel.ID, f.creator.ID, true); err != nil {
		t.Fatalf("hide earlier history: %v", err)
	}
	localID := f.post(t, f.creator.ID, "first", 1)
	if _, err := f.s.SetChannelMessageReaction(ctx, f.channel.ID, f.creator.ID, localID, "👍"); err != nil {
		t.Fatalf("react: %v", err)
	}
	ref := store.ChannelPostRef{ChannelID: f.channel.ID, LocalID: localID}
	read := func(name string, viewerID int64, want int) {
		t.Helper()
		reactions, err := f.s.ChannelReactionsForPosts(ctx, viewerID, []store.ChannelPostRef{ref})
		if err != nil {
			t.Fatalf("%s: read reactions: %v", name, err)
		}
		if len(reactions[ref]) != want {
			t.Errorf("%s reactions = %#v, want %d", name, reactions[ref], want)
		}
	}

	read("member", f.member.ID, 1)
	read("outsider", f.outsider.ID, 0)
	if _, err := f.s.LeaveChannel(ctx, f.channel.ID, f.member.ID); err != nil {
		t.Fatalf("leave: %v", err)
	}
	read("departed member", f.member.ID, 0)
	f.join(t, f.member.ID)
	read("rejoined member", f.member.ID, 0)
	read("admin", f.admin.ID, 1)
	if err := f.s.SetChannelBan(ctx, f.channel.ID, f.creator.ID, f.admin.ID, nil, true); err != nil {
		t.Fatalf("ban: %v", err)
	}
	read("banned admin", f.admin.ID, 0)
}
