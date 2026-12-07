#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -P "$SCRIPT_DIR/../.." && pwd)
TARGET_RENDER=${1:?usage: test-forced-command-rollback.sh <rendered-compose.json>}
ROOTLESS_FIXTURE=false
if [[ "$EUID" -ne 0 ]]; then
  if command -v sudo >/dev/null 2>&1 && sudo -n true >/dev/null 2>&1; then
    exec sudo -n -- "$0" "$@"
  fi
  ROOTLESS_FIXTURE=true
fi

TMP_DIR=$(mktemp -d "$REPO_ROOT/.forced-command-rollback.XXXXXXXX")
NETWORK_NAME=
HOLDER_NAME=
EDGE_CONTAINER_NAME=
cleanup() {
  [[ -z "$EDGE_CONTAINER_NAME" ]] || docker rm -f "$EDGE_CONTAINER_NAME" >/dev/null 2>&1 || true
  [[ -z "$HOLDER_NAME" ]] || docker rm -f "$HOLDER_NAME" >/dev/null 2>&1 || true
  [[ -z "$NETWORK_NAME" ]] || docker network rm "$NETWORK_NAME" >/dev/null 2>&1 || true
  rm -rf -- "$TMP_DIR"
}
trap cleanup EXIT

EDGE_IMAGE=$(jq -er '.services.edge.image' "$TARGET_RENDER")
EDGE_PLATFORM=$(jq -er '.services.edge.platform' "$TARGET_RENDER")
NETWORK_NAME="teagram-demo-rollback-${BASHPID}"
HOLDER_NAME="teagram-demo-rollback-holder-${BASHPID}"
docker network create --driver bridge --subnet 198.18.130.0/24 "$NETWORK_NAME" >/dev/null
docker run --detach --name "$HOLDER_NAME" --network "$NETWORK_NAME" --ip 198.18.130.2 \
  --platform "$EDGE_PLATFORM" --entrypoint /bin/sh "$EDGE_IMAGE" -c 'sleep 3600' >/dev/null
