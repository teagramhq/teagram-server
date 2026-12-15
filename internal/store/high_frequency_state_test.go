//nolint:testpackage // Tests SQLite's private state actor and writer queue directly.
package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

func TestSQLiteHighFrequencyStateAvoidsPerEventWritesAndSurvivesClose(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "high-frequency-state.db")
	s, err := Open(ctx, "sqlite:"+path, pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			if err := s.Close(); err != nil {
				t.Errorf("close SQLite store: %v", err)
			}
		}
	})

	const clients = 50
	users := make([]User, clients)
	ids := make([]int64, clients)
	for i := range users {
		users[i], err = s.CreateUser(ctx, "+1555127"+formatTestUserNumber(i))
		if err != nil {
			t.Fatalf("create user %d: %v", i, err)
		}
		ids[i] = users[i].ID
	}

	var queuedWrites atomic.Int64
	eventCtx := sqlite.WithWriteQueueObserver(ctx, func() { queuedWrites.Add(1) })
	for _, user := range users {
		if err := s.SetUserStatus(eventCtx, user.ID, true); err != nil {
			t.Fatalf("set user %d online: %v", user.ID, err)
		}
	}
	limit := RateLimitConfig{Limit: 20, Window: time.Minute}
	for range limit.Limit {
		if result, err := s.CheckRateLimitCost(eventCtx, users[0].ID, TypingRateLimitSurface, limit, 1); err != nil || result != nil {
			t.Fatalf("charge typing counter: result=%+v err=%v", result, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got := queuedWrites.Load(); got != 0 {
		t.Fatalf("high-frequency events queued %d writer transactions, want 0 before flush", got)
	}

	readUsers, err := s.UsersByID(ctx, ids)
	if err != nil {
		t.Fatalf("read users before flush: %v", err)
	}
	for _, id := range ids {
		user, ok := readUsers[id]
		if !ok || !user.IsOnline || user.LastSeenAt == nil {
			t.Fatalf("user %d before flush = %+v, present=%t; want online with last-seen time", id, user, ok)
		}
	}
	storedUser, err := s.q.UserByID(ctx, ids[0])
	if err != nil {
		t.Fatalf("read stored status before flush: %v", err)
	}
	if storedUser.IsOnline {
		t.Fatal("online status reached SQLite before the flush")
	}
	if _, err := s.q.GetRateLimitState(ctx, db.GetRateLimitStateParams{
		SubjectID: users[0].ID,
		Surface:   TypingRateLimitSurface,
	}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("stored typing rate limit before flush error = %v, want no row", err)
	}
	if result, err := s.CheckRateLimitBudgetCost(ctx, users[0].ID, TypingRateLimitSurface, limit, 1); err != nil || result == nil {
		t.Fatalf("typing budget before flush = %+v err=%v, want exhausted in-memory counter", result, err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("close SQLite store: %v", err)
	}
	closed = true

	reopened, err := Open(ctx, "sqlite:"+path, pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("reopen SQLite store: %v", err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("close reopened SQLite store: %v", err)
		}
	}()

	for _, id := range ids {
		user, ok, err := reopened.UserByID(ctx, id)
		if err != nil || !ok || !user.IsOnline || user.LastSeenAt == nil {
			t.Fatalf("user %d after close = %+v, present=%t err=%v; want persisted online status", id, user, ok, err)
		}
	}
	if result, err := reopened.CheckRateLimitBudgetCost(ctx, users[0].ID, TypingRateLimitSurface, limit, 1); err != nil || result == nil {
		t.Fatalf("typing budget after close = %+v err=%v, want exhausted persisted counter", result, err)
	}
}

func TestHighFrequencyCallReturnsWhenContextExpiresWaitingForActor(t *testing.T) {
	requests := make(chan highFrequencyCall, 1)
	done := make(chan struct{})
	defer close(done)
	state := &highFrequencyState{requests: requests, done: done}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := state.call(ctx, &setHighFrequencyStatusRequest{})
		result <- err
	}()

	call := <-requests
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("call error = %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("call did not return after its context was canceled")
	}

	call.result <- highFrequencyResponse{}
}

func TestSQLiteHighFrequencyStatusSnapshotIsCopiedBeforeHydration(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "status-snapshot.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()

	user, err := s.CreateUser(ctx, "+15551279997")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	before := s.userStatusSnapshot()
	if err := s.SetUserStatus(ctx, user.ID, true); err != nil {
		t.Fatalf("set online: %v", err)
	}
	if _, ok := before[user.ID]; ok {
		t.Fatal("status update changed an already captured status snapshot")
	}
	snapshot := s.userStatusSnapshot()
	status, ok := snapshot[user.ID]
	if !ok || !status.online {
		t.Fatalf("captured statuses = %+v, want pending online status", snapshot)
	}
	updated, ok, err := s.UserByID(ctx, user.ID)
	if err != nil || !ok || !updated.IsOnline || updated.LastSeenAt == nil {
		t.Fatalf("user after status update = %+v, present=%t err=%v; want latest online status", updated, ok, err)
	}
	if !updated.LastSeenAt.Equal(status.lastSeen) {
		t.Fatalf("last-seen timestamp = %v, want captured value %v", updated.LastSeenAt, status.lastSeen)
	}
}

func TestSQLiteHighFrequencyStatusSnapshotSurvivesFlushBetweenReadAndHydration(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "status-snapshot-race.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()

	user, err := s.CreateUser(ctx, "+15551279994")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := s.SetUserStatus(ctx, user.ID, true); err != nil {
		t.Fatalf("set online: %v", err)
	}
	expectedStatus := s.userStatusSnapshot()[user.ID]
	var flushErr error
	s.userFromDBHook = func() {
		s.userFromDBHook = nil
		flushErr = s.highFrequencyState.flush(ctx)
	}

	got, ok, err := s.UserByID(ctx, user.ID)
	if err != nil || !ok {
		t.Fatalf("user lookup: user=%+v present=%t err=%v", got, ok, err)
	}
	if flushErr != nil {
		t.Fatalf("flush between database read and hydration: %v", flushErr)
	}
	if !got.IsOnline {
		t.Fatalf("user status after concurrent flush = %+v, want online status from captured overlay", got)
	}
	if got.LastSeenAt == nil || !got.LastSeenAt.Equal(expectedStatus.lastSeen) {
		t.Fatalf("last-seen timestamp after concurrent flush = %v, want captured timestamp %v", got.LastSeenAt, expectedStatus.lastSeen)
	}
}

func TestHighFrequencyStatusOverlayCoversUserHydrationPaths(t *testing.T) {
	ctx := context.Background()
	// Several hydration queries lack SQLite adapters. PostgreSQL covers every
	// hydration path; SQLite runs the subset its adapter supports.
	s, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if s.highFrequencyState == nil {
		s.highFrequencyState = newHighFrequencyState(s, time.Hour)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()

	owner, err := s.CreateUser(ctx, "+15551279993")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	target, err := s.CreateUser(ctx, "+15551279992")
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	firstName, lastName := "Presence", "Target"
	if err := s.UpdateProfile(ctx, target.ID, &firstName, &lastName); err != nil {
		t.Fatalf("set target profile: %v", err)
	}
	if err := s.ClaimUsername(ctx, target.ID, "presence_target"); err != nil {
		t.Fatalf("claim target username: %v", err)
	}
	if _, err := s.q.InsertContact(ctx, db.InsertContactParams{OwnerID: owner.ID, ContactID: target.ID}); err != nil {
		t.Fatalf("insert target contact fixture: %v", err)
	}
	directMessage, senderPts, recipientPts, duplicate, err := s.SendMessage(ctx, owner.ID, target.ID, "direct", 101, 0, 0)
	if err != nil {
		t.Fatalf("send direct message: %v", err)
	}
	if duplicate || senderPts == 0 || recipientPts == 0 {
		t.Fatalf("send direct message result: sender pts=%d recipient pts=%d duplicate=%t", senderPts, recipientPts, duplicate)
	}
	chat, err := s.CreateChat(ctx, owner.ID, "status chat", []int64{target.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	if err := s.q.InsertMessage(ctx, db.InsertMessageParams{
		OwnerID: owner.ID, LocalID: 999, PeerType: int16(PeerTypeChat), PeerID: chat.ID,
		FromID: target.ID, Message: "group", FanoutID: 1,
	}); err != nil {
		t.Fatalf("insert chat history fixture: %v", err)
	}
	if _, err := s.ToggleDialogPin(ctx, owner.ID, DialogPinPeer{PeerType: PeerTypeUser, PeerID: target.ID}, true, time.Now()); err != nil {
		t.Fatalf("pin target dialog: %v", err)
	}
	if err := s.SetUserStatus(ctx, target.ID, true); err != nil {
		t.Fatalf("set target online: %v", err)
	}
	expectedStatus := s.userStatusSnapshot()[target.ID]

	findUsers := func(users []User) (User, error) {
		for _, user := range users {
			if user.ID == target.ID {
				return user, nil
			}
		}
		return User{}, fmt.Errorf("user %d was not hydrated", target.ID)
	}
	findChannelHistoryUser := func(users []ChannelHistoryUser) (User, error) {
		for _, result := range users {
			if result.User.ID == target.ID {
				return result.User, nil
			}
		}
		return User{}, fmt.Errorf("user %d was not hydrated", target.ID)
	}

	tests := []struct {
		name            string
		sqliteSupported bool
		read            func() (User, error)
	}{
		{name: "CreateUser", sqliteSupported: true, read: func() (User, error) {
			user, err := s.CreateUser(ctx, target.Phone)
			return user, err
		}},
		{name: "UserByID", sqliteSupported: true, read: func() (User, error) {
			user, ok, err := s.UserByID(ctx, target.ID)
			if err != nil {
				return User{}, err
			}
			if !ok {
				return User{}, fmt.Errorf("user %d was not found", target.ID)
			}
			return user, nil
		}},
		{name: "UsersByID", sqliteSupported: true, read: func() (User, error) {
			users, err := s.UsersByID(ctx, []int64{target.ID})
			if err != nil {
				return User{}, err
			}
			user, ok := users[target.ID]
			if !ok {
				return User{}, fmt.Errorf("user %d was not found", target.ID)
			}
			return user, nil
		}},
		{name: "UserByPhone", sqliteSupported: true, read: func() (User, error) {
			user, ok, err := s.UserByPhone(ctx, target.Phone)
			if err != nil {
				return User{}, err
			}
			if !ok {
				return User{}, fmt.Errorf("user %d was not found", target.ID)
			}
			return user, nil
		}},
		{name: "SearchContacts", sqliteSupported: true, read: func() (User, error) {
			users, err := s.SearchContacts(ctx, owner.ID, "Presence", 10)
			if err != nil {
				return User{}, err
			}
			return findUsers(users)
		}},
		{name: "ContactsWithUsers", read: func() (User, error) {
			contacts, _, err := s.ContactsWithUsers(ctx, owner.ID)
			if err != nil {
				return User{}, err
			}
			users := make([]User, len(contacts))
			for i, contact := range contacts {
				users[i] = contact.User
			}
			return findUsers(users)
		}},
		{name: "UsernameByHandle", sqliteSupported: true, read: func() (User, error) {
			resolution, ok, err := s.UsernameByHandle(ctx, "presence_target")
			if err != nil {
				return User{}, err
			}
			if !ok {
				return User{}, errors.New("username presence_target was not found")
			}
			return resolution.User, nil
		}},
		{name: "PeerSettingsForViewer", sqliteSupported: true, read: func() (User, error) {
			snapshot, ok, err := s.PeerSettingsForViewer(ctx, owner.ID, PeerDialogKey{PeerType: PeerTypeUser, PeerID: target.ID})
			if err != nil {
				return User{}, err
			}
			if !ok {
				return User{}, fmt.Errorf("peer %d was not found", target.ID)
			}
			return snapshot.User, nil
		}},
		{name: "PeerDialogsSnapshot", read: func() (User, error) {
			snapshot, err := s.PeerDialogsSnapshot(ctx, owner.ID, []PeerDialogKey{{PeerType: PeerTypeUser, PeerID: target.ID}})
			if err != nil {
				return User{}, err
			}
			user, ok := snapshot.Users[target.ID]
			if !ok {
				return User{}, fmt.Errorf("user %d was not hydrated", target.ID)
			}
			return user, nil
		}},
		{name: "DialogPinsPeerSnapshot", read: func() (User, error) {
			snapshot, err := s.DialogPinsPeerSnapshot(ctx, owner.ID, time.Now())
			if err != nil {
				return User{}, err
			}
			user, ok := snapshot.PeerDialogs.Users[target.ID]
			if !ok {
				return User{}, fmt.Errorf("user %d was not hydrated", target.ID)
			}
			return user, nil
		}},
		{name: "MessagesForLookupSnapshot", read: func() (User, error) {
			snapshot, err := s.MessagesForLookupSnapshot(ctx, owner.ID, []MessageLookup{{ID: directMessage.LocalID}})
			if err != nil {
				return User{}, err
			}
			user, ok := snapshot.Users[target.ID]
			if !ok {
				return User{}, fmt.Errorf("user %d was not hydrated", target.ID)
			}
			return user, nil
		}},
		{name: "ChatHistoryForMemberSnapshot", read: func() (User, error) {
			snapshot, err := s.ChatHistoryForMemberSnapshot(ctx, owner.ID, chat.ID, 0, 0, 0, 20)
			if err != nil {
				return User{}, err
			}
			user, ok := snapshot.Users[target.ID]
			if !ok {
				return User{}, fmt.Errorf("user %d was not hydrated", target.ID)
			}
			return user, nil
		}},
		{name: "ChatInfoForMemberSnapshot", read: func() (User, error) {
			snapshot, err := s.ChatInfoForMemberSnapshot(ctx, owner.ID, []int64{chat.ID})
			if err != nil {
				return User{}, err
			}
			user, ok := snapshot.Users[target.ID]
			if !ok {
				return User{}, fmt.Errorf("user %d was not hydrated", target.ID)
			}
			return user, nil
		}},
		{name: "ChannelHistoryUsersForViewer", read: func() (User, error) {
			users, err := s.ChannelHistoryUsersForViewer(ctx, owner.ID, []int64{target.ID})
			if err != nil {
				return User{}, err
			}
			return findChannelHistoryUser(users)
		}},
	}
	sqlite := os.Getenv("TG_DIALECT") == "sqlite"
	for _, test := range tests {
		if sqlite && !test.sqliteSupported {
			continue
		}
		t.Run(test.name, func(t *testing.T) {
			user, err := test.read()
			if err != nil {
				t.Fatalf("read hydrated user: %v", err)
			}
			if !user.IsOnline || user.LastSeenAt == nil || !user.LastSeenAt.Equal(expectedStatus.lastSeen) {
				t.Fatalf("hydrated user = %+v, want pending online status with last-seen timestamp %v", user, expectedStatus.lastSeen)
			}
		})
	}
}

func TestSQLiteHighFrequencyTickerRetainsStateAfterFailure(t *testing.T) {
	ctx := context.Background()
	interval := 25 * time.Millisecond
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "failed-high-frequency-flush.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(interval))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()

	first, err := s.CreateUser(ctx, "+15551279996")
	if err != nil {
		t.Fatalf("create first user: %v", err)
	}
	second, err := s.CreateUser(ctx, "+15551279995")
	if err != nil {
		t.Fatalf("create second user: %v", err)
	}
	logErrors := make(chan string, 1)
	s.log = slog.New(highFrequencyErrorHandler{errors: logErrors})
	if _, err := s.pool.Exec(ctx, `CREATE TRIGGER reject_status_flush BEFORE UPDATE ON users BEGIN SELECT RAISE(ABORT, 'reject status flush'); END`); err != nil {
		t.Fatalf("install flush failure trigger: %v", err)
	}
	if err := s.SetUserStatus(ctx, first.ID, true); err != nil {
		t.Fatalf("set first user online: %v", err)
	}
	writeReturnedAt := time.Now()
	select {
	case message := <-logErrors:
		if message != "flush SQLite high-frequency state" {
			t.Fatalf("ticker error log = %q, want flush failure", message)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ticker did not report the rejected flush")
	}
	if wait := time.Until(writeReturnedAt.Add(interval)); wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		<-timer.C
	}
	if err := s.SetUserStatus(ctx, second.ID, true); err == nil {
		t.Fatal("accepted a status write while the rejected batch could not persist")
	}
	if _, err := s.pool.Exec(ctx, `DROP TRIGGER reject_status_flush`); err != nil {
		t.Fatalf("remove flush failure trigger: %v", err)
	}
	if err := s.SetUserStatus(ctx, second.ID, true); err != nil {
		t.Fatalf("retry pending flush after removing trigger: %v", err)
	}
	stored, err := s.q.UserByID(ctx, first.ID)
	if err != nil {
		t.Fatalf("read persisted first status after retry: %v", err)
	}
	if !stored.IsOnline {
		t.Fatal("retry did not persist the original status before accepting the next update")
	}
}

func TestSQLiteHighFrequencyCloseReturnsFinalFlushFailure(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "failed-close-high-frequency.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			if err := s.Close(); err != nil {
				t.Errorf("close SQLite store: %v", err)
			}
		}
	})

	user, err := s.CreateUser(ctx, "+15551279994")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := s.SetUserStatus(ctx, user.ID, true); err != nil {
		t.Fatalf("set online: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `CREATE TRIGGER reject_status_flush BEFORE UPDATE ON users BEGIN SELECT RAISE(ABORT, 'reject status flush'); END`); err != nil {
		t.Fatalf("install flush failure trigger: %v", err)
	}

	err = s.Close()
	closed = true
	if err == nil || !strings.Contains(err.Error(), "reject status flush") {
		t.Fatalf("close error = %v, want rejected final flush", err)
	}
}

func TestSQLiteTypingRateLimitResetsExpiredWindow(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "typing-window-reset.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()

	base := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	now := base
	s.now = func() time.Time { return now }
	cases := []struct {
		name             string
		denialOffset     time.Duration
		pastExpiryOffset time.Duration
		wantWait         time.Duration
	}{
		{name: "fractional remainder rounds up", denialOffset: 250 * time.Millisecond, pastExpiryOffset: 100 * time.Millisecond, wantWait: 10 * time.Second},
		{name: "subsecond remainder rounds up", denialOffset: 1250 * time.Millisecond, pastExpiryOffset: 250 * time.Millisecond, wantWait: 9 * time.Second},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			user, err := s.CreateUser(ctx, "+1555127999"+formatTestUserNumber(i))
			if err != nil {
				t.Fatalf("create user: %v", err)
			}
			cfg := RateLimitConfig{Limit: 1, Window: 10 * time.Second}
			now = base
			if result, err := s.CheckRateLimitCost(ctx, user.ID, TypingRateLimitSurface, cfg, 1); err != nil || result != nil {
				t.Fatalf("initial charge: result=%+v err=%v", result, err)
			}

			now = base.Add(tc.denialOffset)
			result, err := s.CheckRateLimitCost(ctx, user.ID, TypingRateLimitSurface, cfg, 1)
			if err != nil || result == nil || result.Wait != tc.wantWait || result.Wait%time.Second != 0 {
				t.Fatalf("denial at limit = %+v err=%v, want whole-second wait %s", result, err, tc.wantWait)
			}

			now = base.Add(cfg.Window + tc.pastExpiryOffset)
			if result, err := s.CheckRateLimitCost(ctx, user.ID, TypingRateLimitSurface, cfg, 1); err != nil || result != nil {
				t.Fatalf("charge after expiry: result=%+v err=%v, want reset allowance", result, err)
			}
			result, err = s.CheckRateLimitCost(ctx, user.ID, TypingRateLimitSurface, cfg, 1)
			if err != nil || result == nil || result.Wait != cfg.Window || result.Wait%time.Second != 0 {
				t.Fatalf("second charge after expiry = %+v err=%v, want count 1 and wait %s", result, err, cfg.Window)
			}
		})
	}
}

