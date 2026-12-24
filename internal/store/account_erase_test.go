package store_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/store"
)

// countRows counts the rows matching one predicate. The predicate uses $n
// placeholders, which SQLite spells ?n.
func countRows(t *testing.T, s *store.Store, from string, args ...any) int {
	t.Helper()
	query := "SELECT count(*) FROM " + from
	if store.StoreUsesSQLiteForTest(s) {
		query = strings.ReplaceAll(query, "$", "?")
	}
	var n int
	if err := store.StoreDBTXForTest(s).QueryRow(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", from, err)
	}
	return n
}

func saveKey(t *testing.T, s *store.Store, id int64) {
	t.Helper()
	if err := s.SaveAuthKey(t.Context(), id, make([]byte, 256)); err != nil {
		t.Fatalf("save auth key %d: %v", id, err)
	}
}

func boundKey(t *testing.T, s *store.Store, id, userID int64) {
	t.Helper()
	saveKey(t, s, id)
	if err := s.BindAuthKeyUser(t.Context(), id, userID); err != nil {
		t.Fatalf("bind auth key %d: %v", id, err)
	}
}

func tempKey(t *testing.T, s *store.Store, id int64) {
	t.Helper()
	if err := s.SaveTemporaryAuthKey(t.Context(), id, make([]byte, 256), 3600); err != nil {
		t.Fatalf("save temporary auth key %d: %v", id, err)
	}
}

func bindTempKey(t *testing.T, s *store.Store, id, permanentID int64) {
	t.Helper()
	bound, err := s.BindTemporaryAuthKey(t.Context(), id, permanentID, time.Now().Add(time.Hour).Unix())
	if err != nil || !bound {
		t.Fatalf("bind temporary auth key %d: %v, %v", id, bound, err)
	}
}

func setPassword(t *testing.T, s *store.Store, userID int64) {
	t.Helper()
	if err := s.UpsertPassword(t.Context(), store.UserPassword{
		UserID: userID, Salt1: []byte("salt1"), Salt2: []byte("salt2"), Verifier: []byte("verifier"),
	}); err != nil {
		t.Fatalf("set password: %v", err)
	}
}

func claimUsername(t *testing.T, s *store.Store, userID int64, handle string) {
	t.Helper()
	if err := s.ClaimUsername(t.Context(), userID, handle); err != nil {
		t.Fatalf("claim %s: %v", handle, err)
	}
}

func eraseAccount(t *testing.T, s *store.Store, userID int64, at time.Time) {
	t.Helper()
	if err := s.EraseAccount(t.Context(), userID, at); err != nil {
		t.Fatalf("erase account %d: %v", userID, err)
	}
}

func TestEraseAccountRefusesAdministratorBotAndUnknown(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	admin := mustUser(t, s, "+15551518101")
	claimUsername(t, s, admin.ID, "eraseadmin")
	peer := mustUser(t, s, "+15551518102")
	boundKey(t, s, 0x5181001, admin.ID)
	sent := send(t, s, admin, peer, "kept", 1)
	bot, _, err := s.CreateBot(ctx, "erase_guard_bot", "Guard")
	if err != nil {
		t.Fatal(err)
	}

	if err := s.EraseAccount(ctx, admin.ID, time.Now()); !errors.Is(err, store.ErrEraseServerAdministrator) {
		t.Errorf("erase administrator: %v", err)
	}
	if err := s.EraseAccount(ctx, bot.ID, time.Now()); !errors.Is(err, store.ErrBotAccount) {
		t.Errorf("erase bot: %v", err)
	}
	if err := s.EraseAccount(ctx, 999999, time.Now()); !errors.Is(err, store.ErrUserNotFound) {
		t.Errorf("erase unknown account: %v", err)
	}
	if err := s.EraseAccount(ctx, peer.ID, time.Time{}); err == nil {
		t.Error("erase with no deletion time succeeded")
	}

	got, ok, err := s.UserByID(ctx, admin.ID)
	if err != nil || !ok {
		t.Fatalf("administrator: %v, %v", ok, err)
	}
	if got.IsDeleted() || got.Phone == "" || got.Username == nil || *got.Username != "eraseadmin" {
		t.Errorf("administrator changed: %+v", got)
	}
	if n := countRows(t, s, "auth_keys WHERE user_id = $1", admin.ID); n != 1 {
		t.Errorf("administrator keys = %d", n)
	}
	if msg := msgAt(t, s, admin.ID, sent.LocalID); msg.Deleted {
		t.Error("administrator message deleted")
	}
	for _, id := range []int64{bot.ID, peer.ID} {
		if n := countRows(t, s, "users WHERE id = $1 AND deleted_at IS NOT NULL", id); n != 0 {
			t.Errorf("account %d was tombstoned", id)
		}
	}
}

// eraseWorld is account b with one of everything the erase removes, next to an
// account a that shares a dialog, a basic chat and a secret chat with it.
type eraseWorld struct {
	s          *store.Store
	a, b       store.User
	chat       store.Chat
	secret     store.SecretChat
	aCopy      store.Message
	bCopy      store.Message
	userInvite int64
	handleInv  int64
}

