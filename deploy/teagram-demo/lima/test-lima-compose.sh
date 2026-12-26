#!/usr/bin/env bash
# Resolves the lima Compose stack against fixture values and asserts the lima
# acceptance criteria: no qa-invite and no build keys, digest-pinned images,
# memory limits including edge at 16 MiB and teagramd at 64 MiB within the
# 200 MiB budget, direct filtered
# server egress, a compatible flock, the blob bind, fixed network addresses,
# and secrets
# named by check.sh. It also
# checks that lima's teagramd environment matches the charlie file except for
# direct egress and lima-specific memory and pool caps, and that check.sh
# never prints a secret.
set -Eeuo pipefail

if [[ "$EUID" -ne 0 ]]; then
  if command -v sudo >/dev/null 2>&1 && sudo -n -- true >/dev/null 2>&1; then
    exec sudo -n -- bash "$0" "$@"
  fi
  printf 'Lima Compose tests require root or passwordless sudo\n' >&2
  exit 77
fi

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -P "$SCRIPT_DIR/../../.." && pwd)
LIMA_COMPOSE="$SCRIPT_DIR/compose.yaml"
ROOT_COMPOSE="$REPO_ROOT/docker-compose.yml"
TMP_DIR=$(mktemp -d)
trap 'rm -rf -- "$TMP_DIR"' EXIT

failures=0
ok() { printf 'ok - %s\n' "$1"; }
not_ok() {
  printf 'not ok - %s\n' "$1" >&2
  failures=$((failures + 1))
}

# Fixture values. The password is distinctive so the leak check can find it.
PASSWORD_FIXTURE='fixture-db-password-7f3a'
DIGEST=$(printf 'a%.0s' {1..64})
ENV_FILE=$TMP_DIR/lima.env
SECRETS_DIR=$TMP_DIR/secrets
MOCK_BIN=$TMP_DIR/mock-bin
REAL_STAT=$(command -v stat)
REAL_DOCKER=$(command -v docker)
REAL_MOUNTPOINT=$(command -v mountpoint)
REAL_FINDMNT=$(command -v findmnt)
REAL_FALLOCATE=$(command -v fallocate)
REAL_MKFS_EXT4=$(command -v mkfs.ext4)
export TEAGRAM_TEST_REAL_STAT="$REAL_STAT"
mkdir -p "$SECRETS_DIR"
mkdir -p "$MOCK_BIN"
chmod 700 "$SECRETS_DIR"
cat > "$ENV_FILE" <<EOF
POSTGRES_PASSWORD=$PASSWORD_FIXTURE
TG_PUBLIC_LINK_PREFIX=https://demo.teagram.io/
TG_FRAGMENT_LINK_HOST=demo.teagram.io
TG_AUTHKEY_ENC_KEY=$DIGEST
TEAGRAM_DEMO_TURNSTILE_SITE_KEY=fixture-site-key
TEAGRAM_DEMO_IMAGE_REF=registry.tailaa4918.ts.net/teagram-server/teagram-server-demo@sha256:$DIGEST
TG_RSA_KEY_FINGERPRINT=42
EOF
chmod 600 "$ENV_FILE"
printf 'fixture\n' > "$SECRETS_DIR/turnstile-secret-key"
printf 'fixture\n' > "$SECRETS_DIR/turnstile-qa-bypass-token"
chmod 440 "$SECRETS_DIR/turnstile-secret-key" "$SECRETS_DIR/turnstile-qa-bypass-token"
printf 'TUNNEL_TOKEN=fixture-tunnel-token\n' > "$SECRETS_DIR/cloudflared.env"
chmod 600 "$SECRETS_DIR/cloudflared.env"

# The runner's fixtures belong to the test user. Report the documented host
# ownership to check.sh, with a switch for exercising its ownership failures.
cat > "$MOCK_BIN/stat" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
if [[ ${1:-} == -f && ${2:-} == -c && ${3:-} == '%b %S' && ${4:-} == -- \
  && ${5:-} == "$TEAGRAM_DEMO_BLOB_MOUNT" ]]; then
  printf '%s %s\n' "${TEAGRAM_TEST_STATFS_BLOCKS:-983040}" "${TEAGRAM_TEST_STATFS_BLOCK_SIZE:-4096}"
  printf '%s %s %s\n' "$5" "${TEAGRAM_TEST_STATFS_BLOCKS:-983040}" "${TEAGRAM_TEST_STATFS_BLOCK_SIZE:-4096}" \
    >> "$TEAGRAM_TEST_STATFS_LOG"
  exit 0
fi
if [[ ${1:-} == -f && ${2:-} == -c && ${3:-} == '%a %S' && ${4:-} == -- \
  && -n ${TEAGRAM_TEST_AVAILABLE_BYTES:-} ]]; then
  printf '%s 1\n' "$TEAGRAM_TEST_AVAILABLE_BYTES"
  exit 0
fi
if [[ ${1:-} == -c && ${2:-} == '%u:%g %a' && ${3:-} == -- \
  && ${4:-} == "$TEAGRAM_DEMO_BLOB_MOUNT/data" ]]; then
  printf '65532:65532 700\n'
  exit 0
fi
if [[ ${1:-} == -c && ${2:-} == '%u:%g:%a' && ${3:-} == -- ]]; then
  path=$4
  owner=
  case "$path" in
    "$TEAGRAM_DEMO_LIMA_ENV_FILE"|"$TEAGRAM_DEMO_SECRETS_DIR/cloudflared.env") owner=0:0 ;;
    "$TEAGRAM_DEMO_SECRETS_DIR") owner=0:0 ;;
    "$TEAGRAM_DEMO_SECRETS_DIR/turnstile-secret-key"|"$TEAGRAM_DEMO_SECRETS_DIR/turnstile-qa-bypass-token") owner=0:65532 ;;
  esac
  if [[ -n $owner ]]; then
    [[ ${TEAGRAM_TEST_BAD_OWNER_PATH:-} != "$path" ]] || owner=1000:1000
    printf '%s:%s\n' "$owner" "$("$TEAGRAM_TEST_REAL_STAT" -c '%a' -- "$path")"
    exit 0
  fi
fi
exec "$TEAGRAM_TEST_REAL_STAT" "$@"
EOF
chmod 755 "$MOCK_BIN/stat"

cat > "$MOCK_BIN/mountpoint" <<'EOF'
#!/usr/bin/env bash
if [[ ${1:-} == -q && ${2:-} == "$TEAGRAM_DEMO_BLOB_MOUNT" ]]; then
  [[ ${TEAGRAM_TEST_MOUNTED:-0} == 1 ]]
  exit
fi
exec "$TEAGRAM_TEST_REAL_MOUNTPOINT" "$@"
EOF
chmod 755 "$MOCK_BIN/mountpoint"

cat > "$MOCK_BIN/findmnt" <<'EOF'
#!/usr/bin/env bash
if [[ ${1:-} == -n && ${2:-} == -o && ${3:-} == OPTIONS \
  && ${4:-} == --target && ${5:-} == "$TEAGRAM_DEMO_BLOB_MOUNT" ]]; then
  if [[ ${TEAGRAM_TEST_MOUNT_READONLY:-0} == 1 ]]; then
    printf 'ro,relatime\n'
  else
    printf 'rw,relatime\n'
  fi
  exit 0
fi
exec "$TEAGRAM_TEST_REAL_FINDMNT" "$@"
EOF
chmod 755 "$MOCK_BIN/findmnt"

cat > "$MOCK_BIN/docker" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
if [[ -n ${TEAGRAM_TEST_DOCKER_LOG:-} ]]; then
  printf '%s\n' "$*" >> "$TEAGRAM_TEST_DOCKER_LOG"
fi
if [[ ${1:-} == network && ${2:-} == ls && ${3:-} == -q ]]; then
  if [[ ${TEAGRAM_TEST_FAIL_NETWORK_LS:-0} == 1 ]]; then
    printf 'mock network-list permission denied\n' >&2
    exit 42
  fi
  if [[ -n ${TEAGRAM_TEST_NETWORK_IDS_FILE:-} ]]; then
    cat "$TEAGRAM_TEST_NETWORK_IDS_FILE"
  fi
  exit 0
fi
if [[ ${1:-} == network && ${2:-} == inspect ]]; then
  if [[ ${TEAGRAM_TEST_FAIL_NETWORK_INSPECT:-0} == 1 ]]; then
    printf 'mock network-inspect permission denied\n' >&2
    exit 43
  fi
  if [[ -n ${TEAGRAM_TEST_NETWORK_INSPECT_FILE:-} ]]; then
    cat "$TEAGRAM_TEST_NETWORK_INSPECT_FILE"
    exit 0
  fi
fi
if [[ ${1:-} == compose && -n ${TEAGRAM_TEST_CONFIG_FILE:-} ]]; then
  if [[ -n ${TEAGRAM_DEMO_IMAGE_REF:-} ]]; then
    jq --arg image_ref "$TEAGRAM_DEMO_IMAGE_REF" \
      '.services.teagramd.image = $image_ref' "$TEAGRAM_TEST_CONFIG_FILE"
  else
    cat "$TEAGRAM_TEST_CONFIG_FILE"
  fi
  exit 0
fi
exec "$TEAGRAM_TEST_REAL_DOCKER" "$@"
EOF
chmod 755 "$MOCK_BIN/docker"

cat > "$MOCK_BIN/blkid" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "${TEAGRAM_TEST_BLKID_TYPE:-}"
exit "${TEAGRAM_TEST_BLKID_STATUS:-0}"
EOF
chmod 755 "$MOCK_BIN/blkid"

cat > "$MOCK_BIN/mkfs.ext4" <<'EOF'
#!/usr/bin/env bash
printf 'format %s\n' "$*" >> "$TEAGRAM_TEST_MKFS_LOG"
if [[ ${TEAGRAM_TEST_MKFS_FAIL:-0} == 1 ]]; then
  exit 9
fi
EOF
chmod 755 "$MOCK_BIN/mkfs.ext4"

cat > "$MOCK_BIN/fallocate" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
if [[ ${TEAGRAM_TEST_FALLOCATE_FAIL:-0} == 1 ]]; then
  printf 'mock fallocate: No space left on device\n' >&2
  exit 1
fi
printf '%s\n' "$*" >> "$TEAGRAM_TEST_FALLOCATE_LOG"
exec "$TEAGRAM_TEST_REAL_FALLOCATE" "$@"
EOF
chmod 755 "$MOCK_BIN/fallocate"

run_check() {
  local bad_owner_path=${1:-} fail_network_ls=${2:-0} config_file=${3:-}
  local network_ids_file=${4:-} network_inspect_file=${5:-} fail_network_inspect=${6:-0}
  local env_file=${7:-$ENV_FILE}
  local blob_mount=${8:-/srv/teagram-demo-blobs} mounted=${9:-0}
  local read_only=${10:-0}
  local check_image_ref=${11:-}
  local -a check_args=()
  if [[ -n $check_image_ref ]]; then
    check_args=(--image-ref "$check_image_ref")
  fi
  PATH="$MOCK_BIN:$PATH" \
    TEAGRAM_TEST_REAL_STAT="$REAL_STAT" \
    TEAGRAM_TEST_REAL_DOCKER="$REAL_DOCKER" \
    TEAGRAM_TEST_REAL_MOUNTPOINT="$REAL_MOUNTPOINT" \
    TEAGRAM_TEST_REAL_FINDMNT="$REAL_FINDMNT" \
    TEAGRAM_TEST_BAD_OWNER_PATH="$bad_owner_path" \
    TEAGRAM_TEST_FAIL_NETWORK_LS="$fail_network_ls" \
    TEAGRAM_TEST_MOUNTED="$mounted" \
    TEAGRAM_TEST_MOUNT_READONLY="$read_only" \
    TEAGRAM_TEST_STATFS_BLOCKS=983040 \
    TEAGRAM_TEST_STATFS_BLOCK_SIZE=4096 \
    TEAGRAM_TEST_STATFS_LOG="$TMP_DIR/statfs.log" \
    TEAGRAM_TEST_CONFIG_FILE="$config_file" \
    TEAGRAM_TEST_NETWORK_IDS_FILE="$network_ids_file" \
    TEAGRAM_TEST_NETWORK_INSPECT_FILE="$network_inspect_file" \
    TEAGRAM_TEST_FAIL_NETWORK_INSPECT="$fail_network_inspect" \
    TEAGRAM_DEMO_LIMA_ENV_FILE="$env_file" \
    TEAGRAM_DEMO_SECRETS_DIR="$SECRETS_DIR" \
    TEAGRAM_DEMO_BLOB_MOUNT="$blob_mount" \
    "$SCRIPT_DIR/check.sh" "${check_args[@]}"
}

CHECK_OUT=$TMP_DIR/check.out
assert_config_failure() {
  local description=$1 expected=$2 config_file=$3 status
  if run_check "" 0 "$config_file" > "$CHECK_OUT" 2>&1; then
    status=0
  else
    status=$?
  fi
  if ((status == 1)) && grep -Fq -- "$expected" "$CHECK_OUT" \
    && grep -q '^would_reject' "$CHECK_OUT"; then
    ok "$description"
  else
    not_ok "$description"
    cat "$CHECK_OUT" >&2
  fi
}

# Compose reads the environment itself, so unset the variables that would
# change its file or profile selection.
compose() {
  env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
    -u POSTGRES_PASSWORD -u TG_PUBLIC_LINK_PREFIX -u TG_FRAGMENT_LINK_HOST -u TG_AUTHKEY_ENC_KEY \
    -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_IMAGE_REF -u TEAGRAM_DEMO_BLOB_MOUNT \
    -u TG_RSA_KEY_FINGERPRINT -u TG_WEBSOCKET_ALLOWED_ORIGINS -u TG_WEBSOCKET_BROWSER_ONLY \
    -u TG_PUBLIC_WEBSOCKET_ALLOWED_ORIGINS -u TG_PUBLIC_WEBSOCKET_BROWSER_ONLY \
    TEAGRAM_DEMO_SECRETS_DIR="$SECRETS_DIR" \
    docker compose --env-file "$ENV_FILE" --project-directory "$REPO_ROOT" \
      --profile tunnel "$@"
}

