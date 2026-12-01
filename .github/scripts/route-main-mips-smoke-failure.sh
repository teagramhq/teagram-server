#!/usr/bin/env bash
set -euo pipefail

mips_result="${MIPS_SMOKE_RESULT:-}"
mipsle_result="${MIPSLE_SMOKE_RESULT:-}"
commit="${GITHUB_SHA:-unavailable}"

for result in "$mips_result" "$mipsle_result"; do
  case "$result" in
    ""|passed|failed|timed-out|unavailable) ;;
    *)
      printf 'unsupported MIPS smoke result: %s\n' "$result" >&2
      exit 2
      ;;
  esac
done

if [[ "$commit" =~ ^[0-9a-f]{40}$ ]]; then
  :
else
  commit=unavailable
fi

if [[ "$mips_result" == passed && "$mipsle_result" == passed ]]; then
  echo 'Both MIPS startup smokes passed; no main failure ticket route is needed.'
  exit 0
fi

[[ -n "$mips_result" ]] || mips_result=not-run
[[ -n "$mipsle_result" ]] || mipsle_result=not-run
printf '::error::mips-smoke failed (category: phase-failure; phase: qemu-startup; mips: %s; mipsle: %s; checked-out commit: %s; details redacted)\n' \
  "$mips_result" "$mipsle_result" "$commit"
exit 1
