#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -P "$SCRIPT_DIR/../../.." && pwd)
POSTGRES_IMAGE=mirror.gcr.io/library/postgres:18-alpine@sha256:d8703cd7fba306b9fec9268ecedfa8a966846c053036a60e3635791957eb2f66
NGINX_IMAGE=mirror.gcr.io/library/nginx:1.28.0-alpine@sha256:09ab424a8c788f8d0fe3a64429f6d19dfa526885c8609b748d0943a75dcb9f8c
BUSYBOX_IMAGE=${BUSYBOX_IMAGE:-ghcr.io/teagramhq/teagram-server-busybox:1.37@sha256:bdf57e528e45e4433820e045b29b4597825a1c9e38353532d90a01445013f82e}
PROJECT="teagram-lima-memory-$(date +%s)-$$-${RANDOM}"
TMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/teagram-lima-memory.XXXXXX")
FIXTURE_ROOT="$TMP_DIR/checkout"
SECRETS_DIR="$TMP_DIR/secrets"
RUNTIME_DIR="$TMP_DIR/runtime"
REPORT_FILE=${LIMA_STARTUP_MEMORY_REPORT:-$TMP_DIR/lima-memory-report.txt}
# shellcheck source=deploy/teagram-demo/lima/migration-memory-gate.sh
source "$SCRIPT_DIR/migration-memory-gate.sh"
EVENT_START_FILE="$TMP_DIR/stack-started-at"
EVENT_LOG_FILE="$TMP_DIR/oom-events.log"
EVENT_MONITOR_PID_FILE="$TMP_DIR/oom-event-monitor.pid"
EVENT_MONITOR_LOG="$TMP_DIR/oom-event-monitor.log"
KEY_VOLUME_METADATA_FILE="$TMP_DIR/key-volume-metadata.txt"
EVENT_MONITOR_PID=
EVENT_MONITOR_TOKEN=
COMPOSE_READY=0

[[ $EUID -eq 0 ]] || {
  printf 'Lima full-stack memory probe must run as root to match production fixture ownership\n' >&2
  exit 1
}

# The report carries only cgroup counters. The job summary and artifact steps run
# as the runner user, so it must stay readable after this root-only script exits,
# including when the step is killed by its timeout.
mkdir -p "$(dirname "$REPORT_FILE")"
: > "$REPORT_FILE"
chmod 0644 "$REPORT_FILE"

compose() {
  env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
    -u POSTGRES_PASSWORD -u TG_PUBLIC_LINK_PREFIX -u TG_FRAGMENT_LINK_HOST \
    -u TG_AUTHKEY_ENC_KEY -u TG_REGISTRATION -u TG_PUBLIC_REGISTRATION \
    -u TG_ADVERTISE_DEMO_GUEST_SIGN_UP -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY \
    -u TEAGRAM_DEMO_IMAGE_REF \
    docker compose --env-file "$TMP_DIR/lima.env" --project-directory "$FIXTURE_ROOT" \
      --file "$FIXTURE_ROOT/deploy/teagram-demo/lima/compose.yaml" \
      --file "$TMP_DIR/override.yaml" --project-name "$PROJECT" "$@"
}

stop_event_monitor() {
  local status=0 child_status=0
  [[ -n $EVENT_MONITOR_PID ]] || return 0
  if "$FIXTURE_ROOT/deploy/teagram-demo/lima/oom-event-monitor-control.py" \
    stop "$EVENT_MONITOR_PID" "$EVENT_MONITOR_TOKEN" 5; then
    status=0
  else
    status=$?
  fi
  if wait "$EVENT_MONITOR_PID"; then
    child_status=0
  else
    child_status=$?
  fi
  EVENT_MONITOR_PID=
  EVENT_MONITOR_TOKEN=
  rm -f -- "$EVENT_MONITOR_PID_FILE"
  if ((status != 0 || child_status != 0)); then
    printf 'Lima OOM event monitor did not stop cleanly (stop=%s exit=%s)\n' \
      "$status" "$child_status" >&2
    return 1
  fi
}

