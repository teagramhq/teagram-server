#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -P "$SCRIPT_DIR/../.." && pwd)
ROOTLESS_FIXTURE=false

if [[ "$EUID" -ne 0 ]]; then
  if command -v sudo >/dev/null 2>&1 && sudo -n true >/dev/null 2>&1; then
    exec sudo -n -- "$0" "$@"
  fi
  ROOTLESS_FIXTURE=true
fi

TEST_DIR=$(mktemp -d)
trap 'rm -rf -- "$TEST_DIR"' EXIT
TEST_ORIGIN="$TEST_DIR/origin.git"
TEST_REPO="$TEST_DIR/repo"
WRAPPER="$TEST_DIR/forced-command.sh"
GIT_SHIM_DIR="$TEST_DIR/bin"
GIT_RESET_LOG="$TEST_DIR/git-resets.log"
TARGET_SHA=$(git -C "$REPO_ROOT" rev-parse HEAD)
if PREVIOUS_SHA=$(git -C "$REPO_ROOT" rev-parse --verify "${TARGET_SHA}^2" 2>/dev/null); then
  :
elif PREVIOUS_SHA=$(git -C "$REPO_ROOT" rev-parse --verify "${TARGET_SHA}^1" 2>/dev/null); then
  :
else
  # This contract rejects pending maintenance before it resets the checkout,
  # so a shallow CI checkout can use the target itself as the prior revision.
  PREVIOUS_SHA=$TARGET_SHA
fi
ZERO_HASH=$(printf '%064d' 0)
REAL_GIT=$(command -v git)
export GIT_CONFIG_COUNT=1
export GIT_CONFIG_KEY_0=safe.directory
export GIT_CONFIG_VALUE_0="$REPO_ROOT"

git clone --bare --shared --quiet "$REPO_ROOT" "$TEST_ORIGIN"
git --git-dir "$TEST_ORIGIN" update-ref refs/heads/main "$TARGET_SHA"
git clone --quiet "$TEST_ORIGIN" "$TEST_REPO"
git -C "$TEST_REPO" checkout --quiet --detach "$PREVIOUS_SHA"

# Keep current helper code and its fixture state outside the previous checkout.
mkdir -p "$TEST_DIR/deploy/teagram-demo/nginx-config" "$TEST_DIR/.state/teagram-demo"
cp -- "$REPO_ROOT/deploy/teagram-demo/demo-common.sh" \
  "$TEST_DIR/deploy/teagram-demo/demo-common.sh"
cp -- "$REPO_ROOT/deploy/teagram-demo/nginx-config/nginx.conf" \
  "$REPO_ROOT/deploy/teagram-demo/nginx-config/common-locations.conf" \
  "$REPO_ROOT/deploy/teagram-demo/nginx-config/demo-common-locations.conf" \
  "$TEST_DIR/deploy/teagram-demo/nginx-config/"
if [[ "$ROOTLESS_FIXTURE" == true ]]; then
  printf '%s\n' "$PREVIOUS_SHA" "$TARGET_SHA" "$ZERO_HASH" "$ZERO_HASH" - "$ZERO_HASH" resetting \
    > "$TEST_DIR/transition"
  ln -s "$TEST_DIR/transition" "$TEST_DIR/.state/teagram-demo/postgres-config-transition"
else
  install -d -o root -g root -m 0700 "$TEST_DIR/.state/teagram-demo"
  printf '%s\n' "$PREVIOUS_SHA" "$TARGET_SHA" "$ZERO_HASH" "$ZERO_HASH" - "$ZERO_HASH" resetting \
    > "$TEST_DIR/.state/teagram-demo/postgres-config-transition"
  chown root:root "$TEST_DIR/.state/teagram-demo/postgres-config-transition"
  chmod 0600 "$TEST_DIR/.state/teagram-demo/postgres-config-transition"
fi

python3 - "$SCRIPT_DIR/forced-command.sh" "$WRAPPER" "$TEST_REPO" "$ROOTLESS_FIXTURE" <<'PY'
from pathlib import Path
import shlex
import sys

source = Path(sys.argv[1]).read_text(encoding="utf-8")
destination = Path(sys.argv[2])
repo = shlex.quote(sys.argv[3])
rootless = sys.argv[4] == "true"
original = "readonly REPO=/opt/teagram-demo"
original_common = 'source "$REPO/deploy/teagram-demo/demo-common.sh"'
if source.count(original) != 1:
    raise SystemExit("forced-command.sh: fixture repository path was not found exactly once")
if source.count(original_common) != 1:
    raise SystemExit("forced-command.sh: demo-common source was not found exactly once")
source = source.replace(original, f"readonly REPO={repo}")
source = source.replace(
    original_common,
    'source "$REPO_ROOT/deploy/teagram-demo/demo-common.sh"',
)
if rootless:
    root_guard = 'if [[ "$EUID" -ne 0 ]]; then'
    if source.count(root_guard) != 1:
        raise SystemExit("forced-command.sh: root guard was not found exactly once")
    source = source.replace(root_guard, "if false; then")
destination.write_text(source, encoding="utf-8")
destination.chmod(0o755)
PY

mkdir -m 0700 "$GIT_SHIM_DIR"
cat > "$GIT_SHIM_DIR/git" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
if [[ "${1:-}" == -C && "${2:-}" == "$TEST_REPO" &&
  "${3:-}" == reset && "${4:-}" == --hard ]]; then
  printf '%s\n' "${*:5}" >> "$GIT_RESET_LOG"
fi
exec "$REAL_GIT" "$@"
SH
chmod 0755 "$GIT_SHIM_DIR/git"

before=$(git -C "$TEST_REPO" rev-parse HEAD)
[[ "$before" == "$PREVIOUS_SHA" ]]
output=''
status=0
if output=$(PATH="$GIT_SHIM_DIR:$PATH" \
  TEST_REPO="$TEST_REPO" REAL_GIT="$REAL_GIT" GIT_RESET_LOG="$GIT_RESET_LOG" \
  REPO_ROOT="$TEST_DIR" \
  SSH_ORIGINAL_COMMAND="$TARGET_SHA sha256:$ZERO_HASH" \
  "$WRAPPER" 2>&1); then
  printf 'forced-command accepted a deployment while PostgreSQL maintenance was pending\n' >&2
  exit 1
else
  status=$?
fi
[[ "$status" == 1 ]] || {
  printf 'forced-command returned %s instead of rejecting pending maintenance: %s\n' "$status" "$output" >&2
  exit 1
}
if [[ "$ROOTLESS_FIXTURE" == true ]]; then
  expected_error='PostgreSQL configuration transition is missing, unsafe, or has invalid permissions'
else
  expected_error='weekly PostgreSQL maintenance transition is pending'
fi
[[ "$output" == *"$expected_error"* ]] || {
  printf 'forced-command did not reject pending maintenance before deployment: %s\n' "$output" >&2
  exit 1
}
after=$(git -C "$TEST_REPO" rev-parse HEAD)
[[ "$after" == "$before" ]] || {
  printf 'forced-command changed HEAD while maintenance was pending: before=%s after=%s\n' "$before" "$after" >&2
  exit 1
}
[[ ! -s "$GIT_RESET_LOG" ]] || {
  printf 'forced-command reset the checkout before rejecting pending maintenance: %s\n' "$(<"$GIT_RESET_LOG")" >&2
  exit 1
}

printf '%s\n' 'forced-command-pending-maintenance=passed checkout_unchanged=true'
