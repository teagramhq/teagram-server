#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
TMP_DIR=$(mktemp -d)
trap 'rm -rf -- "$TMP_DIR"' EXIT

POSTGRES_GUARD_FUNCTION="$TMP_DIR/demo-postgres-compose-guard.sh"
POSTGRES_GUARD_TEST="$TMP_DIR/demo-postgres-compose-guard-test.sh"
POSTGRES_GUARD_FIXTURES="$TMP_DIR/postgres-compose-guard"
mkdir -p "$POSTGRES_GUARD_FIXTURES/repo/deploy/teagram-demo"
cp "$SCRIPT_DIR/postgresql.conf" "$POSTGRES_GUARD_FIXTURES/previous-postgresql.conf"
cp "$POSTGRES_GUARD_FIXTURES/previous-postgresql.conf" \
  "$POSTGRES_GUARD_FIXTURES/repo/deploy/teagram-demo/postgresql.conf"
cp "$POSTGRES_GUARD_FIXTURES/previous-postgresql.conf" \
  "$POSTGRES_GUARD_FIXTURES/changed-postgresql.conf"
printf '\n# fixture drift\n' >> "$POSTGRES_GUARD_FIXTURES/changed-postgresql.conf"
sed -n '/^demo_read_postgres_config_baseline() {$/,/^}/p; /^demo_write_postgres_config_baseline() {$/,/^}/p; /^demo_read_postgres_config_transition() {$/,/^}/p; /^demo_write_postgres_config_transition() {$/,/^}/p; /^demo_require_no_pending_postgres_config_transition() {$/,/^}/p; /^demo_require_postgres_config_transition_evidence() {$/,/^}/p; /^demo_postgres_config_transition_wipe_mode() {$/,/^}/p; /^demo_recover_stopped_postgres_config_transition() {$/,/^}/p; /^demo_clear_postgres_config_transition() {$/,/^}/p; /^demo_reconcile_postgres_config_transition() {$/,/^}/p; /^demo_require_postgres_configuration_current() {$/,/^}/p' \
  "$SCRIPT_DIR/demo-common.sh" > "$POSTGRES_GUARD_FUNCTION"
jq -n '
  {services: {postgres: {
    image: "mirror.gcr.io/library/postgres:18-alpine@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    platform: "linux/amd64",
    environment: {POSTGRES_PASSWORD: "fixture", POSTGRES_DB: "teagram"},
    volumes: [{type: "volume", source: "pgdata", target: "/var/lib/postgresql"}],
    healthcheck: {test: ["CMD-SHELL", "pg_isready -U postgres -d teagram"]}
  }},
  volumes: {pgdata: {name: "teagram-demo_pgdata"}},
  networks: {backend: {
    name: "teagram-demo_backend",
    internal: true,
    ipam: {config: [{subnet: "198.18.130.0/24", ip_range: "198.18.130.128/26"}]}
  }}}
' > "$POSTGRES_GUARD_FIXTURES/previous.json"
jq '.services.postgres.healthcheck.test = ["CMD-SHELL", "pg_isready -h 127.0.0.1 -U postgres -d teagram"]' \
  "$POSTGRES_GUARD_FIXTURES/previous.json" > "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json"
jq '.volumes.unrelated = {name: "unrelated-volume"} |
  .networks.observability = {name: "observability"}' \
  "$POSTGRES_GUARD_FIXTURES/previous.json" > "$POSTGRES_GUARD_FIXTURES/equal-hash-unrelated-resources.json"
jq '.volumes.pgdata.name = "replacement-pgdata"' \
  "$POSTGRES_GUARD_FIXTURES/previous.json" > "$POSTGRES_GUARD_FIXTURES/equal-hash-pgdata-change.json"
jq '.networks.backend.name = "replacement-backend"' \
  "$POSTGRES_GUARD_FIXTURES/previous.json" > "$POSTGRES_GUARD_FIXTURES/equal-hash-backend-change.json"
cp "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json" \
  "$POSTGRES_GUARD_FIXTURES/new-previous.json"
