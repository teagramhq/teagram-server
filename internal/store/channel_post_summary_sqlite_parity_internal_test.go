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

	"github.com/jackc/pgx/v5"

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
	ChannelUnread    int64
	SuffixTotalLive  int64
	SuffixAuthorLive int64
	OwnerUnread      int64
	ReadMaxID        int64
	ReadUnread       int32
	HistoryCount     int64
	Dialogs          []channelPostSummaryDialogParity
	PeerDialogs      []channelPostSummaryPeerParity
}

type channelPostSummaryRow [5]int64

type channelHistoryExpiredFloorParity struct {
	Count                int
	ExpiredPostCount     int64
	ExpiredBacklogLarger bool
	VisibleLocalIDs      []int64
}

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

	setChannelPostSummaryIDSource(postgres, []int64{3_000_000_002, 3_000_000_002, 3_000_000_001, 3_000_000_003, 3_000_000_004})
	setChannelPostSummaryIDSource(sqliteStore, []int64{3_000_000_002, 3_000_000_002, 3_000_000_001, 3_000_000_003, 3_000_000_004})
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
		if fallbackHistory.ExpiredPostCount != 2 {
			t.Fatalf("fallback expired post count = %d, want 2 while expiring summaries are unready", fallbackHistory.ExpiredPostCount)
		}
		if got := fallbackHistory.TotalLive - fallbackHistory.ExpiredPostCount + fallbackHistory.ServiceCount; got != 8 {
			t.Fatalf("fallback channel history count = %d, want 8", got)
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

	wantDialogIDs := append([]int64(nil), sqliteFixture.channelIDs...)
	slices.Sort(wantDialogIDs)
	for _, marker := range []int64{1, 2, 4} {
		for _, fixture := range []struct {
			name string
			data channelPostSummaryFixture
		}{
			{name: "Postgres", data: postgresFixture},
			{name: "SQLite", data: sqliteFixture},
		} {
			advanced, err := fixture.data.store.AdvanceChannelReadMarker(ctx, fixture.data.channelIDs[0], fixture.data.readerID, marker)
			if err != nil {
				t.Fatalf("advance %s reader marker to %d: %v", fixture.name, marker, err)
			}
			if advanced != marker {
				t.Fatalf("%s reader marker = %d, want %d", fixture.name, advanced, marker)
			}
		}
		postgresResult := readChannelPostSummaryQueryParity(t, ctx, postgres, postgresFixture, marker)
		sqliteResult := readChannelPostSummaryQueryParity(t, ctx, sqliteStore, sqliteFixture, marker)
		if !reflect.DeepEqual(postgresResult, sqliteResult) {
			t.Fatalf("SQLite summary-backed queries differ from Postgres at marker %d:\nPostgres: %+v\nSQLite:  %+v", marker, postgresResult, sqliteResult)
		}
		if marker == 2 || marker == 4 {
			wantUnread := postgresResult.SuffixTotalLive - postgresResult.SuffixAuthorLive
			if postgresResult.SuffixAuthorLive == 0 || wantUnread <= 0 {
				t.Fatalf("marker %d did not exercise viewer-authored and other unread posts: total %d, author %d", marker, postgresResult.SuffixTotalLive, postgresResult.SuffixAuthorLive)
			}
			if postgresResult.ChannelUnread != wantUnread || postgresResult.OwnerUnread != wantUnread || int64(postgresResult.ReadUnread) != wantUnread {
				t.Fatalf("marker %d unread lookups disagree with suffix: channel %d, owner %d, read state %d, suffix total %d author %d", marker, postgresResult.ChannelUnread, postgresResult.OwnerUnread, postgresResult.ReadUnread, postgresResult.SuffixTotalLive, postgresResult.SuffixAuthorLive)
			}
			if postgresResult.ReadMaxID != marker {
				t.Fatalf("read-state marker = %d, want %d", postgresResult.ReadMaxID, marker)
			}
			mainDialogFound := false
			for _, dialog := range postgresResult.Dialogs {
				if dialog.ChannelID != postgresFixture.channelIDs[0] {
					continue
				}
				mainDialogFound = true
				if int64(dialog.UnreadCount) != wantUnread || dialog.ReadMaxID != marker {
					t.Fatalf("channel dialog at marker %d = unread %d, read max %d; want unread %d and read max %d", marker, dialog.UnreadCount, dialog.ReadMaxID, wantUnread, marker)
				}
			}
			if !mainDialogFound {
				t.Fatal("main channel dialog missing from parity result")
			}
			mainPeerFound := false
			for _, peer := range postgresResult.PeerDialogs {
				if peer.Title != "Summary main" {
					continue
				}
				mainPeerFound = true
				if int64(peer.UnreadCount) != wantUnread || peer.ReadMaxID != marker {
					t.Fatalf("peer dialog at marker %d = unread %d, read max %d; want unread %d and read max %d", marker, peer.UnreadCount, peer.ReadMaxID, wantUnread, marker)
				}
			}
			if !mainPeerFound {
				t.Fatal("main peer dialog missing from parity result")
			}
		}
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

	for _, fixture := range []struct {
		name string
		data channelPostSummaryFixture
	}{
		{name: "Postgres", data: postgresFixture},
		{name: "SQLite", data: sqliteFixture},
	} {
		name := fixture.name
		data := fixture.data
		outsider, err := data.store.CreateUser(ctx, "+15551250399")
		if err != nil {
			t.Fatalf("create absent history viewer: %v", err)
		}
		if _, err = data.store.q.CountChannelHistory(ctx, db.CountChannelHistoryParams{
			ChannelID: data.channelIDs[0],
			OwnerID:   outsider.ID,
		}); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("%s history count for absent viewer = %v, want pgx.ErrNoRows", name, err)
		}

		bannedUntil := time.Now().Add(time.Hour)
		if err = data.store.SetChannelBan(ctx, data.channelIDs[0], data.ownerID, data.readerID, &bannedUntil, false); err != nil {
			t.Fatalf("ban history viewer: %v", err)
		}
		if _, err = data.store.q.CountChannelHistory(ctx, db.CountChannelHistoryParams{
			ChannelID: data.channelIDs[0],
			OwnerID:   data.readerID,
		}); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("%s history count for banned viewer = %v, want pgx.ErrNoRows", name, err)
		}
	}
	for _, fixture := range []struct {
		name string
		data channelPostSummaryFixture
	}{
		{name: "Postgres", data: postgresFixture},
		{name: "SQLite", data: sqliteFixture},
	} {
		assertChannelDialogTTLSuccessorAfterEvenFloor(t, ctx, fixture.name, fixture.data.store, fixture.data.ownerID)
	}
	postgresHistory := assertChannelHistoryExpiredFloor(t, ctx, "Postgres", postgres, postgresFixture.ownerID)
	sqliteHistory := assertChannelHistoryExpiredFloor(t, ctx, "SQLite", sqliteStore, sqliteFixture.ownerID)
	if !reflect.DeepEqual(postgresHistory, sqliteHistory) {
		t.Fatalf("SQLite expired-floor history differs from Postgres: Postgres %+v, SQLite %+v", postgresHistory, sqliteHistory)
	}
}

