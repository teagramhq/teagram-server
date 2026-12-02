#!/usr/bin/env bash

verify_migration_probe_line() {
  local line=$1
  if [[ ! $line =~ ^migrate\ peak=([0-9]+)\ bytes\ unreclaimable=([0-9]+)\ bytes\ limit=([0-9]+)\ bytes\ headroom=(-?[0-9]+)\ bytes\ oom_kill=([0-9]+)\ exit=([0-9]+)$ ]]; then
    printf 'migration cgroup memory measurement is malformed: %s\n' "$line" >&2
    return 1
  fi
  local peak=${BASH_REMATCH[1]} unreclaimable=${BASH_REMATCH[2]} limit=${BASH_REMATCH[3]}
  local headroom=${BASH_REMATCH[4]} oom_kill=${BASH_REMATCH[5]} exit_code=${BASH_REMATCH[6]}
  ((limit == 128 * 1024 * 1024 && peak <= limit && oom_kill == 0 \
    && exit_code == 0 && headroom >= 2 * 1024 * 1024)) || {
    printf 'migration memory probe failed its cap, headroom, OOM, or exit gate: peak=%s bytes unreclaimable=%s bytes limit=%s bytes headroom=%s bytes oom_kill=%s exit=%s\n' \
      "$peak" "$unreclaimable" "$limit" "$headroom" "$oom_kill" "$exit_code" >&2
    return 1
  }
  printf 'scenario=first-start service=migrate peak=%s bytes unreclaimable=%s bytes limit=%s bytes headroom=%s bytes oom_kill=%s exit=%s\n' \
    "$peak" "$unreclaimable" "$limit" "$headroom" "$oom_kill" "$exit_code"
}
