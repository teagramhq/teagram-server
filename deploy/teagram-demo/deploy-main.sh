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
readonly PREV_SHA=${PREVIOUS_SHA:-}
readonly MODE_HELPER="$DEMO_SCRIPT_DIR/blob-mode/blob-mode-state.py"
ACTIVE_SERVER=$(demo_active_server)
CANDIDATE_SERVER=$(demo_inactive_server)
readonly ACTIVE_SERVER CANDIDATE_SERVER
readonly CANDIDATE_ENDPOINT="$CANDIDATE_SERVER:2443"
TS=$(date -u +%Y%m%dT%H%M%SZ)
readonly TS
TMP_DIR=
BACKUP_DIR=
PREV_IMAGE_ID=
PREV_IMAGE_REVISION=
PREV_IMAGE_REF=
CANDIDATE_IMAGE_REF=
CANDIDATE_IMAGE_ID=
POSTGRES_ID_BEFORE_ROLLOUT=
DB_DUMP=
RESTORE_DB=
RESTORE_DB_CREATED=0
BACKUP_GENERATION=
BACKUP_READY=0
CANDIDATE_STARTED=0
PUBLIC_ACTIVATION_STARTED=0
CUTOVER_COMMITTED=0
POST_CUTOVER_RETENTION_FAILED=0
CLIENT_CONFIG_UPDATED=0
EDGE_CONFIG_RELOAD_ATTEMPTED=0
TAILNET_STATE_CAPTURED=0
PREV_TAILNET_ENABLED=
EDGE_CONTAINER_ID=
PREV_WEB_RELEASE=
PREV_WEB_LINK=
DEMO_PROXY_TMPFS_LEGACY_COMPOSE=
DEMO_PROXY_TMPFS_ATTEMPTED=()
DEMO_ENV_BACKUP=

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

demo_require_candidate_image_current() {
  local server="$1" expected_sha="$2" expected_image_id="$3"
  local candidate_id image_id revision
  local -a candidate_ids=()

  case "$server" in
    teagramd|teagramd-next) ;;
    *) demo_fail 'candidate server is not a known demo slot'; return 1 ;;
  esac
  mapfile -t candidate_ids < <(demo_compose ps --status running -q "$server")
  (("${#candidate_ids[@]}" == 1)) || {
    demo_fail 'running demo candidate is missing or ambiguous'
    return 1
  }
  candidate_id=${candidate_ids[0]}
  if ! image_id=$(docker inspect --format '{{.Image}}' "$candidate_id"); then
    demo_fail 'running demo candidate image could not be inspected'
    return 1
  fi
  [[ "$image_id" == "$expected_image_id" ]] || {
    demo_fail 'running demo candidate image differs from the pulled candidate image'
    return 1
  }
  if ! revision=$(docker image inspect --format '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$image_id"); then
    demo_fail 'running demo candidate revision could not be inspected'
    return 1
  fi
  [[ "$revision" == "$expected_sha" ]] || {
    demo_fail 'running demo candidate revision does not match the requested SHA'
    return 1
  }
}

