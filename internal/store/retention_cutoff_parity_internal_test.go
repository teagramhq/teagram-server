package store

import (
	"context"
	"database/sql"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

func TestPostgresRetentionQueriesDoNotAcceptTestClocks(t *testing.T) {
	t.Parallel()
	for _, path := range []string{
		"queries/auth_keys.sql",
		"queries/erasure_flush.sql",
		"queries/message_delete_receipts.sql",
		"queries/saved_gifs.sql",
	} {
		source, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read PostgreSQL query source %s: %v", path, err)
		}
		for _, clockArgument := range []string{
			"test_statement_at_unix_micros",
			"test_transaction_at_unix_micros",
			"test_clock_unix_micros",
		} {
			if strings.Contains(string(source), clockArgument) {
				t.Errorf("PostgreSQL query source %s contains SQLite-only clock argument %s", path, clockArgument)
			}
		}
	}
}

func openRetentionCutoffTestStore(t *testing.T) *Store {
	t.Helper()
	ctx := context.Background()
	s, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open retention cutoff store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close retention cutoff store: %v", err)
		}
	})
	return s
}

func beginRetentionCutoffTx(t *testing.T, s *Store) (context.Context, Tx, Querier, time.Time) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin retention cutoff transaction: %v", err)
	}
	t.Cleanup(func() {
		if err := tx.Rollback(ctx); err != nil {
			t.Errorf("rollback retention cutoff transaction: %v", err)
		}
	})

	clock := time.Date(2030, time.January, 2, 3, 4, 5, 0, time.UTC)
	if !s.isSQLite() {
		if _, err := tx.Exec(ctx, `CREATE SCHEMA retention_cutoff_test_clock`); err != nil {
			t.Fatalf("create fixed-clock schema: %v", err)
		}
		if _, err := tx.Exec(ctx, `SET LOCAL search_path TO retention_cutoff_test_clock, public, pg_catalog`); err != nil {
			t.Fatalf("set fixed-clock search path: %v", err)
		}
		for _, query := range []string{
			`CREATE FUNCTION retention_cutoff_test_clock.clock_timestamp() RETURNS timestamptz LANGUAGE sql VOLATILE AS $$ SELECT TIMESTAMPTZ '2030-01-02 03:04:05+00' $$`,
			`CREATE FUNCTION retention_cutoff_test_clock.statement_timestamp() RETURNS timestamptz LANGUAGE sql STABLE AS $$ SELECT TIMESTAMPTZ '2030-01-02 03:04:05+00' $$`,
			`CREATE FUNCTION retention_cutoff_test_clock.now() RETURNS timestamptz LANGUAGE sql STABLE AS $$ SELECT TIMESTAMPTZ '2030-01-02 03:04:05+00' $$`,
		} {
			if _, err := tx.Exec(ctx, query); err != nil {
				t.Fatalf("install fixed PostgreSQL clock: %v", err)
			}
		}
		var currentTime, overrideClock, statementTime, overrideStatement, transactionTime, overrideTransaction time.Time
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp(), retention_cutoff_test_clock.clock_timestamp(), statement_timestamp(), retention_cutoff_test_clock.statement_timestamp(), now(), retention_cutoff_test_clock.now()`).Scan(
			&currentTime, &overrideClock, &statementTime, &overrideStatement, &transactionTime, &overrideTransaction,
		); err != nil {
			t.Fatalf("read fixed PostgreSQL clock: %v", err)
		}
		if !overrideClock.Equal(clock) || !overrideStatement.Equal(clock) || !overrideTransaction.Equal(clock) {
			t.Fatalf("qualified PostgreSQL clock functions = %s, %s, %s; want %s", overrideClock, overrideStatement, overrideTransaction, clock)
		}
		if !currentTime.Equal(clock) || !statementTime.Equal(clock) || !transactionTime.Equal(clock) {
			t.Fatalf("unqualified PostgreSQL clock functions = %s, %s, %s; want fixed clock %s", currentTime, statementTime, transactionTime, clock)
		}
	}
	return ctx, tx, s.queriesForDBTX(tx), clock
}

func retentionCutoffTimestamp(s *Store, at time.Time) any {
	if s.isSQLite() {
		return at.UnixMicro()
	}
	return at
}

func insertSavedGIFAtForTest(ctx context.Context, q Querier, arg db.InsertSavedGIFParams, at time.Time) (int64, error) {
	micros := at.UnixMicro()
	if sqliteQuerier, ok := q.(*sqliteRetentionQuerier); ok {
		return sqliteQuerier.insertSavedGIFAt(ctx, arg, &micros)
	}
	return q.InsertSavedGIF(ctx, arg)
}

func sweepExpiredAuthorizationBatchAtForTest(ctx context.Context, q Querier, batch int32, at time.Time) ([]db.SweepExpiredAuthorizationBatchRow, error) {
	micros := at.UnixMicro()
	if sqliteQuerier, ok := q.(*sqliteRetentionQuerier); ok {
		return sqliteQuerier.sweepExpiredAuthorizationBatchAt(ctx, batch, &micros)
	}
	return q.SweepExpiredAuthorizationBatch(ctx, batch)
}

func sweepNeverBoundAuthKeyBatchAtForTest(ctx context.Context, q Querier, arg db.SweepNeverBoundAuthKeyBatchParams, at time.Time) (int64, error) {
	if sqliteQuerier, ok := q.(*sqliteRetentionQuerier); ok {
		micros := at.UnixMicro()
		return sqliteQuerier.sweepNeverBoundAuthKeyBatchAt(ctx, arg, &micros)
	}
	return q.SweepNeverBoundAuthKeyBatch(ctx, arg)
}

func insertMessageDeleteNoChangeReceiptAtForTest(
	ctx context.Context,
	q Querier,
	arg db.InsertMessageDeleteNoChangeReceiptParams,
	at time.Time,
) (db.MessageDeleteReceipt, error) {
	if sqliteQuerier, ok := q.(*sqliteRetentionQuerier); ok {
		micros := at.UnixMicro()
		return sqliteQuerier.insertMessageDeleteNoChangeReceiptAt(ctx, arg, &micros)
	}
	return q.InsertMessageDeleteNoChangeReceipt(ctx, arg)
}

func messageDeleteReceiptMutationVersionAtForTest(t *testing.T, ctx context.Context, s *Store, tx Tx, identity db.MessageDeleteReceiptByOwnerIdentityParams) string {
	t.Helper()
	if s.isSQLite() {
		var changes int64
		if err := tx.QueryRow(ctx, `SELECT total_changes()`).Scan(&changes); err != nil {
			t.Fatalf("read SQLite connection changes: %v", err)
		}
		return strconv.FormatInt(changes, 10)
	}
	var ctid string
	if err := tx.QueryRow(ctx, `SELECT ctid::text FROM message_delete_receipts WHERE owner_id=$1 AND auth_key_id=$2 AND session_id=$3 AND msg_id=$4`,
		identity.OwnerID, identity.AuthKeyID, identity.SessionID, identity.MsgID).Scan(&ctid); err != nil {
		t.Fatalf("read receipt ctid: %v", err)
	}
	return ctid
}

func TestInsertNoChangeReceiptUsesExactRetentionFloorBoundariesInBothDialects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRetentionCutoffTestStore(t)
	owner, err := s.CreateUser(ctx, "+15550001341")
	if err != nil {
		t.Fatalf("create no-change receipt owner: %v", err)
	}
	ctx, _, q, at := beginRetentionCutoffTx(t, s)
	floor := at.Add(97 * 24 * time.Hour)
	for i, tc := range []struct {
		name  string
		delta time.Duration
	}{
		{name: "one microsecond below floor", delta: -time.Microsecond},
		{name: "at floor"},
		{name: "one microsecond above floor", delta: time.Microsecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			supplied := floor.Add(tc.delta)
			var receiptKey [16]byte
			var authKeyID [8]byte
			suffix := []byte{1, 2, 3}[i]
			receiptKey[15] = suffix
			authKeyID[7] = suffix
			row, err := insertMessageDeleteNoChangeReceiptAtForTest(ctx, q, db.InsertMessageDeleteNoChangeReceiptParams{
				OwnerID: owner.ID, AuthKeyID: authKeyID[:], SessionID: int64(i + 1), MsgID: int64(7101 + i),
				Method: "messages.deleteMessages", IDSpace: "owner_message", TargetIds: []int32{}, ReceiptKey: receiptKey[:],
				RetainUntil: pgtype.Timestamptz{Time: supplied, Valid: true},
			}, at)
			if err != nil {
				t.Fatalf("insert no-change receipt: %v", err)
			}
			want := floor
			if tc.delta > 0 {
				want = supplied
			}
			if !row.LocalCompletedAt.Valid || !row.LocalCompletedAt.Time.Equal(at) ||
				!row.RetainUntil.Valid || !row.RetainUntil.Time.Equal(want) {
				t.Fatalf("receipt timestamps = completion %v, retain_until %v; want %v and %v",
					row.LocalCompletedAt, row.RetainUntil, at, want)
			}
			persisted, err := q.MessageDeleteReceiptByOwnerIdentity(ctx, db.MessageDeleteReceiptByOwnerIdentityParams{
				OwnerID: owner.ID, AuthKeyID: authKeyID[:], SessionID: int64(i + 1), MsgID: int64(7101 + i),
			})
			if err != nil || !persisted.RetainUntil.Valid || !persisted.RetainUntil.Time.Equal(want) {
				t.Fatalf("persisted retain_until = %+v, err %v; want %s", persisted.RetainUntil, err, want)
			}
		})
	}
}

func TestInsertNoChangeReceiptUsesRetentionFloorForNegativeInfinityInBothDialects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRetentionCutoffTestStore(t)
	owner, err := s.CreateUser(ctx, "+15550001348")
	if err != nil {
		t.Fatalf("create no-change receipt owner: %v", err)
	}
	ctx, _, q, at := beginRetentionCutoffTx(t, s)
	floor := at.Add(97 * 24 * time.Hour)
	row, err := insertMessageDeleteNoChangeReceiptAtForTest(ctx, q, db.InsertMessageDeleteNoChangeReceiptParams{
		OwnerID: owner.ID, AuthKeyID: []byte("neginf01"), SessionID: 1, MsgID: 7148,
		Method: "messages.deleteMessages", IDSpace: "owner_message", TargetIds: []int32{}, ReceiptKey: []byte("negative-inf-key"),
		RetainUntil: pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true},
	}, at)
	if err != nil {
		t.Fatalf("insert no-change receipt with negative-infinite deadline: %v", err)
	}
	if !row.LocalCompletedAt.Valid || !row.LocalCompletedAt.Time.Equal(at) ||
		!row.RetainUntil.Valid || !row.RetainUntil.Time.Equal(floor) {
		t.Fatalf("negative-infinite receipt timestamps = completion %v, retain_until %v; want %v and %v",
			row.LocalCompletedAt, row.RetainUntil, at, floor)
	}
	persisted, err := q.MessageDeleteReceiptByOwnerIdentity(ctx, db.MessageDeleteReceiptByOwnerIdentityParams{
		OwnerID: owner.ID, AuthKeyID: []byte("neginf01"), SessionID: 1, MsgID: 7148,
	})
	if err != nil || !persisted.RetainUntil.Valid || !persisted.RetainUntil.Time.Equal(floor) {
		t.Fatalf("persisted negative-infinite retain_until = %+v, err %v; want %s", persisted.RetainUntil, err, floor)
	}
}

func TestExtendNoChangeReceiptUsesExactStoredDeadlineBoundariesInBothDialects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRetentionCutoffTestStore(t)
	owner, err := s.CreateUser(ctx, "+15550001342")
	if err != nil {
		t.Fatalf("create no-change receipt owner: %v", err)
	}
	ctx, tx, q, at := beginRetentionCutoffTx(t, s)
	requested := at.Add(120 * 24 * time.Hour)
	for i, tc := range []struct {
		name       string
		delta      time.Duration
		wantExtend bool
	}{
		{name: "one microsecond below requested deadline", delta: -time.Microsecond, wantExtend: true},
		{name: "at requested deadline"},
		{name: "one microsecond above requested deadline", delta: time.Microsecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var receiptKey [16]byte
			var authKeyID [8]byte
			suffix := []byte{4, 5, 6}[i]
			receiptKey[15] = suffix
			authKeyID[7] = suffix
			identity := db.MessageDeleteReceiptByOwnerIdentityParams{
				OwnerID: owner.ID, AuthKeyID: authKeyID[:], SessionID: int64(i + 1), MsgID: int64(7201 + i),
			}
			_, err := insertMessageDeleteNoChangeReceiptAtForTest(ctx, q, db.InsertMessageDeleteNoChangeReceiptParams{
				OwnerID: identity.OwnerID, AuthKeyID: identity.AuthKeyID, SessionID: identity.SessionID, MsgID: identity.MsgID,
				Method: "messages.deleteMessages", IDSpace: "owner_message", TargetIds: []int32{}, ReceiptKey: receiptKey[:],
				RetainUntil: pgtype.Timestamptz{Time: at.Add(97 * 24 * time.Hour), Valid: true},
			}, at)
			if err != nil {
				t.Fatalf("insert no-change receipt: %v", err)
			}
			stored := requested.Add(tc.delta)
			if _, err := tx.Exec(ctx, `UPDATE message_delete_receipts SET retain_until=$1 WHERE owner_id=$2 AND auth_key_id=$3 AND session_id=$4 AND msg_id=$5`,
				retentionCutoffTimestamp(s, stored), identity.OwnerID, identity.AuthKeyID, identity.SessionID, identity.MsgID,
			); err != nil {
				t.Fatalf("set stored retention deadline: %v", err)
			}
			versionBefore := messageDeleteReceiptMutationVersionAtForTest(t, ctx, s, tx, identity)
			result, err := q.ExtendMessageDeleteReceiptRetention(ctx, db.ExtendMessageDeleteReceiptRetentionParams{
				OwnerID: identity.OwnerID, AuthKeyID: identity.AuthKeyID, SessionID: identity.SessionID, MsgID: identity.MsgID,
				InventoryOutcome: "known", InventoryDays: 120,
			})
			wantDeadline, wantOutcome := stored, "unchanged"
			if tc.wantExtend {
				wantDeadline, wantOutcome = requested, "extended"
			}
			if err != nil || result.Outcome != wantOutcome || !result.RetainUntil.Valid || !result.RetainUntil.Time.Equal(wantDeadline) {
				t.Fatalf("retention extension = %+v, err %v; want %s at %s", result, err, wantOutcome, wantDeadline)
			}
			after, err := q.MessageDeleteReceiptByOwnerIdentity(ctx, identity)
			if err != nil || !after.RetainUntil.Valid || !after.RetainUntil.Time.Equal(wantDeadline) {
				t.Fatalf("persisted retain_until = %+v, err %v; want %s", after.RetainUntil, err, wantDeadline)
			}
			versionAfter := messageDeleteReceiptMutationVersionAtForTest(t, ctx, s, tx, identity)
			mutated := versionBefore != versionAfter
			if mutated != tc.wantExtend {
				t.Fatalf("retention extension mutation version = %q -> %q, want rewrite=%v", versionBefore, versionAfter, tc.wantExtend)
			}
		})
	}
}

func TestInsertSavedGIFUsesStrictExpiryCutoffInBothDialects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRetentionCutoffTestStore(t)
	uploader, err := s.CreateUser(ctx, "+15550001301")
	if err != nil {
		t.Fatalf("create uploader: %v", err)
	}
	viewer, err := s.CreateUser(ctx, "+15550001302")
	if err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	file, err := s.AllocateFile(ctx, uploader.ID, 17, "video/mp4", "cutoff.mp4", 1<<30)
	if err != nil {
		t.Fatalf("allocate file: %v", err)
	}
	if s.isSQLite() {
		if _, err := s.pool.Exec(ctx, `UPDATE files SET subtype_rights = $1 WHERE id = $2`, `["send_gifs"]`, file.ID); err != nil {
			t.Fatalf("set GIF rights: %v", err)
		}
	} else if _, err := s.pool.Exec(ctx, `UPDATE files SET subtype_rights = ARRAY['send_gifs']::text[] WHERE id = $1`, file.ID); err != nil {
		t.Fatalf("set GIF rights: %v", err)
	}
	if err := s.MarkFileStored(ctx, file.ID); err != nil {
		t.Fatalf("mark file stored: %v", err)
	}
	message, _, _, duplicate, err := s.SendMessage(ctx, uploader.ID, viewer.ID, "gif", 1301, file.ID, 0)
	if err != nil {
		t.Fatalf("send GIF source message: %v", err)
	}
	if duplicate || message.PeerLocalID == 0 {
		t.Fatalf("GIF source message = %+v, duplicate=%v", message, duplicate)
	}

	ctx, tx, q, at := beginRetentionCutoffTx(t, s)
	for _, tc := range []struct {
		name     string
		delta    time.Duration
		wantRows int64
	}{
		{name: "one microsecond before", delta: -time.Microsecond},
		{name: "at equality"},
		{name: "one microsecond after", delta: time.Microsecond, wantRows: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tx.Exec(ctx, `DELETE FROM saved_gifs WHERE owner_id = $1 AND file_id = $2`, viewer.ID, file.ID); err != nil {
				t.Fatalf("clear saved GIF fixture: %v", err)
			}
			expiresAt := at.Add(tc.delta)
			if _, err := tx.Exec(ctx, `UPDATE messages SET expires_at = $1 WHERE owner_id = $2 AND local_id = $3`,
				retentionCutoffTimestamp(s, expiresAt), viewer.ID, message.PeerLocalID,
			); err != nil {
				t.Fatalf("set message expiry: %v", err)
			}
			rows, err := insertSavedGIFAtForTest(ctx, q, db.InsertSavedGIFParams{
				OwnerID: viewer.ID, ID: file.ID, AccessHash: file.AccessHash,
			}, at)
			if err != nil {
				t.Fatalf("insert saved GIF: %v", err)
			}
			if rows != tc.wantRows {
				t.Fatalf("inserted rows = %d, want %d", rows, tc.wantRows)
			}
		})
	}
}

func TestInsertSavedGIFUsesTransactionStartForChannelBansInBothDialects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRetentionCutoffTestStore(t)
	uploader, err := s.CreateUser(ctx, "+15550001309")
	if err != nil {
		t.Fatalf("create uploader: %v", err)
	}
	viewer, err := s.CreateUser(ctx, "+15550001310")
	if err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	file, err := s.AllocateFile(ctx, uploader.ID, 17, "video/mp4", "channel-ban-cutoff.mp4", 1<<30)
	if err != nil {
		t.Fatalf("allocate file: %v", err)
	}
	if s.isSQLite() {
		if _, err := s.pool.Exec(ctx, `UPDATE files SET subtype_rights = $1 WHERE id = $2`, `["send_gifs"]`, file.ID); err != nil {
			t.Fatalf("set GIF rights: %v", err)
		}
	} else if _, err := s.pool.Exec(ctx, `UPDATE files SET subtype_rights = ARRAY['send_gifs']::text[] WHERE id = $1`, file.ID); err != nil {
		t.Fatalf("set GIF rights: %v", err)
	}
	if err := s.MarkFileStored(ctx, file.ID); err != nil {
		t.Fatalf("mark file stored: %v", err)
	}
	channelID, err := randomChannelID()
	if err != nil {
		t.Fatalf("allocate channel ID: %v", err)
	}
	for _, query := range []struct {
		name string
		sql  string
		args []any
	}{
		{name: "channel", sql: `INSERT INTO channels (id, title, creator_id) VALUES ($1, 'saved GIF transaction clock', $2)`, args: []any{channelID, uploader.ID}},
		{name: "channel state", sql: `INSERT INTO channel_state (channel_id) VALUES ($1)`, args: []any{channelID}},
		{name: "viewer participant", sql: `INSERT INTO channel_participants (channel_id, user_id, role, join_pts, available_min_id) VALUES ($1, $2, 0, 0, 0)`, args: []any{channelID, viewer.ID}},
		{name: "channel message", sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id) VALUES ($1, 1, $2, 'saved GIF source', $3)`, args: []any{channelID, uploader.ID, file.ID}},
	} {
		if _, err := s.pool.Exec(ctx, query.sql, query.args...); err != nil {
			t.Fatalf("seed %s: %v", query.name, err)
		}
	}

	ctx, tx, q, statementNow := beginRetentionCutoffTx(t, s)
	var transactionNow time.Time
	if sqliteTx, ok := tx.(*sqlitePoolTx); ok {
		transactionMicros, valid := sqliteTx.TransactionStartedAtUnixMicros()
		if !valid {
			t.Fatal("SQLite writer transaction has no start clock")
		}
		transactionNow = time.UnixMicro(transactionMicros).UTC()
	} else {
		transactionNow = statementNow
	}
	for _, tc := range []struct {
		name     string
		delta    time.Duration
		wantRows int64
	}{
		{name: "ban ended one microsecond before transaction start", delta: -time.Microsecond, wantRows: 1},
		{name: "ban ended at transaction start", wantRows: 1},
		{name: "ban ends one microsecond after transaction start", delta: time.Microsecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			banUntil := transactionNow.Add(tc.delta)
			if _, err := tx.Exec(ctx, `UPDATE channel_participants SET banned_until = $1 WHERE channel_id = $2 AND user_id = $3`,
				retentionCutoffTimestamp(s, banUntil), channelID, viewer.ID,
			); err != nil {
				t.Fatalf("set channel ban cutoff: %v", err)
			}
			rows, err := insertSavedGIFAtForTest(ctx, q, db.InsertSavedGIFParams{
				OwnerID: viewer.ID, ID: file.ID, AccessHash: file.AccessHash,
			}, transactionNow)
			if err != nil {
				t.Fatalf("insert saved GIF at transaction-start cutoff: %v", err)
			}
			if rows != tc.wantRows {
				t.Fatalf("inserted %d saved GIF rows with ban ending %s; want %d at transaction start %s",
					rows, banUntil, tc.wantRows, transactionNow)
			}
		})
	}
	for _, tc := range []struct {
		name     string
		delta    time.Duration
		wantRows int64
	}{
		{name: "channel post expires one microsecond before statement time", delta: -time.Microsecond},
		{name: "channel post expires at statement time"},
		{name: "channel post expires one microsecond after statement time", delta: time.Microsecond, wantRows: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tx.Exec(ctx, `UPDATE channel_participants SET banned_until = NULL, available_min_id = 0 WHERE channel_id = $1 AND user_id = $2`,
				channelID, viewer.ID,
			); err != nil {
				t.Fatalf("clear channel ban and history floor: %v", err)
			}
			expiresAt := statementNow.Add(tc.delta)
			if _, err := tx.Exec(ctx, `UPDATE channel_messages SET expires_at = $1 WHERE channel_id = $2 AND local_id = 1`,
				retentionCutoffTimestamp(s, expiresAt), channelID,
			); err != nil {
				t.Fatalf("set channel post expiry: %v", err)
			}
			if _, err := tx.Exec(ctx, `DELETE FROM saved_gifs WHERE owner_id = $1 AND file_id = $2`, viewer.ID, file.ID); err != nil {
				t.Fatalf("clear saved GIF before channel expiry case: %v", err)
			}
			rows, err := insertSavedGIFAtForTest(ctx, q, db.InsertSavedGIFParams{
				OwnerID: viewer.ID, ID: file.ID, AccessHash: file.AccessHash,
			}, statementNow)
			if err != nil {
				t.Fatalf("insert saved GIF at statement-time expiry cutoff: %v", err)
			}
			if rows != tc.wantRows {
				t.Fatalf("inserted %d saved GIF rows with channel expiry %s around statement time %s; want %d",
					rows, expiresAt, statementNow, tc.wantRows)
			}
		})
	}
	t.Run("channel post at history floor is refused", func(t *testing.T) {
		if _, err := tx.Exec(ctx, `UPDATE channel_participants SET banned_until = NULL, available_min_id = 1 WHERE channel_id = $1 AND user_id = $2`,
			channelID, viewer.ID,
		); err != nil {
			t.Fatalf("set channel post at history floor: %v", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE channel_messages SET expires_at = NULL WHERE channel_id = $1 AND local_id = 1`, channelID); err != nil {
			t.Fatalf("clear channel post expiry: %v", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM saved_gifs WHERE owner_id = $1 AND file_id = $2`, viewer.ID, file.ID); err != nil {
			t.Fatalf("clear saved GIF before history-floor case: %v", err)
		}
		rows, err := insertSavedGIFAtForTest(ctx, q, db.InsertSavedGIFParams{
			OwnerID: viewer.ID, ID: file.ID, AccessHash: file.AccessHash,
		}, statementNow)
		if err != nil {
			t.Fatalf("insert saved GIF from channel post at history floor: %v", err)
		}
		if rows != 0 {
			t.Fatalf("inserted %d saved GIF rows from post at local_id = available_min_id, want 0", rows)
		}
	})
}

