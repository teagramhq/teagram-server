package restoredrill_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/sys/unix"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	restoredrill "github.com/teagramhq/teagram-server/test/e2e/restore_drill"
)

func TestRestoreDrillInvocationRequiresSyntheticOwnedLoopbackEvidence(t *testing.T) {
	tests := []struct {
		name       string
		invocation restoredrill.Invocation
		want       restoredrill.Category
	}{
		{
			name:       "all required attestations",
			invocation: invocationForEndpoint("ws://127.0.0.1:2444/apiws"),
			want:       restoredrill.CategoryAssertionsPassed,
		},
		{
			name: "missing scratch ownership evidence",
			invocation: func() restoredrill.Invocation {
				invocation := invocationForEndpoint("ws://127.0.0.1:2444/apiws")
				invocation.ScratchTargetOwned = false
				return invocation
			}(),
			want: restoredrill.CategoryInvocationInvalid,
		},
		{
			name: "missing network isolation evidence",
			invocation: func() restoredrill.Invocation {
				invocation := invocationForEndpoint("ws://127.0.0.1:2444/apiws")
				invocation.NetworkNamespaceIsolated = false
				return invocation
			}(),
			want: restoredrill.CategoryInvocationInvalid,
		},
		{
			name: "missing daemon identity evidence",
			invocation: func() restoredrill.Invocation {
				invocation := invocationForEndpoint("ws://127.0.0.1:2444/apiws")
				invocation.DaemonIdentityPinned = false
				return invocation
			}(),
			want: restoredrill.CategoryInvocationInvalid,
		},
		{
			name: "registration is not attested closed",
			invocation: func() restoredrill.Invocation {
				invocation := invocationForEndpoint("ws://127.0.0.1:2444/apiws")
				invocation.RegistrationClosed = false
				return invocation
			}(),
			want: restoredrill.CategoryInvocationInvalid,
		},
		{
			name: "restored input mode",
			invocation: func() restoredrill.Invocation {
				invocation := invocationForEndpoint("ws://127.0.0.1:2444/apiws")
				invocation.Mode = "restored-dump"
				return invocation
			}(),
			want: restoredrill.CategoryInvocationInvalid,
		},
		{
			name:       "non-loopback endpoint",
			invocation: invocationForEndpoint("wss://service.example.test/apiws"),
			want:       restoredrill.CategoryInvocationInvalid,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := restoredrill.ValidateInvocation(test.invocation); got != test.want {
				t.Fatalf("invocation category = %q, want %q", got, test.want)
			}
		})
	}
}

func TestRestoreDrillLoadsProtectedInvocation(t *testing.T) {
	invocationPath := protectedTestInvocation(t)
	result := restoredrill.Run(context.Background(), invocationPath)
	if result.Category != restoredrill.CategoryProvisioningFailure || result.Phase != restoredrill.PhaseProvisioning {
		t.Fatalf("valid protected invocation result = %q/%q, want provisioning_failure after validation", result.Phase, result.Category)
	}
	artifact, err := os.ReadFile(filepath.Join(filepath.Dir(invocationPath), "result.json")) // #nosec G304 -- test artifact is inside the private test invocation directory.
	if err != nil {
		t.Fatal("checker did not write a typed result artifact")
	}
	var artifactResult restoredrill.Result
	if err := json.Unmarshal(artifact, &artifactResult); err != nil {
		t.Fatal("checker result artifact was not valid JSON")
	}
	if artifactResult.Category != result.Category || artifactResult.Phase != result.Phase {
		t.Fatal("result artifact did not match the typed return value")
	}
}

func TestRestoreDrillConsumesProvisionedIdentityWithoutDatabaseSecrets(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	invocationPath := protectedTestInvocation(t)
	directory := filepath.Dir(invocationPath)
	invocation := invocationForEndpoint("ws://" + strings.TrimPrefix(server.URL, "http://") + "/apiws")
	encodedInvocation, err := json.Marshal(invocation)
	if err != nil {
		t.Fatal("could not encode checker invocation")
	}
	if err := os.WriteFile(invocationPath, encodedInvocation, 0o600); err != nil { // #nosec G703 -- test input is inside t.TempDir.
		t.Fatal("could not update checker invocation")
	}
	provisioned, err := json.Marshal(map[string]any{"schema_version": 1, "user_id": int64(42), "username": "scratch_user"})
	if err != nil {
		t.Fatal("could not encode provisioned identity")
	}
	writeProtectedTestFile(t, directory, "provisioned.json", provisioned, 0o400)

	result := restoredrill.Run(context.Background(), invocationPath)
	if result.Phase != restoredrill.PhaseConfiguration || result.Category != restoredrill.CategoryConnectionFailure {
		t.Fatalf("preprovisioned assertion result = %q/%q, want connection failure after identity validation", result.Phase, result.Category)
	}
}