LIMA_JSON=$TMP_DIR/lima.json
compose -f "$LIMA_COMPOSE" --project-name teagram-demo config --format json > "$LIMA_JSON"
if jq -e '
  .services.teagramd.environment.TG_ERASURE_JOURNAL_DIR == "/var/lib/teagramd-erasure-journal" and
    any(.services.teagramd.volumes[]; .type == "volume" and .source == "erasure_journal" and
      .target == "/var/lib/teagramd-erasure-journal" and (.read_only // false) == false) and
    .volumes.erasure_journal.name == "teagram-demo_erasure_journal"
' "$LIMA_JSON" >/dev/null; then
  ok 'Lima keeps the erasure journal on a persistent writable volume'
else
  not_ok 'Lima keeps the erasure journal on a persistent writable volume'
fi

LEGACY_WEBSOCKET_ENV=$TMP_DIR/lima-legacy-websocket.env
cp "$ENV_FILE" "$LEGACY_WEBSOCKET_ENV"
printf '%s\n' \
  'TG_WEBSOCKET_ALLOWED_ORIGINS=https://legacy-web.example' \
  'TG_PUBLIC_WEBSOCKET_BROWSER_ONLY=true' >> "$LEGACY_WEBSOCKET_ENV"
chmod 0600 "$LEGACY_WEBSOCKET_ENV"
LIMA_WEBSOCKET_OVERRIDE_JSON=$TMP_DIR/lima-websocket-override.json
env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
  -u POSTGRES_PASSWORD -u TG_PUBLIC_LINK_PREFIX -u TG_FRAGMENT_LINK_HOST -u TG_AUTHKEY_ENC_KEY \
  -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_IMAGE_REF -u TEAGRAM_DEMO_BLOB_MOUNT \
  -u TG_RSA_KEY_FINGERPRINT -u TG_WEBSOCKET_ALLOWED_ORIGINS -u TG_WEBSOCKET_BROWSER_ONLY \
  -u TG_PUBLIC_WEBSOCKET_ALLOWED_ORIGINS -u TG_PUBLIC_WEBSOCKET_BROWSER_ONLY \
  TEAGRAM_DEMO_SECRETS_DIR="$SECRETS_DIR" \
  docker compose --env-file "$LEGACY_WEBSOCKET_ENV" --project-directory "$REPO_ROOT" \
    -f "$LIMA_COMPOSE" --project-name teagram-demo config --format json > "$LIMA_WEBSOCKET_OVERRIDE_JSON"
if jq -e '
  .services.teagramd.environment.TG_WEBSOCKET_ALLOWED_ORIGINS == "https://legacy-web.example" and
    .services.teagramd.environment.TG_PUBLIC_WEBSOCKET_ALLOWED_ORIGINS == "https://legacy-web.example" and
    .services.teagramd.environment.TG_PUBLIC_WEBSOCKET_BROWSER_ONLY == "true"
' "$LIMA_WEBSOCKET_OVERRIDE_JSON" >/dev/null; then
  ok 'Lima public WebSocket settings honor the legacy origin and public browser-only overrides'
else
  not_ok 'Lima public WebSocket settings honor the legacy origin and public browser-only overrides'
fi

LEGACY_BROWSER_ONLY_ENV=$TMP_DIR/lima-legacy-browser-only.env
cp "$ENV_FILE" "$LEGACY_BROWSER_ONLY_ENV"
printf '%s\n' 'TG_WEBSOCKET_BROWSER_ONLY=TRUE' >> "$LEGACY_BROWSER_ONLY_ENV"
chmod 0600 "$LEGACY_BROWSER_ONLY_ENV"
LIMA_LEGACY_BROWSER_ONLY_JSON=$TMP_DIR/lima-legacy-browser-only.json
env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
  -u POSTGRES_PASSWORD -u TG_PUBLIC_LINK_PREFIX -u TG_FRAGMENT_LINK_HOST -u TG_AUTHKEY_ENC_KEY \
  -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_IMAGE_REF -u TEAGRAM_DEMO_BLOB_MOUNT \
  -u TG_RSA_KEY_FINGERPRINT -u TG_WEBSOCKET_ALLOWED_ORIGINS -u TG_WEBSOCKET_BROWSER_ONLY \
  -u TG_PUBLIC_WEBSOCKET_ALLOWED_ORIGINS -u TG_PUBLIC_WEBSOCKET_BROWSER_ONLY \
  TEAGRAM_DEMO_SECRETS_DIR="$SECRETS_DIR" \
  docker compose --env-file "$LEGACY_BROWSER_ONLY_ENV" --project-directory "$REPO_ROOT" \
    -f "$LIMA_COMPOSE" --project-name teagram-demo config --format json > "$LIMA_LEGACY_BROWSER_ONLY_JSON"
if jq -e '
  .services.teagramd.environment.TG_PUBLIC_WEBSOCKET_BROWSER_ONLY == "TRUE"
' "$LIMA_LEGACY_BROWSER_ONLY_JSON" >/dev/null; then
  ok 'Lima public WebSocket browser-only setting falls back to the legacy key'
else
  not_ok 'Lima public WebSocket browser-only setting falls back to the legacy key'
fi

LIMA_OVERRIDE_JSON=$TMP_DIR/lima-blob-override.json
env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
  -u POSTGRES_PASSWORD -u TG_PUBLIC_LINK_PREFIX -u TG_FRAGMENT_LINK_HOST -u TG_AUTHKEY_ENC_KEY \
  -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_IMAGE_REF -u TG_RSA_KEY_FINGERPRINT \
  TEAGRAM_DEMO_BLOB_MOUNT="$TMP_DIR/redirected-blobs" \
  TEAGRAM_DEMO_SECRETS_DIR="$SECRETS_DIR" \
  docker compose --env-file "$ENV_FILE" --project-directory "$REPO_ROOT" \
    -f "$LIMA_COMPOSE" --project-name teagram-demo config --format json > "$LIMA_OVERRIDE_JSON"
if jq -e '
  [.services.teagramd.volumes[] |
    select(.type == "bind" and .target == "/var/lib/teagramd-blobs")] as $mounts |
  ($mounts | length) == 1 and $mounts[0].source == "/srv/teagram-demo-blobs/data"
' "$LIMA_OVERRIDE_JSON" >/dev/null; then
  ok 'Compose keeps the production blob bind fixed when the host override is set'
else
  not_ok 'Compose keeps the production blob bind fixed when the host override is set'
fi

LIMA_HUB_FALLBACK_COMPOSE="$SCRIPT_DIR/compose.hub-fallback.yml"
LIMA_HUB_FALLBACK_JSON=$TMP_DIR/lima-hub-fallback.json
LIMA_PULL_SOURCE_FILE=$TMP_DIR/lima-registry-source
LIMA_PULL_CALLS=$TMP_DIR/lima-pull-calls
LIMA_PULL_MOCK_BIN=$TMP_DIR/lima-pull-mock-bin
mkdir -p "$LIMA_PULL_MOCK_BIN"
cat > "$LIMA_PULL_MOCK_BIN/docker" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
printf '%s\n' "$*" >> "$TEAGRAM_TEST_LIMA_PULL_CALLS"
if [[ "$*" == *"--file $TEAGRAM_TEST_LIMA_FALLBACK_COMPOSE pull postgres"* ]]; then
  exit 0
fi
if [[ "$*" == *"pull postgres"* ]]; then
  printf 'HEAD https://mirror.gcr.io/v2/library/postgres/manifests/18-alpine: 429 Too Many Requests\n' >&2
  exit 1
fi
printf 'unexpected Compose pull in Lima fallback fixture: %s\n' "$*" >&2
exit 2
EOF
chmod 755 "$LIMA_PULL_MOCK_BIN/docker"
if PATH="$LIMA_PULL_MOCK_BIN:$PATH" \
  TEAGRAM_TEST_LIMA_PULL_CALLS="$LIMA_PULL_CALLS" \
  TEAGRAM_TEST_LIMA_FALLBACK_COMPOSE="$LIMA_HUB_FALLBACK_COMPOSE" \
  bash "$REPO_ROOT/.github/scripts/pull-compose-service-images.sh" \
    "$LIMA_PULL_SOURCE_FILE" "$LIMA_HUB_FALLBACK_COMPOSE" \
    --project-directory "$REPO_ROOT" --env-file "$ENV_FILE" --file "$LIMA_COMPOSE" \
    -- postgres; then
  mapfile -t lima_pull_calls < "$LIMA_PULL_CALLS"
  if [[ "$(<"$LIMA_PULL_SOURCE_FILE")" == docker-hub && ${#lima_pull_calls[@]} == 2 &&
    "${lima_pull_calls[0]}" != *"$LIMA_HUB_FALLBACK_COMPOSE"* &&
    "${lima_pull_calls[1]}" == *"$LIMA_HUB_FALLBACK_COMPOSE pull postgres"* ]]; then
    ok 'PostgreSQL mirror 429 selects the Lima-only Docker Hub override'
  else
    not_ok 'PostgreSQL mirror 429 selects the Lima-only Docker Hub override'
  fi
else
  not_ok 'PostgreSQL mirror 429 selects the Lima-only Docker Hub override'
fi
compose -f "$LIMA_COMPOSE" --file "$LIMA_HUB_FALLBACK_COMPOSE" \
  --project-name teagram-demo config --format json > "$LIMA_HUB_FALLBACK_JSON"
if python3 - "$LIMA_JSON" "$LIMA_HUB_FALLBACK_JSON" <<'PY'
import json
import re
import sys

with open(sys.argv[1], encoding="utf-8") as source_file:
    source = json.load(source_file)
with open(sys.argv[2], encoding="utf-8") as fallback_file:
    fallback = json.load(fallback_file)
source_services = source["services"]
fallback_services = fallback["services"]
expected_overrides = {"postgres", "migrate", "edge"}


def image_identity(image):
    match = re.fullmatch(
        r"(?P<repository>.+)@(?P<digest>sha256:[0-9a-f]{64})", image
    )
    if match is None:
        raise SystemExit(f"Lima fallback image is not digest-pinned: {image}")
    parts = match.group("repository").split("/")
    if "." in parts[0] or ":" in parts[0]:
        parts = parts[1:]
    parts[-1] = parts[-1].split(":", 1)[0]
    return "/".join(parts), match.group("digest")


if set(fallback_services) != set(source_services):
    raise SystemExit("Lima fallback changed the rendered service set")
if not expected_overrides.issubset(fallback_services):
    raise SystemExit("Lima fallback omits an image service from the Lima stack")
for name, service in source_services.items():
    fallback_service = fallback_services[name]
    for limit in ("mem_limit", "memswap_limit"):
        if service.get(limit) != fallback_service.get(limit):
            raise SystemExit(f"Lima fallback changed {name}.{limit}")
    if name not in expected_overrides and service.get("image") != fallback_service.get("image"):
        raise SystemExit(f"Lima fallback changed the non-mirror image for {name}")
    if name in expected_overrides:
        fallback_image = fallback_service["image"]
        if not fallback_image.startswith("docker.io/"):
            raise SystemExit(f"Lima fallback did not select Docker Hub for {name}")
        if image_identity(service["image"]) != image_identity(fallback_image):
            raise SystemExit(f"Lima fallback changed the repository or digest for {name}")
PY
then
  ok 'Lima fallback preserves service set and memory limits'
else
  not_ok 'Lima fallback preserves service set and memory limits'
fi
LIMA_CHECK_CONFIG=$TMP_DIR/lima-check.json
cp -- "$LIMA_JSON" "$LIMA_CHECK_CONFIG"

TAMPERED_CONFIG_DIR=$TMP_DIR/tampered-config
mkdir -p "$TAMPERED_CONFIG_DIR"
jq '.services.postgres.image = "postgres:18-alpine"' "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/digest.json"
jq '.services.teagramd.image = "ghcr.io/teagramhq/teagram-server-demo@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"' \
  "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/legacy-demo-image.json"
jq '.services.postgres.build = "."' "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/build.json"
jq '.services["qa-invite"] = (.services.migrate | .mem_limit = "1")' \
  "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/qa-invite.json"
jq '.services.teagramd.environment.TG_PG_MAX_CONNS = "8"' \
  "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/postgres-pool.json"
jq 'del(.services.teagramd.environment.TG_CLIENT_ADDR_CF_PROXY_CIDRS)' \
  "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/missing-cf-allowlist.json"
jq '.services.edge.networks.backend.ipv4_address = "198.18.130.4"' \
  "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/edge-address.json"
jq '.services.edge.ulimits.nofile.hard = 65536' \
  "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/nofile.json"
jq '.services.cloudflared.mem_limit = "29360128"' \
  "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/cloudflared-memory.json"
jq '.services["budget-probe"] = {
  image: ("fixture@sha256:" + ("a" * 64)),
  mem_limit: "62914560",
  memswap_limit: "62914560"
}' "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/memory.json"
jq '.services.edge.mem_limit = "3145728"' \
  "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/min-mem-limit.json"
jq '.services.edge.memswap_limit = "3145728"' \
  "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/min-memswap-limit.json"
jq '.services.edge.mem_limit = "15728640"' \
  "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/edge-memory.json"
jq '.services.teagramd.mem_limit = "66060288"' \
  "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/server-memory.json"
jq '.services.edge.memswap_limit = "17825792"' \
  "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/edge-memswap-limit.json"
jq '.services.teagramd.memswap_limit = "68157440"' \
  "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/server-memswap-limit.json"
jq '.networks.egress.ipam.config[0].subnet = "198.18.134.0/24"' \
  "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/subnet.json"
jq '.networks.backend.ipam.config[0].gateway = "198.18.130.1"' \
  "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/gateway.json"
jq '.networks.uncovered = {driver: "bridge", ipam: {config: [{subnet: "198.18.139.0/24"}]}}' \
  "$LIMA_JSON" > "$TAMPERED_CONFIG_DIR/uncovered-network.json"

# expect DESCRIPTION JQ-FILTER: the filter must evaluate to true on lima's config.
expect() {
  local description=$1 filter=$2
  if jq -e "$filter" "$LIMA_JSON" >/dev/null; then
    ok "$description"
  else
    not_ok "$description"
  fi
}

expect 'criterion 1: Lima public WebSocket settings target only the public listener' \
  '.services.teagramd.environment.TG_WEBSOCKET_LISTEN_ADDR == "" and
    .services.teagramd.environment.TG_WEBSOCKET_ALLOWED_ORIGINS == "" and
    .services.teagramd.environment.TG_PUBLIC_WEBSOCKET_ALLOWED_ORIGINS == "https://web.teagram.io" and
    .services.teagramd.environment.TG_PUBLIC_WEBSOCKET_BROWSER_ONLY == "false" and
    (.services.teagramd.environment | has("TG_WEBSOCKET_BROWSER_ONLY") | not)'

# Criterion 1: no qa-invite service, no build key, every image pinned by digest.
expect 'criterion 1: no qa-invite service' \
  '[.services | keys[] | select(startswith("qa-invite"))] | length == 0'
expect 'criterion 1: no Squid egress service' \
  '(.services | has("turnstile-egress") | not)'
expect 'criterion 1: no build key anywhere' \
  '[.services[] | select(has("build"))] | length == 0'
expect 'teagramd keeps no server-side prepared statements in the capped postgres' \
  '.services.teagramd.environment.TG_POSTGRES_DSN | endswith("?sslmode=disable&default_query_exec_mode=cache_describe")'
expect 'migrate keeps the DSN without pgx parameters' \
  '.services.migrate.command | last | endswith("?sslmode=disable")'
expect 'criterion 1: every image is pinned by sha256 digest' \
  '[.services[] | .image | select(test("@sha256:[0-9a-f]{64}$") | not)] | length == 0'
expect 'criterion 1: v1 fragment links use the demo hostname' \
  '.services.teagramd.environment.TG_FRAGMENT_LINK_HOST == "demo.teagram.io"'
expect 'criterion 1: Docker does not auto-start demo containers before isolation' \
  '[.services[] | select(.restart != "no")] | length == 0'
expect 'criterion 1: outbound services use public DNS upstreams' \
  '.services.teagramd.dns == ["1.1.1.1", "1.0.0.1"] and .services.edge.dns == ["1.1.1.1", "1.0.0.1"] and .services.cloudflared.dns == ["1.1.1.1", "1.0.0.1"]'
expect 'criterion 1: Lima teagramd has no proxy environment' \
  '[.services.teagramd.environment | keys[] | select(. == "HTTP_PROXY" or . == "HTTPS_PROXY" or . == "NO_PROXY")] | length == 0'
expect 'criterion 1: Lima has no HAProxy or second server service' \
  '([.services | keys[]] | sort == ["cloudflared", "edge", "migrate", "postgres", "teagramd"])'
expect 'criterion 1: Lima edge config routes public WebSocket directly to teagramd' \
  '.services.edge.entrypoint[2] == "/etc/nginx/demo/lima-nginx.conf" and
    any(.services.edge.volumes[]; (.source | endswith("deploy/teagram-demo/nginx-config")) and .target == "/etc/nginx/demo" and .read_only) and
    ([.services.edge.volumes[] | select(.target == "/etc/nginx/demo/lima-nginx.conf")] | length == 0)'
expect 'criterion 1: edge is the only service at the trusted fixed backend address' \
  '.services.edge.networks.backend.ipv4_address == "198.18.130.2" and
    ([.services | to_entries[] | select(.value.networks.backend.ipv4_address? == "198.18.130.2") | .key] == ["edge"])'
expect 'criterion 1: direct public websocket listener trusts only the edge peer' \
  '.services.teagramd.environment.TG_WEBSOCKET_LISTEN_ADDR == "" and
    .services.teagramd.environment.TG_PUBLIC_WEBSOCKET_LISTEN_ADDR == ":2446" and
    .services.teagramd.environment.TG_CLIENT_ADDR_TRUST == "cf-connecting-ip" and
    .services.teagramd.environment.TG_CLIENT_ADDR_CF_PROXY_CIDRS == "198.18.130.2/32" and
    (.services.teagramd.environment | has("TG_CLIENT_ADDR_PROXY_CIDRS") | not)'
expect 'criterion 1: every service pins both nofile limits to 1048576' \
  '[.services[] | select(.ulimits.nofile.soft != 1048576 or .ulimits.nofile.hard != 1048576)] | length == 0'
expect 'criterion 1: teagramd uses the existing filtered egress network' \
  '.services.teagramd.networks.backend.ipv4_address == "198.18.130.253" and .services.teagramd.networks.egress.gw_priority == 1 and .networks.backend.internal == true and .networks.egress.ipam.config[0].subnet == "198.18.132.0/24" and .networks.egress.enable_ipv6 == false'
expect 'criterion 1: postgres remains backend-only and teagramd remains private' \
  '([.services.postgres.networks | keys[]] == ["backend"]) and
    ((.services.teagramd.ports // []) | length == 0) and
    .services.teagramd.read_only == true'
expect 'cloudflared readiness is host-probed without a container healthcheck' \
  '.services.cloudflared.profiles == ["tunnel"] and (.services.cloudflared | has("healthcheck") | not)'
expect 'cloudflared metrics bind to its fixed edge address' \
  '.services.cloudflared.command[5] == "198.18.133.3:20241" and .services.cloudflared.networks.edge.ipv4_address == "198.18.133.3"'
if grep -Fq 'TEAGRAM_DEMO_TEST_OMIT_CLOUDFLARED=1' "$SCRIPT_DIR/test-startup-memory.sh" \
  && grep -Fq 'compose up --detach --wait --wait-timeout 240 teagramd edge' "$SCRIPT_DIR/test-startup-memory.sh" \
  && grep -Fq 'wget -q -O /dev/null -T 3 http://edge:8080/' "$SCRIPT_DIR/test-startup-memory.sh" \
  && grep -Fq 'http://teagramd:2446/apiws' "$SCRIPT_DIR/test-startup-memory.sh" \
  && grep -Fq "wget -q -O /dev/null -T 3 --header='CF-Connecting-IP: 127.0.0.1' http://edge:8080/healthz" "$SCRIPT_DIR/test-startup-memory.sh" \
  && grep -Fq 'verify_client_ip_trust' "$SCRIPT_DIR/test-startup-memory.sh" \
  && grep -Fq 'CF-Connecting-IP: not-an-ip' "$SCRIPT_DIR/test-startup-memory.sh" \
  && grep -Fq 'invalid != 400' "$SCRIPT_DIR/test-startup-memory.sh" \
  && grep -Fq 'probe_public_websocket_listener' "$SCRIPT_DIR/test-startup-memory.sh" \
  && grep -Fq 'probe_lima_health' "$SCRIPT_DIR/test-startup-memory.sh" \
  && [[ ! -e "$SCRIPT_DIR/ci-tunnel-fixture.conf" ]] \
  && ! grep -Eqi 'trycloudflare|ci-tunnel|internal: true' "$SCRIPT_DIR/test-startup-memory.sh"; then
  ok 'CI probes the edge listener and then Lima health without hiding client-IP logs'
else
  not_ok 'CI probes the edge listener and then Lima health without hiding client-IP logs'
fi

if grep -Fq 'supervisor=supervise-daemon' "$SCRIPT_DIR/install-egress-isolation.sh" \
  && grep -Fq 'command_args_foreground="stack-supervise"' "$SCRIPT_DIR/install-egress-isolation.sh" \
  && grep -Fq 'start_pre() {' "$SCRIPT_DIR/install-egress-isolation.sh" \
  && grep -Fq '/run/teagram-demo-stack-started-at' "$SCRIPT_DIR/install-egress-isolation.sh" \
  && grep -Fq 'start_oom_event_monitor' "$SCRIPT_DIR/install-egress-isolation.sh" \
  && grep -Fq 'record-oom-events.sh' "$SCRIPT_DIR/install-egress-isolation.sh" \
  && grep -Fq 'oom-event-monitor-control.py' "$SCRIPT_DIR/install-egress-isolation.sh" \
  && grep -Fq 'oom-events.log' "$SCRIPT_DIR/install-egress-isolation.sh" \
  && grep -Fq 'respawn_max=0' "$SCRIPT_DIR/install-egress-isolation.sh" \
  && grep -Fq 'need teagram-demo-egress' "$SCRIPT_DIR/install-egress-isolation.sh" \
  && grep -Fq 'after tailscale' "$SCRIPT_DIR/install-egress-isolation.sh" \
  && grep -Fq 'stack_reconcile_locked' "$SCRIPT_DIR/install-egress-isolation.sh" \
  && grep -Fq 'shared lima deploy lock' "$SCRIPT_DIR/install-egress-isolation.sh"; then
  ok 'OpenRC supervises service recovery after firewall-first startup'
else
  not_ok 'OpenRC supervises service recovery after firewall-first startup'
fi

if python3 - "$SCRIPT_DIR/install-egress-isolation.sh" <<'PY'
from pathlib import Path
import sys


installer = Path(sys.argv[1]).read_text(encoding="utf-8")
openrc_stack = installer.split('cat >"$temp_file" <<\'OPENRC\'\n', 2)[2].split(
    "\nOPENRC", 1
)[0]
if "rm -f /run/teagram-demo-stack-oom-monitor.pid" in openrc_stack:
    raise SystemExit("OpenRC must preserve the monitor PID for safe stale-process cleanup")
supervisor = installer.split("stack_supervise() {", 1)[1].split(
    "\n}\n\ninstall_openrc_services()", 1
)[0]
monitor_start = supervisor.find("start_oom_event_monitor")
stack_start = supervisor.find("stack_start_locked")
if monitor_start < 0 or stack_start < 0 or monitor_start > stack_start:
    raise SystemExit("Lima OOM event monitor must start before Compose startup")
PY
then
  ok 'Lima OOM event monitor starts before Compose startup'
else
  not_ok 'Lima OOM event monitor starts before Compose startup'
fi

if grep -Fq 'FIREWALL_LOCK_TIMEOUT_SECONDS=30' "$SCRIPT_DIR/install-egress-isolation.sh" \
  && grep -Fq 'Lock order is deploy.lock (FD 9), then this leaf lock (FD 8).' \
    "$SCRIPT_DIR/install-egress-isolation.sh" \
  && grep -Fq 'leaf lock second' "$SCRIPT_DIR/egress-isolation-threat-model.md" \
  && grep -Eq 'read-only .*check.* takes no lock' "$SCRIPT_DIR/egress-isolation-threat-model.md"; then
  ok 'firewall mutations use the documented bounded leaf lock'
else
  not_ok 'firewall mutations use the documented bounded leaf lock'
fi

if grep -Fq 'egress-isolation-threat-model.md' "$SCRIPT_DIR/README.md"; then
  ok 'Lima egress threat model is listed with the firewall files'
else
  not_ok 'Lima egress threat model is listed with the firewall files'
fi

for script in test-startup-memory.sh migrate-memory-probe.sh verify-runtime.sh record-oom-events.sh \
  record-oom-events.py oom-event-monitor-control.py; do
  if [[ -x "$SCRIPT_DIR/$script" ]]; then
    ok "Lima memory check is executable: $script"
  else
    not_ok "Lima memory check is executable: $script"
  fi
done

python3 - "$SCRIPT_DIR/test-startup-memory.sh" "$SCRIPT_DIR/verify-runtime.sh" \
  "$SCRIPT_DIR/migrate-memory-probe.sh" \
  "$LIMA_COMPOSE" \
  "$REPO_ROOT/.github/scripts/write-lima-blob-mode-fixture.py" \
  "$REPO_ROOT/.github/workflows/ci.yml" \
  "$SCRIPT_DIR/README.md" \
  "$SCRIPT_DIR/migration-memory-gate.sh" \
  "$SCRIPT_DIR/seed-memory-watch.sh" <<'PY'
from pathlib import Path
import re
import sys


startup = Path(sys.argv[1]).read_text(encoding="utf-8")
runtime = Path(sys.argv[2]).read_text(encoding="utf-8")
migration_probe = Path(sys.argv[3]).read_text(encoding="utf-8")
lima_compose = Path(sys.argv[4]).read_text(encoding="utf-8")
fixture_writer = Path(sys.argv[5]).read_text(encoding="utf-8")
workflow = Path(sys.argv[6]).read_text(encoding="utf-8")
readme = Path(sys.argv[7]).read_text(encoding="utf-8")
memory_gate = Path(sys.argv[8]).read_text(encoding="utf-8")
seed_watch_source = Path(sys.argv[9]).read_text(encoding="utf-8")
required_startup = [
    "compose up --detach",
    "LIMA_POSTGRES_CAP_MIB must be an integer from 1 through 200",
    'mem_limit: ${LIMA_POSTGRES_CAP_MIB}m',
    'memswap_limit: ${LIMA_POSTGRES_CAP_MIB}m',
    'postgres_cap_override_mib=${LIMA_POSTGRES_CAP_MIB:-compose}',
    '"teagramd": 64 * 1024 * 1024',
    '"edge": 16 * 1024 * 1024',
    'long_running_limit != 196 * 1024 * 1024',
    'compose --profile tunnel config --format json > "$TMP_DIR/rendered-compose.json"',
    "--prepare-lima-runtime",
    "demo_prepare_runtime_secret_access",
    'blob-mode-state.py" authority',
    "record-oom-events.sh",
    "verify_key_volume",
    'source "$SCRIPT_DIR/migration-memory-gate.sh"',
    'source "$SCRIPT_DIR/seed-memory-watch.sh"',
    'postgres_memory_max_count "$cgroup"',
    'seed-phase-start phase=%s max=%s oom_kill=%s',
    'Lima cgroup memory checkpoint: %s sample=%s',
    'report_postgres_seed_log_events "$pg_id" "$seed_started_at"',
    "verify_scenario first-start",
    'stop "$EVENT_MONITOR_PID" "$EVENT_MONITOR_TOKEN" 5',
    'TEAGRAM_DEMO_TEST_OMIT_CLOUDFLARED=1',
    'http://edge:8080/',
    "CF-Connecting-IP: 127.0.0.1",
    'CF-Connecting-IP: not-an-ip',
    'invalid != 400',
    "http://edge:8080/healthz",
    "docker image inspect teagramd:local",
    "TEAGRAM_DEMO_IMAGE_REF=teagramd:local",
    'long_running_limit > 200 * 1024 * 1024',
    'CI long-running Compose limits exceed 200 MiB',
]
if any(value not in startup for value in required_startup):
    raise SystemExit("Lima memory CI must prepare and measure a full production-shaped stack")
frontdoor_probe = startup.split("probe_frontdoor() {", 1)[1].split("\n}", 1)[0]
health_probe = startup.split("probe_lima_health() {", 1)[1].split("\n}", 1)[0]
if "http://edge:8080/" not in frontdoor_probe or "/healthz" in frontdoor_probe:
    raise SystemExit("frontdoor readiness must not consume teagramd's throttled client-IP trust log")
if "CF-Connecting-IP: 127.0.0.1" not in health_probe or "http://edge:8080/healthz" not in health_probe:
    raise SystemExit("Lima health probes must send the trusted client-address header")
startup_flow = startup.split("compose up --detach --wait --wait-timeout 240 teagramd edge", 1)[1].split(
    'case "$MODE"', 1
)[0]
if not (
    startup_flow.index("probe_frontdoor")
    < startup_flow.index("probe_public_websocket_listener")
    < startup_flow.index("verify_client_ip_trust")
    < startup_flow.index("probe_lima_health")
):
    raise SystemExit("Lima readiness must wait for the public WebSocket port without throttling the client-IP trust log")
compose_body = startup.split("compose() {", 1)[1].split("\n}", 1)[0]
if (
    'compose_args+=(--file "$FIXTURE_ROOT/deploy/teagram-demo/lima/compose.hub-fallback.yml")'
    not in compose_body
    or 'compose_args+=(--file "$TEAGRAM_COMPOSE_HUB_FALLBACK_FILE")' in compose_body
):
    raise SystemExit("Lima memory fallback must use the Lima-only Compose override")
if (
    "POSTGRES_IMAGE=$(compose config --format json | jq -er '.services.postgres.image')"
    not in startup
    or startup.count('"$POSTGRES_IMAGE"') != 2
    or "mirror.gcr.io/library/postgres" in startup
):
    raise SystemExit("both Lima volume probes must use the PostgreSQL image from effective Compose config")
required_migration_probe = [
    '"$ATLAS_BIN" "$@" &',
    'while kill -0 "$child"',
    'memory.peak',
    'memory.events',
    'memory.stat',
    '"anon"',
    '"shmem"',
    '"kernel"',
    'sleep 0.05',
    'headroom=$((limit - max_unreclaimable))',
    'migrate peak=%s bytes unreclaimable=%s bytes limit=%s bytes headroom=%s bytes',
]
if any(value not in migration_probe for value in required_migration_probe):
    raise SystemExit("Lima migration probe must sample unreclaimable memory during Atlas and retain raw peak")
if "verify_migration_probe_line" not in startup or "headroom >= 2 * 1024 * 1024" not in memory_gate:
    raise SystemExit("Lima startup memory check must apply the tested migration memory gate")
if "MODE=first-start" not in startup or 'case "$MODE" in' not in startup:
    raise SystemExit("Lima memory probe must keep first-start as its default scenario")
first_start_scenario = re.search(
    r'(?ms)^case "\$MODE" in\n  first-start\)\n(?P<body>.*?)(?=^  reseed\))',
    startup,
)
if first_start_scenario is None or "run_demo_seed" in first_start_scenario.group("body"):
    raise SystemExit("the first-start gate must not run demo-seed")
for value in (
    'compose --profile memory-test run --name "$SEED_CONTAINER_NAME" --no-deps --pull never demo-seed',
    "activate_seed_server",
    "restore_production_server",
    "run_demo_seed initial",
    "run_demo_seed reseed",
    "verify_scenario after-reseed",
    "sleep 3600",
    "verify_scenario after-idle-3600s",
):
    if value not in startup:
        raise SystemExit(f"Lima reseed and idle probes omit {value}")
if "TG_CLIENT_ADDR_PROXY_CIDRS" in startup or "TG_CLIENT_ADDR_CF_PROXY_CIDRS:" in startup:
    raise SystemExit("Lima seed probe must not drop or replace the mandatory edge proxy allowlist")
seed_kill = re.search(r"(?ms)^kill_seed_container\(\) \{\n(?P<body>.*?)^\}", seed_watch_source)
seed_wait = re.search(r"(?ms)^wait_seed_container_stopped\(\) \{\n(?P<body>.*?)^\}", seed_watch_source)
seed_watch = re.search(r"(?ms)^watch_seed_postgres\(\) \{\n(?P<body>.*?)^\}", seed_watch_source)
seed_runner = re.search(r"(?ms)^run_demo_seed\(\) \{\n(?P<body>.*?)^\}", startup)
cleanup = re.search(r"(?ms)^cleanup\(\) \{\n(?P<body>.*?)^\}", startup)
kill_failure = (
    re.search(r"else(?P<body>.*?)\n  fi", seed_kill.group("body"), re.S)
    if seed_kill is not None
    else None
)
if (
    seed_kill is None
    or "docker kill" not in seed_kill.group("body")
    or "wait_seed_container_stopped" not in seed_kill.group("body")
    or 'kill_status=$?' not in seed_kill.group("body")
    or 'return "$kill_status"' not in seed_kill.group("body")
    or seed_wait is None
    or "could not confirm demo-seed container stopped" not in seed_wait.group("body")
    or kill_failure is None
    or "wait_seed_container_stopped" not in kill_failure.group("body")
    or 'return "$kill_status"' not in kill_failure.group("body")
    or seed_watch is None
    or "if ! kill_seed_container" not in seed_watch.group("body")
    or "postgres_oom_kill_count" not in seed_watch.group("body")
    or "oom_kill_now > oom_kill_start" not in seed_watch.group("body")
    or re.search(r"kill_seed_container\s+\|\|", startup)
    or seed_runner is None
    or "postgres_oom_kill_count \"$cgroup\"" not in seed_runner.group("body")
    or "postgres_memory_max_count \"$cgroup\"" not in seed_runner.group("body")
    or '"$oom_kill_start"' not in seed_runner.group("body")
    or 'report_postgres_seed_log_events "$pg_id" "$seed_started_at"' not in seed_runner.group("body")
    or 'report_postgres_seed_container_state "$pg_id" "$phase"' not in seed_runner.group("body")
    or 'report_postgres_seed_headroom "$cgroup" "$phase" "$oom_kill_start"' not in seed_runner.group("body")
    or cleanup is None
):
    raise SystemExit("Lima seed watcher must surface stop errors and confirm the container stopped")
seed_runner_body = seed_runner.group("body")
if not (
    0 <= seed_runner_body.find("if watch_seed_postgres")
    < seed_runner_body.find('if wait "$seed_pid"')
    < seed_runner_body.find('if ((status != 0))')
    < seed_runner_body.find('report_postgres_seed_container_state "$pg_id"')
    < seed_runner_body.find('report_postgres_seed_log_events "$pg_id" "$seed_started_at"')
    < seed_runner_body.find('return "$status"')
):
    raise SystemExit("Lima seed watcher must report Postgres state and logs before returning a seed error")
cleanup_body = cleanup.group("body")
if not (
    0 <= cleanup_body.find('kill -KILL "$SEED_PID"')
    < cleanup_body.find('wait "$SEED_PID"')
):
    raise SystemExit("Lima seed cleanup must bound the Compose client wait after stop errors")
reseed_scenario = re.search(
    r"(?ms)^  reseed\)\n(?P<body>.*?)(?=^  idle-soak\))",
    startup,
)
idle_scenario = re.search(
    r"(?ms)^  idle-soak\)\n(?P<body>.*?)(?=^esac$)",
    startup,
)
for name, scenario, ordered_values in (
    (
        "reseed",
        reseed_scenario,
        (
            "prepare_seed_fixture",
            "activate_seed_server",
            "run_demo_seed initial",
            "run_demo_seed reseed",
            "verify_scenario after-reseed seed-server",
            "restore_production_server",
            "verify_scenario after-reseed restored-server",
        ),
    ),
    (
        "idle soak",
        idle_scenario,
        (
            "prepare_seed_fixture",
            "activate_seed_server",
            "run_demo_seed initial",
            "verify_scenario after-seed seed-server",
            "restore_production_server",
            "verify_scenario after-seed restored-server",
            "sleep 3600",
            "verify_scenario after-idle-3600s",
        ),
    ),
):
    positions = [] if scenario is None else [scenario.group("body").find(value) for value in ordered_values]
    if scenario is None or any(position < 0 for position in positions) or positions != sorted(positions):
        raise SystemExit(f"Lima {name} probe must measure the seed-serving and restored server in order")
service_names = re.findall(r"(?m)^  ([A-Za-z0-9_-]+):$", lima_compose.split("services:\n", 1)[1].split("\nvolumes:", 1)[0])
if sorted(service_names) != ["cloudflared", "edge", "migrate", "postgres", "teagramd"]:
    raise SystemExit("Lima Compose must render exactly postgres, migrate, teagramd, edge, and cloudflared")
key_volume_check = startup.split("verify_key_volume() {", 1)[1].split("\n}", 1)[0]
if "--user 65532:65532" not in key_volume_check:
    raise SystemExit("Lima key-volume metadata must be checked as its owning runtime user")
if "key volume metadata mismatch" not in key_volume_check or "expected uid:gid:mode=%s actual=%s" not in key_volume_check:
    raise SystemExit("Lima key-volume metadata failures must report expected and actual ownership and mode")
if any(value in startup for value in (
    'chmod 0644 "$SECRETS_DIR/turnstile-secret-key"',
    'chmod 0644 "$SECRETS_DIR/turnstile-qa-bypass-token"',
    'chmod 0777 "$TMP_DIR/blob-data"',
)):
    raise SystemExit("Lima memory fixtures must preserve production secret and blob ownership")
if "write-lima-blob-mode-fixture.py" in startup:
    raise SystemExit("Lima memory startup must use the production first-start authority")
if (
    "create_initial_authority" not in fixture_writer
    or "validate_published_fixture" not in fixture_writer
    or "current_authority" in fixture_writer
    or "--validate-only" not in fixture_writer
    or 'mount.get("type") != "bind"' not in fixture_writer
    or 'mount.get("target") == "/var/lib/teagramd-blobs"' not in fixture_writer
    or 'storage_id = "lima-bind:"' not in fixture_writer
    or "rendered_key_volume" not in fixture_writer
    or "rendered_authority_bind" not in fixture_writer
    or '"metadata": key_metadata' not in fixture_writer
    or 'mount.get("target") == "/run/teagramd/blob-mode"' not in fixture_writer
    or 'mount.get("read_only") is not True' not in fixture_writer
):
    raise SystemExit("Lima blob-mode fixture must publish the rendered bind and key-volume metadata")
job = re.search(r"(?ms)^  test-compose:\n(?P<body>.*?)(?=^  [A-Za-z0-9_-]+:\n|\Z)", workflow)
if job is None:
    raise SystemExit("CI must define the Compose test job for Lima full-stack memory checks")
job_body = job.group("body")
if re.search(
    r"(?m)^      - name: (?:Diagnose a seed-time PostgreSQL kill at 49 MiB|"
    r"Add 49 MiB seed diagnostic to the job summary|Upload 49 MiB seed diagnostic)$",
    job_body,
):
    raise SystemExit("CI Compose test job must not rerun the recorded 49 MiB seed diagnostic on every PR")
step = re.search(
    r"(?ms)^      - name: Verify Lima startup, reseed, and nofile 1048576\n"
    r"(?P<body>.*?)(?=^      - name: |\Z)",
    job_body,
)
if step is None or "bash deploy/teagram-demo/lima/test-startup-memory.sh --reseed" not in step.group("body"):
    raise SystemExit("CI Compose test job must run the full-stack Lima startup and reseed memory checks")
if job_body.find("name: Build image") > job_body.find("name: Verify Lima startup, reseed, and nofile 1048576"):
    raise SystemExit("Lima full-stack memory check must reuse the image built in test-compose")
if "timeout-minutes: 45" not in step.group("body") or "timeout-minutes: 75" not in job_body:
    raise SystemExit("Lima startup and reseed need a 45-minute step and a 75-minute Compose job budget")
soak_workflow_path = Path(sys.argv[6]).with_name("lima-memory-soak.yml")
if not soak_workflow_path.exists():
    raise SystemExit("Lima one-hour memory soak workflow is missing")
soak_workflow = soak_workflow_path.read_text(encoding="utf-8")
if "Issue key shown in the job summary" not in soak_workflow:
    raise SystemExit("Lima idle-soak issue input must describe how the key is used")
for value in (
    "workflow_dispatch:",
    "      issue:",
    "        required: true",
    "    name: 'test: lima-memory-soak'",
    "timeout-minutes: 120",
    "timeout-minutes: 100",
    "bash deploy/teagram-demo/lima/test-startup-memory.sh --idle-soak",
    "name: lima-memory-soak-${{ github.run_id }}",
):
    if value not in soak_workflow:
        raise SystemExit(f"Lima one-hour dispatch workflow omits {value}")
for service in ("postgres", "teagramd", "edge", "cloudflared"):
    if service not in runtime:
        raise SystemExit(f"Lima runtime memory verification omits {service}")
if "nofile_soft=1048576" not in startup or "nofile_hard=1048576" not in startup:
    raise SystemExit("Lima startup memory report must state both nofile limits")
if "check_nofile" not in runtime or "nofile soft and hard limits must both be 1048576" not in runtime:
    raise SystemExit("Lima runtime verification must inspect every container's nofile limits")
if "ONE_SHOT_SERVICES=(migrate)" not in runtime:
    raise SystemExit("Lima runtime memory verification omits the migration one-shot service")
if "TEAGRAM_DEMO_COMPOSE_PROJECT_NAME" not in runtime or "TEAGRAM_DEMO_MEMORY_SCENARIO" not in runtime:
    raise SystemExit("Lima runtime memory verification must support isolated, labeled checkpoints")
if "SAMPLE=${TEAGRAM_DEMO_MEMORY_SAMPLE:-end-of-start}" not in runtime or "sample=%s service=%s" not in runtime:
    raise SystemExit("Lima runtime headroom report must label each end-of-checkpoint sample")
if "historical full-stack first start with a" not in readme or not re.search(
    r"does not establish current 68 MiB reseed\s+headroom",
    readme,
):
    raise SystemExit("Lima memory README must label the 56 MiB first-start evidence as historical")
bootstrap = readme.split("## Bootstrap image before first start", 1)[1].split("## Memory budget", 1)[0]
required_bootstrap = [
    "demo-image-digest-<SHA>",
    "demo-image-digest.txt",
    "gh run download",
    "wait for CI on that commit to complete successfully before downloading its artifact",
    "older bootstrap image",
    "first `Deploy demo.` fails",
]
if any(value not in bootstrap for value in required_bootstrap):
    raise SystemExit("Lima first-start README must pin the current main image digest and explain the strict preflight")
bootstrap_lines = bootstrap.splitlines()
run_id_line = next((i for i, line in enumerate(bootstrap_lines) if line.startswith("CI_RUN_ID=")), -1)
run_id_guard_line = "if [[ ! $CI_RUN_ID =~ ^[0-9]+$ ]]; then"
run_id_guard_index = bootstrap_lines.index(run_id_guard_line) if run_id_guard_line in bootstrap_lines else -1
wait_message_line = next(
    (i for i, line in enumerate(bootstrap_lines) if "wait for CI on that commit" in line),
    -1,
)
run_id_exit_line = "  exit 1"
run_id_exit_index = bootstrap_lines.index(run_id_exit_line) if run_id_exit_line in bootstrap_lines else -1
run_id_guard_end_index = next(
    (i for i in range(run_id_guard_index + 1, len(bootstrap_lines)) if bootstrap_lines[i] == "fi"),
    -1,
)
download_dir_line = "DIGEST_DIR=$(mktemp -d)"
download_line = next(
    (i for i, line in enumerate(bootstrap_lines) if line.startswith("gh run download ")),
    -1,
)
download_gate_line = '  --dir "$DIGEST_DIR" &&'
digest_print_line = '  cat "$DIGEST_DIR/demo-image-digest.txt"'
download_dir_index = bootstrap_lines.index(download_dir_line) if download_dir_line in bootstrap_lines else -1
download_gate_index = bootstrap_lines.index(download_gate_line) if download_gate_line in bootstrap_lines else -1
digest_print_index = bootstrap_lines.index(digest_print_line) if digest_print_line in bootstrap_lines else -1
if (
    "set -euo pipefail" not in bootstrap_lines
    or min(
        run_id_line,
        run_id_guard_index,
        wait_message_line,
        run_id_exit_index,
        run_id_guard_end_index,
        download_dir_index,
        download_line,
        download_gate_index,
        digest_print_index,
    ) < 0
    or not (
        run_id_line
        < run_id_guard_index
        < wait_message_line
        < run_id_exit_index
        < run_id_guard_end_index
        < download_line
    )
    or not (download_dir_index < download_line < download_gate_index < digest_print_index)
):
    raise SystemExit("Lima bootstrap must require a successful run ID and print only after a fresh download succeeds")
bootstrap_reference = (
    "TEAGRAM_DEMO_IMAGE_REF=registry.tailaa4918.ts.net/teagram-server/teagram-server-demo@sha256:<64-hex-digits-after-sha256-prefix>"
)
if bootstrap_reference not in bootstrap.splitlines():
    raise SystemExit("Lima bootstrap example must contain one sha256 prefix and a 64-hex placeholder")
if "chmod 0600 \"$REPORT_FILE\"" in startup or startup.count("chmod 0644 \"$REPORT_FILE\"") < 2:
    raise SystemExit("Lima memory report must stay readable by the summary and upload steps")
if "test: compose` job starts the pinned full stack" not in readme:
    raise SystemExit("Lima memory README must describe the full-stack first-start probe")
PY

run_seed_oom_watch_case() {
  local fixture=$TMP_DIR/seed-watch-oom report=$TMP_DIR/seed-watch-oom.txt
  local harness=$TMP_DIR/seed-watch-oom-test.sh output=$TMP_DIR/seed-watch-oom.out
  mkdir -p "$fixture"
  printf 'low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n' > "$fixture/memory.events"
  printf '0\n' > "$fixture/memory.current"
  printf 'anon 0\nfile 0\nkernel 0\nshmem 0\n' > "$fixture/memory.stat"
  : > "$fixture/cgroup.procs"
  cat > "$harness" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
fixture=$1
source_file=$2
REPORT_FILE=$3
PROJECT=seed-watch-oom-test
source "$source_file"

docker() {
  case ${1:-} in
    inspect) printf 'running false 0\n' ;;
    ps)
      [[ -e $fixture/seed-killed ]] || printf 'seed-container\n'
      ;;
    kill)
      touch "$fixture/seed-killed"
      ;;
    *) printf 'unexpected docker command: %s\n' "$*" >&2; return 2 ;;
  esac
}

sleep() {
  local count=0
  [[ ! -f $fixture/sleep-count ]] || count=$(<"$fixture/sleep-count")
  count=$((count + 1))
  printf '%s\n' "$count" > "$fixture/sleep-count"
  if [[ ${1:-} == 2 && ! -e $fixture/oom-injected ]]; then
    printf 'low 0\nhigh 0\nmax 0\noom 1\noom_kill 1\n' > "$fixture/memory.events.tmp"
    mv "$fixture/memory.events.tmp" "$fixture/memory.events"
    touch "$fixture/oom-injected"
  fi
}

status=0
if watch_seed_postgres "$$" "$SECONDS" "$fixture" postgres-container 0 initial; then
  printf 'watcher unexpectedly accepted a PostgreSQL backend OOM kill\n' >&2
  exit 1
else
  status=$?
fi
[[ $status == 1 ]] || { printf 'watcher exited %s instead of 1\n' "$status" >&2; exit 1; }
[[ -e $fixture/seed-killed ]] || { printf 'watcher did not kill demo-seed\n' >&2; exit 1; }
[[ $(<"$fixture/sleep-count") == 1 ]] || { printf 'watcher did not fail on the first OOM sample\n' >&2; exit 1; }
grep -Fq 'seed-postgres-oom-kill phase=initial t=' "$REPORT_FILE" \
  || { printf 'watcher did not report the backend OOM kill\n' >&2; exit 1; }
SH
  chmod 755 "$harness"
  if bash "$harness" "$fixture" "$SCRIPT_DIR/seed-memory-watch.sh" "$report" > "$output" 2>&1; then
    ok 'Lima seed watcher kills demo-seed and fails on a PostgreSQL backend OOM kill'
  else
    not_ok 'Lima seed watcher kills demo-seed and fails on a PostgreSQL backend OOM kill'
    cat "$output" >&2
    [[ ! -f $report ]] || cat "$report" >&2
  fi
}