jq '.services.postgres.image = "postgres:19-alpine"' \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json" > "$POSTGRES_GUARD_FIXTURES/image-change.json"
jq '.services.postgres.volumes[0].source = "replacement-pgdata"' \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json" > "$POSTGRES_GUARD_FIXTURES/volume-change.json"
jq '.volumes.pgdata.name = "replacement-pgdata"' \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json" > "$POSTGRES_GUARD_FIXTURES/volume-name-change.json"
jq '.networks.backend.name = "replacement-backend"' \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json" > "$POSTGRES_GUARD_FIXTURES/network-change.json"
cat > "$POSTGRES_GUARD_TEST" <<'BASH'
set -Eeuo pipefail
source "$POSTGRES_GUARD_FUNCTION"
TMP_DIR="$POSTGRES_GUARD_FIXTURES/tmp"
mkdir -p "$TMP_DIR"
DEMO_REPO_ROOT="$POSTGRES_GUARD_FIXTURES/repo"
DEMO_STATE_DIR="$POSTGRES_GUARD_FIXTURES/state"
DEMO_POSTGRES_CONFIG_BASELINE_FILE="$DEMO_STATE_DIR/postgres-config-baseline.sha"
DEMO_POSTGRES_CONFIG_TRANSITION_FILE="$DEMO_STATE_DIR/postgres-config-transition"
mkdir -p "$DEMO_STATE_DIR"
OLD_SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
NEW_SHA=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
PREV_SHA=$OLD_SHA
OLD_HASH=$(printf '1%.0s' {1..64})
NEW_HASH=$(printf '2%.0s' {1..64})
TARGET_HASH=$(printf '2%.0s' {1..64})
DRIFT_HASH=$(printf '3%.0s' {1..64})
CLIENT_CONFIG_SHA=$(printf '4%.0s' {1..64})
BLOB_VALIDATION_SHA=$(printf '5%.0s' {1..64})
CHANGED_CLIENT_CONFIG_SHA=$(printf '6%.0s' {1..64})
CHANGED_BLOB_VALIDATION_SHA=$(printf '7%.0s' {1..64})
LIVE_HASH=$OLD_HASH
demo_fail() { printf 'fixture failure: %s\n' "$1" >&2; return 1; }
chown() { :; }
stat() {
  local output
  output=$(command stat "$@") || return
  if [[ "$*" == *'%u:%a'* ]]; then output="0:${output#*:}"; fi
  printf '%s\n' "$output"
}
git() {
  case "$*" in
    "-C $DEMO_REPO_ROOT show $OLD_SHA:docker-compose.yml") printf 'old-baseline\n' ;;
    "-C $DEMO_REPO_ROOT show $NEW_SHA:docker-compose.yml") printf 'new-baseline\n' ;;
    "-C $DEMO_REPO_ROOT show $OLD_SHA:deploy/teagram-demo/postgresql.conf"|\
    "-C $DEMO_REPO_ROOT show $NEW_SHA:deploy/teagram-demo/postgresql.conf")
      cat "$POSTGRES_GUARD_FIXTURES/previous-postgresql.conf"
      ;;
    *) return 1 ;;
  esac
}
demo_compose_with_file() {
  local compose_file="$1" baseline
  shift
  [[ "$compose_file" == "$TMP_DIR/applied-postgres-docker-compose.yml" ||
    "$compose_file" == "$TMP_DIR/previous-docker-compose.yml" ||
    "$compose_file" == "$TMP_DIR/pending-postgres-docker-compose.yml" ]] || return 1
  baseline=$(<"$compose_file")
  case "$*" in
    'config --format json')
      case "$baseline" in
        old-baseline) cat "$POSTGRES_GUARD_FIXTURES/previous.json" ;;
        new-baseline) cat "$POSTGRES_GUARD_FIXTURES/new-previous.json" ;;
        *) return 1 ;;
      esac
      ;;
    'config --hash postgres')
      case "$baseline" in
        old-baseline) printf 'postgres %s\n' "$OLD_HASH" ;;
        new-baseline) printf 'postgres %s\n' "$NEW_HASH" ;;
        *) return 1 ;;
      esac
      ;;
    *) return 1 ;;
  esac
}

