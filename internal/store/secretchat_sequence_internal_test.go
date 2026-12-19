package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

func TestSecretChatIDSequenceSkipsNoDedupOrRefusedRequests(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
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
	sqliteStore, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "secret-chat-sequences.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteStore.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	for _, dialect := range []struct {
		name  string
		store *Store
	}{
		{name: "Postgres", store: postgres},
		{name: "SQLite", store: sqliteStore},
	} {
		t.Run(dialect.name, func(t *testing.T) {
			admin, err := dialect.store.CreateUser(ctx, "+15559873101")
			if err != nil {
				t.Fatalf("create admin: %v", err)
			}
			participant, err := dialect.store.CreateUser(ctx, "+15559873102")
			if err != nil {
				t.Fatalf("create participant: %v", err)
			}
			ga := []byte("secret chat key")
			hash := sha256.Sum256(ga)
			first, duplicate, err := dialect.store.CreateSecretChatRequest(ctx, admin.ID, participant.ID, ga, hash[:], 11, RateLimitConfig{})
			if err != nil || duplicate {
				t.Fatalf("first request = (%+v, dup=%v, err=%v), want a new request", first, duplicate, err)
			}
			retry, duplicate, err := dialect.store.CreateSecretChatRequest(ctx, admin.ID, participant.ID, ga, hash[:], 11, RateLimitConfig{})
			if err != nil || !duplicate || retry.ID != first.ID {
				t.Fatalf("deduplicated retry = (%+v, dup=%v, err=%v), want original id %d", retry, duplicate, err, first.ID)
			}

			if _, err := dialect.store.q.InsertBlockedUser(ctx, db.InsertBlockedUserParams{BlockerID: admin.ID, BlockedID: participant.ID}); err != nil {
				t.Fatalf("seed block: %v", err)
			}
			budget := RateLimitConfig{Limit: 1, Window: time.Hour}
			for range 2 {
				if _, _, err := dialect.store.CreateSecretChatRequest(ctx, admin.ID, participant.ID, ga, hash[:], 5, budget); !errors.Is(err, ErrYouBlockedUser) {
					t.Fatalf("blocked request error = %v, want ErrYouBlockedUser", err)
				}
			}
			if _, err := dialect.store.q.DeleteBlockedUser(ctx, db.DeleteBlockedUserParams{BlockerID: admin.ID, BlockedID: participant.ID}); err != nil {
				t.Fatalf("remove block: %v", err)
			}

			next, duplicate, err := dialect.store.CreateSecretChatRequest(ctx, admin.ID, participant.ID, ga, hash[:], 5, budget)
			if err != nil || duplicate || next.ID != first.ID+1 {
				t.Fatalf("request after refusals = (%+v, dup=%v, err=%v), want new id %d", next, duplicate, err, first.ID+1)
			}
			if _, _, err := dialect.store.CreateSecretChatRequest(ctx, admin.ID, participant.ID, ga, hash[:], 6, budget); err == nil {
				t.Fatal("request past exhausted budget succeeded")
			}
		})
	}
}
