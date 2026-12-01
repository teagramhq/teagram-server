#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -P "$SCRIPT_DIR/../../.." && pwd)
ENV_FILE=${TEAGRAM_DEMO_LIMA_ENV_FILE:-/var/lib/teagram-demo/lima.env}
SECRETS_DIR=${TEAGRAM_DEMO_SECRETS_DIR:-/var/lib/teagram-demo/secrets}
COMPOSE_FILE="$SCRIPT_DIR/compose.yaml"
PROJECT_NAME=${TEAGRAM_DEMO_COMPOSE_PROJECT_NAME:-teagram-demo}
SCENARIO=${TEAGRAM_DEMO_MEMORY_SCENARIO:-runtime}
PROC_ROOT=${TEAGRAM_DEMO_TEST_PROC_ROOT:-/proc}
CGROUP_ROOT=${TEAGRAM_DEMO_TEST_CGROUP_ROOT:-/sys/fs/cgroup}
MEMINFO_FILE=${TEAGRAM_DEMO_TEST_MEMINFO_FILE:-/proc/meminfo}
LONG_RUNNING_SERVICES=(postgres teagramd turnstile-egress haproxy edge cloudflared)
ONE_SHOT_SERVICES=(migrate)
MIN_HEADROOM_BYTES=$((2 * 1024 * 1024))
MIN_AVAILABLE_KIB=$((100 * 1024))
failures=0

compose() {
  env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
    -u POSTGRES_PASSWORD -u TG_PUBLIC_LINK_PREFIX -u TG_FRAGMENT_LINK_HOST \
    -u TG_AUTHKEY_ENC_KEY -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY \
    -u TEAGRAM_DEMO_IMAGE_REF \
    TEAGRAM_DEMO_SECRETS_DIR="$SECRETS_DIR" \
    docker compose --env-file "$ENV_FILE" --project-directory "$REPO_ROOT" \
      --file "$COMPOSE_FILE" --project-name "$PROJECT_NAME" "$@"
}

fail() {
  printf 'FAIL %s: %s\n' "$1" "$2"
  failures=$((failures + 1))
}

memory_cgroup_path() {
  local pid=$1 relative
  [[ $pid =~ ^[1-9][0-9]*$ && -r $PROC_ROOT/$pid/cgroup ]] || return 1
  relative=$(awk -F: '$1 == "0" { print $3; exit }' "$PROC_ROOT/$pid/cgroup")
  if [[ -n $relative ]]; then
    [[ $relative == /* && $relative != *../* ]] || return 1
    printf '%s%s\n' "${CGROUP_ROOT%/}" "$relative"
    return
  fi
  relative=$(awk -F: '$2 ~ /(^|,)memory(,|$)/ { print $3; exit }' "$PROC_ROOT/$pid/cgroup")
  [[ $relative == /* && $relative != *../* ]] || return 1
  printf '%s/memory%s\n' "${CGROUP_ROOT%/}" "$relative"
}

read_memory_counters() {
  local path=$1 peak oom_kill
  if [[ -r $path/memory.peak && -r $path/memory.events ]]; then
    peak=$(<"$path/memory.peak")
    oom_kill=$(awk '$1 == "oom_kill" { print $2 }' "$path/memory.events")
  elif [[ -r $path/memory.max_usage_in_bytes && -r $path/memory.oom_control ]]; then
    peak=$(<"$path/memory.max_usage_in_bytes")
    oom_kill=$(awk '$1 == "oom_kill" { print $2 }' "$path/memory.oom_control")
  else
    return 1
  fi
  [[ $peak =~ ^[0-9]+$ && $oom_kill =~ ^[0-9]+$ ]] || return 1
  printf '%s %s\n' "$peak" "$oom_kill"
}

check_service() {
  local service=$1 expected=$2
  local ids=() id state status exit_code oom_killed limit_bytes pid health cgroup counters peak oom_kill headroom
  mapfile -t ids < <(compose ps --all --quiet "$service")
  if ((${#ids[@]} != 1)); then
    fail "$service" "expected one Compose container, found ${#ids[@]}"
    return
  fi
  id=${ids[0]}
  if ! state=$(docker inspect --format '{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}} {{.HostConfig.Memory}} {{.State.Pid}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' "$id"); then
    fail "$service" 'docker inspect failed'
    return
  fi
  read -r status exit_code oom_killed limit_bytes pid health <<<"$state"
  if [[ $oom_killed != false ]]; then
    fail "$service" "docker inspect reports OOMKilled=$oom_killed"
  fi
  if [[ $expected == running && $status != running ]]; then
    fail "$service" "expected running, got $status"
    return
  fi
  if [[ $expected == running && $health != none && $health != healthy ]]; then
    fail "$service" "expected healthy, got $health"
  fi
  if [[ $expected == completed && ( $status != exited || $exit_code != 0 ) ]]; then
    fail "$service" "expected successful one-shot exit, got status=$status exit=$exit_code"
    return
  fi
  if [[ $expected == completed ]]; then
    printf '%s status=%s exit=%s limit=%s bytes OOMKilled=%s peak=unavailable\n' \
      "$service" "$status" "$exit_code" "$limit_bytes" "$oom_killed"
    return
  fi
  if [[ ! $limit_bytes =~ ^[1-9][0-9]*$ ]]; then
    fail "$service" "invalid Compose memory limit: $limit_bytes"
    return
  fi
  if ! cgroup=$(memory_cgroup_path "$pid") || ! counters=$(read_memory_counters "$cgroup"); then
    fail "$service" 'memory cgroup peak or OOM counters are unavailable'
    return
  fi
  read -r peak oom_kill <<<"$counters"
  headroom=$((limit_bytes - peak))
  if ((oom_kill != 0)); then
    fail "$service" "memory cgroup reports oom_kill=$oom_kill"
  fi
  if ((headroom < MIN_HEADROOM_BYTES)); then
    fail "$service" "peak=$peak bytes limit=$limit_bytes bytes headroom=$headroom bytes; need at least 2097152 bytes"
  fi
  printf 'scenario=%s service=%s status=%s health=%s peak=%s bytes limit=%s bytes headroom=%s bytes oom_kill=%s OOMKilled=%s\n' \
    "$SCENARIO" "$service" "$status" "$health" "$peak" "$limit_bytes" "$headroom" "$oom_kill" "$oom_killed"
}

if ! command -v docker >/dev/null 2>&1 || ! command -v awk >/dev/null 2>&1; then
  fail tools 'docker and awk are required'
else
  for service in "${LONG_RUNNING_SERVICES[@]}"; do
    check_service "$service" running
  done
  for service in "${ONE_SHOT_SERVICES[@]}"; do
    check_service "$service" completed
  done
fi

available_kib=$(awk '/^MemAvailable:/ { print $2; exit }' "$MEMINFO_FILE")
if [[ ! $available_kib =~ ^[0-9]+$ ]]; then
  fail host-memory 'could not read MemAvailable from /proc/meminfo'
elif ((available_kib < MIN_AVAILABLE_KIB)); then
  fail host-memory "MemAvailable=${available_kib} KiB; need at least ${MIN_AVAILABLE_KIB} KiB"
else
  printf 'PASS host-memory MemAvailable=%s KiB minimum=%s KiB\n' "$available_kib" "$MIN_AVAILABLE_KIB"
fi

if ((failures == 0)); then
  printf 'Lima runtime memory check passed scenario=%s project=%s\n' "$SCENARIO" "$PROJECT_NAME"
  exit 0
fi
printf 'Lima runtime memory check failed (%d checks)\n' "$failures"
exit 1