func TestSweepExpiredAuthorizationBatchUsesStrictCutoffInBothDialects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRetentionCutoffTestStore(t)
	owner, err := s.CreateUser(ctx, "+15550001311")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	const ttlDays = 7
	if _, err := s.pool.Exec(ctx, `UPDATE users SET authorization_ttl_days = $1 WHERE id = $2`, ttlDays, owner.ID); err != nil {
		t.Fatalf("set authorization TTL: %v", err)
	}
	ids := []int64{0x661101, 0x661102, 0x661103}
	for _, id := range ids {
		if err := s.SaveAuthKey(ctx, id, []byte("authorization cutoff key")); err != nil {
			t.Fatalf("save auth key %d: %v", id, err)
		}
		if err := s.BindAuthKeyUser(ctx, id, owner.ID); err != nil {
			t.Fatalf("bind auth key %d: %v", id, err)
		}
	}

	ctx, tx, q, at := beginRetentionCutoffTx(t, s)
	ttl := time.Duration(ttlDays) * 24 * time.Hour
	for i, delta := range []time.Duration{-time.Microsecond, 0, time.Microsecond} {
		if _, err := tx.Exec(ctx, `UPDATE auth_keys SET last_seen_at = $1 WHERE id = $2`,
			retentionCutoffTimestamp(s, at.Add(-ttl).Add(delta)), ids[i],
		); err != nil {
			t.Fatalf("set auth-key cutoff fixture %d: %v", i, err)
		}
	}
	revoked, err := sweepExpiredAuthorizationBatchAtForTest(ctx, q, 10, at)
	if err != nil {
		t.Fatalf("sweep expired authorizations: %v", err)
	}
	if len(revoked) != 1 || revoked[0].ID != ids[0] || revoked[0].UserID == nil || *revoked[0].UserID != owner.ID {
		t.Fatalf("revoked keys = %+v, want only the key one microsecond past the strict cutoff", revoked)
	}
}

