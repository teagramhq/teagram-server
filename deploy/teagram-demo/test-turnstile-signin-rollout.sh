#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
ROLLBACK_HELPER=$SCRIPT_DIR/ops/turnstile-signin-rollback.sh
TMP_DIR=$(mktemp -d)
trap 'rm -rf -- "$TMP_DIR"' EXIT

for signal in HUP INT TERM; do
  case_dir=$TMP_DIR/$signal
  mkdir -m 0700 "$case_dir"
  env_file=$case_dir/.env
  backup_file=$case_dir/env.before-turnstile
  active_file=$case_dir/active-flag
  rollback_log=$case_dir/rollouts
  original_env=$'POSTGRES_PASSWORD=fixture\nTG_TURNSTILE_SIGNIN_ENABLED=false\n'
  target_env=$'POSTGRES_PASSWORD=fixture\nTG_TURNSTILE_SIGNIN_ENABLED=true\n'
  printf '%s' "$original_env" > "$backup_file"
  printf '%s' "$target_env" > "$env_file"
  printf '%s\n' true > "$active_file"
  chmod 0600 "$backup_file" "$env_file"

  set +e
  bash -c '
    source "$1"
    ENV_FILE=$2
    ENV_BACKUP=$3
    expected_flag=false
    ROLLOUT_COMMITTED=0
    ROLLBACK_CONFIRMED=0
    TMP_DIR=
    DEMO_IMAGE_REPOSITORY=fixture/demo
    DEMO_LEGACY_IMAGE_REPOSITORY=legacy/demo
    OPS_SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    ACTIVE_FILE=$4
    ROLLBACK_LOG=$5
    demo_valid_rollback_image_ref() {
      [[ "$1" == "$DEMO_IMAGE_REPOSITORY@sha256:"* ||
        "$1" == "$DEMO_LEGACY_IMAGE_REPOSITORY@sha256:"* ]]
    }
    active_flag() { cat "$ACTIVE_FILE"; }
    demo_active_image_ref() { printf "%s@sha256:%064d\n" "$DEMO_LEGACY_IMAGE_REPOSITORY" 0; }
    run_rollout() {
      local image_ref=$1
      sed -n "s/^TG_TURNSTILE_SIGNIN_ENABLED=//p" "$ENV_FILE" > "$ACTIVE_FILE"
      printf "%s\n" "$image_ref" >> "$ROLLBACK_LOG"
    }
    install_turnstile_traps
    kill -s "$6" "$BASHPID"
  ' _ "$ROLLBACK_HELPER" "$env_file" "$backup_file" "$active_file" "$rollback_log" "$signal" \
    >"$case_dir/stdout" 2>"$case_dir/stderr"
  status=$?
  set -e

  case "$signal:$status" in
    HUP:129|INT:130|TERM:143) ;;
    *) printf 'unexpected status for %s: %s\n' "$signal" "$status" >&2; exit 1 ;;
  esac
  cmp -s "$backup_file" "$env_file" || {
    printf 'environment file was not restored after %s\n' "$signal" >&2
    exit 1
  }
  [[ "$(cat "$active_file")" == false ]] || {
    printf 'active container was not reconciled after %s\n' "$signal" >&2
    exit 1
  }
  [[ "$(wc -l < "$rollback_log")" -eq 1 ]] || {
    printf 'runtime rollback was not executed once after %s\n' "$signal" >&2
    exit 1
  }
  expected_rollback_ref=$(printf 'legacy/demo@sha256:%064d' 0)
  [[ "$(cat "$rollback_log")" == "$expected_rollback_ref" ]] || {
    printf 'runtime rollback used the wrong image reference after %s\n' "$signal" >&2
    exit 1
  }
  grep -Fq 'rollback=confirmed effective_flag=false' "$case_dir/stderr" || {
    printf 'rollback confirmation was missing after %s\n' "$signal" >&2
    exit 1
  }
done

RUN_ROLLOUT_FUNCTION="$TMP_DIR/run-rollout-function.sh"
sed -n '/^run_rollout() {$/,/^}/p' "$SCRIPT_DIR/ops/turnstile-signin-rollout.sh" > "$RUN_ROLLOUT_FUNCTION"
LEGACY_IMAGE_REF=$(printf 'legacy/demo@sha256:%064d' 0)
if bash -c '
  set -Eeuo pipefail
  source "$1"
  REPO=/fixture
  OPS_SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
  EXPECTED_REF=$2
  EXPECTED_SHA=$OPS_SHA
  bash() {
    [[ "$DEPLOY_IMAGE_REF" == "$EXPECTED_REF" ]] || return 1
    [[ "$DEPLOY_IMAGE_DIGEST" == "${EXPECTED_REF##*@}" ]] || return 1
    [[ "$DEPLOY_SHA" == "$EXPECTED_SHA" && "$PREVIOUS_SHA" == "$EXPECTED_SHA" ]] || return 1
    [[ "$DEMO_DEPLOY_LOCK_HELD" == 1 ]] || return 1
    [[ "$1" == /fixture/deploy/teagram-demo/deploy-main.sh ]] || return 1
  }
  demo_valid_rollback_image_ref() { [[ "$1" == "$EXPECTED_REF" ]]; }
  run_rollout "$EXPECTED_REF"
' _ "$RUN_ROLLOUT_FUNCTION" "$LEGACY_IMAGE_REF"; then
  printf '%s\n' 'ok: rollout forwards the pinned legacy image reference and digest'
else
  printf '%s\n' 'not ok: rollout forwards the pinned legacy image reference and digest' >&2
  exit 1
fi

CANDIDATE_RESOLVER="$TMP_DIR/candidate-resolver.sh"
sed -n '/^demo_resolve_candidate_image() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh" > "$CANDIDATE_RESOLVER"
CACHED_IMAGE_ID=sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
if bash -c '
  set -Eeuo pipefail
  source "$1"
  SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
  IMAGE_DIGEST=${2##*@}
  PREV_SHA=$SHA
  REQUESTED_IMAGE_REF=$2
  PREV_IMAGE_REF=$2
  PREV_IMAGE_ID=$3
  EXPECTED_REVISION=$4
  CANDIDATE_IMAGE_REF=
  CANDIDATE_IMAGE_ID=
  CANDIDATE_IMAGE_REVISION=
  demo_fail() { printf "%s\n" "$1" >&2; return 1; }
  demo_valid_rollback_image_ref() { [[ "$1" == "$REQUESTED_IMAGE_REF" ]]; }
  demo_pull_image_by_sha() { printf "%s\n" unexpected-pull >&2; return 90; }
  docker() {
    case "$*" in
      *"--format {{.Id}}"*) printf "%s\n" "$PREV_IMAGE_ID" ;;
      *"org.opencontainers.image.revision"*) printf "%s\n" "$EXPECTED_REVISION" ;;
      *) return 2 ;;
    esac
  }
  demo_resolve_candidate_image
  [[ "$CANDIDATE_IMAGE_REF" == "$REQUESTED_IMAGE_REF" ]]
  [[ "$CANDIDATE_IMAGE_ID" == "$PREV_IMAGE_ID" ]]
  [[ "$CANDIDATE_IMAGE_REVISION" == "$SHA" ]]
' _ "$CANDIDATE_RESOLVER" "$LEGACY_IMAGE_REF" "$CACHED_IMAGE_ID" \
  aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa; then
  printf '%s\n' 'ok: cached legacy image is reused only for a matching same-revision rollout'
else
  printf '%s\n' 'not ok: cached legacy image is reused only for a matching same-revision rollout' >&2
  exit 1
fi

trap - EXIT
rm -rf -- "$TMP_DIR"
