#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
TEST_DIR=${1:?temporary fixture directory required}
REPO="$TEST_DIR/repo"
DEMO_DIR="$REPO/deploy/teagram-demo"
LIMA_ENV="$TEST_DIR/lima.env"
BOOTSTRAP_REF="ghcr.io/teagramhq/teagram-server-demo@sha256:$(printf 'a%.0s' {1..64})"
POSTGRES_HASH=$(printf 'b%.0s' {1..64})
BLOB_DIR="$TEST_DIR/blobs"
ACTIVITY_DIR="$TEST_DIR/activity"
SECRETS_DIR="$TEST_DIR/secrets"
mkdir -p "$DEMO_DIR/blob-mode" "$DEMO_DIR/nginx-config" "$DEMO_DIR/lima" \
  "$BLOB_DIR" "$ACTIVITY_DIR" "$SECRETS_DIR" "$TEST_DIR/bin"

cp "$SCRIPT_DIR/demo-common.sh" "$DEMO_DIR/demo-common.sh"
cp "$SCRIPT_DIR/deploy-target.sh" "$DEMO_DIR/deploy-target.sh"
cp "$SCRIPT_DIR/activity-guards.sh" "$DEMO_DIR/activity-guards.sh"
cp "$SCRIPT_DIR/nginx-config/lima-nginx.conf" "$DEMO_DIR/nginx-config/lima-nginx.conf"
cp "$SCRIPT_DIR/nginx-config/common-locations.conf" "$DEMO_DIR/nginx-config/common-locations.conf"
python3 - "$SCRIPT_DIR/lima/wipe-weekly.sh" "$DEMO_DIR/lima/wipe-weekly.sh" <<'PY'
import pathlib
import sys

source = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
start = source.index("demo_lima_require_postgres_configuration_current() {")
end = source.index("\n}\n", start) + 2
source = source[:start] + "demo_lima_require_postgres_configuration_current() { :; }" + source[end:]
pathlib.Path(sys.argv[2]).write_text(source, encoding="utf-8")
PY
cp "$SCRIPT_DIR/lima/postgresql.conf" "$DEMO_DIR/lima/postgresql.conf"
cp "$SCRIPT_DIR/wipe-weekly.sh" "$DEMO_DIR/wipe-weekly.sh"
sed -i "s|^ACTIVITY_STATE_DIR=/var/lib/teagram-demo-activity$|ACTIVITY_STATE_DIR=\"$ACTIVITY_DIR\"|" \
  "$DEMO_DIR/wipe-weekly.sh"
chmod 0755 "$DEMO_DIR/wipe-weekly.sh"

cat > "$DEMO_DIR/lima/check.sh" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
[[ "$TEAGRAM_DEMO_LIMA_ENV_FILE" == "$LIMA_WIPE_TEST_ENV" ]]
SH
cat > "$DEMO_DIR/check-blob-mount.py" <<'PY'
#!/usr/bin/env python3
raise SystemExit(0)
PY
cat > "$DEMO_DIR/seed-demo.sh" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
printf 'target=%s env=%s args=%s\n' "${DEMO_DEPLOY_TARGET:-}" \
  "${TEAGRAM_DEMO_LIMA_ENV_FILE:-}" "$*" >> "$LIMA_WIPE_SEED_CALLS"
SH
cat > "$DEMO_DIR/test-seed-compose.sh" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
printf '%s\n' "$*" >> "$LIMA_WIPE_SEED_TEST_CALLS"
SH
cat > "$DEMO_DIR/test-general-moderation-compose.sh" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
printf '%s\n' "$*" >> "$LIMA_WIPE_MODERATION_TEST_CALLS"
SH
cat > "$DEMO_DIR/smoke.py" <<'PY'
#!/usr/bin/env python3
import os
import pathlib
import sys

args = sys.argv[1:]
if len(args) != 3 or args[0] != "--lima-compose-config":
    raise SystemExit("Lima wipe smoke did not receive its rendered Compose config")
if not pathlib.Path(args[1]).is_file():
    raise SystemExit("Lima wipe smoke Compose config is missing")
health_calls = pathlib.Path(os.environ["LIMA_WIPE_EDGE_HEALTH_CALLS"]).read_text(encoding="utf-8").splitlines()
if len(health_calls) < 3 or not pathlib.Path(os.environ["LIMA_WIPE_EDGE_HEALTH_READY"]).is_file():
    raise SystemExit("Lima wipe smoke started before the delayed edge health probe passed")
