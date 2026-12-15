package store

import (
	"context"
	"errors"
	"testing"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

// openInviteInternalStore opens the store on the lane's DSN, so the same test
// runs against PostgreSQL or SQLite depending on TG_DIALECT.
func openInviteInternalStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return s
}

// readInviteForTest reads the stored row for a presented secret through the
// same locked lookup the redemption path uses, inside a transaction.
func readInviteForTest(ctx context.Context, t *testing.T, s *Store, handle, secret string) db.RegistrationInviteBySecretDigestForUpdateRow {
	t.Helper()
	tx, err := s.begin(ctx)
	if err != nil {
		t.Fatalf("begin read transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // read-only transaction
	row, err := s.registrationInviteBySecretDigestForUpdate(ctx, tx, handle, secret)
	if err != nil {
		t.Fatalf("read invite: %v", err)
	}
	return row
}

// TestConsumeUserInviteRequiresQuotaAndInviteListenerAndRecordsRedeemer runs on
// every dialect. A user invite is refused when quota is disabled or the invite
// listener is not in invite mode, refused for an operator-reserved handle, and
// consumed only with both gates open, recording the redeemer.
func TestConsumeUserInviteRequiresQuotaAndInviteListenerAndRecordsRedeemer(t *testing.T) {
	t.Parallel()
	s := openInviteInternalStore(t)
	ctx := context.Background()
	inviter, err := s.CreateUser(ctx, "+1555"+pgtest.RandomHex())
	if err != nil {
		t.Fatalf("create inviter: %v", err)
	}
	redeemer, err := s.CreateUser(ctx, "+1555"+pgtest.RandomHex())
	if err != nil {
		t.Fatalf("create redeemer: %v", err)
	}
	_, secret, err := s.IssueUserInvite(ctx, inviter.ID)
	if err != nil {
		t.Fatalf("issue user invite: %v", err)
	}

	for _, tc := range []struct {
		name    string
		quota   int
		allowed bool
	}{
		{name: "quota disabled", quota: 0, allowed: true},
		{name: "listener not in invite mode", quota: 5, allowed: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := s.begin(ctx)
			if err != nil {
				t.Fatalf("begin transaction: %v", err)
			}
			err = s.ConsumeInviteForUser(ctx, tx, "alice", secret, redeemer.ID, tc.quota, tc.allowed)
			if !errors.Is(err, ErrInviteInvalid) {
				if rollbackErr := tx.Rollback(ctx); rollbackErr != nil {
					t.Errorf("rollback refused consume: %v", rollbackErr)
				}
				t.Fatalf("consume with quota=%d allowed=%v: err = %v, want ErrInviteInvalid", tc.quota, tc.allowed, err)
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatalf("rollback refused consume: %v", err)
			}
		})
	}
	if err := s.VerifyInvite(ctx, "alice", secret); err != nil {
		t.Fatalf("verify after disabled attempts: %v", err)
	}

	reserved, _, err := s.IssueInvite(ctx, "reserved-user-invite")
	if err != nil {
		t.Fatalf("issue operator handle invite: %v", err)
	}
	reservedUserInvite, reservedSecret, err := s.IssueUserInvite(ctx, inviter.ID)
	if err != nil {
		t.Fatalf("issue reserved user invite: %v", err)
	}
	tx, err := s.begin(ctx)
	if err != nil {
		t.Fatalf("begin reserved consume: %v", err)
	}
	if err := s.ConsumeInviteForUser(ctx, tx, reserved.Handle, reservedSecret, redeemer.ID, 5, true); !errors.Is(err, ErrInviteInvalid) {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil {
			t.Errorf("rollback refused reserved consume: %v", rollbackErr)
		}
		t.Fatalf("consume user invite for operator-reserved handle: err = %v, want ErrInviteInvalid", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback reserved consume: %v", err)
	}
	if err := s.VerifyInvite(ctx, reserved.Handle, reservedSecret); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("verify user invite for operator-reserved handle: err = %v, want ErrInviteInvalid", err)
	}
	if err := s.VerifyInvite(ctx, "alice", secret); err != nil {
		t.Fatalf("verify primary invite before success: %v", err)
	}

	tx, err = s.begin(ctx)
	if err != nil {
		t.Fatalf("begin successful consume: %v", err)
	}
	if err := s.ConsumeInviteForUser(ctx, tx, "alice", secret, redeemer.ID, 5, true); err != nil {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil {
			t.Errorf("rollback failed user consume: %v", rollbackErr)
		}
		t.Fatalf("consume enabled user invite: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit enabled user invite: %v", err)
	}
	stored := readInviteForTest(ctx, t, s, "alice", secret)
	if stored.ConsumedByUserID == nil || *stored.ConsumedByUserID != redeemer.ID || stored.State != string(InviteConsumed) {
		t.Fatalf("consumed invite redeemer=%v state=%q, want %d/consumed", stored.ConsumedByUserID, stored.State, redeemer.ID)
	}
	if err := s.VerifyInvite(ctx, "alice", secret); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("verify after consume: err = %v, want ErrInviteInvalid", err)
	}
	if listed, err := s.ListInvites(ctx); err != nil {
		t.Fatalf("list after user consumes: %v", err)
	} else if len(listed) != 3 || listed[2].ID != reservedUserInvite.ID || listed[2].InviterUserID == nil {
		t.Errorf("listed invites after consume = %#v, wanted all three rows with inviter on user rows", listed)
	}
}

// TestCreateUserInviteWeeklyQuotaCountsRevokedInvitesOnEveryDialect fills the
// weekly quota, revokes one invite, and requires the next create to be refused.
// A revoked invite still counts toward the quota, so the refusal must hold.
func TestCreateUserInviteWeeklyQuotaCountsRevokedInvitesOnEveryDialect(t *testing.T) {
	t.Parallel()
	s := openInviteInternalStore(t)
	ctx := context.Background()
	inviter, err := s.CreateUser(ctx, "+1555"+pgtest.RandomHex())
	if err != nil {
		t.Fatalf("create inviter: %v", err)
	}

	const quota = 2
	first, _, err := s.CreateUserInvite(ctx, inviter.ID, quota, 0)
	if err != nil {
		t.Fatalf("create first invite: %v", err)
	}
	if _, _, err := s.CreateUserInvite(ctx, inviter.ID, quota, 0); err != nil {
		t.Fatalf("create second invite: %v", err)
	}
	if err := s.RevokeUserInvite(ctx, inviter.ID, first.ID); err != nil {
		t.Fatalf("revoke first invite: %v", err)
	}
	if _, _, err := s.CreateUserInvite(ctx, inviter.ID, quota, 0); !errors.Is(err, ErrUserInviteQuotaReached) {
		t.Fatalf("create past quota after revoke: err = %v, want ErrUserInviteQuotaReached", err)
	}
}
