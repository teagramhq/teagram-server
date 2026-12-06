//nolint:testpackage // Registers the private SQLite template builder for store tests.
package store

import (
	"fmt"
	"os"
	"testing"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

func init() {
	pgtest.RegisterSQLiteTemplateBuilder(func(path string, key []byte) error {
		database, err := sqlite.Open(path, key, sqlite.Options{})
		if err != nil {
			return err
		}
		return database.Close()
	})
}

func TestMain(m *testing.M) {
	code := m.Run()
	if err := pgtest.Cleanup(); err != nil {
		fmt.Fprintf(os.Stderr, "pgtest cleanup: %v\n", err)
		code = 1
	}
	os.Exit(code)
}