pathlib.Path(os.environ["LIMA_WIPE_SMOKE_CALLS"]).write_text(" ".join(args), encoding="utf-8")
PY
cat > "$DEMO_DIR/blob-mode/blob-mode-state.py" <<'PY'
#!/usr/bin/env python3
import os
import sys

if sys.argv[1] in {"containers", "compose"}:
    print("{}")
elif sys.argv[1] == "validate":
    print(os.environ["LIMA_WIPE_VALIDATION_RESULT"])
else:
    raise SystemExit(f"unexpected blob-mode command: {sys.argv[1]}")
PY
chmod 0755 "$DEMO_DIR/seed-demo.sh" "$DEMO_DIR/test-seed-compose.sh" \
  "$DEMO_DIR/test-general-moderation-compose.sh" "$DEMO_DIR/lima/check.sh" \
  "$DEMO_DIR/check-blob-mount.py" "$DEMO_DIR/smoke.py" "$DEMO_DIR/blob-mode/blob-mode-state.py"

cat > "$LIMA_ENV" <<EOF
TEAGRAM_DEMO_IMAGE_REF=$BOOTSTRAP_REF
EOF
chmod 0600 "$LIMA_ENV"

printf '%s\n' '.state/' > "$REPO/.gitignore"
git -C "$REPO" init -q
git -C "$REPO" checkout -q -b fixture
git -C "$REPO" config user.name 'Lima weekly wipe fixture'
git -C "$REPO" config user.email 'lima-weekly-wipe@example.invalid'
git -C "$REPO" add .gitignore deploy/teagram-demo
git -C "$REPO" commit -qm 'Lima weekly wipe fixture'
BASELINE_SHA=$(git -C "$REPO" rev-parse HEAD)
mkdir -p "$REPO/.state/teagram-demo"
printf '%s\n' "$BASELINE_SHA" > "$REPO/.state/teagram-demo/postgres-config-baseline.sha"
chmod 0600 "$REPO/.state/teagram-demo/postgres-config-baseline.sha"

RENDER="$TEST_DIR/render.json"
jq -n --arg blob_path /srv/teagram-demo-blobs/data '
  {services: {
    cloudflared: {}, edge: {ports: [{host_ip: "127.0.0.1", target: 8080}]},
    migrate: {}, postgres: {image: "postgres:18-alpine"},
    teagramd: {volumes: [{type: "bind", source: $blob_path,
      target: "/var/lib/teagramd-blobs", bind: {create_host_path: false}}]}
  }, volumes: {pgdata: {name: "teagram-demo_pgdata"}},
  networks: {backend: {name: "teagram-demo_backend", internal: true}}}
' > "$RENDER"
CLIENT_CONFIG="$REPO/.state/teagram-demo/public-client/client"
mkdir -p "$(dirname "$CLIENT_CONFIG")" "$REPO/.state/blob-mode"
chmod 0700 "$(dirname "$CLIENT_CONFIG")"
jq -n '{version: 1, mtproto: {endpoint: "demo.teagram.io:443", rsa_spki: "fixture-spki"}, websocket: {endpoint: "wss://demo.teagram.io/apiws"}, demo: {guest_sign_up: true, wipe_generation: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}' > "$CLIENT_CONFIG"
chmod 0644 "$CLIENT_CONFIG"
jq --arg generation "$(printf 'c%.0s' {1..64})" \
  '.demo.wipe_generation = $generation' "$CLIENT_CONFIG" > "$TEST_DIR/client-after.json"

