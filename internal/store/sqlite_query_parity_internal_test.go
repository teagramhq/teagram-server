package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

func TestChannelDialogQueriesMatchPostgres(t *testing.T) {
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
	sqliteStore, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "channel-dialog-query-parity.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteStore.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	type result struct {
		TopLocalID int64
		TopMessage string
		Unread     int
		Pts        int64
		Pinned     bool
	}
	type queryResult struct {
		ChannelDialog result
		PeerDialog    result
		ReadState     db.ChannelReadStateForViewerRow
		UnreadSuffix  db.ChannelPostUnreadSuffixCountsRow
		OwnerUnread   db.UnreadCountForOwnerRow
		HistoryCount  db.CountChannelHistoryRow
		ByDate        []int64
		Unexpired     []int64
		Around        []int64
	}
	seed := func(s *Store) queryResult {
		t.Helper()
		owner, err := s.CreateUser(ctx, "+15559995001")
		if err != nil {
			t.Fatalf("create owner: %v", err)
		}
		author, err := s.CreateUser(ctx, "+15559995002")
		if err != nil {
			t.Fatalf("create author: %v", err)
		}
		const channelID = int64(900001)
		if _, err := s.q.InsertChannel(ctx, db.InsertChannelParams{
			ID: channelID, Title: "parity channel", CreatorID: owner.ID, Megagroup: true,
		}); err != nil {
			t.Fatalf("insert channel: %v", err)
		}
		if err := s.q.InsertChannelState(ctx, channelID); err != nil {
			t.Fatalf("insert channel state: %v", err)
		}
		if err := s.q.InsertChannelParticipant(ctx, db.InsertChannelParticipantParams{
			ChannelID: channelID, UserID: owner.ID, Role: 2, JoinPts: 0, AvailableMinID: 0,
		}); err != nil {
			t.Fatalf("insert owner membership: %v", err)
		}
		if err := s.q.InsertChannelCreateMessage(ctx, db.InsertChannelCreateMessageParams{
			ChannelID: channelID, LocalID: 1, FromID: owner.ID, Message: "parity channel",
		}); err != nil {
			t.Fatalf("insert channel-create message: %v", err)
		}
		if err := s.q.InsertChannelMessage(ctx, db.InsertChannelMessageParams{
			ChannelID: channelID, LocalID: 2, FromID: author.ID, Message: "top channel post", Entities: "{}",
		}); err != nil {
			t.Fatalf("insert channel post: %v", err)
		}

		channelRows, err := s.q.ChannelDialogsForUser(ctx, db.ChannelDialogsForUserParams{
			UserID: owner.ID, ExcludePinned: false,
		})
		if err != nil {
			t.Fatalf("read channel dialogs: %v", err)
		}
		if len(channelRows) != 1 {
			t.Fatalf("channel dialog rows = %d, want 1", len(channelRows))
		}
		channel := result{
			TopLocalID: channelRows[0].TopLocalID, TopMessage: channelRows[0].TopMessage,
			Unread: int(channelRows[0].UnreadCount), Pts: channelRows[0].Pts, Pinned: channelRows[0].Pinned,
		}
		peerRows, err := s.q.PeerChannelDialogsForOwner(ctx, db.PeerChannelDialogsForOwnerParams{
			ChannelIds: []int64{channelID}, OwnerID: owner.ID,
		})
		if err != nil {
			t.Fatalf("read peer channel dialogs: %v", err)
		}
		if len(peerRows) != 1 {
			t.Fatalf("peer channel dialog rows = %d, want 1", len(peerRows))
		}
		peer := result{
			TopLocalID: peerRows[0].TopLocalID, TopMessage: peerRows[0].TopMessage,
			Unread: int(peerRows[0].UnreadCount), Pts: peerRows[0].ChannelPts,
		}

		readState, err := s.q.ChannelReadStateForViewer(ctx, db.ChannelReadStateForViewerParams{
			ChannelID: channelID, UserID: owner.ID,
		})
		if err != nil {
			t.Fatalf("read channel read state: %v", err)
		}
		unreadSuffix, err := s.q.ChannelPostUnreadSuffixCounts(ctx, db.ChannelPostUnreadSuffixCountsParams{
			ChannelID: channelID, ViewerID: owner.ID, Marker: 0,
		})
		if err != nil {
			t.Fatalf("read channel unread suffix: %v", err)
		}
		ownerUnread, err := s.q.UnreadCountForOwner(ctx, owner.ID)
		if err != nil {
			t.Fatalf("read owner unread count: %v", err)
		}
		historyCount, err := s.q.CountChannelHistory(ctx, db.CountChannelHistoryParams{
			ChannelID: channelID, OwnerID: owner.ID,
		})
		if err != nil {
			t.Fatalf("count channel history: %v", err)
		}
		byDateRows, err := s.q.ChannelHistoryPageByDate(ctx, db.ChannelHistoryPageByDateParams{
			ChannelID: channelID, OwnerID: owner.ID, OffsetDate: time.Now().Add(24 * time.Hour).Unix(), Lim: 10,
		})
		if err != nil {
			t.Fatalf("read channel history by date: %v", err)
		}
		unexpiredRows, err := s.q.ChannelHistoryPageUnexpired(ctx, db.ChannelHistoryPageUnexpiredParams{
			ChannelID: channelID, OwnerID: owner.ID, OffsetID: 3, Lim: 10,
		})
		if err != nil {
			t.Fatalf("read unexpired channel history: %v", err)
		}
		aroundRows, err := s.q.ChannelHistoryPageAroundUnexpired(ctx, db.ChannelHistoryPageAroundUnexpiredParams{
			ChannelID: channelID, OwnerID: owner.ID, OffsetID: 2, AddOffset: -1, Lim: 10,
		})
		if err != nil {
			t.Fatalf("read unexpired channel history around offset: %v", err)
		}
		byDateIDs := make([]int64, len(byDateRows))
		for i, row := range byDateRows {
			byDateIDs[i] = row.LocalID
		}
		unexpiredIDs := make([]int64, len(unexpiredRows))
		for i, row := range unexpiredRows {
			unexpiredIDs[i] = row.LocalID
		}
		aroundIDs := make([]int64, len(aroundRows))
		for i, row := range aroundRows {
			aroundIDs[i] = row.LocalID
		}
		return queryResult{
			ChannelDialog: channel, PeerDialog: peer, ReadState: readState,
			UnreadSuffix: unreadSuffix, OwnerUnread: ownerUnread, HistoryCount: historyCount,
			ByDate: byDateIDs, Unexpired: unexpiredIDs, Around: aroundIDs,
		}
	}

	postgresResult := seed(postgres)
	sqliteResult := seed(sqliteStore)
	want := result{TopLocalID: 2, TopMessage: "top channel post", Unread: 1}
	if postgresResult.ChannelDialog != want || postgresResult.PeerDialog != want {
		t.Fatalf("Postgres channel dialogs = %+v, want %+v", postgresResult, want)
	}
	if !reflect.DeepEqual(sqliteResult, postgresResult) {
		t.Fatalf("SQLite channel queries = %+v, Postgres = %+v", sqliteResult, postgresResult)
	}
}

