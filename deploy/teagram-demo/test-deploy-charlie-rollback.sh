#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
TMP_DIR=$(mktemp -d)
trap 'rm -rf -- "$TMP_DIR"' EXIT
ROLLBACK_FUNCTION="$TMP_DIR/deploy-cleanup.sh"
sed -n '/^demo_cleanup() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh" > "$ROLLBACK_FUNCTION"
[[ -s "$ROLLBACK_FUNCTION" ]] || {
  printf '%s\n' 'could not extract the current deploy rollback function' >&2
  exit 1
}

cat > "$TMP_DIR/seed-demo.sh" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
printf 'seed image=%s %s\n' "${TEAGRAM_DEMO_IMAGE_REF:-unset}" "$*" >> "$CALLS"
if [[ "$*" == *--verify-seed* || "$*" == *--verify-turnstile* ]] &&
  [[ "${TEAGRAM_DEMO_IMAGE_REF:-}" != "${CANDIDATE_IMAGE_REF:-}" ]]; then
  printf 'rollback used an incompatible seed probe image=%s\n' \
    "${TEAGRAM_DEMO_IMAGE_REF:-unset}" >&2
  exit 1
fi
if [[ "${FAIL_VERIFY_SEED_ONCE:-false}" == true && "$*" == *--verify-seed* &&
  -n "${VERIFY_SEED_MARKER:-}" && ! -e "$VERIFY_SEED_MARKER" ]]; then
  : > "$VERIFY_SEED_MARKER"
  exit 1
fi
SH
cat > "$TMP_DIR/smoke.py" <<'PY'
#!/usr/bin/env python3
import os
import pathlib
import sys

state = pathlib.Path(os.environ["SERVER_IMAGE_STATE"])
if state.read_text(encoding="ascii").strip() != "previous":
    raise SystemExit("rollback smoke did not reach the previous image")
with pathlib.Path(os.environ["CALLS"]).open("a", encoding="utf-8") as calls:
    calls.write("smoke " + " ".join(sys.argv[1:]) + "\n")
pathlib.Path(os.environ["SERVING_STATE"]).write_text("true\n", encoding="ascii")
PY
chmod 0755 "$TMP_DIR/seed-demo.sh"

cat > "$TMP_DIR/failed-health-deploy.sh" <<'BASH'
#!/usr/bin/env bash
set -Eeuo pipefail
source "$ROLLBACK_FUNCTION"
SCRIPT_DIR=$FIXTURE_DIR
demo_restore_env_after_rollback() { :; }
demo_prepare_tailnet_client_config() { :; }
demo_write_active_release() { printf 'active %s %s\n' "$*" >> "$CALLS"; }
demo_prune_images() { :; }
demo_fail() { printf 'fixture deploy: %s\n' "$1" >&2; return 1; }
docker() {
  case "$1" in
    ps)
      case "$*" in
        *'service=edge-tailnet'*) : ;;
        *'service=edge'*) [[ "$(<"$EDGE_STATE")" == running ]] && printf '%s\n' edge-id ;;
        *'service=teagramd'*) [[ "$(<"$SERVER_IMAGE_STATE")" != stopped ]] && printf '%s\n' server-id ;;
        *) return 2 ;;
      esac
      ;;
    stop)
      printf 'docker-stop %s\n' "${*: -1}" >> "$CALLS"
      [[ "${*: -1}" != server-id ]] || printf '%s\n' stopped > "$SERVER_IMAGE_STATE"
      ;;
    rm) printf 'docker-rm %s\n' "${*: -1}" >> "$CALLS" ;;
    *) printf 'unexpected docker call: %s\n' "$*" >&2; return 2 ;;
  esac
}
demo_seed_compose() {
  printf 'seed-compose %s\n' "$*" >> "$CALLS"
  case "$1" in
    ps)
      [[ ! -e "$SEED_STATE" ]] || printf '%s\n' seed-id
      ;;
    up)
      printf '%s\n' running > "$SEED_STATE"
      ;;
    stop)
      if [[ -e "$SEED_STATE" ]]; then printf '%s\n' stopped > "$SEED_STATE"; fi
      ;;
    rm)
      if [[ -e "$SEED_STATE" ]]; then
        [[ "$(<"$SEED_STATE")" != running ]] || return 1
        rm -f -- "$SEED_STATE"
      fi
      ;;
    *) return 2 ;;
  esac
}
demo_compose() {
  case "$1" in
    up)
      service=${*: -1}
      printf 'compose-up image=%s service=%s args=%s\n' \
        "${TEAGRAM_DEMO_IMAGE_REF:-}" "$service" "$*" >> "$CALLS"
      if [[ "$service" == teagramd ]]; then
        if [[ "${TEAGRAM_DEMO_IMAGE_REF:-}" == "$CANDIDATE_IMAGE" ]]; then
          printf '%s\n' candidate-unhealthy > "$SERVER_IMAGE_STATE"
          return 1
        fi
        [[ "${TEAGRAM_DEMO_IMAGE_REF:-}" == "$PREV_IMAGE_REF" ]] || return 1
        [[ " $* " == *' --pull never '* ]] || return 1
        [[ ! -e "$SEED_STATE" ]] || return 1
        printf '%s\n' previous > "$SERVER_IMAGE_STATE"
      elif [[ "$service" == edge ]]; then
        [[ "$(<"$SERVER_IMAGE_STATE")" == previous ]] || return 1
        printf '%s\n' running > "$EDGE_STATE"
      else
        return 2
      fi
      ;;
    *) return 2 ;;
  esac
}

