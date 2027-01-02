package config_test

import (
	"bytes"
	"encoding/hex"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
)

// validEncKey is 64 hex chars = 32 bytes, the required master-key length.
const validEncKey = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"

func discardLog() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestLoadRejectsRetiredBootstrapEnvBeforeInitialization(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value string
	}{
		{name: "username", key: "TG_BOOTSTRAP_USERNAME", value: "secret-sentinel"},
		{name: "password", key: "TG_BOOTSTRAP_PASSWORD", value: "secret-sentinel"},
		{name: "password file", key: "TG_BOOTSTRAP_PASSWORD_FILE", value: "/run/secrets/secret-sentinel"},
		{name: "empty username", key: "TG_BOOTSTRAP_USERNAME"},
		{name: "empty password", key: "TG_BOOTSTRAP_PASSWORD"},
		{name: "empty password file", key: "TG_BOOTSTRAP_PASSWORD_FILE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Invalid unrelated settings prove the retired-key check runs before
			// the rest of the full server configuration load.
			t.Setenv("TG_LISTEN_ADDR", "not-an-address")
			t.Setenv("TG_POSTGRES_DSN", "")
			t.Setenv("TG_AUTHKEY_ENC_KEY", "")
			t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")
			t.Setenv(tt.key, tt.value)

			var logs bytes.Buffer
			_, err := config.Load(slog.New(slog.NewTextHandler(&logs, nil)))
			if err == nil {
				t.Fatal("Load succeeded with a retired bootstrap variable")
			}
			if err.Error() != tt.key+" is no longer supported" {
				t.Fatalf("Load error = %q, want only retired key %q", err, tt.key)
			}
			if strings.Contains(err.Error(), "secret-sentinel") {
				t.Fatalf("Load error contains a secret sentinel: %q", err)
			}
			if logs.Len() != 0 {
				t.Fatalf("Load logs = %q, want empty", logs.String())
			}
		})
	}
}

func TestLoadDefaults(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_WEBSOCKET_BROWSER_ONLY", "")
	t.Setenv("TG_PUBLIC_WEBSOCKET_BROWSER_ONLY", "")
	t.Setenv("TG_UPLOAD_MAX_BYTES", "")
	t.Setenv("TG_RECOVERY_EMAIL", "off")
	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ListenAddr != ":2443" {
		t.Errorf("ListenAddr = %q, want :2443", cfg.ListenAddr)
	}
	if cfg.WebSocketListenAddr != "" {
		t.Errorf("WebSocketListenAddr = %q, want disabled by default", cfg.WebSocketListenAddr)
	}
	if len(cfg.WebSocketOriginPatterns) != 0 {
		t.Errorf("WebSocketOriginPatterns = %v, want no browser origins by default", cfg.WebSocketOriginPatterns)
	}
	if cfg.WebSocketBrowserOnly || cfg.PublicWebSocketBrowserOnly {
		t.Errorf("WebSocket browser-only settings = (%t, %t), want both disabled by default", cfg.WebSocketBrowserOnly, cfg.PublicWebSocketBrowserOnly)
	}
	if cfg.DCID != 2 {
		t.Errorf("DCID = %d, want 2", cfg.DCID)
	}
	if cfg.PostgresDSN != "postgres://localhost/tg" {
		t.Errorf("PostgresDSN = %q", cfg.PostgresDSN)
	}
	if len(cfg.AuthKeyEncKey) != 32 {
		t.Errorf("AuthKeyEncKey len = %d, want 32", len(cfg.AuthKeyEncKey))
	}
	if cfg.MaxFileBytes != 104857600 {
		t.Errorf("MaxFileBytes = %d, want 104857600", cfg.MaxFileBytes)
	}
	if cfg.UploadPartTTL != 6*time.Hour {
		t.Errorf("UploadPartTTL = %v, want 6h", cfg.UploadPartTTL)
	}
	if cfg.RecoveryEmailMode != config.RecoveryEmailOff {
		t.Errorf("RecoveryEmailMode = %q, want off", cfg.RecoveryEmailMode)
	}
	if cfg.BlobDir != "blobs" {
		t.Errorf("BlobDir = %q, want blobs", cfg.BlobDir)
	}
	if cfg.MaxUserStorageBytes != 2<<30 {
		t.Errorf("MaxUserStorageBytes = %d, want %d", cfg.MaxUserStorageBytes, int64(2<<30))
	}
	// Rate limit defaults.
	if cfg.RateLimits.MessageSend.Limit != 60 {
		t.Errorf("MessageSend limit = %d, want 60", cfg.RateLimits.MessageSend.Limit)
	}
	if cfg.RateLimits.MessageSend.Window != 60*time.Second {
		t.Errorf("MessageSend window = %v, want 60s", cfg.RateLimits.MessageSend.Window)
	}
	if cfg.RateLimits.CreateChat.Limit != 20 {
		t.Errorf("CreateChat limit = %d, want 20", cfg.RateLimits.CreateChat.Limit)
	}
	if cfg.RateLimits.CreateChat.Window != 24*time.Hour {
		t.Errorf("CreateChat window = %v, want 24h", cfg.RateLimits.CreateChat.Window)
	}
	if cfg.RateLimits.AddChatUser.Limit != 120 {
		t.Errorf("AddChatUser limit = %d, want 120", cfg.RateLimits.AddChatUser.Limit)
	}
	if cfg.RateLimits.AddChatUser.Window != 24*time.Hour {
		t.Errorf("AddChatUser window = %v, want 24h", cfg.RateLimits.AddChatUser.Window)
	}
	if cfg.RateLimits.CreateChannel.Limit != 20 {
		t.Errorf("CreateChannel limit = %d, want 20", cfg.RateLimits.CreateChannel.Limit)
	}
	if cfg.RateLimits.CreateChannel.Window != 24*time.Hour {
		t.Errorf("CreateChannel window = %v, want 24h", cfg.RateLimits.CreateChannel.Window)
	}
	if cfg.RateLimits.SearchMessages.Limit != 300 {
		t.Errorf("SearchMessages limit = %d, want 300", cfg.RateLimits.SearchMessages.Limit)
	}
	if cfg.RateLimits.SearchMessages.Window != time.Hour {
		t.Errorf("SearchMessages window = %v, want 1h", cfg.RateLimits.SearchMessages.Window)
	}
	if cfg.RateLimits.GetMessages.Limit != 120 {
		t.Errorf("GetMessages limit = %d, want 120", cfg.RateLimits.GetMessages.Limit)
	}
	if cfg.RateLimits.GetMessages.Window != time.Minute {
		t.Errorf("GetMessages window = %v, want 1m", cfg.RateLimits.GetMessages.Window)
	}
	if cfg.RateLimits.SearchContacts.Limit != 300 {
		t.Errorf("SearchContacts limit = %d, want 300", cfg.RateLimits.SearchContacts.Limit)
	}
	if cfg.RateLimits.SearchContacts.Window != time.Hour {
		t.Errorf("SearchContacts window = %v, want 1h", cfg.RateLimits.SearchContacts.Window)
	}
	if cfg.RateLimits.SearchGlobal.Limit != 300 {
		t.Errorf("SearchGlobal limit = %d, want 300", cfg.RateLimits.SearchGlobal.Limit)
	}
	if cfg.RateLimits.SearchGlobal.Window != time.Hour {
		t.Errorf("SearchGlobal window = %v, want 1h", cfg.RateLimits.SearchGlobal.Window)
	}
	if cfg.RateLimits.PollVote.Limit != 60 {
		t.Errorf("PollVote limit = %d, want 60", cfg.RateLimits.PollVote.Limit)
	}
	if cfg.RateLimits.PollVote.Window != 60*time.Second {
		t.Errorf("PollVote window = %v, want 60s", cfg.RateLimits.PollVote.Window)
	}
	if cfg.RateLimits.SaveFilePart.Limit != 600 {
		t.Errorf("SaveFilePart limit = %d, want 600", cfg.RateLimits.SaveFilePart.Limit)
	}
	if cfg.RateLimits.SaveFilePart.Window != 60*time.Second {
		t.Errorf("SaveFilePart window = %v, want 60s", cfg.RateLimits.SaveFilePart.Window)
	}
	if cfg.RateLimits.GetFile.Limit != 50 {
		t.Errorf("GetFile limit = %d, want 50", cfg.RateLimits.GetFile.Limit)
	}
	if cfg.RateLimits.GetFile.Window != time.Second {
		t.Errorf("GetFile window = %v, want 1s", cfg.RateLimits.GetFile.Window)
	}
	if cfg.RateLimits.GetFileReplica.Limit != 400 {
		t.Errorf("GetFileReplica limit = %d, want 400", cfg.RateLimits.GetFileReplica.Limit)
	}
	if cfg.RateLimits.GetFileReplica.Window != time.Second {
		t.Errorf("GetFileReplica window = %v, want 1s", cfg.RateLimits.GetFileReplica.Window)
	}
	if cfg.RateLimits.UpdateProfile.Limit != 20 {
		t.Errorf("UpdateProfile limit = %d, want 20", cfg.RateLimits.UpdateProfile.Limit)
	}
	if cfg.RateLimits.UpdateProfile.Window != 24*time.Hour {
		t.Errorf("UpdateProfile window = %v, want 24h", cfg.RateLimits.UpdateProfile.Window)
	}
	if cfg.RateLimits.RequestEncryption.Limit != 10 {
		t.Errorf("RequestEncryption limit = %d, want 10", cfg.RateLimits.RequestEncryption.Limit)
	}
	if cfg.RateLimits.RequestEncryption.Window != time.Hour {
		t.Errorf("RequestEncryption window = %v, want 1h", cfg.RateLimits.RequestEncryption.Window)
	}
	if cfg.RateLimits.DiscardEncryption.Limit != 30 {
		t.Errorf("DiscardEncryption limit = %d, want 30", cfg.RateLimits.DiscardEncryption.Limit)
	}
	if cfg.RateLimits.DiscardEncryption.Window != time.Hour {
		t.Errorf("DiscardEncryption window = %v, want 1h", cfg.RateLimits.DiscardEncryption.Window)
	}
	if cfg.RateLimits.CreateStickerSet.Limit != 3 {
		t.Errorf("CreateStickerSet limit = %d, want 3", cfg.RateLimits.CreateStickerSet.Limit)
	}
	if cfg.RateLimits.CreateStickerSet.Window != time.Minute {
		t.Errorf("CreateStickerSet window = %v, want 1m", cfg.RateLimits.CreateStickerSet.Window)
	}
}

func TestLoadUploadsDisabledSetting(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")
	t.Setenv("TG_RECOVERY_EMAIL", "off")

	readSetting := func(t *testing.T) (bool, error) {
		t.Helper()
		cfg, err := config.Load(discardLog())
		if err != nil {
			return false, err
		}
		setting := reflect.ValueOf(cfg).FieldByName("UploadsDisabled")
		if !setting.IsValid() || setting.Kind() != reflect.Bool {
			t.Fatal("config has no boolean UploadsDisabled setting")
		}
		return setting.Bool(), nil
	}

	for _, test := range []struct {
		value string
		want  bool
	}{
		{value: "", want: false},
		{value: "false", want: false},
		{value: "true", want: true},
	} {
		t.Run(strconv.Quote(test.value), func(t *testing.T) {
			t.Setenv("TG_UPLOADS_DISABLED", test.value)
			got, err := readSetting(t)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got != test.want {
				t.Fatalf("UploadsDisabled = %t, want %t for TG_UPLOADS_DISABLED=%q", got, test.want, test.value)
			}
		})
	}

	t.Setenv("TG_UPLOADS_DISABLED", "maybe")
	if _, err := config.Load(discardLog()); err == nil || !strings.Contains(err.Error(), "TG_UPLOADS_DISABLED") {
		t.Fatalf("Load error = %v, want TG_UPLOADS_DISABLED validation error", err)
	}
}

func TestLoadSignUpTermsOfService(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")
	t.Setenv("TG_RECOVERY_EMAIL", "off")
	t.Setenv("TG_TERMS_OF_SERVICE", "")
	readTerms := func() string {
		t.Helper()
		cfg, err := config.Load(discardLog())
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		return cfg.SignUpTermsOfService
	}

	const statement = "Teagram is software. Its authors hold no liability for what operators or users do with a self-hosted Teagram instance. Each instance's operator and its users are responsible for the content on that instance, including sticker and emoji packs users import."
	if got := readTerms(); got != statement {
		t.Fatalf("default sign-up terms = %q, want %q", got, statement)
	}
	const custom = "This instance is operated independently."
	t.Setenv("TG_TERMS_OF_SERVICE", custom)
	if got := readTerms(); got != custom {
		t.Fatalf("configured sign-up terms = %q, want %q", got, custom)
	}
}

func TestLoadRecoveryEmailMode(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	previous, wasSet := os.LookupEnv("TG_RECOVERY_EMAIL")
	if wasSet {
		t.Setenv("TG_RECOVERY_EMAIL", previous)
	}
	if err := os.Unsetenv("TG_RECOVERY_EMAIL"); err != nil {
		t.Fatalf("unset TG_RECOVERY_EMAIL: %v", err)
	}
	if cfg, err := config.Load(discardLog()); err != nil || cfg.RecoveryEmailMode != config.RecoveryEmailOff {
		t.Fatalf("unset TG_RECOVERY_EMAIL: mode=%q err=%v, want off", cfg.RecoveryEmailMode, err)
	}
	for _, test := range []struct {
		value string
		want  config.RecoveryEmailMode
	}{
		{value: "off", want: config.RecoveryEmailOff},
		{value: "contact", want: config.RecoveryEmailContact},
	} {
		t.Run(test.value, func(t *testing.T) {
			t.Setenv("TG_RECOVERY_EMAIL", test.value)
			cfg, err := config.Load(discardLog())
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.RecoveryEmailMode != test.want {
				t.Fatalf("RecoveryEmailMode = %q, want %q", cfg.RecoveryEmailMode, test.want)
			}
		})
	}
}

