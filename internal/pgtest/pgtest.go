// Package pgtest provides a fast, isolated Postgres for tests: one reusable
// container for the whole suite, with each call to DSN returning a fresh
// database cloned from a schema template. Safe for t.Parallel().
package pgtest

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	tcnet "github.com/testcontainers/testcontainers-go/network"

	"github.com/teagramhq/teagram-server/internal/peerhash"
	"github.com/teagramhq/teagram-server/internal/photohash"
)

// migration is one Atlas migration file: its name and SQL body.
type migration struct {
	name string
	sql  string
}

// migrations holds the ordered Atlas migrations applied to the template DB.
// Loaded once in setup from the repo's migrations/ directory.
var migrations []migration

const (
	dialectEnv           = "TG_DIALECT"
	postgresDialect      = "postgres"
	sqliteDialect        = "sqlite"
	containerNameEnv     = "TG_PGTEST_CONTAINER_NAME"
	defaultContainerName = "tg-test-pg"
	templatePrefix       = "tg_template_"
	advisoryLockKey      = 0x7467 // "tg"
	replayAppName        = "pgtest-migration-replay"

	// readyTimeout bounds the wait for Postgres to accept connections, matching
	// testcontainers' own 60s startup deadline: long enough for a fresh
	// container's initdb-then-restart, short enough that a container which will
	// never answer fails the suite instead of hanging it.
	readyTimeout = 60 * time.Second
	// readyProbe bounds one connection attempt, readyInterval spaces them out.
	readyProbe    = 5 * time.Second
	readyInterval = 250 * time.Millisecond
	// databaseCleanupTimeout bounds best-effort database cleanup after a test or
	// failed template build, so teardown cannot hold up the test process forever.
	databaseCleanupTimeout = 10 * time.Second
	// bridgeProbe bounds the one-shot routability test for the container's
	// bridge address. An unroutable address is dropped rather than refused, so
	// this is a timeout in the failing case and must stay short.
	bridgeProbe = 2 * time.Second
)

var (
	once         sync.Once
	adminDSN     string // connection string to the admin ("postgres") database
	templateName string // content-addressed template DB, resolved at setup
	errSetup     error

	sqliteOnce       sync.Once
	errSQLiteSetup   error
	sqliteTemplateMu sync.Mutex
	sqliteTemplate   string
	sqliteTempDir    string
	optOutOnce       sync.Once
	optOutReasons    map[string]string
	errSQLiteOptOut  error
	sqliteBuilderMu  sync.RWMutex
	sqliteBuilder    func(string, []byte) error
)

// schemaHash returns a short hex digest of all migration bytes so the template
// is content-addressed: adding or changing a migration yields a new template
// name, so the reusable container rebuilds instead of serving a stale template.
func schemaHash(migs []migration) string {
	var buf []byte
	for _, m := range migs {
		buf = append(buf, m.sql...)
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:])[:12]
}

func setup() {
	ctx := context.Background()
	migs, err := loadMigrations()
	if err != nil {
		errSetup = err
		return
	}
	migrations = migs
	container, err := postgres.Run(ctx, "postgres:18-alpine", containerOptions()...)
	if err != nil {
		errSetup = fmt.Errorf("start container: %w", err)
		return
	}
	// ponytail: bridge IP bypasses docker-proxy, which drops connections under load.
	inspect, err := container.Inspect(ctx)
	if err != nil {
		errSetup = fmt.Errorf("inspect container: %w", err)
		return
	}
	bnet, hasBridge := inspect.NetworkSettings.Networks["bridge"]
	bridgeAddr := ""
	if hasBridge {
		bridgeAddr = net.JoinHostPort(bnet.IPAddress.String(), "5432")
	}
	if hasBridge && bridgeRoutable(ctx, bridgeAddr) {
		adminDSN = fmt.Sprintf("postgres://postgres:postgres@%s/postgres?sslmode=disable", bridgeAddr)
	} else {
		// Either a container reused from before bridge attachment, or a bridge
		// subnet we cannot route to: when DOCKER_HOST points at a remote daemon
		// (a DinD sidecar, say) the container's bridge IP belongs to that
		// daemon's network namespace, not ours. Fall back to the published port,
		// which testcontainers resolves against the right host.
		adminDSN, errSetup = container.ConnectionString(ctx, "sslmode=disable")
		if errSetup != nil {
			return
		}
	}
	if err := waitAccepting(ctx, adminDSN, readyTimeout); err != nil {
		errSetup = err
		return
	}
	templateName = templatePrefix + "collate_c_" + schemaHash(migrations)
	errSetup = ensureTemplate(ctx)
}

