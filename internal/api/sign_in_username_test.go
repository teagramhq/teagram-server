package api_test

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	gotdsrp "github.com/gotd/td/crypto/srp"
	gotdauth "github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	tsrp "github.com/teagramhq/teagram-server/internal/srp"
	"github.com/teagramhq/teagram-server/internal/store"
)

// countUsers returns the number of rows in the users table.
func countUsers(t *testing.T, dsn string) int64 {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	var count int64
	err = pool.QueryRow(context.Background(), "SELECT count(*) FROM users").Scan(&count)
	if err != nil {
		t.Fatalf("count users: %v", err)
	}
	return count
}

// isSessionPasswordNeeded reports whether err is a 401 SESSION_PASSWORD_NEEDED error.
func isSessionPasswordNeeded(err error) bool {
	var rpc *tgerr.Error
	return errors.As(err, &rpc) && rpc.Code == 401 && rpc.Message == "SESSION_PASSWORD_NEEDED"
}

// isAuthSignUpRequired reports whether the result is an AuthAuthorizationSignUpRequired.
func isAuthSignUpRequired(res bin.Encoder) bool {
	_, ok := res.(*tg.AuthAuthorizationSignUpRequired)
	return ok
}

func TestSignInUsernameUnknownReturnsSignUpRequired(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)

	// Count users before — the test asserts no new row is created.
	before := countUsers(t, dsn)

	// Issue a code for the username (so the hash is valid).
	hash, _, err := s.IssueCodeForUsername(ctx, "unknown")
	if err != nil {
		t.Fatal(err)
	}

	addr := netip.MustParseAddr("10.0.0.1")
	cfg := store.RateLimitConfig{} // disabled

	res, err := api.SignInForTestWithLimits(s, [8]byte{1}, addr, cfg, &tg.AuthSignInRequest{
		PhoneNumber:   "unknown",
		PhoneCodeHash: hash,
		PhoneCode:     "", // ignored in username mode
	})
	if err != nil {
		t.Fatalf("signIn with unknown username: expected no error, got %v", err)
	}
	if !isAuthSignUpRequired(res) {
		t.Fatalf("result = %T, want *tg.AuthAuthorizationSignUpRequired", res)
	}

	// Database-level assertion: no row was written to users.
	after := countUsers(t, dsn)
	if after != before {
		t.Errorf("users table grew from %d to %d — signIn must not create a user for unknown username", before, after)
	}
}

func TestSignInBotWithVerifierRefusesBeforeStagingPendingUser(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := openStoreDSN(t)
	bot, _, err := s.CreateBot(ctx, "signin_test_bot", "Sign in bot")
	if err != nil {
		t.Fatalf("create bot: %v", err)
	}
	if err := s.UpsertPassword(ctx, store.UserPassword{
		UserID:   bot.ID,
		Salt1:    make([]byte, 32),
		Salt2:    make([]byte, 32),
		Verifier: make([]byte, 256),
	}); err != nil {
		t.Fatalf("plant bot password verifier: %v", err)
	}
	hash, _, err := s.IssueCodeForUsername(ctx, bot.Username)
	if err != nil {
		t.Fatalf("issue bot username code: %v", err)
	}

	authKeyID := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
	keyID := mtproto.AuthKeyIDInt64(authKeyID)
	if err := s.SaveAuthKey(ctx, keyID, make([]byte, 256)); err != nil {
		t.Fatalf("save auth key: %v", err)
	}
	_, err = api.SignInForTestWithLimits(s, authKeyID, netip.MustParseAddr("10.0.0.81"), store.RateLimitConfig{}, &tg.AuthSignInRequest{
		PhoneNumber:   bot.Username,
		PhoneCodeHash: hash,
	})
	var rpc *tgerr.Error
	if !errors.As(err, &rpc) || rpc.Code != 400 || rpc.Message != "BOT_ACCOUNT" {
		t.Fatalf("bot signIn error = %v, want 400 BOT_ACCOUNT", err)
	}

	key, found, err := s.AuthKeyByID(ctx, keyID)
	if err != nil || !found {
		t.Fatalf("read auth key after bot refusal: found=%v err=%v", found, err)
	}
	if key.UserID != 0 || key.PendingUserID != 0 {
		t.Fatalf("auth key after bot refusal = %#v, want unbound with no pending user", key)
	}
}

