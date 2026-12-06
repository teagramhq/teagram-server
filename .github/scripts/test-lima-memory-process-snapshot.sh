#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=.github/scripts/lima-memory-process-snapshot.sh
source "$script_dir/lima-memory-process-snapshot.sh"

fixture="$(mktemp -d)"
runtime_request_release=
runtime_final_request_started=
runtime_cgroup_stop=
runtime_stop=
sample_peak_writer_pid=
runtime_sampler_pid=
cgroup_sampler_pid=
ordered_cgroup_stop=
ordered_runtime_stop=
ordered_cgroup_pid=
ordered_runtime_pid=
typical_capture_pid=
typical_ready_file=
mapping_cgroup_stop=
mapping_worker_stop=
mapping_worker_release=
mapping_worker_pid=
mapping_cgroup_sampler_pid=
unpaired_sampler_pid=
cleanup_fixture() {
  local status=$?
  trap - EXIT
  [[ -n ${runtime_request_release:-} ]] && : >"$runtime_request_release" 2>/dev/null || true
  [[ -n ${runtime_cgroup_stop:-} ]] && : >"$runtime_cgroup_stop" 2>/dev/null || true
  [[ -n ${runtime_stop:-} ]] && : >"$runtime_stop" 2>/dev/null || true
  [[ -n ${ordered_cgroup_stop:-} ]] && : >"$ordered_cgroup_stop" 2>/dev/null || true
  [[ -n ${ordered_runtime_stop:-} ]] && : >"$ordered_runtime_stop" 2>/dev/null || true
  [[ -n ${typical_ready_file:-} ]] && printf '1\n' >"$typical_ready_file" 2>/dev/null || true
  [[ -n ${mapping_worker_release:-} ]] && : >"$mapping_worker_release" 2>/dev/null || true
  [[ -n ${mapping_worker_stop:-} ]] && : >"$mapping_worker_stop" 2>/dev/null || true
  [[ -n ${mapping_cgroup_stop:-} ]] && : >"$mapping_cgroup_stop" 2>/dev/null || true
  for pid in "${sample_peak_writer_pid:-}" "${runtime_sampler_pid:-}" "${cgroup_sampler_pid:-}" \
    "${ordered_cgroup_pid:-}" "${ordered_runtime_pid:-}" \
    "${typical_capture_pid:-}" "${mapping_worker_pid:-}" "${mapping_cgroup_sampler_pid:-}" \
    "${unpaired_sampler_pid:-}"; do
    if [[ -n $pid ]]; then
      wait "$pid" 2>/dev/null || true
    fi
  done
  rm -rf -- "$fixture"
  exit "$status"
}
trap cleanup_fixture EXIT

replace_fixture_file() {
  local destination=$1 contents=$2 temporary
  temporary="${destination}.tmp.$$"
  printf '%s' "$contents" >"$temporary"
  mv -- "$temporary" "$destination"
}

typical_prefix="$fixture/typical-baseline"
typical_history="$fixture/typical-baseline-history"
typical_ready_file="$fixture/websocket-ready"
typical_mapping_ready="$fixture/typical-mappings-ready"
typical_pre_ready_row='100|1000|800|100|100|1000|101|900|800|0|-|complete|-|1000'
typical_post_ready_row='200|1200|900|100|100|1200|101|1000|900|0|-|complete|-|1200'
printf '%s\n' "$typical_pre_ready_row" >"$typical_history"
lima_memory_capture_typical_mapping_baseline "$typical_prefix" "$typical_history" \
  "$typical_ready_file" "$typical_mapping_ready" &
typical_capture_pid=$!
sleep 0.05
if [[ -e "$typical_prefix-mappings-typical-request" ]]; then
  printf 'typical mapping baseline was queued before WebSocket readiness\n' >&2
  exit 1
fi
printf '%s\n' "$typical_post_ready_row" >>"$typical_history"
printf '150\n' >"$typical_ready_file"
for _ in $(seq 100); do
  if [[ -e "$typical_prefix-mappings-typical-request" && -e "$typical_mapping_ready" ]]; then
    break
  fi
  sleep 0.01
done
if [[ ! -r "$typical_prefix-mappings-typical-request" ]] ||
  [[ $(<"$typical_prefix-mappings-typical-request") != "$typical_post_ready_row" ]] ||
  [[ ! -e "$typical_mapping_ready" ]]; then
  printf 'typical mapping baseline did not use the first post-readiness cgroup sample\n' >&2
  exit 1
fi
wait "$typical_capture_pid"
typical_capture_pid=

proc_root="$fixture/proc"
mkdir -p "$proc_root/101" "$proc_root/102" "$proc_root/103" "$proc_root/104"

cat >"$fixture/cgroup.procs" <<'EOF'
101
102
103
EOF
cat >"$proc_root/101/status" <<'EOF'
Name:   teagramd
VmRSS:  100 kB
RssAnon: 80 kB
EOF
cat >"$proc_root/102/status" <<'EOF'
Name:   photothumb
VmRSS:  70 kB
RssAnon: 60 kB
EOF
cat >"$proc_root/103/status" <<'EOF'
Name:   photothumb
VmRSS:  75 kB
RssAnon: 65 kB
EOF
cat >"$proc_root/104/status" <<'EOF'
Name:   photothumb
VmRSS:  90 kB
RssAnon: 85 kB
EOF
cat >"$proc_root/101/smaps" <<'EOF'
10000000-10002000 rw-p 00000000 00:00 0 [heap]
Size:                  8 kB
Rss:                   8 kB
Anonymous:             4 kB
20000000-20001000 r--p 00000000 00:00 0 /fixture/map.dat
Size:                  4 kB
Rss:                   4 kB
Anonymous:             0 kB
EOF

mapping_snapshot=$(lima_memory_process_mapping_snapshot "$proc_root" 101)
expected=$'8192|4096\n4096|0'
if [[ $(sed -n '1p' <<<"$mapping_snapshot") != mapping_sample_unix_nano=* ||
  $(sed -n '2p' <<<"$mapping_snapshot") != mapping_anon_bytes=4096 ||
  $(sed -n '3p' <<<"$mapping_snapshot") != server_process_anon_bytes=81920 ||
  $(sed -n '4,5p' <<<"$mapping_snapshot" | cut -d'|' -f1,2) != "$expected" ]]; then
  printf 'mapping RSS snapshot = %s, want %s\n' "$mapping_snapshot" "$expected" >&2
  exit 1
fi
curl() {
  printf '%s\n' '{"sample_unix_nano":123,"total_anonymous_bytes":16384,"process_anon_bytes":81920,"mappings":[{"rss_bytes":8192,"anonymous_bytes":4096,"mapping":"10000000-10002000 rw-p 00000000 00:00 0 [heap]"},{"rss_bytes":4096,"anonymous_bytes":0,"mapping":"20000000-20001000 r--p 00000000 00:00 0 /fixture/map.dat"}]}'
}
mapping_snapshot=$(LIMA_MEMORY_MAPPING_ENDPOINT=http://127.0.0.1:2447/debug/runtime-memory-mappings \
  lima_memory_process_mapping_snapshot "$proc_root" 101)
if [[ "$mapping_snapshot" != $'mapping_sample_unix_nano=123\nmapping_anon_bytes=16384\nserver_process_anon_bytes=81920\n8192|4096|10000000-10002000 rw-p 00000000 00:00 0 [heap]\n4096|0|20000000-20001000 r--p 00000000 00:00 0 /fixture/map.dat' ]]; then
  printf 'endpoint mapping snapshot = %s, want fixture mappings in RSS order\n' "$mapping_snapshot" >&2
  exit 1
fi

