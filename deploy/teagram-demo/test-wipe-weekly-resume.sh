#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
TEST_DIR=${1:?temporary fixture directory required}
REPO="$TEST_DIR/repo"
DEMO_DIR="$REPO/deploy/teagram-demo"
ACTIVITY_DIR="$TEST_DIR/activity"
BLOB_DIR="$TEST_DIR/blobs"
mkdir -p "$DEMO_DIR/blob-mode" "$DEMO_DIR/nginx-config" "$DEMO_DIR/ops" "$ACTIVITY_DIR" \
  "$BLOB_DIR" "$TEST_DIR/secrets"

cp "$SCRIPT_DIR/demo-common.sh" "$DEMO_DIR/demo-common.sh"
cp "$SCRIPT_DIR/deploy-target.sh" "$DEMO_DIR/deploy-target.sh"
cp "$SCRIPT_DIR/activity-guards.sh" "$DEMO_DIR/activity-guards.sh"
cp "$SCRIPT_DIR/postgresql.conf" "$DEMO_DIR/postgresql.conf"
cp "$SCRIPT_DIR/nginx-config/nginx.conf" "$DEMO_DIR/nginx-config/nginx.conf"
cp "$SCRIPT_DIR/nginx-config/common-locations.conf" "$DEMO_DIR/nginx-config/common-locations.conf"
cp "$SCRIPT_DIR/nginx-config/demo-common-locations.conf" "$DEMO_DIR/nginx-config/demo-common-locations.conf"
sed "s|^ACTIVITY_STATE_DIR=/var/lib/teagram-demo-activity$|ACTIVITY_STATE_DIR=\"$ACTIVITY_DIR\"|" \
  "$SCRIPT_DIR/wipe-weekly.sh" > "$DEMO_DIR/wipe-weekly.sh"
chmod 0755 "$DEMO_DIR/wipe-weekly.sh"

cat > "$REPO/docker-compose.yml" <<'YAML'
services:
  postgres:
    image: postgres:18-alpine
    healthcheck:
      test: [CMD-SHELL, pg_isready]
    volumes:
      - pgdata:/var/lib/postgresql
volumes:
  pgdata:
    name: teagram-demo_pgdata
  tgblobs:
    driver: local
    driver_opts:
      type: none
      o: bind
      device: /tmp/wipe-weekly-resume-blobs
networks:
  backend:
    name: teagram-demo_backend
YAML
printf '%s\n' 'fixture=1' > "$DEMO_DIR/.env"
cat > "$DEMO_DIR/seed-demo.sh" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
exit 0
SH
cat > "$DEMO_DIR/test-seed-compose.sh" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
exit 0
SH
cat > "$DEMO_DIR/test-general-moderation-compose.sh" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
exit 0
SH
chmod 0755 "$DEMO_DIR/seed-demo.sh" "$DEMO_DIR/test-seed-compose.sh" \
  "$DEMO_DIR/test-general-moderation-compose.sh"
cat > "$DEMO_DIR/ops/install-demo-egress-input-firewall.sh" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
[[ "${1:-}" == check ]]
SH
chmod 0755 "$DEMO_DIR/ops/install-demo-egress-input-firewall.sh"

cat > "$DEMO_DIR/blob-mode/blob-mode-state.py" <<'PY'
#!/usr/bin/env python3
import os
import sys

if sys.argv[1] == "containers":
    print("{}")
elif sys.argv[1] == "compose":
    print("{}")
elif sys.argv[1] == "validate":
    print(os.environ["WIPE_RETRY_VALIDATION_RESULT"])
else:
    raise SystemExit(f"unexpected blob-mode command: {sys.argv[1]}")
PY
cat > "$DEMO_DIR/smoke.py" <<'PY'
#!/usr/bin/env python3
import os
import pathlib
import sys

state = pathlib.Path(os.environ["WIPE_RETRY_SMOKE_STATE"])
if not state.exists():
    state.write_text("failed-once\n", encoding="utf-8")
    print("simulated public smoke failure", file=sys.stderr)
    raise SystemExit(1)
print("simulated public smoke success")
PY

cat >> "$DEMO_DIR/demo-common.sh" <<'BASH'

