#!/usr/bin/env bash
set -Eeuo pipefail
exec 3>&2

if (($# != 2)); then
  printf 'usage: %s <rendered-manifest> <source-sha>\n' "$0" >&2
  exit 2
fi

manifest="$1"
revision="$2"
if [[ ! -s "$manifest" || ! "$revision" =~ ^[0-9a-f]{40}$ ]]; then
  printf 'deploy-release: pass a manifest and full lowercase source SHA\n' >&2
  exit 2
fi

namespace=teagram
rollout_timeout="${ROLLOUT_TIMEOUT:-300s}"
# Production supplies the rendered image; the disposable CI overlay has no real proxy pod.
tailscale_proxy_image="${TAILSCALE_PROXY_IMAGE:-}"
readonly kubectl_api_retry_timeout_seconds=300
readonly kubectl_retry_attempt_timeout=10
kubectl_retry_deadline=0
apply_started=false
declare -A baseline_revisions=()
declare -A baseline_statefulset_hashes=()
declare -A baseline_revision_names=()
declare -A baseline_templates=()
declare -A baseline_replicas=()
readonly controllers=(
  statefulset/tailscale-proxy
  statefulset/postgres
  statefulset/rustfs
  statefulset/teagramd
  deployment/linklanding
  deployment/linkselector
  deployment/cloudflared
)

is_transient_kubectl_error() {
  case "$1" in
    *"Unable to connect to the server"*|*"connection refused"*|\
    *"connection reset"*|*"no route to host"*|*"i/o timeout"*|\
    *"context deadline exceeded"*|*"TLS handshake timeout"*|*"EOF"*|\
    *"timed out waiting for the condition"*|*"InternalError"*|\
    *"Client.Timeout exceeded"*|\
    *"ServiceUnavailable"*|*"Service Unavailable"*|*"Bad Gateway"*|\
    *"Gateway Timeout"*|*"Too Many Requests"*|\
    *"server is currently unable to handle"*) return 0 ;;
    *) return 1 ;;
  esac
}

kubectl() {
  local output last_error="" request_timeout_seconds
  local -a retry_args=("$@")
  local index
  if ((kubectl_retry_deadline == 0)); then
    command kubectl "$@"
    return
  fi
  if ((kubectl_retry_deadline <= SECONDS)); then
    printf 'deploy-release: Kubernetes API retry deadline expired before kubectl %s\n' \
      "$1" >&2
    return 1
  fi
  for index in "${!retry_args[@]}"; do
    if [[ "${retry_args[$index]}" == --timeout=* ]]; then
      retry_args[index]="--timeout=${kubectl_retry_attempt_timeout}s"
    fi
  done
  while ((SECONDS < kubectl_retry_deadline)); do
    request_timeout_seconds=$((kubectl_retry_deadline - SECONDS))
    if ((request_timeout_seconds > kubectl_retry_attempt_timeout)); then
      request_timeout_seconds=$kubectl_retry_attempt_timeout
    fi
    if output="$(command kubectl "${retry_args[@]}" \
      "--request-timeout=${request_timeout_seconds}s" 2>&1)"; then
      [[ -n "$output" ]] && printf '%s\n' "$output"
      return 0
    fi
    last_error="$output"
    if ! is_transient_kubectl_error "$last_error"; then
      printf '%s\n' "$last_error" >&2
      return 1
    fi
    printf 'deploy-release: Kubernetes API unavailable; retrying kubectl %s\n' \
      "$1" >&3
    sleep 2
  done
  printf 'deploy-release: Kubernetes API retry deadline expired for kubectl %s: %s\n' \
    "$1" "$last_error" >&2
  return 1
}

controller_revision() {
  local resource="$1" kind="$2" revision_name
  if [[ "$kind" == statefulset ]]; then
    revision_name="$(kubectl get "$resource" --namespace "$namespace" \
      --output 'jsonpath={.status.updateRevision}')"
    [[ -n "$revision_name" ]] || return 1
    kubectl get controllerrevision "$revision_name" --namespace "$namespace" \
      --output 'jsonpath={.revision}'
  else
    kubectl get "$resource" --namespace "$namespace" \
      --output 'jsonpath={.metadata.annotations.deployment\.kubernetes\.io/revision}'
  fi
}

