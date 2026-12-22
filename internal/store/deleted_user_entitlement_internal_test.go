package store

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

func TestChannelHistoryUserEntitlementRequiresLiveViewer(t *testing.T) {
	pgtest.SkipSQLite(t, "uses the PostgreSQL-only ChannelHistoryUsersForViewer query")
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	viewer, err := s.CreateUser(ctx, "+15551509401")
	if err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	member, err := s.CreateUser(ctx, "+15551509402")
	if err != nil {
		t.Fatalf("create channel member: %v", err)
	}
	channel, err := s.CreateChannel(ctx, viewer.ID, "History user entitlement", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	if _, err := s.AddChannelMembers(ctx, channel.ID, viewer.ID, []int64{member.ID}); err != nil {
		t.Fatalf("add channel member: %v", err)
	}

	load := func() []db.ChannelHistoryUsersForViewerRow {
		t.Helper()
		rows, err := s.q.ChannelHistoryUsersForViewer(ctx, db.ChannelHistoryUsersForViewerParams{
			ViewerID: viewer.ID,
			Ids:      []int64{member.ID},
		})
		if err != nil {
			t.Fatalf("load channel history user: %v", err)
		}
		if len(rows) != 1 {
			t.Fatalf("channel history user rows = %d, want 1", len(rows))
		}
		return rows
	}
	if !load()[0].Entitled {
		t.Fatal("live viewer has no channel-member profile entitlement")
	}
	if _, err := s.pool.Exec(ctx, `UPDATE users SET deleted_at=now() WHERE id=$1`, viewer.ID); err != nil {
		t.Fatalf("delete viewer: %v", err)
	}
	if load()[0].Entitled {
		t.Fatal("deleted viewer retained profile entitlement through channel membership")
	}
}

func TestDeletedChannelCreatorCannotReadAdminPostsInVisibilityQueries(t *testing.T) {
	pgtest.SkipSQLite(t, "inspects the PostgreSQL-only visibility query results")
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	creator, err := s.CreateUser(ctx, "+15551509403")
	if err != nil {
		t.Fatalf("create creator: %v", err)
	}
	admin, err := s.CreateUser(ctx, "+15551509404")
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	channel, err := s.CreateChannel(ctx, creator.ID, "Deleted history viewer", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	if _, err := s.AddChannelMembers(ctx, channel.ID, creator.ID, []int64{admin.ID}); err != nil {
		t.Fatalf("add admin: %v", err)
	}
	if err := s.SetChannelRole(ctx, channel.ID, creator.ID, admin.ID, 1); err != nil {
		t.Fatalf("promote admin: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE users SET deleted_at=now() WHERE id=$1`, creator.ID); err != nil {
		t.Fatalf("delete creator: %v", err)
	}
	post, _, _, err := s.PostChannelMessage(ctx, channel.ID, admin.ID, "post after deletion", 9151404, nil, 0)
	if err != nil {
		t.Fatalf("post as admin after deletion: %v", err)
	}
	messageID := int32(post.LocalID) //nolint:gosec // local_id fits Telegram's message id
	if _, _, err := s.SetChannelPinnedMessage(ctx, channel.ID, admin.ID, &messageID); err != nil {
		t.Fatalf("pin admin post: %v", err)
	}

	history, err := s.q.CountChannelHistory(ctx, db.CountChannelHistoryParams{ChannelID: channel.ID, OwnerID: creator.ID})
	if !errors.Is(err, pgx.ErrNoRows) || history.Entitled {
		t.Errorf("deleted creator history query = (entitled=%v, err=%v), want no entitlement", history.Entitled, err)
	}
	search, err := s.q.SearchChannelPostsPage(ctx, db.SearchChannelPostsPageParams{
		OwnerID: creator.ID, ChannelID: channel.ID, Query: "post after deletion", Lim: 10,
	})
	if err != nil || len(search) != 0 {
		t.Errorf("deleted creator search query = (%d rows, err=%v), want no posts", len(search), err)
	}
	pinned, err := s.q.SearchPinnedChannelPostForMember(ctx, db.SearchPinnedChannelPostForMemberParams{
		OwnerID: creator.ID, ChannelID: channel.ID, Lim: 10,
	})
	if err != nil || len(pinned) != 0 {
		t.Errorf("deleted creator pinned search query = (%d rows, err=%v), want no posts", len(pinned), err)
	}
}
