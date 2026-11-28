#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd -- "$script_dir/../.." && pwd)"
temp_root="${RUNNER_TEMP:-${TMPDIR:-/tmp}}"
fixture_dir=$(mktemp -d "$temp_root/core-smoke-selector.XXXXXX")
trap 'rm -rf -- "$fixture_dir"' EXIT

source "$script_dir/smoke-diagnostics.sh"
mock_bin="$fixture_dir/bin"
mkdir -p "$mock_bin"
real_jq=$(command -v jq)
cat >"$mock_bin/go" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"${CORE_GO_ARGS:?}"
cat "${CORE_GO_JSON:?}"
exit "${CORE_GO_STATUS:-0}"
EOF
chmod +x "$mock_bin/go"
cat >"$mock_bin/jq" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf 'called\n' >>"${CORE_JQ_CALLS:?}"
exec "${CORE_REAL_JQ:?}" "$@"
EOF
chmod +x "$mock_bin/jq"

write_stream() {
	local mode="$1" omitted_scenario="${2:-}"
	python3 - "$SMOKE_E2E_PACKAGE" "$mode" "$omitted_scenario" \
		"${SMOKE_SCENARIOS[@]}" >"$fixture_dir/events.jsonl" <<'PY'
import json
import sys

package, mode, omitted_scenario, *scenarios = sys.argv[1:]
events = [{"Package": package, "Action": "run", "Test": "TestSmoke"}]
for scenario in scenarios:
    test = f"TestSmoke/{scenario}"
    if scenario == omitted_scenario:
        if mode == "skip":
            events.append({"Package": package, "Action": "skip", "Test": test})
            continue
        if mode == "missing-run":
            continue
        if mode == "missing-pass":
            events.append({"Package": package, "Action": "run", "Test": test})
            continue
    events.extend(
        [
            {"Package": package, "Action": "run", "Test": test},
            {"Package": package, "Action": "pass", "Test": test},
        ]
    )
events.append({"Package": package, "Action": "pass", "Elapsed": 1.25})
for event in events:
    print(json.dumps(event, separators=(",", ":")))
PY
}

run_core_selector() {
	local expected="$1" expected_status="$2" status=0 output=""
	: >"$fixture_dir/jq.calls"
	if output=$(cd -- "$repo_root" && env \
		PATH="$mock_bin:$PATH" \
		CORE_GO_ARGS="$fixture_dir/go.args" \
		CORE_GO_JSON="$fixture_dir/events.jsonl" \
		CORE_JQ_CALLS="$fixture_dir/jq.calls" \
		CORE_REAL_JQ="$real_jq" \
		SMOKE_OUTPUT_INDENT="  " \
		bash "$script_dir/run-core-smoke-selector.sh" 2>&1); then
		status=0
	else
		status=$?
	fi
	if [[ "$status" != "$expected_status" || "$output" != *"$expected"* ]]; then
		printf 'unexpected core smoke event validation for %s\n' "$expected" >&2
		printf '%s\n' "$output" >&2
		exit 1
	fi
	if [[ "$(wc -l <"$fixture_dir/jq.calls")" -ne 1 ]]; then
		printf 'core smoke event output was not parsed in one jq pass\n' >&2
		exit 1
	fi
}

first_scenario="${SMOKE_SCENARIOS[0]}"
write_stream success
run_core_selector "ok $SMOKE_E2E_PACKAGE 1.25s" 0

write_stream skip "$first_scenario"
run_core_selector "TestSmoke/$first_scenario was skipped" 1

write_stream missing-run "$first_scenario"
run_core_selector "TestSmoke/$first_scenario was not selected" 1

write_stream missing-pass "$first_scenario"
run_core_selector "TestSmoke/$first_scenario did not pass" 1

printf 'core smoke selector event validation passed\n'
