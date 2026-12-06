#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
WORK_DIR=$(mktemp -d /tmp/teagram-demo-scheduling-test.XXXXXXXX)
HOLDER_PID=''
ACTIVITY_PID=''
LEGACY_WIPE_PID=''
RUNNER_RUN_DIR=''
cleanup() {
  local status=$?
  trap - EXIT HUP INT TERM
  : > "$WORK_DIR/handoff-inspect-release"
  : > "$WORK_DIR/handoff-compose-release"
  if [[ -n "$ACTIVITY_PID" ]]; then
    kill "$ACTIVITY_PID" 2>/dev/null || true
    wait "$ACTIVITY_PID" 2>/dev/null || true
  fi
  if [[ -n "$LEGACY_WIPE_PID" ]]; then
    kill "$LEGACY_WIPE_PID" 2>/dev/null || true
    wait "$LEGACY_WIPE_PID" 2>/dev/null || true
  fi
  if [[ -n "$HOLDER_PID" ]]; then
    kill "$HOLDER_PID" 2>/dev/null || true
    wait "$HOLDER_PID" 2>/dev/null || true
  fi
  if [[ -n "$RUNNER_RUN_DIR" && -d "$RUNNER_RUN_DIR" ]]; then
    chmod 0700 "$RUNNER_RUN_DIR" || status=1
  fi
  case "$WORK_DIR" in
    /tmp/teagram-demo-scheduling-test.????????) rm -rf -- "$WORK_DIR" || status=1 ;;
    *) printf '%s\n' 'test refused to remove an unexpected temporary path' >&2; status=1 ;;
  esac
  exit "$status"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

fail() {
  printf 'demo scheduling test: %s\n' "$1" >&2
  exit 1
}

# Start a background holder of the lock, then wait until it has the lock.
start_holder() {
  local mode=$1 lock=$2 ready=$3
  rm -f -- "$ready"
  (
    exec 7<"$lock"
    flock "$mode" 7
    : >"$ready"
    exec sleep 60
  ) &
  HOLDER_PID=$!
  local tries=0
  until [[ -e "$ready" ]]; do
    tries=$((tries + 1))
    ((tries < 200)) || fail 'lock holder did not start'
    sleep 0.05
  done
}

stop_holder() {
  kill "$HOLDER_PID" 2>/dev/null || true
  wait "$HOLDER_PID" 2>/dev/null || true
  HOLDER_PID=''
}

start_blocked_wipe() {
  local lock=$1 attempted=$2 acquired=$3
  rm -f -- "$attempted" "$acquired"
  (
    exec 7<"$lock"
    : > "$attempted"
    flock -x 7
    : > "$acquired"
    exec sleep 60
  ) &
  LEGACY_WIPE_PID=$!
  local tries=0
  until [[ -e "$attempted" ]]; do
    tries=$((tries + 1))
    ((tries < 200)) || fail 'legacy wipe did not start its lock attempt'
    sleep 0.01
  done
}

# Cron helpers: the crontab and pgrep are mocked, so the test needs no daemon.
BIN="$WORK_DIR/bin"
CRON_STORE="$WORK_DIR/crontab.txt"
CRON_WRITES="$WORK_DIR/crontab-writes.txt"
touch "$CRON_WRITES"
mkdir -p "$BIN"
cat > "$BIN/crontab" <<'SH'
#!/bin/sh
set -eu
case "${1:-}" in
  -l)
    [ -z "${CRONTAB_READ_DELAY:-}" ] || sleep "$CRONTAB_READ_DELAY"
    if [ -n "${CRONTAB_READ_ERROR:-}" ]; then
      printf '%s\n' "$CRONTAB_READ_ERROR" >&2
      exit 2
    fi
    [ -f "$CRON_STORE" ] || {
      if [ "${CRONTAB_ABSENT_STYLE:-gnu}" = busybox ]; then
        printf '%s\n' "crontab: can't open 'root': No such file or directory" >&2
      else
        printf '%s\n' 'no crontab for root' >&2
      fi
      exit 1
    }
    cat "$CRON_STORE"
    ;;
  -)
    temporary="$CRON_STORE.$$.tmp"
    cat > "$temporary"
    [ -z "${CRONTAB_WRITE_DELAY:-}" ] || sleep "$CRONTAB_WRITE_DELAY"
    mv -f "$temporary" "$CRON_STORE"
    printf '%s\n' write >> "$CRON_WRITES"
    ;;
  *) printf 'unexpected crontab call: %s\n' "$*" >&2; exit 1 ;;
esac
SH
cat > "$BIN/pgrep" <<'SH'
#!/bin/sh
[ "${MOCK_CROND:-0}" = 1 ]
SH
chmod 0755 "$BIN/crontab" "$BIN/pgrep"
export CRON_STORE CRON_WRITES
export PATH="$BIN:$PATH"
ACTIVITY_STATE_DIR="$WORK_DIR/cron-install-state"
mkdir -m 0700 "$ACTIVITY_STATE_DIR"

# shellcheck source=deploy/teagram-demo/demo-cron.sh
source "$SCRIPT_DIR/demo-cron.sh"
# shellcheck source=deploy/teagram-demo/activity-guards.sh
source "$SCRIPT_DIR/activity-guards.sh"
demo_fail() {
  printf 'teagram-demo: %s\n' "$1" >&2
  return 1
}

# Missing daemon: the installer must refuse and name crond.
if output=$(MOCK_CROND=0 demo_cron_require_daemon 2>&1); then
  fail 'daemon check accepted a host without a running cron daemon'