func TestLoadRejectsInvalidRecoveryEmailMode(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	for _, value := range []string{"Contact", "on", "", "   "} {
		t.Run(strconv.Quote(value), func(t *testing.T) {
			t.Setenv("TG_RECOVERY_EMAIL", value)
			_, err := config.Load(discardLog())
			if err == nil {
				t.Fatalf("Load accepted TG_RECOVERY_EMAIL=%q", value)
			}
			if !strings.Contains(err.Error(), "TG_RECOVERY_EMAIL") {
				t.Fatalf("Load error %q does not name TG_RECOVERY_EMAIL", err)
			}
		})
	}
}

func TestLoadRejectsInvalidRSAFingerprint(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")
	t.Setenv("TG_RSA_KEY_FINGERPRINT", "not-a-fingerprint")

	_, err := config.Load(discardLog())
	if err == nil || !strings.Contains(err.Error(), "TG_RSA_KEY_FINGERPRINT") {
		t.Fatalf("Load error = %v, want a validation error naming TG_RSA_KEY_FINGERPRINT", err)
	}
}

func TestLoadRequiresAndParsesReplicaRSAFingerprint(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")
	t.Setenv("TG_REPLICA_ID", "replica-a")
	t.Setenv("TG_RSA_KEY_FINGERPRINT", "")
	if _, err := config.Load(discardLog()); err == nil || !strings.Contains(err.Error(), "TG_RSA_KEY_FINGERPRINT") {
		t.Fatalf("Load without replica fingerprint error = %v, want required fingerprint error", err)
	}

	t.Setenv("TG_RSA_KEY_FINGERPRINT", "-1234567890123456789")
	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load with configured replica fingerprint: %v", err)
	}
	if cfg.ExpectedRSAFingerprint == nil || *cfg.ExpectedRSAFingerprint != -1234567890123456789 {
		t.Fatalf("expected RSA fingerprint = %v, want -1234567890123456789", cfg.ExpectedRSAFingerprint)
	}
}

func TestLoadServerConfigPreservesPublicLinkPrefix(t *testing.T) {
	const prefix = "https://teagram.tailaa4918.ts.net/"
	t.Setenv("TG_PUBLIC_LINK_PREFIX", prefix)
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")

	cfg, err := config.LoadServerConfig(discardLog())
	if err != nil {
		t.Fatalf("LoadServerConfig: %v", err)
	}
	if cfg.PublicLinkPrefix != prefix {
		t.Fatalf("PublicLinkPrefix = %q, want exact configured value %q", cfg.PublicLinkPrefix, prefix)
	}
}

func TestLoadServerConfigRejectsInvalidFragmentLinkHost(t *testing.T) {
	t.Setenv("TG_PUBLIC_LINK_PREFIX", "https://links.example.test/")
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")
	for _, host := range []string{"https://server.example.test/", "bad/path", "server.teagram.io"} {
		t.Run(host, func(t *testing.T) {
			t.Setenv("TG_FRAGMENT_LINK_HOST", host)
			_, err := config.LoadServerConfig(discardLog())
			if err == nil || !strings.Contains(err.Error(), "TG_FRAGMENT_LINK_HOST") {
				t.Fatalf("LoadServerConfig error = %v, want TG_FRAGMENT_LINK_HOST validation error", err)
			}
		})
	}
}

func TestLoadServerConfigPreservesFragmentLinkHost(t *testing.T) {
	const host = "chat.example.test:443"
	t.Setenv("TG_PUBLIC_LINK_PREFIX", "https://links.example.test/")
	t.Setenv("TG_FRAGMENT_LINK_HOST", host)
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")

	cfg, err := config.LoadServerConfig(discardLog())
	if err != nil {
		t.Fatalf("LoadServerConfig: %v", err)
	}
	if cfg.FragmentLinkHost != host {
		t.Fatalf("FragmentLinkHost = %q, want %q", cfg.FragmentLinkHost, host)
	}
}

func TestLoadServerConfigPreviousPublicLinkPrefixes(t *testing.T) {
	t.Setenv("TG_PUBLIC_LINK_PREFIX", "https://links.example.test/")
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")
	for _, tc := range []struct {
		name  string
		value string
		want  []string
	}{
		{name: "unset"},
		{name: "multiple", value: "https://old.example/, https://older.example/", want: []string{"https://old.example/", "https://older.example/"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TG_PREVIOUS_PUBLIC_LINK_PREFIXES", tc.value)
			cfg, err := config.LoadServerConfig(discardLog())
			if err != nil {
				t.Fatalf("LoadServerConfig: %v", err)
			}
			if !reflect.DeepEqual(cfg.PreviousPublicLinkPrefixes, tc.want) {
				t.Fatalf("previous prefixes = %v, want %v", cfg.PreviousPublicLinkPrefixes, tc.want)
			}
		})
	}
}

func TestLoadServerConfigRejectsInvalidPreviousPublicLinkPrefixes(t *testing.T) {
	t.Setenv("TG_PUBLIC_LINK_PREFIX", "https://links.example.test/")
	for _, value := range []string{"http://old.example/", "https://old.example/,https://Bad.example/", "https://old.example/,,https://older.example/"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("TG_PREVIOUS_PUBLIC_LINK_PREFIXES", value)
			_, err := config.LoadServerConfig(discardLog())
			if err == nil || !strings.Contains(err.Error(), "TG_PREVIOUS_PUBLIC_LINK_PREFIXES") {
				t.Fatalf("LoadServerConfig error = %v, want TG_PREVIOUS_PUBLIC_LINK_PREFIXES validation error", err)
			}
		})
	}
}

func TestLoadReplicaID(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")
	t.Setenv("TG_REPLICA_ID", "edge-2")
	t.Setenv("TG_RSA_KEY_FINGERPRINT", "-2")

	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ReplicaID != "edge-2" {
		t.Fatalf("ReplicaID = %q, want edge-2", cfg.ReplicaID)
	}
}

func TestLoadRejectsInvalidReplicaID(t *testing.T) {
	cases := []string{
		"bad id",
		"edge/2",
		strings.Repeat("a", 65),
	}
	for _, replicaID := range cases {
		t.Run(replicaID, func(t *testing.T) {
			t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
			t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
			t.Setenv("TG_REPLICA_ID", replicaID)

			_, err := config.Load(discardLog())
			if err == nil {
				t.Fatal("Load accepted invalid TG_REPLICA_ID")
			}
			if !strings.Contains(err.Error(), "TG_REPLICA_ID") {
				t.Fatalf("Load error = %q, want TG_REPLICA_ID", err)
			}
		})
	}
}

func TestLoadWebSocketListenAddr(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_WEBSOCKET_LISTEN_ADDR", "127.0.0.1:2445")
	t.Setenv("TG_WEBSOCKET_BROWSER_ONLY", "true")
	t.Setenv("TG_PUBLIC_WEBSOCKET_BROWSER_ONLY", "")

	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.WebSocketListenAddr != "127.0.0.1:2445" {
		t.Fatalf("WebSocketListenAddr = %q, want configured address", cfg.WebSocketListenAddr)
	}
	if !cfg.WebSocketBrowserOnly || cfg.PublicWebSocketBrowserOnly {
		t.Errorf("WebSocket browser-only settings = (%t, %t), want default listener only", cfg.WebSocketBrowserOnly, cfg.PublicWebSocketBrowserOnly)
	}
}

func TestLoadPublicWebSocketSettings(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_REGISTRATION", "open")
	t.Setenv("TG_PUBLIC_WEBSOCKET_LISTEN_ADDR", "127.0.0.1:2446")
	t.Setenv("TG_PUBLIC_REGISTRATION", "invite")
	t.Setenv("TG_PUBLIC_WEBSOCKET_ALLOWED_ORIGINS", "https://web.teagram.io")
	t.Setenv("TG_PUBLIC_WEBSOCKET_BROWSER_ONLY", "true")

	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.PublicWebSocketListenAddr; got != "127.0.0.1:2446" {
		t.Errorf("PublicWebSocketListenAddr = %q, want 127.0.0.1:2446", got)
	}
	if got := cfg.PublicRegistrationMode; got != config.RegistrationInvite {
		t.Errorf("PublicRegistrationMode = %q, want invite", got)
	}
	if got := cfg.RegistrationMode; got != config.RegistrationOpen {
		t.Errorf("RegistrationMode = %q, want open on the existing listeners", got)
	}
	if got := strings.Join(cfg.PublicWebSocketOriginPatterns, ","); got != "https://web.teagram.io" {
		t.Errorf("PublicWebSocketOriginPatterns = %v, want [https://web.teagram.io]", cfg.PublicWebSocketOriginPatterns)
	}
	if err := cfg.ValidateRegistrationMode(); err != nil {
		t.Fatalf("ValidateRegistrationMode: %v", err)
	}
	if !cfg.PublicWebSocketBrowserOnly || cfg.WebSocketBrowserOnly {
		t.Errorf("WebSocket browser-only settings = (%t, %t), want public only", cfg.WebSocketBrowserOnly, cfg.PublicWebSocketBrowserOnly)
	}
}

func TestLoadPublicWebSocketAdvertiseAddr(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")
	t.Setenv("TG_LISTEN_ADDR", ":2443")
	t.Setenv("TG_ADVERTISE_ADDR", "tailnet.example.test:2443")

	tests := []struct {
		name      string
		listen    string
		advertise string
		wantHost  string
		wantPort  int
		wantErr   string
	}{
		{name: "unset", advertise: ""},
		{name: "valid", listen: "127.0.0.1:2446", advertise: "server.teagram.io:443", wantHost: "server.teagram.io", wantPort: 443},
		{name: "missing public listener", advertise: "server.teagram.io:443", wantErr: "TG_PUBLIC_WEBSOCKET_ADVERTISE_ADDR requires TG_PUBLIC_WEBSOCKET_LISTEN_ADDR"},
		{name: "not host port", listen: "127.0.0.1:2446", advertise: "server.teagram.io", wantErr: "TG_PUBLIC_WEBSOCKET_ADVERTISE_ADDR"},
		{name: "empty host", listen: "127.0.0.1:2446", advertise: ":443", wantErr: "TG_PUBLIC_WEBSOCKET_ADVERTISE_ADDR"},
		{name: "non-integer port", listen: "127.0.0.1:2446", advertise: "server.teagram.io:https", wantErr: "TG_PUBLIC_WEBSOCKET_ADVERTISE_ADDR"},
		{name: "port out of range", listen: "127.0.0.1:2446", advertise: "server.teagram.io:65536", wantErr: "TG_PUBLIC_WEBSOCKET_ADVERTISE_ADDR"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TG_PUBLIC_WEBSOCKET_LISTEN_ADDR", tt.listen)
			t.Setenv("TG_PUBLIC_WEBSOCKET_ADVERTISE_ADDR", tt.advertise)
			cfg, err := config.Load(discardLog())
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Load error = %v, want error containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.PublicWebSocketAdvertiseHost != tt.wantHost || cfg.PublicWebSocketAdvertisePort != tt.wantPort {
				t.Fatalf("public WebSocket advertise = %s:%d, want %s:%d", cfg.PublicWebSocketAdvertiseHost, cfg.PublicWebSocketAdvertisePort, tt.wantHost, tt.wantPort)
			}
		})
	}
}

func TestLoadPublicRegistrationDefaultsClosed(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_PUBLIC_REGISTRATION", "")

	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.PublicRegistrationMode; got != config.RegistrationClosed {
		t.Fatalf("PublicRegistrationMode = %q, want closed", got)
	}
}

func TestValidateRegistrationModeRejectsInvalidPublicMode(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_PUBLIC_REGISTRATION", "unknown")

	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := cfg.ValidateRegistrationMode(); err == nil || !strings.Contains(err.Error(), "TG_PUBLIC_REGISTRATION") {
		t.Fatalf("ValidateRegistrationMode = %v, want error naming TG_PUBLIC_REGISTRATION", err)
	}
}

func TestLoadRejectsMalformedPublicWebSocketOriginPattern(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_PUBLIC_WEBSOCKET_ALLOWED_ORIGINS", "https://web.teagram.io,[")

	_, err := config.Load(discardLog())
	if err == nil || !strings.Contains(err.Error(), "TG_PUBLIC_WEBSOCKET_ALLOWED_ORIGINS") {
		t.Fatalf("Load error = %v, want malformed public origin variable", err)
	}
}

func TestLoadRejectsInvalidWebSocketBrowserOnly(t *testing.T) {
	for _, name := range []string{"TG_WEBSOCKET_BROWSER_ONLY", "TG_PUBLIC_WEBSOCKET_BROWSER_ONLY"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
			t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
			t.Setenv("TG_WEBSOCKET_BROWSER_ONLY", "")
			t.Setenv("TG_PUBLIC_WEBSOCKET_BROWSER_ONLY", "")
			t.Setenv(name, "maybe")

			_, err := config.Load(discardLog())
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("Load error = %v, want it to name invalid boolean %s", err, name)
			}
		})
	}
}

func TestLoadRejectsBrowserOnlyWithoutListener(t *testing.T) {
	for _, tt := range []struct {
		name       string
		setting    string
		listenName string
	}{
		{name: "default", setting: "TG_WEBSOCKET_BROWSER_ONLY", listenName: "TG_WEBSOCKET_LISTEN_ADDR"},
		{name: "public", setting: "TG_PUBLIC_WEBSOCKET_BROWSER_ONLY", listenName: "TG_PUBLIC_WEBSOCKET_LISTEN_ADDR"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
			t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
			t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")
			t.Setenv("TG_WEBSOCKET_LISTEN_ADDR", "")
			t.Setenv("TG_PUBLIC_WEBSOCKET_LISTEN_ADDR", "")
			t.Setenv("TG_PUBLIC_WEBSOCKET_ADVERTISE_ADDR", "")
			t.Setenv("TG_WEBSOCKET_BROWSER_ONLY", "")
			t.Setenv("TG_PUBLIC_WEBSOCKET_BROWSER_ONLY", "")
			t.Setenv(tt.setting, "true")

			_, err := config.Load(discardLog())
			if err == nil || !strings.Contains(err.Error(), tt.setting+" requires "+tt.listenName) {
				t.Fatalf("Load error = %v, want %s to require %s", err, tt.setting, tt.listenName)
			}
		})
	}
}