occupied_address=$(docker inspect --format \
  '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$HOLDER_NAME")
[[ "$occupied_address" == 198.18.130.2 ]] || {
  printf 'fixture did not occupy the edge backend address: %s\n' "$occupied_address" >&2
  exit 1
}
if docker run --rm --network "$NETWORK_NAME" --ip 198.18.130.2 --platform "$EDGE_PLATFORM" \
  --entrypoint /bin/sh "$EDGE_IMAGE" -c true >/dev/null 2>&1; then
  printf '%s\n' 'fixture allowed a second container to claim the occupied edge address' >&2
  exit 1
fi

PREFLIGHT_FUNCTION="$TMP_DIR/check-edge-config.sh"
sed -n '/^demo_check_edge_config() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh" > "$PREFLIGHT_FUNCTION"
[[ -s "$PREFLIGHT_FUNCTION" ]] || {
  printf '%s\n' 'could not extract the edge configuration preflight' >&2
  exit 1
}
source "$PREFLIGHT_FUNCTION"
DEMO_SCRIPT_DIR=$SCRIPT_DIR
demo_check_edge_config "$TARGET_RENDER"

FORCED_REPO="$TMP_DIR/forced-repo"
FORCED_SOURCE_ROOT="$TMP_DIR/forced-source"
FORCED_GIT_SHIM="$TMP_DIR/forced-bin"
FORCED_WRAPPER="$TMP_DIR/forced-command.sh"
MOCK_DEPLOY="$TMP_DIR/mock-deploy-main.sh"
DIRECT_CONFIG="$TMP_DIR/direct-nginx.conf"
LEGACY_CONFIG="$TMP_DIR/legacy-nginx.conf"
SERVER_STATE="$TMP_DIR/server-state"
HEAD_STATE="$TMP_DIR/checkout-head"
RESET_LOG="$TMP_DIR/resets.log"
mkdir -p "$FORCED_REPO/.git" "$FORCED_REPO/.state/teagram-demo" \
  "$FORCED_REPO/deploy/teagram-demo/nginx-config" \
  "$FORCED_SOURCE_ROOT/deploy/teagram-demo" "$FORCED_GIT_SHIM"
cp "$SCRIPT_DIR/nginx-config/nginx.conf" "$DIRECT_CONFIG"
cp "$DIRECT_CONFIG" "$FORCED_REPO/deploy/teagram-demo/nginx-config/nginx.conf"
cp "$SCRIPT_DIR/nginx-config/common-locations.conf" \
  "$SCRIPT_DIR/nginx-config/demo-common-locations.conf" \
  "$FORCED_REPO/deploy/teagram-demo/nginx-config/"
chmod 0755 "$TMP_DIR" "$FORCED_REPO" "$FORCED_REPO/deploy" \
  "$FORCED_REPO/deploy/teagram-demo" "$FORCED_REPO/deploy/teagram-demo/nginx-config"
chmod 0644 "$FORCED_REPO/deploy/teagram-demo/nginx-config/"*.conf
python3 - "$DIRECT_CONFIG" "$LEGACY_CONFIG" <<'PY'
from pathlib import Path
import sys

direct = Path(sys.argv[1]).read_text(encoding="utf-8")
needle = "set $teagramd http://teagramd:2446;"
if direct.count(needle) != 1:
    raise SystemExit("direct edge config does not contain exactly one public server upstream")
Path(sys.argv[2]).write_text(
    direct.replace(needle, "set $teagramd http://haproxy:2446;"),
    encoding="utf-8",
)
PY
cat > "$FORCED_SOURCE_ROOT/deploy/teagram-demo/demo-common.sh" <<'SH'
demo_require_no_pending_postgres_config_transition() { :; }
SH
cat > "$MOCK_DEPLOY" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
grep -Fq 'set $teagramd http://teagramd:2446;' \
  "$FORCED_REPO/deploy/teagram-demo/nginx-config/nginx.conf"
! grep -Fq 'haproxy' "$FORCED_REPO/deploy/teagram-demo/nginx-config/nginx.conf"
printf 'previous\n' > "$SERVER_STATE"
exit 75
SH
chmod 0755 "$MOCK_DEPLOY"
printf '%s\n' previous-revision > "$HEAD_STATE"
TARGET_SHA=$(git -C "$REPO_ROOT" rev-parse HEAD)
ZERO_HASH=$(printf '%064d' 0)
cat > "$FORCED_GIT_SHIM/git" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
if [[ "${1:-}" != -C || "${2:-}" != "$FORCED_REPO" ]]; then
  exec "$REAL_GIT" "$@"
fi
shift 2
case "${1:-}" in
  diff|fetch) exit 0 ;;
  merge-base)
    if [[ "${3:-}" == "$FORCED_SHA" && "${4:-}" == origin/main ]]; then exit 0; fi
    if [[ "${3:-}" == "$FORCED_SHA" && "${4:-}" == previous-revision ]]; then exit 1; fi
    printf 'unexpected merge-base fixture request: %s\n' "$*" >&2
    exit 2
    ;;
  rev-parse)
    [[ "${2:-}" == HEAD ]] || exit 2
    cat "$HEAD_STATE"
    ;;
  reset)
    [[ "${2:-}" == --hard ]] || exit 2
    printf '%s\n' "${3:-}" >> "$RESET_LOG"
    if [[ "${3:-}" == "$FORCED_SHA" ]]; then
      cp "$DIRECT_CONFIG" "$FORCED_REPO/deploy/teagram-demo/nginx-config/nginx.conf"
      printf '%s\n' "$FORCED_SHA" > "$HEAD_STATE"
    elif [[ "${3:-}" == previous-revision ]]; then
      cp "$LEGACY_CONFIG" "$FORCED_REPO/deploy/teagram-demo/nginx-config/nginx.conf"
      printf '%s\n' previous-revision > "$HEAD_STATE"
    else
      exit 2
    fi
    ;;
  *) printf 'unexpected git fixture request: %s\n' "$*" >&2; exit 2 ;;
esac
SH
chmod 0755 "$FORCED_GIT_SHIM/git"
python3 - "$SCRIPT_DIR/forced-command.sh" "$FORCED_WRAPPER" "$FORCED_REPO" "$ROOTLESS_FIXTURE" <<'PY'
from pathlib import Path
import shlex
import sys

source = Path(sys.argv[1]).read_text(encoding="utf-8")
destination = Path(sys.argv[2])
repo = shlex.quote(sys.argv[3])
rootless = sys.argv[4] == "true"
# The first Charlie rollout enters through the installed pre-cutover wrapper.
pre_cutover_restore = r'''restore_checkout_after_deploy() {
  local deploy_rc=$1 previous=$2
  if (( deploy_rc == 75 )); then
    return 0
  fi
  if (( deploy_rc == 0 )); then
    return 0
  fi
  git -C "$REPO" reset --hard "$previous" || {
    echo "deploy failed and checkout restore failed; requested=$SHA previous=$previous" >&2
    return 1
  }
}'''
restore_start = source.index("restore_checkout_after_deploy() {")
restore_end = source.index("\n}\n", restore_start) + 2
source = source[:restore_start] + pre_cutover_restore + source[restore_end:]
if "deploy_rc == 76" in source:
    raise SystemExit("rollback fixture unexpectedly uses the post-cutover wrapper")