WIPE_COMPOSE_CALLS="$POSTGRES_GUARD_FIXTURES/wipe-compose-calls"
WIPE_EXPECTED_BASELINE="$OLD_SHA"
MOCK_POSTGRES_ID=postgres-running
MOCK_POSTGRES_HASH=$OLD_HASH
MOCK_POSTGRES_RUNNING=true
MOCK_POSTGRES_HEALTH=healthy
MOCK_COMPOSE_POSTGRES_HASH=$TARGET_HASH
MOCK_INTERRUPT_BEFORE_POSTGRES_START=false
MOCK_PAIR_MODE=false
MOCK_ALL_POSTGRES_IDS=(postgres-running)
MOCK_RUNNING_POSTGRES_IDS=(postgres-running)
MOCK_DOCKER_CALLS="$POSTGRES_GUARD_FIXTURES/docker-calls"
declare -A MOCK_PAIR_HASH_BY_ID=()
declare -A MOCK_PAIR_RUNNING_BY_ID=()
declare -A MOCK_PAIR_HEALTH_BY_ID=()
declare -A MOCK_PAIR_VOLUME_BY_ID=()
declare -A MOCK_PAIR_NAME_BY_ID=()
demo_compose() {
  printf '%s\n' "$*" >> "$WIPE_COMPOSE_CALLS"
  case "$*" in
    'ps -a -q postgres')
      ((${#MOCK_ALL_POSTGRES_IDS[@]} == 0)) || printf '%s\n' "${MOCK_ALL_POSTGRES_IDS[@]}"
      return 0
      ;;
    'ps --status running -q postgres')
      ((${#MOCK_RUNNING_POSTGRES_IDS[@]} == 0)) || printf '%s\n' "${MOCK_RUNNING_POSTGRES_IDS[@]}"
      return 0
      ;;
    'config --hash postgres')
      printf 'postgres %s\n' "$MOCK_COMPOSE_POSTGRES_HASH"
      return 0
      ;;
  esac
  if [[ "$1" == stop && ! -f "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" ]]; then
    printf 'weekly wipe stopped traffic before recording the PostgreSQL transition\n' >&2
    return 1
  fi
  if [[ "$*" == 'up -d --wait --wait-timeout 120 postgres' &&
    "$(<"$DEMO_POSTGRES_CONFIG_BASELINE_FILE")" != "$WIPE_EXPECTED_BASELINE" ]]; then
    printf 'weekly wipe advanced the PostgreSQL baseline before applying it\n' >&2
    return 1
  fi
  if [[ "$*" == 'up -d --wait --wait-timeout 120 postgres' ]]; then
    if [[ "$MOCK_INTERRUPT_BEFORE_POSTGRES_START" == true ]]; then
      MOCK_POSTGRES_ID=postgres-stopped-replacement
      MOCK_POSTGRES_HASH=$TARGET_HASH
      MOCK_POSTGRES_RUNNING=false
      MOCK_POSTGRES_HEALTH=starting
      MOCK_ALL_POSTGRES_IDS=("$MOCK_POSTGRES_ID")
      MOCK_RUNNING_POSTGRES_IDS=()
    else
      LIVE_HASH=$NEW_HASH
      MOCK_POSTGRES_HASH=$NEW_HASH
      MOCK_ALL_POSTGRES_IDS=("$MOCK_POSTGRES_ID")
      MOCK_RUNNING_POSTGRES_IDS=("$MOCK_POSTGRES_ID")
    fi
  fi
}
docker() {
  printf '%s\n' "$*" >> "$MOCK_DOCKER_CALLS"
  if [[ "$1" == inspect && "$2" == --format ]]; then
    local container_id="$4"
    if [[ "$MOCK_PAIR_MODE" == true ]]; then
      case "$3" in
        '{{.State.Running}}') printf '%s\n' "${MOCK_PAIR_RUNNING_BY_ID[$container_id]:-}" ;;
        '{{index .Config.Labels "com.docker.compose.config-hash"}}')
          printf '%s\n' "${MOCK_PAIR_HASH_BY_ID[$container_id]:-}"
          ;;
        '{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}')
          printf '%s\n' "${MOCK_PAIR_HEALTH_BY_ID[$container_id]:-}"
          ;;
        '{{range .Mounts}}{{if eq .Destination "/var/lib/postgresql"}}{{.Type}} {{.Name}}{{end}}{{end}}')
          printf '%s\n' "${MOCK_PAIR_VOLUME_BY_ID[$container_id]:-}"
          ;;
        '{{.Name}}') printf '/%s\n' "${MOCK_PAIR_NAME_BY_ID[$container_id]:-}" ;;
        *) return 1 ;;
      esac
    else
      [[ "$container_id" == "$MOCK_POSTGRES_ID" ]] || return 1
      case "$3" in
        '{{.State.Running}}') printf '%s\n' "$MOCK_POSTGRES_RUNNING" ;;
        '{{index .Config.Labels "com.docker.compose.config-hash"}}') printf '%s\n' "$MOCK_POSTGRES_HASH" ;;
        '{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}') printf '%s\n' "$MOCK_POSTGRES_HEALTH" ;;
        '{{range .Mounts}}{{if eq .Destination "/var/lib/postgresql"}}{{.Type}} {{.Name}}{{end}}{{end}}')
          printf '%s\n' 'volume teagram-demo_pgdata'
          ;;
        '{{.Name}}') printf '%s\n' '/teagram-demo_postgres_1' ;;
        *) return 1 ;;
      esac
    fi
  elif [[ "$MOCK_PAIR_MODE" == true && "$1" == stop && "$2" == --time && "$3" == 120 ]]; then
    MOCK_PAIR_RUNNING_BY_ID[$4]=false
    MOCK_PAIR_HEALTH_BY_ID[$4]=stopped
    MOCK_RUNNING_POSTGRES_IDS=()
  elif [[ "$MOCK_PAIR_MODE" == true && "$1" == rm ]]; then
    local container_id="$2"
    local -a remaining_ids=()
    local existing_id
    for existing_id in "${MOCK_ALL_POSTGRES_IDS[@]}"; do
      [[ "$existing_id" == "$container_id" ]] || remaining_ids+=("$existing_id")
    done
    MOCK_ALL_POSTGRES_IDS=("${remaining_ids[@]}")
    remaining_ids=()
    for existing_id in "${MOCK_RUNNING_POSTGRES_IDS[@]}"; do
      [[ "$existing_id" == "$container_id" ]] || remaining_ids+=("$existing_id")
    done
    MOCK_RUNNING_POSTGRES_IDS=("${remaining_ids[@]}")
    unset "MOCK_PAIR_HASH_BY_ID[$container_id]" "MOCK_PAIR_RUNNING_BY_ID[$container_id]" \
      "MOCK_PAIR_HEALTH_BY_ID[$container_id]" "MOCK_PAIR_VOLUME_BY_ID[$container_id]" \
      "MOCK_PAIR_NAME_BY_ID[$container_id]"
  elif [[ "$MOCK_PAIR_MODE" == true && "$1" == rename ]]; then
    MOCK_PAIR_NAME_BY_ID[$2]="$3"
  elif [[ "$1" == start ]]; then
    if [[ "$MOCK_PAIR_MODE" == true ]]; then
      MOCK_PAIR_RUNNING_BY_ID[$2]=true
      MOCK_PAIR_HEALTH_BY_ID[$2]=healthy
      MOCK_RUNNING_POSTGRES_IDS=("$2")
    else
      MOCK_POSTGRES_RUNNING=true
      MOCK_POSTGRES_HEALTH=healthy
      MOCK_RUNNING_POSTGRES_IDS=("$MOCK_POSTGRES_ID")
    fi
  else
    return 1
  fi
}
demo_wipe_apply_postgres() {
  local target_render="$1" target_hash="$2" live_hash="$3" baseline_sha="$4"
  local client_config_sha="$5" blob_validation_sha="$6" interrupt_after_up="${7:-false}" previous_baseline
  if [[ -e "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" ]]; then
    demo_require_postgres_config_transition_evidence "$client_config_sha" "$blob_validation_sha" || return 1
  fi
  demo_reconcile_postgres_config_transition "$live_hash" healthy || return 1
  demo_require_postgres_configuration_current "$target_render" "$target_hash" "$live_hash" || return 1
  previous_baseline=$(demo_read_postgres_config_baseline) || return 1
  demo_write_postgres_config_transition "$previous_baseline" "$baseline_sha" "$target_hash" \
    "$client_config_sha" - "$blob_validation_sha"
  demo_compose stop edge teagramd
  demo_compose up -d --wait --wait-timeout 120 postgres
  [[ "$interrupt_after_up" != true ]] || return 75
  demo_write_postgres_config_baseline "$baseline_sha"
  demo_compose exec -T postgres dropdb -U postgres --if-exists teagram
}

