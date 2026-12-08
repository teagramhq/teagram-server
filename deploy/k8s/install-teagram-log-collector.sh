#!/usr/bin/env bash
set -euo pipefail

readonly INSTANCE=teagram-k3s
readonly NAMESPACE=teagram-log-collector
readonly LOKI_ADDRESS=100.95.160.70
readonly LOKI_PORT=3100
readonly BUFFER_DIR=/var/lib/teagram-log-collector
SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
readonly SCRIPT_DIR
readonly COLLECTOR_DIR="$SCRIPT_DIR/log-collector"
readonly COLLECTOR_MANIFEST="$COLLECTOR_DIR/collector.yaml"
readonly CONFIG_RENDERER="$COLLECTOR_DIR/render-config.py"

fail() {
  printf 'teagram log collector install: %s\n' "$*" >&2
  exit 1
}

usage() {
  cat <<'USAGE'
Usage: install-teagram-log-collector.sh --dry-run | --apply | --rollback

  --dry-run  Check the reviewed files, the Loki route from the k3s node, and
             validate the namespace and DaemonSet against the server.
  --apply    Install the namespace, the collector ConfigMap and the DaemonSet.
  --rollback Delete the collector namespace and remove its buffer directory.

Run on alpha. Kubernetes administration uses `incus exec teagram-k3s -- k3s kubectl`;
the script needs no kubeconfig and never reads or prints Secret contents.
The collector holds no API token and no RBAC. Deploy. never applies these manifests.
USAGE
}

k() {
  incus exec --mode=non-interactive "$INSTANCE" -- k3s kubectl "$@"
}

loki_route_check() {
  # The Loki push endpoint is reached from the k3s node. A failure needs a tailnet
  # grant from teagram-k3s to 100.95.160.70 on TCP 3100, requested from the Steward.
  # stderr stays visible: a failed incus exec or a missing bash is not a network fault.
  if ! incus exec --mode=non-interactive "$INSTANCE" -- \
    timeout 5 bash -c "exec 3<>/dev/tcp/$LOKI_ADDRESS/$LOKI_PORT"; then
    fail "node $INSTANCE could not open $LOKI_ADDRESS:$LOKI_PORT (error above). If the error is a \
network failure, the tailnet grant (source teagram-k3s, destination $LOKI_ADDRESS, TCP $LOKI_PORT) \
is required first; otherwise fix the reported error and rerun"
  fi
}

[[ $# -eq 1 ]] || { usage >&2; exit 64; }
case "$1" in
  --dry-run|--apply|--rollback) mode=$1 ;;
  --help|-h) usage; exit 0 ;;
  *) usage >&2; exit 64 ;;
esac

command -v incus >/dev/null 2>&1 || fail 'incus is required'
command -v python3 >/dev/null 2>&1 || fail 'python3 is required'
[[ -f "$COLLECTOR_MANIFEST" ]] || fail "missing reviewed manifest: $COLLECTOR_MANIFEST"
[[ -f "$CONFIG_RENDERER" ]] || fail "missing reviewed renderer: $CONFIG_RENDERER"
incus info "$INSTANCE" >/dev/null || fail "Incus instance $INSTANCE is unavailable"

render_configmap() {
  python3 "$CONFIG_RENDERER"
}

namespace_exists() {
  k get namespace "$NAMESPACE" --ignore-not-found --output=name | grep --quiet .
}

case "$mode" in
  --dry-run)
    loki_route_check
    printf 'Loki route from %s to %s:%s is open.\n' "$INSTANCE" "$LOKI_ADDRESS" "$LOKI_PORT"
    render_configmap >/dev/null || fail 'the reviewed Fluent Bit config does not render'
    if namespace_exists; then
      k apply --dry-run=server --filename=- < "$COLLECTOR_MANIFEST"
      render_configmap | k apply --dry-run=server --filename=-
    else
      k create --dry-run=server --filename=- --output=name <<'YAML'
apiVersion: v1
kind: Namespace
metadata:
  name: teagram-log-collector
  labels:
    pod-security.kubernetes.io/enforce: privileged
    pod-security.kubernetes.io/enforce-version: v1.37
YAML
      printf 'Namespace %s is absent; its namespaced objects are validated on --apply.\n' "$NAMESPACE"
    fi
    printf 'No resources were changed. Apply with --apply.\n'
    ;;
  --apply)
    loki_route_check
    render_configmap >/dev/null || fail 'the reviewed Fluent Bit config does not render'
    k apply --filename=- < "$COLLECTOR_MANIFEST"
    render_configmap | k apply --filename=-
    k rollout status daemonset/teagram-log-collector --namespace "$NAMESPACE" --timeout=180s
    ;;
  --rollback)
    k delete namespace "$NAMESPACE" --ignore-not-found=true --wait=true --timeout=180s
    # Capture first so a listing error stops the script under set -e. Only an
    # empty result proves the pods are gone before the buffer is removed.
    remaining=$(k get pods --namespace "$NAMESPACE" --output=name) ||
      fail "could not list collector pods in $NAMESPACE"
    [[ -z "$remaining" ]] || fail "collector pods remain in $NAMESPACE"
    incus exec --mode=non-interactive "$INSTANCE" -- rm -rf --one-file-system -- "$BUFFER_DIR"
    printf 'Collector namespace and its buffer directory %s are removed. No other object was changed.\n' "$BUFFER_DIR"
    ;;
esac
