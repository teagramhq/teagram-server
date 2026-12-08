package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

func setProfilePhotoDeleteOperationCreatedAt(ctx context.Context, s *Store, userID, authKeyID, sessionID, msgID int64, createdAt time.Time) error {
	switch pool := s.pool.(type) {
	case *sqlitePool:
		result, err := pool.db.ExecContext(ctx,
			`UPDATE profile_delete_operation SET created_at = ?1
			  WHERE user_id = ?2 AND auth_key_id = ?3 AND session_id = ?4 AND msg_id = ?5`,
			createdAt.UTC().UnixMicro(), userID, authKeyID, sessionID, msgID)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("set profile deletion operation time: %d rows, want 1", n)
		}
	case postgresPool:
		tag, err := pool.Exec(ctx,
			`UPDATE profile_delete_operation SET created_at = $1
			  WHERE user_id = $2 AND auth_key_id = $3 AND session_id = $4 AND msg_id = $5`,
			createdAt.UTC(), userID, authKeyID, sessionID, msgID)
		if err != nil {
			return err
		}
		if n := tag.RowsAffected(); n != 1 {
			return fmt.Errorf("set profile deletion operation time: %d rows, want 1", n)
		}
	default:
		return fmt.Errorf("unsupported profile deletion operation pool %T", s.pool)
	}
	return nil
}

func setMessageDate(ctx context.Context, s *Store, ownerID, localID int64, date time.Time) error {
	switch pool := s.pool.(type) {
	case *sqlitePool:
		result, err := pool.db.ExecContext(ctx,
			`UPDATE messages SET date = ?1 WHERE owner_id = ?2 AND local_id = ?3`,
			date.UTC().UnixMicro(), ownerID, localID)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("set message date: %d rows, want 1", n)
		}
	case postgresPool:
		tag, err := pool.Exec(ctx,
			`UPDATE messages SET date = $1 WHERE owner_id = $2 AND local_id = $3`,
			date.UTC(), ownerID, localID)
		if err != nil {
			return err
		}
		if n := tag.RowsAffected(); n != 1 {
			return fmt.Errorf("set message date: %d rows, want 1", n)
		}
	default:
		return fmt.Errorf("unsupported message date pool %T", s.pool)
	}
	return nil
}

func setUserStickerSetReportClosedAt(ctx context.Context, s *Store, reporterID, setID, messageID int64, closedAt time.Time) error {
	switch pool := s.pool.(type) {
	case *sqlitePool:
		result, err := pool.db.ExecContext(ctx,
			`UPDATE user_sticker_set_reports SET closed_at = ?1
			  WHERE reporter_id = ?2 AND set_id = ?3 AND message_id = ?4 AND status <> 'open'`,
			closedAt.UTC().UnixMicro(), reporterID, setID, messageID)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("set sticker report close time: %d rows, want 1", n)
		}
	case postgresPool:
		tag, err := pool.Exec(ctx,
			`UPDATE user_sticker_set_reports SET closed_at = $1
			  WHERE reporter_id = $2 AND set_id = $3 AND message_id = $4 AND status <> 'open'`,
			closedAt.UTC(), reporterID, setID, messageID)
		if err != nil {
			return err
		}
		if n := tag.RowsAffected(); n != 1 {
			return fmt.Errorf("set sticker report close time: %d rows, want 1", n)
		}
	default:
		return fmt.Errorf("unsupported sticker report pool %T", s.pool)
	}
	return nil
}

func countUserStickerSetReports(ctx context.Context, s *Store, reporterID, setID, messageID int64) (int64, error) {
	var count int64
	switch pool := s.pool.(type) {
	case *sqlitePool:
		err := pool.db.QueryRowContext(ctx,
			`SELECT count(*) FROM user_sticker_set_reports
			  WHERE reporter_id = ?1 AND set_id = ?2 AND message_id = ?3`,
			reporterID, setID, messageID).Scan(&count)
		return count, err
	case postgresPool:
		err := pool.QueryRow(ctx,
			`SELECT count(*) FROM user_sticker_set_reports
			  WHERE reporter_id = $1 AND set_id = $2 AND message_id = $3`,
			reporterID, setID, messageID).Scan(&count)
		return count, err
	default:
		return 0, fmt.Errorf("unsupported sticker report pool %T", s.pool)
	}
}

