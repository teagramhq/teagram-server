#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -P "$SCRIPT_DIR/../../.." && pwd)
MODE=first-start
case "${1:-}" in
  '') ;;
  --reseed) MODE=reseed ;;
  --idle-soak) MODE=idle-soak ;;
  *)
    printf 'usage: %s [--reseed|--idle-soak]\n' "${0##*/}" >&2
    exit 2
    ;;
esac
(( $# <= 1 )) || {
  printf 'usage: %s [--reseed|--idle-soak]\n' "${0##*/}" >&2
  exit 2
}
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
SEED_PID=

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
  local -a compose_args=(
    --env-file "$TMP_DIR/lima.env"
    --project-directory "$FIXTURE_ROOT"
    --file "$FIXTURE_ROOT/deploy/teagram-demo/lima/compose.yaml"
    --file "$TMP_DIR/override.yaml"
  )
  if [[ -f $TMP_DIR/seed-override.yaml ]]; then
    compose_args+=(--file "$TMP_DIR/seed-override.yaml")
  fi
  if [[ -n "${TEAGRAM_COMPOSE_HUB_FALLBACK_FILE:-}" ]]; then
    # The shared fallback includes services outside this Lima stack.
    compose_args+=(--file "$FIXTURE_ROOT/deploy/teagram-demo/lima/compose.hub-fallback.yml")
  fi
  env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
    -u POSTGRES_PASSWORD -u TG_PUBLIC_LINK_PREFIX -u TG_FRAGMENT_LINK_HOST \
    -u TG_AUTHKEY_ENC_KEY -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY \
    -u TEAGRAM_DEMO_IMAGE_REF \
    docker compose "${compose_args[@]}" --project-name "$PROJECT" "$@"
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
  local rc=$? seed_status=0
  trap - EXIT
  if ((rc != 0)) && ((COMPOSE_READY)); then
    compose ps --all >&2 || true
    compose logs --no-color --tail 80 postgres migrate teagramd turnstile-egress \
      haproxy edge >&2 || true
  fi
  if ! stop_event_monitor; then
    ((rc != 0)) || rc=1
  fi
  if ((COMPOSE_READY)); then
    compose down --volumes --remove-orphans || rc=1
  fi
  if [[ -n $SEED_PID ]]; then
    if kill -0 "$SEED_PID" 2>/dev/null; then
      # This is only the Compose client, not the container. `compose down`
      # above has already stopped the project; force the client out so an
      # earlier Docker kill failure cannot leave cleanup waiting on demo-seed's
      # 15-minute context deadline.
      if ! kill -KILL "$SEED_PID"; then
        printf 'could not terminate demo-seed Compose client pid=%s during cleanup\n' \
          "$SEED_PID" >&2
        ((rc != 0)) || rc=1
      fi
    fi
    if wait "$SEED_PID"; then
      seed_status=0
    else
      seed_status=$?
    fi
    if ((seed_status != 0 && rc == 0)); then
      printf 'demo-seed Compose client exited during cleanup=%s\n' \
        "$seed_status" >&2
      rc=1
    fi
    SEED_PID=
  fi
  if docker volume inspect "${PROJECT}_tgkey" >/dev/null 2>&1; then
    docker volume rm "${PROJECT}_tgkey" >/dev/null || rc=1
  fi
  rm -rf -- "$TMP_DIR"
  exit "$rc"
}
trap cleanup EXIT

for tool in docker openssl python3 jq awk install stat sed grep tail date sleep; do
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
  "$TMP_DIR/public-client" "$TMP_DIR/data" "$RUNTIME_DIR/tmp"
cp -a -- "$REPO_ROOT/deploy/teagram-demo" "$FIXTURE_ROOT/deploy/teagram-demo"
sed -i "s#/srv/teagram-demo-blobs/data#$TMP_DIR/data#" \
  "$FIXTURE_ROOT/deploy/teagram-demo/lima/compose.yaml"
