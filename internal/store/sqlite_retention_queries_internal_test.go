package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

func TestSQLiteRetentionQueriesArePorted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "retention-queries.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	uploader, err := s.CreateUser(ctx, "+15550001101")
	if err != nil {
		t.Fatalf("create uploader: %v", err)
	}
	viewer, err := s.CreateUser(ctx, "+15550001102")
	if err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	file, err := s.AllocateFile(ctx, uploader.ID, 17, "video/mp4", "ported.mp4", 1<<30)
	if err != nil {
		t.Fatalf("allocate file: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE files SET subtype_rights = ?1 WHERE id = ?2`, `["send_gifs"]`, file.ID); err != nil {
		t.Fatalf("set GIF rights: %v", err)
	}
	if err := s.MarkFileStored(ctx, file.ID); err != nil {
		t.Fatalf("mark file stored: %v", err)
	}
	message, _, _, duplicate, err := s.SendMessage(ctx, uploader.ID, viewer.ID, "gif", 1101, file.ID, 0)
	if err != nil {
		t.Fatalf("send GIF source message: %v", err)
	}
	if duplicate || message.PeerLocalID == 0 {
		t.Fatalf("source message fixture = %+v, duplicate %t", message, duplicate)
	}
	gifChannelFile, err := s.AllocateFile(ctx, uploader.ID, 18, "video/mp4", "transaction-clock.mp4", 1<<30)
	if err != nil {
		t.Fatalf("allocate channel-only GIF file: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE files SET subtype_rights = ?1 WHERE id = ?2`, `["send_gifs"]`, gifChannelFile.ID); err != nil {
		t.Fatalf("set channel GIF rights: %v", err)
	}
	if err := s.MarkFileStored(ctx, gifChannelFile.ID); err != nil {
		t.Fatalf("mark channel GIF file stored: %v", err)
	}
	channelID, err := randomChannelID()
	if err != nil {
		t.Fatalf("allocate GIF channel ID: %v", err)
	}
	for _, query := range []struct {
		name string
		sql  string
		args []any
	}{
		{name: "GIF channel", sql: `INSERT INTO channels (id, title, creator_id) VALUES (?1, 'direct generated GIF clock', ?2)`, args: []any{channelID, uploader.ID}},
		{name: "GIF channel state", sql: `INSERT INTO channel_state (channel_id) VALUES (?1)`, args: []any{channelID}},
		{name: "GIF viewer participant", sql: `INSERT INTO channel_participants (channel_id, user_id, role, join_pts, available_min_id) VALUES (?1, ?2, 0, 0, 0)`, args: []any{channelID, viewer.ID}},
		{name: "GIF channel message", sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id) VALUES (?1, 1, ?2, 'direct generated GIF source', ?3)`, args: []any{channelID, uploader.ID, gifChannelFile.ID}},
	} {
		if _, err := s.pool.Exec(ctx, query.sql, query.args...); err != nil {
			t.Fatalf("seed %s: %v", query.name, err)
		}
	}
	const cutoffAuthKeyID = int64(0x7811)
	if err := s.SaveAuthKey(ctx, cutoffAuthKeyID, []byte("generated transaction cutoff key")); err != nil {
		t.Fatalf("save generated transaction cutoff key: %v", err)
	}
	if err := s.BindAuthKeyUser(ctx, cutoffAuthKeyID, viewer.ID); err != nil {
		t.Fatalf("bind generated transaction cutoff key: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE users SET authorization_ttl_days = 7 WHERE id = ?1`, viewer.ID); err != nil {
		t.Fatalf("set generated transaction cutoff TTL: %v", err)
	}

	checks := []struct {
		name string
		run  func(*testing.T)
	}{
		{
			name: "DirectGeneratedWriterBindingsAndCompleteWrites",
			run: func(t *testing.T) {
				t.Helper()
				tx, err := s.pool.Begin(ctx)
				if err != nil {
					t.Fatalf("begin direct generated writer transaction: %v", err)
				}
				t.Cleanup(func() {
					if err := tx.Rollback(ctx); err != nil {
						t.Errorf("rollback direct generated writer transaction: %v", err)
					}
				})
				poolTx, ok := tx.(*sqlitePoolTx)
				if !ok {
					t.Fatalf("SQLite writer transaction has type %T", tx)
				}
				clockMicros, hasClock := poolTx.TransactionStartedAtUnixMicros()
				if !hasClock {
					t.Fatal("SQLite writer transaction has no start clock")
				}
				q := dbsqlite.New(poolTx.tx)
				if _, err := tx.Exec(ctx, `UPDATE auth_keys SET last_seen_at = ?1 WHERE id = ?2`,
					clockMicros-int64(7*24*time.Hour/time.Microsecond), cutoffAuthKeyID); err != nil {
					t.Fatalf("set generated authorization transaction boundary: %v", err)
				}
				if _, err := tx.Exec(ctx, `UPDATE channel_participants SET banned_until = ?1 WHERE channel_id = ?2 AND user_id = ?3`,
					clockMicros+50_000, channelID, viewer.ID); err != nil {
					t.Fatalf("set generated GIF transaction boundary: %v", err)
				}

				rows, err := q.InsertSavedGIF(ctx, dbsqlite.InsertSavedGIFParams{
					OwnerID: viewer.ID, ID: file.ID, AccessHash: file.AccessHash,
					TestStatementAtUnixMicros: &clockMicros, TestTransactionAtUnixMicros: &clockMicros,
				})
				if err != nil || rows != 1 {
					t.Fatalf("direct generated saved GIF insert = %d rows, err %v", rows, err)
				}

				const directAuthKeyID = "nochnge1"
				const directReceiptKey = "nochngdr00000001"
				noChange, err := q.InsertMessageDeleteNoChangeReceipt(ctx, dbsqlite.InsertMessageDeleteNoChangeReceiptParams{
					OwnerID: viewer.ID, AuthKeyID: []byte(directAuthKeyID), SessionID: 31, MsgID: 1731,
					Method: "messages.deleteMessages", IDSpace: "owner_message", TargetIds: []int32{},
					ReceiptKey: []byte(directReceiptKey), TestStatementAtUnixMicros: &clockMicros,
				})
				if err != nil {
					t.Fatalf("direct generated no-change receipt insert: %v", err)
				}
				if !noChange.LocalCompletedAt.Valid || noChange.LocalCompletedAt.Time.UnixMicro() != clockMicros ||
					!noChange.RetainUntil.Valid || noChange.RetainUntil.Time.UnixMicro() != clockMicros+int64(97*24*time.Hour/time.Microsecond) {
					t.Fatalf("direct no-change receipt timestamps = completed %v, retain %v; want clock %d and its 97-day deadline",
						noChange.LocalCompletedAt, noChange.RetainUntil, clockMicros)
				}
				if _, err := q.InsertMessageDeleteNoChangeReceipt(ctx, dbsqlite.InsertMessageDeleteNoChangeReceiptParams{
					OwnerID: viewer.ID, AuthKeyID: []byte("infinity"), SessionID: 31, MsgID: 1732,
					Method: "messages.deleteMessages", IDSpace: "owner_message", TargetIds: []int32{},
					ReceiptKey:  []byte("infinite-retain1"),
					RetainUntil: pgtype.Timestamptz{InfinityModifier: pgtype.Infinity, Valid: true},
				}); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("direct generated no-change receipt with positive infinity = %v, want no-row rejection", err)
				}
				var infiniteRows int64
				if err := tx.QueryRow(ctx, `SELECT count(*) FROM message_delete_receipts WHERE owner_id = ?1 AND auth_key_id = ?2 AND session_id = ?3 AND msg_id = ?4`,
					viewer.ID, []byte("infinity"), int64(31), int64(1732)).Scan(&infiniteRows); err != nil {
					t.Fatalf("count direct infinite receipts: %v", err)
				}
				if infiniteRows != 0 {
					t.Fatalf("direct generated positive-infinite insert left %d receipt rows, want 0", infiniteRows)
				}

				time.Sleep(100 * time.Millisecond)
				channelRows, err := q.InsertSavedGIF(ctx, dbsqlite.InsertSavedGIFParams{
					OwnerID: viewer.ID, ID: gifChannelFile.ID, AccessHash: gifChannelFile.AccessHash,
				})
				if err != nil || channelRows != 0 {
					t.Fatalf("delayed direct generated GIF insert = %d rows, err %v; want transaction-start ban to refuse it", channelRows, err)
				}
				expired, err := q.SweepExpiredAuthorizationBatch(ctx, 1, nil)
				if err != nil || len(expired) != 0 {
					t.Fatalf("direct generated expired authorization sweep = %d rows, err %v", len(expired), err)
				}
				neverBound, err := q.SweepNeverBoundAuthKeyBatch(ctx, dbsqlite.SweepNeverBoundAuthKeyBatchParams{
					IdleWindowMicros:      int64(time.Hour / time.Microsecond),
					MaxAgeMicros:          int64(24 * time.Hour / time.Microsecond),
					PendingLifetimeMicros: int64(time.Hour / time.Microsecond),
					TestClockUnixMicros:   &clockMicros, Batch: 1,
				})
				if err != nil || neverBound != 0 {
					t.Fatalf("direct generated never-bound sweep = %d rows, err %v", neverBound, err)
				}

				extended, err := q.ExtendMessageDeleteReceiptRetention(ctx, dbsqlite.ExtendMessageDeleteReceiptRetentionParams{
					InventoryOutcome: "known", InventoryDays: 122, OwnerID: viewer.ID,
					AuthKeyID: []byte(directAuthKeyID), SessionID: 31, MsgID: 1731,
				})
				if err != nil || extended.Outcome != "extended" {
					t.Fatalf("direct generated receipt extension = %+v, err %v", extended, err)
				}
				if !extended.RetainUntil.Valid || extended.RetainUntil.Time.UnixMicro() != clockMicros+int64(122*24*time.Hour/time.Microsecond) {
					t.Fatalf("direct extension result deadline = %v; want transaction clock plus 122 days", extended.RetainUntil)
				}
				storedNoChange, err := q.MessageDeleteReceiptByOwnerIdentity(ctx, dbsqlite.MessageDeleteReceiptByOwnerIdentityParams{
					OwnerID: viewer.ID, AuthKeyID: []byte(directAuthKeyID), SessionID: 31, MsgID: 1731,
				})
				if err != nil || !storedNoChange.RetainUntil.Valid ||
					storedNoChange.RetainUntil.Time.UnixMicro() != clockMicros+int64(122*24*time.Hour/time.Microsecond) {
					t.Fatalf("direct extension persisted deadline = %v, err %v", storedNoChange.RetainUntil, err)
				}

				epoch := int64(91)
				position := int64(1)
				streamID := []byte("0123456789abcdef")
				operationKey := []byte("fedcba9876543210")
				record := []byte("direct generated confirmation record")
				checksum := sha256.Sum256(record)
				if err := q.InsertErasureOutboxRecord(ctx, dbsqlite.InsertErasureOutboxRecordParams{
					OperationKey: operationKey, Epoch: epoch, StreamID: streamID, Seq: position, Kind: 1, Record: record,
				}); err != nil {
					t.Fatalf("insert direct confirmation outbox row: %v", err)
				}
				holder := []byte("0123456789abcdef")
				if _, err := q.GrantErasureFlushClaim(ctx, dbsqlite.GrantErasureFlushClaimParams{
					Holder: holder, Epoch: epoch, StreamID: streamID, Position: position,
				}); err != nil {
					t.Fatalf("grant direct confirmation claim: %v", err)
				}
				if _, err := q.InsertMessageDeletePendingReceipt(ctx, dbsqlite.InsertMessageDeletePendingReceiptParams{
					OwnerID: viewer.ID, AuthKeyID: []byte("confirm1"), SessionID: 32, MsgID: 1732,
					Method: "messages.deleteMessages", IDSpace: "owner_message", TargetIds: []int32{1},
					ReceiptKey: []byte("cnfrm-dir0000001"), OperationKey: operationKey,
					Epoch: &epoch, StreamID: streamID, Position: &position,
				}); err != nil {
					t.Fatalf("insert pending direct confirmation receipt: %v", err)
				}
				confirmed, err := q.ConfirmErasureFlushPosition(ctx, dbsqlite.ConfirmErasureFlushPositionParams{
					Epoch: epoch, StreamID: streamID, Seq: position, Generation: 1,
					Checksum: checksum[:], ArrivalSeq: 1, ProofKind: "synthetic", OperationKey: operationKey,
				})
				if err != nil || confirmed != 1 {
					t.Fatalf("direct generated erasure confirmation = %d rows, err %v", confirmed, err)
				}
				storedConfirmed, err := q.MessageDeleteReceiptByOwnerIdentity(ctx, dbsqlite.MessageDeleteReceiptByOwnerIdentityParams{
					OwnerID: viewer.ID, AuthKeyID: []byte("confirm1"), SessionID: 32, MsgID: 1732,
				})
				if err != nil || storedConfirmed.State != "confirmed" ||
					!storedConfirmed.ConfirmedAt.Valid || storedConfirmed.ConfirmedAt.Time.UnixMicro() != clockMicros ||
					!storedConfirmed.RetainUntil.Valid || storedConfirmed.RetainUntil.Time.UnixMicro() != clockMicros+int64(97*24*time.Hour/time.Microsecond) {
					t.Fatalf("direct confirmation persisted receipt = %+v, err %v", storedConfirmed, err)
				}
			},
		},
		{
			name: "InsertSavedGIF",
			run: func(t *testing.T) {
				t.Helper()
				rows, err := s.q.InsertSavedGIF(ctx, db.InsertSavedGIFParams{
					OwnerID: viewer.ID, ID: file.ID, AccessHash: file.AccessHash,
				})
				if err != nil || rows != 1 {
					t.Fatalf("insert saved GIF = %d rows, err %v; want 1", rows, err)
				}
			},
		},
		{
			name: "ConfirmErasureFlushPosition",
			run: func(t *testing.T) {
				t.Helper()
				rows, err := s.q.ConfirmErasureFlushPosition(ctx, db.ConfirmErasureFlushPositionParams{
					Epoch: 1, StreamID: []byte("0123456789abcdef"), Seq: 1, Generation: 1,
					Checksum: []byte("0123456789abcdef0123456789abcdef"), ArrivalSeq: 1,
					ProofKind: "synthetic", OperationKey: []byte("fedcba9876543210"),
				})
				if err != nil || rows != 0 {
					t.Fatalf("confirm absent erasure claim = %d rows, err %v; want 0", rows, err)
				}
			},
		},
		{
			name: "InsertMessageDeleteNoChangeReceipt",
			run: func(t *testing.T) {
				t.Helper()
				receipt, err := s.q.InsertMessageDeleteNoChangeReceipt(ctx, db.InsertMessageDeleteNoChangeReceiptParams{
					OwnerID: viewer.ID, AuthKeyID: []byte("authkey1"), SessionID: 1, MsgID: 1701,
					Method: "messages.deleteMessages", IDSpace: "owner_message", TargetIds: []int32{},
					ReceiptKey: []byte("ported-receipt-1"),
				})
				if err != nil || receipt.OwnerID != viewer.ID || receipt.State != "local_no_change" ||
					!receipt.LocalCompletedAt.Valid || !receipt.RetainUntil.Valid {
					t.Fatalf("insert no-change receipt = %+v, err %v", receipt, err)
				}
			},
		},
		{
			name: "ExtendMessageDeleteReceiptRetention",
			run: func(t *testing.T) {
				t.Helper()
				if _, err := s.q.InsertMessageDeleteNoChangeReceipt(ctx, db.InsertMessageDeleteNoChangeReceiptParams{
					OwnerID: viewer.ID, AuthKeyID: []byte("authkey2"), SessionID: 2, MsgID: 1702,
					Method: "messages.deleteMessages", IDSpace: "owner_message", TargetIds: []int32{},
					ReceiptKey: []byte("ported-receipt-2"),
				}); err != nil {
					t.Fatalf("seed extension receipt: %v", err)
				}
				result, err := s.q.ExtendMessageDeleteReceiptRetention(ctx, db.ExtendMessageDeleteReceiptRetentionParams{
					InventoryOutcome: "known", InventoryDays: 122, OwnerID: viewer.ID,
					AuthKeyID: []byte("authkey2"), SessionID: 2, MsgID: 1702,
				})
				if err != nil || result.Outcome != "extended" || result.State != "local_no_change" || !result.RetainUntil.Valid {
					t.Fatalf("extend no-change receipt = %+v, err %v; want an extended receipt", result, err)
				}
				identity := db.MessageDeleteReceiptByOwnerIdentityParams{
					OwnerID: viewer.ID, AuthKeyID: []byte("authkey2"), SessionID: 2, MsgID: 1702,
				}
				beforeOverflow, err := s.q.MessageDeleteReceiptByOwnerIdentity(ctx, identity)
				if err != nil || !beforeOverflow.RetainUntil.Valid {
					t.Fatalf("read no-change receipt before overflow extension: %+v, err %v", beforeOverflow, err)
				}
				if _, err := s.q.ExtendMessageDeleteReceiptRetention(ctx, db.ExtendMessageDeleteReceiptRetentionParams{
					InventoryOutcome: "known", InventoryDays: int32(2_147_483_647), OwnerID: viewer.ID,
					AuthKeyID: []byte("authkey2"), SessionID: 2, MsgID: 1702,
				}); err == nil {
					t.Fatal("overflowing known inventory retention extension succeeded")
				}
				afterOverflow, err := s.q.MessageDeleteReceiptByOwnerIdentity(ctx, identity)
				if err != nil || !afterOverflow.RetainUntil.Valid ||
					!afterOverflow.RetainUntil.Time.Equal(beforeOverflow.RetainUntil.Time) {
					t.Fatalf("overflowing extension changed no-change receipt retain_until: before %+v, after %+v, err %v",
						beforeOverflow.RetainUntil, afterOverflow.RetainUntil, err)
				}
			},
		},
		{
			name: "SweepExpiredAuthorizationBatch",
			run: func(t *testing.T) {
				t.Helper()
				rows, err := s.q.SweepExpiredAuthorizationBatch(ctx, 1)
				if err != nil || len(rows) != 0 {
					t.Fatalf("sweep expired authorizations = %d rows, err %v; want 0", len(rows), err)
				}
			},
		},
		{
			name: "SweepNeverBoundAuthKeyBatch",
			run: func(t *testing.T) {
				t.Helper()
				rows, err := s.q.SweepNeverBoundAuthKeyBatch(ctx, db.SweepNeverBoundAuthKeyBatchParams{
					IdleWindowMicros:      int64(time.Hour / time.Microsecond),
					MaxAgeMicros:          int64(24 * time.Hour / time.Microsecond),
					PendingLifetimeMicros: int64(time.Hour / time.Microsecond), Batch: 1,
				})
				if err != nil || rows != 0 {
					t.Fatalf("sweep never-bound keys = %d rows, err %v; want 0", rows, err)
				}
			},
		},
	}
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			check.run(t)
		})
	}
}

