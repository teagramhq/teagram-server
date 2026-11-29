#!/usr/bin/env bash
set -euo pipefail

readonly worker_count=3
tasks=(
	smoke-diagnostics
	link-edge-rollout-control
	core-smoke-selector
	link-landing
	web-selector
	link-edge-identity
	link-edge-deployment
	link-edge-control-evidence
	linkprobe-diagnostics
)

if [[ -n "${SMOKE_POOL_TEST_TASKS_FILE:-}" || -n "${SMOKE_POOL_TEST_RUNNER:-}" \
	|| -n "${SMOKE_POOL_TEST_NO_STATUS_TASK:-}" ]]; then
	if [[ -z "${SMOKE_POOL_TEST_TASKS_FILE:-}" || -z "${SMOKE_POOL_TEST_RUNNER:-}" \
		|| ! -f "${SMOKE_POOL_TEST_TASKS_FILE:-}" || ! -f "${SMOKE_POOL_TEST_RUNNER:-}" ]]; then
		printf 'smoke pool test mode requires a task file and runner file\n' >&2
		exit 2
	fi
	mapfile -t tasks <"$SMOKE_POOL_TEST_TASKS_FILE"
	if (( ${#tasks[@]} == 0 )); then
		printf 'smoke pool test task file is empty\n' >&2
		exit 2
	fi
	for task in "${tasks[@]}"; do
		if [[ ! "$task" =~ ^[a-z0-9-]+$ ]]; then
			printf 'invalid smoke pool test task: %s\n' "$task" >&2
			exit 2
		fi
	done
fi

temp_root="${RUNNER_TEMP:-${TMPDIR:-/tmp}}"
log_dir=$(mktemp -d "$temp_root/teagram-smoke-pool.XXXXXX")
trap 'rm -rf -- "$log_dir"' EXIT

run_task() {
	if [[ -n "${SMOKE_POOL_TEST_RUNNER:-}" ]]; then
		bash "$SMOKE_POOL_TEST_RUNNER" "$1"
		return
	fi

	case "$1" in
	link-landing)
		bash .github/scripts/smoke-linklanding.sh
		;;
	web-selector)
		go test -race ./internal/linkselector -run '^TestSelectorSmokeHappyPath$' -count=1
		;;
	smoke-diagnostics)
		TG_PGTEST_CONTAINER_NAME=tg-test-pg-smoke-diagnostics \
			bash .github/scripts/test-smoke-diagnostics.sh
		;;
	link-edge-identity)
		bash -n deploy/link-edge/container-identity-gate.sh deploy/link-edge/test-container-identity-gate.sh \
			&& bash deploy/link-edge/test-container-identity-gate.sh
		;;
	link-edge-deployment)
		deploy/link-edge/test-deploy-main.sh
		;;
	link-edge-control-evidence)
		python3 -m unittest discover -s deploy/link-edge -p 'test_*.py'
		;;
	linkprobe-diagnostics)
		go test ./cmd/linkprobe
		;;
	core-smoke-selector)
		# Preserve the former step-level eight-minute bound while running in the pool.
		TG_PGTEST_CONTAINER_NAME=tg-test-pg-smoke-core \
			timeout 8m bash .github/scripts/run-core-smoke-selector.sh
		;;
	link-edge-rollout-control)
		# The control test uses a unique Compose project and publishes no host ports.
		python3 deploy/link-edge/isolated_control.py --evidence-dir "$RUNNER_TEMP/link-edge-control-evidence"
		;;
	*)
		printf 'unknown smoke pool task: %s\n' "$1" >&2
		return 2
		;;
	esac
}

declare -A task_by_pid=()
active_pids=()

