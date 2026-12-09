package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

func TestMediaErasureScanMatchesPostgres(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx := context.Background()

	postgres, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open Postgres store: %v", err)
	}
	t.Cleanup(func() {
		if err := postgres.Close(); err != nil {
			t.Errorf("close Postgres store: %v", err)
		}
	})

	sqliteStore, err := store.Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "media-erasure-parity.db"), pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteStore.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	seed := func(s *store.Store, phone string) store.ErasureScan {
		t.Helper()
		owner, err := s.CreateUser(ctx, phone)
		if err != nil {
			t.Fatalf("create user: %v", err)
		}
		stored, err := s.AllocateFile(ctx, owner.ID, 13, "text/plain", "stored.txt", 1_000)
		if err != nil {
			t.Fatalf("allocate stored media: %v", err)
		}
		if err := s.MarkFileStored(ctx, stored.ID); err != nil {
			t.Fatalf("mark media stored: %v", err)
		}
		if _, err := s.AllocateFile(ctx, owner.ID, 17, "text/plain", "pending.txt", 1_000); err != nil {
			t.Fatalf("allocate unfinished media: %v", err)
		}
		scan, err := s.MediaErasureScan(ctx, future(), 0, 0, 10)
		if err != nil {
			t.Fatalf("scan media erasure candidates: %v", err)
		}
		return scan
	}

	postgresScan := seed(postgres, "+15559990001")
	sqliteScan := seed(sqliteStore, "+15559990002")
	if !reflect.DeepEqual(sqliteScan, postgresScan) {
		t.Fatalf("SQLite erasure scan = %+v, Postgres = %+v", sqliteScan, postgresScan)
	}
	want := store.ErasureScan{
		Done:         true,
		LastID:       2,
		Unreferenced: []store.ErasureCandidate{{ID: 1, Size: 13}},
		Unassembled:  []store.ErasureCandidate{{ID: 2, Size: 17}},
		Counts: store.ErasureCounts{
			Scanned:           2,
			Unreferenced:      1,
			UnreferencedBytes: 13,
			Unassembled:       1,
			UnassembledBytes:  17,
		},
	}
	if !reflect.DeepEqual(postgresScan, want) {
		t.Fatalf("Postgres erasure scan = %+v, want %+v", postgresScan, want)
	}
}

func TestHistoryWithDateMatchesPostgres(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx := context.Background()

	postgres, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open Postgres store: %v", err)
	}
	t.Cleanup(func() {
		if err := postgres.Close(); err != nil {
			t.Errorf("close Postgres store: %v", err)
		}
	})

	sqliteStore, err := store.Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "history-by-date-parity.db"), pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteStore.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	page := func(s *store.Store, phone string) []int64 {
		t.Helper()
		sender, err := s.CreateUser(ctx, phone)
		if err != nil {
			t.Fatalf("create sender: %v", err)
		}
		recipient, err := s.CreateUser(ctx, phone+"0")
		if err != nil {
			t.Fatalf("create recipient: %v", err)
		}
		for i, body := range []string{"older", "newer"} {
			if _, _, _, _, err := s.SendMessage(ctx, sender.ID, recipient.ID, body, int64(41+i), 0, 0); err != nil {
				t.Fatalf("send %s message: %v", body, err)
			}
		}
		messages, err := s.HistoryWithDate(ctx, sender.ID, store.PeerTypeUser, recipient.ID, int(time.Now().Add(time.Hour).Unix()), 0, 10)
		if err != nil {
			t.Fatalf("read history by date: %v", err)
		}
		ids := make([]int64, len(messages))
		for i, message := range messages {
			ids[i] = message.LocalID
		}
		return ids
	}

	postgresIDs := page(postgres, "+15559991001")
	sqliteIDs := page(sqliteStore, "+15559991002")
	want := []int64{2, 1}
	if !reflect.DeepEqual(postgresIDs, want) {
		t.Fatalf("Postgres history IDs = %v, want %v", postgresIDs, want)
	}
	if !reflect.DeepEqual(sqliteIDs, postgresIDs) {
		t.Fatalf("SQLite history IDs = %v, Postgres = %v", sqliteIDs, postgresIDs)
	}
}