func TestSQLiteGeneratedRetentionWritesUseWriterPoolAndConfirmAtomically(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "retention-write-pool.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	owner, err := s.CreateUser(ctx, "+15550001121")
	if err != nil {
		t.Fatalf("create retention writer owner: %v", err)
	}
	sqliteStore, ok := s.pool.(*sqlitePool)
	if !ok {
		t.Fatalf("SQLite store pool has type %T", s.pool)
	}
	q := dbsqlite.New(sqliteStore.db)

	_, err = q.InsertMessageDeleteNoChangeReceipt(ctx, dbsqlite.InsertMessageDeleteNoChangeReceiptParams{
		OwnerID: owner.ID, AuthKeyID: []byte("poolnchg"), SessionID: 1, MsgID: 1801,
		Method: "messages.deleteMessages", IDSpace: "owner_message", TargetIds: []int32{},
		ReceiptKey: []byte("pool-nochange-01"),
	})
	if err != nil {
		t.Fatalf("insert no-change receipt through generated pool query: %v", err)
	}

	const expiredAuthKeyID = int64(0x7821)
	if err := s.SaveAuthKey(ctx, expiredAuthKeyID, []byte("pool-expired-auth-key")); err != nil {
		t.Fatalf("save expired authorization key: %v", err)
	}
	if err := s.BindAuthKeyUser(ctx, expiredAuthKeyID, owner.ID); err != nil {
		t.Fatalf("bind expired authorization key: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE users SET authorization_ttl_days = 7 WHERE id = ?1`, owner.ID); err != nil {
		t.Fatalf("set expired authorization TTL: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE auth_keys SET last_seen_at = ?1 WHERE id = ?2`, time.Now().Add(-8*24*time.Hour).UnixMicro(), expiredAuthKeyID); err != nil {
		t.Fatalf("expire authorization key: %v", err)
	}
	revoked, err := q.SweepExpiredAuthorizationBatch(ctx, 1, nil)
	if err != nil || len(revoked) != 1 || revoked[0].ID != expiredAuthKeyID {
		t.Fatalf("sweep through generated pool query = %+v, err %v; want key %d", revoked, err, expiredAuthKeyID)
	}

	epoch := int64(92)
	position := int64(1)
	streamID := []byte("pool-stream-0001")
	operationKey := []byte("pool-operation01")
	record := []byte("writer pool confirmation record")
	checksum := sha256.Sum256(record)
	if err := q.InsertErasureOutboxRecord(ctx, dbsqlite.InsertErasureOutboxRecordParams{
		OperationKey: operationKey, Epoch: epoch, StreamID: streamID, Seq: position, Kind: 1, Record: record,
	}); err != nil {
		t.Fatalf("insert pool confirmation outbox row: %v", err)
	}
	if _, err := q.GrantErasureFlushClaim(ctx, dbsqlite.GrantErasureFlushClaimParams{
		Holder: []byte("pool-holder-0001"), Epoch: epoch, StreamID: streamID, Position: position,
	}); err != nil {
		t.Fatalf("grant pool confirmation claim: %v", err)
	}
	if _, err := q.InsertMessageDeletePendingReceipt(ctx, dbsqlite.InsertMessageDeletePendingReceiptParams{
		OwnerID: owner.ID, AuthKeyID: []byte("poolcnfm"), SessionID: 2, MsgID: 1802,
		Method: "messages.deleteMessages", IDSpace: "owner_message", TargetIds: []int32{1},
		ReceiptKey: []byte("pool-confirm-001"), OperationKey: operationKey,
		Epoch: &epoch, StreamID: streamID, Position: &position,
	}); err != nil {
		t.Fatalf("insert pool pending confirmation receipt: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `CREATE TRIGGER fail_retention_confirmation BEFORE UPDATE OF state ON message_delete_receipts WHEN NEW.state = 'confirmed' BEGIN SELECT RAISE(ABORT, 'reject receipt confirmation'); END`); err != nil {
		t.Fatalf("create confirmation rollback trigger: %v", err)
	}
	if _, err := q.ConfirmErasureFlushPosition(ctx, dbsqlite.ConfirmErasureFlushPositionParams{
		Epoch: epoch, StreamID: streamID, Seq: position, Generation: 1,
		Checksum: checksum[:], ArrivalSeq: 1, ProofKind: "synthetic", OperationKey: operationKey,
	}); err == nil || !strings.Contains(err.Error(), "reject receipt confirmation") {
		t.Fatalf("generated pool confirmation error = %v, want receipt update trigger error", err)
	}
	if _, err := s.pool.Exec(ctx, `DROP TRIGGER fail_retention_confirmation`); err != nil {
		t.Fatalf("drop confirmation rollback trigger: %v", err)
	}
	var confirmationRows int64
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM erasure_flush_confirmation WHERE epoch = ?1 AND stream_id = ?2 AND seq = ?3`,
		epoch, streamID, position).Scan(&confirmationRows); err != nil {
		t.Fatalf("count rolled-back confirmation rows: %v", err)
	}
	if confirmationRows != 0 {
		t.Fatalf("confirmation rows after failed receipt update = %d, want 0", confirmationRows)
	}
	stored, err := q.MessageDeleteReceiptByOwnerIdentity(ctx, dbsqlite.MessageDeleteReceiptByOwnerIdentityParams{
		OwnerID: owner.ID, AuthKeyID: []byte("poolcnfm"), SessionID: 2, MsgID: 1802,
	})
	if err != nil || stored.State != "pending" {
		t.Fatalf("receipt after failed generated pool confirmation = %+v, err %v; want pending", stored, err)
	}
}

func TestSQLiteExpiredAuthorizationSweepUpdatesByPrimaryKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "expired-auth-key-plan.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	planSQL := strings.ReplaceAll(sqliteSweepExpiredAuthorizationBatchSQL,
		"sqlc.narg(test_transaction_at_unix_micros)", "?1")
	planSQL = strings.ReplaceAll(planSQL, "sqlc.arg(batch)", "?2")
	if strings.Contains(planSQL, "sqlc.") {
		t.Fatal("expired authorization sweep plan SQL has unresolved sqlc arguments")
	}
	rows, err := s.pool.Query(ctx, "EXPLAIN QUERY PLAN "+planSQL, time.Now().UnixMicro(), int32(1))
	if err != nil {
		t.Fatalf("explain expired authorization sweep: %v", err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan expired authorization sweep plan: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read expired authorization sweep plan: %v", err)
	}
	plan := strings.Join(details, "\n")
	if !strings.Contains(plan, "SEARCH auth_key USING INTEGER PRIMARY KEY (rowid=?)") {
		t.Fatalf("expired authorization sweep does not update selected keys by primary key:\n%s", plan)
	}
	if !strings.Contains(plan, "auth_keys_bound_last_seen_id_idx") {
		t.Fatalf("expired authorization sweep does not select bound keys through their ordered index:\n%s", plan)
	}
}

func TestSQLiteNeverBoundAuthorizationSweepUsesPartialIndex(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "never-bound-auth-key-plan.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	planSQL := strings.ReplaceAll(sqliteSweepNeverBoundAuthKeyBatchSQL,
		"sqlc.narg(test_clock_unix_micros)", "?5")
	planSQL = strings.ReplaceAll(planSQL, "sqlc.arg(batch)", "?4")
	if strings.Contains(planSQL, "sqlc.") {
		t.Fatal("never-bound authorization sweep plan SQL has unresolved sqlc arguments")
	}
	deleteAt := strings.Index(planSQL, "\nDELETE FROM auth_keys AS auth_key")
	if deleteAt == -1 {
		t.Fatal("never-bound authorization sweep SQL has no delete statement")
	}
	planSQL = planSQL[:deleteAt] + "\nSELECT id FROM candidates;"
	rows, err := s.pool.Query(ctx, "EXPLAIN QUERY PLAN "+planSQL,
		int64(time.Hour/time.Microsecond), int64(24*time.Hour/time.Microsecond),
		int64(time.Hour/time.Microsecond), int32(1), time.Now().UnixMicro())
	if err != nil {
		t.Fatalf("explain never-bound authorization sweep: %v", err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan never-bound authorization sweep plan: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read never-bound authorization sweep plan: %v", err)
	}
	plan := strings.Join(details, "\n")
	if !strings.Contains(plan, "auth_keys_never_bound_sweep_idx") {
		t.Fatalf("never-bound authorization sweep does not select keys through its partial index:\n%s", plan)
	}
}

func TestSQLiteInsertSavedGIFUsesOwnerFileIndex(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "saved-gif-plan.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	sqlText, err := os.ReadFile(filepath.Join("sqlite", "queries", "InsertSavedGIF.sql"))
	if err != nil {
		t.Fatalf("read SQLite saved GIF query: %v", err)
	}
	planSQL := strings.TrimPrefix(string(sqlText), "-- name: InsertSavedGIF :execrows\n-- Message expiry and saved_at use statement time; channel bans use transaction time.\n")
	planSQL = strings.ReplaceAll(planSQL, "sqlc.narg(test_statement_at_unix_micros)", "?4")
	planSQL = strings.ReplaceAll(planSQL, "sqlc.narg(test_transaction_at_unix_micros)", "?5")
	planSQL = strings.Replace(planSQL, "INSERT INTO saved_gifs (owner_id, file_id, saved_at)\n", "", 1)
	planSQL = strings.TrimSuffix(planSQL,
		"ON CONFLICT (owner_id, file_id) DO UPDATE SET saved_at = excluded.saved_at;\n")
	if strings.Contains(planSQL, "sqlc.") || strings.Contains(planSQL, "ON CONFLICT") {
		t.Fatalf("could not derive SELECT plan from SQLite saved GIF query:\n%s", planSQL)
	}
	rows, err := s.pool.Query(ctx, "EXPLAIN QUERY PLAN "+planSQL,
		int64(1), int64(1), int64(1), int64(1), int64(1))
	if err != nil {
		t.Fatalf("explain SQLite saved GIF insert: %v", err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan saved GIF plan: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read saved GIF plan: %v", err)
	}
	plan := strings.Join(details, "\n")
	if !strings.Contains(plan, "SEARCH message USING INDEX messages_owner_file_idx (owner_id=? AND file_id=?)") {
		t.Fatalf("saved GIF source lookup does not use the owner-and-file index:\n%s", plan)
	}
}

type overlappingRetentionExtensionDB struct {
	*sqlite.DB

	entered chan struct{}
	release chan struct{}
}

func (db *overlappingRetentionExtensionDB) pause(ctx context.Context) error {
	select {
	case db.entered <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-db.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (db *overlappingRetentionExtensionDB) WithWriteTx(
	ctx context.Context,
	fn func(context.Context, *sqlite.Tx) error,
) error {
	if err := db.pause(ctx); err != nil {
		return err
	}
	return db.DB.WithWriteTx(ctx, fn)
}

func (db *overlappingRetentionExtensionDB) ExecContext(
	ctx context.Context,
	query string,
	args ...any,
) (sql.Result, error) {
	if strings.Contains(query, "SET retain_until = ?5") {
		if err := db.pause(ctx); err != nil {
			return nil, err
		}
	}
	return db.DB.ExecContext(ctx, query, args...)
}

func TestSQLiteOverlappingReceiptRetentionExtensionsAreIdempotent(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "overlapping-retention.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	owner, err := s.CreateUser(ctx, "+15550001991")
	if err != nil {
		t.Fatalf("create receipt owner: %v", err)
	}
	sqliteStore, ok := s.pool.(*sqlitePool)
	if !ok {
		t.Fatalf("SQLite store pool has type %T", s.pool)
	}
	seed := dbsqlite.New(sqliteStore.db)
	if _, err := seed.InsertMessageDeleteNoChangeReceipt(ctx, dbsqlite.InsertMessageDeleteNoChangeReceiptParams{
		OwnerID: owner.ID, AuthKeyID: []byte("overlap1"), SessionID: 1, MsgID: 1991,
		Method: "messages.deleteMessages", IDSpace: "owner_message", TargetIds: []int32{},
		ReceiptKey: []byte("overlap-receipt1"),
	}); err != nil {
		t.Fatalf("insert receipt fixture: %v", err)
	}

	overlapDB := &overlappingRetentionExtensionDB{
		DB: sqliteStore.db, entered: make(chan struct{}, 2), release: make(chan struct{}),
	}
	queries := dbsqlite.New(overlapDB)
	arg := dbsqlite.ExtendMessageDeleteReceiptRetentionParams{
		InventoryOutcome: "known", InventoryDays: 120, OwnerID: owner.ID,
		AuthKeyID: []byte("overlap1"), SessionID: 1, MsgID: 1991,
	}
	type result struct {
		row dbsqlite.ExtendMessageDeleteReceiptRetentionRow
		err error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			row, err := queries.ExtendMessageDeleteReceiptRetention(ctx, arg)
			results <- result{row: row, err: err}
		}()
	}

	arrived := 0
	arrivalTimeout := time.After(5 * time.Second)
waitForOverlappingCalls:
	for arrived < 2 {
		select {
		case <-overlapDB.entered:
			arrived++
		case <-arrivalTimeout:
			break waitForOverlappingCalls
		case <-ctx.Done():
			break waitForOverlappingCalls
		}
	}
	close(overlapDB.release)
	var outcomes []string
	for range 2 {
		select {
		case got := <-results:
			if got.err != nil {
				t.Errorf("extend receipt retention: %v", got.err)
				continue
			}
			outcomes = append(outcomes, got.row.Outcome)
		case <-ctx.Done():
			t.Fatalf("wait for overlapping retention extensions: %v", ctx.Err())
		}
	}
	if arrived != 2 {
		t.Fatalf("only %d overlapping calls reached the preview/write boundary", arrived)
	}
	counts := map[string]int{}
	for _, outcome := range outcomes {
		counts[outcome]++
	}
	if counts["extended"] != 1 || counts["unchanged"] != 1 {
		t.Fatalf("overlapping extension outcomes = %v, want one extended and one unchanged", outcomes)
	}
}

func TestSQLiteTransactionClockRequiresValidityAndAllowsUnixEpoch(t *testing.T) {
	t.Parallel()
	if got, err := sqliteTransactionClockArgument(&sqlitePoolTx{}, nil); err == nil {
		t.Fatalf("missing transaction clock = %d, want error", got)
	}
	zero := int64(0)
	if got, err := sqliteTransactionClockArgument(&sqlitePoolTx{}, &zero); err != nil || got != 0 {
		t.Fatalf("valid Unix-epoch clock override = %d, err %v; want 0 without error", got, err)
	}
}

func TestSQLiteDBTXInTransactionOnlyAcceptsWriteTransactions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "transaction-kind.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	reader, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatalf("begin read-only transaction: %v", err)
	}
	readerOpen := true
	t.Cleanup(func() {
		if readerOpen {
			if err := reader.Rollback(ctx); err != nil {
				t.Errorf("roll back read-only transaction during cleanup: %v", err)
			}
		}
	})
	if sqliteDBTXInTransaction(reader) {
		t.Fatal("read-only transaction was classified as a writer")
	}
	if _, err := s.queriesForDBTX(reader).SweepExpiredAuthorizationBatch(ctx, 1); err == nil {
		t.Fatal("write query on read-only transaction succeeded")
	}
	if err := reader.Rollback(ctx); err != nil {
		t.Fatalf("roll back read-only transaction: %v", err)
	}
	readerOpen = false

	writer, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin write transaction: %v", err)
	}
	writerOpen := true
	t.Cleanup(func() {
		if writerOpen {
			if err := writer.Rollback(ctx); err != nil {
				t.Errorf("roll back write transaction during cleanup: %v", err)
			}
		}
	})
	if !sqliteDBTXInTransaction(writer) {
		t.Fatal("write transaction was not classified as a writer")
	}
	if err := writer.Rollback(ctx); err != nil {
		t.Fatalf("roll back write transaction: %v", err)
	}
	writerOpen = false
}

func TestSQLiteRetentionQuerierPreservesFileIDCeiling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "file-id-ceiling.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	reader, ok := s.q.(interface {
		SQLiteFileIDCeiling(context.Context) (int64, error)
	})
	if !ok {
		t.Fatalf("SQLite retention querier %T does not expose the file ID ceiling", s.q)
	}
	ceiling, err := reader.SQLiteFileIDCeiling(ctx)
	if err != nil {
		t.Fatalf("read SQLite file ID ceiling: %v", err)
	}
	if ceiling != 0 {
		t.Fatalf("initial SQLite file ID ceiling = %d, want 0", ceiling)
	}
}

func TestSQLiteInsertSavedGIFUsesStrictExpiryCutoff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "saved-gif-cutoff.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	uploader, err := s.CreateUser(ctx, "+15550001101")
	if err != nil {
		t.Fatalf("create uploader: %v", err)
	}
	viewer, err := s.CreateUser(ctx, "+15550001102")
	if err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	file, err := s.AllocateFile(ctx, uploader.ID, 17, "video/mp4", "cutoff.mp4", 1<<30)
	if err != nil {
		t.Fatalf("allocate file: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE files SET subtype_rights = ?1 WHERE id = ?2`, `["send_gifs"]`, file.ID); err != nil {
		t.Fatalf("set GIF rights: %v", err)
	}
	if err := s.MarkFileStored(ctx, file.ID); err != nil {
		t.Fatalf("mark file stored: %v", err)
	}
	message, _, _, duplicate, err := s.SendMessage(ctx, uploader.ID, viewer.ID, "gif", 1101, file.ID, 0)
	if err != nil {
		t.Fatalf("send GIF source message: %v", err)
	}
	if duplicate {
		t.Fatal("send GIF fixture unexpectedly reused a message")
	}
	messageID := message.PeerLocalID
	if messageID == 0 {
		t.Fatalf("source message has no viewer copy: %+v", message)
	}
	queries, ok := s.q.(*sqliteRetentionQuerier)
	if !ok {
		t.Fatalf("SQLite retention querier has type %T", s.q)
	}
	at := time.Now().UTC().Truncate(time.Microsecond).UnixMicro()
	for _, tc := range []struct {
		name     string
		delta    int64
		wantRows int64
	}{
		{name: "one microsecond before", delta: -1},
		{name: "at equality", delta: 0},
		{name: "one microsecond after", delta: 1, wantRows: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.pool.Exec(ctx, `DELETE FROM saved_gifs WHERE owner_id = ?1 AND file_id = ?2`, viewer.ID, file.ID); err != nil {
				t.Fatalf("clear saved GIF fixture: %v", err)
			}
			if _, err := s.pool.Exec(ctx,
				`UPDATE messages SET expires_at = ?1 WHERE owner_id = ?2 AND local_id = ?3`,
				at+tc.delta, viewer.ID, messageID,
			); err != nil {
				t.Fatalf("set message expiry: %v", err)
			}
			rows, err := queries.insertSavedGIFAt(ctx, db.InsertSavedGIFParams{
				OwnerID: viewer.ID, ID: file.ID, AccessHash: file.AccessHash,
			}, &at)
			if err != nil {
				t.Fatalf("insert saved GIF: %v", err)
			}
			if rows != tc.wantRows {
				t.Fatalf("inserted rows = %d, want %d", rows, tc.wantRows)
			}
			if tc.wantRows == 0 {
				return
			}
			var firstSavedAt int64
			if err := s.pool.QueryRow(ctx,
				`SELECT saved_at FROM saved_gifs WHERE owner_id = ?1 AND file_id = ?2`, viewer.ID, file.ID,
			).Scan(&firstSavedAt); err != nil {
				t.Fatalf("read first saved time: %v", err)
			}
			if firstSavedAt != at {
				t.Fatalf("first saved time = %d, want sampled clock %d", firstSavedAt, at)
			}
			rows, err = queries.insertSavedGIFAt(ctx, db.InsertSavedGIFParams{
				OwnerID: viewer.ID, ID: file.ID, AccessHash: file.AccessHash,
			}, &at)
			if err != nil || rows != 1 {
				t.Fatalf("resave rows = %d, err=%v; want one row", rows, err)
			}
			var resavedAt int64
			if err := s.pool.QueryRow(ctx,
				`SELECT saved_at FROM saved_gifs WHERE owner_id = ?1 AND file_id = ?2`, viewer.ID, file.ID,
			).Scan(&resavedAt); err != nil {
				t.Fatalf("read resaved time: %v", err)
			}
			if resavedAt != firstSavedAt+1 {
				t.Fatalf("resaved time = %d, want %d", resavedAt, firstSavedAt+1)
			}
		})
	}
}

func TestSQLiteAuthorizationSweepsUseStrictCutoffsAndPendingExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "authorization-cutoffs.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	owner, err := s.CreateUser(ctx, "+15550001201")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE users SET authorization_ttl_days = 7 WHERE id = ?1`, owner.ID); err != nil {
		t.Fatalf("set authorization TTL: %v", err)
	}
	at := time.Now().UTC().Truncate(time.Microsecond).UnixMicro()
	ttl := int64(7 * 24 * time.Hour / time.Microsecond)
	expiredIDs := []int64{0x660101, 0x660102, 0x660103}
	for _, id := range expiredIDs {
		if err := s.SaveAuthKey(ctx, id, []byte("cutoff auth key")); err != nil {
			t.Fatalf("save auth key %d: %v", id, err)
		}
		if err := s.BindAuthKeyUser(ctx, id, owner.ID); err != nil {
			t.Fatalf("bind auth key %d: %v", id, err)
		}
	}
	for i, delta := range []int64{-1, 0, 1} {
		if _, err := s.pool.Exec(ctx,
			`UPDATE auth_keys SET last_seen_at = ?1 WHERE id = ?2`,
			at-ttl+delta, expiredIDs[i],
		); err != nil {
			t.Fatalf("set auth-key cutoff fixture %d: %v", i, err)
		}
	}
	queries, ok := s.q.(*sqliteRetentionQuerier)
	if !ok {
		t.Fatalf("SQLite retention querier has type %T", s.q)
	}
	revoked, err := queries.sweepExpiredAuthorizationBatchAt(ctx, 10, &at)
	if err != nil {
		t.Fatalf("sweep expired authorizations: %v", err)
	}
	if len(revoked) != 1 || revoked[0].ID != expiredIDs[0] || revoked[0].UserID == nil || *revoked[0].UserID != owner.ID {
		t.Fatalf("revoked keys = %+v, want only the key one microsecond past the strict cutoff", revoked)
	}

	const (
		idleWindow      = int64(time.Hour / time.Microsecond)
		maxAge          = int64(3 * time.Hour / time.Microsecond)
		pendingLifetime = int64(30 * time.Minute / time.Microsecond)
	)
	neverBound := []struct {
		id      int64
		seen    int64
		created int64
		pending int64
	}{
		{id: 0x660201, seen: at - idleWindow - 1, created: at},
		{id: 0x660202, seen: at - idleWindow, created: at},
		{id: 0x660203, seen: at - idleWindow + 1, created: at},
		{id: 0x660204, seen: at, created: at - maxAge - 1},
		{id: 0x660205, seen: at, created: at - maxAge},
		{id: 0x660206, seen: at, created: at - maxAge + 1},
		{id: 0x660207, seen: at - idleWindow - 1, created: at, pending: at - pendingLifetime + 1},
		{id: 0x660208, seen: at - idleWindow - 1, created: at, pending: at - pendingLifetime},
		{id: 0x660209, seen: at - idleWindow - 1, created: at, pending: at - pendingLifetime - 1},
	}
	for _, fixture := range neverBound {
		if err := s.SaveAuthKey(ctx, fixture.id, []byte("never-bound cutoff key")); err != nil {
			t.Fatalf("save never-bound key %d: %v", fixture.id, err)
		}
		if fixture.pending == 0 {
			if _, err := s.pool.Exec(ctx,
				`UPDATE auth_keys SET last_seen_at = ?1, created_at = ?2 WHERE id = ?3`,
				fixture.seen, fixture.created, fixture.id,
			); err != nil {
				t.Fatalf("set never-bound key %d timestamps: %v", fixture.id, err)
			}
		} else if _, err := s.pool.Exec(ctx,
			`UPDATE auth_keys SET last_seen_at = ?1, created_at = ?2, pending_user_id = ?3, pending_started_at = ?4 WHERE id = ?5`,
			fixture.seen, fixture.created, owner.ID, fixture.pending, fixture.id,
		); err != nil {
			t.Fatalf("set pending key %d timestamps: %v", fixture.id, err)
		}
	}
	batch := db.SweepNeverBoundAuthKeyBatchParams{
		IdleWindowMicros: idleWindow, MaxAgeMicros: maxAge,
		PendingLifetimeMicros: pendingLifetime, Batch: 1,
	}
	for call := range 4 {
		deleted, err := queries.sweepNeverBoundAuthKeyBatchAt(ctx, batch, &at)
		if err != nil || deleted != int64(batch.Batch) {
			t.Fatalf("never-bound sweep call %d deleted %d rows, err %v; want batch %d", call+1, deleted, err, batch.Batch)
		}
	}
	deleted, err := queries.sweepNeverBoundAuthKeyBatchAt(ctx, batch, &at)
	if err != nil || deleted != 0 {
		t.Fatalf("never-bound sweep after eligible rows are gone deleted %d rows, err %v; want 0", deleted, err)
	}
	for _, fixture := range neverBound {
		var exists int64
		if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM auth_keys WHERE id = ?1`, fixture.id).Scan(&exists); err != nil {
			t.Fatalf("check never-bound key %d: %v", fixture.id, err)
		}
		wantExists := fixture.id == 0x660202 || fixture.id == 0x660203 || fixture.id == 0x660205 || fixture.id == 0x660206 || fixture.id == 0x660207
		if (exists != 0) != wantExists {
			t.Errorf("never-bound key %d exists = %v, want %v", fixture.id, exists != 0, wantExists)
		}
	}
}
