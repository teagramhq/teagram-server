package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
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

func TestSQLiteGeneratedReactionQueriesDecodeCustomEmojiIDs(t *testing.T) {
	db := openStickerQueryTestDB(t)
	ctx := context.Background()
	execStickerQueryFixture(t, db, `INSERT INTO users (id, kind) VALUES (1, 'bot')`)
	execStickerQueryFixture(t, db, `INSERT INTO chats (id, title, creator_id) VALUES (10, 'empty', 1), (11, 'large', 1)`)
	execStickerQueryFixture(t, db, `INSERT INTO channels (id, title, creator_id) VALUES (20, 'large', 1), (21, 'empty', 1)`)
	execStickerQueryFixture(t, db, `
		INSERT INTO chat_available_reactions (chat_id, mode, reactions, allow_custom, custom_emoji_ids)
		VALUES (10, 'some', '[]', 0, '[]'), (11, 'some', '[]', 0, '[9007199254740993]')
	`)
	execStickerQueryFixture(t, db, `
		INSERT INTO channel_available_reactions (channel_id, mode, reactions, allow_custom, custom_emoji_ids)
		VALUES (20, 'some', '[]', 0, '[9007199254740993]'), (21, 'some', '[]', 0, '[]')
	`)

	queries := dbsqlite.New(db)
	chats, err := queries.ChatAvailableReactionsByIDs(ctx, []int64{10, 11})
	if err != nil {
		t.Fatalf("read chat reaction settings: %v", err)
	}
	if len(chats) != 2 || chats[0].ChatID != 10 || chats[0].CustomEmojiIds == nil || len(chats[0].CustomEmojiIds) != 0 ||
		chats[1].ChatID != 11 || !slices.Equal(chats[1].CustomEmojiIds, []int64{9_007_199_254_740_993}) {
		t.Fatalf("chat reaction settings = %#v, want empty and exact large custom emoji IDs", chats)
	}

	channels, err := queries.ChannelAvailableReactionsByIDs(ctx, []int64{20, 21})
	if err != nil {
		t.Fatalf("read channel reaction settings: %v", err)
	}
	if len(channels) != 2 || channels[0].ChannelID != 20 || !slices.Equal(channels[0].CustomEmojiIds, []int64{9_007_199_254_740_993}) ||
		channels[1].ChannelID != 21 || channels[1].CustomEmojiIds == nil || len(channels[1].CustomEmojiIds) != 0 {
		t.Fatalf("channel reaction settings = %#v, want exact large and empty custom emoji IDs", channels)
	}
}