func TestCheckPasswordRefusesBotBeforePromotion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := openStoreDSN(t)
	bot, _, err := s.CreateBot(ctx, "password_test_bot", "Password bot")
	if err != nil {
		t.Fatalf("create bot: %v", err)
	}
	if err := s.UpsertPassword(ctx, store.UserPassword{
		UserID:   bot.ID,
		Salt1:    make([]byte, 32),
		Salt2:    make([]byte, 32),
		Verifier: make([]byte, 256),
	}); err != nil {
		t.Fatalf("plant bot password verifier: %v", err)
	}
	authKeyID := [8]byte{8, 7, 6, 5, 4, 3, 2, 1}
	keyID := mtproto.AuthKeyIDInt64(authKeyID)
	if err := s.SaveAuthKey(ctx, keyID, make([]byte, 256)); err != nil {
		t.Fatalf("save auth key: %v", err)
	}

	_, err = api.CheckPasswordForTestAsUser(s, bot.ID, authKeyID, netip.MustParseAddr("10.0.0.82"), &tg.AuthCheckPasswordRequest{
		Password: &tg.InputCheckPasswordSRP{},
	})
	var rpc *tgerr.Error
	if !errors.As(err, &rpc) || rpc.Code != 400 || rpc.Message != "BOT_ACCOUNT" {
		t.Fatalf("bot checkPassword error = %v, want 400 BOT_ACCOUNT", err)
	}
	key, found, err := s.AuthKeyByID(ctx, keyID)
	if err != nil || !found {
		t.Fatalf("read auth key after checkPassword refusal: found=%v err=%v", found, err)
	}
	if key.UserID != 0 || key.PendingUserID != 0 {
		t.Fatalf("auth key after checkPassword refusal = %#v, want unbound with no pending user", key)
	}
}

func TestSignInUsernameUnknownIncludesTermsOfService(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := openStoreDSN(t)
	hash, _, err := s.IssueCodeForUsername(ctx, "termsuser")
	if err != nil {
		t.Fatal(err)
	}

	result, err := api.SignInForTestWithLimits(s, [8]byte{1}, netip.MustParseAddr("10.0.0.2"), store.RateLimitConfig{}, &tg.AuthSignInRequest{
		PhoneNumber:   "termsuser",
		PhoneCodeHash: hash,
	})
	if err != nil {
		t.Fatalf("signIn with unknown username: %v", err)
	}
	required, ok := result.(*tg.AuthAuthorizationSignUpRequired)
	if !ok {
		t.Fatalf("result = %T, want *tg.AuthAuthorizationSignUpRequired", result)
	}
	terms, ok := required.GetTermsOfService()
	if !ok {
		t.Fatal("sign-up terms are absent")
	}
	if !terms.GetPopup() {
		t.Fatal("sign-up terms do not require a prompt")
	}
	const termsID = `{"id":"teagram-self-hosted-signup-v1"}`
	id := terms.GetID()
	if got := id.GetData(); got != termsID {
		t.Fatalf("sign-up terms ID = %q, want %q", got, termsID)
	}
	const statement = "Teagram is software. Its authors hold no liability for what operators or users do with a self-hosted Teagram instance. Each instance's operator and its users are responsible for the content on that instance, including sticker and emoji packs users import."
	if got := terms.GetText(); got != statement {
		t.Fatalf("sign-up terms = %q, want %q", got, statement)
	}
}

