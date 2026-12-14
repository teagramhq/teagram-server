package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
)

// TestConsumeInviteRefusesReplayOnEveryDialect verifies and consumes one
// operator invite, then consumes it again in a new transaction. The second
// consume must return ErrInviteInvalid, and verify must refuse the spent
// invite. A one-microsecond invite that has expired must fail verify and
// consume in both dialects. Both dialects run on the lane's DSN.
func TestConsumeInviteRefusesReplayOnEveryDialect(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	consume := func(handle, secret string) error {
		t.Helper()
		tx, err := s.begin(ctx)
		if err != nil {
			t.Fatalf("begin consume transaction: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
		if err := s.ConsumeInvite(ctx, tx, handle, secret); err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit consume transaction: %v", err)
		}
		return nil
	}

	invite, secret, err := s.IssueInvite(ctx, "replay-handle")
	if err != nil {
		t.Fatalf("issue invite: %v", err)
	}
	if err := s.VerifyInvite(ctx, invite.Handle, secret); err != nil {
		t.Fatalf("verify live invite: %v", err)
	}
	if err := consume(invite.Handle, secret); err != nil {
		t.Fatalf("first consume: %v", err)
	}
	if err := consume(invite.Handle, secret); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("replayed consume: err = %v, want ErrInviteInvalid", err)
	}
	if err := s.VerifyInvite(ctx, invite.Handle, secret); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("verify consumed invite: err = %v, want ErrInviteInvalid", err)
	}

	// The smallest lifetime IssueInvite accepts is one microsecond, so the
	// invite is past its expiry by the time the test checks it.
	expired, expiredSecret, err := s.IssueInvite(ctx, "expired-handle", time.Microsecond)
	if err != nil {
		t.Fatalf("issue expiring invite: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := s.VerifyInvite(ctx, expired.Handle, expiredSecret); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("verify expired invite: err = %v, want ErrInviteInvalid", err)
	}
	if err := consume(expired.Handle, expiredSecret); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("consume expired invite: err = %v, want ErrInviteInvalid", err)
	}
}