func TestLoadClientConfigRejectsInvalidWebSocketBrowserOnly(t *testing.T) {
	t.Setenv("TG_LISTEN_ADDR", ":2443")
	t.Setenv("TG_ADVERTISE_ADDR", "mtproto.example.test:2443")
	t.Setenv("TG_WEBSOCKET_LISTEN_ADDR", "127.0.0.1:2444")
	t.Setenv("TG_WEBSOCKET_BROWSER_ONLY", "maybe")
	t.Setenv("TG_TURNSTILE_SITE_KEY", "")
	t.Setenv("TG_TURNSTILE_SECRET_KEY", "")
	t.Setenv("TG_TURNSTILE_SECRET_KEY_FILE", "")
	t.Setenv("TG_TURNSTILE_SIGNIN_ENABLED", "")

	_, err := config.LoadClientConfig()
	if err == nil || !strings.Contains(err.Error(), "TG_WEBSOCKET_BROWSER_ONLY") {
		t.Fatalf("LoadClientConfig error = %v, want it to name TG_WEBSOCKET_BROWSER_ONLY", err)
	}
}

func TestLoadClientConfigRejectsBrowserOnlyWithoutListener(t *testing.T) {
	t.Setenv("TG_LISTEN_ADDR", ":2443")
	t.Setenv("TG_ADVERTISE_ADDR", "mtproto.example.test:2443")
	t.Setenv("TG_WEBSOCKET_LISTEN_ADDR", "")
	t.Setenv("TG_WEBSOCKET_BROWSER_ONLY", "true")
	t.Setenv("TG_TURNSTILE_SITE_KEY", "")
	t.Setenv("TG_TURNSTILE_SECRET_KEY", "")
	t.Setenv("TG_TURNSTILE_SECRET_KEY_FILE", "")
	t.Setenv("TG_TURNSTILE_SIGNIN_ENABLED", "")

	_, err := config.LoadClientConfig()
	if err == nil || !strings.Contains(err.Error(), "TG_WEBSOCKET_BROWSER_ONLY requires TG_WEBSOCKET_LISTEN_ADDR") {
		t.Fatalf("LoadClientConfig error = %v, want missing WebSocket listener", err)
	}
}

func TestLoadWebSocketOriginPatterns(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_WEBSOCKET_ALLOWED_ORIGINS", "https://web.telegram.org, https://webk.telegram.org,")

	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []string{"https://web.telegram.org", "https://webk.telegram.org"}
	if strings.Join(cfg.WebSocketOriginPatterns, ",") != strings.Join(want, ",") {
		t.Fatalf("WebSocketOriginPatterns = %v, want %v", cfg.WebSocketOriginPatterns, want)
	}
}

func TestLoadRejectsMalformedWebSocketOriginPattern(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_WEBSOCKET_ALLOWED_ORIGINS", "https://web.telegram.org,[")

	_, err := config.Load(discardLog())
	if err == nil {
		t.Fatal("Load accepted a malformed WebSocket origin pattern")
	}
	for _, want := range []string{"TG_WEBSOCKET_ALLOWED_ORIGINS", "["} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Load error = %q, want it to name %q", err, want)
		}
	}
}

func TestLoadBlobDir(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_BLOB_DIR", "/var/lib/teagramd/blobs")
	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.BlobDir != "/var/lib/teagramd/blobs" {
		t.Errorf("BlobDir = %q", cfg.BlobDir)
	}
}

func TestLoadErasureJournalDir(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	for _, test := range []struct{ rsaKey, dir, want string }{
		{rsaKey: "", dir: "", want: "erasure-journal"},
		{rsaKey: "/var/lib/teagram/server_key.pem", dir: "", want: "/var/lib/teagram/erasure-journal"},
		{rsaKey: "/var/lib/teagram/server_key.pem", dir: "/srv/journal", want: "/srv/journal"},
	} {
		t.Setenv("TG_RSA_KEY_PATH", test.rsaKey)
		t.Setenv("TG_ERASURE_JOURNAL_DIR", test.dir)
		cfg, err := config.Load(discardLog())
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.ErasureJournalDir != test.want {
			t.Errorf("ErasureJournalDir with key %q and dir %q = %q, want %q", test.rsaKey, test.dir, cfg.ErasureJournalDir, test.want)
		}
	}
}

func TestLoadMaxUserStorageBytes(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	tests := map[string]struct {
		raw     string
		want    int64
		wantErr bool
	}{
		"unset":       {raw: "", want: 2 << 30},
		"override":    {raw: "1048576", want: 1048576},
		"not integer": {raw: "2GB", wantErr: true},
		"zero":        {raw: "0", wantErr: true},
		"negative":    {raw: "-1", wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TG_MAX_USER_STORAGE_BYTES", tc.raw)
			cfg, err := config.Load(discardLog())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Load: expected error, got nil")
				}
				if !strings.Contains(err.Error(), "TG_MAX_USER_STORAGE_BYTES") {
					t.Fatalf("Load: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.MaxUserStorageBytes != tc.want {
				t.Errorf("MaxUserStorageBytes = %d, want %d", cfg.MaxUserStorageBytes, tc.want)
			}
		})
	}
}

func TestLoadMaxFileBytes(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_UPLOAD_MAX_BYTES", "")
	tests := map[string]struct {
		raw     string
		want    int64
		wantErr bool
	}{
		"unset":       {raw: "", want: 104857600},
		"override":    {raw: "2097152", want: 2097152},
		"at limit":    {raw: "1099511627776", want: 1 << 40},
		"past limit":  {raw: "1099511627777", wantErr: true},
		"max int64":   {raw: "9223372036854775807", wantErr: true},
		"not integer": {raw: "10MB", wantErr: true},
		"zero":        {raw: "0", wantErr: true},
		"negative":    {raw: "-1", wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TG_MAX_FILE_BYTES", tc.raw)
			cfg, err := config.Load(discardLog())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %s, got MaxFileBytes = %d", name, cfg.MaxFileBytes)
				}
				if !strings.Contains(err.Error(), "TG_MAX_FILE_BYTES") {
					t.Errorf("error %q does not name TG_MAX_FILE_BYTES", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.MaxFileBytes != tc.want {
				t.Errorf("MaxFileBytes = %d, want %d", cfg.MaxFileBytes, tc.want)
			}
		})
	}
}

func TestLoadUploadMaxBytesOverridesMaxFileBytes(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_MAX_FILE_BYTES", "2097152")
	t.Setenv("TG_UPLOAD_MAX_BYTES", "512000")

	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MaxFileBytes != 512000 {
		t.Fatalf("MaxFileBytes = %d, want TG_UPLOAD_MAX_BYTES value 512000", cfg.MaxFileBytes)
	}
}

func TestLoadUploadMaxBytesUnsetKeepsCurrentLimit(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_MAX_FILE_BYTES", "2097152")
	t.Setenv("TG_UPLOAD_MAX_BYTES", "")

	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MaxFileBytes != 2097152 {
		t.Fatalf("MaxFileBytes = %d, want existing TG_MAX_FILE_BYTES value 2097152", cfg.MaxFileBytes)
	}
}

func TestLoadUploadMaxBytesRequiresPositiveInteger(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_MAX_FILE_BYTES", "2097152")
	for _, raw := range []string{"0", "-1", "not-a-number"} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv("TG_UPLOAD_MAX_BYTES", raw)
			_, err := config.Load(discardLog())
			if err == nil || !strings.Contains(err.Error(), "TG_UPLOAD_MAX_BYTES") {
				t.Fatalf("Load error = %v, want TG_UPLOAD_MAX_BYTES validation error", err)
			}
		})
	}
}

func TestLoadUploadByteRateLimit(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_RATE_LIMIT_UPLOAD_BYTES", "20971520")
	t.Setenv("TG_RATE_LIMIT_UPLOAD_BYTES_WINDOW", "1h")

	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.RateLimits.UploadBytes.Limit; got != 20971520 {
		t.Errorf("upload byte limit = %d, want 20971520", got)
	}
	if got := cfg.RateLimits.UploadBytes.Window; got != time.Hour {
		t.Errorf("upload byte window = %s, want 1h", got)
	}
}

func TestLoadUploadByteRateLimitDisabledByDefault(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_RATE_LIMIT_UPLOAD_BYTES", "")
	t.Setenv("TG_RATE_LIMIT_UPLOAD_BYTES_WINDOW", "")

	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.UploadBytes.Limit != 0 || cfg.RateLimits.UploadBytes.Window != time.Hour {
		t.Fatalf("upload byte budget = %+v, want disabled with 1h window", cfg.RateLimits.UploadBytes)
	}
}

func TestLoadUploadPartTTL(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	tests := map[string]struct {
		raw     string
		want    time.Duration
		wantErr bool
	}{
		"unset":        {raw: "", want: 6 * time.Hour},
		"override":     {raw: "30m", want: 30 * time.Minute},
		"not duration": {raw: "soon", wantErr: true},
		"zero":         {raw: "0s", wantErr: true},
		"negative":     {raw: "-1h", wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TG_UPLOAD_PART_TTL", tc.raw)
			cfg, err := config.Load(discardLog())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %s, got UploadPartTTL = %v", name, cfg.UploadPartTTL)
				}
				if !strings.Contains(err.Error(), "TG_UPLOAD_PART_TTL") {
					t.Errorf("error %q does not name TG_UPLOAD_PART_TTL", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.UploadPartTTL != tc.want {
				t.Errorf("UploadPartTTL = %v, want %v", cfg.UploadPartTTL, tc.want)
			}
		})
	}
}

// TestLoadPreAuthLimits covers the three bounds on an unauthenticated
// connection, and the one thing about them that is not like the other tunables:
// zero is a real setting here, and it turns a bound off. So a value that is not
// a number, and a negative one, have to fail the start by name — a bound quietly
// reading as "off" because of a typo is the outcome the bounds exist to prevent.
func TestLoadPreAuthLimits(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)

	defaults := mtproto.DefaultPreAuthLimits()
	tests := map[string]struct {
		env     string
		raw     string
		want    mtproto.PreAuthLimits
		wantErr bool
	}{
		"defaults":            {want: defaults},
		"conns override":      {env: "TG_MAX_PREAUTH_CONNS", raw: "16", want: withMaxConns(defaults, 16)},
		"conns off":           {env: "TG_MAX_PREAUTH_CONNS", raw: "0", want: withMaxConns(defaults, 0)},
		"conns not integer":   {env: "TG_MAX_PREAUTH_CONNS", raw: "many", wantErr: true},
		"conns negative":      {env: "TG_MAX_PREAUTH_CONNS", raw: "-1", wantErr: true},
		"per ip override":     {env: "TG_MAX_PREAUTH_CONNS_PER_IP", raw: "4", want: withMaxPerNet(defaults, 4)},
		"per ip off":          {env: "TG_MAX_PREAUTH_CONNS_PER_IP", raw: "0", want: withMaxPerNet(defaults, 0)},
		"per ip not integer":  {env: "TG_MAX_PREAUTH_CONNS_PER_IP", raw: "lots", wantErr: true},
		"per ip negative":     {env: "TG_MAX_PREAUTH_CONNS_PER_IP", raw: "-1", wantErr: true},
		"lifetime override":   {env: "TG_PREAUTH_LIFETIME", raw: "45s", want: withLifetime(defaults, 45*time.Second)},
		"lifetime off":        {env: "TG_PREAUTH_LIFETIME", raw: "0s", want: withLifetime(defaults, 0)},
		"lifetime not durat.": {env: "TG_PREAUTH_LIFETIME", raw: "soon", wantErr: true},
		"lifetime negative":   {env: "TG_PREAUTH_LIFETIME", raw: "-1m", wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if tc.env != "" {
				t.Setenv(tc.env, tc.raw)
			}
			cfg, err := config.Load(discardLog())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %s=%q, got PreAuth = %+v", tc.env, tc.raw, cfg.PreAuth)
				}
				if !strings.Contains(err.Error(), tc.env) {
					t.Errorf("error %q does not name %s", err, tc.env)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.PreAuth != tc.want {
				t.Errorf("PreAuth = %+v, want %+v", cfg.PreAuth, tc.want)
			}
		})
	}
}