source = source.replace("readonly REPO=/opt/teagram-demo", f"readonly REPO={repo}")
source = source.replace(
    'source "$REPO/deploy/teagram-demo/demo-common.sh"',
    'source "$REPO_ROOT/deploy/teagram-demo/demo-common.sh"',
)
source = source.replace(
    'bash "$REPO/deploy/teagram-demo/deploy-main.sh" || deploy_rc=$?',
    'bash "$MOCK_DEPLOY_SCRIPT" || deploy_rc=$?',
)
if rootless:
    source = source.replace('if [[ "$EUID" -ne 0 ]]; then', "if false; then")
if "MOCK_DEPLOY_SCRIPT" not in source:
    raise SystemExit("forced-command test did not replace the server deploy entry")
destination.write_text(source, encoding="utf-8")
destination.chmod(0o755)
PY

status=0
output=
if output=$(PATH="$FORCED_GIT_SHIM:$PATH" \
  REAL_GIT="$(command -v git)" FORCED_REPO="$FORCED_REPO" FORCED_SHA="$TARGET_SHA" \
  DIRECT_CONFIG="$DIRECT_CONFIG" LEGACY_CONFIG="$LEGACY_CONFIG" \
  HEAD_STATE="$HEAD_STATE" RESET_LOG="$RESET_LOG" SERVER_STATE="$SERVER_STATE" \
  REPO_ROOT="$FORCED_SOURCE_ROOT" MOCK_DEPLOY_SCRIPT="$MOCK_DEPLOY" \
  SSH_ORIGINAL_COMMAND="$TARGET_SHA sha256:$ZERO_HASH" \
  "$FORCED_WRAPPER" 2>&1); then
  status=0
else
  status=$?
fi
[[ "$status" == 75 ]] || {
  printf 'forced command returned %s instead of verified-rollback status 75: %s\n' "$status" "$output" >&2
  exit 1
}
[[ "$(<"$HEAD_STATE")" == "$TARGET_SHA" && "$(<"$SERVER_STATE")" == previous ]] || {
  printf '%s\n' 'forced command did not preserve the candidate checkout after verified rollback' >&2
  exit 1
}
[[ "$(<"$RESET_LOG")" == "$TARGET_SHA" ]] || {
  printf 'forced command reset the checkout after verified rollback: %s\n' "$(<"$RESET_LOG")" >&2
  exit 1
}
grep -Fq 'set $teagramd http://teagramd:2446;' \
  "$FORCED_REPO/deploy/teagram-demo/nginx-config/nginx.conf" || {
  printf '%s\n' 'forced command reverted the direct edge upstream after rollback' >&2
  exit 1
}

docker rm -f "$HOLDER_NAME" >/dev/null
HOLDER_NAME=
EDGE_CONTAINER_NAME="teagram-demo-rollback-edge-${BASHPID}"
docker run --detach --name "$EDGE_CONTAINER_NAME" --network "$NETWORK_NAME" --ip 198.18.130.2 \
  --platform "$EDGE_PLATFORM" --read-only --user 101:101 \
  --cap-drop ALL --security-opt no-new-privileges \
  --tmpfs /tmp:rw,noexec,nosuid,size=16m,mode=1777 \
  --mount "type=bind,source=$FORCED_REPO/deploy/teagram-demo/nginx-config,target=/etc/nginx/demo,readonly" \
  --entrypoint nginx "$EDGE_IMAGE" -c /etc/nginx/demo/nginx.conf -g 'daemon off;' >/dev/null
response=
for attempt in $(seq 10); do
  if response=$(docker exec "$EDGE_CONTAINER_NAME" wget -qO- http://127.0.0.1:8080/healthz 2>/dev/null); then
    break
  fi
  sleep 1
done
[[ "$response" == ok ]] || {
  docker logs "$EDGE_CONTAINER_NAME" >&2 || true
  printf 'restarted edge returned an unexpected health response: %s\n' "$response" >&2
  exit 1
}
printf 'verified rollback preserved the direct Nginx config through wrapper exit and edge restart\n'