cp -a -- "$REPO_ROOT/migrations" "$FIXTURE_ROOT/migrations"
install -d -o root -g root -m 0755 "$FIXTURE_ROOT/.state"
install -d -o 65532 -g 65532 -m 0700 "$TMP_DIR/data"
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

# cloudflared is not started in CI; Compose still reads its env file.
printf 'TUNNEL_TOKEN=\n' > "$SECRETS_DIR/cloudflared.env"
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
[[ $(stat -c '%u:%g:%a' "$TMP_DIR/data") == 65532:65532:700 ]]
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
    volumes:
      - type: bind
        source: $TMP_DIR/data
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
YAML
COMPOSE_READY=1
# Resolve the image after applying the selected registry fallback.
POSTGRES_IMAGE=$(compose config --format json | jq -er '.services.postgres.image') || {
  printf 'could not resolve PostgreSQL image from the effective Lima Compose configuration\n' >&2
  exit 1
}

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
python3 - "$TMP_DIR/rendered-compose.json" <<'PY'
import json
import sys


with open(sys.argv[1], encoding="utf-8") as rendered_file:
    config = json.load(rendered_file)
long_running_limit = sum(
    int(service["mem_limit"])
    for name, service in config["services"].items()
    if name != "migrate"
)
if long_running_limit > 200 * 1024 * 1024:
    raise SystemExit(f"CI long-running Compose limits exceed 200 MiB, got {long_running_limit}")
PY
python3 "$FIXTURE_ROOT/deploy/teagram-demo/blob-mode/blob-mode-state.py" authority \
  --state-dir "$FIXTURE_ROOT/.state/blob-mode" \
  --report-root "$FIXTURE_ROOT/.state/teagram-demo/reports" >/dev/null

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
  local scenario=$1 sample=end-of-start
  [[ $scenario == first-start ]] || sample=$scenario
  printf '\nLima cgroup memory checkpoint: %s\n' "$scenario" | tee -a "$REPORT_FILE"
  TEAGRAM_DEMO_COMPOSE_PROJECT_NAME="$PROJECT" \
    TEAGRAM_DEMO_MEMORY_SCENARIO="$scenario" \
    TEAGRAM_DEMO_MEMORY_SAMPLE="$sample" \
    TEAGRAM_DEMO_LIMA_ENV_FILE="$TMP_DIR/lima.env" \
    TEAGRAM_DEMO_SECRETS_DIR="$SECRETS_DIR" \
    TEAGRAM_DEMO_TEST_EVENT_SINCE_FILE="$EVENT_START_FILE" \
    TEAGRAM_DEMO_TEST_OOM_EVENT_LOG="$EVENT_LOG_FILE" \
    TEAGRAM_DEMO_TEST_EVENT_MONITOR_PID_FILE="$EVENT_MONITOR_PID_FILE" \
    TEAGRAM_DEMO_TEST_EVENT_MONITOR_CONTROL="$FIXTURE_ROOT/deploy/teagram-demo/lima/oom-event-monitor-control.py" \
    TEAGRAM_DEMO_TEST_RUNTIME_FIXTURE="$TMP_DIR" \
    TEAGRAM_DEMO_TEST_OMIT_CLOUDFLARED=1 \
    bash "$FIXTURE_ROOT/deploy/teagram-demo/lima/verify-runtime.sh" \
    | tee -a "$REPORT_FILE"
}