func TestLoadKeyExchangeLimits(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_PUBLIC_WEBSOCKET_LISTEN_ADDR", "")
	clearKeyExchangeTestEnv(t)
	defaults := mtproto.DefaultExchangeLimits()
	tests := map[string]struct {
		env     string
		raw     string
		want    mtproto.ExchangeLimits
		wantErr bool
	}{
		"defaults": {want: defaults},
		"connection override": {
			env: "TG_KEY_EXCHANGE_PER_CONNECTION", raw: "4",
			want: func() mtproto.ExchangeLimits { v := defaults; v.PerConnection = 4; return v }(),
		},
		"connection disabled": {
			env: "TG_KEY_EXCHANGE_PER_CONNECTION", raw: "0",
			want: func() mtproto.ExchangeLimits { v := defaults; v.PerConnection = 0; return v }(),
		},
		"connection invalid":  {env: "TG_KEY_EXCHANGE_PER_CONNECTION", raw: "many", wantErr: true},
		"connection negative": {env: "TG_KEY_EXCHANGE_PER_CONNECTION", raw: "-1", wantErr: true},
		"network override": {
			env: "TG_RATE_LIMIT_KEY_EXCHANGE_IP", raw: "12",
			want: func() mtproto.ExchangeLimits {
				v := defaults
				v.PerNetwork.Limit = 12
				v.TailnetPerNetwork.Limit = 12
				return v
			}(),
		},
		"network disabled": {
			env: "TG_RATE_LIMIT_KEY_EXCHANGE_IP", raw: "0",
			want: func() mtproto.ExchangeLimits {
				v := defaults
				v.PerNetwork.Limit = 0
				v.TailnetPerNetwork.Limit = 0
				return v
			}(),
		},
		"network invalid":  {env: "TG_RATE_LIMIT_KEY_EXCHANGE_IP", raw: "many", wantErr: true},
		"network negative": {env: "TG_RATE_LIMIT_KEY_EXCHANGE_IP", raw: "-1", wantErr: true},
		"tailnet network override": {
			env: "TG_RATE_LIMIT_KEY_EXCHANGE_IP_TAILNET", raw: "12",
			want: func() mtproto.ExchangeLimits { v := defaults; v.TailnetPerNetwork.Limit = 12; return v }(),
		},
		"tailnet network disabled": {
			env: "TG_RATE_LIMIT_KEY_EXCHANGE_IP_TAILNET", raw: "0",
			want: func() mtproto.ExchangeLimits { v := defaults; v.TailnetPerNetwork.Limit = 0; return v }(),
		},
		"tailnet network invalid":  {env: "TG_RATE_LIMIT_KEY_EXCHANGE_IP_TAILNET", raw: "many", wantErr: true},
		"tailnet network negative": {env: "TG_RATE_LIMIT_KEY_EXCHANGE_IP_TAILNET", raw: "-1", wantErr: true},
		"window override": {
			env: "TG_RATE_LIMIT_KEY_EXCHANGE_IP_WINDOW", raw: "30m",
			want: func() mtproto.ExchangeLimits {
				v := defaults
				v.PerNetwork.Window = 30 * time.Minute
				v.TailnetPerNetwork.Window = 30 * time.Minute
				return v
			}(),
		},
		"window disabled": {
			env: "TG_RATE_LIMIT_KEY_EXCHANGE_IP_WINDOW", raw: "0s",
			want: func() mtproto.ExchangeLimits {
				v := defaults
				v.PerNetwork.Window = 0
				v.TailnetPerNetwork.Window = 0
				return v
			}(),
		},
		"window invalid":  {env: "TG_RATE_LIMIT_KEY_EXCHANGE_IP_WINDOW", raw: "soon", wantErr: true},
		"window negative": {env: "TG_RATE_LIMIT_KEY_EXCHANGE_IP_WINDOW", raw: "-1m", wantErr: true},
		"global rate override": {
			env: "TG_KEY_EXCHANGE_GLOBAL_RATE", raw: "8",
			want: func() mtproto.ExchangeLimits { v := defaults; v.GlobalRate = 8; return v }(),
		},
		"global rate disabled": {
			env: "TG_KEY_EXCHANGE_GLOBAL_RATE", raw: "0",
			want: func() mtproto.ExchangeLimits { v := defaults; v.GlobalRate = 0; return v }(),
		},
		"global rate invalid":  {env: "TG_KEY_EXCHANGE_GLOBAL_RATE", raw: "many", wantErr: true},
		"global rate negative": {env: "TG_KEY_EXCHANGE_GLOBAL_RATE", raw: "-1", wantErr: true},
		"global burst override": {
			env: "TG_KEY_EXCHANGE_GLOBAL_BURST", raw: "40",
			want: func() mtproto.ExchangeLimits { v := defaults; v.GlobalBurst = 40; return v }(),
		},
		"global burst disabled": {
			env: "TG_KEY_EXCHANGE_GLOBAL_BURST", raw: "0",
			want: func() mtproto.ExchangeLimits { v := defaults; v.GlobalBurst = 0; return v }(),
		},
		"global burst invalid":  {env: "TG_KEY_EXCHANGE_GLOBAL_BURST", raw: "many", wantErr: true},
		"global burst negative": {env: "TG_KEY_EXCHANGE_GLOBAL_BURST", raw: "-1", wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if tc.env != "" {
				t.Setenv(tc.env, tc.raw)
			}
			cfg, err := config.Load(discardLog())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Load succeeded with %s=%q: %+v", tc.env, tc.raw, cfg.KeyExchangeLimits)
				}
				if !strings.Contains(err.Error(), tc.env) {
					t.Errorf("error %q does not name %s", err, tc.env)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.KeyExchangeLimits != tc.want {
				t.Errorf("key exchange limits = %+v, want %+v", cfg.KeyExchangeLimits, tc.want)
			}
		})
	}
	t.Run("tailnet network override takes precedence", func(t *testing.T) {
		t.Setenv("TG_RATE_LIMIT_KEY_EXCHANGE_IP", "12")
		t.Setenv("TG_RATE_LIMIT_KEY_EXCHANGE_IP_TAILNET", "7")
		cfg, err := config.Load(discardLog())
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.KeyExchangeLimits.PerNetwork.Limit != 12 || cfg.KeyExchangeLimits.TailnetPerNetwork.Limit != 7 {
			t.Fatalf("key exchange network limits = public %d, tailnet %d, want public 12 and tailnet 7", cfg.KeyExchangeLimits.PerNetwork.Limit, cfg.KeyExchangeLimits.TailnetPerNetwork.Limit)
		}
	})
}

func TestLoadKeyExchangeTailnetDefaultIndependentOfPublicListener(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	clearKeyExchangeTestEnv(t)
	topologies := []struct {
		name         string
		publicAddr   string
		defaultLimit int
	}{
		{name: "default listener may be public", defaultLimit: 0},
		{name: "separate public listener", publicAddr: "127.0.0.1:2444", defaultLimit: 0},
	}
	for _, topology := range topologies {
		t.Run(topology.name, func(t *testing.T) {
			t.Setenv("TG_PUBLIC_WEBSOCKET_LISTEN_ADDR", topology.publicAddr)
			t.Setenv("TG_RATE_LIMIT_KEY_EXCHANGE_IP", "")
			t.Setenv("TG_RATE_LIMIT_KEY_EXCHANGE_IP_TAILNET", "")
			t.Setenv("TG_RATE_LIMIT_KEY_EXCHANGE_IP_WINDOW", "")

			cfg, err := config.Load(discardLog())
			if err != nil {
				t.Fatalf("Load default key-exchange limits: %v", err)
			}
			if got := cfg.KeyExchangeLimits.TailnetPerNetwork; got.Limit != topology.defaultLimit || got.Window != time.Hour {
				t.Fatalf("default tailnet network limit = %+v, want %d per hour", got, topology.defaultLimit)
			}

			for _, override := range []struct {
				raw  string
				want int
			}{{raw: "14", want: 14}, {raw: "0", want: 0}} {
				t.Setenv("TG_RATE_LIMIT_KEY_EXCHANGE_IP_TAILNET", override.raw)
				cfg, err := config.Load(discardLog())
				if err != nil {
					t.Fatalf("Load tailnet override %q: %v", override.raw, err)
				}
				if got := cfg.KeyExchangeLimits.TailnetPerNetwork; got.Limit != override.want || got.Window != time.Hour {
					t.Errorf("tailnet network limit with override %q = %+v, want %d per hour", override.raw, got, override.want)
				}
			}
		})
	}
}

func clearKeyExchangeTestEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"TG_KEY_EXCHANGE_PER_CONNECTION",
		"TG_RATE_LIMIT_KEY_EXCHANGE_IP",
		"TG_RATE_LIMIT_KEY_EXCHANGE_IP_TAILNET",
		"TG_RATE_LIMIT_KEY_EXCHANGE_IP_WINDOW",
		"TG_KEY_EXCHANGE_GLOBAL_RATE",
		"TG_KEY_EXCHANGE_GLOBAL_BURST",
	} {
		t.Setenv(name, "")
	}
}

// TestLoadMaxConnsPerUnboundKey covers the bound that picks up where the
// pre-auth ones stop: what a key nobody has signed in on may hold. Zero is a
// real setting here too and turns it off, so a typo that would read as "off"
// has to fail the start by name.
func TestLoadMaxConnsPerUnboundKey(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)

	tests := map[string]struct {
		raw     string
		want    int
		wantErr bool
	}{
		"default":     {want: mtproto.DefaultMaxConnsPerUnboundKey},
		"override":    {raw: "3", want: 3},
		"off":         {raw: "0", want: 0},
		"not integer": {raw: "a few", wantErr: true},
		"negative":    {raw: "-1", wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if tc.raw != "" {
				t.Setenv("TG_MAX_CONNS_PER_UNBOUND_KEY", tc.raw)
			}
			cfg, err := config.Load(discardLog())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got MaxConnsPerUnboundKey = %d", tc.raw, cfg.MaxConnsPerUnboundKey)
				}
				if !strings.Contains(err.Error(), "TG_MAX_CONNS_PER_UNBOUND_KEY") {
					t.Errorf("error %q does not name TG_MAX_CONNS_PER_UNBOUND_KEY", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.MaxConnsPerUnboundKey != tc.want {
				t.Errorf("MaxConnsPerUnboundKey = %d, want %d", cfg.MaxConnsPerUnboundKey, tc.want)
			}
		})
	}
}

func TestLoadMaxPendingLoginConns(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)

	tests := map[string]struct {
		raw     string
		want    int
		wantErr bool
	}{
		"default":     {want: mtproto.DefaultMaxPendingLoginConns},
		"override":    {raw: "3", want: 3},
		"off":         {raw: "0", want: 0},
		"not integer": {raw: "a few", wantErr: true},
		"negative":    {raw: "-1", wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if tc.raw != "" {
				t.Setenv("TG_MAX_PENDING_LOGIN_CONNS", tc.raw)
			}
			cfg, err := config.Load(discardLog())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got MaxPendingLoginConns = %d", tc.raw, cfg.MaxPendingLoginConns)
				}
				if !strings.Contains(err.Error(), "TG_MAX_PENDING_LOGIN_CONNS") {
					t.Errorf("error %q does not name TG_MAX_PENDING_LOGIN_CONNS", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.MaxPendingLoginConns != tc.want {
				t.Errorf("MaxPendingLoginConns = %d, want %d", cfg.MaxPendingLoginConns, tc.want)
			}
		})
	}
}

func TestLoadReplicaCount(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_REPLICA_COUNT", "")

	tests := map[string]struct {
		raw     string
		want    int
		wantErr bool
	}{
		"default":     {want: 1},
		"override":    {raw: "3", want: 3},
		"not integer": {raw: "many", wantErr: true},
		"zero":        {raw: "0", wantErr: true},
		"negative":    {raw: "-1", wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if tc.raw != "" {
				t.Setenv("TG_REPLICA_COUNT", tc.raw)
			}
			cfg, err := config.Load(discardLog())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got ReplicaCount = %d", tc.raw, cfg.ReplicaCount)
				}
				if !strings.Contains(err.Error(), "TG_REPLICA_COUNT") {
					t.Errorf("error %q does not name TG_REPLICA_COUNT", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.ReplicaCount != tc.want {
				t.Errorf("ReplicaCount = %d, want %d", cfg.ReplicaCount, tc.want)
			}
		})
	}
}

func withMaxConns(l mtproto.PreAuthLimits, n int) mtproto.PreAuthLimits {
	l.MaxConns = n
	return l
}

func withMaxPerNet(l mtproto.PreAuthLimits, n int) mtproto.PreAuthLimits {
	l.MaxConnsPerNet = n
	return l
}

func withLifetime(l mtproto.PreAuthLimits, d time.Duration) mtproto.PreAuthLimits {
	l.Lifetime = d
	return l
}

func TestLoadRequiresDSN(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	if _, err := config.Load(discardLog()); err == nil {
		t.Fatal("expected error when DSN missing")
	}
}

func TestLoadLogLoginCodes(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	tests := map[string]struct {
		raw     string
		want    bool
		wantErr bool
	}{
		"unset":       {raw: "", want: false},
		"true":        {raw: "true", want: true},
		"false":       {raw: "false", want: false},
		"not boolean": {raw: "maybe", wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TG_LOG_LOGIN_CODES", tc.raw)
			cfg, err := config.Load(discardLog())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %s, got LogLoginCodes = %v", name, cfg.LogLoginCodes)
				}
				// The error must name the variable, so a typo is diagnosable
				// from the startup log alone.
				if !strings.Contains(err.Error(), "TG_LOG_LOGIN_CODES") {
					t.Errorf("error %q does not name TG_LOG_LOGIN_CODES", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.LogLoginCodes != tc.want {
				t.Errorf("LogLoginCodes = %v, want %v", cfg.LogLoginCodes, tc.want)
			}
		})
	}
}

func TestLoadLogAuthKeyUnbinds(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	tests := map[string]struct {
		raw     string
		want    bool
		wantErr bool
	}{
		"unset":       {raw: "", want: false},
		"true":        {raw: "true", want: true},
		"false":       {raw: "false", want: false},
		"not boolean": {raw: "maybe", wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TG_LOG_AUTH_KEY_UNBINDS", tc.raw)
			cfg, err := config.Load(discardLog())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %s, got LogAuthKeyUnbinds = %v", name, cfg.LogAuthKeyUnbinds)
				}
				if !strings.Contains(err.Error(), "TG_LOG_AUTH_KEY_UNBINDS") {
					t.Errorf("error %q does not name the variable", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.LogAuthKeyUnbinds != tc.want {
				t.Errorf("LogAuthKeyUnbinds = %v, want %v", cfg.LogAuthKeyUnbinds, tc.want)
			}
		})
	}
}