LIMA_MEMORY_CAPTURE_MAPS=1
lima_memory_configure_mapping_endpoint
mapping_endpoint_in_child=$(bash -c 'printf %s "${LIMA_MEMORY_MAPPING_ENDPOINT:-}"')
if [[ "$mapping_endpoint_in_child" != http://127.0.0.1:2447/debug/runtime-memory-mappings ]]; then
  printf 'mapping endpoint in sampler child = %s, want the loopback diagnostics endpoint\n' \
    "$mapping_endpoint_in_child" >&2
  exit 1
fi
export -f lima_memory_process_mapping_snapshot
export -f curl
mapping_snapshot_in_child=$(bash -c 'lima_memory_process_mapping_snapshot "$1" 101' _ "$proc_root")
if [[ "$mapping_snapshot_in_child" != $'mapping_sample_unix_nano=123\nmapping_anon_bytes=16384\nserver_process_anon_bytes=81920\n8192|4096|10000000-10002000 rw-p 00000000 00:00 0 [heap]\n4096|0|20000000-20001000 r--p 00000000 00:00 0 /fixture/map.dat' ]]; then
  printf 'mapping snapshot in sampler child = %s, want timestamped mapping rows\n' \
    "$mapping_snapshot_in_child" >&2
  exit 1
fi
unset -f curl
LIMA_MEMORY_CAPTURE_MAPS=0
lima_memory_configure_mapping_endpoint
if bash -c '[[ -n ${LIMA_MEMORY_MAPPING_ENDPOINT:-} ]]'; then
  printf 'mapping endpoint remained enabled with mapping capture disabled\n' >&2
  exit 1
fi

snapshot="$(lima_memory_process_snapshot "$proc_root" "$fixture/cgroup.procs" 101)"
expected='101|102400|81920|2|102:71680:61440,103:76800:66560|complete|-|101,102,103'
if [[ "$snapshot" != "$expected" ]]; then
  printf 'process snapshot = %s, want %s\n' "$snapshot" "$expected" >&2
  exit 1
fi

rm "$proc_root/104/status"
printf '101\n102\n103\n104\n' >"$fixture/cgroup.procs"
snapshot="$(lima_memory_process_snapshot "$proc_root" "$fixture/cgroup.procs" 101)"
expected='101|102400|81920|2|102:71680:61440,103:76800:66560|incomplete|104|101,102,103,104'
if [[ "$snapshot" != "$expected" ]]; then
  printf 'snapshot with an unreadable cgroup PID = %s, want %s\n' "$snapshot" "$expected" >&2
  exit 1
fi

printf '101\n102\n103\n' >"$fixture/cgroup.procs"
snapshot="$(lima_memory_process_snapshot "$proc_root" "$fixture/cgroup.procs" 999)"
expected='999|unknown|unknown|2|102:71680:61440,103:76800:66560|incomplete|999|101,102,103'
if [[ "$snapshot" != "$expected" ]]; then
  printf 'snapshot without its server PID = %s, want %s\n' "$snapshot" "$expected" >&2
  exit 1
fi

sample_cgroup="$fixture/sample-cgroup"
sample_prefix="$fixture/sample"
mkdir -p "$sample_cgroup"
if ! declare -F lima_memory_record_cgroup_sample >/dev/null; then
  printf 'per-sample cgroup recorder is missing\n' >&2
  exit 1
fi
printf '101\n102\n' >"$sample_cgroup/cgroup.procs"
printf '3145728\n' >"$sample_cgroup/memory.peak"
printf '2000000\n' >"$sample_cgroup/memory.current"
printf 'low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n' >"$sample_cgroup/memory.events"
printf 'anon 1500000\nfile 100000\nkernel 500000\n' >"$sample_cgroup/memory.stat"
lima_memory_record_cgroup_sample "$sample_cgroup" "$proc_root" 101 "$sample_prefix"

# Current can rise while the cgroup high-water mark stays unchanged. The
# selected process snapshot must belong to that higher current sample.
printf '2500000\n' >"$sample_cgroup/memory.current"
printf 'anon 2000000\nfile 100000\nkernel 400000\n' >"$sample_cgroup/memory.stat"
cat >"$proc_root/102/status" <<'EOF'
Name:   photothumb
VmRSS:  80 kB
RssAnon: 70 kB
EOF
lima_memory_record_cgroup_sample "$sample_cgroup" "$proc_root" 101 "$sample_prefix"
expected='2500000|101|102400|81920|1|102:81920:71680|complete|-'
actual="$(<"$sample_prefix-processes")"
if [[ "$actual" != "$expected" ]]; then
  printf 'process sample paired with the highest current = %s, want %s\n' "$actual" "$expected" >&2
  exit 1
fi
if [[ $(<"$sample_prefix-stat-peak") != 2500000 || $(<"$sample_prefix-current") != 2500000 ||
  $(<"$sample_prefix-anon") != 2000000 ]]; then
  printf 'cgroup sample fields do not match the selected process sample\n' >&2
  exit 1
fi

peak_history="$fixture/peak-history"
cat >"$peak_history" <<'EOF'
100|34578432|19959808|0|6918144|34578432|101|45355008|20041728|0|-|incomplete|102|39825408
200|27119616|19959808|0|6918144|27119616|101|45355008|20041728|0|-|complete|-|39825408
EOF
if ! declare -F lima_memory_best_cgroup_sample >/dev/null; then
  printf 'independent best cgroup sample selector is missing\n' >&2
  exit 1
fi
best_process_sample=$(lima_memory_best_cgroup_sample "$peak_history")
expected='100|34578432|19959808|0|6918144|34578432|101|45355008|20041728|0|-|incomplete|102|39825408'
if [[ "$best_process_sample" != "$expected" ]]; then
  printf 'independent process peak sample = %s, want %s\n' "$best_process_sample" "$expected" >&2
  exit 1
fi
IFS='|' read -r _ best_process_peak _ _ _ _ _ _ _ _ _ best_process_attribution best_process_incomplete_pids _ \
  <<<"$best_process_sample"
if [[ $best_process_attribution != incomplete || $best_process_peak != 34578432 ]]; then
  printf 'best process sample did not preserve the incomplete high-current row\n' >&2
  exit 1
fi
if lima_memory_process_attribution_check 10 "$best_process_peak" "$best_process_attribution" \
  "$best_process_incomplete_pids" >/dev/null 2>&1; then
  printf 'diagnostic gate accepted incomplete attribution from the independent peak sample\n' >&2
  exit 1
fi

mapping_cgroup="$fixture/mapping-cgroup"
mapping_prefix="$fixture/mapping-sample"
mapping_ready="$mapping_prefix-mappings-ready"
mapping_worker_stop="$fixture/mapping-worker-stop"
mapping_worker_error="$fixture/mapping-worker-error"
mapping_worker_request_started="$fixture/mapping-worker-request-started"
mapping_worker_release="$fixture/mapping-worker-release"
mapping_worker_calls_file="$fixture/mapping-worker-calls"
mapping_cgroup_stop="$fixture/mapping-cgroup-stop"
mkdir -p "$mapping_cgroup"
printf '101\n102\n' >"$mapping_cgroup/cgroup.procs"
printf '3145728\n' >"$mapping_cgroup/memory.peak"
printf '2000000\n' >"$mapping_cgroup/memory.current"
printf 'low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n' >"$mapping_cgroup/memory.events"
printf 'anon 1500000\nfile 100000\nkernel 500000\n' >"$mapping_cgroup/memory.stat"
printf '0\n' >"$mapping_worker_calls_file"
cat >"$proc_root/101/status" <<'EOF'
Name:   teagramd
VmRSS:  30000 kB
RssAnon: 24576 kB
EOF
mkdir -p "$proc_root/105"
cat >"$proc_root/105/status" <<'EOF'
Name:   photothumb
VmRSS:  95 kB
RssAnon: 90 kB
EOF
export mapping_worker_calls_file mapping_worker_request_started mapping_worker_release
curl() {
  local mapping_worker_calls mapping_request_file sample_unix_nano mapping_anon_bytes
  mapping_worker_calls=$(<"$mapping_worker_calls_file")
  mapping_worker_calls=$((mapping_worker_calls + 1))
  printf '%s\n' "$mapping_worker_calls" >"$mapping_worker_calls_file"
  if (( mapping_worker_calls == 1 )); then
    mapping_request_file="$mapping_prefix-mappings-typical-request"
  else
    mapping_request_file="$mapping_prefix-mappings-spike-request"
  fi
  if (( mapping_worker_calls == 2 )); then
    : >"$mapping_worker_request_started"
    while [[ ! -e "$mapping_worker_release" ]]; do
      sleep 0.01
    done
  fi
  sample_unix_nano=$(awk -F'|' 'NF == 14 && $1 ~ /^[0-9]+$/ { print $1; exit }' \
    "$mapping_request_file")
  if [[ ! $sample_unix_nano =~ ^[1-9][0-9]*$ ]]; then
    printf 'mapping fixture has no timestamped cgroup request row\n' >&2
    return 1
  fi
  if (( mapping_worker_calls == 1 )); then
    mapping_anon_bytes=25165824
  elif (( mapping_worker_calls == 2 )); then
    mapping_anon_bytes=37748736
  else
    mapping_anon_bytes=38010880
  fi
  printf '{"sample_unix_nano":%s,"total_anonymous_bytes":%s,"process_anon_bytes":%s,"mappings":[{"rss_bytes":%s,"anonymous_bytes":%s,"mapping":"10000000-10002000 rw-p 00000000 00:00 0 [anon: Go: heap]"}]}\n' \
    "$sample_unix_nano" "$mapping_anon_bytes" "$mapping_anon_bytes" "$mapping_anon_bytes" "$mapping_anon_bytes"
}
export -f curl
export LIMA_MEMORY_CAPTURE_MAPS=1
export LIMA_MEMORY_MAPPING_TYPICAL_BYTES=2000000
unset LIMA_MEMORY_MAPPING_SPIKE_DELTA_BYTES
export LIMA_MEMORY_MAPPING_ENDPOINT=http://127.0.0.1:2447/debug/runtime-memory-mappings
lima_memory_sample_mapping_loop "$proc_root" 101 "$mapping_prefix" \
  "$mapping_prefix-history" "$mapping_ready" "$mapping_worker_stop" \
  "$mapping_worker_error" 0.01 &
mapping_worker_pid=$!
lima_memory_sample_cgroup_loop "$mapping_cgroup" "$proc_root" 101 "$mapping_prefix" \
  "$mapping_cgroup_stop" "$mapping_worker_error" 0.01 &
mapping_cgroup_sampler_pid=$!
mapping_baseline_row=
for _ in $(seq 500); do
  if [[ -s "$mapping_prefix-history" ]]; then
    mapping_baseline_row=$(tail -n 1 "$mapping_prefix-history")
    [[ -n $mapping_baseline_row ]] && break
  fi
  sleep 0.01
done
if [[ -z $mapping_baseline_row ]]; then
  printf 'cgroup sampler did not record a pre-workload mapping baseline\n' >&2
  exit 1
fi
lima_memory_queue_mapping_request "$mapping_prefix" typical "$mapping_baseline_row"
: >"$mapping_ready"
for _ in $(seq 500); do
  if [[ -r "$mapping_prefix-mappings-typical" ]]; then
    break
  fi
  sleep 0.01
done
if [[ ! -r "$mapping_prefix-mappings-typical" ]]; then
  printf 'mapping worker did not capture the typical baseline\n' >&2
  [[ ! -r $mapping_worker_error ]] || cat "$mapping_worker_error" >&2
  [[ ! -r $mapping_prefix-history ]] || cat "$mapping_prefix-history" >&2
  exit 1
fi
replace_fixture_file "$proc_root/101/status" $'Name:   teagramd\nVmRSS:  31000 kB\nRssAnon: 25328 kB\n'
replace_fixture_file "$mapping_cgroup/cgroup.procs" $'101\n102\n103\n105\n'
replace_fixture_file "$mapping_cgroup/memory.current" $'3100000\n'
replace_fixture_file "$mapping_cgroup/memory.stat" $'anon 2500000\nfile 100000\nkernel 500000\n'
for _ in $(seq 500); do
  if awk -F'|' '$9 == 25935872 { found = 1 } END { exit !found }' "$mapping_prefix-history" &&
    [[ -e "$mapping_worker_request_started" ]]; then
    break
  fi
  sleep 0.01
done
if ! awk -F'|' '$9 == 25935872 { found = 1 } END { exit !found }' "$mapping_prefix-history" ||
  [[ ! -e "$mapping_worker_request_started" || ! -e "$mapping_prefix-mappings-spike-request" ]]; then
  printf 'mapping worker did not begin a separate capture at the first 770048-byte rise\n' >&2
  exit 1
fi
replace_fixture_file "$proc_root/101/status" $'Name:   teagramd\nVmRSS:  44000 kB\nRssAnon: 36864 kB\n'
for _ in $(seq 500); do
  if [[ -e "$mapping_worker_request_started" ]]; then
    break
  fi
  sleep 0.01
done
if [[ ! -e "$mapping_worker_request_started" ]]; then
  printf 'mapping worker did not begin its spike mapping request\n' >&2
  exit 1
fi
replace_fixture_file "$mapping_cgroup/memory.current" $'3200000\n'
replace_fixture_file "$mapping_cgroup/memory.peak" $'3200000\n'
replace_fixture_file "$mapping_cgroup/memory.stat" $'anon 2600000\nfile 100000\nkernel 500000\n'
for _ in $(seq 500); do
  if grep -Eq '^([0-9]+)[|]3200000[|]' "$mapping_prefix-history"; then
    break
  fi
  sleep 0.01
done
if ! grep -Eq '^([0-9]+)[|]3200000[|]' "$mapping_prefix-history"; then
  printf '10 ms cgroup sampler paused while mapping request was blocked\n' >&2
  exit 1
fi
# Keep samples paired while the worker is blocked, then cool anon below its first
# snapshot so only the explicit final rise queues another mapping capture.
replace_fixture_file "$proc_root/101/status" $'Name:   teagramd\nVmRSS:  44000 kB\nRssAnon: 36800 kB\n'
mapping_intermediate_sample_seen=false
for _ in $(seq 500); do
  if awk -F'|' '$2 == 3200000 && $9 == 37683200 { found = 1 } END { exit !found }' \
    "$mapping_prefix-history"; then
    mapping_intermediate_sample_seen=true
    break
  fi
  sleep 0.01
done
if [[ $mapping_intermediate_sample_seen != true ]]; then
  printf '10 ms cgroup sampler did not record the cooled server-anon sample\n' >&2
  exit 1
fi
: >"$mapping_worker_release"
mapping_spike_capture_complete=false
for _ in $(seq 500); do
  if [[ -r "$mapping_prefix-mappings-spike" &&
    ! -e "$mapping_prefix-mappings-spike-request" && -e "$mapping_prefix-mappings-spike-done" ]] &&
    grep -Fq 'server_process_anon_bytes=37748736' "$mapping_prefix-mappings-spike"; then
    mapping_spike_capture_complete=true
    break
  fi
  sleep 0.01
done
if [[ $mapping_spike_capture_complete != true ]]; then
  printf 'mapping worker did not complete the spike sample after the blocked request completed\n' >&2
  [[ ! -r $mapping_worker_error ]] || cat "$mapping_worker_error" >&2
  exit 1
fi
replace_fixture_file "$mapping_cgroup/memory.current" $'42000000\n'
replace_fixture_file "$mapping_cgroup/memory.peak" $'42000000\n'
replace_fixture_file "$mapping_cgroup/memory.stat" $'anon 38000000\nfile 100000\nkernel 500000\n'
replace_fixture_file "$proc_root/101/status" $'Name:   teagramd\nVmRSS:  44000 kB\nRssAnon: 37120 kB\n'
mapping_spike_refresh_complete=false
for _ in $(seq 500); do
  if awk -F'|' '$2 == 42000000 && $9 == 38010880 { found = 1 } END { exit !found }' \
    "$mapping_prefix-history" && [[ -r "$mapping_prefix-mappings-spike" &&
    ! -e "$mapping_prefix-mappings-spike-request" && -e "$mapping_prefix-mappings-spike-done" ]] &&
    grep -Fq 'server_process_anon_bytes=38010880' "$mapping_prefix-mappings-spike"; then
    mapping_spike_refresh_complete=true
    break
  fi
  sleep 0.01
done
if [[ $mapping_spike_refresh_complete != true ]] ||
  ! grep -Fq 'server_process_anon_bytes=38010880' "$mapping_prefix-mappings-spike"; then
  printf 'mapping worker did not refresh the spike snapshot at the newer server-anon high-water sample\n' >&2
  [[ ! -r $mapping_worker_error ]] || cat "$mapping_worker_error" >&2
  exit 1
fi
: >"$mapping_cgroup_stop"
wait "$mapping_cgroup_sampler_pid"
mapping_cgroup_sampler_pid=
if ! mapping_spike_delta_bytes=$(lima_memory_mapping_spike_delta_bytes) ||
  [[ $mapping_spike_delta_bytes != 163840 ]]; then
  printf 'default mapping spike delta = %s, want 163840 bytes\n' "$mapping_spike_delta_bytes" >&2
  exit 1
fi
: >"$mapping_worker_stop"
wait "$mapping_worker_pid"
mapping_worker_pid=
if [[ -e "$mapping_worker_error" ]]; then
  cat "$mapping_worker_error" >&2
  exit 1
fi
mapping_curl_calls=$(<"$mapping_worker_calls_file")
if [[ $mapping_curl_calls != 3 ]]; then
  printf 'mapping worker requests = %s, want typical and two high-tail spike samples\n' "$mapping_curl_calls" >&2
  exit 1
fi
unset -f curl
unset LIMA_MEMORY_CAPTURE_MAPS LIMA_MEMORY_MAPPING_TYPICAL_BYTES LIMA_MEMORY_MAPPING_SPIKE_DELTA_BYTES \
  LIMA_MEMORY_MAPPING_ENDPOINT
if ! grep -Fq 'server_process_anon_bytes=25165824' "$mapping_prefix-mappings-typical" ||
  ! grep -Fq 'mapping_anon_bytes=25165824' "$mapping_prefix-mappings-typical" ||
  ! grep -Fq 'server_process_anon_bytes=38010880' "$mapping_prefix-mappings-spike" ||
  ! grep -Fq 'mapping_anon_bytes=38010880' "$mapping_prefix-mappings-spike" ||
  ! grep -Fq 'cgroup_memory_peak_bytes=42000000' "$mapping_prefix-mappings-spike" ||
  ! grep -Fq '[anon: Go: heap]' "$mapping_prefix-mappings-spike"; then
  printf 'mapping samples did not pair server anon with the Go heap mapping totals:\ntypical:\n%s\nspike:\n%s\n' \
    "$(<"$mapping_prefix-mappings-typical")" "$(<"$mapping_prefix-mappings-spike")" >&2
  exit 1
fi
for mapping_file in "$mapping_prefix-mappings-typical" "$mapping_prefix-mappings-spike"; do
  mapping_alignment=$(awk -F= '$1 == "mapping_cgroup_alignment_delta_ns" { print $2; exit }' "$mapping_file")
  if [[ ! $mapping_alignment =~ ^[0-9]+$ ]] || (( mapping_alignment > 100000000 )); then
    printf 'mapping sample did not align with a cgroup row within 100 ms: %s\n' "$mapping_file" >&2
    exit 1
  fi
done
cat >"$proc_root/101/status" <<'EOF'
Name:   teagramd
VmRSS:  100 kB
RssAnon: 80 kB
EOF

mapping_guard_typical="$fixture/guard-typical"
mapping_guard_spike="$fixture/guard-spike"
cat >"$mapping_guard_typical" <<'EOF'
mapping_cgroup_alignment_delta_ns=25000000
server_process_anon_bytes=1000000
mapping_anon_bytes=900000
EOF
unset LIMA_MEMORY_MAPPING_SPIKE_DELTA_BYTES
if ! mapping_spike_delta_bytes=$(lima_memory_mapping_spike_delta_bytes); then
  printf 'mapping spike delta default helper is unavailable\n' >&2
  exit 1
fi
if [[ $mapping_spike_delta_bytes != 163840 ]]; then
  printf 'mapping spike delta default = %s, want 163840 bytes\n' "$mapping_spike_delta_bytes" >&2
  exit 1
fi
mapping_gate_cgroup="$fixture/mapping-gate-cgroup"
mapping_gate_prefix="$fixture/mapping-gate-sample"
mkdir -p "$mapping_gate_cgroup"
export LIMA_MEMORY_CAPTURE_MAPS=1
printf '101\n' >"$mapping_gate_cgroup/cgroup.procs"
printf '41000000\n' >"$mapping_gate_cgroup/memory.peak"
printf '35000000\n' >"$mapping_gate_cgroup/memory.current"
printf 'low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n' >"$mapping_gate_cgroup/memory.events"
printf 'anon 25000000\nfile 0\nkernel 10000000\n' >"$mapping_gate_cgroup/memory.stat"
: >"$mapping_gate_prefix-mappings-ready"
: >"$mapping_gate_prefix-mappings-typical-request"
cat >"$mapping_gate_prefix-mappings-typical" <<'EOF'
server_process_anon_bytes=25165824
mapping_anon_bytes=25165824
EOF
cat >"$proc_root/101/status" <<'EOF'
Name:   teagramd
VmRSS:  31000 kB
RssAnon: 25328 kB
EOF
if ! lima_memory_record_cgroup_sample "$mapping_gate_cgroup" "$proc_root" 101 "$mapping_gate_prefix"; then
  printf 'failed to record the early mapping-gate sample\n' >&2
  exit 1
fi
if [[ ! -r "$mapping_gate_prefix-mappings-spike-request" ]] ||
  ! grep -Fq '|25935872|' "$mapping_gate_prefix-mappings-spike-request"; then
  printf 'mapping capture did not request the first 770048-byte server-anon rise\n' >&2
  exit 1
fi
rm -f -- "$mapping_gate_prefix-mappings-spike-request"
cat >"$mapping_gate_prefix-mappings-spike" <<'EOF'
server_process_anon_bytes=25935872
mapping_anon_bytes=25935872
EOF
: >"$mapping_gate_prefix-mappings-spike-done"
cat >"$proc_root/101/status" <<'EOF'
Name:   teagramd
VmRSS:  44000 kB
RssAnon: 36864 kB
EOF
if ! lima_memory_record_cgroup_sample "$mapping_gate_cgroup" "$proc_root" 101 "$mapping_gate_prefix"; then
  printf 'failed to record the high-tail mapping-gate sample\n' >&2
  exit 1
fi
if [[ ! -r "$mapping_gate_prefix-mappings-spike-request" ]] ||
  ! grep -Fq '|37748736|' "$mapping_gate_prefix-mappings-spike-request"; then
  printf 'mapping capture did not queue a spike at the 36 MiB server-anon tail\n' >&2
  exit 1
fi
unset LIMA_MEMORY_CAPTURE_MAPS
cat >"$proc_root/101/status" <<'EOF'
Name:   teagramd
VmRSS:  100 kB
RssAnon: 80 kB
EOF
cat >"$mapping_guard_typical" <<'EOF'
mapping_cgroup_alignment_delta_ns=144270
server_process_anon_bytes=18251776
mapping_anon_bytes=18161664
EOF
cat >"$mapping_guard_spike" <<'EOF'
mapping_cgroup_alignment_delta_ns=26099745
server_process_anon_bytes=18477056
mapping_anon_bytes=18395136
EOF
if ! lima_memory_mapping_capture_check 33447936 31457280 "$mapping_spike_delta_bytes" 131072 \
  "$mapping_guard_typical" "$mapping_guard_spike"; then
  printf 'mapping capture guard rejected the measured 225280-byte anon increase and matching map delta\n' >&2
  exit 1
fi
cat >"$mapping_guard_typical" <<'EOF'
mapping_cgroup_alignment_delta_ns=10625030
server_process_anon_bytes=19599360
mapping_anon_bytes=19501056
EOF
cat >"$mapping_guard_spike" <<'EOF'
mapping_cgroup_alignment_delta_ns=8422339
server_process_anon_bytes=19816448
mapping_anon_bytes=19726336
EOF
if ! lima_memory_mapping_capture_check 38649856 31457280 "$mapping_spike_delta_bytes" 131072 \
  "$mapping_guard_typical" "$mapping_guard_spike"; then
  printf 'mapping capture guard rejected the measured 217088-byte anon increase and matching map delta\n' >&2
  exit 1
fi
cat >"$mapping_guard_typical" <<'EOF'
mapping_cgroup_alignment_delta_ns=164879
server_process_anon_bytes=19992576
mapping_anon_bytes=19886080
EOF
cat >"$mapping_guard_spike" <<'EOF'
mapping_cgroup_alignment_delta_ns=4482345
server_process_anon_bytes=20172800
mapping_anon_bytes=20082688
EOF
if ! lima_memory_mapping_capture_check 28360704 27963392 "$mapping_spike_delta_bytes" 131072 \
  "$mapping_guard_typical" "$mapping_guard_spike"; then
  printf 'mapping capture guard rejected the measured 180224-byte anon increase and matching map delta\n' >&2
  exit 1
fi
cat >"$mapping_guard_typical" <<'EOF'
mapping_cgroup_alignment_delta_ns=25000000
server_process_anon_bytes=1000000
mapping_anon_bytes=900000
EOF
: >"$mapping_guard_spike"
mapping_actual_typical="$fixture/guard-actual-typical"
mapping_actual_spike="$fixture/guard-actual-spike"
cat >"$mapping_actual_typical" <<'EOF'
mapping_cgroup_alignment_delta_ns=25000000
server_process_anon_bytes=19886080
mapping_anon_bytes=19877888
EOF
cat >"$mapping_actual_spike" <<'EOF'
mapping_cgroup_alignment_delta_ns=50000000
server_process_anon_bytes=20205568
mapping_anon_bytes=20119552
EOF
if ! lima_memory_mapping_capture_check 38604800 31457280 "$mapping_spike_delta_bytes" 1048576 \
  "$mapping_actual_typical" "$mapping_actual_spike"; then
  printf 'mapping capture guard rejected the measured 319488-byte anon increase and matching mapping delta\n' >&2
  exit 1
fi
if mapping_guard_report=$(lima_memory_mapping_capture_check 2500000 1000000 500000 100000 \
  "$mapping_guard_typical" "$mapping_guard_spike" 2>&1); then
  printf 'mapping capture guard accepted a high-water spike without spike evidence\n' >&2
  exit 1
fi
expected='memory probe crossed the mapping spike threshold but no spike mapping sample was captured'
if [[ "$mapping_guard_report" != "$expected" ]]; then
  printf 'mapping capture guard report = %s, want %s\n' "$mapping_guard_report" "$expected" >&2
  exit 1
fi
mapping_nonserver_history="$fixture/guard-nonserver-high-water-history"
cat >"$mapping_guard_typical" <<'EOF'
cgroup_sample_unix_nano=1000000000
mapping_cgroup_alignment_delta_ns=25000000
server_process_anon_bytes=1000000
mapping_anon_bytes=900000
EOF
cat >"$mapping_nonserver_history" <<'EOF'
1000000000|41000000|30000000|0|10000000|41000000|101|30000000|1000000|0|-|complete|-|41000000
EOF
if ! lima_memory_mapping_capture_check 41000000 31457280 163840 131072 \
  "$mapping_guard_typical" "$fixture/guard-no-spike" "$mapping_nonserver_history"; then
  printf 'mapping capture guard treated a non-server cgroup high-water as an anon spike\n' >&2
  exit 1
fi
if ! lima_memory_mapping_capture_check 1400000 1000000 500000 100000 \
  "$mapping_guard_typical" "$mapping_guard_spike"; then
  printf 'mapping capture guard rejected a high-water value below the spike threshold\n' >&2
  exit 1
fi
cat >"$mapping_guard_spike" <<'EOF'
mapping_cgroup_alignment_delta_ns=50000000
server_process_anon_bytes=1100000
mapping_anon_bytes=1000000
EOF
if mapping_guard_report=$(lima_memory_mapping_capture_check 2500000 1000000 500000 100000 \
  "$mapping_guard_typical" "$mapping_guard_spike" 2>&1); then
  printf 'mapping capture guard accepted a nonempty spike row without the required anon increase\n' >&2
  exit 1
fi
if [[ $mapping_guard_report != *'server anon increase was 100000 bytes, want at least 500000'* ]]; then
  printf 'mapping capture guard anon report = %s, want the measured server anon delta\n' \
    "$mapping_guard_report" >&2
  exit 1
fi
cat >"$mapping_guard_spike" <<'EOF'
mapping_cgroup_alignment_delta_ns=50000000
server_process_anon_bytes=1262144
mapping_anon_bytes=900000
EOF
if mapping_guard_report=$(lima_memory_mapping_capture_check 2500000 1000000 262144 1048576 \
  "$mapping_guard_typical" "$mapping_guard_spike" 2>&1); then
  printf 'mapping capture guard accepted unchanged mappings for a 256 KiB server anon increase\n' >&2
  exit 1
fi
if [[ $mapping_guard_report != *'mapping anon delta was 0 bytes, leaving 262144 bytes of a 262144-byte server anon increase unexplained'* ]]; then
  printf 'mapping capture guard unchanged-map report = %s, want the unexplained server anon increase\n' \
    "$mapping_guard_report" >&2
  exit 1
fi
cat >"$mapping_guard_spike" <<'EOF'
mapping_cgroup_alignment_delta_ns=50000000
server_process_anon_bytes=1600000
mapping_anon_bytes=1040000
EOF
if mapping_guard_report=$(lima_memory_mapping_capture_check 2500000 1000000 500000 100000 \
  "$mapping_guard_typical" "$mapping_guard_spike" 2>&1); then
  printf 'mapping capture guard accepted a server anon spike not accounted for by map anon RSS\n' >&2
  exit 1
fi
if [[ $mapping_guard_report != *'mapping anon delta was 140000 bytes, leaving 460000 bytes of a 600000-byte server anon increase unexplained'* ]]; then
  printf 'mapping capture guard map report = %s, want measured mapping delta mismatch\n' \
    "$mapping_guard_report" >&2
  exit 1
fi
cat >"$mapping_guard_spike" <<'EOF'
mapping_cgroup_alignment_delta_ns=50000000
server_process_anon_bytes=1600000
mapping_anon_bytes=1450000
EOF
if ! lima_memory_mapping_capture_check 2500000 1000000 500000 100000 \
  "$mapping_guard_typical" "$mapping_guard_spike"; then
  printf 'mapping capture guard rejected a measured map delta matching the server anon increase\n' >&2
  exit 1
fi
cat >"$mapping_guard_typical" <<'EOF'
mapping_cgroup_alignment_delta_ns=5188561
server_process_anon_bytes=19410944
mapping_anon_bytes=19329024
EOF
cat >"$mapping_guard_spike" <<'EOF'
mapping_cgroup_alignment_delta_ns=12728572
server_process_anon_bytes=19681280
mapping_anon_bytes=20131840
EOF
if ! lima_memory_mapping_capture_check 35110912 31457280 163840 131072 \
  "$mapping_guard_typical" "$mapping_guard_spike"; then
  printf 'mapping capture guard rejected mapping growth that covers the server anon increase despite concurrent release\n' >&2
  exit 1
fi
cat >"$mapping_guard_spike" <<'EOF'
mapping_cgroup_alignment_delta_ns=50000000
server_process_anon_bytes=1600000
mapping_anon_bytes=1450000
EOF
sed -i 's/mapping_cgroup_alignment_delta_ns=50000000/mapping_cgroup_alignment_delta_ns=100000001/' \
  "$mapping_guard_spike"
if mapping_guard_report=$(lima_memory_mapping_capture_check 2500000 1000000 500000 100000 \
  "$mapping_guard_typical" "$mapping_guard_spike" 2>&1); then
  printf 'mapping capture guard accepted a spike sample outside the 100 ms pairing window\n' >&2
  exit 1
fi
if [[ $mapping_guard_report != 'spike mapping sample is missing a cgroup pair within 100 ms' ]]; then
  printf 'mapping capture guard alignment report = %s, want a 100 ms pairing failure\n' \
    "$mapping_guard_report" >&2
  exit 1
fi

mapping_tail_history="$fixture/guard-high-anon-history"
cat >"$mapping_guard_typical" <<'EOF'
cgroup_sample_unix_nano=1000000000
server_process_anon_bytes=25165824
mapping_anon_bytes=25165824
mapping_cgroup_alignment_delta_ns=25000000
EOF
cat >"$mapping_guard_spike" <<'EOF'
cgroup_sample_unix_nano=1020000000
server_process_anon_bytes=25935872
mapping_anon_bytes=25935872
mapping_cgroup_alignment_delta_ns=25000000
EOF
cat >"$mapping_tail_history" <<'EOF'
1000000000|30000000|24000000|0|6000000|30000000|101|30000000|25165824|0|-|complete|-|30000000
1010000000|35000000|26000000|0|9000000|35000000|101|31000000|25935872|0|-|complete|-|35000000
1020000000|41000000|37748736|0|3200000|41000000|101|44000000|37748736|0|-|complete|-|41000000
EOF
if mapping_guard_report=$(lima_memory_mapping_capture_check 41000000 31457280 8388608 131072 \
  "$mapping_guard_typical" "$mapping_guard_spike" "$mapping_tail_history" 2>&1); then
  printf 'mapping capture guard accepted the early 770048-byte sample for a 12 MiB server-anon tail\n' >&2
  exit 1
fi
if [[ $mapping_guard_report != *'spike mapping sample server anon increase was 770048 bytes, want at least 8388608'* ]]; then
  printf 'mapping capture guard early-sample report = %s, want a high-tail sample failure\n' \
    "$mapping_guard_report" >&2
  exit 1
fi
cat >"$mapping_guard_spike" <<'EOF'
cgroup_sample_unix_nano=1020000000
server_process_anon_bytes=37748736
mapping_anon_bytes=25935872
mapping_cgroup_alignment_delta_ns=25000000
EOF
if mapping_guard_report=$(lima_memory_mapping_capture_check 41000000 31457280 8388608 131072 \
  "$mapping_guard_typical" "$mapping_guard_spike" "$mapping_tail_history" 2>&1); then
  printf 'mapping capture guard accepted a high-tail sample whose mappings did not account for server anon\n' >&2
  exit 1
fi
if [[ $mapping_guard_report != *'mapping anon delta was 770048 bytes, leaving 11812864 bytes'* ]]; then
  printf 'mapping capture guard tail-attribution report = %s, want the unaccounted mapping delta\n' \
    "$mapping_guard_report" >&2
  exit 1
fi
cat >"$mapping_guard_spike" <<'EOF'
cgroup_sample_unix_nano=1020000000
server_process_anon_bytes=37748736
mapping_anon_bytes=37748736
mapping_cgroup_alignment_delta_ns=25000000
EOF
sed -i 's/37748736/39845888/g' "$mapping_tail_history"
if mapping_guard_report=$(lima_memory_mapping_capture_check 41000000 31457280 8388608 131072 \
  "$mapping_guard_typical" "$mapping_guard_spike" "$mapping_tail_history" 2>&1); then
  printf 'mapping capture guard accepted a sample 2 MiB below the server-anon high-water row\n' >&2
  exit 1
fi
if [[ $mapping_guard_report != *'mapping spike sample was 2097152 bytes below the sampled server-anon high-water mark (maximum gap 131072 bytes)'* ]]; then
  printf 'mapping capture guard high-water report = %s, want a missed-tail failure\n' \
    "$mapping_guard_report" >&2
  exit 1
fi
cat >"$mapping_guard_spike" <<'EOF'
cgroup_sample_unix_nano=1020000000
server_process_anon_bytes=39714816
mapping_anon_bytes=39645888
mapping_cgroup_alignment_delta_ns=25000000
EOF
if mapping_guard_report=$(lima_memory_mapping_capture_check 41000000 31457280 8388608 131072 \
  "$mapping_guard_typical" "$mapping_guard_spike" "$mapping_tail_history" 2>&1); then
  printf 'mapping capture guard accepted mappings that missed the sampled anon high-water tail\n' >&2
  exit 1
fi
if [[ $mapping_guard_report != *'mapping anon delta was 14480064 bytes, leaving 200000 bytes of a 14680064-byte server anon increase unexplained'* ]]; then
  printf 'mapping capture guard high-water mapping report = %s, want the full high-water delta\n' \
    "$mapping_guard_report" >&2
  exit 1
fi
cat >"$mapping_guard_spike" <<'EOF'
cgroup_sample_unix_nano=1020000000
server_process_anon_bytes=39845888
mapping_anon_bytes=39845888
mapping_cgroup_alignment_delta_ns=25000000
EOF
if ! lima_memory_mapping_capture_check 41000000 31457280 8388608 131072 \
  "$mapping_guard_typical" "$mapping_guard_spike" "$mapping_tail_history"; then
  printf 'mapping capture guard rejected full mapping attribution of the high server-anon tail\n' >&2
  exit 1
fi

exit_cgroup="$fixture/exit-cgroup"
exit_proc_root="$fixture/exit-proc"
exit_prefix="$fixture/exit-sample"
mkdir -p "$exit_cgroup" "$exit_proc_root/201" "$exit_proc_root/202" "$exit_proc_root/203"
printf '201\n202\n203\n' >"$exit_cgroup/cgroup.procs"
printf '3145728\n' >"$exit_cgroup/memory.peak"
printf '3000000\n' >"$exit_cgroup/memory.current"
printf 'low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n' >"$exit_cgroup/memory.events"
printf 'anon 2500000\nfile 0\nkernel 500000\n' >"$exit_cgroup/memory.stat"
cat >"$exit_proc_root/201/status" <<'EOF'
Name:   teagramd
VmRSS:  100 kB
RssAnon: 80 kB
EOF
cat >"$exit_proc_root/202/status" <<'EOF'
Name:   photothumb
VmRSS:  70 kB
RssAnon: 60 kB
EOF
mkfifo "$exit_proc_root/203/status"
(
  exec 3>"$exit_proc_root/203/status"
  printf '201\n202\n' >"$exit_cgroup/cgroup.procs"
) &
exit_writer_pid=$!
lima_memory_record_cgroup_sample "$exit_cgroup" "$exit_proc_root" 201 "$exit_prefix"
wait "$exit_writer_pid"
expected='3000000|201|102400|81920|1|202:71680:61440|complete|-'
actual="$(<"$exit_prefix-processes")"
if [[ "$actual" != "$expected" ]]; then
  printf 'process that exited before its status read = %s, want %s\n' "$actual" "$expected" >&2
  exit 1
fi

worker_exit_cgroup="$fixture/worker-exit-cgroup"
worker_exit_proc="$fixture/worker-exit-proc"
mkdir -p "$worker_exit_proc/301" "$worker_exit_proc/302" "$worker_exit_proc/303"
printf '301\n302\n303\n' >"$worker_exit_cgroup"
cat >"$worker_exit_proc/301/status" <<'EOF'
Name:   teagramd
VmRSS:  100 kB
RssAnon: 80 kB
EOF
cat >"$worker_exit_proc/302/status" <<'EOF'
Name:   photothumb
VmRSS:  70 kB
RssAnon: 60 kB
EOF
mkfifo "$worker_exit_proc/303/status"
(
  exec 3>"$worker_exit_proc/303/status"
  printf '301\n302\n' >"$worker_exit_cgroup"
  printf 'Name:   photothumb\n' >&3
) &
worker_exit_writer_pid=$!
snapshot="$(lima_memory_process_snapshot "$worker_exit_proc" "$worker_exit_cgroup" 301)"
wait "$worker_exit_writer_pid"
expected='301|102400|81920|1|302:71680:61440|complete|-|301,302'
if [[ "$snapshot" != "$expected" ]]; then
  printf 'worker that exited during its status read = %s, want %s\n' "$snapshot" "$expected" >&2
  exit 1
fi

server_exit_cgroup="$fixture/server-exit-cgroup"
server_exit_before="$fixture/server-exit-before"
server_exit_after="$fixture/server-exit-after"
server_exit_proc="$fixture/server-exit-proc"
mkdir -p "$server_exit_proc/401" "$server_exit_proc/402"
mkfifo "$server_exit_before"
printf '402\n' >"$server_exit_after"
ln -s "$server_exit_before" "$server_exit_cgroup"
cat >"$server_exit_proc/402/status" <<'EOF'
Name:   photothumb
VmRSS:  70 kB
RssAnon: 60 kB
EOF
(
  exec 3>"$server_exit_before"
  printf '401\n402\n' >&3
  ln -s "$server_exit_after" "$server_exit_cgroup.next"
  mv -f "$server_exit_cgroup.next" "$server_exit_cgroup"
  exec 3>&-
) &
server_exit_writer_pid=$!
snapshot="$(lima_memory_process_snapshot "$server_exit_proc" "$server_exit_cgroup" 401)"
wait "$server_exit_writer_pid"
expected='401|unknown|unknown|1|402:71680:61440|complete|-|402'
if [[ "$snapshot" != "$expected" ]]; then
  printf 'exited server PID sample = %s, want %s\n' "$snapshot" "$expected" >&2
  exit 1
fi

server_read_exit_cgroup="$fixture/server-read-exit-cgroup"
server_read_exit_before="$fixture/server-read-exit-before"
server_read_exit_after="$fixture/server-read-exit-after"
server_read_exit_proc="$fixture/server-read-exit-proc"
mkdir -p "$server_read_exit_proc/601" "$server_read_exit_proc/602"
mkfifo "$server_read_exit_before"
printf '602\n' >"$server_read_exit_after"
ln -s "$server_read_exit_before" "$server_read_exit_cgroup"
cat >"$server_read_exit_proc/601/status" <<'EOF'
Name:   teagramd
VmRSS:  100 kB
RssAnon: 80 kB
EOF
cat >"$server_read_exit_proc/602/status" <<'EOF'
Name:   photothumb
VmRSS:  70 kB
RssAnon: 60 kB
EOF
(
  exec 3>"$server_read_exit_before"
  printf '601\n602\n' >&3
  ln -s "$server_read_exit_after" "$server_read_exit_cgroup.next"
  mv -f "$server_read_exit_cgroup.next" "$server_read_exit_cgroup"
  exec 3>&-
) &
server_read_exit_writer_pid=$!
snapshot="$(lima_memory_process_snapshot "$server_read_exit_proc" "$server_read_exit_cgroup" 601)"
wait "$server_read_exit_writer_pid"
expected='601|102400|81920|1|602:71680:61440|incomplete|601|602'
if [[ "$snapshot" != "$expected" ]]; then
  printf 'server PID that exited after its status read = %s, want %s\n' "$snapshot" "$expected" >&2
  exit 1
fi

worker_read_exit_cgroup="$fixture/worker-read-exit-cgroup"
worker_read_exit_before="$fixture/worker-read-exit-before"
worker_read_exit_after="$fixture/worker-read-exit-after"
worker_read_exit_proc="$fixture/worker-read-exit-proc"
mkdir -p "$worker_read_exit_proc/701" "$worker_read_exit_proc/702"
mkfifo "$worker_read_exit_before"
printf '701\n' >"$worker_read_exit_after"
ln -s "$worker_read_exit_before" "$worker_read_exit_cgroup"
cat >"$worker_read_exit_proc/701/status" <<'EOF'
Name:   teagramd
VmRSS:  100 kB
RssAnon: 80 kB
EOF
cat >"$worker_read_exit_proc/702/status" <<'EOF'
Name:   photothumb
VmRSS:  70 kB
RssAnon: 60 kB
EOF
(
  exec 3>"$worker_read_exit_before"
  printf '701\n702\n' >&3
  ln -s "$worker_read_exit_after" "$worker_read_exit_cgroup.next"
  mv -f "$worker_read_exit_cgroup.next" "$worker_read_exit_cgroup"
  exec 3>&-
) &
worker_read_exit_writer_pid=$!
snapshot="$(lima_memory_process_snapshot "$worker_read_exit_proc" "$worker_read_exit_cgroup" 701)"
wait "$worker_read_exit_writer_pid"
expected='701|102400|81920|1|702:71680:61440|incomplete|702|701'
if [[ "$snapshot" != "$expected" ]]; then
  printf 'worker that exited after its status read = %s, want %s\n' "$snapshot" "$expected" >&2
  exit 1
fi

server_live_cgroup="$fixture/server-live-cgroup"
server_live_proc="$fixture/server-live-proc"
mkdir -p "$server_live_proc/501" "$server_live_proc/502"
printf '501\n502\n' >"$server_live_cgroup"
cat >"$server_live_proc/502/status" <<'EOF'
Name:   photothumb
VmRSS:  70 kB
RssAnon: 60 kB
EOF
snapshot="$(lima_memory_process_snapshot "$server_live_proc" "$server_live_cgroup" 501)"
expected='501|unknown|unknown|1|502:71680:61440|incomplete|501|501,502'
if [[ "$snapshot" != "$expected" ]]; then
  printf 'live server without status counters = %s, want %s\n' "$snapshot" "$expected" >&2
  exit 1
fi


peak_unattributed_bytes=$(lima_memory_peak_unattributed_bytes 44675072 39170048)
if [[ "$peak_unattributed_bytes" != 5505024 ]]; then
  printf 'memory.peak gap = %s bytes, want 5505024\n' "$peak_unattributed_bytes" >&2
  exit 1
fi

printf '101\n102\n104\n' >"$sample_cgroup/cgroup.procs"
printf '2600000\n' >"$sample_cgroup/memory.current"
lima_memory_record_cgroup_sample "$sample_cgroup" "$proc_root" 101 "$sample_prefix"
expected='2600000|101|102400|81920|1|102:81920:71680|incomplete|104'
actual="$(<"$sample_prefix-processes")"
if [[ "$actual" != "$expected" ]]; then
  printf 'incomplete process sample = %s, want %s\n' "$actual" "$expected" >&2
  exit 1
fi

race_cgroup="$fixture/race-cgroup"
race_prefix="$fixture/race"
mkdir -p "$race_cgroup"
printf '101\n' >"$race_cgroup/cgroup.procs"
printf '3145728\n' >"$race_cgroup/memory.peak"
printf 'low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n' >"$race_cgroup/memory.events"
printf '3000000\n' >"$race_cgroup/memory.current"
mkfifo "$race_cgroup/memory.stat"
(
  exec 3>"$race_cgroup/memory.stat"
  printf '101\n102\n' >"$race_cgroup/cgroup.procs"
  printf 'anon 2500000\nfile 0\nkernel 500000\n' >&3
) &
race_writer_pid=$!
lima_memory_record_cgroup_sample "$race_cgroup" "$proc_root" 101 "$race_prefix"
wait "$race_writer_pid"
expected='3000000|101|102400|81920|0|-|incomplete|102'
actual="$(<"$race_prefix-processes")"
if [[ "$actual" != "$expected" ]]; then
  printf 'membership change between process and memory samples = %s, want %s\n' "$actual" "$expected" >&2
  exit 1
fi

if normal_report="$(lima_memory_process_attribution_check 3 3000000 incomplete 102 2>&1)"; then
  normal_status=0
else
  normal_status=$?
fi
expected='memory probe sampled incomplete process attribution at 3000000 bytes: pids=102'
if [[ "$normal_status" != 0 || "$normal_report" != "$expected" ]]; then
  printf 'normal probe attribution report = %s (status %s), want %s (status 0)\n' \
    "$normal_report" "$normal_status" "$expected" >&2
  exit 1
fi

if diagnostic_report="$(lima_memory_process_attribution_check 10 3000000 incomplete 104 2>&1)"; then
  diagnostic_status=0
else
  diagnostic_status=$?
fi
diagnostic_expected='memory probe sampled incomplete process attribution at 3000000 bytes: pids=104'
if [[ "$diagnostic_status" == 0 || "$diagnostic_report" != "$diagnostic_expected" ]]; then
  printf 'diagnostic attribution report = %s (status %s), want %s (nonzero)\n' \
    "$diagnostic_report" "$diagnostic_status" "$diagnostic_expected" >&2
  exit 1
fi
if ! lima_memory_process_attribution_check 10 3000000 complete -; then
  printf 'diagnostic probe rejected complete process attribution\n' >&2
  exit 1
fi

# Stop the cgroup worker before the runtime worker so its final high-water row
# is visible to the runtime flush rather than being recorded after shutdown.
ordered_cgroup_stop="$fixture/ordered-cgroup-stop"
ordered_runtime_stop="$fixture/ordered-runtime-stop"
ordered_peak_file="$fixture/ordered-stat-peak"
ordered_pair_file="$fixture/ordered-runtime-pair"
printf '2500000\n' >"$ordered_peak_file"
(
  while [[ ! -e "$ordered_cgroup_stop" ]]; do sleep 0.005; done
  printf '3200000\n' >"$ordered_peak_file"
) &
ordered_cgroup_pid=$!
(
  while [[ ! -e "$ordered_runtime_stop" ]]; do sleep 0.005; done
  cat "$ordered_peak_file" >"$ordered_pair_file"
) &
ordered_runtime_pid=$!
lima_memory_stop_sampling_workers "$ordered_cgroup_stop" "$ordered_cgroup_pid" \
  "$ordered_runtime_stop" "$ordered_runtime_pid"
ordered_cgroup_pid=
ordered_runtime_pid=
if [[ $(<"$ordered_pair_file") != 3200000 ]]; then
  printf 'runtime shutdown paired a stale cgroup current instead of the final high-water row\n' >&2
  exit 1
fi

runtime_cgroup="$fixture/runtime-cgroup"
runtime_prefix="$fixture/runtime-sample"
runtime_ready="$fixture/runtime-ready"
runtime_cgroup_stop="$fixture/runtime-cgroup-stop"
runtime_stop="$fixture/runtime-runtime-stop"
runtime_error="$fixture/runtime-error"
runtime_file="$fixture/runtime.json"
runtime_request_started="$fixture/runtime-request-started"
runtime_request_release="$fixture/runtime-request-release"
runtime_final_request_started="$fixture/runtime-final-request-started"
runtime_request_samples="$fixture/runtime-request-samples"
mkdir -p "$runtime_cgroup"
printf '101\n102\n103\n' >"$runtime_cgroup/cgroup.procs"
printf '3145728\n' >"$runtime_cgroup/memory.peak"
printf 'low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n' >"$runtime_cgroup/memory.events"
printf '2500000\n' >"$runtime_cgroup/memory.current"
printf 'anon 2000000\nfile 100000\nkernel 400000\n' >"$runtime_cgroup/memory.stat"
lima_memory_record_cgroup_sample "$runtime_cgroup" "$proc_root" 101 "$runtime_prefix"
# The runtime request must carry the selected cgroup sample, even if the live
# current value advances before the request finishes.
printf '2500000\n' >"$runtime_prefix-stat-peak"
printf '2600000\n' >"$runtime_cgroup/memory.current"
printf 'anon 2100000\nfile 100000\nkernel 400000\n' >"$runtime_cgroup/memory.stat"
touch "$runtime_ready"

# Fix cgroup and first runtime timestamps so pairing assertions do not depend
# on sampler scheduling. The final response is positioned relative to the peak.
runtime_fixture_clock=
runtime_clock_race="$fixture/runtime-clock-race"
date() {
  if [[ ${runtime_fixture_clock:-} =~ ^[0-9]+$ ]]; then
    printf '%s\n' "$runtime_fixture_clock"
    return 0
  fi
  local sampled_current=${current_bytes:-}
  if [[ "$sampled_current" == 3150000 && -e "$runtime_clock_race" ]]; then
    rm -f -- "$runtime_clock_race" || return 1
    replace_fixture_file "$runtime_cgroup/memory.current" $'2800000\n' || return 1
  fi
  case "$sampled_current" in
    3100000) printf '1100000000\n' ;;
    3150000) printf '2000000000\n' ;;
    2800000) printf '2080000000\n' ;;
    *) printf '1000000000\n' ;;
  esac
}

