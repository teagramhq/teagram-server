package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

func TestAuthorizationMetadataClearsOnEveryUnbind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t, pgtest.DSN(t))
	owner, err := s.CreateUser(ctx, "+15551296091")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}

	seed := func(id int64) {
		t.Helper()
		if err := s.SaveAuthKey(ctx, id, []byte("auth key")); err != nil {
			t.Fatalf("save auth key %d: %v", id, err)
		}
		if err := s.BindAuthKeyUser(ctx, id, owner.ID); err != nil {
			t.Fatalf("bind auth key %d: %v", id, err)
		}
		if err := store.ExecStoreSQLForTest(ctx, s, `
			UPDATE auth_keys
			SET device_model = 'MacBook Pro', platform = 'tdesktop', system_version = 'macOS 15',
			    api_id = 1, app_version = '6.1', ip = '203.0.113.7'
			WHERE id = $1
		`, id); err != nil {
			t.Fatalf("seed authorization metadata for key %d: %v", id, err)
		}
	}
	assertCleared := func(id int64, wantPending bool) {
		t.Helper()
		var ownerID, pendingUserID *int64
		var deviceModel, platform, systemVersion, appVersion, ip *string
		var apiID *int32
		var pendingStartedAtCleared bool
		rows, err := store.QueryStoreSQLForTest(ctx, s, `
			SELECT user_id, device_model, platform, system_version, api_id, app_version, ip,
			       pending_user_id, pending_started_at IS NULL
			FROM auth_keys WHERE id = $1
		`, id)
		if err != nil {
			t.Fatalf("read unbound key %d metadata: %v", id, err)
		}
		defer rows.Close()
		if !rows.Next() {
			t.Fatalf("unbound key %d was not found", id)
		}
		if err := rows.Scan(&ownerID, &deviceModel, &platform, &systemVersion, &apiID, &appVersion, &ip,
			&pendingUserID, &pendingStartedAtCleared); err != nil {
			t.Fatalf("scan unbound key %d metadata: %v", id, err)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read unbound key %d metadata: %v", id, err)
		}
		pendingCleared := pendingUserID == nil && pendingStartedAtCleared
		pendingExpected := pendingUserID != nil && *pendingUserID == owner.ID && !pendingStartedAtCleared
		if ownerID != nil || (wantPending && !pendingExpected) || (!wantPending && !pendingCleared) ||
			deviceModel != nil || platform != nil || systemVersion != nil || apiID != nil || appVersion != nil || ip != nil {
			t.Fatalf("unbound key %d retained metadata: owner=%v pending_user=%v pending_started_at_cleared=%t device=%v platform=%v system=%v api=%v app=%v ip=%v",
				id, ownerID, pendingUserID, pendingStartedAtCleared, deviceModel, platform, systemVersion, apiID, appVersion, ip)
		}
	}

	type metadataTest struct {
		name             string
		id               int64
		wantPending      bool
		seedPending      bool
		sqliteSkipReason string
		run              func() error
	}
	tests := []metadataTest{
		{
			name:             "logout",
			id:               0x7201,
			sqliteSkipReason: "calls SQLite PENDING query UnbindAuthKeyForLogout",
			run: func() error {
				_, _, err := s.LogOutAuthKey(ctx, 0x7201)
				return err
			},
		},
		{
			name:             "reset other authorizations",
			id:               0x7205,
			sqliteSkipReason: "calls SQLite PENDING query UnbindOtherAuthKeysForOwner",
			run: func() error {
				_, err := resetAuthorizations(t, s, owner.ID, 0x7204)
				return err
			},
		},
		{name: "reset authorization", id: 0x7202, run: func() error {
			_, err := s.ResetAuthorization(ctx, owner.ID, 0x7202)
			return err
		}},
		{name: "stage password login", id: 0x7203, wantPending: true, run: func() error {
			return s.SetPendingUser(ctx, 0x7203, owner.ID)
		}},
		{name: "expiry sweep", id: 0x7206, seedPending: true, run: func() error {
			if err := store.ExecStoreSQLForTest(ctx, s,
				`UPDATE users SET authorization_ttl_days = 7 WHERE id = $1`, owner.ID); err != nil {
				return fmt.Errorf("set short TTL: %w", err)
			}
			if err := store.ExecStoreSQLForTest(ctx, s, `
				UPDATE auth_keys
				SET last_seen_at = $1
				WHERE id = $2
			`, time.Now().UTC().Add(-8*24*time.Hour), int64(0x7206)); err != nil {
				return fmt.Errorf("expire key: %w", err)
			}
			_, err := s.SweepExpiredAuthorizations(ctx, 10)
			return err
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.sqliteSkipReason != "" {
				pgtest.SkipSQLite(t, test.sqliteSkipReason)
			}
			id := test.id
			if test.name == "reset other authorizations" {
				if err := s.SaveAuthKey(ctx, 0x7204, []byte("caller key")); err != nil {
					t.Fatalf("save caller key: %v", err)
				}
				if err := s.BindAuthKeyUser(ctx, 0x7204, owner.ID); err != nil {
					t.Fatalf("bind caller key: %v", err)
				}
			}
			seed(id)
			if test.seedPending {
				if err := store.ExecStoreSQLForTest(ctx, s, `
					UPDATE auth_keys
					SET pending_user_id = $2, pending_started_at = $3
					WHERE id = $1
				`, id, owner.ID, time.Now().UTC()); err != nil {
					t.Fatalf("seed pending user for key %d: %v", id, err)
				}
			}
			if err := test.run(); err != nil {
				t.Fatalf("unbind through %s: %v", test.name, err)
			}
			assertCleared(id, test.wantPending)
		})
	}
}