fi
[[ "$output" == *crond* ]] || fail "daemon message does not name crond: $output"
MOCK_CROND=1 demo_cron_require_daemon || fail 'daemon check rejected a running cron daemon'

# Cron entries: an unrelated job survives, and each install is idempotent.
CRONTAB_ABSENT_STYLE=busybox demo_cron_install_entry activity '*/10 * * * *' \
  /opt/teagram-demo/deploy/teagram-demo/run-activity.sh /var/log/teagram-demo/activity.log
[[ "$(grep -Fc -- '# teagram-demo:activity' "$CRON_STORE")" == 1 ]] || fail 'missing crontab was not initialized with the activity entry'
CRON_INSTALL_LOCK="$ACTIVITY_STATE_DIR/cron-install.lock"
[[ "$(stat -c '%u:%a' "$CRON_INSTALL_LOCK")" == "$(id -u):600" ]] ||
  fail 'default cron installer lock was not created safely under the activity state directory'

printf '%s\n' '17 4 * * * /usr/bin/true # unrelated job' > "$CRON_STORE"
before_store=$(cat "$CRON_STORE")
before_writes=$(wc -l < "$CRON_WRITES")
if output=$(CRONTAB_READ_ERROR='crontab: permission denied' demo_cron_install_entry activity '*/10 * * * *' \
  /opt/teagram-demo/deploy/teagram-demo/run-activity.sh /var/log/teagram-demo/activity.log 2>&1); then
  fail 'cron installer accepted a real crontab read error'
fi
[[ "$output" == *'could not read the root crontab'* ]] || fail "read error was not reported: $output"
[[ "$(cat "$CRON_STORE")" == "$before_store" ]] || fail 'read error replaced the existing crontab'
[[ "$(wc -l < "$CRON_WRITES")" == "$before_writes" ]] || fail 'read error attempted to write the crontab'

for invalid_env in 'TEAGRAM_DEMO_LIMA_ENV_FILE=/var/lib/teagram-demo/lima%env' \
  $'TEAGRAM_DEMO_LIMA_ENV_FILE=/var/lib/teagram-demo/lima\nenv' \
  $'TEAGRAM_DEMO_LIMA_ENV_FILE=/var/lib/teagram-demo/lima\renv'; do
  if demo_cron_install_entry weekly-wipe '0 3 * * 0' \
    /opt/teagram-demo/deploy/teagram-demo/wipe-weekly.sh /var/log/teagram-demo/weekly-wipe.log \
    "$invalid_env" >/dev/null 2>&1; then
    fail 'cron installer accepted a percent or line break in an environment assignment'
  fi
  [[ "$(cat "$CRON_STORE")" == "$before_store" ]] || fail 'invalid cron environment replaced the existing crontab'
  [[ "$(wc -l < "$CRON_WRITES")" == "$before_writes" ]] || fail 'invalid cron environment attempted to write the crontab'
done

for _ in 1 2; do
  demo_cron_install_entry activity '*/10 * * * *' \
    /opt/teagram-demo/deploy/teagram-demo/run-activity.sh /var/log/teagram-demo/activity.log
  demo_cron_install_entry weekly-wipe '0 3 * * 0' \
    /opt/teagram-demo/deploy/teagram-demo/wipe-weekly.sh /var/log/teagram-demo/weekly-wipe.log
done
[[ "$(grep -Fc -- '# teagram-demo:activity' "$CRON_STORE")" == 1 ]] || fail 'activity entry is not exactly one line'
[[ "$(grep -Fc -- '# teagram-demo:weekly-wipe' "$CRON_STORE")" == 1 ]] || fail 'weekly wipe entry is not exactly one line'
[[ "$(grep -Fc -- 'unrelated job' "$CRON_STORE")" == 1 ]] || fail 'unrelated crontab line was not preserved'
grep -Eq '^\*/10 \* \* \* \* cd /opt/teagram-demo && env PATH=[^ ]+ /opt/teagram-demo/deploy/teagram-demo/run-activity.sh >>/var/log/teagram-demo/activity.log 2>&1 # teagram-demo:activity$' "$CRON_STORE" ||
  fail 'activity cron line does not match the expected schedule and command'
grep -Eq '^0 3 \* \* 0 cd /opt/teagram-demo && env PATH=[^ ]+ /opt/teagram-demo/deploy/teagram-demo/wipe-weekly.sh >>/var/log/teagram-demo/weekly-wipe.log 2>&1 # teagram-demo:weekly-wipe$' "$CRON_STORE" ||
  fail 'weekly wipe cron line does not match the expected schedule and command'

# The weekly wipe carries the installer-selected target into a clean cron
# environment, including a custom Lima env path and an explicit Charlie choice.
CRON_REPO="$WORK_DIR/cron-repo"
CRON_WIPE="$CRON_REPO/deploy/teagram-demo/wipe-weekly.sh"
mkdir -p "$(dirname "$CRON_WIPE")"
cp "$SCRIPT_DIR/deploy-target.sh" "$CRON_REPO/deploy/teagram-demo/deploy-target.sh"
cat > "$CRON_WIPE" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
source "$SCRIPT_DIR/deploy-target.sh"
demo_select_deploy_target
printf '%s|%s\n' "$DEMO_DEPLOY_TARGET" "${TEAGRAM_DEMO_LIMA_ENV_FILE:-}" > "$CRON_ENV_CAPTURE"
SH
chmod 0755 "$CRON_WIPE"
DEMO_CRON_REPO=$CRON_REPO
LIMA_ENV_FILE="$WORK_DIR/lima settings/O'Brien.env"
mkdir -p "$(dirname "$LIMA_ENV_FILE")"
: > "$LIMA_ENV_FILE"
demo_cron_install_entry weekly-wipe '0 3 * * 0' \
  "$CRON_WIPE" "$WORK_DIR/weekly-wipe.log" \
  'DEMO_DEPLOY_TARGET=lima' "TEAGRAM_DEMO_LIMA_ENV_FILE=$LIMA_ENV_FILE"