run_seed_oom_watch_case

run_seed_runner_oom_report_case() {
  local fixture=$TMP_DIR/seed-runner-oom report=$TMP_DIR/seed-runner-oom.txt
  local harness=$TMP_DIR/seed-runner-oom-test.sh output=$TMP_DIR/seed-runner-oom.out
  mkdir -p "$fixture"
  printf 'low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n' > "$fixture/memory.events"
  printf '0\n' > "$fixture/memory.current"
  printf 'anon 0\nfile 0\nkernel 0\nshmem 0\n' > "$fixture/memory.stat"
  : > "$fixture/cgroup.procs"
  printf '71303168\n' > "$fixture/memory.max"
  cat > "$fixture/postgres.log" <<'LOG'
2026-12-03 08:00:28.966 LOG: client backend (PID 244) was terminated by signal 9: Killed
2026-12-03 08:00:28.966 LOG: terminating any other active server processes
2026-12-03 08:00:29.002 LOG: all server processes terminated; reinitializing
LOG
  cat > "$harness" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
fixture=$1
source_file=$2
REPORT_FILE=$3
PROJECT=seed-runner-oom-test
SEED_PID=
source "$source_file"

postgres_cgroup_dir() { printf '%s\n' "$fixture"; }

compose() {
  case ${1:-} in
    ps) printf 'postgres-container\n' ;;
    --profile)
      while [[ ! -e $fixture/seed-killed ]]; do command sleep 0.01; done
      ;;
    *) printf 'unexpected compose command: %s\n' "$*" >&2; return 2 ;;
  esac
}

docker() {
  case ${1:-} in
    inspect)
      case ${3:-} in
        '{{.State.Status}} {{.State.OOMKilled}} {{.State.ExitCode}}') printf 'running false 0\n' ;;
        '{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}}') printf 'running 0 false\n' ;;
        *) printf 'unexpected inspect format: %s\n' "${3:-}" >&2; return 2 ;;
      esac
      ;;
    logs) cat "$fixture/postgres.log" ;;
    ps) [[ -e $fixture/seed-killed ]] || printf 'seed-container\n' ;;
    kill) touch "$fixture/seed-killed" ;;
    *) printf 'unexpected docker command: %s\n' "$*" >&2; return 2 ;;
  esac
}

sleep() {
  if [[ ${1:-} == 2 && ! -e $fixture/oom-injected ]]; then
    printf 'low 0\nhigh 0\nmax 1\noom 1\noom_kill 1\n' > "$fixture/memory.events.tmp"
    mv "$fixture/memory.events.tmp" "$fixture/memory.events"
    touch "$fixture/oom-injected"
  elif [[ ${1:-} != 1 ]]; then
    printf 'unexpected sleep: %s\n' "$*" >&2
    return 2
  fi
}
SH
  sed -n '/^run_demo_seed() {$/,/^}$/p' "$SCRIPT_DIR/test-startup-memory.sh" >> "$harness"
  cat >> "$harness" <<'SH'

: > "$REPORT_FILE"
status=0
if run_demo_seed initial; then
  printf 'run_demo_seed unexpectedly accepted a PostgreSQL cgroup OOM kill\n' >&2
  exit 1
else
  status=$?
fi
[[ $status == 1 ]] || { printf 'run_demo_seed exited %s instead of 1\n' "$status" >&2; exit 1; }
[[ -e $fixture/seed-killed ]] || { printf 'run_demo_seed did not stop demo-seed\n' >&2; exit 1; }
grep -Fq 'seed-phase-start phase=initial max=0 oom_kill=0' "$REPORT_FILE" \
  || { printf 'failed seed report omitted the phase counter baseline\n' >&2; exit 1; }
grep -Fq 'seed-sample phase=initial ' "$REPORT_FILE" \
  || { printf 'failed seed report omitted the phase label on memory samples\n' >&2; exit 1; }
grep -Fq 'seed-postgres-container-state status=running exit=0 OOMKilled=false' "$REPORT_FILE" \
  || { printf 'failed seed report omitted Docker container OOMKilled state\n' >&2; exit 1; }
grep -Fq 'seed-postgres-backend-sigkill pid=244' "$REPORT_FILE" \
  || { printf 'failed seed report omitted the backend SIGKILL pid\n' >&2; exit 1; }
grep -Eq '^FAIL PostgreSQL memory headroom phase=initial .*oom_kill=1$' "$REPORT_FILE" \
  || { printf 'failed seed report did not name the memory failure\n' >&2; exit 1; }
wait "$SEED_PID"
SH
  chmod 755 "$harness"
  if bash "$harness" "$fixture" "$SCRIPT_DIR/seed-memory-watch.sh" "$report" > "$output" 2>&1; then
    ok 'Lima seed runner reports PostgreSQL state and backend logs before returning on cgroup OOM'
  else
    not_ok 'Lima seed runner reports PostgreSQL state and backend logs before returning on cgroup OOM'
    cat "$output" >&2
    [[ ! -f $report ]] || cat "$report" >&2
  fi
}

run_seed_runner_oom_report_case

# Runs one seed phase. live is the memory.stat the watcher samples while the seed
# runs; usage drops as soon as it has been read once, and the seed exits only
# after that sample. A nonzero oom_kill is raised by the seed just before it
# fails. The reported peak must cover every logged sample.
run_seed_headroom_case() {
  local description=$1 live=$2 oom_kill=$3 expected=$4 pattern=$5 name=$6
  local fixture=$TMP_DIR/seed-headroom-$name report=$TMP_DIR/seed-headroom-$name.txt
  local harness=$TMP_DIR/seed-headroom-$name-test.sh output=$TMP_DIR/seed-headroom-$name.out
  mkdir -p "$fixture"
  printf 'low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n' > "$fixture/memory.events"
  printf '0\n' > "$fixture/memory.current"
  printf '%b' "$live" > "$fixture/memory.stat"
  printf 'anon 1000000\nfile 0\nkernel 0\nshmem 0\n' > "$fixture/memory.stat.after"
  printf '71303168\n' > "$fixture/memory.max"
  : > "$fixture/cgroup.procs"
  cat > "$harness" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
fixture=$1
source_file=$2
REPORT_FILE=$3
oom_kill=$4
PROJECT=seed-headroom-test
SEED_PID=
source "$source_file"

postgres_cgroup_dir() { printf '%s\n' "$fixture"; }

# A spike that is gone by the next read of memory.stat.
awk() {
  local status=0
  command awk "$@" || status=$?
  [[ ${!#} != "$fixture/memory.stat" ]] || cp "$fixture/memory.stat.after" "$fixture/memory.stat"
  return "$status"
}

compose() {
  case ${1:-} in
    ps) printf 'postgres-container\n' ;;
    --profile)
      local waited=0
      until [[ -e $fixture/sampled || -e $fixture/seed-killed ]]; do
        ((++waited < 1000)) || return 3
        command sleep 0.01
      done
      ((oom_kill == 0)) && return 0
      printf 'low 0\nhigh 0\nmax 1\noom 1\noom_kill %s\n' "$oom_kill" > "$fixture/memory.events.tmp"
      mv "$fixture/memory.events.tmp" "$fixture/memory.events"
      return 1
      ;;
    *) printf 'unexpected compose command: %s\n' "$*" >&2; return 2 ;;
  esac
}

docker() {
  case ${1:-} in
    inspect)
      case ${3:-} in
        '{{.State.Status}} {{.State.OOMKilled}} {{.State.ExitCode}}') printf 'running false 0\n' ;;
        '{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}}') printf 'running 0 false\n' ;;
        *) return 1 ;;
      esac
      ;;
    ps) [[ -e $fixture/seed-killed ]] || printf 'seed-container\n' ;;
    kill)
      cp "$fixture/memory.stat.after" "$fixture/memory.stat"
      touch "$fixture/seed-killed"
      ;;
    logs) ;;
    *) printf 'unexpected docker command: %s\n' "$*" >&2; return 2 ;;
  esac
}

# The watcher sleeps 2 seconds only after it has taken a sample.
sleep() {
  [[ ${1:-} != 2 ]] || touch "$fixture/sampled"
  command sleep 0.01
}
SH
  sed -n '/^run_demo_seed() {$/,/^}$/p' "$SCRIPT_DIR/test-startup-memory.sh" >> "$harness"
  cat >> "$harness" <<'SH'

: > "$REPORT_FILE"
run_demo_seed reseed
SH
  local status=0
  bash "$harness" "$fixture" "$SCRIPT_DIR/seed-memory-watch.sh" "$report" "$oom_kill" \
    > "$output" 2>&1 || status=$?
  if [[ $status == "$expected" ]] && grep -Eq "$pattern" "$report" &&
    awk '{ split("", kv); for (i = 2; i <= NF; i++) { split($i, f, "="); kv[f[1]] = f[2] } }
      $1 == "seed-sample" { sum = kv["anon"] + kv["shmem"] + kv["kernel"]; if (sum > logged) logged = sum }
      $1 == "seed-postgres-headroom" { peak = kv["unreclaimable"] + 0 }
      END { exit logged > peak }' "$report"; then
    ok "$description"
  else
    not_ok "$description"
    cat "$output" >&2
    [[ ! -f $report ]] || cat "$report" >&2
  fi
}

# 71303168 - 14000000 = 57303168 unreclaimable bytes is the most a phase may use.
run_seed_headroom_case 'Lima seed phase passes with 14 MB of PostgreSQL headroom' \
  'anon 57303168\nkernel 0\nshmem 0\n' 0 0 \
  '^seed-postgres-headroom phase=reseed .* headroom=14000000 ' at-minimum
run_seed_headroom_case 'Lima seed phase fails by name below 14 MB of PostgreSQL headroom' \
  'anon 57303169\nkernel 0\nshmem 0\n' 0 1 \
  '^FAIL PostgreSQL memory headroom phase=reseed headroom=13999999 ' below-minimum
run_seed_headroom_case 'Lima seed phase gates the peak sampled while the seed ran' \
  'anon 45000000\nshmem 14000000\nkernel 5000000\n' 0 1 \
  '^FAIL PostgreSQL memory headroom phase=reseed headroom=7303168 ' live-peak
run_seed_headroom_case 'Lima seed phase names a backend OOM kill that only failed a query' \
  'anon 1000000\nkernel 0\nshmem 0\n' 1 1 \
  '^FAIL PostgreSQL memory headroom phase=reseed .* oom_kill=1$' oom-kill
run_seed_headroom_case 'Lima seed phase fails by name when a sample lacks a memory counter' \
  'anon 1000000\nshmem 0\n' 0 1 \
  '^FAIL PostgreSQL memory headroom phase=reseed: could not sample the cgroup$' missing-counter
run_seed_headroom_case 'Lima seed phase fails by name when a memory counter is not a number' \
  'anon unknown\nkernel 0\nshmem 0\n' 0 1 \
  '^FAIL PostgreSQL memory headroom phase=reseed: could not sample the cgroup$' bad-counter

run_seed_unsampled_case() {
  local fixture=$TMP_DIR/seed-headroom-unsampled report=$TMP_DIR/seed-headroom-unsampled.txt
  local output=$TMP_DIR/seed-headroom-unsampled.out status=0
  mkdir -p "$fixture"
  printf 'oom_kill 0\n' > "$fixture/memory.events"
  printf '0\n' > "$fixture/memory.current"
  printf 'anon 1000000\nkernel 0\nshmem 0\n' > "$fixture/memory.stat"
  printf '71303168\n' > "$fixture/memory.max"
  # shellcheck disable=SC2016
  REPORT_FILE=$report bash -c 'set -Eeuo pipefail
source "$1"
report_postgres_seed_headroom "$2" reseed 0' _ "$SCRIPT_DIR/seed-memory-watch.sh" "$fixture" \
    > "$output" 2>&1 || status=$?
  if [[ $status == 1 ]] && grep -Fxq \
    'FAIL PostgreSQL memory headroom phase=reseed: no sample while the seed ran' "$report"; then
    ok 'Lima seed phase fails by name without a sample taken while the seed ran'
  else
    not_ok 'Lima seed phase fails by name without a sample taken while the seed ran'
    cat "$output" >&2
  fi
}

run_seed_unsampled_case

run_seed_postgres_stop_case() {
  local fixture=$TMP_DIR/seed-watch-postgres-stop report=$TMP_DIR/seed-watch-postgres-stop.txt
  local harness=$TMP_DIR/seed-watch-postgres-stop-test.sh output=$TMP_DIR/seed-watch-postgres-stop.out
  mkdir -p "$fixture"
  printf 'low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n' > "$fixture/memory.events"
  printf '0\n' > "$fixture/memory.current"
  printf 'anon 0\nfile 0\nkernel 0\nshmem 0\n' > "$fixture/memory.stat"
  : > "$fixture/cgroup.procs"
  cat > "$harness" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
fixture=$1
source_file=$2
REPORT_FILE=$3
PROJECT=seed-watch-postgres-stop-test
source "$source_file"

docker() {
  case ${1:-} in
    inspect)
      if [[ -e $fixture/postgres-stopped ]]; then
        printf 'exited false 137\n'
      else
        printf 'running false 0\n'
      fi
      ;;
    ps)
      [[ -e $fixture/seed-killed ]] || printf 'seed-container\n'
      ;;
    kill)
      touch "$fixture/seed-killed"
      ;;
    *) printf 'unexpected docker command: %s\n' "$*" >&2; return 2 ;;
  esac
}

