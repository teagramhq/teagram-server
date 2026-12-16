package config_test

import (
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/config"
)

func TestLoadSQLiteHighFrequencyFlushInterval(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "sqlite:/tmp/teagram-config-test.db")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_WEBSOCKET_BROWSER_ONLY", "")
	t.Setenv("TG_PUBLIC_WEBSOCKET_BROWSER_ONLY", "")
	t.Setenv("TG_UPLOAD_MAX_BYTES", "")
	t.Setenv("TG_RECOVERY_EMAIL", "off")
	t.Setenv("TG_SQLITE_HIGH_FREQUENCY_FLUSH_INTERVAL", "")
	defaultConfig, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if got := defaultConfig.SQLiteHighFrequencyFlushInterval; got != time.Second {
		t.Fatalf("default SQLiteHighFrequencyFlushInterval = %v, want 1s", got)
	}

	t.Setenv("TG_SQLITE_HIGH_FREQUENCY_FLUSH_INTERVAL", "250ms")

	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.SQLiteHighFrequencyFlushInterval; got != 250*time.Millisecond {
		t.Fatalf("SQLiteHighFrequencyFlushInterval = %v, want 250ms", got)
	}
}

func TestLoadRejectsInvalidSQLiteHighFrequencyFlushInterval(t *testing.T) {
	for _, value := range []string{"0s", "-1s", "invalid"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("TG_POSTGRES_DSN", "sqlite:/tmp/teagram-config-test.db")
			t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
			t.Setenv("TG_WEBSOCKET_BROWSER_ONLY", "")
			t.Setenv("TG_PUBLIC_WEBSOCKET_BROWSER_ONLY", "")
			t.Setenv("TG_UPLOAD_MAX_BYTES", "")
			t.Setenv("TG_RECOVERY_EMAIL", "off")
			t.Setenv("TG_SQLITE_HIGH_FREQUENCY_FLUSH_INTERVAL", value)

			if _, err := config.Load(discardLog()); err == nil {
				t.Fatalf("Load accepted TG_SQLITE_HIGH_FREQUENCY_FLUSH_INTERVAL=%q", value)
			}
		})
	}
}

func TestLoadIgnoresInvalidSQLiteHighFrequencyFlushIntervalForPostgres(t *testing.T) {
	t.Setenv("TG_POSTGRES_DSN", "postgres://localhost/tg")
	t.Setenv("TG_AUTHKEY_ENC_KEY", validEncKey)
	t.Setenv("TG_WEBSOCKET_BROWSER_ONLY", "")
	t.Setenv("TG_PUBLIC_WEBSOCKET_BROWSER_ONLY", "")
	t.Setenv("TG_UPLOAD_MAX_BYTES", "")
	t.Setenv("TG_RECOVERY_EMAIL", "off")
	t.Setenv("TG_SQLITE_HIGH_FREQUENCY_FLUSH_INTERVAL", "invalid")

	cfg, err := config.Load(discardLog())
	if err != nil {
		t.Fatalf("Load Postgres config with unused SQLite interval: %v", err)
	}
	if got := cfg.SQLiteHighFrequencyFlushInterval; got != time.Second {
		t.Fatalf("SQLiteHighFrequencyFlushInterval = %v, want default 1s", got)
	}
}
