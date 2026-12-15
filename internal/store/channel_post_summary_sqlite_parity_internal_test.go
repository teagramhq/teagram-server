package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

type channelPostSummaryDialogParity struct {
	ChannelID   int64
	Title       string
	ReadMaxID   int64
	UnreadCount int
	Pts         int
	TopLocalID  int64
	TopMessage  string
}

type channelPostSummaryPeerParity struct {
	Title       string
	ReadMaxID   int64
	UnreadCount int32
	Pts         int64
	TopLocalID  int64
	TopMessage  string
}

type channelPostSummaryQueryParity struct {
	ChannelUnread int64
	OwnerUnread   int64
	ReadMaxID     int64
	ReadUnread    int32
	HistoryCount  int64
	Dialogs       []channelPostSummaryDialogParity
	PeerDialogs   []channelPostSummaryPeerParity
}

type channelPostSummaryRow [5]int64

func TestChannelPostSummaryQueriesMatchPostgres(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx := context.Background()

	postgres, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open Postgres store: %v", err)
	}
	t.Cleanup(func() {
		if err := postgres.Close(); err != nil {
			t.Errorf("close Postgres store: %v", err)
		}
	})
	sqliteStore, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "channel-post-summary-parity.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteStore.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	setChannelPostSummaryIDSource(postgres, []int64{3_000_000_002, 3_000_000_002, 3_000_000_001})
	setChannelPostSummaryIDSource(sqliteStore, []int64{3_000_000_002, 3_000_000_002, 3_000_000_001})
	postgresFixture := seedChannelPostSummaryParity(t, ctx, postgres, "+15551250351")
	sqliteFixture := seedChannelPostSummaryParity(t, ctx, sqliteStore, "+15551250351")

	for _, fixture := range []channelPostSummaryFixture{postgresFixture, sqliteFixture} {
		before, err := channelPostSummaryRows(ctx, fixture.store, fixture.channelIDs[0])
		if err != nil {
			t.Fatalf("read summaries before initialization: %v", err)
		}
		if err := fixture.store.InitializeChannelPostSummaries(ctx, fixture.channelIDs[0]); err != nil {
			t.Fatalf("rebuild channel summaries: %v", err)
		}
		after, err := channelPostSummaryRows(ctx, fixture.store, fixture.channelIDs[0])
		if err != nil {
			t.Fatalf("read summaries after initialization: %v", err)
		}
		if fixture.store.isSQLite() && !reflect.DeepEqual(before, after) {
			t.Fatalf("channel %d summaries differ from a fresh initialization:\nbefore: %v\nafter:  %v", fixture.channelIDs[0], before, after)
		}

		if _, err := fixture.store.pool.Exec(ctx, `
			DELETE FROM channel_post_summaries WHERE channel_id = $1 AND scope_kind IN (2, 3)
		`, fixture.channelIDs[0]); err != nil {
			t.Fatalf("clear expiring summary rows: %v", err)
		}
		if _, err := fixture.store.pool.Exec(ctx, `
			UPDATE channel_post_summary_state SET expiring_ready = false WHERE channel_id = $1
		`, fixture.channelIDs[0]); err != nil {
			t.Fatalf("mark expiring summaries unready: %v", err)
		}
		var expiringReady bool
		var expiringNodeCount int64
		if err := fixture.store.pool.QueryRow(ctx, `
			SELECT state.expiring_ready,
			       (SELECT count(*) FROM channel_post_summaries AS summary
			        WHERE summary.channel_id = state.channel_id AND summary.scope_kind IN (2, 3))
			FROM channel_post_summary_state AS state
			WHERE state.channel_id = $1
		`, fixture.channelIDs[0]).Scan(&expiringReady, &expiringNodeCount); err != nil {
			t.Fatalf("read expiring summary readiness before fallback count: %v", err)
		}
		if expiringReady || expiringNodeCount != 0 {
			t.Fatalf("expiring summaries before fallback count = ready %v, %d nodes; want unready and no nodes", expiringReady, expiringNodeCount)
		}
		fallbackHistory, err := fixture.store.q.CountChannelHistory(ctx, db.CountChannelHistoryParams{
			ChannelID: fixture.channelIDs[0],
			OwnerID:   fixture.readerID,
		})
		if err != nil {
			t.Fatalf("count channel history before expiring summary rebuild: %v", err)
		}
		if fallbackHistory.ExpiredPostCount != 1 {
			t.Fatalf("fallback expired post count = %d, want 1 while expiring summaries are unready", fallbackHistory.ExpiredPostCount)
		}
		if got := fallbackHistory.TotalLive - fallbackHistory.ExpiredPostCount + fallbackHistory.ServiceCount; got != 3 {
			t.Fatalf("fallback channel history count = %d, want 3", got)
		}
		initialized, remaining, err := fixture.store.InitializeChannelPostExpiringSummaries(ctx, 10)
		if err != nil || initialized != 1 || remaining != 0 {
			t.Fatalf("rebuild expiring summaries = %d initialized, %d remaining, err %v; want 1/0", initialized, remaining, err)
		}
		rebuilt, err := channelPostSummaryRows(ctx, fixture.store, fixture.channelIDs[0])
		if err != nil {
			t.Fatalf("read summaries after expiring rebuild: %v", err)
		}
		if fixture.store.isSQLite() && !reflect.DeepEqual(before, rebuilt) {
			t.Fatalf("channel %d expiring summaries differ after rebuild:\nbefore: %v\nrebuilt: %v", fixture.channelIDs[0], before, rebuilt)
		}
	}

	postgresResult := readChannelPostSummaryQueryParity(t, ctx, postgres, postgresFixture)
	sqliteResult := readChannelPostSummaryQueryParity(t, ctx, sqliteStore, sqliteFixture)
	if !reflect.DeepEqual(postgresResult, sqliteResult) {
		t.Fatalf("SQLite summary-backed queries differ from Postgres:\nPostgres: %+v\nSQLite:  %+v", postgresResult, sqliteResult)
	}
	wantDialogIDs := append([]int64(nil), sqliteFixture.channelIDs...)
	slices.Sort(wantDialogIDs)
	for _, result := range []struct {
		name string
		rows []channelPostSummaryDialogParity
	}{
		{name: "Postgres", rows: postgresResult.Dialogs},
		{name: "SQLite", rows: sqliteResult.Dialogs},
	} {
		gotDialogIDs := make([]int64, len(result.rows))
		for i, row := range result.rows {
			gotDialogIDs[i] = row.ChannelID
		}
		if !reflect.DeepEqual(gotDialogIDs, wantDialogIDs) {
			t.Fatalf("%s channel dialog IDs = %v, want ascending IDs %v", result.name, gotDialogIDs, wantDialogIDs)
		}
	}
}

