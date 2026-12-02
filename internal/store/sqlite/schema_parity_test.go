//nolint:testpackage // In-package parity checks need read pools and the internal migrator.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
)

type columnShape struct {
	class    string
	nullable bool
}

type indexShape struct {
	table   string
	name    string
	method  string
	unique  bool
	partial bool
	primary bool
	columns []string
}

type foreignKeyShape struct {
	table      string
	columns    []string
	reference  string
	refColumns []string
	onUpdate   string
	onDelete   string
}

type schemaShape struct {
	tables      map[string]map[string]columnShape
	primaryKeys map[string][]string
	indexes     []indexShape
	foreignKeys []foreignKeyShape
}

// SQLite does not provide equivalent access methods for these PostgreSQL indexes.
// The reason for each omission is part of the schema parity contract.
var postgresOnlyIndexes = map[string]string{
	"channel_messages_channel_custom_emoji_document_ids_gin_idx":      "GIN custom-emoji array search; search query port is deferred",
	"channel_messages_message_tsv_idx":                                "GIN tsvector search; FTS5/query port is deferred",
	"channel_messages_visible_channels_custom_emoji_gist_idx":         "GiST trigram search; search query port is deferred",
	"channel_poll_messages_channel_custom_emoji_document_ids_gin_idx": "GIN custom-emoji array search; search query port is deferred",
	"channels_public_title_tsv_idx":                                   "GIN tsvector search; FTS5/query port is deferred",
	"messages_message_tsv_idx":                                        "GIN tsvector search; FTS5/query port is deferred",
	"messages_owner_custom_emoji_document_ids_gin_idx":                "GIN custom-emoji array search; search query port is deferred",
	"poll_message_copies_owner_custom_emoji_document_ids_gin_idx":     "GIN custom-emoji array search; search query port is deferred",
	"user_created_sticker_sets_live_short_name_literal_trgm_idx":      "GIN trigram search; search query port is deferred",
	"user_created_sticker_sets_live_short_name_trgm_idx":              "GIN trigram search; search query port is deferred",
	"user_created_sticker_sets_live_title_literal_trgm_idx":           "GIN trigram search; search query port is deferred",
	"user_created_sticker_sets_live_title_trgm_idx":                   "GIN trigram search; search query port is deferred",
	"users_name_tsv_idx":                                              "GIN tsvector search; FTS5/query port is deferred",
}

func TestEmbeddedSQLiteSchemaMatchesPostgres(t *testing.T) {
	ctx := context.Background()
	postgres, err := pgx.Connect(ctx, pgtest.DSN(t))
	if err != nil {
		t.Fatalf("connect to migrated Postgres schema: %v", err)
	}
	t.Cleanup(func() {
		if err := postgres.Close(ctx); err != nil {
			t.Errorf("close Postgres schema connection: %v", err)
		}
	})

	sqliteDB, err := Open(filepath.Join(t.TempDir(), "schema.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open embedded SQLite schema: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteDB.Close(); err != nil {
			t.Errorf("close SQLite schema database: %v", err)
		}
	})

	differences := compareSchemaShapes(readPostgresSchema(t, ctx, postgres), readSQLiteSchema(t, ctx, sqliteDB.reader))
	if len(differences) != 0 {
		t.Fatalf("SQLite schema differs from Postgres:\n - %s", strings.Join(differences, "\n - "))
	}
}

func TestPostgresMigrationsAfterSQLiteCutoffHaveSQLiteCoverage(t *testing.T) {
	const cutoff uint64 = 20261127000002

	postgresDir := filepath.Join("..", "..", "..", "migrations")
	sqliteDir := "migrations_sqlite"
	sqliteEntries, err := os.ReadDir(sqliteDir)
	if err != nil {
		t.Fatalf("read SQLite migrations: %v", err)
	}
	sqliteVersions := make(map[uint64]bool, len(sqliteEntries))
	for _, entry := range sqliteEntries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".sql" {
			continue
		}
		version, _, ok := strings.Cut(strings.TrimSuffix(entry.Name(), ".sql"), "_")
		if !ok {
			t.Fatalf("SQLite migration %q has no numeric version prefix", entry.Name())
		}
		order, err := strconv.ParseUint(version, 10, 64)
		if err != nil {
			t.Fatalf("parse SQLite migration %q version: %v", entry.Name(), err)
		}
		sqliteVersions[order] = true
	}

	postgresEntries, err := os.ReadDir(postgresDir)
	if err != nil {
		t.Fatalf("read Postgres migrations: %v", err)
	}
	baselineName := "20261127000002_baseline.sql"
	baseline, err := os.ReadFile(filepath.Join(sqliteDir, baselineName))
	if err != nil {
		t.Fatalf("read SQLite baseline: %v", err)
	}
	baselineFS := fstest.MapFS{baselineName: &fstest.MapFile{Data: baseline}}
	for _, entry := range postgresEntries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".sql" {
			continue
		}
		version, _, ok := strings.Cut(strings.TrimSuffix(entry.Name(), ".sql"), "_")
		if !ok {
			t.Fatalf("Postgres migration %q has no numeric version prefix", entry.Name())
		}
		order, err := strconv.ParseUint(version, 10, 64)
		if err != nil {
			t.Fatalf("parse Postgres migration %q version: %v", entry.Name(), err)
		}
		if order <= cutoff || sqliteVersions[order] {
			continue
		}
		contents, err := os.ReadFile(filepath.Join(postgresDir, entry.Name()))
		if err != nil {
			t.Fatalf("read Postgres migration %q: %v", entry.Name(), err)
		}
		db, err := openWithMigrations(context.Background(), filepath.Join(t.TempDir(), "migration-"+version+".db"), testKey(), Options{}, baselineFS)
		if err != nil {
			t.Fatalf("open SQLite baseline for Postgres migration %s: %v", version, err)
		}
		_, applyErr := db.ExecContext(context.Background(), string(contents))
		closeErr := db.Close()
		if applyErr != nil || closeErr != nil {
			t.Fatalf("Postgres migration %s is not SQLite-compatible and needs migrations_sqlite/%s_*.sql: %v", version, version, errors.Join(applyErr, closeErr))
		}
	}
}

