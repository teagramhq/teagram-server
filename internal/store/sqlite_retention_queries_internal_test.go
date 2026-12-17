package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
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

	checks := []struct {
		name string
		run  func(*testing.T)
	}{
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
				result, err := s.q.ExtendMessageDeleteReceiptRetention(ctx, db.ExtendMessageDeleteReceiptRetentionParams{
					InventoryOutcome: "known", InventoryDays: 122, OwnerID: viewer.ID,
					AuthKeyID: []byte("authkey1"), SessionID: 1, MsgID: 1701,
				})
				if err != nil || result.Outcome != "extended" || result.State != "local_no_change" || !result.RetainUntil.Valid {
					t.Fatalf("extend no-change receipt = %+v, err %v; want an extended receipt", result, err)
				}
				identity := db.MessageDeleteReceiptByOwnerIdentityParams{
					OwnerID: viewer.ID, AuthKeyID: []byte("authkey1"), SessionID: 1, MsgID: 1701,
				}
				beforeOverflow, err := s.q.MessageDeleteReceiptByOwnerIdentity(ctx, identity)
				if err != nil || !beforeOverflow.RetainUntil.Valid {
					t.Fatalf("read no-change receipt before overflow extension: %+v, err %v", beforeOverflow, err)
				}
				if _, err := s.q.ExtendMessageDeleteReceiptRetention(ctx, db.ExtendMessageDeleteReceiptRetentionParams{
					InventoryOutcome: "known", InventoryDays: int32(2_147_483_647), OwnerID: viewer.ID,
					AuthKeyID: []byte("authkey1"), SessionID: 1, MsgID: 1701,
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

	rows, err := s.pool.Query(ctx, "EXPLAIN QUERY PLAN "+sqliteSweepExpiredAuthorizationBatchSQL, int32(1), time.Now().UnixMicro())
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
}

func TestSQLiteTransactionClockRejectsZero(t *testing.T) {
	t.Parallel()
	zero := int64(0)
	for _, tc := range []struct {
		name string
		tx   DBTX
		at   *int64
	}{
		{name: "zero transaction start", tx: &sqlitePoolTx{}},
		{name: "zero override", tx: &sqlitePoolTx{transactionStartedAtMicros: 1}, at: &zero},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := sqliteTransactionClockArgument(tc.tx, tc.at); err == nil {
				t.Fatalf("zero transaction clock = %v, want error", got)
			}
		})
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