func TestLoadAdvertiseAddr(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	tests := map[string]struct {
		listen    string
		advertise string
		wantHost  string
		wantPort  int
		wantErr   bool
	}{
		"derived from default listen addr": {wantHost: "127.0.0.1", wantPort: 2443},
		"derived from wildcard":            {listen: "0.0.0.0:2443", wantHost: "127.0.0.1", wantPort: 2443},
		"derived from ipv6 wildcard":       {listen: "[::]:2443", wantHost: "127.0.0.1", wantPort: 2443},
		"derived from explicit host":       {listen: "192.168.1.5:2443", wantHost: "192.168.1.5", wantPort: 2443},
		"set with derivable listen addr":   {listen: ":2443", advertise: "tg.example.com:2443", wantHost: "tg.example.com", wantPort: 2443},
		"set overrides listen addr":        {listen: "0.0.0.0:2443", advertise: "10.0.0.7:9999", wantHost: "10.0.0.7", wantPort: 9999},
		// Rule 3: an explicit value is used verbatim, wildcard included.
		"set to wildcard is verbatim": {listen: ":2443", advertise: "0.0.0.0:2443", wantHost: "0.0.0.0", wantPort: 2443},
		"not host port":               {advertise: "nope", wantErr: true},
		"port not an integer":         {advertise: "host:abc", wantErr: true},
		"empty host":                  {advertise: ":2443", wantErr: true},
		"port zero":                   {advertise: "host:0", wantErr: true},
		"port negative":               {advertise: "host:-1", wantErr: true},
		"port above range":            {advertise: "host:99999", wantErr: true},
		"highest valid port":          {advertise: "host:65535", wantHost: "host", wantPort: 65535},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TG_LISTEN_ADDR", tc.listen)
			t.Setenv("TG_ADVERTISE_ADDR", tc.advertise)
			cfg, err := config.Load(discardLog())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %s, got %s:%d", name, cfg.AdvertiseHost, cfg.AdvertisePort)
				}
				// The error must name the variable, so a typo is diagnosable
				// from the startup log alone.
				if !strings.Contains(err.Error(), "TG_ADVERTISE_ADDR") {
					t.Errorf("error %q does not name TG_ADVERTISE_ADDR", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.AdvertiseHost != tc.wantHost || cfg.AdvertisePort != tc.wantPort {
				t.Errorf("advertise = %s:%d, want %s:%d", cfg.AdvertiseHost, cfg.AdvertisePort, tc.wantHost, tc.wantPort)
			}
		})
	}
}

func TestLoadEncKey(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	// Cleared explicitly: an inherited key-file path would make the empty case
	// below generate a key and succeed, and the failure would only reproduce on
	// the machine that has the variable set.
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")
	tests := map[string]string{
		"missing":      "",
		"not hex":      "zzzz",
		"wrong length": strings.Repeat("00", 16), // 16 bytes, want 32
	}
	for name, key := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TG_AUTHKEY_ENC_KEY", key)
			if _, err := config.Load(discardLog()); err == nil {
				t.Fatalf("expected error for %s enc key", name)
			}
		})
	}
}

// keyFileEnv sets the minimum environment for a key-file load: no env key, a
// file path under t.TempDir().
func keyFileEnv(t *testing.T) string {
	t.Helper()
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", "")
	t.Setenv("TG_REPLICA_ID", "")
	t.Setenv("TG_RSA_KEY_FINGERPRINT", "")
	path := filepath.Join(t.TempDir(), "enc_key.hex")
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", path)
	return path
}

func TestLoadReplicaRequiresExistingAuthKeyFile(t *testing.T) {
	path := keyFileEnv(t)
	t.Setenv("TG_REPLICA_ID", "replica-a")
	t.Setenv("TG_RSA_KEY_FINGERPRINT", "123")

	_, err := config.Load(discardLog())
	if err == nil {
		t.Fatal("Load succeeded with a generated auth-key encryption key for a replica")
	}
	if !strings.Contains(err.Error(), "TG_AUTHKEY_ENC_KEY_FILE") {
		t.Fatalf("Load error = %q, want an error requiring an existing TG_AUTHKEY_ENC_KEY_FILE", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("Load created replica auth-key key file, stat error = %v", err)
	}
}

func TestLoadReadOnlyDoesNotCreateAuthKeyFile(t *testing.T) {
	path := keyFileEnv(t)
	if _, err := config.LoadReadOnly(discardLog()); err == nil {
		t.Fatal("read-only config load succeeded without a provisioned auth-key file")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("read-only config load created auth-key file, stat error = %v", err)
	}
}

func TestLoadReadOnlyUsesProvisionedAuthKey(t *testing.T) {
	path := keyFileEnv(t)
	if err := os.WriteFile(path, []byte(validEncKey), 0o600); err != nil {
		t.Fatalf("write auth-key file: %v", err)
	}
	cfg, err := config.LoadReadOnly(discardLog())
	if err != nil {
		t.Fatalf("LoadReadOnly: %v", err)
	}
	if got := hex.EncodeToString(cfg.AuthKeyEncKey); got != validEncKey {
		t.Fatalf("auth key = %q, want provisioned key", got)
	}
}

func TestLoadFingerprintPinnedRequiresExistingAuthKeyFile(t *testing.T) {
	path := keyFileEnv(t)
	t.Setenv("TG_REPLICA_ID", "")
	t.Setenv("TG_RSA_KEY_FINGERPRINT", "123")

	_, err := config.Load(discardLog())
	if err == nil {
		t.Fatal("Load succeeded with a generated auth-key encryption key for a fingerprint-pinned server")
	}
	if !strings.Contains(err.Error(), "TG_AUTHKEY_ENC_KEY_FILE") {
		t.Fatalf("Load error = %q, want an error requiring an existing TG_AUTHKEY_ENC_KEY_FILE", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("Load created fingerprint-pinned auth-key key file, stat error = %v", err)
	}
}

func TestLoadReplicaUsesExistingAuthKeyFile(t *testing.T) {
	path := keyFileEnv(t)
	t.Setenv("TG_REPLICA_ID", "replica-a")
	t.Setenv("TG_RSA_KEY_FINGERPRINT", "123")
	if err := os.WriteFile(path, []byte(validEncKey), 0o600); err != nil {
		t.Fatalf("write existing auth-key key file: %v", err)
	}

	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load with existing replica auth-key key file: %v", err)
	}
	if got := hex.EncodeToString(cfg.AuthKeyEncKey); got != validEncKey {
		t.Fatalf("AuthKeyEncKey = %q, want the existing file key", got)
	}
}

func TestLoadEncKeyGeneratesFile(t *testing.T) {
	path := keyFileEnv(t)
	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.AuthKeyEncKey) != 32 {
		t.Fatalf("AuthKeyEncKey len = %d, want 32", len(cfg.AuthKeyEncKey))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat key file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("key file mode = %v, want 0600", perm)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read key file: %v", err)
	}
	if got := hex.EncodeToString(cfg.AuthKeyEncKey); got != string(raw) {
		t.Errorf("file contents %q do not match loaded key %q", raw, got)
	}
}

func TestLoadEncKeyReusesFile(t *testing.T) {
	path := keyFileEnv(t)
	first, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	second, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load (second): %v", err)
	}
	if hex.EncodeToString(first.AuthKeyEncKey) != hex.EncodeToString(second.AuthKeyEncKey) {
		t.Errorf("key changed across loads, sessions would not survive a restart")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("stat key file: %v", err)
	}
}

func TestLoadEncKeyEnvWins(t *testing.T) {
	path := keyFileEnv(t)
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := hex.EncodeToString(cfg.AuthKeyEncKey); got != validEncKey {
		t.Errorf("AuthKeyEncKey = %q, want the env value", got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("key file was written even though the env key was set (err=%v)", err)
	}
}

func TestLoadEncKeyFileInvalid(t *testing.T) {
	for name, contents := range map[string]string{
		"not hex":   strings.Repeat("z", 64),
		"too short": "0011",
		"empty":     "",
	} {
		t.Run(name, func(t *testing.T) {
			path := keyFileEnv(t)
			if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
				t.Fatalf("write key file: %v", err)
			}
			if _, err := config.Load(discardLog()); err == nil {
				t.Fatalf("Load succeeded with key file %q", contents)
			}
		})
	}
}

func TestLoadEncKeyFileTrailingNewline(t *testing.T) {
	path := keyFileEnv(t)
	if err := os.WriteFile(path, []byte(validEncKey+"\n"), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := hex.EncodeToString(cfg.AuthKeyEncKey); got != validEncKey {
		t.Errorf("AuthKeyEncKey = %q, want %q", got, validEncKey)
	}
}

func TestLoadEncKeyNeitherSet(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", "")
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")
	if _, err := config.Load(discardLog()); err == nil {
		t.Fatal("Load succeeded with neither TG_AUTHKEY_ENC_KEY nor TG_AUTHKEY_ENC_KEY_FILE set")
	}
}

// TestLoadEncKeyConcurrentStarts is the replica case: several servers pointed at
// the same key file start at once. Exactly one may create it, and every other
// must end up holding that same key — a start that fails, or one that comes up
// under a different key, loses every session sealed under the winner's.
func TestLoadEncKeyConcurrentStarts(t *testing.T) {
	path := keyFileEnv(t)

	const starts = 64
	keys := make([]string, starts)
	errs := make([]error, starts)
	var wg sync.WaitGroup
	// Released together, so the create and the read of the loser overlap in the
	// window where the winner has created the file but not yet written it.
	start := make(chan struct{})
	for i := range starts {
		wg.Go(func() {
			<-start
			cfg, err := config.Load(discardLog())
			errs[i] = err
			keys[i] = hex.EncodeToString(cfg.AuthKeyEncKey)
		})
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
	}
	for i, k := range keys {
		if k != keys[0] {
			t.Fatalf("start %d loaded key %q, start 0 loaded %q", i, k, keys[0])
		}
	}
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read key file: %v", err)
	}
	if string(onDisk) != keys[0] {
		t.Errorf("file holds %q, servers loaded %q", onDisk, keys[0])
	}

	// Every start but one wrote a temp file it then lost the race to publish.
	// Those hold real master-key material under a name nothing reads, so they
	// must not survive the call that created them.
	leftover, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".enc_key-*"))
	if err != nil {
		t.Fatalf("glob temp key files: %v", err)
	}
	if len(leftover) != 0 {
		t.Errorf("%d temp key files left behind: %v", len(leftover), leftover)
	}
}

func TestLoadRateLimitEnv(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)

	// Override send limit.
	t.Setenv("TG_RATE_LIMIT_SEND", "10")
	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.MessageSend.Limit != 10 {
		t.Errorf("MessageSend limit = %d, want 10", cfg.RateLimits.MessageSend.Limit)
	}

	// Override create chat limit.
	t.Setenv("TG_RATE_LIMIT_CREATE_CHAT", "5")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.CreateChat.Limit != 5 {
		t.Errorf("CreateChat limit = %d, want 5", cfg.RateLimits.CreateChat.Limit)
	}

	// Override add chat user limit.
	t.Setenv("TG_RATE_LIMIT_ADD_CHAT_USER", "50")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.AddChatUser.Limit != 50 {
		t.Errorf("AddChatUser limit = %d, want 50", cfg.RateLimits.AddChatUser.Limit)
	}

	// Override create channel limit.
	t.Setenv("TG_RATE_LIMIT_CREATE_CHANNEL", "7")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.CreateChannel.Limit != 7 {
		t.Errorf("CreateChannel limit = %d, want 7", cfg.RateLimits.CreateChannel.Limit)
	}

	// Override create channel window.
	t.Setenv("TG_RATE_LIMIT_CREATE_CHANNEL_WINDOW", "12h")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.CreateChannel.Window != 12*time.Hour {
		t.Errorf("CreateChannel window = %v, want 12h", cfg.RateLimits.CreateChannel.Window)
	}

	// Override search limits and windows. Every surface is asserted with
	// distinct values so a name typo or a value landing on the wrong surface
	// fails here rather than shipping.
	t.Setenv("TG_RATE_LIMIT_SEARCH_MESSAGES", "11")
	t.Setenv("TG_RATE_LIMIT_SEARCH_MESSAGES_WINDOW", "30m")
	t.Setenv("TG_RATE_LIMIT_SEARCH_CONTACTS", "13")
	t.Setenv("TG_RATE_LIMIT_SEARCH_CONTACTS_WINDOW", "45m")
	t.Setenv("TG_RATE_LIMIT_SEARCH_GLOBAL", "19")
	t.Setenv("TG_RATE_LIMIT_SEARCH_GLOBAL_WINDOW", "20m")
	t.Setenv("TG_RATE_LIMIT_POLL_VOTE", "23")
	t.Setenv("TG_RATE_LIMIT_POLL_VOTE_WINDOW", "25m")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.SearchMessages.Limit != 11 {
		t.Errorf("SearchMessages limit = %d, want 11", cfg.RateLimits.SearchMessages.Limit)
	}
	if cfg.RateLimits.SearchMessages.Window != 30*time.Minute {
		t.Errorf("SearchMessages window = %v, want 30m", cfg.RateLimits.SearchMessages.Window)
	}
	if cfg.RateLimits.SearchContacts.Limit != 13 {
		t.Errorf("SearchContacts limit = %d, want 13", cfg.RateLimits.SearchContacts.Limit)
	}
	if cfg.RateLimits.SearchContacts.Window != 45*time.Minute {
		t.Errorf("SearchContacts window = %v, want 45m", cfg.RateLimits.SearchContacts.Window)
	}
	if cfg.RateLimits.SearchGlobal.Limit != 19 {
		t.Errorf("SearchGlobal limit = %d, want 19", cfg.RateLimits.SearchGlobal.Limit)
	}
	if cfg.RateLimits.SearchGlobal.Window != 20*time.Minute {
		t.Errorf("SearchGlobal window = %v, want 20m", cfg.RateLimits.SearchGlobal.Window)
	}
	if cfg.RateLimits.PollVote.Limit != 23 {
		t.Errorf("PollVote limit = %d, want 23", cfg.RateLimits.PollVote.Limit)
	}
	if cfg.RateLimits.PollVote.Window != 25*time.Minute {
		t.Errorf("PollVote window = %v, want 25m", cfg.RateLimits.PollVote.Window)
	}

	// Override the upload part limit and window.
	t.Setenv("TG_RATE_LIMIT_SAVE_FILE_PART", "17")
	t.Setenv("TG_RATE_LIMIT_SAVE_FILE_PART_WINDOW", "90s")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.SaveFilePart.Limit != 17 {
		t.Errorf("SaveFilePart limit = %d, want 17", cfg.RateLimits.SaveFilePart.Limit)
	}
	if cfg.RateLimits.SaveFilePart.Window != 90*time.Second {
		t.Errorf("SaveFilePart window = %v, want 90s", cfg.RateLimits.SaveFilePart.Window)
	}

	// Zero disables enforcement.
	t.Setenv("TG_RATE_LIMIT_SEND", "0")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.MessageSend.Limit != 0 {
		t.Errorf("MessageSend limit = %d, want 0 (disabled)", cfg.RateLimits.MessageSend.Limit)
	}

	// Invalid env var.
	t.Setenv("TG_RATE_LIMIT_SEND", "abc")
	_, err = config.Load(discardLog())
	if err == nil {
		t.Fatal("expected error for invalid TG_RATE_LIMIT_SEND")
	}
	if !strings.Contains(err.Error(), "TG_RATE_LIMIT_SEND") {
		t.Errorf("error %q does not name TG_RATE_LIMIT_SEND", err)
	}
}

