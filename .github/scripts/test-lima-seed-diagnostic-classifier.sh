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
seed-postgres-backend-sigkill pid=244
seed-postgres-recovery-started
seed-postgres-reinitializing
seed-sample t=23s current=47505408 max 347 oom 0 oom_kill 0
REPORT
assert_classification backend-sigkill inconclusive

cat > "$tmp/cgroup-oom.txt" <<'REPORT'
seed-postgres-oom-kill pid=244
REPORT
assert_classification cgroup-oom cgroup-oom-kill

cat > "$tmp/container-oom.txt" <<'REPORT'
seed-postgres-container-stopped status=exited exit=137 OOMKilled=true
seed-sample t=23s current=47505408 max 347 oom 0 oom_kill 0
REPORT
assert_classification container-oom container-oom-kill-under-cap-pressure

printf 'Lima seed diagnostic classifier tests passed\n'
