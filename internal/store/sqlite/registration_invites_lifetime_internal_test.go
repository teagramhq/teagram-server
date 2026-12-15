package sqlite

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

const (
	registrationInviteLifetimeMigration = "20261213000001"
	registrationInviteIssuedAt          = int64(1_800_000_000_000_000)
	registrationInviteMaxLifetimeMicros = int64(30 * 24 * time.Hour / time.Microsecond)
)

func insertRegistrationInviteRow(ctx context.Context, db *DB, handle string, digestByte byte, issuedAt, expiresAt int64) error {
	digest := bytes.Repeat([]byte{digestByte}, 32)
	_, err := db.ExecContext(ctx, `INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at) VALUES (?, ?, ?, ?)`,
		handle, digest, issuedAt, expiresAt)
	return err
}

// TestRegistrationInviteLifetimeSQLiteBoundary pins the 30-day cap in
// microseconds on the SQLite side. The same boundary inputs run against
// PostgreSQL in TestRegistrationInviteLifetimeMatchesPostgres (package store).
func TestRegistrationInviteLifetimeSQLiteBoundary(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "invite-lifetime.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	if err := insertRegistrationInviteRow(ctx, db, "lifetime-limit", 1, registrationInviteIssuedAt,
		registrationInviteIssuedAt+registrationInviteMaxLifetimeMicros); err != nil {
		t.Fatalf("insert invite at exactly 30 days: %v", err)
	}

	err = insertRegistrationInviteRow(ctx, db, "lifetime-over", 2, registrationInviteIssuedAt,
		registrationInviteIssuedAt+registrationInviteMaxLifetimeMicros+1)
	if err == nil {
		t.Fatal("insert invite at 30 days plus 1 microsecond succeeded, want CHECK rejection")
	}
	if !strings.Contains(err.Error(), "registration_invites_check1") {
		t.Fatalf("insert over lifetime error = %v, want registration_invites_check1", err)
	}
}

// registrationInviteMigrationsBefore returns the embedded SQLite migrations
// that precede version, so a database can be left at the pre-fix schema.
func registrationInviteMigrationsBefore(t *testing.T, version string) fs.FS {
	t.Helper()
	embedded, err := fs.Sub(embeddedMigrations, "migrations_sqlite")
	if err != nil {
		t.Fatalf("locate embedded migrations: %v", err)
	}
	entries, err := fs.ReadDir(embedded, ".")
	if err != nil {
		t.Fatalf("read embedded migrations: %v", err)
	}
	prefix := make(fstest.MapFS)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name >= version {
			continue
		}
		contents, err := fs.ReadFile(embedded, name)
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		prefix[name] = &fstest.MapFile{Data: contents}
	}
	return prefix
}