func TestLoadRegistrationMode(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)

	tests := map[string]struct {
		raw     string
		want    config.RegistrationMode
		wantErr bool
	}{
		"unset":        {want: config.RegistrationClosed},
		"empty string": {raw: "", want: config.RegistrationClosed},
		"closed":       {raw: "closed", want: config.RegistrationClosed},
		"invite":       {raw: "invite", want: config.RegistrationInvite},
		"open":         {raw: "open", want: config.RegistrationOpen},
		"invalid":      {raw: "unknown", wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if tc.raw != "" {
				t.Setenv("TG_REGISTRATION", tc.raw)
			}
			cfg, err := config.Load(discardLog())
			if tc.wantErr {
				if err != nil {
					// Load itself may not error for invalid values — validation
					// happens at ValidateRegistrationMode.
					return
				}
				verr := cfg.ValidateRegistrationMode()
				if verr == nil {
					t.Fatalf("ValidateRegistrationMode: expected error, got nil")
				}
				if !strings.Contains(verr.Error(), "TG_REGISTRATION") {
					t.Errorf("error %q does not name TG_REGISTRATION", verr)
				}
				for _, accepted := range []string{"closed", "invite", "open"} {
					if !strings.Contains(verr.Error(), accepted) {
						t.Errorf("error %q does not name accepted mode %q", verr, accepted)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if verr := cfg.ValidateRegistrationMode(); verr != nil {
				t.Fatalf("ValidateRegistrationMode: %v", verr)
			}
			if cfg.RegistrationMode != tc.want {
				t.Errorf("RegistrationMode = %q, want %q", cfg.RegistrationMode, tc.want)
			}
		})
	}
}

func TestLoadUserInviteQuota(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")

	for _, tc := range []struct {
		name  string
		value string
		want  int
	}{
		{name: "unset defaults to disabled", want: 0},
		{name: "zero disables", value: "0", want: 0},
		{name: "positive quota", value: "5", want: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TG_USER_INVITE_QUOTA", tc.value)
			cfg, err := config.Load(discardLog())
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.UserInviteQuota; got != tc.want {
				t.Errorf("UserInviteQuota = %d, want %d", got, tc.want)
			}
		})
	}

	for _, value := range []string{"not-an-integer", "-1"} {
		t.Setenv("TG_USER_INVITE_QUOTA", value)
		if _, err := config.Load(discardLog()); err == nil || !strings.Contains(err.Error(), "TG_USER_INVITE_QUOTA") {
			t.Errorf("Load with TG_USER_INVITE_QUOTA=%q error = %v, want setting-specific error", value, err)
		}
	}
}

func TestLoadRejectsInvalidUserInviteMinimumAccountAge(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")
	t.Setenv("TG_USER_INVITE_MIN_ACCOUNT_AGE", "not-a-duration")

	if _, err := config.Load(discardLog()); err == nil || !strings.Contains(err.Error(), "TG_USER_INVITE_MIN_ACCOUNT_AGE") {
		t.Fatalf("Load with invalid minimum account age error = %v, want setting-specific error", err)
	}
}

func TestLoadUserInviteMinimumAccountAge(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")

	for _, tc := range []struct {
		name  string
		value string
		want  time.Duration
	}{
		{name: "unset defaults to seven days", want: 7 * 24 * time.Hour},
		{name: "empty defaults to seven days", value: "", want: 7 * 24 * time.Hour},
		{name: "zero disables age delay", value: "0s", want: 0},
		{name: "configured duration", value: "36h", want: 36 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TG_USER_INVITE_MIN_ACCOUNT_AGE", tc.value)
			cfg, err := config.Load(discardLog())
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.UserInviteMinAccountAge != tc.want {
				t.Errorf("UserInviteMinAccountAge = %s, want %s", cfg.UserInviteMinAccountAge, tc.want)
			}
		})
	}

	for _, value := range []string{"invalid", "-1s"} {
		t.Setenv("TG_USER_INVITE_MIN_ACCOUNT_AGE", value)
		if _, err := config.Load(discardLog()); err == nil || !strings.Contains(err.Error(), "TG_USER_INVITE_MIN_ACCOUNT_AGE") {
			t.Errorf("Load with TG_USER_INVITE_MIN_ACCOUNT_AGE=%q error = %v, want setting-specific error", value, err)
		}
	}
}

func TestLoadRejectsUnsupportedStickerImportMode(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_STICKER_IMPORT", "members")

	_, err := config.Load(discardLog())
	if err == nil || !strings.Contains(err.Error(), "TG_STICKER_IMPORT") {
		t.Fatalf("Load error = %v, want error naming TG_STICKER_IMPORT", err)
	}
}

func TestLoadStickerImportMode(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want config.StickerImportMode
	}{
		{name: "unset defaults on", raw: "", want: config.StickerImportOn},
		{name: "on", raw: "on", want: config.StickerImportOn},
		{name: "off", raw: "off", want: config.StickerImportOff},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
			t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
			t.Setenv("TG_STICKER_IMPORT", tt.raw)

			cfg, err := config.Load(discardLog())
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.StickerImportMode != tt.want {
				t.Fatalf("StickerImportMode = %q, want %q", cfg.StickerImportMode, tt.want)
			}
		})
	}
}

func TestLoadWelcomeChannel(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_WELCOME_CHANNEL", "")

	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load with no welcome channel: %v", err)
	}
	if cfg.WelcomeChannel != "" {
		t.Fatalf("WelcomeChannel without TG_WELCOME_CHANNEL = %q, want empty", cfg.WelcomeChannel)
	}

	t.Setenv("TG_WELCOME_CHANNEL", "Welcome_Demo")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load with configured welcome channel: %v", err)
	}
	if cfg.WelcomeChannel != "Welcome_Demo" {
		t.Errorf("WelcomeChannel = %q, want exact configured handle", cfg.WelcomeChannel)
	}
}

func TestLoadNewRateLimits(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)

	// Defaults.
	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.CheckPassword.Limit != 5 {
		t.Errorf("CheckPassword limit = %d, want 5", cfg.RateLimits.CheckPassword.Limit)
	}
	if cfg.RateLimits.CheckPassword.Window != 10*time.Minute {
		t.Errorf("CheckPassword window = %v, want 10m", cfg.RateLimits.CheckPassword.Window)
	}
	if cfg.RateLimits.CheckPasswordIP.Limit != 10 {
		t.Errorf("CheckPasswordIP limit = %d, want 10", cfg.RateLimits.CheckPasswordIP.Limit)
	}
	if cfg.RateLimits.CheckPasswordIP.Window != time.Hour {
		t.Errorf("CheckPasswordIP window = %v, want 1h", cfg.RateLimits.CheckPasswordIP.Window)
	}
	if cfg.RateLimits.GetPasswordIP.Limit != 20 {
		t.Errorf("GetPasswordIP limit = %d, want 20", cfg.RateLimits.GetPasswordIP.Limit)
	}
	if cfg.RateLimits.GetPasswordIP.Window != time.Hour {
		t.Errorf("GetPasswordIP window = %v, want 1h", cfg.RateLimits.GetPasswordIP.Window)
	}
	if cfg.RateLimits.SignUpIP.Limit != 5 {
		t.Errorf("SignUpIP limit = %d, want 5", cfg.RateLimits.SignUpIP.Limit)
	}
	if cfg.RateLimits.SignUpIP.Window != time.Hour {
		t.Errorf("SignUpIP window = %v, want 1h", cfg.RateLimits.SignUpIP.Window)
	}

	// Override check_password.
	t.Setenv("TG_RATE_LIMIT_CHECK_PASSWORD", "3")
	t.Setenv("TG_RATE_LIMIT_CHECK_PASSWORD_WINDOW", "5m")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.CheckPassword.Limit != 3 {
		t.Errorf("CheckPassword limit = %d, want 3", cfg.RateLimits.CheckPassword.Limit)
	}
	if cfg.RateLimits.CheckPassword.Window != 5*time.Minute {
		t.Errorf("CheckPassword window = %v, want 5m", cfg.RateLimits.CheckPassword.Window)
	}

	// Override check_password_ip.
	t.Setenv("TG_RATE_LIMIT_CHECK_PASSWORD_IP", "7")
	t.Setenv("TG_RATE_LIMIT_CHECK_PASSWORD_IP_WINDOW", "30m")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.CheckPasswordIP.Limit != 7 {
		t.Errorf("CheckPasswordIP limit = %d, want 7", cfg.RateLimits.CheckPasswordIP.Limit)
	}
	if cfg.RateLimits.CheckPasswordIP.Window != 30*time.Minute {
		t.Errorf("CheckPasswordIP window = %v, want 30m", cfg.RateLimits.CheckPasswordIP.Window)
	}

	// Override get_password_ip.
	t.Setenv("TG_RATE_LIMIT_GET_PASSWORD_IP", "15")
	t.Setenv("TG_RATE_LIMIT_GET_PASSWORD_IP_WINDOW", "2h")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.GetPasswordIP.Limit != 15 {
		t.Errorf("GetPasswordIP limit = %d, want 15", cfg.RateLimits.GetPasswordIP.Limit)
	}
	if cfg.RateLimits.GetPasswordIP.Window != 2*time.Hour {
		t.Errorf("GetPasswordIP window = %v, want 2h", cfg.RateLimits.GetPasswordIP.Window)
	}

	// Override sign_up_ip.
	t.Setenv("TG_RATE_LIMIT_SIGN_UP_IP", "3")
	t.Setenv("TG_RATE_LIMIT_SIGN_UP_IP_WINDOW", "12h")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.SignUpIP.Limit != 3 {
		t.Errorf("SignUpIP limit = %d, want 3", cfg.RateLimits.SignUpIP.Limit)
	}
	if cfg.RateLimits.SignUpIP.Window != 12*time.Hour {
		t.Errorf("SignUpIP window = %v, want 12h", cfg.RateLimits.SignUpIP.Window)
	}

	t.Setenv("TG_RATE_LIMIT_UPDATE_PROFILE", "7")
	t.Setenv("TG_RATE_LIMIT_UPDATE_PROFILE_WINDOW", "2h")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.UpdateProfile.Limit != 7 {
		t.Errorf("UpdateProfile limit = %d, want 7", cfg.RateLimits.UpdateProfile.Limit)
	}
	if cfg.RateLimits.UpdateProfile.Window != 2*time.Hour {
		t.Errorf("UpdateProfile window = %v, want 2h", cfg.RateLimits.UpdateProfile.Window)
	}
	t.Setenv("TG_RATE_LIMIT_CREATE_STICKER_SET", "4")
	t.Setenv("TG_RATE_LIMIT_CREATE_STICKER_SET_WINDOW", "5m")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.CreateStickerSet.Limit != 4 || cfg.RateLimits.CreateStickerSet.Window != 5*time.Minute {
		t.Errorf("CreateStickerSet limit/window = %d/%v, want 4/5m", cfg.RateLimits.CreateStickerSet.Limit, cfg.RateLimits.CreateStickerSet.Window)
	}
	t.Setenv("TG_RATE_LIMIT_CREATE_STICKER_SET", "")
	t.Setenv("TG_RATE_LIMIT_CREATE_STICKER_SET_WINDOW", "")

	// The two secret-chat lifecycle surfaces override independently: the request
	// bound is row production, the discard bound is cleanup headroom, and an
	// operator tightening one must not move the other.
	t.Setenv("TG_RATE_LIMIT_REQUEST_ENCRYPTION", "4")
	t.Setenv("TG_RATE_LIMIT_REQUEST_ENCRYPTION_WINDOW", "30m")
	t.Setenv("TG_RATE_LIMIT_DISCARD_ENCRYPTION", "0")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.RequestEncryption.Limit != 4 {
		t.Errorf("RequestEncryption limit = %d, want 4", cfg.RateLimits.RequestEncryption.Limit)
	}
	if cfg.RateLimits.RequestEncryption.Window != 30*time.Minute {
		t.Errorf("RequestEncryption window = %v, want 30m", cfg.RateLimits.RequestEncryption.Window)
	}
	if cfg.RateLimits.DiscardEncryption.Limit != 0 {
		t.Errorf("DiscardEncryption limit = %d, want 0 (disabled)", cfg.RateLimits.DiscardEncryption.Limit)
	}
	if cfg.RateLimits.DiscardEncryption.Window != time.Hour {
		t.Errorf("DiscardEncryption window = %v, want the default 1h to survive a limit of 0", cfg.RateLimits.DiscardEncryption.Window)
	}

	t.Setenv("TG_RATE_LIMIT_REQUEST_ENCRYPTION", "")
	t.Setenv("TG_RATE_LIMIT_REQUEST_ENCRYPTION_WINDOW", "")
	t.Setenv("TG_RATE_LIMIT_DISCARD_ENCRYPTION", "")
	t.Setenv("TG_RATE_LIMIT_DISCARD_ENCRYPTION_WINDOW", "6h")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.RequestEncryption.Limit != 10 {
		t.Errorf("RequestEncryption limit = %d, want the shipped 10 when unset", cfg.RateLimits.RequestEncryption.Limit)
	}
	if cfg.RateLimits.DiscardEncryption.Window != 6*time.Hour {
		t.Errorf("DiscardEncryption window = %v, want 6h", cfg.RateLimits.DiscardEncryption.Window)
	}

	t.Setenv("TG_RATE_LIMIT_REQUEST_ENCRYPTION", "abc")
	if _, err := config.Load(discardLog()); err == nil || !strings.Contains(err.Error(), "TG_RATE_LIMIT_REQUEST_ENCRYPTION") {
		t.Fatalf("Load error = %v, want one naming TG_RATE_LIMIT_REQUEST_ENCRYPTION", err)
	}
	t.Setenv("TG_RATE_LIMIT_REQUEST_ENCRYPTION", "")

	t.Setenv("TG_RATE_LIMIT_DISCARD_ENCRYPTION_WINDOW", "nope")
	if _, err := config.Load(discardLog()); err == nil || !strings.Contains(err.Error(), "TG_RATE_LIMIT_DISCARD_ENCRYPTION_WINDOW") {
		t.Fatalf("Load error = %v, want one naming TG_RATE_LIMIT_DISCARD_ENCRYPTION_WINDOW", err)
	}
	t.Setenv("TG_RATE_LIMIT_DISCARD_ENCRYPTION_WINDOW", "")

	// Zero disables.
	t.Setenv("TG_RATE_LIMIT_CHECK_PASSWORD", "0")
	cfg, err = config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimits.CheckPassword.Limit != 0 {
		t.Errorf("CheckPassword limit = %d, want 0 (disabled)", cfg.RateLimits.CheckPassword.Limit)
	}

	// Invalid value.
	t.Setenv("TG_RATE_LIMIT_CHECK_PASSWORD", "abc")
	_, err = config.Load(discardLog())
	if err == nil {
		t.Fatal("expected error for invalid TG_RATE_LIMIT_CHECK_PASSWORD")
	}
	if !strings.Contains(err.Error(), "TG_RATE_LIMIT_CHECK_PASSWORD") {
		t.Errorf("error %q does not name TG_RATE_LIMIT_CHECK_PASSWORD", err)
	}
}

