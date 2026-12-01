#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
PROJECT_NAME=${TEAGRAM_DEMO_COMPOSE_PROJECT_NAME:-teagram-demo}
START_FILE=${TEAGRAM_DEMO_TEST_EVENT_SINCE_FILE:-/run/teagram-demo-stack-started-at}
EVENT_LOG=${TEAGRAM_DEMO_TEST_OOM_EVENT_LOG:-/var/lib/teagram-demo/lima/runtime/oom-events.log}
CONNECT_TIMEOUT_SECONDS=${TEAGRAM_DEMO_TEST_EVENT_PROBE_TIMEOUT_SECONDS:-5}
MONITOR_TOKEN=${TEAGRAM_DEMO_OOM_MONITOR_TOKEN:-}

if [[ ! -r $START_FILE ]]; then
  printf 'Lima OOM event recorder: startup timestamp is unavailable: %s\n' "$START_FILE" >&2
  exit 1
fi
started_at=$(<"$START_FILE")
if [[ ! $started_at =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]]; then
  printf 'Lima OOM event recorder: invalid startup timestamp in %s\n' "$START_FILE" >&2
  exit 1
fi
if [[ ! -w $EVENT_LOG ]]; then
  printf 'Lima OOM event recorder: event record is not writable: %s\n' "$EVENT_LOG" >&2
  exit 1
fi
if [[ ! $MONITOR_TOKEN =~ ^[0-9a-f-]{36}$ ]]; then
  printf 'Lima OOM event recorder: monitor identity is unavailable\n' >&2
  exit 1
fi
if [[ ! $CONNECT_TIMEOUT_SECONDS =~ ^[1-9][0-9]*$ ]]; then
  printf 'Lima OOM event recorder: invalid Docker connection timeout\n' >&2
  exit 1
fi
if ! command -v python3 >/dev/null 2>&1; then
  printf 'Lima OOM event recorder: python3 is required\n' >&2
  exit 1
fi

exec python3 "$SCRIPT_DIR/record-oom-events.py" \
  "$started_at" "$PROJECT_NAME" "$EVENT_LOG" "$CONNECT_TIMEOUT_SECONDS"
