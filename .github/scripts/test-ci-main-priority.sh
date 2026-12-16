#!/usr/bin/env bash
set -euo pipefail

workflow="${CI_WORKFLOW:-.github/workflows/ci.yml}"
priority_workflow="${CI_PRIORITY_WORKFLOW:-.github/workflows/pr-ci-priority.yml}"
recovery_workflow="${CI_RECOVERY_WORKFLOW:-.github/workflows/recover-cancelled-pr-ci.yml}"

fail() {
  printf '%s: %s\n' "$workflow" "$1" >&2
  exit 1
}

cancel_pattern='gh[[:space:]]+run[[:space:]]+cancel|actions/runs/[^[:space:]]+/(cancel|force-cancel)|actions/cancel'
for cancel_example in \
  'gh run cancel 123' \
  'gh api repos/example/actions/runs/123/cancel' \
  'gh api repos/example/actions/cancel' \
  'gh api repos/example/actions/runs/123/force-cancel'; do
  grep -q -E "$cancel_pattern" <<<"$cancel_example" ||
    fail "the cancellation guard misses $cancel_example"
done
if grep -R -n -E --exclude='test-ci-main-priority.sh' "$cancel_pattern" .github; then
  fail 'workflows and scripts must not cancel PR runs'
fi

if grep -nE 'ops-prioritize-main|ops-dispatch-pr-ci-recovery|recover-cancelled-pr-ci' "$workflow"; then
  fail 'CI must not gate its fan-out on cancellation or recovery jobs'
fi
[[ ! -e "$priority_workflow" ]] || fail 'the PR CI priority workflow must be absent'
[[ ! -e "$recovery_workflow" ]] || fail 'the cancelled PR recovery workflow must be absent'

[[ "$(yq -r '.jobs | has("ci")' "$workflow")" == true ]] ||
  fail 'the required CI aggregate must remain present'
expected_ci_condition="\${{ always() }}"
[[ "$(yq -r '.jobs.ci.if' "$workflow")" == "$expected_ci_condition" ]] ||
  fail 'the CI aggregate must still report failed fan-out lanes'
ci_needs="$(yq -r '.jobs.ci.needs | join(",")' "$workflow")"
[[ "$ci_needs" == *check-security* ]] ||
  fail 'the CI aggregate must still depend on required fan-out lanes'
[[ "$ci_needs" == *test-go* ]] ||
  fail 'the CI aggregate must still depend on the Go test lane'

publisher_if="$(yq -r '.jobs."publish-k8s-images".if' "$workflow")"
[[ "$publisher_if" == *"github.event_name == 'push' && github.ref == 'refs/heads/main'"* &&
   "$publisher_if" == *"github.event_name == 'pull_request' && github.event.pull_request.head.repo.full_name == github.repository"* &&
   "$publisher_if" != *"github.event_name == 'merge_group'"* ]] ||
  fail 'K8s image publication must run only on main pushes and same-repository pull requests'

rerun_guard_if="$(yq -r '.jobs."publish-k8s-images".steps[] | select(.name == "Determine safe Kubernetes image publication on PR reruns") | .if' "$workflow")"
[[ "$rerun_guard_if" == *"github.event_name == 'pull_request'"* &&
   "$rerun_guard_if" == *'github.run_attempt > 1'* ]] ||
  fail 'K8s image publication reruns must verify the first attempt'
rerun_guard_id="$(yq -r '.jobs."publish-k8s-images".steps[] | select(.name == "Determine safe Kubernetes image publication on PR reruns") | .id' "$workflow")"
[[ "$rerun_guard_id" == pr_k8s_publish_guard ]] ||
  fail 'K8s image publication reruns must expose the guard decision'
rerun_guard_run="$(yq -r '.jobs."publish-k8s-images".steps[] | select(.name == "Determine safe Kubernetes image publication on PR reruns") | .run' "$workflow")"
[[ "$rerun_guard_run" == 'bash .github/scripts/verify_pr_k8s_publish_attempt.sh' ]] ||
  fail 'K8s image publication reruns must use the tested first-attempt guard'
publisher_steps="$(yq -o=json '.jobs."publish-k8s-images".steps' "$workflow")"
guarded_publish_condition="steps.pr_k8s_publish_guard.outputs.publish == 'true'"
for step_name in \
  'actions/download-artifact@v8.0.2' \
  'Load the images that passed the k3s deployment check' \
  'Publish immutable commit tags and capture digests' \
  'Upload immutable image digests'; do
  jq --exit-status --arg name "$step_name" --arg publish_condition "$guarded_publish_condition" '
    any(.[ ];
      (.name == $name or .uses == $name)
      and (.if | contains("github.event_name != '\''pull_request'\''"))
      and (.if | contains("github.run_attempt == 1"))
      and (.if | contains($publish_condition))
    )
  ' <<<"$publisher_steps" >/dev/null ||
    fail "K8s image publication side effect $step_name must follow the guarded publish decision"
done

python3 -B .github/scripts/test_pr_k8s_publish_attempt.py

printf 'PR CI cancellation policy holds\n'