func TestLoadGetFileRateLimits(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)

	tests := map[string]struct {
		perAccountLimit   string
		perAccountWindow  string
		replicaLimit      string
		replicaWindow     string
		wantAccountLimit  int
		wantAccountWindow time.Duration
		wantReplicaLimit  int
		wantReplicaWindow time.Duration
		wantErr           string
	}{
		"defaults": {
			wantAccountLimit:  50,
			wantAccountWindow: time.Second,
			wantReplicaLimit:  400,
			wantReplicaWindow: time.Second,
		},
		"overrides": {
			perAccountLimit: "7", perAccountWindow: "2s",
			replicaLimit: "19", replicaWindow: "3s",
			wantAccountLimit: 7, wantAccountWindow: 2 * time.Second,
			wantReplicaLimit: 19, wantReplicaWindow: 3 * time.Second,
		},
		"per-account int32 maximum": {
			perAccountLimit:   strconv.FormatInt(math.MaxInt32, 10),
			wantAccountLimit:  math.MaxInt32,
			wantAccountWindow: time.Second,
			wantReplicaLimit:  400,
			wantReplicaWindow: time.Second,
		},
		"per-account above int32 maximum": {
			perAccountLimit: strconv.FormatInt(math.MaxInt32+1, 10),
			wantErr:         "TG_RATE_LIMIT_GET_FILE",
		},
		"per-account disabled": {
			perAccountLimit:  "0",
			wantAccountLimit: 0, wantAccountWindow: time.Second,
			wantReplicaLimit: 400, wantReplicaWindow: time.Second,
		},
		"replica disabled": {
			replicaLimit:     "0",
			wantAccountLimit: 50, wantAccountWindow: time.Second,
			wantReplicaLimit: 0, wantReplicaWindow: time.Second,
		},
		"negative per-account": {
			perAccountLimit: "-1", wantErr: "TG_RATE_LIMIT_GET_FILE",
		},
		"invalid per-account": {
			perAccountLimit: "many", wantErr: "TG_RATE_LIMIT_GET_FILE",
		},
		"negative replica": {
			replicaLimit: "-1", wantErr: "TG_RATE_LIMIT_GET_FILE_REPLICA",
		},
		"invalid replica": {
			replicaLimit: "many", wantErr: "TG_RATE_LIMIT_GET_FILE_REPLICA",
		},
		"negative per-account window": {
			perAccountWindow: "-1s", wantErr: "TG_RATE_LIMIT_GET_FILE_WINDOW",
		},
		"invalid per-account window": {
			perAccountWindow: "soon", wantErr: "TG_RATE_LIMIT_GET_FILE_WINDOW",
		},
		"negative replica window": {
			replicaWindow: "-1s", wantErr: "TG_RATE_LIMIT_GET_FILE_REPLICA_WINDOW",
		},
		"invalid replica window": {
			replicaWindow: "soon", wantErr: "TG_RATE_LIMIT_GET_FILE_REPLICA_WINDOW",
		},
		"zero per-account window with enabled limit": {
			perAccountWindow: "0s", wantErr: "TG_RATE_LIMIT_GET_FILE_WINDOW",
		},
		"zero replica window with enabled limit": {
			replicaWindow: "0s", wantErr: "TG_RATE_LIMIT_GET_FILE_REPLICA_WINDOW",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TG_RATE_LIMIT_GET_FILE", tc.perAccountLimit)
			t.Setenv("TG_RATE_LIMIT_GET_FILE_WINDOW", tc.perAccountWindow)
			t.Setenv("TG_RATE_LIMIT_GET_FILE_REPLICA", tc.replicaLimit)
			t.Setenv("TG_RATE_LIMIT_GET_FILE_REPLICA_WINDOW", tc.replicaWindow)

			cfg, err := config.Load(discardLog())
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("Load succeeded, want an error naming %s", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %q does not name %s", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.RateLimits.GetFile.Limit != tc.wantAccountLimit {
				t.Errorf("GetFile limit = %d, want %d", cfg.RateLimits.GetFile.Limit, tc.wantAccountLimit)
			}
			if cfg.RateLimits.GetFile.Window != tc.wantAccountWindow {
				t.Errorf("GetFile window = %v, want %v", cfg.RateLimits.GetFile.Window, tc.wantAccountWindow)
			}
			if cfg.RateLimits.GetFileReplica.Limit != tc.wantReplicaLimit {
				t.Errorf("GetFileReplica limit = %d, want %d", cfg.RateLimits.GetFileReplica.Limit, tc.wantReplicaLimit)
			}
			if cfg.RateLimits.GetFileReplica.Window != tc.wantReplicaWindow {
				t.Errorf("GetFileReplica window = %v, want %v", cfg.RateLimits.GetFileReplica.Window, tc.wantReplicaWindow)
			}
		})
	}
}

// TestLoadSecretChatRateLimits covers the two lifecycle budgets. The case that
// matters is the misconfiguration that reads like a disable: RateLimitConfig.
// Enabled is false for a zero or negative window as well as for Limit=0, so a
// negative limit or a zero window next to a positive limit would switch a shipped
// bound off without the operator having asked for the documented disable.
func TestLoadSecretChatRateLimits(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)

	tests := map[string]struct {
		requestLimit      string
		requestWindow     string
		discardLimit      string
		discardWindow     string
		wantRequestLimit  int
		wantRequestWindow time.Duration
		wantDiscardLimit  int
		wantDiscardWindow time.Duration
		wantErr           string
	}{
		"defaults": {
			wantRequestLimit: 10, wantRequestWindow: time.Hour,
			wantDiscardLimit: 30, wantDiscardWindow: time.Hour,
		},
		"override both": {
			requestLimit: "4", requestWindow: "30m", discardLimit: "60", discardWindow: "2h",
			wantRequestLimit: 4, wantRequestWindow: 30 * time.Minute,
			wantDiscardLimit: 60, wantDiscardWindow: 2 * time.Hour,
		},
		"request disabled": {
			requestLimit:     "0",
			wantRequestLimit: 0, wantRequestWindow: time.Hour,
			wantDiscardLimit: 30, wantDiscardWindow: time.Hour,
		},
		"discard disabled": {
			discardLimit:     "0",
			wantRequestLimit: 10, wantRequestWindow: time.Hour,
			wantDiscardLimit: 0, wantDiscardWindow: time.Hour,
		},
		"both disabled with no window": {
			requestLimit: "0", requestWindow: "0s", discardLimit: "0", discardWindow: "0s",
			wantRequestLimit: 0, wantRequestWindow: 0,
			wantDiscardLimit: 0, wantDiscardWindow: 0,
		},
		// The limiter hands the limit to Postgres as an int4. One above MaxInt32
		// gets there narrowed to a negative, so the counter's INSERT refuses and
		// leaves no row to read back, and the missing-row path then admits the
		// request: the bound is off. MaxInt32 itself is the largest value that
		// still means a bound.
		"request limit at int32 maximum": {
			requestLimit:     strconv.FormatInt(math.MaxInt32, 10),
			wantRequestLimit: math.MaxInt32, wantRequestWindow: time.Hour,
			wantDiscardLimit: 30, wantDiscardWindow: time.Hour,
		},
		"request limit above int32 maximum": {
			requestLimit: strconv.FormatInt(math.MaxInt32+1, 10),
			wantErr:      "TG_RATE_LIMIT_REQUEST_ENCRYPTION",
		},
		"discard limit above int32 maximum": {
			discardLimit: strconv.FormatInt(math.MaxInt32+1, 10),
			wantErr:      "TG_RATE_LIMIT_DISCARD_ENCRYPTION",
		},
		"negative request limit": {
			requestLimit: "-1", wantErr: "TG_RATE_LIMIT_REQUEST_ENCRYPTION",
		},
		"invalid request limit": {
			requestLimit: "many", wantErr: "TG_RATE_LIMIT_REQUEST_ENCRYPTION",
		},
		"negative request window": {
			requestWindow: "-1h", wantErr: "TG_RATE_LIMIT_REQUEST_ENCRYPTION_WINDOW",
		},
		"invalid request window": {
			requestWindow: "soon", wantErr: "TG_RATE_LIMIT_REQUEST_ENCRYPTION_WINDOW",
		},
		"zero request window with enabled limit": {
			requestWindow: "0s", wantErr: "TG_RATE_LIMIT_REQUEST_ENCRYPTION_WINDOW",
		},
		"negative discard limit": {
			discardLimit: "-1", wantErr: "TG_RATE_LIMIT_DISCARD_ENCRYPTION",
		},
		"invalid discard limit": {
			discardLimit: "many", wantErr: "TG_RATE_LIMIT_DISCARD_ENCRYPTION",
		},
		"negative discard window": {
			discardWindow: "-1h", wantErr: "TG_RATE_LIMIT_DISCARD_ENCRYPTION_WINDOW",
		},
		"invalid discard window": {
			discardWindow: "soon", wantErr: "TG_RATE_LIMIT_DISCARD_ENCRYPTION_WINDOW",
		},
		"zero discard window with enabled limit": {
			discardWindow: "0s", wantErr: "TG_RATE_LIMIT_DISCARD_ENCRYPTION_WINDOW",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TG_RATE_LIMIT_REQUEST_ENCRYPTION", tc.requestLimit)
			t.Setenv("TG_RATE_LIMIT_REQUEST_ENCRYPTION_WINDOW", tc.requestWindow)
			t.Setenv("TG_RATE_LIMIT_DISCARD_ENCRYPTION", tc.discardLimit)
			t.Setenv("TG_RATE_LIMIT_DISCARD_ENCRYPTION_WINDOW", tc.discardWindow)

			cfg, err := config.Load(discardLog())
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("Load succeeded, want an error naming %s", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %q does not name %s", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.RateLimits.RequestEncryption.Limit != tc.wantRequestLimit {
				t.Errorf("RequestEncryption limit = %d, want %d", cfg.RateLimits.RequestEncryption.Limit, tc.wantRequestLimit)
			}
			if cfg.RateLimits.RequestEncryption.Window != tc.wantRequestWindow {
				t.Errorf("RequestEncryption window = %v, want %v", cfg.RateLimits.RequestEncryption.Window, tc.wantRequestWindow)
			}
			if cfg.RateLimits.DiscardEncryption.Limit != tc.wantDiscardLimit {
				t.Errorf("DiscardEncryption limit = %d, want %d", cfg.RateLimits.DiscardEncryption.Limit, tc.wantDiscardLimit)
			}
			if cfg.RateLimits.DiscardEncryption.Window != tc.wantDiscardWindow {
				t.Errorf("DiscardEncryption window = %v, want %v", cfg.RateLimits.DiscardEncryption.Window, tc.wantDiscardWindow)
			}
		})
	}
}