// containerOptions builds the create-or-reuse options for the shared container.
//
// Readiness is deliberately not a testcontainers wait strategy. The container is
// reused for days, and Docker's json-file log rotation eventually discards the
// "database system is ready to accept connections" startup lines that a log
// strategy counts, so a healthy Postgres starts failing every run with "matched
// 0 times, expected 2" — and reuse means it never boots again to write fresh
// ones. waitAccepting asks Postgres itself instead, which nothing can rotate
// away, and asks over the same DSN the tests use.
func containerOptions() []testcontainers.ContainerCustomizer {
	return []testcontainers.ContainerCustomizer{
		testcontainers.WithReuseByName(ContainerName()),
		tcnet.WithBridgeNetwork(),
		postgres.WithDatabase("postgres"),
		postgres.WithUsername("postgres"),
		postgres.WithPassword("postgres"),
		postgres.WithConfigFile(fastConfPath()),
	}
}

// ContainerName returns the configured name of the reusable Postgres test container.
func ContainerName() string {
	if name := os.Getenv(containerNameEnv); name != "" {
		return name
	}
	return defaultContainerName
}

// bridgeRoutable reports whether the container's bridge address is reachable
// from this process. It is deliberately not a readiness check: a refused
// connection still proves the route is good (something answered), and Postgres
// readiness is settled afterwards by waitAccepting. Only an address we cannot
// reach at all — no route, or packets silently dropped, which is what a remote
// daemon's bridge subnet looks like from here — sends setup to the published
// port instead.
func bridgeRoutable(ctx context.Context, addr string) bool {
	conn, err := (&net.Dialer{Timeout: bridgeProbe}).DialContext(ctx, "tcp", addr)
	if err == nil {
		_ = conn.Close() //nolint:errcheck // probe only, the connection carries no data
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

// waitAccepting polls dsn until Postgres answers a query, or timeout elapses.
// A fresh container is refusing connections through initdb and its restart; a
// container that never answers fails setup here with the last connection error.
func waitAccepting(ctx context.Context, dsn string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		err := probeAccepting(ctx, dsn)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("postgres at %s not accepting connections within %s: %w", dsnHost(dsn), timeout, err)
		case <-time.After(readyInterval):
		}
	}
}

// probeAccepting runs one bounded connect-and-query against dsn.
func probeAccepting(ctx context.Context, dsn string) error {
	ctx, cancel := context.WithTimeout(ctx, readyProbe)
	defer cancel()

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = conn.Close(ctx) }() //nolint:errcheck // best-effort close of probe conn

	var one int
	if err := conn.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil {
		return fmt.Errorf("query: %w", err)
	}
	return nil
}

// dsnHost returns the host:port of a DSN for error messages, keeping the
// credentials out of them.
func dsnHost(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		return "unknown host"
	}
	return u.Host
}

// ensureTemplate builds the content-addressed template crash-safely: the schema
// is applied to a scratch "<name>_building" database that is only renamed to the
// canonical templateName once fully built. So the canonical name existing always
// means "complete", closing the partial-init-on-crash window. The whole
// check-build-rename is serialized by a pg advisory lock in the admin database,
// shared with migration replays across test binaries using the reusable container.
// ponytail: old-hash templates from earlier migration sets are left behind;
// harmless in an ephemeral test container, GC them if they ever pile up.
func ensureTemplate(ctx context.Context) (retErr error) {
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return fmt.Errorf("admin connect: %w", err)
	}
	defer func() { _ = conn.Close(ctx) }() //nolint:errcheck // best-effort close of admin conn

	unlock, err := lockMigrations(ctx, conn)
	if err != nil {
		return err
	}
	defer func() {
		if err := unlock(); err != nil {
			retErr = errors.Join(retErr, err)
		}
	}()

	var exists bool
	if err := conn.QueryRow(ctx,
		`SELECT EXISTS (SELECT FROM pg_database WHERE datname = $1)`, templateName,
	).Scan(&exists); err != nil {
		return fmt.Errorf("check template: %w", err)
	}
	if exists {
		return nil
	}

	// Identifiers below are built from a constant prefix + hex hash, never user
	// input; Postgres DDL cannot bind identifiers as parameters (no G201 risk).
	building := templateName + "_building"
	if _, err := conn.Exec(ctx, `DROP DATABASE IF EXISTS `+building+` WITH (FORCE)`); err != nil {
		return fmt.Errorf("drop stale building: %w", err)
	}
	if _, err := conn.Exec(ctx, `CREATE DATABASE `+building+` TEMPLATE template0 ENCODING 'UTF8' LC_COLLATE 'C'`); err != nil {
		return fmt.Errorf("create building: %w", err)
	}
	defer func() {
		if retErr == nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), databaseCleanupTimeout)
		defer cancel()
		if _, err := conn.Exec(cleanupCtx, `DROP DATABASE IF EXISTS `+building+` WITH (FORCE)`); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("drop failed template build %s: %w", building, err))
		}
	}()
	if err := applyMigrations(ctx, building); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, `ALTER DATABASE `+building+` RENAME TO `+templateName); err != nil {
		return fmt.Errorf("promote template: %w", err)
	}
	return nil
}