deployment_revision_name() {
  local resource="$1" revision="$2" name replicasets_json
  name="${resource#deployment/}"
  replicasets_json="$(kubectl get replicasets --namespace "$namespace" --output json)" || return 1
  jq --raw-output --exit-status --arg name "$name" --arg revision "$revision" '
    [.items[]?
      | select(any(.metadata.ownerReferences[]?;
          .kind == "Deployment" and .name == $name and .controller == true))
      | select(.metadata.annotations["deployment.kubernetes.io/revision"] == $revision)
      | .metadata.labels["pod-template-hash"]
      | select(strings | length > 0)]
    | unique
    | if length == 1 then .[0] else error("expected one baseline ReplicaSet hash") end
  ' <<< "$replicasets_json"
}

deployment_revision_for_hash() {
  local resource="$1" revision_name="$2" name replicasets_json
  name="${resource#deployment/}"
  replicasets_json="$(kubectl get replicasets --namespace "$namespace" --output json)" || return 1
  jq --raw-output --exit-status --arg name "$name" --arg hash "$revision_name" '
    [.items[]?
      | select(any(.metadata.ownerReferences[]?;
          .kind == "Deployment" and .name == $name and .controller == true))
      | select(.metadata.labels["pod-template-hash"] == $hash)
      | .metadata.annotations["deployment.kubernetes.io/revision"]
      | select(strings | test("^[1-9][0-9]*$"))]
    | unique
    | if length == 1 then .[0] else error("expected one ReplicaSet revision for baseline hash") end
  ' <<< "$replicasets_json"
}

controller_template() {
  local resource="$1"
  kubectl get "$resource" --namespace "$namespace" --output json |
    jq --compact-output --sort-keys --exit-status \
      '.spec.template | select(type == "object")'
}

controller_replicas() {
  local resource="$1"
  kubectl get "$resource" --namespace "$namespace" --output json |
    jq --raw-output --exit-status '.spec.replicas // 1 | numbers'
}

