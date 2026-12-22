package store

import (
	"cmp"
	"context"
	"database/sql"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
)

func TestUnbindReturnsPreUpdateBindings(t *testing.T) {
	t.Parallel()
	s := openRetentionCutoffTestStore(t)
	ctx := t.Context()
	owner, err := s.CreateUser(ctx, "+15551100501")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateUser(ctx, "+15551100502")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []struct {
		id, user int64
		pending  bool
	}{
		{1, owner.ID, false}, {2, owner.ID, false}, {3, owner.ID, false}, {4, owner.ID, true}, {5, other.ID, false}, {6, other.ID, true},
	} {
		if err := s.SaveAuthKey(ctx, key.id, []byte("key")); err != nil {
			t.Fatal(err)
		}
		if key.pending {
			err = s.SetPendingUser(ctx, key.id, key.user)
		} else {
			err = s.BindAuthKeyUser(ctx, key.id, key.user)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil {
			t.Error(err)
		}
	}()
	q := s.queriesForDBTX(tx)
	arg := db.UnbindOtherAuthKeysForOwnerParams{CallerID: 1, OwnerID: &owner.ID}
	rows, err := q.UnbindOtherAuthKeysForOwner(ctx, arg)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(rows, func(a, b db.UnbindOtherAuthKeysForOwnerRow) int { return cmp.Compare(a.ID, b.ID) })
	if len(rows) != 3 || rows[0].ID != 2 || rows[1].ID != 3 || rows[2].ID != 4 || rows[2].UserID != nil {
		t.Fatalf("unbound keys = %+v, want bound 2 and 3, pending 4", rows)
	}
	for _, row := range rows[:2] {
		if row.UserID == nil || *row.UserID != owner.ID {
			t.Fatalf("key %d missing previous owner %d", row.ID, owner.ID)
		}
	}
	if again, err := q.UnbindOtherAuthKeysForOwner(ctx, arg); err != nil || len(again) != 0 {
		t.Fatalf("repeat reset = %+v: %v", again, err)
	}
}

// Freeze the clock for the generated SQLite insert and prune statements,
// matching the transaction clock installed by beginRetentionCutoffTx.
type sendCodeClock struct {
	dbsqlite.DBTX

	at time.Time
}

func (c sendCodeClock) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return c.DBTX.ExecContext(ctx, strings.ReplaceAll(query, "sqlite_now_unix_micros()", strconv.FormatInt(c.at.UnixMicro(), 10)), args...)
}

func TestSendCodeUsageAtWindowEdge(t *testing.T) {
	t.Parallel()
	s := openRetentionCutoffTestStore(t)
	ctx, tx, q, at := beginRetentionCutoffTx(t, s)
	if sq, ok := tx.(*sqlitePoolTx); ok {
		q = newSQLiteQuerier(dbsqlite.New(sendCodeClock{sq.tx, at}))
	}
	key := netip.MustParsePrefix("2001:db8:78::/64")
	for _, listener := range []RateLimitListener{RateLimitListenerTailnet, RateLimitListenerPublic} {
		public := listener == RateLimitListenerPublic
		for i, phone := range []string{"before", "at", "abc"} {
			arg := db.InsertSendCodeIPPhoneParams{IpKey: key, Phone: phone, Column3: pgtype.Interval{Microseconds: int64(i) - 1, Valid: true}}
			var err error
			if public {
				err = q.InsertPublicSendCodeIPPhone(ctx, db.InsertPublicSendCodeIPPhoneParams(arg))
			} else {
				err = q.InsertSendCodeIPPhone(ctx, arg)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		limit := RateLimitConfig{Limit: 1, Window: time.Hour}
		for _, phone := range []string{"abc", "a_c", "at", "before"} {
			denied, err := chargeSendCodeIPPhone(ctx, q, key, phone, limit, listener)
			if err != nil || (denied != nil) != (phone != "abc") {
				t.Fatalf("listener %d phone %q denied=%v: %v", listener, phone, denied, err)
			}
			arg := db.GetSendCodeIPPhoneUsageParams{IpKey: key, Phone: phone}
			var usage db.GetSendCodeIPPhoneUsageRow
			if public {
				row, readErr := q.GetPublicSendCodeIPPhoneUsage(ctx, db.GetPublicSendCodeIPPhoneUsageParams(arg))
				usage, err = db.GetSendCodeIPPhoneUsageRow(row), readErr
			} else {
				usage, err = q.GetSendCodeIPPhoneUsage(ctx, arg)
			}
			if err != nil || usage.Used != 1 || usage.Counted != (phone == "abc") {
				t.Fatalf("listener %d phone %q usage=%+v: %v", listener, phone, usage, err)
			}
		}
	}
}