runtime_curl_calls=0
curl() {
  local output='' sample_unix_nano=''
  while (($#)); do
    if [[ "$1" == --output ]]; then
      output="$2"
      shift 2
    else
      shift
    fi
  done
  runtime_curl_calls=$((runtime_curl_calls + 1))
  if (( runtime_curl_calls == 1 )); then
    : >"$runtime_request_started"
    while [[ ! -e "$runtime_request_release" ]]; do
      sleep 0.01
    done
  elif (( runtime_curl_calls == 2 )); then
    local peak_row peak_timestamp lower_sample_row lower_sample_timestamp
    : >"$runtime_final_request_started"
    for _ in {1..200}; do
      if grep -Eq '^([0-9]+)[|]2800000[|]' "$runtime_prefix-history"; then
        break
      fi
      if [[ -e "$runtime_stop" ]]; then
        break
      fi
      sleep 0.01
    done
    if ! grep -Eq '^([0-9]+)[|]2800000[|]' "$runtime_prefix-history"; then
      printf 'final runtime request did not observe the lower-current cgroup row\n' >"$runtime_error"
      return 1
    fi
    peak_row=$(lima_memory_best_cgroup_sample "$runtime_prefix-history") || return 1
    IFS='|' read -r peak_timestamp _ <<<"$peak_row"
    if [[ ! "$peak_timestamp" =~ ^[0-9]+$ ]]; then
      printf 'final runtime request found no timestamped high-water row\n' >"$runtime_error"
      return 1
    fi
    # Keep the lower row nearest while its timestamp remains within the
    # high-water pairing window, regardless of runner scheduling delay.
    sample_unix_nano=$((peak_timestamp + 50000000))
    lower_sample_row=$(awk -F'|' '$2 == 2800000 { row = $0 } END { print row }' \
      "$runtime_prefix-history")
    if [[ -z "$lower_sample_row" ]]; then
      printf 'final runtime request found no lower-current cgroup row\n' >"$runtime_error"
      return 1
    fi
    lower_sample_timestamp=$((sample_unix_nano - 10000000))
    lower_sample_row="${lower_sample_timestamp}|${lower_sample_row#*|}"
    printf '%s\n' "$lower_sample_row" >>"$runtime_prefix-history"
  fi
  if [[ -z "$sample_unix_nano" ]]; then
    local runtime_fixture_clock
    case "$runtime_curl_calls" in
      1) runtime_fixture_clock=1150000000 ;;
      *) runtime_fixture_clock=2075000000 ;;
    esac
    sample_unix_nano=$(date +%s%N)
  fi
  printf '{"sample_unix_nano":%s,"heap_live_bytes":%s}\n' "$sample_unix_nano" "$runtime_curl_calls" >"$output"
  printf '%s|%s\n' "$runtime_curl_calls" "$sample_unix_nano" >>"$runtime_request_samples"
}

