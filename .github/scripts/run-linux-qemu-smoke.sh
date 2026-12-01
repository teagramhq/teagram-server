#!/usr/bin/env bash
set -uo pipefail

qemu_emulator="${QEMU_EMULATOR:-}"
install_result="${QEMU_INSTALL_RESULT:-available}"
install_exit_status="${QEMU_INSTALL_EXIT_STATUS:-127}"
smoke_timeout_seconds="${QEMU_SMOKE_TIMEOUT_SECONDS:-60}"

if [[ ! "$smoke_timeout_seconds" =~ ^[1-9][0-9]*$ ]]; then
  printf 'QEMU_SMOKE_TIMEOUT_SECONDS must be a positive integer\n' >&2
  exit 2
fi

if [[ ! "$install_exit_status" =~ ^[0-9]{1,3}$ ]]; then
  install_exit_status=127
fi

report_result() {
  local result="$1" message="$2" exit_status="$3"

  if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
    printf 'result=%s\n' "$result" >> "$GITHUB_OUTPUT"
  fi
  if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
    {
      echo '### MIPS startup smoke'
      echo "- Result: ${message}"
    } >> "$GITHUB_STEP_SUMMARY"
  fi
  echo "MIPS startup smoke: ${message}"

  return "$exit_status"
}

if [[ "$install_result" != available ]]; then
  report_result unavailable "unavailable (emulator setup ${install_result})" \
    "$install_exit_status"
  exit $?
fi

if [[ -z "$qemu_emulator" ]] || ! command -v "$qemu_emulator" >/dev/null 2>&1; then
  report_result unavailable 'unavailable (emulator not found)' 127
  exit $?
fi

if [[ -z "${RUNNER_TEMP:-}" || ! -x "$RUNNER_TEMP/teagramd" ]]; then
  report_result unavailable 'unavailable (cross-built binary missing)' 127
  exit $?
fi

timeout --signal=TERM --kill-after=5s "${smoke_timeout_seconds}s" \
  "$qemu_emulator" "$RUNNER_TEMP/teagramd" client-config --help
smoke_status=$?

if [[ "$smoke_status" == 0 ]]; then
  report_result passed passed 0
  exit 0
fi

if [[ "$smoke_status" == 124 || "$smoke_status" == 137 ]]; then
  report_result timed-out "timed out after ${smoke_timeout_seconds}s" "$smoke_status"
  exit $?
fi

report_result failed "failed (exit ${smoke_status})" "$smoke_status"
exit $?