cleanup() {
  local rc=$?
  trap - EXIT
  if ((rc != 0)) && ((COMPOSE_READY)); then
    compose ps --all >&2 || true
    compose logs --no-color --tail 80 postgres migrate teagramd turnstile-egress \
      haproxy edge cloudflared ci-tunnel-proxy >&2 || true
  fi
  if ! stop_event_monitor; then
    ((rc != 0)) || rc=1
  fi
  if ((COMPOSE_READY)); then
    compose down --volumes --remove-orphans || rc=1
  fi
  if docker volume inspect "${PROJECT}_tgkey" >/dev/null 2>&1; then
    docker volume rm "${PROJECT}_tgkey" >/dev/null || rc=1
  fi
  rm -rf -- "$TMP_DIR"
  exit "$rc"
}
trap cleanup EXIT

for tool in docker openssl python3 awk install stat sed grep tail date sleep; do
  command -v "$tool" >/dev/null 2>&1 || {
    printf 'required command is missing: %s\n' "$tool" >&2
    exit 1
  }
done
docker info >/dev/null 2>&1 || {
  printf 'Docker Engine is unavailable\n' >&2
  exit 1
}
docker compose version --short >/dev/null 2>&1 || {
  printf 'Docker Compose v2 is unavailable\n' >&2
  exit 1
}
docker image inspect teagramd:local >/dev/null 2>&1 || {
  printf 'the built teagramd:local image is unavailable\n' >&2
  exit 1
}
docker image inspect "$BUSYBOX_IMAGE" >/dev/null 2>&1 || {
  printf 'the pinned BusyBox probe image is unavailable\n' >&2
  exit 1
}

mkdir -p "$FIXTURE_ROOT/deploy" "$SECRETS_DIR/demo-accounts" \
  "$TMP_DIR/public-client" "$TMP_DIR/blob-data" "$RUNTIME_DIR/tmp"
cp -a -- "$REPO_ROOT/deploy/teagram-demo" "$FIXTURE_ROOT/deploy/teagram-demo"
cp -a -- "$REPO_ROOT/migrations" "$FIXTURE_ROOT/migrations"
install -d -o root -g root -m 0755 "$FIXTURE_ROOT/.state"
install -d -o 65532 -g 65532 -m 0700 "$TMP_DIR/blob-data"
install -d -o 584792 -g 584792 -m 1777 "$RUNTIME_DIR/tmp/turnstile-egress"
install -d -o root -g root -m 1777 "$RUNTIME_DIR/tmp/haproxy" "$RUNTIME_DIR/tmp/edge"
install -d -o 99 -g 99 -m 0700 "$RUNTIME_DIR/haproxy-run"
install -d -o root -g root -m 0700 "$SECRETS_DIR" "$SECRETS_DIR/demo-accounts"

printf 'fixture-turnstile-secret-%s\n' "$(openssl rand -hex 16)" \
  > "$SECRETS_DIR/turnstile-secret-key"
printf 'fixture-qa-bypass-token-%s\n' "$(openssl rand -hex 16)" \
  > "$SECRETS_DIR/turnstile-qa-bypass-token"
chown root:root "$SECRETS_DIR/turnstile-secret-key" "$SECRETS_DIR/turnstile-qa-bypass-token"
chmod 0600 "$SECRETS_DIR/turnstile-secret-key" "$SECRETS_DIR/turnstile-qa-bypass-token"

TUNNEL_TOKEN=$(python3 - <<'PY'
import base64
import json
import secrets
import uuid

credentials = {
    "a": secrets.token_hex(16),
    "s": base64.b64encode(secrets.token_bytes(32)).decode("ascii"),
    "t": str(uuid.uuid4()),
}
print(base64.b64encode(json.dumps(credentials, separators=(",", ":")).encode()).decode())
PY
)
printf 'TUNNEL_TOKEN=%s\n' "$TUNNEL_TOKEN" > "$SECRETS_DIR/cloudflared.env"
chown root:root "$SECRETS_DIR/cloudflared.env"
chmod 0600 "$SECRETS_DIR/cloudflared.env"

POSTGRES_PASSWORD=$(openssl rand -hex 32)
AUTHKEY_ENC_KEY=$(openssl rand -hex 32)
cat > "$TMP_DIR/lima.env" <<ENV
POSTGRES_PASSWORD=$POSTGRES_PASSWORD
TG_PUBLIC_LINK_PREFIX=https://demo.teagram.io/
TG_FRAGMENT_LINK_HOST=demo.teagram.io
TG_AUTHKEY_ENC_KEY=$AUTHKEY_ENC_KEY
TEAGRAM_DEMO_TURNSTILE_SITE_KEY=fixture-site-key
TEAGRAM_DEMO_IMAGE_REF=ghcr.io/teagramhq/teagram-server-demo@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
TG_RSA_KEY_FINGERPRINT=0
TEAGRAM_DEMO_SECRETS_DIR=$SECRETS_DIR
TEAGRAM_DEMO_EDGE_BIND=127.0.0.1:0
ENV
chown root:root "$TMP_DIR/lima.env"
chmod 0600 "$TMP_DIR/lima.env"

