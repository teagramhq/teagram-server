package store

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

func registrationInviteQueryDigest(b byte) []byte {
	return bytes.Repeat([]byte{b}, 32)
}

// withRegistrationInviteTx runs fn on the querier of one transaction, the same
// way the invite service does, so SQLite routes its writes to the writer.
func withRegistrationInviteTx(ctx context.Context, t *testing.T, s *Store, fn func(q Querier) error) {
	t.Helper()
	tx, err := s.begin(ctx)
	if err != nil {
		t.Fatalf("begin invite transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	if err := fn(s.queriesForTx(tx)); err != nil {
		t.Fatalf("invite query: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit invite transaction: %v", err)
	}
}

func openRegistrationInviteQueryStores(t *testing.T) (*Store, *Store) {
	t.Helper()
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
	sqliteStore, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "registration-invite-queries-parity.db"), pgtest.EncKey(), WithoutBlobStore())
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

type registrationInviteInsertSnapshot struct {
	Handle        string
	HasInviter    bool
	State         string
	ValidTimes    bool
	Lifetime      time.Duration
	ConsumedValid bool
	RevokedValid  bool
}

func newRegistrationInviteInsertSnapshot(handle *string, inviterUserID *int64, issuedAt, expiresAt, consumedAt, revokedAt pgtype.Timestamptz, state string) registrationInviteInsertSnapshot {
	snapshot := registrationInviteInsertSnapshot{
		HasInviter:    inviterUserID != nil,
		State:         state,
		ValidTimes:    issuedAt.Valid && expiresAt.Valid,
		ConsumedValid: consumedAt.Valid,
		RevokedValid:  revokedAt.Valid,
	}
	if handle != nil {
		snapshot.Handle = *handle
	}
	if snapshot.ValidTimes {
		snapshot.Lifetime = expiresAt.Time.Sub(issuedAt.Time)
	}
	return snapshot
}

// TestRegistrationInviteInsertsMatchPostgres issues an operator invite and a
// user invite with the same one-hour lifetime in both dialects. Issue instants
// come from each database's own clock, so the comparison keeps the handle,
// inviter, state, redemption fields, and the expiry minus issue interval.
func TestRegistrationInviteInsertsMatchPostgres(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx := context.Background()
	postgres, sqliteStore := openRegistrationInviteQueryStores(t)

	lifetimeUs := int64(time.Hour / time.Microsecond)
	run := func(s *Store, phone string) []registrationInviteInsertSnapshot {
		t.Helper()
		inviter, err := s.CreateUser(ctx, phone)
		if err != nil {
			t.Fatalf("create inviter: %v", err)
		}
		var operator db.InsertRegistrationInviteRow
		withRegistrationInviteTx(ctx, t, s, func(q Querier) error {
			var err error
			operator, err = q.InsertRegistrationInvite(ctx, db.InsertRegistrationInviteParams{
				Handle:       "Operator-Invite",
				SecretDigest: registrationInviteQueryDigest(1),
				LifetimeUs:   lifetimeUs,
			})
			return err
		})
		var user db.InsertUserRegistrationInviteRow
		withRegistrationInviteTx(ctx, t, s, func(q Querier) error {
			var err error
			user, err = q.InsertUserRegistrationInvite(ctx, db.InsertUserRegistrationInviteParams{
				InviterUserID: &inviter.ID,
				SecretDigest:  registrationInviteQueryDigest(2),
				LifetimeUs:    lifetimeUs,
			})
			return err
		})
		return []registrationInviteInsertSnapshot{
			newRegistrationInviteInsertSnapshot(operator.Handle, operator.InviterUserID, operator.IssuedAt, operator.ExpiresAt, operator.ConsumedAt, operator.RevokedAt, operator.State),
			newRegistrationInviteInsertSnapshot(user.Handle, user.InviterUserID, user.IssuedAt, user.ExpiresAt, user.ConsumedAt, user.RevokedAt, user.State),
		}
	}

	want := []registrationInviteInsertSnapshot{
		{Handle: "operator-invite", State: "issued", ValidTimes: true, Lifetime: time.Hour},
		{HasInviter: true, State: "issued", ValidTimes: true, Lifetime: time.Hour},
	}
	if got := run(postgres, "+15550301"); !slices.Equal(got, want) {
		t.Fatalf("Postgres invite inserts = %+v, want %+v", got, want)
	}
	if got := run(sqliteStore, "+15550302"); !slices.Equal(got, want) {
		t.Fatalf("SQLite invite inserts = %+v, want %+v", got, want)
	}
}