func TestSignInUsernameUnknownCodeIsBounded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	hash, _, err := s.IssueCodeForUsername(ctx, "bounded")
	if err != nil {
		t.Fatal(err)
	}

	res, err := api.SignInForTestWithLimits(s, [8]byte{1}, netip.MustParseAddr("10.0.0.11"), store.RateLimitConfig{}, &tg.AuthSignInRequest{
		PhoneNumber:   "bounded",
		PhoneCodeHash: hash,
		PhoneCode:     strings.Repeat("x", 512),
	})
	if err != nil {
		t.Fatalf("signIn with unknown username: %v", err)
	}
	if !isAuthSignUpRequired(res) {
		t.Fatalf("result = %T, want *tg.AuthAuthorizationSignUpRequired", res)
	}

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var code string
	if err := pool.QueryRow(ctx, `SELECT code FROM phone_codes WHERE code_hash = $1`, hash).Scan(&code); err != nil {
		t.Fatal(err)
	}
	if len([]byte(code)) > 256 {
		t.Fatalf("stored code length = %d bytes, want at most 256", len([]byte(code)))
	}
}

func TestSignInUsernameUnknownCodeWriteIsIdempotent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	hash, _, err := s.IssueCodeForUsername(ctx, "idempotent")
	if err != nil {
		t.Fatal(err)
	}

	for i, code := range []string{"first-secret", "12345"} {
		res, err := api.SignInForTestWithLimits(s, [8]byte{byte(i + 1)}, netip.MustParseAddr("10.0.0.12"), store.RateLimitConfig{}, &tg.AuthSignInRequest{
			PhoneNumber:   "idempotent",
			PhoneCodeHash: hash,
			PhoneCode:     code,
		})
		if err != nil {
			t.Fatalf("signIn %d: %v", i, err)
		}
		if !isAuthSignUpRequired(res) {
			t.Fatalf("signIn %d result = %T, want *tg.AuthAuthorizationSignUpRequired", i, res)
		}
	}

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var code string
	if err := pool.QueryRow(ctx, `SELECT code FROM phone_codes WHERE code_hash = $1`, hash).Scan(&code); err != nil {
		t.Fatal(err)
	}
	if code != "first-secret" {
		t.Fatalf("stored code = %q, want first-secret", code)
	}
}

func TestSignInUsernameUnknownGeneratedCodeHandoffIsIgnored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	hash, generated, err := s.IssueCodeForUsername(ctx, "generated")
	if err != nil {
		t.Fatal(err)
	}

	handoffs := make([]string, 0, 2)
	for _, candidate := range []string{"00000", "99999", "12345"} {
		if candidate != generated {
			handoffs = append(handoffs, candidate)
		}
	}
	if len(handoffs) < 2 {
		t.Fatalf("generated code %q unexpectedly matched all test handoffs", generated)
	}
	for i, code := range handoffs[:2] {
		res, err := api.SignInForTestWithLimits(s, [8]byte{byte(i + 1)}, netip.MustParseAddr("10.0.0.13"), store.RateLimitConfig{}, &tg.AuthSignInRequest{
			PhoneNumber:   "generated",
			PhoneCodeHash: hash,
			PhoneCode:     code,
		})
		if err != nil {
			t.Fatalf("signIn %d: %v", i, err)
		}
		if !isAuthSignUpRequired(res) {
			t.Fatalf("signIn %d result = %T, want *tg.AuthAuthorizationSignUpRequired", i, res)
		}
	}

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var stored string
	if err := pool.QueryRow(ctx, `SELECT code FROM phone_codes WHERE code_hash = $1`, hash).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != generated {
		t.Fatalf("stored code = %q, want generated code %q after generated-shaped handoffs", stored, generated)
	}
}

