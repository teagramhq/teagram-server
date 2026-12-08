#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=deploy/teagram-demo/demo-common.sh
source "$SCRIPT_DIR/demo-common.sh"
# shellcheck source=deploy/teagram-demo/image-retention.sh
source "$SCRIPT_DIR/image-retention.sh"

readonly SHA=${DEPLOY_SHA:-}
readonly IMAGE_DIGEST=${DEPLOY_IMAGE_DIGEST:-}
readonly REQUESTED_IMAGE_REF=${DEPLOY_IMAGE_REF:-}
readonly PREV_SHA=${PREVIOUS_SHA:-}
readonly MODE_HELPER="$DEMO_SCRIPT_DIR/blob-mode/blob-mode-state.py"
readonly ACTIVE_SERVER=teagramd
TS=$(date -u +%Y%m%dT%H%M%SZ)
readonly TS
TMP_DIR=
BACKUP_DIR=
PREV_IMAGE_ID=
PREV_IMAGE_REVISION=
PREV_IMAGE_REF=
PREV_RUNTIME_SERVER=teagramd
CANDIDATE_IMAGE_REF=
CANDIDATE_IMAGE_ID=
CANDIDATE_IMAGE_REVISION=
POSTGRES_ID_BEFORE_ROLLOUT=
DB_DUMP=
RESTORE_DB=
RESTORE_DB_CREATED=0
BACKUP_GENERATION=
BACKUP_READY=0
ROLLOUT_STARTED=0
CUTOVER_COMMITTED=0
ROLLBACK_CONFIRMED=0
POST_CUTOVER_RETENTION_FAILED=0
CLIENT_CONFIG_UPDATED=0
PREV_TAILNET_ENABLED=false
PREV_WEB_RELEASE=
DEMO_ENV_BACKUP=
UNTRUSTED_PROBE_CONTAINER=

demo_check_edge_config() {
  local target_render=$1 edge_image edge_platform
  edge_image=$(jq -er '.services.edge.image | select(type == "string" and length > 0)' "$target_render") || return 1
  edge_platform=$(jq -er '.services.edge.platform | select(type == "string" and length > 0)' "$target_render") || return 1
  docker run --rm --network none --platform "$edge_platform" \
    --read-only --user 101:101 --cap-drop ALL --security-opt no-new-privileges \
    --tmpfs /tmp:rw,noexec,nosuid,size=16m,mode=1777 \
    --mount "type=bind,source=$DEMO_SCRIPT_DIR/nginx-config,target=/etc/nginx/demo,readonly" \
    --entrypoint nginx "$edge_image" -c /etc/nginx/demo/nginx.conf -t
}

demo_resolve_candidate_image() {
  if [[ -n "$REQUESTED_IMAGE_REF" ]]; then
    [[ "$PREV_SHA" == "$SHA" ]] || {
      demo_fail 'DEPLOY_IMAGE_REF is only allowed for a same-revision configuration rollout'
      return 1
    }
    demo_valid_rollback_image_ref "$REQUESTED_IMAGE_REF" || {
      demo_fail 'DEPLOY_IMAGE_REF is not a pinned demo image reference'
      return 1
    }
    [[ "$REQUESTED_IMAGE_REF" == "$PREV_IMAGE_REF" ]] || {
      demo_fail 'DEPLOY_IMAGE_REF does not match the active release reference'
      return 1
    }
    [[ "${REQUESTED_IMAGE_REF##*@}" == "$IMAGE_DIGEST" ]] || {
      demo_fail 'DEPLOY_IMAGE_REF digest does not match DEPLOY_IMAGE_DIGEST'
      return 1
    }
    CANDIDATE_IMAGE_REF=$REQUESTED_IMAGE_REF
  else
    CANDIDATE_IMAGE_REF=$(demo_pull_image_by_sha "$SHA" "$IMAGE_DIGEST") || return 1
  fi

  CANDIDATE_IMAGE_ID=$(docker image inspect --format '{{.Id}}' "$CANDIDATE_IMAGE_REF") || {
    demo_fail 'candidate demo image ID could not be inspected'
    return 1
  }
  [[ "$CANDIDATE_IMAGE_ID" =~ ^sha256:[0-9a-f]{64}$ ]] || {
    demo_fail 'candidate demo image ID is invalid'
    return 1
  }

  if [[ -n "$REQUESTED_IMAGE_REF" ]]; then
    [[ "$CANDIDATE_IMAGE_ID" == "$PREV_IMAGE_ID" ]] || {
      demo_fail 'cached configuration rollout image does not match the running image ID'
      return 1
    }
    CANDIDATE_IMAGE_REVISION=$(docker image inspect \
      --format '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$CANDIDATE_IMAGE_ID") || {
      demo_fail 'cached configuration rollout image revision could not be inspected'
      return 1
    }
    [[ "$CANDIDATE_IMAGE_REVISION" == "$SHA" ]] || {
      demo_fail 'cached configuration rollout image revision differs from the requested SHA'
      return 1
    }
  fi
}

