package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/teagramhq/teagram-server/internal/discovery"
	"github.com/teagramhq/teagram-server/internal/mtproto"
)

func TestPasswordChallengeErrors(t *testing.T) {
	t.Parallel()
	rpc := &tgerr.Error{Code: 400, Message: "PHONE_CODE_EXPIRED"}
	if err := smokeRPCError("auth.sendCode", rpc); !errors.Is(err, rpc) {
		t.Fatalf("sendCode RPC failure = %v, want wrapped original", err)
	}
	if err := expectPasswordChallenge(rpc); !errors.Is(err, rpc) {
		t.Fatalf("RPC failure = %v, want wrapped original", err)
	}
	if err := expectPasswordChallenge(&tgerr.Error{Code: 401, Message: "SESSION_PASSWORD_NEEDED"}); err != nil {
		t.Fatalf("password challenge = %v", err)
	}
	transportErr := errors.New("dial tcp 127.0.0.1:2443: connection refused")
	if err := expectPasswordChallenge(transportErr); !errors.Is(err, transportErr) || !strings.Contains(err.Error(), "transport failed") {
		t.Fatalf("transport failure = %v", err)
	}
	if err := smokeRPCError("auth.sendCode", transportErr); !errors.Is(err, transportErr) {
		t.Fatalf("sendCode transport failure = %v, want wrapped original", err)
	}
	if err := expectPasswordChallenge(nil); err == nil || !strings.Contains(err.Error(), "did not require") {
		t.Fatalf("unexpected success = %v", err)
	}
}

func TestReadSmokeCredentialRequiresProtectedSingleLineFile(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		value   string
		mode    os.FileMode
		wantErr bool
	}{
		{name: "private line with newline", value: "cutover_smoke\n", mode: 0o600},
		{name: "empty", value: "", mode: 0o600, wantErr: true},
		{name: "multiple lines", value: "first\nsecond", mode: 0o600, wantErr: true},
		{name: "world readable", value: "cutover_smoke", mode: 0o644, wantErr: true},
		{name: "too large", value: strings.Repeat("x", maxSmokeCredential+1), mode: 0o600, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "credential")
			if err := os.WriteFile(path, []byte(test.value), test.mode); err != nil {
				t.Fatalf("write credential fixture: %v", err)
			}
			if err := os.Chmod(path, test.mode); err != nil {
				t.Fatalf("set credential permissions: %v", err)
			}
			got, err := readSmokeCredential(path, "username")
			if test.wantErr {
				if err == nil {
					t.Fatal("readSmokeCredential succeeded, want failure")
				}
				return
			}
			if err != nil {
				t.Fatalf("readSmokeCredential: %v", err)
			}
			if string(got) != "cutover_smoke" {
				t.Fatalf("credential = %q, want cutover_smoke", got)
			}
			clear(got)
		})
	}
}

func TestReadSmokeProfilePhotoRejectsOversizedPayload(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "profile.jpg")
	if err := os.WriteFile(path, make([]byte, maxSmokePhoto+1), 0o600); err != nil {
		t.Fatalf("write oversized photo fixture: %v", err)
	}
	if _, err := readSmokeProfilePhoto(path); err == nil || !strings.Contains(err.Error(), "profile photo fixture size") {
		t.Fatalf("read oversized profile photo error = %v, want size rejection", err)
	}
}

func TestValidateMediaPhotoUpdatesAllowsSmallPhotoWithoutMByDefault(t *testing.T) {
	t.Parallel()

	smallPhoto := &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateNewMessage{Message: &tg.Message{Media: &tg.MessageMediaPhoto{Photo: &tg.Photo{
			ID: 1,
			Sizes: []tg.PhotoSizeClass{
				&tg.PhotoStrippedSize{Type: "i", Bytes: []byte{1, 40, 40, 0xff}},
				&tg.PhotoSize{Type: "s", W: 200, H: 200, Size: 10_000},
			},
		}}}},
	}}
	if err := validateMediaPhotoUpdates(smallPhoto, false); err != nil {
		t.Fatalf("validate 200x200 media photo without m thumbnail: %v", err)
	}
}