// LockMigrations acquires the advisory lock in the admin database, shared by
// template builds and disposable-schema migration replays. Its returned
// function unlocks and closes the connection.
func LockMigrations(ctx context.Context) (func() error, error) {
	once.Do(setup)
	if errSetup != nil {
		return nil, fmt.Errorf("pgtest setup: %w", errSetup)
	}
	config, err := pgx.ParseConfig(adminDSN)
	if err != nil {
		return nil, fmt.Errorf("parse admin DSN for migration lock: %w", err)
	}
	if config.RuntimeParams == nil {
		config.RuntimeParams = make(map[string]string)
	}
	config.RuntimeParams["application_name"] = replayAppName
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("connect admin database for migration lock: %w", err)
	}
	unlock, err := lockMigrations(ctx, conn)
	if err != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), readyProbe)
		defer cancel()
		return nil, errors.Join(err, conn.Close(closeCtx))
	}
	return func() error {
		unlockErr := unlock()
		closeCtx, cancel := context.WithTimeout(context.Background(), readyProbe)
		defer cancel()
		return errors.Join(unlockErr, conn.Close(closeCtx))
	}, nil
}

// lockMigrations uses the supplied connection to serialize template creation
// during setup and LockMigrations to serialize replays through postgres.
func lockMigrations(ctx context.Context, conn *pgx.Conn) (func() error, error) {
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, advisoryLockKey); err != nil {
		return nil, fmt.Errorf("lock migration replay: %w", err)
	}
	return func() error {
		unlockCtx, cancel := context.WithTimeout(context.Background(), readyProbe)
		defer cancel()
		var unlocked bool
		if err := conn.QueryRow(unlockCtx, `SELECT pg_advisory_unlock($1)`, advisoryLockKey).Scan(&unlocked); err != nil {
			return fmt.Errorf("unlock migration replay: %w", err)
		}
		if !unlocked {
			return errors.New("migration replay lock was not held")
		}
		return nil
	}, nil
}

// applyMigrations execs each Atlas migration, in filename order, into db. The
// migrations are plain CREATE/ALTER statements, so no migration engine is
// needed — a sequential exec reproduces the full schema.
func applyMigrations(ctx context.Context, db string) error {
	tconn, err := pgx.Connect(ctx, replaceDBName(adminDSN, db))
	if err != nil {
		return fmt.Errorf("template connect: %w", err)
	}
	defer func() { _ = tconn.Close(ctx) }() //nolint:errcheck // best-effort close of template conn
	for _, m := range migrations {
		if _, err := tconn.Exec(ctx, m.sql); err != nil {
			return fmt.Errorf("apply migration %s: %w", m.name, err)
		}
	}
	return nil
}

// migrationsDir resolves the Atlas migrations directory relative to THIS source
// file (repo-root/migrations), not the caller's cwd — DSN runs from multiple
// test packages, each with a different working directory. pgtest lives at
// <repoRoot>/internal/pgtest, so migrations is two levels up.
func migrationsDir() string {
	_, thisFile, _, _ := runtime.Caller(0) //nolint:dogsled // only need the file path
	return filepath.Join(filepath.Dir(thisFile), "..", "..", "migrations")
}

