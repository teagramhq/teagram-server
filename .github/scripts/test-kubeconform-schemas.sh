#!/usr/bin/env bash
# The manifest check validates against committed schemas only: a kind or a
# Kubernetes version without one must fail it.
# shellcheck disable=SC2016 # single-quoted strings are literal workflow text
set -euo pipefail

workflow=.github/workflows/ci.yml
job='.jobs."check-k8s-manifests"'
schema_location="$(yq -r "$job.env.KUBECONFORM_SCHEMA_LOCATION" "$workflow")"
version="$(yq -r "$job.env.KUBERNETES_VERSION" "$workflow")"
tmp="$(mktemp -d)"
trap 'rm -rf -- "$tmp"' EXIT

fail() {
  printf 'kubeconform schema test: %s\n' "$1" >&2
  exit 1
}

# Joins continued lines, then keeps the kubeconform invocations.
calls="$(yq -r "$job.steps[].run // \"\"" "$workflow" |
  sed -e ':join' -e '/\\$/{N;s/\\\n//;b join' -e '}' |
  grep -E '^[[:space:]]*kubeconform ')" || fail 'no kubeconform call found in the manifest check'
while IFS= read -r call; do
  [[ "$call" == *' -schema-location "$KUBECONFORM_SCHEMA_LOCATION" '* &&
     "${call#*-schema-location}" != *-schema-location* &&
     "$call" != *-ignore-missing-schemas* ]] ||
    fail "call must use only the committed schemas: $call"
done <<< "$calls"

validate() {
  kubeconform -strict -schema-location "$schema_location" -kubernetes-version "$1" "$2"
}

expect_missing_schema() {
  local output
  if output="$(validate "$1" "$2" 2>&1)"; then
    fail "$3 passed without a committed schema"
  fi
  [[ "$output" == *'could not find schema for'* ]] ||
    fail "$3 failed for another reason: $output"
}

printf 'apiVersion: v1\nkind: Service\nmetadata:\n  name: check\n' > "$tmp/service.yaml"
printf 'apiVersion: apps/v1\nkind: DaemonSet\nmetadata:\n  name: check\n' > "$tmp/daemonset.yaml"

validate "$version" "$tmp/service.yaml" || fail 'a kind with a committed schema must pass'
expect_missing_schema "$version" "$tmp/daemonset.yaml" 'an uncommitted resource kind'
expect_missing_schema 1.0.0 "$tmp/service.yaml" 'an uncommitted Kubernetes version'
