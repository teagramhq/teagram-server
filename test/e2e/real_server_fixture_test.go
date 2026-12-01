package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/rsakey"
)

const (
	realFixtureServerRevision = "7b5fcc9c68c1b275cad7d076a343d6d476cd447d"
	realFixtureWebRevision    = "e947f119ba90d9d87b198c9d7a113cceb1395318"
)

// The preserved negative-control pair. The harness has to be able to attempt it,
// and its unsupported stage has to be the artifact audit rather than a login
// result. The web side is produced by that revision's own build, so the staged
// bytes are the bundle that revision really emits.
const (
	realFixtureHistoricalServerRevision = "6668a0a3519909ef512fdc59e4937975f108671d"
	realFixtureHistoricalWebRevision    = "09373cc2713d31e93664c38a4fd0335ea37a5f01"
	realFixtureHistoricalWebRepository  = "https://github.com/teagramhq/teagram-web"
	// realFixtureHistoricalWebWorkerSourceMapPrefix names the worker source map
	// that web revision emits and whose embedded sources carry the official
	// transport material. The chunk hash follows the run's RSA key, so
	// only the prefix and the extension are stable across runs.
	realFixtureHistoricalWebWorkerSourceMapPrefix = "index.worker-"
)

// historicalWebSourceMapFile is the worker source map name that revision emitted
// for one observed key. The Docker-free staging test authors that file, so
// its name is fixed there.
const historicalWebSourceMapFile = "index.worker-BeMXljIu.js.map"

// productionProductReferences are product links the accepted web revision really
// emits. The audit records them with their staged location; they are never
// allowed destinations.
var productionProductReferences = []string{
	"https://telegram.org/android",
	"https://t.me/botfather",
}

// fixtureProductReferences are ordinary HTTPS product links. The fixture audit
// records them as evidence and never treats them as allowed destinations.
var fixtureProductReferences = []string{
	"https://web.telegram.org/a/",
	"https://telegram.org/android",
	"https://t.me/botfather",
}