const (
	eraseKeyOne     = int64(0x5181011)
	eraseKeyTwo     = int64(0x5181012)
	eraseKeyPending = int64(0x5181013)
	eraseTempBound  = int64(0x5181014)
	eraseKeyOther   = int64(0x5181015)
	eraseHandle     = "erasedhandle"
)

func newEraseWorld(t *testing.T) eraseWorld {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	mustUser(t, s, "+15551518200") // server administrator
	w := eraseWorld{s: s, a: mustUser(t, s, "+15551518201"), b: mustUser(t, s, "+15551518202")}
	first, last := "Bee", "Gone"
	if err := s.UpdateProfile(ctx, w.b.ID, &first, &last); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateUserAbout(ctx, w.b.ID, "about me"); err != nil {
		t.Fatal(err)
	}
	// The operator invite is issued before the handle is claimed, as an
	// invite for a handle always is.
	invite, _, err := s.IssueInvite(ctx, eraseHandle)
	if err != nil {
		t.Fatal(err)
	}
	w.handleInv = invite.ID
	claimUsername(t, s, w.b.ID, eraseHandle)
	userInvite, _, err := s.IssueUserInvite(ctx, w.b.ID)
	if err != nil {
		t.Fatal(err)
	}
	w.userInvite = userInvite.ID

	boundKey(t, s, eraseKeyOne, w.b.ID)
	boundKey(t, s, eraseKeyTwo, w.b.ID)
	boundKey(t, s, eraseKeyOther, w.a.ID)
	saveKey(t, s, eraseKeyPending)
	if err := s.SetPendingUser(ctx, eraseKeyPending, w.b.ID); err != nil {
		t.Fatal(err)
	}
	tempKey(t, s, eraseTempBound)
	bindTempKey(t, s, eraseTempBound, eraseKeyOne)
	setPassword(t, s, w.b.ID)
	if _, err := s.IssueSRPChallenge(ctx, eraseKeyPending, store.SRPChallenge{
		UserID: w.b.ID, BSecret: []byte("b"), BPublic: []byte("B"),
	}, time.Minute); err != nil {
		t.Fatal(err)
	}

	for _, pair := range [][2]int64{{w.a.ID, w.b.ID}, {w.b.ID, w.a.ID}} {
		if _, err := s.AddContact(ctx, pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
		if err := s.SetLastSeenPrivacy(ctx, pair[0], store.LastSeenPrivacyRule{
			BaseRule: "nobody", AllowedUserIDs: []int64{pair[1]},
		}); err != nil {
			t.Fatal(err)
		}
	}

	w.aCopy = send(t, s, w.a, w.b, "from a", 11)
	fromB := send(t, s, w.b, w.a, "from b", 12)
	w.bCopy = msgAt(t, s, w.b.ID, fromB.LocalID)
	w.chat, err = s.CreateChat(ctx, w.b.ID, "b's chat", []int64{w.a.ID})
	if err != nil {
		t.Fatal(err)
	}
	sendChat(t, s, store.FanOut{ChatID: w.chat.ID, FromID: w.b.ID, Text: "chat from b"})

	secret, _, err := s.CreateSecretChatRequest(ctx, w.a.ID, w.b.ID, []byte("g_a"), []byte("hash"), 13, store.RateLimitConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if w.secret, err = s.AcceptSecretChat(ctx, secret.ID, w.b.ID, []byte("g_b"), 7); err != nil {
		t.Fatal(err)
	}
	for _, send := range []store.EncryptedSend{
		{SenderID: w.a.ID, RecipientID: w.b.ID, ChatID: secret.ID, RandomID: 14, Data: []byte("to b")},
		{SenderID: w.b.ID, RecipientID: w.a.ID, ChatID: secret.ID, RandomID: 15, Data: []byte("to a")},
	} {
		if _, _, err := s.SendEncryptedMessage(ctx, send); err != nil {
			t.Fatal(err)
		}
	}
	// Blocks go last: a blocked pair cannot create any of the above.
	for _, pair := range [][2]int64{{w.a.ID, w.b.ID}, {w.b.ID, w.a.ID}} {
		if _, err := s.BlockUser(ctx, pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

func TestEraseAccount(t *testing.T) {
	t.Parallel()
	w := newEraseWorld(t)
	s, ctx := w.s, t.Context()
	aState := statePts(t, s, w.a.ID)
	aChatDialogs := countRows(t, s, "dialogs WHERE owner_id = $1", w.a.ID)
	aMessages := countRows(t, s, "messages WHERE owner_id = $1 AND NOT deleted", w.a.ID)
	eraseAccount(t, s, w.b.ID, time.Now())

	got, ok, err := s.UserByID(ctx, w.b.ID)
	if err != nil || !ok {
		t.Fatalf("erased user: %v, %v", ok, err)
	}
	if !got.IsDeleted() {
		t.Error("account not tombstoned")
	}

	for name, from := range map[string]string{
		"profile":                  "users WHERE id = $1 AND (phone IS NOT NULL OR first_name <> '' OR last_name <> '' OR about <> '' OR username IS NOT NULL)",
		"claimed username":         "usernames WHERE owner_type = 'user' AND owner_id = $1",
		"bound and pending keys":   "auth_keys WHERE user_id = $1 OR pending_user_id = $1",
		"password":                 "user_passwords WHERE user_id = $1",
		"SRP challenges":           "srp_challenges WHERE user_id = $1",
		"live message copies":      "messages WHERE owner_id = $1 AND NOT deleted",
		"dialogs":                  "dialogs WHERE owner_id = $1",
		"contacts":                 "user_contacts WHERE owner_id = $1",
		"blocks":                   "blocked_users WHERE blocker_id = $1",
		"privacy rules":            "user_privacy_rules WHERE owner_id = $1",
		"privacy rule users":       "user_privacy_rule_users WHERE owner_id = $1",
		"encrypted events":         "encrypted_events WHERE owner_id = $1",
		"encrypted send answers":   "encrypted_send_answers WHERE recipient_id = $1",
		"live user invites":        "registration_invites WHERE inviter_user_id = $1 AND state = 'issued'",
		"live secret chat":         "secret_chats WHERE (admin_id = $1 OR participant_id = $1) AND state <> 'discarded'",
		"secret chat key material": "secret_chats WHERE (admin_id = $1 OR participant_id = $1) AND (g_a IS NOT NULL OR g_a_hash IS NOT NULL OR g_a_or_b IS NOT NULL OR key_fingerprint IS NOT NULL)",
	} {
		if n := countRows(t, s, from, w.b.ID); n != 0 {
			t.Errorf("%s: %d rows left", name, n)
		}
	}
	if n := countRows(t, s, "temporary_auth_keys WHERE id = $1", eraseTempBound); n != 0 {
		t.Errorf("temporary key binding left")
	}
	if n := countRows(t, s, "registration_invites WHERE id = $1 AND state = 'revoked'", w.handleInv); n != 1 {
		t.Errorf("handle-bound invite not revoked")
	}
	if n := countRows(t, s, "registration_invites WHERE id = $1 AND state = 'revoked'", w.userInvite); n != 1 {
		t.Errorf("user invite not revoked")
	}
	for _, id := range []int64{eraseKeyOne, eraseKeyTwo, eraseKeyPending} {
		key, ok, err := s.AuthKeyByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if ok && key.UserID != 0 {
			t.Errorf("key %d still authorized as %d", id, key.UserID)
		}
	}

	// Everything a owns stays a's.
	if n := countRows(t, s, "messages WHERE owner_id = $1 AND NOT deleted", w.a.ID); n != aMessages {
		t.Errorf("a's messages = %d, want %d", n, aMessages)
	}
	if n := countRows(t, s, "dialogs WHERE owner_id = $1", w.a.ID); n != aChatDialogs {
		t.Errorf("a's dialogs = %d, want %d", n, aChatDialogs)
	}
	for name, from := range map[string]string{
		"contact":         "user_contacts WHERE owner_id = $1",
		"block":           "blocked_users WHERE blocker_id = $1",
		"privacy rule":    "user_privacy_rules WHERE owner_id = $1",
		"encrypted event": "encrypted_events WHERE owner_id = $1",
		"auth key":        "auth_keys WHERE user_id = $1",
	} {
		if n := countRows(t, s, from, w.a.ID); n != 1 {
			t.Errorf("a's %s rows = %d, want 1", name, n)
		}
	}
	if pts := statePts(t, s, w.a.ID); pts != aState {
		t.Errorf("a's pts moved from %d to %d", aState, pts)
	}
	if got := participantIDs(t, s, w.chat.ID); !slices.Equal(got, []int64{w.a.ID, w.b.ID}) {
		t.Errorf("chat participants = %v", got)
	}
	chat, err := s.SecretChatByID(ctx, w.secret.ID)
	if err != nil || chat.State != store.SecretChatDiscarded {
		t.Errorf("secret chat = %v, %v", chat.State, err)
	}
	if _, _, _, err := s.SetChatTitle(ctx, w.chat.ID, w.a.ID, "orphaned"); err == nil {
		t.Error("orphaned chat was renamed")
	}
	sendChat(t, s, store.FanOut{ChatID: w.chat.ID, FromID: w.a.ID, Text: "still works"})
}

// An invite past its expiry stays issued until something retires it, so it is
// still unconsumed.
func TestEraseAccountRevokesExpiredInvites(t *testing.T) {
	t.Parallel()
	w := newEraseWorld(t)
	s := w.s
	if err := store.StoreExecDialectSQLForTest(t.Context(), s,
		"UPDATE registration_invites SET issued_at = now() - interval '2 days', expires_at = now() - interval '1 day'",
		"UPDATE registration_invites SET issued_at = 1700000000000000, expires_at = 1700000000000001"); err != nil {
		t.Fatal(err)
	}

	eraseAccount(t, s, w.b.ID, time.Now())

	for name, id := range map[string]int64{"user": w.userInvite, "handle-bound": w.handleInv} {
		if n := countRows(t, s, "registration_invites WHERE id = $1 AND state = 'revoked'", id); n != 1 {
			t.Errorf("expired %s invite not revoked", name)
		}
	}
}

func TestEraseAccountIsIdempotent(t *testing.T) {
	t.Parallel()
	w := newEraseWorld(t)
	s := w.s
	first := time.Now().Add(-time.Hour)
	eraseAccount(t, s, w.b.ID, first)

	snapshot := func() string {
		var out strings.Builder
		for _, query := range []string{
			"SELECT CAST(deleted_at AS TEXT) FROM users WHERE id = $1",
			"SELECT CAST(hold_until AS TEXT) FROM usernames WHERE owner_id = $1 AND owner_type = 'user_hold'",
			"SELECT CAST(date AS TEXT) FROM secret_chats WHERE participant_id = $1",
		} {
			if store.StoreUsesSQLiteForTest(s) {
				query = strings.ReplaceAll(query, "$", "?")
			}
			var value string
			if err := store.StoreDBTXForTest(s).QueryRow(t.Context(), query, w.b.ID).Scan(&value); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&out, value)
		}
		return out.String()
	}
	before := snapshot()
	eraseAccount(t, s, w.b.ID, first.Add(30*time.Minute))
	if after := snapshot(); after != before {
		t.Errorf("second erase changed state:\n%s\nwas:\n%s", after, before)
	}
}

func TestErasedHandleIsHeldForNinetyDays(t *testing.T) {
	t.Parallel()
	const hold = 90 * 24 * time.Hour
	s := open(t)
	ctx := t.Context()
	mustUser(t, s, "+15551518300")
	other := mustUser(t, s, "+15551518301")
	channel, err := s.CreateChannel(ctx, other.ID, "claimer", "", false)
	if err != nil {
		t.Fatal(err)
	}
	held := mustUser(t, s, "+15551518302")
	claimUsername(t, s, held.ID, "heldhandle")
	expired := mustUser(t, s, "+15551518303")
	claimUsername(t, s, expired.ID, "expiredhandle")
	eraseAccount(t, s, held.ID, time.Now().Add(-hold+time.Hour))
	eraseAccount(t, s, expired.ID, time.Now().Add(-hold-time.Hour))

	if err := s.UpdateUsername(ctx, other.ID, "heldhandle"); !errors.Is(err, store.ErrUsernameOccupied) {
		t.Errorf("account claimed a held handle: %v", err)
	}
	if err := s.ClaimChannelUsername(ctx, channel.ID, "heldhandle"); !errors.Is(err, store.ErrUsernameOccupied) {
		t.Errorf("channel claimed a held handle: %v", err)
	}
	if taken, err := s.UsernameHandleTaken(ctx, "heldhandle"); err != nil || !taken {
		t.Errorf("held handle taken = %v, %v", taken, err)
	}
	if _, found, err := s.UsernameByHandle(ctx, "heldhandle"); err != nil || found {
		t.Errorf("held handle resolves = %v, %v", found, err)
	}
	if taken, err := s.UsernameHandleTaken(ctx, "expiredhandle"); err != nil || taken {
		t.Errorf("expired hold taken = %v, %v", taken, err)
	}
	if err := s.UpdateUsername(ctx, other.ID, "expiredhandle"); err != nil {
		t.Errorf("claim after the hold ended: %v", err)
	}
}

func TestErasedPhoneGivesNewAccountNothing(t *testing.T) {
	t.Parallel()
	w := newEraseWorld(t)
	s, ctx := w.s, t.Context()
	eraseAccount(t, s, w.b.ID, time.Now())
	next, err := s.CreateUser(ctx, "+15551518202")
	if err != nil {
		t.Fatal(err)
	}
	if next.ID == w.b.ID {
		t.Fatal("erased id was reused")
	}
	for name, from := range map[string]string{
		"contacts":           "user_contacts WHERE owner_id = $1 OR contact_id = $1",
		"blocks":             "blocked_users WHERE blocker_id = $1 OR blocked_id = $1",
		"dialogs":            "dialogs WHERE owner_id = $1 OR (peer_type = 1 AND peer_id = $1)",
		"chat memberships":   "chat_participants WHERE user_id = $1",
		"usernames":          "usernames WHERE owner_id = $1 AND owner_type = 'user'",
		"registration codes": "registration_invites WHERE inviter_user_id = $1",
	} {
		if n := countRows(t, s, from, next.ID); n != 0 {
			t.Errorf("new account has %d %s", n, name)
		}
	}
}

// A pin and a surviving membership are enough to list a dialog the erase
// deleted, so the pins go with it.
func TestEraseAccountDropsDialogPins(t *testing.T) {
	t.Parallel()
	w := newEraseWorld(t)
	s, ctx := w.s, t.Context()
	chat := store.DialogPinPeer{PeerType: store.PeerTypeChat, PeerID: w.chat.ID}
	for _, ownerID := range []int64{w.a.ID, w.b.ID} {
		if _, err := s.ToggleDialogPin(ctx, ownerID, chat, true, time.Now()); err != nil {
			t.Fatalf("pin chat for %d: %v", ownerID, err)
		}
	}
	eraseAccount(t, s, w.b.ID, time.Now())

	erased, err := s.DialogPinsPeerSnapshot(ctx, w.b.ID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(erased.Pins) != 0 || len(erased.PeerDialogs.Dialogs) != 0 {
		t.Errorf("erased account lists pins %v and dialogs %v", erased.Pins, erased.PeerDialogs.Dialogs)
	}
	if n := countRows(t, s, "user_dialog_pins WHERE owner_id = $1 AND peer_type = $2 AND peer_id = $3", w.a.ID, chat.PeerType, chat.PeerID); n != 1 {
		t.Errorf("other member has %d pins of the chat, want 1", n)
	}
}

// Writers that run for an account after its erase must not put anything back.
func TestErasedAccountCannotRestoreState(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	mustUser(t, s, "+15551518400")
	a := mustUser(t, s, "+15551518401")
	b := mustUser(t, s, "+15551518402")
	eraseAccount(t, s, b.ID, time.Now())

	name := "back"
	if err := s.UpdateProfile(ctx, b.ID, &name, &name); err == nil {
		t.Error("profile name written to an erased account")
	}
	if err := s.UpdateUserAbout(ctx, b.ID, "back"); err == nil {
		t.Error("about written to an erased account")
	}
	// The row itself: reads through the store blank a tombstone's name.
	if n := countRows(t, s, "users WHERE id = $1 AND first_name = '' AND last_name = '' AND about = ''", b.ID); n != 1 {
		t.Error("erased account's name or about is not empty")
	}
	if err := s.UpdateUsername(ctx, b.ID, "backagain"); !errors.Is(err, store.ErrUserDeleted) {
		t.Errorf("username claim: %v", err)
	}
	if _, err := s.BlockUser(ctx, b.ID, a.ID); !errors.Is(err, store.ErrUserDeleted) {
		t.Errorf("block: %v", err)
	}
	if err := s.SetLastSeenPrivacy(ctx, b.ID, store.LastSeenPrivacyRule{BaseRule: "nobody"}); !errors.Is(err, store.ErrUserDeleted) {
		t.Errorf("privacy rule: %v", err)
	}
	if _, _, err := s.CreateUserInvite(ctx, b.ID, 5, 0); !errors.Is(err, store.ErrInviteInviterInvalid) {
		t.Errorf("invite: %v", err)
	}
}

// eraseRaceOp is one operation that admits something to account target. It
// pauses mid-transaction while pauseTable is locked, after its liveness check.
type eraseRaceOp struct {
	pauseTable string
	// prepare returns the operation and the check that it landed on nothing
	// but what the erase then handled.
	prepare func(t *testing.T, s *store.Store, a, target store.User) (run func(context.Context) error, landed func(t *testing.T) int)
	refused func(error) bool
	// anonymousAfter marks an operation that, started after the erase, finds no
	// account to act for and succeeds without giving it anything.
	anonymousAfter bool
}

func refusedWith(want error) func(error) bool {
	return func(err error) bool { return errors.Is(err, want) }
}

// TestEraseAccountRaces runs every admission against the erase in both commit
// orders. PostgreSQL holds the winner mid-transaction with a table lock so the
// loser really waits on it. SQLite has one writer, so its two orders are the
// two sequential ones.
func TestEraseAccountRaces(t *testing.T) {
	t.Parallel()
	ops := map[string]eraseRaceOp{
		"send": {
			pauseTable: "messages",
			prepare: func(t *testing.T, s *store.Store, a, target store.User) (func(context.Context) error, func(*testing.T) int) {
				t.Helper()
				return func(ctx context.Context) error {
						_, _, _, _, err := s.SendMessage(ctx, a.ID, target.ID, "race", 1, 0, 0)
						return err
					}, func(t *testing.T) int {
						t.Helper()
						return countRows(t, s, "messages WHERE owner_id = $1 AND NOT deleted", target.ID) +
							countRows(t, s, "dialogs WHERE owner_id = $1", target.ID)
					}
			},
			refused: refusedWith(store.ErrUserDeleted),
		},
		"add to existing chat": {
			pauseTable: "chat_participants",
			prepare: func(t *testing.T, s *store.Store, a, target store.User) (func(context.Context) error, func(*testing.T) int) {
				t.Helper()
				chat, err := s.CreateChat(t.Context(), a.ID, "existing", nil)
				if err != nil {
					t.Fatal(err)
				}
				return func(ctx context.Context) error {
						_, _, _, err := s.AddChatUser(ctx, chat.ID, target.ID, a.ID)
						return err
					}, func(t *testing.T) int {
						t.Helper()
						return countRows(t, s, "messages WHERE owner_id = $1 AND NOT deleted", target.ID) +
							countRows(t, s, "dialogs WHERE owner_id = $1", target.ID)
					}
			},
			refused: refusedWith(store.ErrNotMember),
		},
		"add to channel": {
			pauseTable: "channel_participants",
			prepare: func(t *testing.T, s *store.Store, a, target store.User) (func(context.Context) error, func(*testing.T) int) {
				t.Helper()
				channel, err := s.CreateChannel(t.Context(), a.ID, "group", "", true)
				if err != nil {
					t.Fatal(err)
				}
				return func(ctx context.Context) error {
						_, err := s.AddChannelMembers(ctx, channel.ID, a.ID, []int64{target.ID})
						return err
					}, func(t *testing.T) int {
						t.Helper()
						return countRows(t, s, "dialogs WHERE owner_id = $1", target.ID)
					}
			},
			refused: refusedWith(store.ErrNotMember),
		},
		"invite join": {
			pauseTable: "channel_participants",
			prepare: func(t *testing.T, s *store.Store, a, target store.User) (func(context.Context) error, func(*testing.T) int) {
				t.Helper()
				channel, err := s.CreateChannel(t.Context(), a.ID, "group", "", true)
				if err != nil {
					t.Fatal(err)
				}
				hash, err := s.CreateChannelInvite(t.Context(), channel.ID, a.ID)
				if err != nil {
					t.Fatal(err)
				}
				return func(ctx context.Context) error {
						_, _, err := s.JoinChannelByInvite(ctx, hash, target.ID)
						return err
					}, func(t *testing.T) int {
						t.Helper()
						return countRows(t, s, "dialogs WHERE owner_id = $1", target.ID)
					}
			},
			refused: refusedWith(store.ErrInviteInvalid),
		},
		"key bind": keyBindRace(func(ctx context.Context, s *store.Store, key int64, target store.User) error {
			return s.BindAuthKeyUser(ctx, key, target.ID)
		}),
		"pending sign-in": keyBindRace(func(ctx context.Context, s *store.Store, key int64, target store.User) error {
			return s.SetPendingUser(ctx, key, target.ID)
		}),
		"password promotion": {
			pauseTable: "auth_keys",
			prepare: func(t *testing.T, s *store.Store, _, target store.User) (func(context.Context) error, func(*testing.T) int) {
				t.Helper()
				const key = int64(0x5181021)
				saveKey(t, s, key)
				started, _, err := s.StagePendingUser(t.Context(), key, target.ID, time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				return func(ctx context.Context) error {
						return s.PromotePendingUser(ctx, key, target.ID, started, time.Minute)
					}, func(t *testing.T) int {
						t.Helper()
						return countRows(t, s, "auth_keys WHERE user_id = $1 OR pending_user_id = $1", target.ID)
					}
			},
			refused: refusedWith(store.ErrAuthKeyNotFound),
		},
		"temporary key bind": {
			pauseTable: "temporary_auth_keys",
			prepare: func(t *testing.T, s *store.Store, _, target store.User) (func(context.Context) error, func(*testing.T) int) {
				t.Helper()
				const permanent, temporary = int64(0x5181022), int64(0x5181023)
				boundKey(t, s, permanent, target.ID)
				tempKey(t, s, temporary)
				return func(ctx context.Context) error {
						bound, err := s.BindTemporaryAuthKey(ctx, temporary, permanent, time.Now().Add(time.Hour).Unix())
						if err == nil && !bound {
							return errTempBindRefused
						}
						return err
					}, func(t *testing.T) int {
						t.Helper()
						return countRows(t, s, "temporary_auth_keys JOIN auth_keys ON auth_keys.id = temporary_auth_keys.permanent_auth_key_id "+
							"WHERE temporary_auth_keys.id = $1 AND (auth_keys.user_id = $2 OR auth_keys.pending_user_id = $2)", temporary, target.ID)
					}
			},
			refused: refusedWith(errTempBindRefused),
			// Once erased, the permanent key has no owner, so a bind that
			// starts then is the pre-login bind.
			anonymousAfter: true,
		},
		"password change": passwordRace(true, func(ctx context.Context, s *store.Store, p store.UserPassword) error {
			return s.UpsertPassword(ctx, p)
		}),
		"first password": passwordRace(false, func(ctx context.Context, s *store.Store, p store.UserPassword) error {
			_, err := s.InsertPasswordIfAbsent(ctx, p)
			return err
		}),
		"SRP challenge": {
			pauseTable: "srp_challenges",
			prepare: func(t *testing.T, s *store.Store, _, target store.User) (func(context.Context) error, func(*testing.T) int) {
				t.Helper()
				const key = int64(0x5181024)
				saveKey(t, s, key)
				issue := func(ctx context.Context) error {
					_, err := s.IssueSRPChallenge(ctx, key,
						store.SRPChallenge{UserID: target.ID, BSecret: []byte("secret"), BPublic: []byte("public")}, time.Minute)
					return err
				}
				// A challenge to replace, as a second account.getPassword has.
				if err := issue(t.Context()); err != nil {
					t.Fatal(err)
				}
				return issue, func(t *testing.T) int {
					t.Helper()
					return countRows(t, s, "srp_challenges WHERE user_id = $1", target.ID)
				}
			},
			refused: refusedWith(store.ErrUserDeleted),
		},
		"saved messages pin": {
			pauseTable: "dialogs",
			prepare: func(t *testing.T, s *store.Store, _, target store.User) (func(context.Context) error, func(*testing.T) int) {
				t.Helper()
				self := store.DialogPinPeer{PeerType: store.PeerTypeUser, PeerID: target.ID}
				return func(ctx context.Context) error {
						_, err := s.ToggleDialogPin(ctx, target.ID, self, true, time.Now())
						return err
					}, func(t *testing.T) int {
						t.Helper()
						return countRows(t, s, "dialogs WHERE owner_id = $1", target.ID)
					}
			},
			refused: refusedWith(store.ErrDialogPinPeerInvalid),
		},
		"initial chat membership": {
			pauseTable: "chats",
			prepare: func(t *testing.T, s *store.Store, a, target store.User) (func(context.Context) error, func(*testing.T) int) {
				t.Helper()
				var chat store.Chat
				return func(ctx context.Context) error {
						var err error
						chat, err = s.CreateChat(ctx, a.ID, "initial", []int64{target.ID})
						if err != nil {
							return err
						}
						member, err := s.IsMember(ctx, chat.ID, target.ID)
						if err == nil && !member {
							return errMissingInvitee
						}
						return err
					}, func(t *testing.T) int {
						t.Helper()
						// The announcement is a later transaction: it must not
						// recreate what the erase removed.
						sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: a.ID, Text: "initial", Action: store.ChatActionCreate})
						return countRows(t, s, "messages WHERE owner_id = $1 AND NOT deleted", target.ID) +
							countRows(t, s, "dialogs WHERE owner_id = $1", target.ID)
					}
			},
			refused: refusedWith(errMissingInvitee),
		},
		"deleted creator": {
			pauseTable: "chats",
			prepare: func(t *testing.T, s *store.Store, a, target store.User) (func(context.Context) error, func(*testing.T) int) {
				t.Helper()
				return func(ctx context.Context) error {
						_, err := s.CreateChat(ctx, target.ID, "created", []int64{a.ID})
						return err
					}, func(t *testing.T) int {
						t.Helper()
						return countRows(t, s, "messages WHERE owner_id = $1 AND NOT deleted", target.ID) +
							countRows(t, s, "dialogs WHERE owner_id = $1", target.ID)
					}
			},
			refused: refusedWith(store.ErrNotMember),
		},
	}
	for name, op := range ops {
		for _, eraseFirst := range []bool{false, true} {
			order := "admission first"
			if eraseFirst {
				order = "erase first"
			}
			t.Run(name+"/"+order, func(t *testing.T) {
				t.Parallel()
				testEraseRace(t, op, eraseFirst)
			})
		}
	}
}

var (
	errTempBindRefused = errors.New("temporary key bind refused")
	errMissingInvitee  = errors.New("invitee missing")
)

func keyBindRace(bind func(context.Context, *store.Store, int64, store.User) error) eraseRaceOp {
	return eraseRaceOp{
		pauseTable: "auth_keys",
		prepare: func(t *testing.T, s *store.Store, _, target store.User) (func(context.Context) error, func(*testing.T) int) {
			t.Helper()
			const key = int64(0x5181020)
			saveKey(t, s, key)
			return func(ctx context.Context) error { return bind(ctx, s, key, target) },
				func(t *testing.T) int {
					t.Helper()
					return countRows(t, s, "auth_keys WHERE user_id = $1 OR pending_user_id = $1", target.ID)
				}
		},
		refused: refusedWith(store.ErrAuthKeyNotFound),
	}
}

// passwordRace admits a password write for the target, over an existing
// password or as its first one.
func passwordRace(existing bool, write func(context.Context, *store.Store, store.UserPassword) error) eraseRaceOp {
	return eraseRaceOp{
		pauseTable: "user_passwords",
		prepare: func(t *testing.T, s *store.Store, _, target store.User) (func(context.Context) error, func(*testing.T) int) {
			t.Helper()
			if existing {
				setPassword(t, s, target.ID)
			}
			password := store.UserPassword{
				UserID: target.ID, Salt1: []byte("salt1"), Salt2: []byte("salt2"),
				Verifier: []byte("verifier"), RecoveryEmail: "back@example.com",
			}
			return func(ctx context.Context) error { return write(ctx, s, password) },
				func(t *testing.T) int {
					t.Helper()
					return countRows(t, s, "user_passwords WHERE user_id = $1", target.ID)
				}
		},
		refused: refusedWith(store.ErrUserDeleted),
	}
}

func testEraseRace(t *testing.T, op eraseRaceOp, eraseFirst bool) {
	t.Helper()
	s := open(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	mustUser(t, s, "+15551518500")
	a := mustUser(t, s, "+15551518501")
	target := mustUser(t, s, "+15551518502")
	run, landed := op.prepare(t, s, a, target)
	erase := func(ctx context.Context) error { return s.EraseAccount(ctx, target.ID, time.Now()) }

	var runErr, eraseErr error
	switch {
	case store.StoreUsesSQLiteForTest(s) && eraseFirst:
		eraseErr = erase(ctx)
		runErr = run(ctx)
	case store.StoreUsesSQLiteForTest(s):
		runErr = run(ctx)
		eraseErr = erase(ctx)
	default:
		winner, loser := run, erase
		// The erase's last write, so it is paused holding everything.
		pauseTable := op.pauseTable
		if eraseFirst {
			winner, loser, pauseTable = erase, run, "registration_invites"
		}
		tx, err := store.StorePool(s).Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }() //nolint:errcheck // no-op after commit
		if _, err := tx.Exec(ctx, "LOCK TABLE "+pauseTable+" IN SHARE MODE"); err != nil {
			t.Fatal(err)
		}
		winnerDone, loserDone := make(chan error, 1), make(chan error, 1)
		go func() { winnerDone <- winner(ctx) }()
		if err := store.WaitForLockWaiters(ctx, s, 1); err != nil {
			t.Fatal(err)
		}
		go func() { loserDone <- loser(ctx) }()
		if err := store.WaitForLockWaiters(ctx, s, 2); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		winnerErr, loserErr := <-winnerDone, <-loserDone
		runErr, eraseErr = winnerErr, loserErr
		if eraseFirst {
			runErr, eraseErr = loserErr, winnerErr
		}
	}

	if eraseErr != nil {
		t.Fatalf("erase: %v", eraseErr)
	}
	// SQLite runs the two in sequence, so the second one starts after the erase.
	anonymous := op.anonymousAfter && store.StoreUsesSQLiteForTest(s)
	switch {
	case eraseFirst && anonymous && runErr != nil:
		t.Fatalf("anonymous admission after the erase: %v", runErr)
	case eraseFirst && !anonymous && !op.refused(runErr):
		t.Fatalf("admission after the erase: %v, want a refusal", runErr)
	case !eraseFirst && runErr != nil:
		t.Fatalf("admission before the erase: %v", runErr)
	}
	if n := landed(t); n != 0 {
		t.Errorf("%d rows left on the erased account", n)
	}
}

// A deleted row still holds what it was sent with, so the erase empties every
// copy the account owns, including the ones deleted before it.
func TestEraseAccountScrubsMessageContent(t *testing.T) {
	t.Parallel()
	w := newEraseWorld(t)
	s, ctx := w.s, t.Context()
	if _, err := s.DeleteMessages(ctx, w.b.ID, []int64{w.bCopy.LocalID}, false); err != nil {
		t.Fatalf("delete before erase: %v", err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if store.StoreUsesSQLiteForTest(s) {
			query = strings.ReplaceAll(query, "$", "?")
		}
		if _, err := store.StoreDBTXForTest(s).Exec(ctx, query, args...); err != nil {
			t.Fatalf("seed content: %v", err)
		}
	}
	for _, id := range []int64{w.a.ID, w.b.ID} {
		exec("UPDATE messages SET entities = $2, fwd_post_author = 'Signature' WHERE owner_id = $1",
			id, `{"entities":[{"type":1,"offset":0,"length":1}]}`)
		exec("UPDATE messages SET file_id = 5181 WHERE owner_id = $1 AND out", id)
		exec("UPDATE messages SET sticker_document_id = -5181 WHERE owner_id = $1 AND NOT out", id)
	}
	const content = "messages WHERE owner_id = $1 AND (message <> '' OR entities IS NOT NULL " +
		"OR fwd_post_author IS NOT NULL OR file_id <> 0 OR sticker_document_id IS NOT NULL)"
	rows := countRows(t, s, "messages WHERE owner_id = $1", w.b.ID)
	aContent := countRows(t, s, content, w.a.ID)

	eraseAccount(t, s, w.b.ID, time.Now())

	if n := countRows(t, s, "messages WHERE owner_id = $1 AND deleted", w.b.ID); n != rows {
		t.Errorf("deleted rows kept = %d, want %d", n, rows)
	}
	if n := countRows(t, s, content, w.b.ID); n != 0 {
		t.Errorf("%d of the account's copies still hold content", n)
	}
	if n := countRows(t, s, content, w.a.ID); n != aContent {
		t.Errorf("a's copies with content = %d, want %d", n, aContent)
	}
}