# Cloudflared is left out of the CI start: it cannot hold a connected tunnel
# offline, and the post-deploy check on lima gates the real connector. Probe the
# origin from the edge network, and allow nginx a moment to listen.
probe_frontdoor() {
  local attempt max_attempts=30
  for ((attempt = 1; attempt <= max_attempts; attempt++)); do
    if docker run --rm --network "${PROJECT}_edge" "$BUSYBOX_IMAGE" \
      wget -q -O /dev/null -T 3 http://edge:8080/healthz; then
      return 0
    fi
    sleep 2
  done
  printf 'edge /healthz was unreachable after %s attempts\n' "$max_attempts" >&2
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

prepare_seed_fixture() {
  export DEMO_SEED_SECRET_DIR="$SECRETS_DIR"
  export DEMO_TURNSTILE_QA_BYPASS_FILE="$SECRETS_DIR/turnstile-qa-bypass-token"
  export DEMO_SEED_PASSWORD_FILE="$SECRETS_DIR/seed-owner-password"
  export DEMO_SEED_OWNER_SESSION_FILE="$SECRETS_DIR/seed-owner.session"
  export DEMO_SEED_ACCOUNT_DIR="$SECRETS_DIR/demo-accounts"
  export DEMO_SEED_OWNER_MARKER="$SECRETS_DIR/seed-owner-created"

  demo_seed_owner_admin_command() {
    local active_server=$1
    shift
    compose exec -T --user 0:65532 "$active_server" \
      /usr/local/bin/teagramd admin "$@"
  }

  # Match the private seed server profile; direct seed clients do not send PROXYv2.
  cat > "$TMP_DIR/seed-override.yaml" <<YAML
services:
  teagramd:
    environment:
      TG_UPLOADS_DISABLED: "false"
      TG_CLIENT_ADDR_TRUST: socket
      TG_CLIENT_ADDR_PROXY_CIDRS: ""
      HTTP_PROXY: ""
      HTTPS_PROXY: ""
      TG_TURNSTILE_SITE_KEY: ""
      TG_TURNSTILE_SECRET_KEY_FILE: ""
      TG_TURNSTILE_QA_BYPASS_TOKEN_FILE: ""
      TG_TURNSTILE_SIGNIN_ENABLED: "false"
      TG_RATE_LIMIT_SIGN_UP_IP: "32"
      TG_RATE_LIMIT_SIGN_UP_IP_WINDOW: 1h
      TG_RATE_LIMIT_SEND_CODE_IP: "256"
      TG_RATE_LIMIT_SEND_CODE_IP_WINDOW: 1h
      TG_RATE_LIMIT_SEND_CODE_IP_PHONES: "32"
      TG_RATE_LIMIT_GET_PASSWORD_IP: "256"
      TG_RATE_LIMIT_KEY_EXCHANGE_IP: "256"
      TG_RATE_LIMIT_KEY_EXCHANGE_IP_TAILNET: "256"
      TG_RATE_LIMIT_KEY_EXCHANGE_IP_WINDOW: 1h
      TG_RATE_LIMIT_SEND: "0"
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
YAML
  compose config --quiet
}

activate_seed_server() {
  compose up --detach --no-deps --force-recreate --wait --wait-timeout 240 teagramd
  compose exec -T teagramd /usr/local/bin/teagramd client-config \
    > "$FIXTURE_ROOT/.state/teagram-demo/public-client/client"
  chown root:root "$FIXTURE_ROOT/.state/teagram-demo/public-client/client"
  chmod 0644 "$FIXTURE_ROOT/.state/teagram-demo/public-client/client"
  demo_prepare_seed_owner "$TMP_DIR"
}

restore_production_server() {
  [[ -f $TMP_DIR/seed-override.yaml ]] || return 0
  rm -f -- "$TMP_DIR/seed-override.yaml"
  compose up --detach --no-deps --force-recreate --wait --wait-timeout 240 teagramd
}

# Prints the memory cgroup directory of the running postgres container.
postgres_cgroup_dir() {
  local id pid relative
  id=$(compose ps --quiet postgres) || return 1
  [[ -n $id ]] || return 1
  pid=$(docker inspect --format '{{.State.Pid}}' "$id") || return 1
  [[ $pid =~ ^[1-9][0-9]*$ ]] || return 1
  relative=$(awk -F: '$1 == "0" { print $3; exit }' "/proc/$pid/cgroup") || return 1
  [[ -n $relative && -d /sys/fs/cgroup$relative ]] || return 1
  printf '%s\n' "/sys/fs/cgroup$relative"
}

# One line of postgres cgroup counters. Only counters leave the host.
postgres_memory_line() {
  local cgroup=$1 seconds=$2 current events stat
  current=$(<"$cgroup/memory.current") || return 1
  events=$(tr '\n' ' ' <"$cgroup/memory.events") || return 1
  stat=$(awk '$1 == "anon" || $1 == "file" || $1 == "file_dirty" || $1 == "file_writeback" \
    || $1 == "shmem" || $1 == "kernel" || $1 == "slab_unreclaimable" { printf "%s=%s ", $1, $2 }' \
    "$cgroup/memory.stat") || return 1
  printf 'seed-sample t=%ss current=%s %s%s\n' "$seconds" "$current" "$stat" "$events"
}

# Per-process private memory with the postgres process title, which names the
# backend state (idle, SELECT, autovacuum worker) and nothing else.
postgres_process_lines() {
  local cgroup=$1 pid title
  while read -r pid; do
    [[ $pid =~ ^[1-9][0-9]*$ ]] || continue
    title=$(tr '\0' ' ' <"/proc/$pid/cmdline" 2>/dev/null | cut -c1-100) || continue
    awk -v pid="$pid" -v title="$title" '
      $1 == "RssAnon:" { anon = $2 } $1 == "RssShmem:" { shmem = $2 }
      END { printf "seed-process pid=%s rss_anon_kb=%s rss_shmem_kb=%s title=%s\n", pid, anon, shmem, title }
    ' "/proc/$pid/status" 2>/dev/null || continue
  done <"$cgroup/cgroup.procs"
}

seed_container_ids() {
  docker ps --quiet \
    --filter "label=com.docker.compose.project=$PROJECT" \
    --filter "label=com.docker.compose.service=demo-seed"
}

wait_seed_container_stopped() {
  local deadline=$((SECONDS + 15)) ids
  while ((SECONDS < deadline)); do
    if ! ids=$(seed_container_ids); then
      printf 'could not confirm demo-seed container stopped after Postgres exited\n' >&2
      return 1
    fi
    [[ -z $ids ]] && return 0
    sleep 1
  done
  printf 'demo-seed container still running after stop request: %s\n' "$ids" >&2
  return 1
}

kill_seed_container() {
  local ids id
  local -a container_ids=()
  if ! ids=$(seed_container_ids); then
    printf 'could not list demo-seed containers after Postgres exited\n' >&2
    return 1
  fi
  [[ -n $ids ]] || return 0
  while IFS= read -r id; do
    [[ -n $id ]] && container_ids+=("$id")
  done <<<"$ids"
  if ! docker kill "${container_ids[@]}" >/dev/null; then
    printf 'docker kill failed for demo-seed container(s): %s\n' "$ids" >&2
    wait_seed_container_stopped
    return "$?"
  fi
  wait_seed_container_stopped
}

# Samples postgres every two seconds while the seed runs and stops the seed as
# soon as postgres is no longer running: a seed talking to a dead database only
# waits out its own 15-minute deadline.
watch_seed_postgres() {
  local seed_pid=$1 started=$2 cgroup=$3 pg_id=$4
  local seconds line processes last_processes='' state oom_killed exit_code
  local max_unreclaimable=0 unreclaimable
  while kill -0 "$seed_pid" 2>/dev/null; do
    seconds=$((SECONDS - started))
    if ! state=$(docker inspect --format '{{.State.Status}} {{.State.OOMKilled}} {{.State.ExitCode}}' "$pg_id" 2>/dev/null); then
      state='gone false -1'
    fi
    read -r state oom_killed exit_code <<<"$state"
    if [[ $state != running ]]; then
      printf 'seed-postgres-stopped t=%ss status=%s exit=%s OOMKilled=%s\n' \
        "$seconds" "$state" "$exit_code" "$oom_killed" | tee -a "$REPORT_FILE"
      if [[ -n $last_processes ]]; then
        printf 'last processes before the stop:\n%s\n' "$last_processes" | tee -a "$REPORT_FILE"
      fi
      if ! kill_seed_container; then
        printf 'failed to stop demo-seed after PostgreSQL stopped\n' \
          | tee -a "$REPORT_FILE" >&2
        return 1
      fi
      return 0
    fi
    if line=$(postgres_memory_line "$cgroup" "$seconds" 2>/dev/null); then
      printf '%s\n' "$line" | tee -a "$REPORT_FILE"
      unreclaimable=$(awk '{ for (i = 1; i <= NF; i++) { split($i, kv, "=");
        if (kv[1] == "anon" || kv[1] == "shmem" || kv[1] == "kernel") sum += kv[2] } } END { print sum + 0 }' <<<"$line")
      if ((unreclaimable > max_unreclaimable)); then
        max_unreclaimable=$unreclaimable
        if processes=$(postgres_process_lines "$cgroup" 2>/dev/null); then
          last_processes=$processes
          printf '%s\n' "$processes" | tee -a "$REPORT_FILE"
        fi
      fi
    fi
    sleep 2
  done
}

