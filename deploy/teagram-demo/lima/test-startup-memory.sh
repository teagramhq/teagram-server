#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -P "$SCRIPT_DIR/../../.." && pwd)
POSTGRES_IMAGE=mirror.gcr.io/library/postgres:18-alpine@sha256:d8703cd7fba306b9fec9268ecedfa8a966846c053036a60e3635791957eb2f66
BUSYBOX_IMAGE=${BUSYBOX_IMAGE:-ghcr.io/teagramhq/teagram-server-busybox:1.37@sha256:bdf57e528e45e4433820e045b29b4597825a1c9e38353532d90a01445013f82e}
IDLE_SECONDS=${LIMA_STARTUP_MEMORY_IDLE_SECONDS:-15}
PROJECT="teagram-lima-memory-$(date +%s)-$$-${RANDOM}"
TMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/teagram-lima-memory.XXXXXX")
FIXTURE_ROOT="$TMP_DIR/checkout"
SECRETS_DIR="$TMP_DIR/secrets"
RUNTIME_DIR="$TMP_DIR/runtime"
REPORT_FILE=${LIMA_STARTUP_MEMORY_REPORT:-$TMP_DIR/lima-memory-report.txt}
EVENT_START_FILE="$TMP_DIR/stack-started-at"
EVENT_LOG_FILE="$TMP_DIR/oom-events.log"
EVENT_MONITOR_PID_FILE="$TMP_DIR/oom-event-monitor.pid"
EVENT_MONITOR_LOG="$TMP_DIR/oom-event-monitor.log"
EVENT_MONITOR_PID=
EVENT_MONITOR_TOKEN=
COMPOSE_READY=0

[[ $IDLE_SECONDS =~ ^[0-9]+$ ]] || {
  printf 'LIMA_STARTUP_MEMORY_IDLE_SECONDS must be an integer\n' >&2
  exit 2
}
[[ $EUID -eq 0 ]] || {
  printf 'Lima full-stack memory probe must run as root to match production fixture ownership\n' >&2
  exit 1
}

mkdir -p "$(dirname "$REPORT_FILE")"
: > "$REPORT_FILE"
chmod 0600 "$REPORT_FILE"

compose() {
  env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
    -u POSTGRES_PASSWORD -u TG_PUBLIC_LINK_PREFIX -u TG_FRAGMENT_LINK_HOST \
    -u TG_AUTHKEY_ENC_KEY -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY \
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
      haproxy edge cloudflared >&2 || true
  fi
  if ! stop_event_monitor; then
    ((rc != 0)) || rc=1
  fi
  if ((COMPOSE_READY)); then
    compose down --volumes --remove-orphans || rc=1
  fi
  for volume in "${PROJECT}_tgkey" "${PROJECT}_tgblobs"; do
    if docker volume inspect "$volume" >/dev/null 2>&1; then
      docker volume rm "$volume" >/dev/null || rc=1
    fi
  done
  rm -rf -- "$TMP_DIR"
  exit "$rc"
}
trap cleanup EXIT

for tool in docker openssl python3 awk install stat sed grep date sleep; do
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

python3 - "$SECRETS_DIR/cloudflared.env" <<'PY'
import base64
import json
import pathlib
import secrets
import sys
import uuid

payload = {
    "a": "00000000000000000000000000000000",
    "s": base64.b64encode(secrets.token_bytes(32)).decode("ascii"),
    "t": str(uuid.UUID("00000000-0000-4000-8000-000000000001")),
}
token = base64.b64encode(json.dumps(payload, separators=(",", ":")).encode()).decode("ascii")
pathlib.Path(sys.argv[1]).write_text(f"TUNNEL_TOKEN={token}\n", encoding="utf-8")
PY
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
docker volume create --label "com.docker.compose.project=$PROJECT" \
  --label com.docker.compose.volume=tgblobs "${PROJECT}_tgblobs" >/dev/null

python3 "$REPO_ROOT/.github/scripts/write-lima-blob-mode-fixture.py" \
  --checkout "$FIXTURE_ROOT" --blob-volume "${PROJECT}_tgblobs"
python3 "$FIXTURE_ROOT/deploy/teagram-demo/blob-mode/blob-mode-state.py" authority \
  --state-dir "$FIXTURE_ROOT/.state/blob-mode" \
  --report-root "$FIXTURE_ROOT/.state/teagram-demo/reports" >/dev/null