demo_require_postgres_configuration_current() {
  local target_render="$1" target_hash="$2" live_hash="$3"
  local previous_compose="$TMP_DIR/previous-docker-compose.yml"
  local previous_render="$TMP_DIR/previous-docker-compose.json"
  local previous_postgresql_config="$TMP_DIR/previous-postgresql.conf"
  local baseline_sha previous_hash baseline_missing=0

  [[ "$target_hash" =~ ^[0-9a-f]{64}$ && "$live_hash" =~ ^[0-9a-f]{64}$ ]] || {
    demo_fail 'PostgreSQL Compose hash is invalid'
    return 1
  }
  [[ "$target_hash" == "$live_hash" ]] && return 0
  if [[ -e "$DEMO_POSTGRES_CONFIG_BASELINE_FILE" || -L "$DEMO_POSTGRES_CONFIG_BASELINE_FILE" ]]; then
    baseline_sha=$(demo_read_postgres_config_baseline) || return 1
  else
    baseline_sha="$PREV_SHA"
    [[ "$baseline_sha" =~ ^[0-9a-f]{40}$ ]] || {
      demo_fail 'previous deployment revision is unavailable for PostgreSQL comparison'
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
  # shellcheck disable=SC2016 # These are jq variables, not shell expansions.
  jq -e --slurpfile previous "$previous_render" '
    ((.services.postgres | del(.healthcheck)) ==
      ($previous[0].services.postgres | del(.healthcheck)))
    and ((.volumes // {}) == ($previous[0].volumes // {}))
    and ((.networks.backend // {}) == ($previous[0].networks.backend // {}))
  ' "$target_render" >/dev/null || {
    demo_fail 'PostgreSQL Compose settings changed; handle database image or volume migrations separately'
    return 1
  }
  if (( baseline_missing == 1 )); then
    demo_write_postgres_config_baseline "$baseline_sha" || return 1
  fi
  printf 'demo PostgreSQL change is healthcheck-only; database image, environment, volumes, backend network, and PostgreSQL configuration file match the last applied configuration\n'
}

demo_restore_legacy_edge_after_rollback() {
  local legacy_compose="$TMP_DIR/legacy-edge-compose.yaml"
  local legacy_nginx="$TMP_DIR/legacy-edge-nginx.conf"
  local legacy_haproxy="$TMP_DIR/legacy-edge-haproxy.cfg"
  local legacy_haproxy_renderer="$TMP_DIR/legacy-edge-render-haproxy-config.py"
  local legacy_edge_hash legacy_haproxy_hash legacy_image_ref mounts legacy_nginx_changed=0
  local -a edge_ids=()

  if git -C "$DEMO_REPO_ROOT" cat-file -e \
    "$PREV_SHA:deploy/teagram-demo/nginx-config/nginx.conf" 2>/dev/null; then
    return 0
  fi
  [[ -d "$TMP_DIR" ]] || {
    demo_fail 'temporary directory is unavailable for legacy edge rollback'
    return 1
  }
  if ! git -C "$DEMO_REPO_ROOT" show "$PREV_SHA:deploy/teagram-demo/compose.yaml" > "$legacy_compose" ||
    ! git -C "$DEMO_REPO_ROOT" show "$PREV_SHA:deploy/teagram-demo/nginx.conf" > "$legacy_nginx" ||
    ! git -C "$DEMO_REPO_ROOT" show "$PREV_SHA:deploy/teagram-demo/haproxy.cfg" > "$legacy_haproxy" ||
    ! git -C "$DEMO_REPO_ROOT" show "$PREV_SHA:deploy/teagram-demo/render-haproxy-config.py" > "$legacy_haproxy_renderer"; then
    demo_fail 'previous demo proxy configuration could not be restored'
    return 1
  fi
  if ! grep -Fq 'source: ./deploy/teagram-demo/nginx.conf' "$legacy_compose" ||
    ! grep -Fq 'target: /etc/nginx/nginx.conf' "$legacy_compose"; then
    demo_fail 'previous demo Compose file does not define the supported legacy edge mount'
    return 1
  fi

  if cmp -s "$legacy_nginx" "$SCRIPT_DIR/nginx.conf"; then
    rm -f -- "$legacy_nginx"
  else
    if ! chown root:root "$legacy_nginx" || ! chmod 0644 "$legacy_nginx" ||
      ! mv -f -- "$legacy_nginx" "$SCRIPT_DIR/nginx.conf"; then
      demo_fail 'previous Nginx config could not be restored at its stable file path'
      return 1
    fi
    legacy_nginx_changed=1
  fi
  legacy_edge_hash=$(sha256sum -- "$SCRIPT_DIR/nginx.conf" | awk '{print $1}') || return 1
  legacy_haproxy_hash=$(
    sha256sum -- "$legacy_haproxy" "$legacy_haproxy_renderer" |
      awk '{print $1}' | sha256sum | awk '{print $1}'
  ) || return 1
  [[ "$legacy_edge_hash" =~ ^[0-9a-f]{64}$ && "$legacy_haproxy_hash" =~ ^[0-9a-f]{64}$ ]] || {
    demo_fail 'previous proxy configuration hash is invalid'
    return 1
  }
  if ! legacy_image_ref=$(demo_active_image_ref); then
    return 1
  fi
  mapfile -t edge_ids < <(demo_compose ps -a -q edge)
  ((${#edge_ids[@]} <= 1)) || {
    demo_fail 'demo edge is ambiguous during legacy mount rollback'
    return 1
  }
  if ((${#edge_ids[@]} == 1)); then
    if ! mounts=$(docker inspect --format \
      '{{range .Mounts}}{{printf "%s|%s|%s\n" .Type .Source .Destination}}{{end}}' "${edge_ids[0]}"); then
      demo_fail 'demo edge mounts could not be read during legacy mount rollback'
      return 1
    fi
    if grep -Fqx -- "bind|$SCRIPT_DIR/nginx.conf|/etc/nginx/nginx.conf" <<< "$mounts"; then
      if (( legacy_nginx_changed == 0 )); then
        EDGE_CONTAINER_ID=${edge_ids[0]}
        docker exec "$EDGE_CONTAINER_ID" nginx -t >/dev/null || {
          demo_fail 'restored legacy edge configuration failed its syntax check'
          return 1
        }
        return 0
      fi
    elif ! grep -Fqx -- "bind|$SCRIPT_DIR/nginx-config|/etc/nginx/demo" <<< "$mounts"; then
      demo_fail 'demo edge has an unsupported mount during legacy rollback'
      return 1
    fi
  fi
  env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
    -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE \
    -u TEAGRAM_DEMO_EDGE_BIND \
    "TEAGRAM_DEMO_IMAGE_REF=$legacy_image_ref" \
    "TEAGRAM_DEMO_EDGE_CONFIG_SHA256=$legacy_edge_hash" \
    "TEAGRAM_DEMO_HAPROXY_CONFIG_SHA256=$legacy_haproxy_hash" \
    docker compose --env-file "$DEMO_ENV_FILE" --project-directory "$DEMO_REPO_ROOT" \
      --project-name teagram-demo --file "$legacy_compose" \
      up -d --no-deps --force-recreate edge </dev/null || {
        demo_fail 'edge could not be restored from the previous file-mount Compose config'
        return 1
      }
  mapfile -t edge_ids < <(docker ps -q \
    --filter label=com.docker.compose.project=teagram-demo \
    --filter label=com.docker.compose.service=edge)
  ((${#edge_ids[@]} == 1)) || {
    demo_fail 'restored legacy demo edge is missing or ambiguous'
    return 1
  }
  EDGE_CONTAINER_ID=${edge_ids[0]}
  demo_edge_uses_legacy_file_mount "$EDGE_CONTAINER_ID" || {
    demo_fail 'restored demo edge does not use the previous single-file config mount'
    return 1
  }
  docker exec "$EDGE_CONTAINER_ID" nginx -t >/dev/null || {
    demo_fail 'restored legacy edge configuration failed its syntax check'
    return 1
  }
  printf 'demo edge restored to the legacy file mount for checkout %s\n' "$PREV_SHA" >&2
}

demo_cleanup() {
  local rc=$?
  local rollback_rc=0 rollback_confirmed=1 edge_rollback_rc tailnet_rollback_rc nginx_rollback_file
  trap - EXIT
  if (( rc != 0 && CUTOVER_COMMITTED == 0 )); then
    demo_restore_env_after_rollback || rc=1
  fi
  if (( rc != 0 && BACKUP_READY == 1 )); then
    if (( CUTOVER_COMMITTED == 1 )); then
      if (( POST_CUTOVER_RETENTION_FAILED == 0 )); then
        printf 'demo rollout failed after cutover; active server=%s and database preserved sha=%s backup=%s\n' \
          "$CANDIDATE_SERVER" "$SHA" "$BACKUP_DIR" >&2
      fi
    else
      if (( PUBLIC_ACTIVATION_STARTED == 1 )); then
        rollback_confirmed=0
        if demo_haproxy_control enable "$ACTIVE_SERVER" &&
          demo_haproxy_control wait-healthy "$ACTIVE_SERVER" --timeout 60 &&
          demo_haproxy_control drain "$CANDIDATE_SERVER"; then
          if (( CLIENT_CONFIG_UPDATED == 1 )); then
            cp -- "$BACKUP_DIR/client.json" "$DEMO_CLIENT_CONFIG.next" || rollback_rc=1
            chown root:root "$DEMO_CLIENT_CONFIG.next" || rollback_rc=1
            chmod 0644 "$DEMO_CLIENT_CONFIG.next" || rollback_rc=1
            mv -f -- "$DEMO_CLIENT_CONFIG.next" "$DEMO_CLIENT_CONFIG" || rollback_rc=1
            demo_prepare_tailnet_client_config || rollback_rc=1
          fi
          export TEAGRAM_DEMO_IMAGE_REF="$PREV_IMAGE_REF"
          if [[ -n "${PREV_WEB_RELEASE:-}" ]]; then
            demo_write_active_release "$ACTIVE_SERVER" "$PREV_IMAGE_REF" \
              "${PREV_WEB_RELEASE%% *}" "sha256:${PREV_WEB_RELEASE#* }" || rollback_rc=1
          else
            demo_write_active_release "$ACTIVE_SERVER" "$PREV_IMAGE_REF" || rollback_rc=1
          fi
          demo_prepare_haproxy_runtime || rollback_rc=1
          if (( rollback_rc == 0 )); then
            rollback_confirmed=1
            printf 'demo rollout reverted to server=%s; migrated database preserved backup=%s\n' \
              "$ACTIVE_SERVER" "$BACKUP_DIR" >&2
          else
            printf 'demo rollout could not persist rollback to server=%s; candidate remains running; backup=%s\n' \
              "$ACTIVE_SERVER" "$BACKUP_DIR" >&2
            rc=1
          fi
        else
          printf 'demo rollout could not confirm server=%s healthy and restored; candidate remains running and backup=%s\n' \
            "$ACTIVE_SERVER" "$BACKUP_DIR" >&2
          rc=1
        fi
      fi
      if (( CANDIDATE_STARTED == 1 )); then
        if (( rollback_confirmed == 1 )); then
          demo_remove_candidate_services "$CANDIDATE_SERVER" || rc=1
        else
          printf 'demo rollout left candidate server=%s running because rollback was not confirmed\n' \
            "$CANDIDATE_SERVER" >&2
        fi
      fi
      printf 'demo rollout retained previous server=%s database state and backup=%s\n' \
        "$ACTIVE_SERVER" "$BACKUP_DIR" >&2
    fi
  fi
  if (( rc != 0 && POST_CUTOVER_RETENTION_FAILED == 0 )) && [[ -n "${DEMO_IMAGE_HISTORY_FILE:-}" &&
    -f "$DEMO_IMAGE_HISTORY_FILE" && ! -L "$DEMO_IMAGE_HISTORY_FILE" ]]; then
    local -a retained_ids=()
    [[ -n "${PREV_IMAGE_ID:-}" ]] && retained_ids+=("$PREV_IMAGE_ID")
    if (( rollback_confirmed == 0 )) && [[ -n "${CANDIDATE_IMAGE_ID:-}" ]]; then
      retained_ids+=("$CANDIDATE_IMAGE_ID")
    fi
    if ((${#retained_ids[@]} > 0)); then
      demo_prune_images "${retained_ids[@]}" || rc=1
    fi
  fi
  if (( rc != 0 && ${CUTOVER_COMMITTED:-0} == 0 && ${EDGE_CONFIG_RELOAD_ATTEMPTED:-0} == 1 )); then
    edge_rollback_rc=0
    if git -C "$DEMO_REPO_ROOT" cat-file -e \
      "$PREV_SHA:deploy/teagram-demo/nginx-config/nginx.conf" 2>/dev/null; then
      nginx_rollback_file="$SCRIPT_DIR/nginx-config/.nginx.conf.rollback.$$"
      if ! git -C "$DEMO_REPO_ROOT" show \
        "$PREV_SHA:deploy/teagram-demo/nginx-config/nginx.conf" > "$nginx_rollback_file" ||
        ! chown root:root "$nginx_rollback_file" || ! chmod 0644 "$nginx_rollback_file" ||
        ! mv -f -- "$nginx_rollback_file" "$SCRIPT_DIR/nginx-config/nginx.conf" ||
        ! demo_reload_edge; then
        rm -f -- "$nginx_rollback_file"
        edge_rollback_rc=1
      fi
    else
      demo_restore_legacy_edge_after_rollback || edge_rollback_rc=1
    fi
    if (( edge_rollback_rc == 0 )); then
      printf 'demo edge configuration rolled back to %s\n' "$PREV_SHA" >&2
    else
      printf 'demo edge configuration rollback could not be confirmed; inspect the public edge\n' >&2
      rc=1
    fi
  fi
  if (( rc != 0 && ${CUTOVER_COMMITTED:-0} == 0 && ${TAILNET_STATE_CAPTURED:-0} == 1 )); then
    tailnet_rollback_rc=0
    demo_restore_tailnet_listener_state "$PREV_TAILNET_ENABLED" || tailnet_rollback_rc=1
    if (( tailnet_rollback_rc == 0 )); then
      printf 'demo tailnet listener restored to its pre-deploy state (%s)\n' "$PREV_TAILNET_ENABLED" >&2
    else
      printf 'demo tailnet listener rollback could not be confirmed; inspect the dev edge\n' >&2
      rc=1
    fi
  fi
  if (( rc != 0 && ${CUTOVER_COMMITTED:-0} == 0 && ${#DEMO_PROXY_TMPFS_ATTEMPTED[@]} > 0 )); then
    if (( PUBLIC_ACTIVATION_STARTED == 1 && rollback_confirmed == 0 )); then
      printf 'demo proxy /tmp rollback skipped because the previous server was not confirmed healthy\n' >&2
    else
      demo_restore_proxy_tmpfs || {
        printf 'demo proxy /tmp rollback could not be confirmed; inspect the public edge\n' >&2
        rc=1
      }
    fi
  fi
  if [[ -n "$RESTORE_DB" && "$RESTORE_DB_CREATED" == 1 ]]; then
    demo_compose exec -T postgres dropdb -U postgres --if-exists "$RESTORE_DB" </dev/null ||
      printf 'could not remove isolated restore database %s\n' "$RESTORE_DB" >&2
  fi
  if [[ -n "$TMP_DIR" && -d "$TMP_DIR" ]]; then
    rm -rf -- "$TMP_DIR"
  fi
  if [[ -n "$DEMO_ENV_BACKUP" ]]; then
    if (( rc == 0 || CUTOVER_COMMITTED == 1 )); then
      rm -f -- "$DEMO_ENV_BACKUP"
    else
      printf 'demo environment rollback snapshot retained at %s\n' "$DEMO_ENV_BACKUP" >&2
    fi
  fi
  if (( rc == 0 && CUTOVER_COMMITTED == 1 && POST_CUTOVER_RETENTION_FAILED == 1 )); then
    printf 'demo cutover remains committed at revision=%s; image retention failed, continuing with the verified release\n' \
      "$SHA" >&2
  elif (( rc != 0 && CUTOVER_COMMITTED == 1 )); then
    if (( POST_CUTOVER_RETENTION_FAILED == 1 )); then
      printf 'demo cutover remains committed at revision=%s; image retention failed and checkout must stay on this revision\n' \
        "$SHA" >&2
    else
      printf 'demo cutover remains committed at revision=%s; post-cutover operation failed and checkout must stay on this revision\n' \
        "$SHA" >&2
    fi
    rc=75
  elif (( rc == 75 )); then
    rc=1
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

demo_interrupted_install_matches() {
  local -a container_ids=() postgres_ids=() active_ids=() inactive_ids=()
  local -a haproxy_ids=() edge_ids=() egress_ids=()

  [[ -f "$DEMO_AUTHORITY_DIR/mode.json" && ! -L "$DEMO_AUTHORITY_DIR/mode.json" ]] || return 1
  [[ -f "$DEMO_ACTIVE_RELEASE_FILE" && ! -L "$DEMO_ACTIVE_RELEASE_FILE" ]] || return 1

  mapfile -t container_ids < <(demo_compose ps -q)
  ((${#container_ids[@]} == 2)) || return 1
  mapfile -t postgres_ids < <(demo_compose ps -q postgres)
  mapfile -t active_ids < <(demo_compose ps -q "$ACTIVE_SERVER")
  mapfile -t inactive_ids < <(demo_compose ps -q "$CANDIDATE_SERVER")
  mapfile -t haproxy_ids < <(demo_compose ps -q haproxy)
  mapfile -t edge_ids < <(demo_compose ps -q edge)
  mapfile -t egress_ids < <(demo_compose ps -q turnstile-egress)
  ((${#postgres_ids[@]} == 1 && ${#active_ids[@]} == 1)) || return 1
  ((${#inactive_ids[@]} == 0 && ${#haproxy_ids[@]} == 0 &&
    ${#edge_ids[@]} == 0 && ${#egress_ids[@]} == 0)) || return 1
}

demo_resume_interrupted_install() {
  demo_backup_database
  DEMO_DEPLOY_LOCK_HELD=1 "$SCRIPT_DIR/init-demo.sh" "$IMAGE_DIGEST"
  BACKUP_READY=0
  printf 'demo install resumed sha=%s backup=%s\n' "$SHA" "$BACKUP_DIR"
}

demo_require_root
demo_prepare_edge_config_permissions
[[ "$SHA" =~ ^[0-9a-f]{40}$ ]] || demo_fail 'DEPLOY_SHA must be a full 40-hex commit SHA'
[[ "$IMAGE_DIGEST" =~ ^sha256:[0-9a-f]{64}$ ]] || demo_fail 'DEPLOY_IMAGE_DIGEST must be a trusted sha256 digest'
[[ "$PREV_SHA" =~ ^[0-9a-f]{40}$ ]] || demo_fail 'PREVIOUS_SHA must be a full 40-hex commit SHA'
LOCK_PATH="$DEMO_REPO_ROOT/.state/deploy.lock"
if [[ "${DEMO_DEPLOY_LOCK_HELD:-0}" != 1 ]]; then
  mkdir -p "$(dirname "$LOCK_PATH")"
  exec 9> "$LOCK_PATH"
  flock -x 9
fi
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
mapfile -t CONTAINER_IDS < <(demo_compose ps -q)
if ((${#CONTAINER_IDS[@]} < 4)); then
  if ! demo_interrupted_install_matches; then
    demo_fail 'demo services are incomplete and do not match a resumable interrupted install'
    exit 1
  fi
  demo_resume_interrupted_install
  exit 0
fi
(("${#CONTAINER_IDS[@]}" >= 4)) || demo_fail 'demo database, server, HAProxy, or edge container is not running'
[[ -z "$(demo_compose ps --status running -q "$CANDIDATE_SERVER")" ]] ||
  demo_fail 'candidate server slot is already running; reconcile the rollout before deploying'
demo_migrate_proxy_tmpfs "$PREV_SHA" "$ACTIVE_SERVER"
demo_require_proxy_configuration_current haproxy "$TEAGRAM_DEMO_HAPROXY_CONFIG_SHA256"
demo_require_proxy_configuration_current edge "" 1 "$PREV_SHA"
mapfile -t EDGE_IDS < <(demo_compose ps -q edge)
((${#EDGE_IDS[@]} == 1)) || demo_fail 'running edge proxy is missing or ambiguous'
EDGE_CONTAINER_ID=${EDGE_IDS[0]}
PREV_TAILNET_ENABLED=$(demo_capture_tailnet_listener_state) || demo_fail 'tailnet listener state could not be captured before deployment'
TAILNET_STATE_CAPTURED=1
EDGE_CONFIG_RELOAD_ATTEMPTED=1
demo_reload_edge
mapfile -t CONTAINER_IDS < <(demo_compose ps -q)
((${#CONTAINER_IDS[@]} >= 4)) || demo_fail 'demo database, server, HAProxy, or refreshed edge container is not running'
demo_prepare_client_config_dir
PREV_WEB_RELEASE=$(demo_reconcile_web_release)
PREV_WEB_LINK=$PREV_WEB_RELEASE
demo_render_config "$TARGET_RENDER"
demo_check_blob_mount "$TARGET_RENDER"
docker inspect "${CONTAINER_IDS[@]}" > "$TMP_DIR/containers.raw.json"
mapfile -t POSTGRES_IDS < <(demo_compose ps -q postgres)
(("${#POSTGRES_IDS[@]}" == 1)) || demo_fail 'running demo database is missing or ambiguous'
TARGET_POSTGRES_HASH=$(demo_compose config --hash postgres | awk '$1 == "postgres" {print $2}')
LIVE_POSTGRES_HASH=$(docker inspect --format '{{index .Config.Labels "com.docker.compose.config-hash"}}' "${POSTGRES_IDS[0]}")
demo_require_postgres_configuration_current "$TARGET_RENDER" "$TARGET_POSTGRES_HASH" "$LIVE_POSTGRES_HASH"
python3 "$MODE_HELPER" containers --checkout "$DEMO_REPO_ROOT" \
  < "$TMP_DIR/containers.raw.json" > "$TMP_DIR/containers.json"
python3 "$MODE_HELPER" compose --checkout "$DEMO_REPO_ROOT" \
  < "$TARGET_RENDER" > "$TARGET_INVENTORY"
python3 "$MODE_HELPER" validate \
  --state-dir "$DEMO_AUTHORITY_DIR" \
  --report-root "$DEMO_STATE_DIR/reports" \
  --containers "$TMP_DIR/containers.json" \
  --compose "$TARGET_INVENTORY" \
  --override /dev/null \
  --checkout "$DEMO_REPO_ROOT"

mapfile -t SERVER_IDS < <(demo_compose ps -q "$ACTIVE_SERVER")
(("${#SERVER_IDS[@]}" == 1)) || demo_fail 'active demo server is missing or ambiguous'
PREV_IMAGE_ID=$(docker inspect --format '{{.Image}}' "${SERVER_IDS[0]}")
[[ "$PREV_IMAGE_ID" =~ ^sha256:[0-9a-f]{64}$ ]] || demo_fail 'running demo image ID is invalid'
PREV_IMAGE_REVISION=$(docker image inspect --format '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$PREV_IMAGE_ID")
[[ "$PREV_IMAGE_REVISION" =~ ^[0-9a-f]{40}$ ]] || demo_fail 'running demo image revision label is invalid'
PREV_IMAGE_REF=$(demo_active_image_ref)
PREV_IMAGE_REF_ID=$(docker image inspect --format '{{.Id}}' "$PREV_IMAGE_REF")
[[ "$PREV_IMAGE_REF_ID" == "$PREV_IMAGE_ID" ]] ||
  demo_fail 'active release image does not match the running server container'
demo_initialize_image_history "$PREV_IMAGE_REVISION" "$PREV_IMAGE_ID" "$PREV_IMAGE_REF"
CANDIDATE_IMAGE_REF=$(demo_pull_image_by_sha "$SHA" "$IMAGE_DIGEST")
CANDIDATE_IMAGE_ID=$(docker image inspect --format '{{.Id}}' "$CANDIDATE_IMAGE_REF")
[[ "$CANDIDATE_IMAGE_ID" =~ ^sha256:[0-9a-f]{64}$ ]] || demo_fail 'pulled candidate image ID is invalid'
printf '%s\n' "$PREV_IMAGE_ID" > "$BACKUP_DIR/previous-image-id.txt"
printf '%s\n' "$ACTIVE_SERVER" > "$BACKUP_DIR/active-server.txt"
printf '%s\n' "$PREV_IMAGE_REF" > "$BACKUP_DIR/previous-image-ref.txt"
cp -- "$DEMO_CLIENT_CONFIG" "$BACKUP_DIR/client.json"
printf '%s\n' "${PREV_WEB_LINK:-none}" > "$BACKUP_DIR/previous-web-release.txt"
chown root:root "$BACKUP_DIR/previous-image-id.txt" "$BACKUP_DIR/active-server.txt" \
  "$BACKUP_DIR/previous-image-ref.txt" "$BACKUP_DIR/client.json" "$BACKUP_DIR/previous-web-release.txt"
chmod 0600 "$BACKUP_DIR/previous-image-id.txt" "$BACKUP_DIR/active-server.txt" \
  "$BACKUP_DIR/previous-image-ref.txt" "$BACKUP_DIR/client.json" "$BACKUP_DIR/previous-web-release.txt"

# The snapshot is taken online. Existing clients keep using the old server while
# the tested image is pulled, migrations apply, and the candidate is checked.
demo_backup_database

export TEAGRAM_DEMO_IMAGE_REF="$CANDIDATE_IMAGE_REF"
# Check candidate RSA identity before applying migrations. The candidate's
# discovery generation is intentionally disabled for this probe because the
# pre-migration database may not have the generation table yet.
demo_compose run --rm --no-deps -e TG_ADVERTISE_DEMO_GUEST_SIGN_UP=false teagramd-maintenance client-config > "$TMP_DIR/client-before-migration.json"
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
' "$TMP_DIR/client.json" >/dev/null || demo_fail 'client-config lacks the approved demo WebSocket, guest signup, or wipe generation binding'
OLD_SPKI=$(jq -er '.mtproto.rsa_spki' "$BACKUP_DIR/client.json")
NEW_SPKI=$(jq -er '.mtproto.rsa_spki' "$TMP_DIR/client.json")
[[ "$NEW_SPKI" == "$OLD_SPKI" ]] || demo_fail 'deployment changed the persistent RSA identity'
NEW_GENERATION=$(jq -er '.demo.wipe_generation' "$TMP_DIR/client.json")
if jq -e '(.demo | type == "object") and (.demo | has("wipe_generation"))' "$BACKUP_DIR/client.json" >/dev/null; then
  OLD_GENERATION=$(jq -er '.demo.wipe_generation | select(type == "string" and test("^[0-9a-f]{64}$"))' "$BACKUP_DIR/client.json")
  [[ "$OLD_GENERATION" == "$BACKUP_GENERATION" ]] || demo_fail 'published client generation differs from the database backup'
else
  jq -e '(.demo == null) or ((.demo | type == "object") and (.demo | has("wipe_generation") | not))' \
    "$BACKUP_DIR/client.json" >/dev/null || demo_fail 'backup client config has an invalid wipe generation field'
fi
if [[ -n "$BACKUP_GENERATION" ]]; then
  [[ "$NEW_GENERATION" == "$BACKUP_GENERATION" ]] || demo_fail 'deployment changed the stored wipe generation'
fi
CANDIDATE_STARTED=1
demo_seed_compose up -d --no-deps "$CANDIDATE_SERVER"
CANDIDATE_IMAGE_ID=$(demo_seed_candidate_image_id "$CANDIDATE_SERVER" "$SHA")
"$SCRIPT_DIR/seed-demo.sh" --seed --endpoint "$CANDIDATE_ENDPOINT"
"$SCRIPT_DIR/seed-demo.sh" --verify-seed --endpoint "$CANDIDATE_ENDPOINT"
demo_compose up -d --no-deps --wait --wait-timeout 120 "$CANDIDATE_SERVER"
demo_require_postgres_container_unchanged "$POSTGRES_ID_BEFORE_ROLLOUT" candidate
demo_require_candidate_image_current "$CANDIDATE_SERVER" "$SHA" "$CANDIDATE_IMAGE_ID"

# HAProxy checks both candidate listeners before routing to them. The previous
# server remains enabled until both candidate checks pass.
PUBLIC_ACTIVATION_STARTED=1
demo_haproxy_control enable "$CANDIDATE_SERVER"
demo_haproxy_control wait-healthy "$CANDIDATE_SERVER" --timeout 60
demo_haproxy_control drain "$ACTIVE_SERVER"
install -o root -g root -m 0644 "$TMP_DIR/client.json" "$DEMO_CLIENT_CONFIG.next"
mv -f -- "$DEMO_CLIENT_CONFIG.next" "$DEMO_CLIENT_CONFIG"
CLIENT_CONFIG_UPDATED=1
demo_prepare_tailnet_client_config
TAILNET_SMOKE_ARGS=()
TAILNET_ENABLED=$(demo_tailnet_enabled)
if [[ "$TAILNET_ENABLED" == true ]]; then
  TAILNET_SMOKE_ARGS+=(--tailnet-port 8081)
fi
if [[ -n "$PREV_WEB_RELEASE" ]]; then
  python3 "$SCRIPT_DIR/smoke.py" \
    --web-source-commit "${PREV_WEB_RELEASE%% *}" \
    --web-artifact-digest "sha256:${PREV_WEB_RELEASE#* }" \
    "${TAILNET_SMOKE_ARGS[@]}" \
    "$DEMO_CLIENT_CONFIG"
else
  python3 "$SCRIPT_DIR/smoke.py" --bootstrap "${TAILNET_SMOKE_ARGS[@]}" "$DEMO_CLIENT_CONFIG"
fi
"$SCRIPT_DIR/seed-demo.sh" --verify-turnstile --endpoint haproxy:2443
if [[ -n "$PREV_WEB_RELEASE" ]]; then
  demo_write_active_release "$CANDIDATE_SERVER" "$CANDIDATE_IMAGE_REF" \
    "${PREV_WEB_RELEASE%% *}" "sha256:${PREV_WEB_RELEASE#* }"
else
  demo_write_active_release "$CANDIDATE_SERVER" "$CANDIDATE_IMAGE_REF"
fi
demo_prepare_haproxy_runtime

# New sessions route to the candidate while HAProxy drains the old server's
# existing connections before its graceful stop signal.
demo_compose stop "$ACTIVE_SERVER"
CUTOVER_COMMITTED=1
docker rm "${SERVER_IDS[0]}" >/dev/null || demo_fail 'stopped previous demo server container could not be removed'
demo_record_successful_image "$SHA" "$CANDIDATE_IMAGE_ID" "$CANDIDATE_IMAGE_REF" \
  "$PREV_IMAGE_REVISION" "$PREV_IMAGE_ID" "$PREV_IMAGE_REF"
if ! demo_prune_images "$CANDIDATE_IMAGE_ID"; then
  POST_CUTOVER_RETENTION_FAILED=1
fi
BACKUP_READY=0
printf 'demo deployed sha=%s previous_sha=%s active_server=%s backup=%s\n' \
  "$SHA" "$PREV_SHA" "$CANDIDATE_SERVER" "$BACKUP_DIR"