func TestRestoreDrillRejectsAmbiguousProvisionedIdentity(t *testing.T) {
	invocationPath := protectedTestInvocation(t)
	const duplicateIdentity = `{"schema_version":1,"user_id":41,"user_id":42,"username":"scratch_user"}`
	writeProtectedTestFile(t, filepath.Dir(invocationPath), "provisioned.json", []byte(duplicateIdentity), 0o400)

	result := restoredrill.Run(context.Background(), invocationPath)
	if result.Phase != restoredrill.PhaseProvisioning || result.Category != restoredrill.CategoryProvisioningFailure {
		t.Fatalf("ambiguous identity result = %q/%q, want provisioning_failure", result.Phase, result.Category)
	}
}

func TestRestoreDrillRejectsUnprotectedInvocationFiles(t *testing.T) {
	t.Run("directory permissions", func(t *testing.T) {
		invocationPath := protectedTestInvocation(t)
		if err := unix.Chmod(filepath.Dir(invocationPath), 0o755); err != nil {
			t.Fatal("could not weaken test invocation directory")
		}
		result := restoredrill.Run(context.Background(), invocationPath)
		if result.Category != restoredrill.CategoryInvocationInvalid {
			t.Fatalf("unprotected directory category = %q, want invocation_invalid", result.Category)
		}
	})
	t.Run("password permissions", func(t *testing.T) {
		invocationPath := protectedTestInvocation(t)
		if err := unix.Chmod(filepath.Join(filepath.Dir(invocationPath), "password"), 0o644); err != nil {
			t.Fatal("could not weaken test password permissions")
		}
		result := restoredrill.Run(context.Background(), invocationPath)
		if result.Category != restoredrill.CategoryInvocationInvalid {
			t.Fatalf("unprotected password category = %q, want invocation_invalid", result.Category)
		}
	})
}

func TestRestoreDrillRejectsAmbiguousInvocationJSON(t *testing.T) {
	invocationPath := protectedTestInvocation(t)
	const ambiguousInvocation = `{"schema_version":1,"mode":"synthetic-only","endpoint":"ws://127.0.0.1:2444/apiws","scratch_target_owned":true,"network_namespace_isolated":true,"network_namespace_isolated":false,"daemon_identity_pinned":true,"registration_closed":true}`
	if err := os.WriteFile(invocationPath, []byte(ambiguousInvocation), 0o600); err != nil { // #nosec G703 -- test file is inside the private invocation directory.
		t.Fatal("could not prepare ambiguous invocation")
	}
	result := restoredrill.Run(context.Background(), invocationPath)
	if result.Category != restoredrill.CategoryInvocationInvalid {
		t.Fatalf("duplicate invocation keys category = %q, want invocation_invalid", result.Category)
	}
}