func TestSweepExpiredAuthorizationBatchRespectsBatchLimitInBothDialects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRetentionCutoffTestStore(t)
	owner, err := s.CreateUser(ctx, "+15550001327")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	const ttlDays = 7
	if _, err := s.pool.Exec(ctx, `UPDATE users SET authorization_ttl_days = $1 WHERE id = $2`, ttlDays, owner.ID); err != nil {
		t.Fatalf("set authorization TTL: %v", err)
	}
	ids := []int64{0x661110, 0x661111}
	for _, id := range ids {
		if err := s.SaveAuthKey(ctx, id, []byte("authorization batch cutoff key")); err != nil {
			t.Fatalf("save auth key %d: %v", id, err)
		}
		if err := s.BindAuthKeyUser(ctx, id, owner.ID); err != nil {
			t.Fatalf("bind auth key %d: %v", id, err)
		}
	}

	ctx, tx, q, at := beginRetentionCutoffTx(t, s)
	lastSeenAt := retentionCutoffTimestamp(s, at.Add(-time.Duration(ttlDays)*24*time.Hour-time.Microsecond))
	for _, id := range ids {
		if _, err := tx.Exec(ctx, `UPDATE auth_keys SET last_seen_at = $1 WHERE id = $2`, lastSeenAt, id); err != nil {
			t.Fatalf("set expired auth-key fixture %d: %v", id, err)
		}
	}

	for call, wantID := range ids {
		revoked, err := sweepExpiredAuthorizationBatchAtForTest(ctx, q, 1, at)
		if err != nil {
			t.Fatalf("sweep expired authorizations call %d: %v", call+1, err)
		}
		if len(revoked) != 1 || revoked[0].ID != wantID || revoked[0].UserID == nil || *revoked[0].UserID != owner.ID {
			t.Fatalf("sweep call %d revoked %+v, want only auth key %d for owner %d", call+1, revoked, wantID, owner.ID)
		}
	}

	revoked, err := sweepExpiredAuthorizationBatchAtForTest(ctx, q, 1, at)
	if err != nil {
		t.Fatalf("sweep expired authorizations after eligible rows are gone: %v", err)
	}
	if len(revoked) != 0 {
		t.Fatalf("third sweep revoked %+v, want no rows", revoked)
	}
}