WEEKLY_LINE=$(grep -F '# teagram-demo:weekly-wipe' "$CRON_STORE")
WEEKLY_COMMAND=${WEEKLY_LINE#0 3 * * 0 }
WEEKLY_COMMAND=${WEEKLY_COMMAND% # teagram-demo:weekly-wipe}
CRON_ENV_CAPTURE="$WORK_DIR/lima-cron-selection"
env -i CRON_ENV_CAPTURE="$CRON_ENV_CAPTURE" /bin/sh -c "$WEEKLY_COMMAND"
[[ "$(<"$CRON_ENV_CAPTURE")" == "lima|$LIMA_ENV_FILE" ]] ||
  fail 'weekly wipe cron entry did not preserve the custom Lima target and env path'

demo_cron_install_entry weekly-wipe '0 3 * * 0' \
  "$CRON_WIPE" "$WORK_DIR/weekly-wipe.log" 'DEMO_DEPLOY_TARGET=charlie'
WEEKLY_LINE=$(grep -F '# teagram-demo:weekly-wipe' "$CRON_STORE")
WEEKLY_COMMAND=${WEEKLY_LINE#0 3 * * 0 }
WEEKLY_COMMAND=${WEEKLY_COMMAND% # teagram-demo:weekly-wipe}
CRON_ENV_CAPTURE="$WORK_DIR/charlie-cron-selection"
env -i CRON_ENV_CAPTURE="$CRON_ENV_CAPTURE" TEAGRAM_DEMO_LIMA_ENV_FILE="$LIMA_ENV_FILE" \
  /bin/sh -c "$WEEKLY_COMMAND"
[[ "$(<"$CRON_ENV_CAPTURE")" == "charlie|$LIMA_ENV_FILE" ]] ||
  fail 'weekly wipe cron entry did not preserve the explicit Charlie target'
DEMO_CRON_REPO=/opt/teagram-demo

# Concurrent installers must serialize their complete read/replace/verify
# cycle, preserving both jobs and unrelated root crontab lines.
printf '%s\n' '17 4 * * * /usr/bin/true # unrelated concurrent job' > "$CRON_STORE"
: > "$CRON_WRITES"
CRONTAB_READ_DELAY=0.1
CRONTAB_WRITE_DELAY=0.1
export CRONTAB_READ_DELAY CRONTAB_WRITE_DELAY
(
  demo_cron_install_entry activity '*/10 * * * *' \
    /opt/teagram-demo/deploy/teagram-demo/run-activity.sh /var/log/teagram-demo/activity.log
) &
activity_install_pid=$!
(
  demo_cron_install_entry weekly-wipe '0 3 * * 0' \
    /opt/teagram-demo/deploy/teagram-demo/wipe-weekly.sh /var/log/teagram-demo/weekly-wipe.log
) &
wipe_install_pid=$!
if ! wait "$activity_install_pid"; then fail 'concurrent activity installer failed'; fi
if ! wait "$wipe_install_pid"; then fail 'concurrent weekly-wipe installer failed'; fi
unset CRONTAB_READ_DELAY CRONTAB_WRITE_DELAY
[[ "$(grep -Fc -- '# teagram-demo:activity' "$CRON_STORE")" == 1 ]] || fail 'concurrent installs lost the activity entry'
[[ "$(grep -Fc -- '# teagram-demo:weekly-wipe' "$CRON_STORE")" == 1 ]] || fail 'concurrent installs lost the weekly wipe entry'
[[ "$(grep -Fc -- 'unrelated concurrent job' "$CRON_STORE")" == 1 ]] || fail 'concurrent installs lost the unrelated crontab line'

# Activity inventory: must be a regular, non-symlink, mode 0600 file owned by the expected uid.
OWNER=$(id -u)
OTHER_UID=0
if [[ "$OWNER" == 0 ]]; then
  OTHER_UID=65534
fi
INVENTORY="$WORK_DIR/inventory.json"
printf '{}\n' > "$INVENTORY"
chmod 0600 "$INVENTORY"
demo_activity_inventory_check "$INVENTORY" "$OWNER" || fail 'valid inventory was rejected'
demo_activity_inventory_check "$INVENTORY" "$OTHER_UID" && fail 'inventory owned by another uid was accepted'
chmod 0644 "$INVENTORY"
demo_activity_inventory_check "$INVENTORY" "$OWNER" && fail 'inventory with mode 0644 was accepted'
chmod 0600 "$INVENTORY"
ln -s "$INVENTORY" "$WORK_DIR/inventory-link.json"
demo_activity_inventory_check "$WORK_DIR/inventory-link.json" "$OWNER" && fail 'symlinked inventory was accepted'
demo_activity_inventory_check "$WORK_DIR/missing.json" "$OWNER" && fail 'missing inventory was accepted'

# The host runner must distinguish lock contention from operational failures
# and must not invoke Docker for invalid inputs.
RUNNER_STATE="$WORK_DIR/activity-runner-state"
RUNNER_INVENTORY="$WORK_DIR/activity-runner-inventory.json"
RUNNER_BIN="$WORK_DIR/activity-runner-bin"
RUNNER_RUN_DIR="$WORK_DIR/activity-read-only-run"
RUNNER_RUNTIME_DIR="$RUNNER_RUN_DIR/teagram-demo-activity-credential"
ACTIVITY_LEGACY_READER="$WORK_DIR/legacy-activity-credential-reader"
mkdir -m 0700 "$RUNNER_STATE" "$RUNNER_BIN" "$RUNNER_RUN_DIR"
mkdir -m 0700 "$RUNNER_RUNTIME_DIR"
chmod 0555 "$RUNNER_RUN_DIR"
[[ "$(stat -c '%a' "$RUNNER_RUN_DIR")" == 555 ]] || fail 'test /run root is not read-only'
if setpriv --bounding-set=-dac_override -- bash -c \
  ': > "$1/outside-runtime-directory"' _ "$RUNNER_RUN_DIR" 2>/dev/null; then
  fail 'test /run root allowed writes outside the runtime directory'
fi
go build -o "$ACTIVITY_LEGACY_READER" "$SCRIPT_DIR/testdata/legacy-activity-credential-reader.go"
printf '%s\n' '{"demo_ren":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}' > "$RUNNER_INVENTORY"
chmod 0600 "$RUNNER_INVENTORY"
cat > "$RUNNER_BIN/docker" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
case "${1:-} ${2:-}" in
  'image inspect')
    printf '%s\n' image-inspect >> "$ACTIVITY_DOCKER_CALLS"
    if [[ -n "${ACTIVITY_INSPECT_STARTED:-}" ]]; then
      : > "$ACTIVITY_INSPECT_STARTED"
      until [[ -e "$ACTIVITY_INSPECT_RELEASE" ]]; do sleep 0.01; done
    fi
    printf '%s\n' "${ACTIVITY_IMAGE_LOCK_LABEL:-<no value>}"
    ;;
  'compose run')
    printf '%s\n' compose >> "$ACTIVITY_DOCKER_CALLS"
    printf '%s\n' "$@" >> "$ACTIVITY_DOCKER_ARGS"
    inventory_source=''
    legacy_lock_source=''
    while (($#)); do
      if [[ "$1" == --volume ]]; then
        volume=$2
        case "$volume" in
          *:/run/secrets/demo-activity-inventory.json:ro)
            inventory_source=${volume%:/run/secrets/demo-activity-inventory.json:ro}
            ;;
          *:/var/lib/teagram-demo-activity/activity.lock:rw)
            legacy_lock_source=${volume%:/var/lib/teagram-demo-activity/activity.lock:rw}
            ;;
        esac
        shift 2
      else
        shift
      fi
    done
    [[ -n "$inventory_source" ]] || { printf '%s\n' 'inventory bind mount is missing' >&2; exit 1; }
    if [[ "${ACTIVITY_IMAGE_LOCK_LABEL:-<no value>}" == container-activity.lock ]]; then
      [[ "$inventory_source" == "$ACTIVITY_TEST_INVENTORY" ]] || {
        printf '%s\n' 'new image did not receive the host inventory directly' >&2
        exit 1
      }
      [[ "$(stat -c '%a' "$inventory_source")" == 600 ]] || {
        printf '%s\n' 'new image inventory mode changed unexpectedly' >&2
        exit 1
      }
      if (exec 8<"$ACTIVITY_TEST_STATE/activity.lock"; flock -x -n 8); then
        printf '%s\n' 'new image did not inherit the host activity lock' >&2
        exit 1
      fi
      if [[ ! -e "$ACTIVITY_TEST_STATE/container-activity.lock" ]]; then
        : > "$ACTIVITY_TEST_STATE/container-activity.lock"
        chmod 0600 "$ACTIVITY_TEST_STATE/container-activity.lock"
      fi
    else
      case "$inventory_source" in
        "$ACTIVITY_TEST_LEGACY_COPY_PREFIX"*) ;;
        *)
          printf '%s\n' 'legacy inventory copy was not staged inside the selected private directory' >&2
          exit 1
          ;;
      esac
      [[ -n "$legacy_lock_source" && "$legacy_lock_source" == "$ACTIVITY_TEST_STATE/container-activity.lock" ]] || {
        printf '%s\n' 'legacy image activity lock was not aliased to the common container lock' >&2
        exit 1
      }
      [[ "$(stat -c '%u:%a' "$legacy_lock_source")" == "$ACTIVITY_TEST_OWNER:600" ]] || {
        printf '%s\n' 'legacy image activity lock alias is unsafe' >&2
        exit 1
      }
      "$ACTIVITY_LEGACY_READER" "$inventory_source" >> "$ACTIVITY_DOCKER_CALLS"
      [[ "$(stat -c '%u:%a' "$inventory_source")" == "$ACTIVITY_TEST_OWNER:400" ]] || {
        printf '%s\n' 'legacy inventory was not copied with mode 0400' >&2
        exit 1
      }
    fi
    exec 8<"$ACTIVITY_TEST_STATE/container-activity.lock"
    flock -x -n 8 || { printf '%s\n' 'container activity lock is busy' >&2; exit 1; }
    if [[ -n "${ACTIVITY_COMPOSE_STARTED:-}" ]]; then
      : > "$ACTIVITY_COMPOSE_STARTED"
      until [[ -e "$ACTIVITY_COMPOSE_RELEASE" ]]; do sleep 0.01; done
    fi
    ;;
  *)
    printf 'unexpected docker call: %s\n' "$*" >&2
    exit 2
    ;;
