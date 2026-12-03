#!/usr/bin/env bash
set -euo pipefail

report=${1:?usage: classify-lima-seed-diagnostic.sh <report>}
if [[ ! -f $report ]]; then
  printf 'inconclusive\n'
  exit 0
fi

if grep -Fq 'seed-postgres-oom-kill' "$report"; then
  printf 'cgroup-oom-kill\n'
elif grep -Eq 'seed-postgres-container-stopped .*status=exited exit=137 OOMKilled=true' "$report" &&
  grep -Eq 'seed-sample .*max [1-9][0-9]* .*oom_kill 0' "$report"; then
  printf 'container-oom-kill-under-cap-pressure\n'
else
  printf 'inconclusive\n'
fi