sleep() {
  [[ ${1:-} == 2 ]] || { printf 'unexpected sleep: %s\n' "$*" >&2; return 2; }
  local count=0
  [[ ! -f $fixture/sleep-count ]] || count=$(<"$fixture/sleep-count")
  printf '%s\n' "$((count + 1))" > "$fixture/sleep-count"
  touch "$fixture/postgres-stopped"
}

if ! watch_seed_postgres "$$" "$SECONDS" "$fixture" postgres-container 0 initial; then
  printf 'watcher failed while stopping demo-seed after PostgreSQL exited\n' >&2
  exit 1
fi
[[ -e $fixture/seed-killed ]] || { printf 'watcher did not kill demo-seed\n' >&2; exit 1; }
[[ $(<"$fixture/sleep-count") == 1 ]] || { printf 'watcher did not stop on the first stopped-container sample\n' >&2; exit 1; }
grep -Eq 'seed-postgres-container-stopped .*status=exited exit=137 OOMKilled=false' "$REPORT_FILE" \
  || { printf 'watcher did not report the stopped PostgreSQL container\n' >&2; exit 1; }
SH
  chmod 755 "$harness"
  if bash "$harness" "$fixture" "$SCRIPT_DIR/seed-memory-watch.sh" "$report" > "$output" 2>&1; then
    ok 'Lima seed watcher stops demo-seed promptly when PostgreSQL exits'
  else
    not_ok 'Lima seed watcher stops demo-seed promptly when PostgreSQL exits'
    cat "$output" >&2
    [[ ! -f $report ]] || cat "$report" >&2
  fi
}

run_seed_postgres_stop_case

run_seed_kill_error_case() {
  local fixture=$TMP_DIR/seed-watch-kill-error
  local harness=$TMP_DIR/seed-watch-kill-error-test.sh output=$TMP_DIR/seed-watch-kill-error.out
  mkdir -p "$fixture"
  cat > "$harness" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
fixture=$1
source_file=$2
PROJECT=seed-watch-kill-error-test
source "$source_file"

docker() {
  case ${1:-} in
    ps)
      local count=0
      [[ ! -f $fixture/ps-count ]] || count=$(<"$fixture/ps-count")
      count=$((count + 1))
      printf '%s\n' "$count" > "$fixture/ps-count"
      if ((count == 1)); then
        printf 'seed-container\n'
      fi
      ;;
    kill)
      printf 'injected docker kill failure\n' >&2
      return 42
      ;;
    *) printf 'unexpected docker command: %s\n' "$*" >&2; return 2 ;;
  esac
}

status=0
if kill_seed_container; then
  printf 'docker kill failure was masked by the stopped-container check\n' >&2
  exit 1
else
  status=$?
fi
[[ $status == 42 ]] || { printf 'kill_seed_container returned %s instead of 42\n' "$status" >&2; exit 1; }
[[ $(<"$fixture/ps-count") == 2 ]] || { printf 'seed stop was not confirmed after docker kill failed\n' >&2; exit 1; }
SH
  chmod 755 "$harness"
  if bash "$harness" "$fixture" "$SCRIPT_DIR/seed-memory-watch.sh" > "$output" 2>&1; then
    ok 'Lima seed watcher preserves Docker kill failures after confirming the seed stopped'
  else
    not_ok 'Lima seed watcher preserves Docker kill failures after confirming the seed stopped'
    cat "$output" >&2
  fi
}

run_seed_kill_error_case

run_seed_postgres_log_case() {
  local fixture=$TMP_DIR/seed-postgres-log report=$TMP_DIR/seed-postgres-log.txt
  local harness=$TMP_DIR/seed-postgres-log-test.sh output=$TMP_DIR/seed-postgres-log.out
  mkdir -p "$fixture"
  cat > "$fixture/postgres.log" <<'LOG'
2026-12-03 08:00:28.966 LOG: client backend (PID 244) was terminated by signal 9: Killed
2026-12-03 08:00:28.966 DETAIL: Failed process was running: commit
2026-12-03 08:00:28.966 LOG: terminating any other active server processes
2026-12-03 08:00:29.002 LOG: all server processes terminated; reinitializing
LOG
  cat > "$harness" <<'SH'
#!/usr/bin/env bash
set -Eeuo pipefail
fixture=$1
source_file=$2
REPORT_FILE=$3
source "$source_file"
docker() {
  case ${1:-} in
    logs)
      [[ ${2:-} == --since && ${3:-} == 2026-12-03T08:00:00Z &&
        ${4:-} == postgres-container ]] || {
        printf 'unexpected docker logs arguments: %s\n' "$*" >&2
        return 2
      }
      cat "$fixture/postgres.log"
      ;;
    inspect)
      [[ ${2:-} == --format && ${3:-} == '{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}}' &&
        ${4:-} == postgres-container ]] || {
        printf 'unexpected docker inspect arguments: %s\n' "$*" >&2
        return 2
      }
      printf 'exited 137 false\n'
      ;;
    *) printf 'unexpected docker command: %s\n' "$*" >&2; return 2 ;;
  esac
}
: > "$REPORT_FILE"
report_postgres_seed_container_state postgres-container
report_postgres_seed_log_events postgres-container 2026-12-03T08:00:00Z
grep -Fq 'seed-postgres-container-stopped status=exited exit=137 OOMKilled=false' "$REPORT_FILE" \
  || { printf 'report omitted the Postgres container exit state\n' >&2; exit 1; }
grep -Fq 'seed-postgres-backend-sigkill pid=244' "$REPORT_FILE" \
  || { printf 'report omitted the backend SIGKILL marker\n' >&2; exit 1; }
grep -Fq 'seed-postgres-recovery-started' "$REPORT_FILE" \
  || { printf 'report omitted postmaster recovery start\n' >&2; exit 1; }
grep -Fq 'seed-postgres-reinitializing' "$REPORT_FILE" \
  || { printf 'report omitted postmaster reinitialization\n' >&2; exit 1; }
if grep -Fq 'Failed process was running' "$REPORT_FILE"; then
  printf 'report leaked PostgreSQL query text\n' >&2
  exit 1
fi
SH
  chmod 755 "$harness"
  if bash "$harness" "$fixture" "$SCRIPT_DIR/seed-memory-watch.sh" "$report" > "$output" 2>&1; then
    ok 'Lima seed diagnostics retain sanitized PostgreSQL backend kill and recovery events'
  else
    not_ok 'Lima seed diagnostics retain sanitized PostgreSQL backend kill and recovery events'
    cat "$output" >&2
    [[ ! -f $report ]] || cat "$report" >&2
  fi
}

run_seed_postgres_log_case

render_fixture_compose() {
  local checkout=$1 destination=$2
  jq --arg source "$checkout/.state/blob-mode" \
    '.services.teagramd.volumes |= map(if .target == "/run/teagramd/blob-mode" then .source = $source else . end)' \
    "$LIMA_JSON" > "$destination"
}

create_lima_blob_fixture() {
  local checkout=$1 rendered_compose=$2
  mkdir -p "$checkout/deploy"
  cp -a -- "$REPO_ROOT/deploy/teagram-demo" "$checkout/deploy/teagram-demo"
  render_fixture_compose "$checkout" "$rendered_compose"
  python3 "$REPO_ROOT/.github/scripts/write-lima-blob-mode-fixture.py" \
    --checkout "$checkout" \
    --rendered-compose "$rendered_compose" \
    --expected-blob-source /srv/teagram-demo-blobs/data \
    --key-volume-metadata "$KEY_VOLUME_METADATA_FILE" >/dev/null
}

FIRST_START_CHECKOUT=$TMP_DIR/lima-first-start-checkout
FIRST_START_BLOB_MOUNT=$TMP_DIR/lima-first-start-blobs
FIRST_START_BLOB_DATA=$FIRST_START_BLOB_MOUNT/data
FIRST_START_COMPOSE=$TMP_DIR/lima-first-start-compose.json
FIRST_START_ENV=$TMP_DIR/lima-first-start.env
FIRST_START_DOCKER_LOG=$TMP_DIR/lima-first-start-docker.log
FIRST_START_OUTPUT=$TMP_DIR/lima-first-start.out
mkdir -p "$FIRST_START_CHECKOUT/deploy" "$FIRST_START_BLOB_DATA"
cp -a -- "$REPO_ROOT/deploy/teagram-demo" "$FIRST_START_CHECKOUT/deploy/teagram-demo"
# init-demo.sh validates the env file; the shared fixture password is
# deliberately non-hex so the leak checks can find it, so use a valid one here.
VALID_PASSWORD_FIXTURE=$(printf 'b%.0s' {1..64})
use_valid_password() {
  sed -i "s/^POSTGRES_PASSWORD=.*/POSTGRES_PASSWORD=$VALID_PASSWORD_FIXTURE/" "$1"
}
cp -- "$ENV_FILE" "$FIRST_START_ENV"
use_valid_password "$FIRST_START_ENV"
chmod 0600 "$FIRST_START_ENV"
jq --arg mode_source "$FIRST_START_CHECKOUT/.state/blob-mode" \
  --arg blob_source "$FIRST_START_BLOB_DATA" '
  .services.teagramd.volumes |= map(
    if .target == "/run/teagramd/blob-mode" then .source = $mode_source
    elif .target == "/var/lib/teagramd-blobs" then .source = $blob_source
    else . end
  )
' "$LIMA_JSON" > "$FIRST_START_COMPOSE"
chmod 0600 "$FIRST_START_COMPOSE"

run_lima_prepare() {
  local checkout=$1 env_file=$2 rendered_compose=$3 docker_log=$4
  PATH="$MOCK_BIN:$PATH" \
    TEAGRAM_TEST_REAL_DOCKER="$REAL_DOCKER" \
    TEAGRAM_TEST_CONFIG_FILE="$rendered_compose" \
    TEAGRAM_TEST_DOCKER_LOG="$docker_log" \
    TEAGRAM_DEMO_LIMA_ENV_FILE="$env_file" \
    TEAGRAM_DEMO_SECRETS_DIR="$SECRETS_DIR" \
    DEMO_DEPLOY_TARGET=charlie \
    "$checkout/deploy/teagram-demo/init-demo.sh" --prepare-lima-runtime
}

lima_authority_snapshot() {
  python3 - "$1" <<'PY'
import hashlib
import pathlib
import sys

root = pathlib.Path(sys.argv[1])
for path in sorted(root.rglob("*")):
    if path.is_file() and not path.is_symlink():
        print(f"{path.relative_to(root)}:{hashlib.sha256(path.read_bytes()).hexdigest()}")
PY
}

MODE_PATH=$FIRST_START_CHECKOUT/.state/blob-mode/mode.json
JOURNAL_HEAD=$FIRST_START_CHECKOUT/.state/blob-mode/journal/0000000001.json
AUTHORITY_HELPER=$FIRST_START_CHECKOUT/deploy/teagram-demo/blob-mode/blob-mode-state.py
if run_lima_prepare "$FIRST_START_CHECKOUT" "$FIRST_START_ENV" "$FIRST_START_COMPOSE" \
  "$FIRST_START_DOCKER_LOG" > "$FIRST_START_OUTPUT" 2>&1; then
  EXPECTED_BLOB_ID="lima-bind:$(printf '%s' "$(readlink -f -- "$FIRST_START_BLOB_DATA")" | sha256sum | cut -d' ' -f1)"
  if [[ -f "$MODE_PATH" && -f "$JOURNAL_HEAD" && -s "$FIRST_START_DOCKER_LOG" ]] \
    && cmp -s "$MODE_PATH" "$JOURNAL_HEAD" \
    && python3 "$AUTHORITY_HELPER" authority \
      --state-dir "$FIRST_START_CHECKOUT/.state/blob-mode" \
      --report-root "$FIRST_START_CHECKOUT/.state/teagram-demo/reports" \
      > "$TMP_DIR/lima-first-start-authority.json" \
    && jq -e --arg blob_id "$EXPECTED_BLOB_ID" '
      .generation == 1
      and .outcome == "initial-local"
      and .backend == {"kind":"local","dir":"/var/lib/teagramd-blobs"}
      and .volumes.tgblobs == $blob_id
      and .volumes.rustfsdata == null
    ' "$MODE_PATH" >/dev/null; then
    FIRST_TRANSITION_ID=$(jq -er '.transition_id' "$MODE_PATH")
    FIRST_REPORT=$FIRST_START_CHECKOUT/.state/teagram-demo/reports/teagramd-blob-mode-report-$FIRST_TRANSITION_ID.json
    if jq -e '.inspection_kind == "lima-first-start" and .target.source == "rendered-lima-compose"' \
      "$FIRST_REPORT" >/dev/null; then
      ok 'Lima runtime first start publishes and validates the production blob-mode authority'
    else
      not_ok 'Lima runtime first start publishes and validates the production blob-mode authority'
    fi
  else
    not_ok 'Lima runtime first start publishes and validates the production blob-mode authority'
    cat "$FIRST_START_OUTPUT" >&2
  fi
else
  not_ok 'Lima runtime first start publishes and validates the production blob-mode authority'
  cat "$FIRST_START_OUTPUT" >&2
fi

if [[ -f "$MODE_PATH" ]]; then
  AUTHORITY_BEFORE=$(lima_authority_snapshot "$FIRST_START_CHECKOUT/.state/blob-mode")
  DOCKER_CALLS_BEFORE=$(< "$FIRST_START_DOCKER_LOG")
  if run_lima_prepare "$FIRST_START_CHECKOUT" "$FIRST_START_ENV" "$FIRST_START_COMPOSE" \
    "$FIRST_START_DOCKER_LOG" > "$FIRST_START_OUTPUT" 2>&1; then
    AUTHORITY_AFTER=$(lima_authority_snapshot "$FIRST_START_CHECKOUT/.state/blob-mode")
    DOCKER_CALLS_AFTER=$(< "$FIRST_START_DOCKER_LOG")
    if [[ "$AUTHORITY_AFTER" == "$AUTHORITY_BEFORE" && "$DOCKER_CALLS_AFTER" == "$DOCKER_CALLS_BEFORE" ]]; then
      ok 'Lima runtime preparation preserves an existing authority and journal'
    else
      not_ok 'Lima runtime preparation preserves an existing authority and journal'
    fi
  else
    not_ok 'Lima runtime preparation preserves an existing authority and journal'
    cat "$FIRST_START_OUTPUT" >&2
  fi
else
  not_ok 'Lima runtime preparation preserves an existing authority and journal'
fi

JOURNAL_CHECKOUT=$TMP_DIR/lima-journal-without-mode
JOURNAL_ENV=$TMP_DIR/lima-journal-without-mode.env
JOURNAL_FILE=$JOURNAL_CHECKOUT/.state/blob-mode/journal/0000000001.json
JOURNAL_DOCKER_LOG=$TMP_DIR/lima-journal-without-mode-docker.log
mkdir -p "$JOURNAL_CHECKOUT/deploy" "$(dirname "$JOURNAL_FILE")"
cp -a -- "$REPO_ROOT/deploy/teagram-demo" "$JOURNAL_CHECKOUT/deploy/teagram-demo"
cp -- "$ENV_FILE" "$JOURNAL_ENV"
use_valid_password "$JOURNAL_ENV"
chmod 0600 "$JOURNAL_ENV"
printf 'preserve journal without mode\n' > "$JOURNAL_FILE"
chmod 0644 "$JOURNAL_FILE"
JOURNAL_SHA_BEFORE=$(sha256sum "$JOURNAL_FILE")
if run_lima_prepare "$JOURNAL_CHECKOUT" "$JOURNAL_ENV" "$FIRST_START_COMPOSE" \
  "$JOURNAL_DOCKER_LOG" > "$FIRST_START_OUTPUT" 2>&1; then
  not_ok 'Lima runtime preparation refuses a journal without mode.json'
elif grep -Fq 'blob-mode journal exists without mode.json' "$FIRST_START_OUTPUT" \
  && [[ ! -e "$JOURNAL_CHECKOUT/.state/blob-mode/mode.json" ]] \
  && [[ "$(sha256sum "$JOURNAL_FILE")" == "$JOURNAL_SHA_BEFORE" ]] \
  && [[ ! -e "$JOURNAL_DOCKER_LOG" ]]; then
  ok 'Lima runtime preparation refuses a journal without mode.json'
else
  not_ok 'Lima runtime preparation refuses a journal without mode.json'
  cat "$FIRST_START_OUTPUT" >&2
fi

# Keep the artifact digest from masking the mount mismatch each test exercises.
publish_fixture_report_for_compose() {
  local checkout=$1 rendered_compose=$2
  python3 - "$checkout" "$rendered_compose" <<'PY'
import hashlib
import json
import pathlib
import sys

checkout = pathlib.Path(sys.argv[1])
rendered_compose = pathlib.Path(sys.argv[2])
state = checkout / ".state/blob-mode"
record_path = state / "mode.json"
journal_path = state / "journal/0000000001.json"
record = json.loads(record_path.read_text(encoding="utf-8"))
report_path = checkout / ".state/teagram-demo/reports" / (
    f"teagramd-blob-mode-report-{record['transition_id']}.json"
)
report = json.loads(report_path.read_text(encoding="utf-8"))
target = report.get("target")
if not isinstance(target, dict):
    raise SystemExit("published Lima blob-mode report has no rendered target")
target["artifact_sha256"] = hashlib.sha256(rendered_compose.read_bytes()).hexdigest()
report_bytes = (json.dumps(report, sort_keys=True, separators=(",", ":")) + "\n").encode()
report_path.write_bytes(report_bytes)
record["evidence"]["report_sha256"] = hashlib.sha256(report_bytes).hexdigest()
record_bytes = (json.dumps(record, sort_keys=True, separators=(",", ":")) + "\n").encode()
journal_path.write_bytes(record_bytes)
record_path.write_bytes(record_bytes)
PY
}

assert_fixture_error() {
  local expected_error=$1 description=$2 output
  shift 2
  if output=$("$@" 2>&1); then
    not_ok "$description"
  elif [[ $output == *"$expected_error"* ]]; then
    ok "$description"
  else
    printf 'expected validator error containing %s, got:\n%s\n' \
      "$expected_error" "$output" >&2
    not_ok "$description"
  fi
}

LIMA_BLOB_FIXTURE=$TMP_DIR/lima-blob-mode-fixture
LIMA_BLOB_FIXTURE_COMPOSE=$TMP_DIR/lima-blob-mode-compose.json
KEY_VOLUME_METADATA_FILE=$TMP_DIR/key-volume-metadata.txt
printf '65532:65532:700\n65532:65532:600\n' > "$KEY_VOLUME_METADATA_FILE"
mkdir -p "$LIMA_BLOB_FIXTURE/deploy"
cp -a -- "$REPO_ROOT/deploy/teagram-demo" "$LIMA_BLOB_FIXTURE/deploy/teagram-demo"
render_fixture_compose "$LIMA_BLOB_FIXTURE" "$LIMA_BLOB_FIXTURE_COMPOSE"
if python3 "$REPO_ROOT/.github/scripts/write-lima-blob-mode-fixture.py" \
  --checkout "$LIMA_BLOB_FIXTURE" \
  --rendered-compose "$LIMA_BLOB_FIXTURE_COMPOSE" \
  --expected-blob-source /srv/teagram-demo-blobs/data \
  --key-volume-metadata "$KEY_VOLUME_METADATA_FILE" >/dev/null; then
  ok 'Lima runtime blob-mode fixture validates against rendered Lima mounts'
else
  not_ok 'Lima runtime blob-mode fixture validates against rendered Lima mounts'
fi
LIMA_BLOB_MISMATCH_FIXTURE=$TMP_DIR/lima-blob-mode-mismatch-fixture
LIMA_BLOB_MISMATCH_COMPOSE=$TMP_DIR/lima-blob-mode-mismatch-compose.json
mkdir -p "$LIMA_BLOB_MISMATCH_FIXTURE/deploy"
cp -a -- "$REPO_ROOT/deploy/teagram-demo" "$LIMA_BLOB_MISMATCH_FIXTURE/deploy/teagram-demo"
render_fixture_compose "$LIMA_BLOB_MISMATCH_FIXTURE" "$LIMA_BLOB_MISMATCH_COMPOSE"
jq '.services.teagramd.volumes |= map(if .target == "/var/lib/teagramd-blobs" then .type = "volume" else . end)' \
  "$LIMA_BLOB_MISMATCH_COMPOSE" > "$TAMPERED_CONFIG_DIR/blob-volume.json"
if python3 "$REPO_ROOT/.github/scripts/write-lima-blob-mode-fixture.py" \
  --checkout "$LIMA_BLOB_MISMATCH_FIXTURE" \
  --rendered-compose "$TAMPERED_CONFIG_DIR/blob-volume.json" \
  --expected-blob-source /srv/teagram-demo-blobs/data \
  --key-volume-metadata "$KEY_VOLUME_METADATA_FILE" >/dev/null 2>&1; then
  not_ok 'Lima blob-mode fixture rejects a rendered blob mount type mismatch'
else
  ok 'Lima blob-mode fixture rejects a rendered blob mount type mismatch'
fi

LIMA_BLOB_TAMPER_FIXTURE=$TMP_DIR/lima-blob-mode-tampered-fixture
LIMA_BLOB_TAMPER_COMPOSE=$TMP_DIR/lima-blob-mode-tampered-compose.json
create_lima_blob_fixture "$LIMA_BLOB_TAMPER_FIXTURE" "$LIMA_BLOB_TAMPER_COMPOSE"
python3 - "$LIMA_BLOB_TAMPER_FIXTURE" <<'PY'
import hashlib
import json
import pathlib
import sys

checkout = pathlib.Path(sys.argv[1])
state = checkout / ".state/blob-mode"
record_path = state / "mode.json"
record = json.loads(record_path.read_text(encoding="utf-8"))
report_path = checkout / ".state/teagram-demo/reports" / (
    f"teagramd-blob-mode-report-{record['transition_id']}.json"
)
report = json.loads(report_path.read_text(encoding="utf-8"))
report["lima_ci_fixture"]["blob_mount"]["source"] = "/srv/unexpected-blob-bind"
report_bytes = (json.dumps(report, sort_keys=True, separators=(",", ":")) + "\n").encode()
report_path.write_bytes(report_bytes)
record["evidence"]["report_sha256"] = hashlib.sha256(report_bytes).hexdigest()
record_bytes = (json.dumps(record, sort_keys=True, separators=(",", ":")) + "\n").encode()
(state / "journal/0000000001.json").write_bytes(record_bytes)
record_path.write_bytes(record_bytes)
PY
assert_fixture_error \
  'published Lima blob-mode report disagrees with rendered bind or key-volume metadata' \
  'Lima test validator rejects published bind-source drift' \
  python3 "$REPO_ROOT/.github/scripts/write-lima-blob-mode-fixture.py" \
  --validate-only \
  --checkout "$LIMA_BLOB_TAMPER_FIXTURE" \
  --rendered-compose "$LIMA_BLOB_TAMPER_COMPOSE" \
  --expected-blob-source /srv/teagram-demo-blobs/data \
  --key-volume-metadata "$KEY_VOLUME_METADATA_FILE"

LIMA_KEY_TAMPER_FIXTURE=$TMP_DIR/lima-key-volume-tampered-fixture
LIMA_KEY_TAMPER_COMPOSE=$TMP_DIR/lima-key-volume-tampered-compose.json
create_lima_blob_fixture "$LIMA_KEY_TAMPER_FIXTURE" "$LIMA_KEY_TAMPER_COMPOSE"
python3 - "$LIMA_KEY_TAMPER_FIXTURE" <<'PY'
import hashlib
import json
import pathlib
import sys

checkout = pathlib.Path(sys.argv[1])
state = checkout / ".state/blob-mode"
record_path = state / "mode.json"
record = json.loads(record_path.read_text(encoding="utf-8"))
report_path = checkout / ".state/teagram-demo/reports" / (
    f"teagramd-blob-mode-report-{record['transition_id']}.json"
)
report = json.loads(report_path.read_text(encoding="utf-8"))
report["lima_ci_fixture"]["key_volume"]["name"] = "unexpected_tgkey"
report_bytes = (json.dumps(report, sort_keys=True, separators=(",", ":")) + "\n").encode()
report_path.write_bytes(report_bytes)
record["evidence"]["report_sha256"] = hashlib.sha256(report_bytes).hexdigest()
record_bytes = (json.dumps(record, sort_keys=True, separators=(",", ":")) + "\n").encode()
(state / "journal/0000000001.json").write_bytes(record_bytes)
record_path.write_bytes(record_bytes)
PY
assert_fixture_error \
  'published Lima blob-mode report disagrees with rendered bind or key-volume metadata' \
  'Lima test validator rejects published key-volume drift' \
  python3 "$REPO_ROOT/.github/scripts/write-lima-blob-mode-fixture.py" \
  --validate-only \
  --checkout "$LIMA_KEY_TAMPER_FIXTURE" \
  --rendered-compose "$LIMA_KEY_TAMPER_COMPOSE" \
  --expected-blob-source /srv/teagram-demo-blobs/data \
  --key-volume-metadata "$KEY_VOLUME_METADATA_FILE"