DEMO_SEED_SECRET_DIR="$WIPE_RETRY_TEST_DIR/secrets"
DEMO_TURNSTILE_QA_BYPASS_FILE="$DEMO_SEED_SECRET_DIR/turnstile-qa-bypass-token"
DEMO_SEED_PASSWORD_FILE="$DEMO_SEED_SECRET_DIR/seed-owner-password"
DEMO_SEED_OWNER_SESSION_FILE="$DEMO_SEED_SECRET_DIR/seed-owner.session"
DEMO_SEED_ACCOUNT_DIR="$DEMO_SEED_SECRET_DIR/demo-accounts"
DEMO_SEED_ACCOUNT_PASSWORD_FILE="$DEMO_SEED_ACCOUNT_DIR/inventory.json"
DEMO_SEED_OWNER_MARKER="$DEMO_SEED_SECRET_DIR/seed-owner-created"
demo_require_root() { :; }
demo_require_env() { :; }
demo_check_blob_mount() { :; }
demo_prepare_tailnet_client_config() { :; }
demo_reset_seed_owner_marker() { :; }
demo_prepare_seed_owner() { :; }
demo_wait_migration() { :; }
curl() { cat "$DEMO_CLIENT_CONFIG"; }
chown() { :; }
install() {
  if [[ "$1" == -o && "$2" == root && "$3" == -g && "$4" == root ]]; then
    command install -m "$6" "$7" "$8"
  else
    command install "$@"
  fi
}
stat() {
  local output
  output=$(command stat "$@") || return
  if [[ "$*" == *'%u:%a'* ]]; then output="0:${output#*:}"; fi
  printf '%s\n' "$output"
}
demo_render_config() {
  cp "$WIPE_RETRY_RENDER" "$1"
  chmod 0600 "$1"
}
demo_compose_with_file() {
  shift
  case "$*" in
    'config --format json') cat "$WIPE_RETRY_RENDER" ;;
    'config --hash postgres') printf 'postgres %s\n' "$WIPE_RETRY_POSTGRES_HASH" ;;
    *) printf 'unexpected fixture Compose call: %s\n' "$*" >&2; return 1 ;;
  esac
}
demo_compose() {
  printf '%s\n' "$*" >> "$WIPE_RETRY_COMPOSE_CALLS"
  case "$*" in
    'ps -q') printf '%s\n' postgres-id server-id edge-id ;;
    'ps -a -q postgres'|'ps --status running -q postgres') printf '%s\n' postgres-id ;;
    'ps --status running -q teagramd') printf '%s\n' server-id ;;
    'ps --status running -q edge') printf '%s\n' edge-id ;;
    'config --hash postgres') printf 'postgres %s\n' "$WIPE_RETRY_POSTGRES_HASH" ;;
    'stop edge teagramd') : > "$WIPE_RETRY_EDGE_STOPPED" ;;
    'up -d --wait --wait-timeout 120 postgres') : ;;
    'exec -T postgres dropdb -U postgres --if-exists teagram')
      rm -f -- "$WIPE_RETRY_GUEST_DATABASE_WRITE"
      ;;
    'exec -T postgres createdb -U postgres teagram'|'rm -sf migrate'|'up -d migrate') : ;;
    'exec -T postgres psql -v ON_ERROR_STOP=1 -U postgres -d teagram'*) : ;;
    'up -d edge') rm -f -- "$WIPE_RETRY_EDGE_STOPPED"; : > "$WIPE_RETRY_EDGE_UP" ;;
    'exec -T teagramd /usr/local/bin/teagramd client-config') cat "$DEMO_CLIENT_CONFIG" ;;
    *) printf 'unexpected fixture Compose call: %s\n' "$*" >&2; return 1 ;;
  esac
}
demo_seed_compose() { :; }
demo_server_client_config() {
  jq --arg generation "$WIPE_RETRY_NEW_GENERATION" \
    '.demo.wipe_generation = $generation' "$DEMO_CLIENT_CONFIG"
}
find() {
  if [[ "$1" == "$WIPE_RETRY_BLOB_DIR" ]]; then
    printf '%s\n' 'blob-wipe' >> "$WIPE_RETRY_RESET_CALLS"
  fi
  command find "$@"
}
docker() {
  if [[ "$1" == inspect && "$2" == --format ]]; then
    case "$3" in
      '{{.State.Running}}') printf 'true\n' ;;
      '{{index .Config.Labels "com.docker.compose.config-hash"}}')
        printf '%s\n' "$WIPE_RETRY_POSTGRES_HASH"
        ;;
      '{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}') printf 'healthy\n' ;;
      '{{.Name}}') printf '/teagram-demo_postgres_1\n' ;;
      *) return 1 ;;
    esac
  elif [[ "$1" == inspect ]]; then
    printf '[]\n'
  else
    printf 'unexpected fixture docker call: %s\n' "$*" >&2
    return 1
  fi
}
BASH

