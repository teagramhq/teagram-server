#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -P "$SCRIPT_DIR/../../.." && pwd)
COMPOSE_FILE="$SCRIPT_DIR/compose.yaml"
POSTGRES_IMAGE=mirror.gcr.io/library/postgres:18-alpine@sha256:d8703cd7fba306b9fec9268ecedfa8a966846c053036a60e3635791957eb2f66
IDLE_SECONDS=${LIMA_STARTUP_MEMORY_IDLE_SECONDS:-15}
PROJECT="teagram-lima-memory-$(date +%s)-$$"
TMP_DIR=$(mktemp -d)
HAPROXY_CONFIG_DIR=

[[ $IDLE_SECONDS =~ ^[0-9]+$ ]] || {
  printf 'LIMA_STARTUP_MEMORY_IDLE_SECONDS must be an integer\n' >&2
  exit 2
}

compose() {
  env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
    -u POSTGRES_PASSWORD -u TG_PUBLIC_LINK_PREFIX -u TG_FRAGMENT_LINK_HOST \
    -u TG_AUTHKEY_ENC_KEY -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY \
    -u TEAGRAM_DEMO_IMAGE_REF \
    docker compose --env-file "$TMP_DIR/lima.env" --project-directory "$REPO_ROOT" \
      --file "$COMPOSE_FILE" --file "$TMP_DIR/override.yaml" --project-name "$PROJECT" "$@"
}

cleanup() {
  local rc=$?
  trap - EXIT
  if ((rc != 0)); then
    compose ps --all >&2 || true
    compose logs --no-color --tail 80 postgres migrate teagramd turnstile-egress haproxy edge cloudflared >&2 || true
  fi
  compose down --volumes --remove-orphans || rc=1
  rm -rf -- "$TMP_DIR"
  [[ -z $HAPROXY_CONFIG_DIR ]] || rm -rf -- "$HAPROXY_CONFIG_DIR"
  exit "$rc"
}
trap cleanup EXIT

for tool in docker openssl python3 awk; do
  command -v "$tool" >/dev/null 2>&1 || {
    printf 'required command is missing: %s\n' "$tool" >&2
    exit 1
  }
done
docker info >/dev/null 2>&1 || {
  printf 'Docker Engine is unavailable\n' >&2
  exit 1
}

HAPROXY_CONFIG_DIR=$(mktemp -d "${TMPDIR:-/tmp}/teagram-lima-haproxy-config.XXXXXX")
chmod 0755 "$HAPROXY_CONFIG_DIR"
mkdir -p \
  "$TMP_DIR/secrets/demo-accounts" \
  "$TMP_DIR/public-client" \
  "$TMP_DIR/blob-data" \
  "$TMP_DIR/blob-mode" \
  "$TMP_DIR/turnstile-tmp" \
  "$TMP_DIR/haproxy-tmp" \
  "$TMP_DIR/haproxy-run" \
  "$TMP_DIR/edge-tmp"
chmod 0700 "$TMP_DIR/secrets" "$TMP_DIR/secrets/demo-accounts"
chmod 0755 "$TMP_DIR/public-client" "$TMP_DIR/blob-mode"
chmod 0777 "$TMP_DIR/blob-data" "$TMP_DIR/edge-tmp" "$TMP_DIR/haproxy-run"
chmod 1777 "$TMP_DIR/turnstile-tmp" "$TMP_DIR/haproxy-tmp"
# blob-mode.Read requires the authority directory to be root-owned, including
# the empty fixture used for a fresh S3-backed stack.
docker run --rm --network none --read-only --user 0:0 --cap-drop ALL --cap-add CHOWN \
  --mount "type=bind,source=$TMP_DIR/blob-mode,target=/run/teagramd/blob-mode" \
  --entrypoint /bin/sh "$POSTGRES_IMAGE" -ec \
  'chown 0:0 /run/teagramd/blob-mode'

python3 "$REPO_ROOT/deploy/teagram-demo/render-haproxy-config.py" \
  teagramd "$REPO_ROOT/deploy/teagram-demo/haproxy.cfg" \
  "$HAPROXY_CONFIG_DIR/haproxy.cfg"

printf 'fixture-secret\n' > "$TMP_DIR/secrets/turnstile-secret-key"
printf 'fixture-bypass-token-0123456789abcdef\n' > "$TMP_DIR/secrets/turnstile-qa-bypass-token"
# teagramd runs as an unprivileged uid and reads these bind-mounted files; the
# values are fixtures inside the 0700 temporary directory.
chmod 0644 "$TMP_DIR/secrets/turnstile-secret-key" "$TMP_DIR/secrets/turnstile-qa-bypass-token"
python3 - "$TMP_DIR/secrets/cloudflared.env" <<'PY'
import base64
import json
import pathlib
import sys

token_payload = {
    "a": "00000000000000000000000000000000",
    "s": base64.b64encode(b"0123456789abcdef0123456789abcdef").decode("ascii"),
    "t": "00000000-0000-4000-8000-000000000001",
}
token = base64.b64encode(json.dumps(token_payload, separators=(",", ":")).encode()).decode("ascii")
pathlib.Path(sys.argv[1]).write_text(f"TUNNEL_TOKEN={token}\n", encoding="utf-8")
PY

