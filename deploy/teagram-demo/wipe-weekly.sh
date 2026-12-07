#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)

# shellcheck source=deploy/teagram-demo/deploy-target.sh
source "$SCRIPT_DIR/deploy-target.sh"
demo_select_deploy_target
# shellcheck source=deploy/teagram-demo/demo-common.sh
source "$SCRIPT_DIR/demo-common.sh"
if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
  # shellcheck source=deploy/teagram-demo/lima/wipe-weekly.sh
  source "$SCRIPT_DIR/lima/wipe-weekly.sh"
fi
# shellcheck source=deploy/teagram-demo/activity-guards.sh
source "$SCRIPT_DIR/activity-guards.sh"

demo_require_root
demo_require_env
SEED_SCRIPT="$SCRIPT_DIR/seed-demo.sh"
git -C "$DEMO_REPO_ROOT" ls-files --error-unmatch deploy/teagram-demo/seed-demo.sh >/dev/null 2>&1 ||
  demo_fail 'weekly wipe is disabled until the tracked API seed-demo.sh is supplied'
[[ -f "$SEED_SCRIPT" && ! -L "$SEED_SCRIPT" && -x "$SEED_SCRIPT" ]] ||
  demo_fail 'tracked API seed-demo.sh must be executable'
[[ ! -L "$DEMO_STATE_DIR" ]] || demo_fail 'demo state directory must not be a symlink'

mkdir -p "$DEMO_STATE_DIR/reports"
chown root:root "$DEMO_STATE_DIR" "$DEMO_STATE_DIR/reports"
chmod 0755 "$DEMO_STATE_DIR"
chmod 0700 "$DEMO_STATE_DIR/reports"
LOCK_PATH="$DEMO_REPO_ROOT/.state/deploy.lock"
if [[ "${DEMO_DEPLOY_LOCK_HELD:-0}" == 1 ]]; then
  [[ "$(readlink -e "/proc/$$/fd/9")" == "$LOCK_PATH" ]] ||
    demo_fail 'deployment caller did not pass the deploy lock'
  flock -n 9 || demo_fail 'deployment caller does not hold the deploy lock'
else
  mkdir -p "$(dirname "$LOCK_PATH")"
  [[ ! -L "$LOCK_PATH" ]] || demo_fail 'demo deployment lock must not be a symlink'
  exec 9> "$LOCK_PATH"
  flock -x 9
fi
POSTGRES_CONFIG_BASELINE_SHA=$(git -C "$DEMO_REPO_ROOT" rev-parse HEAD) ||
  demo_fail 'current PostgreSQL configuration revision could not be read'
[[ "$POSTGRES_CONFIG_BASELINE_SHA" =~ ^[0-9a-f]{40}$ ]] ||
  demo_fail 'current PostgreSQL configuration revision is invalid'

TMP_DIR=$(mktemp -d "$DEMO_STATE_DIR/wipe.XXXXXXXX")
chmod 0700 "$TMP_DIR"
cleanup() {
  local rc=$?
  trap - EXIT
  rm -rf -- "$TMP_DIR"
  exit "$rc"
}
trap cleanup EXIT

demo_prune_deploy_backups() {
  local backup_root="$DEMO_STATE_DIR/backups"
  [[ ! -L "$backup_root" ]] || { demo_fail 'backup directory must not be a symlink'; return 1; }
  if [[ -e "$backup_root" && ! -d "$backup_root" ]]; then
    demo_fail 'backup path is not a directory'
    return 1
  fi
  mkdir -p "$backup_root"
  chown root:root "$backup_root"
  chmod 0700 "$backup_root"
  find "$backup_root" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +
}

TARGET_RENDER="$TMP_DIR/target-render.json"
TARGET_INVENTORY="$TMP_DIR/target-inventory.json"
if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
  ACTIVE_SERVER=$(demo_active_server)
  [[ "$ACTIVE_SERVER" == teagramd ]] || demo_fail 'Lima weekly wipe requires the single teagramd server'
  ACTIVE_ENDPOINT=teagramd:2443
  demo_lima_wipe_render_config "$TARGET_RENDER"
