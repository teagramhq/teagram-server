package sqlite_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

type sqliteWriteQueryDB struct{ *sqlite.DB }

func (db sqliteWriteQueryDB) QueryContext(ctx context.Context, query string, args ...any) (*sqlite.Rows, error) {
	return db.WriteQueryContext(ctx, query, args...)
}

func (db sqliteWriteQueryDB) QueryRowContext(ctx context.Context, query string, args ...any) *sqlite.Row {
	return db.WriteQueryRowContext(ctx, query, args...)
}

func openStickerQueryTestDB(t *testing.T) *sqlite.DB {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "sticker-queries.db"), key, sqlite.Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	return db
}

func execStickerQueryFixture(t *testing.T, db *sqlite.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("execute SQLite sticker query fixture: %v", err)
	}
}

func TestSQLiteEncodedStickerSearchSupportsSeparatorSubstrings(t *testing.T) {
	db := openStickerQueryTestDB(t)
	ctx := context.Background()
	execStickerQueryFixture(t, db, `INSERT INTO users (id, kind) VALUES (1, 'bot')`)
	execStickerQueryFixture(t, db, `
		INSERT INTO user_created_sticker_sets (id, access_hash, creator_id, title, short_name, kind, item_count, is_live)
		VALUES (1, 91, 1, 'winter.+collection', 'wintercollection', 'regular', 1, 1)
	`)

	got, err := dbsqlite.New(db).UserCreatedStickerSetSearchCandidatesByEncodedSubstring(ctx, ".+")
	if err != nil {
		t.Fatalf("search sticker sets for a separator substring: %v", err)
	}
	want := []dbsqlite.UserCreatedStickerSetSearchCandidatesByEncodedSubstringRow{{ID: 1, AccessHash: 91}}
	if len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("separator search candidates = %#v, want %#v", got, want)
	}
}

func TestSQLiteStickerSearchUsesUnicodeCaseFolding(t *testing.T) {
	db := openStickerQueryTestDB(t)
	ctx := context.Background()
	execStickerQueryFixture(t, db, `INSERT INTO users (id, kind) VALUES (1, 'bot')`)
	execStickerQueryFixture(t, db, `
		INSERT INTO user_created_sticker_sets (id, access_hash, creator_id, title, short_name, kind, item_count, is_live)
		VALUES (1, 94, 1, 'Äpfel.+Collection', 'apfelcollection', 'regular', 1, 1)
	`)

	queries := dbsqlite.New(db)
	normal, err := queries.UserCreatedStickerSetSearchCandidates(ctx, "äpfel")
	if err != nil {
		t.Fatalf("search sticker sets for a Unicode substring: %v", err)
	}
	if len(normal) != 1 || normal[0].ID != 1 {
		t.Fatalf("Unicode sticker search candidates = %#v, want set 1", normal)
	}

	encoded, err := queries.UserCreatedStickerSetSearchCandidatesByEncodedSubstring(ctx, "äpfel")
	if err != nil {
		t.Fatalf("search sticker sets for a Unicode encoded substring: %v", err)
	}
	if len(encoded) != 1 || encoded[0].ID != 1 {
		t.Fatalf("Unicode encoded sticker search candidates = %#v, want set 1", encoded)
	}
}

func TestSQLiteBlockedStickerQueryAcceptsByteArrayParameters(t *testing.T) {
	db := openStickerQueryTestDB(t)
	ctx := context.Background()
	hash := []byte("0123456789abcdef0123456789abcdef")
	execStickerQueryFixture(t, db, `INSERT INTO users (id, kind) VALUES (1, 'bot')`)
	execStickerQueryFixture(t, db, `
		INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name)
		VALUES (1, 1, 92, 0, 'image/webp', 'sticker.webp')
	`)
	execStickerQueryFixture(t, db, `
		INSERT INTO user_created_sticker_sets (id, access_hash, creator_id, title, short_name, kind, item_count, is_live)
		VALUES (1, 93, 1, 'taken down set', 'takendownset', 'regular', 1, 0)
	`)
	execStickerQueryFixture(t, db, `
		INSERT INTO user_created_sticker_set_items (set_id, "position", file_id, emoji, format, width, height, content_sha256)
		VALUES (1, 0, 1, '🙂', 'WEBP', 1, 1, ?)
	`, hash)
	execStickerQueryFixture(t, db, `
		INSERT INTO admin_sticker_set_events (id, action, set_id, set_title, set_short_name, reason, session_fingerprint)
		VALUES (1, 'takedown', 1, 'taken down set', 'takendownset', 'review fixture', ?)
	`, make([]byte, 32))

	queries := dbsqlite.New(db)
	got, err := queries.UserStickerBlockedContentExists(ctx, [][]byte{hash})
	if err != nil {
		t.Fatalf("check sticker blocked-content hash: %v", err)
	}
	if !got {
		t.Fatal("blocked-content query did not match the stored SHA-256")
	}
	got, err = queries.UserStickerBlockedContentExists(ctx, [][]byte{[]byte("abcdef0123456789abcdef0123456789")})
	if err != nil {
		t.Fatalf("check nonmatching sticker blocked-content hash: %v", err)
	}
	if got {
		t.Fatal("blocked-content query matched an absent SHA-256")
	}
}