func TestRestoreDrillConfigRequiresFreshValidDaemonContent(t *testing.T) {
	now := int(time.Now().Unix())
	valid := &tg.Config{
		ThisDC:               2,
		Date:                 now,
		Expires:              now + 3600,
		DCOptions:            []tg.DCOption{{ID: 2, IPAddress: "127.0.0.1", Port: 2443}},
		WebfileDCID:          2,
		ChatSizeMax:          200,
		MegagroupSizeMax:     200_000,
		ForwardedCountMax:    100,
		CaptionLengthMax:     1024,
		MessageLengthMax:     4096,
		OnlineUpdatePeriodMs: 120_000,
	}
	if !restoredrill.ValidConfig(valid) {
		t.Fatal("valid daemon configuration was rejected")
	}
	hostnameConfig := *valid
	hostnameConfig.DCOptions = append([]tg.DCOption(nil), valid.DCOptions...)
	hostnameConfig.DCOptions[0].IPAddress = "dc-1.example"
	if !restoredrill.ValidConfig(&hostnameConfig) {
		t.Fatal("valid hostname in daemon configuration was rejected")
	}

	tests := []struct {
		name   string
		mutate func(*tg.Config)
	}{
		{name: "missing data center", mutate: func(cfg *tg.Config) { cfg.ThisDC = 0 }},
		{name: "stale configuration", mutate: func(cfg *tg.Config) { cfg.Date -= 600 }},
		{name: "future configuration", mutate: func(cfg *tg.Config) { cfg.Date += 600 }},
		{name: "expired configuration", mutate: func(cfg *tg.Config) { cfg.Expires = cfg.Date }},
		{name: "missing matching data center option", mutate: func(cfg *tg.Config) { cfg.DCOptions = nil }},
		{name: "invalid data center port", mutate: func(cfg *tg.Config) { cfg.DCOptions[0].Port = 0 }},
		{name: "empty hostname label", mutate: func(cfg *tg.Config) { cfg.DCOptions[0].IPAddress = "dc..example" }},
		{name: "hostname label starts with hyphen", mutate: func(cfg *tg.Config) { cfg.DCOptions[0].IPAddress = "-dc.example" }},
		{name: "hostname label ends with hyphen", mutate: func(cfg *tg.Config) { cfg.DCOptions[0].IPAddress = "dc-.example" }},
		{name: "hostname label exceeds DNS limit", mutate: func(cfg *tg.Config) { cfg.DCOptions[0].IPAddress = strings.Repeat("a", 64) + ".example" }},
		{name: "hostname exceeds DNS limit", mutate: func(cfg *tg.Config) { cfg.DCOptions[0].IPAddress = strings.Repeat("a.", 127) + "a" }},
		{name: "missing size limit", mutate: func(cfg *tg.Config) { cfg.MessageLengthMax = 0 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := *valid
			cfg.DCOptions = append([]tg.DCOption(nil), valid.DCOptions...)
			test.mutate(&cfg)
			if restoredrill.ValidConfig(&cfg) {
				t.Fatal("malformed daemon configuration was accepted")
			}
		})
	}
}

func TestRestoreDrillConfigDoesNotFollowRedirects(t *testing.T) {
	var sourceRequests, targetRequests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetRequests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sourceRequests.Add(1)
		http.Redirect(w, r, target.URL+"/apiws", http.StatusFound)
	}))
	defer source.Close()

	endpoint := "ws://" + strings.TrimPrefix(source.URL, "http://") + "/apiws"
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result := restoredrill.CheckConfig(ctx, endpoint, validTestPublicKeyPEM(t))
	if sourceRequests.Load() == 0 {
		t.Fatal("loopback WebSocket endpoint did not receive a request")
	}
	if got := targetRequests.Load(); got != 0 {
		t.Fatalf("redirect target received %d request(s), want none", got)
	}
	if result.Category == restoredrill.CategoryAssertionsPassed {
		t.Fatal("redirect response was accepted as a valid daemon configuration")
	}
	if result.Category != restoredrill.CategoryConnectionFailure {
		t.Fatalf("redirect response category = %q, want %q", result.Category, restoredrill.CategoryConnectionFailure)
	}
}

func TestRestoreDrillIdentityMustMatchCreateUserConfirmation(t *testing.T) {
	if !restoredrill.ValidIdentity(&tg.User{ID: 123, Username: "scratch_user"}, 123, "scratch_user") {
		t.Fatal("matching synthetic identity was rejected")
	}
	if restoredrill.ValidIdentity(&tg.User{ID: 124, Username: "scratch_user"}, 123, "scratch_user") {
		t.Fatal("unexpected user ID was accepted")
	}
	if restoredrill.ValidIdentity(&tg.User{ID: 123, Username: "other_user"}, 123, "scratch_user") {
		t.Fatal("unexpected username was accepted")
	}
	if restoredrill.ValidIdentity(nil, 123, "scratch_user") {
		t.Fatal("missing authenticated user was accepted")
	}
}