// The media erasure report's two knobs. The cutoff is a duration like any
// other. The interval defaults to zero, which is off — the report's scan is
// only affordable on a small media corpus — so the case that matters most is
// that a typo fails the start by name instead of reading as the default.
func TestLoadMediaErasureReport(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	tests := map[string]struct {
		minAge       string
		interval     string
		wantMinAge   time.Duration
		wantInterval time.Duration
		wantErrVar   string
	}{
		"unset":             {wantMinAge: 24 * time.Hour, wantInterval: 0},
		"override both":     {minAge: "72h", interval: "15m", wantMinAge: 72 * time.Hour, wantInterval: 15 * time.Minute},
		"report off":        {interval: "0s", wantMinAge: 24 * time.Hour, wantInterval: 0},
		"age not duration":  {minAge: "soon", wantErrVar: "TG_MEDIA_ERASURE_MIN_AGE"},
		"age zero":          {minAge: "0s", wantErrVar: "TG_MEDIA_ERASURE_MIN_AGE"},
		"age negative":      {minAge: "-1h", wantErrVar: "TG_MEDIA_ERASURE_MIN_AGE"},
		"interval typo":     {interval: "hourly", wantErrVar: "TG_MEDIA_ERASURE_REPORT_INTERVAL"},
		"interval negative": {interval: "-1h", wantErrVar: "TG_MEDIA_ERASURE_REPORT_INTERVAL"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TG_MEDIA_ERASURE_MIN_AGE", tc.minAge)
			t.Setenv("TG_MEDIA_ERASURE_REPORT_INTERVAL", tc.interval)
			cfg, err := config.Load(discardLog())
			if tc.wantErrVar != "" {
				if err == nil {
					t.Fatalf("expected error for %s, got min age %v interval %v",
						name, cfg.MediaErasureMinAge, cfg.MediaErasureReportInterval)
				}
				if !strings.Contains(err.Error(), tc.wantErrVar) {
					t.Errorf("error %q does not name %s", err, tc.wantErrVar)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.MediaErasureMinAge != tc.wantMinAge {
				t.Errorf("MediaErasureMinAge = %v, want %v", cfg.MediaErasureMinAge, tc.wantMinAge)
			}
			if cfg.MediaErasureReportInterval != tc.wantInterval {
				t.Errorf("MediaErasureReportInterval = %v, want %v", cfg.MediaErasureReportInterval, tc.wantInterval)
			}
		})
	}
}

// The blob disk report's two knobs, which behave like the media erasure
// report's: a duration cutoff that must be positive, and an interval that
// defaults to zero, meaning off. The case that matters most is that a typo
// fails the start by name rather than reading as the default and leaving an
// operator believing a report is running.
func TestLoadBlobScanReport(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	tests := map[string]struct {
		tempMinAge   string
		interval     string
		wantMinAge   time.Duration
		wantInterval time.Duration
		wantErrVar   string
	}{
		"unset":             {wantMinAge: 24 * time.Hour, wantInterval: 0},
		"override both":     {tempMinAge: "48h", interval: "30m", wantMinAge: 48 * time.Hour, wantInterval: 30 * time.Minute},
		"report off":        {interval: "0s", wantMinAge: 24 * time.Hour, wantInterval: 0},
		"age not duration":  {tempMinAge: "a while", wantErrVar: "TG_BLOB_SCAN_TEMP_MIN_AGE"},
		"age zero":          {tempMinAge: "0s", wantErrVar: "TG_BLOB_SCAN_TEMP_MIN_AGE"},
		"age negative":      {tempMinAge: "-1h", wantErrVar: "TG_BLOB_SCAN_TEMP_MIN_AGE"},
		"interval typo":     {interval: "nightly", wantErrVar: "TG_BLOB_SCAN_REPORT_INTERVAL"},
		"interval negative": {interval: "-1h", wantErrVar: "TG_BLOB_SCAN_REPORT_INTERVAL"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TG_BLOB_SCAN_TEMP_MIN_AGE", tc.tempMinAge)
			t.Setenv("TG_BLOB_SCAN_REPORT_INTERVAL", tc.interval)
			cfg, err := config.Load(discardLog())
			if tc.wantErrVar != "" {
				if err == nil {
					t.Fatalf("expected error for %s, got temp min age %v interval %v",
						name, cfg.BlobScanTempMinAge, cfg.BlobScanReportInterval)
				}
				if !strings.Contains(err.Error(), tc.wantErrVar) {
					t.Errorf("error %q does not name %s", err, tc.wantErrVar)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.BlobScanTempMinAge != tc.wantMinAge {
				t.Errorf("BlobScanTempMinAge = %v, want %v", cfg.BlobScanTempMinAge, tc.wantMinAge)
			}
			if cfg.BlobScanReportInterval != tc.wantInterval {
				t.Errorf("BlobScanReportInterval = %v, want %v", cfg.BlobScanReportInterval, tc.wantInterval)
			}
		})
	}
}

// The erasure sweep's knobs. Two properties matter more than the parsing: the
// sweep is off and non-destructive with nothing set, and a fixed period is
// unconfigurable — a range with one end missing, or with both ends equal, is
// refused by name rather than quietly becoming a tick. The tick is what times
// another account's deletion to the second for a watching uploader.
func TestLoadMediaErasureSweep(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	tests := map[string]struct {
		min, max, destructive string
		wantMin, wantMax      time.Duration
		wantDestructive       bool
		wantErrVar            string
	}{
		"unset":       {},
		"range set":   {min: "30m", max: "90m", wantMin: 30 * time.Minute, wantMax: 90 * time.Minute},
		"destructive": {min: "30m", max: "90m", destructive: "true", wantMin: 30 * time.Minute, wantMax: 90 * time.Minute, wantDestructive: true},
		// Destruction asked for with nothing to run it is refused rather than
		// accepted and inert: an operator who set it is watching for the disk to
		// come back, and silence from a sweep that was never scheduled reads
		// exactly like a sweep that found nothing.
		"destructive alone":     {destructive: "true", wantErrVar: "TG_MEDIA_ERASURE_DESTRUCTIVE"},
		"destructive off alone": {destructive: "false"},
		"min only":              {min: "30m", wantErrVar: "TG_MEDIA_ERASURE_INTERVAL_MAX"},
		"max only":              {max: "90m", wantErrVar: "TG_MEDIA_ERASURE_INTERVAL_MIN"},
		"equal ends":            {min: "30m", max: "30m", wantErrVar: "TG_MEDIA_ERASURE_INTERVAL_MAX"},
		"inverted ends":         {min: "90m", max: "30m", wantErrVar: "TG_MEDIA_ERASURE_INTERVAL_MAX"},
		"min not duration":      {min: "often", max: "90m", wantErrVar: "TG_MEDIA_ERASURE_INTERVAL_MIN"},
		"max not duration":      {min: "30m", max: "often", wantErrVar: "TG_MEDIA_ERASURE_INTERVAL_MAX"},
		"min negative":          {min: "-1h", max: "90m", wantErrVar: "TG_MEDIA_ERASURE_INTERVAL_MIN"},
		"destructive typo":      {destructive: "yes please", wantErrVar: "TG_MEDIA_ERASURE_DESTRUCTIVE"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TG_MEDIA_ERASURE_INTERVAL_MIN", tc.min)
			t.Setenv("TG_MEDIA_ERASURE_INTERVAL_MAX", tc.max)
			t.Setenv("TG_MEDIA_ERASURE_DESTRUCTIVE", tc.destructive)
			cfg, err := config.Load(discardLog())
			if tc.wantErrVar != "" {
				if err == nil {
					t.Fatalf("expected error for %s, got min %v max %v destructive %v",
						name, cfg.MediaErasureIntervalMin, cfg.MediaErasureIntervalMax, cfg.MediaErasureDestructive)
				}
				if !strings.Contains(err.Error(), tc.wantErrVar) {
					t.Errorf("error %q does not name %s", err, tc.wantErrVar)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.MediaErasureIntervalMin != tc.wantMin || cfg.MediaErasureIntervalMax != tc.wantMax {
				t.Errorf("interval range = [%v, %v], want [%v, %v]",
					cfg.MediaErasureIntervalMin, cfg.MediaErasureIntervalMax, tc.wantMin, tc.wantMax)
			}
			if cfg.MediaErasureDestructive != tc.wantDestructive {
				t.Errorf("MediaErasureDestructive = %v, want %v", cfg.MediaErasureDestructive, tc.wantDestructive)
			}
		})
	}
}

func TestLoadAuthKeySweepWindows(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	tests := map[string]struct {
		idle, maxAge string
		wantIdle     time.Duration
		wantMaxAge   time.Duration
		wantErrVar   string
	}{
		"defaults":                          {wantIdle: 24 * time.Hour, wantMaxAge: 72 * time.Hour},
		"override":                          {idle: "48h", maxAge: "96h", wantIdle: 48 * time.Hour, wantMaxAge: 96 * time.Hour},
		"idle zero disables":                {idle: "0s", maxAge: "72h", wantMaxAge: 72 * time.Hour},
		"max age zero disables":             {idle: "24h", maxAge: "0s", wantIdle: 24 * time.Hour},
		"idle below pending lease":          {idle: (mtproto.DefaultPendingLoginLifetime + mtproto.AuthKeyTouchInterval - time.Nanosecond).String(), maxAge: "72h", wantErrVar: "TG_AUTH_KEY_SWEEP_IDLE_WINDOW"},
		"idle below pending while disabled": {idle: (mtproto.DefaultPendingLoginLifetime + mtproto.AuthKeyTouchInterval - time.Nanosecond).String(), maxAge: "0s", wantErrVar: "TG_AUTH_KEY_SWEEP_IDLE_WINDOW"},
		"max age below idle":                {idle: "24h", maxAge: "23h", wantErrVar: "TG_AUTH_KEY_SWEEP_MAX_AGE"},
		"idle not a duration":               {idle: "often", maxAge: "72h", wantErrVar: "TG_AUTH_KEY_SWEEP_IDLE_WINDOW"},
		"max age not a duration":            {idle: "24h", maxAge: "forever", wantErrVar: "TG_AUTH_KEY_SWEEP_MAX_AGE"},
		"negative idle":                     {idle: "-1s", maxAge: "72h", wantErrVar: "TG_AUTH_KEY_SWEEP_IDLE_WINDOW"},
		"negative max age":                  {idle: "24h", maxAge: "-1s", wantErrVar: "TG_AUTH_KEY_SWEEP_MAX_AGE"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TG_AUTH_KEY_SWEEP_IDLE_WINDOW", tc.idle)
			t.Setenv("TG_AUTH_KEY_SWEEP_MAX_AGE", tc.maxAge)
			cfg, err := config.Load(discardLog())
			if tc.wantErrVar != "" {
				if err == nil {
					t.Fatalf("Load succeeded with invalid auth-key sweep settings: idle=%q max_age=%q", tc.idle, tc.maxAge)
				}
				if !strings.Contains(err.Error(), tc.wantErrVar) {
					t.Errorf("Load error %q does not name %s", err, tc.wantErrVar)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if idle, maxAge := cfg.AuthKeySweepIdleWindow, cfg.AuthKeySweepMaxAge; idle != tc.wantIdle || maxAge != tc.wantMaxAge {
				t.Errorf("auth-key sweep windows = [%v, %v], want [%v, %v]", idle, maxAge, tc.wantIdle, tc.wantMaxAge)
			}
		})
	}
}

// The not-stored age cutoff defaults to a 24-hour floor while MAIN-338 remains
// open. The row interlock makes a live assembly safe even below that value; the
// floor is a deliberate crash-retention default, not the safety control.
func TestMediaErasureMinAgeDefaultsToAtLeastADay(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MediaErasureMinAge < 24*time.Hour {
		t.Errorf("MediaErasureMinAge default = %v, want at least 24h", cfg.MediaErasureMinAge)
	}
}

func TestChannelUnreadRateLimitRejectsInvalidValues(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	for _, tc := range []struct{ name, limit, window, wantErr string }{
		{"non-integer", "many", "", "TG_RATE_LIMIT_CHANNEL_UNREAD_COUNT"},
		{"negative limit", "-1", "", "TG_RATE_LIMIT_CHANNEL_UNREAD_COUNT"},
		{"invalid window", "", "soon", "TG_RATE_LIMIT_CHANNEL_UNREAD_COUNT_WINDOW"},
		{"negative window", "", "-1m", "TG_RATE_LIMIT_CHANNEL_UNREAD_COUNT_WINDOW"},
		{"zero enabled window", "", "0s", "TG_RATE_LIMIT_CHANNEL_UNREAD_COUNT_WINDOW"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TG_RATE_LIMIT_CHANNEL_UNREAD_COUNT", tc.limit)
			t.Setenv("TG_RATE_LIMIT_CHANNEL_UNREAD_COUNT_WINDOW", tc.window)
			_, err := config.Load(discardLog())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Load error = %v, want error naming %s", err, tc.wantErr)
			}
		})
	}
}

func TestLoadChannelUnreadRateLimit(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	for _, tc := range []struct {
		name, limit, window string
		wantLimit           int
		wantWindow          time.Duration
	}{
		{"default", "", "", 60, time.Minute},
		{"configured", "120", "30s", 120, 30 * time.Second},
		{"disabled", "0", "0s", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TG_RATE_LIMIT_CHANNEL_UNREAD_COUNT", tc.limit)
			t.Setenv("TG_RATE_LIMIT_CHANNEL_UNREAD_COUNT_WINDOW", tc.window)
			cfg, err := config.Load(discardLog())
			if err != nil {
				t.Fatal(err)
			}
			got := cfg.RateLimits.ChannelUnreadCount
			if got.Limit != tc.wantLimit || got.Window != tc.wantWindow {
				t.Fatalf("limit/window = %d/%v, want %d/%v", got.Limit, got.Window, tc.wantLimit, tc.wantWindow)
			}
		})
	}
}