lima_memory_sample_runtime_metrics_loop "$runtime_prefix-stat-peak" "$runtime_prefix-history" \
  1 "$runtime_ready" "$runtime_file" \
  "$runtime_error" "$runtime_stop" 0.01 &
runtime_sampler_pid=$!
for _ in $(seq 200); do
  if [[ -e "$runtime_request_started" ]]; then
    break
  fi
  sleep 0.01
done
if [[ ! -e "$runtime_request_started" ]]; then
  printf 'runtime sampler did not begin the blocking metrics request\n' >&2
  : >"$runtime_request_release"
  : >"$runtime_stop"
  wait "$sample_peak_writer_pid" 2>/dev/null || true
  wait "$runtime_sampler_pid" 2>/dev/null || true
  exit 1
fi
lima_memory_sample_cgroup_loop "$runtime_cgroup" "$proc_root" 101 "$runtime_prefix" \
  "$runtime_cgroup_stop" "$runtime_error" 0.01 &
cgroup_sampler_pid=$!

# A delayed runtime request must not pause 10 ms process snapshots. Capture a
# short-lived worker at the higher current, then lower current before it exits.
mkdir -p "$proc_root/105"
cat >"$proc_root/105/status" <<'EOF'
Name:   photothumb
VmRSS:  95 kB
RssAnon: 90 kB
EOF
printf '101\n102\n103\n105\n' >"$runtime_cgroup/cgroup.procs"
replace_fixture_file "$runtime_cgroup/memory.current" $'3100000\n'
printf 'anon 2500000\nfile 100000\nkernel 500000\n' >"$runtime_cgroup/memory.stat"
sampled_current=
sampled_worker_count=
sampled_attribution=
for _ in $(seq 200); do
  if [[ -r "$runtime_prefix-processes" ]]; then
    sampled_current=
    sampled_worker_count=
    sampled_attribution=
    if IFS='|' read -r sampled_current _ _ _ sampled_worker_count _ sampled_attribution _ \
      <"$runtime_prefix-processes"; then
      if [[ "$sampled_current" == 3100000 && "$sampled_worker_count" == 3 &&
        "$sampled_attribution" == complete ]]; then
        break
      fi
    fi
  fi
  sleep 0.01