func TestDialogsPaginationAndTopMessagesMatchPostgres(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx := context.Background()

	postgres, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open Postgres store: %v", err)
	}
	t.Cleanup(func() {
		if err := postgres.Close(); err != nil {
			t.Errorf("close Postgres store: %v", err)
		}
	})

	sqliteStore, err := store.Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "dialogs-parity.db"), pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteStore.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	type pageRow struct {
		PeerType   store.PeerType
		PeerID     int64
		TopMessage int64
		Unread     int
		TopText    string
	}
	pages := func(s *store.Store) [][]pageRow {
		t.Helper()
		owner, err := s.CreateUser(ctx, "+15559992001")
		if err != nil {
			t.Fatalf("create owner: %v", err)
		}
		peerIDs := make([]int64, 3)
		for i := range peerIDs {
			peer, err := s.CreateUser(ctx, "+1555999200"+string(rune('2'+i)))
			if err != nil {
				t.Fatalf("create peer %d: %v", i, err)
			}
			peerIDs[i] = peer.ID
		}
		for i, peerID := range peerIDs {
			for j, body := range []string{"first", "top"} {
				if _, _, _, _, err := s.SendMessage(ctx, owner.ID, peerID, body+string(rune('a'+i)), int64(61+i*2+j), 0, 0); err != nil {
					t.Fatalf("send peer %d message %d: %v", i, j, err)
				}
			}
		}

		var result [][]pageRow
		var offsetID, offsetPeerID int64
		var offsetPeerType store.PeerType
		for len(result) < 3 {
			page, err := s.DialogsWithPins(ctx, owner.ID, offsetID, offsetPeerType, offsetPeerID, 1, false)
			if err != nil {
				t.Fatalf("read dialog page %d: %v", len(result), err)
			}
			if len(page) == 0 {
				break
			}
			tops, err := s.MessagesByOwnerLocalIDs(ctx, owner.ID, []int64{page[0].TopMessage})
			if err != nil {
				t.Fatalf("read dialog top message: %v", err)
			}
			top := tops[page[0].TopMessage]
			result = append(result, []pageRow{{
				PeerType: page[0].PeerType, PeerID: page[0].PeerID,
				TopMessage: page[0].TopMessage, Unread: page[0].UnreadCount, TopText: top.Text,
			}})
			offsetID = page[0].TopMessage
			offsetPeerType = page[0].PeerType
			offsetPeerID = page[0].PeerID
		}
		return result
	}

	postgresPages := pages(postgres)
	sqlitePages := pages(sqliteStore)
	if !reflect.DeepEqual(postgresPages, sqlitePages) {
		t.Fatalf("SQLite dialog pages = %+v, Postgres = %+v", sqlitePages, postgresPages)
	}
	if len(postgresPages) != 3 {
		t.Fatalf("dialog pages = %d, want 3", len(postgresPages))
	}
	for i, page := range postgresPages {
		if len(page) != 1 || page[0].TopText != "top"+string(rune('a'+2-i)) {
			t.Fatalf("dialog page %d = %+v, want the peer's newest message", i, page)
		}
	}
}