esac
SH
chmod 0755 "$RUNNER_BIN/docker"
cat > "$WORK_DIR/run-activity-harness.sh" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
source "$ACTIVITY_RUNNER"
demo_require_root() {
  [[ "${ACTIVITY_ROOT_ALLOWED:-1}" == 1 ]] || demo_fail 'injected root check failed'
}
demo_require_env() { :; }
demo_compose() { docker compose "$@"; }
demo_compose_image_ref() { printf '%s\n' "${ACTIVITY_TEST_IMAGE_REF:-teagramd:fixture}"; }
if [[ "${ACTIVITY_SKIP_LOCK_PREPARE:-0}" == 1 ]]; then
  demo_wipe_lock_prepare() { :; }
fi
demo_run_activity "$ACTIVITY_TEST_STATE" "$ACTIVITY_TEST_INVENTORY" "$ACTIVITY_TEST_OWNER" \
  "$ACTIVITY_TEST_SETTINGS" "${ACTIVITY_TEST_COMPAT_RUNTIME_DIR:-}" "${ACTIVITY_TEST_RUN_DIR:-}"
SH
chmod 0755 "$WORK_DIR/run-activity-harness.sh"
export ACTIVITY_RUNNER="$SCRIPT_DIR/run-activity.sh"
export ACTIVITY_TEST_STATE="$RUNNER_STATE"
export ACTIVITY_TEST_INVENTORY="$RUNNER_INVENTORY"
export ACTIVITY_TEST_OWNER="$OWNER"
export ACTIVITY_TEST_SETTINGS="$WORK_DIR/missing-activity-settings"
export ACTIVITY_DOCKER_CALLS="$WORK_DIR/activity-docker-calls"
export ACTIVITY_DOCKER_ARGS="$WORK_DIR/activity-docker-args"
export ACTIVITY_LEGACY_READER
export ACTIVITY_TEST_IMAGE_REF=teagramd:fixture
export ACTIVITY_IMAGE_LOCK_LABEL=container-activity.lock