start_task() {
	local task="$1" pid
	(
		local status=0 started_seconds="$SECONDS" elapsed_seconds commands_file="$log_dir/$task.commands"
		if [[ -n "${SMOKE_POOL_TEST_NO_STATUS_TASK:-}" \
			&& "$task" == "$SMOKE_POOL_TEST_NO_STATUS_TASK" ]]; then
			if SMOKE_WORKFLOW_COMMANDS_FILE="$commands_file" run_task "$task" >"$log_dir/$task.log" 2>&1; then
				:
			fi
			exit 137
		fi
		if [[ "$task" == core-smoke-selector || -n "${SMOKE_POOL_TEST_RUNNER:-}" ]]; then
			if SMOKE_WORKFLOW_COMMANDS_FILE="$commands_file" run_task "$task" >"$log_dir/$task.log" 2>&1; then
				status=0
			else
				status=$?
			fi
		elif run_task "$task" >"$log_dir/$task.log" 2>&1; then
			status=0
		else
			status=$?
		fi
		elapsed_seconds=$((SECONDS - started_seconds))
		printf '%s %s\n' "$status" "$elapsed_seconds" >"$log_dir/$task.status"
	) &
	pid=$!
	active_pids+=("$pid")
	task_by_pid["$pid"]="$task"
}

reap_one() {
	local finished_pid="" wait_status=0 task pid
	wait -n -p finished_pid "${active_pids[@]}" || wait_status=$?
	if [[ -z "$finished_pid" ]]; then
		printf 'smoke worker exited without a process id\n' >&2
		return 1
	fi
	task="${task_by_pid[$finished_pid]}"
	if [[ ! -f "$log_dir/$task.status" ]]; then
		if (( wait_status == 0 )); then
			wait_status=1
		fi
		printf 'worker exited without recording a status\n' >>"$log_dir/$task.log"
		printf '%s 0\n' "$wait_status" >"$log_dir/$task.status"
	fi
	local remaining=()
	for pid in "${active_pids[@]}"; do
		if [[ "$pid" != "$finished_pid" ]]; then
			remaining+=("$pid")
		fi
	done
	active_pids=("${remaining[@]}")
	unset 'task_by_pid[$finished_pid]'
}

for task in "${tasks[@]}"; do
	if [[ "$task" == link-landing ]]; then
		# Link landing briefly releases a shared loopback port while it builds.
		continue
	fi
	while (( ${#active_pids[@]} >= worker_count )); do
		reap_one
	done
	start_task "$task"
done
while (( ${#active_pids[@]} > 0 )); do
	reap_one
done
for task in "${tasks[@]}"; do
	if [[ "$task" == link-landing ]]; then
		# Run after every pooled listener has exited to keep its port available.
		start_task "$task"
		while (( ${#active_pids[@]} > 0 )); do
			reap_one
		done
	fi
done

stop_token=$(python3 -c 'import secrets; print(secrets.token_hex(32))')
failed=0
for task in "${tasks[@]}"; do
	status_file="$log_dir/$task.status"
	if [[ -f "$status_file" ]]; then
	read -r status duration <"$status_file"
	else
		status=1
		duration=0
		printf 'worker exited without recording a status\n' >>"$log_dir/$task.log"
		printf '%s %s\n' "$status" "$duration" >"$status_file"
	fi
	printf '::group::test: smoke item %s (exit %s, duration %ss)\n' "$task" "$status" "$duration"
	printf '::stop-commands::%s\n' "$stop_token"
	cat "$log_dir/$task.log"
	printf '\n::%s::\n' "$stop_token"
	printf '::endgroup::\n'
	commands_file="$log_dir/$task.commands"
	if [[ -s "$commands_file" ]]; then
		cat "$commands_file"
	fi
	if [[ "$status" == 0 ]]; then
		printf 'PASS: test: smoke item %s (%ss)\n' "$task" "$duration"
	else
		printf 'FAIL: test: smoke item %s (exit %s, %ss)\n' "$task" "$status" "$duration"
		failed=1
	fi
done

if (( failed != 0 )); then
	for task in "${tasks[@]}"; do
		read -r status _ <"$log_dir/$task.status"
		if [[ "$status" != 0 ]]; then
			printf '::error::test: smoke item %s failed (exit %s)\n' "$task" "$status"
		fi
	done
	exit 1
fi