type registrationInviteLookupSnapshot struct {
	Found                  bool
	Live                   bool
	OperatorHandleReserved bool
	State                  string
	Handle                 string
	HasInviter             bool
	ConsumedValid          bool
	RevokedValid           bool
}

// TestRegistrationInviteDigestLookupMatchesPostgres reads four digests through
// the locked lookup in both dialects: a live operator invite, a naturally
// expired operator invite, a live user invite, and an absent digest. Each read
// must report the same found, live, state, and handle-reservation flags.
func TestRegistrationInviteDigestLookupMatchesPostgres(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx := context.Background()
	postgres, sqliteStore := openRegistrationInviteQueryStores(t)

	run := func(s *Store, phone string) []registrationInviteLookupSnapshot {
		t.Helper()
		inviter, err := s.CreateUser(ctx, phone)
		if err != nil {
			t.Fatalf("create inviter: %v", err)
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		if err := insertRegistrationInviteLifetimeFixture(ctx, s, "live-handle", 1, now.Add(-time.Minute), now.Add(24*time.Hour)); err != nil {
			t.Fatalf("insert live operator invite: %v", err)
		}
		if err := insertRegistrationInviteLifetimeFixture(ctx, s, "expired-handle", 2, now.Add(-48*time.Hour), now.Add(-time.Hour)); err != nil {
			t.Fatalf("insert expired operator invite: %v", err)
		}
		withRegistrationInviteTx(ctx, t, s, func(q Querier) error {
			_, err := q.InsertUserRegistrationInvite(ctx, db.InsertUserRegistrationInviteParams{
				InviterUserID: &inviter.ID,
				SecretDigest:  registrationInviteQueryDigest(3),
				LifetimeUs:    int64(time.Hour / time.Microsecond),
			})
			return err
		})

		lookups := []struct {
			handle string
			digest byte
		}{
			{handle: "live-handle", digest: 1},
			{handle: "expired-handle", digest: 2},
			{handle: "live-handle", digest: 3},
			{handle: "live-handle", digest: 9},
		}
		snapshots := make([]registrationInviteLookupSnapshot, 0, len(lookups))
		for _, lookup := range lookups {
			var row db.RegistrationInviteBySecretDigestForUpdateRow
			withRegistrationInviteTx(ctx, t, s, func(q Querier) error {
				var err error
				row, err = q.RegistrationInviteBySecretDigestForUpdate(ctx, db.RegistrationInviteBySecretDigestForUpdateParams{
					Handle:       lookup.handle,
					SecretDigest: registrationInviteQueryDigest(lookup.digest),
				})
				return err
			})
			snapshot := registrationInviteLookupSnapshot{
				Found:                  row.Found,
				Live:                   row.Live,
				OperatorHandleReserved: row.OperatorHandleReserved,
				State:                  row.State,
				HasInviter:             row.InviterUserID != nil,
				ConsumedValid:          row.ConsumedAt.Valid,
				RevokedValid:           row.RevokedAt.Valid,
			}
			if row.Handle != nil {
				snapshot.Handle = *row.Handle
			}
			snapshots = append(snapshots, snapshot)
		}
		return snapshots
	}

	want := []registrationInviteLookupSnapshot{
		{Found: true, Live: true, OperatorHandleReserved: true, State: "issued", Handle: "live-handle"},
		{Found: true, Live: false, OperatorHandleReserved: false, State: "issued", Handle: "expired-handle"},
		{Found: true, Live: true, OperatorHandleReserved: true, State: "issued", HasInviter: true},
		{Found: false, Live: false, OperatorHandleReserved: true, State: "expired"},
	}
	if got := run(postgres, "+15550303"); !slices.Equal(got, want) {
		t.Fatalf("Postgres digest lookups = %+v, want %+v", got, want)
	}
	if got := run(sqliteStore, "+15550304"); !slices.Equal(got, want) {
		t.Fatalf("SQLite digest lookups = %+v, want %+v", got, want)
	}
}

// TestRevokeUserRegistrationInviteMatchesPostgres revokes a live invite, then
// repeats the call and tries a live invite owned by another inviter, a
// naturally expired invite, and a missing id. Only the first call affects a
// row in either dialect, and the revoked state is then visible to the lookup.
func TestRevokeUserRegistrationInviteMatchesPostgres(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx := context.Background()
	postgres, sqliteStore := openRegistrationInviteQueryStores(t)

	type revokeSnapshot struct {
		Counts     []int64
		StateAfter string
		RevokedSet bool
	}
	run := func(s *Store, phone string) revokeSnapshot {
		t.Helper()
		inviter, err := s.CreateUser(ctx, phone+"1")
		if err != nil {
			t.Fatalf("create inviter: %v", err)
		}
		other, err := s.CreateUser(ctx, phone+"2")
		if err != nil {
			t.Fatalf("create other inviter: %v", err)
		}
		hourUs := int64(time.Hour / time.Microsecond)
		insertUser := func(inviterID int64, digest byte, lifetimeUs int64) db.InsertUserRegistrationInviteRow {
			var row db.InsertUserRegistrationInviteRow
			withRegistrationInviteTx(ctx, t, s, func(q Querier) error {
				var err error
				row, err = q.InsertUserRegistrationInvite(ctx, db.InsertUserRegistrationInviteParams{
					InviterUserID: &inviterID,
					SecretDigest:  registrationInviteQueryDigest(digest),
					LifetimeUs:    lifetimeUs,
				})
				return err
			})
			return row
		}
		live := insertUser(inviter.ID, 1, hourUs)
		otherLive := insertUser(other.ID, 2, hourUs)
		expired := insertUser(inviter.ID, 3, 1)
		// A one-microsecond lifetime is past by the time the revoke runs.
		time.Sleep(2 * time.Millisecond)

		counts := make([]int64, 0, 5)
		for _, call := range []struct {
			id      int64
			inviter int64
		}{
			{live.ID, inviter.ID},
			{live.ID, inviter.ID},
			{otherLive.ID, inviter.ID},
			{expired.ID, inviter.ID},
			{live.ID + 1000000, inviter.ID},
		} {
			var count int64
			withRegistrationInviteTx(ctx, t, s, func(q Querier) error {
				var err error
				count, err = q.RevokeUserRegistrationInvite(ctx, db.RevokeUserRegistrationInviteParams{
					ID: call.id, InviterUserID: call.inviter,
				})
				return err
			})
			counts = append(counts, count)
		}

		var row db.RegistrationInviteBySecretDigestForUpdateRow
		withRegistrationInviteTx(ctx, t, s, func(q Querier) error {
			var err error
			row, err = q.RegistrationInviteBySecretDigestForUpdate(ctx, db.RegistrationInviteBySecretDigestForUpdateParams{
				Handle:       "unused-handle",
				SecretDigest: registrationInviteQueryDigest(1),
			})
			return err
		})
		return revokeSnapshot{Counts: counts, StateAfter: row.State, RevokedSet: row.RevokedAt.Valid}
	}

	want := revokeSnapshot{Counts: []int64{1, 0, 0, 0, 0}, StateAfter: "revoked", RevokedSet: true}
	matches := func(got revokeSnapshot) bool {
		return slices.Equal(got.Counts, want.Counts) && got.StateAfter == want.StateAfter && got.RevokedSet == want.RevokedSet
	}
	if got := run(postgres, "+15550305"); !matches(got) {
		t.Fatalf("Postgres revoke = %+v, want %+v", got, want)
	}
	if got := run(sqliteStore, "+15550306"); !matches(got) {
		t.Fatalf("SQLite revoke = %+v, want %+v", got, want)
	}
}