func TestPendingAuthKeyQueriesMatchPostgres(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx := context.Background()

	openPair := func(path string) (*store.Store, *store.Store) {
		t.Helper()
		postgres, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithoutBlobStore())
		if err != nil {
			t.Fatalf("open Postgres store: %v", err)
		}
		t.Cleanup(func() {
			if err := postgres.Close(); err != nil {
				t.Errorf("close Postgres store: %v", err)
			}
		})
		sqliteStore, err := store.Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), path), pgtest.EncKey(), store.WithoutBlobStore())
		if err != nil {
			t.Fatalf("open SQLite store: %v", err)
		}
		t.Cleanup(func() {
			if err := sqliteStore.Close(); err != nil {
				t.Errorf("close SQLite store: %v", err)
			}
		})
		return postgres, sqliteStore
	}

	postgres, sqliteStore := openPair("pending-auth-parity.db")
	seed := func(s *store.Store) (store.AuthKey, store.PendingLogin) {
		t.Helper()
		owner, err := s.CreateUser(ctx, "+15559993001")
		if err != nil {
			t.Fatalf("create user: %v", err)
		}
		if err := s.SaveAuthKey(ctx, 91001, []byte("pending-auth-key")); err != nil {
			t.Fatalf("save auth key: %v", err)
		}
		startedAt, remaining, err := s.StagePendingUser(ctx, 91001, owner.ID, time.Hour)
		if err != nil {
			t.Fatalf("stage pending user: %v", err)
		}
		if remaining <= 0 || remaining > time.Hour {
			t.Fatalf("pending lease remaining = %s, want (0, %s]", remaining, time.Hour)
		}
		key, ok, err := s.AuthKeyByIDWithPendingLease(ctx, 91001, time.Hour)
		if err != nil || !ok {
			t.Fatalf("read pending auth key: ok=%v err=%v", ok, err)
		}
		login, ok, err := s.PendingLoginByID(ctx, 91001, time.Hour)
		if err != nil || !ok || !login.Active {
			t.Fatalf("read active pending login: login=%+v ok=%v err=%v", login, ok, err)
		}
		if !login.StartedAt.Equal(startedAt) {
			t.Fatalf("pending start = %s, want %s", login.StartedAt, startedAt)
		}
		if err := s.ClearExpiredPendingUser(ctx, 91001, owner.ID, startedAt, -time.Second); err != nil {
			t.Fatalf("clear expired pending user: %v", err)
		}
		if _, ok, err := s.PendingLoginByID(ctx, 91001, time.Hour); err != nil || ok {
			t.Fatalf("pending login after expiration cleanup: ok=%v err=%v", ok, err)
		}

		if err := s.SaveAuthKey(ctx, 91002, []byte("promoted-auth-key")); err != nil {
			t.Fatalf("save promotion auth key: %v", err)
		}
		promoteStartedAt, _, err := s.StagePendingUser(ctx, 91002, owner.ID, time.Hour)
		if err != nil {
			t.Fatalf("stage promotion user: %v", err)
		}
		if err := s.PromotePendingUser(ctx, 91002, owner.ID, promoteStartedAt, time.Hour); err != nil {
			t.Fatalf("promote pending user: %v", err)
		}
		promoted, ok, err := s.AuthKeyByID(ctx, 91002)
		if err != nil || !ok || promoted.UserID != owner.ID || promoted.PendingUserID != 0 {
			t.Fatalf("promoted auth key = %+v, ok=%v err=%v", promoted, ok, err)
		}

		if err := s.SaveAuthKey(ctx, 91003, []byte("stale-generation-key")); err != nil {
			t.Fatalf("save stale-generation key: %v", err)
		}
		staleStartedAt, _, err := s.StagePendingUser(ctx, 91003, owner.ID, time.Hour)
		if err != nil {
			t.Fatalf("stage stale-generation pending user: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
		currentStartedAt, _, err := s.StagePendingUser(ctx, 91003, owner.ID, time.Hour)
		if err != nil {
			t.Fatalf("stage current-generation pending user: %v", err)
		}
		beforeStalePromotion, _, err := s.AuthKeyByID(ctx, 91003)
		if err != nil {
			t.Fatalf("read key before stale promotion: %v", err)
		}
		if err := s.PromotePendingUser(ctx, 91003, owner.ID, staleStartedAt, time.Hour); !errors.Is(err, store.ErrAuthKeyNotFound) {
			t.Fatalf("promote stale generation: got %v, want ErrAuthKeyNotFound", err)
		}
		afterStalePromotion, _, err := s.AuthKeyByID(ctx, 91003)
		if err != nil {
			t.Fatalf("read key after stale promotion: %v", err)
		}
		if afterStalePromotion.UserID != beforeStalePromotion.UserID ||
			afterStalePromotion.PendingUserID != beforeStalePromotion.PendingUserID ||
			!afterStalePromotion.PendingStartedAt.Equal(currentStartedAt) {
			t.Fatalf("stale promotion changed key: before=%+v after=%+v", beforeStalePromotion, afterStalePromotion)
		}

		if err := s.SaveAuthKey(ctx, 91004, []byte("expired-pending-key")); err != nil {
			t.Fatalf("save expired pending key: %v", err)
		}
		_, _, err = s.StagePendingUser(ctx, 91004, owner.ID, time.Hour)
		if err != nil {
			t.Fatalf("stage expiring pending user: %v", err)
		}
		if err := store.AgePendingLogin(ctx, s, 91004, time.Hour); err != nil {
			t.Fatalf("expire pending login: %v", err)
		}
		expired, ok, err := s.PendingLoginByID(ctx, 91004, time.Hour)
		if err != nil || !ok || expired.Active {
			t.Fatalf("read expired pending login: login=%+v ok=%v err=%v", expired, ok, err)
		}
		beforeExpiredPromotion, _, err := s.AuthKeyByID(ctx, 91004)
		if err != nil {
			t.Fatalf("read key before expired promotion: %v", err)
		}
		if err := s.PromotePendingUser(ctx, 91004, owner.ID, expired.StartedAt, time.Hour); !errors.Is(err, store.ErrAuthKeyNotFound) {
			t.Fatalf("promote expired lease: got %v, want ErrAuthKeyNotFound", err)
		}
		afterExpiredPromotion, _, err := s.AuthKeyByID(ctx, 91004)
		if err != nil {
			t.Fatalf("read key after expired promotion: %v", err)
		}
		if afterExpiredPromotion.UserID != beforeExpiredPromotion.UserID ||
			afterExpiredPromotion.PendingUserID != beforeExpiredPromotion.PendingUserID ||
			!afterExpiredPromotion.PendingStartedAt.Equal(beforeExpiredPromotion.PendingStartedAt) {
			t.Fatalf("expired promotion changed key: before=%+v after=%+v", beforeExpiredPromotion, afterExpiredPromotion)
		}
		return key, login
	}

	postgresKey, postgresLogin := seed(postgres)
	sqliteKey, sqliteLogin := seed(sqliteStore)
	if postgresKey.ID != sqliteKey.ID || postgresKey.UserID != sqliteKey.UserID || postgresKey.PendingUserID != sqliteKey.PendingUserID || !reflect.DeepEqual(postgresKey.Value, sqliteKey.Value) {
		t.Fatalf("SQLite pending auth key = %+v, Postgres = %+v", sqliteKey, postgresKey)
	}
	if sqliteLogin.UserID != postgresLogin.UserID || sqliteLogin.Active != postgresLogin.Active {
		t.Fatalf("SQLite pending login = %+v, Postgres = %+v", sqliteLogin, postgresLogin)
	}
	if postgresKey.PendingRemaining <= 0 || sqliteKey.PendingRemaining <= 0 {
		t.Fatalf("pending remaining = SQLite %s, Postgres %s", sqliteKey.PendingRemaining, postgresKey.PendingRemaining)
	}
}