func TestValidateMediaPhotoUpdatesRequiresSentPhotoAndThumbnails(t *testing.T) {
	t.Parallel()

	valid := &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateNewMessage{Message: &tg.Message{Media: &tg.MessageMediaPhoto{Photo: &tg.Photo{
			ID: 1,
			Sizes: []tg.PhotoSizeClass{
				&tg.PhotoStrippedSize{Type: "i", Bytes: []byte{1, 40, 40, 0xff}},
				&tg.PhotoSize{Type: "m", W: 320, H: 320, Size: 120},
				&tg.PhotoSize{Type: "w", W: 1600, H: 1600, Size: 10_000},
			},
		}}}},
	}}
	if err := validateMediaPhotoUpdates(valid, true); err != nil {
		t.Fatalf("validate media photo updates: %v", err)
	}

	fallback := &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateNewMessage{Message: &tg.Message{Media: &tg.MessageMediaPhoto{Photo: &tg.Photo{
			ID:    1,
			Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "w", W: 1600, H: 1600, Size: 10_000}},
		}}}},
	}}
	if err := validateMediaPhotoUpdates(fallback, true); err == nil || !strings.Contains(err.Error(), "stripped thumbnail") {
		t.Fatalf("validate original-only fallback error = %v, want missing stripped thumbnail", err)
	}

	missingM := &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateNewMessage{Message: &tg.Message{Media: &tg.MessageMediaPhoto{Photo: &tg.Photo{
			ID: 1,
			Sizes: []tg.PhotoSizeClass{
				&tg.PhotoStrippedSize{Type: "i", Bytes: []byte{1, 40, 40, 0xff}},
				&tg.PhotoSize{Type: "w", W: 1600, H: 1600, Size: 10_000},
			},
		}}}},
	}}
	if err := validateMediaPhotoUpdates(missingM, true); err == nil || !strings.Contains(err.Error(), "m thumbnail") {
		t.Fatalf("validate photo without m thumbnail error = %v, want missing m thumbnail", err)
	}

	invalid := &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateNewMessage{Message: &tg.Message{Media: &tg.MessageMediaEmpty{}}},
	}}
	if err := validateMediaPhotoUpdates(invalid, false); err == nil || !strings.Contains(err.Error(), "no photo message") {
		t.Fatalf("validate empty media updates error = %v, want missing photo message", err)
	}
}

func TestWaitForSmokeGateHonorsContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	path := filepath.Join(t.TempDir(), "not-ready")
	if err := waitForSmokeGate(ctx, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("waitForSmokeGate error = %v, want context cancellation", err)
	}
}

func TestProbePerformsObfuscatedAbridgedAuthKeyExchange(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), probeTimeout)
	defer cancel()

	rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
	if err != nil {
		t.Fatalf("generate server RSA key: %v", err)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for MTProto: %v", err)
	}
	keyStore := mtproto.NewMemoryAuthKeyStore()
	server := mtproto.New(exchange.PrivateKey{RSA: rsaKey}, 2, keyStore, nil, nil)
	serverCtx, stopServer := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() { served <- server.Serve(serverCtx, listener) }()
	t.Cleanup(func() {
		stopServer()
		if err := <-served; err != nil {
			t.Errorf("MTProto server stopped with error: %v", err)
		}
	})

	document, err := discovery.NewDocument(listener.Addr().String(), 2, &rsaKey.PublicKey, false, "")
	if err != nil {
		t.Fatalf("build client discovery: %v", err)
	}
	body, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("encode client discovery: %v", err)
	}
	discoveryServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("discovery method = %s, want GET", r.Method)
		}
		if _, err := w.Write(body); err != nil {
			t.Errorf("write client discovery: %v", err)
		}
	}))
	defer discoveryServer.Close()

	if err := probe(ctx, listener.Addr().String(), discoveryServer.URL, discoveryServer.Client()); err != nil {
		t.Fatalf("probe MTProto listener: %v", err)
	}
	discoveryPath := filepath.Join(t.TempDir(), "client.json")
	if err := os.WriteFile(discoveryPath, body, 0o600); err != nil {
		t.Fatalf("write local client discovery: %v", err)
	}
	if err := probeFile(ctx, listener.Addr().String(), discoveryPath); err != nil {
		t.Fatalf("probe MTProto listener with local client discovery: %v", err)
	}
}