demo_require_postgres_configuration_current \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json" "$TARGET_HASH" "$LIVE_HASH" "$PREV_SHA" \
  > "$POSTGRES_GUARD_FIXTURES/accepted.log"
grep -Fq 'passes the last-applied configuration guard' "$POSTGRES_GUARD_FIXTURES/accepted.log"
[[ "$(<"$DEMO_POSTGRES_CONFIG_BASELINE_FILE")" == "$OLD_SHA" ]] || {
  printf 'first healthcheck-only rollout did not preserve the applied PostgreSQL baseline\n' >&2
  exit 1
}

demo_require_postgres_configuration_current \
  "$POSTGRES_GUARD_FIXTURES/equal-hash-unrelated-resources.json" "$OLD_HASH" "$LIVE_HASH" \
  > "$POSTGRES_GUARD_FIXTURES/equal-hash-unrelated-resources.log"
grep -Fq 'passes the last-applied configuration guard' \
  "$POSTGRES_GUARD_FIXTURES/equal-hash-unrelated-resources.log"

for equal_hash_drift in equal-hash-pgdata-change equal-hash-backend-change; do
  if demo_require_postgres_configuration_current \
    "$POSTGRES_GUARD_FIXTURES/$equal_hash_drift.json" "$OLD_HASH" "$LIVE_HASH" \
    > /dev/null 2>&1; then
    printf 'PostgreSQL %s bypassed the equal-hash deployment guard\n' "$equal_hash_drift" >&2
    exit 1
  fi