run_demo_seed() {
  local phase=$1 started=$SECONDS status=0 seed_pid cgroup pg_id
  printf 'Starting demo-seed phase=%s\n' "$phase" | tee -a "$REPORT_FILE"
  pg_id=$(compose ps --quiet postgres)
  cgroup=$(postgres_cgroup_dir)
  compose --profile memory-test run --rm --no-deps --pull never demo-seed \
    --seed --endpoint teagramd:2443 --owner-username demo_seed_owner &
  seed_pid=$!
  SEED_PID=$seed_pid
  if watch_seed_postgres "$seed_pid" "$started" "$cgroup" "$pg_id"; then
    :
  else
    status=$?
    printf 'Failed demo-seed phase=%s elapsed_seconds=%s exit=%s\n' \
      "$phase" "$((SECONDS - started))" "$status" | tee -a "$REPORT_FILE"
    return "$status"
  fi
  if wait "$seed_pid"; then
    status=0
  else
    status=$?
  fi
  SEED_PID=
  if ((status == 0)); then
    printf 'Completed demo-seed phase=%s elapsed_seconds=%s\n' \
      "$phase" "$((SECONDS - started))" | tee -a "$REPORT_FILE"
  else
    printf 'Failed demo-seed phase=%s elapsed_seconds=%s exit=%s\n' \
      "$phase" "$((SECONDS - started))" "$status" | tee -a "$REPORT_FILE"
    return "$status"
  fi
}