// loadMigrations reads the *.sql migration files in filename order. os.ReadDir
// returns entries sorted by name, matching Atlas's lexical ordering; the
// atlas.sum checksum file is skipped — only SQL is applied.
func loadMigrations() ([]migration, error) {
	dir := migrationsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read migrations dir: %w", err)
	}
	var migs []migration
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		// Path is repo-local: dir comes from runtime.Caller, name from a trusted
		// migrations/ listing — never user input (no G304 risk).
		b, err := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // trusted repo-local path
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", e.Name(), err)
		}
		migs = append(migs, migration{name: e.Name(), sql: string(b)})
	}
	return migs, nil
}

// AdminDSN triggers the one-time container setup and returns the DSN to the
// reusable container's "postgres" admin database. A setup failure panics: the
// callers are tests, and a broken container is not a recoverable state.
func AdminDSN() string {
	if dialect, err := testDialect(); err != nil {
		panic("pgtest setup: " + err.Error())
	} else if dialect == sqliteDialect {
		panic("pgtest: AdminDSN is PostgreSQL-only; opt out with SkipSQLite")
	}
	once.Do(setup)
	if errSetup != nil {
		panic("pgtest setup: " + errSetup.Error())
	}
	return adminDSN
}

// DSNFrom returns a DSN for an existing database in the reusable container.
// The caller owns the database's lifetime; use for building databases from a
// subset of migrations that the template does not carry.
func DSNFrom(dbName string) string {
	if dialect, err := testDialect(); err != nil {
		panic("pgtest setup: " + err.Error())
	} else if dialect == sqliteDialect {
		panic("pgtest: DSNFrom is PostgreSQL-only; opt out with SkipSQLite")
	}
	return replaceDBName(AdminDSN(), dbName)
}

// RegisterDatabaseCleanup drops a test database when tb ends, including when
// the test fails. Cleanup uses a bounded context and reports errors on tb.
func RegisterDatabaseCleanup(tb testing.TB, name string) {
	tb.Helper()
	if dialect, err := testDialect(); err != nil {
		tb.Fatalf("pgtest dialect: %v", err)
	} else if dialect == sqliteDialect {
		tb.Fatalf("pgtest: database-name cleanup is PostgreSQL-only; opt out with SkipSQLite")
	}
	tb.Cleanup(func() {
		if err := dropDatabase(name); err != nil {
			tb.Errorf("pgtest cleanup database %s: %v", name, err)
		}
	})
}

func dropDatabase(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), databaseCleanupTimeout)
	defer cancel()

	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return fmt.Errorf("connect to admin database for cleanup: %w", err)
	}
	_, dropErr := conn.Exec(ctx, `DROP DATABASE IF EXISTS `+pgx.Identifier{name}.Sanitize()+` WITH (FORCE)`)
	if dropErr != nil {
		dropErr = fmt.Errorf("drop database: %w", dropErr)
	}
	closeErr := conn.Close(ctx)
	if closeErr != nil {
		closeErr = fmt.Errorf("close cleanup connection: %w", closeErr)
	}
	return errors.Join(dropErr, closeErr)
}

// RandomHex returns 16 hex characters of randomness, for callers that build
// database names in the same "t_" namespace DSN uses.
func RandomHex() string {
	return randNameNoT()
}

// EncKey returns a fixed 32-byte auth-key encryption master key for tests. It is
// deterministic so a store reopened against the same database (restart tests)
// decrypts keys written by the prior instance.
func EncKey() []byte {
	return bytes.Repeat([]byte{0x2a}, 32)
}

// PeerDeriver returns the peer access-hash deriver an api.New under test takes,
// built from EncKey the same way the server builds it at process start. It is
// deterministic for the same reason EncKey is: a restart test must derive the
// same hashes the prior instance issued.
func PeerDeriver() *peerhash.Deriver {
	sub, err := peerhash.Subkey(EncKey())
	if err != nil {
		panic(err)
	}
	d, err := peerhash.New(sub)
	if err != nil {
		panic(err)
	}
	return d
}

// PhotoDeriver returns the profile-photo access-hash deriver an api.New under
// test takes, built from EncKey the same way the server builds it at process
// start. It is deterministic for the same reason EncKey is: a test that issues a
// gallery capability and reopens the store against the same database derives the
// hash the prior instance issued, and a copied hash from a viewer under a
// different Deriver is a different capability, not a flaky test.
func PhotoDeriver() *photohash.Deriver {
	sub, err := photohash.Subkey(EncKey())
	if err != nil {
		panic(err)
	}
	d, err := photohash.New(sub)
	if err != nil {
		panic(err)
	}
	return d
}

