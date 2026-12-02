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
EVENT_SINCE_FILE=${TEAGRAM_DEMO_TEST_EVENT_SINCE_FILE:-/run/teagram-demo-stack-started-at}
EVENT_LOG_FILE=${TEAGRAM_DEMO_TEST_OOM_EVENT_LOG:-/var/lib/teagram-demo/lima/runtime/oom-events.log}
EVENT_MONITOR_PID_FILE=${TEAGRAM_DEMO_TEST_EVENT_MONITOR_PID_FILE:-/run/teagram-demo-stack-oom-monitor.pid}
EVENT_MONITOR_CONTROL=${TEAGRAM_DEMO_TEST_EVENT_MONITOR_CONTROL:-$SCRIPT_DIR/oom-event-monitor-control.py}
LONG_RUNNING_SERVICES=(postgres teagramd turnstile-egress haproxy edge cloudflared)
ONE_SHOT_SERVICES=(migrate)
MIN_HEADROOM_BYTES=$((2 * 1024 * 1024))
MIN_AVAILABLE_KIB=$((100 * 1024))
READY_TIMEOUT_SECONDS=${TEAGRAM_DEMO_TEST_READY_TIMEOUT_SECONDS:-180}
EXPECT_CLOUDFLARED_NOT_READY=${TEAGRAM_DEMO_TEST_EXPECT_CLOUDFLARED_NOT_READY:-0}
RUNTIME_DEADLINE_SECONDS=$((SECONDS + READY_TIMEOUT_SECONDS))
READY_POLL_SECONDS=2
failures=0
READINESS_FAILURE=''

if [[ $EXPECT_CLOUDFLARED_NOT_READY != 0 && $EXPECT_CLOUDFLARED_NOT_READY != 1 ]] \
  || [[ $EXPECT_CLOUDFLARED_NOT_READY == 1 \
    && ( $SCENARIO != first-start && $SCENARIO != runtime-test \
      || -z ${TEAGRAM_DEMO_TEST_RUNTIME_FIXTURE:-} ) ]]; then
  printf 'FAIL runtime-readiness: invalid test-only Cloudflared readiness expectation\n'
  exit 1
fi
if [[ -n ${TEAGRAM_DEMO_TEST_RUNTIME_FIXTURE:-} ]]; then
  LONG_RUNNING_SERVICES+=(ci-tunnel-proxy)
fi

compose() {
  run_with_runtime_deadline env \
    -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
    -u POSTGRES_PASSWORD -u TG_PUBLIC_LINK_PREFIX -u TG_FRAGMENT_LINK_HOST \
    -u TG_AUTHKEY_ENC_KEY -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY \
    -u TEAGRAM_DEMO_IMAGE_REF \
    TEAGRAM_DEMO_SECRETS_DIR="$SECRETS_DIR" \
    docker compose --env-file "$ENV_FILE" --project-directory "$REPO_ROOT" \
      --file "$COMPOSE_FILE" --project-name "$PROJECT_NAME" "$@"
}

run_with_runtime_deadline() {
  local remaining=$((RUNTIME_DEADLINE_SECONDS - SECONDS - 2))
  ((remaining > 0)) || return 124
  timeout --kill-after=1 "$remaining" "$@"
}

fail() {
  printf 'FAIL %s: %s\n' "$1" "$2"
  failures=$((failures + 1))
}

