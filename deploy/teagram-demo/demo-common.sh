#!/usr/bin/env bash

DEMO_SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
DEMO_REPO_ROOT=$(cd -P "$DEMO_SCRIPT_DIR/../.." && pwd)
DEMO_DEPLOY_TARGET=${DEMO_DEPLOY_TARGET:-${TEAGRAM_DEMO_VARIANT:-charlie}}
if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
  DEMO_ENV_FILE=${TEAGRAM_DEMO_LIMA_ENV_FILE:-/var/lib/teagram-demo/lima.env}
  DEMO_COMPOSE_FILE="$DEMO_SCRIPT_DIR/lima/compose.yaml"
  DEMO_COMPOSE_ARGS=(
    --env-file "$DEMO_ENV_FILE"
    --project-directory "$DEMO_REPO_ROOT"
    --project-name teagram-demo
    --file "$DEMO_COMPOSE_FILE"
  )
else
  DEMO_ENV_FILE="$DEMO_SCRIPT_DIR/.env"
  DEMO_COMPOSE_FILE="$DEMO_REPO_ROOT/docker-compose.yml"
  DEMO_COMPOSE_ARGS=(
    --env-file "$DEMO_ENV_FILE"
    --project-directory "$DEMO_REPO_ROOT"
    --project-name teagram-demo
    --file "$DEMO_COMPOSE_FILE"
    --profile demo
  )
fi
if [[ -n "${TEAGRAM_COMPOSE_HUB_FALLBACK_FILE:-}" ]]; then
  DEMO_COMPOSE_ARGS+=(--file "$TEAGRAM_COMPOSE_HUB_FALLBACK_FILE")
fi
# These variables are shared with scripts that source this file.
# shellcheck disable=SC2034
DEMO_STATE_DIR="$DEMO_REPO_ROOT/.state/teagram-demo"
# shellcheck disable=SC2034
DEMO_CLIENT_CONFIG_DIR="$DEMO_STATE_DIR/public-client"
# shellcheck disable=SC2034
DEMO_WEB_ROOT="$DEMO_CLIENT_CONFIG_DIR/web"
# shellcheck disable=SC2034
DEMO_WEB_RELEASES_DIR="$DEMO_WEB_ROOT/releases"
# shellcheck disable=SC2034
DEMO_WEB_CURRENT_LINK="$DEMO_WEB_ROOT/current"
# shellcheck disable=SC2034
DEMO_CLIENT_CONFIG="$DEMO_CLIENT_CONFIG_DIR/client"
# shellcheck disable=SC2034
DEMO_TAILNET_CLIENT_CONFIG="$DEMO_CLIENT_CONFIG_DIR/client-tailnet"
# shellcheck disable=SC2034
DEMO_AUTHORITY_DIR="$DEMO_REPO_ROOT/.state/blob-mode"
# shellcheck disable=SC2034
DEMO_SEED_SECRET_DIR="/var/lib/teagram-demo/secrets"
# shellcheck disable=SC2034
DEMO_TURNSTILE_QA_BYPASS_FILE="$DEMO_SEED_SECRET_DIR/turnstile-qa-bypass-token"
# shellcheck disable=SC2034
DEMO_SEED_PASSWORD_FILE="$DEMO_SEED_SECRET_DIR/seed-owner-password"
# shellcheck disable=SC2034
DEMO_SEED_OWNER_SESSION_FILE="$DEMO_SEED_SECRET_DIR/seed-owner.session"
# shellcheck disable=SC2034
DEMO_SEED_ACCOUNT_DIR="$DEMO_SEED_SECRET_DIR/demo-accounts"
# shellcheck disable=SC2034
DEMO_SEED_ACCOUNT_PASSWORD_FILE="$DEMO_SEED_ACCOUNT_DIR/inventory.json"
# shellcheck disable=SC2034
DEMO_SEED_OWNER_MARKER="$DEMO_SEED_SECRET_DIR/seed-owner-created"
# shellcheck disable=SC2034
DEMO_SEED_OWNER_USERNAME="demo_seed_owner"
# shellcheck disable=SC2034
DEMO_IMAGE_REPOSITORY="registry.tailaa4918.ts.net/teagram-server/teagram-server-demo"
DEMO_LEGACY_IMAGE_REPOSITORY="ghcr.io/teagramhq/teagram-server-demo"
DEMO_ACTIVE_RELEASE_FILE="$DEMO_STATE_DIR/active-release.json"
DEMO_TAILNET_ENABLED_FILE="$DEMO_STATE_DIR/tailnet-enabled"
DEMO_POSTGRES_CONFIG_BASELINE_FILE="$DEMO_STATE_DIR/postgres-config-baseline.sha"
DEMO_POSTGRES_CONFIG_TRANSITION_FILE="$DEMO_STATE_DIR/postgres-config-transition"
DEMO_TAILNET_COMPOSE_FILE="$DEMO_SCRIPT_DIR/teagram-dev-tailnet.compose.yaml"
DEMO_TAILNET_ORIGIN="https://teagram-dev.tailaa4918.ts.net"
demo_fail() {
  printf 'teagram-demo: %s\n' "$1" >&2
  return 1
}

demo_verify_client_address_log() {
  local server_id="$1" attempt logs
  local expected='msg="trusted forwarded client address" peer_addr=198.18.130.2 source=CF-Connecting-IP client_addr=203.0.113.7'
  for attempt in 1 2 3; do
    logs=$(docker logs --since 2m "$server_id" 2>&1) || {
      demo_fail 'candidate server logs could not be read'
      return 1
    }
    if grep -Fq "$expected" <<< "$logs"; then
      return 0
    fi
    if ((attempt < 3)); then
      sleep 11 || {
        demo_fail 'client-address probe retry delay failed'
        return 1
      }
      python3 "$DEMO_SCRIPT_DIR/smoke.py" --client-address-probe || {
        demo_fail 'edge client-address probe handshake failed'
        return 1
      }
    fi
  done
  demo_fail 'edge WebSocket probe did not log the expected trusted client address'
}

demo_tailnet_enabled() {
  local enabled
  if [[ "${TEAGRAM_DEV_TAILNET_ENABLED+x}" == x ]]; then
    enabled=$TEAGRAM_DEV_TAILNET_ENABLED
  elif [[ -e "$DEMO_TAILNET_ENABLED_FILE" || -L "$DEMO_TAILNET_ENABLED_FILE" ]]; then
    [[ -f "$DEMO_TAILNET_ENABLED_FILE" && ! -L "$DEMO_TAILNET_ENABLED_FILE" &&
      "$(stat -c '%a' "$DEMO_TAILNET_ENABLED_FILE")" == 600 ]] || {
      demo_fail 'persisted teagram-dev tailnet setting is missing, unsafe, or has invalid permissions'
      return 1
    }
    enabled=$(<"$DEMO_TAILNET_ENABLED_FILE")
  else
    enabled=false
  fi
  case "$enabled" in
    ''|false)
      printf '%s\n' false
      ;;
    true)
      [[ "$DEMO_DEPLOY_TARGET" != lima ]] || {
        demo_fail 'teagram-dev tailnet listener is not available in the lima variant'
        return 1
      }
      printf '%s\n' true
      ;;
    *)
      demo_fail 'teagram-dev tailnet setting must be true or false'
      return 1
      ;;
  esac
}

demo_persist_tailnet_enabled() {
  local enabled="${1:-}" temporary
  case "$enabled" in
    true|false) ;;
    *)
      demo_fail 'tailnet setting to persist must be true or false'
      return 1
      ;;
  esac
  [[ ! -L "$DEMO_STATE_DIR" && ! -L "$DEMO_TAILNET_ENABLED_FILE" ]] || {
    demo_fail 'tailnet setting state path must not be a symlink'
    return 1
  }
  mkdir -p "$DEMO_STATE_DIR" || {
    demo_fail 'tailnet setting state directory could not be created'
    return 1
  }
  if ! temporary=$(mktemp "$DEMO_STATE_DIR/.tailnet-enabled.XXXXXXXX"); then
    demo_fail 'tailnet setting could not be staged'
    return 1
  fi
  if ! printf '%s\n' "$enabled" > "$temporary"; then
    rm -f -- "$temporary"
    demo_fail 'tailnet setting could not be written'
    return 1
  fi
  if ! chmod 0600 "$temporary"; then
    rm -f -- "$temporary"
    demo_fail 'tailnet setting permissions could not be set'
    return 1
  fi
  if ! mv -f -- "$temporary" "$DEMO_TAILNET_ENABLED_FILE"; then
    rm -f -- "$temporary"
    demo_fail 'tailnet setting could not be installed'
    return 1
  fi
}

demo_read_postgres_config_baseline() {
  local baseline_sha

  [[ ! -L "$DEMO_REPO_ROOT/.state" && ! -L "$DEMO_STATE_DIR" &&
    -f "$DEMO_POSTGRES_CONFIG_BASELINE_FILE" && ! -L "$DEMO_POSTGRES_CONFIG_BASELINE_FILE" &&
    "$(stat -c '%u:%a' "$DEMO_POSTGRES_CONFIG_BASELINE_FILE")" == '0:600' ]] || {
    demo_fail 'PostgreSQL configuration baseline is missing, unsafe, or has invalid permissions'
    return 1
  }
  baseline_sha=$(<"$DEMO_POSTGRES_CONFIG_BASELINE_FILE") || {
    demo_fail 'PostgreSQL configuration baseline could not be read'
    return 1
  }
  [[ "$baseline_sha" =~ ^[0-9a-f]{40}$ ]] || {
    demo_fail 'PostgreSQL configuration baseline revision is invalid'
    return 1
  }
  printf '%s\n' "$baseline_sha"
}

demo_write_postgres_config_baseline() {
  local baseline_sha="${1:-}" temporary

  [[ "$baseline_sha" =~ ^[0-9a-f]{40}$ ]] || {
    demo_fail 'PostgreSQL configuration baseline revision is invalid'
    return 1
  }
  [[ ! -L "$DEMO_REPO_ROOT/.state" && ! -L "$DEMO_STATE_DIR" &&
    ! -L "$DEMO_POSTGRES_CONFIG_BASELINE_FILE" && -d "$DEMO_STATE_DIR" &&
    ( ! -e "$DEMO_POSTGRES_CONFIG_BASELINE_FILE" || -f "$DEMO_POSTGRES_CONFIG_BASELINE_FILE" ) ]] || {
    demo_fail 'PostgreSQL configuration baseline path is unsafe'
    return 1
  }
  if ! temporary=$(mktemp "$DEMO_STATE_DIR/.postgres-config-baseline.XXXXXXXX"); then
    demo_fail 'PostgreSQL configuration baseline could not be staged'
    return 1
  fi
  if ! printf '%s\n' "$baseline_sha" > "$temporary" ||
    ! chown root:root "$temporary" || ! chmod 0600 "$temporary"; then
    rm -f -- "$temporary"
    demo_fail 'PostgreSQL configuration baseline could not be written securely'
    return 1
  fi
  if ! mv -f -- "$temporary" "$DEMO_POSTGRES_CONFIG_BASELINE_FILE"; then
    rm -f -- "$temporary"
    demo_fail 'PostgreSQL configuration baseline could not be installed'
    return 1
  fi
}