done
if [[ "$sampled_current" != 3100000 || "$sampled_worker_count" != 3 ||
  "$sampled_attribution" != complete ]]; then
  process_snapshot=missing
  if [[ -r "$runtime_prefix-processes" ]]; then
    process_snapshot=$(<"$runtime_prefix-processes")
  fi
  printf 'process sampler missed the short-lived worker while runtime metrics were blocked: %s\n' \
    "$process_snapshot" >&2
  exit 1
fi
for _ in $(seq 200); do
  if [[ -r "$runtime_prefix-history" ]] &&
    grep -Eq '^([0-9]+)[|]3100000[|]' "$runtime_prefix-history"; then
    break
  fi
  sleep 0.01
done
if ! grep -Eq '^([0-9]+)[|]3100000[|]' "$runtime_prefix-history"; then
  printf 'cgroup sampler did not record the high-current worker snapshot\n' >&2
  exit 1
fi
: >"$runtime_request_release"
for _ in $(seq 200); do
  if [[ -r "$runtime_file" ]]; then
    paired_sample=$(jq -er '.cgroup_sample | select(type == "string")' "$runtime_file")
    if IFS='|' read -r _ paired_current _ <<<"$paired_sample" && [[ "$paired_current" == 3100000 ]]; then
      break
    fi
  fi
  sleep 0.01
