//nolint:testpackage // in-package smoke test needs internal Store construction seams.
package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

func TestSQLiteStoreSendsMessageAndReadsBothHistories(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "store.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	pool := &sqliteSmokePool{db: database}
	store := &Store{
		pool: pool,
		q:    newSQLiteQuerier(dbsqlite.New(sqliteSmokeDBQueries{db: database})),
		queryForDBTX: func(DBTX) Querier {
			if tx := pool.currentTx(); tx != nil {
				return newSQLiteQuerier(dbsqlite.New(sqliteSmokeTxQueries{tx: tx}))
			}
			return newSQLiteQuerier(dbsqlite.New(sqliteSmokeDBQueries{db: database}))
		},
		locker:   sqliteSmokeLocker{},
		notifier: sqliteSmokeNotifier{},
		log:      slog.Default(),
	}

	sender, err := store.CreateUser(ctx, "+15551240001")
	if err != nil {
		t.Fatalf("create sender: %v", err)
	}
	recipient, err := store.CreateUser(ctx, "+15551240002")
	if err != nil {
		t.Fatalf("create recipient: %v", err)
	}

	message, senderPts, recipientPts, duplicate, err := store.SendMessage(ctx, sender.ID, recipient.ID, "encrypted SQLite hello", 91001, 0, 0)
	if err != nil {
		t.Fatalf("send message: %v", err)
	}
	if duplicate || senderPts != 1 || recipientPts != 1 {
		t.Fatalf("send result duplicate=%t sender pts=%d recipient pts=%d, want false/1/1", duplicate, senderPts, recipientPts)
	}
	if message.OwnerID != sender.ID || message.LocalID != 1 || message.Text != "encrypted SQLite hello" {
		t.Fatalf("sender message = %+v, want sender's first local message", message)
	}
	senderState, err := store.q.GetState(ctx, sender.ID)
	if err != nil {
		t.Fatalf("read sender state: %v", err)
	}
	recipientState, err := store.q.GetState(ctx, recipient.ID)
	if err != nil {
		t.Fatalf("read recipient state: %v", err)
	}
	if senderState.Pts != 1 || recipientState.Pts != 1 {
		t.Fatalf("persisted owner pts = %d/%d, want 1/1", senderState.Pts, recipientState.Pts)
	}

	for _, owner := range []struct {
		user     User
		peerID   int64
		wantOut  bool
		wantFrom int64
	}{
		{user: sender, peerID: recipient.ID, wantOut: true, wantFrom: sender.ID},
		{user: recipient, peerID: sender.ID, wantOut: false, wantFrom: sender.ID},
	} {
		history, err := store.History(ctx, owner.user.ID, PeerTypeUser, owner.peerID, 0, 10)
		if err != nil {
			t.Fatalf("read owner %d history: %v", owner.user.ID, err)
		}
		if len(history) != 1 {
			t.Fatalf("owner %d history has %d messages, want one: %+v", owner.user.ID, len(history), history)
		}
		got := history[0]
		if got.OwnerID != owner.user.ID || got.LocalID != 1 || got.Out != owner.wantOut || got.FromID != owner.wantFrom || got.Text != "encrypted SQLite hello" {
			t.Errorf("owner %d history message = %+v", owner.user.ID, got)
		}
	}

	paired, err := store.q.LockMessageCopiesForSearchPostings(ctx, db.LockMessageCopiesForSearchPostingsParams{
		OwnerIds: []int64{sender.ID, recipient.ID},
		LocalIds: []int64{1, 999},
	})
	if err != nil {
		t.Fatalf("read zipped owner/local ids: %v", err)
	}
	if len(paired) != 1 || paired[0].OwnerID != sender.ID || paired[0].LocalID != 1 {
		t.Fatalf("zipped message copies = %+v, want only sender's (owner, local_id) pair", paired)
	}
	empty, err := store.q.LockMessageCopiesForSearchPostings(ctx, db.LockMessageCopiesForSearchPostingsParams{})
	if err != nil {
		t.Fatalf("read empty owner/local id arrays: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("empty owner/local id arrays returned %+v", empty)
	}
}

func TestSQLiteStorePreservesPermanentChannelBan(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "permanent-ban.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	pool := &sqliteSmokePool{db: database}
	s := &Store{
		pool: pool,
		q:    newSQLiteQuerier(dbsqlite.New(sqliteSmokeDBQueries{db: database})),
		queryForDBTX: func(DBTX) Querier {
			if tx := pool.currentTx(); tx != nil {
				return newSQLiteQuerier(dbsqlite.New(sqliteSmokeTxQueries{tx: tx}))
			}
			return newSQLiteQuerier(dbsqlite.New(sqliteSmokeDBQueries{db: database}))
		},
		locker:   sqliteSmokeLocker{},
		notifier: sqliteSmokeNotifier{},
		log:      slog.Default(),
	}

	for _, query := range []string{
		`INSERT INTO users (id, kind) VALUES (1001, 'bot'), (1002, 'bot')`,
		`INSERT INTO channels (id, title, creator_id, megagroup) VALUES (2001, 'Permanent ban', 1001, 1)`,
		`INSERT INTO channel_state (channel_id) VALUES (2001)`,
		`INSERT INTO channel_participants (channel_id, user_id, role) VALUES (2001, 1001, 2), (2001, 1002, 0)`,
	} {
		if _, err := database.ExecContext(ctx, query); err != nil {
			t.Fatalf("insert permanent-ban fixture: %v", err)
		}
	}
	if err := s.SetChannelBan(ctx, 2001, 1001, 1002, nil, true); err != nil {
		t.Fatalf("ban member forever: %v", err)
	}

	participant, err := s.q.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: 2001, UserID: 1002,
	})
	if err != nil {
		t.Fatalf("read banned participant: %v", err)
	}
	if !participant.BannedUntil.Valid || participant.BannedUntil.InfinityModifier != pgtype.Infinity {
		t.Fatalf("banned_until = %#v, want PostgreSQL infinity", participant.BannedUntil)
	}
	if _, err := s.q.ChannelParticipantForDelete(ctx, db.ChannelParticipantForDeleteParams{
		ChannelID: 2001, UserID: 1002,
	}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("ported delete authorization query error = %v, want no row for permanent ban", err)
	}
}

