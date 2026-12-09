package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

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
