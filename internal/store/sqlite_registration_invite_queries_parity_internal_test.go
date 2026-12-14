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

// registrationInviteClockSlack absorbs read latency between the test's wall
// clock and the database clock. It is far below the day-scale shift a broken
// clock source would produce.
const registrationInviteClockSlack = 5 * time.Second

func registrationInviteQueryDigest(b byte) []byte {
	return bytes.Repeat([]byte{b}, 32)
}

// withRegistrationInviteTx runs fn on the querier of one transaction, the way
// the invite lookup runs in production, where its row lock is taken.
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

// insertRegistrationInviteQueryFixture inserts one operator-handle invite with
// explicit instants and returns the id the database assigned to it.
func insertRegistrationInviteQueryFixture(ctx context.Context, t *testing.T, s *Store, handle string, digest byte, issuedAt, expiresAt time.Time) int64 {
	t.Helper()
	secret := registrationInviteQueryDigest(digest)
	var id int64
	switch pool := s.pool.(type) {
	case *sqlitePool:
		if _, err := pool.db.ExecContext(ctx,
			`INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at)
			 VALUES (?1, ?2, ?3, ?4)`,
			handle, secret, issuedAt.UnixMicro(), expiresAt.UnixMicro()); err != nil {
			t.Fatalf("insert fixture %q: %v", handle, err)
		}
		if err := pool.db.QueryRowContext(ctx,
			`SELECT id FROM registration_invites WHERE secret_digest = ?1`, secret).Scan(&id); err != nil {
			t.Fatalf("read fixture id %q: %v", handle, err)
		}
	case postgresPool:
		if err := pool.QueryRow(ctx,
			`INSERT INTO registration_invites (handle, secret_digest, issued_at, expires_at)
			 VALUES ($1, $2, $3, $4)
			 RETURNING id`,
			handle, secret, issuedAt.UTC(), expiresAt.UTC()).Scan(&id); err != nil {
			t.Fatalf("insert fixture %q: %v", handle, err)
		}
	default:
		t.Fatalf("unsupported registration invite pool %T", s.pool)
	}
	return id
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

// assertRegistrationInviteWindow checks that an invite issued by one call has
// an issue instant inside that call's wall-clock window and an expiry exactly
// one lifetime later.
func assertRegistrationInviteWindow(t *testing.T, issuedAt, expiresAt pgtype.Timestamptz, lifetime time.Duration, before, after time.Time) {
	t.Helper()
	if !issuedAt.Valid || !expiresAt.Valid {
		t.Fatalf("issued_at or expires_at is NULL: issued %v, expires %v", issuedAt.Valid, expiresAt.Valid)
	}
	if issuedAt.Time.Before(before.Add(-registrationInviteClockSlack)) || issuedAt.Time.After(after.Add(registrationInviteClockSlack)) {
		t.Fatalf("issued_at %v outside call window [%v, %v]", issuedAt.Time, before, after)
	}
	if got := expiresAt.Time.Sub(issuedAt.Time); got != lifetime {
		t.Fatalf("expires_at - issued_at = %v, want %v", got, lifetime)
	}
}

type registrationInviteInsertSnapshot struct {
	ID            int64
	Handle        string
	InviterUserID int64
	State         string
	ConsumedSet   bool
	RevokedSet    bool
}

// TestRegistrationInviteInsertsMatchPostgres issues an operator invite and a
// user invite through the plain querier, with no transaction around them, in
// both dialects. Each returned row must match the stored row, and its issue
// and expiry instants must fall inside the call's own clock window.
func TestRegistrationInviteInsertsMatchPostgres(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx := context.Background()
	postgres, sqliteStore := openRegistrationInviteQueryStores(t)

	const lifetime = time.Hour
	lifetimeUs := int64(lifetime / time.Microsecond)
	check := func(s *Store, phone string) []registrationInviteInsertSnapshot {
		t.Helper()
		inviter, err := s.CreateUser(ctx, phone)
		if err != nil {
			t.Fatalf("create inviter: %v", err)
		}

		beforeOperator := time.Now()
		operator, err := s.q.InsertRegistrationInvite(ctx, db.InsertRegistrationInviteParams{
			Handle:       "Operator-Invite",
			SecretDigest: registrationInviteQueryDigest(1),
			LifetimeUs:   lifetimeUs,
		})
		afterOperator := time.Now()
		if err != nil {
			t.Fatalf("insert operator invite: %v", err)
		}
		beforeUser := time.Now()
		user, err := s.q.InsertUserRegistrationInvite(ctx, db.InsertUserRegistrationInviteParams{
			InviterUserID: &inviter.ID,
			SecretDigest:  registrationInviteQueryDigest(2),
			LifetimeUs:    lifetimeUs,
		})
		afterUser := time.Now()
		if err != nil {
			t.Fatalf("insert user invite: %v", err)
		}

		if operator.Handle == nil || *operator.Handle != "operator-invite" || operator.InviterUserID != nil {
			t.Fatalf("operator invite row = handle %v inviter %v, want operator-invite and no inviter", operator.Handle, operator.InviterUserID)
		}
		if user.Handle != nil || user.InviterUserID == nil || *user.InviterUserID != inviter.ID {
			t.Fatalf("user invite row = handle %v inviter %v, want no handle and inviter %d", user.Handle, user.InviterUserID, inviter.ID)
		}
		assertRegistrationInviteWindow(t, operator.IssuedAt, operator.ExpiresAt, lifetime, beforeOperator, afterOperator)
		assertRegistrationInviteWindow(t, user.IssuedAt, user.ExpiresAt, lifetime, beforeUser, afterUser)

		// The returned ids must address the stored rows: a digest lookup of
		// each returns the same id and the same instants.
		var storedOperator, storedUser db.RegistrationInviteBySecretDigestForUpdateRow
		withRegistrationInviteTx(ctx, t, s, func(q Querier) error {
			var err error
			storedOperator, err = q.RegistrationInviteBySecretDigestForUpdate(ctx, db.RegistrationInviteBySecretDigestForUpdateParams{
				Handle: "operator-invite", SecretDigest: registrationInviteQueryDigest(1),
			})
			return err
		})
		withRegistrationInviteTx(ctx, t, s, func(q Querier) error {
			var err error
			storedUser, err = q.RegistrationInviteBySecretDigestForUpdate(ctx, db.RegistrationInviteBySecretDigestForUpdateParams{
				Handle: "unused-handle", SecretDigest: registrationInviteQueryDigest(2),
			})
			return err
		})
		if !storedOperator.Found || storedOperator.ID != operator.ID || !storedOperator.IssuedAt.Time.Equal(operator.IssuedAt.Time) {
			t.Fatalf("stored operator invite = id %d found %v issued %v, want id %d issued %v", storedOperator.ID, storedOperator.Found, storedOperator.IssuedAt.Time, operator.ID, operator.IssuedAt.Time)
		}
		if !storedUser.Found || storedUser.ID != user.ID || !storedUser.IssuedAt.Time.Equal(user.IssuedAt.Time) {
			t.Fatalf("stored user invite = id %d found %v issued %v, want id %d issued %v", storedUser.ID, storedUser.Found, storedUser.IssuedAt.Time, user.ID, user.IssuedAt.Time)
		}
		if storedUser.InviterUserID == nil || *storedUser.InviterUserID != inviter.ID {
			t.Fatalf("stored user invite inviter = %v, want %d", storedUser.InviterUserID, inviter.ID)
		}

		return []registrationInviteInsertSnapshot{
			{ID: operator.ID, Handle: *operator.Handle, State: operator.State, ConsumedSet: operator.ConsumedAt.Valid, RevokedSet: operator.RevokedAt.Valid},
			{ID: user.ID, InviterUserID: *user.InviterUserID, State: user.State, ConsumedSet: user.ConsumedAt.Valid, RevokedSet: user.RevokedAt.Valid},
		}
	}

	// Ids are assigned per database, so each dialect is compared against
	// its own ids: the first insert of a fresh store is the operator invite.
	for _, tc := range []struct {
		name  string
		store *Store
		phone string
	}{
		{"PostgreSQL", postgres, "+15550301"},
		{"SQLite", sqliteStore, "+15550302"},
	} {
		got := check(tc.store, tc.phone)
		if len(got) != 2 || got[0].Handle != "operator-invite" || got[0].State != "issued" || got[0].ConsumedSet || got[0].RevokedSet {
			t.Fatalf("%s operator insert = %+v, want issued operator-invite", tc.name, got[0])
		}
		if got[1].InviterUserID == 0 || got[1].State != "issued" || got[1].ConsumedSet || got[1].RevokedSet {
			t.Fatalf("%s user insert = %+v, want issued invite with an inviter", tc.name, got[1])
		}
	}
}

type registrationInviteLookupSnapshot struct {
	Found                  bool
	Live                   bool
	OperatorHandleReserved bool
	ID                     int64
	Handle                 string
	Digest                 string
	InviterUserID          int64
	State                  string
	IssuedAtMicros         int64
	ExpiresAtMicros        int64
	ConsumedSet            bool
	ConsumedByUserID       int64
	RevokedSet             bool
}

func registrationInviteLookupSnapshotOf(row db.RegistrationInviteBySecretDigestForUpdateRow) registrationInviteLookupSnapshot {
	snapshot := registrationInviteLookupSnapshot{
		Found:                  row.Found,
		Live:                   row.Live,
		OperatorHandleReserved: row.OperatorHandleReserved,
		ID:                     row.ID,
		Digest:                 string(row.SecretDigest),
		State:                  row.State,
		ConsumedSet:            row.ConsumedAt.Valid,
		RevokedSet:             row.RevokedAt.Valid,
	}
	if row.Handle != nil {
		snapshot.Handle = *row.Handle
	}
	if row.InviterUserID != nil {
		snapshot.InviterUserID = *row.InviterUserID
	}
	if row.IssuedAt.Valid {
		snapshot.IssuedAtMicros = row.IssuedAt.Time.UnixMicro()
	}
	if row.ExpiresAt.Valid {
		snapshot.ExpiresAtMicros = row.ExpiresAt.Time.UnixMicro()
	}
	if row.ConsumedByUserID != nil {
		snapshot.ConsumedByUserID = *row.ConsumedByUserID
	}
	return snapshot
}

// TestRegistrationInviteDigestLookupMatchesPostgres reads four digests through
// the locked lookup in each dialect and compares every returned field with the
// fixture that was stored: the id, handle, digest, inviter, state, instants,
// redemption fields and the live and handle-reservation flags. The absent
// digest must return the sentinel row with a zero id and the zero digest that
// PostgreSQL's decode(repeat('00', 64), 'hex') produces, 64 bytes long.
func TestRegistrationInviteDigestLookupMatchesPostgres(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx := context.Background()
	postgres, sqliteStore := openRegistrationInviteQueryStores(t)

	check := func(s *Store, phone string) []registrationInviteLookupSnapshot {
		t.Helper()
		inviter, err := s.CreateUser(ctx, phone)
		if err != nil {
			t.Fatalf("create inviter: %v", err)
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		liveIssued, liveExpires := now.Add(-time.Minute), now.Add(24*time.Hour)
		expiredIssued, expiredExpires := now.Add(-48*time.Hour), now.Add(-time.Hour)
		liveID := insertRegistrationInviteQueryFixture(ctx, t, s, "live-handle", 1, liveIssued, liveExpires)
		expiredID := insertRegistrationInviteQueryFixture(ctx, t, s, "expired-handle", 2, expiredIssued, expiredExpires)
		userIssueBefore := time.Now()
		userInvite, err := s.q.InsertUserRegistrationInvite(ctx, db.InsertUserRegistrationInviteParams{
			InviterUserID: &inviter.ID,
			SecretDigest:  registrationInviteQueryDigest(3),
			LifetimeUs:    int64(time.Hour / time.Microsecond),
		})
		userIssueAfter := time.Now()
		if err != nil {
			t.Fatalf("insert user invite: %v", err)
		}
		assertRegistrationInviteWindow(t, userInvite.IssuedAt, userInvite.ExpiresAt, time.Hour, userIssueBefore, userIssueAfter)

		lookups := []struct {
			handle string
			digest byte
		}{
			{handle: "live-handle", digest: 1},
			{handle: "expired-handle", digest: 2},
			{handle: "live-handle", digest: 3},
			{handle: "live-handle", digest: 9},
		}
		got := make([]registrationInviteLookupSnapshot, 0, len(lookups))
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
			got = append(got, registrationInviteLookupSnapshotOf(row))
		}

		want := []registrationInviteLookupSnapshot{
			{
				Found: true, Live: true, OperatorHandleReserved: true,
				ID: liveID, Handle: "live-handle", Digest: string(registrationInviteQueryDigest(1)),
				State: "issued", IssuedAtMicros: liveIssued.UnixMicro(), ExpiresAtMicros: liveExpires.UnixMicro(),
			},
			{
				Found: true, Live: false, OperatorHandleReserved: false,
				ID: expiredID, Handle: "expired-handle", Digest: string(registrationInviteQueryDigest(2)),
				State: "issued", IssuedAtMicros: expiredIssued.UnixMicro(), ExpiresAtMicros: expiredExpires.UnixMicro(),
			},
			{
				Found: true, Live: true, OperatorHandleReserved: true,
				ID: userInvite.ID, Digest: string(registrationInviteQueryDigest(3)), InviterUserID: inviter.ID,
				State:          "issued",
				IssuedAtMicros: userInvite.IssuedAt.Time.UnixMicro(), ExpiresAtMicros: userInvite.ExpiresAt.Time.UnixMicro(),
			},
			{
				Found: false, Live: false, OperatorHandleReserved: true,
				ID: 0, Digest: string(make([]byte, 64)), State: "expired",
			},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("digest lookups = %+v, want %+v", got, want)
		}
		return got
	}

	check(postgres, "+15550303")
	check(sqliteStore, "+15550304")
}

// TestRevokeUserRegistrationInviteMatchesPostgres revokes through the plain
// querier, as the invite service does. It revokes a live invite, repeats the
// call, and tries a live invite owned by another inviter, a naturally expired
// invite, and a missing id. Only the first call affects a row in either
// dialect, and the revoked state is visible to the lookup.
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
			row, err := s.q.InsertUserRegistrationInvite(ctx, db.InsertUserRegistrationInviteParams{
				InviterUserID: &inviterID,
				SecretDigest:  registrationInviteQueryDigest(digest),
				LifetimeUs:    lifetimeUs,
			})
			if err != nil {
				t.Fatalf("insert user invite: %v", err)
			}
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
			count, err := s.q.RevokeUserRegistrationInvite(ctx, db.RevokeUserRegistrationInviteParams{
				ID: call.id, InviterUserID: call.inviter,
			})
			if err != nil {
				t.Fatalf("revoke invite %d: %v", call.id, err)
			}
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