else
  ACTIVE_SERVER=$(demo_active_server)
  ACTIVE_ENDPOINT="$ACTIVE_SERVER:2443"
  TAILNET_ENABLED=$(demo_tailnet_enabled)
  demo_render_config "$TARGET_RENDER"
  "$DEMO_SCRIPT_DIR/ops/install-demo-egress-input-firewall.sh" check
fi
if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
  BLOB_PATH=$(demo_lima_wipe_blob_source "$TARGET_RENDER")
  python3 "$DEMO_SCRIPT_DIR/check-blob-mount.py" "$BLOB_PATH"
else
  demo_check_blob_mount "$TARGET_RENDER"
  BLOB_PATH=$(jq -er '.volumes.tgblobs.driver_opts.device' "$TARGET_RENDER")
fi
POSTGRES_TRANSITION_RESUMED=0
if [[ -e "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" || -L "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" ]]; then
  POSTGRES_TRANSITION_RESUMED=1
fi
POSTGRES_TRANSITION_FROM_SHA=
POSTGRES_TRANSITION_TARGET_SHA="$POSTGRES_CONFIG_BASELINE_SHA"
POSTGRES_TRANSITION_TARGET_HASH=
POSTGRES_TRANSITION_NEXT_CLIENT_CONFIG_SHA=-
POSTGRES_TRANSITION_PHASE=resetting
POSTGRES_WIPE_MODE=reset
if (( POSTGRES_TRANSITION_RESUMED == 1 )); then
  POSTGRES_TRANSITION_RECORD=$(demo_read_postgres_config_transition) || demo_fail 'pending PostgreSQL transition could not be read'
  read -r POSTGRES_TRANSITION_FROM_SHA POSTGRES_TRANSITION_TARGET_SHA \
    POSTGRES_TRANSITION_TARGET_HASH _POSTGRES_TRANSITION_CLIENT_CONFIG_SHA \
    POSTGRES_TRANSITION_NEXT_CLIENT_CONFIG_SHA _POSTGRES_TRANSITION_BLOB_VALIDATION_SHA \
    POSTGRES_TRANSITION_PHASE <<< "$POSTGRES_TRANSITION_RECORD"
  POSTGRES_WIPE_MODE=$(demo_postgres_config_transition_wipe_mode) ||
    demo_fail 'pending PostgreSQL wipe phase could not be read'
fi

CLIENT_CONFIG="$DEMO_CLIENT_CONFIG"
[[ -f "$CLIENT_CONFIG" && ! -L "$CLIENT_CONFIG" ]] || demo_fail 'current public client config is missing'
BEFORE_SPKI=$(jq -er '.mtproto.rsa_spki' "$CLIENT_CONFIG")
BEFORE_GENERATION=$(jq -er '.demo.wipe_generation | select(type == "string" and test("^[0-9a-f]{64}$"))' "$CLIENT_CONFIG")
[[ "$(jq -er '.websocket.endpoint' "$CLIENT_CONFIG")" == 'wss://demo.teagram.io/apiws' ]] ||
  demo_fail 'current client config does not match the approved demo WebSocket endpoint'
CLIENT_CONFIG_SHA256=$(sha256sum -- "$CLIENT_CONFIG" | awk '{print $1}') ||
  demo_fail 'current public client config digest could not be read'
if (( POSTGRES_TRANSITION_RESUMED == 0 )); then
  mapfile -t CONTAINER_IDS < <(demo_compose ps -q)
  if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
    [[ -n "$(demo_compose ps --status running -q teagramd)" ]] ||
      demo_fail 'Lima teagramd is not running before weekly wipe'
    [[ -n "$(demo_compose ps --status running -q edge)" ]] ||
      demo_fail 'Lima public edge is not running before weekly wipe'
  else
    [[ -n "$(demo_compose ps --status running -q "$ACTIVE_SERVER")" ]] ||
      demo_fail 'demo server is not running before weekly wipe'
    [[ -n "$(demo_compose ps --status running -q edge)" ]] ||
      demo_fail 'public edge is not running before weekly wipe'
  fi
  [[ -n "$(demo_compose ps --status running -q postgres)" ]] ||
    demo_fail 'demo database is not running before weekly wipe'
