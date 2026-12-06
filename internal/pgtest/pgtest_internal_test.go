package pgtest

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
)

type failingDiagnosticWriter struct{ err error }

func (w failingDiagnosticWriter) Write([]byte) (int, error) { return 0, w.err }

func TestCleanupDiagnosticReturnsWriterFailure(t *testing.T) {
	cleanupErr := errors.New("database cleanup failed")
	writeErr := errors.New("diagnostic output failed")

	err := reportCleanupError(failingDiagnosticWriter{err: writeErr}, cleanupErr,
		"pgtest cleanup database %s: %v\n", "test_db", cleanupErr)
	if !errors.Is(err, cleanupErr) {
		t.Fatalf("cleanup diagnostic error = %v, want cleanup failure", err)
	}
	if !errors.Is(err, writeErr) {
		t.Fatalf("cleanup diagnostic error = %v, want output failure", err)
	}
}

func TestSQLiteOptOutLookupRequiresExactSubtestEntry(t *testing.T) {
	reasons := map[string]string{"TestParent": "parent reason"}
	if _, ok := lookupSQLiteOptOut(reasons, "TestParent/child"); ok {
		t.Fatal("parent entry satisfied a subtest opt-out")
	}
	reasons["TestParent/child"] = "child reason"
	if got, ok := lookupSQLiteOptOut(reasons, "TestParent/child"); !ok || got != "child reason" {
		t.Fatalf("exact subtest lookup = %q, %v; want child reason, true", got, ok)
	}
	if _, ok := lookupSQLiteOptOut(reasons, "TestMissing/child"); ok {
		t.Fatal("missing exact opt-out was found")
	}
}

func TestSQLiteOptOutManifestContainsExactChannelSubtestEntries(t *testing.T) {
	if err := loadSQLiteOptOuts(); err != nil {
		t.Fatalf("load SQLite opt-outs: %v", err)
	}
	for _, name := range []string{
		"TestAddAndUsernameAdmissionsRecordTheHistoryFloor/add_member",
		"TestAddAndUsernameAdmissionsRecordTheHistoryFloor/join_by_username",
		"TestChannelAdmissionsRecordTheHistoryFloor/hidden",
		"TestChannelAdmissionsRecordTheHistoryFloor/visible",
		"TestChannelWidthRefusalAllowsLastLegalLocalIDAndPts/last_local_id",
		"TestChannelWidthRefusalAllowsLastLegalLocalIDAndPts/last_pts",
		"TestChannelWidthRefusalRejectsEveryPostKindAtomically/photo",
		"TestChannelWidthRefusalRejectsEveryPostKindAtomically/poll",
		"TestChannelWidthRefusalRejectsEveryPostKindAtomically/text",
	} {
		if _, ok := lookupSQLiteOptOut(optOutReasons, name); !ok {
			t.Errorf("SQLite opt-out manifest is missing exact subtest %q", name)
		}
	}
}

func TestSkipSQLiteDoesNotRequireManifestEntryForPostgres(t *testing.T) {
	t.Setenv(dialectEnv, postgresDialect)
	SkipSQLite(t, "helper-level PostgreSQL behavior")
}

func TestContainerOptionsUseConfiguredContainerName(t *testing.T) {
	SkipSQLite(t, "inspects the reusable Postgres container configuration")
	const configuredName = "tg-test-pg-e2e"
	t.Setenv("TG_PGTEST_CONTAINER_NAME", configuredName)
	if got := ContainerName(); got != configuredName {
		t.Fatalf("configured container name = %q, want %q", got, configuredName)
	}

	var request testcontainers.GenericContainerRequest
	for _, option := range containerOptions() {
		if err := option.Customize(&request); err != nil {
			t.Fatalf("customize container request: %v", err)
		}
	}

	if request.Name != configuredName {
		t.Fatalf("container name = %q, want %q", request.Name, configuredName)
	}
	if !request.Reuse {
		t.Fatal("configured container is not reusable")
	}
}