cat > "$TMP_DIR/lima.env" <<ENV
POSTGRES_PASSWORD=$(openssl rand -hex 32)
TG_PUBLIC_LINK_PREFIX=https://demo.teagram.io/
TG_FRAGMENT_LINK_HOST=demo.teagram.io
TG_AUTHKEY_ENC_KEY=$(openssl rand -hex 32)
TEAGRAM_DEMO_TURNSTILE_SITE_KEY=fixture-site-key
TEAGRAM_DEMO_IMAGE_REF=teagramd:local
TG_RSA_KEY_FINGERPRINT=0
TEAGRAM_DEMO_SECRETS_DIR=$TMP_DIR/secrets
TEAGRAM_DEMO_EDGE_BIND=127.0.0.1:0
ENV
chmod 0600 "$TMP_DIR/lima.env"
printf 'fixture-seed-owner-password-0123456789abcdef0123456789abcdef\n' \
  > "$TMP_DIR/secrets/seed-owner-password"
chmod 0600 "$TMP_DIR/secrets/seed-owner-password"
: > "$TMP_DIR/secrets/seed-owner.session"
chmod 0600 "$TMP_DIR/secrets/seed-owner.session"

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
      - type: bind
        source: $TMP_DIR/blob-mode
        target: /run/teagramd/blob-mode
        read_only: true
  turnstile-egress:
    volumes:
      - type: bind
        source: $TMP_DIR/turnstile-tmp
        target: /tmp
        bind:
          create_host_path: false
  haproxy:
    volumes:
      - type: bind
        source: $TMP_DIR/haproxy-tmp
        target: /tmp
        bind:
          create_host_path: false
      - type: bind
        source: $HAPROXY_CONFIG_DIR
        target: /usr/local/etc/haproxy
        read_only: true
      - type: bind
        source: $TMP_DIR/haproxy-run
        target: /run/haproxy
        bind:
          create_host_path: false
  edge:
    volumes:
      - type: bind
        source: $TMP_DIR/edge-tmp
        target: /tmp
        bind:
          create_host_path: false
      - type: bind
        source: $TMP_DIR/public-client
        target: /usr/share/nginx/html/.well-known/teagramd
        read_only: true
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
        source: $TMP_DIR/public-client/client
        target: /run/teagram-demo/client.json
        read_only: true
      - type: bind
        source: $TMP_DIR/secrets/seed-owner-password
        target: /run/secrets/seed-owner-password
        read_only: true
      - type: bind
        source: $TMP_DIR/secrets/seed-owner.session
        target: /run/secrets/seed-owner.session
      - type: bind
        source: $TMP_DIR/secrets/demo-accounts
        target: /run/secrets/demo-accounts
    networks: [backend]
YAML

printf 'Creating a disposable Lima stack with all pinned services and production memory limits\n'
docker volume create --label "com.docker.compose.project=$PROJECT" \
  --label com.docker.compose.volume=tgkey "${PROJECT}_tgkey" >/dev/null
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

verify_scenario() {
  local scenario=$1
  printf '\nLima cgroup memory checkpoint: %s\n' "$scenario"
  TEAGRAM_DEMO_COMPOSE_PROJECT_NAME="$PROJECT" \
    TEAGRAM_DEMO_MEMORY_SCENARIO="$scenario" \
    TEAGRAM_DEMO_LIMA_ENV_FILE="$TMP_DIR/lima.env" \
    TEAGRAM_DEMO_SECRETS_DIR="$TMP_DIR/secrets" \
    bash "$SCRIPT_DIR/verify-runtime.sh"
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
    "$peak" "$limit" "$headroom" "$oom_kill" "$exit_code"
}

compose up --detach --wait --wait-timeout 240
verify_scenario first-start
verify_migration_probe

compose exec -T --user 0:65532 teagramd /usr/local/bin/teagramd admin create-user \
  --username demo_seed_owner < "$TMP_DIR/secrets/seed-owner-password" \
  > "$TMP_DIR/seed-owner-create.stdout" 2> "$TMP_DIR/seed-owner-create.stderr"
if [[ -s "$TMP_DIR/seed-owner-create.stdout" ]] ||
  ! grep -Eq '^User created: demo_seed_owner \(user id: [0-9]+\)$' "$TMP_DIR/seed-owner-create.stderr"; then
  printf 'could not create disposable seed owner\n' >&2
  cat "$TMP_DIR/seed-owner-create.stderr" >&2
  exit 1
fi
compose exec -T teagramd /usr/local/bin/teagramd client-config > "$TMP_DIR/public-client/client"
chmod 0644 "$TMP_DIR/public-client/client"

compose --profile memory-test run --rm --no-deps --pull never demo-seed \
  --seed --endpoint teagramd:2443 --owner-username demo_seed_owner
verify_scenario after-seed

compose --profile memory-test run --rm --no-deps --pull never demo-seed \
  --seed --endpoint teagramd:2443 --owner-username demo_seed_owner
verify_scenario after-reseed

if ((IDLE_SECONDS > 0)); then
  printf '\nKeeping the complete Lima stack idle for %s seconds\n' "$IDLE_SECONDS"
  sleep "$IDLE_SECONDS"
fi
verify_scenario "after-idle-${IDLE_SECONDS}s"
printf 'Lima full-stack startup, seed, reseed, and memory checks passed\n'
