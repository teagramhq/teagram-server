#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
source "$SCRIPT_DIR/demo-common.sh"
TEST_DIR=$(mktemp -d)
trap 'rm -rf -- "$TEST_DIR"' EXIT
CALLS="$TEST_DIR/calls.log"
LOG_CALL_FILE="$TEST_DIR/log-call"
printf '0\n' > "$LOG_CALL_FILE"
LOG_MODE=other-then-split-then-match

docker() {
  [[ "$1" == logs && "$2" == --since && "$3" == 2m && "$4" == server-id ]] || {
    printf 'unexpected docker call: %s\n' "$*" >&2
    return 2
  }
  LOG_CALL=$(<"$LOG_CALL_FILE")
  LOG_CALL=$((LOG_CALL + 1))
  printf '%s\n' "$LOG_CALL" > "$LOG_CALL_FILE"
  printf 'docker logs %s\n' "$LOG_CALL" >> "$CALLS"
  if [[ "$LOG_MODE" == bounded-failure ]]; then
    printf '%s\n' 'msg="trusted forwarded client address" peer_addr=198.18.130.2 source=CF-Connecting-IP client_addr=198.51.100.9'
    return
  fi
  case "$LOG_CALL" in
    1)
      printf '%s\n' 'msg="trusted forwarded client address" peer_addr=198.18.130.2 source=CF-Connecting-IP client_addr=198.51.100.9'
      ;;
    2)
      printf '%s\n' \
        'msg="trusted forwarded client address" peer_addr=198.18.130.2 source=CF-Connecting-IP client_addr=198.51.100.9' \
        'msg="trusted forwarded client address" peer_addr=198.18.130.4 source=CF-Connecting-IP client_addr=203.0.113.7'
      ;;
    3)
      printf '%s\n' 'time=2026-12-06T00:00:00Z level=INFO msg="trusted forwarded client address" peer_addr=198.18.130.2 source=CF-Connecting-IP client_addr=203.0.113.7 suppressed=0'
      ;;
    *)
      printf 'unexpected docker log read %s\n' "$LOG_CALL" >&2
      return 2
      ;;
  esac
}

sleep() {
  [[ "$1" == 11 ]] || {
    printf 'retry delay was %s seconds, want more than the 10-second sampler interval\n' "$1" >&2
    return 1
  }
  printf 'sleep %s\n' "$1" >> "$CALLS"
}

python3() {
  [[ "$*" == *"--client-address-probe"* ]] || {
    printf 'retry did not run the single-handshake smoke probe: %s\n' "$*" >&2
    return 1
  }
  printf 'probe %s\n' "$*" >> "$CALLS"
}

demo_verify_client_address_log server-id
LOG_CALL=$(<"$LOG_CALL_FILE")
[[ "$LOG_CALL" == 3 ]] || {
  printf 'log reads = %s, want 3 because the first trusted line and split fields do not match\n' "$LOG_CALL" >&2
  exit 1
}
mapfile -t CALL_SEQUENCE < "$CALLS"
[[ ${#CALL_SEQUENCE[@]} == 7 &&
  "${CALL_SEQUENCE[0]}" == 'docker logs 1' &&
  "${CALL_SEQUENCE[1]}" == 'sleep 11' &&
  "${CALL_SEQUENCE[2]}" == probe\ * &&
  "${CALL_SEQUENCE[3]}" == 'docker logs 2' &&
  "${CALL_SEQUENCE[4]}" == 'sleep 11' &&
  "${CALL_SEQUENCE[5]}" == probe\ * &&
  "${CALL_SEQUENCE[6]}" == 'docker logs 3' ]] || {
  printf 'unexpected retry sequence:\n%s\n' "$(<"$CALLS")" >&2
  exit 1
}

: > "$CALLS"
printf '0\n' > "$LOG_CALL_FILE"
LOG_MODE=bounded-failure
if demo_verify_client_address_log server-id 2> "$TEST_DIR/bounded-failure.log"; then
  printf '%s\n' 'client-address verification succeeded without the exact trusted line' >&2
  exit 1
fi
grep -Fq 'edge WebSocket probe did not log the expected trusted client address' "$TEST_DIR/bounded-failure.log"
LOG_CALL=$(<"$LOG_CALL_FILE")
[[ "$LOG_CALL" == 3 ]] || {
  printf 'bounded log reads = %s, want 3\n' "$LOG_CALL" >&2
  exit 1
}
[[ "$(grep -c '^probe ' "$CALLS")" == 2 ]] || {
  printf '%s\n' 'client-address verification did not bound its probe retries' >&2
  exit 1
}
printf '%s\n' 'client-address log retry contract holds'