func TestRestoreDrillEndpointAcceptsOnlyLiteralLoopbackWebSocket(t *testing.T) {
	tests := []struct {
		endpoint string
		want     restoredrill.Category
	}{
		{endpoint: "ws://127.0.0.1:2444/apiws", want: restoredrill.CategoryAssertionsPassed},
		{endpoint: "ws://[::1]:2444/apiws", want: restoredrill.CategoryAssertionsPassed},
		{endpoint: "wss://127.0.0.1:2444/apiws", want: restoredrill.CategoryInvocationInvalid},
		{endpoint: "ws://localhost:2444/apiws", want: restoredrill.CategoryInvocationInvalid},
		{endpoint: "ws://198.51.100.2:2444/apiws", want: restoredrill.CategoryInvocationInvalid},
		{endpoint: "ws://127.0.0.1/apiws", want: restoredrill.CategoryInvocationInvalid},
		{endpoint: "ws://127.0.0.1:2444/not-apiws", want: restoredrill.CategoryInvocationInvalid},
		{endpoint: "ws://user@127.0.0.1:2444/apiws", want: restoredrill.CategoryInvocationInvalid},
	}
	for _, test := range tests {
		t.Run(test.endpoint, func(t *testing.T) {
			if got := restoredrill.ValidateInvocation(invocationForEndpoint(test.endpoint)); got != test.want {
				t.Fatalf("invocation category = %q, want %q", got, test.want)
			}
		})
	}
}

func TestRestoreDrillResultDoesNotClaimOuterDrillOrCleanup(t *testing.T) {
	result := restoredrill.Result{
		SchemaVersion:   1,
		Phase:           restoredrill.PhaseApplication,
		Category:        restoredrill.CategoryAssertionsPassed,
		HelpGetConfig:   restoredrill.AssertionPass,
		SyntheticSignin: restoredrill.AssertionPass,
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	for _, forbidden := range [][]byte{[]byte(`"cleanup"`), []byte(`"drill_result"`), []byte(`"overall_pass"`)} {
		if bytes.Contains(encoded, forbidden) {
			t.Fatal("checker result claims an outer orchestration outcome")
		}
	}
}

func TestRestoreDrillCheckTimeoutIsBounded(t *testing.T) {
	requestStarted := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		select {
		case requestStarted <- struct{}{}:
		default:
		}
		<-request.Context().Done()
	}))
	defer server.Close()

	publicKeyPEM := validTestPublicKeyPEM(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	endpoint := "ws://" + strings.TrimPrefix(server.URL, "http://") + "/apiws"
	resultChannel := make(chan restoredrill.Result, 1)
	go func() {
		resultChannel <- restoredrill.CheckConfig(ctx, endpoint, publicKeyPEM)
	}()

	select {
	case <-requestStarted:
	case result := <-resultChannel:
		t.Fatalf("check returned before the stalled WebSocket request: %q", result.Category)
	case <-time.After(time.Second):
		t.Fatal("check did not reach the stalled WebSocket request")
	}

	var result restoredrill.Result
	select {
	case result = <-resultChannel:
	case <-time.After(3 * time.Second):
		t.Fatal("check did not return after its deadline")
	}
	if result.Category != restoredrill.CategoryTimeout {
		t.Fatalf("deadline category = %q, want %q", result.Category, restoredrill.CategoryTimeout)
	}
}

// A canceled caller stops the client before it is ready, and gotd reports that
// stop as success without ever calling the callback.
func TestRestoreDrillCheckWithoutCallbackNeverPasses(t *testing.T) {
	publicKeyPEM := validTestPublicKeyPEM(t)
	checks := []struct {
		name      string
		run       func(context.Context, string) restoredrill.Result
		assertion func(restoredrill.Result) restoredrill.Assertion
	}{
		{
			name: "configuration",
			run: func(ctx context.Context, endpoint string) restoredrill.Result {
				return restoredrill.CheckConfig(ctx, endpoint, publicKeyPEM)
			},
			assertion: func(result restoredrill.Result) restoredrill.Assertion { return result.HelpGetConfig },
		},
		{
			name: "sign-in",
			run: func(ctx context.Context, endpoint string) restoredrill.Result {
				return restoredrill.CheckSignIn(ctx, endpoint, publicKeyPEM, "scratch_user",
					[]byte("synthetic"), restoredrill.Identity{ID: 1, Username: "scratch_user"})
			},
			assertion: func(result restoredrill.Result) restoredrill.Assertion { return result.SyntheticSignin },
		},
	}
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
				cancel()
				<-request.Context().Done()
			}))
			defer server.Close()

			result := check.run(ctx, "ws://"+strings.TrimPrefix(server.URL, "http://")+"/apiws")
			if result.Category != restoredrill.CategoryConnectionFailure || check.assertion(result) != restoredrill.AssertionFail {
				t.Fatalf("result = %q/%q, want connection_failure/fail", result.Category, check.assertion(result))
			}
		})
	}
}

