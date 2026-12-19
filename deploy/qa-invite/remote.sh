#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

readonly REPO_ROOT=${QA_INVITE_REPO_ROOT:-}
readonly STATE_DIR=${QA_INVITE_STATE_DIR:-/opt/teagram-demo/.state/qa-invite}
readonly ENV_FILE=$STATE_DIR/.env
readonly TLS_DIR=$STATE_DIR/tls
readonly TLS_IDENTITY_DIR=$TLS_DIR/identity
# shellcheck disable=SC2034 # Consumed by the sourced TLS helper.
readonly TLS_PRIVATE_DIR=$TLS_IDENTITY_DIR/private
readonly TLS_PUBLIC_DIR=$TLS_IDENTITY_DIR/public
readonly CLIENT_DIR=$STATE_DIR/client
readonly CLIENT_CONFIG=$CLIENT_DIR/teagram-config.json
readonly ACCOUNT_DIR=$STATE_DIR/accounts
readonly BACKUP_DIR=$STATE_DIR/backups
readonly RUNTIME_TMP_DIR=$STATE_DIR/tmp
readonly COMPOSE_FILE=$REPO_ROOT/docker-compose.yml
readonly IMAGE_REPOSITORY=registry.tailaa4918.ts.net/teagram-server/teagram-server-demo
readonly LEGACY_IMAGE_REPOSITORY=ghcr.io/teagramhq/teagram-server-demo
readonly HOST_ADDRESS=10.96.46.70
readonly HOST_NAME=teagram-demo.incus
readonly WEB_CLIENT_DIR=/opt/teagram-demo/.state/teagram-demo/public-client
TEMP_FILES=()
TEMP_DIRS=()

fail() {
  printf 'qa-invite: %s\n' "$1" >&2
  exit 1
}

cleanup() {
  local path
  for path in "${TEMP_FILES[@]}"; do
    [[ -n "$path" ]] && rm -f -- "$path"
  done
  for path in "${TEMP_DIRS[@]}"; do
    [[ -n "$path" ]] && rm -rf -- "$path"
  done
}
trap cleanup EXIT

