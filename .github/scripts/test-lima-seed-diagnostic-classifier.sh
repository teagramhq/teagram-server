#!/usr/bin/env bash
set -euo pipefail

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
classifier="$script_dir/classify-lima-seed-diagnostic.sh"
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT

assert_classification() {
  local name=$1 expected=$2 actual
  actual=$(bash "$classifier" "$tmp/$name.txt")
  [[ $actual == "$expected" ]] || {
    printf '%s: expected %s, got %s\n' "$name" "$expected" "$actual" >&2
    exit 1
  }
}

cat > "$tmp/backend-sigkill.txt" <<'REPORT'
seed-phase-start phase=initial max=346 oom_kill=0
seed-postgres-backend-sigkill pid=244
seed-postgres-recovery-started
seed-postgres-reinitializing
seed-sample phase=initial t=23s current=47505408 max 347 oom 0 oom_kill 0
REPORT
assert_classification backend-sigkill inconclusive

cat > "$tmp/cgroup-oom.txt" <<'REPORT'
seed-phase-start phase=initial max=346 oom_kill=0
seed-postgres-oom-kill phase=initial pid=244
REPORT
assert_classification cgroup-oom cgroup-oom-kill

cat > "$tmp/container-oom.txt" <<'REPORT'
seed-phase-start phase=initial max=346 oom_kill=0
seed-sample phase=initial t=21s current=47505408 max 347 oom 0 oom_kill 0
seed-postgres-container-stopped phase=initial t=23s status=exited exit=137 OOMKilled=true
REPORT
assert_classification container-oom container-oom-kill-under-cap-pressure

cat > "$tmp/container-oom-unchanged-nonzero.txt" <<'REPORT'
seed-phase-start phase=initial max=347 oom_kill=0
seed-sample phase=initial t=21s current=47505408 max 347 oom 0 oom_kill 0
seed-postgres-container-stopped phase=initial t=23s status=exited exit=137 OOMKilled=true
REPORT
assert_classification container-oom-unchanged-nonzero inconclusive

cat > "$tmp/container-oom-prior-phase-only.txt" <<'REPORT'
seed-phase-start phase=initial max=302 oom_kill=0
seed-sample phase=initial t=21s current=47505408 max 347 oom 0 oom_kill 0
seed-phase-start phase=reseed max=347 oom_kill=0
seed-sample phase=reseed t=21s current=47505408 max 347 oom 0 oom_kill 0
seed-postgres-container-stopped phase=reseed t=23s status=exited exit=137 OOMKilled=true
REPORT
assert_classification container-oom-prior-phase-only inconclusive

printf 'Lima seed diagnostic classifier tests passed\n'