type highFrequencyErrorHandler struct {
	errors chan<- string
}

func (handler highFrequencyErrorHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelError
}

func (handler highFrequencyErrorHandler) Handle(_ context.Context, record slog.Record) error {
	select {
	case handler.errors <- record.Message:
	default:
	}
	return nil
}

func (handler highFrequencyErrorHandler) WithAttrs([]slog.Attr) slog.Handler { return handler }

func (handler highFrequencyErrorHandler) WithGroup(string) slog.Handler { return handler }

func TestSQLiteHighFrequencyFlushBatchesStateInOneTransaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "batched-high-frequency-state.db"), pgtest.EncKey(), WithoutBlobStore(), WithSQLiteHighFrequencyFlushInterval(time.Hour))
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()

	user, err := s.CreateUser(ctx, "+15551279998")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := s.SetUserStatus(ctx, user.ID, true); err != nil {
		t.Fatalf("set online: %v", err)
	}
	limit := RateLimitConfig{Limit: 20, Window: time.Minute}
	if result, err := s.CheckRateLimitCost(ctx, user.ID, TypingRateLimitSurface, limit, 1); err != nil || result != nil {
		t.Fatalf("charge typing counter: result=%+v err=%v", result, err)
	}

	var queuedWrites atomic.Int64
	flushCtx := sqlite.WithWriteQueueObserver(ctx, func() { queuedWrites.Add(1) })
	if err := s.highFrequencyState.flush(flushCtx); err != nil {
		t.Fatalf("flush high-frequency state: %v", err)
	}
	if got := queuedWrites.Load(); got != 1 {
		t.Fatalf("flush queued %d writer transactions, want one for both states", got)
	}
}