// DSNFor clones a fresh database from the template and returns its connection
// string, for non-testing entry points such as the Playwright e2e server
// (test/e2e/admin_server.go). The database is dropped when the returned
// cleanup function runs; the caller owns its lifetime. out receives setup and
// cleanup diagnostics.
func DSNFor(out io.Writer) (string, func() error, error) {
	dialect, err := testDialect()
	if err != nil {
		return "", nil, err
	}
	if dialect == sqliteDialect {
		if err := prewarmSQLite(); err != nil {
			return "", nil, err
		}
		path := filepath.Join(os.TempDir(), "tg_test_"+randNameNoT()+".db")
		if err := cloneSQLiteTemplate(path); err != nil {
			return "", nil, err
		}
		return "sqlite:" + path, func() error {
			err := removeSQLiteDatabase(path)
			return reportCleanupError(out, err, "pgtest cleanup SQLite database %s: %v\n", path, err)
		}, nil
	}
	if err := Prewarm(); err != nil {
		return "", nil, err
	}

	ctx := context.Background()
	name := "t_" + randNameNoT()

	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return "", nil, fmt.Errorf("admin connect: %w", err)
	}
	defer func() { _ = conn.Close(ctx) }() //nolint:errcheck // best-effort close of admin conn

	// G201 is not a risk here: name is internally-generated hex and templateName
	// is a constant prefix + hex hash; Postgres DDL cannot bind identifiers.
	if _, err := conn.Exec(ctx,
		fmt.Sprintf(`CREATE DATABASE %s TEMPLATE %s`, name, templateName),
	); err != nil {
		return "", nil, fmt.Errorf("clone db: %w", err)
	}

	return replaceDBName(adminDSN, name), func() error {
		err := dropDatabase(name)
		return reportCleanupError(out, err, "pgtest cleanup database %s: %v\n", name, err)
	}, nil
}

func reportCleanupError(out io.Writer, cleanupErr error, format string, args ...any) error {
	if cleanupErr == nil {
		return nil
	}
	if out == nil {
		return cleanupErr
	}
	if _, err := fmt.Fprintf(out, format, args...); err != nil {
		return errors.Join(cleanupErr, fmt.Errorf("pgtest write cleanup diagnostic: %w", err))
	}
	return cleanupErr
}

// randNameNoT generates a random hex name without a testing.TB, for entry
// points outside the test framework.
func randNameNoT() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("pgtest rand: %v", err))
	}
	return hex.EncodeToString(b)
}

// Prewarm triggers the one-time container setup (image pull and boot) outside of
// any test's deadline. Call it from TestMain so a cold container start is not
// charged against a test's context timeout, which otherwise flakes the first run
// on a fresh machine. Returns the setup error, if any.
func Prewarm() error {
	dialect, err := testDialect()
	if err != nil {
		return err
	}
	if dialect == sqliteDialect {
		return prewarmSQLite()
	}
	once.Do(setup)
	return errSetup
}

// DSN clones a fresh database from the template and returns its connection
// string. The database is dropped on test cleanup. Safe for t.Parallel().
func DSN(tb testing.TB) string {
	tb.Helper()
	dialect, err := testDialect()
	if err != nil {
		tb.Fatalf("pgtest dialect: %v", err)
	}
	if dialect == sqliteDialect {
		path := filepath.Join(tb.TempDir(), "t_"+randName(tb)+".db")
		if err := prewarmSQLite(); err != nil {
			tb.Fatalf("SQLite test setup: %v", err)
		}
		if err := cloneSQLiteTemplate(path); err != nil {
			tb.Fatalf("clone SQLite test database: %v", err)
		}
		return "sqlite:" + path
	}
	return cloneDatabase(tb, "t_"+randName(tb))
}

func testDialect() (string, error) {
	switch dialect := os.Getenv(dialectEnv); dialect {
	case "", postgresDialect:
		return postgresDialect, nil
	case sqliteDialect:
		return sqliteDialect, nil
	default:
		return "", fmt.Errorf("%s must be %q or %q, got %q", dialectEnv, postgresDialect, sqliteDialect, dialect)
	}
}

