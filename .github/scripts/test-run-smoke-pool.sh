#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
fixture_dir=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/smoke-pool.XXXXXX")
trap 'rm -rf -- "$fixture_dir"' EXIT

cat >"$fixture_dir/tasks" <<'EOF'
command-task
failed-task
missing-status-task
link-landing
EOF
cat >"$fixture_dir/runner" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

case "$1" in
command-task)
	touch "$SMOKE_POOL_TEST_MARKER_DIR/command-task"
	printf '::error::worker log commands are stopped\n'
	printf '::error::core selector annotation survived stop commands\n' >"${SMOKE_WORKFLOW_COMMANDS_FILE:?}"
	;;
failed-task)
	sleep 0.5
	touch "$SMOKE_POOL_TEST_MARKER_DIR/failed-task"
	printf 'stub task failed\n'
	exit 17
	;;
missing-status-task)
	sleep 0.75
	touch "$SMOKE_POOL_TEST_MARKER_DIR/missing-status-task"
	printf 'stub worker exited before status recording\n'
	;;
link-landing)
	for task in command-task failed-task missing-status-task; do
		if [[ ! -f "$SMOKE_POOL_TEST_MARKER_DIR/$task" ]]; then
			printf 'link landing started before %s completed\n' "$task"
			exit 18
		fi
	done
	printf 'stub link landing ran after all pooled tasks completed\n'
	exit 19
	;;
*)
	printf 'unexpected pool task: %s\n' "$1" >&2
	exit 2
	;;
esac
EOF
chmod +x "$fixture_dir/runner"
mkdir -p "$fixture_dir/markers"

status=0
if output=$(SMOKE_POOL_TEST_TASKS_FILE="$fixture_dir/tasks" \
	SMOKE_POOL_TEST_RUNNER="$fixture_dir/runner" \
	SMOKE_POOL_TEST_NO_STATUS_TASK=missing-status-task \
	SMOKE_POOL_TEST_MARKER_DIR="$fixture_dir/markers" \
	bash "$script_dir/run-smoke-pool.sh" 2>&1); then
	status=0
else
	status=$?
fi

if [[ "$status" -ne 1 ]]; then
	printf 'smoke pool returned %s for a failing worker\n%s\n' "$status" "$output" >&2
	exit 1
fi
if [[ "$output" != *'FAIL: test: smoke item failed-task (exit 17,'* \
	|| "$output" != *'::error::test: smoke item failed-task failed (exit 17)'* \
	|| "$output" == *'PASS: test: smoke item failed-task ('* \
	|| "$output" != *'worker exited without recording a status'* \
	|| "$output" != *'FAIL: test: smoke item missing-status-task (exit 137,'* \
	|| "$output" != *'stub link landing ran after all pooled tasks completed'* \
	|| "$output" != *'FAIL: test: smoke item link-landing (exit 19,'* \
	|| "$output" != *'::error::test: smoke item link-landing failed (exit 19)'* \
	|| "$output" == *'PASS: test: smoke item link-landing ('* \
	|| "$output" == *'link landing started before '* ]]; then
	printf 'smoke pool worker status aggregation failed\n%s\n' "$output" >&2
	exit 1
fi

command_group_line=$(grep -n '^::group::test: smoke item command-task ' <<<"$output" | cut -d: -f1)
command_end_line=""
command_annotation_line=$(grep -nFx '::error::core selector annotation survived stop commands' <<<"$output" | cut -d: -f1)
while IFS= read -r line; do
	if (( line > command_group_line )); then
		command_end_line="$line"
		break
	fi
done < <(grep -n '^::endgroup::$' <<<"$output" | cut -d: -f1)
if [[ -z "$command_group_line" || -z "$command_end_line" || -z "$command_annotation_line" ]] \
	|| (( command_end_line >= command_annotation_line )); then
	printf 'trusted core selector command was not printed after its log group\n%s\n' "$output" >&2
	exit 1
fi

pool_tasks=$(sed -n '/^tasks=(/,/^)/p' "$script_dir/run-smoke-pool.sh" \
	| sed -nE 's/^[[:space:]]*([a-z0-9-]+)$/\1/p')
first_tasks=$(printf '%s\n' "$pool_tasks" | sed -n '1,3p')
expected_first_tasks=$(printf '%s\n' smoke-diagnostics link-edge-rollout-control core-smoke-selector)
if [[ "$first_tasks" != "$expected_first_tasks" ]]; then
	printf 'smoke pool must start the three longest checks before queued short checks\n' >&2
	printf 'got:\n%s\n' "$first_tasks" >&2
	exit 1
fi

printf 'smoke pool behavioral validation passed\n'