printf '%s\n' '.state/' > "$REPO/.gitignore"
git -C "$REPO" init -q
git -C "$REPO" checkout -q -b fixture
git -C "$REPO" config user.name 'Weekly wipe resume fixture'
git -C "$REPO" config user.email 'weekly-wipe-resume@example.invalid'
git -C "$REPO" add .gitignore deploy/teagram-demo docker-compose.yml
git -C "$REPO" commit -qm 'weekly wipe resume fixture'
BASELINE_SHA=$(git -C "$REPO" rev-parse HEAD)
POSTGRES_HASH=$(printf 'a%.0s' {1..64})
VALIDATION_RESULT='blob_mode=valid outcome=fixture generation=1 transition_id=00000000-0000-0000-0000-000000000001'
NEW_GENERATION=$(printf 'b%.0s' {1..64})
RENDER="$TEST_DIR/render.json"
jq -n --arg blob_path "$BLOB_DIR" '
  {services: {postgres: {
    image: "postgres:18-alpine",
    environment: {POSTGRES_PASSWORD: "fixture", POSTGRES_DB: "teagram"},
    volumes: [{type: "volume", source: "pgdata", target: "/var/lib/postgresql"}],
    healthcheck: {test: ["CMD-SHELL", "pg_isready -U postgres -d teagram"]}
  }},
  volumes: {
    pgdata: {name: "teagram-demo_pgdata"},
    tgblobs: {driver: "local", driver_opts: {type: "none", o: "bind", device: $blob_path}}
  },
  networks: {backend: {name: "teagram-demo_backend", internal: true}}}
' > "$RENDER"
STATE_DIR="$REPO/.state/teagram-demo"
mkdir -p "$STATE_DIR/public-client" "$REPO/.state"
chmod 0700 "$STATE_DIR/public-client"
CLIENT_CONFIG="$STATE_DIR/public-client/client"
jq -n '{version: 1, mtproto: {endpoint: "demo.teagram.io:443", rsa_spki: "fixture-spki"}, websocket: {endpoint: "wss://demo.teagram.io/apiws"}, demo: {guest_sign_up: true, wipe_generation: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}' > "$CLIENT_CONFIG"
chmod 0644 "$CLIENT_CONFIG"
GUEST_DATABASE_WRITE="$TEST_DIR/guest-db-row.txt"
GUEST_BLOB_WRITE="$BLOB_DIR/guest-object.txt"
COMPOSE_CALLS="$TEST_DIR/compose-calls"
SMOKE_STATE="$TEST_DIR/smoke-state"
EDGE_UP="$TEST_DIR/edge-up"
EDGE_STOPPED="$TEST_DIR/edge-stopped"
ROLLOUT_MARKER="$TEST_DIR/rollout-started"
SETUP_SCRIPT="$TEST_DIR/setup-transition.sh"
cat > "$SETUP_SCRIPT" <<'BASH'
set -Eeuo pipefail
source "$WIPE_RETRY_SCRIPT_DIR/demo-common.sh"
mkdir -p "$DEMO_STATE_DIR"
demo_write_postgres_config_baseline "$WIPE_RETRY_SHA"
BASH
env WIPE_RETRY_TEST_DIR="$TEST_DIR" WIPE_RETRY_SCRIPT_DIR="$DEMO_DIR" \
  WIPE_RETRY_SHA="$BASELINE_SHA" WIPE_RETRY_POSTGRES_HASH="$POSTGRES_HASH" \
  WIPE_RETRY_RENDER="$RENDER" bash "$SETUP_SCRIPT"

run_wipe_retry_fixture() {
  env WIPE_RETRY_TEST_DIR="$TEST_DIR" WIPE_RETRY_ACTIVITY_DIR="$ACTIVITY_DIR" \
    WIPE_RETRY_RENDER="$RENDER" WIPE_RETRY_POSTGRES_HASH="$POSTGRES_HASH" \
    WIPE_RETRY_VALIDATION_RESULT="$VALIDATION_RESULT" \
    WIPE_RETRY_COMPOSE_CALLS="$COMPOSE_CALLS" \
    WIPE_RETRY_RESET_CALLS="$TEST_DIR/reset-calls" \
    WIPE_RETRY_BLOB_DIR="$BLOB_DIR" WIPE_RETRY_NEW_GENERATION="$NEW_GENERATION" \
    WIPE_RETRY_GUEST_DATABASE_WRITE="$GUEST_DATABASE_WRITE" \
    WIPE_RETRY_SMOKE_STATE="$SMOKE_STATE" WIPE_RETRY_EDGE_UP="$EDGE_UP" \
    WIPE_RETRY_EDGE_STOPPED="$EDGE_STOPPED" \
    bash "$DEMO_DIR/wipe-weekly.sh"
}

TRANSITION_FILE="$STATE_DIR/postgres-config-transition"
[[ ! -e "$TRANSITION_FILE" ]] || {
  printf 'weekly wipe fixture must start without a pending transition\n' >&2
  exit 1
}
if run_wipe_retry_fixture > "$TEST_DIR/first-run.log" 2>&1; then
  printf 'weekly wipe fixture unexpectedly passed its injected public smoke failure\n' >&2
  exit 1