else
  mapfile -t CONTAINER_IDS < <(demo_compose ps -q)
fi

BLOB_MODE_CONTAINER_ARGS=()
BLOB_MODE_VALIDATE_ARGS=()
if (( POSTGRES_TRANSITION_RESUMED == 1 )); then
  BLOB_MODE_CONTAINER_ARGS+=(--allow-empty)
  BLOB_MODE_VALIDATE_ARGS+=(--allow-empty-containers)
fi
if ((${#CONTAINER_IDS[@]} == 0)); then
  printf '[]\n' > "$TMP_DIR/containers.raw.json"
else
  docker inspect "${CONTAINER_IDS[@]}" > "$TMP_DIR/containers.raw.json"
fi
python3 "$DEMO_SCRIPT_DIR/blob-mode/blob-mode-state.py" containers \
  --checkout "$DEMO_REPO_ROOT" "${BLOB_MODE_CONTAINER_ARGS[@]}" \
  < "$TMP_DIR/containers.raw.json" > "$TMP_DIR/containers.json"
python3 "$DEMO_SCRIPT_DIR/blob-mode/blob-mode-state.py" compose \
  --checkout "$DEMO_REPO_ROOT" < "$TARGET_RENDER" > "$TARGET_INVENTORY"
BLOB_MODE_VALIDATION_RESULT=$(python3 "$DEMO_SCRIPT_DIR/blob-mode/blob-mode-state.py" validate \
  --state-dir "$DEMO_AUTHORITY_DIR" \
  --report-root "$DEMO_STATE_DIR/reports" \
  --containers "$TMP_DIR/containers.json" \
  --compose "$TARGET_INVENTORY" \
  --override /dev/null \
  --checkout "$DEMO_REPO_ROOT" \
  "${BLOB_MODE_VALIDATE_ARGS[@]}") || demo_fail 'blob-mode runtime validation failed before weekly wipe'
BLOB_MODE_VALIDATION_SHA256=$(printf '%s\n' "$BLOB_MODE_VALIDATION_RESULT" | sha256sum | awk '{print $1}') ||
  demo_fail 'blob-mode validation result digest could not be computed'
printf '%s\n' "$BLOB_MODE_VALIDATION_RESULT"

"$SEED_SCRIPT" --check
if (( POSTGRES_TRANSITION_RESUMED == 0 )); then
  curl --fail --silent --show-error --max-time 10 \
    https://demo.teagram.io/.well-known/teagramd/client > "$TMP_DIR/public-client.json"
  cmp -s "$CLIENT_CONFIG" "$TMP_DIR/public-client.json" || demo_fail 'public client config differs from the current server identity'
else
  demo_require_postgres_config_transition_evidence "$CLIENT_CONFIG_SHA256" "$BLOB_MODE_VALIDATION_SHA256"
fi

# On a fresh wipe, seed, public identity, and full blob-mode checks run before
# the transition records their evidence. A retry compares that evidence before
# continuing, even though the public services are stopped.
# The separate tgkey volume and .env are deliberately never removed or rewritten.
# Hold the wipe lock exclusively until exit, so scheduled activity skips rather
# than posting into a reset. Wait a bounded time for an in-flight activity run;
# if it is still running, fail before anything is stopped or deleted. Session
# and rate state live outside the weekly wipe.
ACTIVITY_STATE_DIR=/var/lib/teagram-demo-activity
WIPE_LOCK="$ACTIVITY_STATE_DIR/wipe.lock"
LEGACY_ACTIVITY_LOCK="$ACTIVITY_STATE_DIR/activity.lock"
[[ -d "$ACTIVITY_STATE_DIR" && ! -L "$ACTIVITY_STATE_DIR" ]] ||
  demo_fail 'activity state directory is missing or unsafe'
WIPE_LOCK=$(demo_wipe_lock_select "$WIPE_LOCK" 0) || demo_fail 'wipe lock is missing or unsafe'
demo_wipe_take_exclusive_lock "$WIPE_LOCK" 1200 ||
  demo_fail 'timed out waiting for scheduled activity to stop'
if [[ "$WIPE_LOCK" != "$LEGACY_ACTIVITY_LOCK" ]]; then
  demo_wipe_lock_prepare "$LEGACY_ACTIVITY_LOCK" 0 ||
    demo_fail 'legacy activity lock is missing or unsafe'
  demo_wipe_take_exclusive_lock "$LEGACY_ACTIVITY_LOCK" 1200 7 ||
    demo_fail 'timed out waiting for legacy activity to stop'
fi
if (( POSTGRES_TRANSITION_RESUMED == 1 )) && [[ "$DEMO_DEPLOY_TARGET" != lima ]]; then
  demo_recover_stopped_postgres_config_transition "$POSTGRES_TRANSITION_TARGET_HASH" "$TARGET_RENDER"
fi
mapfile -t POSTGRES_IDS < <(demo_compose ps --status running -q postgres)
((${#POSTGRES_IDS[@]} == 1)) || demo_fail 'running demo database is missing or ambiguous before weekly wipe'
TARGET_POSTGRES_HASH=$(demo_compose config --hash postgres | awk '$1 == "postgres" {print $2}') ||
  demo_fail 'target PostgreSQL Compose hash could not be read before weekly wipe'
if (( POSTGRES_TRANSITION_RESUMED == 1 )); then
  [[ "$TARGET_POSTGRES_HASH" == "$POSTGRES_TRANSITION_TARGET_HASH" ]] ||
    demo_fail 'PostgreSQL Compose target changed during maintenance recovery'
fi
LIVE_POSTGRES_HASH=$(docker inspect --format '{{index .Config.Labels "com.docker.compose.config-hash"}}' \
  "${POSTGRES_IDS[0]}") || demo_fail 'live PostgreSQL Compose hash could not be read before weekly wipe'
if (( POSTGRES_TRANSITION_RESUMED == 1 )); then
  RECONCILE_POSTGRES_HEALTH=$(docker inspect --format '{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' \
    "${POSTGRES_IDS[0]}") || demo_fail 'PostgreSQL health could not be read during maintenance recovery'
  if [[ "$DEMO_DEPLOY_TARGET" != lima ]]; then
    demo_reconcile_postgres_config_transition "$LIVE_POSTGRES_HASH" "$RECONCILE_POSTGRES_HEALTH"
  fi
fi
if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
  demo_lima_require_postgres_configuration_current \
    "$TARGET_RENDER" "$TARGET_POSTGRES_HASH" "$LIVE_POSTGRES_HASH" "$POSTGRES_CONFIG_BASELINE_SHA"
else
  demo_require_postgres_configuration_current "$TARGET_RENDER" "$TARGET_POSTGRES_HASH" "$LIVE_POSTGRES_HASH"
fi
if (( POSTGRES_TRANSITION_RESUMED == 0 )); then
  POSTGRES_TRANSITION_FROM_SHA=$(demo_read_postgres_config_baseline) ||
    demo_fail 'applied PostgreSQL configuration baseline could not be read before weekly wipe'
  POSTGRES_TRANSITION_TARGET_SHA="$POSTGRES_CONFIG_BASELINE_SHA"
  POSTGRES_TRANSITION_TARGET_HASH="$TARGET_POSTGRES_HASH"
  demo_write_postgres_config_transition \
    "$POSTGRES_TRANSITION_FROM_SHA" "$POSTGRES_TRANSITION_TARGET_SHA" "$POSTGRES_TRANSITION_TARGET_HASH" \
    "$CLIENT_CONFIG_SHA256" - "$BLOB_MODE_VALIDATION_SHA256" resetting
fi

if [[ "$POSTGRES_WIPE_MODE" == reset ]]; then
  # Reset-phase retries stop public traffic again before repeating destructive
  # steps. Later phases never drop the database or delete blobs.
  if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
    demo_compose stop edge teagramd
  else
    demo_compose stop edge "$ACTIVE_SERVER"
    if [[ "$TAILNET_ENABLED" == true ]]; then
      TEAGRAM_DEV_TAILNET_ENABLED=true demo_tailnet_compose stop edge-tailnet
    fi
  fi
  # Compose healthcheck metadata changes require a new PostgreSQL container.
  # Apply them only in this database maintenance window, after public traffic is stopped.
  demo_compose up -d --wait --wait-timeout 120 postgres
  demo_write_postgres_config_baseline "$POSTGRES_TRANSITION_TARGET_SHA"
  demo_prune_deploy_backups
  demo_compose exec -T postgres dropdb -U postgres --if-exists teagram </dev/null
  demo_compose exec -T postgres createdb -U postgres teagram </dev/null
  demo_reset_seed_owner_marker
  find "$BLOB_PATH" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +
  demo_compose rm -sf migrate >/dev/null
  demo_compose up -d migrate
  demo_wait_migration demo_compose 'post-reset migrations'

  if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
    demo_lima_wipe_prepare_seed_override
    demo_seed_compose up -d --force-recreate --wait --wait-timeout 120 "$ACTIVE_SERVER"
  else
    demo_seed_compose up -d "$ACTIVE_SERVER"
  fi
  demo_prepare_seed_owner "$TMP_DIR"
  "$SEED_SCRIPT" --seed \
    --endpoint "$ACTIVE_ENDPOINT" \
    --owner-username "$DEMO_SEED_OWNER_USERNAME" \
    --owner-password-file "$DEMO_SEED_PASSWORD_FILE"
  "$SEED_SCRIPT" --verify-seed --endpoint "$ACTIVE_ENDPOINT"

  # Re-run the API seeder in the private seed lane and compare verified counts.
  "$SCRIPT_DIR/test-seed-compose.sh" "$BEFORE_GENERATION"

  # The seed and convergence checks deliberately exercise many auth flows while
  # production rate limits are relaxed. Remove only the limiter state they
  # created before the private production-config Turnstile probe runs.
  demo_compose exec -T postgres psql -v ON_ERROR_STOP=1 -U postgres -d teagram \
    -c 'DELETE FROM rate_limits; DELETE FROM send_code_ip_calls; DELETE FROM send_code_ip_phones; DELETE FROM public_send_code_ip_calls; DELETE FROM public_send_code_ip_phones;'

  # Exercise operator moderation while the public edge is stopped.
  MODERATION_SMOKE_MARKER=$(openssl rand -hex 16)
  "$SCRIPT_DIR/test-general-moderation-compose.sh" "$ACTIVE_ENDPOINT" "$MODERATION_SMOKE_MARKER"

  if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
    demo_lima_wipe_restore_server
  fi

  # Record completion before publishing the new client config. From this point,
  # retries resume publication or verification and preserve any guest writes.
  demo_write_postgres_config_transition \
    "$POSTGRES_TRANSITION_FROM_SHA" "$POSTGRES_TRANSITION_TARGET_SHA" "$POSTGRES_TRANSITION_TARGET_HASH" \
    "$CLIENT_CONFIG_SHA256" - "$BLOB_MODE_VALIDATION_SHA256" post-reset
  POSTGRES_TRANSITION_PHASE=post-reset
fi

if [[ "$POSTGRES_TRANSITION_PHASE" == verifying ||
  ( "$POSTGRES_TRANSITION_PHASE" == publishing &&
    "$CLIENT_CONFIG_SHA256" == "$POSTGRES_TRANSITION_NEXT_CLIENT_CONFIG_SHA" ) ]]; then
  [[ "$CLIENT_CONFIG_SHA256" == "$POSTGRES_TRANSITION_NEXT_CLIENT_CONFIG_SHA" ]] ||
    demo_fail 'published client config differs from the PostgreSQL maintenance transition'
  AFTER_SPKI=$(jq -er '.mtproto.rsa_spki' "$CLIENT_CONFIG")
  AFTER_GENERATION=$(jq -er '.demo.wipe_generation' "$CLIENT_CONFIG")
else
  [[ "$POSTGRES_TRANSITION_PHASE" == post-reset || "$POSTGRES_TRANSITION_PHASE" == publishing ]] ||
    demo_fail 'PostgreSQL maintenance cannot resume client publication from its recorded phase'
  demo_server_client_config "$ACTIVE_SERVER" > "$TMP_DIR/client-after-wipe.json"
  jq -e '
  .version == 1
  and .mtproto.endpoint == "demo.teagram.io:443"
  and (.mtproto.rsa_spki | type == "string" and length > 0)
  and .websocket.endpoint == "wss://demo.teagram.io/apiws"
  and .demo.guest_sign_up == true
  and (.demo.wipe_generation | type == "string" and test("^[0-9a-f]{64}$"))
  ' "$TMP_DIR/client-after-wipe.json" >/dev/null || demo_fail 'client-config lacks the approved demo wipe generation binding'
  AFTER_SPKI=$(jq -er '.mtproto.rsa_spki' "$TMP_DIR/client-after-wipe.json")
  AFTER_GENERATION=$(jq -er '.demo.wipe_generation' "$TMP_DIR/client-after-wipe.json")
  [[ "$AFTER_SPKI" == "$BEFORE_SPKI" ]] || demo_fail 'weekly wipe changed the persistent RSA identity'
  [[ "$AFTER_GENERATION" != "$BEFORE_GENERATION" ]] || demo_fail 'weekly wipe reused the previous wipe generation'
  AFTER_CLIENT_CONFIG_SHA256=$(sha256sum -- "$TMP_DIR/client-after-wipe.json" | awk '{print $1}') ||
    demo_fail 'new public client config digest could not be read'
  demo_write_postgres_config_transition \
    "$POSTGRES_TRANSITION_FROM_SHA" "$POSTGRES_TRANSITION_TARGET_SHA" "$POSTGRES_TRANSITION_TARGET_HASH" \
    "$CLIENT_CONFIG_SHA256" "$AFTER_CLIENT_CONFIG_SHA256" "$BLOB_MODE_VALIDATION_SHA256" publishing
  POSTGRES_TRANSITION_PHASE=publishing
  POSTGRES_TRANSITION_NEXT_CLIENT_CONFIG_SHA="$AFTER_CLIENT_CONFIG_SHA256"
  install -o root -g root -m 0644 "$TMP_DIR/client-after-wipe.json" "$DEMO_CLIENT_CONFIG.next"
  mv -f -- "$DEMO_CLIENT_CONFIG.next" "$DEMO_CLIENT_CONFIG"
  CLIENT_CONFIG_SHA256="$AFTER_CLIENT_CONFIG_SHA256"
fi
if [[ "$POSTGRES_TRANSITION_PHASE" != verifying ]]; then
  demo_write_postgres_config_transition \
    "$POSTGRES_TRANSITION_FROM_SHA" "$POSTGRES_TRANSITION_TARGET_SHA" "$POSTGRES_TRANSITION_TARGET_HASH" \
    "$CLIENT_CONFIG_SHA256" "$POSTGRES_TRANSITION_NEXT_CLIENT_CONFIG_SHA" \
    "$BLOB_MODE_VALIDATION_SHA256" verifying
  POSTGRES_TRANSITION_PHASE=verifying
fi
demo_prepare_tailnet_client_config
demo_compose up -d edge
if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
  demo_lima_wipe_wait_edge_health 60 || demo_fail 'Lima edge did not pass /healthz within 60 seconds after weekly wipe'
  python3 "$SCRIPT_DIR/smoke.py" --lima-compose-config "$TARGET_RENDER" "$CLIENT_CONFIG"
else
  python3 "$SCRIPT_DIR/smoke.py" "$CLIENT_CONFIG"
fi
demo_compose exec -T "$ACTIVE_SERVER" /usr/local/bin/teagramd client-config > "$TMP_DIR/client-active-after-wipe.json"
ACTIVE_SPKI=$(jq -er '.mtproto.rsa_spki' "$TMP_DIR/client-active-after-wipe.json")
[[ "$ACTIVE_SPKI" == "$AFTER_SPKI" ]] || demo_fail 'active server advertises a different RSA identity'
ACTIVE_GENERATION=$(jq -er '.demo.wipe_generation' "$TMP_DIR/client-active-after-wipe.json")
[[ "$ACTIVE_GENERATION" == "$AFTER_GENERATION" ]] || demo_fail 'active server advertises a different wipe generation'
demo_clear_postgres_config_transition
printf 'weekly wipe=verified rsa_identity=preserved blob_mount=%s\n' "$BLOB_PATH"
