package api

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	gotdsrp "github.com/gotd/td/crypto/srp"
	gotdauth "github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	tsrp "github.com/teagramhq/teagram-server/internal/srp"
	"github.com/teagramhq/teagram-server/internal/store"
)

const rejectLogPassword = "rejection-log-password"

// rejectLogFixture is a user with a real SRP password and a pending login on
// authKeyID, so a checkPassword call reaches the proof path.
type rejectLogFixture struct {
	user      store.User
	authKeyID [8]byte
	store     *store.Store
	dsn       string
	// secrets are the stored password-derived values no log line may carry.
	secrets map[string][]byte
}

// waitForRejectLogWindowEnd blocks until the database clock is past the latest
// fixed-window deadline, so the next attempt opens a fresh window. It waits on
// the deadline the database issued, not on a fixed offset from the test's start,
// and it runs after the burst that the window must cover. Aging the row instead
// would start the next window before the logged deadline, which the log reads
// as an overlap, not as a new window.
func waitForRejectLogWindowEnd(t *testing.T, dsn string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to wait for window end: %v", err)
	}
	defer func() {
		if err := conn.Close(ctx); err != nil {
			t.Errorf("close window-end connection: %v", err)
		}
	}()
	for {
		var ended bool
		if err := conn.QueryRow(ctx, `SELECT now() > COALESCE(max(expires_at), now()) FROM rate_limits`).Scan(&ended); err != nil {
			t.Fatalf("read window deadline: %v", err)
		}
		if ended {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("window did not end: %v", ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func openRejectLogStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	ctx := context.Background()
	dsn := pgtest.DSN(t)
	s, err := store.Open(ctx, dsn, pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return s, dsn
}

func newRejectLogFixture(t *testing.T, phone string, keyByte byte) rejectLogFixture {
	t.Helper()
	ctx := context.Background()
	s, dsn := openRejectLogStore(t)

	user, err := s.CreateUser(ctx, phone)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	salt1 := make([]byte, 32)
	salt2 := make([]byte, 32)
	for i := range salt1 {
		salt1[i] = byte(i + 1)
		salt2[i] = byte(255 - i)
	}
	verifier, augmentedSalt1, err := gotdsrp.NewSRP(cryptorand.Reader).NewHash([]byte(rejectLogPassword), gotdsrp.Input{
		Salt1: salt1,
		Salt2: salt2,
		G:     tsrp.G,
		P:     tsrp.PBytes(),
	})
	if err != nil {
		t.Fatalf("generate verifier: %v", err)
	}
	if err := s.UpsertPassword(ctx, store.UserPassword{
		UserID:   user.ID,
		Salt1:    augmentedSalt1,
		Salt2:    salt2,
		Verifier: verifier,
	}); err != nil {
		t.Fatalf("upsert password: %v", err)
	}

	authKeyID := [8]byte{1, 2, 3, 4, 5, 6, 7, keyByte}
	keyID := mtproto.AuthKeyIDInt64(authKeyID)
	if err := s.SaveAuthKey(ctx, keyID, make([]byte, 256)); err != nil {
		t.Fatalf("save auth key: %v", err)
	}
	if err := s.SetPendingUser(ctx, keyID, user.ID); err != nil {
		t.Fatalf("set pending user: %v", err)
	}
	return rejectLogFixture{
		user:      user,
		authKeyID: authKeyID,
		store:     s,
		dsn:       dsn,
		secrets: map[string][]byte{
			"verifier":  verifier,
			"augmented": augmentedSalt1,
			"salt2":     salt2,
			"password":  []byte(rejectLogPassword),
		},
	}
}

// rejectLogHandler returns a handler whose log lines land in logs.
func rejectLogHandler(s *store.Store, logs *strings.Builder) *handlers {
	h := testHandlers(s)
	h.log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	return h
}

// checkPasswordCall runs handleCheckPassword for r with the given proof.
func checkPasswordCall(t *testing.T, h *handlers, r *mtproto.Request, proof *tg.InputCheckPasswordSRP) error {
	t.Helper()
	var body bin.Buffer
	if err := (&tg.AuthCheckPasswordRequest{Password: proof}).Encode(&body); err != nil {
		t.Fatalf("encode checkPassword: %v", err)
	}
	r.Buf = &body
	_, err := h.handleCheckPassword(r)
	return err
}

// srpIDZeroProof is a proof against a challenge that was never issued, so it
// fails with SRP_ID_INVALID after the limiters have run. Its A and M1 are
// non-zero, so the no-secrets checks see distinctive bytes.
func srpIDZeroProof() *tg.InputCheckPasswordSRP {
	return &tg.InputCheckPasswordSRP{SRPID: 0, A: filledBytes(0xA5, 256), M1: filledBytes(0x5A, 32)}
}

func filledBytes(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}

// issueRejectLogChallenge runs account.getPassword for the pending login and
// returns the challenge a client would prove against.
func issueRejectLogChallenge(t *testing.T, h *handlers, fx rejectLogFixture) *tg.AccountPassword {
	t.Helper()
	var body bin.Buffer
	if err := (&tg.AccountGetPasswordRequest{}).Encode(&body); err != nil {
		t.Fatalf("encode getPassword: %v", err)
	}
	result, err := h.handleGetPassword(&mtproto.Request{
		Ctx: context.Background(), AuthKeyID: fx.authKeyID, ClientAddr: netip.Addr{}, Buf: &body,
	})
	if err != nil {
		t.Fatalf("getPassword: %v", err)
	}
	challenge, ok := result.(*tg.AccountPassword)
	if !ok || challenge.SRPID == 0 {
		t.Fatalf("getPassword returned %T, want an issued challenge", result)
	}
	return challenge
}

// wrongPasswordProof proves a password other than rejectLogPassword against
// challenge: the SRP proof is well formed, so it fails as a false proof.
func wrongPasswordProof(t *testing.T, challenge *tg.AccountPassword) *tg.InputCheckPasswordSRP {
	t.Helper()
	srpB, ok := challenge.GetSRPB()
	if !ok {
		t.Fatal("challenge has no SRP B")
	}
	proof, err := gotdauth.PasswordHash([]byte("not-the-password"), challenge.SRPID, srpB, challenge.SecureRandom, challenge.CurrentAlgo)
	if err != nil {
		t.Fatalf("compute proof: %v", err)
	}
	return proof
}

// rejectLines returns the log lines written for a rejected checkPassword.
func rejectLines(logs string) []string {
	var out []string
	for line := range strings.SplitSeq(logs, "\n") {
		if strings.Contains(line, "check password rejected") {
			out = append(out, line)
		}
	}
	return out
}

// assertNoSecretMaterial fails when logs carry any secret in raw, hex, base64 or
// the fmt rendering a slog.Any of the bytes produces, such as "[165 165 ...]".
// It names the secret that leaked and never prints the captured log, so a
// failure does not copy the leaked bytes into CI output.
func assertNoSecretMaterial(t *testing.T, logs string, secrets map[string][]byte) {
	t.Helper()
	for name, b := range secrets {
		if len(b) == 0 {
			t.Fatalf("secret %s is empty; the check would pass trivially", name)
		}
		for _, form := range []string{string(b), hex.EncodeToString(b), base64.StdEncoding.EncodeToString(b), fmt.Sprintf("%v", b)} {
			if strings.Contains(logs, form) {
				t.Fatalf("captured log holds %s material", name)
			}
		}
	}
}

// requireLineCount fails unless exactly want rejection lines were written. It
// reports counts, not the lines, for the same reason assertNoSecretMaterial
// does.
func requireLineCount(t *testing.T, lines []string, want int) {
	t.Helper()
	if len(lines) != want {
		t.Fatalf("got %d rejection lines, want %d", len(lines), want)
	}
}

// requireContains fails unless line carries every fragment in want.
func requireContains(t *testing.T, line string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(line, w) {
			t.Fatalf("rejection line lacks %q", w)
		}
	}
}

func withProofSecrets(secrets map[string][]byte, proof *tg.InputCheckPasswordSRP) map[string][]byte {
	out := maps.Clone(secrets)
	out["A"] = proof.A
	out["M1"] = proof.M1
	return out
}

func TestCheckPasswordLogsFalseProofWithoutSecrets(t *testing.T) {
	t.Parallel()
	fx := newRejectLogFixture(t, "+15551298101", 1)
	var logs strings.Builder
	h := rejectLogHandler(fx.store, &logs)

	challenge := issueRejectLogChallenge(t, h, fx)
	proof := wrongPasswordProof(t, challenge)
	err := checkPasswordCall(t, h, &mtproto.Request{Ctx: context.Background(), AuthKeyID: fx.authKeyID}, proof)
	if !tgerr.Is(err, "PASSWORD_HASH_INVALID") {
		t.Fatalf("wrong password = %v, want PASSWORD_HASH_INVALID", err)
	}

	lines := rejectLines(logs.String())
	requireLineCount(t, lines, 1)
	requireContains(t, lines[0], "outcome=false_proof", "user_id="+strconv.FormatInt(fx.user.ID, 10), "listener=tailnet")
	assertNoSecretMaterial(t, logs.String(), withProofSecrets(fx.secrets, proof))
}

// TestCheckPasswordProductionLimitLogsFiveFalseProofsThenRateLimited runs the
// threat model's example at the production limits: five wrong proofs, each
// against a fresh challenge, then a sixth attempt the account limiter denies.
// Every outcome is logged, and no proof or stored secret reaches the log.
func TestCheckPasswordProductionLimitLogsFiveFalseProofsThenRateLimited(t *testing.T) {
	t.Parallel()
	fx := newRejectLogFixture(t, "+15551298110", 10)
	var logs strings.Builder
	h := rejectLogHandler(fx.store, &logs)
	limits := config.DefaultRateLimits()
	h.rateLimitCheckPassword = limits.CheckPassword
	h.rateLimitCheckPasswordIP = limits.CheckPasswordIP

	secrets := maps.Clone(fx.secrets)
	addr := netip.MustParseAddr("192.0.2.110")
	const attempts = 6
	for i := range attempts {
		challenge := issueRejectLogChallenge(t, h, fx)
		proof := wrongPasswordProof(t, challenge)
		n := strconv.Itoa(i + 1)
		secrets["A"+n] = proof.A
		secrets["M1-"+n] = proof.M1

		err := checkPasswordCall(t, h, &mtproto.Request{
			Ctx: context.Background(), AuthKeyID: fx.authKeyID, ClientAddr: addr,
			RateLimitListener: store.RateLimitListenerPublic,
		}, proof)
		if i < attempts-1 {
			if !tgerr.Is(err, "PASSWORD_HASH_INVALID") {
				t.Fatalf("attempt %d = %v, want PASSWORD_HASH_INVALID", i+1, err)
			}
			continue
		}
		if _, ok := tgerr.AsFloodWait(err); !ok {
			t.Fatalf("attempt %d = %v, want FLOOD_WAIT", i+1, err)
		}
	}

	lines := rejectLines(logs.String())
	requireLineCount(t, lines, attempts)
	for _, line := range lines[:attempts-1] {
		requireContains(t, line, "outcome=false_proof", "listener=public")
	}
	requireContains(t, lines[attempts-1], "outcome=rate_limited", "limiter=account", "suppressed=0")
	if secs := waitSecondsOf(t, lines[attempts-1]); secs < 1 || secs > int(limits.CheckPassword.Window/time.Second) {
		t.Fatalf("wait_seconds=%d, want within the production window", secs)
	}
	assertNoSecretMaterial(t, logs.String(), secrets)
}

func TestCheckPasswordLogsNoPasswordRowWithoutSecrets(t *testing.T) {
	t.Parallel()
	fx := newRejectLogFixture(t, "+15551298102", 2)
	var logs strings.Builder
	h := rejectLogHandler(fx.store, &logs)

	challenge := issueRejectLogChallenge(t, h, fx)
	proof := wrongPasswordProof(t, challenge)
	if _, err := fx.store.DeletePassword(context.Background(), fx.user.ID); err != nil {
		t.Fatalf("delete password: %v", err)
	}
	err := checkPasswordCall(t, h, &mtproto.Request{Ctx: context.Background(), AuthKeyID: fx.authKeyID}, proof)
	if !tgerr.Is(err, "PASSWORD_HASH_INVALID") {
		t.Fatalf("no password row = %v, want PASSWORD_HASH_INVALID", err)
	}

	lines := rejectLines(logs.String())
	requireLineCount(t, lines, 1)
	requireContains(t, lines[0], "outcome=no_password")
	assertNoSecretMaterial(t, logs.String(), withProofSecrets(fx.secrets, proof))
}

func TestCheckPasswordLogsInvalidSRPIDWithoutSecrets(t *testing.T) {
	t.Parallel()
	fx := newRejectLogFixture(t, "+15551298103", 3)
	var logs strings.Builder
	h := rejectLogHandler(fx.store, &logs)

	proof := srpIDZeroProof()
	err := checkPasswordCall(t, h, &mtproto.Request{Ctx: context.Background(), AuthKeyID: fx.authKeyID}, proof)
	if !tgerr.Is(err, "SRP_ID_INVALID") {
		t.Fatalf("unissued challenge = %v, want SRP_ID_INVALID", err)
	}

	lines := rejectLines(logs.String())
	requireLineCount(t, lines, 1)
	requireContains(t, lines[0], "outcome=srp_id_invalid")
	assertNoSecretMaterial(t, logs.String(), withProofSecrets(fx.secrets, proof))
}

func TestCheckPasswordLogsAccountRateLimitOncePerWindow(t *testing.T) {
	t.Parallel()
	fx := newRejectLogFixture(t, "+15551298104", 4)
	var logs strings.Builder
	h := rejectLogHandler(fx.store, &logs)
	h.rateLimitCheckPassword = store.RateLimitConfig{Limit: 1, Window: 10 * time.Second}
	proof := srpIDZeroProof()

	// The first attempt spends the only token on SRP_ID_INVALID. The next two
	// are denied by the account limiter; only the first denial writes a line.
	first := checkPasswordCall(t, h, &mtproto.Request{Ctx: context.Background(), AuthKeyID: fx.authKeyID}, proof)
	if !tgerr.Is(first, "SRP_ID_INVALID") {
		t.Fatalf("first attempt = %v, want SRP_ID_INVALID", first)
	}
	second := checkPasswordCall(t, h, &mtproto.Request{Ctx: context.Background(), AuthKeyID: fx.authKeyID}, proof)
	if _, ok := tgerr.AsFloodWait(second); !ok {
		t.Fatalf("second attempt = %v, want FLOOD_WAIT", second)
	}
	third := checkPasswordCall(t, h, &mtproto.Request{Ctx: context.Background(), AuthKeyID: fx.authKeyID}, proof)
	if _, ok := tgerr.AsFloodWait(third); !ok {
		t.Fatalf("third attempt = %v, want FLOOD_WAIT", third)
	}

	lines := rejectLines(logs.String())
	requireLineCount(t, lines, 2)
	requireContains(t, lines[1], "outcome=rate_limited", "limiter=account", "suppressed=0", "listener=tailnet")
	if secs := waitSecondsOf(t, lines[1]); secs < 1 || secs > 10 {
		t.Fatalf("wait_seconds=%d, want within the 10s window", secs)
	}
	assertNoSecretMaterial(t, logs.String(), withProofSecrets(fx.secrets, proof))
}

// TestCheckPasswordRateLimitedLineCarriesSuppressedCount drives a real fixed
// window through the handler. It checks the first rate_limited line of a burst,
// the count carried by the first line of the next window, and that the next
// window's first denial is not swallowed.
func TestCheckPasswordRateLimitedLineCarriesSuppressedCount(t *testing.T) {
	t.Parallel()
	fx := newRejectLogFixture(t, "+15551298108", 8)
	var logs strings.Builder
	h := rejectLogHandler(fx.store, &logs)
	window := 2 * time.Second
	h.rateLimitCheckPassword = store.RateLimitConfig{Limit: 1, Window: window}
	proof := srpIDZeroProof()
	call := func() error {
		return checkPasswordCall(t, h, &mtproto.Request{Ctx: context.Background(), AuthKeyID: fx.authKeyID}, proof)
	}

	// Window one: the token is spent, then a burst of three denials.
	if err := call(); !tgerr.Is(err, "SRP_ID_INVALID") {
		t.Fatalf("window one spend = %v, want SRP_ID_INVALID", err)
	}
	for i := range 3 {
		if _, ok := tgerr.AsFloodWait(call()); !ok {
			t.Fatalf("burst denial %d was not FLOOD_WAIT", i+1)
		}
	}

	// Wait out the window, then spend the next window's token.
	waitForRejectLogWindowEnd(t, fx.dsn)
	if err := call(); !tgerr.Is(err, "SRP_ID_INVALID") {
		t.Fatalf("window two spend = %v, want SRP_ID_INVALID", err)
	}
	if _, ok := tgerr.AsFloodWait(call()); !ok {
		t.Fatal("window two denial was not FLOOD_WAIT")
	}

	lines := rejectLines(logs.String())
	requireLineCount(t, lines, 4)
	requireContains(t, lines[1], "outcome=rate_limited", "suppressed=0")
	requireContains(t, lines[3], "outcome=rate_limited", "suppressed=2")
	assertNoSecretMaterial(t, logs.String(), withProofSecrets(fx.secrets, proof))
}

func TestCheckPasswordLogsIPRateLimitOnPublicListener(t *testing.T) {
	t.Parallel()
	fx := newRejectLogFixture(t, "+15551298105", 5)
	var logs strings.Builder
	h := rejectLogHandler(fx.store, &logs)
	h.rateLimitCheckPasswordIP = store.RateLimitConfig{Limit: 1, Window: 10 * time.Second}
	proof := srpIDZeroProof()

	addr := netip.MustParseAddr("192.0.2.55")
	public := func() *mtproto.Request {
		return &mtproto.Request{
			Ctx: context.Background(), AuthKeyID: fx.authKeyID, ClientAddr: addr,
			RateLimitListener: store.RateLimitListenerPublic,
		}
	}
	if err := checkPasswordCall(t, h, public(), proof); !tgerr.Is(err, "SRP_ID_INVALID") {
		t.Fatalf("first public attempt = %v, want SRP_ID_INVALID", err)
	}
	if _, ok := tgerr.AsFloodWait(checkPasswordCall(t, h, public(), proof)); !ok {
		t.Fatal("second public attempt was not FLOOD_WAIT")
	}

	lines := rejectLines(logs.String())
	requireLineCount(t, lines, 2)
	requireContains(t, lines[1], "outcome=rate_limited", "limiter=ip", "listener=public")
	assertNoSecretMaterial(t, logs.String(), withProofSecrets(fx.secrets, proof))
}

// TestCheckPasswordTailnetSkipsIPLimiter checks that a tailnet request is never
// held by the IP limiter, even with that limiter configured. Each attempt reaches
// the proof check, and no line names the ip limiter.
func TestCheckPasswordTailnetSkipsIPLimiter(t *testing.T) {
	t.Parallel()
	fx := newRejectLogFixture(t, "+15551298112", 12)
	var logs strings.Builder
	h := rejectLogHandler(fx.store, &logs)
	h.rateLimitCheckPassword = store.RateLimitConfig{Limit: 100, Window: time.Minute}
	h.rateLimitCheckPasswordIP = store.RateLimitConfig{Limit: 1, Window: 10 * time.Second}
	proof := srpIDZeroProof()

	tailnet := func() *mtproto.Request {
		r := &mtproto.Request{Ctx: context.Background(), AuthKeyID: fx.authKeyID, ClientAddr: netip.MustParseAddr("192.0.2.77")}
		mtproto.MarkRequestTailnetForTesting(r)
		return r
	}
	for i := range 2 {
		if err := checkPasswordCall(t, h, tailnet(), proof); !tgerr.Is(err, "SRP_ID_INVALID") {
			t.Fatalf("tailnet attempt %d = %v, want SRP_ID_INVALID", i+1, err)
		}
	}

	// Report only that the check fired. The log buffer holds the request's
	// outcome and may hold leaked material, so it is never printed.
	if strings.Contains(logs.String(), "limiter=ip") {
		t.Fatal("tailnet request was limited by the ip limiter")
	}
	lines := rejectLines(logs.String())
	requireLineCount(t, lines, 2)
	for _, line := range lines {
		requireContains(t, line, "outcome=srp_id_invalid", "listener=tailnet")
	}
	assertNoSecretMaterial(t, logs.String(), withProofSecrets(fx.secrets, proof))
}

// TestCheckPasswordLogsUnparseableAddressFloodWait covers the third FLOOD_WAIT
// exit: a public request whose client address cannot be bucketed is refused by
// reserveRateLimitIP as an error, not a denial, and must still be logged.
func TestCheckPasswordLogsUnparseableAddressFloodWait(t *testing.T) {
	t.Parallel()
	fx := newRejectLogFixture(t, "+15551298106", 6)
	var logs strings.Builder
	h := rejectLogHandler(fx.store, &logs)
	h.rateLimitCheckPasswordIP = store.RateLimitConfig{Limit: 1, Window: 10 * time.Second}
	proof := srpIDZeroProof()

	err := checkPasswordCall(t, h, &mtproto.Request{
		Ctx: context.Background(), AuthKeyID: fx.authKeyID, RateLimitListener: store.RateLimitListenerPublic,
	}, proof)
	if d, ok := tgerr.AsFloodWait(err); !ok || d != 10*time.Second {
		t.Fatalf("unparseable address = (%v, %v), want FLOOD_WAIT_10", d, err)
	}

	lines := rejectLines(logs.String())
	requireLineCount(t, lines, 1)
	requireContains(t, lines[0], "outcome=rate_limited", "limiter=ip", "wait_seconds=10", "listener=public")
	assertNoSecretMaterial(t, logs.String(), withProofSecrets(fx.secrets, proof))
}

// TestCheckPasswordUnparseableAddressRepeatsShareOneLine checks that repeated
// unparseable-address denials in one fixed window write one line. That exit has
// no store window, so its deadline is the next boundary of the configured window.
// The hour-long window keeps a boundary out of the test's own run time.
func TestCheckPasswordUnparseableAddressRepeatsShareOneLine(t *testing.T) {
	t.Parallel()
	fx := newRejectLogFixture(t, "+15551298109", 9)
	var logs strings.Builder
	h := rejectLogHandler(fx.store, &logs)
	h.rateLimitCheckPasswordIP = store.RateLimitConfig{Limit: 1, Window: time.Hour}
	proof := srpIDZeroProof()
	public := func() *mtproto.Request {
		return &mtproto.Request{
			Ctx: context.Background(), AuthKeyID: fx.authKeyID, RateLimitListener: store.RateLimitListenerPublic,
		}
	}

	for i := range 3 {
		if _, ok := tgerr.AsFloodWait(checkPasswordCall(t, h, public(), proof)); !ok {
			t.Fatalf("unparseable-address attempt %d was not FLOOD_WAIT", i+1)
		}
	}

	lines := rejectLines(logs.String())
	requireLineCount(t, lines, 1)
	requireContains(t, lines[0], "outcome=rate_limited", "limiter=ip", "wait_seconds=3600", "suppressed=0")
	assertNoSecretMaterial(t, logs.String(), withProofSecrets(fx.secrets, proof))
}

// TestUpdatePasswordSettingsRejectedProofLogsNothing keeps the shared proof path
// quiet for account.updatePasswordSettings: its rejected proof is not a
// checkPassword outcome and must not write a line.
func TestUpdatePasswordSettingsRejectedProofLogsNothing(t *testing.T) {
	t.Parallel()
	fx := newRejectLogFixture(t, "+15551298107", 7)
	var logs strings.Builder
	h := rejectLogHandler(fx.store, &logs)
	proof := srpIDZeroProof()

	var body bin.Buffer
	req := &tg.AccountUpdatePasswordSettingsRequest{Password: proof}
	if err := req.Encode(&body); err != nil {
		t.Fatalf("encode updatePasswordSettings: %v", err)
	}
	_, err := h.handleUpdatePasswordSettings(&mtproto.Request{
		Ctx: context.Background(), UserID: fx.user.ID, AuthKeyID: fx.authKeyID, Buf: &body,
	})
	if !tgerr.Is(err, "SRP_ID_INVALID") {
		t.Fatalf("updatePasswordSettings = %v, want SRP_ID_INVALID", err)
	}
	requireLineCount(t, rejectLines(logs.String()), 0)
	assertNoSecretMaterial(t, logs.String(), withProofSecrets(fx.secrets, proof))
}

// TestCheckPasswordListenersShareOneSuppressedLine runs the account limiter's
// denials through two listeners' handlers on one store. Both listeners deny the
// same account window, so they must share one rate_limited line and one count.
func TestCheckPasswordListenersShareOneSuppressedLine(t *testing.T) {
	t.Parallel()
	fx := newRejectLogFixture(t, "+15551298111", 11)
	var logs strings.Builder
	tailnet := rejectLogHandler(fx.store, &logs)
	public := rejectLogHandler(fx.store, &logs)
	const window = 2 * time.Second
	tailnet.rateLimitCheckPassword = store.RateLimitConfig{Limit: 1, Window: window}
	public.rateLimitCheckPassword = store.RateLimitConfig{Limit: 1, Window: window}
	proof := srpIDZeroProof()
	onTailnet := func() *mtproto.Request {
		return &mtproto.Request{Ctx: context.Background(), AuthKeyID: fx.authKeyID}
	}
	onPublic := func() *mtproto.Request {
		return &mtproto.Request{
			Ctx: context.Background(), AuthKeyID: fx.authKeyID, ClientAddr: netip.MustParseAddr("192.0.2.211"),
			RateLimitListener: store.RateLimitListenerPublic,
		}
	}

	if err := checkPasswordCall(t, tailnet, onTailnet(), proof); !tgerr.Is(err, "SRP_ID_INVALID") {
		t.Fatalf("tailnet spend = %v, want SRP_ID_INVALID", err)
	}
	if _, ok := tgerr.AsFloodWait(checkPasswordCall(t, public, onPublic(), proof)); !ok {
		t.Fatal("public denial was not FLOOD_WAIT")
	}
	if _, ok := tgerr.AsFloodWait(checkPasswordCall(t, tailnet, onTailnet(), proof)); !ok {
		t.Fatal("tailnet denial was not FLOOD_WAIT")
	}
	if _, ok := tgerr.AsFloodWait(checkPasswordCall(t, public, onPublic(), proof)); !ok {
		t.Fatal("second public denial was not FLOOD_WAIT")
	}

	// Two rate_limited denials on each listener ran in one window: the first
	// wrote, and the other three were counted into the next line.
	lines := rejectLines(logs.String())
	requireLineCount(t, lines, 2)
	requireContains(t, lines[1], "outcome=rate_limited", "limiter=account", "listener=public", "suppressed=0")

	waitForRejectLogWindowEnd(t, fx.dsn)
	if err := checkPasswordCall(t, tailnet, onTailnet(), proof); !tgerr.Is(err, "SRP_ID_INVALID") {
		t.Fatalf("tailnet spend in the next window = %v, want SRP_ID_INVALID", err)
	}
	if _, ok := tgerr.AsFloodWait(checkPasswordCall(t, public, onPublic(), proof)); !ok {
		t.Fatal("next-window denial was not FLOOD_WAIT")
	}
	lines = rejectLines(logs.String())
	requireLineCount(t, lines, 4)
	requireContains(t, lines[3], "outcome=rate_limited", "listener=public", "suppressed=2")
	assertNoSecretMaterial(t, logs.String(), withProofSecrets(fx.secrets, proof))
}

// TestCheckPasswordOverlappingIPBucketsShareOneLine runs one user's IP denials
// from two client addresses. Each address has its own IP window, and the two
// overlap, so one rate_limited line is written and the other denial is counted
// into the line that follows.
func TestCheckPasswordOverlappingIPBucketsShareOneLine(t *testing.T) {
	t.Parallel()
	fx := newRejectLogFixture(t, "+15551298112", 12)
	var logs strings.Builder
	h := rejectLogHandler(fx.store, &logs)
	const window = 2 * time.Second
	h.rateLimitCheckPasswordIP = store.RateLimitConfig{Limit: 1, Window: window}
	proof := srpIDZeroProof()
	fromAddr := func(addr string) *mtproto.Request {
		return &mtproto.Request{
			Ctx: context.Background(), AuthKeyID: fx.authKeyID, ClientAddr: netip.MustParseAddr(addr),
			RateLimitListener: store.RateLimitListenerPublic,
		}
	}

	if err := checkPasswordCall(t, h, fromAddr("192.0.2.221"), proof); !tgerr.Is(err, "SRP_ID_INVALID") {
		t.Fatalf("first address spend = %v, want SRP_ID_INVALID", err)
	}
	if err := checkPasswordCall(t, h, fromAddr("192.0.2.222"), proof); !tgerr.Is(err, "SRP_ID_INVALID") {
		t.Fatalf("second address spend = %v, want SRP_ID_INVALID", err)
	}
	if _, ok := tgerr.AsFloodWait(checkPasswordCall(t, h, fromAddr("192.0.2.221"), proof)); !ok {
		t.Fatal("first address denial was not FLOOD_WAIT")
	}
	if _, ok := tgerr.AsFloodWait(checkPasswordCall(t, h, fromAddr("192.0.2.222"), proof)); !ok {
		t.Fatal("second address denial was not FLOOD_WAIT")
	}

	// The first address's line is the only one written so far; the second
	// address's overlapping denial is counted, not written.
	lines := rejectLines(logs.String())
	requireLineCount(t, lines, 3)
	requireContains(t, lines[2], "outcome=rate_limited", "limiter=ip", "suppressed=0")

	waitForRejectLogWindowEnd(t, fx.dsn)
	if err := checkPasswordCall(t, h, fromAddr("192.0.2.221"), proof); !tgerr.Is(err, "SRP_ID_INVALID") {
		t.Fatalf("spend in the next window = %v, want SRP_ID_INVALID", err)
	}
	if _, ok := tgerr.AsFloodWait(checkPasswordCall(t, h, fromAddr("192.0.2.221"), proof)); !ok {
		t.Fatal("next-window denial was not FLOOD_WAIT")
	}
	lines = rejectLines(logs.String())
	requireLineCount(t, lines, 5)
	requireContains(t, lines[4], "outcome=rate_limited", "limiter=ip", "suppressed=1")
	assertNoSecretMaterial(t, logs.String(), withProofSecrets(fx.secrets, proof))
}

// waitSecondsOf parses wait_seconds from a rejection line.
func waitSecondsOf(t *testing.T, line string) int {
	t.Helper()
	_, after, ok := strings.Cut(line, "wait_seconds=")
	if !ok {
		t.Fatal("rejection line has no wait_seconds")
	}
	field, _, _ := strings.Cut(after, " ")
	n, err := strconv.Atoi(field)
	if err != nil {
		t.Fatalf("wait_seconds field is not a number: %v", err)
	}
	return n
}