LIMA_BLOB_RECORD_TAMPER_FIXTURE=$TMP_DIR/lima-blob-mode-record-tampered-fixture
LIMA_BLOB_RECORD_TAMPER_COMPOSE=$TMP_DIR/lima-blob-record-tampered-compose.json
create_lima_blob_fixture \
  "$LIMA_BLOB_RECORD_TAMPER_FIXTURE" "$LIMA_BLOB_RECORD_TAMPER_COMPOSE"
python3 - "$LIMA_BLOB_RECORD_TAMPER_FIXTURE" <<'PY'
import json
import pathlib
import sys

checkout = pathlib.Path(sys.argv[1])
state = checkout / ".state/blob-mode"
record_path = state / "mode.json"
record = json.loads(record_path.read_text(encoding="utf-8"))
record["volumes"]["tgblobs"] = "lima-bind:" + "f" * 64
record_bytes = (json.dumps(record, sort_keys=True, separators=(",", ":")) + "\n").encode()
(state / "journal/0000000001.json").write_bytes(record_bytes)
record_path.write_bytes(record_bytes)
PY
assert_fixture_error \
  'published Lima blob-mode record does not describe the rendered blob bind' \
  'Lima test validator rejects a published record that disagrees with the rendered bind' \
  python3 "$REPO_ROOT/.github/scripts/write-lima-blob-mode-fixture.py" \
  --validate-only \
  --checkout "$LIMA_BLOB_RECORD_TAMPER_FIXTURE" \
  --rendered-compose "$LIMA_BLOB_RECORD_TAMPER_COMPOSE" \
  --expected-blob-source /srv/teagram-demo-blobs/data \
  --key-volume-metadata "$KEY_VOLUME_METADATA_FILE"

LIMA_AUTHORITY_MOUNT_MISSING_CONFIG=$TAMPERED_CONFIG_DIR/missing-mode-authority.json
LIMA_AUTHORITY_MOUNT_MISSING_BASE=$TMP_DIR/missing-mode-authority-base.json
LIMA_AUTHORITY_MOUNT_MISSING_FIXTURE=$TMP_DIR/lima-mode-mount-missing-fixture
create_lima_blob_fixture \
  "$LIMA_AUTHORITY_MOUNT_MISSING_FIXTURE" "$LIMA_AUTHORITY_MOUNT_MISSING_BASE"
jq '.services.teagramd.volumes |= map(select(.target != "/run/teagramd/blob-mode"))' \
  "$LIMA_AUTHORITY_MOUNT_MISSING_BASE" > "$LIMA_AUTHORITY_MOUNT_MISSING_CONFIG"
publish_fixture_report_for_compose \
  "$LIMA_AUTHORITY_MOUNT_MISSING_FIXTURE" "$LIMA_AUTHORITY_MOUNT_MISSING_CONFIG"
assert_fixture_error \
  'rendered Lima Compose config must have exactly one teagramd mode.json mount' \
  'Lima test validator rejects a missing teagramd mode.json mount' \
  python3 "$REPO_ROOT/.github/scripts/write-lima-blob-mode-fixture.py" \
  --validate-only \
  --checkout "$LIMA_AUTHORITY_MOUNT_MISSING_FIXTURE" \
  --rendered-compose "$LIMA_AUTHORITY_MOUNT_MISSING_CONFIG" \
  --expected-blob-source /srv/teagram-demo-blobs/data \
  --key-volume-metadata "$KEY_VOLUME_METADATA_FILE"

LIMA_AUTHORITY_MOUNT_WRITABLE_CONFIG=$TAMPERED_CONFIG_DIR/writable-mode-authority.json
LIMA_AUTHORITY_MOUNT_WRITABLE_FIXTURE=$TMP_DIR/lima-mode-mount-writable-fixture
LIMA_AUTHORITY_MOUNT_WRITABLE_BASE=$TMP_DIR/writable-mode-authority-base.json
create_lima_blob_fixture \
  "$LIMA_AUTHORITY_MOUNT_WRITABLE_FIXTURE" "$LIMA_AUTHORITY_MOUNT_WRITABLE_BASE"
jq '.services.teagramd.volumes |= map(if .target == "/run/teagramd/blob-mode" then .read_only = false else . end)' \
  "$LIMA_AUTHORITY_MOUNT_WRITABLE_BASE" > "$LIMA_AUTHORITY_MOUNT_WRITABLE_CONFIG"
publish_fixture_report_for_compose \
  "$LIMA_AUTHORITY_MOUNT_WRITABLE_FIXTURE" "$LIMA_AUTHORITY_MOUNT_WRITABLE_CONFIG"
assert_fixture_error \
  'rendered Lima teagramd mode.json mount mismatch' \
  'Lima test validator rejects a writable teagramd mode.json mount' \
  python3 "$REPO_ROOT/.github/scripts/write-lima-blob-mode-fixture.py" \
  --validate-only \
  --checkout "$LIMA_AUTHORITY_MOUNT_WRITABLE_FIXTURE" \
  --rendered-compose "$LIMA_AUTHORITY_MOUNT_WRITABLE_CONFIG" \
  --expected-blob-source /srv/teagram-demo-blobs/data \
  --key-volume-metadata "$KEY_VOLUME_METADATA_FILE"

LIMA_AUTHORITY_MOUNT_WRONG_SOURCE_CONFIG=$TAMPERED_CONFIG_DIR/wrong-mode-authority-source.json
LIMA_AUTHORITY_MOUNT_WRONG_SOURCE_FIXTURE=$TMP_DIR/lima-mode-mount-wrong-source-fixture
LIMA_AUTHORITY_MOUNT_WRONG_SOURCE_BASE=$TMP_DIR/wrong-mode-authority-source-base.json
create_lima_blob_fixture \
  "$LIMA_AUTHORITY_MOUNT_WRONG_SOURCE_FIXTURE" "$LIMA_AUTHORITY_MOUNT_WRONG_SOURCE_BASE"
jq --arg source "$LIMA_AUTHORITY_MOUNT_WRONG_SOURCE_FIXTURE/.state/other-blob-mode" \
  '.services.teagramd.volumes |= map(if .target == "/run/teagramd/blob-mode" then .source = $source else . end)' \
  "$LIMA_AUTHORITY_MOUNT_WRONG_SOURCE_BASE" > "$LIMA_AUTHORITY_MOUNT_WRONG_SOURCE_CONFIG"
publish_fixture_report_for_compose \
  "$LIMA_AUTHORITY_MOUNT_WRONG_SOURCE_FIXTURE" "$LIMA_AUTHORITY_MOUNT_WRONG_SOURCE_CONFIG"
assert_fixture_error \
  'rendered Lima teagramd mode.json mount mismatch' \
  'Lima test validator rejects a wrong teagramd mode.json bind source' \
  python3 "$REPO_ROOT/.github/scripts/write-lima-blob-mode-fixture.py" \
  --validate-only \
  --checkout "$LIMA_AUTHORITY_MOUNT_WRONG_SOURCE_FIXTURE" \
  --rendered-compose "$LIMA_AUTHORITY_MOUNT_WRONG_SOURCE_CONFIG" \
  --expected-blob-source /srv/teagram-demo-blobs/data \
  --key-volume-metadata "$KEY_VOLUME_METADATA_FILE"

# Exercise the runtime memory verifier against deterministic container and
# cgroup fixtures. The full-stack startup probe runs after the image build in CI.
MEMORY_TEST_BIN=$TMP_DIR/memory-test-bin
RUNTIME_FIXTURE=$TMP_DIR/runtime-memory-fixture
RUNTIME_PROC_ROOT=$RUNTIME_FIXTURE/proc
RUNTIME_CGROUP_ROOT=$RUNTIME_FIXTURE/cgroup
RUNTIME_MEMINFO=$RUNTIME_FIXTURE/meminfo
RUNTIME_EVENT_SINCE_FILE=$RUNTIME_FIXTURE/events-since
RUNTIME_EVENT_LOG=$RUNTIME_FIXTURE/oom-events.log
RUNTIME_EVENT_MONITOR_PID_FILE=$RUNTIME_FIXTURE/oom-events.pid
RUNTIME_EVENT_TOKEN=00000000-0000-0000-0000-000000000001
RUNTIME_EVENT_MONITOR_CONTROL=$MEMORY_TEST_BIN/oom-event-monitor-control.py
mkdir -p "$MEMORY_TEST_BIN" "$RUNTIME_PROC_ROOT" "$RUNTIME_CGROUP_ROOT"
cat > "$MEMORY_TEST_BIN/docker" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail

scenario=${TEAGRAM_TEST_MEMORY_CHECK:?}
if [[ ${1:-} == compose ]]; then
  action=
  for argument in "$@"; do
    case "$argument" in
      up|ps|down|logs) action=$argument ;;
    esac
  done
  case "$action" in
    ps)
      if [[ " $* " == *" --quiet "* ]]; then
        service=${!#}
        printf 'container-%s\n' "$service"
      fi
      exit 0
      ;;
    up|down|logs) exit 0 ;;
  esac
fi

if [[ ${1:-} == inspect ]]; then
  format=${3:-}
  id=${!#}
  service=${id#container-}
  if [[ $format == *'.HostConfig.Ulimits'* ]]; then
    printf '[{"Name":"nofile","Hard":1048576,"Soft":1048576}]\n'
    exit 0
  fi
  if [[ $format == *'.State.Pid'* ]]; then
    status=running
    exit_code=0
    oom_killed=false
    health=healthy
    case "$service" in
      postgres) limit=71303168; pid=41001 ;;
      teagramd) limit=67108864; pid=41002 ;;
      edge) limit=16777216; pid=41005 ;;
      cloudflared) limit=50331648; pid=41006; health=none ;;
      migrate) status=exited; limit=134217728; pid=0; health=none ;;
      *) printf 'unexpected runtime service: %s\n' "$service" >&2; exit 64 ;;
    esac
    if [[ $scenario == runtime-oom-killed && $service == teagramd ]]; then
      oom_killed=true
    fi
    if [[ $scenario == runtime-delayed-start ]]; then
      count_file=${TEAGRAM_TEST_RUNTIME_FIXTURE:?}/inspect-count-$service
      count=0
      [[ ! -r $count_file ]] || read -r count < "$count_file"
      count=$((count + 1))
      printf '%s\n' "$count" > "$count_file"
      if [[ $service == migrate && $count -le 2 ]]; then
        status=running
      elif [[ $service == cloudflared && $count -le 2 ]]; then
        health=starting
      fi
    fi
    if [[ $scenario == runtime-stalled-final-inspection && $service == teagramd ]]; then
      count_file=${TEAGRAM_TEST_RUNTIME_FIXTURE:?}/stall-inspect-count-$service
      count=0
      [[ ! -r $count_file ]] || read -r count < "$count_file"
      count=$((count + 1))
      printf '%s\n' "$count" > "$count_file"
      if ((count >= 2)); then
        sleep 30
      fi
    fi
    printf '%s %s %s %s %s %s\n' \
      "$status" "$exit_code" "$oom_killed" "$limit" "$pid" "$health"
    exit 0
  fi

  case "$service" in
    edge) limit=16777216 ;;
    *) printf 'unexpected service: %s\n' "$service" >&2; exit 64 ;;
  esac
  oom_killed=false
  if [[ $scenario == startup-oom-killed && $service == edge ]]; then
    oom_killed=true
  fi
  printf 'running true %s %s\n' "$oom_killed" "$limit"
  exit 0
fi

if [[ ${1:-} == exec ]]; then
  id=${2:-}
  service=${id#container-}
  case "$service" in
    edge) limit=16777216; peak=1572864 ;;
    *) printf 'unexpected service exec: %s\n' "$service" >&2; exit 64 ;;
  esac
  oom_kill=0
  if [[ $scenario == startup-oom-kill && $service == edge ]]; then
    oom_kill=1
  elif [[ $scenario == startup-low-headroom && $service == edge ]]; then
    peak=$((limit - 2097151))
  fi
  printf '%s %s\n' "$peak" "$oom_kill"
  exit 0
fi

printf 'unexpected docker invocation: %s\n' "$*" >&2
exit 64
EOF
chmod 755 "$MEMORY_TEST_BIN/docker"
cat > "$RUNTIME_EVENT_MONITOR_CONTROL" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
[[ ${1:-} == check && ${TEAGRAM_TEST_MEMORY_CHECK:?} != runtime-event-monitor-dead ]]
EOF
chmod 755 "$RUNTIME_EVENT_MONITOR_CONTROL"
EVENT_MONITOR_TEST_BIN=$TMP_DIR/oom-monitor-test-bin
mkdir -p "$EVENT_MONITOR_TEST_BIN"
cat > "$EVENT_MONITOR_TEST_BIN/docker-events-server.py" <<'PY'
#!/usr/bin/env python3
import calendar
import datetime
import json
import select
import socket
import sys
import time
from urllib.parse import parse_qs, urlsplit


socket_path, scenario = sys.argv[1:]
listener = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
listener.bind(socket_path)
listener.settimeout(10)
listener.listen(3)


def read_request(connection):
    request = b""
    while b"\r\n\r\n" not in request:
        chunk = connection.recv(4096)
        if not chunk:
            raise SystemExit("recorder closed before completing its Docker API request")
        request += chunk
    head, body = request.split(b"\r\n\r\n", 1)
    lines = head.decode("ascii").split("\r\n")
    method, target, _protocol = lines[0].split()
    headers = {}
    for line in lines[1:]:
        key, value = line.split(":", 1)
        headers[key.lower()] = value.strip()
    content_length = int(headers.get("content-length", "0"))
    while len(body) < content_length:
        body += connection.recv(4096)
    return method, target, body[:content_length]


def respond(connection, status, body=b""):
    reasons = {201: "Created", 204: "No Content"}
    connection.sendall(
        f"HTTP/1.1 {status} {reasons[status]}\r\n".encode("ascii")
        + f"Content-Length: {len(body)}\r\nConnection: close\r\n\r\n".encode("ascii")
        + body
    )


def send_event(stream, event):
    body = json.dumps(event, separators=(",", ":")).encode("utf-8") + b"\n"
    stream.sendall(f"{len(body):X}\r\n".encode("ascii") + body + b"\r\n")


event_stream = None
probe_token = None
for request_number in range(3):
    connection, _ = listener.accept()
    method, target, body = read_request(connection)
    parsed = urlsplit(target)
    if request_number == 0:
        if method != "GET" or parsed.path != "/events":
            raise SystemExit(f"unexpected Docker events request: {method} {target}")
        query = parse_qs(parsed.query)
        filters = json.loads(query.get("filters", ["{}"])[0])
        expected_filters = {"type": ["container", "network"]}
        expected_cursor = str(calendar.timegm(datetime.datetime.strptime(
            "2026-12-01T00:00:00Z", "%Y-%m-%dT%H:%M:%SZ").timetuple()))
        if filters != expected_filters or query.get("since") != [expected_cursor]:
            raise SystemExit(f"unexpected Docker event cursor or filters: {target}")
        event_stream = connection
        connection.sendall(
            b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n"
            b"Transfer-Encoding: chunked\r\n\r\n"
        )
        # Return headers before registering the stream; the recorder must wait
        # for the sentinel event below, not HTTP 200.
        continue

    if method == "POST" and parsed.path == "/networks/create":
        if request_number != 1 or event_stream is None:
            raise SystemExit(f"unexpected Docker network create request: {target}")
        payload = json.loads(body)
        network_name = payload.get("Name", "")
        labels = payload.get("Labels", {})
        probe_token = labels.get("com.teagram.demo.oom-monitor-token")
        if parsed.query or not probe_token or network_name != f"tdom-{probe_token}" \
                or payload.get("Driver") != "bridge" or payload.get("Internal") is not True \
                or labels.get("com.docker.compose.project") != "runtime-test":
            raise SystemExit("recorder did not create its isolated sentinel network")
        respond(connection, 201, json.dumps({"Id": "probe-network-id"}).encode("ascii"))
        if scenario == "recorder-live":
            time.sleep(0.05)
            send_event(event_stream, {
                "Type": "network",
                "Action": "create",
                "Actor": {"ID": "probe-network-id", "Attributes": {"name": network_name}},
            })
            send_event(event_stream, {
                "Type": "container",
                "Action": "oom",
                "Actor": {
                    "ID": "container-id",
                    "Attributes": {
                        "name": "container-teagramd",
                        "com.docker.compose.project": "runtime-test",
                    },
                },
            })
        connection.close()
        continue

    if method == "DELETE" and parsed.path == f"/networks/tdom-{probe_token}":
        if request_number != 2 or probe_token is None:
            raise SystemExit(f"unexpected Docker probe network removal: {target}")
        respond(connection, 204)
        connection.close()
        break
    raise SystemExit(f"unexpected Docker API request: {method} {target}")

if event_stream is None:
    raise SystemExit("recorder did not open a Docker event stream")
end = time.monotonic() + 8
while time.monotonic() < end:
    readable, _, _ = select.select([event_stream], [], [], 0.1)
    if readable and not event_stream.recv(1):
        break
else:
    raise SystemExit("recorder left its Docker event stream open after shutdown")
event_stream.close()
listener.close()
PY
chmod 755 "$EVENT_MONITOR_TEST_BIN/docker-events-server.py"

runtime_pid() {
  case "$1" in
    postgres) printf '41001\n' ;;
    teagramd) printf '41002\n' ;;
    edge) printf '41005\n' ;;
    cloudflared) printf '41006\n' ;;
    *) return 1 ;;
  esac
}

prepare_runtime_memory_fixture() {
  local scenario=$1 available_kib=$2 service pid limit cgroup_limit peak oom_kill anon kernel shmem
  mkdir -p "$RUNTIME_FIXTURE/secrets"
  if [[ $scenario == runtime-cloudflared-held-aside \
    || $scenario == runtime-cloudflared-blank-default ]]; then
    printf 'TUNNEL_TOKEN=\n' > "$RUNTIME_FIXTURE/secrets/cloudflared.env"
  elif [[ $scenario == runtime-cloudflared-token-key-missing ]]; then
    printf 'TUNNEL_TOKN=fixture-live-token\n' > "$RUNTIME_FIXTURE/secrets/cloudflared.env"
  elif [[ $scenario == runtime-cloudflared-token-missing ]]; then
    rm -f -- "$RUNTIME_FIXTURE/secrets/cloudflared.env"
  else
    printf 'TUNNEL_TOKEN=fixture-live-token\n' > "$RUNTIME_FIXTURE/secrets/cloudflared.env"
  fi
  for service in postgres teagramd edge cloudflared; do
    pid=$(runtime_pid "$service")
    case "$service" in
      postgres) limit=71303168 ;;
      teagramd) limit=67108864 ;;
      edge) limit=16777216 ;;
      cloudflared) limit=50331648 ;;
    esac
    cgroup_limit=$limit
    if [[ $scenario == runtime-cgroup-limit-mismatch && $service == edge ]]; then
      cgroup_limit=$((limit - 1))
    fi
    peak=$((limit / 2))
    anon=$((limit / 4))
    kernel=$((limit / 8))
    shmem=$((limit / 16))
    oom_kill=0
    if [[ $scenario == runtime-oom-kill && $service == edge ]]; then
      oom_kill=1
    elif [[ $scenario == runtime-transient-peak-overshoot && $service == postgres ]]; then
      peak=$((limit + 4096))
    elif [[ $scenario == runtime-low-headroom && $service == edge ]]; then
      anon=$((limit - 2097151 - kernel - shmem))
    elif [[ $scenario == runtime-cache-filled-peak && $service == postgres ]]; then
      peak=$limit
    fi
    mkdir -p "$RUNTIME_PROC_ROOT/$pid" "$RUNTIME_CGROUP_ROOT/lima-test/$service"
    printf '0::/lima-test/%s\n' "$service" > "$RUNTIME_PROC_ROOT/$pid/cgroup"
    printf '%s\n' "$peak" > "$RUNTIME_CGROUP_ROOT/lima-test/$service/memory.peak"
    printf '%s\n' "$cgroup_limit" > "$RUNTIME_CGROUP_ROOT/lima-test/$service/memory.max"
    printf 'low 0\nhigh 0\nmax 0\noom 0\noom_kill %s\n' "$oom_kill" \
      > "$RUNTIME_CGROUP_ROOT/lima-test/$service/memory.events"
    printf 'anon %s\nfile %s\nkernel %s\nshmem %s\n' "$anon" \
      "$((limit - anon - kernel - shmem))" "$kernel" "$shmem" \
      > "$RUNTIME_CGROUP_ROOT/lima-test/$service/memory.stat"
  done
  printf 'MemTotal: 1048576 kB\nMemAvailable: %s kB\n' "$available_kib" > "$RUNTIME_MEMINFO"
  printf '2026-12-01T00:00:00Z\n' > "$RUNTIME_EVENT_SINCE_FILE"
  printf 'START 2026-12-01T00:00:00Z\nREADY 2026-12-01T00:00:00Z 00000000-0000-0000-0000-000000000002\nREADY 2026-12-01T00:00:00Z %s\nMONITOR 2026-12-01T00:00:00Z\n' \
    "$RUNTIME_EVENT_TOKEN" > "$RUNTIME_EVENT_LOG"
  printf '41007 %s\n' "$RUNTIME_EVENT_TOKEN" > "$RUNTIME_EVENT_MONITOR_PID_FILE"
  case "$scenario" in
    runtime-oom-event-recovered) printf 'OOM container-teagramd\n' >> "$RUNTIME_EVENT_LOG" ;;
    runtime-event-gap) printf 'GAP event stream exited\n' >> "$RUNTIME_EVENT_LOG" ;;
    runtime-event-no-monitor)
      printf 'START 2026-12-01T00:00:00Z\nREADY 2026-12-01T00:00:00Z %s\n' \
        "$RUNTIME_EVENT_TOKEN" > "$RUNTIME_EVENT_LOG"
      ;;
    runtime-event-no-ready)
      printf 'START 2026-12-01T00:00:00Z\nMONITOR 2026-12-01T00:00:00Z\n' > "$RUNTIME_EVENT_LOG"
      ;;
    runtime-event-ready-old-only)
      printf 'START 2026-12-01T00:00:00Z\nREADY 2026-12-01T00:00:00Z 00000000-0000-0000-0000-000000000002\nMONITOR 2026-12-01T00:00:00Z\n' \
        > "$RUNTIME_EVENT_LOG"
      ;;
    runtime-event-stale)
      printf 'START 2026-11-30T00:00:00Z\nREADY 2026-11-30T00:00:00Z %s\nMONITOR 2026-11-30T00:00:00Z\n' \
        "$RUNTIME_EVENT_TOKEN" \
        > "$RUNTIME_EVENT_LOG"
      ;;
    runtime-event-monitor-stale)
      printf 'START 2026-12-01T00:00:00Z\nREADY 2026-12-01T00:00:00Z %s\nMONITOR 2026-11-30T00:00:00Z\n' \
        "$RUNTIME_EVENT_TOKEN" \
        > "$RUNTIME_EVENT_LOG"
      ;;
    runtime-event-monitor-dead)
      printf 'START 2026-12-01T00:00:00Z\nREADY 2026-12-01T00:00:00Z %s\nMONITOR 2026-12-01T00:00:00Z\n' \
        "$RUNTIME_EVENT_TOKEN" \
        > "$RUNTIME_EVENT_LOG"
      ;;
  esac
}

run_migration_probe_case() {
  local atlas_exit=${1:-0}
  local fixture=$TMP_DIR/migration-probe-fixture
  local atlas=$TMP_DIR/migration-probe-atlas.sh output status
  mkdir -p "$fixture"
  printf '98000000\n' > "$fixture/memory.peak"
  printf '100000000\n' > "$fixture/memory.max"
  printf 'low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n' > "$fixture/memory.events"
  printf 'anon 1000000\nfile 96000000\nkernel 1000000\nshmem 2000000\n' \
    > "$fixture/memory.stat"
  cat > "$atlas" <<'SH'
#!/bin/sh
set -eu
stat_file=$TEAGRAM_DEMO_TEST_CGROUP_ROOT/memory.stat
printf 'anon 10000000\nfile 80000000\nkernel 3000000\nshmem 5000000\n' > "$stat_file.tmp"
mv "$stat_file.tmp" "$stat_file"
sleep 0.25
printf 'anon 4000000\nfile 94000000\nkernel 1000000\nshmem 1000000\n' > "$stat_file.tmp"
mv "$stat_file.tmp" "$stat_file"
exit "${TEAGRAM_DEMO_TEST_ATLAS_EXIT:-0}"
SH
  chmod 755 "$atlas"
  if output=$(TEAGRAM_DEMO_TEST_CGROUP_ROOT="$fixture" \
    TEAGRAM_DEMO_TEST_ATLAS="$atlas" \
    TEAGRAM_DEMO_TEST_ATLAS_EXIT="$atlas_exit" \
    "$SCRIPT_DIR/migrate-memory-probe.sh" fixture-argument 2>&1); then
    status=0
  else
    status=$?
  fi
  if ((status == atlas_exit)) && grep -Fxq \
    "migrate peak=98000000 bytes unreclaimable=18000000 bytes limit=100000000 bytes headroom=82000000 bytes oom_kill=0 exit=$atlas_exit" \
    <<< "$output"; then
    if ((atlas_exit == 0)); then
      ok 'migration probe samples anon, shmem, and kernel while retaining raw peak'
    else
      ok 'migration probe preserves a nonzero Atlas exit status'
    fi
  else
    if ((atlas_exit == 0)); then
      not_ok 'migration probe samples anon, shmem, and kernel while retaining raw peak'
    else
      not_ok 'migration probe preserves a nonzero Atlas exit status'
    fi
    printf '%s\n' "$output" >&2
  fi
}