func assertChannelDialogTTLSuccessorAfterEvenFloor(t *testing.T, ctx context.Context, dialect string, s *Store, ownerID int64) {
	t.Helper()
	channel, err := s.CreateChannel(ctx, ownerID, "TTL even floor "+dialect, "", true)
	if err != nil {
		t.Fatalf("create %s even-floor TTL channel: %v", dialect, err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE channels SET ttl_period = 86400 WHERE id = $1`, channel.ID); err != nil {
		t.Fatalf("enable %s channel TTL: %v", dialect, err)
	}
	post := func(text string, randomID int64) ChannelMessage {
		t.Helper()
		message, _, _, err := s.PostChannelMessage(ctx, channel.ID, ownerID, text, randomID, nil, 0)
		if err != nil {
			t.Fatalf("post %s %q: %v", dialect, text, err)
		}
		return message
	}
	post("post at history floor", 84001)
	live := post("live TTL post after floor", 84002)
	deleted := post("newer deleted post", 84003)
	if live.LocalID != 3 || deleted.LocalID != 4 {
		t.Fatalf("%s post IDs = %d and %d, want 3 and 4", dialect, live.LocalID, deleted.LocalID)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE channel_messages SET deleted = true WHERE channel_id = $1 AND local_id = $2`, channel.ID, deleted.LocalID); err != nil {
		t.Fatalf("delete newest %s post: %v", dialect, err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE channel_participants SET available_min_id = 2 WHERE channel_id = $1 AND user_id = $2`, channel.ID, ownerID); err != nil {
		t.Fatalf("set %s even history floor: %v", dialect, err)
	}

	dialogs, err := s.ChannelDialogsForUser(ctx, ownerID)
	if err != nil {
		t.Fatalf("read %s channel dialogs: %v", dialect, err)
	}
	var foundChannel bool
	for _, dialog := range dialogs {
		if dialog.Channel.ID != channel.ID {
			continue
		}
		foundChannel = true
		if dialog.Top == nil || dialog.Top.LocalID != live.LocalID {
			t.Fatalf("%s channel dialog top = %+v, want live TTL post %d", dialect, dialog.Top, live.LocalID)
		}
	}
	if !foundChannel {
		t.Fatalf("%s channel dialog %d missing", dialect, channel.ID)
	}

	peerDialogs, err := s.q.PeerChannelDialogsForOwner(ctx, db.PeerChannelDialogsForOwnerParams{
		OwnerID:    ownerID,
		ChannelIds: []int64{channel.ID},
	})
	if err != nil {
		t.Fatalf("read %s peer channel dialogs: %v", dialect, err)
	}
	if len(peerDialogs) != 1 || peerDialogs[0].TopLocalID != live.LocalID {
		t.Fatalf("%s peer dialog top = %+v, want live TTL post %d", dialect, peerDialogs, live.LocalID)
	}
}

func assertChannelHistoryExpiredFloor(t *testing.T, ctx context.Context, dialect string, s *Store, ownerID int64) channelHistoryExpiredFloorParity {
	t.Helper()
	channel, err := s.CreateChannel(ctx, ownerID, "Expired backlog floor "+dialect, "", true)
	if err != nil {
		t.Fatalf("create %s expired-floor channel: %v", dialect, err)
	}
	post := func(text string, randomID int64) ChannelMessage {
		t.Helper()
		message, _, duplicate, err := s.PostChannelMessage(ctx, channel.ID, ownerID, text, randomID, nil, 0)
		if err != nil || duplicate {
			t.Fatalf("post %s %q: duplicate=%v err=%v", dialect, text, duplicate, err)
		}
		return message
	}
	floorPost := post("post at history floor", 85001)
	if _, err := s.pool.Exec(ctx, `UPDATE channels SET ttl_period = 86400 WHERE id = $1`, channel.ID); err != nil {
		t.Fatalf("enable %s history TTL: %v", dialect, err)
	}
	expiredBefore := post("expired before live post", 85002)
	live := post("unexpired post at floor suffix", 85003)
	expiredAfter := post("expired after live post", 85004)
	if floorPost.LocalID != 2 || expiredBefore.LocalID != 3 || live.LocalID != 4 || expiredAfter.LocalID != 5 {
		t.Fatalf("%s history post IDs = %d, %d, %d, %d; want 2, 3, 4, 5", dialect, floorPost.LocalID, expiredBefore.LocalID, live.LocalID, expiredAfter.LocalID)
	}
	if err := setChannelPostSummaryExpiry(ctx, s, channel.ID, expiredBefore.LocalID, time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatalf("expire post 3 in %s: %v", dialect, err)
	}
	if err := setChannelPostSummaryExpiry(ctx, s, channel.ID, live.LocalID, time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatalf("keep post 4 live in %s: %v", dialect, err)
	}
	if err := setChannelPostSummaryExpiry(ctx, s, channel.ID, expiredAfter.LocalID, time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatalf("expire post 5 in %s: %v", dialect, err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE channel_participants SET available_min_id = 2 WHERE channel_id = $1 AND user_id = $2`, channel.ID, ownerID); err != nil {
		t.Fatalf("set %s history floor: %v", dialect, err)
	}

	historyCount, err := s.q.CountChannelHistory(ctx, db.CountChannelHistoryParams{ChannelID: channel.ID, OwnerID: ownerID})
	if err != nil {
		t.Fatalf("count %s expired-floor history: %v", dialect, err)
	}
	if !historyCount.ExpiredBacklogLarger || historyCount.ExpiredPostCount != 2 {
		t.Fatalf("%s expired-floor summary = backlog larger %v, expired %d; want true and 2", dialect, historyCount.ExpiredBacklogLarger, historyCount.ExpiredPostCount)
	}
	visible, count, err := s.ChannelHistoryWithOffset(ctx, channel.ID, ownerID, 0, 0, 0, 0, 0, 10)
	if err != nil {
		t.Fatalf("read %s expired-floor history page: %v", dialect, err)
	}
	if count != 1 || len(visible) != 1 || visible[0].LocalID != live.LocalID {
		t.Fatalf("%s expired-floor page count=%d rows=%+v; want count 1 with only post 4", dialect, count, visible)
	}
	return channelHistoryExpiredFloorParity{
		Count:                count,
		ExpiredPostCount:     historyCount.ExpiredPostCount,
		ExpiredBacklogLarger: historyCount.ExpiredBacklogLarger,
		VisibleLocalIDs:      []int64{visible[0].LocalID},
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
	post(reader.ID, "reader post at marker two boundary", 81003)
	readerEvenMarkerPost := post(reader.ID, "reader post at marker four boundary", 81012)
	if readerEvenMarkerPost.LocalID != 5 {
		t.Fatalf("reader boundary post local ID = %d, want 5 (marker 4 + 1)", readerEvenMarkerPost.LocalID)
	}
	expiredPost := post(owner.ID, "expired but unswept", 81004)
	post(reader.ID, "reader post at marker four boundary", 81005)
	post(owner.ID, "unread owner post", 81006)
	post(reader.ID, "reader post after both markers", 81007)
	deletePost := post(author.ID, "physically deleted", 81008)
	readerDeletedPost := post(reader.ID, "reader post deleted", 81009)
	readerExpiredPost := post(reader.ID, "reader post expired", 81010)
	sweptPost := post(author.ID, "expired and swept", 81011)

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
	if _, err := s.pool.Exec(ctx, `UPDATE channel_messages SET deleted = true WHERE channel_id = $1 AND local_id = $2`, first.ID, readerDeletedPost.LocalID); err != nil {
		t.Fatalf("delete reader-authored post: %v", err)
	}
	if err := setChannelPostSummaryExpiry(ctx, s, first.ID, expiredPost.LocalID, time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatalf("expire unswept post: %v", err)
	}
	if err := setChannelPostSummaryExpiry(ctx, s, first.ID, readerExpiredPost.LocalID, time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatalf("expire reader-authored post: %v", err)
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
	marker int64,
) channelPostSummaryQueryParity {
	t.Helper()
	channelID := fixture.channelIDs[0]
	suffix, err := s.q.ChannelPostUnreadSuffixCounts(ctx, db.ChannelPostUnreadSuffixCountsParams{
		ChannelID: channelID,
		ViewerID:  fixture.readerID,
		Marker:    marker,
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
		ChannelUnread:    channelUnread,
		SuffixTotalLive:  suffix.TotalLive,
		SuffixAuthorLive: suffix.AuthorLive,
		OwnerUnread:      ownerUnread.UnreadCount,
		ReadMaxID:        readState.ReadMaxID,
		ReadUnread:       readState.UnreadCount,
		HistoryCount:     postCount - history.ExpiredPostCount + history.ServiceCount,
		Dialogs:          dialogParity,
		PeerDialogs:      peerParity,
	}
}