func TestSQLiteTimestampsRoundTripAsUnixMicroseconds(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "timestamps.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	if _, err := db.ExecContext(ctx, `CREATE TABLE timestamp_probe (id INTEGER PRIMARY KEY, at INTEGER NOT NULL)`); err != nil {
		t.Fatalf("create timestamp probe: %v", err)
	}

	wholeSecond := time.Date(2026, time.December, 2, 1, 2, 3, 0, time.UTC)
	firstFraction := wholeSecond.Add(123456 * time.Microsecond)
	secondFraction := firstFraction.Add(time.Microsecond)
	if _, err := db.ExecContext(ctx, `INSERT INTO timestamp_probe(id, at) VALUES (?, ?)`, 1, secondFraction); err != nil {
		t.Fatalf("insert timestamp %s: %v", secondFraction.Format(time.RFC3339Nano), err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO timestamp_probe(id, at) VALUES (:id, :at)`, sql.Named("id", 2), sql.Named("at", sql.NullTime{Time: wholeSecond, Valid: true})); err != nil {
		t.Fatalf("insert timestamp %s through named NullTime: %v", wholeSecond.Format(time.RFC3339Nano), err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO timestamp_probe(id, at) VALUES (?, ?)`, 3, sql.NullTime{Time: firstFraction, Valid: true}); err != nil {
		t.Fatalf("insert timestamp %s through NullTime: %v", firstFraction.Format(time.RFC3339Nano), err)
	}

	var nonIntegerValues int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM timestamp_probe WHERE typeof(at) <> 'integer'`).Scan(&nonIntegerValues); err != nil {
		t.Fatalf("inspect stored timestamp type: %v", err)
	}
	if nonIntegerValues != 0 {
		t.Fatalf("%d timestamps are not stored as integers", nonIntegerValues)
	}

	rows, err := db.QueryContext(ctx, `SELECT at FROM timestamp_probe ORDER BY at`)
	if err != nil {
		t.Fatalf("read timestamps in order: %v", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close timestamp rows: %v", err)
		}
	}()
	want := []time.Time{wholeSecond, firstFraction, secondFraction}
	for i, expected := range want {
		if !rows.Next() {
			t.Fatalf("timestamp row %d missing: %v", i, rows.Err())
		}
		var got time.Time
		if err := rows.Scan(&got); err != nil {
			t.Fatalf("scan timestamp row %d: %v", i, err)
		}
		if !got.Equal(expected) {
			t.Errorf("timestamp row %d = %s, want %s", i, got.Format(time.RFC3339Nano), expected.Format(time.RFC3339Nano))
		}
	}
	if rows.Next() {
		t.Fatal("unexpected extra timestamp row")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate timestamps: %v", err)
	}
}

func TestSQLiteBaselineMaintainsCoreTriggerInvariants(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "invariants.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	if _, err := db.ExecContext(ctx, `INSERT INTO server_administration(singleton_id, election_closed) VALUES (1, 1)`); err != nil {
		t.Fatalf("close server administration election: %v", err)
	}
	for _, user := range []struct {
		id   int64
		kind string
	}{{1, "human"}, {2, "bot"}, {3, "bot"}, {4, "bot"}} {
		if _, err := db.ExecContext(ctx, `INSERT INTO users(id, kind) VALUES (?, ?)`, user.id, user.kind); err != nil {
			t.Fatalf("insert %s user %d: %v", user.kind, user.id, err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE users SET kind='human' WHERE id=1`); err == nil {
		t.Fatal("users_kind_immutable allowed a user kind update")
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO auth_keys(id, key_value, user_id) VALUES (1, ?, 1)`, make([]byte, 256)); err != nil {
		t.Fatalf("insert bound auth key: %v", err)
	}
	var everBound int64
	if err := db.QueryRowContext(ctx, `SELECT ever_bound_at FROM auth_keys WHERE id=1`).Scan(&everBound); err != nil || everBound <= 0 {
		t.Fatalf("auth key ever_bound_at = %d, err=%v; want a positive Unix-microsecond timestamp", everBound, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO files(id, uploader_id, access_hash, size, mime_type, file_name) VALUES (10, 1, 1, 3, 'image/jpeg', 'trigger.jpg')`); err != nil {
		t.Fatalf("insert derivative parent file: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO photo_derivatives(file_id, stripped) VALUES (10, ?)`, []byte{1, 20, 20}); err != nil {
		t.Fatalf("insert photo derivative: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE photo_derivatives SET stripped=? WHERE file_id=10`, []byte{1, 21, 21}); err == nil {
		t.Fatal("photo derivative update succeeded")
	}
	if _, err := db.ExecContext(ctx, `UPDATE files SET stored=1 WHERE id=10`); err != nil {
		t.Fatalf("publish derivative parent file: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM photo_derivatives WHERE file_id=10`); err == nil {
		t.Fatal("published photo derivative delete succeeded")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO profile_upload_receipt(user_id, client_file_id, file_id, state, request_size, part_count, payload_digest, media_mode) VALUES (1, 10, 10, 0, 0, 0, ?, 'photo')`, make([]byte, 32)); err != nil {
		t.Fatalf("insert profile upload receipt: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM files WHERE id=10`); err != nil {
		t.Fatalf("delete derivative parent file: %v", err)
	}
	var receiptFileID sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT file_id FROM profile_upload_receipt WHERE user_id=1 AND client_file_id=10`).Scan(&receiptFileID); err != nil || receiptFileID.Valid {
		t.Fatalf("profile receipt file_id after parent deletion = %#v, err=%v; want NULL", receiptFileID, err)
	}
	receiptCompletedAt := time.Date(2026, 12, 2, 1, 2, 3, 0, time.UTC)
	if _, err := db.ExecContext(ctx, `INSERT INTO message_delete_receipts(
		owner_id, auth_key_id, session_id, msg_id, method, id_space, revoke, target_ids,
		pts, pts_count, receipt_key, state, local_completed_at, retain_until
	) VALUES (1, ?, 1, 1, 'messages.deleteMessages', 'owner_message', 0, '[1,2]', 0, 0, ?, 'local_no_change', ?, ?)`,
		make([]byte, 8), append([]byte{1}, make([]byte, 15)...), receiptCompletedAt, receiptCompletedAt.Add(100*24*time.Hour)); err != nil {
		t.Fatalf("insert terminal message-delete receipt: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE message_delete_receipts SET local_completed_at=? WHERE owner_id=1 AND session_id=1 AND msg_id=1`, receiptCompletedAt.Add(time.Second)); err == nil {
		t.Fatal("local no-change receipt completion anchor changed")
	}
	if _, err := db.ExecContext(ctx, `UPDATE message_delete_receipts SET retain_until=? WHERE owner_id=1 AND session_id=1 AND msg_id=1`, receiptCompletedAt.Add(99*24*time.Hour)); err == nil {
		t.Fatal("terminal receipt retention deadline decreased")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO message_delete_receipts(
		owner_id, auth_key_id, session_id, msg_id, method, id_space, revoke, target_ids,
		pts, pts_count, receipt_key, state, local_completed_at, retain_until
	) VALUES (1, ?, 1, 2, 'messages.deleteMessages', 'owner_message', 0, '[2,1]', 0, 0, ?, 'local_no_change', ?, ?)`,
		[]byte{1, 0, 0, 0, 0, 0, 0, 0}, append([]byte{2}, make([]byte, 15)...), receiptCompletedAt, receiptCompletedAt.Add(100*24*time.Hour)); err == nil {
		t.Fatal("unnormalized message-delete receipt target IDs were accepted")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO admin_sticker_set_events(id, action, set_id, set_title, set_short_name, reason, session_fingerprint) VALUES (1, 'takedown', 10, 'title', 'short', 'reason', ?)`, make([]byte, 32)); err != nil {
		t.Fatalf("insert admin sticker-set audit event: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE admin_sticker_set_events SET reason='changed' WHERE id=1`); err == nil {
		t.Fatal("admin sticker-set audit event update succeeded")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM admin_sticker_set_events WHERE id=1`); err == nil {
		t.Fatal("admin sticker-set audit event delete succeeded")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO chats(id, title, creator_id) VALUES (20, 'archive probe', 1)`); err != nil {
		t.Fatalf("insert chat for removal archive: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO chat_removal_events(owner_id, chat_id, version) VALUES (1, 20, 1)`); err != nil {
		t.Fatalf("insert chat removal event: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO chat_removal_client_state(owner_id, chat_id, auth_key_id, delivered_at, difference_state_pts, difference_state_qts, difference_state_date, resume_date) VALUES (1, 20, 1, ?, 2, 3, 4, 5)`, receiptCompletedAt); err != nil {
		t.Fatalf("insert chat removal client state: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE chat_removal_client_state SET difference_state_date=6 WHERE owner_id=1 AND chat_id=20 AND auth_key_id=1`); err != nil {
		t.Fatalf("advance chat removal client state: %v", err)
	}
	var archivedDate, archivedResume int64
	if err := db.QueryRowContext(ctx, `SELECT difference_state_date, resume_date FROM chat_removal_client_state_history WHERE owner_id=1 AND chat_id=20 AND auth_key_id=1`).Scan(&archivedDate, &archivedResume); err != nil || archivedDate != 4 || archivedResume != 5 {
		t.Fatalf("archived chat removal state = %d/%d, err=%v; want 4/5", archivedDate, archivedResume, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO polls(id, creator_id, source_local_id, question) VALUES (20, 1, 1, 'question')`); err != nil {
		t.Fatalf("insert poll for deleted message: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO messages(owner_id, local_id, peer_id, from_id, message, out) VALUES (1, 20, 2, 1, 'poll copy', 1)`); err != nil {
		t.Fatalf("insert poll copy message: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO poll_message_copies(owner_id, local_id, poll_id) VALUES (1, 20, 20)`); err != nil {
		t.Fatalf("insert poll message copy: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE messages SET deleted=1 WHERE owner_id=1 AND local_id=20`); err != nil {
		t.Fatalf("delete poll copy message: %v", err)
	}
	var remainingCopies, remainingPolls int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM poll_message_copies WHERE poll_id=20`).Scan(&remainingCopies); err != nil {
		t.Fatalf("count poll message copies after message delete: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM polls WHERE id=20`).Scan(&remainingPolls); err != nil {
		t.Fatalf("count orphan poll after message delete: %v", err)
	}
	if remainingCopies != 0 || remainingPolls != 0 {
		t.Fatalf("deleted poll copy leaves %d copies and %d polls, want 0/0", remainingCopies, remainingPolls)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO channels(id, title, creator_id) VALUES (10, 'trigger probe', 1)`); err != nil {
		t.Fatalf("insert channel: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO channel_state(channel_id, next_local_id) VALUES (10, 7)`); err != nil {
		t.Fatalf("insert channel state: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO channel_participants(channel_id, user_id) VALUES (10, 2)`); err != nil {
		t.Fatalf("insert channel participant: %v", err)
	}
	var participantCount, readMaxID int64
	if err := db.QueryRowContext(ctx, `SELECT participant_count FROM channel_participant_counts WHERE channel_id=10`).Scan(&participantCount); err != nil {
		t.Fatalf("read channel participant count: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT read_max_id FROM channel_read_state WHERE channel_id=10 AND user_id=2`).Scan(&readMaxID); err != nil {
		t.Fatalf("read initialized channel read state: %v", err)
	}
	if participantCount != 1 || readMaxID != 6 {
		t.Fatalf("channel count/read marker = %d/%d, want 1/6", participantCount, readMaxID)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM channel_participants WHERE channel_id=10 AND user_id=2`); err != nil {
		t.Fatalf("delete channel participant: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT participant_count FROM channel_participant_counts WHERE channel_id=10`).Scan(&participantCount); err != nil || participantCount != 0 {
		t.Fatalf("channel participant count after delete = %d, err=%v; want 0", participantCount, err)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO dialogs(owner_id, peer_id, top_message, unread_count) VALUES (1, 99, 1, 3)`); err != nil {
		t.Fatalf("insert dialog: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE dialogs SET unread_count=5 WHERE owner_id=1 AND peer_id=99`); err != nil {
		t.Fatalf("update dialog unread count: %v", err)
	}
	var dialogCount, unreadTotal int64
	if err := db.QueryRowContext(ctx, `SELECT dialog_count, dialog_unread_total FROM owner_dialog_counts WHERE owner_id=1`).Scan(&dialogCount, &unreadTotal); err != nil {
		t.Fatalf("read owner dialog counts: %v", err)
	}
	if dialogCount != 1 || unreadTotal != 5 {
		t.Fatalf("owner dialog totals = %d/%d, want 1/5", dialogCount, unreadTotal)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM dialogs WHERE owner_id=1 AND peer_id=99`); err != nil {
		t.Fatalf("delete dialog: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT dialog_count, dialog_unread_total FROM owner_dialog_counts WHERE owner_id=1`).Scan(&dialogCount, &unreadTotal); err != nil || dialogCount != 0 || unreadTotal != 0 {
		t.Fatalf("owner dialog totals after delete = %d/%d, err=%v; want 0/0", dialogCount, unreadTotal, err)
	}

	ttlAt := time.Date(2026, 12, 2, 1, 2, 3, 123456000, time.UTC)
	if _, err := db.ExecContext(ctx, `INSERT INTO user_dialog_history_ttls(user_low_id, user_high_id, ttl_period) VALUES (3, 4, 86400)`); err != nil {
		t.Fatalf("insert history TTL: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO messages(owner_id, local_id, peer_id, from_id, date, message, out) VALUES (3, 1, 4, 3, ?, 'ttl probe', 0)`, ttlAt); err != nil {
		t.Fatalf("insert TTL message: %v", err)
	}
	var ttlPeriod int
	var expiresAt time.Time
	if err := db.QueryRowContext(ctx, `SELECT ttl_period, expires_at FROM messages WHERE owner_id=3 AND local_id=1`).Scan(&ttlPeriod, &expiresAt); err != nil {
		t.Fatalf("read TTL message: %v", err)
	}
	if ttlPeriod != 86400 || !expiresAt.Equal(ttlAt.Add(24*time.Hour)) {
		t.Fatalf("TTL message = %d/%s, want 86400/%s", ttlPeriod, expiresAt.Format(time.RFC3339Nano), ttlAt.Add(24*time.Hour).Format(time.RFC3339Nano))
	}
}

func TestSQLiteServerAdministrationConstraintIsDeferred(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "election-closed.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin first-user transaction: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO server_administration(singleton_id, election_closed) VALUES (1, 0)`); err != nil {
		t.Fatalf("open administrator election: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO users(id, kind) VALUES (1, 'human')`); err != nil {
		t.Fatalf("insert first human before closing election: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE server_administration SET election_closed=1 WHERE singleton_id=1`); err != nil {
		t.Fatalf("close election after first human insert: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit transaction after closing election: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close successful election database: %v", err)
	}

	openDB, err := Open(filepath.Join(t.TempDir(), "election-open.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open second SQLite store: %v", err)
	}
	openTx, err := openDB.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin open-election transaction: %v", err)
	}
	if _, err := openTx.ExecContext(ctx, `INSERT INTO server_administration(singleton_id, election_closed) VALUES (1, 0)`); err != nil {
		t.Fatalf("open administrator election: %v", err)
	}
	if _, err := openTx.ExecContext(ctx, `INSERT INTO users(id, kind) VALUES (1, 'human')`); err != nil {
		t.Fatalf("insert human for deferred guard: %v", err)
	}
	if err := openTx.Commit(); err == nil {
		t.Fatal("commit succeeded with a human user and an open administrator election")
	}
	if err := openDB.Close(); err != nil {
		t.Fatalf("close failed election database: %v", err)
	}
}

func TestSQLiteOpenEnforcesMessageSearchPostingCascade(t *testing.T) {
	ctx := context.Background()
	postgres, err := pgx.Connect(ctx, pgtest.DSN(t))
	if err != nil {
		t.Fatalf("connect to Postgres: %v", err)
	}
	t.Cleanup(func() {
		if err := postgres.Close(ctx); err != nil {
			t.Errorf("close Postgres connection: %v", err)
		}
	})

	sqliteDB, err := Open(filepath.Join(t.TempDir(), "cascade.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteDB.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	const ownerID = int64(873421)
	const peerID = int64(873422)
	const message = "foreign key cascade probe"
	const date = "2026-12-02T00:00:00.123456Z"
	if _, err := postgres.Exec(ctx, `INSERT INTO users(id, phone, kind) VALUES ($1, $2, 'bot')`, ownerID, "parity-cascade-owner"); err != nil {
		t.Fatalf("insert Postgres user: %v", err)
	}
	if _, err := postgres.Exec(ctx, `INSERT INTO messages(owner_id, local_id, peer_id, from_id, date, message, out) VALUES ($1, 1, $2, $1, $3, $4, TRUE)`, ownerID, peerID, date, message); err != nil {
		t.Fatalf("insert Postgres message: %v", err)
	}
	if _, err := postgres.Exec(ctx, `INSERT INTO message_search_postings(owner_id, local_id, peer_type, peer_id, lexeme) VALUES ($1, 1, 1, $2, 'zzqvprobeunique')`, ownerID, peerID); err != nil {
		t.Fatalf("insert Postgres search posting: %v", err)
	}

	if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO users(id, phone, kind) VALUES (?, ?, 'bot')`, ownerID, "parity-cascade-owner"); err != nil {
		t.Fatalf("insert SQLite user: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO messages(owner_id, local_id, peer_id, from_id, date, message, out) VALUES (?, 1, ?, ?, ?, ?, TRUE)`, ownerID, peerID, ownerID, time.Date(2026, 12, 2, 0, 0, 0, 123456000, time.UTC), message); err != nil {
		t.Fatalf("insert SQLite message: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO message_search_postings(owner_id, local_id, peer_type, peer_id, lexeme) VALUES (?, 1, 1, ?, 'zzqvprobeunique')`, ownerID, peerID); err != nil {
		t.Fatalf("insert SQLite search posting: %v", err)
	}

	if _, err := postgres.Exec(ctx, `DELETE FROM messages WHERE owner_id = $1 AND local_id = 1`, ownerID); err != nil {
		t.Fatalf("delete Postgres message: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, `DELETE FROM messages WHERE owner_id = ? AND local_id = 1`, ownerID); err != nil {
		t.Fatalf("delete SQLite message through opener: %v", err)
	}

	var postgresCount, sqliteCount int
	if err := postgres.QueryRow(ctx, `SELECT count(*) FROM message_search_postings WHERE owner_id = $1 AND local_id = 1`, ownerID).Scan(&postgresCount); err != nil {
		t.Fatalf("count Postgres search postings: %v", err)
	}
	if err := sqliteDB.QueryRowContext(ctx, `SELECT count(*) FROM message_search_postings WHERE owner_id = ? AND local_id = 1`, ownerID).Scan(&sqliteCount); err != nil {
		t.Fatalf("count SQLite search postings: %v", err)
	}
	if sqliteCount != postgresCount || sqliteCount != 0 {
		t.Fatalf("search postings after parent deletion: SQLite=%d Postgres=%d, want both 0", sqliteCount, postgresCount)
	}
	assertForeignKeysEnabled(t, ctx, sqliteDB)
}

func assertForeignKeysEnabled(t *testing.T, ctx context.Context, db *DB) {
	t.Helper()
	var enabled int
	if err := db.writer.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&enabled); err != nil {
		t.Fatalf("read writer foreign_keys: %v", err)
	}
	if enabled != 1 {
		t.Errorf("writer foreign_keys = %d, want 1", enabled)
	}

	connections := make([]*sql.Conn, 0, readConnections)
	for range readConnections {
		conn, err := db.reader.Conn(ctx)
		if err != nil {
			t.Fatalf("acquire reader connection: %v", err)
		}
		connections = append(connections, conn)
	}
	t.Cleanup(func() {
		for _, conn := range connections {
			if err := conn.Close(); err != nil {
				t.Errorf("close reader connection: %v", err)
			}
		}
	})
	for i, conn := range connections {
		if err := conn.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&enabled); err != nil {
			t.Errorf("read reader connection %d foreign_keys: %v", i, err)
			continue
		}
		if enabled != 1 {
			t.Errorf("reader connection %d foreign_keys = %d, want 1", i, enabled)
		}
	}
}

func readPostgresSchema(t *testing.T, ctx context.Context, conn *pgx.Conn) schemaShape {
	t.Helper()
	schema := schemaShape{tables: make(map[string]map[string]columnShape), primaryKeys: make(map[string][]string)}
	rows, err := conn.Query(ctx, `SELECT table_name FROM information_schema.tables WHERE table_schema='public' AND table_type='BASE TABLE' ORDER BY table_name`)
	if err != nil {
		t.Fatalf("list Postgres tables: %v", err)
	}
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			rows.Close()
			t.Fatalf("scan Postgres table: %v", err)
		}
		schema.tables[table] = make(map[string]columnShape)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate Postgres tables: %v", err)
	}
	rows.Close()

	rows, err = conn.Query(ctx, `SELECT c.table_name,c.column_name,c.data_type,c.udt_name,c.is_nullable FROM information_schema.columns c JOIN information_schema.tables t USING(table_catalog,table_schema,table_name) WHERE c.table_schema='public' AND t.table_type='BASE TABLE' ORDER BY c.table_name,c.ordinal_position`)
	if err != nil {
		t.Fatalf("list Postgres columns: %v", err)
	}
	for rows.Next() {
		var table, name, dataType, udtName, nullable string
		if err := rows.Scan(&table, &name, &dataType, &udtName, &nullable); err != nil {
			rows.Close()
			t.Fatalf("scan Postgres column: %v", err)
		}
		schema.tables[table][name] = columnShape{class: postgresColumnClass(dataType, udtName), nullable: nullable == "YES"}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate Postgres columns: %v", err)
	}
	rows.Close()

	rows, err = conn.Query(ctx, `
		SELECT tbl.relname, idx.relname, am.amname, pi.indisunique, pi.indisprimary,
		       (pi.indpred IS NOT NULL),
		       ARRAY(SELECT COALESCE(att.attname, pg_get_indexdef(pi.indexrelid,key.ordinality::int,true))
	             FROM unnest(pi.indkey) WITH ORDINALITY AS key(attnum,ordinality)
	             LEFT JOIN pg_attribute att ON att.attrelid=pi.indrelid AND att.attnum=key.attnum
	             WHERE key.ordinality<=pi.indnkeyatts ORDER BY key.ordinality)
		FROM pg_index pi JOIN pg_class tbl ON tbl.oid=pi.indrelid
		JOIN pg_namespace ns ON ns.oid=tbl.relnamespace JOIN pg_class idx ON idx.oid=pi.indexrelid
		JOIN pg_am am ON am.oid=idx.relam WHERE ns.nspname='public' ORDER BY tbl.relname,idx.relname`)
	if err != nil {
		t.Fatalf("list Postgres indexes: %v", err)
	}
	for rows.Next() {
		var index indexShape
		if err := rows.Scan(&index.table, &index.name, &index.method, &index.unique, &index.primary, &index.partial, &index.columns); err != nil {
			rows.Close()
			t.Fatalf("scan Postgres index: %v", err)
		}
		for i, column := range index.columns {
			if strings.ContainsAny(column, "() ") {
				index.columns[i] = "<expression>"
			}
		}
		schema.indexes = append(schema.indexes, index)
		if index.primary {
			schema.primaryKeys[index.table] = append([]string(nil), index.columns...)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate Postgres indexes: %v", err)
	}
	rows.Close()

	rows, err = conn.Query(ctx, `
		SELECT source.relname,target.relname,c.confupdtype::text,c.confdeltype::text,
		       ARRAY(SELECT a.attname FROM unnest(c.conkey) WITH ORDINALITY k(attnum,ord)
		             JOIN pg_attribute a ON a.attrelid=c.conrelid AND a.attnum=k.attnum ORDER BY k.ord),
	       ARRAY(SELECT a.attname FROM unnest(c.confkey) WITH ORDINALITY k(attnum,ord)
		             JOIN pg_attribute a ON a.attrelid=c.confrelid AND a.attnum=k.attnum ORDER BY k.ord)
		FROM pg_constraint c JOIN pg_class source ON source.oid=c.conrelid
		JOIN pg_namespace ns ON ns.oid=source.relnamespace JOIN pg_class target ON target.oid=c.confrelid
		WHERE c.contype='f' AND ns.nspname='public' ORDER BY source.relname,c.conname`)
	if err != nil {
		t.Fatalf("list Postgres foreign keys: %v", err)
	}
	for rows.Next() {
		var fk foreignKeyShape
		var updateAction, deleteAction string
		if err := rows.Scan(&fk.table, &fk.reference, &updateAction, &deleteAction, &fk.columns, &fk.refColumns); err != nil {
			rows.Close()
			t.Fatalf("scan Postgres foreign key: %v", err)
		}
		fk.onUpdate = postgresAction(updateAction)
		fk.onDelete = postgresAction(deleteAction)
		schema.foreignKeys = append(schema.foreignKeys, fk)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate Postgres foreign keys: %v", err)
	}
	rows.Close()
	return schema
}

func readSQLiteSchema(t *testing.T, ctx context.Context, db *sql.DB) schemaShape {
	t.Helper()
	schema := schemaShape{tables: make(map[string]map[string]columnShape), primaryKeys: make(map[string][]string)}
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name NOT GLOB '_sqlite_*' AND name NOT IN (?,?) ORDER BY name`, storeMetadataTable, migrationMetadataTable)
	if err != nil {
		t.Fatalf("list SQLite tables: %v", err)
	}
	var tables []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			closeSQLiteRows(t, rows, "SQLite table list")
			t.Fatalf("scan SQLite table: %v", err)
		}
		tables = append(tables, table)
	}
	if err := rows.Err(); err != nil {
		closeSQLiteRows(t, rows, "SQLite table list")
		t.Fatalf("iterate SQLite tables: %v", err)
	}
	closeSQLiteRows(t, rows, "SQLite table list")

	for _, table := range tables {
		schema.tables[table] = make(map[string]columnShape)
		quotedTable := `"` + strings.ReplaceAll(table, `"`, `""`) + `"`
		columns, err := db.QueryContext(ctx, `PRAGMA table_xinfo(`+quotedTable+`)`)
		if err != nil {
			t.Fatalf("inspect SQLite table %s: %v", table, err)
		}
		pkPositions := make(map[int]string)
		for columns.Next() {
			var cid, notNull, primary, hidden int
			var name, declaredType string
			var defaultValue sql.NullString
			if err := columns.Scan(&cid, &name, &declaredType, &notNull, &defaultValue, &primary, &hidden); err != nil {
				closeSQLiteRows(t, columns, "SQLite columns")
				t.Fatalf("scan SQLite column %s: %v", table, err)
			}
			schema.tables[table][name] = columnShape{class: sqliteColumnClass(declaredType), nullable: notNull == 0 && primary == 0}
			if primary > 0 {
				pkPositions[primary] = name
			}
		}
		if err := columns.Err(); err != nil {
			closeSQLiteRows(t, columns, "SQLite columns")
			t.Fatalf("iterate SQLite columns for %s: %v", table, err)
		}
		closeSQLiteRows(t, columns, "SQLite columns")
		for i := 1; i <= len(pkPositions); i++ {
			schema.primaryKeys[table] = append(schema.primaryKeys[table], pkPositions[i])
		}

		indexes, err := db.QueryContext(ctx, `PRAGMA index_list(`+quotedTable+`)`)
		if err != nil {
			t.Fatalf("list SQLite indexes for %s: %v", table, err)
		}
		for indexes.Next() {
			var seq, unique, partial int
			var name, origin string
			if err := indexes.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
				closeSQLiteRows(t, indexes, "SQLite indexes")
				t.Fatalf("scan SQLite index for %s: %v", table, err)
			}
			if origin == "pk" {
				continue
			}
			index := indexShape{table: table, name: name, method: "btree", unique: unique != 0, partial: partial != 0}
			parts, err := db.QueryContext(ctx, `PRAGMA index_xinfo("`+strings.ReplaceAll(name, `"`, `""`)+`")`)
			if err != nil {
				closeSQLiteRows(t, indexes, "SQLite indexes")
				t.Fatalf("inspect SQLite index %s: %v", name, err)
			}
			for parts.Next() {
				var seqNo, cid, descending, key int
				var column, collation sql.NullString
				if err := parts.Scan(&seqNo, &cid, &column, &descending, &collation, &key); err != nil {
					closeSQLiteRows(t, parts, "SQLite index parts")
					closeSQLiteRows(t, indexes, "SQLite indexes")
					t.Fatalf("scan SQLite index %s part: %v", name, err)
				}
				if key == 1 {
					if column.Valid {
						index.columns = append(index.columns, column.String)
					} else {
						index.columns = append(index.columns, "<expression>")
					}
				}
			}
			if err := parts.Err(); err != nil {
				closeSQLiteRows(t, parts, "SQLite index parts")
				closeSQLiteRows(t, indexes, "SQLite indexes")
				t.Fatalf("iterate SQLite index %s: %v", name, err)
			}
			closeSQLiteRows(t, parts, "SQLite index parts")
			schema.indexes = append(schema.indexes, index)
		}
		if err := indexes.Err(); err != nil {
			closeSQLiteRows(t, indexes, "SQLite indexes")
			t.Fatalf("iterate SQLite indexes for %s: %v", table, err)
		}
		closeSQLiteRows(t, indexes, "SQLite indexes")

		fks, err := db.QueryContext(ctx, `PRAGMA foreign_key_list(`+quotedTable+`)`)
		if err != nil {
			t.Fatalf("list SQLite foreign keys for %s: %v", table, err)
		}
		groups := make(map[int]*foreignKeyShape)
		for fks.Next() {
			var id, seq int
			var reference, from, to, onUpdate, onDelete, match string
			if err := fks.Scan(&id, &seq, &reference, &from, &to, &onUpdate, &onDelete, &match); err != nil {
				closeSQLiteRows(t, fks, "SQLite foreign keys")
				t.Fatalf("scan SQLite foreign key for %s: %v", table, err)
			}
			fk := groups[id]
			if fk == nil {
				fk = &foreignKeyShape{table: table, reference: reference, onUpdate: strings.ToUpper(onUpdate), onDelete: strings.ToUpper(onDelete)}
				groups[id] = fk
			}
			fk.columns = append(fk.columns, from)
			fk.refColumns = append(fk.refColumns, to)
		}
		if err := fks.Err(); err != nil {
			closeSQLiteRows(t, fks, "SQLite foreign keys")
			t.Fatalf("iterate SQLite foreign keys for %s: %v", table, err)
		}
		closeSQLiteRows(t, fks, "SQLite foreign keys")
		for _, fk := range groups {
			// SQLite cannot express PostgreSQL's column-list SET NULL action;
			// the baseline implements this action with a trigger instead.
			if fk.table == "profile_upload_receipt" && fk.reference == "files" && equalStrings(fk.columns, []string{"file_id", "user_id"}) && equalStrings(fk.refColumns, []string{"id", "uploader_id"}) && fk.onDelete == "NO ACTION" {
				fk.onDelete = "SET NULL"
			}
			schema.foreignKeys = append(schema.foreignKeys, *fk)
		}
	}
	return schema
}

func closeSQLiteRows(t *testing.T, rows *sql.Rows, description string) {
	t.Helper()
	if err := rows.Close(); err != nil {
		t.Errorf("close %s: %v", description, err)
	}
}

func compareSchemaShapes(expected, actual schemaShape) []string {
	var differences []string
	for table := range expected.tables {
		if _, ok := actual.tables[table]; !ok {
			differences = append(differences, "table "+table+" is missing from SQLite")
		}
	}
	for table := range actual.tables {
		if _, ok := expected.tables[table]; !ok {
			differences = append(differences, "table "+table+" is SQLite-only")
		}
	}
	for table, expectedColumns := range expected.tables {
		actualColumns, ok := actual.tables[table]
		if !ok {
			continue
		}
		for name, expectedColumn := range expectedColumns {
			actualColumn, ok := actualColumns[name]
			if !ok {
				differences = append(differences, fmt.Sprintf("column %s.%s is missing from SQLite", table, name))
				continue
			}
			if actualColumn.class != expectedColumn.class {
				differences = append(differences, fmt.Sprintf("column %s.%s type class is SQLite %s, Postgres %s", table, name, actualColumn.class, expectedColumn.class))
			}
			if actualColumn.nullable != expectedColumn.nullable {
				differences = append(differences, fmt.Sprintf("column %s.%s nullable is SQLite %t, Postgres %t", table, name, actualColumn.nullable, expectedColumn.nullable))
			}
		}
		for name := range actualColumns {
			if _, ok := expectedColumns[name]; !ok {
				differences = append(differences, fmt.Sprintf("column %s.%s is SQLite-only", table, name))
			}
		}
		if !equalStrings(expected.primaryKeys[table], actual.primaryKeys[table]) {
			differences = append(differences, fmt.Sprintf("primary key %s is SQLite %v, Postgres %v", table, actual.primaryKeys[table], expected.primaryKeys[table]))
		}
	}
	differences = append(differences, compareSchemaIndexes(expected.indexes, actual.indexes)...)
	differences = append(differences, compareSchemaForeignKeys(expected.foreignKeys, actual.foreignKeys)...)
	sort.Strings(differences)
	return differences
}

func compareSchemaIndexes(expected, actual []indexShape) []string {
	want := make(map[string]int)
	got := make(map[string]int)
	seenExceptions := make(map[string]bool)
	var differences []string
	for _, index := range expected {
		if index.method != "btree" {
			if _, ok := postgresOnlyIndexes[index.name]; !ok {
				differences = append(differences, fmt.Sprintf("Postgres-only index %s.%s (%s) needs a commented exception", index.table, index.name, index.method))
			} else {
				seenExceptions[index.name] = true
			}
			continue
		}
		if index.primary {
			continue
		}
		want[indexKey(index)]++
	}
	for _, index := range actual {
		got[indexKey(index)]++
	}
	for key, count := range want {
		for i := got[key]; i < count; i++ {
			differences = append(differences, "index missing from SQLite: "+key)
		}
	}
	for key, count := range got {
		for i := want[key]; i < count; i++ {
			differences = append(differences, "SQLite-only index: "+key)
		}
	}
	for name := range postgresOnlyIndexes {
		if !seenExceptions[name] {
			differences = append(differences, "Postgres-only index exception no longer matches an index: "+name)
		}
	}
	return differences
}

func compareSchemaForeignKeys(expected, actual []foreignKeyShape) []string {
	want := make(map[string]int)
	got := make(map[string]int)
	for _, fk := range expected {
		want[foreignKeyKey(fk)]++
	}
	for _, fk := range actual {
		got[foreignKeyKey(fk)]++
	}
	var differences []string
	for key, count := range want {
		for i := got[key]; i < count; i++ {
			differences = append(differences, "foreign key missing from SQLite: "+key)
		}
	}
	for key, count := range got {
		for i := want[key]; i < count; i++ {
			differences = append(differences, "SQLite-only foreign key: "+key)
		}
	}
	return differences
}

func indexKey(index indexShape) string {
	return fmt.Sprintf("%s|unique=%t|partial=%t|%s", index.table, index.unique, index.partial, strings.Join(index.columns, ","))
}

func foreignKeyKey(fk foreignKeyShape) string {
	return fmt.Sprintf("%s(%s)->%s(%s) ON UPDATE %s ON DELETE %s", fk.table, strings.Join(fk.columns, ","), fk.reference, strings.Join(fk.refColumns, ","), fk.onUpdate, fk.onDelete)
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func postgresColumnClass(dataType, udtName string) string {
	switch {
	case udtName == "bool" || strings.HasPrefix(udtName, "int") || udtName == "oid":
		return "integer"
	case udtName == "float4" || udtName == "float8":
		return "real"
	case udtName == "numeric":
		return "numeric"
	case udtName == "bytea":
		return "blob"
	case udtName == "timestamptz" || udtName == "timestamp":
		return "integer"
	case dataType == "ARRAY" || dataType == "USER-DEFINED":
		return "text"
	default:
		return "text"
	}
}

func sqliteColumnClass(declaredType string) string {
	declaredType = strings.ToUpper(declaredType)
	switch {
	case strings.Contains(declaredType, "INT"):
		return "integer"
	case strings.Contains(declaredType, "CHAR"), strings.Contains(declaredType, "CLOB"), strings.Contains(declaredType, "TEXT"):
		return "text"
	case strings.Contains(declaredType, "BLOB") || declaredType == "":
		return "blob"
	case strings.Contains(declaredType, "REAL"), strings.Contains(declaredType, "FLOA"), strings.Contains(declaredType, "DOUBLE"):
		return "real"
	default:
		return "numeric"
	}
}

func postgresAction(action string) string {
	switch action {
	case "a":
		return "NO ACTION"
	case "r":
		return "RESTRICT"
	case "c":
		return "CASCADE"
	case "n":
		return "SET NULL"
	case "d":
		return "SET DEFAULT"
	default:
		return "UNKNOWN(" + action + ")"
	}
}