func TestSignInUsernameKnownWithVerifierReturnsPasswordNeeded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)

	// Create a username-mode user. CreateUsernameUser does NOT claim the
	// username in the usernames table — the handler is responsible for that.
	user, err := s.CreateUsernameUser(ctx, "testuser", "Test", "User")
	if err != nil {
		t.Fatal(err)
	}

	// Manually claim the username because UpdateUsername rejects changes for
	// login_mode='username' accounts (the handle is the credential).
	if err := api.ClaimUsernameForTest(s, user.ID, "testuser"); err != nil {
		t.Fatal(err)
	}

	// Set a cloud password (verifier).
	if err := s.UpsertPassword(ctx, store.UserPassword{
		UserID:   user.ID,
		Salt1:    []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		Salt2:    []byte{16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1},
		Verifier: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20},
	}); err != nil {
		t.Fatal(err)
	}

	// Issue a code for the username.
	hash, _, err := s.IssueCodeForUsername(ctx, "testuser")
	if err != nil {
		t.Fatal(err)
	}

	// Save the auth key so SetPendingUser succeeds.
	if err := s.SaveAuthKey(ctx, int64(0x1), make([]byte, 256)); err != nil {
		t.Fatal(err)
	}

	addr := netip.MustParseAddr("10.0.0.2")
	cfg := store.RateLimitConfig{} // disabled

	_, err = api.SignInForTestWithLimits(s, [8]byte{1}, addr, cfg, &tg.AuthSignInRequest{
		PhoneNumber:   "testuser",
		PhoneCodeHash: hash,
		PhoneCode:     "", // ignored in username mode
	})
	if !isSessionPasswordNeeded(err) {
		t.Fatalf("signIn with known user + verifier: expected SESSION_PASSWORD_NEEDED, got %v", err)
	}
}

func TestExistingUsernameCanSignInUnderOpenAndInviteModes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	user, err := s.CreateUsernameUser(ctx, "knownuser", "Known", "User")
	if err != nil {
		t.Fatal(err)
	}
	if err := api.ClaimUsernameForTest(s, user.ID, "knownuser"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertPassword(ctx, store.UserPassword{
		UserID: user.ID, Salt1: []byte{1, 2, 3}, Salt2: []byte{4, 5, 6}, Verifier: []byte{7, 8, 9},
	}); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		mode      config.RegistrationMode
		keyID     int64
		authKeyID [8]byte
	}{
		{mode: config.RegistrationOpen, keyID: 1, authKeyID: [8]byte{1}},
		{mode: config.RegistrationInvite, keyID: 2, authKeyID: [8]byte{2}},
	}
	for _, tt := range tests {
		t.Run(string(tt.mode), func(t *testing.T) {
			if err := s.SaveAuthKey(ctx, tt.keyID, make([]byte, 256)); err != nil {
				t.Fatal(err)
			}
			hash, _, err := s.IssueCodeForUsername(ctx, "knownuser")
			if err != nil {
				t.Fatal(err)
			}
			_, err = api.SignInForTestWithRegistrationMode(s, tt.authKeyID, netip.MustParseAddr("10.0.0.73"), store.RateLimitConfig{}, tt.mode, &tg.AuthSignInRequest{
				PhoneNumber: "knownuser", PhoneCodeHash: hash,
			})
			if !isSessionPasswordNeeded(err) {
				t.Fatalf("signIn with %q registration mode: got %v, want SESSION_PASSWORD_NEEDED", tt.mode, err)
			}
		})
	}
}