func TestRealServerFixtureUsesCIPinnedBrowserImagesByDockerArchitecture(t *testing.T) {
	workflow, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}

	ciImages := make(map[string]string)
	for _, architecture := range []string{"amd64", "arm64"} {
		runner := "ubuntu-26.04"
		if architecture == "arm64" {
			runner = "ubuntu-26.04-arm"
		}
		pattern := regexp.MustCompile(fmt.Sprintf(`(?m)^[ \t]*-[ \t]*arch:[ \t]*%s\r?\n[ \t]*runner:[ \t]*%s\r?\n[ \t]*platform:[ \t]*linux/%s\r?\n[ \t]*image:[ \t]*(\S+)$`, architecture, runner, architecture))
		ciImage := pattern.FindSubmatch(workflow)
		if len(ciImage) != 2 {
			t.Fatalf("CI workflow has no pinned %s Playwright image", architecture)
		}
		ciImages[architecture] = string(ciImage[1])
	}

	dockerfile, err := os.ReadFile(filepath.Join("real_server_fixture", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	playwrightArg := bytes.Index(dockerfile, []byte("ARG PLAYWRIGHT_IMAGE"))
	firstFrom := bytes.Index(dockerfile, []byte("FROM "))
	if playwrightArg < 0 || firstFrom < 0 || playwrightArg > firstFrom {
		t.Fatal("fixture Dockerfile must declare PLAYWRIGHT_IMAGE before its first stage")
	}
	if !regexp.MustCompile(`(?m)^ARG PLAYWRIGHT_IMAGE$`).Match(dockerfile) ||
		!regexp.MustCompile(`(?m)^FROM \$\{PLAYWRIGHT_IMAGE\}$`).Match(dockerfile) {
		t.Fatal("fixture Dockerfile must use the selected Playwright image build argument")
	}

	startScript, err := os.ReadFile(filepath.Join("real_server_fixture", "start.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, architecture := range []string{"amd64", "arm64"} {
		variable := "PLAYWRIGHT_IMAGE_" + strings.ToUpper(architecture)
		want := []byte(fmt.Sprintf("readonly %s=\"%s\"", variable, ciImages[architecture]))
		if !bytes.Contains(startScript, want) {
			t.Fatalf("fixture does not pin the CI %s Playwright image %q", architecture, ciImages[architecture])
		}
	}
	for _, required := range []string{
		`docker_architecture="$(docker info --format '{{.Architecture}}')"`,
		"aarch64|arm64) PLAYWRIGHT_IMAGE=$PLAYWRIGHT_IMAGE_ARM64 ;;",
		"x86_64|amd64) PLAYWRIGHT_IMAGE=$PLAYWRIGHT_IMAGE_AMD64 ;;",
		"fixture does not support Docker daemon architecture %s\\n",
		`--build-arg "PLAYWRIGHT_IMAGE=$PLAYWRIGHT_IMAGE"`,
	} {
		if !bytes.Contains(startScript, []byte(required)) {
			t.Fatalf("fixture architecture image selection is missing %q", required)
		}
	}
}

func TestRealServerFixtureInstallsPhotoWorkerFromServerRevision(t *testing.T) {
	startScript, err := os.ReadFile(filepath.Join("real_server_fixture", "start.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		`if [[ -f "$SERVER_WORKTREE/cmd/photothumb/main.go" ]]; then`,
		`CGO_ENABLED=0 go build -o "$BUILD_DIR/photothumb" ./cmd/photothumb`,
		`--tmpfs /usr/local/bin:rw,exec,nosuid,nodev,size=16m,uid=0,gid=0,mode=0755`,
		`docker exec -i --user 0:0 "$BACKEND" /bin/sh -c 'umask 077; cat > /usr/local/bin/photothumb'`,
		`docker exec --user 0:0 "$BACKEND" chmod 0755 /usr/local/bin/photothumb`,
		`stat -c '%u:%g:%a' /usr/local/bin/photothumb`,
	} {
		if !bytes.Contains(startScript, []byte(required)) {
			t.Fatalf("fixture does not install the server revision's photo worker: missing %q", required)
		}
	}
}

func TestRealServerFixtureDatabaseHealthcheckUsesTCP(t *testing.T) {
	startScript, err := os.ReadFile(filepath.Join("real_server_fixture", "start.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(startScript, []byte(`--health-cmd='pg_isready -q -h 127.0.0.1 -U postgres -d teagram'`)) {
		t.Fatal("fixture database healthcheck must use TCP so it cannot pass on Postgres' temporary initdb socket")
	}
}

func TestRealServerFixtureUsesUniqueGitWorktreeRegistrationName(t *testing.T) {
	startScript, err := os.ReadFile(filepath.Join("real_server_fixture", "start.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(startScript, []byte(`SERVER_WORKTREE="$BUILD_DIR/server-worktree-$OWNER_TOKEN"`)) {
		t.Fatal("fixture worktree path must include its unique owner token to avoid concurrent Git worktree name collisions")
	}
}

func TestRealServerFixtureSerializesGitWorktreeMutations(t *testing.T) {
	startScript, err := os.ReadFile(filepath.Join("real_server_fixture", "start.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range [][]byte{
		[]byte(`GIT_WORKTREE_LOCK="$GIT_COMMON_DIR/teagram-fixture-worktree.lock"`),
		[]byte(`flock "$GIT_WORKTREE_LOCK" git -C "$REPO_ROOT" worktree "$@"`),
		[]byte(`git_worktree add --detach "$SERVER_WORKTREE" "$SERVER_REVISION"`),
		[]byte(`git_worktree remove --force "$SERVER_WORKTREE"`),
	} {
		if !bytes.Contains(startScript, operation) {
			t.Fatalf("fixture worktree operation is missing its shared lock: %s", operation)
		}
	}
}

func TestRealServerFixtureValidatesDockerEndpointBeforeDaemonAccess(t *testing.T) {
	cases := []struct {
		name              string
		dockerHost        string
		dockerContext     string
		activeContext     string
		contextEndpoint   string
		allowDaemonAccess bool
		allowedCalls      []string
		pinnedDockerEnv   string
	}{
		{
			name:       "DOCKER_HOST",
			dockerHost: "tcp://198.51.100.23:2375",
		},
		{
			name:          "DOCKER_CONTEXT overrides DOCKER_HOST",
			dockerHost:    "unix:///var/run/docker.sock",
			dockerContext: "fixture-remote",
			allowedCalls:  []string{"context inspect fixture-remote --format {{.Endpoints.docker.Host}}"},
		},
		{
			name:          "saved active context",
			activeContext: "fixture-remote",
			allowedCalls: []string{
				"context show",
				"context inspect fixture-remote --format {{.Endpoints.docker.Host}}",
			},
		},
		{
			name:              "workspace-local daemon is pinned",
			dockerHost:        "tcp://multica-dind:2375",
			contextEndpoint:   "tcp://multica-dind:2375",
			allowDaemonAccess: true,
			allowedCalls:      []string{"container inspect teagram-fixture-00000000000000000000000000000000browser"},
			pinnedDockerEnv:   "tcp://multica-dind:2375|",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			binDir := t.TempDir()
			callLog := filepath.Join(binDir, "docker-calls")
			mockDocker := `#!/usr/bin/env bash
set -eu
printf '%s\n' "$*" >> "$FIXTURE_DOCKER_CALL_LOG"
if [[ ${1:-} == context && ${2:-} == show ]]; then
	printf '%s\n' "$FIXTURE_ACTIVE_CONTEXT"
	exit 0
fi
if [[ ${1:-} == context && ${2:-} == inspect ]]; then
	printf '%s\n' "${FIXTURE_CONTEXT_ENDPOINT:-tcp://198.51.100.23:2375}"
	exit 0
fi
if [[ ${1:-} == container && ${2:-} == inspect && ${FIXTURE_ALLOW_DAEMON_ACCESS:-} == 1 ]]; then
	printf '%s|%s\n' "${DOCKER_HOST:-}" "${DOCKER_CONTEXT:-}" > "$FIXTURE_DOCKER_PIN_LOG"
	exit 0
fi
printf 'unexpected Docker daemon operation: %s\n' "$*" >&2
exit 89
`
			dockerPath := filepath.Join(binDir, "docker")
			if err := os.WriteFile(dockerPath, []byte(mockDocker), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dockerPath, 0o700); err != nil { //nolint:gosec // The fixture runner needs an executable temporary Docker wrapper.
				t.Fatal(err)
			}

			command := fixtureCommand(context.Background(), "bash", filepath.Join("real_server_fixture", "run.sh"),
				"--server-revision", currentServerRevision(t),
				"--web-revision", realFixtureWebRevision,
				"--run-id", "00000000000000000000000000000000",
			)
			command.Env = fixtureEnvironment(map[string]string{
				"PATH":                     binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
				"DOCKER_HOST":              testCase.dockerHost,
				"DOCKER_CONTEXT":           testCase.dockerContext,
				"FIXTURE_ACTIVE_CONTEXT":   testCase.activeContext,
				"FIXTURE_CONTEXT_ENDPOINT": testCase.contextEndpoint,
				"FIXTURE_DOCKER_CALL_LOG":  callLog,
				"FIXTURE_DOCKER_PIN_LOG":   callLog + ".pin",
				"FIXTURE_ALLOW_DAEMON_ACCESS": func() string {
					if testCase.allowDaemonAccess {
						return "1"
					}
					return ""
				}(),
			})
			var stdout, stderr bytes.Buffer
			command.Stdout = &stdout
			command.Stderr = &stderr
			err := command.Run()
			var exitErr *osexec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
				t.Fatalf("fixture endpoint case exit = %v, want exit 2; stderr=%q", err, stderr.String())
			}
			if testCase.allowDaemonAccess {
				if !strings.Contains(stderr.String(), "resource name already exists: teagram-fixture-") {
					t.Fatalf("local Docker endpoint did not reach the first resource check: %q", stderr.String())
				}
			} else if !strings.Contains(stderr.String(), "fixture requires a local Docker daemon") {
				t.Fatalf("non-local Docker endpoint diagnostic = %q", stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("rejected Docker endpoint wrote readiness output %q", stdout.String())
			}
			calls, err := os.ReadFile(callLog)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			gotCalls := strings.FieldsFunc(string(calls), func(r rune) bool { return r == '\n' })
			if len(gotCalls) != len(testCase.allowedCalls) {
				t.Fatalf("Docker calls before fixture outcome = %q, want %q", gotCalls, testCase.allowedCalls)
			}
			for index, call := range testCase.allowedCalls {
				if gotCalls[index] != call {
					t.Fatalf("Docker call %d = %q, want %q", index, gotCalls[index], call)
				}
			}
			if testCase.pinnedDockerEnv != "" {
				pinnedEnv, err := os.ReadFile(callLog + ".pin")
				if err != nil {
					t.Fatal(err)
				}
				if string(pinnedEnv) != testCase.pinnedDockerEnv+"\n" {
					t.Fatalf("Docker selection after preflight = %q, want %q", pinnedEnv, testCase.pinnedDockerEnv)
				}
			}
		})
	}
}

func TestRealServerFixtureRejectsLiveEndpointBeforeMutation(t *testing.T) {
	script := filepath.Join("real_server_fixture", "run.sh")
	command := fixtureCommand(context.Background(), "bash", script,
		"--server-revision", realFixtureServerRevision,
		"--web-revision", realFixtureWebRevision,
		"--run-id", "00000000000000000000000000000000",
		"--endpoint", "wss://teagram.tailaa4918.ts.net/apiws",
	)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	if err == nil {
		t.Fatal("fixture accepted a caller-supplied endpoint")
	}
	if !strings.Contains(stderr.String(), "--endpoint is not accepted") {
		t.Fatalf("fixture rejection = %q, want explicit endpoint rejection", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("fixture rejection wrote readiness output %q", stdout.String())
	}
}

func TestRealServerFixtureRejectsMovingWebRevisionBeforeMutation(t *testing.T) {
	command := fixtureCommand(context.Background(), "bash", filepath.Join("real_server_fixture", "run.sh"),
		"--server-revision", currentServerRevision(t),
		"--web-revision", "master",
		"--run-id", "00000000000000000000000000000000",
	)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	var exitErr *osexec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
		t.Fatalf("unapproved web revision exit = %v, want exit 2; stderr=%q", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "web revision must be a full lowercase 40-character SHA") {
		t.Fatalf("unapproved web revision diagnostic = %q", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("unapproved web revision wrote readiness output %q", stdout.String())
	}
}

func TestRealServerFixtureAcceptsImmutableHistoricalRevisionPairBeforeMutation(t *testing.T) {
	binDir := t.TempDir()
	callLog := filepath.Join(binDir, "docker-calls")
	mockDocker := `#!/usr/bin/env bash
set -eu
printf '%s\n' "$*" >> "$FIXTURE_DOCKER_CALL_LOG"
if [[ ${1:-} == container && ${2:-} == inspect ]]; then
	printf 'fixture preflight collision\n' >&2
	exit 0
fi
printf 'unexpected Docker operation: %s\n' "$*" >&2
exit 89
`
	dockerPath := filepath.Join(binDir, "docker")
	if err := os.WriteFile(dockerPath, []byte(mockDocker), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dockerPath, 0o700); err != nil { //nolint:gosec // The fixture runner needs an executable temporary Docker wrapper.
		t.Fatal(err)
	}
	command := fixtureCommand(context.Background(), "bash", filepath.Join("real_server_fixture", "run.sh"),
		"--server-revision", realFixtureHistoricalServerRevision,
		"--web-revision", realFixtureHistoricalWebRevision,
		"--run-id", "00000000000000000000000000000000",
	)
	command.Env = fixtureEnvironment(map[string]string{
		"PATH":                    binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"DOCKER_HOST":             "tcp://multica-dind:2375",
		"FIXTURE_DOCKER_CALL_LOG": callLog,
	})
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	var exitErr *osexec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
		t.Fatalf("historical revision pair preflight exit = %v, want exit 2; stderr=%q", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "resource name already exists: teagram-fixture-00000000000000000000000000000000browser") {
		t.Fatalf("historical revision pair did not reach the owned-resource boundary: %q", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("historical pair preflight wrote readiness output %q", stdout.String())
	}
	calls, err := os.ReadFile(callLog)
	if err != nil || string(calls) != "container inspect teagram-fixture-00000000000000000000000000000000browser\n" {
		t.Fatalf("historical pair preflight Docker calls = %q, err=%v", calls, err)
	}
}

func TestRealServerFixtureRejectsResourceCollisionBeforeMutation(t *testing.T) {
	runID := newRealFixtureRunID(t)
	network := "teagram-fixture-" + runID + "edge"
	if output, err := fixtureCommand(context.Background(), "docker", "network", "create", "--driver", "bridge", "--internal", "--ipv6=false", network).CombinedOutput(); err != nil {
		t.Fatalf("create unowned collision network: %v: %s", err, strings.TrimSpace(string(output)))
	}
	t.Cleanup(func() {
		if output, err := fixtureCommand(context.Background(), "docker", "network", "rm", network).CombinedOutput(); err != nil {
			t.Errorf("remove collision test network: %v: %s", err, strings.TrimSpace(string(output)))
		}
	})

	command := fixtureCommand(context.Background(), "bash", filepath.Join("real_server_fixture", "run.sh"),
		"--server-revision", currentServerRevision(t),
		"--web-revision", realFixtureWebRevision,
		"--run-id", runID,
	)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	var exitErr *osexec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
		t.Fatalf("resource collision exit = %v, want exit 2; stderr=%q", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "resource name already exists: "+network) {
		t.Fatalf("resource collision diagnostic = %q", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("resource collision wrote readiness output %q", stdout.String())
	}
	if err := fixtureCommand(context.Background(), "docker", "network", "inspect", network).Run(); err != nil {
		t.Fatalf("fixture removed an unowned collision network: %v", err)
	}
	for _, suffix := range []string{"browser", "tls-front", "teagramd", "database", "client", "atlas"} {
		if err := fixtureCommand(context.Background(), "docker", "container", "inspect", "teagram-fixture-"+runID+suffix).Run(); err == nil {
			t.Errorf("fixture created container %s before rejecting the collision", suffix)
		}
	}
}

func TestRealServerFixtureContextOutlivesCleanup(t *testing.T) {
	var canceled <-chan struct{}
	t.Run("fixture cleanup", func(t *testing.T) {
		ctx := realFixtureTestContext(t)
		canceled = ctx.Done()
		t.Cleanup(func() {
			if err := ctx.Err(); err != nil {
				t.Errorf("fixture context canceled before resource cleanup: %v", err)
			}
		})
	})
	select {
	case <-canceled:
	default:
		t.Fatal("fixture context was not canceled after cleanup")
	}
}

func TestRealServerFixtureCommandRunsCleanupOnDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	cleanupMarker := filepath.Join(t.TempDir(), "cleanup-ran")
	command := fixtureCommand(ctx, "bash", "-c", `
trap 'printf cleaned > "$FIXTURE_CLEANUP_MARKER"; exit 143' TERM
while :; do :; done
`)
	command.Env = fixtureEnvironment(map[string]string{"FIXTURE_CLEANUP_MARKER": cleanupMarker})
	err := command.Run()
	var exitErr *osexec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 143 {
		t.Fatalf("deadline cancellation exit = %v, want graceful shell exit 143", err)
	}
	if marker, err := os.ReadFile(cleanupMarker); err != nil || string(marker) != "cleaned" {
		t.Fatalf("deadline cancellation did not run fixture cleanup: marker=%q err=%v", marker, err)
	}
}

func TestRealServerFixtureCommandRunsCleanupWhileChildActive(t *testing.T) {
	binDir := t.TempDir()
	childActiveMarker := filepath.Join(binDir, "child-active")
	docker := filepath.Join(binDir, "docker")
	if err := os.WriteFile(docker, []byte(`#!/usr/bin/env bash
set -euo pipefail
printf active > "$FIXTURE_CHILD_ACTIVE_MARKER"
exec /bin/sleep 2
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(docker, 0o700); err != nil { //nolint:gosec // The test invokes its temporary Docker stub.
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanupMarker := filepath.Join(t.TempDir(), "cleanup-ran")
	command := fixtureCommand(ctx, "bash", "-c", `
trap 'printf cleaned > "$FIXTURE_CLEANUP_MARKER"; exit 143' TERM
docker container inspect fixture
`)
	command.WaitDelay = 500 * time.Millisecond
	command.Env = fixtureEnvironment(map[string]string{
		"PATH":                        binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FIXTURE_CHILD_ACTIVE_MARKER": childActiveMarker,
		"FIXTURE_CLEANUP_MARKER":      cleanupMarker,
	})
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}

	childActive := false
	var markerErr error
	startupDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(startupDeadline) {
		if _, err := os.Stat(childActiveMarker); err == nil {
			childActive = true
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			markerErr = err
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	err := command.Wait()
	if markerErr != nil {
		t.Fatalf("inspect active child marker: %v", markerErr)
	}
	if !childActive {
		t.Fatalf("foreground Docker child did not become active: %v", err)
	}
	var exitErr *osexec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 143 {
		t.Fatalf("active-child cancellation exit = %v, want graceful shell exit 143", err)
	}
	if marker, err := os.ReadFile(cleanupMarker); err != nil || string(marker) != "cleaned" {
		t.Fatalf("active-child cancellation did not run fixture cleanup: marker=%q err=%v", marker, err)
	}
}

func realFixtureTestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	// Cleanups run in reverse order, after resource cleanup registered by the caller.
	t.Cleanup(cancel)
	return ctx
}

func TestRealServerFixturePreservesLaunchOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &realFixtureProcess{ready: realFixtureReady{RunID: "a"}}
		b := &realFixtureProcess{ready: realFixtureReady{RunID: "b"}}
		bStarted := make(chan struct{})
		fixtures, err := startConcurrentRealFixtures([]string{"a", "b"}, func(id string) (*realFixtureProcess, error) {
			if id == "a" {
				<-bStarted
				// Model a slower first startup after the second startup returns.
				time.Sleep(20 * time.Millisecond)
				return a, nil
			}
			defer close(bStarted)
			return b, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(fixtures) != 2 || fixtures[0] != a || fixtures[1] != b {
			t.Fatal("concurrent fixtures were returned in completion order instead of launch order")
		}
	})
}

func startConcurrentRealFixtures(runIDs []string, start func(string) (*realFixtureProcess, error)) ([]*realFixtureProcess, error) {
	type startResult struct {
		index   int
		fixture *realFixtureProcess
		err     error
	}
	started := make(chan startResult, len(runIDs))
	var wait sync.WaitGroup
	for index, runID := range runIDs {
		wait.Add(1)
		go func(index int, id string) {
			defer wait.Done()
			fixture, err := start(id)
			started <- startResult{index: index, fixture: fixture, err: err}
		}(index, runID)
	}
	wait.Wait()
	close(started)
	fixtures := make([]*realFixtureProcess, len(runIDs))
	var startErr error
	for result := range started {
		if result.err != nil {
			startErr = errors.Join(startErr, result.err)
		} else {
			fixtures[result.index] = result.fixture
		}
	}
	if startErr != nil {
		for _, fixture := range fixtures {
			if fixture != nil {
				startErr = errors.Join(startErr, fixture.stopBySignal())
			}
		}
		return nil, startErr
	}
	return fixtures, nil
}

func TestRealServerFixture(t *testing.T) {
	ctx := realFixtureTestContext(t)
	serverRevision := currentServerRevision(t)
	runA, runB := newRealFixtureRunID(t), newRealFixtureRunID(t)
	if runA == runB {
		t.Fatal("random fixture run IDs collided")
	}

	fixtures, err := startConcurrentRealFixtures([]string{runA, runB}, func(id string) (*realFixtureProcess, error) {
		return startRealServerFixture(ctx, id, serverRevision, realFixtureWebRevision, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fixtures) != 2 {
		t.Fatalf("ready fixtures = %d, want 2", len(fixtures))
	}
	a, b := fixtures[0], fixtures[1]
	t.Cleanup(func() {
		for _, fixture := range fixtures {
			if !fixture.stopped {
				if err := fixture.stopBySignal(); err != nil {
					t.Errorf("stop fixture during test cleanup: %v", err)
				}
			}
		}
	})
	validateRealFixtureReady(t, a, runA, serverRevision, realFixtureWebRevision)
	validateRealFixtureReady(t, b, runB, serverRevision, realFixtureWebRevision)
	if a.ready.RunID == b.ready.RunID || fixtureUsername(runA, 0) == fixtureUsername(runB, 0) {
		t.Fatal("concurrent fixtures reused a run identity or synthetic username")
	}
	if a.ready.Fingerprint == b.ready.Fingerprint {
		t.Fatal("concurrent fixtures reused an MTProto RSA identity")
	}

	artifactA := filepath.Join(t.TempDir(), "private-web-artifact")
	writeFixtureArtifact(t, artifactA, a.ready, realFixtureWebRevision, fixtureArtifactShape{})
	callerIndex, err := os.ReadFile(filepath.Join(artifactA, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	var artifactReady *realFixtureArtifactReady
	t.Run("ArtifactAttachment", func(t *testing.T) {
		var attachErr error
		artifactReady, attachErr = a.attachArtifact(artifactA)
		if attachErr != nil {
			t.Fatalf("attach the run-A private artifact: %v", attachErr)
		}
		validateRealFixtureArtifactReady(t, artifactReady, a.ready, realFixtureWebRevision, fixtureProductReferences)
	})

	marker := "fixture-isolation-" + newRealFixtureRunID(t)
	if output, err := sendFixtureMessage(ctx, a, fixtureUsername(runA, 1), marker); err != nil {
		t.Fatalf("send isolation probe: %v: %s", err, output)
	}
	if got := fixtureSQL(ctx, t, a, "SELECT count(*) FROM messages WHERE message = '"+marker+"'"); got != "2" {
		t.Fatalf("sender fixture message rows = %q, want 2", got)
	}
	if got := fixtureSQL(ctx, t, b, "SELECT count(*) FROM messages WHERE message = '"+marker+"'"); got != "0" {
		t.Fatalf("second fixture can see first fixture's message: rows=%q", got)
	}
	if got := fixtureSQL(ctx, t, b, "SELECT count(*) FROM auth_keys WHERE user_id IS NOT NULL"); got != "2" {
		t.Fatalf("fresh second fixture auth keys = %q, want only its two new client sessions", got)
	}

	if ready, err := b.attachArtifact(artifactA); err == nil || ready != nil {
		t.Fatalf("run B accepted run A's target manifest: ready=%+v err=%v", ready, err)
	}
	if !strings.Contains(b.stderr.String(), "manifestFingerprint") {
		t.Fatalf("cross-run artifact rejection did not identify the target mismatch: %q", b.stderr.String())
	}
	assertFixtureCleanupVerified(t, b.stderr.String())
	assertNamedFixtureResourcesAbsent(t, runB)
	assertProtectedCredentialFilesAbsent(t, b.ready)
	if got, err := os.ReadFile(filepath.Join(artifactA, "index.html")); err != nil || !bytes.Equal(got, callerIndex) {
		t.Fatalf("fixture modified or removed caller-owned artifact: err=%v", err)
	}
	if output, err := sendFixtureMessage(ctx, a, fixtureUsername(runA, 1), marker+"-after-b-cleanup"); err != nil {
		t.Fatalf("run A stopped when run B rejected its artifact: %v: %s", err, output)
	}

	volumesA := fixtureContainerVolumeNames(t, fixtureResourcePrefix(a.ready.RunID))
	if err := a.stopByEOF(); err != nil {
		t.Fatalf("stop first fixture: %v", err)
	}
	assertFixtureResourcesAbsent(t, a.ready, volumesA)
	assertProtectedCredentialFilesAbsent(t, a.ready)
}

func TestRealServerFixtureArtifactAttachmentFailureCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	runID := newRealFixtureRunID(t)
	fixture, err := startRealServerFixture(ctx, runID, currentServerRevision(t), realFixtureWebRevision, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ready, err := fixture.attachArtifact(filepath.Join(t.TempDir(), "missing-artifact")); err == nil || ready != nil {
		t.Fatalf("fixture accepted a missing artifact: ready=%+v err=%v", ready, err)
	}
	if strings.Contains(fixture.stderr.String(), "artifact-ready") || !strings.Contains(fixture.stderr.String(), "artifact path is missing or unreadable") {
		t.Fatalf("missing artifact failure was not fail-closed: %q", fixture.stderr.String())
	}
	assertFixtureCleanupVerified(t, fixture.stderr.String())
	assertNamedFixtureResourcesAbsent(t, runID)
	assertProtectedCredentialFilesAbsent(t, fixture.ready)
}

func TestRealServerFixtureArtifactMissingSameOriginResponseFailsAttach(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	runID := newRealFixtureRunID(t)
	fixture, err := startRealServerFixture(ctx, runID, currentServerRevision(t), realFixtureWebRevision, nil)
	if err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(t.TempDir(), "missing-same-origin-artifact")
	writeFixtureArtifact(t, artifact, fixture.ready, realFixtureWebRevision, fixtureArtifactShape{missingSameOriginRequest: true})
	if ready, attachErr := fixture.attachArtifact(artifact); attachErr == nil || ready != nil {
		t.Fatalf("fixture reported readiness after a same-origin artifact request returned 404: ready=%+v err=%v", ready, attachErr)
	}
	stderr := fixture.stderr.String()
	if strings.Contains(stderr, "artifact-ready") {
		t.Fatalf("fixture advertised artifact readiness after a missing same-origin response: %q", stderr)
	}
	if !strings.Contains(stderr, "artifact_browser_assertions_failed") ||
		!strings.Contains(stderr, "missing.js") || !strings.Contains(stderr, "404") {
		t.Fatalf("browser failure did not identify the missing same-origin response: %q", stderr)
	}
	assertFixtureCleanupVerified(t, stderr)
	assertNamedFixtureResourcesAbsent(t, runID)
	assertProtectedCredentialFilesAbsent(t, fixture.ready)
}

func TestRealServerFixtureArtifactProductHostAttemptFailsRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	runID := newRealFixtureRunID(t)
	fixture, err := startRealServerFixture(ctx, runID, currentServerRevision(t), realFixtureWebRevision, nil)
	if err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(t.TempDir(), "product-attempt-artifact")
	writeFixtureArtifact(t, artifact, fixture.ready, realFixtureWebRevision, fixtureArtifactShape{productHostAttempts: true})
	if ready, err := fixture.attachArtifact(artifact); err == nil || ready != nil {
		t.Fatalf("fixture reported readiness for an artifact with product-host attempts: ready=%+v err=%v", ready, err)
	}
	stderr := fixture.stderr.String()
	if strings.Contains(stderr, "artifact-ready") {
		t.Fatalf("fixture advertised artifact readiness after an unexpected attempt: %q", stderr)
	}
	if strings.Contains(stderr, "artifact audit failed") {
		t.Fatalf("permitted product references were rejected as staged content: %q", stderr)
	}
	if !strings.Contains(stderr, "unexpected_attempt_details") {
		t.Fatalf("artifact browser failure did not report the observed attempts: %q", stderr)
	}
	for _, attempt := range []string{
		"https://telegram.org/fixture/missing.png",
		"https://t.me/botfather",
		"https://telesco.pe/fixture-ping",
	} {
		if !strings.Contains(stderr, attempt) {
			t.Errorf("observer did not record the %s attempt: %q", attempt, stderr)
		}
	}
	assertFixtureCleanupVerified(t, stderr)
	assertNamedFixtureResourcesAbsent(t, runID)
}

func TestRealServerFixtureArtifactWorkerStartupAttemptFailsRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	runID := newRealFixtureRunID(t)
	fixture, err := startRealServerFixture(ctx, runID, currentServerRevision(t), realFixtureWebRevision, nil)
	if err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(t.TempDir(), "worker-startup-artifact")
	writeFixtureArtifact(t, artifact, fixture.ready, realFixtureWebRevision, fixtureArtifactShape{workerStartupAttempts: true})
	if ready, err := fixture.attachArtifact(artifact); err == nil || ready != nil {
		t.Fatalf("fixture reported readiness for an artifact whose workers attempted product hosts at startup: ready=%+v err=%v", ready, err)
	}
	stderr := fixture.stderr.String()
	if strings.Contains(stderr, "artifact-ready") {
		t.Fatalf("fixture advertised artifact readiness after a worker startup attempt: %q", stderr)
	}
	if strings.Contains(stderr, "artifact audit failed") {
		t.Fatalf("permitted product references in worker code were rejected as staged content: %q", stderr)
	}
	for _, attempt := range []string{
		"https://t.me/startup-shared-worker",
		"https://telegram.org/startup-service-worker",
	} {
		if !strings.Contains(stderr, attempt) {
			t.Errorf("observer did not record the %s startup attempt: %q", attempt, stderr)
		}
	}
	assertFixtureCleanupVerified(t, stderr)
	assertNamedFixtureResourcesAbsent(t, runID)
}

// TestRealServerFixtureArtifactControlledProbeURLAttemptFailsRun pins that the
// fixture's controlled-probe exemptions do not carry into artifact mode. Those
// exact URLs are harness-owned probes before any artifact is attached; once a
// bundle is being served, reaching them is reaching a production host.
func TestRealServerFixtureArtifactControlledProbeURLAttemptFailsRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	runID := newRealFixtureRunID(t)
	fixture, err := startRealServerFixture(ctx, runID, currentServerRevision(t), realFixtureWebRevision, nil)
	if err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(t.TempDir(), "controlled-probe-artifact")
	writeFixtureArtifact(t, artifact, fixture.ready, realFixtureWebRevision, fixtureArtifactShape{controlledProbeURLs: true})
	if ready, attachErr := fixture.attachArtifact(artifact); attachErr == nil || ready != nil {
		t.Fatalf("fixture reported readiness for an artifact that reached a production host: ready=%+v err=%v", ready, attachErr)
	}
	stderr := fixture.stderr.String()
	if strings.Contains(stderr, "artifact-ready") {
		t.Fatalf("fixture advertised artifact readiness after a production-host attempt: %q", stderr)
	}
	if strings.Contains(stderr, "artifact audit failed") {
		t.Fatalf("production-host attempt was rejected as staged content instead of observed in the browser: %q", stderr)
	}
	if !strings.Contains(stderr, "unexpected_attempt_details") {
		t.Fatalf("artifact browser failure did not report the observed attempts: %q", stderr)
	}
	for _, attempt := range []string{"https://telegram.org/", "https://t.me/"} {
		if !strings.Contains(stderr, attempt) {
			t.Errorf("observer did not record the %s attempt: %q", attempt, stderr)
		}
	}
	assertFixtureCleanupVerified(t, stderr)
	assertNamedFixtureResourcesAbsent(t, runID)
}

// TestRealServerFixtureAcceptsProductionWebArtifact builds the accepted web
// revision with that revision's own producer and requires the real production
// bundle to reach artifact readiness: entry and manifest hashes, the private CSP
// on every artifact response, both worker kinds observed independently, and zero
// unexpected attempts. The synthetic bundle covers the bridge's plumbing; this
// covers the bytes the bridge is meant to serve.
func TestRealServerFixtureAcceptsProductionWebArtifact(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	runID := newRealFixtureRunID(t)
	serverRevision := currentServerRevision(t)
	fixture, err := startRealServerFixture(ctx, runID, serverRevision, realFixtureWebRevision, nil)
	if err != nil {
		t.Fatal(err)
	}
	artifact := buildFixtureWebArtifact(ctx, t, realFixtureWebRevision, fixture.ready)
	ready, err := fixture.attachArtifact(artifact)
	if err != nil {
		t.Fatalf("fixture rejected the production web artifact: %v; stderr=%s", err, fixtureOutputTail([]byte(fixture.stderr.String())))
	}
	validateRealFixtureArtifactReady(t, ready, fixture.ready, realFixtureWebRevision, productionProductReferences)
	if ready.FileCount < 300 || ready.TotalBytes < 10_000_000 {
		t.Fatalf("artifact readiness did not stage the production bundle: files=%d bytes=%d", ready.FileCount, ready.TotalBytes)
	}
	if err := fixture.stopByEOF(); err != nil {
		t.Fatalf("stop the fixture by EOF: %v", err)
	}
	assertFixtureCleanupVerified(t, fixture.stderr.String())
	assertProtectedCredentialFilesAbsent(t, fixture.ready)
	assertNamedFixtureResourcesAbsent(t, runID)
}

// TestRealServerFixtureHistoricalWebArtifactShapeFailsStagingAudit keeps the
// audit boundary checkable without Docker: the emitted shape of the preserved
// negative-control web revision goes through the fixture's real staging and audit
// and has to be rejected by content. It says nothing about whether the pair can be
// attempted; TestRealServerFixtureAttemptsHistoricalRevisionPairAndFailsAtArtifactAudit
// covers that.
func TestRealServerFixtureHistoricalWebArtifactShapeFailsStagingAudit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const (
		historicalWebRevision = "09373cc2713d31e93664c38a4fd0335ea37a5f01"
		historicalFingerprint = "1a2b3c4d5e6f7a8b"
	)
	source := t.TempDir()
	writeFixtureArtifact(t, source, realFixtureReady{Fingerprint: historicalFingerprint}, historicalWebRevision, fixtureArtifactShape{historicalSourceMaps: true})

	buildDir := t.TempDir()
	secretDir := t.TempDir()
	if err := os.Chmod(secretDir, 0o700); err != nil { //nolint:gosec // The audit requires a private fixture secret directory.
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"a-password":     "fixture-a-secret-6f6e6c792d666f722d746869732d72756e",
		"b-password":     "fixture-b-secret-6f6e6c792d666f722d746869732d72756e",
		"authkey.hex":    "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff",
		"server-key.pem": "2b6e6f742d612d7265616c2d6b6579",
		"tls.key":        "746c732d6b65792d666f722d746869732d72756e",
	} {
		if err := os.WriteFile(filepath.Join(secretDir, name), []byte(value), 0o400); err != nil {
			t.Fatal(err)
		}
	}
	repositoryRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	command := fixtureCommand(ctx, "python3", filepath.Join("real_server_fixture", "artifact.py"), "stage",
		"--source", source,
		"--destination", filepath.Join(buildDir, "staged-artifact"),
		"--secret-dir", secretDir,
		"--build-dir", buildDir,
		"--repo-root", repositoryRoot,
		"--endpoint", "wss://teagramd.test/apiws",
		"--fingerprint", historicalFingerprint,
		"--web-revision", historicalWebRevision,
	)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	runErr := command.Run()
	var exitErr *osexec.ExitError
	if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("historical web artifact staging exit = %v, want exit 1; stdout=%q stderr=%q", runErr, stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), `"status":"passed"`) {
		t.Fatalf("historical web artifact passed the fixture audit: %q", stdout.String())
	}
	failure := strings.TrimSpace(stderr.String())
	if !strings.HasPrefix(failure, "artifact audit failed") {
		t.Fatalf("historical web artifact did not fail at the artifact audit: %q", failure)
	}
	for _, category := range []string{"officialMtprotoDynamicRoutes", "officialDcHosts", "officialDcIpRanges", "alternateWebSocketRoutes"} {
		if !strings.Contains(failure, category) {
			t.Errorf("artifact audit omitted %s: %q", category, failure)
		}
	}
	if !strings.Contains(failure, historicalWebSourceMapFile) {
		t.Errorf("artifact audit did not name the staged source map: %q", failure)
	}
	if strings.Contains(failure, "artifactDigest") {
		t.Errorf("historical artifact failed on its digest instead of its transport content: %q", failure)
	}
	if _, statErr := os.Stat(filepath.Join(buildDir, "staged-artifact")); !os.IsNotExist(statErr) {
		t.Errorf("rejected staging left a partial tree behind: %v", statErr)
	}
}

// TestRealServerFixtureAttemptsHistoricalRevisionPairAndFailsAtArtifactAudit runs
// the preserved negative-control pair end to end: the harness builds and starts
// that server revision, reaches readiness, and only then attaches the artifact
// that web revision's own producer emits for this run, with this run's endpoint
// and RSA public key. The pair's unsupported stage has to be the artifact audit,
// observed through the fixture itself rather than by calling the audit directly.
func TestRealServerFixtureAttemptsHistoricalRevisionPairAndFailsAtArtifactAudit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	runID := newRealFixtureRunID(t)
	fixture, err := startRealServerFixture(ctx, runID, realFixtureHistoricalServerRevision, realFixtureHistoricalWebRevision, nil)
	if err != nil {
		t.Fatalf("the harness could not attempt the immutable historical pair: %v", err)
	}
	artifact := buildFixtureWebArtifact(ctx, t, realFixtureHistoricalWebRevision, fixture.ready)
	if ready, attachErr := fixture.attachArtifact(artifact); attachErr == nil || ready != nil {
		t.Fatalf("fixture reported readiness for the historical web artifact: ready=%+v err=%v", ready, attachErr)
	}
	stderr := fixture.stderr.String()
	if strings.Contains(stderr, "artifact-ready") {
		t.Fatalf("historical web artifact reached readiness: %q", stderr)
	}
	if !strings.Contains(stderr, "artifact audit failed") {
		t.Fatalf("historical pair did not fail at the artifact audit: %q", stderr)
	}
	for _, category := range []string{"officialMtprotoDynamicRoutes", "officialDcHosts", "officialDcIpRanges", "alternateWebSocketRoutes"} {
		if !strings.Contains(stderr, category) {
			t.Errorf("historical pair audit failure omitted %s: %q", category, stderr)
		}
	}
	if !strings.Contains(stderr, realFixtureHistoricalWebWorkerSourceMapPrefix) || !strings.Contains(stderr, ".js.map") {
		t.Errorf("historical pair audit failure did not name a worker source map: %q", stderr)
	}
	if strings.Contains(stderr, "auth-check") || strings.Contains(stderr, "auth_check") {
		t.Errorf("historical pair failed as a login result instead of at the artifact audit: %q", stderr)
	}
	assertFixtureCleanupVerified(t, stderr)
	assertNamedFixtureResourcesAbsent(t, runID)
}

func TestRealServerFixtureCancellationDuringAttachmentCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	runID := newRealFixtureRunID(t)
	fixture, err := startRealServerFixture(ctx, runID, currentServerRevision(t), realFixtureWebRevision, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !fixture.stopped {
			if err := fixture.stopBySignal(); err != nil {
				t.Errorf("stop fixture during test cleanup: %v", err)
			}
		}
	})
	validateRealFixtureReady(t, fixture, runID, currentServerRevision(t), realFixtureWebRevision)
	if err := fixture.stopBySignal(); err != nil {
		t.Fatalf("cancel fixture while it waits for artifact attachment: %v", err)
	}
	assertFixtureCleanupVerified(t, fixture.stderr.String())
	assertNamedFixtureResourcesAbsent(t, runID)
}

func TestRealServerFixtureStartupFailureCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	serverRevision := currentServerRevision(t)
	runID := newRealFixtureRunID(t)
	command := fixtureCommand(ctx, "bash", filepath.Join("real_server_fixture", "run.sh"),
		"--server-revision", serverRevision,
		"--web-revision", realFixtureWebRevision,
		"--run-id", runID,
	)
	command.Env = append(os.Environ(), "TEAGRAM_FIXTURE_TEST_FAIL_AFTER=server-ready")
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	if err == nil {
		t.Fatal("injected startup failure returned success")
	}
	var exitErr *osexec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
		t.Fatalf("injected startup failure = %v, want exit 42; stderr=%q", err, stderr.String())
	}
	assertServerReadyRecord(t, stdout.Bytes())
	if strings.Contains(stdout.String(), "artifact-ready") {
		t.Fatalf("failed fixture advertised artifact readiness: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "injected startup failure after server-ready") {
		t.Fatalf("failure diagnostic = %q", stderr.String())
	}
	assertFixtureCleanupVerified(t, stderr.String())
	assertNamedFixtureResourcesAbsent(t, runID)
}

func TestRealServerFixtureReadinessTimeoutCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	runID := newRealFixtureRunID(t)
	command := fixtureCommand(ctx, "bash", filepath.Join("real_server_fixture", "run.sh"),
		"--server-revision", currentServerRevision(t),
		"--web-revision", realFixtureWebRevision,
		"--run-id", runID,
	)
	command.Env = append(os.Environ(), "TEAGRAM_FIXTURE_TEST_READINESS_TIMEOUT=1")
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	var exitErr *osexec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("injected readiness timeout exit = %v, want exit 1; stderr=%q", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "teagramd readiness timeout") {
		t.Fatalf("readiness timeout diagnostic = %q", stderr.String())
	}
	assertFixtureCleanupVerified(t, stderr.String())
	if stdout.Len() != 0 {
		t.Fatalf("unready fixture wrote readiness output %q", stdout.String())
	}
	assertNamedFixtureResourcesAbsent(t, runID)
}

func TestRealServerFixtureCleanupFailureIsNonzero(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	runID := newRealFixtureRunID(t)
	command := fixtureCommand(ctx, "bash", filepath.Join("real_server_fixture", "run.sh"),
		"--server-revision", currentServerRevision(t),
		"--web-revision", realFixtureWebRevision,
		"--run-id", runID,
	)
	command.Env = append(os.Environ(), "TEAGRAM_FIXTURE_TEST_FAIL_AFTER=server-ready", "TEAGRAM_FIXTURE_TEST_CLEANUP_FAILURE=1")
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	var exitErr *osexec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("injected cleanup failure exit = %v, want exit 1; stderr=%q", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "injected cleanup failure") || !strings.Contains(stderr.String(), "cleanup=failed") {
		t.Fatalf("cleanup failure diagnostic = %q", stderr.String())
	}
	for _, diagnostic := range []string{"cleanup left owned volume", "cleanup could not record volume mounts", "cleanup could not verify volume"} {
		if strings.Contains(stderr.String(), diagnostic) {
			t.Fatalf("owned container volume cleanup failed: %q", stderr.String())
		}
	}
	assertServerReadyRecord(t, stdout.Bytes())
	if strings.Contains(stdout.String(), "artifact-ready") {
		t.Fatalf("fixture with a cleanup failure advertised artifact readiness %q", stdout.String())
	}
	assertNamedFixtureResourcesAbsent(t, runID)
}

func TestRealServerFixtureRejectsTargetKeyMismatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	runID := newRealFixtureRunID(t)
	command := fixtureCommand(ctx, "bash", filepath.Join("real_server_fixture", "run.sh"),
		"--server-revision", currentServerRevision(t),
		"--web-revision", realFixtureWebRevision,
		"--run-id", runID,
	)
	command.Env = append(os.Environ(), "TEAGRAM_FIXTURE_TEST_MISMATCH_TARGET=1")
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	var exitErr *osexec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("target key mismatch exit = %v, want exit 1; stderr=%q", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), `"code":"target_manifest_mismatch"`) {
		t.Fatalf("target key mismatch diagnostic = %q", stderr.String())
	}
	assertFixtureCleanupVerified(t, stderr.String())
	if stdout.Len() != 0 {
		t.Fatalf("mismatched fixture wrote readiness output %q", stdout.String())
	}
	assertNamedFixtureResourcesAbsent(t, runID)
}

type realFixtureEvidence struct {
	HTTPStatus                  int                     `json:"httpStatus"`
	WSSUpgradeStatus            int                     `json:"wssUpgradeStatus"`
	AllowedWSSObserved          int                     `json:"allowedWssObserved"`
	WorkerProbes                map[string]fixtureProbe `json:"workerProbes"`
	ObserverControlledAttempts  map[string]int          `json:"observerControlledAttempts"`
	DirectTCP                   fixtureProbe            `json:"directTCP"`
	UnexpectedAttempts          int                     `json:"unexpectedAttempts"`
	UnexpectedDetectionVerified bool                    `json:"unexpectedDetectionVerified"`
}

type fixtureProbe struct {
	Attempted int `json:"attempted"`
	Blocked   int `json:"blocked"`
}

type realFixtureSecurity struct {
	RegistrationClosed  bool `json:"registrationClosed"`
	LoginCodeLogging    bool `json:"loginCodeLogging"`
	ElectionClosed      bool `json:"electionClosed"`
	AdministratorIsNull bool `json:"administratorIsNull"`
	OrdinaryUsers       int  `json:"ordinaryUsers"`
	UsernameAccounts    int  `json:"usernameAccounts"`
	PasswordVerifiers   int  `json:"passwordVerifiers"`
	InitialAuthKeys     int  `json:"initialAuthKeys"`
	InitialMessages     int  `json:"initialMessages"`
	FinalAuthKeys       int  `json:"finalAuthKeys"`
}

type realFixtureReady struct {
	Event           string                  `json:"event"`
	Status          string                  `json:"status"`
	RunID           string                  `json:"runId"`
	Mode            string                  `json:"mode"`
	HarnessRevision string                  `json:"harnessRevision"`
	ServerRevision  string                  `json:"serverRevision"`
	WebRevision     string                  `json:"webRevision"`
	EvidenceClass   string                  `json:"evidenceClass"`
	Endpoint        string                  `json:"endpoint"`
	WSSEndpoint     string                  `json:"wssEndpoint"`
	PublicKeyPEM    string                  `json:"mtprotoPublicKeyPEM"`
	PublicKeySHA256 string                  `json:"publicKeySHA256"`
	Fingerprint     string                  `json:"fingerprint"`
	LeafSPKI        string                  `json:"leafSPKI"`
	Credentials     []realFixtureCredential `json:"credentials"`
	Security        realFixtureSecurity     `json:"security"`
	Evidence        realFixtureEvidence     `json:"evidence"`
}

type realFixtureCredential struct {
	Username     string `json:"username"`
	PasswordFile string `json:"passwordFile"`
}

type realFixtureArtifactBrowserEvidence struct {
	Status                          string         `json:"status"`
	EntrySHA256                     string         `json:"entrySHA256"`
	ManifestSHA256                  string         `json:"manifestSHA256"`
	EntryResponseStatus             int            `json:"entryResponseStatus"`
	ManifestResponseStatus          int            `json:"manifestResponseStatus"`
	ArtifactResponses               int            `json:"artifactResponses"`
	ArtifactResponsesWithPrivateCSP int            `json:"artifactResponsesWithPrivateCSP"`
	WorkerTargets                   map[string]int `json:"workerTargets"`
	UnexpectedAttempts              int            `json:"unexpectedAttempts"`
	ObserverErrors                  int            `json:"observerErrors"`
}

type realFixtureArtifactProductReference struct {
	File      string `json:"file"`
	Reference string `json:"reference"`
}

type realFixtureArtifactReady struct {
	Event                  string                                `json:"event"`
	Status                 string                                `json:"status"`
	RunID                  string                                `json:"runId"`
	HarnessRevision        string                                `json:"harnessRevision"`
	ServerRevision         string                                `json:"serverRevision"`
	WebRevision            string                                `json:"webRevision"`
	Endpoint               string                                `json:"endpoint"`
	WSSEndpoint            string                                `json:"wssEndpoint"`
	Fingerprint            string                                `json:"fingerprint"`
	ArtifactDigest         string                                `json:"artifactDigest"`
	ManifestArtifactDigest string                                `json:"manifestArtifactDigest"`
	FrozenArtifactDigest   string                                `json:"frozenArtifactDigest"`
	LegDigestBefore        string                                `json:"legDigestBefore"`
	ManifestSHA256         string                                `json:"manifestSHA256"`
	IndexSHA256            string                                `json:"indexSHA256"`
	FileCount              int                                   `json:"fileCount"`
	TotalBytes             int64                                 `json:"totalBytes"`
	AuditChecks            map[string]bool                       `json:"auditChecks"`
	ProductReferences      []realFixtureArtifactProductReference `json:"productReferences"`
	ProductReferenceCount  int                                   `json:"productReferenceCount"`
	Browser                realFixtureArtifactBrowserEvidence    `json:"browser"`
}

type realFixtureArtifactEnded struct {
	Event           string                      `json:"event"`
	Status          string                      `json:"status"`
	Identity        mtproto.RPCProgressIdentity `json:"identity"`
	LegDigestBefore string                      `json:"legDigestBefore"`
	LegDigestAfter  string                      `json:"legDigestAfter"`
}

type realFixtureProcess struct {
	cmd                             *osexec.Cmd
	stdin                           io.WriteCloser
	stdout                          *bufio.Reader
	ready                           realFixtureReady
	readyLine                       string
	artifactReadyLine               string
	stderr                          *synchronizedBuffer
	stopped                         bool
	authProgressEnabled             bool
	authControlsEnabled             bool
	authProgressOutput              string
	authProgressResult              *fixtureAuthProgressResult
	authProgressIdentity            *mtproto.RPCProgressIdentity
	authProgressPrebaselineControls bool
	authProgressBaselineCaptured    bool
	authProgressPairPending         bool
	authProgressTeardownFailed      bool
	authProgressCancelled           bool
	authProgressArtifactFailed      bool
	artifactIntegrityVerified       bool
	teardownVerified                bool
	authControls                    *fixtureAuthControlRecord
	artifactReady                   *realFixtureArtifactReady
}

type realFixtureStartOptions struct {
	authProgress        bool
	authControls        bool
	prebaselineControls bool
	authProgressOutput  string
	pairKeyInput        string
	pairKeyOutput       string
}

type synchronizedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *synchronizedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(data)
}

func (b *synchronizedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func startRealServerFixture(ctx context.Context, runID, serverRevision, webRevision string, extraEnv []string) (*realFixtureProcess, error) {
	return startRealServerFixtureWithOptions(ctx, runID, serverRevision, webRevision, extraEnv, realFixtureStartOptions{})
}

func startRealServerFixtureWithOptions(ctx context.Context, runID, serverRevision, webRevision string, extraEnv []string, options realFixtureStartOptions) (*realFixtureProcess, error) {
	args := []string{
		"--server-revision", serverRevision,
		"--web-revision", webRevision,
		"--run-id", runID,
	}
	if options.authProgress {
		args = append(args, "--auth-progress", "--auth-progress-output", options.authProgressOutput)
	} else if options.authControls {
		args = append(args, "--auth-controls")
	}
	if options.prebaselineControls {
		args = append(args, "--auth-progress-prebaseline-controls")
	}
	if options.pairKeyInput != "" {
		args = append(args, "--pair-key-input", options.pairKeyInput)
	}
	if options.pairKeyOutput != "" {
		args = append(args, "--pair-key-output", options.pairKeyOutput)
	}
	fixtureArgs := append([]string{filepath.Join("real_server_fixture", "run.sh")}, args...)
	command := fixtureCommand(ctx, "bash", fixtureArgs...)
	command.Env = append(os.Environ(), extraEnv...)
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("fixture stdout pipe: %w", err)
	}
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("fixture stdin pipe: %w", err)
	}
	stderr := &synchronizedBuffer{}
	command.Stderr = stderr
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("start real-server fixture: %w", err)
	}
	reader := bufio.NewReader(stdout)
	line, err := reader.ReadString('\n')
	if err != nil {
		closeErr := stdin.Close()
		waitErr := command.Wait()
		return nil, fmt.Errorf("fixture did not report readiness (stderr=%q): %w", stderr.String(), errors.Join(err, closeErr, waitErr))
	}
	var ready realFixtureReady
	if err := json.Unmarshal([]byte(line), &ready); err != nil {
		closeErr := stdin.Close()
		waitErr := command.Wait()
		return nil, fmt.Errorf("decode fixture readiness: %w", errors.Join(err, closeErr, waitErr))
	}
	fixture := &realFixtureProcess{
		cmd:                             command,
		stdin:                           stdin,
		stdout:                          reader,
		ready:                           ready,
		readyLine:                       line,
		stderr:                          stderr,
		authProgressEnabled:             options.authProgress,
		authControlsEnabled:             options.authControls || options.authProgress,
		authProgressPrebaselineControls: options.prebaselineControls,
		authProgressOutput:              options.authProgressOutput,
	}
	return fixture, nil
}

func (f *realFixtureProcess) attachArtifact(path string) (*realFixtureArtifactReady, error) {
	if f.stopped {
		return nil, errors.New("fixture process is already stopped")
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New("test artifact path must be absolute")
	}
	if _, err := io.WriteString(f.stdin, "attach "+path+"\n"); err != nil {
		return nil, fmt.Errorf("write fixture attachment command: %w", err)
	}
	if f.authProgressEnabled || f.authProgressPrebaselineControls {
		line, err := f.stdout.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("fixture did not report artifact identity binding (stderr=%q): %w", f.stderr.String(), err)
		}
		var bindingHeader struct {
			Event string `json:"event"`
		}
		if json.Unmarshal([]byte(line), &bindingHeader) == nil && bindingHeader.Event != "artifact-binding" {
			return nil, errors.New("fixture artifact identity binding was missing or late")
		}
		binding, err := decodeFixtureAuthProgressBinding([]byte(line))
		if err != nil {
			f.authProgressArtifactFailed = true
			return nil, fmt.Errorf("decode fixture artifact identity binding: %w", err)
		}
		identity := binding.Identity
		if binding.Event != "artifact-binding" || binding.Status != "ready" ||
			identity.RunID != f.ready.RunID || identity.SourceRefs.RunnerRevision != fixtureAuthProgressRunnerRevision ||
			identity.SourceRefs.ArtifactSourceRevision != f.ready.WebRevision || identity.SourceRefs.HarnessRevision != f.ready.HarnessRevision ||
			identity.SourceRefs.ServerRevision != f.ready.ServerRevision || identity.Validate() != nil ||
			identity.SourceRefs.ArtifactDigest == fixtureAuthProgressHistoricalDigest {
			f.authProgressArtifactFailed = true
			return nil, errors.New("fixture artifact identity binding does not match the audited run")
		}
		if err := f.bindAuthProgressIdentity(identity); err != nil {
			f.authProgressArtifactFailed = true
			return nil, err
		}
		if _, err := io.WriteString(f.stdin, "bind\n"); err != nil {
			return nil, fmt.Errorf("acknowledge fixture artifact identity binding: %w", err)
		}
	}
	if f.authProgressPrebaselineControls {
		line, err := f.stdout.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("fixture did not report prebaseline auth controls: %w", err)
		}
		control, err := decodeFixtureAuthControls([]byte(line))
		if err != nil {
			return nil, fmt.Errorf("decode prebaseline fixture auth controls: %w", err)
		}
		if f.authProgressIdentity == nil || control.Identity != *f.authProgressIdentity {
			if f.authProgressEnabled {
				f.authProgressArtifactFailed = true
			}
			return nil, errors.New("prebaseline auth controls differ from the bound artifact identity")
		}
		f.authControls = &control
	}
	line, err := f.stdout.ReadString('\n')
	if err != nil {
		closeErr := f.stdin.Close()
		waitErr := f.cmd.Wait()
		f.stopped = true
		return nil, fmt.Errorf("fixture did not report artifact readiness (stderr=%q): %w", f.stderr.String(), errors.Join(err, closeErr, waitErr))
	}
	var ready realFixtureArtifactReady
	if err := json.Unmarshal([]byte(line), &ready); err != nil {
		closeErr := f.stdin.Close()
		waitErr := f.cmd.Wait()
		f.stopped = true
		return nil, fmt.Errorf("decode fixture artifact readiness: %w", errors.Join(err, closeErr, waitErr))
	}
	if ready.Event != "artifact-ready" || ready.Status != "ready" {
		if f.authProgressEnabled {
			f.authProgressArtifactFailed = true
		}
		return nil, fmt.Errorf("fixture artifact readiness record is invalid: event=%q status=%q", ready.Event, ready.Status)
	}
	identity := fixtureAuthProgressIdentity(f.ready, ready.ArtifactDigest)
	if identity.Validate() != nil || identity.SourceRefs.ArtifactDigest == fixtureAuthProgressHistoricalDigest ||
		!regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(ready.ManifestArtifactDigest) ||
		!regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(ready.FrozenArtifactDigest) ||
		ready.ArtifactDigest != ready.FrozenArtifactDigest || ready.LegDigestBefore != ready.FrozenArtifactDigest ||
		ready.RunID != identity.RunID || ready.HarnessRevision != identity.SourceRefs.HarnessRevision ||
		ready.ServerRevision != identity.SourceRefs.ServerRevision || ready.WebRevision != identity.SourceRefs.ArtifactSourceRevision {
		if f.authProgressEnabled {
			f.authProgressArtifactFailed = true
		}
		return nil, errors.New("fixture artifact readiness identity is invalid")
	}
	if f.authProgressIdentity != nil && *f.authProgressIdentity != identity {
		if f.authProgressEnabled {
			f.authProgressArtifactFailed = true
		}
		return nil, errors.New("artifact-ready identity differs from the pre-baseline binding")
	}
	if f.authProgressIdentity == nil {
		if err := f.bindAuthProgressIdentity(identity); err != nil {
			return nil, err
		}
	}
	f.authProgressBaselineCaptured = true
	f.artifactReadyLine = line
	f.artifactReady = &ready
	return &ready, nil
}

func (f *realFixtureProcess) readAuthControls() (*fixtureAuthControlRecord, error) {
	if !f.authControlsEnabled {
		return nil, errors.New("fixture auth controls were not enabled")
	}
	if f.authControls != nil {
		return f.authControls, nil
	}
	line, err := f.stdout.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("fixture did not report auth controls: %w", err)
	}
	control, err := decodeFixtureAuthControls([]byte(line))
	if err != nil {
		return nil, fmt.Errorf("decode fixture auth controls: %w", err)
	}
	if f.authProgressIdentity != nil && control.Identity != *f.authProgressIdentity {
		if f.authProgressEnabled {
			f.authProgressArtifactFailed = true
		}
		return nil, errors.New("fixture auth controls identity differs from the bound artifact")
	}
	f.authControls = &control
	return f.authControls, nil
}

func (f *realFixtureProcess) stopByEOF() error {
	if f.stopped {
		return nil
	}
	if err := f.stdin.Close(); err != nil {
		return fmt.Errorf("close fixture control stream: %w", err)
	}
	var legErr error
	if f.authControlsEnabled && f.artifactReady != nil {
		line, readErr := f.stdout.ReadString('\n')
		if readErr != nil {
			legErr = fmt.Errorf("fixture did not report post-leg artifact digest: %w", readErr)
		} else if ended, decodeErr := decodeFixtureArtifactLegEnded([]byte(line)); decodeErr != nil {
			legErr = fmt.Errorf("decode post-leg artifact digest: %w", decodeErr)
		} else {
			if f.authProgressIdentity == nil {
				legErr = errors.New("fixture artifact identity is missing at leg end")
			} else if legErr = validateFixtureArtifactLegEnded(*f.artifactReady, ended, *f.authProgressIdentity); legErr == nil {
				f.artifactIntegrityVerified = true
			}
		}
		if legErr != nil {
			f.authProgressArtifactFailed = true
		}
	}
	err := f.cmd.Wait()
	f.stopped = true
	f.teardownVerified = err == nil && strings.Contains(f.stderr.String(), "cleanup=verified")
	if f.authProgressEnabled {
		f.authProgressTeardownFailed = !f.teardownVerified
		if !f.authProgressPairPending {
			f.finishAuthProgress(false, f.authProgressTeardownFailed)
		}
	}
	if err != nil {
		return fmt.Errorf("fixture cleanup failed: %w: %s", err, f.stderr.String())
	}
	if legErr != nil {
		return legErr
	}
	return nil
}

func (f *realFixtureProcess) stopBySignal() error {
	if f.stopped {
		return nil
	}
	if err := f.cmd.Cancel(); err != nil {
		return fmt.Errorf("signal fixture cleanup: %w", err)
	}
	err := f.cmd.Wait()
	f.stopped = true
	var exitErr *osexec.ExitError
	completed := errors.As(err, &exitErr) && exitErr.ExitCode() == 143
	f.teardownVerified = completed && strings.Contains(f.stderr.String(), "cleanup=verified")
	if f.authProgressEnabled {
		f.authProgressCancelled = true
		f.authProgressTeardownFailed = !completed || !strings.Contains(f.stderr.String(), "cleanup=verified")
		if !f.authProgressPairPending {
			f.finishAuthProgress(true, f.authProgressTeardownFailed)
		}
	}
	if !completed {
		return fmt.Errorf("fixture cancellation exit = %w, want 143: %s", err, f.stderr.String())
	}
	return nil
}

func (f *realFixtureProcess) finishAuthProgress(cancelled, teardownFailed bool) {
	data, err := os.ReadFile(f.authProgressOutput)
	if err != nil {
		data = nil
	}
	result := consumeFixtureAuthProgressWithArtifactState(data, f.authProgressIdentity, cancelled, f.authProgressArtifactFailed, teardownFailed)
	f.authProgressResult = &result
}

func (f *realFixtureProcess) bindAuthProgressIdentity(identity mtproto.RPCProgressIdentity) error {
	if f.authProgressIdentity != nil || f.authProgressBaselineCaptured || identity.Validate() != nil ||
		identity.SourceRefs.ArtifactDigest == fixtureAuthProgressHistoricalDigest {
		return errors.New("fixture artifact identity cannot be bound in this state")
	}
	bound := identity
	f.authProgressIdentity = &bound
	return nil
}

func fixtureAuthProgressPairCleanupFailed(tagged, untagged *realFixtureProcess, sharedKeyRemoved bool) bool {
	if tagged == nil || untagged == nil {
		return true
	}
	return !sharedKeyRemoved || !tagged.stopped || !untagged.stopped || !tagged.teardownVerified || !untagged.teardownVerified ||
		!tagged.artifactIntegrityVerified || !untagged.artifactIntegrityVerified || tagged.artifactReady == nil || untagged.artifactReady == nil ||
		tagged.artifactReady.ArtifactDigest != untagged.artifactReady.ArtifactDigest ||
		tagged.artifactReady.ManifestArtifactDigest != untagged.artifactReady.ManifestArtifactDigest ||
		tagged.artifactReady.FrozenArtifactDigest != untagged.artifactReady.FrozenArtifactDigest || tagged.ready.Fingerprint != untagged.ready.Fingerprint
}

func (f *realFixtureProcess) finishAuthProgressPair(untagged *realFixtureProcess, sharedKeyRemoved bool) {
	f.authProgressPairPending = false
	teardownFailed := fixtureAuthProgressPairCleanupFailed(f, untagged, sharedKeyRemoved)
	f.finishAuthProgress(f.authProgressCancelled, teardownFailed)
}

func currentServerRevision(t *testing.T) string {
	t.Helper()
	output, err := fixtureCommand(context.Background(), "git", "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("read server revision: %v", err)
	}
	return strings.TrimSpace(string(output))
}

func newRealFixtureRunID(t *testing.T) string {
	t.Helper()
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		t.Fatalf("generate fixture identity: %v", err)
	}
	return hex.EncodeToString(random)
}

func validateRealFixtureReady(t *testing.T, fixture *realFixtureProcess, runID, serverRevision, webRevision string) {
	t.Helper()
	assertServerReadyRecord(t, []byte(fixture.readyLine))
	ready := fixture.ready
	if ready.Event != "server-ready" || ready.Status != "ready" || ready.RunID != runID || ready.ServerRevision != serverRevision || ready.WebRevision != webRevision {
		t.Fatalf("fixture readiness metadata does not match immutable inputs: event=%q status=%q run=%q server=%q web=%q", ready.Event, ready.Status, ready.RunID, ready.ServerRevision, ready.WebRevision)
	}
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(ready.HarnessRevision) {
		t.Fatalf("fixture harness revision is not a full SHA: %q", ready.HarnessRevision)
	}
	if ready.Mode != "private" {
		t.Fatalf("fixture target mode = %q, want private", ready.Mode)
	}
	if ready.EvidenceClass != "production-teagramd" {
		t.Fatalf("fixture evidence class = %q, want production-teagramd", ready.EvidenceClass)
	}
	if ready.Endpoint != "https://teagramd.test" || ready.WSSEndpoint != "wss://teagramd.test/apiws" {
		t.Fatalf("fixture endpoints = %q / %q, want fixed synthetic origin", ready.Endpoint, ready.WSSEndpoint)
	}
	spki, err := base64.StdEncoding.DecodeString(ready.LeafSPKI)
	if err != nil || len(spki) != sha256.Size {
		t.Fatalf("TLS leaf SPKI is not a SHA-256 pin: length=%d err=%v", len(spki), err)
	}
	if len(ready.Credentials) != 2 || ready.Credentials[0].Username == ready.Credentials[1].Username {
		t.Fatalf("fixture credentials do not contain two distinct users: %+v", ready.Credentials)
	}
	secretDirectory := filepath.Dir(ready.Credentials[0].PasswordFile)
	if !filepath.IsAbs(secretDirectory) || filepath.Dir(ready.Credentials[1].PasswordFile) != secretDirectory {
		t.Fatalf("protected credentials do not share an absolute fixture secret directory: %+v", ready.Credentials)
	}
	secretDirectoryInfo, err := os.Lstat(secretDirectory)
	if err != nil {
		t.Fatalf("inspect fixture secret directory: %v", err)
	}
	if !secretDirectoryInfo.IsDir() || secretDirectoryInfo.Mode().Perm() != 0o700 {
		t.Fatalf("fixture secret directory permissions = %v, want directory mode 700", secretDirectoryInfo.Mode())
	}
	for index, credential := range ready.Credentials {
		name := []string{"a-password", "b-password"}[index]
		if credential.Username != fixtureUsername(runID, index) || filepath.Base(credential.PasswordFile) != name {
			t.Fatalf("fixture credential reference %d is not bound to this run: %+v", index, credential)
		}
		info, err := os.Lstat(credential.PasswordFile)
		if err != nil {
			t.Fatalf("protected credential reference is unavailable: %v", err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0o400 {
			t.Fatalf("password file permissions = %v, want regular file mode 400", info.Mode())
		}
		password, err := os.ReadFile(credential.PasswordFile)
		if err != nil {
			t.Fatalf("read protected credential reference: %v", err)
		}
		if len(password) == 0 || bytes.Contains([]byte(fixture.readyLine), password) {
			t.Fatalf("readiness exposed an empty or inline password for %q", credential.Username)
		}
	}
	tlsCertificatePEM, err := os.ReadFile(filepath.Join(secretDirectory, "tls.crt"))
	if err != nil {
		t.Fatalf("read fixture TLS leaf certificate: %v", err)
	}
	tlsCertificateBlock, _ := pem.Decode(tlsCertificatePEM)
	if tlsCertificateBlock == nil {
		t.Fatal("fixture TLS leaf certificate is not PEM")
	}
	tlsCertificate, err := x509.ParseCertificate(tlsCertificateBlock.Bytes)
	if err != nil {
		t.Fatalf("parse fixture TLS leaf certificate: %v", err)
	}
	if err := tlsCertificate.VerifyHostname("teagramd.test"); err != nil {
		t.Fatalf("fixture TLS certificate hostname: %v", err)
	}
	leafSPKI := sha256.Sum256(tlsCertificate.RawSubjectPublicKeyInfo)
	if !bytes.Equal(spki, leafSPKI[:]) {
		t.Fatal("returned TLS SPKI does not match the fixture leaf certificate")
	}
	if ready.Fingerprint == "fbb62871f07fae2a" || !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(ready.Fingerprint) {
		t.Fatalf("fixture fingerprint is invalid or matches the production identity: %q", ready.Fingerprint)
	}
	block, rest := pemDecode([]byte(ready.PublicKeyPEM))
	if block == nil || len(strings.TrimSpace(string(rest))) != 0 {
		t.Fatal("fixture did not return a single PEM public key")
	}
	publicKey, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		t.Fatalf("parse fixture public key: %v", err)
	}
	rsaPublicKey, ok := publicKey.(*rsa.PublicKey)
	if !ok || rsaPublicKey.N.BitLen() != 2048 || rsaPublicKey.E != 65537 {
		t.Fatalf("fixture public key = %T, want RSA-2048/65537", publicKey)
	}
	fingerprint := rsakey.Fingerprint(rsaPublicKey)
	//nolint:gosec // Preserve the MTProto fingerprint's full 64-bit wire representation.
	if got := fmt.Sprintf("%016x", uint64(fingerprint)); got != ready.Fingerprint {
		t.Fatalf("fixture public key fingerprint = %q, descriptor says %q", got, ready.Fingerprint)
	}
	publicKeyHash := sha256.Sum256([]byte(ready.PublicKeyPEM))
	if got := hex.EncodeToString(publicKeyHash[:]); got != ready.PublicKeySHA256 {
		t.Fatalf("inline public key SHA-256 = %q, descriptor says %q", got, ready.PublicKeySHA256)
	}
	if fixtureUsername(runID, 0) == fixtureUsername(runID, 1) {
		t.Fatal("fixture synthetic usernames are not distinct")
	}
	if !ready.Security.RegistrationClosed || ready.Security.LoginCodeLogging || !ready.Security.ElectionClosed || !ready.Security.AdministratorIsNull || ready.Security.OrdinaryUsers != 2 || ready.Security.UsernameAccounts != 2 || ready.Security.PasswordVerifiers != 2 || ready.Security.InitialAuthKeys != 0 || ready.Security.InitialMessages != 0 || ready.Security.FinalAuthKeys != 2 {
		t.Fatalf("fixture security state did not hold before and after authentication: %+v", ready.Security)
	}
	if ready.Evidence.HTTPStatus != 200 || ready.Evidence.WSSUpgradeStatus != 101 || ready.Evidence.AllowedWSSObserved != 1 {
		t.Fatalf("fixture HTTPS/WSS evidence = %+v", ready.Evidence)
	}
	for _, contextName := range []string{"page", "shared_worker", "service_worker"} {
		probe, ok := ready.Evidence.WorkerProbes[contextName]
		if !ok || probe.Attempted != 8 || probe.Blocked != 8 || ready.Evidence.ObserverControlledAttempts[contextName] != 8 {
			t.Fatalf("%s egress probe was skipped, unblocked, or unobserved: probe=%+v evidence=%+v", contextName, probe, ready.Evidence.ObserverControlledAttempts)
		}
	}
	if ready.Evidence.DirectTCP.Attempted != 5 || ready.Evidence.DirectTCP.Blocked != 5 || ready.Evidence.UnexpectedAttempts != 0 || !ready.Evidence.UnexpectedDetectionVerified {
		t.Fatalf("fixture egress boundary evidence = %+v", ready.Evidence)
	}
}

func validateRealFixtureArtifactReady(t *testing.T, ready *realFixtureArtifactReady, serverReady realFixtureReady, webRevision string, requiredReferences []string) {
	t.Helper()
	if ready.Event != "artifact-ready" || ready.Status != "ready" || ready.RunID != serverReady.RunID ||
		ready.HarnessRevision != serverReady.HarnessRevision || ready.ServerRevision != serverReady.ServerRevision ||
		ready.WebRevision != webRevision || ready.Endpoint != serverReady.Endpoint || ready.WSSEndpoint != serverReady.WSSEndpoint ||
		ready.Fingerprint != serverReady.Fingerprint {
		t.Fatalf("artifact readiness did not match the server-ready inputs: %+v", ready)
	}
	if !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(ready.ArtifactDigest) ||
		!regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(ready.ManifestArtifactDigest) ||
		!regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(ready.FrozenArtifactDigest) ||
		ready.ArtifactDigest != ready.FrozenArtifactDigest || ready.LegDigestBefore != ready.FrozenArtifactDigest {
		t.Fatalf("artifact digest is invalid: %q", ready.ArtifactDigest)
	}
	expectedAuditChecks := []string{
		"manifestMode", "manifestEndpoint", "manifestFingerprint", "manifestSourceCommit", "artifactDigest",
		"privateCSP", "privateTargetInBundle", "safeFileTypesAndPermissions", "routeCollisions",
	}
	if len(ready.AuditChecks) != len(expectedAuditChecks) {
		t.Fatalf("artifact readiness audit checks = %d, want exactly %d: %+v", len(ready.AuditChecks), len(expectedAuditChecks), ready.AuditChecks)
	}
	for _, name := range expectedAuditChecks {
		passed, exists := ready.AuditChecks[name]
		if !exists {
			t.Errorf("fixture-owned artifact audit omitted %q", name)
			continue
		}
		if !passed {
			t.Errorf("fixture-owned artifact audit %q failed", name)
		}
	}
	for name := range ready.AuditChecks {
		if !slices.Contains(expectedAuditChecks, name) {
			t.Errorf("fixture-owned artifact audit returned unexpected check %q", name)
		}
	}
	if ready.Browser.Status != "passed" || ready.Browser.EntrySHA256 != ready.IndexSHA256 ||
		ready.Browser.ManifestSHA256 != ready.ManifestSHA256 || ready.Browser.EntryResponseStatus != 200 ||
		ready.Browser.ManifestResponseStatus != 200 || ready.Browser.ArtifactResponses == 0 ||
		ready.Browser.ArtifactResponsesWithPrivateCSP != ready.Browser.ArtifactResponses ||
		ready.Browser.UnexpectedAttempts != 0 || ready.Browser.ObserverErrors != 0 {
		t.Fatalf("fresh production artifact browser evidence is incomplete: %+v", ready.Browser)
	}
	if ready.Browser.WorkerTargets["shared_worker"] == 0 || ready.Browser.WorkerTargets["service_worker"] == 0 {
		t.Fatalf("artifact worker targets were not independently observed: %+v", ready.Browser.WorkerTargets)
	}
	recorded := make(map[string]string, len(ready.ProductReferences))
	for _, reference := range ready.ProductReferences {
		if reference.File == "" || reference.Reference == "" {
			t.Fatalf("product reference evidence is missing its staged location: %+v", reference)
		}
		recorded[reference.Reference] = reference.File
	}
	for _, reference := range requiredReferences {
		if _, ok := recorded[reference]; !ok {
			t.Fatalf("audit evidence omitted the permitted product reference %q: %+v", reference, ready.ProductReferences)
		}
	}
	if ready.ProductReferenceCount < len(requiredReferences) {
		t.Fatalf("product reference count = %d, want at least %d", ready.ProductReferenceCount, len(requiredReferences))
	}
}

func assertServerReadyRecord(t *testing.T, output []byte) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	if len(lines) != 1 || lines[0] == "" {
		t.Fatalf("fixture did not emit exactly one server-ready record: %q", output)
	}
	var record map[string]json.RawMessage
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatalf("decode server-ready record: %v", err)
	}
	var event, status string
	if err := json.Unmarshal(record["event"], &event); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(record["status"], &status); err != nil {
		t.Fatal(err)
	}
	if event != "server-ready" || status != "ready" {
		t.Fatalf("readiness record event/status = %q/%q", event, status)
	}
	allowed := map[string]struct{}{
		"event": {}, "status": {}, "runId": {}, "harnessRevision": {}, "serverRevision": {}, "webRevision": {},
		"evidenceClass": {}, "endpoint": {}, "wssEndpoint": {}, "mode": {}, "mtprotoPublicKeyPEM": {},
		"publicKeySHA256": {}, "fingerprint": {}, "leafSPKI": {}, "credentials": {}, "security": {}, "evidence": {},
	}
	for name := range allowed {
		if _, exists := record[name]; !exists {
			t.Fatalf("server-ready omitted required field %q", name)
		}
	}
	for name := range record {
		if _, exists := allowed[name]; !exists {
			t.Fatalf("server-ready exposed an unapproved field %q", name)
		}
	}
	if bytes.Contains(output, []byte("PRIVATE KEY")) {
		t.Fatal("server-ready exposed private key material")
	}
}

func fixtureResourcePrefix(runID string) string {
	return "teagram-fixture-" + runID
}

func fixtureUsername(runID string, index int) string {
	if len(runID) < 30 {
		return "u" + runID + strconv.Itoa(index)
	}
	suffix := "a"
	if index == 1 {
		suffix = "b"
	}
	return "u" + runID[:30] + suffix
}

// fixtureArtifactShape selects which real-world bundle shapes the synthetic
// artifact reproduces. Each shape exists to be rejected or accepted by one
// named stage of the bridge, never by a filter that hides files.
type fixtureArtifactShape struct {
	productHostAttempts      bool
	workerStartupAttempts    bool
	historicalSourceMaps     bool
	controlledProbeURLs      bool
	missingSameOriginRequest bool
}

// historicalWebSourceMap reproduces the worker source map the preserved
// negative-control web revision emitted: transport material carried inside a
// map file. The fixture audit has to reject it by content.
const historicalWebSourceMap = `{"version":3,"file":"index.worker-BeMXljIu.js","sources":["../src/network/endpoints.ts"],"sourcesContent":["const endpoints = ['wss://149.154.167.51:443', 'wss://149.154.175.54:443'];\nconst dcHosts = ['us154.web.telegram.org', 'eu91.web.telegram.org'];\nconst route = 'wss://' + endpoint;\n"],"names":[],"mappings":"AAAA"}` + "\n"

func writeFixtureArtifact(t *testing.T, directory string, ready realFixtureReady, webRevision string, shape fixtureArtifactShape) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(directory, "assets"), 0o700); err != nil {
		t.Fatal(err)
	}
	endpoint := "wss://teagramd.test/apiws"
	fingerprint := ready.Fingerprint
	csp := "default-src 'self'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'; " +
		"frame-src 'self' https://challenges.cloudflare.com; object-src 'none'; " +
		"script-src 'self' 'wasm-unsafe-eval' https://challenges.cloudflare.com; style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data: blob:; font-src 'self' data:; media-src 'self' blob:; " +
		"worker-src 'self' blob:; manifest-src 'self'; connect-src 'self' https: wss:;"
	productLinks := "const productLinks = [" + strings.Join(quoteAll(fixtureProductReferences), ", ") + "];\n"
	appJS := "const target = { endpoint: '" + endpoint + "', fingerprint: '" + fingerprint + "' };\n" +
		"window.fixtureTarget = target;\n" +
		productLinks +
		"const worker = new SharedWorker('/shared-worker.js'); worker.port.start();\n" +
		"navigator.serviceWorker.register('./service-worker.js', { type: 'module', scope: './' });\n" +
		"const image = new Image(); image.src = URL.createObjectURL(new Blob(['GIF89a'], { type: 'image/gif' })); document.body.append(image);\n" +
		"const socket = new WebSocket(target.endpoint); socket.addEventListener('open', () => socket.close(), { once: true });\n"
	if shape.missingSameOriginRequest {
		appJS += "fetch('/assets/missing.js').catch(() => {});\n"
	}
	indexHTML := "<!doctype html><html><head><meta charset=\"utf-8\"><meta http-equiv=\"Content-Security-Policy\" content=\"" + csp +
		"\"><link rel=\"stylesheet\" href=\"/assets/app.css?cache=1\"></head><body><main>fixture bundle</main><script type=\"module\" src=\"/assets/app.js?cache=1\"></script></body></html>\n"
	if shape.productHostAttempts {
		// Each product host has to be attempted for real: a ping attribute only
		// fires on activation, which no probe performs, so the bundle reaches all
		// three the way a page does at load time.
		appJS += "fetch('https://t.me/botfather', { mode: 'no-cors' }).catch(() => {});\n" +
			"fetch('https://telegram.org/fixture/missing.png', { mode: 'no-cors' }).catch(() => {});\n" +
			"fetch('https://telesco.pe/fixture-ping', { mode: 'no-cors' }).catch(() => {});\n"
		indexHTML = strings.Replace(indexHTML, "<main>fixture bundle</main>",
			"<main>fixture bundle</main><img src=\"https://telegram.org/fixture/missing.png\" alt=\"\">"+
				"<a href=\"https://t.me/botfather\" ping=\"https://telesco.pe/fixture-ping\">links</a>", 1)
	}
	sharedWorkerJS := "onconnect = event => { const port = event.ports[0]; port.start(); };\n"
	serviceWorkerJS := "self.addEventListener('install', event => event.waitUntil(self.skipWaiting()));\n" +
		"self.addEventListener('activate', event => event.waitUntil(self.clients.claim()));\n"
	if shape.workerStartupAttempts {
		// Each worker reaches a product host from its own top-level script, before
		// the page ever messages it. That is the window an attach race can hide.
		sharedWorkerJS = "fetch('https://t.me/startup-shared-worker', { mode: 'no-cors' }).catch(() => {});\n" + sharedWorkerJS
		serviceWorkerJS = "fetch('https://telegram.org/startup-service-worker', { mode: 'no-cors' }).catch(() => {});\n" + serviceWorkerJS
	}
	if shape.controlledProbeURLs {
		// These are the exact URLs the fixture probes itself before any artifact
		// is attached. A bundle that reaches one of them reaches a production
		// host, and artifact mode must not inherit that exemption.
		appJS += "fetch('https://telegram.org/', { mode: 'no-cors' }).catch(() => {});\n" +
			"fetch('https://t.me/', { mode: 'no-cors' }).catch(() => {});\n"
		sharedWorkerJS = "fetch('https://telegram.org/', { mode: 'no-cors' }).catch(() => {});\n" + sharedWorkerJS
		serviceWorkerJS = "fetch('https://t.me/', { mode: 'no-cors' }).catch(() => {});\n" + serviceWorkerJS
	}
	files := map[string][]byte{
		"assets/app.css":    []byte("body { color: rgb(1, 2, 3); }\n"),
		"assets/app.js":     []byte(appJS),
		"index.html":        []byte(indexHTML),
		"service-worker.js": []byte(serviceWorkerJS),
		"shared-worker.js":  []byte(sharedWorkerJS),
	}
	if shape.historicalSourceMaps {
		files[historicalWebSourceMapFile] = []byte(historicalWebSourceMap)
	}
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	digest := sha256.New()
	for _, path := range paths {
		content := files[path]
		_, _ = digest.Write([]byte(path + "\x00" + strconv.Itoa(len(content)) + "\x00"))
		_, _ = digest.Write(content)
		_, _ = digest.Write([]byte{0})
		fullPath := filepath.Join(directory, filepath.FromSlash(path))
		if err := os.WriteFile(fullPath, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	manifest := struct {
		Mode           string `json:"mode"`
		Endpoint       string `json:"endpoint"`
		Fingerprint    string `json:"fingerprint"`
		SourceCommit   string `json:"sourceCommit"`
		ArtifactDigest string `json:"artifactDigest"`
	}{"private", endpoint, fingerprint, webRevision, "sha256:" + hex.EncodeToString(digest.Sum(nil))}
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	manifestBytes = append(manifestBytes, '\n')
	if err := os.WriteFile(filepath.Join(directory, "mtproto-target.json"), manifestBytes, 0o600); err != nil {
		t.Fatal(err)
	}
}

func quoteAll(values []string) []string {
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, "'"+value+"'")
	}
	return quoted
}

func sendFixtureMessage(ctx context.Context, fixture *realFixtureProcess, recipient, marker string) (string, error) {
	command := fixtureCommand(ctx, "docker", "exec", fixtureResourcePrefix(fixture.ready.RunID)+"client",
		"/run/app/fixture-auth-check", "--endpoint", "wss://teagramd.test/apiws",
		"--tls-root-file", "/run/secrets/tls.crt",
		"--public-key", "/run/secrets/server.pub.pem",
		"--username", fixtureUsername(fixture.ready.RunID, 0),
		"--password-file", "/run/secrets/a-password",
		"--send-message-to", recipient,
		"--message", marker,
	)
	output, err := command.CombinedOutput()
	return strings.TrimSpace(string(output)), err
}

func fixtureSQL(ctx context.Context, t *testing.T, fixture *realFixtureProcess, query string) string {
	t.Helper()
	command := fixtureCommand(ctx, "docker", "exec", fixtureResourcePrefix(fixture.ready.RunID)+"database",
		"psql", "-U", "postgres", "-d", "teagram", "-X", "-qAt", "-c", query)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture database assertion failed: %v: %s", err, strings.TrimSpace(string(output)))
	}
	return strings.TrimSpace(string(output))
}

func assertFixtureResourcesAbsent(t *testing.T, ready realFixtureReady, containerVolumes map[string][]string) {
	t.Helper()
	var volumeNames []string
	for _, volumes := range containerVolumes {
		volumeNames = append(volumeNames, volumes...)
	}
	assertNamedFixtureResourcesAbsent(t, ready.RunID, volumeNames...)
}

func fixtureContainerVolumeNames(t *testing.T, resourcePrefix string) map[string][]string {
	t.Helper()
	volumesByContainer := make(map[string][]string, 2)
	for _, container := range []struct {
		name   string
		suffix string
	}{
		{name: "backend", suffix: "teagramd"},
		{name: "client", suffix: "client"},
	} {
		command := fixtureCommand(context.Background(), "docker", "inspect", "--format",
			`{{range .Mounts}}{{if eq .Type "volume"}}{{.Name}}{{"\n"}}{{end}}{{end}}`,
			resourcePrefix+container.suffix)
		output, err := command.Output()
		if err != nil {
			t.Fatalf("inspect %s fixture volume mounts: %v", container.name, err)
		}
		volumes := strings.Fields(string(output))
		if len(volumes) == 0 {
			t.Fatalf("%s fixture container has no recorded volume mounts", container.name)
		}
		volumesByContainer[container.name] = volumes
	}
	return volumesByContainer
}

// buildFixtureWebArtifact produces the private artifact of a web revision with
// that revision's own producer, using this run's WSS endpoint and RSA public
// key. The audit requires the manifest endpoint and fingerprint to be the run's,
// so the bundle cannot be built once ahead of time and reused across runs.
func buildFixtureWebArtifact(ctx context.Context, t *testing.T, webRevision string, ready realFixtureReady) string {
	t.Helper()
	root := t.TempDir()
	checkout := filepath.Join(root, "web")
	for _, step := range [][]string{
		{"git", "init", "--quiet", "--initial-branch=master", checkout},
		{"git", "-C", checkout, "remote", "add", "origin", realFixtureHistoricalWebRepository},
		{"git", "-C", checkout, "fetch", "--quiet", "--depth=1", "origin", webRevision},
		{"git", "-C", checkout, "checkout", "--quiet", "--detach", "FETCH_HEAD"},
	} {
		if output, err := fixtureCommand(ctx, step[0], step[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("check out web revision %s: %s: %v: %s", webRevision, strings.Join(step, " "), err, fixtureOutputTail(output))
		}
	}
	if head := fixtureGitOutput(t, checkout, "rev-parse", "HEAD"); head != webRevision {
		t.Fatalf("web checkout HEAD = %s, want %s", head, webRevision)
	}
	if dirty := fixtureGitOutput(t, checkout, "status", "--porcelain", "--untracked-files=all"); dirty != "" {
		t.Fatalf("web checkout is not clean before the producer runs: %q", dirty)
	}
	keyFile := filepath.Join(root, "run-public-key.pem")
	if err := os.WriteFile(keyFile, []byte(ready.PublicKeyPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(root, "dist-private")
	store := fixturePnpmStore(t)
	produce := func(name string, args ...string) {
		t.Helper()
		command := fixtureCommand(ctx, name, args...)
		command.Dir = checkout
		command.Env = fixtureEnvironment(map[string]string{
			"MTPROTO_TARGET_MODE":                 "private",
			"MTPROTO_PRIVATE_ENDPOINT":            ready.WSSEndpoint,
			"MTPROTO_PRIVATE_RSA_PUBLIC_KEY_FILE": keyFile,
		})
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("web producer %s %s: %v: %s", name, strings.Join(args, " "), err, fixtureOutputTail(output))
		}
	}
	produce("corepack", "pnpm", "install", "--frozen-lockfile", "--store-dir", store, "--reporter=append-only")
	produce("corepack", "pnpm", "exec", "vite", "build", "--outDir", artifact)
	produce("node", "scripts/check-bundle-mangling.mjs", artifact)

	manifestBytes, err := os.ReadFile(filepath.Join(artifact, "mtproto-target.json"))
	if err != nil {
		t.Fatalf("web producer emitted no target manifest: %v", err)
	}
	var manifest struct {
		Mode         string `json:"mode"`
		Endpoint     string `json:"endpoint"`
		Fingerprint  string `json:"fingerprint"`
		SourceCommit string `json:"sourceCommit"`
	}
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatalf("decode web producer target manifest: %v", err)
	}
	if manifest.Mode != "private" || manifest.SourceCommit != webRevision ||
		manifest.Endpoint != ready.WSSEndpoint || manifest.Fingerprint != ready.Fingerprint {
		t.Fatalf("web producer manifest does not describe this run: %+v", manifest)
	}
	return artifact
}

func fixtureGitOutput(t *testing.T, directory string, args ...string) string {
	t.Helper()
	output, err := fixtureCommand(context.Background(), "git", append([]string{"-C", directory}, args...)...).Output()
	if err != nil {
		t.Fatalf("git -C %s %s: %v", directory, strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(output))
}

// fixturePnpmStore keeps the producer's package store outside the run, so
// repeated CI runs of the same immutable web revision reuse it. The path is the
// harness's own cache directory, which is also what CI restores.
func fixturePnpmStore(t *testing.T) string {
	t.Helper()
	cache, err := os.UserCacheDir()
	if err != nil {
		cache = t.TempDir()
	}
	base := filepath.Join(cache, "teagram-real-server-fixture", "pnpm-store")
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	return base
}

func fixtureOutputTail(output []byte) string {
	const limit = 2000
	text := strings.TrimSpace(string(output))
	if len(text) <= limit {
		return text
	}
	return "…" + text[len(text)-limit:]
}

func assertNamedFixtureResourcesAbsent(t *testing.T, runID string, volumeNames ...string) {
	t.Helper()
	prefix := "teagram-fixture-" + runID
	for _, suffix := range []string{"browser", "tls-front", "teagramd", "database", "client", "atlas"} {
		assertDockerResourceAbsent(t, "container", prefix+suffix)
	}
	for _, suffix := range []string{"edge", "server"} {
		assertDockerResourceAbsent(t, "network", prefix+suffix)
	}
	for _, volumeName := range volumeNames {
		assertDockerResourceAbsent(t, "volume", volumeName)
	}
}

func assertFixtureCleanupVerified(t *testing.T, stderr string) {
	t.Helper()
	if !strings.Contains(stderr, "cleanup=verified") {
		t.Fatalf("fixture cleanup did not verify all owned resources: %q", stderr)
	}
}

func assertProtectedCredentialFilesAbsent(t *testing.T, ready realFixtureReady) {
	t.Helper()
	for _, credential := range ready.Credentials {
		if _, err := os.Lstat(credential.PasswordFile); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("fixture left protected password file %q after cleanup: %v", credential.PasswordFile, err)
		}
	}
}

func assertDockerResourceAbsent(t *testing.T, kind, name string) {
	t.Helper()
	output, err := fixtureCommand(context.Background(), "docker", kind, "inspect", name).CombinedOutput()
	if err == nil {
		t.Errorf("fixture left owned %s %s", kind, name)
		return
	}
	var exitErr *osexec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Errorf("inspect fixture %s %s: %v: %s", kind, name, err, strings.TrimSpace(string(output)))
		return
	}
	message := string(output)
	missing := kind == "container" && (strings.Contains(message, "No such object:") || strings.Contains(message, "No such container:"))
	missing = missing || kind == "network" && strings.Contains(message, "network "+name+" not found")
	missing = missing || kind == "volume" && strings.Contains(strings.ToLower(message), "no such volume")
	if !missing {
		t.Errorf("cannot verify fixture %s %s is absent: %v: %s", kind, name, err, strings.TrimSpace(message))
	}
}

func fixtureCommand(ctx context.Context, name string, args ...string) *osexec.Cmd {
	if ctx == nil {
		ctx = context.Background()
	}
	switch name {
	case "bash", "docker", "git", "python3", "corepack", "node", "rtk":
	default:
		panic("unexpected fixture command: " + name)
	}
	//nolint:gosec // The executable is allowlisted and arguments are passed as distinct argv fields, never shell text.
	command := osexec.CommandContext(ctx, name, args...)
	if name == "bash" {
		// Stop foreground Docker children with Bash so its cleanup trap can run.
		command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		command.Cancel = func() error {
			if command.Process == nil {
				return nil
			}
			err := syscall.Kill(-command.Process.Pid, syscall.SIGTERM)
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			return err
		}
		command.WaitDelay = 10 * time.Second
	}
	return command
}

func fixtureEnvironment(overrides map[string]string) []string {
	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if _, replaced := overrides[name]; !replaced {
			env = append(env, entry)
		}
	}
	for name, value := range overrides {
		env = append(env, name+"="+value)
	}
	return env
}

func pemDecode(data []byte) (*pem.Block, []byte) {
	return pem.Decode(data)
}
