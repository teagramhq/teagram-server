package api

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/base64"
	"encoding/hex"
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
	// secrets are the password-derived values no log line may carry, raw, hex or base64.
	secrets map[string][]byte
}

func openRejectLogStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithoutBlobStore())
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

func newRejectLogFixture(t *testing.T, phone string, keyByte byte) rejectLogFixture {
	t.Helper()
	ctx := context.Background()
	s := openRejectLogStore(t)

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
		t.Fatalf("getPassword = %#v, want an issued challenge", result)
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

// assertNoSecretMaterial fails when logs carry any secret in raw, hex or base64.
func assertNoSecretMaterial(t *testing.T, logs string, secrets map[string][]byte) {
	t.Helper()
	for name, b := range secrets {
		if len(b) == 0 {
			t.Fatalf("secret %s is empty; the check would pass trivially", name)
		}
		for _, form := range []string{string(b), hex.EncodeToString(b), base64.StdEncoding.EncodeToString(b)} {
			if strings.Contains(logs, form) {
				t.Fatalf("log holds %s material:\n%s", name, logs)
			}
		}
	}
}

func withProofSecrets(secrets map[string][]byte, proof *tg.InputCheckPasswordSRP) map[string][]byte {
	out := maps.Clone(secrets)
	out["A"] = proof.A
	out["M1"] = proof.M1
	return out
}

func TestRejectLogAdmitWritesOncePerWindowAndCarriesCount(t *testing.T) {
	t.Parallel()
	var l rejectLog
	key := rejectLogKey{userID: 7, limiter: "account"}
	t0 := time.Unix(1000, 0)

	if n, ok := l.admit(key, t0, 10*time.Second); !ok || n != 0 {
		t.Fatalf("first denial = (%d, %v), want (0, true)", n, ok)
	}
	for i := range 4 {
		if _, ok := l.admit(key, t0.Add(time.Duration(i+1)*time.Second), 10*time.Second); ok {
			t.Fatalf("denial %d inside the window wrote a line", i+1)
		}
	}
	n, ok := l.admit(key, t0.Add(10*time.Second), 10*time.Second)
	if !ok || n != 4 {
		t.Fatalf("first denial of the next window = (%d, %v), want (4, true)", n, ok)
	}
}

func TestRejectLogKeysAreIndependent(t *testing.T) {
	t.Parallel()
	var l rejectLog
	t0 := time.Unix(1000, 0)
	if _, ok := l.admit(rejectLogKey{userID: 7, limiter: "account"}, t0, time.Minute); !ok {
		t.Fatal("account denial for user 7 did not write")
	}
	if _, ok := l.admit(rejectLogKey{userID: 7, limiter: "ip"}, t0, time.Minute); !ok {
		t.Fatal("ip denial for user 7 was suppressed by its account line")
	}
	if _, ok := l.admit(rejectLogKey{userID: 8, limiter: "account"}, t0, time.Minute); !ok {
		t.Fatal("account denial for user 8 was suppressed by user 7's line")
	}
}

func TestRejectLogPrunesExpiredBucketsButKeepsPendingCounts(t *testing.T) {
	t.Parallel()
	var l rejectLog
	t0 := time.Unix(1000, 0)
	quiet := rejectLogKey{userID: 1, limiter: "account"}
	counted := rejectLogKey{userID: 2, limiter: "account"}

	if _, ok := l.admit(quiet, t0, time.Second); !ok {
		t.Fatal("quiet key did not write")
	}
	if _, ok := l.admit(counted, t0, time.Second); !ok {
		t.Fatal("counted key did not write")
	}
	if _, ok := l.admit(counted, t0.Add(500*time.Millisecond), time.Second); ok {
		t.Fatal("suppressed denial wrote a line")
	}

	// A later denial for another key sweeps the expired buckets: the quiet one
	// goes, the one still owing a count stays.
	if _, ok := l.admit(rejectLogKey{userID: 3, limiter: "account"}, t0.Add(5*time.Second), time.Minute); !ok {
		t.Fatal("third key did not write")
	}
	if _, ok := l.windows[quiet]; ok {
		t.Fatal("expired bucket with no pending count was not pruned")
	}
	if _, ok := l.windows[counted]; !ok {
		t.Fatal("expired bucket with a pending count was pruned; its count would be lost")
	}
	n, ok := l.admit(counted, t0.Add(6*time.Second), time.Second)
	if !ok || n != 1 {
		t.Fatalf("counted key after its window = (%d, %v), want (1, true)", n, ok)
	}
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
	if len(lines) != 1 {
		t.Fatalf("got %d rejection lines, want 1:\n%s", len(lines), logs.String())
	}
	want := []string{"outcome=false_proof", "user_id=" + strconv.FormatInt(fx.user.ID, 10), "listener=tailnet"}
	for _, w := range want {
		if !strings.Contains(lines[0], w) {
			t.Fatalf("line %q lacks %q", lines[0], w)
		}
	}
	assertNoSecretMaterial(t, logs.String(), withProofSecrets(fx.secrets, proof))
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
	if len(lines) != 1 || !strings.Contains(lines[0], "outcome=no_password") {
		t.Fatalf("rejection lines = %q, want one no_password line", lines)
	}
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
	if len(lines) != 1 || !strings.Contains(lines[0], "outcome=srp_id_invalid") {
		t.Fatalf("rejection lines = %q, want one srp_id_invalid line", lines)
	}
	assertNoSecretMaterial(t, logs.String(), withProofSecrets(fx.secrets, proof))
}

func TestCheckPasswordLogsAccountRateLimitOncePerWindow(t *testing.T) {
	t.Parallel()
	fx := newRejectLogFixture(t, "+15551298104", 4)
	var logs strings.Builder
	h := rejectLogHandler(fx.store, &logs)
	h.rateLimitCheckPassword = store.RateLimitConfig{Limit: 1, Window: 10 * time.Second}

	// The first attempt spends the only token on SRP_ID_INVALID. The next two
	// are denied by the account limiter; only the first denial writes a line.
	first := checkPasswordCall(t, h, &mtproto.Request{Ctx: context.Background(), AuthKeyID: fx.authKeyID}, srpIDZeroProof())
	if !tgerr.Is(first, "SRP_ID_INVALID") {
		t.Fatalf("first attempt = %v, want SRP_ID_INVALID", first)
	}
	if _, ok := tgerr.AsFloodWait(checkPasswordCall(t, h, &mtproto.Request{Ctx: context.Background(), AuthKeyID: fx.authKeyID}, srpIDZeroProof())); !ok {
		t.Fatal("second attempt was not denied with FLOOD_WAIT")
	}
	err := checkPasswordCall(t, h, &mtproto.Request{Ctx: context.Background(), AuthKeyID: fx.authKeyID}, srpIDZeroProof())
	if _, ok := tgerr.AsFloodWait(err); !ok {
		t.Fatalf("third attempt = %v, want FLOOD_WAIT", err)
	}

	lines := rejectLines(logs.String())
	if len(lines) != 2 {
		t.Fatalf("got %d rejection lines, want 2 (srp_id_invalid, then one rate_limited):\n%s", len(lines), logs.String())
	}
	rl := lines[1]
	for _, w := range []string{"outcome=rate_limited", "limiter=account", "suppressed=0", "listener=tailnet"} {
		if !strings.Contains(rl, w) {
			t.Fatalf("rate_limited line %q lacks %q", rl, w)
		}
	}
	secs := waitSecondsOf(t, rl)
	if secs < 1 || secs > 10 {
		t.Fatalf("wait_seconds=%d, want within the 10s window", secs)
	}
	assertNoSecretMaterial(t, logs.String(), fx.secrets)
}

func TestCheckPasswordLogsIPRateLimitOnPublicListener(t *testing.T) {
	t.Parallel()
	fx := newRejectLogFixture(t, "+15551298105", 5)
	var logs strings.Builder
	h := rejectLogHandler(fx.store, &logs)
	h.rateLimitCheckPasswordIP = store.RateLimitConfig{Limit: 1, Window: 10 * time.Second}

	addr := netip.MustParseAddr("192.0.2.55")
	public := func() *mtproto.Request {
		return &mtproto.Request{
			Ctx: context.Background(), AuthKeyID: fx.authKeyID, ClientAddr: addr,
			RateLimitListener: store.RateLimitListenerPublic,
		}
	}
	if err := checkPasswordCall(t, h, public(), srpIDZeroProof()); !tgerr.Is(err, "SRP_ID_INVALID") {
		t.Fatalf("first public attempt = %v, want SRP_ID_INVALID", err)
	}
	err := checkPasswordCall(t, h, public(), srpIDZeroProof())
	if _, ok := tgerr.AsFloodWait(err); !ok {
		t.Fatalf("second public attempt = %v, want FLOOD_WAIT", err)
	}

	lines := rejectLines(logs.String())
	if len(lines) != 2 {
		t.Fatalf("got %d rejection lines, want 2:\n%s", len(lines), logs.String())
	}
	for _, w := range []string{"outcome=rate_limited", "limiter=ip", "listener=public"} {
		if !strings.Contains(lines[1], w) {
			t.Fatalf("ip rate_limited line %q lacks %q", lines[1], w)
		}
	}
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

	err := checkPasswordCall(t, h, &mtproto.Request{
		Ctx: context.Background(), AuthKeyID: fx.authKeyID, RateLimitListener: store.RateLimitListenerPublic,
	}, srpIDZeroProof())
	if d, ok := tgerr.AsFloodWait(err); !ok || d != 10*time.Second {
		t.Fatalf("unparseable address = (%v, %v), want FLOOD_WAIT_10", d, err)
	}

	lines := rejectLines(logs.String())
	if len(lines) != 1 {
		t.Fatalf("got %d rejection lines, want 1:\n%s", len(lines), logs.String())
	}
	for _, w := range []string{"outcome=rate_limited", "limiter=ip", "wait_seconds=10", "listener=public"} {
		if !strings.Contains(lines[0], w) {
			t.Fatalf("line %q lacks %q", lines[0], w)
		}
	}
}

// TestUpdatePasswordSettingsRejectedProofLogsNothing keeps the shared proof path
// quiet for account.updatePasswordSettings: its rejected proof is not a
// checkPassword outcome and must not write a line.
func TestUpdatePasswordSettingsRejectedProofLogsNothing(t *testing.T) {
	t.Parallel()
	fx := newRejectLogFixture(t, "+15551298107", 7)
	var logs strings.Builder
	h := rejectLogHandler(fx.store, &logs)

	var body bin.Buffer
	req := &tg.AccountUpdatePasswordSettingsRequest{Password: srpIDZeroProof()}
	if err := req.Encode(&body); err != nil {
		t.Fatalf("encode updatePasswordSettings: %v", err)
	}
	_, err := h.handleUpdatePasswordSettings(&mtproto.Request{
		Ctx: context.Background(), UserID: fx.user.ID, AuthKeyID: fx.authKeyID, Buf: &body,
	})
	if !tgerr.Is(err, "SRP_ID_INVALID") {
		t.Fatalf("updatePasswordSettings = %v, want SRP_ID_INVALID", err)
	}
	if lines := rejectLines(logs.String()); len(lines) != 0 {
		t.Fatalf("updatePasswordSettings wrote %d rejection lines:\n%s", len(lines), logs.String())
	}
}

// waitSecondsOf parses wait_seconds from a rejection line.
func waitSecondsOf(t *testing.T, line string) int {
	t.Helper()
	_, after, ok := strings.Cut(line, "wait_seconds=")
	if !ok {
		t.Fatalf("line %q has no wait_seconds", line)
	}
	field, _, _ := strings.Cut(after, " ")
	n, err := strconv.Atoi(field)
	if err != nil {
		t.Fatalf("wait_seconds %q: %v", field, err)
	}
	return n
}
