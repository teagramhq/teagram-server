package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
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
