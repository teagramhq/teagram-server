#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=.github/scripts/lima-memory-process-snapshot.sh
source "$script_dir/lima-memory-process-snapshot.sh"

fixture="$(mktemp -d)"
trap 'rm -rf -- "$fixture"' EXIT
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

printf 'Lima process snapshot fixture passed\n'
