package api_test

import (
	"bytes"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/teagramhq/teagram-server/internal/api"
)

// TestLoginCodeLineMatchesCollectorFilter ties the login-code log line to the
// teagramd log collector. The collector drops records that match the Exclude
// rule in deploy/k8s/log-collector/fluent-bit.conf. If the message or the log
// handler changes, the line would stop matching and codes would ship.
func TestLoginCodeLineMatchesCollectorFilter(t *testing.T) {
	conf, err := os.ReadFile("../../deploy/k8s/log-collector/fluent-bit.conf")
	if err != nil {
		t.Fatalf("read collector config: %v", err)
	}
	rule := regexp.MustCompile(`(?m)^\s+Exclude\s+log\s+(.+)$`).FindSubmatch(conf)
	if rule == nil {
		t.Fatal("collector config has no login-code Exclude rule")
	}
	pattern, err := regexp.Compile(strings.TrimSpace(string(rule[1])))
	if err != nil {
		t.Fatalf("collector Exclude rule is not a valid regexp: %v", err)
	}

	// The production logger writes text lines; see cmd/teagramd/main.go.
	mainSource, err := os.ReadFile("../../cmd/teagramd/main.go")
	if err != nil {
		t.Fatalf("read teagramd main: %v", err)
	}
	if !strings.Contains(string(mainSource), "slog.NewTextHandler(os.Stderr, nil)") {
		t.Fatal("teagramd no longer logs through the text handler the collector filter expects")
	}

	var buf bytes.Buffer
	api.LogIssuedCodeForTest(slog.New(slog.NewTextHandler(&buf, nil)), true, "+15550001111", "12345")
	line := buf.String()
	if line == "" {
		t.Fatal("login code line was not written with the flag on")
	}
	if !pattern.MatchString(line) {
		t.Fatalf("collector rule %q does not match the login code line %q", pattern, line)
	}
}