// openRebuiltRegistrationInviteDatabase opens a database at the pre-fix schema,
// seeds one row of every kind the rebuild must carry (issued, revoked,
// user-issued, and redeemed), and reopens it so the rebuild is applied.
func openRebuiltRegistrationInviteDatabase(t *testing.T) *DB {
	t.Helper()
	ctx := context.Background()
	key := testKey()
	path := filepath.Join(t.TempDir(), "invite-rebuild.db")

	before, err := openWithMigrations(ctx, path, key, Options{}, registrationInviteMigrationsBefore(t, registrationInviteLifetimeMigration))
	if err != nil {
		t.Fatalf("open database at pre-fix schema: %v", err)
	}
	if _, err := before.ExecContext(ctx, `INSERT INTO users (id, kind) VALUES (10, 'bot'), (11, 'bot')`); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	// The pre-fix check admits only 30 microseconds of lifetime, so seed rows inside it.
	const shortLifetimeMicros = int64(10)
	expiresAt := registrationInviteIssuedAt + shortLifetimeMicros
	if err := insertRegistrationInviteRow(ctx, before, "issued-row", 1, registrationInviteIssuedAt, expiresAt); err != nil {
		t.Fatalf("insert issued invite: %v", err)
	}
	if _, err := before.ExecContext(ctx, `INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at, state, revoked_at) VALUES ('revoked-row', ?, ?, ?, 'revoked', ?)`,
		bytes.Repeat([]byte{2}, 32), registrationInviteIssuedAt, expiresAt, registrationInviteIssuedAt+5); err != nil {
		t.Fatalf("insert revoked invite: %v", err)
	}
	if _, err := before.ExecContext(ctx, `INSERT INTO registration_invites (handle, inviter_user_id, secret_digest, issued_at, expires_at) VALUES (NULL, 10, ?, ?, ?)`,
		bytes.Repeat([]byte{3}, 32), registrationInviteIssuedAt, expiresAt); err != nil {
		t.Fatalf("insert user-issued invite: %v", err)
	}
	if _, err := before.ExecContext(ctx, `INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at, state, consumed_at, consumed_by_user_id) VALUES ('consumed-row', ?, ?, ?, 'consumed', ?, 11)`,
		bytes.Repeat([]byte{4}, 32), registrationInviteIssuedAt, expiresAt, registrationInviteIssuedAt+5); err != nil {
		t.Fatalf("insert redeemed invite: %v", err)
	}
	if err := before.Close(); err != nil {
		t.Fatalf("close pre-fix database: %v", err)
	}

	db, err := Open(path, key, Options{})
	if err != nil {
		t.Fatalf("reopen database with rebuild applied: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	return db
}

type registrationInviteRowAfterRebuild struct {
	ID         int64
	Handle     string
	Digest     string
	IssuedAt   int64
	ExpiresAt  int64
	State      string
	ConsumedAt int64
	RevokedAt  int64
	Inviter    int64
	Consumer   int64
}

// TestRegistrationInviteLifetimeRebuildKeepsRowsAndIndexes applies the rebuild
// to a database that already holds invites and checks that every row, every
// column including both attribution columns, the table's indexes and the
// lifetime rule survive.
func TestRegistrationInviteLifetimeRebuildKeepsRowsAndIndexes(t *testing.T) {
	ctx := context.Background()
	db := openRebuiltRegistrationInviteDatabase(t)

	rows, err := db.QueryContext(ctx, `SELECT id, handle, hex(secret_digest), issued_at, expires_at, state, consumed_at, revoked_at, inviter_user_id, consumed_by_user_id FROM registration_invites ORDER BY id`)
	if err != nil {
		t.Fatalf("query invites after rebuild: %v", err)
	}
	var got []registrationInviteRowAfterRebuild
	for rows.Next() {
		var (
			row                                      registrationInviteRowAfterRebuild
			handle, digest                           *string
			consumedAt, revokedAt, inviter, consumer *int64
		)
		if err := rows.Scan(&row.ID, &handle, &digest, &row.IssuedAt, &row.ExpiresAt, &row.State, &consumedAt, &revokedAt, &inviter, &consumer); err != nil {
			t.Fatalf("scan invite after rebuild: %v", err)
		}
		if handle != nil {
			row.Handle = *handle
		}
		if digest != nil {
			row.Digest = *digest
		}
		row.ConsumedAt = derefInt64(consumedAt)
		row.RevokedAt = derefInt64(revokedAt)
		row.Inviter = derefInt64(inviter)
		row.Consumer = derefInt64(consumer)
		got = append(got, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read invites after rebuild: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close invite rows: %v", err)
	}
	wantDigest := func(b byte) string { return strings.Repeat(fmt.Sprintf("%02x", b), 32) }
	issued := registrationInviteIssuedAt
	expires := issued + 10
	want := []registrationInviteRowAfterRebuild{
		{ID: 1, Handle: "issued-row", Digest: wantDigest(1), IssuedAt: issued, ExpiresAt: expires, State: "issued"},
		{ID: 2, Handle: "revoked-row", Digest: wantDigest(2), IssuedAt: issued, ExpiresAt: expires, State: "revoked", RevokedAt: issued + 5},
		{ID: 3, Digest: wantDigest(3), IssuedAt: issued, ExpiresAt: expires, State: "issued", Inviter: 10},
		{ID: 4, Handle: "consumed-row", Digest: wantDigest(4), IssuedAt: issued, ExpiresAt: expires, State: "consumed", ConsumedAt: issued + 5, Consumer: 11},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("invites after rebuild = %+v, want %+v", got, want)
	}

	indexRows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'registration_invites' AND sql IS NOT NULL ORDER BY name`)
	if err != nil {
		t.Fatalf("query invite indexes: %v", err)
	}
	var indexes []string
	for indexRows.Next() {
		var name string
		if err := indexRows.Scan(&name); err != nil {
			t.Fatalf("scan invite index: %v", err)
		}
		indexes = append(indexes, name)
	}
	if err := indexRows.Err(); err != nil {
		t.Fatalf("read invite indexes: %v", err)
	}
	if err := indexRows.Close(); err != nil {
		t.Fatalf("close invite index rows: %v", err)
	}
	wantIndexes := []string{
		"registration_invites_consumed_by_user_id_idx",
		"registration_invites_handle_idx",
		"registration_invites_inviter_issued_at_idx",
		"registration_invites_inviter_user_id_idx",
		"registration_invites_live_handle_idx",
		"registration_invites_secret_digest_idx",
	}
	if !slices.Equal(indexes, wantIndexes) {
		t.Fatalf("invite indexes after rebuild = %q, want %q", indexes, wantIndexes)
	}

	if err := insertRegistrationInviteRow(ctx, db, "exact-30-day", 5, registrationInviteIssuedAt,
		registrationInviteIssuedAt+registrationInviteMaxLifetimeMicros); err != nil {
		t.Fatalf("insert exact 30-day invite after rebuild: %v", err)
	}
	err = insertRegistrationInviteRow(ctx, db, "lifetime-over", 6, registrationInviteIssuedAt,
		registrationInviteIssuedAt+registrationInviteMaxLifetimeMicros+1)
	if err == nil || !strings.Contains(err.Error(), "registration_invites_check1") {
		t.Fatalf("insert over lifetime after rebuild error = %v, want registration_invites_check1", err)
	}

	// Index names alone do not show the partial WHERE or the UNIQUE, so check
	// their behaviour: a second live invite for a handle, and a second invite
	// with an existing digest, are rejected; a non-live invite may reuse a handle.
	err = insertRegistrationInviteRow(ctx, db, "issued-row", 7, registrationInviteIssuedAt, registrationInviteIssuedAt+10)
	if err == nil || !strings.Contains(err.Error(), "UNIQUE constraint failed") {
		t.Fatalf("duplicate live handle after rebuild error = %v, want UNIQUE rejection", err)
	}
	err = insertRegistrationInviteRow(ctx, db, "fresh-handle", 1, registrationInviteIssuedAt, registrationInviteIssuedAt+10)
	if err == nil || !strings.Contains(err.Error(), "UNIQUE constraint failed") {
		t.Fatalf("duplicate secret digest after rebuild error = %v, want UNIQUE rejection", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at, state, revoked_at) VALUES ('issued-row', ?, ?, ?, 'revoked', ?)`,
		bytes.Repeat([]byte{8}, 32), registrationInviteIssuedAt, registrationInviteIssuedAt+10, registrationInviteIssuedAt+5); err != nil {
		t.Fatalf("revoked invite reusing a live handle after rebuild: %v", err)
	}
}

// TestRegistrationInviteRebuildKeepsCheckConstraints inserts one violating row
// per constraint the rebuild restated by hand and requires SQLite to reject it.
// Named CHECK constraints are matched by exact name, so registration_invites_check
// does not match a registration_invites_check1 failure. SQLite does not name a
// violated foreign key, so those cases match SQLite's FOREIGN KEY failure. The
// schema parity test does not compare CHECK text, so this is the only guard that
// the restated constraints survived.
func TestRegistrationInviteRebuildKeepsCheckConstraints(t *testing.T) {
	ctx := context.Background()
	db := openRebuiltRegistrationInviteDatabase(t)
	issued := registrationInviteIssuedAt
	expires := issued + 10

	for _, tc := range []struct {
		name    string
		failure string
		query   string
		args    []any
	}{
		{
			name:    "expiry not after issue",
			failure: "CHECK constraint failed: registration_invites_check",
			query:   `INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at) VALUES ('bad-order', ?, ?, ?)`,
			args:    []any{bytes.Repeat([]byte{11}, 32), issued, issued},
		},
		{
			name:    "state machine: consumed without consumed_at",
			failure: "CHECK constraint failed: registration_invites_check2",
			query:   `INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at, state) VALUES ('bad-consumed', ?, ?, ?, 'consumed')`,
			args:    []any{bytes.Repeat([]byte{7}, 32), issued, expires},
		},
		{
			name:    "handle or inviter kind: neither handle nor inviter",
			failure: "CHECK constraint failed: registration_invites_handle_inviter_kind_check",
			query:   `INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at) VALUES (NULL, ?, ?, ?)`,
			args:    []any{bytes.Repeat([]byte{8}, 32), issued, expires},
		},
		{
			// An empty handle also fails handle_inviter_kind; SQLite reports
			// handle_check first because it is declared first.
			name:    "empty handle is rejected",
			failure: "CHECK constraint failed: registration_invites_handle_check",
			query:   `INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at) VALUES ('', ?, ?, ?)`,
			args:    []any{bytes.Repeat([]byte{12}, 32), issued, expires},
		},
		{
			name:    "secret digest length: 31 bytes",
			failure: "CHECK constraint failed: registration_invites_secret_digest_check",
			query:   `INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at) VALUES ('short-digest', ?, ?, ?)`,
			args:    []any{bytes.Repeat([]byte{9}, 31), issued, expires},
		},
		{
			// registration_invites_state_check is shadowed: check2 already admits
			// only the four states, so SQLite reports check2 for any unknown state.
			name:    "unknown state is rejected by the state machine",
			failure: "CHECK constraint failed: registration_invites_check2",
			query:   `INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at, state) VALUES ('bad-state', ?, ?, ?, 'bogus')`,
			args:    []any{bytes.Repeat([]byte{10}, 32), issued, expires},
		},
		{
			name:    "issued_at must be an integer",
			failure: "CHECK constraint failed: registration_invites_issued_at_integer",
			query:   `INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at) VALUES ('real-issued', ?, 1800000000000000.5, 1800000000000010.5)`,
			args:    []any{bytes.Repeat([]byte{13}, 32)},
		},
		{
			name:    "expires_at must be an integer",
			failure: "CHECK constraint failed: registration_invites_expires_at_integer",
			query:   `INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at) VALUES ('real-expires', ?, ?, 1800000000000010.5)`,
			args:    []any{bytes.Repeat([]byte{14}, 32), issued},
		},
		{
			name:    "consumed_at must be an integer",
			failure: "CHECK constraint failed: registration_invites_consumed_at_integer",
			query:   `INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at, state, consumed_at) VALUES ('real-consumed', ?, ?, ?, 'consumed', 1800000000000005.5)`,
			args:    []any{bytes.Repeat([]byte{15}, 32), issued, expires},
		},
		{
			name:    "revoked_at must be an integer",
			failure: "CHECK constraint failed: registration_invites_revoked_at_integer",
			query:   `INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at, state, revoked_at) VALUES ('real-revoked', ?, ?, ?, 'revoked', 1800000000000005.5)`,
			args:    []any{bytes.Repeat([]byte{16}, 32), issued, expires},
		},
		{
			name:    "inviter must reference an existing user",
			failure: "FOREIGN KEY constraint failed",
			query:   `INSERT INTO registration_invites (handle, inviter_user_id, secret_digest, issued_at, expires_at) VALUES (NULL, 999, ?, ?, ?)`,
			args:    []any{bytes.Repeat([]byte{17}, 32), issued, expires},
		},
		{
			name:    "redeemer must reference an existing user",
			failure: "FOREIGN KEY constraint failed",
			query:   `INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at, state, consumed_at, consumed_by_user_id) VALUES ('bad-redeemer', ?, ?, ?, 'consumed', ?, 999)`,
			args:    []any{bytes.Repeat([]byte{18}, 32), issued, expires, issued + 5},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := db.ExecContext(ctx, tc.query, tc.args...)
			if !namesSQLiteFailure(err, tc.failure) {
				t.Fatalf("insert violating %s: error = %v, want %q", tc.name, err, tc.failure)
			}
		})
	}
}

// namesSQLiteFailure reports whether err is the failure text exactly. The text
// must not run on into a longer name, so a CHECK named registration_invites_check
// is not matched by registration_invites_check1 or registration_invites_check2.
func namesSQLiteFailure(err error, failure string) bool {
	if err == nil {
		return false
	}
	return regexp.MustCompile(regexp.QuoteMeta(failure) + `($|[^A-Za-z0-9_])`).MatchString(err.Error())
}

func derefInt64(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}