func TestSQLiteByteArrayMembershipUsesContentHashIndex(t *testing.T) {
	db := openStickerQueryTestDB(t)
	rows, err := db.QueryContext(context.Background(), `
		EXPLAIN QUERY PLAN
		SELECT 1
		FROM user_created_sticker_set_items AS i
		WHERE i.content_sha256 IN (
			SELECT sqlite_blob_from_base64(value)
			FROM json_each(CAST(? AS TEXT))
		)
	`, [][]byte{[]byte("0123456789abcdef0123456789abcdef")})
	if err != nil {
		t.Fatalf("explain byte-array membership: %v", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close byte-array membership plan rows: %v", err)
		}
	}()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan byte-array membership plan: %v", err)
		}
		plan.WriteString(detail)
		plan.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read byte-array membership plan: %v", err)
	}
	if !strings.Contains(plan.String(), "user_created_sticker_set_items_content_sha256_idx") {
		t.Fatalf("byte-array membership does not use the content SHA-256 index:\n%s", plan.String())
	}
}

func TestSQLiteServerLimitLeaseExpiresAfterOneMinute(t *testing.T) {
	db := openStickerQueryTestDB(t)
	ctx := context.Background()
	queries := dbsqlite.New(db)
	insertedAt := time.Now()
	_, err := queries.InsertServerLimitLease(ctx, dbsqlite.InsertServerLimitLeaseParams{
		LeaseID:   []byte("lease-one-minute"),
		SubjectID: 1,
		Surface:   "api",
		Column4:   pgtype.Interval{Microseconds: time.Minute.Microseconds(), Valid: true},
	})
	if err != nil {
		t.Fatalf("insert one-minute server-limit lease: %v", err)
	}

	expiresAt, err := queries.GetEarliestServerLimitLeaseExpiry(ctx, dbsqlite.GetEarliestServerLimitLeaseExpiryParams{
		SubjectID: 1,
		Surface:   "api",
	})
	if err != nil {
		t.Fatalf("get server-limit lease expiry: %v", err)
	}
	if !expiresAt.Valid {
		t.Fatal("server-limit lease expiry is invalid")
	}
	remaining := expiresAt.Time.Sub(insertedAt)
	if remaining < 59*time.Second || remaining > 61*time.Second {
		t.Fatalf("server-limit lease expires in %s, want approximately one minute", remaining)
	}
}

func TestSQLiteRateLimitWindowExpiresAfterOneMinute(t *testing.T) {
	db := openStickerQueryTestDB(t)
	ctx := context.Background()
	insertedAt := time.Now()
	got, err := dbsqlite.New(sqliteWriteQueryDB{DB: db}).TryConsumeRateLimit(ctx, dbsqlite.TryConsumeRateLimitParams{
		SubjectID:  1,
		Surface:    "api",
		Column3:    pgtype.Interval{Microseconds: time.Minute.Microseconds(), Valid: true},
		TokenCount: 1,
	})
	if err != nil {
		t.Fatalf("consume first rate-limit token: %v", err)
	}
	if !got.ExpiresAt.Valid {
		t.Fatal("rate-limit expiry is invalid")
	}
	remaining := got.ExpiresAt.Time.Sub(insertedAt)
	if remaining < 59*time.Second || remaining > 61*time.Second {
		t.Fatalf("rate-limit window expires in %s, want approximately one minute", remaining)
	}
}
