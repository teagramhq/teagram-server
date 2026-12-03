#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REMOTE=$SCRIPT_DIR/remote.sh
TMP=$(mktemp -d)
trap 'rm -rf -- "$TMP"' EXIT
EVENTS=$TMP/events
COMPOSE_UP_FUNCTION=$TMP/compose-up.sh

fail() {
  printf 'qa-invite root-profile upgrade test: %s\n' "$1" >&2
  exit 1
}

sed -n '/^compose_up() {/,/^}/p' "$REMOTE" > "$COMPOSE_UP_FUNCTION"
[[ -s "$COMPOSE_UP_FUNCTION" ]] || fail 'could not extract compose_up'

do_up=$(sed -n '/^do_up() {/,/^}/p' "$REMOTE")
grep -Fq 'compose_up -d --wait qa-invite-postgres' <<< "$do_up" ||
  fail 'root-profile upgrade does not remove orphans while starting qa-invite-postgres'
grep -Fq 'if ! compose_up -d --wait' <<< "$do_up" ||
  fail 'QA rollout does not remove orphans before starting the TLS edge'

EVENTS=$EVENTS COMPOSE_UP_FUNCTION=$COMPOSE_UP_FUNCTION bash -Eeuo pipefail -c '
  # The base branch root profile has qa-invite-postgres and qa-invite-haproxy.
  # The latter is absent from the new compose model and must be removed before the edge starts.
  orphan_present=true
  compose() {
    [[ "$1" == up && "$2" == --remove-orphans ]] || return 41
    shift 2
    if [[ "$orphan_present" == true ]]; then
      printf "remove qa-invite-haproxy\n" >> "$EVENTS"
      orphan_present=false
    fi
    if [[ " $* " == *" qa-invite-postgres "* ]]; then
      printf "start qa-invite-postgres\n" >> "$EVENTS"
    else
      [[ "$orphan_present" == false ]] || return 42
      printf "start qa-invite-tls-edge\n" >> "$EVENTS"
    fi
  }
  source "$COMPOSE_UP_FUNCTION"
  compose_up -d --wait qa-invite-postgres
  compose_up -d --wait
' || fail 'root-profile upgrade fixture failed'

remove_line=$(awk '$1 == "remove" && $2 == "qa-invite-haproxy" { print NR; exit }' "$EVENTS")
edge_line=$(awk '$1 == "start" && $2 == "qa-invite-tls-edge" { print NR; exit }' "$EVENTS")
[[ -n "$remove_line" && -n "$edge_line" ]] || fail 'fixture did not remove the root-profile haproxy before starting the TLS edge'
((remove_line < edge_line)) || fail 'root-profile haproxy still owns port 443 when the TLS edge starts'

printf '%s\n' 'qa-invite root-profile upgrade removes the orphan haproxy before the TLS edge starts'