func TestProbeRejectsTCPListenerThatStallsBeforeAuthKeyExchange(t *testing.T) {
	t.Parallel()

	rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
	if err != nil {
		t.Fatalf("generate server RSA key: %v", err)
	}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for stalled MTProto: %v", err)
	}

	document, err := discovery.NewDocument(listener.Addr().String(), 2, &rsaKey.PublicKey, false, "")
	if err != nil {
		t.Fatalf("build client discovery: %v", err)
	}
	body, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("encode client discovery: %v", err)
	}
	discoveryServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("discovery method = %s, want GET", r.Method)
		}
		if _, err := w.Write(body); err != nil {
			t.Errorf("write client discovery: %v", err)
		}
	}))
	defer discoveryServer.Close()

	const handshakeTimeout = time.Second
	ctx, cancel := context.WithTimeout(t.Context(), handshakeTimeout)
	defer cancel()
	accepted := make(chan struct{})
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() {
			if err := conn.Close(); err != nil {
				t.Errorf("close stalled MTProto connection: %v", err)
			}
		}()
		close(accepted)
		<-ctx.Done()
	}()
	t.Cleanup(func() {
		cancel()
		if err := listener.Close(); err != nil {
			t.Errorf("close stalled MTProto listener: %v", err)
		}
		select {
		case <-serverDone:
		case <-time.After(time.Second):
			t.Error("stalled listener did not stop")
		}
	})

	started := time.Now()
	probeDone := make(chan error, 1)
	go func() {
		probeDone <- probe(ctx, listener.Addr().String(), discoveryServer.URL, discoveryServer.Client())
	}()
	deadline := time.NewTimer(handshakeTimeout + 250*time.Millisecond)
	defer deadline.Stop()
	var probeErr error
	probeReturned := false
	select {
	case <-accepted:
	case probeErr = <-probeDone:
		probeReturned = true
	case <-deadline.C:
		t.Fatal("probe did not reach the TCP listener before its deadline")
	}
	select {
	case <-accepted:
	case <-deadline.C:
		t.Fatal("probe did not establish TCP before its deadline")
	}
	if !probeReturned {
		select {
		case probeErr = <-probeDone:
		case <-deadline.C:
			t.Fatal("probe did not return an error by its deadline")
		}
	}
	if probeErr == nil {
		t.Fatal("probe succeeded without completing the MTProto auth-key exchange")
	}
	if elapsed := time.Since(started); elapsed > handshakeTimeout+250*time.Millisecond {
		t.Fatalf("probe returned after %s, past its deadline", elapsed)
	}
}

// A canceled caller stops the client before it is ready, and gotd reports that
// stop as success without ever calling the callback.
func TestSmokeClientRunsFailWhenCallbackDidNotRun(t *testing.T) {
	t.Parallel()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	runs := map[string]func(context.Context, string, int) error{
		"app config": func(ctx context.Context, host string, port int) error {
			_, err := readAppConfig(ctx, telegram.NewClient(1, "hash", telegram.Options{
				DC:             2,
				DCList:         dcs.List{Options: []tg.DCOption{{ID: 2, IPAddress: host, Port: port}}},
				PublicKeys:     []telegram.PublicKey{{RSA: &key.PublicKey}},
				Resolver:       dcs.Plain(dcs.PlainOptions{}),
				SessionStorage: &session.StorageMemory{},
			}))
			return err
		},
		"sign-in": func(ctx context.Context, host string, port int) error {
			return signIn(ctx, net.JoinHostPort(host, strconv.Itoa(port)),
				serverIdentity{dcID: 2, port: port, publicKey: &key.PublicKey},
				"scratch_user", []byte("synthetic"), nil)
		},
	}
	for name, run := range runs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer func() {
					if err := conn.Close(); err != nil {
						t.Errorf("close connection: %v", err)
					}
				}()
				// Cancel once the client is mid-handshake, then hang up: a
				// cancel alone does not unblock its TCP read.
				if _, err := conn.Read(make([]byte, 1)); err != nil {
					t.Errorf("read client handshake: %v", err)
				}
				cancel()
			}()
			defer func() {
				if err := listener.Close(); err != nil {
					t.Errorf("close listener: %v", err)
				}
				<-done
			}()

			address, ok := listener.Addr().(*net.TCPAddr)
			if !ok {
				t.Fatalf("listener address is %T", listener.Addr())
			}
			if err := run(ctx, address.IP.String(), address.Port); !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want context canceled", err)
			}
		})
	}
}

func TestLiveTargetUsesMTProtoPort2443(t *testing.T) {
	t.Parallel()
	_, port, err := net.SplitHostPort(liveMTProtoEndpoint)
	if err != nil {
		t.Fatalf("split live MTProto endpoint: %v", err)
	}
	if port != "2443" {
		t.Fatalf("live target port = %q, want 2443", port)
	}
}