export DEMO_DEPLOY_TARGET=lima TEAGRAM_DEMO_VARIANT=lima
export TEAGRAM_DEMO_LIMA_ENV_FILE="$TMP_DIR/lima.env"
export TEAGRAM_DEMO_SECRETS_DIR="$SECRETS_DIR"
"$FIXTURE_ROOT/deploy/teagram-demo/init-demo.sh" --prepare-lima-runtime
sed -i 's#^TEAGRAM_DEMO_IMAGE_REF=.*#TEAGRAM_DEMO_IMAGE_REF=teagramd:local#' "$TMP_DIR/lima.env"
chmod 0600 "$TMP_DIR/lima.env"

# Use the production secret-access function for the two files mounted by teagramd.
source "$FIXTURE_ROOT/deploy/teagram-demo/demo-common.sh"
demo_prepare_runtime_secret_access "$SECRETS_DIR/turnstile-secret-key"
demo_prepare_runtime_secret_access "$SECRETS_DIR/turnstile-qa-bypass-token"
demo_prepare_client_config_dir
[[ $(stat -c '%u:%g:%a' "$SECRETS_DIR") == 0:0:700 ]]
[[ $(stat -c '%u:%g:%a' "$SECRETS_DIR/turnstile-secret-key") == 0:65532:440 ]]
[[ $(stat -c '%u:%g:%a' "$SECRETS_DIR/turnstile-qa-bypass-token") == 0:65532:440 ]]
[[ $(stat -c '%u:%g:%a' "$SECRETS_DIR/cloudflared.env") == 0:0:600 ]]
[[ $(stat -c '%u:%g:%a' "$TMP_DIR/blob-data") == 65532:65532:700 ]]
[[ $(stat -c '%u:%g:%a' "$RUNTIME_DIR/tmp/turnstile-egress") == 584792:584792:1777 ]]
[[ $(stat -c '%u:%g:%a' "$RUNTIME_DIR/tmp/haproxy") == 0:0:1777 ]]
[[ $(stat -c '%u:%g:%a' "$RUNTIME_DIR/tmp/edge") == 0:0:1777 ]]
[[ $(stat -c '%u:%g:%a' "$RUNTIME_DIR/haproxy-run") == 99:99:700 ]]

docker volume create --label "com.docker.compose.project=$PROJECT" \
  --label com.docker.compose.volume=tgkey "${PROJECT}_tgkey" >/dev/null

cat > "$TMP_DIR/override.yaml" <<YAML
services:
  migrate:
    entrypoint: ["/bin/sh", "/tmp/migrate-memory-probe.sh"]
    volumes:
      - type: bind
        source: $FIXTURE_ROOT/deploy/teagram-demo/lima/migrate-memory-probe.sh
        target: /tmp/migrate-memory-probe.sh
        read_only: true
  teagramd:
    environment:
      TG_REGISTRATION: closed
      TG_PUBLIC_REGISTRATION: closed
      TG_ADVERTISE_DEMO_GUEST_SIGN_UP: "false"
    volumes:
      - type: bind
        source: $TMP_DIR/blob-data
        target: /var/lib/teagramd-blobs
        bind:
          create_host_path: false
  turnstile-egress:
    volumes:
      - type: bind
        source: $RUNTIME_DIR/tmp/turnstile-egress
        target: /tmp
        bind:
          create_host_path: false
  haproxy:
    volumes:
      - type: bind
        source: $RUNTIME_DIR/tmp/haproxy
        target: /tmp
        bind:
          create_host_path: false
      - type: bind
        source: $RUNTIME_DIR/haproxy-run
        target: /run/haproxy
        bind:
          create_host_path: false
  edge:
    volumes:
      - type: bind
        source: $RUNTIME_DIR/tmp/edge
        target: /tmp
        bind:
          create_host_path: false
  ci-tunnel-proxy:
    image: $NGINX_IMAGE
    user: "101:101"
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    mem_limit: 7m
    memswap_limit: 7m
    cpus: "0.25"
    pids_limit: 64
    depends_on:
      edge:
        condition: service_started
    command:
      - nginx
      - -c
      - /etc/nginx/nginx.conf
      - -g
      - daemon off;
    volumes:
      - type: bind
        source: $FIXTURE_ROOT/deploy/teagram-demo/lima/ci-tunnel-fixture.conf
        target: /etc/nginx/nginx.conf
        read_only: true
    healthcheck:
      test: ["CMD", "wget", "-q", "-O", "/dev/null", "http://127.0.0.1:8080/ready"]
    networks: [edge]