// SkipSQLite keeps a PostgreSQL test in the default suite and skips it under
// SQLite with an exact test-name entry and reason in sqlite-opt-outs.tsv.
func SkipSQLite(tb testing.TB, reason string) {
	tb.Helper()
	if strings.TrimSpace(reason) == "" || strings.ContainsAny(reason, "\r\n\t") {
		tb.Fatalf("pgtest: SQLite opt-out for %q needs a single-line reason", tb.Name())
	}
	dialect, err := testDialect()
	if err != nil {
		tb.Fatalf("pgtest dialect: %v", err)
	}
	if dialect != sqliteDialect {
		return
	}
	if err := loadSQLiteOptOuts(); err != nil {
		tb.Fatalf("pgtest: read SQLite opt-outs: %v", err)
	}
	listedReason, ok := lookupSQLiteOptOut(optOutReasons, tb.Name())
	if !ok {
		tb.Fatalf("pgtest: SQLite opt-out for %q is missing from internal/pgtest/sqlite-opt-outs.tsv", tb.Name())
	}
	if listedReason != reason {
		tb.Fatalf("pgtest: SQLite opt-out for %q says %q, list says %q", tb.Name(), reason, listedReason)
	}
	tb.Skipf("SQLite opt-out: %s", reason)
}

// SkipSQLiteParity skips cross-dialect comparisons in the SQLite-only test job.
// Those tests open both PostgreSQL and SQLite stores, so they run in the default
// PostgreSQL suite instead.
func SkipSQLiteParity(tb testing.TB) {
	tb.Helper()
	dialect, err := testDialect()
	if err != nil {
		tb.Fatalf("pgtest dialect: %v", err)
	}
	if dialect == sqliteDialect {
		tb.Skip("cross-dialect parity comparison runs in the PostgreSQL suite")
	}
}

func lookupSQLiteOptOut(reasons map[string]string, name string) (string, bool) {
	reason, ok := reasons[name]
	return reason, ok
}

func loadSQLiteOptOuts() error {
	optOutOnce.Do(func() {
		_, thisFile, _, ok := runtime.Caller(0)
		if !ok {
			errSQLiteOptOut = errors.New("locate pgtest source file")
			return
		}
		path := filepath.Join(filepath.Dir(thisFile), "sqlite-opt-outs.tsv")
		file, err := os.Open(path) // #nosec G304 -- path is resolved beside this package's source file.
		if err != nil {
			errSQLiteOptOut = fmt.Errorf("open %s: %w", path, err)
			return
		}
		defer func() {
			if err := file.Close(); err != nil {
				errSQLiteOptOut = errors.Join(errSQLiteOptOut, fmt.Errorf("close %s: %w", path, err))
			}
		}()
		optOutReasons = make(map[string]string)
		scanner := bufio.NewScanner(file)
		lineNumber := 0
		for scanner.Scan() {
			lineNumber++
			line := scanner.Text()
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			name, reason, found := strings.Cut(line, "\t")
			if !found || name == "" || strings.TrimSpace(reason) == "" || strings.ContainsAny(reason, "\r\n\t") {
				errSQLiteOptOut = fmt.Errorf("%s:%d: expected test name, tab, and single-line reason", path, lineNumber)
				return
			}
			if _, exists := optOutReasons[name]; exists {
				errSQLiteOptOut = fmt.Errorf("%s:%d: duplicate SQLite opt-out for %s", path, lineNumber, name)
				return
			}
			optOutReasons[name] = reason
		}
		if err := scanner.Err(); err != nil {
			errSQLiteOptOut = fmt.Errorf("read %s: %w", path, err)
		}
	})
	return errSQLiteOptOut
}

func prewarmSQLite() error {
	sqliteOnce.Do(setupSQLiteTemplate)
	return errSQLiteSetup
}

func setupSQLiteTemplate() {
	sqliteBuilderMu.RLock()
	build := sqliteBuilder
	sqliteBuilderMu.RUnlock()
	if build == nil {
		errSQLiteSetup = errors.New("SQLite test template builder is not registered")
		return
	}
	dir, err := os.MkdirTemp("", "tg-pgtest-sqlite-")
	if err != nil {
		errSQLiteSetup = fmt.Errorf("create SQLite test template directory: %w", err)
		return
	}
	path := filepath.Join(dir, "template.db")
	if err := build(path, EncKey()); err != nil {
		errSQLiteSetup = fmt.Errorf("create migrated SQLite test template: %w", err)
		if removeErr := os.RemoveAll(dir); removeErr != nil {
			errSQLiteSetup = errors.Join(errSQLiteSetup, fmt.Errorf("remove failed SQLite test template: %w", removeErr))
		}
		return
	}
	sqliteTemplateMu.Lock()
	sqliteTemplate = path
	sqliteTempDir = dir
	sqliteTemplateMu.Unlock()
}