func TestParseInviteAppConfig(t *testing.T) {
	t.Parallel()

	appConfig := &tg.HelpAppConfig{Config: &tg.JSONObject{Value: []tg.JSONObjectValue{{
		Key: "registration_mode", Value: &tg.JSONString{Value: "invite"},
	}, {
		Key: "user_invites_enabled", Value: &tg.JSONBool{Value: true},
	}, {
		Key: "user_invite_quota", Value: &tg.JSONNumber{Value: 5},
	}}}}
	got, err := parseInviteAppConfig(appConfig)
	if err != nil {
		t.Fatalf("parseInviteAppConfig: %v", err)
	}
	if got.registrationMode != "invite" || !got.userInvitesEnabled || got.userInviteQuota != 5 {
		t.Fatalf("settings = %+v, want invite, enabled, quota 5", got)
	}
}

func TestValidateAppConfigRegistrationMode(t *testing.T) {
	t.Parallel()

	settings := inviteAppConfig{registrationMode: "open"}
	if err := validateAppConfig(settings, "open", -1); err != nil {
		t.Fatalf("validate open registration mode: %v", err)
	}
	if err := validateAppConfig(settings, "invite", -1); err == nil || !strings.Contains(err.Error(), `want "invite"`) {
		t.Fatalf("validate mismatched registration mode = %v, want mismatch error", err)
	}

	inviteSettings := inviteAppConfig{
		registrationMode:   "invite",
		userInvitesEnabled: true,
		userInviteQuota:    3,
	}
	if err := validateAppConfig(inviteSettings, "", 3); err != nil {
		t.Fatalf("validate invite quota 3: %v", err)
	}
	if err := validateAppConfig(inviteSettings, "", 2); err == nil || !strings.Contains(err.Error(), "user_invite_quota=3") {
		t.Fatalf("validate invite quota 2 = %v, want quota mismatch error", err)
	}
}

func TestParseWebsocketTarget(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		endpoint string
		origin   string
		wantHost string
		wantPort int
		wantErr  bool
	}{
		{
			name:     "public listener with explicit port",
			endpoint: "ws://127.0.0.1:2446/apiws", origin: "https://web.example.test",
			wantHost: "127.0.0.1", wantPort: 2446,
		},
		{
			name:     "secure listener default port",
			endpoint: "wss://server.example.test/apiws", origin: "https://web.example.test",
			wantHost: "server.example.test", wantPort: 443,
		},
		{name: "wrong path", endpoint: "ws://127.0.0.1:2446/", origin: "https://web.example.test", wantErr: true},
		{name: "missing origin host", endpoint: "ws://127.0.0.1:2446/apiws", origin: "https://", wantErr: true},
		{name: "query string", endpoint: "ws://127.0.0.1:2446/apiws?x=1", origin: "https://web.example.test", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseWebsocketTarget(test.endpoint, test.origin)
			if test.wantErr {
				if err == nil {
					t.Fatal("parseWebsocketTarget succeeded, want failure")
				}
				return
			}
			if err != nil {
				t.Fatalf("parseWebsocketTarget: %v", err)
			}
			if got.endpoint != test.endpoint || got.host != test.wantHost || got.port != test.wantPort {
				t.Fatalf("parseWebsocketTarget = %+v, want endpoint=%q host=%q port=%d",
					got, test.endpoint, test.wantHost, test.wantPort)
			}
		})
	}
}

func TestParseInviteAppConfigRejectsIncompleteOrInvalidSettings(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		values []tg.JSONObjectValue
	}{
		{
			name: "missing quota",
			values: []tg.JSONObjectValue{{Key: "registration_mode", Value: &tg.JSONString{Value: "invite"}},
				{Key: "user_invites_enabled", Value: &tg.JSONBool{Value: true}}},
		},
		{
			name: "fractional quota",
			values: []tg.JSONObjectValue{{Key: "registration_mode", Value: &tg.JSONString{Value: "invite"}},
				{Key: "user_invites_enabled", Value: &tg.JSONBool{Value: true}},
				{Key: "user_invite_quota", Value: &tg.JSONNumber{Value: 5.5}}},
		},
		{
			name: "wrong enabled type",
			values: []tg.JSONObjectValue{{Key: "registration_mode", Value: &tg.JSONString{Value: "invite"}},
				{Key: "user_invites_enabled", Value: &tg.JSONString{Value: "true"}},
				{Key: "user_invite_quota", Value: &tg.JSONNumber{Value: 5}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := parseInviteAppConfig(&tg.HelpAppConfig{Config: &tg.JSONObject{Value: tc.values}}); err == nil {
				t.Fatal("parseInviteAppConfig succeeded with invalid settings")
			}
		})
	}
}