: > "$ACTIVITY_DOCKER_CALLS"
: > "$ACTIVITY_DOCKER_ARGS"
: > "$RUNNER_STATE/wipe.lock"
chmod 0600 "$RUNNER_STATE/wipe.lock"
: > "$RUNNER_STATE/activity.lock"
chmod 0600 "$RUNNER_STATE/activity.lock"
start_holder -x "$RUNNER_STATE/wipe.lock" "$WORK_DIR/activity-wipe-holder.ready"
ACTIVITY_ROOT_ALLOWED=1 PATH="$RUNNER_BIN:$PATH" "$WORK_DIR/run-activity-harness.sh" > "$WORK_DIR/activity-busy.out" 2>&1 ||
  fail 'busy wipe lock made the activity runner fail'
[[ "$(<"$WORK_DIR/activity-busy.out")" == *'skipped: wipe running'* ]] || fail 'busy wipe lock was not reported as a skip'
[[ ! -s "$ACTIVITY_DOCKER_CALLS" ]] || fail 'activity runner invoked Docker while wipe held the lock'
stop_holder

# A manually installed systemd wipe may still hold activity.lock without the
# new wipe.lock. The first updated run may create wipe.lock, but must still
# skip before launching Docker during that reset.
LEGACY_TRANSITION_STATE="$WORK_DIR/legacy-transition-state"
mkdir -m 0700 "$LEGACY_TRANSITION_STATE"
: > "$LEGACY_TRANSITION_STATE/activity.lock"
chmod 0600 "$LEGACY_TRANSITION_STATE/activity.lock"
: > "$ACTIVITY_DOCKER_CALLS"
start_holder -x "$LEGACY_TRANSITION_STATE/activity.lock" "$WORK_DIR/legacy-wipe-holder.ready"
ACTIVITY_ROOT_ALLOWED=1 ACTIVITY_TEST_STATE="$LEGACY_TRANSITION_STATE" PATH="$RUNNER_BIN:$PATH" \
  "$WORK_DIR/run-activity-harness.sh" > "$WORK_DIR/activity-legacy-wipe.out" 2>&1 ||
  fail 'legacy wipe lock made the activity runner fail'
[[ "$(<"$WORK_DIR/activity-legacy-wipe.out")" == *'skipped: wipe running'* ]] ||
  fail 'legacy wipe lock was not reported as a skip'
[[ ! -s "$ACTIVITY_DOCKER_CALLS" ]] || fail 'activity runner invoked Docker while the legacy wipe held activity.lock'
[[ -f "$LEGACY_TRANSITION_STATE/wipe.lock" ]] || fail 'first updated activity run did not prepare wipe.lock during migration'
stop_holder

chmod 0644 "$RUNNER_INVENTORY"
: > "$ACTIVITY_DOCKER_CALLS"
if ACTIVITY_ROOT_ALLOWED=1 PATH="$RUNNER_BIN:$PATH" "$WORK_DIR/run-activity-harness.sh" > "$WORK_DIR/activity-invalid-inventory.out" 2>&1; then
  fail 'activity runner accepted a mode 0644 inventory'
fi
[[ ! -s "$ACTIVITY_DOCKER_CALLS" ]] || fail 'invalid inventory still invoked Docker'
chmod 0600 "$RUNNER_INVENTORY"

# Skip prepare only in this injected case so the runner reaches the failed-open
# path; it must fail instead of reporting a contention skip.
mkdir -m 0700 "$WORK_DIR/missing-lock-state"
if ACTIVITY_ROOT_ALLOWED=1 ACTIVITY_SKIP_LOCK_PREPARE=1 \
  ACTIVITY_TEST_STATE="$WORK_DIR/missing-lock-state" PATH="$RUNNER_BIN:$PATH" \
  "$WORK_DIR/run-activity-harness.sh" > "$WORK_DIR/activity-lock-open.out" 2>&1; then
  fail 'activity runner accepted a missing lock file'