wait_for_stack_ready() {
  local started=$SECONDS deadline=$RUNTIME_DEADLINE_SECONDS remaining sleep_for
  local service expected ids_output id state status exit_code oom_killed limit_bytes pid health
  local -a ids pending

  while ((SECONDS < deadline)); do
    pending=()
    for service in "${LONG_RUNNING_SERVICES[@]}"; do
      expected=running
      if ! ids_output=$(compose ps --all --quiet "$service" 2>/dev/null); then
        pending+=("$service compose-ps=unavailable")
        continue
      fi
      ids=()
      while IFS= read -r id; do
        [[ -n $id ]] && ids+=("$id")
      done <<< "$ids_output"
      if ((${#ids[@]} != 1)); then
        pending+=("$service containers=${#ids[@]}")
        continue
      fi
      if ! state=$(run_with_runtime_deadline docker inspect --format '{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}} {{.HostConfig.Memory}} {{.State.Pid}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' "${ids[0]}" 2>/dev/null); then
        pending+=("$service inspect=unavailable")
        continue
      fi
      read -r status exit_code oom_killed limit_bytes pid health <<<"$state"
      if [[ $service == cloudflared && $health == none ]]; then
        READINESS_FAILURE='cloudflared tunnel readiness healthcheck is unavailable'
        return 1
      fi
      if [[ $service == ci-tunnel-proxy && $health == none ]]; then
        READINESS_FAILURE='CI tunnel proxy readiness healthcheck is unavailable'
        return 1
      fi
      if [[ $service == cloudflared && $EXPECT_CLOUDFLARED_NOT_READY == 1 ]]; then
        if [[ $status != running ]]; then
          READINESS_FAILURE="cloudflared must remain running in isolated CI mode, got $status"
          return 1
        fi
        if [[ $health == healthy ]]; then
          READINESS_FAILURE='cloudflared unexpectedly established a tunnel in isolated CI mode'
          return 1
        fi
        if [[ $health == unhealthy ]]; then
          continue
        fi
        pending+=("$service status=$status health=$health (awaiting expected not-ready result)")
        continue
      fi
      if [[ $health == unhealthy ]]; then
        READINESS_FAILURE="$service health=unhealthy"
        return 1
      fi
      if [[ $status != "$expected" || ( $health != none && $health != healthy ) ]]; then
        pending+=("$service status=$status health=$health")
      fi
    done

    for service in "${ONE_SHOT_SERVICES[@]}"; do
      if ! ids_output=$(compose ps --all --quiet "$service" 2>/dev/null); then
        pending+=("$service compose-ps=unavailable")
        continue
      fi
      ids=()
      while IFS= read -r id; do
        [[ -n $id ]] && ids+=("$id")
      done <<< "$ids_output"
      if ((${#ids[@]} != 1)); then
        pending+=("$service containers=${#ids[@]}")
        continue
      fi
      if ! state=$(run_with_runtime_deadline docker inspect --format '{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}} {{.HostConfig.Memory}} {{.State.Pid}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' "${ids[0]}" 2>/dev/null); then
        pending+=("$service inspect=unavailable")
        continue
      fi
      read -r status exit_code oom_killed limit_bytes pid health <<<"$state"
      if [[ $status == exited && $exit_code != 0 ]]; then
        READINESS_FAILURE="migrate exited unsuccessfully with status $exit_code"
        return 1
      fi
      if [[ $status != exited || $exit_code != 0 ]]; then
        pending+=("$service status=$status exit=$exit_code")
      fi
    done

    if ((${#pending[@]} == 0)); then
      printf 'PASS runtime-readiness elapsed=%s seconds timeout=%s seconds\n' \
        "$((SECONDS - started))" "$READY_TIMEOUT_SECONDS"
      return 0
    fi
    remaining=$((deadline - SECONDS))
    ((remaining > 0)) || break
    sleep_for=$READY_POLL_SECONDS
    ((sleep_for <= remaining)) || sleep_for=$remaining
    sleep "$sleep_for"
  done

  READINESS_FAILURE="services not ready within ${READY_TIMEOUT_SECONDS} seconds: ${pending[*]}"
  return 1
}

check_startup_oom_record() {
  local since first_record record monitor_pid='' monitor_token='' ready_token
  local first_line=1 ready_seen=0
  local monitor_seen=0 failure_count_before=$failures
  if [[ ! -r $EVENT_SINCE_FILE ]]; then
    fail startup-oom-events "startup timestamp is unavailable: $EVENT_SINCE_FILE"
    return
  fi
  since=$(<"$EVENT_SINCE_FILE")
  if [[ ! $since =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]]; then
    fail startup-oom-events "invalid startup timestamp in $EVENT_SINCE_FILE"
    return
  fi
  if [[ ! -r $EVENT_LOG_FILE ]]; then
    fail startup-oom-events "durable OOM record is unavailable: $EVENT_LOG_FILE"
    return
  fi
  if ! IFS= read -r first_record < "$EVENT_LOG_FILE"; then
    fail startup-oom-events 'durable OOM record is empty'
    return
  fi
  if [[ $first_record != "START $since" ]]; then
    fail startup-oom-events 'record belongs to a different startup'
    return
  fi
  if [[ ! -r $EVENT_MONITOR_PID_FILE ]]; then
    fail startup-oom-events 'event monitor pid file is unavailable'
    return
  fi
  read -r monitor_pid monitor_token < "$EVENT_MONITOR_PID_FILE" || true
  if [[ ! $monitor_pid =~ ^[1-9][0-9]*$ || ! $monitor_token =~ ^[0-9a-f-]{36}$ ]]; then
    fail startup-oom-events 'event monitor identity is invalid'
    return
  fi
  while IFS= read -r record || [[ -n $record ]]; do
    if ((first_line)); then
      first_line=0
      continue
    fi
    [[ -n $record ]] || continue
    case "$record" in
      'READY '*)
        if [[ $record == "READY $since $monitor_token" ]]; then
          ready_seen=1
        elif [[ $record == "READY $since "* ]]; then
          ready_token=${record#"READY $since "}
          if [[ ! $ready_token =~ ^[0-9a-f-]{36}$ ]]; then
            fail startup-oom-events 'event subscription record has an invalid monitor identity'
          fi
        else
          fail startup-oom-events 'event subscription record belongs to a different startup or monitor'
        fi
        ;;
      'MONITOR '*)
        if [[ $record == "MONITOR $since" ]]; then
          monitor_seen=1
        else
          fail startup-oom-events 'event monitor record belongs to a different startup'
        fi
        ;;
      'OOM '*) fail startup-oom-events "OOM event for ${record#OOM }" ;;
      'GAP '*) fail startup-oom-events "event monitor continuity was interrupted: ${record#GAP }" ;;
      *) fail startup-oom-events 'durable OOM record contains an invalid entry' ;;
    esac
  done < "$EVENT_LOG_FILE"
  if ((ready_seen == 0)); then
    fail startup-oom-events 'Docker events subscription was not confirmed'
    return
  fi
  if ((monitor_seen == 0)); then
    fail startup-oom-events 'no monitor startup record'
    return
  fi
  if ! "$EVENT_MONITOR_CONTROL" check "$monitor_pid" "$monitor_token" \
      >/dev/null 2>&1; then
    fail startup-oom-events 'event monitor identity is not live'
    return
  fi
  if ((failures == failure_count_before)); then
    printf 'PASS startup-oom-events project=%s since=%s\n' "$PROJECT_NAME" "$since"
  fi
  return 0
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

# Prints the cgroup peak, its limit, the oom_kill count and the unreclaimable
# bytes (anon, shmem and kernel from memory.stat) at this moment. memory.peak
# alone cannot gate headroom: it counts reclaimable page cache, which fills any
# cap and never causes an OOM kill.
read_memory_counters() {
  local path=$1 peak limit oom_kill unreclaimable
  if [[ -r $path/memory.peak && -r $path/memory.max && -r $path/memory.events \
      && -r $path/memory.stat ]]; then
    peak=$(<"$path/memory.peak")
    limit=$(<"$path/memory.max")
    oom_kill=$(awk '$1 == "oom_kill" { print $2 }' "$path/memory.events")
    unreclaimable=$(awk '$1 == "anon" || $1 == "shmem" || $1 == "kernel" { sum += $2; seen++ }
      END { if (seen == 3) print sum }' "$path/memory.stat")
  elif [[ -r $path/memory.max_usage_in_bytes && -r $path/memory.limit_in_bytes \
      && -r $path/memory.oom_control && -r $path/memory.stat ]]; then
    peak=$(<"$path/memory.max_usage_in_bytes")
    limit=$(<"$path/memory.limit_in_bytes")
    oom_kill=$(awk '$1 == "oom_kill" { print $2 }' "$path/memory.oom_control")
    unreclaimable=$(awk '$1 == "rss" || $1 == "shmem" { sum += $2; seen++ }
      END { if (seen == 2) print sum }' "$path/memory.stat")
  else
    return 1
  fi
  [[ $peak =~ ^[0-9]+$ && $limit =~ ^[1-9][0-9]*$ && $oom_kill =~ ^[0-9]+$ \
    && $unreclaimable =~ ^[0-9]+$ ]] || return 1
  printf '%s %s %s %s\n' "$peak" "$limit" "$oom_kill" "$unreclaimable"
}

check_service() {
  local service=$1 expected=$2
  local ids=() id state status exit_code oom_killed limit_bytes pid health cgroup counters peak cgroup_limit oom_kill unreclaimable headroom readiness=healthy
  mapfile -t ids < <(compose ps --all --quiet "$service")
  if ((${#ids[@]} != 1)); then
    fail "$service" "expected one Compose container, found ${#ids[@]}"
    return
  fi
  id=${ids[0]}
  if ! state=$(run_with_runtime_deadline docker inspect --format '{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}} {{.HostConfig.Memory}} {{.State.Pid}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' "$id"); then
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
  if [[ $service == cloudflared ]]; then
    if [[ $health == none ]]; then
      fail "$service" 'tunnel readiness healthcheck is unavailable'
      return
    fi
    if [[ $EXPECT_CLOUDFLARED_NOT_READY == 1 ]]; then
      if [[ $health != unhealthy ]]; then
        fail "$service" "expected isolated tunnel to remain not-ready, got $health"
      else
        readiness='expected-not-ready'
      fi
    elif [[ $health != healthy ]]; then
      fail "$service" "expected healthy, got $health"
    fi
  elif [[ $service == ci-tunnel-proxy ]]; then
    if [[ $health == none ]]; then
      fail "$service" 'CI tunnel proxy readiness healthcheck is unavailable'
      return
    fi
    if [[ $health != healthy ]]; then
      fail "$service" "expected healthy, got $health"
    fi
  elif [[ $expected == running && $health != none && $health != healthy ]]; then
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
  read -r peak cgroup_limit oom_kill unreclaimable <<<"$counters"
  if [[ $cgroup_limit != "$limit_bytes" ]]; then
    fail "$service" "cgroup limit=$cgroup_limit bytes does not match Compose limit=$limit_bytes bytes"
    return
  fi
  if ((peak > cgroup_limit)); then
    fail "$service" "memory.peak=$peak bytes exceeds memory.max=$cgroup_limit bytes"
  fi
  headroom=$((limit_bytes - unreclaimable))
  if ((oom_kill != 0)); then
    fail "$service" "memory cgroup reports oom_kill=$oom_kill"
  fi
  if ((headroom < MIN_HEADROOM_BYTES)); then
    fail "$service" "peak=$peak bytes unreclaimable=$unreclaimable bytes limit=$limit_bytes bytes headroom=$headroom bytes; need at least 2097152 bytes"
  fi
  printf 'scenario=%s sample=end-of-start service=%s status=%s health=%s readiness=%s peak=%s bytes unreclaimable=%s bytes limit=%s bytes headroom=%s bytes oom_kill=%s OOMKilled=%s\n' \
    "$SCENARIO" "$service" "$status" "$health" "$readiness" "$peak" "$unreclaimable" "$limit_bytes" "$headroom" "$oom_kill" "$oom_killed"
}

if ! command -v docker >/dev/null 2>&1 || ! command -v awk >/dev/null 2>&1 \
  || ! command -v timeout >/dev/null 2>&1; then
  fail tools 'docker, awk, and timeout are required'
else
  if ! wait_for_stack_ready; then
    fail runtime-readiness "$READINESS_FAILURE"
  fi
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

if command -v docker >/dev/null 2>&1; then
  check_startup_oom_record
fi

if ((failures == 0)); then
  printf 'Lima runtime memory check passed scenario=%s project=%s\n' "$SCENARIO" "$PROJECT_NAME"
  exit 0
fi
printf 'Lima runtime memory check failed (%d checks)\n' "$failures"
exit 1
