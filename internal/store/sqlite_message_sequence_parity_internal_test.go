package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	sqlite3 "github.com/ncruces/go-sqlite3"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

func TestMessageSequencesMatchPostgresAcrossRestartAndPrune(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx := context.Background()
	key := pgtest.EncKey()
	postgres, err := Open(ctx, pgtest.DSN(t), key, WithoutBlobStore())
	if err != nil {
		t.Fatalf("open Postgres store: %v", err)
	}
	t.Cleanup(func() {
		if err := postgres.Close(); err != nil {
			t.Errorf("close Postgres store: %v", err)
		}
	})

	sqlitePath := filepath.Join(t.TempDir(), "message-sequences.db")
	sqliteStore, err := Open(ctx, "sqlite:"+sqlitePath, key, WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteStore.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	nextIDs := func(t *testing.T, s *Store) (int64, int64) {
		t.Helper()
		fanoutID, err := s.q.NextFanoutID(ctx)
		if err != nil {
			t.Fatalf("allocate fanout id: %v", err)
		}
		secretChatID, err := s.q.NextSecretChatID(ctx)
		if err != nil {
			t.Fatalf("allocate secret chat id: %v", err)
		}
		return fanoutID, secretChatID
	}
	postgresFirstFanout, postgresFirstSecret := nextIDs(t, postgres)
	sqliteFirstFanout, sqliteFirstSecret := nextIDs(t, sqliteStore)
	if sqliteFirstFanout != postgresFirstFanout || sqliteFirstSecret != postgresFirstSecret {
		t.Fatalf("first allocated IDs: SQLite=(%d,%d), Postgres=(%d,%d)",
			sqliteFirstFanout, sqliteFirstSecret, postgresFirstFanout, postgresFirstSecret)
	}

	seedFanoutRow := func(t *testing.T, s *Store, phone string, fanoutID int64) {
		t.Helper()
		owner, err := s.CreateUser(ctx, phone)
		if err != nil {
			t.Fatalf("create message owner: %v", err)
		}
		if err := s.q.InsertMessage(ctx, db.InsertMessageParams{
			OwnerID: owner.ID, LocalID: 1, PeerType: int16(PeerTypeUser), PeerID: owner.ID,
			FromID: owner.ID, Message: "sequence row", Out: true, FanoutID: fanoutID,
		}); err != nil {
			t.Fatalf("insert allocated fanout row: %v", err)
		}
		query := "DELETE FROM messages WHERE fanout_id = $1"
		if _, ok := s.pool.(*sqlitePool); ok {
			query = "DELETE FROM messages WHERE fanout_id = ?1"
		}
		if _, err := s.pool.Exec(ctx, query, fanoutID); err != nil {
			t.Fatalf("prune allocated fanout row: %v", err)
		}
	}
	seedFanoutRow(t, postgres, "+15559870001", postgresFirstFanout)
	seedFanoutRow(t, sqliteStore, "+15559870001", sqliteFirstFanout)

	if err := sqliteStore.Close(); err != nil {
		t.Fatalf("close SQLite store before restart: %v", err)
	}
	sqliteStore, err = Open(ctx, "sqlite:"+sqlitePath, key, WithoutBlobStore())
	if err != nil {
		t.Fatalf("reopen SQLite store: %v", err)
	}
	postgresNextFanout, postgresNextSecret := nextIDs(t, postgres)
	sqliteNextFanout, sqliteNextSecret := nextIDs(t, sqliteStore)
	if sqliteNextFanout != postgresNextFanout || sqliteNextSecret != postgresNextSecret {
		t.Fatalf("IDs after restart and prune: SQLite=(%d,%d), Postgres=(%d,%d)",
			sqliteNextFanout, sqliteNextSecret, postgresNextFanout, postgresNextSecret)
	}
	if sqliteNextFanout <= sqliteFirstFanout || sqliteNextSecret <= sqliteFirstSecret {
		t.Fatalf("SQLite reused sequence values: first=(%d,%d), next=(%d,%d)",
			sqliteFirstFanout, sqliteFirstSecret, sqliteNextFanout, sqliteNextSecret)
	}
}

func TestMessageSequencesSurviveTransactionRollbackParity(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx, postgres, sqliteStore := openMessageWritesParityPair(t)

	type allocation struct {
		fanoutBefore int64
		secretBefore int64
		fanoutAfter  int64
		secretAfter  int64
	}
	allocateAndRollback := func(t *testing.T, s *Store) allocation {
		t.Helper()
		tx, err := s.beginWithSQLiteSequenceReservations(ctx, 1, 1)
		if err != nil {
			t.Fatalf("begin allocator transaction: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
		qtx := s.queriesForTx(tx)
		fanoutID, err := qtx.NextFanoutID(ctx)
		if err != nil {
			t.Fatalf("allocate fanout id in transaction: %v", err)
		}
		secretChatID, err := qtx.NextSecretChatID(ctx)
		if err != nil {
			t.Fatalf("allocate secret chat id in transaction: %v", err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatalf("roll back allocator transaction: %v", err)
		}
		fanoutNext, err := s.q.NextFanoutID(ctx)
		if err != nil {
			t.Fatalf("allocate next fanout id: %v", err)
		}
		secretNext, err := s.q.NextSecretChatID(ctx)
		if err != nil {
			t.Fatalf("allocate next secret chat id: %v", err)
		}
		return allocation{
			fanoutBefore: fanoutID,
			secretBefore: secretChatID,
			fanoutAfter:  fanoutNext,
			secretAfter:  secretNext,
		}
	}

	postgresIDs := allocateAndRollback(t, postgres)
	sqliteIDs := allocateAndRollback(t, sqliteStore)
	if sqliteIDs != postgresIDs {
		t.Fatalf("IDs after transaction rollback: SQLite=%+v, Postgres=%+v", sqliteIDs, postgresIDs)
	}
	if sqliteIDs.fanoutAfter <= sqliteIDs.fanoutBefore || sqliteIDs.secretAfter <= sqliteIDs.secretBefore {
		t.Fatalf("SQLite reused rolled-back sequence IDs: %+v", sqliteIDs)
	}
}

func TestSQLiteTransactionalSequenceAllocationSurvivesRollbackAndRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "message-sequences-transactional-rollback.db")
	store, err := Open(ctx, "sqlite:"+path, pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	tx, err := store.begin(ctx)
	if err != nil {
		t.Fatalf("begin sequence transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after rollback
	if _, err := store.queriesForTx(tx).NextFanoutID(ctx); err == nil {
		t.Fatal("transaction without a durable reservation allocated a fanout ID")
	}
	allocator, ok := tx.(interface {
		allocateSQLiteSecretChatIDAfterCharge(context.Context) (int64, error)
	})
	if !ok {
		t.Fatal("transaction has no post-charge SQLite secret chat allocator")
	}
	rolledBackID, err := allocator.allocateSQLiteSecretChatIDAfterCharge(ctx)
	if err != nil {
		t.Fatalf("allocate secret chat ID in transaction: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("roll back sequence transaction: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close SQLite store before restart: %v", err)
	}
	store, err = Open(ctx, "sqlite:"+path, pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("reopen SQLite store: %v", err)
	}
	nextID, err := store.q.NextSecretChatID(ctx)
	if err != nil {
		t.Fatalf("allocate secret chat ID after restart: %v", err)
	}
	if nextID <= rolledBackID {
		t.Fatalf("restart reused transactionally allocated secret chat ID: rolled back=%d, next=%d", rolledBackID, nextID)
	}
}

func TestMessageSequencesSurviveGroupedSavepointRollbackAndBatchFailure(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(
		filepath.Join(t.TempDir(), "message-sequences-group-rollback.db"),
		pgtest.EncKey(),
		sqlite.Options{WriteBatchDelay: 5 * time.Second},
	)
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	if _, err := database.ExecContext(ctx, `CREATE TABLE sequence_batch_parent (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create deferred foreign-key parent: %v", err)
	}
	if _, err := database.ExecContext(ctx, `
		CREATE TABLE sequence_batch_child (
			parent_id INTEGER REFERENCES sequence_batch_parent(id) DEFERRABLE INITIALLY DEFERRED
		)`); err != nil {
		t.Fatalf("create deferred foreign-key child: %v", err)
	}
	fanoutIDs, err := reserveSQLiteSequenceBlock(ctx, database, sqlite.SequenceMessageFanout, 2)
	if err != nil {
		t.Fatalf("reserve fanout IDs for grouped scopes: %v", err)
	}
	secretChatIDs, err := reserveSQLiteSequenceBlock(ctx, database, sqlite.SequenceSecretChatID, 2)
	if err != nil {
		t.Fatalf("reserve secret chat IDs for grouped scopes: %v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	firstRawTx, err := database.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin ID allocation scope: %v", err)
	}
	firstTx := &sqlitePoolTx{tx: firstRawTx}
	defer func() { _ = firstTx.Rollback(ctx) }() //nolint:errcheck // no-op after rollback
	firstTx.setSQLiteSequenceReservations(fanoutIDs[:1], secretChatIDs[:1])
	firstSQLiteQueries := dbsqlite.New(firstRawTx)
	firstQueries := newSQLiteMessageWritesQuerier(newSQLiteQuerier(firstSQLiteQueries), firstTx, firstSQLiteQueries)
	fanoutID, err := firstQueries.NextFanoutID(ctx)
	if err != nil {
		t.Fatalf("allocate fanout ID in first scope: %v (rollback: %v)", err, firstTx.Rollback(ctx))
	}
	secretChatID, err := firstQueries.NextSecretChatID(ctx)
	if err != nil {
		t.Fatalf("allocate secret chat ID in first scope: %v (rollback: %v)", err, firstTx.Rollback(ctx))
	}

	secondQueued := make(chan struct{})
	secondContext, cancelSecond := context.WithTimeout(ctx, 10*time.Second)
	defer cancelSecond()
	secondContext = sqlite.WithWriteQueueObserver(secondContext, func() { close(secondQueued) })
	secondStarted := make(chan struct {
		tx  *sqlite.Tx
		err error
	}, 1)
	go func() {
		tx, err := database.BeginWriteTx(secondContext)
		secondStarted <- struct {
			tx  *sqlite.Tx
			err error
		}{tx: tx, err: err}
	}()
	select {
	case <-secondQueued:
	case <-secondContext.Done():
		cancel()
		if err := firstTx.Rollback(context.Background()); err != nil {
			t.Errorf("roll back first caller after timeout: %v", err)
		}
		secondResult := <-secondStarted
		if secondResult.tx != nil {
			if err := secondResult.tx.Rollback(); err != nil {
				t.Errorf("roll back second caller after timeout: %v", err)
			}
		}
		t.Fatalf("second caller was not admitted to the writer group: %v", secondResult.err)
	}

	if err := firstTx.Rollback(ctx); err != nil {
		t.Fatalf("roll back sequence allocation savepoint: %v", err)
	}
	secondResult := <-secondStarted
	if secondResult.err != nil {
		t.Fatalf("begin later statement scope: %v", secondResult.err)
	}
	secondTx := &sqlitePoolTx{tx: secondResult.tx}
	defer func() { _ = secondTx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	if _, err := secondTx.Exec(ctx, `INSERT INTO sequence_batch_child (parent_id) VALUES (1)`); err != nil {
		finishErr := secondTx.Rollback(ctx)
		t.Fatalf("insert deferred foreign-key violation: %v (second rollback: %v)", err, finishErr)
	}
	secondErr := secondTx.Commit(ctx)
	if !errors.Is(secondErr, sqlite3.CONSTRAINT_FOREIGNKEY) {
		t.Fatalf("later scope commit error = %v, want deferred foreign-key violation", secondErr)
	}

	nextRawTx, err := database.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("begin next ID allocation scope: %v", err)
	}
	nextTx := &sqlitePoolTx{tx: nextRawTx}
	defer func() { _ = nextTx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	nextTx.setSQLiteSequenceReservations(fanoutIDs[1:], secretChatIDs[1:])
	nextSQLiteQueries := dbsqlite.New(nextRawTx)
	nextQueries := newSQLiteMessageWritesQuerier(newSQLiteQuerier(nextSQLiteQueries), nextTx, nextSQLiteQueries)
	nextFanoutID, err := nextQueries.NextFanoutID(ctx)
	if err != nil {
		t.Fatalf("allocate fanout ID after batch rollback: %v (rollback: %v)", err, nextTx.Rollback(ctx))
	}
	nextSecretChatID, err := nextQueries.NextSecretChatID(ctx)
	if err != nil {
		t.Fatalf("allocate secret chat ID after batch rollback: %v (rollback: %v)", err, nextTx.Rollback(ctx))
	}
	if err := nextTx.Commit(ctx); err != nil {
		t.Fatalf("commit next ID allocation scope: %v", err)
	}
	if nextFanoutID <= fanoutID || nextSecretChatID <= secretChatID {
		t.Fatalf("grouped rollback reused allocator IDs: allocated=(%d,%d), next=(%d,%d)",
			fanoutID, secretChatID, nextFanoutID, nextSecretChatID)
	}
}

func TestMessageSequencesSurviveAutomaticTransactionRollback(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "message-sequences-auto-rollback.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	if _, err := store.pool.Exec(ctx, `CREATE TABLE rollback_unique (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create uniqueness fixture: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO rollback_unique (id) VALUES (1)`); err != nil {
		t.Fatalf("seed uniqueness fixture: %v", err)
	}

	tx, err := store.beginWithSQLiteSequenceReservations(ctx, 1, 1)
	if err != nil {
		t.Fatalf("begin sequence transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after automatic rollback
	queries := store.queriesForTx(tx)
	fanoutID, err := queries.NextFanoutID(ctx)
	if err != nil {
		t.Fatalf("allocate fanout ID before automatic rollback: %v (rollback: %v)", err, tx.Rollback(ctx))
	}
	secretChatID, err := queries.NextSecretChatID(ctx)
	if err != nil {
		t.Fatalf("allocate secret chat ID before automatic rollback: %v (rollback: %v)", err, tx.Rollback(ctx))
	}
	if _, err := tx.Exec(ctx, `INSERT OR ROLLBACK INTO rollback_unique (id) VALUES (1)`); err == nil {
		rollbackErr := tx.Rollback(ctx)
		t.Fatalf("INSERT OR ROLLBACK unexpectedly succeeded (rollback: %v)", rollbackErr)
	}
	if err := tx.Commit(ctx); err == nil {
		t.Fatal("commit after INSERT OR ROLLBACK succeeded")
	}

	nextFanoutID, err := store.q.NextFanoutID(ctx)
	if err != nil {
		t.Fatalf("allocate fanout ID after automatic rollback: %v", err)
	}
	nextSecretChatID, err := store.q.NextSecretChatID(ctx)
	if err != nil {
		t.Fatalf("allocate secret chat ID after automatic rollback: %v", err)
	}
	if nextFanoutID <= fanoutID || nextSecretChatID <= secretChatID {
		t.Fatalf("automatic rollback reused reserved IDs: allocated=(%d,%d), next=(%d,%d)",
			fanoutID, secretChatID, nextFanoutID, nextSecretChatID)
	}
}

func TestSQLiteAlbumSequenceReservationsUseConstantWriterTransactions(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "album-sequence-reservations.db")
	store, err := Open(ctx, "sqlite:"+path, pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	for _, count := range []int{1, 10} {
		var writerTransactions atomic.Int64
		observedCtx := sqlite.WithWriteQueueObserver(ctx, func() {
			writerTransactions.Add(1)
		})
		tx, err := store.beginWithSQLiteSequenceReservations(observedCtx, count, 0)
		if err != nil {
			t.Fatalf("begin with %d fanout reservations: %v", count, err)
		}
		defer func() { _ = tx.Rollback(observedCtx) }() //nolint:errcheck // no-op after rollback
		qtx := store.queriesForTx(tx)
		var firstID, lastID int64
		for i := range count {
			id, err := qtx.NextFanoutID(observedCtx)
			if err != nil {
				t.Fatalf("consume reserved fanout ID %d of %d: %v", i+1, count, err)
			}
			if i == 0 {
				firstID = id
			} else if id != lastID+1 {
				t.Fatalf("reserved fanout IDs are not consecutive: previous=%d, current=%d", lastID, id)
			}
			lastID = id
		}
		if err := tx.Rollback(observedCtx); err != nil {
			t.Fatalf("roll back %d fanout reservations: %v", count, err)
		}
		if got := writerTransactions.Load(); got != 2 {
			t.Errorf("%d fanout reservations used %d writer transactions, want one reservation transaction and one caller transaction", count, got)
		}
		if count == 10 {
			if err := store.Close(); err != nil {
				t.Fatalf("close SQLite store after rollback: %v", err)
			}
			store, err = Open(ctx, "sqlite:"+path, pgtest.EncKey(), WithoutBlobStore())
			if err != nil {
				t.Fatalf("reopen SQLite store after rollback: %v", err)
			}
			nextID, err := store.q.NextFanoutID(ctx)
			if err != nil {
				t.Fatalf("allocate fanout ID after restart: %v", err)
			}
			if nextID <= lastID || firstID <= 0 {
				t.Fatalf("restart did not preserve the consumed reservation block: first=%d last=%d next=%d", firstID, lastID, nextID)
			}
		}
	}
}
