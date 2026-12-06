#!/usr/bin/env bash

demo_select_deploy_target() {
  if [[ -z "${DEMO_DEPLOY_TARGET:-}" ]]; then
    DEMO_DEPLOY_TARGET=${TEAGRAM_DEMO_VARIANT:-}
  fi
  if [[ -z "${DEMO_DEPLOY_TARGET:-}" ]]; then
    local lima_env=${TEAGRAM_DEMO_LIMA_ENV_FILE:-/var/lib/teagram-demo/lima.env}
    if [[ -e "$lima_env" || -L "$lima_env" ]]; then
      DEMO_DEPLOY_TARGET=lima
    else
      DEMO_DEPLOY_TARGET=charlie
    fi
  fi
  case "$DEMO_DEPLOY_TARGET" in
    charlie|lima) export DEMO_DEPLOY_TARGET ;;
    *) printf 'teagram-demo: unsupported deploy target: %s\n' "$DEMO_DEPLOY_TARGET" >&2; return 1 ;;
  esac
}