func TestSQLiteArrayAdapterPreservesEmptyAnd64BitIntegerJSON(t *testing.T) {
	for _, test := range []struct {
		name string
		ids  []int64
		want string
	}{
		{name: "empty", ids: []int64{}, want: `[]`},
		{name: "64-bit", ids: []int64{9007199254740993}, want: `[9007199254740993]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := sqliteConvert[string](test.ids)
			if err != nil {
				t.Fatalf("encode integer IDs: %v", err)
			}
			if got != test.want {
				t.Fatalf("encoded IDs = %q, want %q", got, test.want)
			}
			var sqliteArgument any = test.ids
			converted, err := sqliteConvert[any](sqliteArgument)
			if err != nil {
				t.Fatalf("encode generated interface array argument: %v", err)
			}
			if converted != test.want {
				t.Fatalf("generated interface array argument = %#v, want %q", converted, test.want)
			}
		})
	}
}

func TestSQLiteAdapterPendingQueryReturnsTypedError(t *testing.T) {
	adapter := newSQLiteQuerier(nil)
	_, err := adapter.LockMessageSearchPostingDialogBuckets(context.Background(), db.LockMessageSearchPostingDialogBucketsParams{})
	var notPorted *QueryNotPortedError
	if !errors.As(err, &notPorted) || notPorted.Query != "LockMessageSearchPostingDialogBuckets" || !errors.Is(err, ErrQueryNotPorted) {
		t.Fatalf("pending query error = %#v, want typed SQLite not-ported error", err)
	}
}

// The smoke pool exposes the existing Store transaction seam while the SQLite
// backend owns query execution through its generated query adapter.
type sqliteSmokePool struct {
	db     *sqlite.DB
	active *sqlite.Tx
}

func (pool *sqliteSmokePool) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("raw PostgreSQL execution is unavailable in the SQLite smoke pool")
}

func (pool *sqliteSmokePool) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("raw PostgreSQL queries are unavailable in the SQLite smoke pool")
}

func (pool *sqliteSmokePool) QueryRow(context.Context, string, ...any) pgx.Row { return nil }

func (pool *sqliteSmokePool) Begin(ctx context.Context) (Tx, error) {
	tx, err := pool.db.BeginWriteTx(ctx)
	if err != nil {
		return nil, err
	}
	pool.active = tx
	return &sqliteSmokeTx{pool: pool, tx: tx}, nil
}

func (pool *sqliteSmokePool) BeginTx(context.Context, pgx.TxOptions) (Tx, error) {
	return nil, errors.New("SQLite smoke pool does not support transaction options")
}

func (pool *sqliteSmokePool) Acquire(context.Context) (PoolConn, error) {
	return nil, errors.New("SQLite smoke pool does not expose pinned connections")
}

func (*sqliteSmokePool) Close() {}

func (pool *sqliteSmokePool) currentTx() *sqlite.Tx { return pool.active }

type sqliteSmokeTx struct {
	pool *sqliteSmokePool
	tx   *sqlite.Tx
}

func (tx *sqliteSmokeTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("raw PostgreSQL execution is unavailable in the SQLite smoke transaction")
}

func (tx *sqliteSmokeTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("raw PostgreSQL queries are unavailable in the SQLite smoke transaction")
}

func (tx *sqliteSmokeTx) QueryRow(context.Context, string, ...any) pgx.Row { return nil }

func (tx *sqliteSmokeTx) Commit(context.Context) error {
	err := tx.tx.Commit()
	tx.pool.active = nil
	return err
}

func (tx *sqliteSmokeTx) Rollback(context.Context) error {
	err := tx.tx.Rollback()
	tx.pool.active = nil
	return err
}

type sqliteSmokeDBQueries struct{ db *sqlite.DB }

func (queries sqliteSmokeDBQueries) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return queries.db.ExecContext(ctx, query, args...)
}

func (queries sqliteSmokeDBQueries) QueryContext(ctx context.Context, query string, args ...any) (*sqlite.Rows, error) {
	return queries.db.WriteQueryContext(ctx, query, args...)
}

func (queries sqliteSmokeDBQueries) QueryRowContext(ctx context.Context, query string, args ...any) *sqlite.Row {
	return queries.db.WriteQueryRowContext(ctx, query, args...)
}

type sqliteSmokeTxQueries struct{ tx *sqlite.Tx }

func (queries sqliteSmokeTxQueries) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return queries.tx.ExecContext(ctx, query, args...)
}

func (queries sqliteSmokeTxQueries) QueryContext(ctx context.Context, query string, args ...any) (*sqlite.Rows, error) {
	return queries.tx.QueryContext(ctx, query, args...)
}

func (queries sqliteSmokeTxQueries) QueryRowContext(ctx context.Context, query string, args ...any) *sqlite.Row {
	return queries.tx.QueryRowContext(ctx, query, args...)
}

type sqliteSmokeLocker struct{ Locker }

func (sqliteSmokeLocker) XactLock(context.Context, Tx, int64) error { return nil }

type sqliteSmokeNotifier struct{ Notifier }

func (sqliteSmokeNotifier) Notify(context.Context, string, string) error { return nil }