// gotd decides between nil and the deadline error by a race, so one run proves
// little.
func TestRestoreDrillCheckDeadlineAlwaysFails(t *testing.T) {
	publicKeyPEM := validTestPublicKeyPEM(t)
	// The kernel completes the TCP handshake, and nothing ever answers.
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() {
		if err := listener.Close(); err != nil {
			t.Errorf("close listener: %v", err)
		}
	}()
	endpoint := "ws://" + listener.Addr().String() + "/apiws"

	for attempt := range 20 {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		result := restoredrill.CheckConfig(ctx, endpoint, publicKeyPEM)
		cancel()
		if result.Category != restoredrill.CategoryTimeout || result.HelpGetConfig != restoredrill.AssertionFail {
			t.Fatalf("attempt %d = %q/%q, want timeout/fail", attempt, result.Category, result.HelpGetConfig)
		}
	}

	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	result := restoredrill.CheckSignIn(expired, endpoint, publicKeyPEM, "scratch_user",
		[]byte("synthetic"), restoredrill.Identity{ID: 1, Username: "scratch_user"})
	if result.Category != restoredrill.CategoryTimeout || result.SyntheticSignin != restoredrill.AssertionFail {
		t.Fatalf("expired sign-in = %q/%q, want timeout/fail", result.Category, result.SyntheticSignin)
	}
}

// Here gotd does call the callback, whose RPC then fails because the context
// ended. gotd drops that error too.
func TestRestoreDrillCheckFailedCallbackAfterContextEndedNeverPasses(t *testing.T) {
	type check struct {
		name      string
		stalledID uint32
		run       func(context.Context, string, []byte) restoredrill.Result
		assertion func(restoredrill.Result) restoredrill.Assertion
		canceled  restoredrill.Category
	}
	checks := []check{
		{
			name:      "configuration",
			stalledID: tg.HelpGetConfigRequestTypeID,
			run:       restoredrill.CheckConfig,
			assertion: func(result restoredrill.Result) restoredrill.Assertion { return result.HelpGetConfig },
			canceled:  restoredrill.CategoryConfigurationInvalid,
		},
		{
			name:      "sign-in",
			stalledID: tg.AuthSendCodeRequestTypeID,
			run: func(ctx context.Context, endpoint string, publicKeyPEM []byte) restoredrill.Result {
				return restoredrill.CheckSignIn(ctx, endpoint, publicKeyPEM, "scratch_user",
					[]byte("synthetic"), restoredrill.Identity{ID: 1, Username: "scratch_user"})
			},
			assertion: func(result restoredrill.Result) restoredrill.Assertion { return result.SyntheticSignin },
			canceled:  restoredrill.CategoryAuthFailure,
		},
	}
	// No limit of its own may cover the handshake, which a busy host can stretch
	// without bound: not gotd's limit on a connection attempt, set here, nor
	// the checker's, removed by unbounded. Only the -timeout of go test does,
	// through runCheck.
	restoredrill.SetDialTimeout(t, time.Hour)
	for _, check := range checks {
		t.Run(check.name+" canceled", func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			endpoint, publicKeyPEM, stalled := stallingDaemon(t, check.stalledID, func(*mtproto.Conn, *mtproto.Request) error {
				cancel()
				return nil
			})

			result := runCheck(t, check.run, unbounded(t, ctx), endpoint, publicKeyPEM)
			if !stalled.Load() {
				t.Fatal("the callback's request never reached the daemon")
			}
			if result.Category != check.canceled || check.assertion(result) != restoredrill.AssertionFail {
				t.Fatalf("result = %q/%q, want %q/fail", result.Category, check.assertion(result), check.canceled)
			}
		})
		t.Run(check.name+" deadline", func(t *testing.T) {
			t.Parallel()
			// Expires once the request is in, so the deadline hits inside the
			// callback.
			ctx := newCuedContext()
			endpoint, publicKeyPEM, stalled := stallingDaemon(t, check.stalledID,
				func(*mtproto.Conn, *mtproto.Request) error {
					ctx.expire()
					return nil
				})

			result := runCheck(t, check.run, unbounded(t, ctx), endpoint, publicKeyPEM)
			if !stalled.Load() {
				t.Fatal("the callback's request never reached the daemon")
			}
			if result.Category != restoredrill.CategoryTimeout || check.assertion(result) != restoredrill.AssertionFail {
				t.Fatalf("result = %q/%q, want timeout/fail", result.Category, check.assertion(result))
			}
		})
		// The connection takes its socket deadline from the context, so the
		// callback can fail before the context's own timer has fired.
		for _, late := range []struct {
			name      string
			answer    mtproto.HandlerFunc
			replyLost bool
		}{
			{
				name: " deadline before timer",
				answer: func(c *mtproto.Conn, req *mtproto.Request) error {
					return c.SendErr(req, tgerr.New(500, "INTERNAL"))
				},
			},
			// The connection drops before the request is acknowledged, so the
			// client retries it until the context ends: only the backstop does.
			{
				name:      " deadline before timer, reply lost",
				answer:    func(c *mtproto.Conn, _ *mtproto.Request) error { return c.Close() },
				replyLost: true,
			},
		} {
			t.Run(check.name+late.name, func(t *testing.T) {
				t.Parallel()
				// Nothing moves the deadline before the request arrives.
				cued := newCuedContext()
				ctx := &lateTimerContext{Context: cued}
				endpoint, publicKeyPEM, stalled := stallingDaemon(t, check.stalledID,
					func(c *mtproto.Conn, req *mtproto.Request) error {
						ctx.passed.Store(true)
						// A read that starts now takes the past deadline and loses
						// the reply, as does every retry, so the context must end.
						backstop := time.AfterFunc(10*time.Second, cued.expire)
						t.Cleanup(func() { backstop.Stop() })
						return late.answer(c, req)
					})

				result := runCheck(t, check.run, unbounded(t, ctx), endpoint, publicKeyPEM)
				if !stalled.Load() {
					t.Fatal("the callback's request never reached the daemon")
				}
				if result.Category != restoredrill.CategoryTimeout || check.assertion(result) != restoredrill.AssertionFail {
					t.Fatalf("result = %q/%q, want timeout/fail", result.Category, check.assertion(result))
				}
				if late.replyLost && cued.Err() == nil {
					t.Fatal("the call ended before the backstop expired the context")
				}
			})
		}
	}
}