valid_sha() { [[ "$1" =~ ^[0-9a-f]{40}$ ]]; }
valid_digest() { [[ "$1" =~ ^sha256:[0-9a-f]{64}$ ]]; }
valid_name() { [[ "$1" =~ ^[A-Za-z][A-Za-z0-9_]{1,31}$ ]]; }
valid_image_ref() {
  local image_ref=$1 repository digest
  if [[ "$image_ref" == "$IMAGE_REPOSITORY@"* ]]; then
    repository=$IMAGE_REPOSITORY
  elif [[ "$image_ref" == "$LEGACY_IMAGE_REPOSITORY@"* ]]; then
    repository=$LEGACY_IMAGE_REPOSITORY
  else
    return 1
  fi
  digest=${image_ref#"$repository@"}
  valid_digest "$digest"
}

[[ -n "$REPO_ROOT" && -f "$COMPOSE_FILE" && ! -L "$COMPOSE_FILE" ]] || fail 'reviewed Compose files are unavailable'
[[ "$(id -u)" -eq 0 ]] || fail 'must run through the restricted demo deploy command'
[[ ! -L /opt/teagram-demo/.state && ! -L "$STATE_DIR" && ! -L "$ACCOUNT_DIR" &&
  ! -L "$BACKUP_DIR" && ! -L "$RUNTIME_TMP_DIR" ]] ||
  fail 'qa-invite state path is unsafe'
install -d -o root -g root -m 0700 "$STATE_DIR" "$ACCOUNT_DIR" "$BACKUP_DIR"
[[ "$(stat -c '%u:%a' "$STATE_DIR")" == '0:700' ]] || fail 'qa-invite state directory must be root-only'

env_value() {
  local key=$1
  awk -F= -v key="$key" '$1 == key { sub(/^[^=]*=/, ""); print; found++ } END { if (found != 1) exit 1 }' "$ENV_FILE"
}

validate_env() {
  local count image_ref bind state_dir
  count=$(awk 'NF { count++ } END { print count+0 }' "$ENV_FILE")
  [[ "$count" == 5 ]] || fail 'private env file has an unexpected variable set'
  awk -F= '
    BEGIN {
      allowed["POSTGRES_PASSWORD"]=1
      allowed["TG_AUTHKEY_ENC_KEY"]=1
      allowed["TEAGRAM_QA_INVITE_IMAGE_REF"]=1
      allowed["TEAGRAM_QA_INVITE_BIND_ADDRESS"]=1
      allowed["TEAGRAM_QA_INVITE_STATE_DIR"]=1
    }
    NF != 2 || !allowed[$1] || seen[$1]++ { bad=1 }
    NF == 2 && allowed[$1] { count++ }
    END { if (bad || count != 5) exit 1 }
  ' "$ENV_FILE" || fail 'private env file is malformed'
  image_ref=$(env_value TEAGRAM_QA_INVITE_IMAGE_REF) || fail 'private env file is malformed'
  bind=$(env_value TEAGRAM_QA_INVITE_BIND_ADDRESS) || fail 'private env file is malformed'
  state_dir=$(env_value TEAGRAM_QA_INVITE_STATE_DIR) || fail 'private env file is malformed'
  [[ "$bind" == "$HOST_ADDRESS" && "$state_dir" == "$STATE_DIR" ]] ||
    fail 'private env file contains an invalid endpoint or image reference'
  valid_image_ref "$image_ref" || fail 'private env file contains an invalid endpoint or image reference'
  local postgres_password authkey_enc_key
  postgres_password=$(env_value POSTGRES_PASSWORD) || fail 'private env file is malformed'
  authkey_enc_key=$(env_value TG_AUTHKEY_ENC_KEY) || fail 'private env file is malformed'
  [[ "$postgres_password" =~ ^[0-9a-f]{64}$ && "$authkey_enc_key" =~ ^[0-9a-f]{64}$ &&
    "$postgres_password" != "$authkey_enc_key" ]] || fail 'private env secrets are invalid'
}

write_env() {
  local image_ref=$1 postgres_password authkey_enc_key temp
  if [[ -e "$ENV_FILE" || -L "$ENV_FILE" ]]; then
    [[ -f "$ENV_FILE" && ! -L "$ENV_FILE" && "$(stat -c '%u:%a' "$ENV_FILE")" == '0:600' ]] ||
      fail 'private env file has unsafe ownership or mode'
    validate_env
    postgres_password=$(env_value POSTGRES_PASSWORD)
    authkey_enc_key=$(env_value TG_AUTHKEY_ENC_KEY)
  else
    postgres_password=$(openssl rand -hex 32) || fail 'could not generate database secret'
    authkey_enc_key=$(openssl rand -hex 32) || fail 'could not generate auth-key secret'
    [[ "$postgres_password" != "$authkey_enc_key" ]] || fail 'generated secrets collided'
  fi
  valid_image_ref "$image_ref" || fail 'image reference is invalid'
  temp=$(mktemp "$STATE_DIR/.env.XXXXXXXX")
  TEMP_FILES+=("$temp")
  chmod 0600 "$temp"
  chown root:root "$temp"
  cat > "$temp" <<ENV
POSTGRES_PASSWORD=$postgres_password
TG_AUTHKEY_ENC_KEY=$authkey_enc_key
TEAGRAM_QA_INVITE_IMAGE_REF=$image_ref
TEAGRAM_QA_INVITE_BIND_ADDRESS=$HOST_ADDRESS
TEAGRAM_QA_INVITE_STATE_DIR=$STATE_DIR
ENV
  mv -f -- "$temp" "$ENV_FILE"
  chmod 0600 "$ENV_FILE"
  chown root:root "$ENV_FILE"
}

compose() {
  COMPOSE_PROFILES=qa-invite TEAGRAM_QA_INVITE_PROJECT_NAME=teagram-qa-invite TG_PUBLIC_LINK_PREFIX=https://invalid.example/ \
    docker compose \
    --project-name teagram-qa-invite \
    --project-directory "$REPO_ROOT" \
    --env-file "$ENV_FILE" \
    --file "$COMPOSE_FILE" \
    --profile qa-invite \
    "$@"
}

compose_up() {
  compose up --remove-orphans "$@"
}

prepare_runtime_tmp_dirs() {
  local tls_edge_tmp_dir="$RUNTIME_TMP_DIR/tls-edge"

  [[ ! -L "$tls_edge_tmp_dir" ]] || fail 'QA /tmp state path is unsafe'
  install -d -o root -g root -m 0700 "$RUNTIME_TMP_DIR"
  install -d -o root -g root -m 1777 "$tls_edge_tmp_dir"
  [[ "$(stat -c '%u:%g:%a' "$tls_edge_tmp_dir")" == '0:0:1777' ]] ||
    fail 'QA /tmp directory ownership or mode could not be verified'
}

# shellcheck disable=SC1091 # The reviewed archive supplies the referenced helper.
# shellcheck source=deploy/qa-invite/rollback.sh
source "$REPO_ROOT/deploy/qa-invite/rollback.sh"

[[ -f "$REPO_ROOT/deploy/qa-invite/tls.sh" && ! -L "$REPO_ROOT/deploy/qa-invite/tls.sh" ]] || fail 'reviewed QA TLS helper is unavailable or unsafe'
# shellcheck disable=SC1091 # The reviewed archive supplies the referenced helper.
# shellcheck source=deploy/qa-invite/tls.sh
source "$REPO_ROOT/deploy/qa-invite/tls.sh"

ensure_client_assets() {
  [[ -d "$WEB_CLIENT_DIR" && ! -L "$WEB_CLIENT_DIR" &&
    -d "$WEB_CLIENT_DIR/web/current" && -f "$WEB_CLIENT_DIR/web/current/index.html" ]] ||
    fail 'verified public Web client artifact is unavailable on the demo LXC'
  [[ ! -L "$CLIENT_DIR" ]] || fail 'QA Web config directory must not be a symlink'
  install -d -o root -g root -m 0755 "$CLIENT_DIR"
  [[ "$(stat -c '%u:%g:%a' "$CLIENT_DIR")" == '0:0:755' ]] || fail 'QA Web config directory has unsafe ownership or mode'
  [[ ! -L "$CLIENT_CONFIG" ]] || fail 'QA Web config file must not be a symlink'
  local temp
  temp=$(mktemp "$CLIENT_DIR/.teagram-config.XXXXXXXX")
  TEMP_FILES+=("$temp")
  printf '{"server":"%s","autoGuest":false}\n' "$HOST_NAME" > "$temp"
  chown root:root "$temp"
  chmod 0644 "$temp"
  mv -f -- "$temp" "$CLIENT_CONFIG"
  [[ -f "$CLIENT_CONFIG" && ! -L "$CLIENT_CONFIG" && "$(stat -c '%u:%g:%a' "$CLIENT_CONFIG")" == '0:0:644' ]] ||
    fail 'QA Web config file has unsafe type, ownership, or mode'
}

tls_ca_fingerprint() {
  openssl x509 -in "$TLS_PUBLIC_DIR/ca.crt" -noout -fingerprint -sha256 |
    cut -d= -f2 | tr -d ':' | tr '[:upper:]' '[:lower:]'
}

verify_image() {
  local sha=$1 digest=$2 ref revision digests
  valid_sha "$sha" || fail 'up requires a full main commit SHA'
  valid_digest "$digest" || fail 'up requires a SHA-256 image digest'
  ref=$IMAGE_REPOSITORY@$digest
  docker pull "$ref" >/dev/null || fail 'could not pull the tested main image'
  revision=$(docker image inspect --format '{{ index .Config.Labels "org.opencontainers.image.revision" }}' "$ref") ||
    fail 'could not read the pulled image revision'
  [[ "$revision" == "$sha" ]] || fail 'image revision does not match the selected main commit'
  digests=$(docker image inspect --format '{{json .RepoDigests}}' "$ref") || fail 'could not read the pulled image digest'
  grep -Fq "$IMAGE_REPOSITORY@$digest" <<< "$digests" || fail 'pulled image digest does not match CI'
  printf '%s\n' "$ref"
}

ensure_identity() {
  local volume_path
  if ! volume_path=$(docker volume inspect --format '{{.Mountpoint}}' teagram-qa-invite-identity 2>/dev/null); then
    compose run --rm --no-deps qa-invite-teagramd bootstrap-identity >/dev/null || {
      printf '%s\n' 'qa-invite: could not create the persistent server identity' >&2
      return 1
    }
  fi
  volume_path=$(docker volume inspect --format '{{.Mountpoint}}' teagram-qa-invite-identity 2>/dev/null) ||
    {
      printf '%s\n' 'qa-invite: persistent identity volume is unavailable' >&2
      return 1
    }
  [[ -f "$volume_path/server_key.pem" && ! -L "$volume_path/server_key.pem" &&
    "$(stat -c '%u:%a' "$volume_path/server_key.pem")" == '65532:600' ]] ||
    {
      printf '%s\n' 'qa-invite: persistent server identity is missing or unsafe' >&2
      return 1
    }
}

backup_database() {
  local stamp dump list
  stamp=$(date -u +%Y%m%dT%H%M%SZ)-$$ || return 1
  dump=$BACKUP_DIR/postgres-$stamp.dump
  list=$BACKUP_DIR/postgres-$stamp.list
  if ! compose exec -T qa-invite-postgres pg_dump -U postgres -Fc teagram </dev/null > "$dump"; then
    rm -f -- "$dump" "$list"
    return 1
  fi
  if ! chown root:root "$dump" || ! chmod 0600 "$dump" || [[ ! -s "$dump" ]] ||
    ! compose exec -T qa-invite-postgres pg_restore --list < "$dump" > "$list"; then
    rm -f -- "$dump" "$list"
    return 1
  fi
  if ! grep -q 'TABLE DATA' "$list"; then
    rm -f -- "$dump" "$list"
    return 1
  fi
  rm -f -- "$list" || return 1
  printf '%s\n' "$dump"
}

backup_legacy_database() {
  local container=$1 stamp dump list
  stamp=$(date -u +%Y%m%dT%H%M%SZ)-$$ || return 1
  dump=$BACKUP_DIR/postgres-$stamp.dump
  list=$BACKUP_DIR/postgres-$stamp.list
  if ! docker exec -i "$container" pg_dump -U postgres -Fc teagram </dev/null > "$dump"; then
    rm -f -- "$dump" "$list"
    return 1
  fi
  if ! chown root:root "$dump" || ! chmod 0600 "$dump" || [[ ! -s "$dump" ]] ||
    ! docker exec -i "$container" pg_restore --list < "$dump" > "$list"; then
    rm -f -- "$dump" "$list"
    return 1
  fi
  if ! grep -q 'TABLE DATA' "$list"; then
    rm -f -- "$dump" "$list"
    return 1
  fi
  rm -f -- "$list" || return 1
  printf '%s\n' "$dump"
}

stop_legacy_services() {
  local ids id network
  ids=$(docker ps --all --quiet --filter label=com.docker.compose.project=teagram-qa-invite) || return 1
  while IFS= read -r id; do
    [[ -n "$id" ]] || continue
    if [[ "$(docker inspect --format '{{.State.Running}}' "$id")" == true ]]; then
      docker stop "$id" >/dev/null || return 1
    fi
    docker rm "$id" >/dev/null || return 1
  done <<< "$ids"
  for network in teagram-qa-invite_backend teagram-qa-invite_publish; do
    if docker network inspect "$network" >/dev/null 2>&1; then
      docker network rm "$network" >/dev/null || return 1
    fi
  done
}

ensure_persistent_volumes() {
  local suffix
  for suffix in postgres identity blobs erasure-journal; do
    docker volume create "teagram-qa-invite-$suffix" >/dev/null || return 1
  done
}

probe_endpoint() {
  local document config web_status ca_fingerprint
  wait_for_qa_tls "$HOST_ADDRESS:443" || return 1
  document=$(curl --fail --silent --show-error --cacert "$TLS_PUBLIC_DIR/ca.crt" --max-time 10 \
    --resolve "$HOST_NAME:443:$HOST_ADDRESS" \
    "https://$HOST_NAME/.well-known/teagramd/client") || return 1
  jq -e --arg mtproto "$HOST_NAME:443" --arg websocket "wss://$HOST_NAME/apiws" \
    '.mtproto.endpoint == $mtproto and .websocket.endpoint == $websocket' <<< "$document" >/dev/null || return 1
  config=$(curl --fail --silent --show-error --cacert "$TLS_PUBLIC_DIR/ca.crt" --max-time 10 \
    --resolve "$HOST_NAME:443:$HOST_ADDRESS" "https://$HOST_NAME/teagram-config.json") || return 1
  jq -e --arg server "$HOST_NAME" '.server == $server and .autoGuest == false' <<< "$config" >/dev/null || return 1
  web_status=$(curl --silent --show-error --output /dev/null --write-out '%{http_code}' \
    --cacert "$TLS_PUBLIC_DIR/ca.crt" --max-time 10 --resolve "$HOST_NAME:443:$HOST_ADDRESS" \
    "https://$HOST_NAME/") || return 1
  [[ "$web_status" == 200 ]] || return 1
  ca_fingerprint=$(tls_ca_fingerprint) || return 1
  [[ -n "$ca_fingerprint" ]]
}

do_up() {
  local sha=$1 digest=$2 image_ref previous_ref='' dump='' active_file=$STATE_DIR/active-image temp legacy_postgres running
  image_ref=$(verify_image "$sha" "$digest")
  if [[ -e "$active_file" || -L "$active_file" ]]; then
    [[ -f "$active_file" && ! -L "$active_file" && "$(stat -c '%u:%a' "$active_file")" == '0:600' ]] ||
      fail 'active image record has unsafe type or mode'
    previous_ref=$(<"$active_file")
    valid_image_ref "$previous_ref" || fail 'active image record is invalid'
  fi
  ensure_tls
  ensure_client_assets
  write_env "$image_ref"
  prepare_runtime_tmp_dirs
  if ! compose config --quiet; then
    [[ -z "$previous_ref" ]] || write_env "$previous_ref"
    fail 'resolved QA Compose configuration is invalid'
  fi
  ensure_persistent_volumes || fail 'could not verify the persistent QA volumes'
  if ! ensure_identity; then
    [[ -z "$previous_ref" ]] || write_env "$previous_ref"
    fail 'could not verify the persistent server identity'
  fi
  if [[ -f "$active_file" ]]; then
    legacy_postgres=$(docker ps --all --quiet \
      --filter label=com.docker.compose.project=teagram-qa-invite \
      --filter label=com.docker.compose.service=postgres) || fail 'could not inspect the previous QA database container'
    if [[ -n "$legacy_postgres" ]]; then
      [[ "$legacy_postgres" != *$'\n'* ]] || fail 'previous QA database container is ambiguous'
      running=$(docker inspect --format '{{.State.Running}}' "$legacy_postgres") || fail 'could not inspect the previous QA database state'
      [[ "$running" == true ]] || fail 'previous QA database is stopped; start it before the Compose profile migration'
      if ! dump=$(backup_legacy_database "$legacy_postgres"); then
        [[ -z "$previous_ref" ]] || write_env "$previous_ref"
        fail 'could not create a validated rollback database dump from the previous Compose stack'
      fi
      stop_legacy_services || fail 'could not stop the previous QA services after the database backup'
    else
      compose up -d --wait qa-invite-postgres || {
        [[ -z "$previous_ref" ]] || write_env "$previous_ref"
        fail 'Postgres did not become healthy before the safety dump'
      }
      if ! dump=$(backup_database); then
        [[ -z "$previous_ref" ]] || write_env "$previous_ref"
        fail 'could not create a validated rollback database dump'
      fi
    fi
  fi
  if ! compose_up -d --wait || ! reload_qa_tls || ! probe_endpoint; then
    rollback_failed_up "$previous_ref" "$dump"
    fail 'QA stack rollout or endpoint check failed; previous state restored where possible'
  fi
  temp=$(mktemp "$STATE_DIR/active-image.XXXXXXXX")
  TEMP_FILES+=("$temp")
  printf '%s\n' "$image_ref" > "$temp"
  chown root:root "$temp"
  chmod 0600 "$temp"
  mv -f -- "$temp" "$active_file"
  printf 'qa-invite=up image=%s endpoint=https://%s/ websocket=wss://%s/apiws tls=qa-root-ca tls_ca_sha256=%s turnstile=absent\n' \
    "$digest" "$HOST_NAME" "$HOST_NAME" "$(tls_ca_fingerprint)"
  printf '\nTLS CA certificate for the one-time QA trust setup (public certificate):\n\n```pem\n'
  cat "$TLS_PUBLIC_DIR/ca.crt"
  printf '```\n'
}

do_status() {
  local containers
  if [[ ! -f "$ENV_FILE" ]]; then
    printf '%s\n' 'qa-invite=down'
    return 0
  fi
  [[ -f "$ENV_FILE" && ! -L "$ENV_FILE" && "$(stat -c '%u:%a' "$ENV_FILE")" == '0:600' ]] ||
    fail 'private env file has unsafe ownership or mode'
  validate_env
  containers=$(compose ps -q)
  if [[ -z "$containers" ]]; then
    printf '%s\n' 'qa-invite=down persistent volumes retained'
    return 0
  fi
  compose ps --format 'table {{.Name}}\t{{.Service}}\t{{.State}}\t{{.Health}}'
  printf 'tls_leaf_%s\ntls_ca_%s\n' \
    "$(openssl x509 -in "$TLS_PUBLIC_DIR/server.crt" -noout -enddate)" \
    "$(openssl x509 -in "$TLS_PUBLIC_DIR/ca.crt" -noout -enddate)"
  openssl x509 -in "$TLS_PUBLIC_DIR/ca.crt" -noout -checkend 2592000 >/dev/null || fail 'QA CA expires within 30 days; plan a trust migration'
  openssl x509 -in "$TLS_PUBLIC_DIR/server.crt" -noout -checkend 2592000 >/dev/null || fail 'QA leaf expires within 30 days; run up to renew it'
  probe_endpoint || fail 'private endpoint discovery check failed'
  if [[ -f "$STATE_DIR/active-image" && ! -L "$STATE_DIR/active-image" ]]; then
    [[ "$(stat -c '%u:%a' "$STATE_DIR/active-image")" == '0:600' ]] || fail 'active image record has unsafe ownership or mode'
    printf 'image=%s\n' "$(<"$STATE_DIR/active-image")"
  fi
  printf 'endpoint=https://%s/ websocket=wss://%s/apiws tls_ca_sha256=%s turnstile=absent\n' \
    "$HOST_NAME" "$HOST_NAME" "$(tls_ca_fingerprint)"
}

do_down() {
  [[ -f "$ENV_FILE" && ! -L "$ENV_FILE" ]] || {
    printf '%s\n' 'qa-invite=down'
    return 0
  }
  [[ "$(stat -c '%u:%a' "$ENV_FILE")" == '0:600' ]] || fail 'private env file has unsafe ownership or mode'
  validate_env
  compose down --remove-orphans
  printf '%s\n' 'qa-invite=down persistent volumes and secrets retained'
}

do_create_account() {
  local name=$1 password_file stderr_file containers
  valid_name "$name" || fail 'create-account requires an ASCII account name'
  [[ -f "$ENV_FILE" && ! -L "$ENV_FILE" ]] || fail 'QA stack has not been initialized'
  [[ "$(stat -c '%u:%a' "$ENV_FILE")" == '0:600' ]] || fail 'private env file has unsafe ownership or mode'
  validate_env
  containers=$(compose ps -q qa-invite-teagramd)
  [[ -n "$containers" ]] || fail 'QA server is not running'
  password_file=$(mktemp "$ACCOUNT_DIR/.password.XXXXXXXX")
  stderr_file=$(mktemp "$ACCOUNT_DIR/.create.XXXXXXXX")
  TEMP_FILES+=("$password_file" "$stderr_file")
  cat > "$password_file"
  chown root:root "$password_file" "$stderr_file"
  chmod 0600 "$password_file" "$stderr_file"
  grep -Eq '^[0-9a-f]{64}$' "$password_file" || fail 'password input must be a 64-character hex secret'
  if ! compose exec -T --user 0:0 qa-invite-teagramd /usr/local/bin/teagramd admin create-user \
    --username "$name" < "$password_file" > /dev/null 2> "$stderr_file"; then
    fail 'could not create the requested operator account'
  fi
  grep -Eq "^User created: ${name,,} \\(user id: [0-9]+\\)$" "$stderr_file" ||
    fail 'account creation confirmation was invalid'
  printf 'account-created=%s\n' "${name,,}"
}

case "${1:-}" in
  up)
    [[ $# -eq 3 ]] || fail 'usage: qa-invite up <main-sha> <image-digest>'
    do_up "$2" "$3"
    ;;
  down)
    [[ $# -eq 1 ]] || fail 'usage: qa-invite down'
    do_down
    ;;
  status)
    [[ $# -eq 1 ]] || fail 'usage: qa-invite status'
    do_status
    ;;
  create-account)
    [[ $# -eq 2 ]] || fail 'usage: qa-invite create-account <name>'
    do_create_account "$2"
    ;;
  *) fail 'unknown operation' ;;
esac
