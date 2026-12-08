#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REMOTE=$SCRIPT_DIR/remote.sh
TMP=$(mktemp -d)
trap 'rm -rf -- "$TMP"' EXIT
EVENTS=$TMP/events
COMPOSE_UP_FUNCTION=$TMP/compose-up.sh
DO_UP_FUNCTION=$TMP/do-up.sh
VALID_IMAGE_REF_FUNCTION=$TMP/valid-image-ref.sh
VALID_DIGEST_FUNCTION=$TMP/valid-digest.sh
STATE_DIR=$TMP/state
mkdir -p "$STATE_DIR"
printf '%s\n' 'ghcr.io/teagramhq/teagram-server-demo@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb' > "$STATE_DIR/active-image"
chmod 0600 "$STATE_DIR/active-image"

fail() {
  printf 'qa-invite root-profile upgrade test: %s\n' "$1" >&2
  exit 1
}

sed -n '/^compose_up() {/,/^}/p' "$REMOTE" > "$COMPOSE_UP_FUNCTION"
sed -n '/^do_up() {/,/^}/p' "$REMOTE" > "$DO_UP_FUNCTION"
sed -n '/^valid_image_ref() {/,/^}/p' "$REMOTE" > "$VALID_IMAGE_REF_FUNCTION"
sed -n '/^valid_digest() {/,/^}/p' "$REMOTE" > "$VALID_DIGEST_FUNCTION"
[[ -s "$COMPOSE_UP_FUNCTION" && -s "$DO_UP_FUNCTION" && -s "$VALID_IMAGE_REF_FUNCTION" &&
  -s "$VALID_DIGEST_FUNCTION" ]] || fail 'could not extract Compose helpers'

do_up=$(<"$DO_UP_FUNCTION")
stage_line=$(awk '/compose up -d --wait qa-invite-postgres/ { print NR; exit }' <<< "$do_up")
dump_line=$(awk '/backup_database/ { print NR; exit }' <<< "$do_up")
final_line=$(awk '/if ! compose_up -d --wait/ { print NR; exit }' <<< "$do_up")
[[ -n "$stage_line" && -n "$dump_line" && -n "$final_line" ]] || fail 'do_up no longer stages Postgres, validates its dump, and removes orphans at final rollout'
((stage_line < dump_line && dump_line < final_line)) || fail 'orphan cleanup runs before the database dump is validated'
grep -Fq 'com.docker.compose.service=postgres' <<< "$do_up" || fail 'root-profile upgrade fixture no longer follows the qa-invite-postgres fallback path'
! grep -Fq 'compose_up -d --wait qa-invite-postgres' <<< "$do_up" || fail 'Postgres-only startup must preserve the existing root-profile listener'

if EVENTS=$EVENTS STATE_DIR=$STATE_DIR DO_UP_FUNCTION=$DO_UP_FUNCTION \
  VALID_IMAGE_REF_FUNCTION=$VALID_IMAGE_REF_FUNCTION VALID_DIGEST_FUNCTION=$VALID_DIGEST_FUNCTION \
  bash -Eeuo pipefail -c '
  TEMP_FILES=()
  IMAGE_REPOSITORY=registry.tailaa4918.ts.net/teagram-server/teagram-server-demo
  LEGACY_IMAGE_REPOSITORY=ghcr.io/teagramhq/teagram-server-demo
  source "$VALID_DIGEST_FUNCTION"
  source "$VALID_IMAGE_REF_FUNCTION"
  listener_active=true
  fail() { printf "qa-invite: %s\n" "$1" >&2; exit 1; }
  stat() {
    if [[ "$1" == -c && "$2" == "%u:%a" && "$3" == "$STATE_DIR/active-image" ]]; then
      printf "0:600\n"
    else
      command stat "$@"
    fi
  }
  verify_image() { printf "%s@%s\n" "$IMAGE_REPOSITORY" "$2"; }
  ensure_tls() { :; }
  ensure_client_assets() { :; }
  write_env() { :; }
  prepare_runtime_tmp_dirs() { :; }
  compose() {
    printf "compose %s\n" "$*" >> "$EVENTS"
    if [[ "$1" == config ]]; then return 0; fi
    [[ "$1" == up ]] || return 1
    if [[ " $* " == *" --remove-orphans "* ]]; then
      printf "remove qa-invite-haproxy\n" >> "$EVENTS"
      listener_active=false
    fi
    if [[ " $* " == *" qa-invite-postgres "* ]]; then
      printf "start qa-invite-postgres listener=%s\n" "$listener_active" >> "$EVENTS"
      return 0
    fi
    [[ "$listener_active" == false ]] || return 2
    printf "start qa-invite-tls-edge\n" >> "$EVENTS"
  }
  ensure_persistent_volumes() { :; }
  ensure_identity() { :; }
  # The root profile qa-invite-postgres name misses the legacy postgres lookup.
  docker() {
    printf "docker %s\n" "$*" >> "$EVENTS"
    [[ "$1" == ps ]]
  }
  backup_database() { printf "database dump failed\n" >> "$EVENTS"; return 1; }
  rollback_failed_up() { :; }
  reload_qa_tls() { :; }
  probe_endpoint() { :; }
  tls_ca_fingerprint() { :; }
  source "$DO_UP_FUNCTION"
  do_up 1111111111111111111111111111111111111111 sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
