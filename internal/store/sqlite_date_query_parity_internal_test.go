package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

func TestDateFunctionQueriesMatchPostgres(t *testing.T) {
	pgtest.SkipSQLite(t, "compares SQLite date queries against Postgres")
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
	sqliteStore, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "date-query-parity.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteStore.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	type result struct {
		RecentReports    int64
		ExpiredPhotoRows int64
		PhotoOperation   int64
		HeldHandle       string
		ReceiptEligible  bool
		RemovedReceipts  int64
		SRPUserID        int64
		SRPSecret        string
	}
	seedAndRead := func(s *Store, phone string) result {
		t.Helper()
		owner, err := s.CreateUser(ctx, phone)
		if err != nil {
			t.Fatalf("create owner: %v", err)
		}
		set, err := s.q.CreateUserCreatedStickerSet(ctx, db.CreateUserCreatedStickerSetParams{
			AccessHash: 901, CreatorID: owner.ID, Title: "report parity", ShortName: "report_parity",
			Kind: "regular", ItemCount: 1,
		})
		if err != nil {
			t.Fatalf("create sticker set: %v", err)
		}
		if err := s.q.InsertUserStickerSetReport(ctx, db.InsertUserStickerSetReportParams{
			ReporterID: owner.ID, SetID: set.ID, MessagePeerType: 1, MessagePeerID: owner.ID,
			MessageID: 1, Reason: "other", Comment: "parity",
		}); err != nil {
			t.Fatalf("insert report: %v", err)
		}
		recentReports, err := s.q.CountRecentUserStickerSetReports(ctx, owner.ID)
		if err != nil {
			t.Fatalf("count recent reports: %v", err)
		}

		if _, err := s.q.InsertProfilePhotoDeleteOperation(ctx, db.InsertProfilePhotoDeleteOperationParams{
			UserID: owner.ID, AuthKeyID: 81, SessionID: 82, MsgID: 83,
			OperationKey: []byte("0123456789abcdef"),
		}); err != nil {
			t.Fatalf("insert profile deletion operation: %v", err)
		}
		photoOperation, err := s.q.ProfilePhotoDeleteOperation(ctx, db.ProfilePhotoDeleteOperationParams{
			UserID: owner.ID, AuthKeyID: 81, SessionID: 82, MsgID: 83,
		})
		if err != nil {
			t.Fatalf("read profile deletion operation: %v", err)
		}
		expiredPhotos, err := s.q.DeleteExpiredProfilePhotoDeleteOperations(ctx, owner.ID)
		if err != nil {
			t.Fatalf("delete expired profile operations: %v", err)
		}

		if _, err := s.q.ClaimUsername(ctx, db.ClaimUsernameParams{
			Handle: "parity_channel", OwnerType: "channel", OwnerID: 1,
		}); err != nil {
			t.Fatalf("claim channel username: %v", err)
		}
		heldHandle, err := s.q.HoldChannelUsername(ctx, db.HoldChannelUsernameParams{
			CreatorID: owner.ID, ChannelID: 1,
		})
		if err != nil {
			t.Fatalf("hold channel username: %v", err)
		}

		if err := s.SaveAuthKey(ctx, 91, make([]byte, 256)); err != nil {
			t.Fatalf("save auth key: %v", err)
		}
		if err := s.q.UpsertSRPChallenge(ctx, db.UpsertSRPChallengeParams{
			SrpID: 92, AuthKeyID: 91, UserID: owner.ID, BSecret: []byte("secret"),
			BPublic: []byte("public"), TtlUs: 60_000_000,
		}); err != nil {
			t.Fatalf("upsert SRP challenge: %v", err)
		}
		challenge, err := s.q.ConsumeSRPChallenge(ctx, db.ConsumeSRPChallengeParams{SrpID: 92, AuthKeyID: 91})
		if err != nil {
			t.Fatalf("consume SRP challenge: %v", err)
		}

		operation := []byte("0123456789abcdef")
		stream := []byte("fedcba9876543210")
		epoch, position := int64(1), int64(1)
		if _, err := s.q.InsertMessageDeletePendingReceipt(ctx, db.InsertMessageDeletePendingReceiptParams{
			OwnerID: owner.ID, AuthKeyID: []byte{1, 2, 3, 4, 5, 6, 7, 8}, SessionID: 93, MsgID: 94,
			Method: "messages.deleteMessages", IDSpace: "owner_message", Revoke: true,
			TargetIds: []int32{1}, Pts: 1, PtsCount: 1, ReceiptKey: []byte("1234567890abcdef"),
			OperationKey: operation, Epoch: &epoch, StreamID: stream, Position: &position,
		}); err != nil {
			t.Fatalf("insert pending delete receipt: %v", err)
		}
		identity := db.MessageDeleteReceiptRetentionEligibleParams{
			OwnerID: owner.ID, AuthKeyID: []byte{1, 2, 3, 4, 5, 6, 7, 8}, SessionID: 93, MsgID: 94,
			InventoryOutcome: "known", InventoryDays: 97,
		}
		eligible, err := s.q.MessageDeleteReceiptRetentionEligible(ctx, identity)
		if err != nil {
			t.Fatalf("check receipt retention: %v", err)
		}
		removed, err := s.q.RemoveEligibleMessageDeleteReceipt(ctx, db.RemoveEligibleMessageDeleteReceiptParams{
			OwnerID: identity.OwnerID, AuthKeyID: identity.AuthKeyID, SessionID: identity.SessionID,
			MsgID: identity.MsgID, InventoryOutcome: identity.InventoryOutcome, InventoryDays: identity.InventoryDays,
		})
		if err != nil {
			t.Fatalf("remove eligible receipt: %v", err)
		}

		return result{
			RecentReports: recentReports, ExpiredPhotoRows: expiredPhotos, PhotoOperation: photoOperation,
			HeldHandle: heldHandle, ReceiptEligible: eligible, RemovedReceipts: removed,
			SRPUserID: challenge.UserID, SRPSecret: string(challenge.BSecret),
		}
	}

	postgresResult := seedAndRead(postgres, "+15559994001")
	sqliteResult := seedAndRead(sqliteStore, "+15559994002")
	if !reflect.DeepEqual(sqliteResult, postgresResult) {
		t.Fatalf("SQLite date-query results = %+v, Postgres = %+v", sqliteResult, postgresResult)
	}
	want := result{
		RecentReports: 1, PhotoOperation: 1, HeldHandle: "parity_channel",
		SRPUserID: 1, SRPSecret: "secret",
	}
	if !reflect.DeepEqual(postgresResult, want) {
		t.Fatalf("Postgres date-query results = %+v, want %+v", postgresResult, want)
	}
}
