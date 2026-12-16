#!/usr/bin/env bash
set -euo pipefail

: "${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}"
: "${GITHUB_RUN_ID:?GITHUB_RUN_ID is required}"
: "${GITHUB_RUN_ATTEMPT:?GITHUB_RUN_ATTEMPT is required}"
: "${GITHUB_OUTPUT:?GITHUB_OUTPUT is required}"
: "${GH_TOKEN:?GH_TOKEN is required}"

if [[ ! "$GITHUB_RUN_ATTEMPT" =~ ^[0-9]+$ ]] || (( GITHUB_RUN_ATTEMPT < 2 )); then
  printf 'Refusing workflow rerun: invalid run attempt %s\n' "$GITHUB_RUN_ATTEMPT" >&2
  exit 1
fi

for ((attempt = 1; attempt < GITHUB_RUN_ATTEMPT; attempt++)); do
  conclusion="$(
    gh api \
      "repos/${GITHUB_REPOSITORY}/actions/runs/${GITHUB_RUN_ID}/attempts/${attempt}/jobs?per_page=100" \
      --jq '[.jobs[] | select(.name == "publish: k8s-images") | .conclusion] | first // ""'
  )"

  if [[ "$conclusion" == success ]]; then
    printf 'publish=false\n' >> "$GITHUB_OUTPUT"
    printf 'Kubernetes images were already published on attempt %s; skip publication\n' "$attempt"
    exit 0
  fi

  if [[ "$conclusion" != skipped ]]; then
    printf 'Refusing workflow rerun: Kubernetes image publication on attempt %s concluded %s\n' \
      "$attempt" "${conclusion:-with no conclusion}" >&2
    exit 1
  fi
done

printf 'publish=true\n' >> "$GITHUB_OUTPUT"
printf 'No earlier attempt published Kubernetes images; allow the first successful publication\n'