func TestSweepExpiredAuthorizationBatchUsesTransactionStartClockInBothDialects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRetentionCutoffTestStore(t)
	owner, err := s.CreateUser(ctx, "+15550001319")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	const (
		authKeyID = int64(0x661109)
		ttlDays   = 7
	)
	if _, err := s.pool.Exec(ctx, `UPDATE users SET authorization_ttl_days = $1 WHERE id = $2`, ttlDays, owner.ID); err != nil {
		t.Fatalf("set authorization TTL: %v", err)
	}
	if err := s.SaveAuthKey(ctx, authKeyID, []byte("authorization transaction clock key")); err != nil {
		t.Fatalf("save auth key: %v", err)
	}
	if err := s.BindAuthKeyUser(ctx, authKeyID, owner.ID); err != nil {
		t.Fatalf("bind auth key: %v", err)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin authorization sweep transaction: %v", err)
	}
	t.Cleanup(func() {
		if err := tx.Rollback(ctx); err != nil {
			t.Errorf("rollback authorization sweep transaction: %v", err)
		}
	})
	var transactionNow time.Time
	if err := tx.QueryRow(ctx, `SELECT transaction_timestamp()`).Scan(&transactionNow); err != nil {
		t.Fatalf("read transaction clock: %v", err)
	}
	lastSeenAt := transactionNow.Add(-time.Duration(ttlDays) * 24 * time.Hour)
	if _, err := tx.Exec(ctx, `UPDATE auth_keys SET last_seen_at = $1 WHERE id = $2`,
		retentionCutoffTimestamp(s, lastSeenAt), authKeyID,
	); err != nil {
		t.Fatalf("set auth-key transaction-boundary fixture: %v", err)
	}

	// Keep the transaction open long enough that a statement clock crosses the
	// strict TTL boundary while the transaction clock remains at equality.
	time.Sleep(100 * time.Millisecond)
	revoked, err := s.queriesForDBTX(tx).SweepExpiredAuthorizationBatch(ctx, 10)
	if err != nil {
		t.Fatalf("sweep expired authorizations: %v", err)
	}
	for _, row := range revoked {
		if row.ID == authKeyID {
			t.Fatalf("transaction-boundary auth key was revoked at transaction clock %s: %+v", transactionNow, revoked)
		}
	}
	var userID sql.NullInt64
	if err := tx.QueryRow(ctx, `SELECT user_id FROM auth_keys WHERE id = $1`, authKeyID).Scan(&userID); err != nil {
		t.Fatalf("read auth-key binding after sweep: %v", err)
	}
	if !userID.Valid || userID.Int64 != owner.ID {
		t.Fatalf("auth-key user_id after transaction-boundary sweep = %+v, want %d", userID, owner.ID)
	}
}