networks:
  edge:
    internal: true
YAML
COMPOSE_READY=1

docker run --rm --network none --user 0:0 --cap-drop ALL --cap-add CHOWN \
  --mount "type=volume,source=${PROJECT}_tgkey,target=/var/lib/teagramd" \
  --entrypoint /bin/sh "$POSTGRES_IMAGE" -ec \
  'chmod 0700 /var/lib/teagramd && chown 65532:65532 /var/lib/teagramd'
identity_output=$(docker run --rm --network none --read-only --user 65532:65532 --cap-drop ALL \
  --mount "type=volume,source=${PROJECT}_tgkey,target=/var/lib/teagramd" \
  teagramd:local bootstrap-identity)
fingerprint=$(sed -n 's/.*fingerprint=\(-\{0,1\}[0-9][0-9]*\).*/\1/p' <<<"$identity_output")
[[ $fingerprint =~ ^-?[0-9]+$ ]] || {
  printf 'could not parse disposable server identity fingerprint\n' >&2
  exit 1
}
sed -i "s/^TG_RSA_KEY_FINGERPRINT=0$/TG_RSA_KEY_FINGERPRINT=$fingerprint/" "$TMP_DIR/lima.env"
chmod 0600 "$TMP_DIR/lima.env"

verify_key_volume() {
  local metadata
  metadata=$(docker run --rm --network none --read-only --user 65532:65532 --cap-drop ALL \
    --mount "type=volume,source=${PROJECT}_tgkey,target=/var/lib/teagramd,readonly" \
    --entrypoint /bin/sh "$POSTGRES_IMAGE" -ec '
      check_metadata() {
        expected=$1
        path=$2
        if ! actual=$(stat -c "%u:%g:%a" "$path"); then
          printf "key volume metadata unavailable: expected uid:gid:mode=%s path=%s\n" "$expected" "$path" >&2
          return 1
        fi
        if [ "$actual" != "$expected" ]; then
          printf "key volume metadata mismatch: expected uid:gid:mode=%s actual=%s path=%s\n" "$expected" "$actual" "$path" >&2
          return 1
        fi
      }
      check_metadata 65532:65532:700 /var/lib/teagramd
      check_metadata 65532:65532:600 /var/lib/teagramd/server_key.pem
      stat -c "%u:%g:%a" /var/lib/teagramd /var/lib/teagramd/server_key.pem
    ')
  [[ $metadata == $'65532:65532:700\n65532:65532:600' ]] || {
    printf 'key volume metadata output was not canonical: %s\n' "$metadata" >&2
    return 1
  }
  printf '%s\n' "$metadata" > "$KEY_VOLUME_METADATA_FILE"
}
verify_key_volume
compose config --quiet
compose config --format json > "$TMP_DIR/rendered-compose.json"
CI_TUNNEL_CONFIG="$FIXTURE_ROOT/deploy/teagram-demo/lima/ci-tunnel-fixture.conf"
python3 - "$TMP_DIR/rendered-compose.json" "$NGINX_IMAGE" <<'PY'
import json
import sys


with open(sys.argv[1], encoding="utf-8") as rendered_file:
    config = json.load(rendered_file)
expected_connector_image = sys.argv[2]

environment = config["services"]["teagramd"]["environment"]
expected = {
    "TG_REGISTRATION": "closed",
    "TG_PUBLIC_REGISTRATION": "closed",
    "TG_ADVERTISE_DEMO_GUEST_SIGN_UP": "false",
}
for key, value in expected.items():
    actual = environment.get(key)
    if actual != value:
        raise SystemExit(
            f"CI connector fixture must set {key}={value}, got {actual!r}"
        )

cloudflared = config["services"]["cloudflared"]
if not cloudflared["image"].startswith("cloudflare/cloudflared:"):
    raise SystemExit("CI memory probe must run the pinned production cloudflared image")
if cloudflared["healthcheck"]["test"] != [
    "CMD", "cloudflared", "tunnel", "--metrics", "127.0.0.1:20241", "ready"
]:
    raise SystemExit("CI memory probe must retain the production cloudflared readiness check")
if config["networks"]["edge"].get("internal") is not True:
    raise SystemExit("CI cloudflared network must block outbound tunnel connections")
if "edge" not in cloudflared.get("networks", []):
    raise SystemExit("CI Cloudflared must run on the isolated edge network")

connector = config["services"]["ci-tunnel-proxy"]
if connector["image"] != expected_connector_image:
    raise SystemExit("CI tunnel connector fixture must use its pinned local proxy image")
if connector["mem_limit"] != "7340032" or connector["memswap_limit"] != "7340032":
    raise SystemExit("CI tunnel proxy must use its separate 7 MiB test-only limit")
if "edge" not in connector.get("networks", []):
    raise SystemExit("CI tunnel proxy must share the isolated edge network")
if connector.get("depends_on", {}).get("edge", {}).get("condition") != "service_started":
    raise SystemExit("CI tunnel proxy must wait until edge has a DNS record")
long_running_limit = sum(
    int(service["mem_limit"])
    for name, service in config["services"].items()
    if name != "migrate"
)
if long_running_limit != 200 * 1024 * 1024:
    raise SystemExit(f"CI long-running Compose limits must total 200 MiB, got {long_running_limit}")
if connector["healthcheck"]["test"] != [
    "CMD", "wget", "-q", "-O", "/dev/null", "http://127.0.0.1:8080/ready"
]:
    raise SystemExit("CI tunnel connector readiness must probe its origin route")
PY
grep -Fq 'proxy_pass http://edge:8080/healthz;' "$CI_TUNNEL_CONFIG" || {
  printf 'CI tunnel connector fixture must proxy readiness and health through edge\n' >&2
  exit 1
}
python3 "$REPO_ROOT/.github/scripts/write-lima-blob-mode-fixture.py" \
  --checkout "$FIXTURE_ROOT" \
  --rendered-compose "$TMP_DIR/rendered-compose.json" \
  --expected-blob-source "$TMP_DIR/blob-data" \
  --key-volume-metadata "$KEY_VOLUME_METADATA_FILE"
python3 "$REPO_ROOT/.github/scripts/write-lima-blob-mode-fixture.py" \
  --validate-only \
  --checkout "$FIXTURE_ROOT" \
  --rendered-compose "$TMP_DIR/rendered-compose.json" \
  --expected-blob-source "$TMP_DIR/blob-data" \
  --key-volume-metadata "$KEY_VOLUME_METADATA_FILE" >/dev/null

start_event_monitor() {
  local started_at=$1 deadline
  EVENT_MONITOR_TOKEN=$(< /proc/sys/kernel/random/uuid)
  [[ $EVENT_MONITOR_TOKEN =~ ^[0-9a-f-]{36}$ ]] || {
    printf 'could not create a Lima OOM monitor identity\n' >&2
    return 1
  }
  printf '%s\n' "$started_at" > "$EVENT_START_FILE"
  printf 'START %s\n' "$started_at" > "$EVENT_LOG_FILE"
  chmod 0600 "$EVENT_START_FILE" "$EVENT_LOG_FILE"
  TEAGRAM_DEMO_COMPOSE_PROJECT_NAME="$PROJECT" \
    TEAGRAM_DEMO_TEST_EVENT_SINCE_FILE="$EVENT_START_FILE" \
    TEAGRAM_DEMO_TEST_OOM_EVENT_LOG="$EVENT_LOG_FILE" \
    TEAGRAM_DEMO_OOM_MONITOR_TOKEN="$EVENT_MONITOR_TOKEN" \
    bash "$FIXTURE_ROOT/deploy/teagram-demo/lima/record-oom-events.sh" \
      > "$EVENT_MONITOR_LOG" 2>&1 &
  EVENT_MONITOR_PID=$!
  printf '%s %s\n' "$EVENT_MONITOR_PID" "$EVENT_MONITOR_TOKEN" > "$EVENT_MONITOR_PID_FILE"
  chmod 0600 "$EVENT_MONITOR_PID_FILE"
  deadline=$((SECONDS + 15))
  while ((SECONDS < deadline)); do
    if grep -Fqx "READY $started_at $EVENT_MONITOR_TOKEN" "$EVENT_LOG_FILE"; then
      "$FIXTURE_ROOT/deploy/teagram-demo/lima/oom-event-monitor-control.py" \
        check "$EVENT_MONITOR_PID" "$EVENT_MONITOR_TOKEN"
      printf 'MONITOR %s\n' "$started_at" >> "$EVENT_LOG_FILE"
      return 0
    fi
    if ! "$FIXTURE_ROOT/deploy/teagram-demo/lima/oom-event-monitor-control.py" \
      check "$EVENT_MONITOR_PID" "$EVENT_MONITOR_TOKEN" >/dev/null 2>&1; then
      break
    fi
    sleep 1
  done
  cat "$EVENT_MONITOR_LOG" >&2
  printf 'Docker OOM event monitor did not confirm its subscription\n' >&2
  return 1
}

verify_scenario() {
  local scenario=$1
  printf '\nLima cgroup memory checkpoint: %s\n' "$scenario" | tee -a "$REPORT_FILE"
  TEAGRAM_DEMO_COMPOSE_PROJECT_NAME="$PROJECT" \
    TEAGRAM_DEMO_MEMORY_SCENARIO="$scenario" \
    TEAGRAM_DEMO_LIMA_ENV_FILE="$TMP_DIR/lima.env" \
    TEAGRAM_DEMO_SECRETS_DIR="$SECRETS_DIR" \
    TEAGRAM_DEMO_TEST_EVENT_SINCE_FILE="$EVENT_START_FILE" \
    TEAGRAM_DEMO_TEST_OOM_EVENT_LOG="$EVENT_LOG_FILE" \
    TEAGRAM_DEMO_TEST_EVENT_MONITOR_PID_FILE="$EVENT_MONITOR_PID_FILE" \
    TEAGRAM_DEMO_TEST_EVENT_MONITOR_CONTROL="$FIXTURE_ROOT/deploy/teagram-demo/lima/oom-event-monitor-control.py" \
    TEAGRAM_DEMO_TEST_RUNTIME_FIXTURE="$TMP_DIR" \
    TEAGRAM_DEMO_TEST_EXPECT_CLOUDFLARED_NOT_READY=1 \
    bash "$FIXTURE_ROOT/deploy/teagram-demo/lima/verify-runtime.sh" \
    | tee -a "$REPORT_FILE"
}

# Probe the origin through a CI-controlled connector proxy. Its /ready check
# only succeeds while the edge /healthz route is reachable. The real Cloudflared
# container runs on the internal edge network with a synthetic token, so it
# cannot establish a tunnel or expose this disposable fixture publicly.
probe_frontdoor() {
  local attempt max_attempts=30
  for ((attempt = 1; attempt <= max_attempts; attempt++)); do
    if docker run --rm --network "${PROJECT}_edge" "$BUSYBOX_IMAGE" \
      wget -q -O /dev/null -T 3 http://ci-tunnel-proxy:8080/healthz; then
      return 0
    fi
    sleep 2
  done
  printf 'CI tunnel connector /healthz was unreachable after %s attempts\n' \
    "$max_attempts" >&2
  return 1
}

verify_migration_probe() {
  local line
  local -a lines
  mapfile -t lines < <(compose logs --no-color --no-log-prefix migrate 2>/dev/null | sed -n '/^migrate peak=/p')
  ((${#lines[@]} == 1)) || {
    printf 'expected one migration cgroup memory measurement, found %s\n' "${#lines[@]}" >&2
    return 1
  }
  line=${lines[0]}
  verify_migration_probe_line "$line" | tee -a "$REPORT_FILE"
}

cat > "$REPORT_FILE" <<REPORT
Lima full-stack cgroup memory report
revision=${TEAGRAMD_SOURCE_REVISION:-$(git -C "$REPO_ROOT" rev-parse HEAD)}
project=$PROJECT
REPORT
chmod 0644 "$REPORT_FILE"

started_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
start_event_monitor "$started_at"
printf 'Starting Lima Compose stack with production services and isolated CI fixtures\n'
compose up --detach
verify_key_volume
probe_frontdoor
verify_scenario first-start
verify_migration_probe

printf 'Lima full-stack first start, OOM, and memory checks passed\n' \
  | tee -a "$REPORT_FILE"