done
if [[ ! -r "$runtime_file" ]]; then
  [[ -r "$runtime_error" ]] && cat "$runtime_error" >&2
  printf 'runtime sampler did not persist its first paired sample\n' >&2
  exit 1
fi
runtime_request_count_before_new_peak=$(awk 'END { print NR + 0 }' "$runtime_request_samples")
# A new high-water row less than 512 KiB above the prior pair still needs its
# own Go reading; the final gate cannot reuse the earlier current sample.
# Force memory.current to fall after the sampler reads 3.15 MB but before it
# timestamps the row. The row must keep the timestamp for its captured value.
: >"$runtime_clock_race"
replace_fixture_file "$runtime_cgroup/memory.current" $'3150000\n'
printf 'anon 2550000\nfile 100000\nkernel 400000\n' >"$runtime_cgroup/memory.stat"
for _ in $(seq 200); do
  if [[ $(<"$runtime_prefix-stat-peak") == 3150000 && -e "$runtime_final_request_started" ]]; then
    break
  fi
  sleep 0.01
done
if [[ $(<"$runtime_prefix-stat-peak") != 3150000 || ! -e "$runtime_final_request_started" ]]; then
  printf 'runtime sampler did not block its request for the sub-threshold high-water sample\n' >&2
  exit 1