done

PREV_SHA=$NEW_SHA
demo_require_postgres_configuration_current \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json" "$TARGET_HASH" "$LIVE_HASH" \
  > "$POSTGRES_GUARD_FIXTURES/second-rollout.log"
grep -Fq 'passes the last-applied configuration guard' "$POSTGRES_GUARD_FIXTURES/second-rollout.log"
[[ "$(<"$DEMO_POSTGRES_CONFIG_BASELINE_FILE")" == "$OLD_SHA" ]] || {
  printf 'second rollout advanced the PostgreSQL baseline before maintenance\n' >&2
  exit 1
}

for refused_config in image-change volume-change; do
  : > "$WIPE_COMPOSE_CALLS"
  if demo_wipe_apply_postgres \
    "$POSTGRES_GUARD_FIXTURES/$refused_config.json" "$TARGET_HASH" "$LIVE_HASH" "$NEW_SHA" \
    "$CLIENT_CONFIG_SHA" "$BLOB_VALIDATION_SHA"; then
    printf 'weekly wipe accepted the refused PostgreSQL %s change\n' "$refused_config" >&2
    exit 1
  fi
  if grep -Fq 'up -d --wait --wait-timeout 120 postgres' "$WIPE_COMPOSE_CALLS" ||
    grep -Fq 'stop edge teagramd' "$WIPE_COMPOSE_CALLS"; then
    printf 'weekly wipe stopped traffic or recreated PostgreSQL for refused %s change\n' "$refused_config" >&2
    exit 1
  fi
  [[ "$(<"$DEMO_POSTGRES_CONFIG_BASELINE_FILE")" == "$OLD_SHA" ]] || {
    printf 'weekly wipe advanced the PostgreSQL baseline for refused %s change\n' "$refused_config" >&2
    exit 1
  }
done

for changed_config in image-change volume-change volume-name-change network-change; do
  if demo_require_postgres_configuration_current \
    "$POSTGRES_GUARD_FIXTURES/$changed_config.json" "$TARGET_HASH" "$LIVE_HASH" \
    > /dev/null 2>&1; then
    printf 'PostgreSQL %s change bypassed the deployment guard\n' "$changed_config" >&2
    exit 1
  fi
done

cp "$POSTGRES_GUARD_FIXTURES/changed-postgresql.conf" \
  "$DEMO_REPO_ROOT/deploy/teagram-demo/postgresql.conf"
if demo_require_postgres_configuration_current \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json" "$TARGET_HASH" "$LIVE_HASH" \
  > /dev/null 2>&1; then
  printf 'PostgreSQL configuration file change bypassed the deployment guard\n' >&2
  exit 1