cat > "$TEST_DIR/bin/docker" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
LIMA_WIPE_TEST_DIR='__TEST_DIR__'
printf 'image=%s args=%s\n' "${TEAGRAM_DEMO_IMAGE_REF:-}" "$*" >> "$LIMA_WIPE_TEST_DIR/docker-calls"
verify_seed_override() {
  local override_file= argument
  while (($#)); do
    argument=$1
    shift
    if [[ "$argument" == --file && "$#" -gt 0 ]]; then
      override_file=$1
      shift
    fi
  done
  [[ -f "$override_file" ]] &&
    grep -Fqx "    image: ${TEAGRAM_DEMO_IMAGE_REF:?}" "$override_file"
}
case "$*" in
  *'config --format json'*) cat "$LIMA_WIPE_TEST_DIR/render.json" ;;
  *'config --hash postgres'*) printf 'postgres %s\n' '__POSTGRES_HASH__' ;;
  *'config --quiet'*) verify_seed_override "$@" ;;
  *'ps -q'*) printf '%s\n' postgres-id server-id edge-id cloudflared-id ;;
  *'ps --status running -q postgres'*) printf '%s\n' postgres-id ;;
  *'ps --status running -q teagramd-next'*) : ;;
  *'ps --status running -q teagramd'*) printf '%s\n' server-id ;;
  *'ps --status running -q edge'*) printf '%s\n' edge-id ;;
  *'stop edge teagramd'*) : ;;
  *'stop teagramd'*) : ;;
  *'rm -f teagramd'*) : ;;
  *'up -d --wait --wait-timeout 120 postgres'*) : ;;
  *'dropdb -U postgres --if-exists teagram'*) : ;;
  *'createdb -U postgres teagram'*) : ;;
  *'rm -sf migrate'*) : ;;
  *'up -d migrate'*) : ;;
  *'up -d --force-recreate --wait --wait-timeout 120 teagramd'*) : ;;
  *'up -d --no-deps --wait --wait-timeout 120 teagramd'*) : ;;
  *'up -d edge'*) : ;;
  *'exec -T postgres psql '* ) : ;;
  *'exec -T teagramd /usr/local/bin/teagramd client-config'*) cat "$LIMA_WIPE_TEST_DIR/client-after.json" ;;
  *) printf 'unexpected fixture Compose command: %s\n' "$*" >&2; exit 1 ;;
esac
SH
sed -i "s|__TEST_DIR__|$TEST_DIR|g; s|__POSTGRES_HASH__|$POSTGRES_HASH|g" "$TEST_DIR/bin/docker"
chmod 0755 "$TEST_DIR/bin/docker"

cat >> "$DEMO_DIR/demo-common.sh" <<'BASH'

DEMO_SEED_SECRET_DIR="$LIMA_WIPE_TEST_SECRETS"
DEMO_TURNSTILE_QA_BYPASS_FILE="$DEMO_SEED_SECRET_DIR/turnstile-qa-bypass-token"
DEMO_SEED_PASSWORD_FILE="$DEMO_SEED_SECRET_DIR/seed-owner-password"
DEMO_SEED_OWNER_SESSION_FILE="$DEMO_SEED_SECRET_DIR/seed-owner.session"
DEMO_SEED_ACCOUNT_DIR="$DEMO_SEED_SECRET_DIR/demo-accounts"
DEMO_SEED_ACCOUNT_PASSWORD_FILE="$DEMO_SEED_ACCOUNT_DIR/inventory.json"
DEMO_SEED_OWNER_MARKER="$DEMO_SEED_SECRET_DIR/seed-owner-created"
demo_require_root() { :; }
demo_require_env() {
  [[ "$DEMO_DEPLOY_TARGET" == lima && "$DEMO_ENV_FILE" == "$TEAGRAM_DEMO_LIMA_ENV_FILE" ]] ||
    demo_fail 'installed Lima wipe did not select lima.env'
}
demo_check_blob_mount() { :; }
demo_prepare_lima_runtime_tmp_dirs() { printf '%s\n' lima-edge >> "$LIMA_WIPE_RUNTIME_CALLS"; }
demo_prepare_runtime_tmp_dirs() {
  printf '%s\n' charlie-proxy >> "$LIMA_WIPE_RUNTIME_CALLS"
  return 1
}
demo_prepare_seed_owner() { :; }
demo_prepare_tailnet_client_config() { :; }
LIMA_WIPE_HEALTH_ATTEMPTS=0
timeout() {
  local remaining=$1
  shift
  [[ "$remaining" =~ ^[1-9][0-9]*$ && "$1" == wget ]] || return 2
  shift
  wget "$@"
}
wget() {
  LIMA_WIPE_HEALTH_ATTEMPTS=$((LIMA_WIPE_HEALTH_ATTEMPTS + 1))
  printf '%s\n' "$*" >> "$LIMA_WIPE_EDGE_HEALTH_CALLS"
  if (( LIMA_WIPE_HEALTH_ATTEMPTS < 3 )); then return 1; fi
  : > "$LIMA_WIPE_EDGE_HEALTH_READY"
}
sleep() { SECONDS=$((SECONDS + ${1:-1})); }
demo_reset_seed_owner_marker() { :; }
demo_wait_migration() { :; }
demo_server_client_config() { cat "$LIMA_WIPE_CLIENT_AFTER"; }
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
docker() {
  if [[ "$1" == inspect && "$2" == --format ]]; then
    case "$3" in
      '{{.State.Running}}') printf 'true\n' ;;
      '{{index .Config.Labels "com.docker.compose.config-hash"}}') printf '%s\n' "$LIMA_WIPE_POSTGRES_HASH" ;;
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
find() {
  if [[ "$1" == /srv/teagram-demo-blobs/data ]]; then
    command find "$LIMA_WIPE_BLOB_DIR" "${@:2}"
  else
    command find "$@"
  fi
}
BASH