// runCheck returns the check's result. It fails the test if the check is still
// running when a tenth of go test's remaining time is left, so that a request
// which never arrives is reported by case. It leaves ctx alone, because only the
// case may end it, and a handshake would outlive it anyway.
func runCheck(t *testing.T, run func(context.Context, string, []byte) restoredrill.Result,
	ctx context.Context, endpoint string, publicKeyPEM []byte) restoredrill.Result {
	t.Helper()
	deadline, ok := t.Deadline()
	if !ok {
		return run(ctx, endpoint, publicKeyPEM)
	}
	done := make(chan restoredrill.Result, 1)
	go func() { done <- run(ctx, endpoint, publicKeyPEM) }()
	select {
	case result := <-done:
		return result
	case <-time.After(time.Until(deadline) * 9 / 10):
		t.Fatal("the check was still running as go test was about to time out")
		return restoredrill.Result{}
	}
}

// unboundedContext keeps the checker from putting its time limit on a context.
type unboundedContext struct {
	context.Context

	asked   atomic.Bool
	limited atomic.Bool
}

// unbounded fails the test if the checker's limit was not the first to read the
// deadline, because the limit then stays. The coupling to the name
// boundedContext and to that order is intended.
func unbounded(t *testing.T, parent context.Context) context.Context {
	t.Helper()
	ctx := &unboundedContext{Context: parent}
	t.Cleanup(func() {
		if !ctx.limited.Load() {
			t.Error("boundedContext was not the first to read the deadline")
		}
	})
	return ctx
}

// Deadline answers the first call, made by the context.WithTimeout that adds the
// checker's limit, with an earlier deadline, so that no timer is started. The
// zero time means no deadline to a socket. Later calls see the parent's.
func (c *unboundedContext) Deadline() (time.Time, bool) {
	if c.asked.CompareAndSwap(false, true) {
		c.limited.Store(calledFrom(".boundedContext"))
		return time.Time{}, true
	}
	return c.Context.Deadline()
}

// calledFrom reports whether a function with this name suffix is on the stack.
func calledFrom(suffix string) bool {
	callers := make([]uintptr, 16)
	frames := runtime.CallersFrames(callers[:runtime.Callers(2, callers)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, suffix) {
			return true
		}
		if !more {
			return false
		}
	}
}

// cuedContext is a context whose deadline passes when expire is called.
type cuedContext struct {
	context.Context

	done   chan struct{}
	expire func()
}

func newCuedContext() *cuedContext {
	done := make(chan struct{})
	return &cuedContext{Context: context.Background(), done: done, expire: sync.OnceFunc(func() { close(done) })}
}