fi
[[ "$(<"$WORK_DIR/activity-lock-open.out")" == *'could not open the shared activity lock'* ]] ||
  fail 'failed lock open did not report an operational error'
[[ ! -s "$ACTIVITY_DOCKER_CALLS" ]] || fail 'failed lock open still invoked Docker'

: > "$ACTIVITY_DOCKER_CALLS"
if ACTIVITY_ROOT_ALLOWED=0 PATH="$RUNNER_BIN:$PATH" "$WORK_DIR/run-activity-harness.sh" > "$WORK_DIR/activity-root.out" 2>&1; then
  fail 'activity runner accepted a failed injected root check'
fi
[[ ! -s "$ACTIVITY_DOCKER_CALLS" ]] || fail 'failed root check still invoked Docker'

mkdir -p "$WORK_DIR/flock-error-bin"
cat > "$WORK_DIR/flock-error-bin/flock" <<'SH'
#!/bin/sh
printf '%s\n' 'injected flock failure' >&2
exit 2
SH
chmod 0755 "$WORK_DIR/flock-error-bin/flock"
: > "$ACTIVITY_DOCKER_CALLS"
if ACTIVITY_ROOT_ALLOWED=1 PATH="$RUNNER_BIN:$WORK_DIR/flock-error-bin:$PATH" \
  "$WORK_DIR/run-activity-harness.sh" > "$WORK_DIR/activity-flock-error.out" 2>&1; then
  fail 'activity runner accepted a flock operational failure'
fi
[[ "$(<"$WORK_DIR/activity-flock-error.out")" == *'injected flock failure'* ]] ||
  fail 'flock operational failure was not reported'
[[ ! -s "$ACTIVITY_DOCKER_CALLS" ]] || fail 'flock operational failure still invoked Docker'

: > "$ACTIVITY_DOCKER_CALLS"
: > "$ACTIVITY_DOCKER_ARGS"
ACTIVITY_ROOT_ALLOWED=1 PATH="$RUNNER_BIN:$PATH" "$WORK_DIR/run-activity-harness.sh" ||
  fail 'activity runner rejected a free shared lock'
grep -Fxq 'compose' "$ACTIVITY_DOCKER_CALLS" || fail 'free lock did not invoke Docker Compose'
grep -Fxq -- "$RUNNER_INVENTORY:/run/secrets/demo-activity-inventory.json:ro" "$ACTIVITY_DOCKER_ARGS" ||
  fail 'activity runner did not pass the read-only inventory bind mount'

# A pre-migration image still takes activity.lock exclusively inside the
# container and requires a mode 0400 inventory. The runner aliases its old
# lock path to the common container lock and copies credentials privately.
: > "$ACTIVITY_DOCKER_CALLS"
: > "$ACTIVITY_DOCKER_ARGS"
ACTIVITY_IMAGE_LOCK_LABEL='<no value>' ACTIVITY_ROOT_ALLOWED=1 \
  ACTIVITY_TEST_COMPAT_RUNTIME_DIR="$RUNNER_RUNTIME_DIR" ACTIVITY_TEST_RUN_DIR="$RUNNER_RUN_DIR" \
  ACTIVITY_TEST_LEGACY_COPY_PREFIX="$RUNNER_RUNTIME_DIR/legacy." \
  PATH="$RUNNER_BIN:$PATH" \
  "$WORK_DIR/run-activity-harness.sh" || fail 'legacy activity image could not run with the host wrapper'
grep -Fxq 'legacy activity credential read' "$ACTIVITY_DOCKER_CALLS" ||
  fail 'pre-change activity reader could not read its mode 0400 credential copy'
grep -Fxq 'compose' "$ACTIVITY_DOCKER_CALLS" || fail 'legacy image did not reach Docker Compose'
grep -Fq -- "$RUNNER_RUNTIME_DIR/legacy." "$ACTIVITY_DOCKER_ARGS" ||
  fail 'legacy image did not stage its private credential copy in the writable runtime directory'
grep -Fq -- "$RUNNER_STATE/container-activity.lock:/var/lib/teagram-demo-activity/activity.lock:rw" "$ACTIVITY_DOCKER_ARGS" ||
  fail 'legacy image activity lock was not mapped to the common container lock'
[[ ! -e "$(find "$RUNNER_RUNTIME_DIR" -mindepth 1 -maxdepth 1 -type d -print -quit)" ]] ||
  fail 'legacy credential copy survived the activity run'

# Cron has no systemd runtime directory, so its legacy-image copy uses writable /run.
CRON_RUN_DIR="$WORK_DIR/activity-cron-run"
mkdir -m 0700 "$CRON_RUN_DIR"
: > "$ACTIVITY_DOCKER_CALLS"
: > "$ACTIVITY_DOCKER_ARGS"
ACTIVITY_IMAGE_LOCK_LABEL='<no value>' ACTIVITY_ROOT_ALLOWED=1 \
  ACTIVITY_TEST_COMPAT_RUNTIME_DIR="$CRON_RUN_DIR/missing-runtime-directory" \
  ACTIVITY_TEST_RUN_DIR="$CRON_RUN_DIR" \
  ACTIVITY_TEST_LEGACY_COPY_PREFIX="$CRON_RUN_DIR/teagram-demo-activity." \
  PATH="$RUNNER_BIN:$PATH" \
  "$WORK_DIR/run-activity-harness.sh" || fail 'legacy activity image could not use cron temporary storage'