func TestProvisionedUsernameAccountCompletesSRPLogin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	const handle = "provisioneduser"
	const password = "provisioned-login-password"
	salt1 := make([]byte, 32)
	salt2 := make([]byte, 32)
	for i := range salt1 {
		salt1[i] = byte(i + 1)
		salt2[i] = byte(255 - i)
	}
	verifier, augmentedSalt1, err := gotdsrp.NewSRP(cryptorand.Reader).NewHash([]byte(password), gotdsrp.Input{
		Salt1: salt1,
		Salt2: salt2,
		G:     tsrp.G,
		P:     tsrp.PBytes(),
	})
	if err != nil {
		t.Fatalf("generate SRP verifier: %v", err)
	}
	user, err := s.CreateUsernameAccountWithPassword(ctx, handle, augmentedSalt1, salt2, verifier)
	clear(verifier)
	if err != nil {
		t.Fatalf("create provisioned account: %v", err)
	}

	if err := s.SaveAuthKey(ctx, 1, make([]byte, 256)); err != nil {
		t.Fatalf("save auth key: %v", err)
	}
	hash, _, err := s.IssueCodeForUsername(ctx, handle)
	if err != nil {
		t.Fatalf("issue username login code: %v", err)
	}
	addr := netip.MustParseAddr("10.0.0.71")
	_, err = api.SignInForTestWithLimits(s, [8]byte{1}, addr, store.RateLimitConfig{}, &tg.AuthSignInRequest{
		PhoneNumber:   handle,
		PhoneCodeHash: hash,
	})
	if !isSessionPasswordNeeded(err) {
		t.Fatalf("signIn error = %v, want SESSION_PASSWORD_NEEDED", err)
	}

	h := api.SharedHandlersForTest(s)
	var getPasswordBuf bin.Buffer
	if err := (&tg.AccountGetPasswordRequest{}).Encode(&getPasswordBuf); err != nil {
		t.Fatalf("encode getPassword: %v", err)
	}
	passwordResult, err := api.HandleGetPassword(h, &mtproto.Request{Ctx: ctx, AuthKeyID: [8]byte{1}, Buf: &getPasswordBuf})
	if err != nil {
		t.Fatalf("getPassword: %v", err)
	}
	passwordState, ok := passwordResult.(*tg.AccountPassword)
	if !ok || !passwordState.HasPassword {
		t.Fatalf("getPassword result = %T, want password state with a password", passwordResult)
	}
	srpB, ok := passwordState.GetSRPB()
	if !ok || len(srpB) == 0 {
		t.Fatal("getPassword returned no SRP challenge")
	}
	proof, err := gotdauth.PasswordHash([]byte(password), passwordState.SRPID, srpB, passwordState.SecureRandom, passwordState.CurrentAlgo)
	if err != nil {
		t.Fatalf("generate SRP proof: %v", err)
	}
	var checkPasswordBuf bin.Buffer
	if err := (&tg.AuthCheckPasswordRequest{Password: proof}).Encode(&checkPasswordBuf); err != nil {
		t.Fatalf("encode checkPassword: %v", err)
	}
	checkPassword := &mtproto.Request{Ctx: ctx, AuthKeyID: [8]byte{1}, Buf: &checkPasswordBuf}
	loginResult, err := api.HandleCheckPassword(h, checkPassword)
	if err != nil {
		t.Fatalf("checkPassword: %v", err)
	}
	authorization, ok := loginResult.(*tg.AuthAuthorization)
	if !ok {
		t.Fatalf("checkPassword result = %T, want *tg.AuthAuthorization", loginResult)
	}
	loggedIn, ok := authorization.User.(*tg.User)
	if !ok || loggedIn.ID != user.ID {
		t.Fatalf("authorized user = %T %#v, want account %d", authorization.User, authorization.User, user.ID)
	}
	if got := checkPassword.SignedInUser(); got != loggedIn.ID {
		t.Fatalf("checkPassword recorded user %d on its request, want %d", got, loggedIn.ID)
	}
}

func TestSignInUsernameChannelTreatedAsUnknown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)

	// Count users before.
	before := countUsers(t, dsn)

	// Create a user first (required as channel creator).
	creator, err := s.CreateUser(ctx, "+15551297001")
	if err != nil {
		t.Fatal(err)
	}

	// Create a channel and claim a username for it.
	ch, err := s.CreateChannel(ctx, creator.ID, "Channel", "About", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimChannelUsername(ctx, ch.ID, "channelx"); err != nil {
		t.Fatal(err)
	}

	// Issue a code for the username.
	hash, _, err := s.IssueCodeForUsername(ctx, "channelx")
	if err != nil {
		t.Fatal(err)
	}

	addr := netip.MustParseAddr("10.0.0.3")
	cfg := store.RateLimitConfig{}

	res, err := api.SignInForTestWithLimits(s, [8]byte{1}, addr, cfg, &tg.AuthSignInRequest{
		PhoneNumber:   "channelx",
		PhoneCodeHash: hash,
		PhoneCode:     "",
	})
	if err != nil {
		t.Fatalf("signIn with channel username: expected no error, got %v", err)
	}
	if !isAuthSignUpRequired(res) {
		t.Fatalf("result = %T, want *tg.AuthAuthorizationSignUpRequired", res)
	}

	// No user row created for the signIn attempt (creator was already counted).
	after := countUsers(t, dsn)
	if after != before+1 {
		t.Errorf("users table grew from %d to %d — channel username must not create a new user row", before, after)
	}
}

