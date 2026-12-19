package e2e_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/jackc/pgx/v5"
)

func TestAuthenticatedRPCUpdatesAccountActivityHourly(t *testing.T) {
	t.Parallel()
	f := newHelpPollingFixture(t)

	const phone = "+15551234572"
	seedUsernameUsers(t, f.ctx, f.store, phone)
	codeAuthenticator := auth.CodeAuthenticatorFunc(func(ctx context.Context, _ *tg.AuthSentCode) (string, error) {
		return f.codes.wait(ctx)
	})
	flow := auth.NewFlow(
		auth.Constant(smokeUsernameForPhone(phone), smokeUsernamePassword, codeAuthenticator),
		auth.SendCodeOptions{},
	)

	db, err := pgx.Connect(f.ctx, f.dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(f.ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	user, ok, err := usernameUserByIdentity(f.ctx, f.store, phone)
	if err != nil {
		t.Fatalf("lookup seeded account: %v", err)
	}
	if !ok {
		t.Fatalf("seeded account %q was not found", phone)
	}
	if _, err := db.Exec(f.ctx,
		`UPDATE users SET last_activity_at = now() - interval '2 hours' WHERE id = $1`, user.ID,
	); err != nil {
		t.Fatalf("make seeded activity stale: %v", err)
	}

	client := f.newClient(&session.StorageMemory{})
	if err := client.Run(f.ctx, func(ctx context.Context) error {
		if err := client.Auth().IfNecessary(ctx, flow); err != nil {
			return fmt.Errorf("sign in: %w", err)
		}

		if _, err := client.API().HelpGetConfig(ctx); err != nil {
			return fmt.Errorf("help.getConfig: %w", err)
		}
		var firstActivity, databaseNow time.Time
		if err := db.QueryRow(ctx,
			`SELECT last_activity_at, now() FROM users WHERE id = $1`, user.ID,
		).Scan(&firstActivity, &databaseNow); err != nil {
			return fmt.Errorf("read activity after help.getConfig: %w", err)
		}
		if delta := databaseNow.Sub(firstActivity); delta < 0 || delta > time.Second {
			return fmt.Errorf("last activity is %s from database time after help.getConfig, want within one second", delta)
		}

		if _, err := client.API().HelpGetConfig(ctx); err != nil {
			return fmt.Errorf("second help.getConfig: %w", err)
		}
		var secondActivity time.Time
		if err := db.QueryRow(ctx,
			`SELECT last_activity_at FROM users WHERE id = $1`, user.ID,
		).Scan(&secondActivity); err != nil {
			return fmt.Errorf("read activity after second help.getConfig: %w", err)
		}
		if !secondActivity.Equal(firstActivity) {
			return fmt.Errorf("last activity changed from %s to %s on a call within one hour", firstActivity, secondActivity)
		}
		return nil
	}); err != nil {
		t.Fatalf("authenticated help.getConfig calls: %v", err)
	}
}