func TestChatReadReceiptQueriesMatchPostgres(t *testing.T) {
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
	sqliteStore, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "chat-read-receipt-parity.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteStore.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	type result struct {
		Inserted   int64
		Deleted    int64
		Authorized bool
		Eligible   bool
		ReaderIDs  []int64
	}
	seed := func(s *Store) result {
		t.Helper()
		owner, err := s.CreateUser(ctx, "+15559996001")
		if err != nil {
			t.Fatalf("create chat owner: %v", err)
		}
		reader, err := s.CreateUser(ctx, "+15559996002")
		if err != nil {
			t.Fatalf("create chat reader: %v", err)
		}
		secondReader, err := s.CreateUser(ctx, "+15559996003")
		if err != nil {
			t.Fatalf("create second chat reader: %v", err)
		}
		chat, err := s.CreateChat(ctx, owner.ID, "read receipts", []int64{reader.ID, secondReader.ID})
		if err != nil {
			t.Fatalf("create chat: %v", err)
		}
		const fanoutID = int64(91003)
		for _, messageCopy := range []db.InsertMessageParams{
			{OwnerID: owner.ID, LocalID: 1, PeerType: int16(PeerTypeChat), PeerID: chat.ID, FromID: owner.ID, Message: "receipt source", Out: true, PeerLocalID: 1, FanoutID: fanoutID},
			{OwnerID: reader.ID, LocalID: 1, PeerType: int16(PeerTypeChat), PeerID: chat.ID, FromID: owner.ID, Message: "receipt source", PeerLocalID: 1, FanoutID: fanoutID},
			{OwnerID: secondReader.ID, LocalID: 1, PeerType: int16(PeerTypeChat), PeerID: chat.ID, FromID: owner.ID, Message: "receipt source", PeerLocalID: 1, FanoutID: fanoutID},
		} {
			if err := s.q.InsertMessage(ctx, messageCopy); err != nil {
				t.Fatalf("insert chat message copy: %v", err)
			}
		}
		var inserted int64
		for _, readerID := range []int64{secondReader.ID, reader.ID} {
			count, err := s.q.CaptureChatReadReceipts(ctx, db.CaptureChatReadReceiptsParams{
				OwnerID: readerID, PeerType: int16(PeerTypeChat), PeerID: chat.ID,
				AfterID: 0, MaxID: 1, MemberIds: []int64{owner.ID, reader.ID, secondReader.ID},
			})
			if err != nil {
				t.Fatalf("capture chat read receipt for reader %d: %v", readerID, err)
			}
			inserted += count
		}
		readers, err := s.q.ChatReadParticipantsForMessage(ctx, db.ChatReadParticipantsForMessageParams{
			OwnerID: owner.ID, LocalID: 1, PeerType: int16(PeerTypeChat),
			PeerID: chat.ID, ExpirePeriod: ChatReadMarkExpirePeriod, SizeThreshold: 100,
		})
		if err != nil {
			t.Fatalf("read chat receipt participants: %v", err)
		}
		if len(readers) == 0 {
			t.Fatal("chat receipt query returned no authorization row")
		}
		deleted, err := s.q.DeleteExpiredChatReadReceipts(ctx, 100)
		if err != nil {
			t.Fatalf("delete expired chat receipts: %v", err)
		}
		out := result{
			Inserted: inserted, Deleted: deleted,
			Authorized: readers[0].Authorized, Eligible: readers[0].Eligible,
		}
		for _, row := range readers {
			if row.ReaderID != nil {
				out.ReaderIDs = append(out.ReaderIDs, *row.ReaderID)
			}
		}
		return out
	}

	postgresResult := seed(postgres)
	sqliteResult := seed(sqliteStore)
	if postgresResult.Inserted != 2 || postgresResult.Deleted != 0 || !postgresResult.Authorized || !postgresResult.Eligible || len(postgresResult.ReaderIDs) != 2 {
		t.Fatalf("Postgres receipt result = %+v, want two eligible readers", postgresResult)
	}
	if postgresResult.ReaderIDs[0] >= postgresResult.ReaderIDs[1] {
		t.Fatalf("Postgres reader IDs = %v, want readers ordered by reader_id", postgresResult.ReaderIDs)
	}
	if !reflect.DeepEqual(sqliteResult, postgresResult) {
		t.Fatalf("SQLite receipt result = %+v, Postgres = %+v", sqliteResult, postgresResult)
	}
}
