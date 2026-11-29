#!/usr/bin/env bash
set -euo pipefail

output=""
status=0
workflow_commands_file="${SMOKE_WORKFLOW_COMMANDS_FILE:-}"
unset SMOKE_WORKFLOW_COMMANDS_FILE

emit_workflow_command() {
	if [[ -n "$workflow_commands_file" ]]; then
		printf '%s\n' "$1" >>"$workflow_commands_file"
	else
		printf '%s\n' "$1"
	fi
}

output=$(go test -json -count=1 -timeout 5m -v ./test/e2e -run '^TestSmoke' 2>&1) || status=$?
# shellcheck source=.github/scripts/smoke-diagnostics.sh
# This CI lint step checks the new helper without expanding existing libraries.
# shellcheck disable=SC1091
source .github/scripts/smoke-diagnostics.sh

if [ "$status" -ne 0 ]; then
	diagnostics_status=0
	if [[ -n "$workflow_commands_file" ]]; then
		report_smoke_failure_diagnostics "$status" smoke <<<"$output" >"$workflow_commands_file" || diagnostics_status=$?
	else
		report_smoke_failure_diagnostics "$status" smoke <<<"$output" || diagnostics_status=$?
	fi
	if (( diagnostics_status != 0 )); then
		emit_workflow_command '::warning::Smoke failure diagnostics could not be generated'
	fi
	exit "$status"
fi

events=$(jq -Rr --arg package "$SMOKE_E2E_PACKAGE" '
	fromjson?
	| select(.Package == $package)
	| select(
		(.Test // "") == "TestSmoke"
		or ((.Test // "") | startswith("TestSmoke/"))
		or (.Action == "pass" and (.Test // "") == "")
	)
	| [
		(.Action // ""),
		(
			if .Action == "pass" and (.Test // "") == "" then
				"__package_summary__"
			else
				(.Test // "")
			end
		),
		((.Elapsed // "") | tostring)
	]
	| @tsv
' <<<"$output")

declare -A run_events=() pass_events=() skip_events=()
summary=""
while IFS=$'\t' read -r action test_name elapsed; do
	case "$action" in
		run) run_events["$test_name"]=1 ;;
		pass)
			if [[ "$test_name" == "__package_summary__" ]]; then
				summary="$elapsed"
			else
				pass_events["$test_name"]=1
			fi
			;;
		skip) skip_events["$test_name"]=1 ;;
	esac
done <<<"$events"

if [[ -n "${skip_events[TestSmoke]:-}" ]]; then
	emit_workflow_command '::error::TestSmoke was skipped (category: scenario-skipped; details redacted)'
	exit 1
fi
for scenario in "${SMOKE_SCENARIOS[@]}"; do
	test_name="TestSmoke/$scenario"
	if [[ -n "${skip_events[$test_name]:-}" ]]; then
		test="TestSmoke/$scenario"
		emit_workflow_command "::error::$test was skipped (category: scenario-skipped; details redacted)"
		exit 1
	fi
done

if [[ -z "${run_events[TestSmoke]:-}" ]]; then
	emit_workflow_command '::error::TestSmoke did not run (category: selection-failure; details redacted)'
	exit 1
fi

for scenario in "${SMOKE_SCENARIOS[@]}"; do
	test_name="TestSmoke/$scenario"
	if [[ -z "${run_events[$test_name]:-}" ]]; then
		emit_workflow_command "::error::TestSmoke/$scenario was not selected (category: selection-failure; details redacted)"
		exit 1
	fi
	if [[ -z "${pass_events[$test_name]:-}" ]]; then
		emit_workflow_command "::error::TestSmoke/$scenario did not pass (category: scenario-incomplete; details redacted)"
		exit 1
	fi
done

if [[ ! "$summary" =~ ^[0-9]+([.][0-9]+)?$ ]]; then
	emit_workflow_command '::error::TestSmoke did not report a completed package run (category: package-incomplete; details redacted)'
	exit 1
fi
printf 'ok github.com/teagramhq/teagram-server/test/e2e %ss\n' "$summary"
