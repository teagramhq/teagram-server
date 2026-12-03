#!/usr/bin/env bash
set -euo pipefail

report=${1:?usage: classify-lima-seed-diagnostic.sh <report>}
if [[ ! -f $report ]]; then
  printf 'inconclusive\n'
  exit 0
fi

seed_container_oom_with_phase_max_increase() {
  awk '
    function field(name, i, pair) {
      for (i = 1; i <= NF; i++) {
        split($i, pair, "=")
        if (pair[1] == name) return pair[2]
      }
      return ""
    }
    function counter(name, i) {
      for (i = 1; i < NF; i++) {
        if ($i == name) return $(i + 1)
      }
      return ""
    }
    $1 == "seed-phase-start" {
      phase = field("phase")
      max = field("max")
      if (phase != "" && max ~ /^[0-9]+$/) baseline[phase] = max
      next
    }
    $1 == "seed-sample" {
      phase = field("phase")
      max = counter("max")
      if (phase in baseline && max ~ /^[0-9]+$/ && max > baseline[phase]) {
        max_increased[phase] = 1
      }
      next
    }
    $1 == "seed-postgres-container-stopped" {
      phase = field("phase")
      if (field("status") == "exited" && field("exit") == 137 && field("OOMKilled") == "true") {
        oom_stopped[phase] = 1
      }
    }
    END {
      for (phase in oom_stopped) {
        if (phase in max_increased) exit 0
      }
      exit 1
    }
  ' "$report"
}

if grep -Fq 'seed-postgres-oom-kill' "$report"; then
  printf 'cgroup-oom-kill\n'
elif seed_container_oom_with_phase_max_increase; then
  printf 'container-oom-kill-under-cap-pressure\n'
else
  printf 'inconclusive\n'
fi