func (c *cuedContext) Done() <-chan struct{} { return c.done }

func (c *cuedContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// lateTimerContext stands for the moment between a deadline and the firing of
// the context's timer: Deadline is past while Err is still nil. Sockets take
// their deadline from the context, so they can fail in that moment.
type lateTimerContext struct {
	context.Context

	passed atomic.Bool
}

// newLateTimerContext expires for real after limit, so that a client which
// keeps retrying still stops.
func newLateTimerContext(t *testing.T, limit time.Duration) *lateTimerContext {
	t.Helper()
	bounded, cancel := context.WithTimeout(context.Background(), limit)
	t.Cleanup(cancel)
	return &lateTimerContext{Context: bounded}
}

func (c *lateTimerContext) Deadline() (time.Time, bool) {
	if c.passed.Load() {
		return time.Now().Add(-time.Millisecond), true
	}
	return c.Context.Deadline()
}

func TestRestoreDrillCheckDeadlinePassedBeforeTimerIsTimeout(t *testing.T) {
	publicKeyPEM := validTestPublicKeyPEM(t)

	// The deadline passes before the first dial.
	t.Run("endpoint probe", func(t *testing.T) {
		ctx := newLateTimerContext(t, 3*time.Second)
		ctx.passed.Store(true)
		server := httptest.NewServer(http.NotFoundHandler())
		defer server.Close()
		endpoint := "ws://" + strings.TrimPrefix(server.URL, "http://") + "/apiws"

		config := restoredrill.CheckConfig(ctx, endpoint, publicKeyPEM)
		if config.Category != restoredrill.CategoryTimeout || config.HelpGetConfig != restoredrill.AssertionFail {
			t.Fatalf("configuration = %q/%q, want timeout/fail", config.Category, config.HelpGetConfig)
		}
		signIn := restoredrill.CheckSignIn(ctx, endpoint, publicKeyPEM, "scratch_user",
			[]byte("synthetic"), restoredrill.Identity{ID: 1, Username: "scratch_user"})
		if signIn.Category != restoredrill.CategoryTimeout || signIn.SyntheticSignin != restoredrill.AssertionFail {
			t.Fatalf("sign-in = %q/%q, want timeout/fail", signIn.Category, signIn.SyntheticSignin)
		}
	})

	// The connection drops as the deadline passes, which is no connection fault.
	t.Run("connection setup", func(t *testing.T) {
		ctx := newLateTimerContext(t, 3*time.Second)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			ctx.passed.Store(true)
			w.WriteHeader(http.StatusBadRequest)
		}))
		defer server.Close()

		result := restoredrill.CheckConfig(ctx, "ws://"+strings.TrimPrefix(server.URL, "http://")+"/apiws", publicKeyPEM)
		if result.Category != restoredrill.CategoryTimeout || result.HelpGetConfig != restoredrill.AssertionFail {
			t.Fatalf("result = %q/%q, want timeout/fail", result.Category, result.HelpGetConfig)
		}
	})
}

// gotd gives up on a connection attempt before the checker's own deadline does,
// which says nothing about the connection.
func TestRestoreDrillCheckDialTimeoutBeforeDeadlineIsTimeout(t *testing.T) {
	restoredrill.SetDialTimeout(t, 200*time.Millisecond)
	publicKeyPEM := validTestPublicKeyPEM(t)

	stalls := []struct {
		name  string
		serve http.HandlerFunc
	}{
		{
			name: "before the WebSocket upgrade",
			serve: func(_ http.ResponseWriter, request *http.Request) {
				<-request.Context().Done()
			},
		},
		{
			name: "after the WebSocket upgrade",
			serve: func(w http.ResponseWriter, request *http.Request) {
				conn, err := websocket.Accept(w, request, &websocket.AcceptOptions{Subprotocols: []string{"binary"}})
				if err != nil {
					return
				}
				// Reads everything and never answers, until the client leaves.
				for {
					if _, _, err := conn.Read(request.Context()); err != nil {
						return
					}
				}
			},
		},
	}
	for _, stall := range stalls {
		t.Run(stall.name, func(t *testing.T) {
			server := httptest.NewServer(stall.serve)
			defer server.Close()
			endpoint := "ws://" + strings.TrimPrefix(server.URL, "http://") + "/apiws"

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			config := restoredrill.CheckConfig(ctx, endpoint, publicKeyPEM)
			if config.Category != restoredrill.CategoryTimeout || config.HelpGetConfig != restoredrill.AssertionFail {
				t.Fatalf("configuration = %q/%q, want timeout/fail", config.Category, config.HelpGetConfig)
			}

			ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			signIn := restoredrill.CheckSignIn(ctx, endpoint, publicKeyPEM, "scratch_user",
				[]byte("synthetic"), restoredrill.Identity{ID: 1, Username: "scratch_user"})
			if signIn.Category != restoredrill.CategoryTimeout || signIn.SyntheticSignin != restoredrill.AssertionFail {
				t.Fatalf("sign-in = %q/%q, want timeout/fail", signIn.Category, signIn.SyntheticSignin)
			}
		})
	}
}