demo_read_postgres_config_transition() {
  local phase
  local -a fields=()

  [[ ! -L "$DEMO_REPO_ROOT/.state" && ! -L "$DEMO_STATE_DIR" &&
    -f "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" && ! -L "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" &&
    "$(stat -c '%u:%a' "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE")" == '0:600' ]] || {
    demo_fail 'PostgreSQL configuration transition is missing, unsafe, or has invalid permissions'
    return 1
  }
  mapfile -t fields < "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" || {
    demo_fail 'PostgreSQL configuration transition could not be read'
    return 1
  }
  if [[ "${#fields[@]}" == 6 ]]; then
    # Older transitions wrote the candidate hash immediately before publish.
    # Treat those as publication recovery so a retry never resets guest data.
    phase=resetting
    [[ "${fields[4]}" == - ]] || phase=publishing
    fields+=("$phase")
  fi
  [[ "${#fields[@]}" == 7 &&
    "${fields[0]}" =~ ^[0-9a-f]{40}$ &&
    "${fields[1]}" =~ ^[0-9a-f]{40}$ &&
    "${fields[2]}" =~ ^[0-9a-f]{64}$ &&
    "${fields[3]}" =~ ^[0-9a-f]{64}$ &&
    ( "${fields[4]}" == - || "${fields[4]}" =~ ^[0-9a-f]{64}$ ) &&
    "${fields[5]}" =~ ^[0-9a-f]{64}$ &&
    "${fields[6]}" =~ ^(resetting|post-reset|publishing|verifying)$ &&
    ( ( "${fields[6]}" == resetting || "${fields[6]}" == post-reset ) && "${fields[4]}" == - ||
      ( "${fields[6]}" == publishing || "${fields[6]}" == verifying ) &&
        "${fields[4]}" =~ ^[0-9a-f]{64}$ ) ]] || {
    demo_fail 'PostgreSQL configuration transition is invalid'
    return 1
  }
  printf '%s %s %s %s %s %s %s\n' \
    "${fields[0]}" "${fields[1]}" "${fields[2]}" "${fields[3]}" \
    "${fields[4]}" "${fields[5]}" "${fields[6]}"
}

demo_require_no_pending_postgres_config_transition() {
  if [[ ! -e "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" &&
    ! -L "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" ]]; then
    return 0
  fi
  demo_read_postgres_config_transition > /dev/null || return 1
  demo_fail 'weekly PostgreSQL maintenance transition is pending; retry the wipe before deployment'
}

demo_write_postgres_config_transition() {
  local from_sha="${1:-}" target_sha="${2:-}" target_hash="${3:-}"
  local client_config_sha="${4:-}" next_client_config_sha="${5:-}"
  local blob_validation_sha="${6:-}" phase="${7:-resetting}" temporary

  [[ "$from_sha" =~ ^[0-9a-f]{40}$ && "$target_sha" =~ ^[0-9a-f]{40}$ &&
    "$target_hash" =~ ^[0-9a-f]{64}$ && "$client_config_sha" =~ ^[0-9a-f]{64}$ &&
    ( "$next_client_config_sha" == - || "$next_client_config_sha" =~ ^[0-9a-f]{64}$ ) &&
    "$blob_validation_sha" =~ ^[0-9a-f]{64}$ &&
    "$phase" =~ ^(resetting|post-reset|publishing|verifying)$ &&
    ( ( "$phase" == resetting || "$phase" == post-reset ) && "$next_client_config_sha" == - ||
      ( "$phase" == publishing || "$phase" == verifying ) &&
        "$next_client_config_sha" =~ ^[0-9a-f]{64}$ ) ]] || {
    demo_fail 'PostgreSQL configuration transition values are invalid'
    return 1
  }
  [[ ! -L "$DEMO_REPO_ROOT/.state" && ! -L "$DEMO_STATE_DIR" &&
    ! -L "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" && -d "$DEMO_STATE_DIR" &&
    ( ! -e "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" || -f "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" ) ]] || {
    demo_fail 'PostgreSQL configuration transition path is unsafe'
    return 1
  }
  if ! temporary=$(mktemp "$DEMO_STATE_DIR/.postgres-config-transition.XXXXXXXX"); then
    demo_fail 'PostgreSQL configuration transition could not be staged'
    return 1
  fi
  if ! printf '%s\n%s\n%s\n%s\n%s\n%s\n%s\n' \
    "$from_sha" "$target_sha" "$target_hash" "$client_config_sha" \
    "$next_client_config_sha" "$blob_validation_sha" "$phase" > "$temporary" ||
    ! chown root:root "$temporary" || ! chmod 0600 "$temporary"; then
    rm -f -- "$temporary"
    demo_fail 'PostgreSQL configuration transition could not be written securely'
    return 1
  fi
  if ! mv -f -- "$temporary" "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE"; then
    rm -f -- "$temporary"
    demo_fail 'PostgreSQL configuration transition could not be installed'
    return 1
  fi
}

demo_require_postgres_config_transition_evidence() {
  local client_config_sha="${1:-}" blob_validation_sha="${2:-}"
  local transition from_sha target_sha target_hash expected_client_sha next_client_sha expected_blob_sha phase

  [[ "$client_config_sha" =~ ^[0-9a-f]{64}$ && "$blob_validation_sha" =~ ^[0-9a-f]{64}$ ]] || {
    demo_fail 'PostgreSQL configuration transition evidence is invalid'
    return 1
  }
  transition=$(demo_read_postgres_config_transition) || return 1
  read -r from_sha target_sha target_hash expected_client_sha next_client_sha expected_blob_sha phase <<< "$transition"
  : "$from_sha" "$target_sha" "$target_hash"
  [[ "$client_config_sha" == "$expected_client_sha" ||
    ( "$next_client_sha" != - && "$client_config_sha" == "$next_client_sha" ) ]] || {
    demo_fail 'public client config changed since PostgreSQL maintenance began'
    return 1
  }
  [[ "$blob_validation_sha" == "$expected_blob_sha" ]] || {
    demo_fail 'blob-mode validation changed since PostgreSQL maintenance began'
    return 1
  }
  if [[ "$phase" == verifying && "$client_config_sha" != "$next_client_sha" ]]; then
    demo_fail 'published client config differs from the PostgreSQL maintenance transition'
    return 1
  fi
}

demo_postgres_config_transition_wipe_mode() {
  local transition from_sha target_sha target_hash client_config_sha next_client_sha blob_validation_sha phase

  transition=$(demo_read_postgres_config_transition) || return 1
  read -r from_sha target_sha target_hash client_config_sha next_client_sha blob_validation_sha phase <<< "$transition"
  : "$from_sha" "$target_sha" "$target_hash" "$client_config_sha" "$next_client_sha" "$blob_validation_sha"
  case "$phase" in
    resetting) printf 'reset\n' ;;
    post-reset|publishing|verifying) printf 'resume\n' ;;
    *) demo_fail 'PostgreSQL configuration transition phase is unsupported'; return 1 ;;
  esac
}