grep -Fxq 'legacy activity credential read' "$ACTIVITY_DOCKER_CALLS" ||
  fail 'legacy cron image could not read its mode 0400 credential copy'
[[ ! -e "$(find "$CRON_RUN_DIR" -mindepth 1 -maxdepth 1 -type d -print -quit)" ]] ||
  fail 'legacy cron credential copy survived the activity run'

# A systemd wipe can select the legacy lock before the runner creates wipe.lock.
# If it starts during image preparation, it must wait until the activity run exits.
HANDOFF_STATE="$WORK_DIR/legacy-handoff-state"
mkdir -m 0700 "$HANDOFF_STATE"
: > "$HANDOFF_STATE/activity.lock"
chmod 0600 "$HANDOFF_STATE/activity.lock"
HANDOFF_SELECTED_LOCK=$(
  demo_wipe_lock_state_dir_writable() { return 1; }
  demo_wipe_lock_select "$HANDOFF_STATE/wipe.lock" "$OWNER" 2>/dev/null
)
[[ "$HANDOFF_SELECTED_LOCK" == "$HANDOFF_STATE/activity.lock" && ! -e "$HANDOFF_STATE/wipe.lock" ]] ||
  fail 'legacy wipe did not select activity.lock before the new lock existed'
: > "$ACTIVITY_DOCKER_CALLS"
: > "$ACTIVITY_DOCKER_ARGS"
HANDOFF_INSPECT_STARTED="$WORK_DIR/handoff-inspect-started"
HANDOFF_INSPECT_RELEASE="$WORK_DIR/handoff-inspect-release"
HANDOFF_COMPOSE_STARTED="$WORK_DIR/handoff-compose-started"
HANDOFF_COMPOSE_RELEASE="$WORK_DIR/handoff-compose-release"
rm -f -- "$HANDOFF_INSPECT_STARTED" "$HANDOFF_INSPECT_RELEASE" \
  "$HANDOFF_COMPOSE_STARTED" "$HANDOFF_COMPOSE_RELEASE" \
  "$WORK_DIR/handoff-wipe-attempted" "$WORK_DIR/handoff-wipe-acquired"
ACTIVITY_IMAGE_LOCK_LABEL='<no value>' ACTIVITY_TEST_STATE="$HANDOFF_STATE" \
  ACTIVITY_TEST_COMPAT_RUNTIME_DIR="$RUNNER_RUNTIME_DIR" ACTIVITY_TEST_RUN_DIR="$RUNNER_RUN_DIR" \
  ACTIVITY_TEST_LEGACY_COPY_PREFIX="$RUNNER_RUNTIME_DIR/legacy." \
  ACTIVITY_INSPECT_STARTED="$HANDOFF_INSPECT_STARTED" \
  ACTIVITY_INSPECT_RELEASE="$HANDOFF_INSPECT_RELEASE" \
  ACTIVITY_COMPOSE_STARTED="$HANDOFF_COMPOSE_STARTED" \
  ACTIVITY_COMPOSE_RELEASE="$HANDOFF_COMPOSE_RELEASE" \
  ACTIVITY_ROOT_ALLOWED=1 PATH="$RUNNER_BIN:$PATH" \
  "$WORK_DIR/run-activity-harness.sh" > "$WORK_DIR/handoff-activity.out" 2>&1 &
ACTIVITY_PID=$!
tries=0
until [[ -e "$HANDOFF_INSPECT_STARTED" ]]; do
  tries=$((tries + 1))
  ((tries < 200)) || fail 'activity runner did not reach image inspection'
  sleep 0.01
done
start_blocked_wipe "$HANDOFF_SELECTED_LOCK" "$WORK_DIR/handoff-wipe-attempted" "$WORK_DIR/handoff-wipe-acquired"
sleep 0.05
[[ ! -e "$WORK_DIR/handoff-wipe-acquired" ]] || fail 'legacy wipe acquired activity.lock during image inspection'
: > "$HANDOFF_INSPECT_RELEASE"
tries=0
until [[ -e "$HANDOFF_COMPOSE_STARTED" ]]; do
  tries=$((tries + 1))
  ((tries < 200)) || fail 'activity runner did not start the legacy container'
  sleep 0.01
done
sleep 0.05
[[ ! -e "$WORK_DIR/handoff-wipe-acquired" ]] || fail 'legacy wipe acquired activity.lock during container startup'
: > "$HANDOFF_COMPOSE_RELEASE"
if ! wait "$ACTIVITY_PID"; then
  cat "$WORK_DIR/handoff-activity.out" >&2
  fail 'legacy activity run failed during the lock handoff test'
fi
ACTIVITY_PID=''
tries=0
until [[ -e "$WORK_DIR/handoff-wipe-acquired" ]]; do
  tries=$((tries + 1))
  ((tries < 200)) || fail 'legacy wipe did not acquire activity.lock after activity exited'
  sleep 0.01
done
kill "$LEGACY_WIPE_PID" 2>/dev/null || true
wait "$LEGACY_WIPE_PID" 2>/dev/null || true
LEGACY_WIPE_PID=''

grep -Fq 'com.teagram.demo.activity-lock="container-activity.lock"' "$SCRIPT_DIR/../../Dockerfile" ||
  fail 'runtime image does not declare its activity lock protocol'

