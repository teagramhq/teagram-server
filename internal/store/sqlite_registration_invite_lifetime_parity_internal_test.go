package store

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
)

// insertRegistrationInviteLifetimeFixture inserts one handle-kind invite with
// explicit issue and expiry instants. SQLite stores them as Unix microseconds
// and PostgreSQL as timestamptz, so both receive the same instants.
func insertRegistrationInviteLifetimeFixture(ctx context.Context, s *Store, handle string, digest byte, issuedAt, expiresAt time.Time) error {
	secret := bytes.Repeat([]byte{digest}, 32)
	switch pool := s.pool.(type) {
	case *sqlitePool:
		_, err := pool.db.ExecContext(ctx,
			`INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at)
			 VALUES (?1, ?2, ?3, ?4)`,
			handle, secret, issuedAt.UnixMicro(), expiresAt.UnixMicro())
		return err
	case postgresPool:
		_, err := pool.Exec(ctx,
			`INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at)
			 VALUES ($1, $2, $3, $4)`,
			handle, secret, issuedAt.UTC(), expiresAt.UTC())
		return err
	default:
		return fmt.Errorf("unsupported registration invite pool %T", s.pool)
	}
}

// TestRegistrationInviteLifetimeMatchesPostgres inserts the same 30-day
// boundary pair into both dialects: exactly 30 days is accepted and 30 days
// plus one microsecond is rejected by registration_invites_check1 in each.
func TestRegistrationInviteLifetimeMatchesPostgres(t *testing.T) {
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
	sqliteStore, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "registration-invite-lifetime-parity.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteStore.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	const maxLifetime = 30 * 24 * time.Hour
	issuedAt := time.Date(2027, time.January, 15, 12, 0, 0, 0, time.UTC)
	boundaries := []struct {
		name     string
		lifetime time.Duration
		accepted bool
	}{
		{name: "exactly 30 days", lifetime: maxLifetime, accepted: true},
		{name: "30 days plus 1 microsecond", lifetime: maxLifetime + time.Microsecond, accepted: false},
	}
	want := make([]bool, 0, len(boundaries))
	for _, boundary := range boundaries {
		want = append(want, boundary.accepted)
	}

	run := func(s *Store) []bool {
		t.Helper()
		accepted := make([]bool, 0, len(boundaries))
		for i, boundary := range boundaries {
			err := insertRegistrationInviteLifetimeFixture(ctx, s, fmt.Sprintf("lifetime-%d", i), byte(i+1),
				issuedAt, issuedAt.Add(boundary.lifetime))
			if err != nil && !strings.Contains(err.Error(), "registration_invites_check1") {
				t.Fatalf("insert invite %s: %v", boundary.name, err)
			}
			accepted = append(accepted, err == nil)
		}
		return accepted
	}
	if got := run(postgres); !slices.Equal(got, want) {
		t.Fatalf("Postgres lifetime acceptance = %v, want %v", got, want)
	}
	if got := run(sqliteStore); !slices.Equal(got, want) {
		t.Fatalf("SQLite lifetime acceptance = %v, want %v", got, want)
	}
}