demo_recover_stopped_postgres_config_transition() {
  local expected_hash="${1:-}" target_render="${2:-}" target_hash transition
  local from_sha target_sha transition_hash client_config_sha next_client_config_sha blob_validation_sha phase
  local baseline_sha applied_hash applied_id='' pending_id='' applied_running=false pending_running=false
  local container_id container_hash container_running container_name pending_name pending_mount applied_mount
  local health_status running_status attempt
  local previous_compose="$TMP_DIR/applied-postgres-docker-compose.yml"
  local -a postgres_ids=() running_ids=()

  [[ "$expected_hash" =~ ^[0-9a-f]{64}$ && -f "$target_render" && ! -L "$target_render" ]] || {
    demo_fail 'pending PostgreSQL configuration hash is invalid during maintenance recovery'
    return 1
  }
  transition=$(demo_read_postgres_config_transition) || return 1
  read -r from_sha target_sha transition_hash client_config_sha next_client_config_sha \
    blob_validation_sha phase <<< "$transition"
  : "$target_sha" "$client_config_sha" "$next_client_config_sha" "$blob_validation_sha" "$phase"
  [[ "$transition_hash" == "$expected_hash" ]] || {
    demo_fail 'pending PostgreSQL transition hash changed during maintenance recovery'
    return 1
  }
  baseline_sha=$(demo_read_postgres_config_baseline) || return 1
  [[ "$baseline_sha" == "$from_sha" || "$baseline_sha" == "$target_sha" ]] || {
    demo_fail 'PostgreSQL replacement does not match the applied maintenance baseline'
    return 1
  }
  git -C "$DEMO_REPO_ROOT" show "$baseline_sha:docker-compose.yml" > "$previous_compose" || {
    demo_fail 'applied PostgreSQL Compose configuration is unavailable during maintenance recovery'
    return 1
  }
  applied_hash=$(demo_compose_with_file "$previous_compose" config --hash postgres |
    awk '$1 == "postgres" {print $2}') || {
    demo_fail 'applied PostgreSQL Compose hash could not be read during maintenance recovery'
    return 1
  }
  [[ "$applied_hash" =~ ^[0-9a-f]{64}$ ]] || {
    demo_fail 'applied PostgreSQL Compose hash is invalid during maintenance recovery'
    return 1
  }
  target_hash=$(demo_compose config --hash postgres | awk '$1 == "postgres" {print $2}') || {
    demo_fail 'target PostgreSQL Compose hash could not be read during maintenance recovery'
    return 1
  }
  [[ "$target_hash" == "$expected_hash" ]] || {
    demo_fail 'target PostgreSQL Compose hash changed during maintenance recovery'
    return 1
  }
  demo_require_postgres_configuration_current "$target_render" "$expected_hash" "$applied_hash" || return 1

  mapfile -t postgres_ids < <(demo_compose ps -a -q postgres)
  mapfile -t running_ids < <(demo_compose ps --status running -q postgres)
  if ((${#running_ids[@]} == 1 && ${#postgres_ids[@]} == 1)); then
    [[ "${postgres_ids[0]}" == "${running_ids[0]}" ]] || {
      demo_fail 'PostgreSQL containers are ambiguous during maintenance recovery'
      return 1
    }
    container_hash=$(docker inspect --format '{{index .Config.Labels "com.docker.compose.config-hash"}}' \
      "${running_ids[0]}") || {
      demo_fail 'running PostgreSQL configuration hash could not be inspected during maintenance recovery'
      return 1
    }
    [[ "$container_hash" == "$expected_hash" || "$container_hash" == "$applied_hash" ]] || {
      demo_fail 'running PostgreSQL does not match the applied or pending maintenance configuration'
      return 1
    }
    if [[ "$container_hash" == "$expected_hash" ]]; then
      pending_name=$(docker inspect --format '{{.Name}}' "${running_ids[0]}") || {
        demo_fail 'running PostgreSQL replacement name could not be inspected'
        return 1
      }
      pending_name=${pending_name#/}
      if [[ "${pending_name:0:12}" =~ ^[0-9a-f]{12}$ && "${pending_name:12:1}" == _ ]]; then
        pending_name=${pending_name:13}
        [[ -n "$pending_name" ]] || {
          demo_fail 'running PostgreSQL replacement name is invalid'
          return 1
        }
        docker rename "${running_ids[0]}" "$pending_name" || {
          demo_fail 'running PostgreSQL replacement could not be renamed for maintenance recovery'
          return 1
        }
      fi
    fi
    return 0
  fi

  ((${#running_ids[@]} <= 1)) || {
    demo_fail 'multiple PostgreSQL containers are running during maintenance recovery'
    return 1
  }
  ((${#postgres_ids[@]} == 1 || ${#postgres_ids[@]} == 2)) || {
    demo_fail 'stopped PostgreSQL replacement is missing or ambiguous during maintenance recovery'
    return 1
  }

  for container_id in "${postgres_ids[@]}"; do
    container_hash=$(docker inspect --format '{{index .Config.Labels "com.docker.compose.config-hash"}}' \
      "$container_id") || {
      demo_fail 'PostgreSQL replacement configuration hash could not be inspected during maintenance recovery'
      return 1
    }
    container_running=$(docker inspect --format '{{.State.Running}}' "$container_id") || {
      demo_fail 'PostgreSQL replacement state could not be inspected during maintenance recovery'
      return 1
    }
    if ((${#postgres_ids[@]} == 1)) &&
      [[ "$container_running" == false && "$container_hash" == "$expected_hash" ]]; then
      pending_id="$container_id"
      pending_running=false
    elif [[ "$container_hash" == "$applied_hash" ]]; then
      [[ -z "$applied_id" ]] || {
        demo_fail 'multiple PostgreSQL containers match the applied maintenance configuration'
        return 1
      }
      applied_id="$container_id"
      applied_running="$container_running"
    elif [[ "$container_hash" == "$expected_hash" ]]; then
      [[ -z "$pending_id" ]] || {
        demo_fail 'multiple PostgreSQL containers match the pending maintenance configuration'
        return 1
      }
      pending_id="$container_id"
      pending_running="$container_running"
    else
      demo_fail 'PostgreSQL replacement pair does not match the applied and pending configurations'
      return 1
    fi
  done

  if ((${#postgres_ids[@]} == 1)); then
    [[ -z "$applied_id" && -n "$pending_id" && "$pending_running" == false ]] || {
      demo_fail 'stopped PostgreSQL replacement does not match the approved transition'
      return 1
    }
    pending_name=$(docker inspect --format '{{.Name}}' "$pending_id") || {
      demo_fail 'stopped PostgreSQL replacement name could not be inspected'
      return 1
    }
    pending_name=${pending_name#/}
    if [[ "${pending_name:0:12}" =~ ^[0-9a-f]{12}$ && "${pending_name:12:1}" == _ ]]; then
      pending_name=${pending_name:13}
      [[ -n "$pending_name" ]] || {
        demo_fail 'stopped PostgreSQL replacement name is invalid'
        return 1
      }
      docker rename "$pending_id" "$pending_name" || {
        demo_fail 'stopped PostgreSQL replacement could not be renamed for maintenance recovery'
        return 1
      }
    fi
  else
    [[ "$applied_hash" != "$expected_hash" && -n "$applied_id" && -n "$pending_id" &&
      ( "$applied_running" == true || "$applied_running" == false ) &&
      ( "$pending_running" == true || "$pending_running" == false ) &&
      ! ( "$applied_running" == true && "$pending_running" == true ) ]] || {
      demo_fail 'PostgreSQL replacement pair is ambiguous during maintenance recovery'
      return 1
    }
    applied_mount=$(docker inspect --format \
      '{{range .Mounts}}{{if eq .Destination "/var/lib/postgresql"}}{{.Type}} {{.Name}}{{end}}{{end}}' \
      "$applied_id") || {
      demo_fail 'applied PostgreSQL data volume could not be inspected during maintenance recovery'
      return 1
    }
    pending_mount=$(docker inspect --format \
      '{{range .Mounts}}{{if eq .Destination "/var/lib/postgresql"}}{{.Type}} {{.Name}}{{end}}{{end}}' \
      "$pending_id") || {
      demo_fail 'pending PostgreSQL data volume could not be inspected during maintenance recovery'
      return 1
    }
    [[ "$applied_mount" =~ ^volume[[:space:]]+[^[:space:]]+$ && "$pending_mount" == "$applied_mount" ]] || {
      demo_fail 'PostgreSQL replacement does not preserve the applied data volume'
      return 1
    }
    container_name=$(docker inspect --format '{{.Name}}' "$applied_id") || {
      demo_fail 'applied PostgreSQL container name could not be inspected'
      return 1
    }
    container_name=${container_name#/}
    pending_name=$(docker inspect --format '{{.Name}}' "$pending_id") || {
      demo_fail 'pending PostgreSQL replacement name could not be inspected'
      return 1
    }
    pending_name=${pending_name#/}
    [[ "${pending_name:0:12}" =~ ^[0-9a-f]{12}$ && "${pending_name:12:1}" == _ &&
      "${pending_name:13}" == "$container_name" ]] || {
      demo_fail 'pending PostgreSQL replacement does not replace the applied container'
      return 1
    }
    if [[ "$applied_running" == true ]]; then
      docker stop --time 120 "$applied_id" || {
        demo_fail 'applied PostgreSQL container could not be stopped during maintenance recovery'
        return 1
      }
    fi
  fi

  if [[ "$pending_running" != true ]]; then
    docker start "$pending_id" || {
      demo_fail 'approved stopped PostgreSQL replacement could not be started'
      return 1
    }
  fi
  for ((attempt = 0; attempt < 120; attempt++)); do
    running_status=$(docker inspect --format '{{.State.Running}}' "$pending_id") || {
      demo_fail 'started PostgreSQL replacement state could not be inspected'
      return 1
    }
    container_hash=$(docker inspect --format '{{index .Config.Labels "com.docker.compose.config-hash"}}' \
      "$pending_id") || {
      demo_fail 'started PostgreSQL replacement hash could not be inspected'
      return 1
    }
    health_status=$(docker inspect --format '{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' \
      "$pending_id") || {
      demo_fail 'started PostgreSQL replacement health could not be inspected'
      return 1
    }
    [[ "$running_status" == true && "$container_hash" == "$expected_hash" ]] || {
      demo_fail 'started PostgreSQL replacement does not match the approved healthy configuration'
      return 1
    }
    [[ "$health_status" == healthy ]] && break
    [[ "$health_status" == starting ]] || {
      demo_fail 'started PostgreSQL replacement is not healthy'
      return 1
    }
    sleep 1
  done
  [[ "$health_status" == healthy ]] || {
    demo_fail 'started PostgreSQL replacement did not become healthy within 120 seconds'
    return 1
  }
  if [[ -n "$applied_id" ]]; then
    # Do not pass -v: the validated pgdata volume must survive container replacement.
    docker rm "$applied_id" || {
      demo_fail 'applied PostgreSQL container could not be removed during maintenance recovery'
      return 1
    }
    docker rename "$pending_id" "$container_name" || {
      demo_fail 'pending PostgreSQL replacement could not be renamed during maintenance recovery'
      return 1
    }
  fi
  mapfile -t running_ids < <(demo_compose ps --status running -q postgres)
  mapfile -t postgres_ids < <(demo_compose ps -a -q postgres)
  ((${#running_ids[@]} == 1 && ${#postgres_ids[@]} == 1)) &&
    [[ "${running_ids[0]}" == "$pending_id" && "${postgres_ids[0]}" == "$pending_id" ]] || {
    demo_fail 'PostgreSQL replacement inventory changed during maintenance recovery'
    return 1
  }
}

demo_clear_postgres_config_transition() {
  [[ ! -L "$DEMO_REPO_ROOT/.state" && ! -L "$DEMO_STATE_DIR" &&
    ! -L "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" &&
    ( ! -e "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" || -f "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" ) ]] || {
    demo_fail 'PostgreSQL configuration transition path is unsafe'
    return 1
  }
  rm -f -- "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" || {
    demo_fail 'PostgreSQL configuration transition could not be cleared'
    return 1
  }
}

demo_reconcile_postgres_config_transition() {
  local live_hash="$1" health_status="$2" transition from_sha target_sha target_hash
  local client_config_sha next_client_config_sha blob_validation_sha phase
  local baseline_sha pending_compose="$TMP_DIR/pending-postgres-docker-compose.yml" pending_hash

  [[ "$live_hash" =~ ^[0-9a-f]{64}$ ]] || {
    demo_fail 'live PostgreSQL Compose hash is invalid during transition reconciliation'
    return 1
  }
  if [[ ! -e "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" && ! -L "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" ]]; then
    return 0
  fi
  transition=$(demo_read_postgres_config_transition) || return 1
  read -r from_sha target_sha target_hash client_config_sha next_client_config_sha blob_validation_sha phase <<< "$transition"
  : "$client_config_sha" "$next_client_config_sha" "$blob_validation_sha" "$phase"
  baseline_sha=$(demo_read_postgres_config_baseline) || return 1
  [[ "$baseline_sha" == "$from_sha" || "$baseline_sha" == "$target_sha" ]] || {
    demo_fail 'PostgreSQL configuration transition does not match the applied baseline'
    return 1
  }
  if [[ "$live_hash" != "$target_hash" ]]; then
    [[ "$baseline_sha" == "$from_sha" ]] && return 0
    demo_fail 'applied PostgreSQL baseline differs from its pending transition'
    return 1
  fi
  [[ "$health_status" == healthy ]] || {
    demo_fail 'PostgreSQL is not healthy for configuration transition reconciliation'
    return 1
  }
  git -C "$DEMO_REPO_ROOT" show "$target_sha:docker-compose.yml" > "$pending_compose" || {
    demo_fail 'pending PostgreSQL Compose configuration is unavailable'
    return 1
  }
  pending_hash=$(demo_compose_with_file "$pending_compose" config --hash postgres |
    awk '$1 == "postgres" {print $2}') || {
    demo_fail 'pending PostgreSQL Compose hash could not be read'
    return 1
  }
  [[ "$pending_hash" == "$target_hash" ]] || {
    demo_fail 'running PostgreSQL does not match its pending configuration transition'
    return 1
  }
  if [[ "$baseline_sha" == "$from_sha" ]]; then
    demo_write_postgres_config_baseline "$target_sha" || return 1
  fi
}

demo_require_postgres_configuration_current() {
  local target_render="$1" target_hash="$2" live_hash="$3" fallback_sha="${4:-}"
  local previous_compose="$TMP_DIR/previous-docker-compose.yml"
  local previous_render="$TMP_DIR/previous-docker-compose.json"
  local previous_postgresql_config="$TMP_DIR/previous-postgresql.conf"
  local baseline_sha previous_hash baseline_missing=0

  [[ "$target_hash" =~ ^[0-9a-f]{64}$ && "$live_hash" =~ ^[0-9a-f]{64}$ ]] || {
    demo_fail 'PostgreSQL Compose hash is invalid'
    return 1
  }
  if [[ -e "$DEMO_POSTGRES_CONFIG_BASELINE_FILE" || -L "$DEMO_POSTGRES_CONFIG_BASELINE_FILE" ]]; then
    baseline_sha=$(demo_read_postgres_config_baseline) || return 1
  else
    baseline_sha="$fallback_sha"
    [[ "$baseline_sha" =~ ^[0-9a-f]{40}$ ]] || {
      demo_fail 'last applied PostgreSQL configuration baseline is unavailable'
      return 1
    }
    baseline_missing=1
  fi
  git -C "$DEMO_REPO_ROOT" show "$baseline_sha:docker-compose.yml" > "$previous_compose" || {
    demo_fail 'previous PostgreSQL Compose configuration is unavailable'
    return 1
  }
  demo_compose_with_file "$previous_compose" config --format json > "$previous_render" || {
    demo_fail 'previous PostgreSQL Compose configuration could not be rendered'
    return 1
  }
  previous_hash=$(demo_compose_with_file "$previous_compose" config --hash postgres |
    awk '$1 == "postgres" {print $2}') || {
    demo_fail 'previous PostgreSQL Compose hash could not be read'
    return 1
  }
  [[ "$previous_hash" =~ ^[0-9a-f]{64}$ && "$live_hash" == "$previous_hash" ]] || {
    demo_fail 'running PostgreSQL Compose settings differ from the last applied configuration'
    return 1
  }
  git -C "$DEMO_REPO_ROOT" show "$baseline_sha:deploy/teagram-demo/postgresql.conf" > "$previous_postgresql_config" || {
    demo_fail 'previous PostgreSQL configuration file is unavailable'
    return 1
  }
  cmp -s "$previous_postgresql_config" "$DEMO_REPO_ROOT/deploy/teagram-demo/postgresql.conf" || {
    demo_fail 'PostgreSQL configuration file changed; handle database configuration changes separately'
    return 1
  }
  # PostgreSQL's volume and backend network are top-level Compose resources,
  # so they are not included in the service hash.
  # shellcheck disable=SC2016 # These are jq variables, not shell expansions.
  jq -e --slurpfile previous "$previous_render" '
    ((.volumes // {}).pgdata == ($previous[0].volumes // {}).pgdata)
    and ((.networks // {}).backend == ($previous[0].networks // {}).backend)
  ' "$target_render" >/dev/null || {
    demo_fail 'PostgreSQL volume or backend network changed; handle database resource migrations separately'
    return 1
  }
  if [[ "$target_hash" != "$live_hash" ]]; then
    # shellcheck disable=SC2016 # These are jq variables, not shell expansions.
    jq -e --slurpfile previous "$previous_render" '
      ((.services.postgres | del(.healthcheck)) ==
        ($previous[0].services.postgres | del(.healthcheck)))
    ' "$target_render" >/dev/null || {
      demo_fail 'PostgreSQL Compose settings changed; handle database image or volume migrations separately'
      return 1
    }
  fi
  if (( baseline_missing == 1 )); then
    demo_write_postgres_config_baseline "$baseline_sha" || return 1
  fi
  printf 'demo PostgreSQL target passes the last-applied configuration guard\n'
}

demo_valid_signup_username() {
  [[ "${1:-}" =~ ^[A-Za-z][A-Za-z0-9_]{1,31}$ ]]
}

demo_turnstile_signin_enabled() {
  local -a values=()
  mapfile -t values < <(sed -n 's/^TG_TURNSTILE_SIGNIN_ENABLED=//p' "$DEMO_ENV_FILE")
  if ((${#values[@]} == 0)); then
    printf '%s\n' false
    return 0
  fi
  if ((${#values[@]} != 1)) || [[ "${values[0]}" != true && "${values[0]}" != false ]]; then
    demo_fail 'sign-in Turnstile setting is missing or invalid'
    return 1
  fi
  printf '%s\n' "${values[0]}"
}

demo_prepare_runtime_tmp_dirs() {
  local runtime_tmp_dir="$DEMO_STATE_DIR/tmp"
  local edge_tmp_dir="$runtime_tmp_dir/edge"
  local edge_tailnet_tmp_dir="$runtime_tmp_dir/edge-tailnet"

  [[ ! -L "$DEMO_REPO_ROOT/.state" && ! -L "$DEMO_STATE_DIR" &&
    ! -L "$runtime_tmp_dir" && ! -L "$edge_tmp_dir" &&
    ! -L "$edge_tailnet_tmp_dir" ]] || {
    demo_fail 'demo /tmp state path must not contain symlinks'
    return 1
  }
  install -d -o root -g root -m 0700 "$runtime_tmp_dir" || {
    demo_fail 'demo /tmp state directory could not be created'
    return 1
  }
  install -d -o root -g root -m 1777 "$edge_tmp_dir" "$edge_tailnet_tmp_dir" || {
    demo_fail 'edge /tmp directories could not be created'
    return 1
  }
  [[ "$(stat -c '%u:%g:%a' "$edge_tmp_dir")" == '0:0:1777' &&
    "$(stat -c '%u:%g:%a' "$edge_tailnet_tmp_dir")" == '0:0:1777' ]] || {
    demo_fail 'edge /tmp directory ownership or mode could not be verified'
    return 1
  }
}

demo_prepare_lima_runtime_tmp_dirs() {
  # shellcheck source=deploy/teagram-demo/lima/prepare-blobs.sh
  source "$DEMO_SCRIPT_DIR/lima/prepare-blobs.sh"
  prepare_runtime_dirs
}

demo_prepare_runtime_tmp_dirs_for_up() {
  [[ "${1:-}" == up ]] || return 0
  if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
    demo_prepare_lima_runtime_tmp_dirs
  else
    demo_prepare_runtime_tmp_dirs
  fi
}

demo_server_client_config() {
  local service="$1" compose_fn=demo_compose server_ids_output
  local -a server_ids=()
  case "${2:-demo}" in
    demo) compose_fn=demo_compose ;;
    seed) compose_fn=demo_seed_compose ;;
    *) demo_fail 'client-config Compose context must be demo or seed'; return 1 ;;
  esac
  server_ids_output=$("$compose_fn" ps --status running -q "$service") || return 1
  if [[ -n "$server_ids_output" ]]; then
    mapfile -t server_ids <<< "$server_ids_output"
  fi
  ((${#server_ids[@]} == 1)) || {
    demo_fail "client-config requires exactly one running $service container"
    return 1
  }
  "$compose_fn" exec -T "$service" /usr/local/bin/teagramd client-config
}

if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
  [[ -f "$DEMO_SCRIPT_DIR/nginx-config/lima-nginx.conf" &&
    -f "$DEMO_SCRIPT_DIR/nginx-config/common-locations.conf" ]] || {
    demo_fail 'Lima edge configuration source is missing'
    return 1
  }
elif [[ ! -f "$DEMO_SCRIPT_DIR/nginx-config/nginx.conf" ||
  ! -f "$DEMO_SCRIPT_DIR/nginx-config/common-locations.conf" ||
  ! -f "$DEMO_SCRIPT_DIR/nginx-config/demo-common-locations.conf" ]]; then
  demo_fail 'edge configuration source is missing'
  return 1
fi

# shellcheck disable=SC2120 # Tests pass alternate paths; normal callers use defaults.
demo_prepare_edge_config_permissions() {
  local config_dir="${1:-$DEMO_SCRIPT_DIR/nginx-config}"
  local config_file="${2:-$config_dir/nginx.conf}"
  local locations_file="$config_dir/common-locations.conf"
  local demo_locations_file="$config_dir/demo-common-locations.conf"
  [[ -d "$config_dir" && ! -L "$config_dir" ]] || {
    demo_fail 'edge configuration directory is missing or unsafe'
    return 1
  }
  for file in "$config_file" "$locations_file" "$demo_locations_file"; do
    [[ -f "$file" && ! -L "$file" ]] || {
      demo_fail 'edge configuration source file is missing or unsafe'
      return 1
    }
  done
  chmod 0755 -- "$config_dir" || return 1
  chmod 0644 -- "$config_file" "$locations_file" "$demo_locations_file" || return 1
  [[ "$(stat -c '%a' "$config_dir")" == 755 &&
    "$(stat -c '%a' "$config_file")" == 644 &&
    "$(stat -c '%a' "$locations_file")" == 644 &&
    "$(stat -c '%a' "$demo_locations_file")" == 644 ]] || {
    demo_fail 'edge configuration permissions could not be verified'
    return 1
  }
}

demo_prepare_tailnet_edge_config_permissions() {
  local config_file="$DEMO_SCRIPT_DIR/nginx-tailnet.conf"
  demo_prepare_edge_config_permissions || return 1
  [[ -f "$config_file" && ! -L "$config_file" ]] || {
    demo_fail 'tailnet edge configuration file is missing or unsafe'
    return 1
  }
  chmod 0644 -- "$config_file" || {
    demo_fail 'tailnet edge configuration permissions could not be prepared'
    return 1
  }
  [[ "$(stat -c '%a' "$config_file")" == 644 ]] || {
    demo_fail 'tailnet edge configuration permissions could not be verified'
    return 1
  }
}

demo_edge_uses_directory_mount() {
  local edge_id="$1" mounts
  mounts=$(docker inspect --format '{{range .Mounts}}{{printf "%s|%s|%s\n" .Type .Source .Destination}}{{end}}' "$edge_id") || return 1
  grep -Fqx -- "bind|$DEMO_SCRIPT_DIR/nginx-config|/etc/nginx/demo" <<< "$mounts"
}

demo_require_edge_configuration_current() {
  local target_hash live_hash
  local -a edge_ids=()
  mapfile -t edge_ids < <(demo_compose ps -q edge)
  ((${#edge_ids[@]} == 1)) || {
    demo_fail 'running edge is missing or ambiguous'
    return 1
  }
  target_hash=$(demo_compose config --hash edge | awk '$1 == "edge" {print $2}') || return 1
  live_hash=$(docker inspect --format '{{index .Config.Labels "com.docker.compose.config-hash"}}' "${edge_ids[0]}") || return 1
  if [[ "$target_hash" =~ ^[0-9a-f]{64}$ && "$live_hash" == "$target_hash" ]] &&
    demo_edge_uses_directory_mount "${edge_ids[0]}"; then
    return 0
  fi
  demo_fail 'edge configuration has drifted from the current Compose contract'
  return 1
}

demo_wait_migration() {
  local compose_command="$1" description="$2" exit_code
  local -a migration_ids=()
  mapfile -t migration_ids < <("$compose_command" ps -a -q migrate)
  if ((${#migration_ids[@]} != 1)); then
    demo_fail "$description container is missing or ambiguous"
    return 1
  fi
  if ! exit_code=$(docker wait "${migration_ids[0]}"); then
    demo_fail "$description container wait failed"
    return 1
  fi
  if [[ ! "$exit_code" =~ ^[0-9]+$ ]]; then
    demo_fail "$description returned an invalid exit code"
    return 1
  fi
  if [[ "$exit_code" != 0 ]]; then
    demo_fail "$description failed (exit code $exit_code)"
    return 1
  fi
}

demo_require_root() {
  [[ "$EUID" -eq 0 ]] || demo_fail 'must run as root on the demo LXC'
}

demo_prepare_runtime_secret_access() {
  local secret_file="${1:-$DEMO_SEED_SECRET_DIR/turnstile-secret-key}"
  local secret_dir state
  secret_dir=$(dirname -- "$secret_file")

  [[ "$EUID" -eq 0 ]] || {
    demo_fail 'must run as root to prepare a runtime secret mount'
    return 1
  }
  [[ -d "$secret_dir" && ! -L "$secret_dir" &&
    "$(stat -c '%u:%g:%a' "$secret_dir")" == '0:0:700' ]] || {
    demo_fail 'runtime secret directory must be root-owned mode 0700'
    return 1
  }
  [[ -f "$secret_file" && ! -L "$secret_file" && "$(stat -c '%u' "$secret_file")" == 0 ]] || {
    demo_fail 'runtime secret must be a regular root-owned file'
    return 1
  }
  state=$(stat -c '%u:%g:%a' "$secret_file") || {
    demo_fail 'runtime secret metadata could not be read'
    return 1
  }
  case "$state" in
    0:0:600)
      chgrp 65532 -- "$secret_file" || {
        demo_fail 'runtime secret group could not be set'
        return 1
      }
      ;;
    0:65532:600|0:65532:440) ;;
    *)
      demo_fail 'runtime secret must be root-owned and inaccessible outside runtime gid 65532'
      return 1
      ;;
  esac
  chmod 0440 -- "$secret_file" || {
    demo_fail 'runtime secret read mode could not be set'
    return 1
  }
}

demo_ensure_qa_bypass_token() {
  local temporary
  [[ "$EUID" -eq 0 ]] || {
    demo_fail 'must run as root to provision the demo QA bypass token'
    return 1
  }
  [[ -d "$DEMO_SEED_SECRET_DIR" && ! -L "$DEMO_SEED_SECRET_DIR" &&
    "$(stat -c '%u:%g:%a' "$DEMO_SEED_SECRET_DIR")" == '0:0:700' ]] || {
    demo_fail 'demo secret directory must be root-owned mode 0700 before QA token provisioning'
    return 1
  }
  if [[ -e "$DEMO_TURNSTILE_QA_BYPASS_FILE" || -L "$DEMO_TURNSTILE_QA_BYPASS_FILE" ]]; then
    demo_prepare_runtime_secret_access "$DEMO_TURNSTILE_QA_BYPASS_FILE"
    return $?
  fi

  temporary=$(mktemp "$DEMO_SEED_SECRET_DIR/.turnstile-qa-bypass-token.XXXXXXXX") || {
    demo_fail 'could not create a temporary demo QA bypass token file'
    return 1
  }
  if ! openssl rand -hex 32 > "$temporary"; then
    rm -f -- "$temporary"
    demo_fail 'could not generate the demo QA bypass token'
    return 1
  fi
  if ! chown root:65532 "$temporary" || ! chmod 0440 "$temporary"; then
    rm -f -- "$temporary"
    demo_fail 'could not secure the demo QA bypass token file'
    return 1
  fi
  if ! ln -- "$temporary" "$DEMO_TURNSTILE_QA_BYPASS_FILE"; then
    rm -f -- "$temporary"
    if [[ -e "$DEMO_TURNSTILE_QA_BYPASS_FILE" || -L "$DEMO_TURNSTILE_QA_BYPASS_FILE" ]]; then
      demo_prepare_runtime_secret_access "$DEMO_TURNSTILE_QA_BYPASS_FILE"
      return $?
    fi
    demo_fail 'could not install the demo QA bypass token'
    return 1
  fi
  rm -f -- "$temporary"
}

demo_require_env() {
  if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
    [[ -f "$DEMO_ENV_FILE" && ! -L "$DEMO_ENV_FILE" ]] || {
      demo_fail 'lima environment file is missing or not a regular file'
      return 1
    }
    python3 "$DEMO_SCRIPT_DIR/update-fragment-link-host.py" "$DEMO_ENV_FILE" || return 1
    python3 "$DEMO_SCRIPT_DIR/validate-env.py" --lima "$DEMO_ENV_FILE"
    return $?
  fi
  [[ -f "$DEMO_ENV_FILE" && ! -L "$DEMO_ENV_FILE" ]] || {
    demo_fail 'deploy/teagram-demo/.env is missing or not a regular file'
    return 1
  }
  python3 "$DEMO_SCRIPT_DIR/update-fragment-link-host.py" "$DEMO_ENV_FILE" || return 1
  python3 "$DEMO_SCRIPT_DIR/update-websocket-origins.py" "$DEMO_ENV_FILE" || return 1
  demo_prepare_runtime_secret_access || return 1
  demo_ensure_qa_bypass_token || return 1
  python3 "$DEMO_SCRIPT_DIR/validate-env.py" "$DEMO_ENV_FILE" || return 1
}

demo_valid_image_ref() {
  local image_ref="$1" digest
  if [[ "$image_ref" == teagramd:local ]]; then
    return 0
  fi
  [[ "$image_ref" == "$DEMO_IMAGE_REPOSITORY@"* ]] || return 1
  digest=${image_ref#"$DEMO_IMAGE_REPOSITORY@"}
  [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]
}

demo_valid_rollback_image_ref() {
  local image_ref="$1" digest
  if demo_valid_image_ref "$image_ref"; then
    return 0
  fi
  [[ "$image_ref" == "$DEMO_LEGACY_IMAGE_REPOSITORY@"* ]] || return 1
  digest=${image_ref#"$DEMO_LEGACY_IMAGE_REPOSITORY@"}
  [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]
}

demo_active_server() {
  printf '%s\n' teagramd
}

demo_resolve_seed_endpoint() {
  local mode="$1" explicit="$2" endpoint="$3"
  case "$mode" in
    --moderate-delete-message|--moderate-ban-user|--verify-general-moderation-smoke)
      if [[ "$explicit" == 1 && "$endpoint" != teagramd:2443 ]]; then
        demo_fail 'moderation commands must use teagramd:2443'
        return 1
      fi
      printf '%s\n' teagramd:2443
      ;;
    --cleanup-general-moderation-smoke)
      if [[ "$explicit" == 1 && "$endpoint" != teagramd:2443 ]]; then
        demo_fail 'moderation cleanup must use teagramd:2443'
        return 1
      fi
      printf '%s\n' teagramd:2443
      ;;
    --prepare-general-moderation-smoke)
      [[ "$endpoint" == teagramd:2443 ]] || {
        demo_fail 'moderation smoke preparation must use teagramd:2443'
        return 1
      }
      printf '%s\n' "$endpoint"
      ;;
    *) printf '%s\n' "$endpoint" ;;
  esac
}

demo_active_image_ref() {
  local active_file="$DEMO_ACTIVE_RELEASE_FILE" image_ref
  local -a lima_image_refs=()
  if [[ -e "$active_file" || -L "$active_file" ]]; then
    if [[ ! -f "$active_file" || -L "$active_file" || "$(stat -c '%u:%a' "$active_file")" != '0:600' ]]; then
      demo_fail 'active release file must be a root-owned mode 0600 file'
      return 1
    fi
    if ! image_ref=$(jq -er '.image_ref | select(type == "string")' "$active_file"); then
      demo_fail 'active release image is invalid'
      return 1
    fi
  else
    if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
      mapfile -t lima_image_refs < <(sed -n 's/^TEAGRAM_DEMO_IMAGE_REF=//p' "$DEMO_ENV_FILE")
      ((${#lima_image_refs[@]} == 1)) || {
        demo_fail 'Lima bootstrap image reference is missing or ambiguous'
        return 1
      }
      image_ref=${lima_image_refs[0]}
    else
      image_ref=teagramd:local
    fi
  fi
  if ! demo_valid_rollback_image_ref "$image_ref"; then
    demo_fail 'active release image reference is invalid'
    return 1
  fi
  printf '%s\n' "$image_ref"
}

demo_compose_image_ref() {
  local image_ref="${TEAGRAM_DEMO_IMAGE_REF:-}"
  if [[ -z "$image_ref" ]]; then
    if ! image_ref=$(demo_active_image_ref); then
      return 1
    fi
  fi
  if ! demo_valid_rollback_image_ref "$image_ref"; then
    demo_fail 'Compose image reference is invalid'
    return 1
  fi
  printf '%s\n' "$image_ref"
}

demo_write_active_release() {
  local active="$1" image_ref="$2" web_sha="${3:-}" web_digest="${4:-}" temporary
  if [[ "$active" != teagramd ]]; then
    demo_fail 'invalid active server selection'
    return 1
  fi
  if ! demo_valid_rollback_image_ref "$image_ref"; then
    demo_fail 'invalid active release image reference'
    return 1
  fi
  if [[ -n "$web_sha" || -n "$web_digest" ]]; then
    [[ "$web_sha" =~ ^[0-9a-f]{40}$ && "$web_digest" =~ ^sha256:[0-9a-f]{64}$ ]] || {
      demo_fail 'invalid active web artifact identity'
      return 1
    }
  fi
  if [[ -L "$DEMO_STATE_DIR" ]]; then
    demo_fail 'demo state directory must not be a symlink'
    return 1
  fi
  install -d -o root -g root -m 0755 "$DEMO_STATE_DIR"
  temporary=$(mktemp "$DEMO_STATE_DIR/active-release.XXXXXXXX")
  jq -n --arg server "$active" --arg image_ref "$image_ref" \
    --arg web_sha "$web_sha" --arg web_digest "$web_digest" '
    {server: $server, image_ref: $image_ref}
    + if $web_sha != "" and $web_digest != "" then
        {web: {source_commit: $web_sha, artifact_digest: $web_digest}}
      else {} end
  ' > "$temporary"
  chown root:root "$temporary"
  chmod 0600 "$temporary"
  mv -f -- "$temporary" "$DEMO_ACTIVE_RELEASE_FILE"
}

demo_active_web_release() {
  local web_sha web_digest
  if [[ ! -e "$DEMO_ACTIVE_RELEASE_FILE" && ! -L "$DEMO_ACTIVE_RELEASE_FILE" ]]; then
    printf '\n'
    return 0
  fi
  if [[ ! -f "$DEMO_ACTIVE_RELEASE_FILE" || -L "$DEMO_ACTIVE_RELEASE_FILE" ||
    "$(stat -c '%u:%a' "$DEMO_ACTIVE_RELEASE_FILE")" != '0:600' ]]; then
    demo_fail 'active release file must be a root-owned mode 0600 file'
    return 1
  fi
  if ! web_sha=$(jq -er '.web.source_commit // ""' "$DEMO_ACTIVE_RELEASE_FILE") ||
    ! web_digest=$(jq -er '.web.artifact_digest // ""' "$DEMO_ACTIVE_RELEASE_FILE"); then
    demo_fail 'active web artifact identity is invalid'
    return 1
  fi
  if [[ -z "$web_sha" && -z "$web_digest" ]]; then
    printf '\n'
    return 0
  fi
  [[ "$web_sha" =~ ^[0-9a-f]{40}$ && "$web_digest" =~ ^sha256:[0-9a-f]{64}$ ]] || {
    demo_fail 'active web artifact identity is invalid'
    return 1
  }
  printf '%s %s\n' "$web_sha" "${web_digest#sha256:}"
}

demo_pull_image_by_sha() {
  local sha="$1" digest="${2:-}" revision image_ref actual_image_ref
  if [[ ! "$sha" =~ ^[0-9a-f]{40}$ ]]; then
    demo_fail 'image source SHA must be a full 40-hex commit'
    return 1
  fi
  if [[ ! "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]; then
    demo_fail 'trusted CI image digest must be a sha256 digest'
    return 1
  fi
  image_ref="$DEMO_IMAGE_REPOSITORY@$digest"
  if ! docker pull "$image_ref" >&2; then
    demo_fail "could not pull demo image for $sha from $image_ref"
    return 1
  fi
  if ! revision=$(docker image inspect --format '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$image_ref"); then
    demo_fail 'pulled demo image revision label is missing'
    return 1
  fi
  if [[ "$revision" != "$sha" ]]; then
    demo_fail 'pulled demo image does not identify the requested source SHA'
    return 1
  fi
  if ! actual_image_ref=$(docker image inspect --format '{{json .RepoDigests}}' "$image_ref" |
    jq -er --arg expected "$image_ref" --arg repository "$DEMO_IMAGE_REPOSITORY" \
      '[.[] | select(startswith($repository + "@"))] | unique | if length == 1 and .[0] == $expected then .[0] else error("missing, mismatched or ambiguous repository digest") end'); then
    demo_fail 'pulled demo image digest does not match the trusted CI digest'
    return 1
  fi
  if ! demo_valid_image_ref "$actual_image_ref"; then
    demo_fail 'pulled demo image digest is invalid'
    return 1
  fi
  printf '%s\n' "$actual_image_ref"
}

demo_prepare_client_config_dir() {
  local config_file="$DEMO_CLIENT_CONFIG_DIR/teagram-config.json" temporary
  local expected_config='{"server":"demo.teagram.io","autoGuest":true}'
  [[ ! -L "$DEMO_STATE_DIR" ]] || demo_fail 'demo state directory must not be a symlink'
  [[ ! -L "$DEMO_CLIENT_CONFIG_DIR" ]] || demo_fail 'public client config directory must not be a symlink'
  [[ ! -L "$DEMO_WEB_ROOT" ]] || demo_fail 'public web root must not be a symlink'
  [[ ! -L "$DEMO_WEB_RELEASES_DIR" ]] || demo_fail 'public web release directory must not be a symlink'
  install -d -o root -g root -m 0755 "$DEMO_CLIENT_CONFIG_DIR"
  install -d -o root -g root -m 0755 "$DEMO_WEB_RELEASES_DIR"
  if [[ -e "$config_file" || -L "$config_file" ]]; then
    [[ -f "$config_file" && ! -L "$config_file" &&
      "$(stat -c '%u:%a' "$config_file")" == '0:644' &&
      "$(stat -c '%s' "$config_file")" == "${#expected_config}" &&
      "$(<"$config_file")" == "$expected_config" ]] || {
      demo_fail 'demo web config file is invalid'
      return 1
    }
    return 0
  fi
  temporary=$(mktemp "$DEMO_CLIENT_CONFIG_DIR/.teagram-config.XXXXXXXX")
  printf '%s' "$expected_config" > "$temporary"
  chown root:root "$temporary"
  chmod 0644 "$temporary"
  mv -f -- "$temporary" "$config_file"
}

demo_prepare_tailnet_client_config() {
  local temporary
  [[ -f "$DEMO_CLIENT_CONFIG" && ! -L "$DEMO_CLIENT_CONFIG" ]] || {
    demo_fail 'public client config is missing or unsafe for tailnet discovery'
    return 1
  }
  [[ ! -L "$DEMO_TAILNET_CLIENT_CONFIG" ]] || {
    demo_fail 'tailnet client config must not be a symlink'
    return 1
  }
  jq -e '
    type == "object"
    and (.websocket | type == "object")
    and .websocket.endpoint == "wss://demo.teagram.io/apiws"
  ' "$DEMO_CLIENT_CONFIG" >/dev/null || {
    demo_fail 'public client config has an invalid WebSocket endpoint for tailnet discovery'
    return 1
  }
  if ! temporary=$(mktemp "$DEMO_CLIENT_CONFIG_DIR/.client-tailnet.XXXXXXXX"); then
    demo_fail 'could not create a temporary tailnet client config file'
    return 1
  fi
  if ! jq '.websocket.endpoint = "wss://teagram-dev.tailaa4918.ts.net/apiws"' \
    "$DEMO_CLIENT_CONFIG" > "$temporary"; then
    rm -f -- "$temporary"
    demo_fail 'tailnet client config could not be generated'
    return 1
  fi
  if ! chmod 0644 "$temporary"; then
    rm -f -- "$temporary"
    demo_fail 'tailnet client config permissions could not be set'
    return 1
  fi
  if ! mv -f -- "$temporary" "$DEMO_TAILNET_CLIENT_CONFIG"; then
    rm -f -- "$temporary"
    demo_fail 'tailnet client config could not be installed'
    return 1
  fi
  demo_prepare_tailnet_bootstrap_config
}

demo_prepare_tailnet_bootstrap_config() {
  local public_config="$DEMO_CLIENT_CONFIG_DIR/teagram-config.json"
  local tailnet_config="$DEMO_CLIENT_CONFIG_DIR/teagram-config-tailnet.json" temporary
  [[ -f "$public_config" && ! -L "$public_config" ]] || {
    demo_fail 'public Web bootstrap config is missing or unsafe for tailnet setup'
    return 1
  }
  [[ ! -L "$tailnet_config" ]] || {
    demo_fail 'tailnet Web bootstrap config must not be a symlink'
    return 1
  }
  jq -e 'type == "object" and .server == "demo.teagram.io" and .autoGuest == true' \
    "$public_config" >/dev/null || {
    demo_fail 'public Web bootstrap config is invalid for tailnet setup'
    return 1
  }
  if ! temporary=$(mktemp "$DEMO_CLIENT_CONFIG_DIR/.teagram-config-tailnet.XXXXXXXX"); then
    demo_fail 'tailnet Web bootstrap config could not be staged'
    return 1
  fi
  if ! jq '.server = "teagram-dev.tailaa4918.ts.net"' "$public_config" > "$temporary"; then
    rm -f -- "$temporary"
    demo_fail 'tailnet Web bootstrap config could not be generated'
    return 1
  fi
  if ! chmod 0644 "$temporary"; then
    rm -f -- "$temporary"
    demo_fail 'tailnet Web bootstrap config permissions could not be set'
    return 1
  fi
  if ! mv -f -- "$temporary" "$tailnet_config"; then
    rm -f -- "$temporary"
    demo_fail 'tailnet Web bootstrap config could not be installed'
    return 1
  fi
}

demo_reload_edge() {
  local -a edge_ids=()
  demo_prepare_edge_config_permissions || return 1
  mapfile -t edge_ids < <(demo_compose ps -q edge)
  ((${#edge_ids[@]} == 1)) || {
    demo_fail 'running edge proxy is missing or ambiguous'
    return 1
  }
  EDGE_CONTAINER_ID=${edge_ids[0]}
  if ! demo_edge_uses_directory_mount "$EDGE_CONTAINER_ID"; then
    demo_edge_uses_legacy_file_mount "$EDGE_CONTAINER_ID" || {
      demo_fail 'edge proxy config mount is neither the supported directory layout nor the legacy single-file layout'
      return 1
    }
    demo_compose run --rm -T --no-deps --entrypoint nginx edge \
      -c /etc/nginx/demo/nginx.conf -t >/dev/null || {
      demo_fail 'new edge configuration failed its pre-migration syntax check'
      return 1
    }
    # This is the one-time transition from the legacy single-file bind mount.
    # Future config updates are visible through the directory mount and reload
    # Nginx gracefully without stopping the public edge container.
    demo_compose up -d --no-deps --force-recreate edge || {
      demo_fail 'edge proxy could not be recreated with the current configuration'
      return 1
    }
    mapfile -t edge_ids < <(demo_compose ps -q edge)
    ((${#edge_ids[@]} == 1)) || {
      demo_fail 'refreshed edge proxy is missing or ambiguous'
      return 1
    }
    EDGE_CONTAINER_ID=${edge_ids[0]}
    demo_edge_uses_directory_mount "$EDGE_CONTAINER_ID" || {
      demo_fail 'recreated edge proxy does not have the directory config mount'
      return 1
    }
  fi
  docker exec "$EDGE_CONTAINER_ID" nginx -c /etc/nginx/demo/nginx.conf -t >/dev/null || {
    demo_fail 'edge nginx configuration failed its syntax check'
    return 1
  }
  docker exec "$EDGE_CONTAINER_ID" nginx -c /etc/nginx/demo/nginx.conf -s reload >/dev/null || {
    demo_fail 'edge nginx graceful reload failed'
    return 1
  }
  demo_reload_tailnet_edge
}

demo_reload_tailnet_edge() {
  local enabled tailnet_ids_output
  local -a tailnet_ids=()
  enabled=$(demo_tailnet_enabled) || return 1
  if [[ "$enabled" != true ]]; then
    tailnet_ids_output=$(demo_tailnet_compose ps -a -q edge-tailnet) || return 1
    if [[ -n "$tailnet_ids_output" ]]; then
      demo_tailnet_compose stop edge-tailnet || return 1
      demo_tailnet_compose rm -f edge-tailnet || return 1
    fi
    demo_persist_tailnet_enabled false || return 1
    return 0
  fi

  demo_prepare_tailnet_client_config || return 1
  demo_prepare_tailnet_edge_config_permissions || return 1
  demo_tailnet_compose run --rm -T --no-deps --entrypoint nginx edge-tailnet \
    -c /etc/nginx/tailnet/nginx.conf -t >/dev/null || {
    demo_fail 'tailnet edge configuration failed its pre-start syntax check'
    return 1
  }
  demo_tailnet_compose up -d --no-deps edge-tailnet || {
    demo_fail 'tailnet edge proxy could not be started with the current configuration'
    return 1
  }
  tailnet_ids_output=$(demo_tailnet_compose ps --status running -q edge-tailnet) || return 1
  if [[ -n "$tailnet_ids_output" ]]; then
    mapfile -t tailnet_ids <<< "$tailnet_ids_output"
  fi
  ((${#tailnet_ids[@]} == 1)) || {
    demo_fail 'running tailnet edge proxy is missing or ambiguous'
    return 1
  }
  docker exec "${tailnet_ids[0]}" nginx -c /etc/nginx/tailnet/nginx.conf -t >/dev/null || {
    demo_fail 'tailnet edge nginx configuration failed its syntax check'
    return 1
  }
  docker exec "${tailnet_ids[0]}" nginx -c /etc/nginx/tailnet/nginx.conf -s reload >/dev/null || {
    demo_fail 'tailnet edge nginx graceful reload failed'
    return 1
  }
  demo_persist_tailnet_enabled true
}

demo_current_web_release() {
  local target
  if [[ ! -e "$DEMO_WEB_CURRENT_LINK" && ! -L "$DEMO_WEB_CURRENT_LINK" ]]; then
    printf '\n'
    return 0
  fi
  if [[ ! -L "$DEMO_WEB_CURRENT_LINK" ]]; then
    demo_fail 'current public web release must be a symlink'
    return 1
  fi
  target=$(readlink -- "$DEMO_WEB_CURRENT_LINK") || return 1
  [[ "$target" =~ ^releases/([0-9a-f]{40})-([0-9a-f]{64})$ ]] || {
    demo_fail 'current public web release target is invalid'
    return 1
  }
  [[ -d "$DEMO_WEB_ROOT/$target" && ! -L "$DEMO_WEB_ROOT/$target" ]] || {
    demo_fail 'current public web release directory is missing or unsafe'
    return 1
  }
  printf '%s %s\n' "${BASH_REMATCH[1]}" "${BASH_REMATCH[2]}"
}

demo_verify_web_release_manifest() {
  local directory="$1" source_commit="$2" digest_hex="$3"
  jq -e --arg source "$source_commit" --arg digest "sha256:$digest_hex" '
    type == "object"
    and (keys | sort) == ["artifactDigest", "endpoint", "fingerprint", "mode", "sourceCommit"]
    and .mode == "private"
    and .sourceCommit == $source
    and .artifactDigest == $digest
    and (.endpoint | type == "string" and startswith("wss://"))
    and (.fingerprint | type == "string" and test("^[0-9a-f]{16}$"))
  ' "$directory/mtproto-target.json" >/dev/null || {
    demo_fail 'public web release manifest does not match its release identity'
    return 1
  }
}

demo_reconcile_web_release() {
  local active_web current_web source_commit digest_hex image_ref server target temporary
  active_web=$(demo_active_web_release) || return 1
  current_web=$(demo_current_web_release) || return 1
  if [[ "$active_web" == "$current_web" ]]; then
    printf '%s\n' "$active_web"
    return 0
  fi

  if [[ -n "$current_web" ]]; then
    source_commit=${current_web%% *}
    digest_hex=${current_web#* }
    demo_verify_web_release_manifest "$DEMO_WEB_ROOT/releases/$source_commit-$digest_hex" \
      "$source_commit" "$digest_hex" || return 1
    server=$(demo_active_server) || return 1
    image_ref=$(demo_active_image_ref) || return 1
    demo_write_active_release "$server" "$image_ref" "$source_commit" "sha256:$digest_hex" || return 1
    printf '%s\n' "$current_web"
    return 0
  fi

  if [[ -n "$active_web" ]]; then
    source_commit=${active_web%% *}
    digest_hex=${active_web#* }
    target="releases/$source_commit-$digest_hex"
    demo_verify_web_release_manifest "$DEMO_WEB_ROOT/$target" "$source_commit" "$digest_hex" || return 1
    temporary="$DEMO_WEB_CURRENT_LINK.recover.$$"
    [[ ! -e "$temporary" && ! -L "$temporary" ]] || {
      demo_fail 'temporary web release recovery link already exists'
      return 1
    }
    if ! ln -s -- "$target" "$temporary" || ! mv -Tf -- "$temporary" "$DEMO_WEB_CURRENT_LINK"; then
      rm -f -- "$temporary"
      demo_fail 'current public web release could not be recovered'
      return 1
    fi
    printf '%s\n' "$active_web"
    return 0
  fi

  printf '\n'
}

demo_compose_with_file() {
  local compose_file="$1" image_ref enabled=false
  local -a compose_args=(
    --env-file "$DEMO_ENV_FILE"
    --project-directory "$DEMO_REPO_ROOT"
    --project-name teagram-demo
  )
  if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
    compose_args+=(--file "$DEMO_COMPOSE_FILE")
  elif [[ "$compose_file" != "$DEMO_REPO_ROOT/docker-compose.yml" ]]; then
    compose_args+=(--file "$compose_file")
  else
    compose_args+=(--file "$DEMO_REPO_ROOT/docker-compose.yml")
  fi
  if [[ "$DEMO_DEPLOY_TARGET" != lima ]]; then
    if [[ "${DEMO_FORCE_TAILNET_COMPOSE:-false}" == true ]]; then
      enabled=true
    else
      enabled=$(demo_tailnet_enabled) || return 1
    fi
  fi
  if [[ "$compose_file" == "$DEMO_REPO_ROOT/docker-compose.yml" &&
    "$DEMO_DEPLOY_TARGET" != lima && "$enabled" == true ]]; then
    [[ -f "$DEMO_TAILNET_COMPOSE_FILE" && ! -L "$DEMO_TAILNET_COMPOSE_FILE" ]] || {
      demo_fail 'teagram-dev tailnet Compose overlay is missing or unsafe'
      return 1
    }
    compose_args+=(--file "$DEMO_TAILNET_COMPOSE_FILE")
  fi
  if [[ "$DEMO_DEPLOY_TARGET" != lima ]]; then
    compose_args+=(--profile demo)
  fi
  if [[ -n "${TEAGRAM_COMPOSE_HUB_FALLBACK_FILE:-}" ]]; then
    compose_args+=(--file "$TEAGRAM_COMPOSE_HUB_FALLBACK_FILE")
  fi
  shift
  demo_prepare_runtime_tmp_dirs_for_up "$@" || return 1
  if ! image_ref=$(demo_compose_image_ref); then
    return 1
  fi
  env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
    -u TG_TURNSTILE_SIGNIN_ENABLED \
    -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE \
    -u TEAGRAM_DEMO_EDGE_BIND -u TEAGRAM_DEMO_EDGE_CONFIG_SHA256 \
    -u DEMO_FORCE_TAILNET_COMPOSE \
    "TEAGRAM_DEV_TAILNET_ENABLED=$enabled" \
    "TEAGRAM_DEMO_IMAGE_REF=$image_ref" \
    docker compose "${compose_args[@]}" "$@" </dev/null
}

demo_compose() {
  local arg server='' start_edge=false has_tailnet=false enabled
  local compose_file="$DEMO_REPO_ROOT/docker-compose.yml"
  if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
    compose_file="$DEMO_COMPOSE_FILE"
  fi
  if [[ "${1:-}" == up ]]; then
    for arg in "$@"; do
      case "$arg" in
        teagramd) server="$arg" ;;
        edge) start_edge=true ;;
        edge-tailnet) has_tailnet=true ;;
      esac
    done
    enabled=$(demo_tailnet_enabled) || return 1
    if [[ "$enabled" == true && "$start_edge" == true && "$has_tailnet" != true ]]; then
      set -- "$@" edge-tailnet
    fi
  fi
  if [[ -n "$server" && "$DEMO_DEPLOY_TARGET" != lima ]]; then
    demo_seed_compose stop "$server" || return 1
    demo_seed_compose rm -f "$server" || return 1
  fi
  demo_compose_with_file "$compose_file" "$@"
}

demo_tailnet_compose() {
  DEMO_FORCE_TAILNET_COMPOSE=true \
    demo_compose_with_file "$DEMO_REPO_ROOT/docker-compose.yml" "$@"
}

demo_capture_tailnet_listener_state() {
  local running_ids_output
  local -a running_ids=()
  running_ids_output=$(demo_tailnet_compose ps --status running -q edge-tailnet) || return 1
  if [[ -n "$running_ids_output" ]]; then
    mapfile -t running_ids <<< "$running_ids_output"
  fi
  case "${#running_ids[@]}" in
    0) printf '%s\n' false ;;
    1) printf '%s\n' true ;;
    *)
      demo_fail 'running tailnet edge proxy is missing or ambiguous'
      return 1
      ;;
  esac
}

demo_restore_tailnet_listener_state() {
  case "${1:-}" in
    true|false) ;;
    *)
      demo_fail 'captured tailnet listener state is invalid'
      return 1
      ;;
  esac
  TEAGRAM_DEV_TAILNET_ENABLED="$1" demo_reload_tailnet_edge
}

demo_validation_compose() {
  local image_ref
  demo_prepare_runtime_tmp_dirs_for_up "$@" || return 1
  if ! image_ref=$(demo_compose_image_ref); then
    return 1
  fi
  env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
    -u TG_TURNSTILE_SIGNIN_ENABLED \
    -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE \
    "TEAGRAM_DEMO_IMAGE_REF=$image_ref" \
    TEAGRAM_DEMO_EDGE_BIND=127.0.0.1:18080 \
    docker compose "${DEMO_COMPOSE_ARGS[@]}" "$@" </dev/null
}

demo_compose_input() {
  local image_ref
  demo_prepare_runtime_tmp_dirs_for_up "$@" || return 1
  if ! image_ref=$(demo_compose_image_ref); then
    return 1
  fi
  env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
    -u TG_TURNSTILE_SIGNIN_ENABLED \
    -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE \
    -u TEAGRAM_DEMO_EDGE_BIND \
    "TEAGRAM_DEMO_IMAGE_REF=$image_ref" \
    docker compose "${DEMO_COMPOSE_ARGS[@]}" "$@"
}

demo_bootstrap_compose() {
  local image_ref arg
  local -a mapped_args=()
  for arg in "$@"; do
    case "$arg" in
      teagramd) mapped_args+=(teagramd-bootstrap) ;;
      *) mapped_args+=("$arg") ;;
    esac
  done
  demo_prepare_runtime_tmp_dirs_for_up "$@" || return 1
  if ! image_ref=$(demo_compose_image_ref); then
    return 1
  fi
  env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
    -u TG_TURNSTILE_SIGNIN_ENABLED \
    -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE \
    -u TEAGRAM_DEMO_EDGE_BIND \
    "TEAGRAM_DEMO_IMAGE_REF=$image_ref" \
    docker compose "${DEMO_COMPOSE_ARGS[@]}" --profile bootstrap \
      "${mapped_args[@]}" </dev/null
}

demo_seed_compose() {
  local image_ref arg server=''
  local -a mapped_args=()
  if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
    [[ -n "${DEMO_LIMA_WIPE_SEED_OVERRIDE_FILE:-}" &&
      -f "$DEMO_LIMA_WIPE_SEED_OVERRIDE_FILE" && ! -L "$DEMO_LIMA_WIPE_SEED_OVERRIDE_FILE" ]] || {
      demo_fail 'Lima seed Compose override is missing or unsafe'
      return 1
    }
    for arg in "$@"; do
      case "$arg" in
        teagramd) server=teagramd ;;
      esac
    done
    if [[ "${1:-}" == up && -n "$server" ]]; then
      demo_compose stop "$server" || return 1
      demo_compose rm -f "$server" || return 1
    fi
    demo_prepare_runtime_tmp_dirs_for_up "$@" || return 1
    image_ref=$(demo_compose_image_ref) || return 1
    env -i PATH="$PATH" HOME=/root \
      TEAGRAM_DEMO_SECRETS_DIR="$DEMO_SEED_SECRET_DIR" \
      TEAGRAM_DEMO_IMAGE_REF="$image_ref" \
      docker compose "${DEMO_COMPOSE_ARGS[@]}" --file "$DEMO_LIMA_WIPE_SEED_OVERRIDE_FILE" \
        --profile seed "$@" </dev/null
    return $?
  fi
  for arg in "$@"; do
    case "$arg" in
      teagramd) mapped_args+=(teagramd-seed); server="$arg" ;;
      *) mapped_args+=("$arg") ;;
    esac
  done
  if [[ "${1:-}" == up && -n "$server" ]]; then
    demo_bootstrap_compose stop "$server" || return 1
    demo_bootstrap_compose rm -f "$server" || return 1
  fi
  demo_prepare_runtime_tmp_dirs_for_up "$@" || return 1
  if ! image_ref=$(demo_compose_image_ref); then
    return 1
  fi
  env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
    -u TG_TURNSTILE_SIGNIN_ENABLED \
    -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE \
    -u TEAGRAM_DEMO_EDGE_BIND \
    "TEAGRAM_DEMO_IMAGE_REF=$image_ref" \
    docker compose "${DEMO_COMPOSE_ARGS[@]}" --profile seed \
      "${mapped_args[@]}" </dev/null
}

demo_seed_compose_input() {
  local image_ref arg
  local -a mapped_args=()
  if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
    [[ -n "${DEMO_LIMA_WIPE_SEED_OVERRIDE_FILE:-}" &&
      -f "$DEMO_LIMA_WIPE_SEED_OVERRIDE_FILE" && ! -L "$DEMO_LIMA_WIPE_SEED_OVERRIDE_FILE" ]] || {
      demo_fail 'Lima seed Compose override is missing or unsafe'
      return 1
    }
    demo_prepare_runtime_tmp_dirs_for_up "$@" || return 1
    image_ref=$(demo_compose_image_ref) || return 1
    env -i PATH="$PATH" HOME=/root \
      TEAGRAM_DEMO_SECRETS_DIR="$DEMO_SEED_SECRET_DIR" \
      TEAGRAM_DEMO_IMAGE_REF="$image_ref" \
      docker compose "${DEMO_COMPOSE_ARGS[@]}" --file "$DEMO_LIMA_WIPE_SEED_OVERRIDE_FILE" \
        --profile seed "$@"
    return $?
  fi
  for arg in "$@"; do
    case "$arg" in
      teagramd) mapped_args+=(teagramd-seed) ;;
      *) mapped_args+=("$arg") ;;
    esac
  done
  demo_prepare_runtime_tmp_dirs_for_up "$@" || return 1
  if ! image_ref=$(demo_compose_image_ref); then
    return 1
  fi
  env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
    -u TG_TURNSTILE_SIGNIN_ENABLED \
    -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE \
    -u TEAGRAM_DEMO_EDGE_BIND \
    "TEAGRAM_DEMO_IMAGE_REF=$image_ref" \
    docker compose "${DEMO_COMPOSE_ARGS[@]}" --profile seed \
      "${mapped_args[@]}"
}

demo_check_blob_mount() {
  local rendered_json="$1" blob_path
  blob_path=$(jq -er '.volumes.tgblobs.driver_opts.device' "$rendered_json") ||
    demo_fail 'resolved tgblobs volume has no device path'
  python3 "$DEMO_SCRIPT_DIR/check-blob-mount.py" "$blob_path"
}

demo_render_config() {
  local destination="$1" tailnet_enabled
  tailnet_enabled=$(demo_tailnet_enabled) || return 1
  demo_prepare_client_config_dir
  demo_compose config --format json > "$destination"
  chmod 0600 "$destination"
  jq -e \
    --arg tailnetEnabled "$tailnet_enabled" \
    --arg tailnetOrigin "$DEMO_TAILNET_ORIGIN" '
    (.services.teagramd.ports // [] | length) == 0
    and (.services.teagramd.build == null)
    and ([.services | keys[] | select(. == "haproxy" or . == "turnstile-egress" or startswith("teagramd-next"))] | length) == 0
    and (.services.edge.ports | length) == 1
    and .services.edge.ports[0].host_ip == "127.0.0.1"
    and ((.services.edge.ports[0].target | tostring) == "8080")
    and ((.services | to_entries | map(.value.ports // []) | add | map(.target | tostring) | index("2443")) == null)
    and .services.teagramd.environment.TG_REGISTRATION == "open"
    and .services.teagramd.environment.TG_PUBLIC_REGISTRATION == "open"
    and .services.teagramd.environment.TG_ADVERTISE_DEMO_GUEST_SIGN_UP == "true"
    and .services.teagramd.environment.TG_DEMO_GENERAL_CHAT_ENABLED == "true"
    and (.services.teagramd.environment.TG_TURNSTILE_SIGNIN_ENABLED == "false" or .services.teagramd.environment.TG_TURNSTILE_SIGNIN_ENABLED == "true")
    and .services.teagramd.environment.TG_LOG_LOGIN_CODES == "false"
    and .services.teagramd.environment.TG_LOG_AUTH_KEY_UNBINDS == "true"
    and .services.teagramd.environment.TG_MAX_FILE_BYTES == "16777216"
    and .services.teagramd.environment.TG_MAX_USER_STORAGE_BYTES == "268435456"
    and .services.teagramd.environment.TG_WEBSOCKET_LISTEN_ADDR == ""
    and .services.teagramd.environment.TG_PUBLIC_WEBSOCKET_LISTEN_ADDR == ":2446"
    and .services.teagramd.environment.TG_PUBLIC_WEBSOCKET_ADVERTISE_ADDR == "demo.teagram.io:443"
    and .services.teagramd.environment.TG_PUBLIC_WEBSOCKET_ALLOWED_ORIGINS == ("https://web.teagram.io,https://demo.teagram.io" + (if $tailnetEnabled == "true" then "," + $tailnetOrigin else "" end))
    and .services.teagramd.environment.TG_PUBLIC_WEBSOCKET_BROWSER_ONLY == "true"
    and .services.teagramd.environment.GOMAXPROCS == "1"
    and .services.teagramd.environment.GOMEMLIMIT == "320MiB"
    and (.services.teagramd.mem_limit | tostring) == "469762048"
    and (.services.postgres.mem_limit | tostring) == "335544320"
    and .services.teagramd.environment.TG_CLIENT_ADDR_TRUST == "cf-connecting-ip"
    and .services.teagramd.environment.TG_CLIENT_ADDR_PROXY_CIDRS == ""
    and .services.teagramd.environment.TG_CLIENT_ADDR_CF_PROXY_CIDRS == "198.18.130.2/32,198.18.130.5/32"
    and .services.teagramd.environment.HTTP_PROXY == ""
    and .services.teagramd.environment.HTTPS_PROXY == ""
    and .services.teagramd.environment.NO_PROXY == ""
    and .services.teagramd.environment.TG_TURNSTILE_SITE_KEY != ""
    and .services.teagramd.environment.TG_TURNSTILE_SECRET_KEY_FILE == "/run/secrets/teagram_demo_turnstile"
    and .services.teagramd.environment.TG_TURNSTILE_TEST_MODE == "false"
    and .services.teagramd.environment.TG_TURNSTILE_HOSTNAMES == ("web.teagram.io,demo.teagram.io" + (if $tailnetEnabled == "true" then ",teagram-dev.tailaa4918.ts.net" else "" end))
    and .services.teagramd.environment.TG_TURNSTILE_QA_BYPASS_TOKEN_FILE == "/run/secrets/teagram_demo_turnstile_qa_bypass"
    and (.services.teagramd.networks | keys | sort) == ["backend", "demo_egress"]
    and .services.teagramd.networks.backend.ipv4_address == "198.18.130.253"
    and .services.teagramd.networks.demo_egress.ipv4_address == "198.18.132.2"
    and .networks.backend.internal == true
    and .networks.backend.name == "teagram-demo_backend"
    and .networks.backend.ipam.config[0].subnet == "198.18.130.0/24"
    and .networks.demo_egress.internal == false
    and .networks.demo_egress.enable_ipv6 == false
    and .networks.demo_egress.ipam.config[0].subnet == "198.18.132.0/29"
    and .networks.demo_egress.ipam.config[0].gateway == "198.18.132.1"
    and ([.services | to_entries[] | select(.value.networks.demo_egress != null) | .key] == ["teagramd"])
    and (.services.edge.depends_on.teagramd.condition == "service_started")
    and .services.edge.networks.backend.ipv4_address == "198.18.130.2"
    and any(.services.edge.volumes[]; (.source | endswith("/deploy/teagram-demo/nginx-config")) and .target == "/etc/nginx/demo" and .read_only)
    and any(.services.edge.volumes[]; (.source | endswith("/.state/teagram-demo/tmp/edge")) and .target == "/tmp" and (.read_only // false) == false)
    and (.services.edge.networks | keys | sort) == ["backend", "edge"]
    and (if $tailnetEnabled == "true" then
      .services["edge-tailnet"] != null
      and (.services["edge-tailnet"].ports | length) == 1
      and .services["edge-tailnet"].ports[0].host_ip == "127.0.0.1"
      and ((.services["edge-tailnet"].ports[0].target | tostring) == "8081")
      and ((.services["edge-tailnet"].ports[0].published | tostring) == "8081")
      and .services["edge-tailnet"].networks.backend.ipv4_address == "198.18.130.5"
      and (.services["edge-tailnet"].networks | keys | sort) == ["backend", "teagram-dev-tailnet"]
      and (.networks["teagram-dev-tailnet"].internal // false) == false
      and .networks["teagram-dev-tailnet"].ipam.config[0].gateway == "198.18.134.1"
      and .networks["teagram-dev-tailnet"].ipam.config[0].subnet == "198.18.134.0/24"
      and .networks["teagram-dev-tailnet"].driver_opts["com.docker.network.bridge.enable_ip_masquerade"] == "false"
      and any(.services["edge-tailnet"].volumes[]; (.source | endswith("/deploy/teagram-demo/nginx-tailnet.conf")) and .target == "/etc/nginx/tailnet/nginx.conf" and .read_only)
      else .services["edge-tailnet"] == null end)
    and .secrets.teagram_demo_turnstile.file == "/var/lib/teagram-demo/secrets/turnstile-secret-key"
    and .secrets.teagram_demo_turnstile_qa_bypass.file == "/var/lib/teagram-demo/secrets/turnstile-qa-bypass-token"
    and .volumes.tgblobs.driver == "local"
    and .volumes.tgblobs.driver_opts.type == "none"
    and .volumes.tgblobs.driver_opts.o == "bind"
    and (.volumes.tgblobs.driver_opts.device | startswith("/"))
  ' "$destination" >/dev/null || demo_fail 'resolved Compose render violates the demo exposure or storage contract'
}

demo_reset_seed_owner_marker() {
  if [[ -e "$DEMO_SEED_SECRET_DIR" || -L "$DEMO_SEED_SECRET_DIR" ]]; then
    [[ -d "$DEMO_SEED_SECRET_DIR" && ! -L "$DEMO_SEED_SECRET_DIR" &&
      "$(stat -c '%u:%a' "$DEMO_SEED_SECRET_DIR")" == '0:700' ]] ||
      demo_fail 'seed secret directory has unsafe type or permissions'
  fi
  [[ ! -L "$DEMO_SEED_OWNER_MARKER" ]] || demo_fail 'seed-owner marker must not be a symlink'
  if [[ -e "$DEMO_SEED_OWNER_SESSION_FILE" || -L "$DEMO_SEED_OWNER_SESSION_FILE" ]]; then
    [[ -f "$DEMO_SEED_OWNER_SESSION_FILE" && ! -L "$DEMO_SEED_OWNER_SESSION_FILE" &&
      "$(stat -c '%u:%a' "$DEMO_SEED_OWNER_SESSION_FILE")" == '0:600' ]] ||
      demo_fail 'seed-owner session file has unsafe type or permissions'
    rm -f -- "$DEMO_SEED_OWNER_SESSION_FILE"
  fi
  if [[ -e "$DEMO_SEED_ACCOUNT_DIR/moderation-smoke.session" || -L "$DEMO_SEED_ACCOUNT_DIR/moderation-smoke.session" ]]; then
    [[ -d "$DEMO_SEED_ACCOUNT_DIR" && ! -L "$DEMO_SEED_ACCOUNT_DIR" &&
      -f "$DEMO_SEED_ACCOUNT_DIR/moderation-smoke.session" && ! -L "$DEMO_SEED_ACCOUNT_DIR/moderation-smoke.session" &&
      "$(stat -c '%u:%a' "$DEMO_SEED_ACCOUNT_DIR/moderation-smoke.session")" == '0:600' ]] ||
      demo_fail 'General moderation smoke session has unsafe type or permissions'
    rm -f -- "$DEMO_SEED_ACCOUNT_DIR/moderation-smoke.session"
  fi
  rm -f -- "$DEMO_SEED_OWNER_MARKER"
}

demo_prepare_seed_owner_session() {
  [[ ! -L "$DEMO_SEED_SECRET_DIR" ]] || demo_fail 'seed secret directory must not be a symlink'
  install -d -o root -g root -m 0700 "$DEMO_SEED_SECRET_DIR"
  [[ "$(stat -c '%u:%a' "$DEMO_SEED_SECRET_DIR")" == '0:700' ]] ||
    demo_fail 'seed secret directory must be root-owned mode 0700'
  if [[ -e "$DEMO_SEED_OWNER_SESSION_FILE" || -L "$DEMO_SEED_OWNER_SESSION_FILE" ]]; then
    [[ -f "$DEMO_SEED_OWNER_SESSION_FILE" && ! -L "$DEMO_SEED_OWNER_SESSION_FILE" &&
      "$(stat -c '%u:%a' "$DEMO_SEED_OWNER_SESSION_FILE")" == '0:600' ]] ||
      demo_fail 'seed-owner session file has unsafe type or permissions'
  else
    install -o root -g root -m 0600 /dev/null "$DEMO_SEED_OWNER_SESSION_FILE" ||
      demo_fail 'seed-owner session file could not be created securely'
  fi
}

demo_seed_owner_admin_command() {
  local active_server="$1"
  shift
  demo_seed_compose_input exec -T --user 0:65532 "$active_server" \
    /usr/local/bin/teagramd admin "$@"
}

demo_prepare_seed_owner() {
  local work_dir="$1" temporary marker_temporary session_temporary active_server
  active_server=$(demo_active_server)

  [[ ! -L "$DEMO_SEED_SECRET_DIR" ]] || demo_fail 'seed secret directory must not be a symlink'
  install -d -o root -g root -m 0700 "$DEMO_SEED_SECRET_DIR"
  [[ "$(stat -c '%u:%a' "$DEMO_SEED_SECRET_DIR")" == '0:700' ]] ||
    demo_fail 'seed secret directory must be root-owned mode 0700'

  demo_prepare_seed_owner_session

  if [[ -e "$DEMO_SEED_PASSWORD_FILE" || -L "$DEMO_SEED_PASSWORD_FILE" ]]; then
    [[ -f "$DEMO_SEED_PASSWORD_FILE" && ! -L "$DEMO_SEED_PASSWORD_FILE" &&
      "$(stat -c '%u:%a' "$DEMO_SEED_PASSWORD_FILE")" == '0:600' ]] ||
      demo_fail 'seed-owner password file has unsafe type or permissions'
  fi

  if [[ -e "$DEMO_SEED_OWNER_MARKER" || -L "$DEMO_SEED_OWNER_MARKER" ]]; then
    [[ -f "$DEMO_SEED_OWNER_MARKER" && ! -L "$DEMO_SEED_OWNER_MARKER" &&
      "$(stat -c '%u:%a' "$DEMO_SEED_OWNER_MARKER")" == '0:600' ]] ||
      demo_fail 'seed-owner marker has unsafe type or permissions'
    [[ -f "$DEMO_SEED_PASSWORD_FILE" && ! -L "$DEMO_SEED_PASSWORD_FILE" &&
      "$(stat -c '%u:%a' "$DEMO_SEED_PASSWORD_FILE")" == '0:600' ]] ||
      demo_fail 'seed-owner password file has unsafe type or permissions'
    grep -Eq '^[0-9a-f]{64}$' "$DEMO_SEED_PASSWORD_FILE" ||
      demo_fail 'seed-owner password file has an invalid value'
    return 0
  fi

  session_temporary=$(mktemp "$DEMO_SEED_SECRET_DIR/.seed-owner.session.XXXXXXXX")
  if ! {
    chmod 0600 "$session_temporary" &&
      chown root:root "$session_temporary" &&
      mv -f -- "$session_temporary" "$DEMO_SEED_OWNER_SESSION_FILE"
  }; then
    rm -f -- "$session_temporary"
    demo_fail 'seed-owner session file could not be reset for the new database'
  fi

  temporary=$(mktemp "$DEMO_SEED_SECRET_DIR/seed-owner-password.XXXXXXXX")
  if ! {
    chmod 0600 "$temporary" &&
      chown root:root "$temporary" &&
      openssl rand -hex 32 > "$temporary" &&
      mv -f -- "$temporary" "$DEMO_SEED_PASSWORD_FILE"
  }; then
    rm -f -- "$temporary"
    demo_fail 'could not safely create the seed-owner password file'
  fi
  chmod 0600 "$DEMO_SEED_PASSWORD_FILE"
  chown root:root "$DEMO_SEED_PASSWORD_FILE"
  grep -Eq '^[0-9a-f]{64}$' "$DEMO_SEED_PASSWORD_FILE" ||
    demo_fail 'generated seed-owner password is invalid'

  if ! demo_seed_owner_admin_command "$active_server" create-user \
    --username "$DEMO_SEED_OWNER_USERNAME" \
    < "$DEMO_SEED_PASSWORD_FILE" \
    > "$work_dir/seed-owner-create.stdout" \
    2> "$work_dir/seed-owner-create.stderr"; then
    demo_fail 'could not create the non-admin seed owner and close admin election'
  fi
  [[ ! -s "$work_dir/seed-owner-create.stdout" ]] ||
    demo_fail 'seed-owner creation wrote unexpected stdout'
  grep -Eq "^User created: ${DEMO_SEED_OWNER_USERNAME} \\(user id: [0-9]+\\)$" \
    "$work_dir/seed-owner-create.stderr" ||
    demo_fail 'seed-owner creation confirmation was missing'

  marker_temporary=$(mktemp "$DEMO_SEED_SECRET_DIR/seed-owner-created.XXXXXXXX")
  chmod 0600 "$marker_temporary"
  chown root:root "$marker_temporary"
  printf 'created\n' > "$marker_temporary"
  mv -f -- "$marker_temporary" "$DEMO_SEED_OWNER_MARKER"
}
