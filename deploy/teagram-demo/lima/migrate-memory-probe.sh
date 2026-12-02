#!/bin/sh
set -u

CGROUP_ROOT=${TEAGRAM_DEMO_TEST_CGROUP_ROOT:-/sys/fs/cgroup}
ATLAS_BIN=${TEAGRAM_DEMO_TEST_ATLAS:-/atlas}

if [ -r "$CGROUP_ROOT/memory.peak" ] && [ -r "$CGROUP_ROOT/memory.max" ] \
  && [ -r "$CGROUP_ROOT/memory.events" ] && [ -r "$CGROUP_ROOT/memory.stat" ]; then
  CGROUP_VERSION=2
  PEAK_FILE=$CGROUP_ROOT/memory.peak
  LIMIT_FILE=$CGROUP_ROOT/memory.max
  OOM_FILE=$CGROUP_ROOT/memory.events
  MEMORY_STAT_FILE=$CGROUP_ROOT/memory.stat
elif [ -r "$CGROUP_ROOT/memory/memory.max_usage_in_bytes" ] \
  && [ -r "$CGROUP_ROOT/memory/memory.limit_in_bytes" ] \
  && [ -r "$CGROUP_ROOT/memory/memory.oom_control" ] \
  && [ -r "$CGROUP_ROOT/memory/memory.stat" ]; then
  CGROUP_VERSION=1
  PEAK_FILE=$CGROUP_ROOT/memory/memory.max_usage_in_bytes
  LIMIT_FILE=$CGROUP_ROOT/memory/memory.limit_in_bytes
  OOM_FILE=$CGROUP_ROOT/memory/memory.oom_control
  MEMORY_STAT_FILE=$CGROUP_ROOT/memory/memory.stat
else
  echo 'migration memory cgroup counters are unavailable' >&2
  exit 2
fi

read_unreclaimable() {
  if [ "$CGROUP_VERSION" -eq 2 ]; then
    awk '
      $1 == "anon" { if ($2 !~ /^[0-9]+$/) bad = 1; anon = $2; anon_seen++ }
      $1 == "shmem" { if ($2 !~ /^[0-9]+$/) bad = 1; shmem = $2; shmem_seen++ }
      $1 == "kernel" { if ($2 !~ /^[0-9]+$/) bad = 1; kernel = $2; kernel_seen++ }
      END {
        if (bad || anon_seen != 1 || shmem_seen != 1 || kernel_seen != 1) exit 1
        printf "%.0f\n", anon + shmem + kernel
      }
    ' "$MEMORY_STAT_FILE"
  else
    awk '
      $1 == "rss" { if ($2 !~ /^[0-9]+$/) bad = 1; rss = $2; rss_seen++ }
      $1 == "shmem" { if ($2 !~ /^[0-9]+$/) bad = 1; shmem = $2; shmem_seen++ }
      END {
        if (bad || rss_seen != 1 || shmem_seen != 1) exit 1
        printf "%.0f\n", rss + shmem
      }
    ' "$MEMORY_STAT_FILE"
  fi
}

max_unreclaimable=0
sample_unreclaimable() {
  current=$(read_unreclaimable) || return 1
  case "$current" in
    ''|*[!0-9]*) return 1 ;;
  esac
  if [ "$current" -gt "$max_unreclaimable" ]; then
    max_unreclaimable=$current
  fi
}

"$ATLAS_BIN" "$@" &
child=$!
sampling_failed=0
if ! sample_unreclaimable; then
  sampling_failed=1
fi
while kill -0 "$child" 2>/dev/null; do
  if ! sample_unreclaimable; then
    sampling_failed=1
    break
  fi
  sleep 0.05
done
if [ "$sampling_failed" -ne 0 ]; then
  wait "$child" 2>/dev/null || true
  echo 'migration unreclaimable memory counters are invalid' >&2
  exit 2
fi

wait "$child"
exit_code=$?
if ! sample_unreclaimable; then
  echo 'migration unreclaimable memory counters are invalid' >&2
  exit 2
fi

peak=$(cat "$PEAK_FILE")
limit=$(cat "$LIMIT_FILE")
oom_kill=$(awk '$1 == "oom_kill" { print $2 }' "$OOM_FILE")
case "$peak:$limit:$oom_kill" in
  *[!0-9:]*|:*|*:) echo 'migration memory cgroup counters are invalid' >&2; exit 2 ;;
esac
headroom=$((limit - max_unreclaimable))
printf 'migrate peak=%s bytes unreclaimable=%s bytes limit=%s bytes headroom=%s bytes oom_kill=%s exit=%s\n' \
  "$peak" "$max_unreclaimable" "$limit" "$headroom" "$oom_kill" "$exit_code"
exit "$exit_code"
