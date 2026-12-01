#!/usr/bin/env bash
set -Eeuo pipefail

PROJECT_NAME=${TEAGRAM_DEMO_COMPOSE_PROJECT_NAME:-teagram-demo}
START_FILE=${TEAGRAM_DEMO_TEST_EVENT_SINCE_FILE:-/run/teagram-demo-stack-started-at}
EVENT_LOG=${TEAGRAM_DEMO_TEST_OOM_EVENT_LOG:-/var/lib/teagram-demo/lima/runtime/oom-events.log}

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

exec docker events \
  --filter type=container \
  --filter event=oom \
  --filter "label=com.docker.compose.project=$PROJECT_NAME" \
  --since "$started_at" \
  --format 'OOM {{.Actor.Attributes.name}}' >> "$EVENT_LOG"