verify_migration_memory_gate_case() {
  local name=$1 line=$2 should_pass=$3 output status
  if output=$(verify_migration_probe_line "$line" 2>&1); then
    status=0
  else
    status=$?
  fi
  if [[ $should_pass == yes && $status == 0 ]] \
    && grep -Fq 'service=migrate' <<<"$output"; then
    ok "migration memory gate accepts $name"
  elif [[ $should_pass == no && $status != 0 ]] \
    && grep -Fq 'migration memory probe failed' <<<"$output"; then
    ok "migration memory gate rejects $name"
  else
    not_ok "migration memory gate handles $name"
    printf '%s\n' "$output" >&2
  fi
}

run_migration_memory_gate_cases() {
  # shellcheck source=deploy/teagram-demo/lima/migration-memory-gate.sh
  # shellcheck disable=SC1091 # SCRIPT_DIR resolves the fixture helper at runtime.
  source "$SCRIPT_DIR/migration-memory-gate.sh"
  verify_migration_memory_gate_case 'healthy measurements' \
    'migrate peak=98000000 bytes unreclaimable=18000000 bytes limit=134217728 bytes headroom=116217728 bytes oom_kill=0 exit=0' yes
  verify_migration_memory_gate_case 'oom_kill=1' \
    'migrate peak=98000000 bytes unreclaimable=18000000 bytes limit=134217728 bytes headroom=116217728 bytes oom_kill=1 exit=0' no
  verify_migration_memory_gate_case 'headroom below 2 MiB' \
    'migrate peak=132120576 bytes unreclaimable=132120576 bytes limit=134217728 bytes headroom=2097151 bytes oom_kill=0 exit=0' no
  verify_migration_memory_gate_case 'nonzero Atlas exit' \
    'migrate peak=98000000 bytes unreclaimable=18000000 bytes limit=134217728 bytes headroom=116217728 bytes oom_kill=0 exit=1' no
}

run_verify_runtime_case() {
  local scenario=$1 expected=$2 available_kib=${3:-200000} timeout_seconds=${4:-180}
  local memory_scenario=${5:-runtime-test} memory_sample=${6:-end-of-start}
  local tunnel_ready=ready
  local output=$TMP_DIR/verify-runtime-$1.out status started=$SECONDS omit_cloudflared=0
  local -a verify_runtime_args=()
  prepare_runtime_memory_fixture "$scenario" "$available_kib"
  [[ $scenario != runtime-cloudflared-omitted ]] || omit_cloudflared=1
  [[ $scenario != runtime-cloudflared-disconnected ]] || tunnel_ready=not-ready
  [[ $scenario != runtime-cloudflared-held-aside ]] \
    || verify_runtime_args=(--allow-held-aside)
  if PATH="$MEMORY_TEST_BIN:$PATH" \
    TEAGRAM_TEST_MEMORY_CHECK="$scenario" \
    TEAGRAM_TEST_RUNTIME_FIXTURE="$RUNTIME_FIXTURE" \
    TEAGRAM_DEMO_TEST_RUNTIME_FIXTURE="$RUNTIME_FIXTURE" \
    TEAGRAM_DEMO_TEST_CLOUDFLARED_READY_RESULT="$tunnel_ready" \
    TEAGRAM_DEMO_SECRETS_DIR="$RUNTIME_FIXTURE/secrets" \
    TEAGRAM_DEMO_TEST_PROC_ROOT="$RUNTIME_PROC_ROOT" \
    TEAGRAM_DEMO_TEST_CGROUP_ROOT="$RUNTIME_CGROUP_ROOT" \
    TEAGRAM_DEMO_TEST_MEMINFO_FILE="$RUNTIME_MEMINFO" \
    TEAGRAM_DEMO_TEST_EVENT_SINCE_FILE="$RUNTIME_EVENT_SINCE_FILE" \
    TEAGRAM_DEMO_TEST_OOM_EVENT_LOG="$RUNTIME_EVENT_LOG" \
    TEAGRAM_DEMO_TEST_EVENT_MONITOR_PID_FILE="$RUNTIME_EVENT_MONITOR_PID_FILE" \
    TEAGRAM_DEMO_TEST_EVENT_MONITOR_CONTROL="$RUNTIME_EVENT_MONITOR_CONTROL" \
    TEAGRAM_DEMO_TEST_READY_TIMEOUT_SECONDS="$timeout_seconds" \
    TEAGRAM_DEMO_TEST_OMIT_CLOUDFLARED="$omit_cloudflared" \
    TEAGRAM_DEMO_MEMORY_SCENARIO="$memory_scenario" \
    TEAGRAM_DEMO_MEMORY_SAMPLE="$memory_sample" \
    TEAGRAM_DEMO_COMPOSE_PROJECT_NAME=runtime-test \
    "$SCRIPT_DIR/verify-runtime.sh" "${verify_runtime_args[@]}" > "$output" 2>&1; then
    status=0
  else
    status=$?
  fi
  if [[ $scenario == runtime-pass ]]; then
    if ((status == 0)) && grep -Fq "Lima runtime memory check passed scenario=$memory_scenario" "$output"; then
      ok 'verify-runtime accepts healthy services with sufficient memory headroom'
    else
      not_ok 'verify-runtime accepts healthy services with sufficient memory headroom'
      cat "$output" >&2
    fi
  elif [[ $scenario == runtime-transient-peak-overshoot ]]; then
    if ((status == 0)) \
      && grep -Fq 'service=postgres ' "$output" \
      && grep -Fq 'peak=71307264 bytes unreclaimable=31195136 bytes limit=71303168 bytes headroom=40108032 bytes oom_kill=0' "$output" \
      && grep -Fq "Lima runtime memory check passed scenario=$memory_scenario" "$output"; then
      ok 'verify-runtime accepts transient memory.max overshoot with sufficient headroom'
    else
      not_ok 'verify-runtime accepts transient memory.max overshoot with sufficient headroom'
      cat "$output" >&2
    fi
  elif [[ $scenario == runtime-cloudflared-omitted ]]; then
    if ((status == 0)) && ! grep -Fq 'service=cloudflared ' "$output" \
      && grep -Fq 'service=edge ' "$output" \
      && grep -Fq "Lima runtime memory check passed scenario=$memory_scenario" "$output" \
      && grep -Fq "scenario=$memory_scenario sample=$memory_sample service=edge" "$output"; then
      ok "verify-runtime records the $memory_scenario checkpoint without cloudflared"
    else
      not_ok "verify-runtime records the $memory_scenario checkpoint without cloudflared"
      cat "$output" >&2
    fi
  elif [[ $scenario == runtime-cloudflared-held-aside ]]; then
    if ((status == 0)) && ! grep -Fq 'service=cloudflared ' "$output" \
      && grep -Fq 'PASS cloudflared tunnel held aside; tunnel profile disabled' "$output" \
      && grep -Fq "Lima runtime memory check passed scenario=$memory_scenario" "$output"; then
      ok 'verify-runtime accepts a held-aside tunnel only with its explicit option'
    else
      not_ok 'verify-runtime accepts a held-aside tunnel only with its explicit option'
      cat "$output" >&2
    fi
  elif [[ $scenario == runtime-cloudflared-blank-default ]]; then
    if ((status != 0)) \
      && grep -Fq \
        'FAIL runtime-readiness: cloudflared token is empty; use --allow-held-aside only before cutover' \
        "$output" \
      && ! grep -Fq 'PASS cloudflared tunnel held aside' "$output"; then
      ok 'verify-runtime rejects a blank cloudflared token by default'
    else
      not_ok 'verify-runtime rejects a blank cloudflared token by default'
      cat "$output" >&2
    fi
  elif [[ $scenario == runtime-cloudflared-token-key-missing ]]; then
    if ((status != 0)) \
      && grep -Fq \
        'invalid cloudflared token configuration: TUNNEL_TOKEN assignment is missing' \
        "$output" \
      && grep -Fq \
        'FAIL runtime-readiness: cloudflared token file is unreadable or lacks a valid TUNNEL_TOKEN assignment' \
        "$output"; then
      ok 'verify-runtime rejects a misspelled cloudflared token key'
    else
      not_ok 'verify-runtime rejects a misspelled cloudflared token key'
      cat "$output" >&2
    fi
  elif [[ $scenario == runtime-cloudflared-token-missing ]]; then
    if ((status != 0)) \
      && grep -Fq \
        'FAIL runtime-readiness: cloudflared token file is unreadable or lacks a valid TUNNEL_TOKEN assignment' \
        "$output" \
      && ! grep -Fq 'PASS cloudflared tunnel held aside' "$output"; then
      ok 'verify-runtime rejects a missing cloudflared token file'
    else
      not_ok 'verify-runtime rejects a missing cloudflared token file'
      cat "$output" >&2
    fi
  elif [[ $scenario == runtime-cache-filled-peak ]]; then
    if ((status == 0)) && grep -Fq 'service=postgres ' "$output" \
      && grep -Fq 'peak=71303168 bytes unreclaimable=31195136 bytes limit=71303168 bytes headroom=40108032 bytes' "$output" \
      && grep -Fq "Lima runtime memory check passed scenario=$memory_scenario" "$output"; then
      ok 'verify-runtime includes anon, kernel, and shmem in cache-filled cgroup headroom'
    else
      not_ok 'verify-runtime includes anon, kernel, and shmem in cache-filled cgroup headroom'
      cat "$output" >&2
    fi
  elif [[ $scenario == runtime-transient-over-limit ]]; then
    if ((status == 0)) \
      && grep -Fq 'peak=51384320 bytes unreclaimable=22478848 bytes limit=51380224 bytes headroom=28901376 bytes' "$output" \
      && grep -Fq 'Lima runtime memory check passed scenario=runtime-test' "$output"; then
      ok 'verify-runtime accepts transient memory.max overshoot with sufficient headroom'
    else
      not_ok 'verify-runtime accepts transient memory.max overshoot with sufficient headroom'
      cat "$output" >&2
    fi
  elif [[ $scenario == runtime-delayed-start ]]; then
    if ((status == 0)) && grep -Fq 'PASS runtime-readiness' "$output" \
      && [[ $(<"$RUNTIME_FIXTURE/inspect-count-migrate") -ge 3 ]] \
      && [[ $(<"$RUNTIME_FIXTURE/inspect-count-cloudflared") -ge 3 ]]; then
      ok 'verify-runtime waits for delayed migration and service readiness'
    else
      not_ok 'verify-runtime waits for delayed migration and service readiness'
      cat "$output" >&2
    fi
  elif [[ $scenario == runtime-stalled-final-inspection ]]; then
    if ((status != 0 && SECONDS - started <= timeout_seconds + 2)) \
      && grep -Fq "$expected" "$output"; then
      ok 'verify-runtime bounds stalled Docker inspection by its deadline'
    else
      not_ok 'verify-runtime bounds stalled Docker inspection by its deadline'
      cat "$output" >&2
    fi
  elif ((status != 0)) && grep -Fq "$expected" "$output"; then
    ok "verify-runtime rejects $scenario"
  else
    not_ok "verify-runtime rejects $scenario"
    cat "$output" >&2
  fi
}

run_oom_event_monitor_start_case() {
  local scenario=$1 output=$TMP_DIR/oom-monitor-$1.out status
  local since_file=$RUNTIME_FIXTURE/monitor-$scenario.since
  local event_log=$RUNTIME_FIXTURE/monitor-$scenario.log
  local pid_file=$RUNTIME_FIXTURE/monitor-$scenario.pid
  local docker_socket=$RUNTIME_FIXTURE/docker-events-$scenario.sock docker_server_pid
  printf '2026-12-01T00:00:00Z\n' > "$since_file"
  printf 'START 2026-12-01T00:00:00Z\n' > "$event_log"
  if [[ $scenario == recorder-stalls ]]; then
    printf 'READY 2026-12-01T00:00:00Z 00000000-0000-0000-0000-000000000002\n' \
      >> "$event_log"
  fi
  python3 "$EVENT_MONITOR_TEST_BIN/docker-events-server.py" "$docker_socket" "$scenario" \
    > "$TMP_DIR/docker-events-$scenario.out" 2>&1 &
  docker_server_pid=$!
  for ((attempt = 0; attempt < 50; attempt++)); do
    [[ -S $docker_socket ]] && break
    sleep 0.1
  done
  if [[ ! -S $docker_socket ]]; then
    not_ok 'OOM event test daemon started'
    cat "$TMP_DIR/docker-events-$scenario.out" >&2
    return
  fi
  if DOCKER_HOST="unix://$docker_socket" \
    TEAGRAM_DEMO_COMPOSE_PROJECT_NAME=runtime-test \
    TEAGRAM_DEMO_TEST_EVENT_SINCE_FILE="$since_file" \
    TEAGRAM_DEMO_TEST_OOM_EVENT_LOG="$event_log" \
    TEAGRAM_DEMO_TEST_EVENT_MONITOR_PID_FILE="$pid_file" \
    TEAGRAM_DEMO_TEST_EVENT_CONNECT_TIMEOUT_SECONDS=5 \
    TEAGRAM_DEMO_TEST_EVENT_PROBE_TIMEOUT_SECONDS=30 \
    bash -c 'source "$1"; start_oom_event_monitor; printf "COMPOSE_STARTED\n"; sleep 0.1; stop_oom_event_monitor' \
      test-oom-monitor "$SCRIPT_DIR/install-egress-isolation.sh" > "$output" 2>&1; then
    status=0
  else
    status=$?
  fi
  if [[ $scenario == recorder-live ]]; then
    if ((status == 0)) \
      && grep -Eq '^READY 2026-12-01T00:00:00Z [0-9a-f-]{36}$' "$event_log" \
      && grep -Fxq 'MONITOR 2026-12-01T00:00:00Z' "$event_log" \
      && grep -Fxq 'OOM container-teagramd' "$event_log" \
      && grep -Fq 'COMPOSE_STARTED' "$output"; then
      ok 'OOM monitor waits for a stream sentinel and records OOM events before Compose starts'
    else
      not_ok 'OOM monitor waits for a stream sentinel and records OOM events before Compose starts'
      cat "$output" >&2
      cat "$event_log" >&2
    fi
  elif ((status != 0)) && ! grep -Fq 'COMPOSE_STARTED' "$output" \
    && grep -Fq 'did not confirm its subscription' "$output"; then
    ok 'OOM monitor rejects early HTTP headers and a prior READY without a stream sentinel'
  else
    not_ok 'OOM monitor rejects early HTTP headers and a prior READY without a stream sentinel'
    cat "$output" >&2
    cat "$event_log" >&2
  fi
  wait "$docker_server_pid" || {
    not_ok 'OOM event test daemon exited cleanly'
    cat "$TMP_DIR/docker-events-$scenario.out" >&2
  }
}