fi
expected_peak_process_sample=$(<"$runtime_prefix-processes")
# The bundle advances only on a higher high-water reading; this lower current
# must be sampled without replacing the persisted maximum. The clock shim has
# already made this atomic transition after the sampler captured 3.15 MB.
# Lower memory before removing the worker so the sampler cannot pair the old
# high-water value with the post-exit process list.
printf '101\n102\n103\n' >"$runtime_cgroup/cgroup.procs"
rm -f -- "$proc_root/105/status"
for _ in $(seq 200); do
  if grep -Eq '^([0-9]+)[|]2800000[|]' "$runtime_prefix-history"; then
    break
  fi
  sleep 0.01
done
if ! grep -Eq '^([0-9]+)[|]2800000[|]' "$runtime_prefix-history"; then
  printf 'cgroup sampler did not record the lower-current sample; latest history rows:\n' >&2
  tail -n 5 "$runtime_prefix-history" >&2
  if [[ -r "$runtime_error" ]]; then
    cat "$runtime_error" >&2
  fi
  exit 1
fi
if [[ $(<"$runtime_prefix-stat-peak") != 3150000 || $(<"$runtime_prefix-current") != 3150000 ||
  $(<"$runtime_prefix-processes") != "$expected_peak_process_sample" ]]; then
  printf 'lower-current sample replaced the persisted high-water process sample\n' >&2
  exit 1
fi
touch "$runtime_stop"

: >"$runtime_cgroup_stop"
wait "$cgroup_sampler_pid"
cgroup_sampler_pid=
if [[ -e "$runtime_error" ]]; then
  cat "$runtime_error" >&2
  exit 1
fi
expected_peak_cgroup_sample=$(lima_memory_best_cgroup_sample "$runtime_prefix-history")
if [[ -z "$expected_peak_cgroup_sample" ]] ||
  ! IFS='|' read -r expected_peak_timestamp expected_peak_current _ <<<"$expected_peak_cgroup_sample" ||
  [[ "$expected_peak_current" != 3150000 || "$expected_peak_timestamp" != 2000000000 ||
    -e "$runtime_clock_race" ]]; then
  printf 'cgroup history did not retain the 3150000 row with its captured-current timestamp: %s\n' \
    "$expected_peak_cgroup_sample" >&2
  exit 1
fi
# Flush after the lower row is nearest while the recorded peak remains inside
# the production 100 ms pairing window.
if ! wait "$runtime_sampler_pid"; then
  if [[ -r "$runtime_error" ]]; then
    cat "$runtime_error" >&2
  fi
  printf 'runtime sampler did not flush the high-water pair after the lower row\n' >&2
  exit 1
fi
runtime_sampler_pid=
final_runtime_timestamp=$(jq -er '.runtime.sample_unix_nano' "$runtime_file")
if [[ -e "$runtime_error" ]]; then
  cat "$runtime_error" >&2
  exit 1
fi
runtime_metrics=$(jq -c '.runtime' "$runtime_file")
paired_sample=$(jq -er '.cgroup_sample | select(type == "string")' "$runtime_file")
peak_request_count=$(wc -l <"$runtime_request_samples")
nearest_sample=$(lima_memory_nearest_cgroup_sample "$runtime_prefix-history" "$final_runtime_timestamp")
IFS='|' read -r _ nearest_current _ <<<"$nearest_sample"
retained_request_count=$(awk -F'|' -v timestamp="$final_runtime_timestamp" \
  '$2 == timestamp { count++ } END { print count + 0 }' "$runtime_request_samples")
if [[ -z "$runtime_metrics" || $retained_request_count -lt 1 ||
  "$nearest_current" != 2800000 ]] ||
  ! IFS='|' read -r _ paired_current _ <<<"$paired_sample" ||
  [[ "$paired_current" != 3150000 || "$paired_sample" != "$expected_peak_cgroup_sample" ||
    $peak_request_count -le $runtime_request_count_before_new_peak ]]; then
  printf 'runtime flush did not retain the high-water pair when the lower row was nearest: metrics=%s cgroup_sample=%s expected_peak_sample=%s nearest_sample=%s nearest_current=%s request_count=%s matching_requests=%s runtime_timestamp=%s\n' \
    "$runtime_metrics" "$paired_sample" "$expected_peak_cgroup_sample" "$nearest_sample" \
    "$nearest_current" "$peak_request_count" "$retained_request_count" "$final_runtime_timestamp" >&2
  exit 1