' >/dev/null 2>&1; then
  fail 'do_up unexpectedly succeeded with a failed database dump'
fi
grep -Fq 'start qa-invite-postgres listener=true' "$EVENTS" || fail 'Postgres-only startup did not leave the old listener running'
grep -Fq 'database dump failed' "$EVENTS" || fail 'fixture did not fail the safety dump'
! grep -Fq 'remove qa-invite-haproxy' "$EVENTS" || fail 'failed dump removed the active HAProxy listener'
! grep -Fq 'start qa-invite-tls-edge' "$EVENTS" || fail 'final rollout ran after the database dump failed'

: > "$EVENTS"
EVENTS=$EVENTS COMPOSE_UP_FUNCTION=$COMPOSE_UP_FUNCTION bash -Eeuo pipefail -c '
  orphan_present=true
  listener_active=true
  compose() {
    [[ "$1" == up ]] || return 41
    shift
    if [[ "${1:-}" == --remove-orphans ]]; then
      shift
      if [[ "$orphan_present" == true ]]; then
        printf "remove qa-invite-haproxy\n" >> "$EVENTS"
        orphan_present=false
        listener_active=false
      fi
    fi
    if [[ " $* " == *" qa-invite-postgres "* ]]; then
      printf "start qa-invite-postgres listener=%s\n" "$listener_active" >> "$EVENTS"
    else
      [[ "$orphan_present" == false && "$listener_active" == false ]] || return 42
      printf "start qa-invite-tls-edge\n" >> "$EVENTS"
    fi
  }
  source "$COMPOSE_UP_FUNCTION"
  compose up -d --wait qa-invite-postgres
  [[ "$orphan_present" == true && "$listener_active" == true ]]
  printf "database dump validated\n" >> "$EVENTS"
  compose_up -d --wait
' || fail 'successful root-profile upgrade fixture failed'

stage_listener_line=$(awk '$1 == "start" && $2 == "qa-invite-postgres" { print NR; exit }' "$EVENTS")
validated_dump_line=$(awk '$1 == "database" && $2 == "dump" { print NR; exit }' "$EVENTS")
remove_line=$(awk '$1 == "remove" && $2 == "qa-invite-haproxy" { print NR; exit }' "$EVENTS")
edge_line=$(awk '$1 == "start" && $2 == "qa-invite-tls-edge" { print NR; exit }' "$EVENTS")
[[ -n "$stage_listener_line" && -n "$validated_dump_line" && -n "$remove_line" && -n "$edge_line" ]] || fail 'fixture did not stage Postgres, validate the dump, and start the TLS edge'
((stage_listener_line < validated_dump_line && validated_dump_line < remove_line && remove_line < edge_line)) ||
  fail 'root-profile proxy was not removed after backup validation and before the TLS edge started'

printf '%s\n' 'qa-invite root-profile upgrade keeps the listener through a failed dump and removes the orphan only before final rollout'