type channelPostSummaryFixture struct {
	store      *Store
	ownerID    int64
	readerID   int64
	channelIDs []int64
}

func setChannelPostSummaryIDSource(s *Store, ids []int64) {
	index := 0
	s.newChannelID = func() (int64, error) {
		if index == len(ids) {
			return 0, errors.New("channel post summary fixture exhausted channel IDs")
		}
		id := ids[index]
		index++
		return id, nil
	}
}

func seedChannelPostSummaryParity(t *testing.T, ctx context.Context, s *Store, phone string) channelPostSummaryFixture {
	t.Helper()
	owner, err := s.CreateUser(ctx, phone)
	if err != nil {
		t.Fatalf("create channel owner: %v", err)
	}
	reader, err := s.CreateUser(ctx, phone+"1")
	if err != nil {
		t.Fatalf("create channel reader: %v", err)
	}
	author, err := s.CreateUser(ctx, phone+"2")
	if err != nil {
		t.Fatalf("create second channel author: %v", err)
	}
	first, err := s.CreateChannel(ctx, owner.ID, "Summary main", "", true)
	if err != nil {
		t.Fatalf("create first channel: %v", err)
	}
	second, err := s.CreateChannel(ctx, owner.ID, "Summary empty", "", true)
	if err != nil {
		t.Fatalf("create second channel after an ID collision: %v", err)
	}
	if _, err := JoinChannelMember(ctx, s, first.ID, reader.ID); err != nil {
		t.Fatalf("join reader to first channel: %v", err)
	}
	if _, err := JoinChannelMember(ctx, s, second.ID, reader.ID); err != nil {
		t.Fatalf("join reader to second channel: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE channels SET ttl_period = 86400 WHERE id = $1`, first.ID); err != nil {
		t.Fatalf("enable channel post TTL: %v", err)
	}

	post := func(fromID int64, text string, randomID int64) ChannelMessage {
		t.Helper()
		message, _, _, err := s.PostChannelMessage(ctx, first.ID, fromID, text, randomID, nil, 0)
		if err != nil {
			t.Fatalf("post %q: %v", text, err)
		}
		return message
	}
	firstPost := post(owner.ID, "first live", 81001)
	authorPost := post(owner.ID, "author scope", 81002)
	deletePost := post(author.ID, "physically deleted", 81003)
	expiredPost := post(owner.ID, "expired but unswept", 81004)
	sweptPost := post(author.ID, "expired and swept", 81005)

	if _, err := s.pool.Exec(ctx, `UPDATE channel_messages SET message = 'content edit' WHERE channel_id = $1 AND local_id = $2`, first.ID, firstPost.LocalID); err != nil {
		t.Fatalf("edit post content: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE channel_messages SET from_id = $1 WHERE channel_id = $2 AND local_id = $3`, author.ID, first.ID, authorPost.LocalID); err != nil {
		t.Fatalf("change post author scope: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE channel_messages SET action_type = 1 WHERE channel_id = $1 AND local_id = $2`, first.ID, authorPost.LocalID); err != nil {
		t.Fatalf("hide post as a service action: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE channel_messages SET action_type = 0 WHERE channel_id = $1 AND local_id = $2`, first.ID, authorPost.LocalID); err != nil {
		t.Fatalf("restore post visibility: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM channel_messages WHERE channel_id = $1 AND local_id = $2`, first.ID, deletePost.LocalID); err != nil {
		t.Fatalf("physically delete post: %v", err)
	}
	if err := setChannelPostSummaryExpiry(ctx, s, first.ID, expiredPost.LocalID, time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatalf("expire unswept post: %v", err)
	}
	if err := setChannelPostSummaryExpiry(ctx, s, first.ID, sweptPost.LocalID, time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatalf("expire post before TTL sweep: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE channel_messages SET deleted = true WHERE channel_id = $1 AND local_id = $2`, first.ID, sweptPost.LocalID); err != nil {
		t.Fatalf("sweep expired post: %v", err)
	}
	return channelPostSummaryFixture{
		store:      s,
		ownerID:    owner.ID,
		readerID:   reader.ID,
		channelIDs: []int64{first.ID, second.ID},
	}
}

func setChannelPostSummaryExpiry(ctx context.Context, s *Store, channelID, localID int64, expiresAt time.Time) error {
	if sqlitePool, ok := s.pool.(*sqlitePool); ok {
		_, err := sqlitePool.db.ExecContext(ctx, `
			UPDATE channel_messages SET expires_at = ?1 WHERE channel_id = ?2 AND local_id = ?3
		`, expiresAt.UTC().UnixMicro(), channelID, localID)
		return err
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE channel_messages SET expires_at = $1 WHERE channel_id = $2 AND local_id = $3
	`, expiresAt.UTC(), channelID, localID)
	return err
}

func channelPostSummaryRows(ctx context.Context, s *Store, channelID int64) ([]channelPostSummaryRow, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT scope_kind, author_id, depth, prefix, live_count
		FROM channel_post_summaries
		WHERE channel_id = $1
		ORDER BY scope_kind, author_id, depth, prefix
	`, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var summaries []channelPostSummaryRow
	for rows.Next() {
		var summary channelPostSummaryRow
		if err := rows.Scan(&summary[0], &summary[1], &summary[2], &summary[3], &summary[4]); err != nil {
			return nil, err
		}
		summaries = append(summaries, summary)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return summaries, nil
}

func readChannelPostSummaryQueryParity(
	t *testing.T,
	ctx context.Context,
	s *Store,
	fixture channelPostSummaryFixture,
) channelPostSummaryQueryParity {
	t.Helper()
	channelID := fixture.channelIDs[0]
	suffix, err := s.q.ChannelPostUnreadSuffixCounts(ctx, db.ChannelPostUnreadSuffixCountsParams{
		ChannelID: channelID,
		ViewerID:  fixture.readerID,
		Marker:    1,
	})
	if err != nil {
		t.Fatalf("read channel unread suffix summary: %v", err)
	}
	channelUnread, err := channelPostUnreadSummaryCount(suffix.Entitled, suffix.StatusExists, suffix.Version, suffix.Ready, suffix.TotalLive, suffix.AuthorLive)
	if err != nil {
		t.Fatalf("validate channel unread suffix summary: %v", err)
	}
	ownerUnread, err := s.q.UnreadCountForOwner(ctx, fixture.readerID)
	if err != nil {
		t.Fatalf("read owner unread count: %v", err)
	}
	if ownerUnread.UnavailableChannelCount != 0 || ownerUnread.CorruptChannelCount != 0 {
		t.Fatalf("owner unread summary reports unavailable/corrupt channels: %+v", ownerUnread)
	}
	readState, err := s.q.ChannelReadStateForViewer(ctx, db.ChannelReadStateForViewerParams{
		ChannelID: channelID,
		UserID:    fixture.readerID,
	})
	if err != nil {
		t.Fatalf("read channel read state: %v", err)
	}
	history, err := s.q.CountChannelHistory(ctx, db.CountChannelHistoryParams{
		ChannelID: channelID,
		OwnerID:   fixture.readerID,
	})
	if err != nil {
		t.Fatalf("count channel history: %v", err)
	}
	postCount, err := channelPostUnreadSummaryCount(history.Entitled, history.StatusExists, history.SummaryVersion, history.SummaryReady, history.TotalLive, 0)
	if err != nil {
		t.Fatalf("validate channel history summary: %v", err)
	}
	if history.ExpiringCorrupt || history.ExpiredPostCount > postCount {
		t.Fatalf("channel history summary is inconsistent: %+v", history)
	}
	dialogs, err := s.ChannelDialogsForUser(ctx, fixture.readerID)
	if err != nil {
		t.Fatalf("read channel dialogs: %v", err)
	}
	dialogParity := make([]channelPostSummaryDialogParity, 0, len(dialogs))
	for _, row := range dialogs {
		var topLocalID int64
		var topMessage string
		if row.Top != nil {
			topLocalID = row.Top.LocalID
			topMessage = row.Top.Message
		}
		dialogParity = append(dialogParity, channelPostSummaryDialogParity{
			ChannelID:   row.Channel.ID,
			Title:       row.Channel.Title,
			ReadMaxID:   row.ReadInboxMaxID,
			UnreadCount: row.UnreadCount,
			Pts:         row.Pts,
			TopLocalID:  topLocalID,
			TopMessage:  topMessage,
		})
	}
	peerRows, err := s.q.PeerChannelDialogsForOwner(ctx, db.PeerChannelDialogsForOwnerParams{
		OwnerID:    fixture.readerID,
		ChannelIds: fixture.channelIDs,
	})
	if err != nil {
		t.Fatalf("read peer channel dialogs: %v", err)
	}
	peerParity := make([]channelPostSummaryPeerParity, 0, len(peerRows))
	for _, row := range peerRows {
		peerParity = append(peerParity, channelPostSummaryPeerParity{
			Title:       row.ChannelTitle,
			ReadMaxID:   row.ReadInboxMaxID,
			UnreadCount: row.UnreadCount,
			Pts:         row.ChannelPts,
			TopLocalID:  row.TopLocalID,
			TopMessage:  row.TopMessage,
		})
	}
	sort.Slice(peerParity, func(i, j int) bool { return peerParity[i].Title < peerParity[j].Title })
	return channelPostSummaryQueryParity{
		ChannelUnread: channelUnread,
		OwnerUnread:   ownerUnread.UnreadCount,
		ReadMaxID:     readState.ReadMaxID,
		ReadUnread:    readState.UnreadCount,
		HistoryCount:  postCount - history.ExpiredPostCount + history.ServiceCount,
		Dialogs:       dialogParity,
		PeerDialogs:   peerParity,
	}
}
