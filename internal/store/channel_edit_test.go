package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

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
	got, err := f.s.EditChannelMessage(ctx, f.channel.ID, f.admin.ID, localID, "narwhal news", bold, 1024)
	if err != nil {
		t.Fatalf("edit: %v", err)
	}
	after, afterPts := f.read(t, localID)
	if got != pts+1 || afterPts != pts+1 {
		t.Fatalf("edit pts = %d, channel pts = %d, want %d", got, afterPts, pts+1)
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
			_, err := f.s.EditChannelMessage(ctx, f.channel.ID, userID, localID, "changed", nil, 1024)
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
	_, err := f.s.EditChannelMessage(context.Background(), f.channel.ID, f.creator.ID, localID, "changed", emoji, 1024)
	if !errors.Is(err, store.ErrMediaInvalid) {
		t.Fatalf("edit = %v, want ErrMediaInvalid", err)
	}
	if after, afterPts := f.read(t, localID); after.Message != "original" || afterPts != pts {
		t.Fatalf("refused edit changed the post: %q pts %d, want pts %d", after.Message, afterPts, pts)
	}
}