fi
if demo_require_postgres_configuration_current \
  "$POSTGRES_GUARD_FIXTURES/equal-hash-unrelated-resources.json" "$OLD_HASH" "$LIVE_HASH" \
  > /dev/null 2>&1; then
  printf 'PostgreSQL configuration file change bypassed the equal-hash guard\n' >&2
  exit 1
fi
cp "$POSTGRES_GUARD_FIXTURES/previous-postgresql.conf" \
  "$DEMO_REPO_ROOT/deploy/teagram-demo/postgresql.conf"

if demo_require_postgres_configuration_current \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json" "$TARGET_HASH" "$DRIFT_HASH" \
  > /dev/null 2>&1; then
  printf 'PostgreSQL live drift bypassed the deployment guard\n' >&2
  exit 1
fi

LIVE_HASH=$OLD_HASH
: > "$WIPE_COMPOSE_CALLS"
demo_wipe_apply_postgres \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json" "$TARGET_HASH" "$LIVE_HASH" "$NEW_SHA" \
  "$CLIENT_CONFIG_SHA" "$BLOB_VALIDATION_SHA"
grep -Fq 'stop edge teagramd' "$WIPE_COMPOSE_CALLS"
grep -Fq 'up -d --wait --wait-timeout 120 postgres' "$WIPE_COMPOSE_CALLS"
[[ -f "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" ]] || {
  printf 'successful PostgreSQL update cleared its transition before the wipe finished\n' >&2
  exit 1
}
[[ "$(<"$DEMO_POSTGRES_CONFIG_BASELINE_FILE")" == "$NEW_SHA" ]] || {
  printf 'maintenance did not advance the applied PostgreSQL baseline\n' >&2
  exit 1
}
demo_clear_postgres_config_transition

demo_write_postgres_config_baseline "$OLD_SHA"
LIVE_HASH=$OLD_HASH
MOCK_INTERRUPT_BEFORE_POSTGRES_START=true
: > "$WIPE_COMPOSE_CALLS"
if demo_wipe_apply_postgres \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json" "$TARGET_HASH" "$LIVE_HASH" "$NEW_SHA" \
  "$CLIENT_CONFIG_SHA" "$BLOB_VALIDATION_SHA" true; then
  printf 'interrupted maintenance unexpectedly wrote the PostgreSQL baseline\n' >&2
  exit 1
fi
MOCK_INTERRUPT_BEFORE_POSTGRES_START=false
[[ "$MOCK_POSTGRES_RUNNING" == false && "$MOCK_POSTGRES_HASH" == "$TARGET_HASH" &&
  "$(<"$DEMO_POSTGRES_CONFIG_BASELINE_FILE")" == "$OLD_SHA" &&
  -f "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" ]] || {
  printf 'interrupted maintenance did not retain its stopped PostgreSQL replacement\n' >&2
  exit 1
}
demo_recover_stopped_postgres_config_transition "$TARGET_HASH" \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json"
grep -Fqx 'start postgres-stopped-replacement' "$MOCK_DOCKER_CALLS"
[[ "$MOCK_POSTGRES_ID" == postgres-stopped-replacement && "$MOCK_POSTGRES_RUNNING" == true &&
  "$MOCK_POSTGRES_HASH" == "$TARGET_HASH" && "$MOCK_POSTGRES_HEALTH" == healthy ]] || {
  printf 'maintenance recovery did not start and verify the approved stopped PostgreSQL replacement\n' >&2
  exit 1
}

demo_write_postgres_config_baseline "$NEW_SHA"
MOCK_POSTGRES_RUNNING=false
MOCK_POSTGRES_HEALTH=starting
MOCK_RUNNING_POSTGRES_IDS=()
: > "$MOCK_DOCKER_CALLS"
demo_recover_stopped_postgres_config_transition "$TARGET_HASH" \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json"
grep -Fqx 'start postgres-stopped-replacement' "$MOCK_DOCKER_CALLS"
[[ "$MOCK_POSTGRES_RUNNING" == true && "$MOCK_POSTGRES_HASH" == "$TARGET_HASH" &&
  "$MOCK_POSTGRES_HEALTH" == healthy ]] || {
  printf 'maintenance recovery did not start the stopped PostgreSQL container when applied and pending hashes matched\n' >&2
  exit 1
}
demo_write_postgres_config_baseline "$OLD_SHA"

