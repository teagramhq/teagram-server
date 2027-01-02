package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
)

type messageWriteSnapshot struct {
	OwnerID     int64
	LocalID     int64
	PeerType    int64
	PeerID      int64
	FromID      int64
	Text        string
	Out         int64
	RandomID    int64
	PeerLocalID int64
	FanoutID    int64
	FileID      int64
	GroupedID   int64
	Entities    string
}

type channelAlbumWriteSnapshot struct {
	LocalID    int64
	FromID     int64
	Text       string
	RandomID   int64
	FileID     int64
	FileIDNull bool
	ReplyToID  int64
	GroupedID  int64
	PostAuthor string
	Entities   string
}

func openMessageWritesParityPair(t *testing.T) (context.Context, *Store, *Store) {
	t.Helper()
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
	sqliteStore, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "message-writes-parity.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteStore.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	return ctx, postgres, sqliteStore
}

func messageWriteExec(ctx context.Context, s *Store, postgresSQL, sqliteSQL string, args ...any) error {
	if _, ok := s.pool.(*sqlitePool); ok {
		_, err := s.pool.Exec(ctx, sqliteSQL, args...)
		return err
	}
	_, err := s.pool.Exec(ctx, postgresSQL, args...)
	return err
}

func messageWriteRows(ctx context.Context, s *Store, postgresSQL, sqliteSQL string, args ...any) (pgx.Rows, error) {
	if _, ok := s.pool.(*sqlitePool); ok {
		return s.pool.Query(ctx, sqliteSQL, args...)
	}
	return s.pool.Query(ctx, postgresSQL, args...)
}

func insertMessageWriteAlbum(t *testing.T, ctx context.Context, s *Store, arg db.InsertAlbumMessagesParams) error {
	t.Helper()
	return withMessageWriteTransaction(t, ctx, s, func(q Querier) error { return q.InsertAlbumMessages(ctx, arg) })
}

func insertMessageWriteChannelAlbum(t *testing.T, ctx context.Context, s *Store, arg db.InsertChannelAlbumMessagesParams) error {
	t.Helper()
	return withMessageWriteTransaction(t, ctx, s, func(q Querier) error { return q.InsertChannelAlbumMessages(ctx, arg) })
}

func insertMessageWriteEvents(t *testing.T, ctx context.Context, s *Store, arg db.InsertNewMessageEventsParams) error {
	t.Helper()
	return withMessageWriteTransaction(t, ctx, s, func(q Querier) error { return q.InsertNewMessageEvents(ctx, arg) })
}

func insertMessageWriteChannelEvents(t *testing.T, ctx context.Context, s *Store, arg db.InsertChannelNewMessageEventsParams) error {
	t.Helper()
	return withMessageWriteTransaction(t, ctx, s, func(q Querier) error { return q.InsertChannelNewMessageEvents(ctx, arg) })
}

func generatedSQLiteQueries(t *testing.T, s *Store) *dbsqlite.Queries {
	t.Helper()
	pool, ok := s.pool.(*sqlitePool)
	if !ok {
		t.Fatal("store does not use a SQLite pool")
	}
	return dbsqlite.New(pool.db)
}

func upsertMessageWriteDialogs(t *testing.T, ctx context.Context, s *Store, arg db.UpsertDialogsParams) error {
	t.Helper()
	return withMessageWriteTransaction(t, ctx, s, func(q Querier) error { return q.UpsertDialogs(ctx, arg) })
}