// A server that refuses the upgrade is a connection fault, however long the
// client keeps retrying.
func TestRestoreDrillCheckRejectedUpgradeStaysConnectionFailure(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	// Generated first: a slow key generation must not eat the deadline.
	publicKeyPEM := validTestPublicKeyPEM(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	result := restoredrill.CheckConfig(ctx, "ws://"+strings.TrimPrefix(server.URL, "http://")+"/apiws", publicKeyPEM)
	if result.Category != restoredrill.CategoryConnectionFailure || result.HelpGetConfig != restoredrill.AssertionFail {
		t.Fatalf("result = %q/%q, want connection_failure/fail", result.Category, result.HelpGetConfig)
	}
}

// stallingDaemon completes the MTProto handshake and connection setup, then
// leaves the stalledID request to onStall.
func stallingDaemon(t *testing.T, stalledID uint32,
	onStall mtproto.HandlerFunc) (string, []byte, *atomic.Bool) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate daemon key: %v", err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("encode daemon key: %v", err)
	}
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	stalled := &atomic.Bool{}
	handler := mtproto.HandlerFunc(func(c *mtproto.Conn, req *mtproto.Request) error {
		body := &bin.Buffer{Buf: req.Body.Buf}
		id, err := body.PeekID()
		if err != nil {
			return err
		}
		// A client without an update handler wraps every request.
		if id == tg.InvokeWithoutUpdatesRequestTypeID {
			body.Skip(bin.Word)
			if id, err = body.PeekID(); err != nil {
				return err
			}
		}
		switch id {
		case tg.InvokeWithLayerRequestTypeID:
			// The client is ready once this is answered.
			return c.SendResult(req, &tg.Config{ThisDC: 2})
		case stalledID:
			stalled.Store(true)
			return onStall(c, req)
		}
		return nil
	})
	server := mtproto.New(exchange.PrivateKey{RSA: key}, 2, mtproto.NewMemoryAuthKeyStore(), handler, nil)
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- server.ServeWebSocket(ctx, listener) }()
	t.Cleanup(func() {
		stop()
		if err := <-served; err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	return "ws://" + listener.Addr().String() + "/apiws",
		pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), stalled
}

func invocationForEndpoint(endpoint string) restoredrill.Invocation {
	return restoredrill.Invocation{
		SchemaVersion:            1,
		Mode:                     "synthetic-only",
		Endpoint:                 endpoint,
		ScratchTargetOwned:       true,
		NetworkNamespaceIsolated: true,
		DaemonIdentityPinned:     true,
		RegistrationClosed:       true,
	}
}

func protectedTestInvocation(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	if err := unix.Chmod(directory, 0o700); err != nil {
		t.Fatal("could not protect test invocation directory")
	}
	encoded, err := json.Marshal(invocationForEndpoint("ws://127.0.0.1:2444/apiws"))
	if err != nil {
		t.Fatal("could not encode test invocation")
	}
	writeProtectedTestFile(t, directory, "invocation.json", encoded, 0o600)
	writeProtectedTestFile(t, directory, "username", []byte("scratch_user\n"), 0o400)
	writeProtectedTestFile(t, directory, "password", []byte("Synthetic-Password\n"), 0o400)
	writeProtectedTestFile(t, directory, "server.pub.pem", validTestPublicKeyPEM(t), 0o400)
	return filepath.Join(directory, "invocation.json")
}

func writeProtectedTestFile(t *testing.T, directory, name string, content []byte, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, content, mode); err != nil {
		t.Fatalf("could not write protected test file %q", name)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("could not protect test file %q", name)
	}
}

func validTestPublicKeyPEM(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal("could not generate test key")
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal("could not encode test key")
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}