# Wipe lock: created safely, refused when unsafe.
LOCK="$WORK_DIR/activity-state/wipe.lock"
mkdir -p "$WORK_DIR/activity-state"
demo_wipe_lock_prepare "$LOCK" "$OWNER" || fail 'wipe lock could not be created'
[[ "$(stat -c '%a' "$LOCK")" == 600 ]] || fail 'wipe lock is not mode 0600'
ln -s "$WORK_DIR/elsewhere" "$WORK_DIR/activity-state/link.lock"
demo_wipe_lock_prepare "$WORK_DIR/activity-state/link.lock" "$OWNER" && fail 'dangling symlink lock was accepted'
[[ ! -e "$WORK_DIR/elsewhere" ]] || fail 'lock preparation followed a symlink'
demo_wipe_lock_prepare "$LOCK" "$OTHER_UID" && fail 'wipe lock owned by another uid was accepted'

# Lock behaviour with real flock: activity skips while the wipe holds the lock,
# the wipe waits only a bounded time for activity, and both proceed when free.
READY="$WORK_DIR/holder.ready"
(demo_activity_try_shared_lock "$LOCK") || fail 'activity could not take the free lock'

start_holder -x "$LOCK" "$READY"
if (demo_activity_try_shared_lock "$LOCK"); then
  fail 'activity ran while the wipe held the lock'
fi
if (demo_wipe_take_exclusive_lock "$LOCK" 1); then
  fail 'wipe acquired a lock already held exclusively'
fi
stop_holder

start_holder -s "$LOCK" "$READY"
(demo_activity_try_shared_lock "$LOCK") || fail 'activity was refused while another activity held the lock shared'
if (demo_wipe_take_exclusive_lock "$LOCK" 1); then
  fail 'wipe proceeded while scheduled activity was still running'
fi
stop_holder

(demo_wipe_take_exclusive_lock "$LOCK" 5) || fail 'wipe could not take the free lock after activity stopped'

# Existing systemd installs already have the activity container's lock. The
# first updated activity run must create the separate host coordination lock.
MIGRATION_DIR="$WORK_DIR/legacy-state"
mkdir -m 0700 "$MIGRATION_DIR"
LEGACY_LOCK="$MIGRATION_DIR/activity.lock"
MIGRATED_LOCK="$MIGRATION_DIR/wipe.lock"
: > "$LEGACY_LOCK"
chmod 0600 "$LEGACY_LOCK"
demo_wipe_lock_prepare "$MIGRATED_LOCK" "$OWNER" || fail 'updated runner did not create the host coordination lock'
[[ "$(stat -c '%i' "$LEGACY_LOCK")" != "$(stat -c '%i' "$MIGRATED_LOCK")" ]] ||
  fail 'host wipe lock was coupled to the container activity lock'
start_holder -x "$LEGACY_LOCK" "$WORK_DIR/legacy-holder.ready"
(demo_activity_try_shared_lock "$MIGRATED_LOCK") || fail 'activity host lock interfered with the container activity lock'
stop_holder

# A preexisting systemd wipe service cannot write the new name. It must still
# use the existing activity lock until the activity service creates the new lock.
FALLBACK_DIR="$WORK_DIR/legacy-fallback"
mkdir -m 0700 "$FALLBACK_DIR"
FALLBACK_LOCK="$FALLBACK_DIR/activity.lock"
: > "$FALLBACK_LOCK"
chmod 0600 "$FALLBACK_LOCK"
demo_wipe_lock_state_dir_writable() { return 1; }
if selected_lock=$(demo_wipe_lock_select "$FALLBACK_DIR/wipe.lock" "$OWNER"); then
  :
else
  fail 'existing systemd wipe could not fall back to the legacy activity lock'
fi
[[ "$selected_lock" == "$FALLBACK_LOCK" ]] || fail 'legacy wipe did not select the existing activity lock'
start_holder -x "$FALLBACK_LOCK" "$WORK_DIR/fallback-holder.ready"
if (demo_wipe_take_exclusive_lock "$selected_lock" 1); then
  fail 'legacy wipe ignored an in-flight activity using the old lock'
fi
stop_holder

# A writable state directory with a lock creation error must fail closed,
# rather than silently selecting the legacy lock.
demo_wipe_lock_state_dir_writable() {
  local state_dir=$1
  [[ -d "$state_dir" && ! -L "$state_dir" && -w "$state_dir" ]]
}
demo_wipe_lock_create() {
  printf '%s\n' 'injected lock creation failure' >&2
  return 1
}
if output=$(demo_wipe_lock_select "$FALLBACK_DIR/wipe.lock" "$OWNER" 2>&1); then
  fail 'writable state directory fell back after a lock creation error'
fi
[[ "$output" == *'injected lock creation failure'* && "$output" == *'could not create or validate shared wipe lock'* ]] ||
  fail 'lock creation error was not preserved'

if output=$(demo_activity_try_shared_lock "$WORK_DIR/missing-activity.lock" 2>&1); then
  fail 'activity lock open unexpectedly succeeded for a missing path'
else
  lock_status=$?
fi
[[ "$lock_status" == 2 && "$output" == *'could not open the shared activity lock'* ]] ||
  fail 'failed lock open was not distinguished from contention'

mkdir -m 0700 "$WORK_DIR/no-flock-bin"
if output=$(PATH="$WORK_DIR/no-flock-bin" demo_activity_try_shared_lock "$LOCK" 2>&1); then
  fail 'activity lock check succeeded without flock'
else
  lock_status=$?
fi
[[ "$lock_status" == 2 && "$output" == *'flock is not installed'* ]] ||
  fail 'missing flock was not reported as an operational failure'

printf '%s\n' 'demo scheduling holds: cron entries idempotent, activity and wipe share the lock, inventory is checked'