cat > "$TMP_DIR/migrate-memory-probe.sh" <<'SH'
#!/bin/sh
set -u
/atlas "$@" &
child=$!
set +e
wait "$child"
exit_code=$?
set -e

if [ -r /sys/fs/cgroup/memory.peak ] && [ -r /sys/fs/cgroup/memory.max ] && [ -r /sys/fs/cgroup/memory.events ]; then
  peak=$(cat /sys/fs/cgroup/memory.peak)
  limit=$(cat /sys/fs/cgroup/memory.max)
  oom_kill=$(awk '$1 == "oom_kill" { print $2 }' /sys/fs/cgroup/memory.events)
elif [ -r /sys/fs/cgroup/memory/memory.max_usage_in_bytes ] && [ -r /sys/fs/cgroup/memory/memory.limit_in_bytes ] && [ -r /sys/fs/cgroup/memory/memory.oom_control ]; then
  peak=$(cat /sys/fs/cgroup/memory/memory.max_usage_in_bytes)
  limit=$(cat /sys/fs/cgroup/memory/memory.limit_in_bytes)
  oom_kill=$(awk '$1 == "oom_kill" { print $2 }' /sys/fs/cgroup/memory/memory.oom_control)
else
  echo 'migration memory cgroup counters are unavailable' >&2
  exit 2
fi
case "$peak:$limit:$oom_kill" in
  *[!0-9:]*|:*|*:) echo 'migration memory cgroup counters are invalid' >&2; exit 2 ;;
esac
headroom=$((limit - peak))
printf 'migrate peak=%s bytes limit=%s bytes headroom=%s bytes oom_kill=%s exit=%s\n' \
  "$peak" "$limit" "$headroom" "$oom_kill" "$exit_code"
exit "$exit_code"
SH
chmod 0644 "$TMP_DIR/migrate-memory-probe.sh"

cat > "$TMP_DIR/override.yaml" <<YAML
services:
  migrate:
    entrypoint: ["/bin/sh", "/tmp/migrate-memory-probe.sh"]
    volumes:
      - type: bind
        source: $TMP_DIR/migrate-memory-probe.sh
        target: /tmp/migrate-memory-probe.sh
        read_only: true
  teagramd:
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
  demo-seed:
    image: teagramd:local
    profiles: [memory-test]
    entrypoint: ["/usr/local/bin/demo-seed"]
    user: "0:0"
    read_only: true
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    mem_limit: 256m
    memswap_limit: 256m
    cpus: "0.5"
    pids_limit: 128
    environment:
      GOMAXPROCS: "1"
      GOMEMLIMIT: 192MiB
      TG_DEMO_GENERAL_CHAT_ENABLED: "true"
    volumes:
      - type: bind
        source: $FIXTURE_ROOT/.state/teagram-demo/public-client/client
        target: /run/teagram-demo/client.json
        read_only: true
      - type: bind
        source: $SECRETS_DIR/seed-owner-password
        target: /run/secrets/seed-owner-password
        read_only: true
      - type: bind
        source: $SECRETS_DIR/seed-owner.session
        target: /run/secrets/seed-owner.session
      - type: bind
        source: $SECRETS_DIR/demo-accounts
        target: /run/secrets/demo-accounts
    networks: [backend]
volumes:
  tgblobs:
    name: ${PROJECT}_tgblobs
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
  docker run --rm --network none --read-only --user 65532:65532 --cap-drop ALL \
    --mount "type=volume,source=${PROJECT}_tgkey,target=/var/lib/teagramd,readonly" \
    --entrypoint /bin/sh "$POSTGRES_IMAGE" -ec '
      test "$(stat -c "%u:%g:%a" /var/lib/teagramd)" = "65532:65532:700"
      test "$(stat -c "%u:%g:%a" /var/lib/teagramd/server_key.pem)" = "65532:65532:600"
    '
}
verify_key_volume
compose config --quiet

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
    bash "$FIXTURE_ROOT/deploy/teagram-demo/lima/verify-runtime.sh" \
    | tee -a "$REPORT_FILE"
}