func withMessageWriteTransaction(t *testing.T, ctx context.Context, s *Store, write func(Querier) error) error {
	t.Helper()
	tx, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil &&
			!errors.Is(err, sql.ErrTxDone) && !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("rollback message write transaction during cleanup: %v", err)
		}
	}()
	if err := write(s.queriesForTx(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func readMessageWriteSnapshots(ctx context.Context, s *Store, ownerID int64) ([]messageWriteSnapshot, error) {
	rows, err := messageWriteRows(ctx, s,
		`SELECT owner_id, local_id, peer_type, peer_id, from_id, message,
		        CASE WHEN out THEN 1 ELSE 0 END, random_id, peer_local_id,
		        fanout_id, file_id, COALESCE(grouped_id, 0), COALESCE(entities::text, '')
		 FROM messages WHERE owner_id = $1 ORDER BY local_id`,
		`SELECT owner_id, local_id, peer_type, peer_id, from_id, message,
		        CASE WHEN out THEN 1 ELSE 0 END, random_id, peer_local_id,
		        fanout_id, file_id, COALESCE(grouped_id, 0), COALESCE(entities, '')
		 FROM messages WHERE owner_id = ?1 ORDER BY local_id`, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []messageWriteSnapshot
	for rows.Next() {
		var row messageWriteSnapshot
		if err := rows.Scan(
			&row.OwnerID, &row.LocalID, &row.PeerType, &row.PeerID, &row.FromID,
			&row.Text, &row.Out, &row.RandomID, &row.PeerLocalID, &row.FanoutID,
			&row.FileID, &row.GroupedID, &row.Entities,
		); err != nil {
			return nil, err
		}
		row.Entities = normalizeMessageWriteJSON(row.Entities)
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func readChannelAlbumWriteSnapshots(ctx context.Context, s *Store, channelID int64) ([]channelAlbumWriteSnapshot, error) {
	rows, err := messageWriteRows(ctx, s,
		`SELECT local_id, from_id, message, random_id, file_id, COALESCE(reply_to_msg_id, 0),
		        grouped_id, COALESCE(post_author, ''), COALESCE(entities::text, '')
		 FROM channel_messages WHERE channel_id = $1 ORDER BY local_id`,
		`SELECT local_id, from_id, message, random_id, file_id, COALESCE(reply_to_msg_id, 0),
		        grouped_id, COALESCE(post_author, ''), COALESCE(entities, '')
		 FROM channel_messages WHERE channel_id = ?1 ORDER BY local_id`, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []channelAlbumWriteSnapshot
	for rows.Next() {
		var row channelAlbumWriteSnapshot
		var fileID sql.NullInt64
		if err := rows.Scan(
			&row.LocalID, &row.FromID, &row.Text, &row.RandomID, &fileID,
			&row.ReplyToID, &row.GroupedID, &row.PostAuthor, &row.Entities,
		); err != nil {
			return nil, err
		}
		row.FileID = fileID.Int64
		row.FileIDNull = !fileID.Valid
		row.Entities = normalizeMessageWriteJSON(row.Entities)
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func normalizeMessageWriteJSON(value string) string {
	if value == "" {
		return ""
	}
	var decoded any
	if err := json.Unmarshal([]byte(value), &decoded); err != nil {
		return value
	}
	normalized, err := json.Marshal(decoded)
	if err != nil {
		return value
	}
	return string(normalized)
}

func TestSQLiteBulkMessageWritesUseOneJSONArray(t *testing.T) {
	for _, name := range []string{
		"InsertAlbumMessages.sql",
		"InsertChannelAlbumMessages.sql",
		"InsertChannelForwardMessages.sql",
		"InsertNewMessageEvents.sql",
		"InsertChannelNewMessageEvents.sql",
		"UpsertDialogs.sql",
	} {
		source, err := os.ReadFile(filepath.Join("sqlite", "queries", name))
		if err != nil {
			t.Fatalf("read SQLite bulk query %s: %v", name, err)
		}
		query := string(source)
		if got := strings.Count(query, "json_each("); got != 1 {
			t.Errorf("%s scans %d JSON arrays, want one row array", name, got)
		}
		if strings.Contains(query, ".key =") {
			t.Errorf("%s joins parallel arrays by key", name)
		}
	}
}

func TestSQLiteGeneratedBulkMessageMethodsWriteRows(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "generated-message-writes.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	pool, ok := store.pool.(*sqlitePool)
	if !ok {
		t.Fatal("SQLite store has a non-SQLite pool")
	}
	queries := dbsqlite.New(pool.db)
	owner, err := store.CreateUser(ctx, "+15559871901")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	peer, err := store.CreateUser(ctx, "+15559871902")
	if err != nil {
		t.Fatalf("create peer: %v", err)
	}
	file, err := store.AllocateFile(ctx, owner.ID, 1, "image/jpeg", "generated.jpg", 1_000)
	if err != nil {
		t.Fatalf("allocate file: %v", err)
	}
	const channelID int64 = 91_099
	if err := messageWriteExec(ctx, store,
		`INSERT INTO channels (id, title, creator_id, megagroup) VALUES ($1, $2, $3, true)`,
		`INSERT INTO channels (id, title, creator_id, megagroup) VALUES (?1, ?2, ?3, 1)`,
		channelID, "generated writes", owner.ID); err != nil {
		t.Fatalf("insert channel fixture: %v", err)
	}
	if err := messageWriteExec(ctx, store,
		`INSERT INTO channel_state (channel_id) VALUES ($1)`,
		`INSERT INTO channel_state (channel_id) VALUES (?1)`,
		channelID); err != nil {
		t.Fatalf("insert channel state fixture: %v", err)
	}
	if err := queries.InsertAlbumMessages(ctx, dbsqlite.InsertAlbumMessagesParams{
		OwnerIds: []int64{owner.ID}, LocalIds: []int64{31}, PeerType: int16(PeerTypeUser),
		PeerIds: []int64{peer.ID}, FromID: owner.ID, Texts: []string{"generated album"},
		Outs: []bool{true}, RandomIds: []int64{32}, PeerLocalIds: []int64{33},
		FanoutIds: []int64{34001}, FileIds: []int64{file.ID}, GroupedID: 35, Entities: []string{""},
		ReplyToMsgIds: []int32{0}, QuoteTexts: []string{""}, QuoteEntities: []string{""}, QuoteOffsets: []int32{-1},
	}); err != nil {
		t.Fatalf("generated album insert: %v", err)
	}
	if err := queries.InsertChannelAlbumMessages(ctx, dbsqlite.InsertChannelAlbumMessagesParams{
		ChannelID: channelID, LocalIds: []int64{41}, FromID: owner.ID, Texts: []string{"generated channel album"},
		RandomIds: []int64{42}, FileIds: []int64{file.ID}, GroupedID: 43, Entities: []string{""},
	}); err != nil {
		t.Fatalf("generated channel album insert: %v", err)
	}
	if err := queries.InsertAlbumMessages(ctx, dbsqlite.InsertAlbumMessagesParams{
		OwnerIds: []int64{owner.ID, owner.ID}, LocalIds: []int64{32, 33}, PeerType: int16(PeerTypeUser),
		PeerIds: []int64{peer.ID, peer.ID}, FromID: owner.ID, Texts: []string{"short file album", "short file album tail"},
		Outs: []bool{true, true}, RandomIds: []int64{34, 35}, PeerLocalIds: []int64{36, 37},
		FanoutIds: []int64{34002, 34003}, FileIds: []int64{file.ID, file.ID}, GroupedID: 38, Entities: []string{"[]"},
		ReplyToMsgIds: []int32{0, 0}, QuoteTexts: []string{"", ""}, QuoteEntities: []string{"", ""}, QuoteOffsets: []int32{-1, -1},
	}); err != nil {
		t.Fatalf("generated album insert with nullable array tails: %v", err)
	}
	if err := queries.InsertChannelAlbumMessages(ctx, dbsqlite.InsertChannelAlbumMessagesParams{
		ChannelID: channelID, LocalIds: []int64{42, 43}, FromID: owner.ID,
		Texts:     []string{"short file channel album", "short file channel album tail"},
		RandomIds: []int64{44, 45}, FileIds: []int64{file.ID}, GroupedID: 46, Entities: []string{"[]"},
	}); err != nil {
		t.Fatalf("generated channel album insert with nullable array tails: %v", err)
	}
	assertNullableGeneratedTail := func(table, ownerColumn string, entityID, firstLocalID, lastLocalID int64, fileTailNull bool) {
		t.Helper()
		query := fmt.Sprintf(`
			SELECT local_id, COALESCE(file_id, 0), file_id IS NULL, entities IS NULL
			FROM %s WHERE %s = ?1 AND local_id BETWEEN ?2 AND ?3 ORDER BY local_id`, table, ownerColumn)
		rows, err := store.pool.Query(ctx, query, entityID, firstLocalID, lastLocalID)
		if err != nil {
			t.Fatalf("read generated %s nullable array tails: %v", table, err)
		}
		defer rows.Close()
		lastWant := struct {
			localID, fileID, fileNull, entitiesNull int64
		}{localID: lastLocalID, entitiesNull: 1}
		if fileTailNull {
			lastWant.fileNull = 1
		} else {
			lastWant.fileID = file.ID
		}
		for i, want := range []struct {
			localID, fileID, fileNull, entitiesNull int64
		}{
			{localID: firstLocalID, fileID: file.ID},
			lastWant,
		} {
			if !rows.Next() {
				t.Fatalf("generated %s nullable tail row %d missing: %v", table, i, rows.Err())
			}
			var got struct {
				localID, fileID, fileNull, entitiesNull int64
			}
			if err := rows.Scan(&got.localID, &got.fileID, &got.fileNull, &got.entitiesNull); err != nil {
				t.Fatalf("scan generated %s nullable tail row: %v", table, err)
			}
			if got != want {
				t.Fatalf("generated %s nullable tail row = %+v, want %+v", table, got, want)
			}
		}
		if rows.Next() {
			t.Fatalf("generated %s nullable tail returned extra rows", table)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate generated %s nullable tail: %v", table, err)
		}
	}
	assertNullableGeneratedTail("messages", "owner_id", owner.ID, 32, 33, false)
	assertNullableGeneratedTail("channel_messages", "channel_id", channelID, 42, 43, true)
	if err := queries.InsertNewMessageEvents(ctx, dbsqlite.InsertNewMessageEventsParams{
		OwnerIds: []int64{owner.ID}, Pts: []int64{51}, Type: int16(EventNewMessage), LocalIds: []int64{31},
	}); err != nil {
		t.Fatalf("generated message event insert: %v", err)
	}
	if err := queries.InsertChannelNewMessageEvents(ctx, dbsqlite.InsertChannelNewMessageEventsParams{
		ChannelID: channelID, Pts: []int64{61}, Type: int16(EventNewMessage), LocalIds: []int64{41},
	}); err != nil {
		t.Fatalf("generated channel event insert: %v", err)
	}
	if err := queries.UpsertDialogs(ctx, dbsqlite.UpsertDialogsParams{
		OwnerIds: []int64{owner.ID}, PeerType: int16(PeerTypeUser), PeerIds: []int64{peer.ID},
		TopMessages: []int64{31}, UnreadCounts: []int32{1},
	}); err != nil {
		t.Fatalf("generated dialog upsert: %v", err)
	}

	messages, err := readMessageWriteSnapshots(ctx, store, owner.ID)
	if err != nil {
		t.Fatalf("read generated album row: %v", err)
	}
	if len(messages) != 3 || messages[0].FanoutID != 34001 || messages[0].FileID != file.ID {
		t.Fatalf("generated album rows = %+v, want the original row plus two nullable-tail rows", messages)
	}
	channelRows, err := readChannelAlbumWriteSnapshots(ctx, store, channelID)
	if err != nil {
		t.Fatalf("read generated channel album row: %v", err)
	}
	if len(channelRows) != 3 || channelRows[0].FileID != file.ID {
		t.Fatalf("generated channel album rows = %+v, want the original row plus two nullable-tail rows", channelRows)
	}
	beforeEvents, err := readMessageWriteIntRows(ctx, store,
		`SELECT pts, local_id FROM message_events WHERE owner_id = $1 ORDER BY pts`,
		`SELECT pts, local_id FROM message_events WHERE owner_id = ?1 ORDER BY pts`, 2, owner.ID)
	if err != nil {
		t.Fatalf("read generated events before mismatched insert: %v", err)
	}
	if err := queries.InsertNewMessageEvents(ctx, dbsqlite.InsertNewMessageEventsParams{
		OwnerIds: []int64{owner.ID}, Pts: []int64{52, 53}, Type: int16(EventNewMessage), LocalIds: []int64{32, 33},
	}); err == nil {
		t.Fatal("generated message event insert accepted mismatched parallel arrays")
	}
	afterEvents, err := readMessageWriteIntRows(ctx, store,
		`SELECT pts, local_id FROM message_events WHERE owner_id = $1 ORDER BY pts`,
		`SELECT pts, local_id FROM message_events WHERE owner_id = ?1 ORDER BY pts`, 2, owner.ID)
	if err != nil {
		t.Fatalf("read generated events after rejected mismatched insert: %v", err)
	}
	if !reflect.DeepEqual(afterEvents, beforeEvents) {
		t.Fatalf("mismatched generated insert changed events: before=%v after=%v", beforeEvents, afterEvents)
	}
	beforeDialog, err := readMessageWriteIntRows(ctx, store,
		`SELECT top_message, unread_count FROM dialogs WHERE owner_id = $1 AND peer_id = $2`,
		`SELECT top_message, unread_count FROM dialogs WHERE owner_id = ?1 AND peer_id = ?2`, 2, owner.ID, peer.ID)
	if err != nil {
		t.Fatalf("read generated dialog before duplicate upsert: %v", err)
	}
	if err := queries.UpsertDialogs(ctx, dbsqlite.UpsertDialogsParams{
		OwnerIds: []int64{owner.ID, owner.ID}, PeerType: int16(PeerTypeUser), PeerIds: []int64{peer.ID, peer.ID},
		TopMessages: []int64{32, 33}, UnreadCounts: []int32{1, 2},
	}); err == nil {
		t.Fatal("generated dialog upsert accepted duplicate conflict keys")
	}
	afterDialog, err := readMessageWriteIntRows(ctx, store,
		`SELECT top_message, unread_count FROM dialogs WHERE owner_id = $1 AND peer_id = $2`,
		`SELECT top_message, unread_count FROM dialogs WHERE owner_id = ?1 AND peer_id = ?2`, 2, owner.ID, peer.ID)
	if err != nil {
		t.Fatalf("read generated dialog after rejected duplicate upsert: %v", err)
	}
	if !reflect.DeepEqual(afterDialog, beforeDialog) {
		t.Fatalf("duplicate generated upsert changed dialog: before=%v after=%v", beforeDialog, afterDialog)
	}
	for name, write := range map[string]func() error{
		"InsertAlbumMessages":    func() error { return queries.InsertAlbumMessages(ctx, dbsqlite.InsertAlbumMessagesParams{}) },
		"InsertNewMessageEvents": func() error { return queries.InsertNewMessageEvents(ctx, dbsqlite.InsertNewMessageEventsParams{}) },
		"InsertChannelNewMessageEvents": func() error {
			return queries.InsertChannelNewMessageEvents(ctx, dbsqlite.InsertChannelNewMessageEventsParams{})
		},
	} {
		t.Run("empty/"+name, func(t *testing.T) {
			if err := write(); err != nil {
				t.Fatalf("generated SQLite query: %v", err)
			}
		})
	}
}

func TestSQLiteGeneratedAcknowledgeChatRemovalEventsForStatePersistsAcknowledgement(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "generated-chat-removal-ack.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	pool, ok := store.pool.(*sqlitePool)
	if !ok {
		t.Fatal("SQLite store has a non-SQLite pool")
	}
	owner, err := store.CreateUser(ctx, "+15559871903")
	if err != nil {
		t.Fatalf("create removal owner: %v", err)
	}
	const chatID int64 = 93_101
	const authKeyID int64 = 93_102
	if err := messageWriteExec(ctx, store,
		`INSERT INTO chats (id, title, creator_id) VALUES ($1, 'direct acknowledgement', $2)`,
		`INSERT INTO chats (id, title, creator_id) VALUES (?1, 'direct acknowledgement', ?2)`, chatID, owner.ID); err != nil {
		t.Fatalf("insert removal chat: %v", err)
	}
	if _, err := store.q.InsertChatRemovalEvent(ctx, db.InsertChatRemovalEventParams{
		OwnerID: owner.ID, ChatID: chatID, Version: 1,
	}); err != nil {
		t.Fatalf("insert chat removal event: %v", err)
	}
	if err := store.q.MarkChatRemovalEventsIssuedForAuthKey(ctx, db.MarkChatRemovalEventsIssuedForAuthKeyParams{
		OwnerID: owner.ID, AuthKeyID: authKeyID, DifferenceStatePts: 7, DifferenceStateQts: 3,
		DifferenceStateDate: 300, ResumeDate: 250, ChatIds: []int64{chatID},
	}); err != nil {
		t.Fatalf("issue chat removal state: %v", err)
	}
	rows, err := dbsqlite.New(pool.db).AcknowledgeChatRemovalEventsForState(ctx, dbsqlite.AcknowledgeChatRemovalEventsForStateParams{
		OwnerID: owner.ID, AuthKeyID: authKeyID, DifferenceStateDate: 300, RequestPts: 7, RequestQts: 3,
	})
	if err != nil {
		t.Fatalf("acknowledge through generated SQLite method: %v", err)
	}
	if !reflect.DeepEqual(rows, []int64{250}) {
		t.Fatalf("generated acknowledgement resume dates = %v, want [250]", rows)
	}
	var acknowledgedAt int64
	if err := pool.db.QueryRowContext(ctx,
		`SELECT acknowledged_at FROM chat_removal_client_state WHERE owner_id = ?1 AND auth_key_id = ?2 AND chat_id = ?3`,
		owner.ID, authKeyID, chatID,
	).Scan(&acknowledgedAt); err != nil {
		t.Fatalf("read generated acknowledgement state: %v", err)
	}
	if acknowledgedAt <= 0 {
		t.Fatalf("generated acknowledgement timestamp = %d, want persisted acknowledgement", acknowledgedAt)
	}
}

func TestAlbumMessageWriteQueriesMatchPostgres(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx, postgres, sqliteStore := openMessageWritesParityPair(t)

	seed := func(s *Store) (User, User, User, int64) {
		t.Helper()
		owner, err := s.CreateUser(ctx, "+15559871001")
		if err != nil {
			t.Fatalf("create owner: %v", err)
		}
		sender, err := s.CreateUser(ctx, "+15559871002")
		if err != nil {
			t.Fatalf("create sender: %v", err)
		}
		peer, err := s.CreateUser(ctx, "+15559871003")
		if err != nil {
			t.Fatalf("create peer: %v", err)
		}
		const channelID int64 = 91_001
		if err := messageWriteExec(ctx, s,
			`INSERT INTO channels (id, title, creator_id, megagroup) VALUES ($1, $2, $3, true)`,
			`INSERT INTO channels (id, title, creator_id, megagroup) VALUES (?1, ?2, ?3, 1)`,
			channelID, "album parity", owner.ID); err != nil {
			t.Fatalf("insert channel fixture: %v", err)
		}
		if err := messageWriteExec(ctx, s,
			`INSERT INTO channel_state (channel_id, pts, next_local_id) VALUES ($1, 0, 1)`,
			`INSERT INTO channel_state (channel_id, pts, next_local_id) VALUES (?1, 0, 1)`, channelID); err != nil {
			t.Fatalf("insert channel state fixture: %v", err)
		}
		if err := messageWriteExec(ctx, s,
			`INSERT INTO channel_participants (channel_id, user_id, role, join_pts) VALUES ($1, $2, 2, 0)`,
			`INSERT INTO channel_participants (channel_id, user_id, role, join_pts) VALUES (?1, ?2, 2, 0)`, channelID, owner.ID); err != nil {
			t.Fatalf("insert channel participant fixture: %v", err)
		}
		if err := s.q.SetUserHistoryTTL(ctx, db.SetUserHistoryTTLParams{
			UserID: owner.ID, PeerID: peer.ID, TtlPeriod: 86400,
		}); err != nil {
			t.Fatalf("set user history TTL fixture: %v", err)
		}
		if err := messageWriteExec(ctx, s,
			`UPDATE channels SET ttl_period = 86400 WHERE id = $1`,
			`UPDATE channels SET ttl_period = 86400 WHERE id = ?1`, channelID); err != nil {
			t.Fatalf("enable channel history TTL fixture: %v", err)
		}
		return owner, sender, peer, channelID
	}
	postgresOwner, postgresSender, postgresPeer, postgresChannel := seed(postgres)
	sqliteOwner, sqliteSender, sqlitePeer, sqliteChannel := seed(sqliteStore)

	boldEntities, err := EncodeMessageEntities([]PollDescriptionEntity{{
		Type: PollDescriptionEntityBold, Offset: 0, Length: 5,
	}})
	if err != nil {
		t.Fatalf("encode bold album caption entity: %v", err)
	}
	italicEntities, err := EncodeMessageEntities([]PollDescriptionEntity{{
		Type: PollDescriptionEntityItalic, Offset: 1, Length: 3,
	}})
	if err != nil {
		t.Fatalf("encode italic album caption entity: %v", err)
	}
	entities := []string{"", boldEntities, italicEntities}
	insertAlbum := func(s *Store, owner, sender, peer User) {
		t.Helper()
		fileIDs := make([]int64, 3)
		for i := range fileIDs {
			file, err := s.AllocateFile(ctx, owner.ID, 1, "image/jpeg", "album-message.jpg", 1_000)
			if err != nil {
				t.Fatalf("allocate album message file: %v", err)
			}
			fileIDs[i] = file.ID
		}
		arg := db.InsertAlbumMessagesParams{
			OwnerIds: []int64{owner.ID, owner.ID, owner.ID}, LocalIds: []int64{1, 2, 3},
			PeerType: int16(PeerTypeUser), PeerIds: []int64{peer.ID, peer.ID, peer.ID},
			FromID: sender.ID, Texts: []string{"first photo", "second photo", "third photo"},
			Outs: []bool{true, true, true}, RandomIds: []int64{8101, 8102, 8103},
			PeerLocalIds: []int64{11, 12, 13}, FanoutIds: []int64{81001, 81002, 81003},
			FileIds: fileIDs, GroupedID: 9101, Entities: entities,
			ReplyToMsgIds: []int32{0, 0, 0}, QuoteTexts: []string{"", "", ""}, QuoteEntities: []string{"", "", ""}, QuoteOffsets: []int32{-1, -1, -1},
		}
		if err := insertMessageWriteAlbum(t, ctx, s, arg); err != nil {
			t.Fatalf("insert album messages: %v", err)
		}
		if err := insertMessageWriteAlbum(t, ctx, s, db.InsertAlbumMessagesParams{
			OwnerIds: []int64{}, LocalIds: []int64{}, PeerType: int16(PeerTypeUser),
			PeerIds: []int64{}, FromID: sender.ID, Texts: []string{}, Outs: []bool{},
			RandomIds: []int64{}, PeerLocalIds: []int64{}, FanoutIds: []int64{},
			FileIds: []int64{}, GroupedID: 9102, Entities: []string{},
			ReplyToMsgIds: []int32{}, QuoteTexts: []string{}, QuoteEntities: []string{}, QuoteOffsets: []int32{},
		}); err != nil {
			t.Fatalf("insert empty album: %v", err)
		}
	}
	insertAlbum(postgres, postgresOwner, postgresSender, postgresPeer)
	insertAlbum(sqliteStore, sqliteOwner, sqliteSender, sqlitePeer)
	insertAlbumWithMissingTrailingEntity := func(s *Store, owner, sender, peer User) {
		t.Helper()
		fileIDs := make([]int64, 2)
		for i := range fileIDs {
			file, err := s.AllocateFile(ctx, owner.ID, 1, "image/jpeg", "album-message.jpg", 1_000)
			if err != nil {
				t.Fatalf("allocate album message file: %v", err)
			}
			fileIDs[i] = file.ID
		}
		if err := insertMessageWriteAlbum(t, ctx, s, db.InsertAlbumMessagesParams{
			OwnerIds: []int64{owner.ID, owner.ID}, LocalIds: []int64{4, 5},
			PeerType: int16(PeerTypeUser), PeerIds: []int64{peer.ID, peer.ID},
			FromID: sender.ID, Texts: []string{"entity caption", "plain caption"},
			Outs: []bool{true, true}, RandomIds: []int64{8104, 8105},
			PeerLocalIds: []int64{14, 15}, FanoutIds: []int64{81004, 81005},
			FileIds: fileIDs, GroupedID: 9102, Entities: []string{boldEntities},
			ReplyToMsgIds: []int32{0, 0}, QuoteTexts: []string{"", ""}, QuoteEntities: []string{"", ""}, QuoteOffsets: []int32{-1, -1},
		}); err != nil {
			t.Fatalf("insert album with missing trailing entity: %v", err)
		}
	}
	insertAlbumWithMissingTrailingEntity(postgres, postgresOwner, postgresSender, postgresPeer)
	insertAlbumWithMissingTrailingEntity(sqliteStore, sqliteOwner, sqliteSender, sqlitePeer)

	postgresMessages, err := readMessageWriteSnapshots(ctx, postgres, postgresOwner.ID)
	if err != nil {
		t.Fatalf("read Postgres album messages: %v", err)
	}
	sqliteMessages, err := readMessageWriteSnapshots(ctx, sqliteStore, sqliteOwner.ID)
	if err != nil {
		t.Fatalf("read SQLite album messages: %v", err)
	}
	if !reflect.DeepEqual(sqliteMessages, postgresMessages) {
		t.Fatalf("SQLite album messages = %+v, Postgres = %+v", sqliteMessages, postgresMessages)
	}
	for _, dialect := range []struct {
		name     string
		messages []messageWriteSnapshot
	}{
		{name: "Postgres", messages: postgresMessages},
		{name: "SQLite", messages: sqliteMessages},
	} {
		if len(dialect.messages) != 5 ||
			dialect.messages[1].Entities != normalizeMessageWriteJSON(entities[1]) ||
			dialect.messages[3].Entities != normalizeMessageWriteJSON(boldEntities) ||
			dialect.messages[4].Entities != "" {
			t.Errorf("%s album entities = %+v, want five rows with the missing trailing entity stored as NULL", dialect.name, dialect.messages)
		}
	}
	wantBold := []PollDescriptionEntity{{Type: PollDescriptionEntityBold, Offset: 0, Length: 5}}
	for _, dialect := range []struct {
		name     string
		messages []messageWriteSnapshot
	}{
		{name: "Postgres", messages: postgresMessages},
		{name: "SQLite", messages: sqliteMessages},
	} {
		if got := DecodeMessageEntities([]byte(dialect.messages[1].Entities)); !reflect.DeepEqual(got, wantBold) {
			t.Errorf("%s second album caption entities = %#v, want %#v", dialect.name, got, wantBold)
		}
	}
	for _, dialect := range []struct {
		name  string
		store *Store
		owner User
	}{
		{name: "Postgres", store: postgres, owner: postgresOwner},
		{name: "SQLite", store: sqliteStore, owner: sqliteOwner},
	} {
		rows, err := readMessageWriteIntRows(ctx, dialect.store,
			`SELECT (EXTRACT(EPOCH FROM date) * 1000000)::bigint, (EXTRACT(EPOCH FROM expires_at) * 1000000)::bigint FROM messages WHERE owner_id = $1 AND local_id <= 3 ORDER BY local_id`,
			`SELECT date, expires_at FROM messages WHERE owner_id = ?1 AND local_id <= 3 ORDER BY local_id`, 2, dialect.owner.ID)
		if err != nil {
			t.Fatalf("read %s album timestamps: %v", dialect.name, err)
		}
		assertAlbumDatesAndExpiries(t, dialect.name, rows, 3, 86400)
	}

	insertEvents := func(s *Store, owner User) {
		t.Helper()
		if err := insertMessageWriteEvents(t, ctx, s, db.InsertNewMessageEventsParams{
			OwnerIds: []int64{owner.ID, owner.ID, owner.ID}, Pts: []int64{1, 2, 3},
			Type: int16(EventNewMessage), LocalIds: []int64{1, 2, 3},
		}); err != nil {
			t.Fatalf("insert message events: %v", err)
		}
		if err := insertMessageWriteEvents(t, ctx, s, db.InsertNewMessageEventsParams{}); err != nil {
			t.Fatalf("insert empty message events: %v", err)
		}
	}
	insertEvents(postgres, postgresOwner)
	insertEvents(sqliteStore, sqliteOwner)
	postgresEvents, err := readMessageWriteIntRows(ctx, postgres,
		`SELECT owner_id, pts, type, local_id FROM message_events WHERE owner_id = $1 ORDER BY pts`,
		`SELECT owner_id, pts, type, local_id FROM message_events WHERE owner_id = ?1 ORDER BY pts`, 4, postgresOwner.ID)
	if err != nil {
		t.Fatalf("read Postgres message events: %v", err)
	}
	sqliteEvents, err := readMessageWriteIntRows(ctx, sqliteStore,
		`SELECT owner_id, pts, type, local_id FROM message_events WHERE owner_id = $1 ORDER BY pts`,
		`SELECT owner_id, pts, type, local_id FROM message_events WHERE owner_id = ?1 ORDER BY pts`, 4, sqliteOwner.ID)
	if err != nil {
		t.Fatalf("read SQLite message events: %v", err)
	}
	if !reflect.DeepEqual(sqliteEvents, postgresEvents) {
		t.Fatalf("SQLite message events = %v, Postgres = %v", sqliteEvents, postgresEvents)
	}

	insertChannelAlbum := func(s *Store, owner, sender User, channelID int64) {
		t.Helper()
		fileIDs := make([]int64, 3)
		for i := range fileIDs {
			file, err := s.AllocateFile(ctx, owner.ID, 1, "image/jpeg", "album.jpg", 1_000)
			if err != nil {
				t.Fatalf("allocate album file: %v", err)
			}
			fileIDs[i] = file.ID
		}
		if err := insertMessageWriteChannelAlbum(t, ctx, s, db.InsertChannelAlbumMessagesParams{
			ChannelID: channelID, LocalIds: []int64{1, 2, 3}, FromID: sender.ID,
			Texts:     []string{"first post", "second post", "third post"},
			RandomIds: []int64{8201, 8202, 8203}, FileIds: fileIDs,
			GroupedID: 9201, PostAuthor: nil, Entities: entities,
		}); err != nil {
			t.Fatalf("insert channel album: %v", err)
		}
		if err := insertMessageWriteChannelEvents(t, ctx, s, db.InsertChannelNewMessageEventsParams{
			ChannelID: channelID, Pts: []int64{11, 12, 13}, Type: int16(EventNewMessage),
			LocalIds: []int64{1, 2, 3},
		}); err != nil {
			t.Fatalf("insert channel album events: %v", err)
		}
		if err := insertMessageWriteChannelEvents(t, ctx, s, db.InsertChannelNewMessageEventsParams{}); err != nil {
			t.Fatalf("insert empty channel events: %v", err)
		}
		marked, err := s.q.UpdateChannelPostMarker(ctx, db.UpdateChannelPostMarkerParams{
			ChannelID: channelID, UserID: owner.ID,
		})
		if err != nil {
			t.Fatalf("update channel post marker: %v", err)
		}
		if marked != 1 {
			t.Fatalf("channel post marker updated %d rows, want 1", marked)
		}
		marked, err = s.q.UpdateChannelPostMarker(ctx, db.UpdateChannelPostMarkerParams{
			ChannelID: channelID, UserID: sender.ID,
		})
		if err != nil {
			t.Fatalf("update non-member channel post marker: %v", err)
		}
		if marked != 0 {
			t.Fatalf("non-member channel post marker updated %d rows, want 0", marked)
		}
		markers, err := readMessageWriteIntRows(ctx, s,
			`SELECT channel_id, user_id FROM channel_post_markers WHERE channel_id = $1 AND user_id = $2`,
			`SELECT channel_id, user_id FROM channel_post_markers WHERE channel_id = ?1 AND user_id = ?2`, 2,
			channelID, sender.ID)
		if err != nil {
			t.Fatalf("read non-member channel post markers: %v", err)
		}
		if len(markers) != 0 {
			t.Fatalf("non-member channel post marker rows = %v, want none", markers)
		}
	}
	insertChannelAlbum(postgres, postgresOwner, postgresSender, postgresChannel)
	insertChannelAlbum(sqliteStore, sqliteOwner, sqliteSender, sqliteChannel)
	insertChannelAlbumWithMissingTrailingEntity := func(s *Store, owner, sender User, channelID int64) {
		t.Helper()
		fileIDs := make([]int64, 2)
		for i := range fileIDs {
			file, err := s.AllocateFile(ctx, owner.ID, 1, "image/jpeg", "album.jpg", 1_000)
			if err != nil {
				t.Fatalf("allocate channel album file: %v", err)
			}
			fileIDs[i] = file.ID
		}
		if err := insertMessageWriteChannelAlbum(t, ctx, s, db.InsertChannelAlbumMessagesParams{
			ChannelID: channelID, LocalIds: []int64{4, 5}, FromID: sender.ID,
			Texts: []string{"entity post", "plain post"}, RandomIds: []int64{8204, 8205},
			FileIds: fileIDs, GroupedID: 9202, Entities: []string{boldEntities},
		}); err != nil {
			t.Fatalf("insert channel album with missing trailing entity: %v", err)
		}
	}
	insertChannelAlbumWithMissingTrailingEntity(postgres, postgresOwner, postgresSender, postgresChannel)
	insertChannelAlbumWithMissingTrailingEntity(sqliteStore, sqliteOwner, sqliteSender, sqliteChannel)
	insertChannelAlbumWithShortFileIDs := func(s *Store, owner, sender User, channelID int64) []int64 {
		t.Helper()
		fileIDs := make([]int64, 2)
		for i := range fileIDs {
			file, err := s.AllocateFile(ctx, owner.ID, 1, "image/jpeg", "album.jpg", 1_000)
			if err != nil {
				t.Fatalf("allocate channel album file: %v", err)
			}
			fileIDs[i] = file.ID
		}
		if err := insertMessageWriteChannelAlbum(t, ctx, s, db.InsertChannelAlbumMessagesParams{
			ChannelID: channelID, LocalIds: []int64{6, 7}, FromID: sender.ID,
			Texts: []string{"file post", "file post"}, RandomIds: []int64{8206, 8207},
			FileIds: fileIDs, GroupedID: 9203, Entities: []string{"", ""},
		}); err != nil {
			t.Fatalf("insert channel album with complete file IDs: %v", err)
		}
		if err := insertMessageWriteChannelAlbum(t, ctx, s, db.InsertChannelAlbumMessagesParams{
			ChannelID: channelID, LocalIds: []int64{8, 9}, FromID: sender.ID,
			Texts: []string{"short file post", "short file post tail"}, RandomIds: []int64{8208, 8209},
			FileIds: fileIDs[:1], GroupedID: 9204, Entities: []string{"", ""},
		}); err != nil {
			t.Fatalf("insert channel album with short file IDs: %v", err)
		}
		return fileIDs
	}
	postgresChannelFileIDs := insertChannelAlbumWithShortFileIDs(postgres, postgresOwner, postgresSender, postgresChannel)
	sqliteChannelFileIDs := insertChannelAlbumWithShortFileIDs(sqliteStore, sqliteOwner, sqliteSender, sqliteChannel)
	postgresChannelRows, err := readChannelAlbumWriteSnapshots(ctx, postgres, postgresChannel)
	if err != nil {
		t.Fatalf("read Postgres channel album: %v", err)
	}
	sqliteChannelRows, err := readChannelAlbumWriteSnapshots(ctx, sqliteStore, sqliteChannel)
	if err != nil {
		t.Fatalf("read SQLite channel album: %v", err)
	}
	if !reflect.DeepEqual(sqliteChannelRows, postgresChannelRows) {
		t.Fatalf("SQLite channel album = %+v, Postgres = %+v", sqliteChannelRows, postgresChannelRows)
	}
	postgresChannelBefore := append([]channelAlbumWriteSnapshot(nil), postgresChannelRows...)
	sqliteChannelBefore := append([]channelAlbumWriteSnapshot(nil), sqliteChannelRows...)
	if err := insertMessageWriteChannelAlbum(t, ctx, postgres, db.InsertChannelAlbumMessagesParams{}); err != nil {
		t.Fatalf("insert empty Postgres channel album: %v", err)
	}
	if err := insertMessageWriteChannelAlbum(t, ctx, sqliteStore, db.InsertChannelAlbumMessagesParams{}); err != nil {
		t.Fatalf("insert empty SQLite channel album: %v", err)
	}
	postgresChannelRows, err = readChannelAlbumWriteSnapshots(ctx, postgres, postgresChannel)
	if err != nil {
		t.Fatalf("read Postgres channel album after empty insert: %v", err)
	}
	sqliteChannelRows, err = readChannelAlbumWriteSnapshots(ctx, sqliteStore, sqliteChannel)
	if err != nil {
		t.Fatalf("read SQLite channel album after empty insert: %v", err)
	}
	if !reflect.DeepEqual(postgresChannelRows, postgresChannelBefore) || !reflect.DeepEqual(sqliteChannelRows, sqliteChannelBefore) {
		t.Fatalf("empty channel album insert changed rows: Postgres before=%+v after=%+v; SQLite before=%+v after=%+v",
			postgresChannelBefore, postgresChannelRows, sqliteChannelBefore, sqliteChannelRows)
	}
	if !reflect.DeepEqual(sqliteChannelRows, postgresChannelRows) {
		t.Fatalf("rows after empty channel album insert differ: SQLite=%+v Postgres=%+v", sqliteChannelRows, postgresChannelRows)
	}
	for _, dialect := range []struct {
		name string
		rows []channelAlbumWriteSnapshot
	}{
		{name: "Postgres", rows: postgresChannelRows},
		{name: "SQLite", rows: sqliteChannelRows},
	} {
		if len(dialect.rows) != 9 {
			t.Errorf("%s channel album row count = %d, want 9", dialect.name, len(dialect.rows))
			continue
		}
		if dialect.rows[3].Entities != normalizeMessageWriteJSON(boldEntities) ||
			dialect.rows[4].Entities != "" {
			t.Errorf("%s channel album entities = %+v, want nine rows with the missing trailing entity stored as NULL", dialect.name, dialect.rows)
		}
	}
	for _, fixture := range []struct {
		name    string
		rows    []channelAlbumWriteSnapshot
		fileIDs []int64
	}{
		{name: "Postgres", rows: postgresChannelRows, fileIDs: postgresChannelFileIDs},
		{name: "SQLite", rows: sqliteChannelRows, fileIDs: sqliteChannelFileIDs},
	} {
		if len(fixture.rows) != 9 {
			continue
		}
		if fixture.rows[5].FileIDNull || fixture.rows[5].FileID != fixture.fileIDs[0] ||
			fixture.rows[6].FileIDNull || fixture.rows[6].FileID != fixture.fileIDs[1] ||
			fixture.rows[7].FileIDNull || fixture.rows[7].FileID != fixture.fileIDs[0] ||
			!fixture.rows[8].FileIDNull {
			t.Errorf("%s channel album file IDs = %+v, want complete IDs followed by a nullable missing tail", fixture.name, fixture.rows[5:])
		}
	}
	for _, dialect := range []struct {
		name  string
		store *Store
		id    int64
	}{
		{name: "Postgres", store: postgres, id: postgresChannel},
		{name: "SQLite", store: sqliteStore, id: sqliteChannel},
	} {
		rows, err := readMessageWriteIntRows(ctx, dialect.store,
			`SELECT (EXTRACT(EPOCH FROM date) * 1000000)::bigint, (EXTRACT(EPOCH FROM expires_at) * 1000000)::bigint FROM channel_messages WHERE channel_id = $1 AND local_id <= 3 ORDER BY local_id`,
			`SELECT date, expires_at FROM channel_messages WHERE channel_id = ?1 AND local_id <= 3 ORDER BY local_id`, 2, dialect.id)
		if err != nil {
			t.Fatalf("read %s channel album timestamps: %v", dialect.name, err)
		}
		assertAlbumDatesAndExpiries(t, dialect.name+" channel", rows, 3, 86400)
	}
	postgresChannelEvents, err := readMessageWriteIntRows(ctx, postgres,
		`SELECT channel_id, pts, type, local_id FROM channel_events WHERE channel_id = $1 ORDER BY pts`,
		`SELECT channel_id, pts, type, local_id FROM channel_events WHERE channel_id = ?1 ORDER BY pts`, 4, postgresChannel)
	if err != nil {
		t.Fatalf("read Postgres channel events: %v", err)
	}
	sqliteChannelEvents, err := readMessageWriteIntRows(ctx, sqliteStore,
		`SELECT channel_id, pts, type, local_id FROM channel_events WHERE channel_id = $1 ORDER BY pts`,
		`SELECT channel_id, pts, type, local_id FROM channel_events WHERE channel_id = ?1 ORDER BY pts`, 4, sqliteChannel)
	if err != nil {
		t.Fatalf("read SQLite channel events: %v", err)
	}
	if !reflect.DeepEqual(sqliteChannelEvents, postgresChannelEvents) {
		t.Fatalf("SQLite channel events = %v, Postgres = %v", sqliteChannelEvents, postgresChannelEvents)
	}
	postgresMarkerIdentities, err := readMessageWriteIntRows(ctx, postgres,
		`SELECT channel_id, user_id FROM channel_post_markers ORDER BY channel_id, user_id`,
		`SELECT channel_id, user_id FROM channel_post_markers ORDER BY channel_id, user_id`, 2)
	if err != nil {
		t.Fatalf("read Postgres channel post marker identities: %v", err)
	}
	sqliteMarkerIdentities, err := readMessageWriteIntRows(ctx, sqliteStore,
		`SELECT channel_id, user_id FROM channel_post_markers ORDER BY channel_id, user_id`,
		`SELECT channel_id, user_id FROM channel_post_markers ORDER BY channel_id, user_id`, 2)
	if err != nil {
		t.Fatalf("read SQLite channel post marker identities: %v", err)
	}
	if !reflect.DeepEqual(sqliteMarkerIdentities, postgresMarkerIdentities) || len(sqliteMarkerIdentities) != 1 {
		t.Fatalf("channel post marker identities: SQLite=%v Postgres=%v, want one matching participant row", sqliteMarkerIdentities, postgresMarkerIdentities)
	}
	postgresMarkers, err := readMessageWriteIntRows(ctx, postgres,
		`SELECT marker.channel_id, marker.user_id,
		        (EXTRACT(EPOCH FROM marker.last_post_at) * 1000000)::bigint,
		        (EXTRACT(EPOCH FROM participant.last_post_at) * 1000000)::bigint
		 FROM channel_post_markers AS marker
		 JOIN channel_participants AS participant USING (channel_id, user_id)
		 WHERE marker.channel_id = $1 AND marker.user_id = $2`,
		`SELECT marker.channel_id, marker.user_id, marker.last_post_at, participant.last_post_at
		 FROM channel_post_markers AS marker
		 JOIN channel_participants AS participant USING (channel_id, user_id)
		 WHERE marker.channel_id = ?1 AND marker.user_id = ?2`, 4, postgresChannel, postgresOwner.ID)
	if err != nil {
		t.Fatalf("read Postgres channel post marker timestamps: %v", err)
	}
	sqliteMarkers, err := readMessageWriteIntRows(ctx, sqliteStore,
		`SELECT marker.channel_id, marker.user_id,
		        (EXTRACT(EPOCH FROM marker.last_post_at) * 1000000)::bigint,
		        (EXTRACT(EPOCH FROM participant.last_post_at) * 1000000)::bigint
		 FROM channel_post_markers AS marker
		 JOIN channel_participants AS participant USING (channel_id, user_id)
		 WHERE marker.channel_id = $1 AND marker.user_id = $2`,
		`SELECT marker.channel_id, marker.user_id, marker.last_post_at, participant.last_post_at
		 FROM channel_post_markers AS marker
		 JOIN channel_participants AS participant USING (channel_id, user_id)
		 WHERE marker.channel_id = ?1 AND marker.user_id = ?2`, 4, sqliteChannel, sqliteOwner.ID)
	if err != nil {
		t.Fatalf("read SQLite channel post marker timestamps: %v", err)
	}
	if len(postgresMarkers) != 1 || len(sqliteMarkers) != 1 {
		t.Fatalf("channel post marker rows: SQLite=%v Postgres=%v, want one row each", sqliteMarkers, postgresMarkers)
	}
	for _, marker := range []struct {
		name string
		row  []int64
	}{
		{name: "Postgres", row: postgresMarkers[0]},
		{name: "SQLite", row: sqliteMarkers[0]},
	} {
		if marker.row[2] <= 0 || marker.row[2] != marker.row[3] {
			t.Errorf("%s channel post marker row = %v, want a positive timestamp matching participant last_post_at", marker.name, marker.row)
		}
	}
	if sqliteMarkers[0][0] != postgresMarkers[0][0] || sqliteMarkers[0][1] != postgresMarkers[0][1] {
		t.Fatalf("channel post marker identity: SQLite=%v Postgres=%v", sqliteMarkers[0][:2], postgresMarkers[0][:2])
	}
	markerTimeDelta := postgresMarkers[0][2] - sqliteMarkers[0][2]
	if markerTimeDelta < 0 {
		markerTimeDelta = -markerTimeDelta
	}
	const maxChannelMarkerClockSkewMicros int64 = 5_000_000
	if markerTimeDelta > maxChannelMarkerClockSkewMicros {
		t.Fatalf("channel post marker timestamps differ: SQLite=%v Postgres=%v, delta %d microseconds exceeds %d microseconds",
			sqliteMarkers[0], postgresMarkers[0], markerTimeDelta, maxChannelMarkerClockSkewMicros)
	}

	upsertDialogs := func(s *Store, owner, peer User) error {
		return upsertMessageWriteDialogs(t, ctx, s, db.UpsertDialogsParams{
			OwnerIds: []int64{owner.ID, peer.ID}, PeerType: int16(PeerTypeUser),
			PeerIds: []int64{peer.ID, owner.ID}, TopMessages: []int64{3, 5},
			UnreadCounts: []int32{1, 2},
		})
	}
	if err := upsertDialogs(postgres, postgresOwner, postgresPeer); err != nil {
		t.Fatalf("upsert Postgres dialogs: %v", err)
	}
	if err := upsertDialogs(sqliteStore, sqliteOwner, sqlitePeer); err != nil {
		t.Fatalf("upsert SQLite dialogs: %v", err)
	}
	postgresDialogs, err := readMessageWriteIntRows(ctx, postgres,
		`SELECT owner_id, peer_type, peer_id, top_message, unread_count FROM dialogs ORDER BY owner_id, peer_type, peer_id`,
		`SELECT owner_id, peer_type, peer_id, top_message, unread_count FROM dialogs ORDER BY owner_id, peer_type, peer_id`, 5)
	if err != nil {
		t.Fatalf("read Postgres dialogs: %v", err)
	}
	sqliteDialogs, err := readMessageWriteIntRows(ctx, sqliteStore,
		`SELECT owner_id, peer_type, peer_id, top_message, unread_count FROM dialogs ORDER BY owner_id, peer_type, peer_id`,
		`SELECT owner_id, peer_type, peer_id, top_message, unread_count FROM dialogs ORDER BY owner_id, peer_type, peer_id`, 5)
	if err != nil {
		t.Fatalf("read SQLite dialogs: %v", err)
	}
	if !reflect.DeepEqual(sqliteDialogs, postgresDialogs) {
		t.Fatalf("SQLite dialogs = %v, Postgres = %v", sqliteDialogs, postgresDialogs)
	}
	updateDialogs := func(s *Store, owner, peer User) error {
		return upsertMessageWriteDialogs(t, ctx, s, db.UpsertDialogsParams{
			OwnerIds: []int64{owner.ID, peer.ID}, PeerType: int16(PeerTypeUser),
			PeerIds: []int64{peer.ID, owner.ID}, TopMessages: []int64{8, 10},
			UnreadCounts: []int32{2, 3},
		})
	}
	if err := updateDialogs(postgres, postgresOwner, postgresPeer); err != nil {
		t.Fatalf("update Postgres dialogs: %v", err)
	}
	if err := updateDialogs(sqliteStore, sqliteOwner, sqlitePeer); err != nil {
		t.Fatalf("update SQLite dialogs: %v", err)
	}
	postgresDialogs, err = readMessageWriteIntRows(ctx, postgres,
		`SELECT owner_id, peer_type, peer_id, top_message, unread_count FROM dialogs ORDER BY owner_id, peer_type, peer_id`,
		`SELECT owner_id, peer_type, peer_id, top_message, unread_count FROM dialogs ORDER BY owner_id, peer_type, peer_id`, 5)
	if err != nil {
		t.Fatalf("read updated Postgres dialogs: %v", err)
	}
	sqliteDialogs, err = readMessageWriteIntRows(ctx, sqliteStore,
		`SELECT owner_id, peer_type, peer_id, top_message, unread_count FROM dialogs ORDER BY owner_id, peer_type, peer_id`,
		`SELECT owner_id, peer_type, peer_id, top_message, unread_count FROM dialogs ORDER BY owner_id, peer_type, peer_id`, 5)
	if err != nil {
		t.Fatalf("read updated SQLite dialogs: %v", err)
	}
	if !reflect.DeepEqual(sqliteDialogs, postgresDialogs) || len(sqliteDialogs) != 2 || sqliteDialogs[0][3] != 8 || sqliteDialogs[0][4] != 3 || sqliteDialogs[1][3] != 10 || sqliteDialogs[1][4] != 5 {
		t.Fatalf("updated dialogs: SQLite=%v Postgres=%v, want advanced top messages and accumulated unread counts", sqliteDialogs, postgresDialogs)
	}
	postgresDialogsBefore := append([][]int64(nil), postgresDialogs...)
	sqliteDialogsBefore := append([][]int64(nil), sqliteDialogs...)
	if err := upsertMessageWriteDialogs(t, ctx, postgres, db.UpsertDialogsParams{}); err != nil {
		t.Fatalf("upsert empty Postgres dialogs: %v", err)
	}
	if err := upsertMessageWriteDialogs(t, ctx, sqliteStore, db.UpsertDialogsParams{}); err != nil {
		t.Fatalf("upsert empty SQLite dialogs: %v", err)
	}
	postgresDialogs, err = readMessageWriteIntRows(ctx, postgres,
		`SELECT owner_id, peer_type, peer_id, top_message, unread_count FROM dialogs ORDER BY owner_id, peer_type, peer_id`,
		`SELECT owner_id, peer_type, peer_id, top_message, unread_count FROM dialogs ORDER BY owner_id, peer_type, peer_id`, 5)
	if err != nil {
		t.Fatalf("read Postgres dialogs after empty upsert: %v", err)
	}
	sqliteDialogs, err = readMessageWriteIntRows(ctx, sqliteStore,
		`SELECT owner_id, peer_type, peer_id, top_message, unread_count FROM dialogs ORDER BY owner_id, peer_type, peer_id`,
		`SELECT owner_id, peer_type, peer_id, top_message, unread_count FROM dialogs ORDER BY owner_id, peer_type, peer_id`, 5)
	if err != nil {
		t.Fatalf("read SQLite dialogs after empty upsert: %v", err)
	}
	if !reflect.DeepEqual(postgresDialogs, postgresDialogsBefore) || !reflect.DeepEqual(sqliteDialogs, sqliteDialogsBefore) {
		t.Fatalf("empty dialog upsert changed rows: Postgres before=%v after=%v; SQLite before=%v after=%v",
			postgresDialogsBefore, postgresDialogs, sqliteDialogsBefore, sqliteDialogs)
	}
	if !reflect.DeepEqual(sqliteDialogs, postgresDialogs) {
		t.Fatalf("rows after empty dialog upsert differ: SQLite=%v Postgres=%v", sqliteDialogs, postgresDialogs)
	}
	duplicateDialogs := db.UpsertDialogsParams{
		OwnerIds: []int64{postgresOwner.ID, postgresOwner.ID}, PeerType: int16(PeerTypeUser),
		PeerIds: []int64{postgresPeer.ID, postgresPeer.ID}, TopMessages: []int64{7, 8},
		UnreadCounts: []int32{1, 1},
	}
	postgresTx, err := postgres.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin duplicate-dialog transaction: %v", err)
	}
	defer func() {
		if err := postgresTx.Rollback(ctx); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Errorf("rollback duplicate-dialog transaction: %v", err)
		}
	}()
	postgresDuplicateErr := postgres.queriesForTx(postgresTx).UpsertDialogs(ctx, duplicateDialogs)
	duplicateDialogs.OwnerIds = []int64{sqliteOwner.ID, sqliteOwner.ID}
	duplicateDialogs.PeerIds = []int64{sqlitePeer.ID, sqlitePeer.ID}
	sqliteDuplicateErr := sqliteStore.q.UpsertDialogs(ctx, duplicateDialogs)
	if postgresDuplicateErr == nil || sqliteDuplicateErr == nil {
		t.Fatalf("duplicate dialog keys: SQLite error=%v, Postgres error=%v; both must reject duplicates", sqliteDuplicateErr, postgresDuplicateErr)
	}
	var transactionStillUsable int
	if err := postgresTx.QueryRow(ctx, `SELECT 1`).Scan(&transactionStillUsable); err == nil {
		t.Fatal("Postgres transaction remained committable after a duplicate-key batch")
	}

	stickerDocumentID := int64(-916)
	botEventFixtures := []struct {
		name              string
		localID           int64
		pts               int64
		message           string
		nonHumanSender    bool
		out               bool
		actionType        int16
		fileID            int64
		stickerDocumentID *int64
	}{
		{name: "eligible", localID: 10, pts: 4, message: "incoming bot event"},
		{name: "outgoing", localID: 11, pts: 5, message: "outgoing bot event", out: true},
		{name: "deleted", localID: 12, pts: 6, message: "deleted bot event"},
		{name: "expired", localID: 13, pts: 7, message: "expired bot event"},
		{name: "action", localID: 14, pts: 8, message: "action bot event", actionType: 1},
		{name: "file", localID: 15, pts: 9, message: "file bot event", fileID: 915},
		{name: "sticker", localID: 16, pts: 10, message: "sticker bot event", stickerDocumentID: &stickerDocumentID},
		{name: "poll copy", localID: 17, pts: 11, message: "poll bot event"},
		{name: "empty text", localID: 18, pts: 12},
		{name: "non-human sender", localID: 19, pts: 13, message: "bot sender event", nonHumanSender: true},
	}
	insertBotEvents := func(pairName string, s *Store, owner, sender User) {
		t.Helper()
		botSenderID, err := s.q.CreateBotUser(ctx, "bot event sender")
		if err != nil {
			t.Fatalf("create %s bot event sender: %v", pairName, err)
		}
		ownerIDs := make([]int64, 0, len(botEventFixtures))
		pts := make([]int64, 0, len(botEventFixtures))
		localIDs := make([]int64, 0, len(botEventFixtures))
		for _, fixture := range botEventFixtures {
			fromID := sender.ID
			if fixture.nonHumanSender {
				fromID = botSenderID
			}
			if err := s.q.InsertMessage(ctx, db.InsertMessageParams{
				OwnerID: owner.ID, LocalID: fixture.localID, PeerType: int16(PeerTypeUser),
				PeerID: fromID, FromID: fromID, Message: fixture.message, Out: fixture.out,
				RandomID: 8100 + fixture.localID, ActionType: fixture.actionType,
				FileID: fixture.fileID, StickerDocumentID: fixture.stickerDocumentID,
			}); err != nil {
				t.Fatalf("insert %s %s message: %v", pairName, fixture.name, err)
			}
			ownerIDs = append(ownerIDs, owner.ID)
			pts = append(pts, fixture.pts)
			localIDs = append(localIDs, fixture.localID)
		}
		dateSQL := `UPDATE messages SET date = '2026-01-02T03:04:05Z' WHERE owner_id = $1 AND local_id BETWEEN 10 AND 19`
		if _, ok := s.pool.(*sqlitePool); ok {
			dateSQL = `UPDATE messages SET date = 1767323045000000 WHERE owner_id = ?1 AND local_id BETWEEN 10 AND 19`
		}
		if _, err := s.pool.Exec(ctx, dateSQL, owner.ID); err != nil {
			t.Fatalf("set %s bot event timestamps: %v", pairName, err)
		}
		if err := messageWriteExec(ctx, s,
			`UPDATE messages SET deleted = true WHERE owner_id = $1 AND local_id = $2`,
			`UPDATE messages SET deleted = 1 WHERE owner_id = ?1 AND local_id = ?2`, owner.ID, int64(12)); err != nil {
			t.Fatalf("mark %s deleted bot event: %v", pairName, err)
		}
		if err := messageWriteExec(ctx, s,
			`UPDATE messages SET expires_at = '2020-01-01T00:00:00Z' WHERE owner_id = $1 AND local_id = $2`,
			`UPDATE messages SET expires_at = 1577836800000000 WHERE owner_id = ?1 AND local_id = ?2`, owner.ID, int64(13)); err != nil {
			t.Fatalf("expire %s bot event: %v", pairName, err)
		}
		poll, err := s.q.InsertPoll(ctx, db.InsertPollParams{
			ID: 81_017, CreatorID: owner.ID, SourceLocalID: 17,
			Question: []byte("poll copy"), DescriptionEntities: `{"version":1,"entities":[]}`,
		})
		if err != nil {
			t.Fatalf("insert %s bot event poll: %v", pairName, err)
		}
		if _, err := s.q.InsertPollMessageCopy(ctx, db.InsertPollMessageCopyParams{
			OwnerID: owner.ID, LocalID: 17, PollID: poll.ID,
		}); err != nil {
			t.Fatalf("insert %s bot event poll copy: %v", pairName, err)
		}
		if err := insertMessageWriteEvents(t, ctx, s, db.InsertNewMessageEventsParams{
			OwnerIds: ownerIDs, Pts: pts, Type: int16(EventNewMessage), LocalIds: localIDs,
		}); err != nil {
			t.Fatalf("insert %s bot events: %v", pairName, err)
		}
	}
	insertBotEvents("Postgres", postgres, postgresOwner, postgresSender)
	insertBotEvents("SQLite", sqliteStore, sqliteOwner, sqliteSender)

	assertBotEventEligibility := func(name string, owner User, rows []db.BotMessageEventsRow) {
		for i, fixture := range botEventFixtures {
			var found *db.BotMessageEventsRow
			for i := range rows {
				if rows[i].Pts == fixture.pts {
					found = &rows[i]
					break
				}
			}
			if found == nil {
				t.Errorf("%s %s event at pts %d is missing from the bounded event window", name, fixture.name, fixture.pts)
				continue
			}
			if i == 0 {
				if found.MessageOwnerID != owner.ID || found.MessageLocalID != fixture.localID ||
					found.MessageText != fixture.message || !found.HasHumanSender || found.SenderID == 0 {
					t.Errorf("%s eligible event did not retain its message: %+v", name, *found)
				}
				continue
			}
			if fixture.nonHumanSender {
				if found.MessageOwnerID != owner.ID || found.MessageLocalID != fixture.localID ||
					found.MessageText != fixture.message || found.HasHumanSender || found.SenderID != 0 {
					t.Errorf("%s non-human sender event differs from PostgreSQL query semantics: %+v", name, *found)
				}
				continue
			}
			if found.MessageOwnerID != 0 || found.MessageLocalID != 0 || found.MessageText != "" ||
				found.MessageFromID != 0 || found.HasHumanSender || found.SenderID != 0 {
				t.Errorf("%s %s event exposed ineligible message data: %+v", name, fixture.name, *found)
			}
		}
	}
	postgresBotEvents, err := postgres.q.BotMessageEvents(ctx, db.BotMessageEventsParams{
		OwnerID: postgresOwner.ID, FromPts: 1, Lim: 20,
	})
	if err != nil {
		t.Fatalf("read Postgres bot events: %v", err)
	}
	sqliteBotEvents, err := sqliteStore.q.BotMessageEvents(ctx, db.BotMessageEventsParams{
		OwnerID: sqliteOwner.ID, FromPts: 1, Lim: 20,
	})
	if err != nil {
		t.Fatalf("read SQLite bot events: %v", err)
	}
	assertBotEventEligibility("Postgres", postgresOwner, postgresBotEvents)
	assertBotEventEligibility("SQLite", sqliteOwner, sqliteBotEvents)
	for i := range postgresBotEvents {
		postgresBotEvents[i].MessageDate.Time = postgresBotEvents[i].MessageDate.Time.UTC().Round(0)
		sqliteBotEvents[i].MessageDate.Time = sqliteBotEvents[i].MessageDate.Time.UTC().Round(0)
	}
	if !reflect.DeepEqual(sqliteBotEvents, postgresBotEvents) {
		t.Fatalf("SQLite bot events = %+v, Postgres = %+v", sqliteBotEvents, postgresBotEvents)
	}
}

func TestAlbumRowsWriteInterleavedOwnerCopiesMatchPostgres(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx, postgres, sqliteStore := openMessageWritesParityPair(t)

	type albumFixture struct {
		sender    User
		recipient User
		files     []int64
		texts     []string
		entities  []string
		rows      albumRows
	}
	seed := func(s *Store) albumFixture {
		t.Helper()
		sender, err := s.CreateUser(ctx, "+15559871501")
		if err != nil {
			t.Fatalf("create album sender: %v", err)
		}
		recipient, err := s.CreateUser(ctx, "+15559871502")
		if err != nil {
			t.Fatalf("create album recipient: %v", err)
		}
		bold, err := EncodeMessageEntities([]PollDescriptionEntity{{
			Type: PollDescriptionEntityBold, Offset: 0, Length: 5,
		}})
		if err != nil {
			t.Fatalf("encode album bold entities: %v", err)
		}
		italic, err := EncodeMessageEntities([]PollDescriptionEntity{{
			Type: PollDescriptionEntityItalic, Offset: 1, Length: 3,
		}})
		if err != nil {
			t.Fatalf("encode album italic entities: %v", err)
		}
		entities := []string{"", bold, italic}
		texts := []string{"first", "second", "third"}
		files := make([]int64, len(texts))
		for i := range files {
			file, err := s.AllocateFile(ctx, sender.ID, 1, "image/jpeg", "album-copy.jpg", 1_000)
			if err != nil {
				t.Fatalf("allocate album file %d: %v", i, err)
			}
			files[i] = file.ID
		}

		var rows albumRows
		for i := range texts {
			senderLocal := int64(101 + i)
			recipientLocal := int64(201 + i)
			rows.add(sender.ID, senderLocal, recipient.ID, int64(3101+i), recipientLocal,
				0, files[i], int64(11+i), texts[i], entities[i], true, 0, Quote{})
			rows.add(recipient.ID, recipientLocal, sender.ID, 0, senderLocal,
				0, files[i], int64(21+i), texts[i], entities[i], false, 0, Quote{})
		}
		return albumFixture{sender: sender, recipient: recipient, files: files, texts: texts, entities: entities, rows: rows}
	}
	postgresFixture := seed(postgres)
	sqliteFixture := seed(sqliteStore)
	write := func(s *Store, fixture albumFixture) {
		t.Helper()
		if err := withMessageWriteTransaction(t, ctx, s, func(q Querier) error {
			return fixture.rows.write(ctx, q, PeerTypeUser, fixture.sender.ID, 98_001)
		}); err != nil {
			t.Fatalf("write album copies: %v", err)
		}
	}
	write(postgres, postgresFixture)
	write(sqliteStore, sqliteFixture)

	assertOwnerCopies := func(name string, s *Store, fixture albumFixture, senderCopy bool) []messageWriteSnapshot {
		t.Helper()
		owner, peer := fixture.sender.ID, fixture.recipient.ID
		localBase, peerLocalBase, out := int64(101), int64(201), int64(1)
		if !senderCopy {
			owner, peer = fixture.recipient.ID, fixture.sender.ID
			localBase, peerLocalBase, out = 201, 101, 0
		}
		messages, err := readMessageWriteSnapshots(ctx, s, owner)
		if err != nil {
			t.Fatalf("read %s album copies for owner %d: %v", name, owner, err)
		}
		if len(messages) != 3 {
			t.Fatalf("%s album copies for owner %d = %+v, want three rows", name, owner, messages)
		}
		for i, message := range messages {
			wantRandomID := int64(0)
			if senderCopy {
				wantRandomID = int64(3101 + i)
			}
			if message.PeerID != peer || message.LocalID != localBase+int64(i) ||
				message.PeerLocalID != peerLocalBase+int64(i) || message.Out != out ||
				message.RandomID != wantRandomID || message.FileID != fixture.files[i] ||
				message.Text != fixture.texts[i] || message.Entities != normalizeMessageWriteJSON(fixture.entities[i]) {
				t.Fatalf("%s album copy for owner %d item %d = %+v", name, owner, i, message)
			}
		}
		return messages
	}
	for _, copies := range []struct {
		name       string
		senderCopy bool
	}{
		{name: "sender", senderCopy: true},
		{name: "recipient", senderCopy: false},
	} {
		postgresMessages := assertOwnerCopies("Postgres "+copies.name, postgres, postgresFixture, copies.senderCopy)
		sqliteMessages := assertOwnerCopies("SQLite "+copies.name, sqliteStore, sqliteFixture, copies.senderCopy)
		if !reflect.DeepEqual(sqliteMessages, postgresMessages) {
			t.Fatalf("%s album copies differ: SQLite=%+v Postgres=%+v", copies.name, sqliteMessages, postgresMessages)
		}
	}
	readEvents := func(name string, s *Store, fixture albumFixture) [][]int64 {
		t.Helper()
		events, err := readMessageWriteIntRows(ctx, s,
			`SELECT owner_id, pts, type, local_id FROM message_events WHERE owner_id IN ($1, $2) AND pts BETWEEN $3 AND $4 ORDER BY pts`,
			`SELECT owner_id, pts, type, local_id FROM message_events WHERE owner_id IN (?1, ?2) AND pts BETWEEN ?3 AND ?4 ORDER BY pts`, 4,
			fixture.sender.ID, fixture.recipient.ID, int64(11), int64(23))
		if err != nil {
			t.Fatalf("read %s album events: %v", name, err)
		}
		want := [][]int64{
			{fixture.sender.ID, 11, int64(EventNewMessage), 101},
			{fixture.sender.ID, 12, int64(EventNewMessage), 102},
			{fixture.sender.ID, 13, int64(EventNewMessage), 103},
			{fixture.recipient.ID, 21, int64(EventNewMessage), 201},
			{fixture.recipient.ID, 22, int64(EventNewMessage), 202},
			{fixture.recipient.ID, 23, int64(EventNewMessage), 203},
		}
		if !reflect.DeepEqual(events, want) {
			t.Fatalf("%s album events = %v, want %v", name, events, want)
		}
		return events
	}
	postgresEvents := readEvents("Postgres", postgres, postgresFixture)
	sqliteEvents := readEvents("SQLite", sqliteStore, sqliteFixture)
	if !reflect.DeepEqual(sqliteEvents, postgresEvents) {
		t.Fatalf("album events differ: SQLite=%v Postgres=%v", sqliteEvents, postgresEvents)
	}
}

func TestChatRemovalAndAdminWritesMatchPostgres(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx, postgres, sqliteStore := openMessageWritesParityPair(t)

	type chatFixture struct {
		owner  User
		target User
		member User
	}
	seed := func(s *Store) chatFixture {
		t.Helper()
		owner, err := s.CreateUser(ctx, "+15559872001")
		if err != nil {
			t.Fatalf("create chat owner: %v", err)
		}
		target, err := s.CreateUser(ctx, "+15559872002")
		if err != nil {
			t.Fatalf("create admin target: %v", err)
		}
		member, err := s.CreateUser(ctx, "+15559872003")
		if err != nil {
			t.Fatalf("create chat member: %v", err)
		}
		for _, chatID := range []int64{92_001, 92_002} {
			if err := messageWriteExec(ctx, s,
				`INSERT INTO chats (id, title, creator_id) VALUES ($1, 'state parity', $2)`,
				`INSERT INTO chats (id, title, creator_id) VALUES (?1, 'state parity', ?2)`, chatID, owner.ID); err != nil {
				t.Fatalf("insert chat fixture %d: %v", chatID, err)
			}
			for _, userID := range []int64{owner.ID, target.ID, member.ID} {
				if err := messageWriteExec(ctx, s,
					`INSERT INTO chat_participants (chat_id, user_id, inviter_id) VALUES ($1, $2, $3)`,
					`INSERT INTO chat_participants (chat_id, user_id, inviter_id) VALUES (?1, ?2, ?3)`, chatID, userID, owner.ID); err != nil {
					t.Fatalf("insert chat participant %d/%d: %v", chatID, userID, err)
				}
			}
		}
		return chatFixture{owner: owner, target: target, member: member}
	}
	postgresFixture := seed(postgres)
	sqliteFixture := seed(sqliteStore)
	const chatID int64 = 92_001
	const authKeyID int64 = 72_001
	const secondAuthKeyID int64 = 72_002

	createAdminEvent := func(s *Store, fixture chatFixture, version int32, isAdmin bool) db.ChatAdminEvent {
		t.Helper()
		event, err := s.q.InsertChatAdminEvent(ctx, db.InsertChatAdminEventParams{
			ChatID: chatID, UserID: fixture.target.ID, IsAdmin: isAdmin, Version: version,
		})
		if err != nil {
			t.Fatalf("insert admin event: %v", err)
		}
		return event
	}
	postgresAdminEvent := createAdminEvent(postgres, postgresFixture, 2, true)
	sqliteAdminEvent := createAdminEvent(sqliteStore, sqliteFixture, 2, true)
	upsertAdminMarkers := func(s *Store, fixture chatFixture, event db.ChatAdminEvent) {
		t.Helper()
		owners := []int64{fixture.owner.ID, fixture.target.ID, fixture.member.ID}
		if err := s.q.UpsertChatAdminEventRecipients(ctx, db.UpsertChatAdminEventRecipientsParams{
			ChatID: chatID, TargetID: fixture.target.ID, EventID: event.ID, OwnerIds: owners,
		}); err != nil {
			t.Fatalf("upsert admin event recipients: %v", err)
		}
		if err := s.q.UpsertChatAdminStateMarkers(ctx, db.UpsertChatAdminStateMarkersParams{
			ChatID: chatID, TargetID: fixture.target.ID, EventID: event.ID, OwnerIds: owners,
		}); err != nil {
			t.Fatalf("upsert admin state markers: %v", err)
		}
		if err := s.q.UpsertChatAdminEventRecipients(ctx, db.UpsertChatAdminEventRecipientsParams{
			ChatID: chatID, TargetID: fixture.target.ID, EventID: event.ID, OwnerIds: []int64{},
		}); err != nil {
			t.Fatalf("upsert empty admin recipients: %v", err)
		}
		if err := s.q.UpsertChatAdminStateMarkers(ctx, db.UpsertChatAdminStateMarkersParams{
			ChatID: chatID, TargetID: fixture.target.ID, EventID: event.ID, OwnerIds: []int64{},
		}); err != nil {
			t.Fatalf("upsert empty admin markers: %v", err)
		}
	}
	upsertAdminMarkers(postgres, postgresFixture, postgresAdminEvent)
	upsertAdminMarkers(sqliteStore, sqliteFixture, sqliteAdminEvent)
	postgresRecipients, err := postgres.q.ChatAdminEventRecipientsByEvent(ctx, postgresAdminEvent.ID)
	if err != nil {
		t.Fatalf("read Postgres admin recipients: %v", err)
	}
	sqliteRecipients, err := sqliteStore.q.ChatAdminEventRecipientsByEvent(ctx, sqliteAdminEvent.ID)
	if err != nil {
		t.Fatalf("read SQLite admin recipients: %v", err)
	}
	if !reflect.DeepEqual(sqliteRecipients, postgresRecipients) {
		t.Fatalf("SQLite admin recipients = %v, Postgres = %v", sqliteRecipients, postgresRecipients)
	}
	postgresSnapshots, err := postgres.q.ChatAdminSnapshotsForMember(ctx, db.ChatAdminSnapshotsForMemberParams{
		OwnerID: postgresFixture.owner.ID, Lim: 20,
	})
	if err != nil {
		t.Fatalf("read Postgres admin state markers: %v", err)
	}
	sqliteSnapshots, err := sqliteStore.q.ChatAdminSnapshotsForMember(ctx, db.ChatAdminSnapshotsForMemberParams{
		OwnerID: sqliteFixture.owner.ID, Lim: 20,
	})
	if err != nil {
		t.Fatalf("read SQLite admin state markers: %v", err)
	}
	if !reflect.DeepEqual(sqliteSnapshots, postgresSnapshots) {
		t.Fatalf("SQLite admin state markers = %+v, Postgres = %+v", sqliteSnapshots, postgresSnapshots)
	}
	readAdminRows := func(s *Store, targetID int64, table string) ([][]int64, error) {
		t.Helper()
		return readMessageWriteIntRows(ctx, s,
			`SELECT owner_id, chat_id, target_id, event_id FROM `+table+` WHERE chat_id = $1 AND target_id = $2 ORDER BY owner_id`,
			`SELECT owner_id, chat_id, target_id, event_id FROM `+table+` WHERE chat_id = ?1 AND target_id = ?2 ORDER BY owner_id`,
			4, chatID, targetID)
	}
	postgresNewAdminEvent := createAdminEvent(postgres, postgresFixture, 3, false)
	sqliteNewAdminEvent := createAdminEvent(sqliteStore, sqliteFixture, 3, false)
	upsertAdminMarkers(postgres, postgresFixture, postgresNewAdminEvent)
	upsertAdminMarkers(sqliteStore, sqliteFixture, sqliteNewAdminEvent)
	upsertAdminMarkers(postgres, postgresFixture, postgresNewAdminEvent)
	upsertAdminMarkers(sqliteStore, sqliteFixture, sqliteNewAdminEvent)
	for _, table := range []string{"chat_admin_event_recipients", "chat_admin_state_markers"} {
		postgresRows, err := readAdminRows(postgres, postgresFixture.target.ID, table)
		if err != nil {
			t.Fatalf("read Postgres %s after event replay: %v", table, err)
		}
		sqliteRows, err := readAdminRows(sqliteStore, sqliteFixture.target.ID, table)
		if err != nil {
			t.Fatalf("read SQLite %s after event replay: %v", table, err)
		}
		if !reflect.DeepEqual(sqliteRows, postgresRows) || len(sqliteRows) != 3 {
			t.Fatalf("%s after newer event replay: SQLite=%v Postgres=%v, want one current row for every owner", table, sqliteRows, postgresRows)
		}
	}
	postgresDuplicateEvent := createAdminEvent(postgres, postgresFixture, 4, true)
	sqliteDuplicateEvent := createAdminEvent(sqliteStore, sqliteFixture, 4, true)
	postgresRecipientBefore, err := readAdminRows(postgres, postgresFixture.target.ID, "chat_admin_event_recipients")
	if err != nil {
		t.Fatalf("read Postgres recipients before duplicate upsert: %v", err)
	}
	sqliteRecipientBefore, err := readAdminRows(sqliteStore, sqliteFixture.target.ID, "chat_admin_event_recipients")
	if err != nil {
		t.Fatalf("read SQLite recipients before duplicate upsert: %v", err)
	}
	postgresMarkerBefore, err := readAdminRows(postgres, postgresFixture.target.ID, "chat_admin_state_markers")
	if err != nil {
		t.Fatalf("read Postgres markers before duplicate upsert: %v", err)
	}
	sqliteMarkerBefore, err := readAdminRows(sqliteStore, sqliteFixture.target.ID, "chat_admin_state_markers")
	if err != nil {
		t.Fatalf("read SQLite markers before duplicate upsert: %v", err)
	}
	duplicateAdminOwners := []int64{postgresFixture.owner.ID, postgresFixture.owner.ID}
	postgresDuplicateRecipientErr := postgres.q.UpsertChatAdminEventRecipients(ctx, db.UpsertChatAdminEventRecipientsParams{
		ChatID: chatID, TargetID: postgresFixture.target.ID, EventID: postgresDuplicateEvent.ID, OwnerIds: duplicateAdminOwners,
	})
	postgresDuplicateMarkerErr := postgres.q.UpsertChatAdminStateMarkers(ctx, db.UpsertChatAdminStateMarkersParams{
		ChatID: chatID, TargetID: postgresFixture.target.ID, EventID: postgresDuplicateEvent.ID, OwnerIds: duplicateAdminOwners,
	})
	sqliteDuplicateOwners := []int64{sqliteFixture.owner.ID, sqliteFixture.owner.ID}
	sqliteGenerated := generatedSQLiteQueries(t, sqliteStore)
	sqliteDuplicateRecipientErr := sqliteGenerated.UpsertChatAdminEventRecipients(ctx, dbsqlite.UpsertChatAdminEventRecipientsParams{
		ChatID: chatID, TargetID: sqliteFixture.target.ID, EventID: sqliteDuplicateEvent.ID, OwnerIds: sqliteDuplicateOwners,
	})
	sqliteDuplicateMarkerErr := sqliteGenerated.UpsertChatAdminStateMarkers(ctx, dbsqlite.UpsertChatAdminStateMarkersParams{
		ChatID: chatID, TargetID: sqliteFixture.target.ID, EventID: sqliteDuplicateEvent.ID, OwnerIds: sqliteDuplicateOwners,
	})
	if postgresDuplicateRecipientErr == nil || sqliteDuplicateRecipientErr == nil || postgresDuplicateMarkerErr == nil || sqliteDuplicateMarkerErr == nil {
		t.Fatalf("duplicate admin owners must fail: SQLite recipients=%v markers=%v, Postgres recipients=%v markers=%v",
			sqliteDuplicateRecipientErr, sqliteDuplicateMarkerErr, postgresDuplicateRecipientErr, postgresDuplicateMarkerErr)
	}
	for _, check := range []struct {
		table  string
		before [][]int64
	}{
		{table: "chat_admin_event_recipients", before: postgresRecipientBefore},
		{table: "chat_admin_state_markers", before: postgresMarkerBefore},
	} {
		postgresRows, err := readAdminRows(postgres, postgresFixture.target.ID, check.table)
		if err != nil {
			t.Fatalf("read Postgres %s after duplicate upsert: %v", check.table, err)
		}
		sqliteRows, err := readAdminRows(sqliteStore, sqliteFixture.target.ID, check.table)
		if err != nil {
			t.Fatalf("read SQLite %s after duplicate upsert: %v", check.table, err)
		}
		var sqliteBefore [][]int64
		if check.table == "chat_admin_event_recipients" {
			sqliteBefore = sqliteRecipientBefore
		} else {
			sqliteBefore = sqliteMarkerBefore
		}
		if !reflect.DeepEqual(postgresRows, check.before) || !reflect.DeepEqual(sqliteRows, sqliteBefore) || !reflect.DeepEqual(sqliteRows, postgresRows) {
			t.Fatalf("rejected duplicate %s changed state: Postgres before=%v after=%v; SQLite before=%v after=%v", check.table, check.before, postgresRows, sqliteBefore, sqliteRows)
		}
	}

	insertRemovalEvents := func(s *Store, fixture chatFixture) {
		t.Helper()
		for i, removalChatID := range []int64{92_001, 92_002} {
			if _, err := s.q.InsertChatRemovalEvent(ctx, db.InsertChatRemovalEventParams{
				OwnerID: fixture.member.ID, ChatID: removalChatID, Version: int32(i + 4),
			}); err != nil {
				t.Fatalf("insert chat removal event: %v", err)
			}
		}
	}
	insertRemovalEvents(postgres, postgresFixture)
	insertRemovalEvents(sqliteStore, sqliteFixture)
	seedSecondAuthKey := func(s *Store, fixture chatFixture) {
		t.Helper()
		if err := s.q.MarkChatRemovalEventsDeliveredForAuthKey(ctx, db.MarkChatRemovalEventsDeliveredForAuthKeyParams{
			OwnerID: fixture.member.ID, AuthKeyID: secondAuthKeyID, ChatIds: []int64{92_002},
		}); err != nil {
			t.Fatalf("seed second auth-key delivery: %v", err)
		}
		for _, stateDate := range []int64{188, 189, 190} {
			if err := s.q.MarkChatRemovalEventsIssuedForAuthKey(ctx, db.MarkChatRemovalEventsIssuedForAuthKeyParams{
				OwnerID: fixture.member.ID, AuthKeyID: secondAuthKeyID,
				DifferenceStatePts: stateDate - 180, DifferenceStateQts: 2,
				DifferenceStateDate: stateDate, ResumeDate: 140, ChatIds: []int64{92_002},
			}); err != nil {
				t.Fatalf("seed second auth-key issued state at %d: %v", stateDate, err)
			}
		}
	}
	seedSecondAuthKey(postgres, postgresFixture)
	seedSecondAuthKey(sqliteStore, sqliteFixture)
	seedForeignOwnerRemovalState := func(s *Store, fixture chatFixture) {
		t.Helper()
		if _, err := s.q.InsertChatRemovalEvent(ctx, db.InsertChatRemovalEventParams{
			OwnerID: fixture.target.ID, ChatID: chatID, Version: 9,
		}); err != nil {
			t.Fatalf("insert foreign-owner chat removal event: %v", err)
		}
		for _, stateDate := range []int64{201, 202, 203} {
			if err := s.q.MarkChatRemovalEventsIssuedForAuthKey(ctx, db.MarkChatRemovalEventsIssuedForAuthKeyParams{
				OwnerID: fixture.target.ID, AuthKeyID: authKeyID,
				DifferenceStatePts: stateDate - 180, DifferenceStateQts: 2,
				DifferenceStateDate: stateDate, ResumeDate: 150, ChatIds: []int64{chatID},
			}); err != nil {
				t.Fatalf("seed foreign-owner removal state at %d: %v", stateDate, err)
			}
		}
		if err := messageWriteExec(ctx, s,
			`UPDATE chat_removal_client_state SET delivered_at = TIMESTAMPTZ '1970-01-01 00:00:00.000001+00' WHERE owner_id = $1 AND auth_key_id = $2 AND chat_id = $3`,
			`UPDATE chat_removal_client_state SET delivered_at = 1 WHERE owner_id = ?1 AND auth_key_id = ?2 AND chat_id = ?3`,
			fixture.target.ID, authKeyID, chatID); err != nil {
			t.Fatalf("set foreign-owner delivery marker sentinel: %v", err)
		}
	}
	seedForeignOwnerRemovalState(postgres, postgresFixture)
	seedForeignOwnerRemovalState(sqliteStore, sqliteFixture)

	readRemovalState := func(s *Store, fixture chatFixture) [][]int64 {
		t.Helper()
		rows, err := readMessageWriteIntRows(ctx, s,
			`SELECT auth_key_id, chat_id, CASE WHEN delivered_at IS NULL THEN 0 ELSE 1 END,
			        CASE WHEN acknowledged_at IS NULL THEN 0 ELSE 1 END,
			        COALESCE(difference_state_pts, 0), COALESCE(difference_state_qts, 0),
			        COALESCE(difference_state_date, 0), COALESCE(resume_date, 0)
			 FROM chat_removal_client_state WHERE owner_id = $1 ORDER BY auth_key_id, chat_id`,
			`SELECT auth_key_id, chat_id, CASE WHEN delivered_at IS NULL THEN 0 ELSE 1 END,
			        CASE WHEN acknowledged_at IS NULL THEN 0 ELSE 1 END,
			        COALESCE(difference_state_pts, 0), COALESCE(difference_state_qts, 0),
			        COALESCE(difference_state_date, 0), COALESCE(resume_date, 0)
			 FROM chat_removal_client_state WHERE owner_id = ?1 ORDER BY auth_key_id, chat_id`, 8,
			fixture.member.ID)
		if err != nil {
			t.Fatalf("read removal client state: %v", err)
		}
		return rows
	}
	readRemovalTokenState := func(s *Store, fixture chatFixture) [][]int64 {
		t.Helper()
		rows, err := readMessageWriteIntRows(ctx, s,
			`SELECT auth_key_id, last_state_date FROM chat_removal_difference_state_tokens WHERE owner_id = $1 ORDER BY auth_key_id`,
			`SELECT auth_key_id, last_state_date FROM chat_removal_difference_state_tokens WHERE owner_id = ?1 ORDER BY auth_key_id`, 2,
			fixture.member.ID)
		if err != nil {
			t.Fatalf("read chat removal difference state tokens: %v", err)
		}
		return rows
	}
	readRemovalTimestamps := func(s *Store, fixture chatFixture) [][]int64 {
		t.Helper()
		rows, err := readMessageWriteIntRows(ctx, s,
			`SELECT auth_key_id, chat_id,
			        COALESCE((EXTRACT(EPOCH FROM delivered_at) * 1000000)::bigint, 0),
			        COALESCE((EXTRACT(EPOCH FROM acknowledged_at) * 1000000)::bigint, 0)
			 FROM chat_removal_client_state WHERE owner_id = $1 ORDER BY auth_key_id, chat_id`,
			`SELECT auth_key_id, chat_id, COALESCE(delivered_at, 0), COALESCE(acknowledged_at, 0)
			 FROM chat_removal_client_state WHERE owner_id = ?1 ORDER BY auth_key_id, chat_id`, 4,
			fixture.member.ID)
		if err != nil {
			t.Fatalf("read removal timestamps: %v", err)
		}
		return rows
	}
	readOwnerRemovalRows := func(s *Store, ownerID int64) ([][]int64, [][]int64) {
		t.Helper()
		stateRows, err := readMessageWriteIntRows(ctx, s,
			`SELECT owner_id, auth_key_id, chat_id,
			        COALESCE((EXTRACT(EPOCH FROM delivered_at) * 1000000)::bigint, 0),
			        COALESCE((EXTRACT(EPOCH FROM acknowledged_at) * 1000000)::bigint, 0),
			        COALESCE(difference_state_pts, 0), COALESCE(difference_state_qts, 0),
			        COALESCE(difference_state_date, 0), COALESCE(resume_date, 0)
			 FROM chat_removal_client_state WHERE owner_id = $1 ORDER BY auth_key_id, chat_id`,
			`SELECT owner_id, auth_key_id, chat_id, COALESCE(delivered_at, 0), COALESCE(acknowledged_at, 0),
			        COALESCE(difference_state_pts, 0), COALESCE(difference_state_qts, 0),
			        COALESCE(difference_state_date, 0), COALESCE(resume_date, 0)
			 FROM chat_removal_client_state WHERE owner_id = ?1 ORDER BY auth_key_id, chat_id`, 9, ownerID)
		if err != nil {
			t.Fatalf("read owner chat removal client state: %v", err)
		}
		historyRows, err := readMessageWriteIntRows(ctx, s,
			`SELECT owner_id, auth_key_id, chat_id, difference_state_pts, difference_state_qts, difference_state_date, resume_date
			 FROM chat_removal_client_state_history WHERE owner_id = $1 ORDER BY auth_key_id, chat_id, difference_state_date`,
			`SELECT owner_id, auth_key_id, chat_id, difference_state_pts, difference_state_qts, difference_state_date, resume_date
			 FROM chat_removal_client_state_history WHERE owner_id = ?1 ORDER BY auth_key_id, chat_id, difference_state_date`, 7, ownerID)
		if err != nil {
			t.Fatalf("read owner chat removal client state history: %v", err)
		}
		return stateRows, historyRows
	}
	postgresForeignStateBefore, postgresForeignHistoryBefore := readOwnerRemovalRows(postgres, postgresFixture.target.ID)
	sqliteForeignStateBefore, sqliteForeignHistoryBefore := readOwnerRemovalRows(sqliteStore, sqliteFixture.target.ID)
	if len(postgresForeignStateBefore) != 1 || len(sqliteForeignStateBefore) != 1 ||
		len(postgresForeignHistoryBefore) != 2 || len(sqliteForeignHistoryBefore) != 2 {
		t.Fatalf("foreign-owner removal fixture missing: Postgres state=%v history=%v; SQLite state=%v history=%v",
			postgresForeignStateBefore, postgresForeignHistoryBefore, sqliteForeignStateBefore, sqliteForeignHistoryBefore)
	}
	assertForeignOwnerRemovalUnchanged := func(stage string) {
		t.Helper()
		postgresState, postgresHistory := readOwnerRemovalRows(postgres, postgresFixture.target.ID)
		sqliteState, sqliteHistory := readOwnerRemovalRows(sqliteStore, sqliteFixture.target.ID)
		if !reflect.DeepEqual(postgresState, postgresForeignStateBefore) || !reflect.DeepEqual(postgresHistory, postgresForeignHistoryBefore) {
			t.Fatalf("Postgres foreign-owner removal rows changed after %s: state before=%v after=%v; history before=%v after=%v",
				stage, postgresForeignStateBefore, postgresState, postgresForeignHistoryBefore, postgresHistory)
		}
		if !reflect.DeepEqual(sqliteState, sqliteForeignStateBefore) || !reflect.DeepEqual(sqliteHistory, sqliteForeignHistoryBefore) {
			t.Fatalf("SQLite foreign-owner removal rows changed after %s: state before=%v after=%v; history before=%v after=%v",
				stage, sqliteForeignStateBefore, sqliteState, sqliteForeignHistoryBefore, sqliteHistory)
		}
	}
	assertRemovalStateParity := func(stage string) ([][]int64, [][]int64) {
		t.Helper()
		postgresRows := readRemovalState(postgres, postgresFixture)
		sqliteRows := readRemovalState(sqliteStore, sqliteFixture)
		if !reflect.DeepEqual(sqliteRows, postgresRows) {
			t.Fatalf("removal state after %s: SQLite=%v, Postgres=%v", stage, sqliteRows, postgresRows)
		}
		return postgresRows, sqliteRows
	}
	assertRemovalTokenParity := func(stage string) ([][]int64, [][]int64) {
		t.Helper()
		postgresRows := readRemovalTokenState(postgres, postgresFixture)
		sqliteRows := readRemovalTokenState(sqliteStore, sqliteFixture)
		if !reflect.DeepEqual(sqliteRows, postgresRows) {
			t.Fatalf("removal difference state tokens after %s: SQLite=%v, Postgres=%v", stage, sqliteRows, postgresRows)
		}
		return postgresRows, sqliteRows
	}
	rowsForAuthKey := func(rows [][]int64, keyID int64) [][]int64 {
		var selected [][]int64
		for _, row := range rows {
			if row[0] == keyID {
				selected = append(selected, row)
			}
		}
		return selected
	}
	writeRemovalDelivery := func(s *Store, fixture chatFixture) {
		t.Helper()
		if err := s.q.MarkChatRemovalEventsDeliveredForAuthKey(ctx, db.MarkChatRemovalEventsDeliveredForAuthKeyParams{
			OwnerID: fixture.member.ID, AuthKeyID: authKeyID, ChatIds: []int64{92_001, 92_002},
		}); err != nil {
			t.Fatalf("mark chat removal events delivered: %v", err)
		}
		if err := s.q.MarkChatRemovalEventsDeliveredForAuthKey(ctx, db.MarkChatRemovalEventsDeliveredForAuthKeyParams{
			OwnerID: fixture.member.ID, AuthKeyID: authKeyID, ChatIds: []int64{},
		}); err != nil {
			t.Fatalf("mark empty chat removal events delivered: %v", err)
		}
	}
	writeRemovalIssuance := func(s *Store, fixture chatFixture) {
		t.Helper()
		for _, stateDate := range []int64{201, 202, 203} {
			if err := s.q.MarkChatRemovalEventsIssuedForAuthKey(ctx, db.MarkChatRemovalEventsIssuedForAuthKeyParams{
				OwnerID: fixture.member.ID, AuthKeyID: authKeyID,
				DifferenceStatePts: stateDate - 180, DifferenceStateQts: 2,
				DifferenceStateDate: stateDate, ResumeDate: 150, ChatIds: []int64{92_001, 92_002},
			}); err != nil {
				t.Fatalf("mark chat removal events issued at %d: %v", stateDate, err)
			}
		}
		if err := s.q.MarkChatRemovalEventsIssuedForAuthKey(ctx, db.MarkChatRemovalEventsIssuedForAuthKeyParams{
			OwnerID: fixture.member.ID, AuthKeyID: authKeyID,
			DifferenceStatePts: 23, DifferenceStateQts: 2,
			DifferenceStateDate: 204, ResumeDate: 150, ChatIds: []int64{},
		}); err != nil {
			t.Fatalf("mark empty chat removal events issued: %v", err)
		}
		if err := s.q.PruneChatRemovalClientStateHistoryForAuthKey(ctx, db.PruneChatRemovalClientStateHistoryForAuthKeyParams{
			KeepCount: 1, OwnerID: fixture.member.ID, AuthKeyID: authKeyID,
			ChatIds: []int64{92_001, 92_002},
		}); err != nil {
			t.Fatalf("prune chat removal history: %v", err)
		}
		if err := s.q.PruneChatRemovalClientStateHistoryForAuthKey(ctx, db.PruneChatRemovalClientStateHistoryForAuthKeyParams{
			KeepCount: 1, OwnerID: fixture.member.ID, AuthKeyID: authKeyID,
			ChatIds: []int64{92_001, 92_001, 92_002, 92_002},
		}); err != nil {
			t.Fatalf("prune duplicate chat removal IDs: %v", err)
		}
		if err := s.q.PruneChatRemovalClientStateHistoryForAuthKey(ctx, db.PruneChatRemovalClientStateHistoryForAuthKeyParams{
			KeepCount: 1, OwnerID: fixture.member.ID, AuthKeyID: authKeyID, ChatIds: []int64{},
		}); err != nil {
			t.Fatalf("prune empty chat removal IDs: %v", err)
		}
	}
	writeRemovalDelivery(postgres, postgresFixture)
	writeRemovalDelivery(sqliteStore, sqliteFixture)
	assertForeignOwnerRemovalUnchanged("member delivery")
	postgresDelivered, sqliteDelivered := assertRemovalStateParity("delivery")
	secondAuthBaseline := [][]int64{{secondAuthKeyID, 92_002, 1, 0, 10, 2, 190, 140}}
	if got, want := rowsForAuthKey(sqliteDelivered, authKeyID), [][]int64{
		{authKeyID, 92_001, 1, 0, 0, 0, 0, 0},
		{authKeyID, 92_002, 1, 0, 0, 0, 0, 0},
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("primary auth-key state after delivery = %v, want %v", got, want)
	}
	if got := rowsForAuthKey(postgresDelivered, secondAuthKeyID); !reflect.DeepEqual(got, secondAuthBaseline) {
		t.Fatalf("Postgres second auth-key state after delivery = %v, want untouched baseline %v", got, secondAuthBaseline)
	}
	if got := rowsForAuthKey(sqliteDelivered, secondAuthKeyID); !reflect.DeepEqual(got, secondAuthBaseline) {
		t.Fatalf("SQLite second auth-key state after delivery = %v, want untouched baseline %v", got, secondAuthBaseline)
	}
	duplicatePendingDelivery := []int64{92_001, 92_001}
	postgresPendingTimestampsBefore := readRemovalTimestamps(postgres, postgresFixture)
	sqlitePendingTimestampsBefore := readRemovalTimestamps(sqliteStore, sqliteFixture)
	if err := postgres.q.MarkChatRemovalEventsDeliveredForAuthKey(ctx, db.MarkChatRemovalEventsDeliveredForAuthKeyParams{
		OwnerID: postgresFixture.member.ID, AuthKeyID: authKeyID, ChatIds: duplicatePendingDelivery,
	}); err == nil {
		t.Fatal("Postgres accepted duplicate delivery for an unacknowledged removal event")
	}
	sqliteDuplicateDeliveryErr := sqliteGenerated.MarkChatRemovalEventsDeliveredForAuthKey(ctx, dbsqlite.MarkChatRemovalEventsDeliveredForAuthKeyParams{
		OwnerID: sqliteFixture.member.ID, AuthKeyID: authKeyID, ChatIds: duplicatePendingDelivery,
	})
	if sqliteDuplicateDeliveryErr == nil {
		t.Fatal("SQLite accepted duplicate delivery for an unacknowledged removal event")
	}
	for _, identity := range []string{
		fmt.Sprintf("owner_id=%d", sqliteFixture.member.ID),
		fmt.Sprintf("auth_key_id=%d", authKeyID),
		fmt.Sprintf("chat_id=%d", chatID),
	} {
		if !strings.Contains(sqliteDuplicateDeliveryErr.Error(), identity) {
			t.Errorf("SQLite duplicate delivery error %q does not identify %s", sqliteDuplicateDeliveryErr, identity)
		}
	}
	if got := readRemovalTimestamps(postgres, postgresFixture); !reflect.DeepEqual(got, postgresPendingTimestampsBefore) {
		t.Fatalf("rejected duplicate Postgres delivery changed timestamps: before=%v after=%v", postgresPendingTimestampsBefore, got)
	}
	if got := readRemovalTimestamps(sqliteStore, sqliteFixture); !reflect.DeepEqual(got, sqlitePendingTimestampsBefore) {
		t.Fatalf("rejected duplicate SQLite delivery changed timestamps: before=%v after=%v", sqlitePendingTimestampsBefore, got)
	}
	writeRemovalIssuance(postgres, postgresFixture)
	writeRemovalIssuance(sqliteStore, sqliteFixture)
	assertForeignOwnerRemovalUnchanged("member issuance and pruning")
	postgresIssued, sqliteIssued := assertRemovalStateParity("issuance")
	if !reflect.DeepEqual(rowsForAuthKey(postgresIssued, secondAuthKeyID), secondAuthBaseline) ||
		!reflect.DeepEqual(rowsForAuthKey(sqliteIssued, secondAuthKeyID), secondAuthBaseline) {
		t.Fatalf("second auth-key state changed during issuance: %v", sqliteIssued)
	}
	postgresHistory, err := readMessageWriteIntRows(ctx, postgres,
		`SELECT chat_id, difference_state_pts, difference_state_qts, difference_state_date, resume_date
		 FROM chat_removal_client_state_history WHERE owner_id = $1 AND auth_key_id = $2 ORDER BY chat_id, difference_state_date`,
		`SELECT chat_id, difference_state_pts, difference_state_qts, difference_state_date, resume_date
		 FROM chat_removal_client_state_history WHERE owner_id = ?1 AND auth_key_id = ?2 ORDER BY chat_id, difference_state_date`, 5,
		postgresFixture.member.ID, authKeyID)
	if err != nil {
		t.Fatalf("read Postgres removal history: %v", err)
	}
	sqliteHistory, err := readMessageWriteIntRows(ctx, sqliteStore,
		`SELECT chat_id, difference_state_pts, difference_state_qts, difference_state_date, resume_date
		 FROM chat_removal_client_state_history WHERE owner_id = $1 AND auth_key_id = $2 ORDER BY chat_id, difference_state_date`,
		`SELECT chat_id, difference_state_pts, difference_state_qts, difference_state_date, resume_date
		 FROM chat_removal_client_state_history WHERE owner_id = ?1 AND auth_key_id = ?2 ORDER BY chat_id, difference_state_date`, 5,
		sqliteFixture.member.ID, authKeyID)
	if err != nil {
		t.Fatalf("read SQLite removal history: %v", err)
	}
	if !reflect.DeepEqual(sqliteHistory, postgresHistory) || len(sqliteHistory) != 2 || sqliteHistory[0][3] != 202 {
		t.Fatalf("SQLite removal history = %v, Postgres = %v, want the two latest tokens", sqliteHistory, postgresHistory)
	}
	postgresSecondAuthHistory, err := readMessageWriteIntRows(ctx, postgres,
		`SELECT chat_id, difference_state_pts, difference_state_qts, difference_state_date, resume_date
		 FROM chat_removal_client_state_history WHERE owner_id = $1 AND auth_key_id = $2 ORDER BY chat_id, difference_state_date`,
		`SELECT chat_id, difference_state_pts, difference_state_qts, difference_state_date, resume_date
		 FROM chat_removal_client_state_history WHERE owner_id = ?1 AND auth_key_id = ?2 ORDER BY chat_id, difference_state_date`, 5,
		postgresFixture.member.ID, secondAuthKeyID)
	if err != nil {
		t.Fatalf("read Postgres second auth-key removal history: %v", err)
	}
	sqliteSecondAuthHistory, err := readMessageWriteIntRows(ctx, sqliteStore,
		`SELECT chat_id, difference_state_pts, difference_state_qts, difference_state_date, resume_date
		 FROM chat_removal_client_state_history WHERE owner_id = $1 AND auth_key_id = $2 ORDER BY chat_id, difference_state_date`,
		`SELECT chat_id, difference_state_pts, difference_state_qts, difference_state_date, resume_date
		 FROM chat_removal_client_state_history WHERE owner_id = ?1 AND auth_key_id = ?2 ORDER BY chat_id, difference_state_date`, 5,
		sqliteFixture.member.ID, secondAuthKeyID)
	if err != nil {
		t.Fatalf("read SQLite second auth-key removal history: %v", err)
	}
	secondAuthHistoryWant := [][]int64{{92_002, 8, 2, 188, 140}, {92_002, 9, 2, 189, 140}}
	if !reflect.DeepEqual(postgresSecondAuthHistory, secondAuthHistoryWant) ||
		!reflect.DeepEqual(sqliteSecondAuthHistory, secondAuthHistoryWant) {
		t.Fatalf("second auth-key history after primary-key pruning: SQLite=%v Postgres=%v, want both archived rows %v",
			sqliteSecondAuthHistory, postgresSecondAuthHistory, secondAuthHistoryWant)
	}

	reserveDates := func(s *Store, fixture chatFixture) []int64 {
		t.Helper()
		first, err := s.q.ReserveChatRemovalDifferenceStateDateForAuthKey(ctx, db.ReserveChatRemovalDifferenceStateDateForAuthKeyParams{
			OwnerID: fixture.member.ID, AuthKeyID: authKeyID, CandidateDate: 200,
		})
		if err != nil {
			t.Fatalf("reserve first chat removal difference date: %v", err)
		}
		second, err := s.q.ReserveChatRemovalDifferenceStateDateForAuthKey(ctx, db.ReserveChatRemovalDifferenceStateDateForAuthKeyParams{
			OwnerID: fixture.member.ID, AuthKeyID: authKeyID, CandidateDate: 200,
		})
		if err != nil {
			t.Fatalf("reserve second chat removal difference date: %v", err)
		}
		return []int64{first, second}
	}
	reserveSecondKeyDate := func(s *Store, fixture chatFixture) int64 {
		t.Helper()
		date, err := s.q.ReserveChatRemovalDifferenceStateDateForAuthKey(ctx, db.ReserveChatRemovalDifferenceStateDateForAuthKeyParams{
			OwnerID: fixture.member.ID, AuthKeyID: secondAuthKeyID, CandidateDate: 100,
		})
		if err != nil {
			t.Fatalf("reserve second auth-key difference date: %v", err)
		}
		return date
	}
	if postgresDate, sqliteDate := reserveSecondKeyDate(postgres, postgresFixture), reserveSecondKeyDate(sqliteStore, sqliteFixture); postgresDate != 191 || sqliteDate != postgresDate {
		t.Fatalf("second auth-key reserved dates: SQLite=%d Postgres=%d, want 191", sqliteDate, postgresDate)
	}
	postgresTokenBaseline, sqliteTokenBaseline := assertRemovalTokenParity("second auth-key reservation")
	if want := [][]int64{{secondAuthKeyID, 191}}; !reflect.DeepEqual(postgresTokenBaseline, want) || !reflect.DeepEqual(sqliteTokenBaseline, want) {
		t.Fatalf("token rows after second auth-key reservation: SQLite=%v Postgres=%v, want %v", sqliteTokenBaseline, postgresTokenBaseline, want)
	}
	postgresReserved := reserveDates(postgres, postgresFixture)
	sqliteReserved := reserveDates(sqliteStore, sqliteFixture)
	if !reflect.DeepEqual(sqliteReserved, postgresReserved) || sqliteReserved[0] != 204 || sqliteReserved[1] != 205 {
		t.Fatalf("reserved dates: SQLite=%v Postgres=%v, want [204 205]", sqliteReserved, postgresReserved)
	}
	postgresTokens, sqliteTokens := assertRemovalTokenParity("primary auth-key reservations")
	wantTokens := [][]int64{{authKeyID, 205}, {secondAuthKeyID, 191}}
	if !reflect.DeepEqual(postgresTokens, wantTokens) || !reflect.DeepEqual(sqliteTokens, wantTokens) {
		t.Fatalf("token rows after reservations: SQLite=%v Postgres=%v, want %v", sqliteTokens, postgresTokens, wantTokens)
	}
	postgresTokensBeforeDuplicate, sqliteTokensBeforeDuplicate := postgresTokens, sqliteTokens
	duplicateIssueChatIDs := []int64{92_001, 92_001}
	if _, err := postgres.IssueChatRemovalEventsForAuthKey(ctx, postgresFixture.member.ID, authKeyID,
		duplicateIssueChatIDs, 400, 24, 3, 155); err == nil {
		t.Fatal("Postgres accepted duplicate chat IDs when issuing chat removal events")
	}
	if _, err := sqliteStore.IssueChatRemovalEventsForAuthKey(ctx, sqliteFixture.member.ID, authKeyID,
		duplicateIssueChatIDs, 400, 24, 3, 155); err == nil {
		t.Fatal("SQLite accepted duplicate chat IDs when issuing chat removal events")
	}
	postgresTokensAfterDuplicate, sqliteTokensAfterDuplicate := assertRemovalTokenParity("rejected duplicate issuance")
	if !reflect.DeepEqual(postgresTokensAfterDuplicate, postgresTokensBeforeDuplicate) ||
		!reflect.DeepEqual(sqliteTokensAfterDuplicate, sqliteTokensBeforeDuplicate) {
		t.Fatalf("rejected duplicate issuance changed reservations: before SQLite=%v Postgres=%v, after SQLite=%v Postgres=%v",
			sqliteTokensBeforeDuplicate, postgresTokensBeforeDuplicate, sqliteTokensAfterDuplicate, postgresTokensAfterDuplicate)
	}

	acknowledge := func(s *Store, fixture chatFixture, stateDate, requestPts, requestQts int64) []int64 {
		t.Helper()
		rows, err := s.q.AcknowledgeChatRemovalEventsForState(ctx, db.AcknowledgeChatRemovalEventsForStateParams{
			OwnerID: fixture.member.ID, AuthKeyID: authKeyID,
			DifferenceStateDate: stateDate, RequestPts: requestPts, RequestQts: requestQts,
		})
		if err != nil {
			t.Fatalf("acknowledge chat removal state: %v", err)
		}
		return rows
	}
	for _, token := range []struct {
		name string
		date int64
		pts  int64
	}{
		{name: "historical", date: 202, pts: 22},
		{name: "current", date: 203, pts: 23},
	} {
		for _, short := range []struct {
			name string
			pts  int64
			qts  int64
		}{
			{name: "PTS", pts: token.pts - 1, qts: 2},
			{name: "QTS", pts: token.pts, qts: 1},
		} {
			if got := acknowledge(postgres, postgresFixture, token.date, short.pts, short.qts); len(got) != 0 {
				t.Errorf("Postgres %s token accepted one-short %s request %d/%d and returned %v", token.name, short.name, short.pts, short.qts, got)
			}
			if got := acknowledge(sqliteStore, sqliteFixture, token.date, short.pts, short.qts); len(got) != 0 {
				t.Errorf("SQLite %s token accepted one-short %s request %d/%d and returned %v", token.name, short.name, short.pts, short.qts, got)
			}
			postgresState, sqliteState := assertRemovalStateParity(token.name + " token one-short " + short.name)
			if !reflect.DeepEqual(postgresState, postgresIssued) || !reflect.DeepEqual(sqliteState, sqliteIssued) {
				t.Fatalf("%s token one-short %s request changed acknowledgement state: before Postgres=%v SQLite=%v, after Postgres=%v SQLite=%v",
					token.name, short.name, postgresIssued, sqliteIssued, postgresState, sqliteState)
			}
		}
	}
	postgresAck := acknowledge(postgres, postgresFixture, 202, 22, 2)
	sqliteAck := acknowledge(sqliteStore, sqliteFixture, 202, 22, 2)
	if !reflect.DeepEqual(sqliteAck, postgresAck) || !reflect.DeepEqual(sqliteAck, []int64{150, 150}) {
		t.Fatalf("acknowledged resume dates: SQLite=%v Postgres=%v", sqliteAck, postgresAck)
	}
	postgresAckState, sqliteAckState := assertRemovalStateParity("acknowledgement")
	assertForeignOwnerRemovalUnchanged("member acknowledgement")
	for _, states := range []struct {
		name string
		rows [][]int64
	}{
		{name: "Postgres", rows: postgresAckState},
		{name: "SQLite", rows: sqliteAckState},
	} {
		primaryRows := rowsForAuthKey(states.rows, authKeyID)
		if len(primaryRows) != 2 || primaryRows[0][3] != 1 || primaryRows[1][3] != 1 {
			t.Errorf("%s primary auth-key rows after acknowledgement = %v, want both acknowledged", states.name, primaryRows)
		}
		if !reflect.DeepEqual(rowsForAuthKey(states.rows, secondAuthKeyID), secondAuthBaseline) {
			t.Errorf("%s second auth-key state changed during acknowledgement: %v", states.name, states.rows)
		}
	}
	postgresAckTimestamps := readRemovalTimestamps(postgres, postgresFixture)
	sqliteAckTimestamps := readRemovalTimestamps(sqliteStore, sqliteFixture)
	if got := acknowledge(postgres, postgresFixture, 202, 22, 2); !reflect.DeepEqual(got, postgresAck) {
		t.Fatalf("repeated Postgres acknowledgement = %v, want %v", got, postgresAck)
	}
	if got := acknowledge(sqliteStore, sqliteFixture, 202, 22, 2); !reflect.DeepEqual(got, sqliteAck) {
		t.Fatalf("repeated SQLite acknowledgement = %v, want %v", got, sqliteAck)
	}
	postgresReplayState, sqliteReplayState := assertRemovalStateParity("acknowledgement replay")
	assertForeignOwnerRemovalUnchanged("member acknowledgement replay")
	if !reflect.DeepEqual(postgresReplayState, postgresAckState) || !reflect.DeepEqual(sqliteReplayState, sqliteAckState) {
		t.Fatalf("replayed acknowledgement changed persisted state: before Postgres=%v SQLite=%v, after Postgres=%v SQLite=%v",
			postgresAckState, sqliteAckState, postgresReplayState, sqliteReplayState)
	}
	postgresReplayTimestamps := readRemovalTimestamps(postgres, postgresFixture)
	sqliteReplayTimestamps := readRemovalTimestamps(sqliteStore, sqliteFixture)
	if !reflect.DeepEqual(postgresReplayTimestamps, postgresAckTimestamps) || !reflect.DeepEqual(sqliteReplayTimestamps, sqliteAckTimestamps) {
		t.Fatalf("replayed acknowledgement changed timestamps: Postgres before=%v after=%v; SQLite before=%v after=%v",
			postgresAckTimestamps, postgresReplayTimestamps, sqliteAckTimestamps, sqliteReplayTimestamps)
	}
	duplicateAcknowledgedDelivery := []int64{92_001, 92_001}
	if err := postgres.q.MarkChatRemovalEventsDeliveredForAuthKey(ctx, db.MarkChatRemovalEventsDeliveredForAuthKeyParams{
		OwnerID: postgresFixture.member.ID, AuthKeyID: authKeyID, ChatIds: duplicateAcknowledgedDelivery,
	}); err != nil {
		t.Fatalf("Postgres rejected duplicate delivery for an acknowledged removal event: %v", err)
	}
	if err := sqliteGenerated.MarkChatRemovalEventsDeliveredForAuthKey(ctx, dbsqlite.MarkChatRemovalEventsDeliveredForAuthKeyParams{
		OwnerID: sqliteFixture.member.ID, AuthKeyID: authKeyID, ChatIds: duplicateAcknowledgedDelivery,
	}); err != nil {
		t.Fatalf("SQLite rejected duplicate delivery for an acknowledged removal event: %v", err)
	}
	postgresDeliveryReplay, sqliteDeliveryReplay := assertRemovalStateParity("acknowledged delivery replay")
	assertForeignOwnerRemovalUnchanged("acknowledged member delivery replay")
	if !reflect.DeepEqual(postgresDeliveryReplay, postgresAckState) || !reflect.DeepEqual(sqliteDeliveryReplay, sqliteAckState) {
		t.Fatalf("acknowledged delivery replay changed persisted state: before Postgres=%v SQLite=%v, after Postgres=%v SQLite=%v",
			postgresAckState, sqliteAckState, postgresDeliveryReplay, sqliteDeliveryReplay)
	}
	postgresDeliveryTimestamps := readRemovalTimestamps(postgres, postgresFixture)
	sqliteDeliveryTimestamps := readRemovalTimestamps(sqliteStore, sqliteFixture)
	if !reflect.DeepEqual(postgresDeliveryTimestamps, postgresAckTimestamps) || !reflect.DeepEqual(sqliteDeliveryTimestamps, sqliteAckTimestamps) {
		t.Fatalf("delivery replay of acknowledged rows changed timestamps: Postgres before=%v after=%v; SQLite before=%v after=%v",
			postgresAckTimestamps, postgresDeliveryTimestamps, sqliteAckTimestamps, sqliteDeliveryTimestamps)
	}
	for _, issue := range []struct {
		name    string
		store   *Store
		fixture chatFixture
	}{
		{name: "Postgres", store: postgres, fixture: postgresFixture},
		{name: "SQLite", store: sqliteStore, fixture: sqliteFixture},
	} {
		if err := issue.store.q.MarkChatRemovalEventsIssuedForAuthKey(ctx, db.MarkChatRemovalEventsIssuedForAuthKeyParams{
			OwnerID: issue.fixture.member.ID, AuthKeyID: authKeyID,
			DifferenceStatePts: 24, DifferenceStateQts: 2, DifferenceStateDate: 205,
			ResumeDate: 150, ChatIds: []int64{92_001},
		}); err != nil {
			t.Fatalf("%s rejected single issuance for existing removal event: %v", issue.name, err)
		}
	}
	postgresBeforeDuplicateIssue, sqliteBeforeDuplicateIssue := assertRemovalStateParity("single existing-event issuance")
	if err := postgres.q.MarkChatRemovalEventsIssuedForAuthKey(ctx, db.MarkChatRemovalEventsIssuedForAuthKeyParams{
		OwnerID: postgresFixture.member.ID, AuthKeyID: authKeyID,
		DifferenceStatePts: 25, DifferenceStateQts: 2, DifferenceStateDate: 206,
		ResumeDate: 150, ChatIds: []int64{92_001, 92_001},
	}); err == nil {
		t.Fatal("Postgres accepted duplicate issued chat ids")
	}
	if err := sqliteGenerated.MarkChatRemovalEventsIssuedForAuthKey(ctx, dbsqlite.MarkChatRemovalEventsIssuedForAuthKeyParams{
		OwnerID: sqliteFixture.member.ID, AuthKeyID: authKeyID,
		DifferenceStatePts: 25, DifferenceStateQts: 2, DifferenceStateDate: 206,
		ResumeDate: 150, ChatIds: []int64{92_001, 92_001},
	}); err == nil {
		t.Fatal("SQLite accepted duplicate issued chat ids")
	}
	postgresAfterDuplicateIssue, sqliteAfterDuplicateIssue := assertRemovalStateParity("rejected duplicate issuance")
	assertForeignOwnerRemovalUnchanged("rejected duplicate issuance")
	if !reflect.DeepEqual(postgresAfterDuplicateIssue, postgresBeforeDuplicateIssue) || !reflect.DeepEqual(sqliteAfterDuplicateIssue, sqliteBeforeDuplicateIssue) {
		t.Fatalf("rejected duplicate issuance changed persisted state: before Postgres=%v SQLite=%v, after Postgres=%v SQLite=%v",
			postgresBeforeDuplicateIssue, sqliteBeforeDuplicateIssue, postgresAfterDuplicateIssue, sqliteAfterDuplicateIssue)
	}
}

func TestPostgresShortPTSArrayAbortsTransaction(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx, postgres, _ := openMessageWritesParityPair(t)
	owner, err := postgres.CreateUser(ctx, "+15559872000")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	tx, err := postgres.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin Postgres transaction: %v", err)
	}
	t.Cleanup(func() {
		if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("rollback Postgres transaction: %v", err)
		}
	})
	if err := postgres.queriesForDBTX(tx).InsertNewMessageEvents(ctx, db.InsertNewMessageEventsParams{
		OwnerIds: []int64{owner.ID, owner.ID}, Pts: []int64{1},
		Type: int16(EventNewMessage), LocalIds: []int64{1, 2},
	}); err == nil {
		t.Fatal("Postgres accepted an event batch with a short PTS array")
	}
	if _, err := tx.Exec(ctx, "SELECT 1"); err == nil {
		t.Fatal("Postgres transaction remained usable after the short PTS statement error")
	} else {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "25P02" {
			t.Fatalf("transaction state error = %v, want PostgreSQL 25P02", err)
		}
	}
}

func TestBulkMessageWritesRejectMismatchedParallelArrays(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx, postgres, sqliteStore := openMessageWritesParityPair(t)

	seed := func(s *Store) (User, User) {
		t.Helper()
		owner, err := s.CreateUser(ctx, "+15559872001")
		if err != nil {
			t.Fatalf("create owner: %v", err)
		}
		peer, err := s.CreateUser(ctx, "+15559872002")
		if err != nil {
			t.Fatalf("create peer: %v", err)
		}
		return owner, peer
	}
	postgresOwner, postgresPeer := seed(postgres)
	sqliteOwner, sqlitePeer := seed(sqliteStore)

	dialects := []struct {
		name        string
		store       *Store
		owner, peer User
	}{
		{name: "Postgres", store: postgres, owner: postgresOwner, peer: postgresPeer},
		{name: "SQLite", store: sqliteStore, owner: sqliteOwner, peer: sqlitePeer},
	}
	for _, dialect := range dialects {
		t.Run(dialect.name, func(t *testing.T) {
			channelID := int64(9_100_000)
			if err := messageWriteExec(ctx, dialect.store,
				`INSERT INTO channels (id, title, creator_id, megagroup) VALUES ($1, $2, $3, $4)`,
				`INSERT INTO channels (id, title, creator_id, megagroup) VALUES (?1, ?2, ?3, ?4)`,
				channelID, dialect.name+" validation channel", dialect.owner.ID, true,
			); err != nil {
				t.Fatalf("seed channel: %v", err)
			}
			fileIDs := make([]int64, 2)
			for i := range fileIDs {
				file, err := dialect.store.AllocateFile(ctx, dialect.owner.ID, 1, "image/jpeg", "validation.jpg", 1_000)
				if err != nil {
					t.Fatalf("allocate valid file fixture: %v", err)
				}
				fileIDs[i] = file.ID
			}
			newDialogs := func(caseID int) db.UpsertDialogsParams {
				peerID := int64(900_000 + caseID*2)
				return db.UpsertDialogsParams{
					OwnerIds: []int64{dialect.owner.ID, dialect.peer.ID}, PeerType: int16(PeerTypeUser),
					PeerIds: []int64{peerID, peerID + 1}, TopMessages: []int64{3, 4},
					UnreadCounts: []int32{1, 2},
				}
			}
			for caseID, mismatch := range []struct {
				name   string
				mutate func(*db.UpsertDialogsParams)
			}{
				{name: "owner ids", mutate: func(arg *db.UpsertDialogsParams) { arg.OwnerIds = arg.OwnerIds[:1] }},
				{name: "peer ids", mutate: func(arg *db.UpsertDialogsParams) { arg.PeerIds = arg.PeerIds[:1] }},
				{name: "top messages", mutate: func(arg *db.UpsertDialogsParams) { arg.TopMessages = arg.TopMessages[:1] }},
				{name: "unread counts", mutate: func(arg *db.UpsertDialogsParams) { arg.UnreadCounts = arg.UnreadCounts[:1] }},
			} {
				t.Run("UpsertDialogs/"+mismatch.name, func(t *testing.T) {
					arg := newDialogs(caseID)
					mismatch.mutate(&arg)
					if err := dialect.store.q.UpsertDialogs(ctx, arg); err == nil {
						t.Error("UpsertDialogs accepted mismatched parallel arrays")
					}
					assertMessageWriteRowsAbsent(t, ctx, dialect.store,
						`SELECT count(*) FROM dialogs WHERE owner_id = $1 AND peer_id = $2`,
						`SELECT count(*) FROM dialogs WHERE owner_id = ?1 AND peer_id = ?2`,
						dialect.owner.ID, arg.PeerIds[0],
					)
				})
			}

			newEvents := func(caseID int) db.InsertNewMessageEventsParams {
				pts := int64(1000 + caseID*2)
				return db.InsertNewMessageEventsParams{
					OwnerIds: []int64{dialect.owner.ID, dialect.owner.ID}, Pts: []int64{pts, pts + 1},
					Type: int16(EventNewMessage), LocalIds: []int64{1, 2},
				}
			}
			for caseID, mismatch := range []struct {
				name   string
				mutate func(*db.InsertNewMessageEventsParams)
			}{
				{name: "owner ids", mutate: func(arg *db.InsertNewMessageEventsParams) { arg.OwnerIds = arg.OwnerIds[:1] }},
				{name: "pts", mutate: func(arg *db.InsertNewMessageEventsParams) { arg.Pts = arg.Pts[:1] }},
				{name: "local ids", mutate: func(arg *db.InsertNewMessageEventsParams) { arg.LocalIds = arg.LocalIds[:1] }},
				{name: "duplicate owner/pts key", mutate: func(arg *db.InsertNewMessageEventsParams) { arg.Pts[1] = arg.Pts[0] }},
			} {
				t.Run("InsertNewMessageEvents/"+mismatch.name, func(t *testing.T) {
					argCaseID := caseID + 100
					pts := int64(1000 + argCaseID*2)
					arg := newEvents(argCaseID)
					mismatch.mutate(&arg)
					if err := dialect.store.q.InsertNewMessageEvents(ctx, arg); err == nil {
						t.Error("InsertNewMessageEvents accepted mismatched parallel arrays")
					}
					assertMessageWriteRowsAbsent(t, ctx, dialect.store,
						`SELECT count(*) FROM message_events WHERE owner_id = $1 AND pts IN ($2, $3)`,
						`SELECT count(*) FROM message_events WHERE owner_id = ?1 AND pts IN (?2, ?3)`,
						dialect.owner.ID, pts, pts+1,
					)
				})
			}

			newAlbum := func(caseID int) db.InsertAlbumMessagesParams {
				localID := int64(2000 + caseID*2)
				randomID := int64(70 + caseID*2)
				return db.InsertAlbumMessagesParams{
					OwnerIds: []int64{dialect.owner.ID, dialect.owner.ID}, LocalIds: []int64{localID, localID + 1},
					PeerType: int16(PeerTypeUser), PeerIds: []int64{dialect.peer.ID, dialect.peer.ID},
					FromID: dialect.owner.ID, Texts: []string{"first", "second"}, Outs: []bool{true, true},
					RandomIds: []int64{randomID, randomID + 1}, PeerLocalIds: []int64{11, 12}, FanoutIds: []int64{0, 0},
					FileIds: fileIDs, GroupedID: 9101, Entities: []string{"", ""},
					ReplyToMsgIds: []int32{0, 0}, QuoteTexts: []string{"", ""}, QuoteEntities: []string{"", ""}, QuoteOffsets: []int32{-1, -1},
				}
			}
			for caseID, mismatch := range []struct {
				name   string
				mutate func(*db.InsertAlbumMessagesParams)
			}{
				{name: "owner ids", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.OwnerIds = arg.OwnerIds[:1] }},
				{name: "local ids", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.LocalIds = arg.LocalIds[:1] }},
				{name: "peer ids", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.PeerIds = arg.PeerIds[:1] }},
				{name: "texts", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.Texts = arg.Texts[:1] }},
				{name: "outs", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.Outs = arg.Outs[:1] }},
				{name: "random ids", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.RandomIds = arg.RandomIds[:1] }},
				{name: "peer local ids", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.PeerLocalIds = arg.PeerLocalIds[:1] }},
				{name: "fanout ids", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.FanoutIds = arg.FanoutIds[:1] }},
				{name: "file ids", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.FileIds = arg.FileIds[:1] }},
				{name: "reply ids", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.ReplyToMsgIds = arg.ReplyToMsgIds[:1] }},
				{name: "entities longer than rows", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.Entities = append(arg.Entities, "") }},
				{name: "duplicate owner/local id key", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.LocalIds[1] = arg.LocalIds[0] }},
				{name: "invalid UTF-8 text", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.Texts[0] = string([]byte{0xff}) }},
				{name: "NUL in text", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.Texts[0] = "bad\x00text" }},
				{name: "invalid UTF-8 entities", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.Entities[0] = string([]byte{0xff}) }},
				{name: "NUL in entities", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.Entities[0] = "[]\x00" }},
				{name: "malformed entities JSON", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.Entities[0] = "{" }},
				{name: "JSONB NUL escape in entities", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.Entities[0] = `{"x":"\u0000"}` }},
				{name: "unpaired JSONB surrogate in entities", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.Entities[0] = `{"x":"\uD800"}` }},
				{name: "JSONB numeric integer overflow", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.Entities[0] = `{"x":1e1000000}` }},
				{name: "JSONB numeric scale overflow", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.Entities[0] = `{"x":1e-1000000}` }},
				{name: "JSONB numeric exponent overflow", mutate: func(arg *db.InsertAlbumMessagesParams) { arg.Entities[0] = `{"x":0e1073741824}` }},
			} {
				t.Run("InsertAlbumMessages/"+mismatch.name, func(t *testing.T) {
					argCaseID := caseID + 200
					localID := int64(2000 + argCaseID*2)
					arg := newAlbum(argCaseID)
					mismatch.mutate(&arg)
					if err := dialect.store.q.InsertAlbumMessages(ctx, arg); err == nil {
						t.Error("InsertAlbumMessages accepted invalid bulk input")
					}
					assertMessageWriteRowsAbsent(t, ctx, dialect.store,
						`SELECT count(*) FROM messages WHERE owner_id = $1 AND local_id IN ($2, $3)`,
						`SELECT count(*) FROM messages WHERE owner_id = ?1 AND local_id IN (?2, ?3)`,
						dialect.owner.ID, localID, localID+1,
					)
				})
			}

			newChannelAlbum := func(caseID int) db.InsertChannelAlbumMessagesParams {
				localID := int64(8000 + caseID*2)
				randomID := int64(80 + caseID*2)
				return db.InsertChannelAlbumMessagesParams{
					ChannelID: channelID, LocalIds: []int64{localID, localID + 1}, FromID: dialect.owner.ID,
					Texts: []string{"first", "second"}, RandomIds: []int64{randomID, randomID + 1}, FileIds: fileIDs,
					GroupedID: 9201, Entities: []string{"", ""},
				}
			}
			for caseID, mismatch := range []struct {
				name   string
				mutate func(*db.InsertChannelAlbumMessagesParams)
			}{
				{name: "local ids", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { arg.LocalIds = arg.LocalIds[:1] }},
				{name: "texts", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { arg.Texts = arg.Texts[:1] }},
				{name: "random ids", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { arg.RandomIds = arg.RandomIds[:1] }},
				{name: "file ids longer than rows", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { arg.FileIds = append(arg.FileIds, arg.FileIds[0]) }},
				{name: "entities longer than rows", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { arg.Entities = append(arg.Entities, "") }},
				{name: "duplicate channel/local id key", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { arg.LocalIds[1] = arg.LocalIds[0] }},
				{name: "invalid UTF-8 text", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { arg.Texts[0] = string([]byte{0xff}) }},
				{name: "NUL in text", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { arg.Texts[0] = "bad\x00text" }},
				{name: "invalid UTF-8 entities", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { arg.Entities[0] = string([]byte{0xff}) }},
				{name: "NUL in entities", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { arg.Entities[0] = "[]\x00" }},
				{name: "malformed entities JSON", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { arg.Entities[0] = "{" }},
				{name: "JSONB NUL escape in entities", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { arg.Entities[0] = `{"x":"\u0000"}` }},
				{name: "unpaired JSONB surrogate in entities", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { arg.Entities[0] = `{"x":"\uD800"}` }},
				{name: "JSONB numeric integer overflow", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { arg.Entities[0] = `{"x":1e1000000}` }},
				{name: "JSONB numeric scale overflow", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { arg.Entities[0] = `{"x":1e-1000000}` }},
				{name: "JSONB numeric exponent overflow", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { arg.Entities[0] = `{"x":0e1073741824}` }},
				{name: "NUL in post author", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { value := "bad\x00author"; arg.PostAuthor = &value }},
				{name: "invalid UTF-8 post author", mutate: func(arg *db.InsertChannelAlbumMessagesParams) { value := string([]byte{0xff}); arg.PostAuthor = &value }},
			} {
				t.Run("InsertChannelAlbumMessages/"+mismatch.name, func(t *testing.T) {
					argCaseID := caseID + 300
					localID := int64(8000 + argCaseID*2)
					arg := newChannelAlbum(argCaseID)
					mismatch.mutate(&arg)
					if err := dialect.store.q.InsertChannelAlbumMessages(ctx, arg); err == nil {
						t.Error("InsertChannelAlbumMessages accepted invalid bulk input")
					}
					assertMessageWriteRowsAbsent(t, ctx, dialect.store,
						`SELECT count(*) FROM channel_messages WHERE channel_id = $1 AND local_id IN ($2, $3)`,
						`SELECT count(*) FROM channel_messages WHERE channel_id = ?1 AND local_id IN (?2, ?3)`,
						channelID, localID, localID+1,
					)
				})
			}

			newChannelEvents := func(caseID int) db.InsertChannelNewMessageEventsParams {
				pts := int64(9000 + caseID*2)
				return db.InsertChannelNewMessageEventsParams{
					ChannelID: channelID, Pts: []int64{pts, pts + 1}, Type: int16(EventNewMessage),
					LocalIds: []int64{int64(caseID*2 + 1), int64(caseID*2 + 2)},
				}
			}
			for caseID, mismatch := range []struct {
				name   string
				mutate func(*db.InsertChannelNewMessageEventsParams)
			}{
				{name: "pts", mutate: func(arg *db.InsertChannelNewMessageEventsParams) { arg.Pts = arg.Pts[:1] }},
				{name: "local ids", mutate: func(arg *db.InsertChannelNewMessageEventsParams) { arg.LocalIds = arg.LocalIds[:1] }},
				{name: "duplicate channel/pts key", mutate: func(arg *db.InsertChannelNewMessageEventsParams) { arg.Pts[1] = arg.Pts[0] }},
			} {
				t.Run("InsertChannelNewMessageEvents/"+mismatch.name, func(t *testing.T) {
					argCaseID := caseID + 400
					pts := int64(9000 + argCaseID*2)
					arg := newChannelEvents(argCaseID)
					mismatch.mutate(&arg)
					if err := dialect.store.q.InsertChannelNewMessageEvents(ctx, arg); err == nil {
						t.Error("InsertChannelNewMessageEvents accepted invalid bulk input")
					}
					assertMessageWriteRowsAbsent(t, ctx, dialect.store,
						`SELECT count(*) FROM channel_events WHERE channel_id = $1 AND pts IN ($2, $3)`,
						`SELECT count(*) FROM channel_events WHERE channel_id = ?1 AND pts IN (?2, ?3)`,
						channelID, pts, pts+1,
					)
				})
			}

		})
	}
}