fi
if ! lima_memory_runtime_sample_peak_check "$runtime_file" "$runtime_prefix-history"; then
  exit 1
fi

# A Go runtime sample with no cgroup row within 100 ms must be retried against
# the same peak, then paired before the sampler can stop.
unpaired_prefix="$fixture/unpaired"
unpaired_error="$unpaired_prefix-error"
unpaired_file="$unpaired_prefix-runtime.json"
unpaired_stop="$unpaired_prefix-stop"
unpaired_history="$unpaired_prefix-history"
unpaired_calls="$unpaired_prefix-calls"
unpaired_retry_started="$unpaired_prefix-retry-started"
: >"$unpaired_prefix-ready"
printf '3000000\n' >"$unpaired_prefix-stat-peak"
printf '1|2500000|0|0|0|2500000|101|102400|81920|0|-|complete|-|2500000\n' >"$unpaired_history"
printf '0\n' >"$unpaired_calls"
export unpaired_history unpaired_calls unpaired_retry_started unpaired_stop
(
  curl() {
    local output=
    while (($#)); do
      if [[ "$1" == --output ]]; then
        output="$2"
        shift 2
      else
        shift
      fi
    done
    local calls sample_unix_nano
    calls=$(<"$unpaired_calls")
    calls=$((calls + 1))
    printf '%s\n' "$calls" >"$unpaired_calls"
    if (( calls == 1 )); then
      sample_unix_nano=$(date +%s%N)
      sample_unix_nano=$((sample_unix_nano + 500000000))
    else
      : >"$unpaired_retry_started"
      sample_unix_nano=$(date +%s%N)
      printf '%s|3000000|0|0|0|3000000|101|102400|81920|0|-|complete|-|3000000\n' \
        "$sample_unix_nano" >>"$unpaired_history"
      : >"$unpaired_stop"
    fi
    printf '{"sample_unix_nano":%s,"heap_live_bytes":1}\n' "$sample_unix_nano" >"$output"
  }
  lima_memory_sample_runtime_metrics_loop "$unpaired_prefix-stat-peak" "$unpaired_history" \
    1 "$unpaired_prefix-ready" "$unpaired_file" \
    "$unpaired_error" "$unpaired_stop" 0.01
) &
unpaired_sampler_pid=$!
for _ in $(seq 300); do
  if [[ -e "$unpaired_retry_started" ]]; then
    break
  fi
  sleep 0.01
done
if [[ ! -e "$unpaired_retry_started" ]]; then
  : >"$unpaired_stop"
  wait "$unpaired_sampler_pid" 2>/dev/null || true
  unpaired_sampler_pid=
  printf 'runtime sampler did not retry the same peak after an unpaired Go sample\n' >&2
  exit 1
fi
if ! wait "$unpaired_sampler_pid"; then
  [[ -r "$unpaired_error" ]] && cat "$unpaired_error" >&2
  printf 'runtime sampler failed to recover from a transient unpaired Go sample\n' >&2
  exit 1
fi
unpaired_sampler_pid=
if [[ -e "$unpaired_error" || ! -r "$unpaired_file" || $(<"$unpaired_calls") != 2 ]]; then
  printf 'runtime sampler did not persist the recovered peak pair: calls=%s error=%s bundle=%s\n' \
    "$(<"$unpaired_calls")" "$( [[ -r "$unpaired_error" ]] && cat "$unpaired_error" || true )" \
    "$( [[ -r "$unpaired_file" ]] && cat "$unpaired_file" || printf missing )" >&2
  exit 1
fi
unpaired_pair=$(jq -er '.cgroup_sample' "$unpaired_file")
IFS='|' read -r _ unpaired_pair_current _ <<<"$unpaired_pair"
if [[ $unpaired_pair_current != 3000000 ]]; then
  printf 'runtime sampler recovered with current=%s, want peak current 3000000\n' "$unpaired_pair_current" >&2
  exit 1
fi

peak_pair_history="$fixture/peak-pair-history"
peak_pair_bundle="$fixture/peak-pair-runtime.json"
tied_peak_history="$fixture/tied-peak-history"
printf '%s\n' \
  '2000000000|3000000|0|0|0|3000000|101|102400|81920|0|-|complete|-|3000000' \
  '2100000000|3000000|0|0|0|3000000|101|102400|81920|0|-|complete|-|3000000' >"$tied_peak_history"
tied_peak_row=$(lima_memory_best_cgroup_sample "$tied_peak_history")
IFS='|' read -r tied_peak_timestamp _ <<<"$tied_peak_row"
if [[ $tied_peak_timestamp != 2000000000 ]]; then
  printf 'max-current selection chose a later duplicate peak row: %s\n' "$tied_peak_row" >&2
  exit 1
fi
printf '%s\n' \
  '2000000000|3000000|0|0|0|3000000|101|102400|81920|0|-|complete|-|3000000' \
  '2010000000|2500000|0|0|0|2500000|101|102400|81920|0|-|complete|-|3000000' \
  '2190000000|3000000|0|0|0|3000000|101|102400|81920|0|-|complete|-|3000000' >"$peak_pair_history"
printf '%s\n' '{"runtime":{"sample_unix_nano":2012000000},"cgroup_sample":"2000000000|3000000|0|0|0|3000000|101|102400|81920|0|-|complete|-|3000000"}' \
  >"$peak_pair_bundle"
if ! lima_memory_runtime_sample_peak_check "$peak_pair_bundle" "$peak_pair_history"; then
  printf 'runtime peak gate rejected an aligned Go sample near the independent max-current row\n' >&2
  exit 1
fi

printf '%s\n' '{"runtime":{"sample_unix_nano":2012000000},"cgroup_sample":"2010000000|2500000|0|0|0|2500000|101|102400|81920|0|-|complete|-|3000000"}' \
  >"$peak_pair_bundle"
if peak_pair_report=$(lima_memory_runtime_sample_peak_check "$peak_pair_bundle" "$peak_pair_history" 2>&1); then
  printf 'runtime peak gate accepted a lower-current row in place of the independent max-current row\n' >&2
  exit 1
fi
if [[ $peak_pair_report != 'Go runtime sample current 2500000 bytes does not pair max-current process sample 3000000 bytes' ]]; then
  printf 'runtime peak gate current report = %s, want explicit peak-current mismatch\n' "$peak_pair_report" >&2
  exit 1
fi

printf '%s\n' '{"runtime":{"sample_unix_nano":2200000000},"cgroup_sample":"2000000000|3000000|0|0|0|3000000|101|102400|81920|0|-|complete|-|3000000"}' \
  >"$peak_pair_bundle"
if peak_pair_report=$(lima_memory_runtime_sample_peak_check "$peak_pair_bundle" "$peak_pair_history" 2>&1); then
  printf 'runtime peak gate accepted a Go/cgroup pair more than 100 ms apart\n' >&2
  exit 1
fi
if [[ $peak_pair_report != 'Go runtime sample is 200000000 ns from paired cgroup/process sample (maximum 100000000 ns)' ]]; then
  printf 'runtime peak gate paired-sample report = %s, want explicit timestamp-alignment failure\n' "$peak_pair_report" >&2
  exit 1
fi

printf '%s\n' '{"runtime":{"sample_unix_nano":2200000000},"cgroup_sample":"2190000000|3000000|0|0|0|3000000|101|102400|81920|0|-|complete|-|3000000"}' \
  >"$peak_pair_bundle"
if peak_pair_report=$(lima_memory_runtime_sample_peak_check "$peak_pair_bundle" "$peak_pair_history" 2>&1); then
  printf 'runtime peak gate accepted a Go reading more than 100 ms from the independent max-current row\n' >&2
  exit 1
fi
if [[ $peak_pair_report != 'Go runtime sample is 200000000 ns from max-current process sample (maximum 100000000 ns)' ]]; then
  printf 'runtime peak gate report = %s, want explicit timestamp-alignment failure\n' "$peak_pair_report" >&2
  exit 1
fi

printf '%s\n' '{"runtime":{"sample_unix_nano":2000000000},"cgroup_sample":"2000000000|3000000|0|0|0|3000000|101|102400|81920|0|-|complete|-|3000000"}' \
  >"$peak_pair_bundle"
if ! lima_memory_runtime_sample_peak_check "$peak_pair_bundle" "$peak_pair_history"; then
  printf 'runtime peak gate rejected an exact Go/max-current timestamp and current pair\n' >&2
  exit 1
fi

# At shutdown, a Go sample that cannot be paired with a cgroup row within 100 ms
# is not an error either: the paired sample recorded earlier stays in place.
exhausted_prefix="$fixture/exhausted"
exhausted_error="$exhausted_prefix-error"
exhausted_file="$exhausted_prefix-runtime.json"
: >"$exhausted_prefix-ready"
: >"$exhausted_prefix-stop"
printf '3000000\n' >"$exhausted_prefix-stat-peak"
printf '1|3000000|0|0|0|3000000|0|0|0|0|0|complete|-|3000000\n' >"$exhausted_prefix-history"
if ! (
  curl() {
    local output=
    while (($#)); do
      if [[ "$1" == --output ]]; then
        output="$2"
        shift 2
      else
        shift
      fi
    done
    printf '{"sample_unix_nano":%s}\n' "$(date +%s%N)" >"$output"
  }
  lima_memory_sample_runtime_metrics_loop "$exhausted_prefix-stat-peak" "$exhausted_prefix-history" \
    "$((512 * 1024))" "$exhausted_prefix-ready" "$exhausted_file" "$exhausted_error" "$exhausted_prefix-stop" 0.01
); then
  [[ -r "$exhausted_error" ]] && cat "$exhausted_error" >&2
  printf 'runtime sampler failed at shutdown on a Go sample with no nearby cgroup row\n' >&2
  exit 1
fi
if [[ -e "$exhausted_error" ]]; then
  printf 'runtime sampler wrote an error at shutdown for an unpaired Go sample\n' >&2
  exit 1
fi

printf 'Lima process snapshot fixture passed\n'
