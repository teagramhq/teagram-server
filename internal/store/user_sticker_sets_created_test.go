package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

// CI also runs this on SQLite, where the owner scope, keyset bound and cover
// lookup are ported query text.
func TestCreatedUserStickerSetsPagesTheCreatorsSetsByCover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	blobs := &stickerSetReadGate{Store: testBlobs(t)}
	s := openStickerSetReadGateStore(t, blobs)
	owner := mustUser(t, s, "+15559310031")
	other := mustUser(t, s, "+15559310032")
	data := []byte("hello world")
	create := func(user store.User, shortName string) store.UserStickerSet {
		t.Helper()
		file := stickerSetFileWithBytes(t, s, user, data)
		set, err := createOneFileStickerSet(ctx, s, user, file, "Created", shortName, data)
		if err != nil {
			t.Fatalf("create set %s: %v", shortName, err)
		}
		return set
	}
	first := create(owner, "created_first")
	second := create(owner, "created_second")
	create(other, "created_elsewhere")

	sets, count, err := s.CreatedUserStickerSets(ctx, owner.ID, 0, 1)
	if err != nil {
		t.Fatalf("list created sets: %v", err)
	}
	if count != 2 || len(sets) != 1 || sets[0].ID != second.ID {
		t.Fatalf("first page = count %d sets %+v, want 2 and set %d", count, sets, second.ID)
	}
	if len(sets[0].Items) != 1 || sets[0].Items[0].FileID != second.Items[0].FileID {
		t.Fatalf("cover = %+v, want file %d", sets[0].Items, second.Items[0].FileID)
	}
	sets, count, err = s.CreatedUserStickerSets(ctx, owner.ID, second.ID, 30)
	if err != nil {
		t.Fatalf("list sets after %d: %v", second.ID, err)
	}
	if count != 2 || len(sets) != 1 || sets[0].ID != first.ID || len(sets[0].Items) != 1 {
		t.Fatalf("next page = count %d sets %+v, want 2 and set %d with its cover", count, sets, first.ID)
	}
}

// A set created while a page is being read must not push the oldest set off a
// page whose count does not include the new one.
func TestCreatedUserStickerSetsCountAndPageShareASnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dsn := pgtest.DSN(t)
	if strings.HasPrefix(dsn, "sqlite:") {
		t.Skip("the race is set up through the PostgreSQL query tracer")
	}
	tracer := &beforeQueryTracer{query: "UserCreatedStickerSetsByCreator"}
	s, err := store.Open(ctx, dsn, pgtest.EncKey(), store.WithBlobStore(testBlobs(t)), store.WithQueryTracer(tracer))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	owner := mustUser(t, s, "+15559310033")
	data := []byte("hello world")
	file := stickerSetFileWithBytes(t, s, owner, data)
	first, err := createOneFileStickerSet(ctx, s, owner, file, "Created", "snapshot_first", data)
	if err != nil {
		t.Fatalf("create first set: %v", err)
	}
	laterFile := stickerSetFileWithBytes(t, s, owner, data)
	created := false
	createLater := func() {
		if _, err := createOneFileStickerSet(ctx, s, owner, laterFile, "Created", "snapshot_later", data); err != nil {
			t.Errorf("create set during the listing: %v", err)
			return
		}
		created = true
	}
	tracer.hook.Store(&createLater)

	sets, count, err := s.CreatedUserStickerSets(ctx, owner.ID, 0, 1)
	if err != nil {
		t.Fatalf("list created sets: %v", err)
	}
	if !created {
		t.Fatal("no set was created between the count and the page")
	}
	if count != 1 || len(sets) != 1 || sets[0].ID != first.ID {
		t.Fatalf("page = count %d sets %+v, want 1 and set %d", count, sets, first.ID)
	}
}