func assertMessageWriteRowsAbsent(t *testing.T, ctx context.Context, s *Store, postgresSQL, sqliteSQL string, args ...any) {
	t.Helper()
	rows, err := messageWriteRows(ctx, s, postgresSQL, sqliteSQL, args...)
	if err != nil {
		t.Fatalf("count rows after rejected write: %v", err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("count query returned no result")
	}
	var count int64
	if err := rows.Scan(&count); err != nil {
		t.Fatalf("scan row count: %v", err)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read row count: %v", err)
	}
	if count != 0 {
		t.Fatalf("rejected write left %d matching rows, want none", count)
	}
}

func readMessageWriteIntRows(ctx context.Context, s *Store, postgresSQL, sqliteSQL string, columnCount int, args ...any) ([][]int64, error) {
	rows, err := messageWriteRows(ctx, s, postgresSQL, sqliteSQL, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result [][]int64
	for rows.Next() {
		values := make([]int64, columnCount)
		dest := make([]any, columnCount)
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		result = append(result, values)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func assertAlbumDatesAndExpiries(t *testing.T, name string, rows [][]int64, wantRows int, ttlSeconds int64) {
	t.Helper()
	if len(rows) != wantRows {
		t.Fatalf("%s album timestamp rows = %d, want %d", name, len(rows), wantRows)
	}
	for i, row := range rows {
		if row[0] <= 0 || row[1]-row[0] != ttlSeconds*1_000_000 {
			t.Errorf("%s album row %d date/expiry = %v, want positive date and %d-second TTL", name, i, row, ttlSeconds)
		}
		if i > 0 && (row[0] != rows[0][0] || row[1] != rows[0][1]) {
			t.Errorf("%s album row %d date/expiry = %v, want shared date/expiry %v", name, i, row, rows[0])
		}
	}
}
