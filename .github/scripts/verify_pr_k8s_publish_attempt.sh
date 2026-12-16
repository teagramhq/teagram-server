#!/usr/bin/env bash
set -euo pipefail

: "${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}"
: "${GITHUB_RUN_ID:?GITHUB_RUN_ID is required}"
: "${GH_TOKEN:?GH_TOKEN is required}"

attempt_1_conclusion="$(
  gh api \
    "repos/${GITHUB_REPOSITORY}/actions/runs/${GITHUB_RUN_ID}/attempts/1/jobs?per_page=100" \
    --jq '[.jobs[] | select(.name == "publish: k8s-images") | .conclusion] | first // ""'
)"

if [[ "$attempt_1_conclusion" != success ]]; then
  printf 'Refusing workflow rerun: initial Kubernetes image publication concluded %s\n' \
    "${attempt_1_conclusion:-with no conclusion}" >&2
  exit 1
fi

printf 'Initial Kubernetes image publication succeeded; safe to measure this rerun\n'
