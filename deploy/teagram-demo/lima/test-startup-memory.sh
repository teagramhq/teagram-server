#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -P "$SCRIPT_DIR/../../.." && pwd)
COMPOSE_FILE="$SCRIPT_DIR/compose.yaml"
IDLE_SECONDS=${LIMA_STARTUP_MEMORY_IDLE_SECONDS:-15}
PROJECT="teagram-lima-memory-$(date +%s)-$$"
TMP_DIR=$(mktemp -d)
HAPROXY_CONFIG_DIR=
COMPOSE=(docker compose --env-file "$TMP_DIR/lima.env" --project-directory "$REPO_ROOT"
  --file "$COMPOSE_FILE" --file "$TMP_DIR/override.yaml" --project-name "$PROJECT")

[[ $IDLE_SECONDS =~ ^[0-9]+$ ]] || {
  printf 'LIMA_STARTUP_MEMORY_IDLE_SECONDS must be an integer\n' >&2
  exit 2
}

compose() { "${COMPOSE[@]}" "$@"; }

cleanup() {
  local rc=$?
  trap - EXIT
  if ((rc != 0)); then
    compose ps --all >&2 || true
    compose logs --no-color --tail 80 turnstile-egress haproxy >&2 || true
  fi
  compose down --volumes --remove-orphans || rc=1
  rm -rf -- "$TMP_DIR"
  [[ -z $HAPROXY_CONFIG_DIR ]] || rm -rf -- "$HAPROXY_CONFIG_DIR"
  exit "$rc"
}
trap cleanup EXIT

HAPROXY_CONFIG_DIR=$(mktemp -d "${TMPDIR:-/tmp}/teagram-lima-haproxy-config.XXXXXX")
chmod 0755 "$HAPROXY_CONFIG_DIR"

mkdir -p \
  "$TMP_DIR/secrets" \
  "$TMP_DIR/turnstile-tmp" \
  "$TMP_DIR/haproxy-tmp" \
  "$TMP_DIR/haproxy-run"
chmod 1777 "$TMP_DIR/turnstile-tmp" "$TMP_DIR/haproxy-tmp"
# This disposable host path is writable by HAProxy's unprivileged container
# user without requiring the CI runner to change host ownership.
chmod 0777 "$TMP_DIR/haproxy-run"
python3 "$REPO_ROOT/deploy/teagram-demo/render-haproxy-config.py" \
  teagramd "$REPO_ROOT/deploy/teagram-demo/haproxy.cfg" \
  "$HAPROXY_CONFIG_DIR/haproxy.cfg"

cat > "$TMP_DIR/lima.env" <<ENV
POSTGRES_PASSWORD=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
TG_PUBLIC_LINK_PREFIX=https://demo.teagram.io/
TG_FRAGMENT_LINK_HOST=demo.teagram.io
TG_AUTHKEY_ENC_KEY=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
TEAGRAM_DEMO_TURNSTILE_SITE_KEY=fixture-site-key
TEAGRAM_DEMO_IMAGE_REF=unused@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
TG_RSA_KEY_FINGERPRINT=0
TEAGRAM_DEMO_SECRETS_DIR=$TMP_DIR/secrets
ENV
chmod 0600 "$TMP_DIR/lima.env"
printf 'fixture-secret\n' > "$TMP_DIR/secrets/turnstile-secret-key"
printf 'fixture-bypass-token\n' > "$TMP_DIR/secrets/turnstile-qa-bypass-token"
printf 'TUNNEL_TOKEN=fixture-token\n' > "$TMP_DIR/secrets/cloudflared.env"

cat > "$TMP_DIR/override.yaml" <<YAML
services:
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
YAML

printf 'Starting Lima Compose proxies with their production memory limits\n'
compose up --detach --wait --wait-timeout 120 turnstile-egress
compose up --detach --no-deps haproxy
if ((IDLE_SECONDS > 0)); then
  sleep "$IDLE_SECONDS"
fi

for service in turnstile-egress haproxy; do
  mapfile -t ids < <(compose ps --all --quiet "$service")
  ((${#ids[@]} == 1)) || {
    printf '%s: expected one Compose container, found %s\n' "$service" "${#ids[@]}" >&2
    exit 1
  }
  id=${ids[0]}
  read -r status running oom_killed limit_bytes < <(
    docker inspect --format '{{.State.Status}} {{.State.Running}} {{.State.OOMKilled}} {{.HostConfig.Memory}}' "$id"
  )
  [[ $status == running && $running == true && $oom_killed == false ]] || {
    printf '%s: status=%s running=%s OOMKilled=%s\n' \
      "$service" "$status" "$running" "$oom_killed" >&2
    exit 1
  }
  read -r peak_bytes oom_kill_count < <(docker exec "$id" sh -ec '
    if [ -r /sys/fs/cgroup/memory.peak ] && [ -r /sys/fs/cgroup/memory.events ]; then
      peak=$(cat /sys/fs/cgroup/memory.peak)
      oom_kill=$(awk '\''$1 == "oom_kill" { print $2 }'\'' /sys/fs/cgroup/memory.events)
    elif [ -r /sys/fs/cgroup/memory/memory.max_usage_in_bytes ] && [ -r /sys/fs/cgroup/memory/memory.oom_control ]; then
      peak=$(cat /sys/fs/cgroup/memory/memory.max_usage_in_bytes)
      oom_kill=$(awk '\''$1 == "oom_kill" { print $2 }'\'' /sys/fs/cgroup/memory/memory.oom_control)
    else
      echo "container cgroup memory counters are unavailable" >&2
      exit 2
    fi
    printf "%s %s\\n" "$peak" "${oom_kill:-0}"
  ')
  [[ $peak_bytes =~ ^[0-9]+$ && $limit_bytes =~ ^[0-9]+$ && $oom_kill_count =~ ^[0-9]+$ ]] || {
    printf '%s: invalid cgroup memory counters\n' "$service" >&2
    exit 1
  }
  headroom_bytes=$((limit_bytes - peak_bytes))
  if ((oom_kill_count != 0 || headroom_bytes < 2 * 1024 * 1024)); then
    printf '%s: peak=%s bytes limit=%s bytes oom_kill=%s\n' \
      "$service" "$peak_bytes" "$limit_bytes" "$oom_kill_count" >&2
    exit 1
  fi
  printf '%s peak=%s bytes limit=%s bytes headroom=%s bytes oom_kill=0\n' \
    "$service" "$peak_bytes" "$limit_bytes" "$headroom_bytes"
done

printf 'Lima Compose proxy startup memory check passed\n'