setup_mock_postgres_replacement_pair() {
  MOCK_PAIR_MODE=true
  MOCK_ALL_POSTGRES_IDS=(postgres-applied postgres-pending)
  MOCK_RUNNING_POSTGRES_IDS=(postgres-applied)
  MOCK_PAIR_HASH_BY_ID[postgres-applied]=$OLD_HASH
  MOCK_PAIR_HASH_BY_ID[postgres-pending]=$TARGET_HASH
  MOCK_PAIR_RUNNING_BY_ID[postgres-applied]=true
  MOCK_PAIR_RUNNING_BY_ID[postgres-pending]=false
  MOCK_PAIR_HEALTH_BY_ID[postgres-applied]=healthy
  MOCK_PAIR_HEALTH_BY_ID[postgres-pending]=starting
  MOCK_PAIR_VOLUME_BY_ID[postgres-applied]='volume teagram-demo_pgdata'
  MOCK_PAIR_VOLUME_BY_ID[postgres-pending]='volume teagram-demo_pgdata'
  MOCK_PAIR_NAME_BY_ID[postgres-applied]=teagram-demo_postgres_1
  MOCK_PAIR_NAME_BY_ID[postgres-pending]=abcdef012345_teagram-demo_postgres_1
}

setup_mock_postgres_replacement_pair
: > "$MOCK_DOCKER_CALLS"
demo_recover_stopped_postgres_config_transition "$TARGET_HASH" \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json"
PAIR_START_LINE=$(grep -nFx 'start postgres-pending' "$MOCK_DOCKER_CALLS" | cut -d: -f1)
PAIR_REMOVE_LINE=$(grep -nFx 'rm postgres-applied' "$MOCK_DOCKER_CALLS" | cut -d: -f1)
grep -Fqx 'stop --time 120 postgres-applied' "$MOCK_DOCKER_CALLS"
grep -Fqx 'rm postgres-applied' "$MOCK_DOCKER_CALLS"
grep -Fqx 'rename postgres-pending teagram-demo_postgres_1' "$MOCK_DOCKER_CALLS"
grep -Fqx 'start postgres-pending' "$MOCK_DOCKER_CALLS"
[[ "$PAIR_START_LINE" -lt "$PAIR_REMOVE_LINE" ]] || {
  printf 'maintenance recovery removed the applied container before the replacement was healthy\n' >&2
  exit 1
}
[[ "${#MOCK_ALL_POSTGRES_IDS[@]}" == 1 && "${MOCK_ALL_POSTGRES_IDS[0]}" == postgres-pending &&
  "${#MOCK_RUNNING_POSTGRES_IDS[@]}" == 1 && "${MOCK_RUNNING_POSTGRES_IDS[0]}" == postgres-pending &&
  "${MOCK_PAIR_HASH_BY_ID[postgres-pending]}" == "$TARGET_HASH" &&
  "${MOCK_PAIR_RUNNING_BY_ID[postgres-pending]}" == true &&
  "${MOCK_PAIR_HEALTH_BY_ID[postgres-pending]}" == healthy &&
  "${MOCK_PAIR_VOLUME_BY_ID[postgres-pending]}" == 'volume teagram-demo_pgdata' &&
  "${MOCK_PAIR_NAME_BY_ID[postgres-pending]}" == teagram-demo_postgres_1 ]] || {
  printf 'maintenance recovery did not promote the approved replacement on the existing data volume\n' >&2
  exit 1
}

setup_mock_postgres_replacement_pair
MOCK_PAIR_VOLUME_BY_ID[postgres-pending]='volume replacement_pgdata'
: > "$MOCK_DOCKER_CALLS"
if demo_recover_stopped_postgres_config_transition "$TARGET_HASH" \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json"; then
  printf 'maintenance recovery accepted a PostgreSQL replacement on a different data volume\n' >&2
  exit 1
fi
if grep -Eq '^(stop|rm|rename|start) ' "$MOCK_DOCKER_CALLS"; then
  printf 'maintenance recovery changed containers before rejecting a different data volume\n' >&2
  exit 1
fi

setup_mock_postgres_replacement_pair
MOCK_PAIR_HASH_BY_ID[postgres-pending]=$DRIFT_HASH
: > "$MOCK_DOCKER_CALLS"
if demo_recover_stopped_postgres_config_transition "$TARGET_HASH" \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json"; then
  printf 'maintenance recovery accepted a pair outside the applied and pending configurations\n' >&2
  exit 1