func TestSweepNeverBoundAuthKeyBatchUsesStrictCutoffsInBothDialects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRetentionCutoffTestStore(t)
	owner, err := s.CreateUser(ctx, "+15550001321")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	const (
		idleWindow      = 24 * time.Hour
		maxAge          = 72 * time.Hour
		pendingLifetime = time.Hour
	)
	fixtures := []struct {
		id           int64
		seen         time.Duration
		created      time.Duration
		pending      bool
		pendingDelta time.Duration
	}{
		{id: 0x662101, seen: idleWindow + time.Microsecond},
		{id: 0x662102, seen: idleWindow},
		{id: 0x662103, seen: idleWindow - time.Microsecond},
		{id: 0x662104, created: maxAge + time.Microsecond},
		{id: 0x662105, created: maxAge},
		{id: 0x662106, created: maxAge - time.Microsecond},
		{id: 0x662107, seen: idleWindow + time.Microsecond, pending: true, pendingDelta: time.Microsecond},
		{id: 0x662108, seen: idleWindow + time.Microsecond, pending: true},
		{id: 0x662109, seen: idleWindow + time.Microsecond, pending: true, pendingDelta: -time.Microsecond},
	}
	for _, fixture := range fixtures {
		if err := s.SaveAuthKey(ctx, fixture.id, []byte("never-bound cutoff key")); err != nil {
			t.Fatalf("save never-bound key %d: %v", fixture.id, err)
		}
	}

	ctx, tx, q, at := beginRetentionCutoffTx(t, s)
	for _, fixture := range fixtures {
		createdAt := at
		if fixture.created != 0 {
			createdAt = at.Add(-fixture.created)
		}
		seenAt := at
		if fixture.seen != 0 {
			seenAt = at.Add(-fixture.seen)
		}
		if !fixture.pending {
			if _, err := tx.Exec(ctx, `UPDATE auth_keys SET created_at = $1, last_seen_at = $2 WHERE id = $3`,
				retentionCutoffTimestamp(s, createdAt), retentionCutoffTimestamp(s, seenAt), fixture.id,
			); err != nil {
				t.Fatalf("set never-bound key %d timestamps: %v", fixture.id, err)
			}
			continue
		}
		pendingStartedAt := at.Add(-pendingLifetime).Add(fixture.pendingDelta)
		if _, err := tx.Exec(ctx, `UPDATE auth_keys SET created_at = $1, last_seen_at = $2, pending_user_id = $3, pending_started_at = $4 WHERE id = $5`,
			retentionCutoffTimestamp(s, createdAt), retentionCutoffTimestamp(s, seenAt), owner.ID,
			retentionCutoffTimestamp(s, pendingStartedAt), fixture.id,
		); err != nil {
			t.Fatalf("set pending key %d timestamps: %v", fixture.id, err)
		}
	}

	batch := db.SweepNeverBoundAuthKeyBatchParams{
		IdleWindowMicros: int64(idleWindow / time.Microsecond), MaxAgeMicros: int64(maxAge / time.Microsecond),
		PendingLifetimeMicros: int64(pendingLifetime / time.Microsecond), Batch: 1,
	}
	orderedExpired := []int64{0x662101, 0x662108, 0x662109, 0x662104}
	for call, wantExpired := range orderedExpired {
		deleted, err := sweepNeverBoundAuthKeyBatchAtForTest(ctx, q, batch, at)
		if err != nil || deleted != int64(batch.Batch) {
			t.Fatalf("never-bound sweep call %d deleted %d rows, err %v; want batch %d", call+1, deleted, err, batch.Batch)
		}
		for i, id := range orderedExpired {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM auth_keys WHERE id = $1)`, id).Scan(&exists); err != nil {
				t.Fatalf("check never-bound key %d after sweep call %d: %v", id, call+1, err)
			}
			wantExists := i > call
			if exists != wantExists {
				t.Fatalf("never-bound key %d exists after sweep call %d = %v, want %v (next expected removal %d)",
					id, call+1, exists, wantExists, wantExpired)
			}
		}
	}
	deleted, err := sweepNeverBoundAuthKeyBatchAtForTest(ctx, q, batch, at)
	if err != nil || deleted != 0 {
		t.Fatalf("never-bound sweep after eligible rows are gone deleted %d rows, err %v; want 0", deleted, err)
	}
	for _, fixture := range []struct {
		id     int64
		exists bool
	}{
		{id: 0x662102, exists: true},
		{id: 0x662103, exists: true},
		{id: 0x662105, exists: true},
		{id: 0x662106, exists: true},
		{id: 0x662107, exists: true},
	} {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM auth_keys WHERE id = $1)`, fixture.id).Scan(&exists); err != nil {
			t.Fatalf("check never-bound key %d: %v", fixture.id, err)
		}
		if exists != fixture.exists {
			t.Errorf("never-bound key %d exists = %v, want %v", fixture.id, exists, fixture.exists)
		}
	}
	for _, id := range []int64{0x662101, 0x662104, 0x662108, 0x662109} {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM auth_keys WHERE id = $1)`, id).Scan(&exists); err != nil {
			t.Fatalf("check deleted never-bound key %d: %v", id, err)
		}
		if exists {
			t.Errorf("expired never-bound key %d remains", id)
		}
	}
}