demo_capture_env_for_rollback() {
  [[ -f "$DEMO_ENV_FILE" && ! -L "$DEMO_ENV_FILE" ]] || {
    demo_fail 'demo environment is unavailable for rollback snapshot'
    return 1
  }
  [[ "$(stat -c '%u:%a' "$DEMO_ENV_FILE")" == '0:600' ]] || {
    demo_fail 'demo environment must be root-owned mode 0600 before rollout'
    return 1
  }
  local backup
  backup=$(mktemp "$DEMO_ENV_FILE.rollback.XXXXXXXX") || {
    demo_fail 'demo environment rollback snapshot could not be created'
    return 1
  }
  if ! cp -- "$DEMO_ENV_FILE" "$backup" || ! chown root:root "$backup" || ! chmod 0600 "$backup"; then
    rm -f -- "$backup"
    demo_fail 'demo environment rollback snapshot could not be secured'
    return 1
  fi
  DEMO_ENV_BACKUP=$backup
}

demo_restore_env_after_rollback() {
  [[ -n "$DEMO_ENV_BACKUP" ]] || return 0
  [[ -f "$DEMO_ENV_BACKUP" && ! -L "$DEMO_ENV_BACKUP" &&
    "$(stat -c '%u:%a' "$DEMO_ENV_BACKUP")" == '0:600' ]] || {
    demo_fail 'demo environment rollback snapshot is unavailable or insecure'
    return 1
  }
  mv -f -- "$DEMO_ENV_BACKUP" "$DEMO_ENV_FILE" || {
    demo_fail 'demo environment could not be restored after rollout failure'
    return 1
  }
  DEMO_ENV_BACKUP=
}