export PATH="$TEST_DIR/bin:$PATH"
export LIMA_WIPE_TEST_ENV="$LIMA_ENV" LIMA_WIPE_TEST_SECRETS="$SECRETS_DIR"
export LIMA_WIPE_RENDER="$RENDER" LIMA_WIPE_BLOB_DIR="$BLOB_DIR"
export LIMA_WIPE_POSTGRES_HASH="$POSTGRES_HASH" LIMA_WIPE_CLIENT_AFTER="$TEST_DIR/client-after.json"
export LIMA_WIPE_DOCKER_CALLS="$TEST_DIR/docker-calls" LIMA_WIPE_RUNTIME_CALLS="$TEST_DIR/runtime-calls"
export LIMA_WIPE_SEED_CALLS="$TEST_DIR/seed-calls" LIMA_WIPE_SEED_TEST_CALLS="$TEST_DIR/seed-test-calls"
export LIMA_WIPE_MODERATION_TEST_CALLS="$TEST_DIR/moderation-test-calls"
export LIMA_WIPE_SMOKE_CALLS="$TEST_DIR/smoke-calls"
export LIMA_WIPE_EDGE_HEALTH_CALLS="$TEST_DIR/edge-health-calls"
export LIMA_WIPE_EDGE_HEALTH_READY="$TEST_DIR/edge-health-ready"
export LIMA_WIPE_VALIDATION_RESULT='blob_mode=valid outcome=fixture generation=1 transition_id=00000000-0000-0000-0000-000000000001'
export TEAGRAM_DEMO_LIMA_ENV_FILE="$LIMA_ENV"
unset DEMO_DEPLOY_TARGET TEAGRAM_DEMO_VARIANT

if ! bash "$DEMO_DIR/wipe-weekly.sh" > "$TEST_DIR/wipe.log" 2>&1; then
  cat "$TEST_DIR/wipe.log" >&2
  printf 'installed Lima weekly wipe fixture failed\n' >&2
  exit 1
fi

grep -Fqx "target=lima env=$LIMA_ENV args=--check" "$LIMA_WIPE_SEED_CALLS"
[[ -s "$LIMA_WIPE_SEED_TEST_CALLS" ]]
grep -Fq 'teagramd:2443' "$LIMA_WIPE_MODERATION_TEST_CALLS"
grep -Fq -- '--lima-compose-config' "$LIMA_WIPE_SMOKE_CALLS"
grep -Fq 'lima-edge' "$LIMA_WIPE_RUNTIME_CALLS"
if grep -Fq 'charlie-proxy' "$LIMA_WIPE_RUNTIME_CALLS" || grep -Fq 'haproxy' "$LIMA_WIPE_DOCKER_CALLS"; then
  printf 'installed Lima wipe entered the Charlie HAProxy runtime path\n' >&2
  exit 1
fi
grep -F "image=$BOOTSTRAP_REF args=compose --env-file $LIMA_ENV --project-directory $REPO --project-name teagram-demo --file $DEMO_DIR/lima/compose.yaml --file " \
  "$LIMA_WIPE_DOCKER_CALLS" | \
  grep -Fq -- '--profile seed up -d --force-recreate --wait --wait-timeout 120 teagramd'
grep -Fq "image=$BOOTSTRAP_REF args=compose --env-file $LIMA_ENV --project-directory $REPO --project-name teagram-demo --file $DEMO_DIR/lima/compose.yaml up -d --no-deps --wait --wait-timeout 120 teagramd" \
  "$LIMA_WIPE_DOCKER_CALLS"
[[ ! -e "$DEMO_DIR/.env" && ! -e "$DEMO_DIR/haproxy.cfg" && ! -e "$DEMO_DIR/render-haproxy-config.py" ]] || {
  printf 'Lima wipe fixture unexpectedly contains Charlie environment or proxy files\n' >&2
  exit 1
}
printf '%s\n' 'wipe-weekly-lima=passed installed_target=selected seed_and_server=bootstrap_digest runtime=edge_only'