func TestSignInUsernameInvalidHash(t *testing.T) {
	t.Parallel()
	s := openStore(t)

	addr := netip.MustParseAddr("10.0.0.4")
	cfg := store.RateLimitConfig{}

	_, err := api.SignInForTestWithLimits(s, [8]byte{1}, addr, cfg, &tg.AuthSignInRequest{
		PhoneNumber:   "alice",
		PhoneCodeHash: "invalid-hash",
		PhoneCode:     "",
	})
	if !isPhoneCodeInvalid(err) {
		t.Fatalf("signIn with invalid hash: expected PHONE_CODE_INVALID, got %v", err)
	}
}

func TestSignInUsernameExpiredHash(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)

	// Issue a code for the username.
	hash, _, err := s.IssueCodeForUsername(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}

	// Age the code past expiry.
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	_, err = pool.Exec(ctx, "UPDATE phone_codes SET expires_at = '2020-01-01' WHERE code_hash = $1", hash)
	if err != nil {
		t.Fatal(err)
	}

	addr := netip.MustParseAddr("10.0.0.5")
	cfg := store.RateLimitConfig{}

	_, err = api.SignInForTestWithLimits(s, [8]byte{1}, addr, cfg, &tg.AuthSignInRequest{
		PhoneNumber:   "alice",
		PhoneCodeHash: hash,
		PhoneCode:     "",
	})
	var rpc *tgerr.Error
	if !errors.As(err, &rpc) {
		t.Fatalf("signIn with expired hash: expected RPC error, got %v", err)
	}
	if rpc.Code != 400 {
		t.Errorf("got code %d, want 400", rpc.Code)
	}
	if rpc.Message != "PHONE_CODE_INVALID" {
		t.Errorf("got message %q, want PHONE_CODE_INVALID", rpc.Message)
	}
}

func TestSignInUsernameCaseInsensitive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)

	// Create a username-mode user.
	user, err := s.CreateUsernameUser(ctx, "ab", "Test", "User")
	if err != nil {
		t.Fatal(err)
	}
	// Claim the username directly (UpdateUsername rejects for login_mode='username').
	if err := s.ClaimUsername(ctx, user.ID, "ab"); err != nil {
		t.Fatal(err)
	}

	// Set a cloud password.
	if err := s.UpsertPassword(ctx, store.UserPassword{
		UserID:   user.ID,
		Salt1:    []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		Salt2:    []byte{16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1},
		Verifier: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20},
	}); err != nil {
		t.Fatal(err)
	}

	// Issue a code for the username (lowercase).
	hash, _, err := s.IssueCodeForUsername(ctx, "ab")
	if err != nil {
		t.Fatal(err)
	}

	// Save the auth key.
	if err := s.SaveAuthKey(ctx, int64(0x1), make([]byte, 256)); err != nil {
		t.Fatal(err)
	}

	addr := netip.MustParseAddr("10.0.0.7")
	cfg := store.RateLimitConfig{}

	// signIn with mixed case — should resolve the same user.
	_, err = api.SignInForTestWithLimits(s, [8]byte{1}, addr, cfg, &tg.AuthSignInRequest{
		PhoneNumber:   "Ab",
		PhoneCodeHash: hash,
		PhoneCode:     "",
	})
	if !isSessionPasswordNeeded(err) {
		t.Fatalf("signIn with mixed-case username: expected SESSION_PASSWORD_NEEDED, got %v", err)
	}
}

func TestSignInReservedUsernameHolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)

	user, err := s.CreateUsernameUser(ctx, "me", "Reserved", "User")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimUsername(ctx, user.ID, "me"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertPassword(ctx, store.UserPassword{
		UserID:   user.ID,
		Salt1:    []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		Salt2:    []byte{16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1},
		Verifier: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveAuthKey(ctx, int64(0x1), make([]byte, 256)); err != nil {
		t.Fatal(err)
	}

	addr := netip.MustParseAddr("10.0.0.8")
	sent, err := api.SendCodeForTest(s, addr, store.SendCodeIPLimits{}, "ME")
	if err != nil {
		t.Fatalf("sendCode for reserved handle: %v", err)
	}
	sentCode, ok := sent.(*tg.AuthSentCode)
	if !ok {
		t.Fatalf("sendCode result = %T, want *tg.AuthSentCode", sent)
	}

	_, err = api.SignInForTestWithLimits(s, [8]byte{1}, addr, store.RateLimitConfig{}, &tg.AuthSignInRequest{
		PhoneNumber:   "Me",
		PhoneCodeHash: sentCode.PhoneCodeHash,
	})
	if !isSessionPasswordNeeded(err) {
		t.Fatalf("signIn for reserved handle: got %v, want SESSION_PASSWORD_NEEDED", err)
	}
}

func TestSignInUsernameProvisionalNoVerifier(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)

	// Create a username-mode user without a cloud password.
	user, err := s.CreateUsernameUser(ctx, "provis", "Provisional", "User")
	if err != nil {
		t.Fatal(err)
	}
	// Claim the username directly (UpdateUsername rejects for login_mode='username').
	if err := s.ClaimUsername(ctx, user.ID, "provis"); err != nil {
		t.Fatal(err)
	}

	// Save the auth key.
	if err := s.SaveAuthKey(ctx, int64(0x1), make([]byte, 256)); err != nil {
		t.Fatal(err)
	}

	// Issue a code for the username.
	hash, _, err := s.IssueCodeForUsername(ctx, "provis")
	if err != nil {
		t.Fatal(err)
	}

	addr := netip.MustParseAddr("10.0.0.8")
	cfg := store.RateLimitConfig{}

	// signIn with a provisional user (no verifier) should return an error.
	_, err = api.SignInForTestWithLimits(s, [8]byte{1}, addr, cfg, &tg.AuthSignInRequest{
		PhoneNumber:   "provis",
		PhoneCodeHash: hash,
		PhoneCode:     "",
	})
	if err == nil {
		t.Fatal("signIn with provisional user: expected error, got nil")
	}
}

// TestSignInUsernameUnknownNoUserCreated is the M7 test requirement: the
// authorizationSignUpRequired path must not silently create a user row.
func TestSignInUsernameUnknownNoUserCreated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)

	// Count users before.
	before := countUsers(t, dsn)

	addr := netip.MustParseAddr("10.0.0.9")
	cfg := store.RateLimitConfig{}

	// signIn with an unknown username and a valid hash (issued for the same
	// identifier) — the handler must return authorizationSignUpRequired without
	// calling CreateUser.
	hash, _, err := s.IssueCodeForUsername(ctx, "nonexist")
	if err != nil {
		t.Fatal(err)
	}

	res, err := api.SignInForTestWithLimits(s, [8]byte{1}, addr, cfg, &tg.AuthSignInRequest{
		PhoneNumber:   "nonexist",
		PhoneCodeHash: hash,
		PhoneCode:     "",
	})
	if err != nil {
		t.Fatalf("signIn with unknown username: expected no error, got %v", err)
	}
	if !isAuthSignUpRequired(res) {
		t.Fatalf("result = %T, want *tg.AuthAuthorizationSignUpRequired", res)
	}

	// Database-level assertion: no row was written to users.
	after := countUsers(t, dsn)
	if after != before {
		t.Errorf("users table grew from %d to %d — signIn must not create a user for unknown username", before, after)
	}
}