func TestDateFunctionQueriesMatchPostgres(t *testing.T) {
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
		RecentReports                 int64
		ExpiredPhotoRows              int64
		PhotoOperation                int64
		ExpiredStickerReports         int64
		OldestStickerReportRemaining  int64
		OldStickerReportsRemaining    int64
		FreshStickerReportsRemaining  int64
		HistoryByDateAround           []int64
		HeldHandle                    string
		ReceiptEligible               bool
		RemovedReceipts               int64
		TerminalEligibleAtDeadline    bool
		TerminalRemovedAtDeadline     int64
		TerminalEligibleAfterDeadline bool
		TerminalRemovedAfterDeadline  int64
		SRPUserID                     int64
		SRPSecret                     string
	}
	seedAndRead := func(s *Store, phone string) result {
		t.Helper()
		owner, err := s.CreateUser(ctx, phone)
		if err != nil {
			t.Fatalf("create owner: %v", err)
		}
		peer, err := s.CreateUser(ctx, phone+"1")
		if err != nil {
			t.Fatalf("create message peer: %v", err)
		}
		for i := int64(1); i <= 5; i++ {
			if err := s.q.InsertMessage(ctx, db.InsertMessageParams{
				OwnerID: owner.ID, LocalID: i, PeerType: int16(PeerTypeUser), PeerID: peer.ID,
				FromID: owner.ID, Message: fmt.Sprintf("date parity message %d", i), Out: true, RandomID: i + 100,
			}); err != nil {
				t.Fatalf("insert date parity message %d: %v", i, err)
			}
			if err := setMessageDate(ctx, s, owner.ID, i, time.Unix(i*100, 0)); err != nil {
				t.Fatalf("set date parity message %d time: %v", i, err)
			}
		}
		dateAround, err := s.q.HistoryPageByDateAround(ctx, db.HistoryPageByDateAroundParams{
			OwnerID: owner.ID, PeerType: int16(PeerTypeUser), PeerID: peer.ID,
			OffsetDate: 300, AddOffset: -2, Lim: 3,
		})
		if err != nil {
			t.Fatalf("read message history around date: %v", err)
		}
		dateAroundIDs := make([]int64, 0, len(dateAround))
		for _, row := range dateAround {
			dateAroundIDs = append(dateAroundIDs, row.LocalID)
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
		for _, report := range []struct {
			messageID int64
			comment   string
		}{{2, "oldest"}, {3, "old"}, {4, "fresh"}} {
			if err := s.q.InsertUserStickerSetReport(ctx, db.InsertUserStickerSetReportParams{
				ReporterID: owner.ID, SetID: set.ID, MessagePeerType: 1, MessagePeerID: owner.ID,
				MessageID: report.messageID, Reason: "other", Comment: report.comment,
			}); err != nil {
				t.Fatalf("insert %s sticker report: %v", report.comment, err)
			}
		}
		if closed, err := s.q.ActionOpenUserStickerSetReports(ctx, set.ID); err != nil || closed != 4 {
			t.Fatalf("close sticker reports: rows=%d err=%v, want 4 rows", closed, err)
		}
		if err := setUserStickerSetReportClosedAt(ctx, s, owner.ID, set.ID, 2, time.Now().Add(-182*24*time.Hour)); err != nil {
			t.Fatalf("expire oldest sticker report: %v", err)
		}
		if err := setUserStickerSetReportClosedAt(ctx, s, owner.ID, set.ID, 3, time.Now().Add(-181*24*time.Hour)); err != nil {
			t.Fatalf("expire sticker report: %v", err)
		}
		expiredStickerReports, err := s.q.DeleteExpiredUserStickerSetReports(ctx, 1)
		if err != nil {
			t.Fatalf("delete expired sticker reports: %v", err)
		}
		oldestStickerReportRemaining, err := countUserStickerSetReports(ctx, s, owner.ID, set.ID, 2)
		if err != nil {
			t.Fatalf("count oldest sticker report remaining: %v", err)
		}
		oldStickerReportsRemaining, err := countUserStickerSetReports(ctx, s, owner.ID, set.ID, 3)
		if err != nil {
			t.Fatalf("count older sticker reports remaining: %v", err)
		}
		freshStickerReportsRemaining, err := countUserStickerSetReports(ctx, s, owner.ID, set.ID, 4)
		if err != nil {
			t.Fatalf("count fresh sticker reports remaining: %v", err)
		}

		if _, err := s.q.InsertProfilePhotoDeleteOperation(ctx, db.InsertProfilePhotoDeleteOperationParams{
			UserID: owner.ID, AuthKeyID: 81, SessionID: 82, MsgID: 83,
			OperationKey: []byte("0123456789abcdef"),
		}); err != nil {
			t.Fatalf("insert profile deletion operation: %v", err)
		}
		if _, err := s.q.InsertProfilePhotoDeleteOperation(ctx, db.InsertProfilePhotoDeleteOperationParams{
			UserID: owner.ID, AuthKeyID: 84, SessionID: 85, MsgID: 86,
			OperationKey: []byte("fedcba9876543210"),
		}); err != nil {
			t.Fatalf("insert expired profile deletion operation: %v", err)
		}
		if err := setProfilePhotoDeleteOperationCreatedAt(ctx, s, owner.ID, 84, 85, 86, time.Now().Add(-91*24*time.Hour)); err != nil {
			t.Fatalf("expire profile deletion operation: %v", err)
		}
		expiredPhotos, err := s.q.DeleteExpiredProfilePhotoDeleteOperations(ctx, owner.ID)
		if err != nil {
			t.Fatalf("delete expired profile operations: %v", err)
		}
		photoOperation, err := s.q.ProfilePhotoDeleteOperation(ctx, db.ProfilePhotoDeleteOperationParams{
			UserID: owner.ID, AuthKeyID: 81, SessionID: 82, MsgID: 83,
		})
		if err != nil {
			t.Fatalf("read fresh profile deletion operation after cleanup: %v", err)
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

		terminalIdentity := db.MessageDeleteReceiptRetentionEligibleParams{
			OwnerID: owner.ID, AuthKeyID: []byte{1, 2, 3, 4, 5, 6, 7, 8}, SessionID: 95, MsgID: 96,
			InventoryOutcome: "known", InventoryDays: 97,
		}
		if _, err := s.q.InsertMessageDeletePendingReceipt(ctx, db.InsertMessageDeletePendingReceiptParams{
			OwnerID: owner.ID, AuthKeyID: terminalIdentity.AuthKeyID, SessionID: terminalIdentity.SessionID, MsgID: terminalIdentity.MsgID,
			Method: "messages.deleteMessages", IDSpace: "owner_message", Revoke: true,
			TargetIds: []int32{2}, Pts: 2, PtsCount: 1, ReceiptKey: []byte("fedcba0987654321"),
			OperationKey: []byte("0011223344556677"), Epoch: &epoch, StreamID: []byte("8899aabbccddeeff"), Position: &position,
		}); err != nil {
			t.Fatalf("insert terminal-candidate receipt: %v", err)
		}
		deadline := time.Now().Add(time.Hour).Truncate(time.Microsecond)
		if err := setMessageDeleteReceiptTerminal(ctx, s, terminalIdentity, time.Now().Add(-200*24*time.Hour), deadline); err != nil {
			t.Fatalf("mark receipt terminal: %v", err)
		}
		atDeadline := deadline.UnixNano()
		afterDeadline := atDeadline + 1
		terminalAt := terminalIdentity
		eligibleAtDeadline, err := s.q.MessageDeleteReceiptRetentionEligible(ctx, withClock(terminalAt, &atDeadline))
		if err != nil {
			t.Fatalf("check terminal receipt at deadline: %v", err)
		}
		removedAtDeadline, err := s.q.RemoveEligibleMessageDeleteReceipt(ctx, removalFor(terminalAt, &atDeadline))
		if err != nil {
			t.Fatalf("remove terminal receipt at deadline: %v", err)
		}
		_, lookupErr := s.q.MessageDeleteReceiptByOwnerIdentity(ctx, db.MessageDeleteReceiptByOwnerIdentityParams{
			OwnerID: terminalAt.OwnerID, AuthKeyID: terminalAt.AuthKeyID, SessionID: terminalAt.SessionID, MsgID: terminalAt.MsgID,
		})
		if lookupErr != nil {
			t.Fatalf("read terminal receipt at deadline: %v", lookupErr)
		}
		eligibleAfterDeadline, err := s.q.MessageDeleteReceiptRetentionEligible(ctx, withClock(terminalAt, &afterDeadline))
		if err != nil {
			t.Fatalf("check terminal receipt after deadline: %v", err)
		}
		removedAfterDeadline, err := s.q.RemoveEligibleMessageDeleteReceipt(ctx, removalFor(terminalAt, &afterDeadline))
		if err != nil {
			t.Fatalf("remove terminal receipt after deadline: %v", err)
		}
		_, goneErr := s.q.MessageDeleteReceiptByOwnerIdentity(ctx, db.MessageDeleteReceiptByOwnerIdentityParams{
			OwnerID: terminalAt.OwnerID, AuthKeyID: terminalAt.AuthKeyID, SessionID: terminalAt.SessionID, MsgID: terminalAt.MsgID,
		})
		if !errors.Is(goneErr, pgx.ErrNoRows) {
			t.Fatalf("terminal receipt after deadline lookup error = %v, want no rows", goneErr)
		}

		return result{
			RecentReports: recentReports, ExpiredPhotoRows: expiredPhotos, PhotoOperation: photoOperation,
			ExpiredStickerReports: expiredStickerReports, OldestStickerReportRemaining: oldestStickerReportRemaining,
			OldStickerReportsRemaining:   oldStickerReportsRemaining,
			FreshStickerReportsRemaining: freshStickerReportsRemaining,
			HistoryByDateAround:          dateAroundIDs,
			HeldHandle:                   heldHandle, ReceiptEligible: eligible, RemovedReceipts: removed,
			TerminalEligibleAtDeadline: eligibleAtDeadline, TerminalRemovedAtDeadline: removedAtDeadline,
			TerminalEligibleAfterDeadline: eligibleAfterDeadline, TerminalRemovedAfterDeadline: removedAfterDeadline,
			SRPUserID: challenge.UserID, SRPSecret: string(challenge.BSecret),
		}
	}

	postgresResult := seedAndRead(postgres, "+15559994001")
	sqliteResult := seedAndRead(sqliteStore, "+15559994002")
	if !reflect.DeepEqual(sqliteResult, postgresResult) {
		t.Fatalf("SQLite date-query results = %+v, Postgres = %+v", sqliteResult, postgresResult)
	}
	want := result{
		RecentReports: 1, ExpiredPhotoRows: 1, PhotoOperation: 1,
		ExpiredStickerReports: 1, OldestStickerReportRemaining: 0,
		OldStickerReportsRemaining: 1, FreshStickerReportsRemaining: 1,
		HistoryByDateAround: []int64{4, 3, 2}, HeldHandle: "parity_channel",
		SRPUserID: 1, SRPSecret: "secret",
		TerminalEligibleAtDeadline: false, TerminalRemovedAtDeadline: 0,
		TerminalEligibleAfterDeadline: true, TerminalRemovedAfterDeadline: 1,
	}
	if !reflect.DeepEqual(postgresResult, want) {
		t.Fatalf("Postgres date-query results = %+v, want %+v", postgresResult, want)
	}
}

func withClock(id db.MessageDeleteReceiptRetentionEligibleParams, clock *int64) db.MessageDeleteReceiptRetentionEligibleParams {
	id.TestClockUnixNano = clock
	return id
}

func removalFor(id db.MessageDeleteReceiptRetentionEligibleParams, clock *int64) db.RemoveEligibleMessageDeleteReceiptParams {
	return db.RemoveEligibleMessageDeleteReceiptParams{
		OwnerID: id.OwnerID, AuthKeyID: id.AuthKeyID, SessionID: id.SessionID, MsgID: id.MsgID,
		InventoryOutcome: id.InventoryOutcome, InventoryDays: id.InventoryDays, TestClockUnixNano: clock,
	}
}

func setMessageDeleteReceiptTerminal(ctx context.Context, s *Store, id db.MessageDeleteReceiptRetentionEligibleParams, confirmedAt, retainUntil time.Time) error {
	switch pool := s.pool.(type) {
	case *sqlitePool:
		result, err := pool.db.ExecContext(ctx,
			`UPDATE message_delete_receipts
			    SET state = 'confirmed', confirmed_at = ?1, retain_until = ?2
			  WHERE owner_id = ?3 AND auth_key_id = ?4 AND session_id = ?5 AND msg_id = ?6`,
			confirmedAt.UTC().UnixMicro(), retainUntil.UTC().UnixMicro(), id.OwnerID, id.AuthKeyID, id.SessionID, id.MsgID)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("mark message delete receipt terminal: %d rows, want 1", n)
		}
	case postgresPool:
		tag, err := pool.Exec(ctx,
			`UPDATE message_delete_receipts
			    SET state = 'confirmed', confirmed_at = $1, retain_until = $2
			  WHERE owner_id = $3 AND auth_key_id = $4 AND session_id = $5 AND msg_id = $6`,
			confirmedAt.UTC(), retainUntil.UTC(), id.OwnerID, id.AuthKeyID, id.SessionID, id.MsgID)
		if err != nil {
			return err
		}
		if n := tag.RowsAffected(); n != 1 {
			return fmt.Errorf("mark message delete receipt terminal: %d rows, want 1", n)
		}
	default:
		return fmt.Errorf("unsupported message delete receipt pool %T", s.pool)
	}
	return nil
}