demo_run_migrations_preserving_postgres() {
  local description="$1" postgres_id postgres_running postgres_health
  local -a postgres_ids=() postgres_ids_after=()

  mapfile -t postgres_ids < <(demo_compose ps --status running -q postgres)
  ((${#postgres_ids[@]} == 1)) || {
    demo_fail 'running demo database is missing or ambiguous before migrations'
    return 1
  }
  postgres_id=${postgres_ids[0]}
  if ! postgres_running=$(docker inspect --format '{{.State.Running}}' "$postgres_id") ||
    [[ "$postgres_running" != true ]]; then
    demo_fail 'demo database is not running before migrations'
    return 1
  fi
  if ! postgres_health=$(docker inspect --format '{{.State.Health.Status}}' "$postgres_id") ||
    [[ "$postgres_health" != healthy ]]; then
    demo_fail 'demo database is not healthy before migrations'
    return 1
  fi
  POSTGRES_ID_BEFORE_ROLLOUT=$postgres_id

  demo_compose rm -sf migrate >/dev/null
  demo_compose up -d --no-deps migrate
  demo_wait_migration demo_compose "$description"

  mapfile -t postgres_ids_after < <(demo_compose ps --status running -q postgres)
  ((${#postgres_ids_after[@]} == 1)) && [[ "${postgres_ids_after[0]}" == "$postgres_id" ]] || {
    demo_fail 'demo database container changed while migrations were running'
    return 1
  }
  if ! postgres_running=$(docker inspect --format '{{.State.Running}}' "$postgres_id") ||
    [[ "$postgres_running" != true ]]; then
    demo_fail 'demo database stopped while migrations were running'
    return 1
  fi
}

demo_require_postgres_container_unchanged() {
  local expected_id="$1" phase="$2" postgres_id postgres_running
  local -a postgres_ids=()

  [[ -n "$expected_id" ]] || {
    demo_fail 'expected demo database container ID is missing'
    return 1
  }
  mapfile -t postgres_ids < <(demo_compose ps --status running -q postgres)
  (("${#postgres_ids[@]}" == 1)) && [[ "${postgres_ids[0]}" == "$expected_id" ]] || {
    demo_fail "demo database container changed during $phase"
    return 1
  }
  postgres_id=${postgres_ids[0]}
  if ! postgres_running=$(docker inspect --format '{{.State.Running}}' "$postgres_id") ||
    [[ "$postgres_running" != true ]]; then
    demo_fail "demo database stopped during $phase"
    return 1
  fi
}

demo_remove_retired_runtime_containers() {
  local compose_render="$1" container_id service running timeout
  local -a container_ids=()

  [[ -s "$compose_render" ]] || {
    demo_fail 'resolved demo Compose configuration is missing before runtime cleanup'
    return 1
  }
  mapfile -t container_ids < <(docker ps -aq --filter label=com.docker.compose.project=teagram-demo)
  for container_id in "${container_ids[@]}"; do
    service=$(docker inspect --format '{{index .Config.Labels "com.docker.compose.service"}}' "$container_id") || {
      demo_fail 'demo container service label could not be inspected before runtime cleanup'
      return 1
    }
    if [[ "$service" != teagramd ]] && jq -e --arg service "$service" '.services | has($service)' \
      "$compose_render" >/dev/null; then
      continue
    fi
    running=$(docker inspect --format '{{.State.Running}}' "$container_id") || {
      demo_fail 'demo container state could not be inspected before runtime cleanup'
      return 1
    }
    if [[ "$running" == true ]]; then
      timeout=30
      [[ "$service" != teagramd ]] || timeout=120
      docker stop --time "$timeout" "$container_id" >/dev/null || {
        demo_fail 'retired demo container could not be stopped before server replacement'
        return 1
      }
    fi
    docker rm "$container_id" >/dev/null || {
      demo_fail 'retired demo container could not be removed before server replacement'
      return 1
    }
  done
}

demo_cleanup() {
  local rc=$? rollback_rc=0 seed_ids_output
  local -a ingress_ids=() server_ids=()
  trap - EXIT
  if [[ -n "$UNTRUSTED_PROBE_CONTAINER" ]]; then
    docker rm -f "$UNTRUSTED_PROBE_CONTAINER" >/dev/null 2>&1 || true
    UNTRUSTED_PROBE_CONTAINER=
  fi
  if (( rc != 0 && CUTOVER_COMMITTED == 0 )); then
    demo_restore_env_after_rollback || rc=1
  fi
  if (( rc != 0 && ROLLOUT_STARTED == 1 && BACKUP_READY == 1 )); then
    if [[ -z "$PREV_IMAGE_REF" || -z "$PREV_IMAGE_ID" ]]; then
      rollback_rc=1
    else
      printf 'demo rollout failed; restoring previous image=%s with direct egress and Cloudflare address trust\n' \
        "$PREV_IMAGE_REF" >&2
      export TEAGRAM_DEMO_IMAGE_REF="$PREV_IMAGE_REF"
      seed_ids_output=$(demo_seed_compose ps --all -q teagramd) || rollback_rc=1
      if [[ -n "$seed_ids_output" ]]; then
        demo_seed_compose stop teagramd || rollback_rc=1
        demo_seed_compose rm -f teagramd || rollback_rc=1
        seed_ids_output=$(demo_seed_compose ps --all -q teagramd) || rollback_rc=1
        [[ -z "$seed_ids_output" ]] || rollback_rc=1
      fi
      mapfile -t ingress_ids < <(docker ps -q \
        --filter label=com.docker.compose.project=teagram-demo \
        --filter label=com.docker.compose.service=edge)
      for container_id in "${ingress_ids[@]}"; do
        docker stop --time 30 "$container_id" >/dev/null || rollback_rc=1
      done
      mapfile -t ingress_ids < <(docker ps -q \
        --filter label=com.docker.compose.project=teagram-demo \
        --filter label=com.docker.compose.service=edge-tailnet)
      for container_id in "${ingress_ids[@]}"; do
        docker stop --time 30 "$container_id" >/dev/null || rollback_rc=1
      done
      mapfile -t server_ids < <(docker ps -q \
        --filter label=com.docker.compose.project=teagram-demo \
        --filter label=com.docker.compose.service=teagramd)
      for container_id in "${server_ids[@]}"; do
        docker stop --time 120 "$container_id" >/dev/null || rollback_rc=1
      done
      if (( CLIENT_CONFIG_UPDATED == 1 )); then
        cp -- "$BACKUP_DIR/client.json" "$DEMO_CLIENT_CONFIG.next" || rollback_rc=1
        chown root:root "$DEMO_CLIENT_CONFIG.next" || rollback_rc=1
        chmod 0644 "$DEMO_CLIENT_CONFIG.next" || rollback_rc=1
        mv -f -- "$DEMO_CLIENT_CONFIG.next" "$DEMO_CLIENT_CONFIG" || rollback_rc=1
        demo_prepare_tailnet_client_config || rollback_rc=1
      fi
      if (( rollback_rc == 0 )); then
        TEAGRAM_DEV_TAILNET_ENABLED="$PREV_TAILNET_ENABLED" \
          demo_compose up -d --pull never --remove-orphans --force-recreate --wait --wait-timeout 120 teagramd || rollback_rc=1
        TEAGRAM_DEMO_IMAGE_REF="$CANDIDATE_IMAGE_REF" \
          "$SCRIPT_DIR/seed-demo.sh" --verify-seed --endpoint teagramd:2443 || rollback_rc=1
        TEAGRAM_DEMO_IMAGE_REF="$CANDIDATE_IMAGE_REF" \
          "$SCRIPT_DIR/seed-demo.sh" --verify-turnstile --endpoint teagramd:2443 || rollback_rc=1
        TAILNET_SMOKE_ARGS=()
        if [[ "$PREV_TAILNET_ENABLED" == true ]]; then TAILNET_SMOKE_ARGS+=(--tailnet-port 8081); fi
        if (( rollback_rc == 0 )); then
          TEAGRAM_DEV_TAILNET_ENABLED="$PREV_TAILNET_ENABLED" \
            demo_compose up -d --no-deps --remove-orphans --force-recreate --wait --wait-timeout 120 edge || rollback_rc=1
        fi
        if (( rollback_rc == 0 )); then
          if [[ -n "$PREV_WEB_RELEASE" ]]; then
            python3 "$SCRIPT_DIR/smoke.py" \
              --web-source-commit "${PREV_WEB_RELEASE%% *}" \
              --web-artifact-digest "sha256:${PREV_WEB_RELEASE#* }" \
              "${TAILNET_SMOKE_ARGS[@]}" "$DEMO_CLIENT_CONFIG" || rollback_rc=1
          else
            python3 "$SCRIPT_DIR/smoke.py" --bootstrap "${TAILNET_SMOKE_ARGS[@]}" "$DEMO_CLIENT_CONFIG" || rollback_rc=1
          fi
        fi
      fi
      if (( rollback_rc == 0 )); then
        if [[ -n "$PREV_WEB_RELEASE" ]]; then
          demo_write_active_release "$ACTIVE_SERVER" "$PREV_IMAGE_REF" \
            "${PREV_WEB_RELEASE%% *}" "sha256:${PREV_WEB_RELEASE#* }" || rollback_rc=1
        else
          demo_write_active_release "$ACTIVE_SERVER" "$PREV_IMAGE_REF" || rollback_rc=1
        fi
      fi
      if (( rollback_rc == 0 )); then
        ROLLBACK_CONFIRMED=1
        printf 'demo rollback=verified image=%s serving=true database_backup=%s\n' \
          "$PREV_IMAGE_REF" "$BACKUP_DIR" >&2
      else
        printf 'demo rollback=failed previous_image=%s backup=%s; inspect the stopped demo before retrying\n' \
          "$PREV_IMAGE_REF" "$BACKUP_DIR" >&2
        rc=1
      fi
    fi
  fi
  if (( rc != 0 && POST_CUTOVER_RETENTION_FAILED == 0 )) && [[ -n "${DEMO_IMAGE_HISTORY_FILE:-}" &&
    -f "$DEMO_IMAGE_HISTORY_FILE" && ! -L "$DEMO_IMAGE_HISTORY_FILE" ]]; then
    local -a retained_ids=()
    [[ -n "${PREV_IMAGE_ID:-}" ]] && retained_ids+=("$PREV_IMAGE_ID")
    if (( ROLLBACK_CONFIRMED == 0 )) && [[ -n "${CANDIDATE_IMAGE_ID:-}" ]]; then
      retained_ids+=("$CANDIDATE_IMAGE_ID")
    fi
    if ((${#retained_ids[@]} > 0)); then demo_prune_images "${retained_ids[@]}" || rc=1; fi
  fi
  if [[ -n "$RESTORE_DB" && "$RESTORE_DB_CREATED" == 1 ]]; then
    demo_compose exec -T postgres dropdb -U postgres --if-exists "$RESTORE_DB" </dev/null ||
      printf 'could not remove isolated restore database %s\n' "$RESTORE_DB" >&2
  fi
  [[ -z "$TMP_DIR" || ! -d "$TMP_DIR" ]] || rm -rf -- "$TMP_DIR"
  if [[ -n "$DEMO_ENV_BACKUP" ]]; then
    if (( rc == 0 || CUTOVER_COMMITTED == 1 || ROLLBACK_CONFIRMED == 1 )); then
      rm -f -- "$DEMO_ENV_BACKUP"
    else
      printf 'demo environment rollback snapshot retained at %s\n' "$DEMO_ENV_BACKUP" >&2
    fi
  fi
  if (( rc == 0 && CUTOVER_COMMITTED == 1 && POST_CUTOVER_RETENTION_FAILED == 1 )); then
    printf 'demo deployment remains verified at revision=%s; image retention failed\n' "$SHA" >&2
  elif (( rc != 0 && ROLLBACK_CONFIRMED == 1 )); then
    printf 'demo rollback verified; preserving checkout revision=%s for the active edge config\n' "$SHA" >&2
    rc=75
  elif (( rc != 0 && CUTOVER_COMMITTED == 1 )); then
    rc=75
  fi
  exit "$rc"
}
trap demo_cleanup EXIT

demo_backup_database() {
  DB_DUMP="$BACKUP_DIR/postgres.dump"
  demo_compose exec -T postgres pg_dump -U postgres -Fc teagram </dev/null > "$DB_DUMP"
  chown root:root "$DB_DUMP"
  chmod 0600 "$DB_DUMP"
  [[ -s "$DB_DUMP" ]] || demo_fail 'database backup is empty'
  demo_compose_input exec -T postgres pg_restore --list < "$DB_DUMP" > "$TMP_DIR/restore.list"
  grep -q 'TABLE DATA' "$TMP_DIR/restore.list" || demo_fail 'database backup failed its restore-list check'
  RESTORE_DB="teagram_restore_${SHA:0:12}"
  RESTORE_DB_EXISTS=$(demo_compose exec -T postgres psql -U postgres -Atqc \
    "SELECT 1 FROM pg_database WHERE datname = '$RESTORE_DB'" </dev/null)
  [[ -z "$RESTORE_DB_EXISTS" ]] || demo_fail 'isolated restore database name is already in use'
  demo_compose exec -T postgres createdb -U postgres "$RESTORE_DB" </dev/null
  RESTORE_DB_CREATED=1
  demo_compose_input exec -T postgres pg_restore -U postgres --no-owner --no-privileges --exit-on-error \
    -d "$RESTORE_DB" < "$DB_DUMP"
  BACKUP_HAS_GENERATION=$(demo_compose exec -T postgres psql -U postgres -d "$RESTORE_DB" -Atqc \
    "SELECT to_regclass('public.demo_wipe_generation') IS NOT NULL" </dev/null)
  [[ "$BACKUP_HAS_GENERATION" == t || "$BACKUP_HAS_GENERATION" == f ]] ||
    demo_fail 'could not inspect the database backup for its wipe generation'
  if [[ "$BACKUP_HAS_GENERATION" == t ]]; then
    BACKUP_GENERATION=$(demo_compose exec -T postgres psql -U postgres -d "$RESTORE_DB" -Atqc \
      'SELECT generation FROM demo_wipe_generation WHERE singleton = 1' </dev/null)
    [[ "$BACKUP_GENERATION" =~ ^[0-9a-f]{64}$ ]] || demo_fail 'database backup has an invalid or missing wipe generation'
  fi
  demo_compose exec -T postgres dropdb -U postgres "$RESTORE_DB" </dev/null
  RESTORE_DB_CREATED=0
  sha256sum "$DB_DUMP" > "$BACKUP_DIR/postgres.dump.sha256"
  chown root:root "$BACKUP_DIR/postgres.dump.sha256"
  chmod 0600 "$BACKUP_DIR/postgres.dump.sha256"
  BACKUP_READY=1
}

demo_require_root
[[ "$SHA" =~ ^[0-9a-f]{40}$ ]] || demo_fail 'DEPLOY_SHA must be a full 40-hex commit SHA'
[[ "$IMAGE_DIGEST" =~ ^sha256:[0-9a-f]{64}$ ]] || demo_fail 'DEPLOY_IMAGE_DIGEST must be a trusted sha256 digest'
[[ "$PREV_SHA" =~ ^[0-9a-f]{40}$ ]] || demo_fail 'PREVIOUS_SHA must be a full 40-hex commit SHA'
LOCK_PATH="$DEMO_REPO_ROOT/.state/deploy.lock"
if [[ "${DEMO_DEPLOY_LOCK_HELD:-0}" != 1 ]]; then
  mkdir -p "$(dirname "$LOCK_PATH")"
  exec 9> "$LOCK_PATH"
  flock -x 9
fi
demo_require_no_pending_postgres_config_transition
demo_prepare_edge_config_permissions
demo_capture_env_for_rollback
demo_require_env
[[ "$(git -C "$DEMO_REPO_ROOT" rev-parse HEAD)" == "$SHA" ]] || demo_fail 'checkout is not the requested deployment SHA'
git -C "$DEMO_REPO_ROOT" fetch -q origin +refs/heads/main:refs/remotes/origin/main
git -C "$DEMO_REPO_ROOT" merge-base --is-ancestor "$SHA" origin/main || demo_fail 'deployment SHA is no longer on origin/main'
git -C "$DEMO_REPO_ROOT" diff --quiet HEAD -- || demo_fail 'checkout has tracked changes'

mkdir -p "$DEMO_STATE_DIR/backups" "$DEMO_STATE_DIR/reports"
chown root:root "$DEMO_STATE_DIR" "$DEMO_STATE_DIR/backups" "$DEMO_STATE_DIR/reports"
chmod 0755 "$DEMO_STATE_DIR"
chmod 0700 "$DEMO_STATE_DIR/backups" "$DEMO_STATE_DIR/reports"
TMP_DIR=$(mktemp -d "$DEMO_STATE_DIR/deploy.XXXXXXXX")
chmod 0700 "$TMP_DIR"
BACKUP_DIR="$DEMO_STATE_DIR/backups/deploy-${SHA:0:12}-$TS"
mkdir -m 0700 -- "$BACKUP_DIR"
chown root:root "$BACKUP_DIR"

TARGET_RENDER="$TMP_DIR/target-render.json"
TARGET_INVENTORY="$TMP_DIR/target-inventory.json"
demo_render_config "$TARGET_RENDER"
demo_check_blob_mount "$TARGET_RENDER"
demo_check_edge_config "$TARGET_RENDER" ||
  demo_fail 'public edge configuration failed its syntax check'
if [[ "$DEMO_DEPLOY_TARGET" != lima ]]; then
  "$SCRIPT_DIR/ops/install-demo-egress-input-firewall.sh" apply
fi

PREV_TAILNET_ENABLED=$(demo_capture_tailnet_listener_state) ||
  demo_fail 'tailnet listener state could not be captured before deployment'
PREV_WEB_RELEASE=$(demo_reconcile_web_release)
mapfile -t POSTGRES_IDS < <(demo_compose ps --status running -q postgres)
((${#POSTGRES_IDS[@]} == 1)) || demo_fail 'running demo database is missing or ambiguous'
POSTGRES_ID_BEFORE_ROLLOUT=${POSTGRES_IDS[0]}
POSTGRES_RUNNING=$(docker inspect --format '{{.State.Running}}' "$POSTGRES_ID_BEFORE_ROLLOUT")
POSTGRES_HEALTH=$(docker inspect --format '{{.State.Health.Status}}' "$POSTGRES_ID_BEFORE_ROLLOUT")
[[ "$POSTGRES_RUNNING" == true && "$POSTGRES_HEALTH" == healthy ]] ||
  demo_fail 'demo database is not healthy before deployment'

if [[ -f "$DEMO_ACTIVE_RELEASE_FILE" && ! -L "$DEMO_ACTIVE_RELEASE_FILE" ]]; then
  PREV_RUNTIME_SERVER=$(jq -er '.server | select(type == "string")' "$DEMO_ACTIVE_RELEASE_FILE") ||
    demo_fail 'active release server record is invalid'
  [[ "$PREV_RUNTIME_SERVER" =~ ^teagramd([a-z-]+)?$ ]] ||
    demo_fail 'active release points to an unsupported demo service'
fi
mapfile -t SERVER_IDS < <(docker ps -q \
  --filter label=com.docker.compose.project=teagram-demo \
  --filter label=com.docker.compose.service="$PREV_RUNTIME_SERVER")
((${#SERVER_IDS[@]} == 1)) || demo_fail 'previous demo server is missing or ambiguous'
mapfile -t EDGE_IDS < <(docker ps -q \
  --filter label=com.docker.compose.project=teagram-demo \
  --filter label=com.docker.compose.service=edge)
((${#EDGE_IDS[@]} == 1)) || demo_fail 'public edge is missing or ambiguous'
PREV_IMAGE_ID=$(docker inspect --format '{{.Image}}' "${SERVER_IDS[0]}")
[[ "$PREV_IMAGE_ID" =~ ^sha256:[0-9a-f]{64}$ ]] || demo_fail 'running demo image ID is invalid'
PREV_IMAGE_REVISION=$(docker image inspect --format '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$PREV_IMAGE_ID")
[[ "$PREV_IMAGE_REVISION" =~ ^[0-9a-f]{40}$ ]] || demo_fail 'running demo image revision label is invalid'
PREV_IMAGE_REF=$(demo_active_image_ref)
PREV_IMAGE_REF_ID=$(docker image inspect --format '{{.Id}}' "$PREV_IMAGE_REF")
[[ "$PREV_IMAGE_REF_ID" == "$PREV_IMAGE_ID" ]] ||
  demo_fail 'active release image does not match the running server container'
demo_initialize_image_history "$PREV_IMAGE_REVISION" "$PREV_IMAGE_ID" "$PREV_IMAGE_REF"
demo_resolve_candidate_image

TARGET_POSTGRES_HASH=$(demo_compose config --hash postgres | awk '$1 == "postgres" {print $2}')
LIVE_POSTGRES_HASH=$(docker inspect --format '{{index .Config.Labels "com.docker.compose.config-hash"}}' "$POSTGRES_ID_BEFORE_ROLLOUT")
demo_require_postgres_configuration_current \
  "$TARGET_RENDER" "$TARGET_POSTGRES_HASH" "$LIVE_POSTGRES_HASH" "$PREV_SHA"
demo_compose config --format json | python3 "$MODE_HELPER" compose --checkout "$DEMO_REPO_ROOT" > "$TARGET_INVENTORY"

printf '%s\n' "$PREV_IMAGE_ID" > "$BACKUP_DIR/previous-image-id.txt"
printf '%s\n' "$PREV_RUNTIME_SERVER" > "$BACKUP_DIR/previous-service.txt"
printf '%s\n' "$PREV_IMAGE_REF" > "$BACKUP_DIR/previous-image-ref.txt"
cp -- "$DEMO_CLIENT_CONFIG" "$BACKUP_DIR/client.json"
printf '%s\n' "${PREV_WEB_RELEASE:-none}" > "$BACKUP_DIR/previous-web-release.txt"
chown root:root "$BACKUP_DIR/previous-image-id.txt" "$BACKUP_DIR/previous-service.txt" \
  "$BACKUP_DIR/previous-image-ref.txt" "$BACKUP_DIR/client.json" "$BACKUP_DIR/previous-web-release.txt"
chmod 0600 "$BACKUP_DIR/previous-image-id.txt" "$BACKUP_DIR/previous-service.txt" \
  "$BACKUP_DIR/previous-image-ref.txt" "$BACKUP_DIR/client.json" "$BACKUP_DIR/previous-web-release.txt"

# Take and verify the database snapshot before applying migrations or stopping ingress.
demo_backup_database
export TEAGRAM_DEMO_IMAGE_REF="$CANDIDATE_IMAGE_REF"
demo_compose run --rm --no-deps -e TG_ADVERTISE_DEMO_GUEST_SIGN_UP=false \
  teagramd-maintenance client-config > "$TMP_DIR/client-before-migration.json"
jq -e '
  .version == 1
  and .mtproto.endpoint == "demo.teagram.io:443"
  and (.mtproto.rsa_spki | type == "string" and length > 0)
  and .websocket.endpoint == "wss://demo.teagram.io/apiws"
  and .demo == null
' "$TMP_DIR/client-before-migration.json" >/dev/null || demo_fail 'candidate pre-migration client config is invalid'
OLD_SPKI=$(jq -er '.mtproto.rsa_spki' "$BACKUP_DIR/client.json")
CANDIDATE_SPKI=$(jq -er '.mtproto.rsa_spki' "$TMP_DIR/client-before-migration.json")
[[ "$CANDIDATE_SPKI" == "$OLD_SPKI" ]] || demo_fail 'candidate changed the persistent RSA identity'

demo_run_migrations_preserving_postgres 'deployment migrations'
demo_compose run --rm --no-deps teagramd-maintenance client-config > "$TMP_DIR/client.json"
jq -e '
  .version == 1
  and .mtproto.endpoint == "demo.teagram.io:443"
  and (.mtproto.rsa_spki | type == "string" and length > 0)
  and .websocket.endpoint == "wss://demo.teagram.io/apiws"
  and .demo.guest_sign_up == true
  and (.demo.wipe_generation | type == "string" and test("^[0-9a-f]{64}$"))
' "$TMP_DIR/client.json" >/dev/null || demo_fail 'client-config lacks the approved demo WebSocket or wipe generation binding'
NEW_SPKI=$(jq -er '.mtproto.rsa_spki' "$TMP_DIR/client.json")
[[ "$NEW_SPKI" == "$OLD_SPKI" ]] || demo_fail 'deployment changed the persistent RSA identity'
NEW_GENERATION=$(jq -er '.demo.wipe_generation' "$TMP_DIR/client.json")
if jq -e '(.demo | type == "object") and (.demo | has("wipe_generation"))' "$BACKUP_DIR/client.json" >/dev/null; then
  OLD_GENERATION=$(jq -er '.demo.wipe_generation | select(type == "string" and test("^[0-9a-f]{64}$"))' "$BACKUP_DIR/client.json")
  [[ "$OLD_GENERATION" == "$BACKUP_GENERATION" ]] || demo_fail 'published client generation differs from the database backup'
fi
if [[ -n "$BACKUP_GENERATION" ]]; then
  [[ "$NEW_GENERATION" == "$BACKUP_GENERATION" ]] || demo_fail 'deployment changed the stored wipe generation'
fi

# The single public server is stopped before replacing its image. A failed
# direct MTProto or public-edge health check restores the recorded image.
ROLLOUT_STARTED=1
for service in edge edge-tailnet; do
  mapfile -t service_ids < <(docker ps -q \
    --filter label=com.docker.compose.project=teagram-demo \
    --filter label=com.docker.compose.service="$service")
  for container_id in "${service_ids[@]}"; do docker stop --time 30 "$container_id" >/dev/null; done
done
docker stop --time 120 "${SERVER_IDS[0]}" >/dev/null || demo_fail 'previous demo server could not be stopped'
docker rm "${SERVER_IDS[0]}" >/dev/null || demo_fail 'previous demo server container could not be removed'
demo_remove_retired_runtime_containers "$TARGET_RENDER"

demo_seed_compose up -d --no-deps teagramd
mapfile -t SEED_SERVER_IDS < <(docker ps -q \
  --filter label=com.docker.compose.project=teagram-demo \
  --filter label=com.docker.compose.service=teagramd-seed)
((${#SEED_SERVER_IDS[@]} == 1)) || demo_fail 'candidate seed server is missing or ambiguous'
SEED_IMAGE_ID=$(docker inspect --format '{{.Image}}' "${SEED_SERVER_IDS[0]}")
[[ "$SEED_IMAGE_ID" == "$CANDIDATE_IMAGE_ID" ]] || demo_fail 'seed server did not start the candidate image'
"$SCRIPT_DIR/seed-demo.sh" --seed --endpoint teagramd:2443
"$SCRIPT_DIR/seed-demo.sh" --verify-seed --endpoint teagramd:2443
demo_seed_compose stop teagramd
demo_seed_compose rm -f teagramd

demo_compose up -d --remove-orphans --force-recreate --wait --wait-timeout 120 teagramd
demo_require_postgres_container_unchanged "$POSTGRES_ID_BEFORE_ROLLOUT" candidate
mapfile -t CANDIDATE_SERVER_IDS < <(demo_compose ps --status running -q teagramd)
((${#CANDIDATE_SERVER_IDS[@]} == 1)) || demo_fail 'candidate public server is missing or ambiguous'
LIVE_CANDIDATE_IMAGE_ID=$(docker inspect --format '{{.Image}}' "${CANDIDATE_SERVER_IDS[0]}")
[[ "$LIVE_CANDIDATE_IMAGE_ID" == "$CANDIDATE_IMAGE_ID" ]] || demo_fail 'public server did not start the candidate image'
LIVE_CANDIDATE_REVISION=$(docker image inspect --format '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$LIVE_CANDIDATE_IMAGE_ID")
[[ "$LIVE_CANDIDATE_REVISION" == "$SHA" ]] || demo_fail 'public server revision does not match the requested SHA'
"$SCRIPT_DIR/seed-demo.sh" --verify-seed --endpoint teagramd:2443
"$SCRIPT_DIR/seed-demo.sh" --verify-turnstile --endpoint teagramd:2443

if [[ "$DEMO_DEPLOY_TARGET" != lima ]]; then
  BACKEND_NETWORK=$(jq -er '.networks.backend.name' "$TARGET_RENDER") ||
    demo_fail 'resolved demo backend network name is unavailable'
  EDGE_IMAGE=$(jq -er '.services.edge.image' "$TARGET_RENDER") ||
    demo_fail 'resolved edge image is unavailable for the untrusted-peer probe'
  UNTRUSTED_PROBE_CONTAINER="teagram-untrusted-peer-${SHA:0:12}-${BASHPID}"
  docker run --rm --detach --name "$UNTRUSTED_PROBE_CONTAINER" \
    --network "$BACKEND_NETWORK" --ip 198.18.130.4 \
    --read-only --user 65532:65532 --cap-drop ALL \
    --security-opt no-new-privileges --entrypoint /bin/sh "$EDGE_IMAGE" \
    -c 'sleep 3600' >/dev/null || demo_fail 'untrusted backend probe container could not start'
  UNTRUSTED_PROBE_PID=$(docker inspect --format '{{.State.Pid}}' "$UNTRUSTED_PROBE_CONTAINER") ||
    demo_fail 'untrusted backend probe namespace could not be inspected'
  [[ "$UNTRUSTED_PROBE_PID" =~ ^[1-9][0-9]*$ ]] ||
    demo_fail 'untrusted backend probe namespace PID is invalid'
  nsenter --target "$UNTRUSTED_PROBE_PID" --net -- \
    python3 "$SCRIPT_DIR/probe_untrusted_client_address.py" ||
    demo_fail 'untrusted backend address-spoof probe failed'
  UNTRUSTED_PROBE_LOGS=$(docker logs --since 2m "${CANDIDATE_SERVER_IDS[0]}" 2>&1) ||
    demo_fail 'untrusted backend probe logs could not be read'
  grep -Fq 'ignored forwarded client address from untrusted peer' <<< "$UNTRUSTED_PROBE_LOGS" ||
    demo_fail 'server did not log its rejection of the untrusted forwarded address'
  grep -Fq 'peer_addr=198.18.130.4' <<< "$UNTRUSTED_PROBE_LOGS" ||
    demo_fail 'untrusted forwarded-address log did not identify the backend socket peer'
  if grep -F 'trusted forwarded client address' <<< "$UNTRUSTED_PROBE_LOGS" |
    grep -Fq 'peer_addr=198.18.130.4'; then
    demo_fail 'server trusted a forwarded address from the untrusted backend peer'
  fi
  docker rm -f "$UNTRUSTED_PROBE_CONTAINER" >/dev/null ||
    demo_fail 'untrusted backend probe container could not be removed'
  UNTRUSTED_PROBE_CONTAINER=

  python3 "$SCRIPT_DIR/probe_tailnet_isolation.py" --charlie ||
    demo_fail 'direct egress isolation probe failed'
fi

install -o root -g root -m 0644 "$TMP_DIR/client.json" "$DEMO_CLIENT_CONFIG.next"
mv -f -- "$DEMO_CLIENT_CONFIG.next" "$DEMO_CLIENT_CONFIG"
CLIENT_CONFIG_UPDATED=1
demo_prepare_tailnet_client_config
TAILNET_ENABLED=$(demo_tailnet_enabled)
TAILNET_SMOKE_ARGS=()
if [[ "$TAILNET_ENABLED" == true ]]; then TAILNET_SMOKE_ARGS+=(--tailnet-port 8081); fi
demo_compose up -d --no-deps --remove-orphans --force-recreate --wait --wait-timeout 120 edge
if [[ -n "$PREV_WEB_RELEASE" ]]; then
  python3 "$SCRIPT_DIR/smoke.py" \
    --web-source-commit "${PREV_WEB_RELEASE%% *}" \
    --web-artifact-digest "sha256:${PREV_WEB_RELEASE#* }" \
    "${TAILNET_SMOKE_ARGS[@]}" "$DEMO_CLIENT_CONFIG"
else
  python3 "$SCRIPT_DIR/smoke.py" --bootstrap "${TAILNET_SMOKE_ARGS[@]}" "$DEMO_CLIENT_CONFIG"
fi
demo_verify_client_address_log "${CANDIDATE_SERVER_IDS[0]}"

# Recheck blob authority against the now-running single server before publishing it.
mapfile -t RUNNING_IDS < <(docker ps -q --filter label=com.docker.compose.project=teagram-demo)
((${#RUNNING_IDS[@]} > 0)) || demo_fail 'demo containers disappeared during deployment'
docker inspect "${RUNNING_IDS[@]}" > "$TMP_DIR/containers.raw.json"
python3 "$MODE_HELPER" containers --checkout "$DEMO_REPO_ROOT" \
  < "$TMP_DIR/containers.raw.json" > "$TMP_DIR/containers.json"
python3 "$MODE_HELPER" validate \
  --state-dir "$DEMO_AUTHORITY_DIR" \
  --report-root "$DEMO_STATE_DIR/reports" \
  --containers "$TMP_DIR/containers.json" \
  --compose "$TARGET_INVENTORY" \
  --override /dev/null \
  --checkout "$DEMO_REPO_ROOT"

if [[ -n "$PREV_WEB_RELEASE" ]]; then
  demo_write_active_release "$ACTIVE_SERVER" "$CANDIDATE_IMAGE_REF" \
    "${PREV_WEB_RELEASE%% *}" "sha256:${PREV_WEB_RELEASE#* }"
else
  demo_write_active_release "$ACTIVE_SERVER" "$CANDIDATE_IMAGE_REF"
fi
demo_persist_tailnet_enabled "$TAILNET_ENABLED"
CUTOVER_COMMITTED=1
demo_record_successful_image "$SHA" "$CANDIDATE_IMAGE_ID" "$CANDIDATE_IMAGE_REF" \
  "$PREV_IMAGE_REVISION" "$PREV_IMAGE_ID" "$PREV_IMAGE_REF"
if ! demo_prune_images "$CANDIDATE_IMAGE_ID"; then POST_CUTOVER_RETENTION_FAILED=1; fi
BACKUP_READY=0
printf 'demo deployed sha=%s previous_sha=%s active_server=%s image=%s backup=%s firewall=verified\n' \
  "$SHA" "$PREV_SHA" "$ACTIVE_SERVER" "$CANDIDATE_IMAGE_REF" "$BACKUP_DIR"