func TestDSNCleansDatabaseAfterPassAndFail(t *testing.T) {
	SkipSQLite(t, "creates and drops disposable Postgres databases")
	const failingSubtestDatabase = "PGTEST_FAILING_SUBTEST_DATABASE"
	if name := os.Getenv(failingSubtestDatabase); name != "" {
		t.Run("failing subtest", func(t *testing.T) {
			_ = cloneDatabase(t, name)
			t.Fatal("intentional failure after creating test database")
		})
		return
	}

	if err := Prewarm(); err != nil {
		t.Fatalf("prewarm: %v", err)
	}
	name := "t_pgtest_cleanup_" + randNameNoT()
	before := testDatabaseCount(t, name)
	if before != 0 {
		t.Fatalf("test database %q exists before cleanup test", name)
	}
	if !t.Run("passing subtest", func(t *testing.T) {
		_ = cloneDatabase(t, name)
	}) {
		t.Fatal("passing subtest failed")
	}
	assertTestDatabaseCount(t, name, before, "passing subtest")

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "test", "-run=^TestDSNCleansDatabaseAfterPassAndFail$", "-count=1", ".")
	cmd.Env = append(os.Environ(), failingSubtestDatabase+"="+name)
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("failing child test passed unexpectedly:\n%s", output)
	}
	if !strings.Contains(string(output), "intentional failure after creating test database") {
		t.Fatalf("child failed for an unexpected reason: %v\n%s", err, output)
	}
	assertTestDatabaseCount(t, name, before, "failing subtest")
}

func testDatabaseCount(t *testing.T, name string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect to admin database: %v", err)
	}
	defer func() {
		if err := conn.Close(ctx); err != nil {
			t.Errorf("close admin connection: %v", err)
		}
	}()

	var count int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_database WHERE datname = $1`, name).Scan(&count); err != nil {
		t.Fatalf("count test database %q: %v", name, err)
	}
	return count
}

func assertTestDatabaseCount(t *testing.T, name string, want int, subtest string) {
	t.Helper()
	if got := testDatabaseCount(t, name); got != want {
		t.Fatalf("test database count for %s after %s = %d, want %d", name, subtest, got, want)
	}
}

func TestEnsureTemplateDropsBuildingDatabaseAfterMigrationFailure(t *testing.T) {
	SkipSQLite(t, "verifies Postgres template recovery after migration failure")
	if err := Prewarm(); err != nil {
		t.Fatalf("prewarm: %v", err)
	}

	previousName := templateName
	previousMigrations := migrations
	templateName = templatePrefix + "failed_" + randNameNoT()
	migrations = []migration{{name: "invalid.sql", sql: "THIS IS NOT SQL"}}
	defer func() {
		templateName = previousName
		migrations = previousMigrations
	}()

	building := templateName + "_building"
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, adminDSN)
		if err != nil {
			t.Errorf("connect to remove failed template build: %v", err)
			return
		}
		defer func() {
			if err := conn.Close(ctx); err != nil {
				t.Errorf("close failed template cleanup connection: %v", err)
			}
		}()
		if _, err := conn.Exec(ctx, `DROP DATABASE IF EXISTS `+pgx.Identifier{building}.Sanitize()+` WITH (FORCE)`); err != nil {
			t.Errorf("drop failed template build %s: %v", building, err)
		}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := ensureTemplate(ctx); err == nil {
		t.Fatal("ensureTemplate succeeded with an invalid migration")
	}

	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect to admin database: %v", err)
	}
	defer func() {
		if err := conn.Close(ctx); err != nil {
			t.Errorf("close admin connection: %v", err)
		}
	}()

	var exists bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_database WHERE datname = $1)`, building).Scan(&exists); err != nil {
		t.Fatalf("check failed template build: %v", err)
	}
	if exists {
		t.Fatalf("failed template build left database %q behind", building)
	}
}
