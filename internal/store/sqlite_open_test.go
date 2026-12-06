//nolint:testpackage // Tests private SQLite store opening and DSN dispatch.
package store

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

func TestOpenEncryptedSQLiteStore(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "store.db")
	key := bytes.Repeat([]byte{0x42}, 32)

	database, err := sqlite.Open(path, key, sqlite.Options{})
	if err != nil {
		t.Fatalf("create migrated SQLite database: %v", err)
	}
	if err := database.Close(); err != nil {
		t.Fatalf("close migrated SQLite database: %v", err)
	}

	store, err := Open(ctx, "sqlite:"+path, key, WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	user, err := store.CreateUser(ctx, "+15551234567")
	if err != nil {
		t.Fatalf("create user through SQLite store: %v", err)
	}
	if user.ID <= 0 {
		t.Fatalf("created user ID = %d, want positive ID", user.ID)
	}
}

func TestSQLiteTestHarnessCopiesAnIsolatedDatabase(t *testing.T) {
	t.Setenv("TG_DIALECT", "sqlite")
	key := pgtest.EncKey()
	firstDSN := pgtest.DSN(t)
	if !strings.HasPrefix(firstDSN, "sqlite:") {
		t.Fatalf("test database DSN = %q, want SQLite path", firstDSN)
	}
	first, err := Open(context.Background(), firstDSN, key, WithoutBlobStore())
	if err != nil {
		t.Fatalf("open first SQLite test database: %v", err)
	}
	if _, err := first.CreateUser(context.Background(), "+15551234568"); err != nil {
		t.Fatalf("create user in first SQLite test database: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close first SQLite test database: %v", err)
	}

	second, err := Open(context.Background(), pgtest.DSN(t), key, WithoutBlobStore())
	if err != nil {
		t.Fatalf("open second SQLite test database: %v", err)
	}
	t.Cleanup(func() {
		if err := second.Close(); err != nil {
			t.Errorf("close second SQLite test database: %v", err)
		}
	})
	if _, err := second.CreateUser(context.Background(), "+15551234568"); err != nil {
		t.Fatalf("create same user in isolated SQLite test database: %v", err)
	}
}
