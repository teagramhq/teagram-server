#!/usr/bin/env bash
set -euo pipefail

mips_result="${MIPS_SMOKE_RESULT:-}"
mipsle_result="${MIPSLE_SMOKE_RESULT:-}"
mips_build_result="${MIPS_BUILD_RESULT:-success}"
mipsle_build_result="${MIPSLE_BUILD_RESULT:-success}"
commit="${GITHUB_SHA:-unavailable}"

if [[ -n "${MIPS_SMOKE_RESULTS_FILE:-}" ]]; then
  if [[ ! -r "$MIPS_SMOKE_RESULTS_FILE" ]]; then
    echo '::error::mips-smoke result artifact is missing or unreadable'
    exit 2
  fi

  seen_mips=false
  seen_mipsle=false
  seen_mips_build=false
  seen_mipsle_build=false
  seen_commit=false
  while IFS='=' read -r key value; do
    case "$key" in
      mips)
        [[ "$seen_mips" == false ]] || { echo '::error::duplicate mips result' ; exit 2; }
        mips_result="$value"
        seen_mips=true
        ;;
      mipsle)
        [[ "$seen_mipsle" == false ]] || { echo '::error::duplicate mipsle result' ; exit 2; }
        mipsle_result="$value"
        seen_mipsle=true
        ;;
      mips_build)
        [[ "$seen_mips_build" == false ]] || { echo '::error::duplicate mips build result' ; exit 2; }
        mips_build_result="$value"
        seen_mips_build=true
        ;;
      mipsle_build)
        [[ "$seen_mipsle_build" == false ]] || { echo '::error::duplicate mipsle build result' ; exit 2; }
        mipsle_build_result="$value"
        seen_mipsle_build=true
        ;;
      commit)
        [[ "$seen_commit" == false ]] || { echo '::error::duplicate MIPS result commit' ; exit 2; }
        commit="$value"
        seen_commit=true
        ;;
      *)
        echo "::error::unknown MIPS smoke result field: $key"
        exit 2
        ;;
    esac
  done < "$MIPS_SMOKE_RESULTS_FILE"

  if [[ "$seen_mips" != true || "$seen_mipsle" != true ||
        "$seen_mips_build" != true || "$seen_mipsle_build" != true ||
        "$seen_commit" != true ]]; then
    echo '::error::MIPS smoke result artifact is incomplete'
    exit 2
  fi
  if [[ ! "$commit" =~ ^[0-9a-f]{40}$ ]]; then
    echo '::error::MIPS smoke result artifact has an invalid commit'
    exit 2
  fi
fi

for result in "$mips_result" "$mipsle_result"; do
  case "$result" in
    ""|passed|failed|timed-out|unavailable|not-run) ;;
    *)
      printf 'unsupported MIPS smoke result: %s\n' "$result" >&2
      exit 2
      ;;
  esac
done

for result in "$mips_build_result" "$mipsle_build_result"; do
  case "$result" in
    success|failure|cancelled|skipped|unknown) ;;
    *)
      printf 'unsupported MIPS build result: %s\n' "$result" >&2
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
route_failure=false
for pair in "${mips_result}:${mips_build_result}" "${mipsle_result}:${mipsle_build_result}"; do
  smoke_result="${pair%%:*}"
  build_result="${pair#*:}"
  case "$smoke_result" in
    failed|timed-out|unavailable)
      route_failure=true
      ;;
    not-run)
      if [[ "$build_result" == success || "$build_result" == unknown ]]; then
        route_failure=true
      fi
      ;;
  esac
done

if [[ "$route_failure" == false ]]; then
  printf 'No MIPS startup smoke failure to route (mips: %s/build %s; mipsle: %s/build %s).\n' \
    "$mips_result" "$mips_build_result" "$mipsle_result" "$mipsle_build_result"
  exit 0
fi

printf '::error::mips-smoke failed (category: phase-failure; phase: qemu-startup; mips: %s; mipsle: %s; checked-out commit: %s; details redacted)\n' \
  "$mips_result" "$mipsle_result" "$commit"
exit 1
