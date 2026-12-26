#!/usr/bin/env bash
# Least memory PostgreSQL must keep free under its cap in each seed phase.
SEED_POSTGRES_MIN_HEADROOM_BYTES=14000000
SEED_POSTGRES_PEAK_UNRECLAIMABLE=0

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

postgres_oom_kill_count() {
  local cgroup=$1 count
  count=$(awk '$1 == "oom_kill" { value = $2; found = 1 }
    END { if (!found) exit 1; print value }' "$cgroup/memory.events") || return 1
  [[ $count =~ ^[0-9]+$ ]] || return 1
  printf '%s\n' "$count"
}

# The max counter is cumulative for the lifetime of the Postgres cgroup.
postgres_memory_max_count() {
  local cgroup=$1 count
  count=$(awk '$1 == "max" { value = $2; found = 1 }
    END { if (!found) exit 1; print value }' "$cgroup/memory.events") || return 1
  [[ $count =~ ^[0-9]+$ ]] || return 1
  printf '%s\n' "$count"
}

# One line of postgres cgroup counters. Only counters leave the host.
postgres_memory_line() {
  local cgroup=$1 seconds=$2 phase=${3:-unknown} current events stat
  current=$(<"$cgroup/memory.current") || return 1
  events=$(tr '\n' ' ' <"$cgroup/memory.events") || return 1
  stat=$(awk '$1 == "anon" || $1 == "file" || $1 == "file_dirty" || $1 == "file_writeback" \
    || $1 == "shmem" || $1 == "kernel" || $1 == "slab_unreclaimable" { printf "%s=%s ", $1, $2 }' \
    "$cgroup/memory.stat") || return 1
  printf 'seed-sample phase=%s t=%ss current=%s %s%s\n' \
    "$phase" "$seconds" "$current" "$stat" "$events"
}

# anon, shmem and kernel memory: what the kernel cannot reclaim under the cap.
# Sums a postgres_memory_line, so the figure gated is the figure logged.
postgres_unreclaimable_bytes() {
  awk '{ for (i = 1; i <= NF; i++)
      if ($i ~ /^(anon|shmem|kernel)=[0-9]+$/) {
        split($i, kv, "="); sum += kv[2]; found += !seen[kv[1]]++ } }
    END { if (found != 3) exit 1; printf "%.0f\n", sum }' <<<"$1"
}

# Reports a seed phase's PostgreSQL headroom and fails by name when it is too
# small, including when the seed itself only saw a failed query.
report_postgres_seed_headroom() {
  local cgroup=$1 phase=$2 oom_kill_start=$3 line current limit oom_kill peak headroom
  if ! line=$(postgres_memory_line "$cgroup" 0 "$phase") ||
    ! current=$(postgres_unreclaimable_bytes "$line") ||
    ! limit=$(<"$cgroup/memory.max") || [[ ! $limit =~ ^[0-9]+$ ]] ||
    ! oom_kill=$(postgres_oom_kill_count "$cgroup"); then
    printf 'FAIL PostgreSQL memory headroom phase=%s: could not read the cgroup\n' \
      "$phase" | tee -a "$REPORT_FILE" >&2
    return 1
  fi
  peak=$SEED_POSTGRES_PEAK_UNRECLAIMABLE
  ((current <= peak)) || peak=$current
  headroom=$((limit - peak))
  printf 'seed-postgres-headroom phase=%s unreclaimable=%s limit=%s headroom=%s minimum=%s oom_kill=%s\n' \
    "$phase" "$peak" "$limit" "$headroom" "$SEED_POSTGRES_MIN_HEADROOM_BYTES" "$oom_kill" |
    tee -a "$REPORT_FILE"
  if ((headroom < SEED_POSTGRES_MIN_HEADROOM_BYTES || oom_kill > oom_kill_start)); then
    printf 'FAIL PostgreSQL memory headroom phase=%s headroom=%s minimum=%s oom_kill=%s\n' \
      "$phase" "$headroom" "$SEED_POSTGRES_MIN_HEADROOM_BYTES" "$oom_kill" |
      tee -a "$REPORT_FILE" >&2
    return 1
  fi
  # A reading taken after the seed exited says nothing about its peak.
  if ((SEED_POSTGRES_PEAK_UNRECLAIMABLE == 0)); then
    printf 'FAIL PostgreSQL memory headroom phase=%s: no sample while the seed ran\n' \
      "$phase" | tee -a "$REPORT_FILE" >&2
    return 1
  fi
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

# Preserve the Postgres container's terminal state before Compose cleanup.
report_postgres_seed_container_state() {
  local pg_id=$1 phase=${2:-unknown} details status exit_code oom_killed
  if ! details=$(docker inspect \
    --format '{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}}' "$pg_id"); then
    printf 'could not inspect PostgreSQL container after failed demo-seed\n' >&2
    return 1
  fi
  read -r status exit_code oom_killed <<<"$details"
  [[ $status =~ ^(created|running|paused|restarting|removing|exited|dead)$ &&
    $exit_code =~ ^-?[0-9]+$ && ($oom_killed == true || $oom_killed == false) ]] || {
    printf 'PostgreSQL container state was not canonical after failed demo-seed\n' >&2
    return 1
  }
  printf 'seed-postgres-container-state status=%s exit=%s OOMKilled=%s phase=%s\n' \
    "$status" "$exit_code" "$oom_killed" "$phase" | tee -a "$REPORT_FILE"
  if [[ $status != running ]]; then
    printf 'seed-postgres-container-stopped status=%s exit=%s OOMKilled=%s phase=%s\n' \
      "$status" "$exit_code" "$oom_killed" "$phase" | tee -a "$REPORT_FILE"
  fi
}

# Keep only backend termination and postmaster recovery markers. PostgreSQL
# logs may contain query text, so never copy their full contents into the
# report artifact.
report_postgres_seed_log_events() {
  local pg_id=$1 started_at=$2 logs
  if ! logs=$(docker logs --since "$started_at" "$pg_id" 2>&1); then
    printf 'could not read PostgreSQL logs after failed demo-seed\n' >&2
    return 1
  fi
  awk '
    /client backend \(PID [0-9]+\) was terminated by signal 9: Killed/ {
      pid = $0
      sub(/^.*client backend \(PID /, "", pid)
      sub(/\).*$/, "", pid)
      print "seed-postgres-backend-sigkill pid=" pid
    }
    /terminating any other active server processes/ { print "seed-postgres-recovery-started" }
    /all server processes terminated; reinitializing/ { print "seed-postgres-reinitializing" }
  ' <<<"$logs" | tee -a "$REPORT_FILE"
}

wait_seed_container_stopped() {
  local deadline=$((SECONDS + 15)) ids
  while ((SECONDS < deadline)); do
    if ! ids=$(seed_container_ids); then
      printf 'could not confirm demo-seed container stopped after PostgreSQL failure\n' >&2
      return 1
    fi
    [[ -z $ids ]] && return 0
    sleep 1
  done
  printf 'demo-seed container still running after stop request: %s\n' "$ids" >&2
  return 1
}

kill_seed_container() {
  local ids id kill_status
  local -a container_ids=()
  if ! ids=$(seed_container_ids); then
    printf 'could not list demo-seed containers after PostgreSQL failure\n' >&2
    return 1
  fi
  [[ -n $ids ]] || return 0
  while IFS= read -r id; do
    [[ -n $id ]] && container_ids+=("$id")
  done <<<"$ids"
  if docker kill "${container_ids[@]}" >/dev/null; then
    wait_seed_container_stopped
    return "$?"
  else
    kill_status=$?
    printf 'docker kill failed for demo-seed container(s): %s\n' "$ids" >&2
    if ! wait_seed_container_stopped; then
      return 1
    fi
    return "$kill_status"
  fi
}

# Samples PostgreSQL while the seed runs; a backend OOM can leave the
# postmaster alive, so fail the seed as soon as the cgroup counter rises.
watch_seed_postgres() {
  local seed_pid=$1 started=$2 cgroup=$3 pg_id=$4 oom_kill_start=$5 phase=${6:-unknown}
  local seconds line processes last_processes='' state oom_killed exit_code oom_kill_now
  local unreclaimable
  SEED_POSTGRES_PEAK_UNRECLAIMABLE=0
  while kill -0 "$seed_pid" 2>/dev/null; do
    seconds=$((SECONDS - started))
    if ! state=$(docker inspect --format '{{.State.Status}} {{.State.OOMKilled}} {{.State.ExitCode}}' "$pg_id" 2>/dev/null); then
      state='gone false -1'
    fi
    read -r state oom_killed exit_code <<<"$state"
    if [[ $state != running ]]; then
      printf 'seed-postgres-container-stopped phase=%s t=%ss status=%s exit=%s OOMKilled=%s\n' \
        "$phase" "$seconds" "$state" "$exit_code" "$oom_killed" | tee -a "$REPORT_FILE"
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
    if ! oom_kill_now=$(postgres_oom_kill_count "$cgroup"); then
      printf 'could not read PostgreSQL oom_kill counter during demo-seed\n' \
        | tee -a "$REPORT_FILE" >&2
      if ! kill_seed_container; then
        printf 'failed to stop demo-seed after PostgreSQL oom_kill counter read failed\n' \
          | tee -a "$REPORT_FILE" >&2
      fi
      return 1
    fi
    if ((oom_kill_now > oom_kill_start)); then
      printf 'seed-postgres-oom-kill phase=%s t=%ss baseline=%s current=%s\n' \
        "$phase" "$seconds" "$oom_kill_start" "$oom_kill_now" | tee -a "$REPORT_FILE" >&2
      if ! kill_seed_container; then
        printf 'failed to stop demo-seed after PostgreSQL backend OOM kill\n' \
          | tee -a "$REPORT_FILE" >&2
      fi
      return 1
    fi
    if ! line=$(postgres_memory_line "$cgroup" "$seconds" "$phase") ||
      ! unreclaimable=$(postgres_unreclaimable_bytes "$line"); then
      printf 'FAIL PostgreSQL memory headroom phase=%s: could not sample the cgroup\n' \
        "$phase" | tee -a "$REPORT_FILE" >&2
      if ! kill_seed_container; then
        printf 'failed to stop demo-seed after a PostgreSQL memory sample failed\n' \
          | tee -a "$REPORT_FILE" >&2
      fi
      return 1
    fi
    printf '%s\n' "$line" | tee -a "$REPORT_FILE"
    if ((unreclaimable > SEED_POSTGRES_PEAK_UNRECLAIMABLE)); then
      SEED_POSTGRES_PEAK_UNRECLAIMABLE=$unreclaimable
      if processes=$(postgres_process_lines "$cgroup" 2>/dev/null); then
        last_processes=$processes
        printf '%s\n' "$processes" | tee -a "$REPORT_FILE"
      fi
    fi
    sleep 2
  done
}