controller_is_stable() {
  local resource="$1" kind="$2"
  kubectl get "$resource" --namespace "$namespace" --output json |
    jq --exit-status --arg kind "$kind" '
      (.spec.replicas // 1) as $desired
      | (.metadata.generation // 0) as $generation
      | (.status.observedGeneration // 0) >= $generation
        and (.status.replicas // 0) == $desired
        and (.status.updatedReplicas // 0) == $desired
        and (.status.readyReplicas // 0) == $desired
        and (.status.availableReplicas // $desired) == $desired
        and ($kind != "statefulset" or
          ((.status.currentRevision // "") != "" and
           .status.currentRevision == .status.updateRevision))
    ' >/dev/null
}

verify_tailscale_proxy() {
  local expected_image="$1" statefulset_json update_revision pods_json pod_name
  [[ "$expected_image" =~ ^ghcr\.io/tailscale/tailscale:[^@[:space:]]+@sha256:[0-9a-f]{64}$ ]] || {
    printf 'deploy-release: invalid expected Tailscale proxy image reference\n' >&2
    return 1
  }
  if ! statefulset_json="$(kubectl get statefulset/tailscale-proxy \
    --namespace "$namespace" --output json)"; then
    printf 'deploy-release: could not read the Tailscale proxy StatefulSet after rollout\n' >&2
    return 1
  fi
  if ! jq --exit-status --arg image "$expected_image" '
    .spec.replicas == 1
    and (.status.observedGeneration // 0) >= (.metadata.generation // 0)
    and .status.updatedReplicas == 1
    and .status.readyReplicas == 1
    and .status.currentRevision == .status.updateRevision
    and any(.spec.template.spec.containers[]?; .name == "tailscale" and .image == $image)
  ' <<< "$statefulset_json" >/dev/null; then
    printf 'deploy-release: Tailscale proxy StatefulSet is not Ready at the expected image %s\n' \
      "$expected_image" >&2
    return 1
  fi
  update_revision="$(jq -er '.status.updateRevision | strings | select(length > 0)' \
    <<< "$statefulset_json")" || {
    printf 'deploy-release: Tailscale proxy has no updated StatefulSet revision\n' >&2
    return 1
  }
  if ! pods_json="$(kubectl get pods --namespace "$namespace" \
    --selector=app.kubernetes.io/name=tailscale-proxy --output json)"; then
    printf 'deploy-release: could not list Tailscale proxy pods after rollout\n' >&2
    return 1
  fi
  if ! jq --exit-status --arg image "$expected_image" --arg revision "$update_revision" '
    (.items | length) == 1
    and any(.items[0].metadata.ownerReferences[]?;
      .kind == "StatefulSet" and .name == "tailscale-proxy" and .controller == true)
    and .items[0].metadata.labels["controller-revision-hash"] == $revision
    and any(.items[0].status.conditions[]?; .type == "Ready" and .status == "True")
    and any(.items[0].spec.containers[]?; .name == "tailscale" and .image == $image)
    and any(.items[0].status.containerStatuses[]?; .name == "tailscale" and .ready == true)
  ' <<< "$pods_json" >/dev/null; then
    printf 'deploy-release: the Ready Tailscale proxy pod does not match image %s and revision %s\n' \
      "$expected_image" "$update_revision" >&2
    return 1
  fi
  pod_name="$(jq -er '.items[0].metadata.name | strings' <<< "$pods_json")" || {
    printf 'deploy-release: Tailscale proxy pod name is missing after rollout\n' >&2
    return 1
  }
  printf 'tailscale-proxy=verified image=%s pod=%s revision=%s ready=true\n' \
    "$expected_image" "$pod_name" "$update_revision"
}

rendered_job_name() {
  local resources="$1" prefix="$2" matches
  matches="$(grep --extended-regexp --only-matching \
    "^job(\\.batch)?/${prefix}-[a-z0-9]+$" <<< "$resources" || true)"
  if [[ -z "$matches" || "$matches" == *$'\n'* ]]; then
    printf 'deploy-release: expected exactly one rendered %s Job\n' "$prefix" >&2
    return 1
  fi
  printf '%s\n' "${matches#*/}"
}

print_job_logs() {
  local job="$1"
  local previous_deadline="$kubectl_retry_deadline"
  kubectl_retry_deadline=$((SECONDS + kubectl_retry_attempt_timeout))
  if ((previous_deadline > SECONDS && previous_deadline < kubectl_retry_deadline)); then
    kubectl_retry_deadline=$previous_deadline
  fi
  kubectl logs "job/$job" --namespace "$namespace" --all-containers=true >&2 || true
  kubectl_retry_deadline=$previous_deadline
}

prepare_failed_job_retry() {
  local job="$1" job_json
  if ! job_json="$(kubectl get "job/$job" --namespace "$namespace" \
    --ignore-not-found=true --output json)"; then
    printf 'deploy-release: could not inspect existing Job %s before apply\n' "$job" >&2
    return 1
  fi
  [[ -n "$job_json" ]] || return 0
  if ! jq --exit-status 'type == "object" and .kind == "Job"' \
    <<< "$job_json" >/dev/null; then
    printf 'deploy-release: invalid API response while inspecting Job %s\n' "$job" >&2
    return 1
  fi
  if ! jq --exit-status \
    'any(.status.conditions[]?; .type == "Failed" and .status == "True")' \
    <<< "$job_json" >/dev/null; then
    return 0
  fi

  printf 'deploy-release: previous Job %s failed; logs follow before retry cleanup\n' \
    "$job" >&2
  print_job_logs "$job"
  # Use the existing patch permission; the deployer does not need Job delete access.
  if ! kubectl patch "job/$job" --namespace "$namespace" --type=merge \
    --patch '{"spec":{"ttlSecondsAfterFinished":0}}'; then
    printf 'deploy-release: could not expire failed Job %s for retry\n' "$job" >&2
    return 1
  fi
  if ! kubectl wait --for=delete "job/$job" --namespace "$namespace" \
    --timeout=60s; then
    printf 'deploy-release: failed Job %s did not expire for retry\n' "$job" >&2
    return 1
  fi
  printf 'deploy-release: expired failed Job %s; the next apply can recreate it\n' \
    "$job" >&2
}

wait_for_job() {
  local job="$1" timeout_seconds="$2" deadline job_json last_api_error=""
  local previous_deadline="$kubectl_retry_deadline" result=1 terminal_failure=false
  deadline=$((SECONDS + timeout_seconds))
  if ((previous_deadline > 0 && previous_deadline < deadline)); then
    deadline=$previous_deadline
  fi
  kubectl_retry_deadline=$deadline
  while ((SECONDS < deadline)); do
    if ! job_json="$(kubectl get "job/$job" --namespace "$namespace" \
      --output json 2>&1)"; then
      if ! is_transient_kubectl_error "$job_json"; then
        printf 'deploy-release: could not inspect Job %s: %s\n' \
          "$job" "$job_json" >&2
        terminal_failure=true
        break
      fi
      if [[ -z "$last_api_error" ]]; then
        printf 'deploy-release: Kubernetes API unavailable while inspecting Job %s; retrying until its deadline\n' \
          "$job" >&2
      fi
      last_api_error="$job_json"
      ((SECONDS < deadline)) || break
      sleep 5
      continue
    fi
    last_api_error=""
    if ! jq --exit-status 'type == "object" and .kind == "Job"' \
      <<< "$job_json" >/dev/null; then
      printf 'deploy-release: invalid API response while waiting for Job %s\n' "$job" >&2
      terminal_failure=true
      break
    fi
    if jq --exit-status \
      'any(.status.conditions[]?; .type == "Complete" and .status == "True")' \
      <<< "$job_json" >/dev/null; then
      result=0
      break
    fi
    if jq --exit-status \
      'any(.status.conditions[]?; .type == "Failed" and .status == "True")' \
      <<< "$job_json" >/dev/null; then
      printf 'deploy-release: Job %s failed; logs follow\n' "$job" >&2
      terminal_failure=true
      break
    fi
    if ((SECONDS < deadline)); then
      local sleep_seconds=$((deadline - SECONDS))
      ((sleep_seconds > 5)) && sleep_seconds=5
      sleep "$sleep_seconds"
    fi
  done
  if ((result != 0)); then
    if [[ "$terminal_failure" != true ]]; then
      if [[ -n "$last_api_error" ]]; then
        printf 'deploy-release: timed out waiting for Job %s; last API error: %s; logs follow\n' \
          "$job" "$last_api_error" >&2
      else
        printf 'deploy-release: timed out waiting for Job %s; logs follow\n' "$job" >&2
      fi
    fi
    print_job_logs "$job"
  fi
  kubectl_retry_deadline=$previous_deadline
  return "$result"
}

wait_for_statefulset_revision() {
  local resource="$1" expected_revision="$2" rollback_revision="$3" rollback_replicas="$4"
  local revision deadline=$((SECONDS + 60))
  while ((SECONDS < deadline)); do
    if ! revision="$(kubectl get "$resource" --namespace "$namespace" \
      --output 'jsonpath={.status.updateRevision}')"; then
      return 1
    fi
    if [[ "$revision" == "$expected_revision" ]]; then
      return 0
    fi
    sleep 1
  done
  log_rollback_failure "$resource" "$rollback_revision" "$rollback_replicas" \
    statefulset-revision-not-restored \
    "expected=$expected_revision actual=${revision:-unknown}"
  return 1
}

delete_stale_statefulset_pods() {
  local resource="$1" expected_revision="$2" rollback_revision="$3" rollback_replicas="$4"
  local name pods_json stale_pods pod pod_uid delete_options_file current_pod_json
  name="${resource#statefulset/}"
  if ! pods_json="$(kubectl get pods --namespace "$namespace" --output json)"; then
    log_rollback_failure "$resource" "$rollback_revision" "$rollback_replicas" pods-unreadable
    return 1
  fi
  if ! stale_pods="$(jq -r --arg name "$name" --arg revision "$expected_revision" '
    .items[]?
    | select(any(.metadata.ownerReferences[]?; .kind == "StatefulSet" and .name == $name))
    | select(.metadata.labels["controller-revision-hash"] != $revision)
    | [.metadata.name // "", .metadata.uid // ""] | @tsv
  ' <<< "$pods_json")"; then
    log_rollback_failure "$resource" "$rollback_revision" "$rollback_replicas" pods-unparseable
    return 1
  fi
  [[ -n "$stale_pods" ]] || return 0
  while IFS=$'\t' read -r pod pod_uid; do
    [[ -n "$pod" ]] || continue
    if [[ -z "$pod_uid" ]]; then
      log_rollback_failure "$resource" "$rollback_revision" "$rollback_replicas" \
        stale-pod-uid-missing "pod=$pod"
      return 1
    fi
    printf 'rollback=replacing-stale-pod resource=%s pod=%s revision=%s\n' \
      "$resource" "$pod" "$expected_revision" >&2
    if ! delete_options_file="$(mktemp "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/pod-delete-options.XXXXXX")" ||
      ! printf '{"apiVersion":"v1","kind":"DeleteOptions","preconditions":{"uid":"%s"}}' \
        "$pod_uid" > "$delete_options_file"; then
      if [[ -n "${delete_options_file:-}" ]]; then
        rm -f -- "$delete_options_file"
      fi
      log_rollback_failure "$resource" "$rollback_revision" "$rollback_replicas" \
        stale-pod-delete-options-failed "pod=$pod"
      return 1
    fi
    if ! kubectl delete --raw="/api/v1/namespaces/$namespace/pods/$pod" \
      --filename "$delete_options_file"; then
      rm -f -- "$delete_options_file"
      if ! current_pod_json="$(kubectl get pod "$pod" --namespace "$namespace" \
        --ignore-not-found=true --output json)"; then
        log_rollback_failure "$resource" "$rollback_revision" "$rollback_replicas" \
          stale-pod-delete-unconfirmed "pod=$pod"
        return 1
      fi
      if [[ -n "$current_pod_json" ]] && ! jq --exit-status \
        --arg name "$name" --arg uid "$pod_uid" --arg revision "$expected_revision" '
          type == "object"
          and (.metadata.uid | strings)
          and .metadata.uid != $uid
          and .metadata.labels["controller-revision-hash"] == $revision
          and any(.metadata.ownerReferences[]?;
            .kind == "StatefulSet" and .name == $name)
        ' <<< "$current_pod_json" >/dev/null; then
        log_rollback_failure "$resource" "$rollback_revision" "$rollback_replicas" \
          stale-pod-delete-failed "pod=$pod"
        return 1
      fi
      continue
    fi
    rm -f -- "$delete_options_file"
  done <<< "$stale_pods"
}

log_rollback_failure() {
  local resource="$1" revision="${2:-unknown}" replicas="${3:-unknown}"
  local reason="$4" detail="${5:-}" revision_name="${baseline_revision_names[$1]:-unknown}"
  printf 'rollback=failed resource=%s revision=%s replicas=%s' \
    "$resource" "$revision" "$replicas" >&2
  printf ' revision_name=%s' "$revision_name" >&2
  printf ' reason=%s' "$reason" >&2
  [[ -n "$detail" ]] && printf ' %s' "$detail" >&2
  printf '\n' >&2
}

rollback() {
  local status=$? resource kind baseline baseline_template current_template
  local baseline_count current_count controller_index
  local restored_template restored_replicas rollback_revision rollback_failed=0
  trap - EXIT
  if ((status != 0)) && [[ "$apply_started" == true ]]; then
    printf 'deploy=failed sha=%s; restoring previous workload revisions\n' "$revision" >&2
    for resource in "${controllers[@]}"; do
      printf 'rollback=baseline resource=%s revision=%s revision_name=%s replicas=%s\n' \
        "$resource" "${baseline_revisions[$resource]:-unknown}" \
        "${baseline_revision_names[$resource]:-unknown}" \
        "${baseline_replicas[$resource]:-unknown}" >&2
    done
    for ((controller_index = ${#controllers[@]} - 1; controller_index >= 0; controller_index--)); do
      kubectl_retry_deadline=$((SECONDS + kubectl_api_retry_timeout_seconds))
      resource="${controllers[$controller_index]}"
      kind="${resource%%/*}"
      baseline="${baseline_revisions[$resource]:-}"
      baseline_template="${baseline_templates[$resource]:-}"
      baseline_count="${baseline_replicas[$resource]:-}"
      if [[ -z "$baseline" ]]; then
        printf 'rollback=unavailable resource=%s revision=unknown reason=no-baseline\n' \
          "$resource" >&2
        rollback_failed=1
        continue
      fi
      if [[ -z "$baseline_template" ]]; then
        printf 'rollback=unavailable resource=%s revision=%s reason=no-template-baseline\n' \
          "$resource" "$baseline" >&2
        rollback_failed=1
        continue
      fi
      if ! current_template="$(controller_template "$resource" 2>/dev/null)"; then
        log_rollback_failure "$resource" "$baseline" "$baseline_count" template-unreadable
        rollback_failed=1
        continue
      fi
      if [[ ! "$baseline_count" =~ ^[0-9]+$ ]]; then
        printf 'rollback=unavailable resource=%s revision=%s reason=no-replica-baseline\n' \
          "$resource" "$baseline" >&2
        rollback_failed=1
        continue
      fi
      if ! current_count="$(controller_replicas "$resource" 2>/dev/null)"; then
        log_rollback_failure "$resource" "$baseline" "$baseline_count" replica-count-unreadable
        rollback_failed=1
        continue
      fi
      if [[ "$current_template" == "$baseline_template" &&
        "$current_count" == "$baseline_count" ]]; then
        continue
      fi
      if [[ "$current_template" != "$baseline_template" ]]; then
        if [[ "$kind" == deployment ]]; then
          if ! rollback_revision="$(deployment_revision_for_hash \
            "$resource" "${baseline_revision_names[$resource]:-}")"; then
            log_rollback_failure "$resource" "$baseline" "$baseline_count" \
              baseline-replicaset-unreadable
            rollback_failed=1
            continue
          fi
        else
          rollback_revision="$baseline"
        fi
        if ! kubectl rollout undo "$resource" --namespace "$namespace" \
          --to-revision="$rollback_revision"; then
          if ! restored_template="$(controller_template "$resource" 2>/dev/null)" ||
            [[ "$restored_template" != "$baseline_template" ]]; then
            log_rollback_failure "$resource" "$baseline" "$baseline_count" undo-failed
            rollback_failed=1
            continue
          fi
          printf 'rollback=undo-confirmed resource=%s revision=%s revision_name=%s\n' \
            "$resource" "$baseline" "${baseline_revision_names[$resource]:-unknown}" >&2
        fi
      fi
      if [[ "$current_count" != "$baseline_count" ]] &&
        ! kubectl patch "$resource" --namespace "$namespace" --type=merge \
          --patch "{\"spec\":{\"replicas\":$baseline_count}}"; then
        log_rollback_failure "$resource" "$baseline" "$baseline_count" replica-count-restore-failed
        rollback_failed=1
        continue
      fi
      if [[ "$kind" == statefulset && "$current_template" != "$baseline_template" ]]; then
        local baseline_hash="${baseline_statefulset_hashes[$resource]:-}"
        if [[ -z "$baseline_hash" ]] ||
          ! wait_for_statefulset_revision "$resource" "$baseline_hash" "$baseline" "$baseline_count" ||
          ! delete_stale_statefulset_pods "$resource" "$baseline_hash" "$baseline" "$baseline_count"; then
          log_rollback_failure "$resource" "$baseline" "$baseline_count" statefulset-pod-repair-failed
          rollback_failed=1
          continue
        fi
      fi
      if ! kubectl rollout status "$resource" --namespace "$namespace" \
        --timeout="$rollout_timeout"; then
        log_rollback_failure "$resource" "$baseline" "$baseline_count" rollout-not-ready
        rollback_failed=1
        continue
      fi
      if ! restored_template="$(controller_template "$resource" 2>/dev/null)"; then
        log_rollback_failure "$resource" "$baseline" "$baseline_count" restored-template-unreadable
        rollback_failed=1
        continue
      fi
      restored_replicas="$(controller_replicas "$resource" 2>/dev/null)" || {
        log_rollback_failure "$resource" "$baseline" "$baseline_count" replica-count-unreadable
        rollback_failed=1
        continue
      }
      if [[ "$restored_template" != "$baseline_template" ||
        "$restored_replicas" != "$baseline_count" ]]; then
        log_rollback_failure "$resource" "$baseline" "$baseline_count" spec-not-restored
        rollback_failed=1
        continue
      fi
      printf 'rollback=verified resource=%s revision=%s\n' "$resource" "$baseline" >&2
    done
    if ((rollback_failed != 0)); then
      printf '::error::automatic rollback did not restore every changed controller\n' >&2
      printf '%s\n' \
        'manual-recovery=use alpha-local instructions in deploy/k8s/README.md with rollback=baseline lines for controllers needing repair' >&2
    fi
  fi
  exit "$status"
}
trap rollback EXIT
trap 'printf "deploy-release failed at line %s: %s\\n" "$LINENO" "$BASH_COMMAND" >&2' ERR

rendered_resources="$(kubectl apply --dry-run=server --filename "$manifest" --output name)"
migration_job="$(rendered_job_name "$rendered_resources" db-migrations)"
rustfs_job="$(rendered_job_name "$rendered_resources" rustfs-init)"
for resource in "${controllers[@]}"; do
  kind="${resource%%/*}"
  if ! controller_is_stable "$resource" "$kind"; then
    printf 'deploy-release: %s is not fully stable; refusing to record a rollback baseline\n' \
      "$resource" >&2
    exit 1
  fi
  baseline_replicas["$resource"]="$(controller_replicas "$resource")"
  [[ "${baseline_replicas[$resource]}" =~ ^[0-9]+$ ]] || {
    printf 'deploy-release: no valid replica baseline for %s\n' "$resource" >&2
    exit 1
  }
  if [[ "$kind" == statefulset ]]; then
    baseline_hash="$(kubectl get "$resource" --namespace "$namespace" \
      --output 'jsonpath={.status.updateRevision}')"
    [[ -n "$baseline_hash" ]] || {
      printf 'deploy-release: no stable prior revision for %s\n' "$resource" >&2
      exit 1
    }
    baseline_statefulset_hashes["$resource"]="$baseline_hash"
    baseline_revision_names["$resource"]="$baseline_hash"
  fi
  if ! baseline_template="$(controller_template "$resource")"; then
    printf 'deploy-release: no stable prior template for %s\n' "$resource" >&2
    exit 1
  fi
  baseline_templates["$resource"]="$baseline_template"
  baseline="$(controller_revision "$resource" "$kind")"
  [[ "$baseline" =~ ^[1-9][0-9]*$ ]] || {
    printf 'deploy-release: no stable prior revision for %s\n' "$resource" >&2
    exit 1
  }
  baseline_revisions["$resource"]="$baseline"
  if [[ "$kind" == deployment ]]; then
    if ! baseline_revision_name="$(deployment_revision_name "$resource" "$baseline")"; then
      printf 'deploy-release: no stable prior ReplicaSet for %s revision %s\n' \
        "$resource" "$baseline" >&2
      exit 1
    fi
    baseline_revision_names["$resource"]="$baseline_revision_name"
  fi
done

prepare_failed_job_retry "$migration_job"
prepare_failed_job_retry "$rustfs_job"
apply_started=true
kubectl_retry_deadline=$((SECONDS + kubectl_api_retry_timeout_seconds))
applied_resources="$(kubectl apply --filename "$manifest" --output name)"
kubectl_retry_deadline=0
applied_migration_job="$(rendered_job_name "$applied_resources" db-migrations)"
applied_rustfs_job="$(rendered_job_name "$applied_resources" rustfs-init)"
[[ "$applied_migration_job" == "$migration_job" && "$applied_rustfs_job" == "$rustfs_job" ]] || {
  printf 'deploy-release: applied Job names did not match the server dry-run\n' >&2
  exit 1
}
wait_for_job "$migration_job" 900
wait_for_job "$rustfs_job" 600
for resource in "${controllers[@]}"; do
  if [[ "$resource" == statefulset/tailscale-proxy ]]; then
    kubectl_retry_deadline=$((SECONDS + kubectl_api_retry_timeout_seconds))
  fi
  kubectl rollout status "$resource" --namespace "$namespace" \
    --timeout="$rollout_timeout"
  if [[ "$resource" == statefulset/tailscale-proxy ]]; then
    kubectl_retry_deadline=0
  fi
done
if [[ -n "$tailscale_proxy_image" ]]; then
  kubectl_retry_deadline=$((SECONDS + kubectl_api_retry_timeout_seconds))
  verify_tailscale_proxy "$tailscale_proxy_image"
  kubectl_retry_deadline=0
else
  printf 'tailscale-proxy=skipped\n'
fi
cloudflared_replicas="$(kubectl get deployment cloudflared --namespace "$namespace" \
  --output 'jsonpath={.spec.replicas}')"
cloudflared_ready="$(kubectl get deployment cloudflared --namespace "$namespace" \
  --output 'jsonpath={.status.readyReplicas}')"
if [[ "$cloudflared_replicas" != 1 || "$cloudflared_ready" != 1 ]]; then
  printf 'deploy-release: expected exactly one ready k3s tunnel connector (replicas=%s ready=%s)\n' \
    "${cloudflared_replicas:-0}" "${cloudflared_ready:-0}" >&2
  exit 1
fi
python3 "$(dirname -- "${BASH_SOURCE[0]}")/verify-cloudflared-client-address-trust.py"
bash "$(dirname -- "${BASH_SOURCE[0]}")/smoke-production.sh"
bash "$(dirname -- "${BASH_SOURCE[0]}")/initialize-channel-post-expiring-summaries.sh" \
  "${TEAGRAMD_IMAGE:?TEAGRAMD_IMAGE must name the tested server image}"
printf 'rollout=verified sha=%s\n' "$revision"
