#!/usr/bin/env bash
set -euo pipefail

output=""
status=0
output=$(go test -json -count=1 -timeout 5m -v ./test/e2e -run '^TestSmoke' 2>&1) || status=$?
# shellcheck source=.github/scripts/smoke-diagnostics.sh
# This CI lint step checks the new helper without expanding existing libraries.
# shellcheck disable=SC1091
source .github/scripts/smoke-diagnostics.sh

has_test_event() {
	jq -Re --arg action "$1" --arg test "$2" '
		fromjson?
		| select(.Package == "github.com/teagramhq/teagram-server/test/e2e"
			and .Action == $action and (.Test // "") == $test)
	' <<<"$output" >/dev/null
}

if [ "$status" -ne 0 ]; then
	report_smoke_failure_diagnostics "$status" smoke <<<"$output" || true
	exit "$status"
fi

if has_test_event skip TestSmoke; then
	echo "::error::TestSmoke was skipped (category: scenario-skipped; details redacted)"
	exit 1
fi
for scenario in "${SMOKE_SCENARIOS[@]}"; do
	if has_test_event skip "TestSmoke/$scenario"; then
		test="TestSmoke/$scenario"
		echo "::error::$test was skipped (category: scenario-skipped; details redacted)"
		exit 1
	fi
done

if ! has_test_event run TestSmoke; then
	echo "::error::TestSmoke did not run (category: selection-failure; details redacted)"
	exit 1
fi

for scenario in "${SMOKE_SCENARIOS[@]}"; do
	if ! has_test_event run "TestSmoke/$scenario"; then
		echo "::error::TestSmoke/$scenario was not selected (category: selection-failure; details redacted)"
		exit 1
	fi
	if ! has_test_event pass "TestSmoke/$scenario"; then
		echo "::error::TestSmoke/$scenario did not pass (category: scenario-incomplete; details redacted)"
		exit 1
	fi
done

summary=$(jq -Rr '
	fromjson?
	| select(.Package == "github.com/teagramhq/teagram-server/test/e2e"
		and .Action == "pass" and (.Test // "") == "")
	| .Elapsed // empty
' <<<"$output" | tail -n 1)
if [[ ! "$summary" =~ ^[0-9]+([.][0-9]+)?$ ]]; then
	echo "::error::TestSmoke did not report a completed package run (category: package-incomplete; details redacted)"
	exit 1
fi
printf 'ok github.com/teagramhq/teagram-server/test/e2e %ss\n' "$summary"