fi
if grep -Eq '^(stop|rm|rename|start) ' "$MOCK_DOCKER_CALLS"; then
  printf 'maintenance recovery changed containers before rejecting an unapproved pair\n' >&2
  exit 1
fi
MOCK_PAIR_MODE=false
MOCK_POSTGRES_ID=postgres-stopped-replacement
MOCK_POSTGRES_HASH=$TARGET_HASH
MOCK_POSTGRES_RUNNING=true
MOCK_POSTGRES_HEALTH=healthy
MOCK_ALL_POSTGRES_IDS=("$MOCK_POSTGRES_ID")
MOCK_RUNNING_POSTGRES_IDS=("$MOCK_POSTGRES_ID")
LIVE_HASH=$NEW_HASH
: > "$WIPE_COMPOSE_CALLS"
if demo_wipe_apply_postgres \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json" "$TARGET_HASH" "$LIVE_HASH" "$NEW_SHA" \
  "$CHANGED_CLIENT_CONFIG_SHA" "$BLOB_VALIDATION_SHA"; then
  printf 'resumed weekly wipe accepted a changed public client identity\n' >&2
  exit 1
fi
if grep -Fq 'dropdb -U postgres --if-exists teagram' "$WIPE_COMPOSE_CALLS"; then
  printf 'resumed weekly wipe dropped the database after client identity changed\n' >&2
  exit 1
fi
[[ "$LIVE_HASH" == "$NEW_HASH" && "$(<"$DEMO_POSTGRES_CONFIG_BASELINE_FILE")" == "$OLD_SHA" &&
  -f "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" ]] || {
  printf 'resumed weekly wipe changed PostgreSQL state after client identity mismatch\n' >&2
  exit 1
}
: > "$WIPE_COMPOSE_CALLS"
if demo_wipe_apply_postgres \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json" "$TARGET_HASH" "$LIVE_HASH" "$NEW_SHA" \
  "$CLIENT_CONFIG_SHA" "$CHANGED_BLOB_VALIDATION_SHA"; then
  printf 'resumed weekly wipe accepted changed blob-mode validation\n' >&2
  exit 1
fi
if grep -Fq 'dropdb -U postgres --if-exists teagram' "$WIPE_COMPOSE_CALLS"; then
  printf 'resumed weekly wipe dropped the database after blob-mode validation changed\n' >&2
  exit 1
fi
demo_write_postgres_config_transition "$OLD_SHA" "$NEW_SHA" "$TARGET_HASH" \
  "$CLIENT_CONFIG_SHA" "$CHANGED_CLIENT_CONFIG_SHA" "$BLOB_VALIDATION_SHA" publishing
demo_require_postgres_config_transition_evidence "$CHANGED_CLIENT_CONFIG_SHA" "$BLOB_VALIDATION_SHA"
demo_reconcile_postgres_config_transition "$LIVE_HASH" healthy
[[ "$(<"$DEMO_POSTGRES_CONFIG_BASELINE_FILE")" == "$NEW_SHA" &&
  -f "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" ]] || {
  printf 'retry did not reconcile the replaced PostgreSQL configuration safely\n' >&2
  exit 1
}
demo_require_postgres_configuration_current \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json" "$TARGET_HASH" "$LIVE_HASH"
WIPE_EXPECTED_BASELINE=$NEW_SHA
: > "$WIPE_COMPOSE_CALLS"
demo_wipe_apply_postgres \
  "$POSTGRES_GUARD_FIXTURES/healthcheck-only.json" "$TARGET_HASH" "$LIVE_HASH" "$NEW_SHA" \
  "$CLIENT_CONFIG_SHA" "$BLOB_VALIDATION_SHA"
grep -Fq 'up -d --wait --wait-timeout 120 postgres' "$WIPE_COMPOSE_CALLS"
demo_clear_postgres_config_transition
[[ ! -e "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" ]] || {
  printf 'completed maintenance left a pending PostgreSQL transition\n' >&2
  exit 1
}

BASH
env POSTGRES_GUARD_FUNCTION="$POSTGRES_GUARD_FUNCTION" \
  POSTGRES_GUARD_FIXTURES="$POSTGRES_GUARD_FIXTURES" \
  bash "$POSTGRES_GUARD_TEST"