run_oom_event_monitor_real_daemon_case() {
  local since project output status ready_line token networks
  if ! "$REAL_DOCKER" info >/dev/null 2>&1; then
    if [[ ${GITHUB_ACTIONS:-} == true ]]; then
      not_ok 'OOM event recorder subscribes to the CI Docker daemon'
      return
    fi
    printf 'skip - real Docker daemon is unavailable for the OOM event recorder integration test\n'
    return
  fi

  since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  project="lima-oom-recorder-test-$$"
  output=$TMP_DIR/oom-monitor-real-daemon.out
  local since_file=$RUNTIME_FIXTURE/real-daemon.since
  local event_log=$RUNTIME_FIXTURE/real-daemon.log
  local pid_file=$RUNTIME_FIXTURE/real-daemon.pid
  printf '%s\n' "$since" > "$since_file"
  printf 'START %s\n' "$since" > "$event_log"
  if DOCKER_HOST=${DOCKER_HOST:-unix:///var/run/docker.sock} \
    TEAGRAM_DEMO_COMPOSE_PROJECT_NAME="$project" \
    TEAGRAM_DEMO_TEST_EVENT_SINCE_FILE="$since_file" \
    TEAGRAM_DEMO_TEST_OOM_EVENT_LOG="$event_log" \
    TEAGRAM_DEMO_TEST_EVENT_MONITOR_PID_FILE="$pid_file" \
    TEAGRAM_DEMO_TEST_EVENT_CONNECT_TIMEOUT_SECONDS=10 \
    TEAGRAM_DEMO_TEST_EVENT_PROBE_TIMEOUT_SECONDS=10 \
    bash -c 'source "$1"; start_oom_event_monitor; stop_oom_event_monitor' \
      test-oom-monitor "$SCRIPT_DIR/install-egress-isolation.sh" > "$output" 2>&1; then
    status=0
  else
    status=$?
  fi
  ready_line=$(grep -E "^READY $since [0-9a-f-]{36}$" "$event_log" || true)
  token=${ready_line##* }
  networks=$("$REAL_DOCKER" network ls --format '{{.Name}}')
  if ((status == 0)) && [[ -n $ready_line ]] \
    && grep -Fxq "MONITOR $since" "$event_log" \
    && ! grep -Fq 'GAP ' "$event_log" \
    && ! grep -Fxq "tdom-$token" <<<"$networks"; then
    ok 'OOM event recorder confirms its subscription against the real Docker daemon'
  else
    not_ok 'OOM event recorder confirms its subscription against the real Docker daemon'
    cat "$output" >&2
    cat "$event_log" >&2
    if [[ -n $token ]] && grep -Fxq "tdom-$token" <<<"$networks"; then
      "$REAL_DOCKER" network rm "tdom-$token" >/dev/null 2>&1 || true
    fi
  fi
}

if python3 - "$SCRIPT_DIR/cloudflared-probe.py" <<'PY'
from http.server import BaseHTTPRequestHandler, HTTPServer
import importlib.util
from contextlib import redirect_stderr
from io import StringIO
from pathlib import Path
import sys
from tempfile import TemporaryDirectory
from threading import Thread


spec = importlib.util.spec_from_file_location("cloudflared_probe", sys.argv[1])
probe = importlib.util.module_from_spec(spec)
spec.loader.exec_module(probe)


class ReadyHandler(BaseHTTPRequestHandler):
    status = 200

    def do_GET(self):
        self.send_response(self.status)
        self.end_headers()

    def log_message(self, _format, *_args):
        pass


server = HTTPServer(("127.0.0.1", 0), ReadyHandler)
thread = Thread(target=server.serve_forever, daemon=True)
thread.start()
try:
    assert probe.tunnel_ready("127.0.0.1", server.server_port, timeout=1)
    ReadyHandler.status = 503
    assert not probe.tunnel_ready("127.0.0.1", server.server_port, timeout=1)
finally:
    server.shutdown()
    server.server_close()
    thread.join()

with TemporaryDirectory() as directory:
    token_file = Path(directory) / "cloudflared.env"
    missing_token_file = Path(directory) / "missing-cloudflared.env"
    with redirect_stderr(StringIO()):
        assert probe.main(["cloudflared-probe.py", "token-configured", str(missing_token_file)]) == 2
    token_file.write_text('TUNNEL_TOKEN=""\n', encoding="utf-8")
    assert not probe.tunnel_token_configured(str(token_file))
    with redirect_stderr(StringIO()):
        assert probe.main(["cloudflared-probe.py", "token-configured", str(token_file)]) == 1
    token_file.write_text("TUNNEL_TOKEN=fixture-token\n", encoding="utf-8")
    assert probe.tunnel_token_configured(str(token_file))
    token_file.write_text("TUNNEL_TOKN=fixture-token\n", encoding="utf-8")
    with redirect_stderr(StringIO()):
        assert probe.main(["cloudflared-probe.py", "token-configured", str(token_file)]) == 2
PY
then
  ok 'cloudflared host probe checks /ready without starting another cloudflared process'
else
  not_ok 'cloudflared host probe checks /ready without starting another cloudflared process'
fi

run_migration_probe_case 0
run_migration_probe_case 7
run_migration_memory_gate_cases
run_verify_runtime_case runtime-pass ''
run_verify_runtime_case runtime-delayed-start ''
run_verify_runtime_case runtime-cloudflared-omitted ''
run_verify_runtime_case runtime-cloudflared-omitted '' 200000 180 after-seed after-seed
run_verify_runtime_case runtime-cloudflared-omitted '' 200000 180 after-reseed after-reseed
run_verify_runtime_case runtime-cloudflared-omitted '' 200000 180 after-idle-3600s after-idle-3600s
run_verify_runtime_case runtime-cloudflared-disconnected \
  'FAIL runtime-readiness: services not ready within 5 seconds' 200000 5
run_verify_runtime_case runtime-cloudflared-held-aside ''
run_verify_runtime_case runtime-cloudflared-blank-default ''
run_verify_runtime_case runtime-cloudflared-token-key-missing ''
run_verify_runtime_case runtime-cloudflared-token-missing ''
run_verify_runtime_case runtime-oom-event-recovered 'FAIL startup-oom-events: OOM event for container-teagramd'
run_verify_runtime_case runtime-event-gap 'FAIL startup-oom-events: event monitor continuity was interrupted'
run_verify_runtime_case runtime-event-no-monitor 'FAIL startup-oom-events: no monitor startup record'
run_verify_runtime_case runtime-event-no-ready 'FAIL startup-oom-events: Docker events subscription was not confirmed'
run_verify_runtime_case runtime-event-ready-old-only 'FAIL startup-oom-events: Docker events subscription was not confirmed'
run_verify_runtime_case runtime-event-stale 'FAIL startup-oom-events: record belongs to a different startup'
run_verify_runtime_case runtime-event-monitor-stale 'FAIL startup-oom-events: event monitor record belongs to a different startup'
run_verify_runtime_case runtime-event-monitor-dead 'FAIL startup-oom-events: event monitor identity is not live'
run_verify_runtime_case runtime-stalled-final-inspection 'FAIL teagramd: docker inspect failed' 200000 5
run_verify_runtime_case runtime-oom-killed 'FAIL teagramd: docker inspect reports OOMKilled=true'
run_verify_runtime_case runtime-oom-kill 'FAIL edge: memory cgroup reports oom_kill=1'
run_verify_runtime_case runtime-cgroup-limit-mismatch 'FAIL edge: cgroup limit=16777215 bytes does not match Compose limit=16777216 bytes'
run_verify_runtime_case runtime-transient-peak-overshoot ''
run_verify_runtime_case runtime-low-headroom 'FAIL edge: peak='
run_verify_runtime_case runtime-cache-filled-peak ''
run_verify_runtime_case runtime-low-memavailable 'FAIL host-memory: MemAvailable=102399 KiB' 102399
run_oom_event_monitor_start_case recorder-live
run_oom_event_monitor_start_case recorder-stalls
run_oom_event_monitor_real_daemon_case

python3 - "$SCRIPT_DIR/README.md" <<'PY'
from pathlib import Path
import sys


readme = Path(sys.argv[1]).read_text(encoding="utf-8")
commands = [
    "deploy/teagram-demo/init-demo.sh --prepare-lima-runtime && \\",
    "deploy/teagram-demo/lima/check.sh && \\",
    "deploy/teagram-demo/lima/install-egress-isolation.sh && \\",
    "rc-service teagram-demo-stack start",
    "deploy/teagram-demo/lima/verify-runtime.sh --allow-held-aside",
]
for heading in ("## Egress isolation", "## Cutover notes"):
    section = readme.split(heading, 1)[1]
    code = section.split("```sh\n", 1)[1].split("\n```", 1)[0]
    positions = [code.find(command) for command in commands]
    if any(position < 0 for position in positions) or positions != sorted(positions):
        raise SystemExit(f"{heading}: Lima first-start steps must be chained in safe order")

cutover = readme.split("## Cutover notes", 1)[1]
cutover_steps = [
    "leave `TUNNEL_TOKEN=` empty",
    "Set the `demo` environment's `DEMO_DEPLOY_HOST`",
    "Dispatch `Deploy demo.`",
    "stop and disable Charlie's connector before",
    "Keep Charlie's root-only token available",
    "Set the `demo.teagram.io` origin to `http://edge:8080`",
    "token in Lima's root-only `cloudflared.env`",
    "Run `verify-runtime.sh` without options",
    "verify the public route from Lima",
    "`curl --fail --show-error --silent --max-time 15 https://demo.teagram.io/healthz >/dev/null`",
    "Restore the Cloudflare origin",
    "to Charlie's `http://127.0.0.1:8080`",
    "start and enable Charlie's",
]
positions = [cutover.find(step) for step in cutover_steps]
if any(position < 0 for position in positions) or positions != sorted(positions):
    raise SystemExit("Cutover notes: stop Charlie before changing the shared origin and document public verification and rollback")
PY

# Criterion 2: every service has a memory limit, and the long-running ones fit
# in 200 MiB. migrate is one-shot, so it is outside that sum.
# shellcheck disable=SC2016 # $n is a jq variable, not a shell expansion.
expect 'criterion 2: every service has a memory limit' \
  '(.services | length) as $n | [.services[] | select((.mem_limit // "0" | tonumber) > 0)] | length == $n'
expect 'criterion 2: every service has at least 6 MiB memory and swap limits' \
  '[.services[] | select((.mem_limit | tonumber) < 6291456 or (.memswap_limit | tonumber) < 6291456)] | length == 0'
expect 'criterion 2: long-running limits total at most 200 MiB' \
  '[.services | to_entries[] | select(.key != "migrate") | .value.mem_limit | tonumber] | add <= 209715200'
expect 'criterion 2: service limits total 196 MiB within the 200 MiB budget' \
  '([.services | to_entries[] | select(.key != "migrate") | .value.mem_limit | tonumber] | add) == 196 * 1048576 and .services.migrate.mem_limit == "134217728" and .services.migrate.memswap_limit == "134217728" and .services.postgres.mem_limit == "71303168" and .services.teagramd.mem_limit == "67108864" and .services.teagramd.memswap_limit == "67108864" and .services.cloudflared.mem_limit == "50331648" and .services.edge.mem_limit == "16777216" and .services.edge.memswap_limit == "16777216"'
expect 'criterion 2: cloudflared uses a host-probed ready signal without a second process' \
  '.services.cloudflared.profiles == ["tunnel"] and (.services.cloudflared | has("healthcheck") | not) and .services.cloudflared.command[5] == "198.18.133.3:20241" and .services.cloudflared.networks.edge.ipv4_address == "198.18.133.3"'
expect 'criterion 2: cloudflared keeps its 48 MiB budget and container hardening' \
  '.services.cloudflared.mem_limit == "50331648" and .services.cloudflared.memswap_limit == "50331648" and .services.cloudflared.read_only == true and .services.cloudflared.cap_drop == ["ALL"] and (.services.cloudflared.security_opt | index("no-new-privileges:true") != null) and .services.cloudflared.ulimits.nofile.soft == 1048576 and .services.cloudflared.ulimits.nofile.hard == 1048576 and .services.cloudflared.cpus == 0.25 and .services.cloudflared.pids_limit == 64'
expect 'criterion 2: only the single server pool is capped at three' \
  '.services.teagramd.environment.TG_PG_MAX_CONNS == "3" and ([.services | keys[]] | sort == ["cloudflared", "edge", "migrate", "postgres", "teagramd"])'
expect 'criterion 2: server has a 64 MiB limit and 17 MiB Go memory limit' \
  '(.services.teagramd.mem_limit | tonumber) == 67108864 and .services.teagramd.environment.GOMEMLIMIT == "17MiB"'
PROBE_GOMEMLIMIT=$(sed -n 's/^LIMA_GOMEMLIMIT=//p' "$REPO_ROOT/.github/scripts/test-lima-server-memory.sh")
if [[ $PROBE_GOMEMLIMIT == 20MiB ]]; then
  ok 'criterion 2: memory probe keeps its 20 MiB diagnostic Go memory limit'
else
  not_ok 'criterion 2: memory probe keeps its 20 MiB diagnostic Go memory limit'
fi
expect 'criterion 2: postgres is capped at 68 MiB for full-stack startup and reseed' \
  '(.services.postgres.mem_limit | tonumber) == 71303168'
expect 'criterion 2: postgres runs with the lima config file' \
  '.services.postgres.volumes | any(.target == "/etc/postgresql/postgresql.conf" and (.source | endswith("deploy/teagram-demo/lima/postgresql.conf")))'
expect 'criterion 2: Postgres readiness uses TCP past the temporary initdb server' \
  '.services.postgres.healthcheck.test == ["CMD-SHELL", "pg_isready -h 127.0.0.1 -U postgres -d teagram"]'
expect 'criterion 2: only the edge publishes a host port' \
  '[.services | to_entries[] | select(.value.ports != null) | .key] == ["edge"]'
expect 'criterion 2: Lima edge exposes only loopback port 8080' \
  '(.services.edge.ports | length) == 1 and .services.edge.ports[0].host_ip == "127.0.0.1" and (.services.edge.ports[0].published | tostring) == "8080" and (.services.edge.ports[0].target | tostring) == "8080"'
expect 'criterion 2: lima has no tailnet edge listener or origin' \
  '.services["edge-tailnet"] == null and .networks["teagram-dev-tailnet"] == null and (.services.teagramd.environment.TG_WEBSOCKET_ALLOWED_ORIGINS | contains("teagram-dev.tailaa4918.ts.net") | not)'
expect 'criterion 2: lima does not mount a tailnet Nginx configuration' \
  '[.services[] | .volumes[]? | select(.source | endswith("nginx-tailnet.conf"))] | length == 0'

python3 - "$SCRIPT_DIR/../nginx-config/lima-nginx.conf" "$SCRIPT_DIR/../nginx-tailnet.conf" <<'PY'
import re
import sys
from pathlib import Path

public_nginx_path = Path(sys.argv[1]).resolve()
config_roots = [public_nginx_path.parent, (public_nginx_path.parent / "../nginx-config").resolve()]
tailnet_nginx = Path(sys.argv[2]).read_text(encoding="utf-8")


def expand_demo_includes(path: Path, active: tuple[Path, ...] = ()) -> str:
    path = path.resolve()
    if path in active:
        raise SystemExit(f"cyclic Lima Nginx include: {path}")
    content = path.read_text(encoding="utf-8")

    def replace_include(match: re.Match[str]) -> str:
        include = match.group(2).strip()
        prefix = "/etc/nginx/demo/"
        if not include.startswith(prefix):
            return match.group(0)
        local_include = include[len(prefix):]
        matches = sorted(
            path
            for root in config_roots
            for path in root.glob(local_include)
        )
        if not matches:
            raise SystemExit(f"Lima Nginx include is missing: {include}")
        return "\n".join(expand_demo_includes(item, (*active, path)) for item in matches)

    return re.sub(r"(?m)^(\s*)include\s+([^;]+);", replace_include, content)


public_nginx = expand_demo_includes(public_nginx_path)
public_listeners = re.findall(
    r"^\s*listen\s+([^;\s]+)",
    public_nginx,
    flags=re.MULTILINE,
)
if public_listeners != ["8080"]:
    raise SystemExit("Lima Nginx must listen only on port 8080")
cf_sources = re.findall(
    r"^\s*proxy_set_header\s+CF-Connecting-IP\s+([^;]+);",
    public_nginx,
    flags=re.MULTILINE,
)
if cf_sources != ["$http_cf_connecting_ip"] or not re.search(
    r"(?m)^    proxy_set_header CF-Connecting-IP \$http_cf_connecting_ip;$",
    public_nginx,
):
    raise SystemExit("Lima Nginx must forward one CF-Connecting-IP header at server scope")
if "set $teagramd http://teagramd:2446;" not in public_nginx:
    raise SystemExit("Lima Nginx must proxy the public WebSocket directly to teagramd")
if "set $health_endpoint http://teagramd:2446/.well-known/teagramd/client;" not in public_nginx:
    raise SystemExit("Lima edge health must verify the public teagramd listener")
if re.search(r"^\s*(?:real_ip_header|set_real_ip_from)\b", public_nginx, flags=re.MULTILINE):
    raise SystemExit("Lima Nginx must not configure real-IP header trust")
if "set_real_ip_from 198.18.134.1/32;" not in tailnet_nginx or "real_ip_header X-Forwarded-For;" not in tailnet_nginx:
    raise SystemExit("tailnet Nginx must trust only the pinned listener gateway and X-Forwarded-For")
PY

# Criterion 3: teagramd's blobs are a bind of the capped mount, which must
# already exist, and the bind refuses to create a missing host path.
expect 'criterion 3: teagramd binds the capped blob directory' \
  '.services.teagramd.volumes | any(.type == "bind" and .source == "/srv/teagram-demo-blobs/data" and .target == "/var/lib/teagramd-blobs" and .bind.create_host_path == false)'
# shellcheck disable=SC2016 # jq variables are intentional literals.
expect 'container-writable edge runtime bind is outside the checkout' \
  '([.services.edge.volumes[] | select(.target == "/tmp" and .type == "bind" and .read_only != true and .bind.create_host_path == false and .source == "/var/lib/teagram-demo/lima/runtime/tmp/edge")] | length) == 1'

# Criterion 4: subnets and gateways match the firewall policy.
expect 'criterion 4: fixed subnets and gateway addresses match the firewall policy' \
  '.networks.backend.ipam.config[0].subnet == "198.18.130.0/24" and .networks.backend.ipam.config[0].gateway == "198.18.130.128" and .networks.egress.ipam.config[0].subnet == "198.18.132.0/24" and .networks.egress.ipam.config[0].gateway == "198.18.132.1" and .networks.edge.ipam.config[0].subnet == "198.18.133.0/24" and .networks.edge.ipam.config[0].gateway == "198.18.133.1"'

# Postgres sized for its limit: the config file must keep shared_buffers and
# max_connections small enough to fit 68 MiB.
if grep -Eq '^shared_buffers = ([1-8])MB$' "$SCRIPT_DIR/postgresql.conf" \
  && grep -Eq '^max_connections = (2[0-9]|3[0-2])$' "$SCRIPT_DIR/postgresql.conf"; then
  ok 'postgres config: shared_buffers at most 8 MB, max_connections at most 32'
else
  not_ok 'postgres config: shared_buffers at most 8 MB, max_connections at most 32'
fi

# Lima's sole server has no candidate slot beside it.
if jq -e '([.services | keys[]] | sort == ["cloudflared", "edge", "migrate", "postgres", "teagramd"])' "$LIMA_JSON" >/dev/null; then
  ok 'lima Compose contains one teagramd service and no HAProxy'
else
  not_ok 'lima Compose contains one teagramd service and no HAProxy'
fi

# Every rendered-config guard must reject a deliberately tampered
# config instead of ending with would_apply.
assert_config_failure 'check.sh rejects a tag-only image' 'FAIL image-digests:' "$TAMPERED_CONFIG_DIR/digest.json"
assert_config_failure 'check.sh rejects a GHCR demo image reference' 'FAIL demo-image-registry:' "$TAMPERED_CONFIG_DIR/legacy-demo-image.json"
LEGACY_BOOT_ENV=$TMP_DIR/lima-legacy-bootstrap.env
cp -- "$ENV_FILE" "$LEGACY_BOOT_ENV"
sed -i 's#^TEAGRAM_DEMO_IMAGE_REF=.*#TEAGRAM_DEMO_IMAGE_REF=ghcr.io/teagramhq/teagram-server-demo@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa#' \
  "$LEGACY_BOOT_ENV"
chmod 0600 "$LEGACY_BOOT_ENV"
CANDIDATE_IMAGE_REF="registry.tailaa4918.ts.net/teagram-server/teagram-server-demo@sha256:$DIGEST"
BLOB_MOUNT_FIXTURE=$TMP_DIR/blob-mount
mkdir -p "$BLOB_MOUNT_FIXTURE/data"
chmod 700 "$BLOB_MOUNT_FIXTURE/data"
LEGACY_BLOB_MOUNT_CONFIG=$TMP_DIR/legacy-blob-mount-config.json
jq --arg src "$BLOB_MOUNT_FIXTURE/data" \
  '.services.teagramd.volumes |= map(if .type == "bind" and .target == "/var/lib/teagramd-blobs" then .source = $src else . end)' \
  "$TAMPERED_CONFIG_DIR/legacy-demo-image.json" > "$LEGACY_BLOB_MOUNT_CONFIG"
if run_check "" 0 "$LEGACY_BLOB_MOUNT_CONFIG" "" "" 0 \
  "$LEGACY_BOOT_ENV" "$BLOB_MOUNT_FIXTURE" 1 0 "$CANDIDATE_IMAGE_REF" > "$CHECK_OUT" 2>&1 &&
  grep -q '^PASS demo-image-registry$' "$CHECK_OUT" &&
  grep -q '^would_apply$' "$CHECK_OUT" &&
  grep -Fqx 'TEAGRAM_DEMO_IMAGE_REF=ghcr.io/teagramhq/teagram-server-demo@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' \
    <(grep '^TEAGRAM_DEMO_IMAGE_REF=' "$LEGACY_BOOT_ENV"); then
  ok 'check.sh validates a tailnet candidate without changing the GHCR bootstrap ref'
else
  not_ok 'check.sh validates a tailnet candidate without changing the GHCR bootstrap ref'
  cat "$CHECK_OUT" >&2
fi
assert_config_failure 'check.sh rejects a build key' 'FAIL config-build:' "$TAMPERED_CONFIG_DIR/build.json"
assert_config_failure 'check.sh rejects qa-invite' 'FAIL config-qa-invite:' "$TAMPERED_CONFIG_DIR/qa-invite.json"
assert_config_failure 'check.sh rejects an uncapped Postgres pool' 'FAIL server-network:' "$TAMPERED_CONFIG_DIR/postgres-pool.json"
assert_config_failure 'check.sh rejects a missing CF proxy allowlist' 'FAIL server-network:' "$TAMPERED_CONFIG_DIR/missing-cf-allowlist.json"
assert_config_failure 'check.sh rejects a changed fixed edge address' 'FAIL edge-address:' "$TAMPERED_CONFIG_DIR/edge-address.json"
assert_config_failure 'check.sh rejects a changed cloudflared memory budget' 'FAIL cloudflared-contract:' "$TAMPERED_CONFIG_DIR/cloudflared-memory.json"
assert_config_failure 'check.sh rejects a lowered nofile limit' 'FAIL nofile-limits:' "$TAMPERED_CONFIG_DIR/nofile.json"
assert_config_failure 'check.sh rejects a memory sum over 200 MiB' \
  'FAIL mem-limits: all services except one-shot migrate total 256 MiB, budget is 200 MiB' \
  "$TAMPERED_CONFIG_DIR/memory.json"
assert_config_failure 'check.sh rejects a mem_limit below 6 MiB' 'FAIL mem-limits:' "$TAMPERED_CONFIG_DIR/min-mem-limit.json"
assert_config_failure 'check.sh rejects a memswap_limit below 6 MiB' 'FAIL mem-limits:' "$TAMPERED_CONFIG_DIR/min-memswap-limit.json"
assert_config_failure 'check.sh rejects an edge cap below its 16 MiB contract' 'FAIL mem-limits:' "$TAMPERED_CONFIG_DIR/edge-memory.json"
assert_config_failure 'check.sh rejects a server cap below its 64 MiB contract' 'FAIL mem-limits:' "$TAMPERED_CONFIG_DIR/server-memory.json"
assert_config_failure 'check.sh rejects edge swap above its 16 MiB cap' 'FAIL mem-limits:' "$TAMPERED_CONFIG_DIR/edge-memswap-limit.json"
assert_config_failure 'check.sh rejects server swap above its 64 MiB cap' 'FAIL mem-limits:' "$TAMPERED_CONFIG_DIR/server-memswap-limit.json"
assert_config_failure 'check.sh rejects an unexpected subnet' 'FAIL subnets:' "$TAMPERED_CONFIG_DIR/subnet.json"
assert_config_failure 'check.sh rejects a mismatched firewall gateway' 'FAIL subnets:' "$TAMPERED_CONFIG_DIR/gateway.json"
assert_config_failure 'check.sh rejects a non-internal network outside the installer firewall list' \
  'FAIL subnets:' "$TAMPERED_CONFIG_DIR/uncovered-network.json"

INCOMPATIBLE_FLOCK_BIN=$TMP_DIR/incompatible-flock-bin
mkdir -p "$INCOMPATIBLE_FLOCK_BIN"
cat > "$INCOMPATIBLE_FLOCK_BIN/flock" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
for argument in "$@"; do
  if [[ $argument == "${TEAGRAM_TEST_FLOCK_UNSUPPORTED_OPTION:?}" ]]; then
    printf 'flock: applet does not support %s\n' "$argument" >&2
    exit 2
  fi
done
EOF
chmod 755 "$INCOMPATIBLE_FLOCK_BIN/flock"
for unsupported_option in -w -E; do
  set +e
  TEAGRAM_TEST_FLOCK_UNSUPPORTED_OPTION="$unsupported_option" \
    PATH="$INCOMPATIBLE_FLOCK_BIN:$PATH" run_check > "$CHECK_OUT" 2>&1
  tools_status=$?
  set -e
  if ((tools_status == 1)) \
    && grep -q '^FAIL tools:.*flock' "$CHECK_OUT" \
    && grep -q '^would_reject' "$CHECK_OUT"; then
    ok "check.sh rejects flock without $unsupported_option support"
  else
    not_ok "check.sh rejects flock without $unsupported_option support"
    cat "$CHECK_OUT" >&2
  fi
done

# Drift guard: images shared with the charlie file are the same digests, and
# teagramd's environment matches apart from lima's caps, direct egress,
# single-server settings and statement cache mode.
ROOT_JSON=$TMP_DIR/root.json
compose -f "$ROOT_COMPOSE" --project-name teagram-demo --profile demo config --format json > "$ROOT_JSON"
for service in postgres migrate edge; do
  if [[ "$(jq -r --arg s "$service" '.services[$s].image' "$ROOT_JSON")" \
    == "$(jq -r --arg s "$service" '.services[$s].image' "$LIMA_JSON")" ]]; then
    ok "image parity with charlie: $service"
  else
    not_ok "image parity with charlie: $service"
  fi
done
if diff <(jq -S '.services.teagramd.environment | del(.GOMEMLIMIT, .TG_PG_MAX_CONNS, .HTTP_PROXY, .HTTPS_PROXY, .NO_PROXY, .TG_RSA_KEY_FINGERPRINT, .TG_WEBSOCKET_LISTEN_ADDR, .TG_WEBSOCKET_ALLOWED_ORIGINS, .TG_WEBSOCKET_BROWSER_ONLY, .TG_PUBLIC_WEBSOCKET_LISTEN_ADDR, .TG_PUBLIC_WEBSOCKET_ADVERTISE_ADDR, .TG_PUBLIC_REGISTRATION, .TG_PUBLIC_WEBSOCKET_ALLOWED_ORIGINS, .TG_PUBLIC_WEBSOCKET_BROWSER_ONLY, .TG_CLIENT_ADDR_TRUST, .TG_CLIENT_ADDR_PROXY_CIDRS, .TG_CLIENT_ADDR_CF_PROXY_CIDRS)' "$ROOT_JSON") \
  <(jq -S '.services.teagramd.environment | del(.GOMEMLIMIT, .TG_PG_MAX_CONNS, .HTTP_PROXY, .HTTPS_PROXY, .NO_PROXY, .TG_RSA_KEY_FINGERPRINT, .TG_WEBSOCKET_LISTEN_ADDR, .TG_WEBSOCKET_ALLOWED_ORIGINS, .TG_WEBSOCKET_BROWSER_ONLY, .TG_PUBLIC_WEBSOCKET_LISTEN_ADDR, .TG_PUBLIC_WEBSOCKET_ADVERTISE_ADDR, .TG_PUBLIC_REGISTRATION, .TG_PUBLIC_WEBSOCKET_ALLOWED_ORIGINS, .TG_PUBLIC_WEBSOCKET_BROWSER_ONLY, .TG_CLIENT_ADDR_TRUST, .TG_CLIENT_ADDR_PROXY_CIDRS, .TG_CLIENT_ADDR_CF_PROXY_CIDRS) | .TG_POSTGRES_DSN |= sub("&default_query_exec_mode=cache_describe$"; "")' "$LIMA_JSON") >/dev/null; then
  ok 'teagramd environment matches the charlie file apart from lima-specific settings'
else
  not_ok 'teagramd environment matches the charlie file apart from lima-specific settings'
fi
expect 'criterion 6: the single lima server pins the imported RSA fingerprint' \
  '.services.teagramd.environment.TG_RSA_KEY_FINGERPRINT == "42" and .services.teagramd.environment.TG_RSA_KEY_PATH == "/var/lib/teagramd/server_key.pem" and ([.services.teagramd.volumes[] | select(.type == "volume" and .target == "/var/lib/teagramd" and .source == "tgkey")] | length) == 1'

# The image helper rejects unknown existing images and blkid errors without
# calling mkfs, accepts a recognized ext4 image unchanged, and formats only an
# image created by this invocation.
# shellcheck source=deploy/teagram-demo/lima/prepare-blobs.sh
# shellcheck disable=SC1091
source "$SCRIPT_DIR/prepare-blobs.sh"
TEAGRAM_TEST_MKFS_LOG=$TMP_DIR/mkfs.log
TEAGRAM_TEST_FALLOCATE_LOG=$TMP_DIR/fallocate.log
PREPARE_ERR=$TMP_DIR/prepare.err
export TEAGRAM_TEST_MKFS_LOG TEAGRAM_TEST_FALLOCATE_LOG
: > "$TEAGRAM_TEST_MKFS_LOG"
: > "$TEAGRAM_TEST_FALLOCATE_LOG"
FSTAB_FIXTURE=$TMP_DIR/fstab
: > "$FSTAB_FIXTURE"
if ensure_fstab_entry "$FSTAB_FIXTURE" "$TMP_DIR/blobs.img" "$TMP_DIR/blobs" >/dev/null \
  && grep -Fqx "$TMP_DIR/blobs.img $TMP_DIR/blobs ext4 loop,nodev,nosuid,noexec,nofail 0 0" "$FSTAB_FIXTURE"; then
  ok 'prepare-blobs writes a nofail fstab entry'
else
  not_ok 'prepare-blobs writes a nofail fstab entry'
fi
printf '%s %s ext4 loop,nodev,nosuid,noexec 0 0\n' "$TMP_DIR/legacy.img" "$TMP_DIR/legacy" > "$FSTAB_FIXTURE"
if ensure_fstab_entry "$FSTAB_FIXTURE" "$TMP_DIR/legacy.img" "$TMP_DIR/legacy" >/dev/null \
  && [[ $(wc -l < "$FSTAB_FIXTURE") == 1 ]] \
  && grep -Fqx "$TMP_DIR/legacy.img $TMP_DIR/legacy ext4 loop,nodev,nosuid,noexec,nofail 0 0" "$FSTAB_FIXTURE"; then
  ok 'prepare-blobs upgrades an existing fstab entry with nofail'
else
  not_ok 'prepare-blobs upgrades an existing fstab entry with nofail'
fi
if PATH="$MOCK_BIN:$PATH" TEAGRAM_TEST_BLKID_TYPE=ext4 TEAGRAM_TEST_BLKID_STATUS=0 \
  prepare_blob_filesystem "$TMP_DIR/existing-ext4.img" 0 >/dev/null; then
  ok 'prepare-blobs accepts an identified ext4 image'
else
  not_ok 'prepare-blobs accepts an identified ext4 image'
fi
if PATH="$MOCK_BIN:$PATH" TEAGRAM_TEST_BLKID_TYPE='' TEAGRAM_TEST_BLKID_STATUS=2 \
  prepare_blob_filesystem "$TMP_DIR/unknown.img" 0 >/dev/null 2>"$PREPARE_ERR"; then
  not_ok 'prepare-blobs rejects an unknown existing image'
elif grep -Fq 'could not identify existing' "$PREPARE_ERR" && grep -Fq 'refusing to format' "$PREPARE_ERR"; then
  ok 'prepare-blobs rejects an unknown existing image with a diagnostic'
else
  not_ok 'prepare-blobs diagnoses an unknown existing image'
  cat "$PREPARE_ERR" >&2
fi
if PATH="$MOCK_BIN:$PATH" TEAGRAM_TEST_BLKID_TYPE=ext4 TEAGRAM_TEST_BLKID_STATUS=8 \
  prepare_blob_filesystem "$TMP_DIR/blkid-error.img" 0 >/dev/null 2>"$PREPARE_ERR"; then
  not_ok 'prepare-blobs rejects blkid errors'
elif grep -Fq 'could not identify existing' "$PREPARE_ERR" && grep -Fq 'refusing to format' "$PREPARE_ERR"; then
  ok 'prepare-blobs rejects blkid errors with a diagnostic'
else
  not_ok 'prepare-blobs diagnoses blkid errors'
  cat "$PREPARE_ERR" >&2
fi
if [[ ! -s $TEAGRAM_TEST_MKFS_LOG ]]; then
  ok 'prepare-blobs does not format an existing image'
else
  not_ok 'prepare-blobs does not format an existing image'
fi
GNU_COREUTILS_BIN=$TMP_DIR/mock-gnu-coreutils
mkdir -p "$GNU_COREUTILS_BIN"
for tool in chown chmod stat; do
  cat > "$GNU_COREUTILS_BIN/$tool" <<'EOF'
#!/usr/bin/env bash
printf '%s (GNU coreutils) 9.1\n' "${0##*/}"
EOF
  chmod 755 "$GNU_COREUTILS_BIN/$tool"
done
if PATH="$GNU_COREUTILS_BIN:$PATH" require_gnu_coreutils >/dev/null 2>"$PREPARE_ERR"; then
  ok 'prepare-blobs accepts GNU coreutils'
else
  not_ok 'prepare-blobs accepts GNU coreutils'
  cat "$PREPARE_ERR" >&2
fi
cat > "$MOCK_BIN/chown" <<'EOF'
#!/usr/bin/env bash
printf 'chown (BusyBox) 1.36.1\n'
EOF
chmod 755 "$MOCK_BIN/chown"
if PATH="$MOCK_BIN:$PATH" require_gnu_coreutils >/dev/null 2>"$PREPARE_ERR"; then
  not_ok 'prepare-blobs rejects BusyBox chown before setup'
elif grep -Fq 'GNU coreutils chown is required' "$PREPARE_ERR"; then
  ok 'prepare-blobs rejects BusyBox chown before setup'
else
  not_ok 'prepare-blobs diagnoses an incompatible chown'
  cat "$PREPARE_ERR" >&2
fi
rm -f "$MOCK_BIN/chown"

LOW_SPACE_IMAGE=$TMP_DIR/low-space.img
create_blob_image "$LOW_SPACE_IMAGE"
LOW_SPACE_AVAILABLE=$((IMAGE_BYTES + MIN_HOST_FREE_BYTES - 1))
if PATH="$MOCK_BIN:$PATH" TEAGRAM_TEST_AVAILABLE_BYTES="$LOW_SPACE_AVAILABLE" \
  reserve_blob_space "$LOW_SPACE_IMAGE" "$IMAGE_BYTES" 1 >/dev/null 2>"$PREPARE_ERR"; then
  not_ok 'prepare-blobs rejects a reservation that would leave less than 100 MiB free'
elif grep -Fq 'insufficient host disk space' "$PREPARE_ERR" \
  && [[ ! -e $LOW_SPACE_IMAGE ]] \
  && [[ ! -s $TEAGRAM_TEST_FALLOCATE_LOG ]]; then
  ok 'prepare-blobs rejects insufficient host space before allocating the image'
else
  not_ok 'prepare-blobs diagnoses insufficient host space before allocating the image'
  cat "$PREPARE_ERR" >&2
fi

ALLOCATED_IMAGE=$TMP_DIR/allocated.img
create_blob_image "$ALLOCATED_IMAGE"
if PATH="$MOCK_BIN:$PATH" TEAGRAM_TEST_REAL_FALLOCATE="$REAL_FALLOCATE" \
  TEAGRAM_TEST_AVAILABLE_BYTES=1073741824 \
  reserve_blob_space "$ALLOCATED_IMAGE" 4096 1 >/dev/null; then
  if [[ $(stat -c '%s' -- "$ALLOCATED_IMAGE") == 4096 ]] \
    && grep -Fq -- '-l 4096 --' "$TEAGRAM_TEST_FALLOCATE_LOG"; then
    ok 'prepare-blobs reserves backing blocks before use'
  else
    not_ok 'prepare-blobs reserves backing blocks before use'
  fi
else
  not_ok 'prepare-blobs reserves backing blocks before use'
fi

SPARSE_IMAGE=$TMP_DIR/existing-sparse.img
truncate -s 4096 "$SPARSE_IMAGE"
if PATH="$MOCK_BIN:$PATH" TEAGRAM_TEST_REAL_FALLOCATE="$REAL_FALLOCATE" \
  TEAGRAM_TEST_AVAILABLE_BYTES=1073741824 \
  reserve_blob_space "$SPARSE_IMAGE" 4096 0 >/dev/null; then
  if [[ $(stat -c '%s' -- "$SPARSE_IMAGE") == 4096 ]] \
    && [[ $(stat -c '%b' -- "$SPARSE_IMAGE") -gt 0 ]] \
    && grep -Fq -- '-l 4096 --' "$TEAGRAM_TEST_FALLOCATE_LOG"; then
    ok 'prepare-blobs reserves holes in an existing sparse image'
  else
    not_ok 'prepare-blobs reserves holes in an existing sparse image'
  fi
else
  not_ok 'prepare-blobs reserves holes in an existing sparse image'
fi

PARTIAL_IMAGE=$TMP_DIR/partial.img
create_blob_image "$PARTIAL_IMAGE"
if PATH="$MOCK_BIN:$PATH" TEAGRAM_TEST_REAL_FALLOCATE="$REAL_FALLOCATE" \
  TEAGRAM_TEST_AVAILABLE_BYTES=1073741824 TEAGRAM_TEST_FALLOCATE_FAIL=1 \
  reserve_blob_space "$PARTIAL_IMAGE" 4096 1 >/dev/null 2>"$PREPARE_ERR"; then
  not_ok 'prepare-blobs rejects a partial image after fallocate failure'
elif grep -Fq "$PARTIAL_IMAGE" "$PREPARE_ERR" \
  && grep -Fq 'No space left on device' "$PREPARE_ERR" \
  && grep -Fq 'remove it before rerunning' "$PREPARE_ERR"; then
  ok 'prepare-blobs diagnoses and identifies a partial image after fallocate failure'
else
  not_ok 'prepare-blobs diagnoses allocation failure and partial image recovery'
  cat "$PREPARE_ERR" >&2
fi
if PATH="$MOCK_BIN:$PATH" TEAGRAM_TEST_BLKID_TYPE='' TEAGRAM_TEST_BLKID_STATUS=2 \
  prepare_blob_filesystem "$TMP_DIR/created-here.img" 1 >/dev/null; then
  if [[ $(wc -l < "$TEAGRAM_TEST_MKFS_LOG") == 1 ]] \
    && grep -Fq -- '-E nodiscard' "$TEAGRAM_TEST_MKFS_LOG"; then
    ok 'prepare-blobs formats new images without discarding reserved blocks'
  else
    not_ok 'prepare-blobs formats new images without discarding reserved blocks'
  fi
else
  not_ok 'prepare-blobs formats new images without discarding reserved blocks'
fi
if PATH="$MOCK_BIN:$PATH" TEAGRAM_TEST_MKFS_FAIL=1 TEAGRAM_TEST_BLKID_TYPE='' TEAGRAM_TEST_BLKID_STATUS=2 \
  prepare_blob_filesystem "$TMP_DIR/partial-format.img" 1 >/dev/null 2>"$PREPARE_ERR"; then
  not_ok 'prepare-blobs rejects mkfs failure'
elif grep -Fq "$TMP_DIR/partial-format.img" "$PREPARE_ERR" \
  && grep -Fq 'remove it before rerunning' "$PREPARE_ERR"; then
  ok 'prepare-blobs diagnoses and identifies a partial image after mkfs failure'
else
  not_ok 'prepare-blobs diagnoses mkfs failure and partial image recovery'
  cat "$PREPARE_ERR" >&2
fi

# A real ext4 format must keep fallocate's backing blocks allocated. The test
# exercises the production formatter against a small file-backed filesystem.
REAL_FORMAT_BYTES=$((64 * 1024 * 1024))
REAL_FORMAT_IMAGE=$TMP_DIR/real-formatted.img
REAL_MKFS_BIN=$TMP_DIR/real-mkfs-bin
mkdir -p "$REAL_MKFS_BIN"
cat > "$REAL_MKFS_BIN/mkfs.ext4" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
exec "$TEAGRAM_TEST_REAL_MKFS_EXT4" "$@"
EOF
chmod 755 "$REAL_MKFS_BIN/mkfs.ext4"
"$REAL_FALLOCATE" -l "$REAL_FORMAT_BYTES" -- "$REAL_FORMAT_IMAGE"
if PATH="$REAL_MKFS_BIN:$PATH" TEAGRAM_TEST_REAL_MKFS_EXT4="$REAL_MKFS_EXT4" \
  prepare_blob_filesystem "$REAL_FORMAT_IMAGE" 1 >/dev/null; then
  read -r formatted_blocks formatted_block_size < <(stat -c '%b %B' -- "$REAL_FORMAT_IMAGE")
  if ((formatted_blocks * formatted_block_size >= REAL_FORMAT_BYTES)); then
    ok 'prepare-blobs retains allocated blocks after real ext4 formatting'
  else
    not_ok 'prepare-blobs retains allocated blocks after real ext4 formatting'
  fi
else
  not_ok 'prepare-blobs formats a real ext4 image for the allocation regression'
fi

# A failed reservation on an existing ext4 image must preserve its contents
# and tell the operator to free host space and rerun, never to delete the image.
REAL_FORMAT_SHA_BEFORE=$(sha256sum "$REAL_FORMAT_IMAGE")
if PATH="$MOCK_BIN:$PATH" TEAGRAM_TEST_AVAILABLE_BYTES=1073741824 TEAGRAM_TEST_FALLOCATE_FAIL=1 \
  reserve_blob_space "$REAL_FORMAT_IMAGE" "$REAL_FORMAT_BYTES" 0 >/dev/null 2>"$PREPARE_ERR"; then
  not_ok 'prepare-blobs preserves an existing image when reservation fails'
elif grep -Fq "$REAL_FORMAT_IMAGE" "$PREPARE_ERR" \
  && grep -Fq 'existing image data is preserved' "$PREPARE_ERR" \
  && grep -Fq 'free host disk space and rerun' "$PREPARE_ERR" \
  && grep -Fq 'do not remove it' "$PREPARE_ERR" \
  && ! grep -Fq 'remove it before rerunning' "$PREPARE_ERR" \
  && [[ -f $REAL_FORMAT_IMAGE ]] \
  && [[ $(sha256sum "$REAL_FORMAT_IMAGE") == "$REAL_FORMAT_SHA_BEFORE" ]]; then
  ok 'prepare-blobs preserves an existing image and explains retry after reservation failure'
else
  not_ok 'prepare-blobs gives safe guidance after existing-image reservation failure'
  cat "$PREPARE_ERR" >&2
fi

# Criterion 6 and the check: config, network discovery and filesystem state are
# fixture-backed. The unmounted case must reject; the mounted case uses stat -f
# values from the fixture. The output must not leak values.
CHECK_OUT=$TMP_DIR/check.out
STATFS_LOG=$TMP_DIR/statfs.log
: > "$STATFS_LOG"
set +e
run_check "" 0 "$LIMA_CHECK_CONFIG" > "$CHECK_OUT" 2>&1
check_status=$?
set -e
if grep -qxF 'FAIL blob-cap: /srv/teagram-demo-blobs is not a mount point' "$CHECK_OUT" \
  && ((check_status == 1)) \
  && grep -qx 'would_reject (1 failing)' "$CHECK_OUT" \
  && [[ $(grep -c '^FAIL ' "$CHECK_OUT") == 1 ]]; then
  ok 'check.sh rejects an unmounted blob cap'
else
  not_ok 'check.sh rejects an unmounted blob cap'
  cat "$CHECK_OUT" >&2
fi
for name in env-file secret-files tunnel-token compose-config config-build config-qa-invite demo-image-registry edge-health-bind server-network edge-address nofile-limits edge-client-address image-digests mem-limits subnets; do
  if grep -q "^PASS $name" "$CHECK_OUT"; then
    ok "check.sh passes $name on the fixture"
  else
    not_ok "check.sh passes $name on the fixture"
  fi
done
if grep -q '^PASS mem-limits (196 MiB of 200 MiB)$' "$CHECK_OUT"; then
  ok 'check.sh reports the Lima memory total after removing HAProxy'
else
  not_ok 'check.sh reports the Lima memory total after removing HAProxy'
fi
if grep -qF -- "$PASSWORD_FIXTURE" "$CHECK_OUT" || grep -qF -- "fixture-tunnel-token" "$CHECK_OUT"; then
  not_ok 'check.sh prints no secret values'
else
  ok 'check.sh prints no secret values'
fi

BLOB_MOUNT_CONFIG=$TMP_DIR/blob-mount-config.json
jq --arg src "$BLOB_MOUNT_FIXTURE/data" \
  '.services.teagramd.volumes |= map(if .type == "bind" and .target == "/var/lib/teagramd-blobs" then .source = $src else . end)' \
  "$LIMA_CHECK_CONFIG" > "$BLOB_MOUNT_CONFIG"
: > "$STATFS_LOG"
set +e
run_check "" 0 "$BLOB_MOUNT_CONFIG" "" "" 0 "$ENV_FILE" "$BLOB_MOUNT_FIXTURE" 1 > "$CHECK_OUT" 2>&1
check_status=$?
set -e
if ((check_status == 0)) \
  && grep -qx 'PASS blob-cap' "$CHECK_OUT" \
  && grep -qx 'would_apply' "$CHECK_OUT" \
  && grep -qx "$BLOB_MOUNT_FIXTURE 983040 4096" "$STATFS_LOG"; then
  ok 'check.sh accepts a mounted blob cap using the stat -f fixture'
else
  not_ok 'check.sh accepts a mounted blob cap using the stat -f fixture'
  cat "$CHECK_OUT" >&2
  cat "$STATFS_LOG" >&2
fi

: > "$STATFS_LOG"
set +e
run_check "" 0 "$BLOB_MOUNT_CONFIG" "" "" 0 "$ENV_FILE" "$BLOB_MOUNT_FIXTURE" 1 1 \
  > "$CHECK_OUT" 2>&1
check_status=$?
set -e
if ((check_status == 1)) \
  && grep -qx "FAIL blob-cap: $BLOB_MOUNT_FIXTURE is mounted read-only" "$CHECK_OUT" \
  && grep -qx "$BLOB_MOUNT_FIXTURE 983040 4096" "$STATFS_LOG" \
  && grep -q '^would_reject' "$CHECK_OUT"; then
  ok 'check.sh rejects a read-only mounted blob filesystem'
else
  not_ok 'check.sh rejects a read-only mounted blob filesystem'
  cat "$CHECK_OUT" >&2
  cat "$STATFS_LOG" >&2
fi

# Both documented Turnstile modes must let runtime gid 65532 read the mounted
# files. Owner-only or unreadable modes are rejected by the preflight.
for mode in 400 0; do
  chmod "$mode" "$SECRETS_DIR/turnstile-secret-key"
  set +e
  run_check > "$CHECK_OUT" 2>&1
  check_status=$?
  set -e
  if ((check_status == 1)) && grep -q '^FAIL secrets: wrong ownership or mode on:.*turnstile-secret-key' "$CHECK_OUT"; then
    ok "check.sh rejects unreadable Turnstile mode $mode"
  else
    not_ok "check.sh rejects unreadable Turnstile mode $mode"
    cat "$CHECK_OUT" >&2
  fi
done
chmod 440 "$SECRETS_DIR/turnstile-secret-key"

# An existing but empty Turnstile key is not a usable secret.
chmod 600 "$SECRETS_DIR/turnstile-secret-key"
: > "$SECRETS_DIR/turnstile-secret-key"
set +e
run_check > "$CHECK_OUT" 2>&1
check_status=$?
set -e
printf 'fixture\n' > "$SECRETS_DIR/turnstile-secret-key"
chmod 440 "$SECRETS_DIR/turnstile-secret-key"
if ((check_status == 1)) && grep -q '^FAIL secrets: empty: turnstile-secret-key$' "$CHECK_OUT" \
  && grep -q '^would_reject' "$CHECK_OUT"; then
  ok 'check.sh rejects an empty Turnstile secret'
else
  not_ok 'check.sh rejects an empty Turnstile secret'
  cat "$CHECK_OUT" >&2
fi

# Root-only paths with otherwise-correct modes still fail when owned by a
# non-root account.
for path in "$ENV_FILE" "$SECRETS_DIR" "$SECRETS_DIR/turnstile-secret-key" "$SECRETS_DIR/cloudflared.env"; do
  set +e
  run_check "$path" > "$CHECK_OUT" 2>&1
  check_status=$?
  set -e
  if ((check_status == 1)) && grep -q '^FAIL env-file:\|^FAIL secrets:' "$CHECK_OUT"; then
    ok "check.sh rejects non-root ownership for $path"
  else
    not_ok "check.sh rejects non-root ownership for $path"
    cat "$CHECK_OUT" >&2
  fi
done

# docker network ls errors must not look like an empty, overlap-free network set,
# and the operator gets the first diagnostic line.
set +e
run_check "" 1 > "$CHECK_OUT" 2>&1
check_status=$?
set -e
if ((check_status == 1)) \
  && grep -q '^FAIL subnets-host: docker network ls failed: mock network-list permission denied$' "$CHECK_OUT" \
  && ! grep -q '^PASS subnets-host$' "$CHECK_OUT"; then
  ok 'check.sh rejects docker network ls failures with a diagnostic'
else
  not_ok 'check.sh rejects docker network ls failures with a diagnostic'
  cat "$CHECK_OUT" >&2
fi

# The overlap check inspects existing networks, but ignores the demo's own
# networks so an earlier deployment does not block a preflight rerun.
NETWORK_IDS_FILE=$TMP_DIR/network-ids
NETWORK_INSPECT_FILE=$TMP_DIR/network-inspect.json
printf 'fixture-network-id\n' > "$NETWORK_IDS_FILE"
cat > "$NETWORK_INSPECT_FILE" <<'EOF'
[{"Name":"other-stack_default","IPAM":{"Config":[{"Subnet":"198.18.132.0/24"}]}}]
EOF
set +e
run_check "" 0 "" "$NETWORK_IDS_FILE" "$NETWORK_INSPECT_FILE" > "$CHECK_OUT" 2>&1
check_status=$?
set -e
if ((check_status == 1)) \
  && grep -q '^FAIL subnets-host: overlaps existing network: 198\.18\.132\.0/24' "$CHECK_OUT" \
  && grep -q '^would_reject' "$CHECK_OUT"; then
  ok 'check.sh rejects an overlapping network from another stack'
else
  not_ok 'check.sh rejects an overlapping network from another stack'
  cat "$CHECK_OUT" >&2
fi

cat > "$NETWORK_INSPECT_FILE" <<'EOF'
[{"Name":"teagram-demo_egress","IPAM":{"Config":[{"Subnet":"198.18.132.0/24"}]}}]
EOF
set +e
run_check "" 0 "" "$NETWORK_IDS_FILE" "$NETWORK_INSPECT_FILE" > "$CHECK_OUT" 2>&1
check_status=$?
set -e
if grep -q '^PASS subnets-host$' "$CHECK_OUT" && ! grep -q '^FAIL subnets-host:' "$CHECK_OUT"; then
  ok 'check.sh ignores an overlapping teagram-demo network'
else
  not_ok 'check.sh ignores an overlapping teagram-demo network'
  cat "$CHECK_OUT" >&2
fi

set +e
run_check "" 0 "" "$NETWORK_IDS_FILE" "" 1 > "$CHECK_OUT" 2>&1
check_status=$?
set -e
if ((check_status == 1)) \
  && grep -q '^FAIL subnets-host: docker network inspect failed: mock network-inspect permission denied$' "$CHECK_OUT" \
  && grep -q '^would_reject' "$CHECK_OUT"; then
  ok 'check.sh reports docker network inspect diagnostics'
else
  not_ok 'check.sh reports docker network inspect diagnostics'
  cat "$CHECK_OUT" >&2
fi

# Missing env keys are reported even when Compose's :? guard also rejects the
# render. The suggested command uses placeholders and does not expose secrets.
MISSING_ENV_FILE=$TMP_DIR/missing-postgres-password.env
grep -v '^POSTGRES_PASSWORD=' "$ENV_FILE" > "$MISSING_ENV_FILE"
chmod 600 "$MISSING_ENV_FILE"
set +e
run_check "" 0 "" "" "" 0 "$MISSING_ENV_FILE" > "$CHECK_OUT" 2>&1
check_status=$?
set -e
if ((check_status == 1)) \
  && grep -q '^FAIL env-file: missing keys: POSTGRES_PASSWORD$' "$CHECK_OUT" \
  && grep -q '^FAIL compose-config: render failed;' "$CHECK_OUT" \
  && grep -q '^compose-config diagnostic: Docker Compose config failed; details withheld' "$CHECK_OUT" \
  && grep -q 'command: docker compose --env-file <lima.env> --project-directory <checkout> -f deploy/teagram-demo/lima/compose.yaml --project-name teagram-demo --profile tunnel config --format json' "$CHECK_OUT" \
  && grep -q '^would_reject' "$CHECK_OUT"; then
  ok 'check.sh reports a missing env key and Compose diagnostic'
else
  not_ok 'check.sh reports a missing env key and Compose diagnostic'
  cat "$CHECK_OUT" >&2
fi

# An empty token keeps the profile disabled until after Deploy demo lands on
# Lima. Compose still renders the service so check.sh can enforce its budget.
printf 'TUNNEL_TOKEN=""\n' > "$SECRETS_DIR/cloudflared.env"
chmod 600 "$SECRETS_DIR/cloudflared.env"
HELD_ASIDE_CONFIG=$TMP_DIR/held-aside-config.json
jq '.services.cloudflared.environment.TUNNEL_TOKEN = ""' \
  "$BLOB_MOUNT_CONFIG" > "$HELD_ASIDE_CONFIG"
set +e
run_check "" 0 "$HELD_ASIDE_CONFIG" "" "" 0 "$ENV_FILE" "$BLOB_MOUNT_FIXTURE" 1 > "$CHECK_OUT" 2>&1
check_status=$?
set -e
printf 'TUNNEL_TOKEN=fixture-tunnel-token\n' > "$SECRETS_DIR/cloudflared.env"
chmod 600 "$SECRETS_DIR/cloudflared.env"
if ((check_status == 0)) \
  && grep -q '^PASS tunnel-token (held aside; tunnel profile disabled)$' "$CHECK_OUT" \
  && grep -q '^would_apply' "$CHECK_OUT"; then
  ok 'check.sh accepts a held-aside tunnel token while the tunnel profile is disabled'
else
  not_ok 'check.sh accepts a held-aside tunnel token while the tunnel profile is disabled'
  cat "$CHECK_OUT" >&2
fi

# Compose dotenv parse errors can echo the offending value. Verify the
# preflight withholds the parser text from both stdout and stderr.
CHECK_ERR=$TMP_DIR/check.err
MALFORMED_DB_SECRET='fixture-malformed-db-secret-must-not-leak'
MALFORMED_DB_ENV=$TMP_DIR/malformed-db.env
sed "s/^POSTGRES_PASSWORD=.*/POSTGRES_PASSWORD=\"$MALFORMED_DB_SECRET/" "$ENV_FILE" > "$MALFORMED_DB_ENV"
chmod 600 "$MALFORMED_DB_ENV"
set +e
run_check "" 0 "" "" "" 0 "$MALFORMED_DB_ENV" > "$CHECK_OUT" 2> "$CHECK_ERR"
check_status=$?
set -e
if ((check_status == 1)) \
  && grep -q '^FAIL compose-config: render failed;' "$CHECK_OUT" \
  && grep -q '^compose-config diagnostic: Docker Compose config failed; details withheld' "$CHECK_ERR" \
  && ! grep -Fq "$MALFORMED_DB_SECRET" "$CHECK_OUT" \
  && ! grep -Fq "$MALFORMED_DB_SECRET" "$CHECK_ERR"; then
  ok 'check.sh withholds malformed database dotenv values from both streams'
else
  not_ok 'check.sh withholds malformed database dotenv values from both streams'
fi

MALFORMED_TUNNEL_SECRET='fixture-malformed-tunnel-secret-must-not-leak'
cp "$SECRETS_DIR/cloudflared.env" "$TMP_DIR/cloudflared.env.saved"
printf 'TUNNEL_TOKEN="%s\n' "$MALFORMED_TUNNEL_SECRET" > "$SECRETS_DIR/cloudflared.env"
chmod 600 "$SECRETS_DIR/cloudflared.env"
set +e
run_check > "$CHECK_OUT" 2> "$CHECK_ERR"
check_status=$?
set -e
mv "$TMP_DIR/cloudflared.env.saved" "$SECRETS_DIR/cloudflared.env"
if ((check_status == 1)) \
  && grep -q '^FAIL compose-config: render failed;' "$CHECK_OUT" \
  && grep -q '^compose-config diagnostic: Docker Compose config failed; details withheld' "$CHECK_ERR" \
  && ! grep -Fq "$MALFORMED_TUNNEL_SECRET" "$CHECK_OUT" \
  && ! grep -Fq "$MALFORMED_TUNNEL_SECRET" "$CHECK_ERR"; then
  ok 'check.sh withholds malformed tunnel dotenv values from both streams'
else
  not_ok 'check.sh withholds malformed tunnel dotenv values from both streams'
fi

# A missing tunnel token is named by key, and the check rejects.
mv "$SECRETS_DIR/cloudflared.env" "$TMP_DIR/cloudflared.env.moved"
set +e
run_check > "$CHECK_OUT" 2>&1
check_status=$?
set -e
mv "$TMP_DIR/cloudflared.env.moved" "$SECRETS_DIR/cloudflared.env"
if ((check_status == 1)) && grep -q '^FAIL secrets: missing: cloudflared.env' "$CHECK_OUT"; then
  ok 'check.sh names a missing tunnel token file and rejects'
else
  not_ok 'check.sh names a missing tunnel token file and rejects'
  cat "$CHECK_OUT" >&2
fi

if ((failures > 0)); then
  printf '%d lima compose check(s) failed\n' "$failures" >&2
  exit 1
fi
printf 'lima compose contract holds\n'
