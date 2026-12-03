#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REMOTE=$SCRIPT_DIR/remote.sh
TMP=$(mktemp -d)
trap 'rm -rf -- "$TMP"' EXIT
EVENTS=$TMP/events
STOP_FUNCTION=$TMP/stop-legacy.sh

fail() {
  printf 'qa-invite legacy cleanup test: %s\n' "$1" >&2
  exit 1
}

sed -n '/^stop_legacy_services() {/,/^}/p' "$REMOTE" > "$STOP_FUNCTION"
[[ -s "$STOP_FUNCTION" ]] || fail 'could not extract stop_legacy_services'

do_up=$(sed -n '/^do_up() {/,/^}/p' "$REMOTE")
stop_line=$(awk '/stop_legacy_services \|\| fail / { print NR; exit }' <<< "$do_up")
compose_line=$(awk '/if ! compose up -d --wait \|\| ! reload_qa_tls/ { print NR; exit }' <<< "$do_up")
[[ -n "$stop_line" && -n "$compose_line" ]] || fail 'do_up no longer wires legacy cleanup before the rollout'
((stop_line < compose_line)) || fail 'do_up starts Compose before removing the legacy services'

run_fixture() {
  local failed_remove=$1 expected=$2
  : > "$EVENTS"
  EVENTS=$EVENTS STOP_FUNCTION=$STOP_FUNCTION FAILED_REMOVE=$failed_remove EXPECTED=$expected \
    bash -Eeuo pipefail -c '
      docker() {
        printf "docker %s\n" "$*" >> "$EVENTS"
        case "$1" in
          ps) printf "%s\n" legacy-haproxy legacy-postgres legacy-teagramd legacy-tls-edge ;;
          inspect) printf true ;;
          stop) return 0 ;;
          rm)
            [[ "$2" != "$FAILED_REMOVE" ]] || return 23
            return 0
            ;;
          network)
            [[ "$2" != inspect ]] || return 1
            return 0
            ;;
          *) return 1 ;;
        esac
      }
      compose() { printf "compose %s\n" "$*" >> "$EVENTS"; }
      source "$STOP_FUNCTION"
      set +e
      stop_legacy_services
      stop_status=$?
      set -e
      printf "stop_status %s\n" "$stop_status" >> "$EVENTS"
      if ((stop_status == 0)); then compose up -d --wait; fi
      if [[ "$EXPECTED" == success ]]; then
        [[ "$stop_status" -eq 0 ]]
      else
        [[ "$stop_status" -ne 0 ]]
      fi
    ' || fail "stub-docker fixture failed for removal target '$failed_remove'"
}

run_fixture '' success
rm_line=$(awk '$1 == "docker" && $2 == "rm" && $3 == "legacy-haproxy" { print NR; exit }' "$EVENTS")
compose_line=$(awk '$1 == "compose" && $2 == "up" { print NR; exit }' "$EVENTS")
[[ -n "$rm_line" && -n "$compose_line" ]] || fail 'successful fixture did not remove haproxy and start Compose'
((rm_line < compose_line)) || fail 'haproxy was not removed before Compose up'

run_fixture legacy-haproxy failure
grep -Fq 'docker rm legacy-haproxy' "$EVENTS" || fail 'failed fixture did not attempt to remove haproxy'
grep -Fq 'stop_status 1' "$EVENTS" || fail 'docker rm failure did not return non-zero'
! grep -Fq 'compose up -d --wait' "$EVENTS" || fail 'Compose up ran after docker rm failed'

printf '%s\n' 'qa-invite legacy cleanup removes haproxy before Compose and stops on docker rm failure'
