package sqlite

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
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

// TestRegistrationInviteLifetimeRebuildKeepsRowsAndIndexes applies the rebuild
// to a database that already holds invites and checks that every row, the
// table's indexes and the lifetime rule survive.
func TestRegistrationInviteLifetimeRebuildKeepsRowsAndIndexes(t *testing.T) {
	ctx := context.Background()
	key := testKey()
	path := filepath.Join(t.TempDir(), "invite-rebuild.db")

	before, err := openWithMigrations(ctx, path, key, Options{}, registrationInviteMigrationsBefore(t, registrationInviteLifetimeMigration))
	if err != nil {
		t.Fatalf("open database at pre-fix schema: %v", err)
	}
	// The pre-fix check admits only 30 microseconds of lifetime, so seed rows inside it.
	const shortLifetimeMicros = int64(10)
	if err := insertRegistrationInviteRow(ctx, before, "issued-row", 1, registrationInviteIssuedAt, registrationInviteIssuedAt+shortLifetimeMicros); err != nil {
		t.Fatalf("insert issued invite: %v", err)
	}
	if _, err := before.ExecContext(ctx, `INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at, state, revoked_at) VALUES ('revoked-row', ?, ?, ?, 'revoked', ?)`,
		bytes.Repeat([]byte{2}, 32), registrationInviteIssuedAt, registrationInviteIssuedAt+shortLifetimeMicros, registrationInviteIssuedAt+10); err != nil {
		t.Fatalf("insert revoked invite: %v", err)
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

	rows, err := db.QueryContext(ctx, `SELECT id, handle, hex(secret_digest), issued_at, expires_at, state, consumed_at, revoked_at, inviter_user_id, consumed_by_user_id FROM registration_invites ORDER BY id`)
	if err != nil {
		t.Fatalf("query invites after rebuild: %v", err)
	}
	var got []string
	for rows.Next() {
		var (
			id                                       int64
			handle, digest, state                    string
			issuedAt, expiresAt                      int64
			consumedAt, revokedAt, inviter, consumer *int64
		)
		if err := rows.Scan(&id, &handle, &digest, &issuedAt, &expiresAt, &state, &consumedAt, &revokedAt, &inviter, &consumer); err != nil {
			t.Fatalf("scan invite after rebuild: %v", err)
		}
		got = append(got, fmt.Sprintf("%d %s %s %d %d %s %v %v", id, handle, digest, issuedAt, expiresAt, state, revokedAt != nil, inviter == nil && consumer == nil))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read invites after rebuild: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close invite rows: %v", err)
	}
	wantDigest := func(b byte) string { return strings.Repeat(fmt.Sprintf("%02x", b), 32) }
	want := []string{
		fmt.Sprintf("1 issued-row %s %d %d issued false true", wantDigest(1), registrationInviteIssuedAt, registrationInviteIssuedAt+shortLifetimeMicros),
		fmt.Sprintf("2 revoked-row %s %d %d revoked true true", wantDigest(2), registrationInviteIssuedAt, registrationInviteIssuedAt+shortLifetimeMicros),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("invites after rebuild = %q, want %q", got, want)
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

	err = insertRegistrationInviteRow(ctx, db, "lifetime-over", 3, registrationInviteIssuedAt,
		registrationInviteIssuedAt+registrationInviteMaxLifetimeMicros+1)
	if err == nil || !strings.Contains(err.Error(), "registration_invites_check1") {
		t.Fatalf("insert over lifetime after rebuild error = %v, want registration_invites_check1", err)
	}
}