CALLS=$FIXTURE_CALLS
SERVER_IMAGE_STATE=$FIXTURE_SERVER_IMAGE_STATE
EDGE_STATE=$FIXTURE_EDGE_STATE
SERVING_STATE=$FIXTURE_SERVING_STATE
SEED_STATE=$FIXTURE_SEED_STATE
DEMO_ENV_BACKUP=
TMP_DIR=
BACKUP_DIR=$FIXTURE_BACKUP_DIR
PREV_IMAGE_ID=sha256:previous
PREV_IMAGE_REF=$FIXTURE_PREVIOUS_IMAGE
PREV_IMAGE_REVISION=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
PREV_TAILNET_ENABLED=false
PREV_WEB_RELEASE=
SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
UNTRUSTED_PROBE_CONTAINER=
CLIENT_CONFIG_UPDATED=0
DEMO_CLIENT_CONFIG=$FIXTURE_CLIENT_CONFIG
DEMO_IMAGE_HISTORY_FILE=
RESTORE_DB=
RESTORE_DB_CREATED=0
ROLLBACK_CONFIRMED=0
POST_CUTOVER_RETENTION_FAILED=0
BACKUP_READY=1
ROLLOUT_STARTED=1
CUTOVER_COMMITTED=0
TAILNET_STATE_CAPTURED=0
ACTIVE_SERVER=teagramd
CANDIDATE_IMAGE=$FIXTURE_CANDIDATE_IMAGE
CANDIDATE_IMAGE_REF=$FIXTURE_CANDIDATE_IMAGE
export CANDIDATE_IMAGE
export CANDIDATE_IMAGE_REF
trap demo_cleanup EXIT
case "${FAILURE_POINT:-health}" in
  verify-seed)
    printf '%s\n' stopped > "$SERVER_IMAGE_STATE"
    TEAGRAM_DEMO_IMAGE_REF=$CANDIDATE_IMAGE demo_seed_compose up -d --no-deps teagramd
    TEAGRAM_DEMO_IMAGE_REF=$CANDIDATE_IMAGE "$SCRIPT_DIR/seed-demo.sh" --verify-seed --endpoint teagramd:2443
    ;;
  health)
    TEAGRAM_DEMO_IMAGE_REF=$CANDIDATE_IMAGE demo_compose up -d --wait --wait-timeout 120 teagramd
    ;;
  *) exit 2 ;;
esac
BASH
chmod 0700 "$TMP_DIR/failed-health-deploy.sh"

PREVIOUS_IMAGE="registry.example.invalid/demo@sha256:$(printf 'a%.0s' {1..64})"
CANDIDATE_IMAGE="registry.example.invalid/demo@sha256:$(printf 'b%.0s' {1..64})"
printf '%s\n' initial > "$TMP_DIR/server-image"
printf '%s\n' stopped > "$TMP_DIR/edge-state"
printf '%s\n' false > "$TMP_DIR/serving-state"
rm -f -- "$TMP_DIR/seed-state" "$TMP_DIR/verify-seed-failed"
: > "$TMP_DIR/calls"
rollback_status=0
if ROLLBACK_FUNCTION="$ROLLBACK_FUNCTION" FIXTURE_DIR="$TMP_DIR" \
  FIXTURE_CALLS="$TMP_DIR/calls" \
  FIXTURE_SERVER_IMAGE_STATE="$TMP_DIR/server-image" \
  FIXTURE_EDGE_STATE="$TMP_DIR/edge-state" \
  FIXTURE_SERVING_STATE="$TMP_DIR/serving-state" \
  FIXTURE_SEED_STATE="$TMP_DIR/seed-state" \
  FIXTURE_BACKUP_DIR="$TMP_DIR/backup" \
  FIXTURE_CLIENT_CONFIG="$TMP_DIR/client.json" \
  FIXTURE_PREVIOUS_IMAGE="$PREVIOUS_IMAGE" \
  FIXTURE_CANDIDATE_IMAGE="$CANDIDATE_IMAGE" \
  CALLS="$TMP_DIR/calls" \
  SERVER_IMAGE_STATE="$TMP_DIR/server-image" \
  EDGE_STATE="$TMP_DIR/edge-state" \
  SERVING_STATE="$TMP_DIR/serving-state" \
  bash "$TMP_DIR/failed-health-deploy.sh"; then
  printf '%s\n' 'deployment contract accepted an unhealthy candidate' >&2
  exit 1
else
  rollback_status=$?
fi
[[ "$rollback_status" == 75 ]] || {
  printf 'verified health-check rollback returned %s instead of status 75\n' "$rollback_status" >&2
  exit 1
}