cat > "$REPORT_FILE" <<REPORT
Lima full-stack cgroup memory report
revision=${TEAGRAMD_SOURCE_REVISION:-$(git -C "$REPO_ROOT" rev-parse HEAD)}
mode=$MODE
project=$PROJECT
REPORT
chmod 0644 "$REPORT_FILE"

started_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
start_event_monitor "$started_at"
printf 'Starting the Lima Compose stack, without cloudflared, with production limits\n'
compose up --detach --wait --wait-timeout 240 teagramd edge
verify_key_volume
probe_frontdoor
verify_scenario first-start
verify_migration_probe

case "$MODE" in
  first-start)
    printf 'Lima full-stack first start, OOM, and memory checks passed\n' \
      | tee -a "$REPORT_FILE"
    ;;
  reseed)
    prepare_seed_fixture
    activate_seed_server
    run_demo_seed initial
    run_demo_seed reseed
    restore_production_server
    probe_frontdoor
    verify_scenario after-reseed
    printf 'Lima full-stack reseed, OOM, and memory checks passed\n' \
      | tee -a "$REPORT_FILE"
    ;;
  idle-soak)
    prepare_seed_fixture
    activate_seed_server
    run_demo_seed initial
    restore_production_server
    probe_frontdoor
    verify_scenario after-seed
    printf 'Starting Lima idle soak seconds=3600\n' | tee -a "$REPORT_FILE"
    sleep 3600
    printf 'Completed Lima idle soak seconds=3600\n' | tee -a "$REPORT_FILE"
    probe_frontdoor
    verify_scenario after-idle-3600s
    printf 'Lima full-stack one-hour idle soak, OOM, and memory checks passed\n' \
      | tee -a "$REPORT_FILE"
    ;;
esac
