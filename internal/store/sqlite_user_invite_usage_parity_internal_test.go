package store

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
)

type userInviteUsageResult struct {
	WeeklyCount          int64
	OldestIssuedAtMicros int64
	OldestIssuedAtValid  bool
}

func insertUserInviteUsageFixture(ctx context.Context, s *Store, inviterID int64, digest byte, issuedAt time.Time) error {
	secret := bytes.Repeat([]byte{digest}, 32)
	expiresAt := issuedAt.Add(time.Hour)
	switch pool := s.pool.(type) {
	case *sqlitePool:
		_, err := pool.db.ExecContext(ctx,
			`INSERT INTO registration_invites (inviter_user_id, secret_digest, issued_at, expires_at)
			 VALUES (?1, ?2, ?3, ?4)`,
			inviterID, secret, issuedAt.UnixMicro(), expiresAt.UnixMicro())
		return err
	case postgresPool:
		_, err := pool.Exec(ctx,
			`INSERT INTO registration_invites (inviter_user_id, secret_digest, issued_at, expires_at)
			 VALUES ($1, $2, $3, $4)`,
			inviterID, secret, issuedAt.UTC(), expiresAt.UTC())
		return err
	default:
		return fmt.Errorf("unsupported registration invite pool %T", s.pool)
	}
}

// TestUserInviteUsageMatchesPostgres runs the weekly quota read on the same
// fixture in both dialects. Invites from another inviter and invites older
// than seven days must stay out of the count in both.
func TestUserInviteUsageMatchesPostgres(t *testing.T) {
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
	sqliteStore, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "user-invite-usage-parity.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteStore.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	now := time.Now().UTC().Truncate(time.Microsecond)
	oldest := now.Add(-6 * 24 * time.Hour)
	run := func(s *Store) userInviteUsageResult {
		t.Helper()
		inviter, err := s.CreateUser(ctx, "+15550101")
		if err != nil {
			t.Fatalf("create inviter: %v", err)
		}
		other, err := s.CreateUser(ctx, "+15550102")
		if err != nil {
			t.Fatalf("create other inviter: %v", err)
		}
		fixtures := []struct {
			inviterID int64
			digest    byte
			issuedAt  time.Time
		}{
			{inviter.ID, 1, now.Add(-8 * 24 * time.Hour)},
			{inviter.ID, 2, oldest},
			{inviter.ID, 3, now.Add(-24 * time.Hour)},
			{other.ID, 4, now.Add(-24 * time.Hour)},
		}
		for _, fixture := range fixtures {
			if err := insertUserInviteUsageFixture(ctx, s, fixture.inviterID, fixture.digest, fixture.issuedAt); err != nil {
				t.Fatalf("insert invite fixture %d: %v", fixture.digest, err)
			}
		}
		before := time.Now().UTC().Truncate(time.Microsecond)
		usage, err := s.q.UserInviteUsage(ctx, inviter.ID)
		after := time.Now().UTC()
		if err != nil {
			t.Fatalf("read user invite usage: %v", err)
		}
		// The returned clock anchors quota expiry, so it must be a real instant
		// inside the window this call ran in, not just a non-null value.
		if !usage.Now.Valid || usage.Now.Time.Before(before) || usage.Now.Time.After(after) {
			t.Fatalf("user invite usage clock = %v (valid %t), want within [%v, %v]",
				usage.Now.Time, usage.Now.Valid, before, after)
		}
		return userInviteUsageResult{
			WeeklyCount:          usage.WeeklyCount,
			OldestIssuedAtMicros: usage.OldestIssuedAt.Time.UnixMicro(),
			OldestIssuedAtValid:  usage.OldestIssuedAt.Valid,
		}
	}

	want := userInviteUsageResult{
		WeeklyCount:          2,
		OldestIssuedAtMicros: oldest.UnixMicro(),
		OldestIssuedAtValid:  true,
	}
	if got := run(postgres); got != want {
		t.Fatalf("Postgres user invite usage = %+v, want %+v", got, want)
	}
	if got := run(sqliteStore); got != want {
		t.Fatalf("SQLite user invite usage = %+v, want %+v", got, want)
	}
}