func TestSQLiteGeneratedDeleteReceiptQueriesDecodeTargetIDs(t *testing.T) {
	db := openStickerQueryTestDB(t)
	ctx := context.Background()
	execStickerQueryFixture(t, db, `INSERT INTO users (id, kind) VALUES (1, 'bot')`)
	queries := dbsqlite.New(db)
	writerQueries := dbsqlite.New(sqliteWriteQueryDB{DB: db})
	epoch, position := int64(1), int64(1)
	_, err := writerQueries.InsertMessageDeletePendingReceipt(ctx, dbsqlite.InsertMessageDeletePendingReceiptParams{
		OwnerID: 1, AuthKeyID: []byte{1, 2, 3, 4, 5, 6, 7, 8}, SessionID: 2, MsgID: 3,
		Method: "messages.deleteMessages", IDSpace: "owner_message", TargetIds: []int32{7, 1_900_000_001},
		ReceiptKey: []byte("receipt-key-0001"), OperationKey: []byte("operation-key-01"),
		Epoch: &epoch, StreamID: []byte("stream-id-000001"), Position: &position,
	})
	if err != nil {
		t.Fatalf("insert pending delete receipt: %v", err)
	}
	got, err := queries.MessageDeleteReceiptForLookup(ctx, dbsqlite.MessageDeleteReceiptForLookupParams{
		OwnerID: 1, AuthKeyID: []byte{1, 2, 3, 4, 5, 6, 7, 8}, SessionID: 2, MsgID: 3,
	})
	if err != nil {
		t.Fatalf("look up pending delete receipt: %v", err)
	}
	if !slices.Equal(got.TargetIds, []int32{7, 1_900_000_001}) {
		t.Fatalf("pending delete targets = %#v, want [7 1900000001]", got.TargetIds)
	}

	execStickerQueryFixture(t, db, `
		INSERT INTO message_delete_receipts (
			owner_id, auth_key_id, session_id, msg_id, method, id_space, revoke, target_ids,
			pts, pts_count, receipt_key, state, local_completed_at, retain_until
		) VALUES (
			1, X'1112131415161718', 4, 5, 'messages.deleteMessages', 'owner_message', 0, '[]',
			0, 0, X'1112131415161718191a1b1c1d1e1f20', 'local_no_change', 100, 8380800000100
		)
	`)
	empty, err := queries.MessageDeleteReceiptForLookup(ctx, dbsqlite.MessageDeleteReceiptForLookupParams{
		OwnerID: 1, AuthKeyID: []byte{0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18}, SessionID: 4, MsgID: 5,
	})
	if err != nil {
		t.Fatalf("look up empty-target delete receipt: %v", err)
	}
	if empty.TargetIds == nil || len(empty.TargetIds) != 0 {
		t.Fatalf("empty-target delete receipt targets = %#v, want a non-nil empty slice", empty.TargetIds)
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

func TestFileForDownloadBoundsEmojiLookupsByScopeAndFile(t *testing.T) {
	t.Parallel()
	db := openStickerQueryTestDB(t)
	query, err := os.ReadFile("queries/FileForDownload.sql")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+string(query), 1, 2, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Error(err)
		}
	}()
	var lookups []string
	var copyLookups []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(detail, "_sqlite_custom_emoji_message_references_lookup_idx") {
			lookups = append(lookups, detail)
			if !strings.Contains(detail, "entity_type=? AND scope_id=? AND file_id=?") {
				t.Errorf("unbounded emoji reference lookup: %s", detail)
			}
		}
		if strings.Contains(detail, "_sqlite_poll_copy_emoji_document_ids_lookup_idx") {
			copyLookups = append(copyLookups, detail)
			if !strings.Contains(detail, "copy_kind=? AND scope_id=? AND file_id=?") {
				t.Errorf("unbounded stored poll-copy ID lookup: %s", detail)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(lookups) < 2 {
		t.Fatalf("expected private and channel reference lookups, got %v", lookups)
	}
	if len(copyLookups) < 2 {
		t.Fatalf("expected private and channel stored poll-copy ID lookups, got %v", copyLookups)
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

func TestSQLiteAuthRateLimitsBindPrefixesAndPreserveBudgets(t *testing.T) {
	db := openStickerQueryTestDB(t)
	ctx := context.Background()
	queries := dbsqlite.New(sqliteWriteQueryDB{DB: db})
	ipKey := netip.MustParsePrefix("192.0.2.0/24")
	window := pgtype.Interval{Microseconds: time.Minute.Microseconds(), Valid: true}

	for i := range 2 {
		changed, err := queries.ChargeSignInFailCall(ctx, dbsqlite.ChargeSignInFailCallParams{
			IpKey:      ipKey,
			Column2:    window,
			TokenCount: 2,
		})
		if err != nil {
			t.Fatalf("charge sign-in failure %d: %v", i+1, err)
		}
		if changed != 1 {
			t.Fatalf("sign-in failure charge %d affected %d rows, want 1", i+1, changed)
		}
	}
	signInBudget, err := queries.CheckSignInFailBudget(ctx, ipKey)
	if err != nil {
		t.Fatalf("look up sign-in failure budget: %v", err)
	}
	if signInBudget.TokenCount != 2 || !signInBudget.ExpiresAt.Valid {
		t.Fatalf("sign-in failure budget = %#v, want 2 tokens and an expiry", signInBudget)
	}
	changed, err := queries.ChargeSignInFailCall(ctx, dbsqlite.ChargeSignInFailCallParams{
		IpKey: ipKey, Column2: window, TokenCount: 2,
	})
	if err != nil {
		t.Fatalf("charge exhausted sign-in failure budget: %v", err)
	}
	if changed != 0 {
		t.Fatalf("exhausted sign-in failure budget affected %d rows, want 0", changed)
	}

	publicSignInChanged, err := queries.ChargePublicSignInFailCall(ctx, dbsqlite.ChargePublicSignInFailCallParams{
		IpKey: ipKey, Column2: window, TokenCount: 1,
	})
	if err != nil {
		t.Fatalf("charge public sign-in failure budget: %v", err)
	}
	if publicSignInChanged != 1 {
		t.Fatalf("public sign-in failure charge affected %d rows, want 1", publicSignInChanged)
	}
	publicSignInBudget, err := queries.CheckPublicSignInFailBudget(ctx, ipKey)
	if err != nil {
		t.Fatalf("look up public sign-in failure budget: %v", err)
	}
	if publicSignInBudget.TokenCount != 1 || !publicSignInBudget.ExpiresAt.Valid {
		t.Fatalf("public sign-in failure budget = %#v, want independent 1-token budget", publicSignInBudget)
	}

	for _, consume := range []struct {
		name string
		call func() (int32, pgtype.Timestamptz, error)
	}{
		{
			name: "tailnet send-code",
			call: func() (int32, pgtype.Timestamptz, error) {
				result, err := queries.TryConsumeSendCodeIPCall(ctx, dbsqlite.TryConsumeSendCodeIPCallParams{
					IpKey: ipKey, Column2: window, TokenCount: 1,
				})
				return result.TokenCount, result.ExpiresAt, err
			},
		},
		{
			name: "public send-code",
			call: func() (int32, pgtype.Timestamptz, error) {
				result, err := queries.TryConsumePublicSendCodeIPCall(ctx, dbsqlite.TryConsumePublicSendCodeIPCallParams{
					IpKey: ipKey, Column2: window, TokenCount: 1,
				})
				return result.TokenCount, result.ExpiresAt, err
			},
		},
	} {
		t.Run(consume.name, func(t *testing.T) {
			tokenCount, returnedExpiry, err := consume.call()
			if err != nil {
				t.Fatalf("consume first send-code token: %v", err)
			}
			if tokenCount != 1 || !returnedExpiry.Valid {
				t.Fatalf("first send-code result = %d tokens, expiry %#v", tokenCount, returnedExpiry)
			}
			var expiry pgtype.Timestamptz
			if consume.name == "tailnet send-code" {
				expiry, err = queries.GetSendCodeIPCallExpiry(ctx, ipKey)
			} else {
				expiry, err = queries.GetPublicSendCodeIPCallExpiry(ctx, ipKey)
			}
			if err != nil {
				t.Fatalf("look up send-code expiry: %v", err)
			}
			if !expiry.Valid || !expiry.Time.Equal(returnedExpiry.Time) {
				t.Fatalf("looked-up send-code expiry = %#v, want returned expiry %#v", expiry, returnedExpiry)
			}
			if _, _, err := consume.call(); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("consume exhausted send-code budget error = %v, want sql.ErrNoRows", err)
			}
		})
	}
}

func TestSQLiteGeneratedQueriesScanAndWriteDefaultBannedRights(t *testing.T) {
	db := openStickerQueryTestDB(t)
	ctx := context.Background()
	execStickerQueryFixture(t, db, `INSERT INTO users (id, kind) VALUES (10, 'bot')`)
	execStickerQueryFixture(t, db, `
		INSERT INTO channels (id, title, creator_id, default_banned_rights)
		VALUES (20, 'channel', 10, '["send_messages"]')
	`)
	execStickerQueryFixture(t, db, `
		INSERT INTO chats (id, title, creator_id, default_banned_rights)
		VALUES (30, 'chat', 10, '["send_messages"]')
	`)

	queries := dbsqlite.New(db)
	channel, err := queries.ChannelByID(ctx, 20)
	if err != nil {
		t.Fatalf("read channel default banned rights: %v", err)
	}
	if !slices.Equal(channel.DefaultBannedRights, []string{"send_messages"}) {
		t.Fatalf("channel default banned rights = %#v, want [send_messages]", channel.DefaultBannedRights)
	}

	writerQueries := dbsqlite.New(sqliteWriteQueryDB{DB: db})
	want := []string{"send_media", "send_stickers"}
	chat, err := writerQueries.SetChatDefaultBannedRights(ctx, dbsqlite.SetChatDefaultBannedRightsParams{
		ID: 30, DefaultBannedRights: want,
	})
	if err != nil {
		t.Fatalf("write chat default banned rights: %v", err)
	}
	if !slices.Equal(chat.DefaultBannedRights, want) {
		t.Fatalf("updated chat default banned rights = %#v, want %#v", chat.DefaultBannedRights, want)
	}
	chat, err = queries.ChatByID(ctx, 30)
	if err != nil {
		t.Fatalf("read updated chat default banned rights: %v", err)
	}
	if !slices.Equal(chat.DefaultBannedRights, want) {
		t.Fatalf("persisted chat default banned rights = %#v, want %#v", chat.DefaultBannedRights, want)
	}
}