// RegisterSQLiteTemplateBuilder supplies the encrypted migration step from a
// test package that owns the SQLite driver. It must run during package init.
func RegisterSQLiteTemplateBuilder(build func(path string, key []byte) error) {
	if build == nil {
		panic("pgtest: SQLite template builder is nil")
	}
	sqliteBuilderMu.Lock()
	defer sqliteBuilderMu.Unlock()
	if sqliteBuilder != nil {
		panic("pgtest: SQLite template builder is already registered")
	}
	sqliteBuilder = build
}

func cloneSQLiteTemplate(path string) error {
	if err := prewarmSQLite(); err != nil {
		return err
	}
	sqliteTemplateMu.Lock()
	template := sqliteTemplate
	sqliteTemplateMu.Unlock()
	if template == "" {
		return errors.New("SQLite test template path is empty")
	}
	if err := copySQLiteFile(template, path); err != nil {
		return fmt.Errorf("copy SQLite test template: %w", err)
	}
	return nil
}

func copySQLiteFile(source, target string) (retErr error) {
	input, err := os.Open(source) // #nosec G304 -- source is the process-local SQLite template built by pgtest.
	if err != nil {
		return fmt.Errorf("open template: %w", err)
	}
	defer func() {
		if err := input.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close template: %w", err))
		}
	}()
	output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- target is a fresh path under testing.T.TempDir.
	if err != nil {
		return fmt.Errorf("create clone: %w", err)
	}
	if _, err := io.Copy(output, input); err != nil {
		return errors.Join(fmt.Errorf("copy template bytes: %w", err), output.Close())
	}
	if err := output.Close(); err != nil {
		return fmt.Errorf("close clone: %w", err)
	}
	return nil
}

func removeSQLiteDatabase(path string) error {
	var result error
	for _, candidate := range []string{path, path + "-wal", path + "-shm", path + ".lock"} {
		if err := os.Remove(candidate); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, fmt.Errorf("remove %s: %w", candidate, err))
		}
	}
	return result
}

// Cleanup removes the per-process SQLite template after a test binary exits.
func Cleanup() error {
	sqliteTemplateMu.Lock()
	dir := sqliteTempDir
	sqliteTempDir = ""
	sqliteTemplate = ""
	sqliteTemplateMu.Unlock()
	if dir == "" {
		return nil
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove SQLite test template: %w", err)
	}
	return nil
}

func cloneDatabase(tb testing.TB, name string) string {
	tb.Helper()
	once.Do(setup)
	if errSetup != nil {
		tb.Fatalf("pgtest setup: %v", errSetup)
	}

	ctx := context.Background()

	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		tb.Fatalf("admin connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }() //nolint:errcheck // best-effort close of admin conn

	// G201 is not a risk here: both identifiers are test-helper inputs and are
	// quoted before interpolation because Postgres DDL cannot bind identifiers.
	if _, err := conn.Exec(ctx,
		fmt.Sprintf(`CREATE DATABASE %s TEMPLATE %s`, pgx.Identifier{name}.Sanitize(), pgx.Identifier{templateName}.Sanitize()),
	); err != nil {
		tb.Fatalf("clone db: %v", err)
	}
	RegisterDatabaseCleanup(tb, name)

	return replaceDBName(adminDSN, name)
}

func randName(tb testing.TB) string {
	tb.Helper()
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		tb.Fatalf("rand: %v", err)
	}
	return hex.EncodeToString(b)
}

// fastConfPath resolves the config file relative to THIS source file, not the
// caller's cwd — DSN is invoked from multiple test packages (internal/store,
// test/e2e), each with a different working directory.
func fastConfPath() string {
	_, thisFile, _, _ := runtime.Caller(0) //nolint:dogsled // only need the file path
	return filepath.Join(filepath.Dir(thisFile), "testdata", "postgres-fast.conf")
}

func replaceDBName(dsn, db string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		return dsn
	}
	u.Path = "/" + db
	return u.String()
}