func TestSQLiteHighFrequencyStateFlushesPeriodically(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "periodic-high-frequency-state.db")
	s, err := Open(ctx, "sqlite:"+path, pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	}()

	user, err := s.CreateUser(ctx, "+15551279999")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := s.SetUserStatus(ctx, user.ID, true); err != nil {
		t.Fatalf("set online: %v", err)
	}
	limit := RateLimitConfig{Limit: 20, Window: time.Minute}
	if result, err := s.CheckRateLimitCost(ctx, user.ID, TypingRateLimitSurface, limit, 1); err != nil || result != nil {
		t.Fatalf("charge typing counter: result=%+v err=%v", result, err)
	}

	deadline := time.NewTimer(3 * DefaultSQLiteHighFrequencyFlushInterval)
	defer deadline.Stop()
	probe := time.NewTicker(10 * time.Millisecond)
	defer probe.Stop()
	for {
		storedUser, userErr := s.q.UserByID(ctx, user.ID)
		counter, counterErr := s.q.GetRateLimitState(ctx, db.GetRateLimitStateParams{
			SubjectID: user.ID,
			Surface:   TypingRateLimitSurface,
		})
		if userErr != nil {
			t.Fatalf("read stored status: %v", userErr)
		}
		if counterErr != nil && !errors.Is(counterErr, pgx.ErrNoRows) {
			t.Fatalf("read stored typing counter: %v", counterErr)
		}
		if storedUser.IsOnline && counterErr == nil && counter.TokenCount == 1 {
			return
		}
		select {
		case <-probe.C:
		case <-deadline.C:
			t.Fatalf("periodic flush did not persist status and typing counter; status=%t counter=%+v err=%v", storedUser.IsOnline, counter, counterErr)
		}
	}
}

func formatTestUserNumber(n int) string {
	return fmt.Sprintf("%04d", n)
}