# The edge container has no healthcheck: it is capped at 6 MiB, and a
# `docker exec` into it OOM-kills runc before the probe starts. Production
# checks /healthz from outside too, so probe it from the edge network and
# allow nginx a moment to listen after Compose reports the container running.
probe_frontdoor() {
  local attempt
  for attempt in 1 2 3 4 5 6 7 8 9 10; do
    if docker run --rm --network "${PROJECT}_edge" "$BUSYBOX_IMAGE" \
      wget -q -O /dev/null -T 3 http://edge:8080/healthz; then
      return 0
    fi
    sleep 2
  done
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
  [[ $line =~ ^migrate\ peak=([0-9]+)\ bytes\ limit=([0-9]+)\ bytes\ headroom=(-?[0-9]+)\ bytes\ oom_kill=([0-9]+)\ exit=([0-9]+)$ ]] || {
    printf 'migration cgroup memory measurement is malformed: %s\n' "$line" >&2
    return 1
  }
  local peak=${BASH_REMATCH[1]} limit=${BASH_REMATCH[2]} headroom=${BASH_REMATCH[3]}
  local oom_kill=${BASH_REMATCH[4]} exit_code=${BASH_REMATCH[5]}
  ((limit == 128 * 1024 * 1024 && oom_kill == 0 && exit_code == 0 && headroom >= 2 * 1024 * 1024)) || {
    printf 'migration memory probe failed its cap, headroom, OOM, or exit gate\n' >&2
    return 1
  }
  printf 'scenario=first-start service=migrate peak=%s bytes limit=%s bytes headroom=%s bytes oom_kill=%s exit=%s\n' \
    "$peak" "$limit" "$headroom" "$oom_kill" "$exit_code" \
    | tee -a "$REPORT_FILE"
}

cat > "$REPORT_FILE" <<REPORT
Lima full-stack cgroup memory report
revision=${TEAGRAMD_SOURCE_REVISION:-$(git -C "$REPO_ROOT" rev-parse HEAD)}
idle_seconds=$IDLE_SECONDS
project=$PROJECT
REPORT
chmod 0600 "$REPORT_FILE"

started_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
start_event_monitor "$started_at"
printf 'Starting Lima Compose stack with production service limits and prepared fixtures\n'
compose up --detach --wait --wait-timeout 240
verify_key_volume
probe_frontdoor
verify_scenario first-start
verify_migration_probe

DEMO_SEED_SECRET_DIR="$SECRETS_DIR"
DEMO_TURNSTILE_QA_BYPASS_FILE="$SECRETS_DIR/turnstile-qa-bypass-token"
DEMO_SEED_PASSWORD_FILE="$SECRETS_DIR/seed-owner-password"
DEMO_SEED_OWNER_SESSION_FILE="$SECRETS_DIR/seed-owner.session"
DEMO_SEED_ACCOUNT_DIR="$SECRETS_DIR/demo-accounts"
DEMO_SEED_OWNER_MARKER="$SECRETS_DIR/seed-owner-created"
demo_seed_owner_admin_command() {
  local active_server=$1
  shift
  compose exec -T --user 0:65532 "$active_server" \
    /usr/local/bin/teagramd admin "$@"
}
compose exec -T teagramd /usr/local/bin/teagramd client-config \
  > "$FIXTURE_ROOT/.state/teagram-demo/public-client/client"
chown root:root "$FIXTURE_ROOT/.state/teagram-demo/public-client/client"
chmod 0644 "$FIXTURE_ROOT/.state/teagram-demo/public-client/client"
demo_prepare_seed_owner "$TMP_DIR"

compose --profile memory-test run --rm --no-deps --pull never demo-seed \
  --seed --endpoint teagramd:2443 --owner-username demo_seed_owner
probe_frontdoor
verify_scenario after-seed

compose --profile memory-test run --rm --no-deps --pull never demo-seed \
  --seed --endpoint teagramd:2443 --owner-username demo_seed_owner
probe_frontdoor
verify_scenario after-reseed

if ((IDLE_SECONDS > 0)); then
  printf '\nKeeping the complete Lima stack idle for %s seconds\n' "$IDLE_SECONDS"
  sleep "$IDLE_SECONDS"
fi
probe_frontdoor
verify_scenario "after-idle-${IDLE_SECONDS}s"
printf 'Lima full-stack startup, seed, reseed, idle, OOM, and memory checks passed\n' \
  | tee -a "$REPORT_FILE"