fi
grep -Fq 'simulated public smoke failure' "$TEST_DIR/first-run.log"
[[ -f "$EDGE_UP" && ! -e "$EDGE_STOPPED" ]] || {
  printf 'weekly wipe fixture did not reopen the edge before its failed public smoke\n' >&2
  exit 1
}
[[ -f "$TRANSITION_FILE" && "$(tail -n 1 "$TRANSITION_FILE")" == verifying ]] || {
  printf 'failed public smoke cleared or advanced the resumable PostgreSQL transition\n' >&2
  exit 1
}
[[ "$(grep -Fc 'exec -T postgres dropdb -U postgres --if-exists teagram' "$COMPOSE_CALLS")" == 1 &&
  "$(grep -Fc 'up -d --wait --wait-timeout 120 postgres' "$COMPOSE_CALLS")" == 1 &&
  "$(grep -Fc 'stop edge teagramd' "$COMPOSE_CALLS")" == 1 &&
  "$(grep -Fc 'blob-wipe' "$TEST_DIR/reset-calls")" == 1 ]] || {
  printf 'fresh weekly wipe did not perform exactly one database and blob reset before smoke verification\n' >&2
  exit 1
}

ROLLOUT_GUARD_SCRIPT="$TEST_DIR/rollout-guard.sh"
cat > "$ROLLOUT_GUARD_SCRIPT" <<'BASH'
set -Eeuo pipefail
source "$WIPE_RETRY_SCRIPT_DIR/demo-common.sh"
demo_require_root
demo_require_no_pending_postgres_config_transition
: > "$WIPE_RETRY_ROLLOUT_MARKER"
BASH
if env WIPE_RETRY_TEST_DIR="$TEST_DIR" WIPE_RETRY_SCRIPT_DIR="$DEMO_DIR" \
  WIPE_RETRY_ROLLOUT_MARKER="$ROLLOUT_MARKER" \
  bash "$ROLLOUT_GUARD_SCRIPT" > "$TEST_DIR/rollout.log" 2>&1; then
  printf 'deployment rollout passed while weekly wipe verification was pending\n' >&2
  exit 1
fi
grep -Fq 'weekly PostgreSQL maintenance transition is pending' "$TEST_DIR/rollout.log" || {
  cat "$TEST_DIR/rollout.log" >&2
  printf 'deployment rollout was not rejected by the pending maintenance guard\n' >&2
  exit 1
}
[[ ! -e "$ROLLOUT_MARKER" && -f "$TRANSITION_FILE" &&
  "$(tail -n 1 "$TRANSITION_FILE")" == verifying ]] || {
  printf 'deployment rollout changed state while weekly wipe verification was pending\n' >&2
  exit 1
}

printf '%s\n' 'guest write created after edge reopen' > "$GUEST_DATABASE_WRITE"
printf '%s\n' 'guest blob created after edge reopen' > "$GUEST_BLOB_WRITE"
if ! run_wipe_retry_fixture > "$TEST_DIR/retry.log" 2>&1; then
  cat "$TEST_DIR/retry.log" >&2
  printf 'weekly wipe retry failed after the injected public smoke failure\n' >&2
  exit 1
fi
grep -Fxq 'guest write created after edge reopen' "$GUEST_DATABASE_WRITE" || {
  printf 'weekly wipe retry erased a database write made after edge reopen\n' >&2
  exit 1
}
grep -Fxq 'guest blob created after edge reopen' "$GUEST_BLOB_WRITE" || {
  printf 'weekly wipe retry erased a blob write made after edge reopen\n' >&2
  exit 1
}
[[ ! -e "$TRANSITION_FILE" ]] || {
  printf 'successful weekly wipe retry left its transition pending\n' >&2
  exit 1
}
[[ "$(grep -Fc 'exec -T postgres dropdb -U postgres --if-exists teagram' "$COMPOSE_CALLS")" == 1 &&
  "$(grep -Fc 'up -d --wait --wait-timeout 120 postgres' "$COMPOSE_CALLS")" == 1 &&
  "$(grep -Fc 'stop edge teagramd' "$COMPOSE_CALLS")" == 1 &&
  "$(grep -Fc 'blob-wipe' "$TEST_DIR/reset-calls")" == 1 ]] || {
  printf 'weekly wipe retry repeated the database or blob reset after public smoke failed\n' >&2
  exit 1
}
printf '%s\n' 'wipe-weekly-resume=passed failed_smoke_retry=preserved_guest_database_and_blob_writes'
