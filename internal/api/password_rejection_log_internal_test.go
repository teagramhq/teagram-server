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
	// secrets are the stored password-derived values no log line may carry.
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

// assertNoSecretMaterial fails when logs carry any secret in raw, hex or base64.
// It names the secret that leaked and never prints the captured log, so a
// failure does not copy the leaked bytes into CI output.
func assertNoSecretMaterial(t *testing.T, logs string, secrets map[string][]byte) {
	t.Helper()
	for name, b := range secrets {
		if len(b) == 0 {
			t.Fatalf("secret %s is empty; the check would pass trivially", name)
		}
		for _, form := range []string{string(b), hex.EncodeToString(b), base64.StdEncoding.EncodeToString(b)} {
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

func TestRejectLogAdmitWritesOncePerWindowAndCarriesCount(t *testing.T) {
	t.Parallel()
	var l rejectLog
	key := rejectLogKey{userID: 7, limiter: "account"}
	t0 := time.Unix(1000, 0)
	until := t0.Add(10 * time.Second)

	if n, ok := l.admit(key, t0, until); !ok || n != 0 {
		t.Fatalf("first denial = (%d, %v), want (0, true)", n, ok)
	}
	for i := range 4 {
		if _, ok := l.admit(key, t0.Add(time.Duration(i+1)*time.Second), until); ok {
			t.Fatalf("denial %d of the window wrote a line", i+1)
		}
	}
	// A denial of the same window that reaches admission after its deadline is
	// still a repeat of that window.
	if _, ok := l.admit(key, until.Add(time.Second), until); ok {
		t.Fatal("late denial of the same window wrote a line")
	}
	n, ok := l.admit(key, until.Add(time.Second), until.Add(10*time.Second))
	if !ok || n != 5 {
		t.Fatalf("first denial of the next window = (%d, %v), want (5, true)", n, ok)
	}
}

// TestRejectLogLateDenialsOfOneWindowShareOneLine covers denials of one limiter
// window that were issued before its deadline but reach admission after it.
// Each one used to compare the local clock with the deadline and write its own
// line.
func TestRejectLogLateDenialsOfOneWindowShareOneLine(t *testing.T) {
	t.Parallel()
	var l rejectLog
	key := rejectLogKey{userID: 7, limiter: "account"}
	t0 := time.Unix(1000, 0)
	deadline := t0.Add(10 * time.Second)

	if _, ok := l.admit(key, t0, deadline); !ok {
		t.Fatal("first denial did not write")
	}
	late := deadline.Add(300 * time.Millisecond)
	for i := range 3 {
		if _, ok := l.admit(key, late, deadline); ok {
			t.Fatalf("late denial %d of the window wrote its own line", i+1)
		}
	}
}

// TestRejectLogEarlierWindowDenialIsCountedNotWritten checks that a denial for an
// earlier window arriving after a later window's line is counted into that line,
// and does not reopen the earlier window.
func TestRejectLogEarlierWindowDenialIsCountedNotWritten(t *testing.T) {
	t.Parallel()
	var l rejectLog
	key := rejectLogKey{userID: 7, limiter: "account"}
	t0 := time.Unix(1000, 0)
	d1 := t0.Add(10 * time.Second)
	d2 := d1.Add(10 * time.Second)

	if _, ok := l.admit(key, t0, d2); !ok {
		t.Fatal("later window's first denial did not write")
	}
	if _, ok := l.admit(key, t0, d1); ok {
		t.Fatal("earlier window's late denial wrote a line")
	}
	if _, ok := l.admit(key, t0, d2); ok {
		t.Fatal("repeat of the later window wrote a line")
	}
	n, ok := l.admit(key, d2, d2.Add(10*time.Second))
	if !ok || n != 2 {
		t.Fatalf("next window after the counted denials = (%d, %v), want (2, true)", n, ok)
	}
}

// TestRejectLogWindowBoundaryIsExact pins window identity at the deadline: a
// denial with the deadline itself is the same window, and a deadline one
// nanosecond later is the next window, whose first denial must write.
func TestRejectLogWindowBoundaryIsExact(t *testing.T) {
	t.Parallel()
	var l rejectLog
	key := rejectLogKey{userID: 9, limiter: "ip"}
	t0 := time.Unix(2000, 0)
	deadline := t0.Add(9300 * time.Millisecond)

	if _, ok := l.admit(key, t0, deadline); !ok {
		t.Fatal("first denial did not write")
	}
	if _, ok := l.admit(key, t0, deadline); ok {
		t.Fatal("denial with the same deadline wrote a line")
	}
	n, ok := l.admit(key, t0, deadline.Add(time.Nanosecond))
	if !ok || n != 1 {
		t.Fatalf("denial one nanosecond later = (%d, %v), want (1, true)", n, ok)
	}
}

func TestRejectLogKeysAreIndependent(t *testing.T) {
	t.Parallel()
	var l rejectLog
	t0 := time.Unix(1000, 0)
	until := t0.Add(time.Minute)
	if _, ok := l.admit(rejectLogKey{userID: 7, limiter: "account"}, t0, until); !ok {
		t.Fatal("account denial for user 7 did not write")
	}
	if _, ok := l.admit(rejectLogKey{userID: 7, limiter: "ip"}, t0, until); !ok {
		t.Fatal("ip denial for user 7 was suppressed by its account line")
	}
	if _, ok := l.admit(rejectLogKey{userID: 8, limiter: "account"}, t0, until); !ok {
		t.Fatal("account denial for user 8 was suppressed by user 7's line")
	}
}

// TestRejectLogZeroDeadlineIsWrittenAndKeepsNoBucket checks the guard for a
// denial that names no window. Such a denial cannot be suppressed against any
// window, so each one is written, and none leaves a bucket behind.
func TestRejectLogZeroDeadlineIsWrittenAndKeepsNoBucket(t *testing.T) {
	t.Parallel()
	var l rejectLog
	key := rejectLogKey{userID: 3, limiter: rejectLimiterAccount}
	t0 := time.Unix(1000, 0)

	for i := range 3 {
		if n, ok := l.admit(key, t0, time.Time{}); !ok || n != 0 {
			t.Fatalf("zero-deadline denial %d = (%d, %v), want (0, true)", i+1, n, ok)
		}
	}
	if len(l.windows) != 0 {
		t.Fatalf("zero-deadline denials left %d buckets, want none", len(l.windows))
	}
}

// TestRejectLogExpiresAFewBucketsPerAdmission checks that expiry is bounded: one
// admission retires at most rejectLogExpirePerCall buckets, the rest follow on
// later admissions, and a bucket still owing a count survives until its next
// line carries that count.
func TestRejectLogExpiresAFewBucketsPerAdmission(t *testing.T) {
	t.Parallel()
	var l rejectLog
	t0 := time.Unix(1000, 0)
	until := t0.Add(time.Second)
	counted := rejectLogKey{userID: 100, limiter: "account"}
	const quietKeys = 10

	for id := range quietKeys {
		if _, ok := l.admit(rejectLogKey{userID: int64(id), limiter: "account"}, t0, until); !ok {
			t.Fatalf("quiet key %d did not write", id)
		}
	}
	if _, ok := l.admit(counted, t0, until); !ok {
		t.Fatal("counted key did not write")
	}
	if _, ok := l.admit(counted, t0, until); ok {
		t.Fatal("suppressed denial wrote a line")
	}

	late := until.Add(rejectLogRetain)
	before := len(l.windows)
	if _, ok := l.admit(rejectLogKey{userID: 200, limiter: "account"}, late, late.Add(time.Minute)); !ok {
		t.Fatal("fresh key did not write")
	}
	if dropped := before + 1 - len(l.windows); dropped > rejectLogExpirePerCall {
		t.Fatalf("one admission dropped %d buckets, want at most %d", dropped, rejectLogExpirePerCall)
	}
	if len(l.windows) == before+1 {
		t.Fatal("expired buckets were not retired at all")
	}

	for id := range 10 {
		if _, ok := l.admit(rejectLogKey{userID: int64(300 + id), limiter: "account"}, late, late.Add(time.Minute)); !ok {
			t.Fatalf("fresh key %d did not write", id)
		}
	}
	for id := range quietKeys {
		if _, ok := l.windows[rejectLogKey{userID: int64(id), limiter: "account"}]; ok {
			t.Fatalf("expired quiet key %d was never retired", id)
		}
	}
	if _, ok := l.windows[counted]; !ok {
		t.Fatal("expired bucket with a pending count was dropped; its count would be lost")
	}
	n, ok := l.admit(counted, late, late.Add(time.Second))
	if !ok || n != 1 {
		t.Fatalf("counted key after its window = (%d, %v), want (1, true)", n, ok)
	}
}

// TestRejectLogRekeyedBucketSurvivesStaleExpiry checks that a bucket which moved
// to a later window is not dropped when the queue entry of its earlier window
// expires.
func TestRejectLogRekeyedBucketSurvivesStaleExpiry(t *testing.T) {
	t.Parallel()
	var l rejectLog
	t0 := time.Unix(1000, 0)
	key := rejectLogKey{userID: 1, limiter: "account"}
	other := rejectLogKey{userID: 2, limiter: "account"}
	d1 := t0.Add(time.Second)
	d2 := t0.Add(time.Hour)

	if _, ok := l.admit(key, t0, d1); !ok {
		t.Fatal("first window did not write")
	}
	if _, ok := l.admit(key, t0.Add(2*time.Second), d2); !ok {
		t.Fatal("later window did not write")
	}
	// Past d1's retention, before d2's: the stale d1 entry is popped here.
	late := t0.Add(3 * time.Minute)
	if _, ok := l.admit(other, late, late.Add(time.Minute)); !ok {
		t.Fatal("other key did not write")
	}
	if _, ok := l.windows[key]; !ok {
		t.Fatal("live bucket was dropped by its stale earlier queue entry")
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

	// Wait past the window's exact end, then spend the next window's token.
	time.Sleep(window + 100*time.Millisecond)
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