[[ "$(<"$TMP_DIR/server-image")" == previous ]] || {
  printf '%s\n' 'rollback did not restore the previous pinned image' >&2
  exit 1
}
[[ "$(<"$TMP_DIR/edge-state")" == running && "$(<"$TMP_DIR/serving-state")" == true ]] || {
  printf '%s\n' 'rollback did not reopen the edge and serve the previous image' >&2
  exit 1
}
grep -Fq "image=$PREVIOUS_IMAGE service=teagramd" "$TMP_DIR/calls" || {
  printf '%s\n' 'rollback did not start the previous server image' >&2
  exit 1
}
grep -Fq "seed image=$CANDIDATE_IMAGE --verify-seed --endpoint teagramd:2443" "$TMP_DIR/calls" || {
  printf '%s\n' 'rollback did not verify the previous seed endpoint' >&2
  exit 1
}
grep -Fq "seed image=$CANDIDATE_IMAGE --verify-turnstile --endpoint teagramd:2443" "$TMP_DIR/calls" || {
  printf '%s\n' 'rollback did not verify Siteverify on the previous image' >&2
  exit 1
}
grep -Fq 'smoke --bootstrap' "$TMP_DIR/calls" || {
  printf '%s\n' 'rollback did not run the public serving smoke' >&2
  exit 1
}
grep -Fq 'demo rollback=verified' "$TMP_DIR/calls" 2>/dev/null || true
printf 'failed candidate health check restored previous image and public service\n'

printf '%s\n' stopped > "$TMP_DIR/server-image"
printf '%s\n' stopped > "$TMP_DIR/edge-state"
printf '%s\n' false > "$TMP_DIR/serving-state"
rm -f -- "$TMP_DIR/seed-state" "$TMP_DIR/verify-seed-failed"
: > "$TMP_DIR/calls"
rollback_status=0
if ROLLBACK_FUNCTION="$ROLLBACK_FUNCTION" FIXTURE_DIR="$TMP_DIR" \
  FIXTURE_CALLS="$TMP_DIR/calls" \
  FIXTURE_SERVER_IMAGE_STATE="$TMP_DIR/server-image" \
  FIXTURE_EDGE_STATE="$TMP_DIR/edge-state" \
  FIXTURE_SERVING_STATE="$TMP_DIR/serving-state" \
  FIXTURE_SEED_STATE="$TMP_DIR/seed-state" \
  FIXTURE_BACKUP_DIR="$TMP_DIR/backup" \
  FIXTURE_CLIENT_CONFIG="$TMP_DIR/client.json" \
  FIXTURE_PREVIOUS_IMAGE="$PREVIOUS_IMAGE" \
  FIXTURE_CANDIDATE_IMAGE="$CANDIDATE_IMAGE" \
  FAILURE_POINT=verify-seed FAIL_VERIFY_SEED_ONCE=true \
  VERIFY_SEED_MARKER="$TMP_DIR/verify-seed-failed" \
  CALLS="$TMP_DIR/calls" \
  SERVER_IMAGE_STATE="$TMP_DIR/server-image" \
  EDGE_STATE="$TMP_DIR/edge-state" \
  SERVING_STATE="$TMP_DIR/serving-state" \
  bash "$TMP_DIR/failed-health-deploy.sh"; then
  printf '%s\n' 'deployment contract accepted a failed seed verification' >&2
  exit 1
else
  rollback_status=$?
fi
[[ "$rollback_status" == 75 ]] || {
  printf 'verified seed-failure rollback returned %s instead of status 75\n' "$rollback_status" >&2
  exit 1
}

[[ "$(<"$TMP_DIR/server-image")" == previous ]] || {
  printf '%s\n' 'seed verification failure did not restore the previous image' >&2
  exit 1
}
[[ "$(<"$TMP_DIR/edge-state")" == running && "$(<"$TMP_DIR/serving-state")" == true ]] || {
  printf '%s\n' 'seed verification failure did not reopen the edge and serve the previous image' >&2
  exit 1
}
[[ ! -e "$TMP_DIR/seed-state" ]] || {
  printf '%s\n' 'rollback left the failed seed container running' >&2
  exit 1
}
seed_stop_line=$(grep -nFx 'seed-compose stop teagramd' "$TMP_DIR/calls" | cut -d: -f1)
seed_remove_line=$(grep -nFx 'seed-compose rm -f teagramd' "$TMP_DIR/calls" | cut -d: -f1)
rollback_start_line=$(grep -nF "compose-up image=$PREVIOUS_IMAGE service=teagramd" "$TMP_DIR/calls" | cut -d: -f1)
[[ -n "$seed_stop_line" && -n "$seed_remove_line" && -n "$rollback_start_line" ]] &&
  (( seed_stop_line < seed_remove_line && seed_remove_line < rollback_start_line )) || {
    printf '%s\n' 'rollback did not remove the seed container before restoring the previous image' >&2
    exit 1
  }
printf 'failed seed verification removed the seed container and restored the previous image\n'
