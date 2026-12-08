#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -P "$SCRIPT_DIR/../../.." && pwd)
TMP_DIR=$(mktemp -d)
ALPINE_CONTAINER=
cleanup_test() {
  [[ -z "$ALPINE_CONTAINER" ]] || docker rm -f "$ALPINE_CONTAINER" >/dev/null 2>&1 || true
  rm -rf -- "$TMP_DIR"
}
trap cleanup_test EXIT

failures=0
ok() { printf 'ok - %s\n' "$1"; }
not_ok() {
  printf 'not ok - %s\n' "$1" >&2
  failures=$((failures + 1))
}

LIMA_PREFLIGHT_FUNCTION="$TMP_DIR/lima-preflight-function.sh"
sed -n '/^lima_preflight() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh" > "$LIMA_PREFLIGHT_FUNCTION"
mkdir -p "$TMP_DIR/preflight/deploy/teagram-demo/lima"
cp "$REPO_ROOT/deploy/teagram-demo/update-fragment-link-host.py" \
  "$TMP_DIR/preflight/deploy/teagram-demo/update-fragment-link-host.py"
cat > "$TMP_DIR/preflight/deploy/teagram-demo/lima/check.sh" <<'BASH'
#!/usr/bin/env bash
set -Eeuo pipefail
[[ $# == 2 && $1 == --image-ref && $2 == "$LIMA_CANDIDATE_REF" ]]
grep -Fqx 'TG_FRAGMENT_LINK_HOST=demo.teagram.io' "$TEAGRAM_DEMO_LIMA_ENV_FILE"
BASH
chmod 0755 "$TMP_DIR/preflight/deploy/teagram-demo/lima/check.sh"
printf 'POSTGRES_PASSWORD=fixture\n' > "$TMP_DIR/pre-upgrade-lima.env"
chmod 0600 "$TMP_DIR/pre-upgrade-lima.env"
cat > "$TMP_DIR/run-lima-preflight.sh" <<'BASH'
set -Eeuo pipefail
SCRIPT_DIR="$TMP_DIR/preflight/deploy/teagram-demo/lima"
ENV_FILE="$TEAGRAM_DEMO_LIMA_ENV_FILE"
demo_fail() { printf 'lima preflight: %s\n' "$1" >&2; return 1; }
source "$LIMA_PREFLIGHT_FUNCTION"
lima_preflight "$LIMA_CANDIDATE_REF"
BASH
if env TMP_DIR="$TMP_DIR" LIMA_PREFLIGHT_FUNCTION="$LIMA_PREFLIGHT_FUNCTION" \
  TEAGRAM_DEMO_LIMA_ENV_FILE="$TMP_DIR/pre-upgrade-lima.env" \
  LIMA_CANDIDATE_REF="registry.tailaa4918.ts.net/teagram-server/teagram-server-demo@sha256:$(printf 'a%.0s' {1..64})" \
  bash "$TMP_DIR/run-lima-preflight.sh"; then
  ok 'Lima preflight renders the trusted candidate without changing the bootstrap ref'
else
  not_ok 'Lima preflight renders the trusted candidate without changing the bootstrap ref'
fi

LIMA_ACTIVE_HEALTH_FUNCTION="$TMP_DIR/lima-active-health-function.sh"
sed -n '/^lima_check_active_health() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh" > "$LIMA_ACTIVE_HEALTH_FUNCTION"
LIMA_PREVIOUS_IMAGE_REF_FUNCTION="$TMP_DIR/lima-previous-image-ref-function.sh"
sed -n '/^lima_resolve_previous_image_ref() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh" \
  > "$LIMA_PREVIOUS_IMAGE_REF_FUNCTION"
cat > "$TMP_DIR/run-lima-active-health.sh" <<'BASH'
set -Eeuo pipefail
HEALTH_URL=http://127.0.0.1:8080/healthz
lima_wait_health() {
  printf '%s\n' "$*" > "$TMP_DIR/health-wait-args"
  return "${TEAGRAM_TEST_HEALTH_STATUS:-0}"
}
demo_fail() { printf 'lima health preflight: %s\n' "$1" >&2; return 1; }
source "$LIMA_ACTIVE_HEALTH_FUNCTION"
lima_check_active_health
BASH
if env TMP_DIR="$TMP_DIR" LIMA_ACTIVE_HEALTH_FUNCTION="$LIMA_ACTIVE_HEALTH_FUNCTION" \
  bash "$TMP_DIR/run-lima-active-health.sh" &&
  grep -Fqx '5' "$TMP_DIR/health-wait-args"; then
  ok 'Lima deploy preflight uses the bounded edge health probe'
else
  not_ok 'Lima deploy preflight uses the bounded edge health probe'
fi
if env TMP_DIR="$TMP_DIR" LIMA_ACTIVE_HEALTH_FUNCTION="$LIMA_ACTIVE_HEALTH_FUNCTION" \
  TEAGRAM_TEST_HEALTH_STATUS=1 bash "$TMP_DIR/run-lima-active-health.sh" \
  > "$TMP_DIR/lima-health-failure.out" 2>&1; then
  not_ok 'Lima deploy preflight rejects a failing edge /healthz probe'
elif grep -Fq 'lima health preflight: running lima edge health check did not pass before deployment' \
  "$TMP_DIR/lima-health-failure.out"; then
  ok 'Lima deploy preflight rejects a failing edge /healthz probe'
else
  not_ok 'Lima deploy preflight rejects a failing edge /healthz probe'
  cat "$TMP_DIR/lima-health-failure.out" >&2
fi

WIPE_TARGET_FUNCTION="$TMP_DIR/wipe-target-function.sh"
sed -n '/^demo_select_deploy_target() {$/,/^}/p' "$REPO_ROOT/deploy/teagram-demo/deploy-target.sh" \
  > "$WIPE_TARGET_FUNCTION"
if env -u DEMO_DEPLOY_TARGET -u TEAGRAM_DEMO_VARIANT \
  TEAGRAM_DEMO_LIMA_ENV_FILE="$TMP_DIR/pre-upgrade-lima.env" \
  bash -c "source \"\$1\"; demo_select_deploy_target; [[ \"\$DEMO_DEPLOY_TARGET\" == lima ]]" \
  _ "$WIPE_TARGET_FUNCTION"; then
  ok 'weekly wipe and installer select the Lima stack from lima.env'
else
  not_ok 'weekly wipe and installer select the Lima stack from lima.env'
fi
if env -u TEAGRAM_DEMO_VARIANT DEMO_DEPLOY_TARGET=charlie \
  TEAGRAM_DEMO_LIMA_ENV_FILE="$TMP_DIR/pre-upgrade-lima.env" \
  bash -c "source \"\$1\"; demo_select_deploy_target; [[ \"\$DEMO_DEPLOY_TARGET\" == charlie ]]" \
  _ "$WIPE_TARGET_FUNCTION"; then
  ok 'weekly wipe preserves an explicit deployment target'
else
  not_ok 'weekly wipe preserves an explicit deployment target'
fi
if python3 - "$REPO_ROOT/deploy/teagram-demo/install-weekly-wipe.sh" <<'PY'
import pathlib
import sys

installer = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
if installer.index("demo_select_deploy_target") > installer.index('"$SCRIPT_DIR/seed-demo.sh" --check'):
    raise SystemExit("weekly wipe installer selects the environment after its Lima-sensitive seed preflight")
PY
then
  ok 'weekly wipe installer selects Lima before the seed preflight'
else
  not_ok 'weekly wipe installer selects Lima before the seed preflight'
fi

SEED_ENDPOINT_FUNCTION="$TMP_DIR/seed-endpoint-function.sh"
sed -n '/^demo_resolve_seed_endpoint() {$/,/^}/p' "$REPO_ROOT/deploy/teagram-demo/demo-common.sh" \
  > "$SEED_ENDPOINT_FUNCTION"
cat > "$TMP_DIR/run-seed-endpoint-contract.sh" <<'BASH'
set -Eeuo pipefail
demo_fail() { printf 'seed endpoint: %s\n' "$1" >&2; return 1; }
source "$SEED_ENDPOINT_FUNCTION"
DEMO_DEPLOY_TARGET=lima
[[ "$(demo_resolve_seed_endpoint --moderate-delete-message 0 teagramd:2443)" == teagramd:2443 ]]
[[ "$(demo_resolve_seed_endpoint --verify-general-moderation-smoke 1 teagramd:2443)" == teagramd:2443 ]]
if demo_resolve_seed_endpoint --moderate-delete-message 1 127.0.0.1:2443 >/dev/null 2>&1; then
  exit 1
fi
DEMO_DEPLOY_TARGET=charlie
[[ "$(demo_resolve_seed_endpoint --moderate-delete-message 0 teagramd:2443)" == teagramd:2443 ]]
BASH
if env SEED_ENDPOINT_FUNCTION="$SEED_ENDPOINT_FUNCTION" bash "$TMP_DIR/run-seed-endpoint-contract.sh"; then
  ok 'weekly wipe seed and moderation helpers route Lima to teagramd:2443'
else
  not_ok 'weekly wipe seed and moderation helpers route Lima to teagramd:2443'
fi

LIMA_WIPE_SEED_FUNCTION="$TMP_DIR/lima-wipe-seed-function.sh"
sed -n '/^demo_lima_wipe_prepare_seed_override() {$/,/^}/p' "$SCRIPT_DIR/wipe-weekly.sh" \
  > "$LIMA_WIPE_SEED_FUNCTION"
LIMA_WIPE_SEED_ENV_FILE="$TMP_DIR/lima-wipe-seed.env"
LIMA_WIPE_SEED_SECRETS_DIR="$TMP_DIR/lima-wipe-secrets"
LIMA_WIPE_SEED_IMAGE_DIGEST=$(printf 'a%.0s' {1..64})
mkdir -m 0700 "$LIMA_WIPE_SEED_SECRETS_DIR"
cat > "$LIMA_WIPE_SEED_ENV_FILE" <<EOF
POSTGRES_PASSWORD=fixture
TG_PUBLIC_LINK_PREFIX=https://demo.teagram.io/
TG_FRAGMENT_LINK_HOST=demo.teagram.io
TG_AUTHKEY_ENC_KEY=$LIMA_WIPE_SEED_IMAGE_DIGEST
TEAGRAM_DEMO_TURNSTILE_SITE_KEY=fixture-site-key
TEAGRAM_DEMO_IMAGE_REF=teagramd@sha256:$LIMA_WIPE_SEED_IMAGE_DIGEST
TG_RSA_KEY_FINGERPRINT=42
EOF
printf 'fixture\n' > "$LIMA_WIPE_SEED_SECRETS_DIR/cloudflared.env"
printf 'fixture\n' > "$LIMA_WIPE_SEED_SECRETS_DIR/turnstile-secret-key"
printf 'fixture\n' > "$LIMA_WIPE_SEED_SECRETS_DIR/turnstile-qa-bypass-token"
cat > "$TMP_DIR/run-lima-wipe-seed-contract.sh" <<'BASH'
set -Eeuo pipefail
DEMO_LIMA_WIPE_SEED_OVERRIDE_FILE=
TMP_DIR="$LIMA_WIPE_SEED_TMP_DIR"
DEMO_CLIENT_CONFIG=/run/teagram-demo/client
DEMO_SEED_PASSWORD_FILE=/run/secrets/seed-owner-password
DEMO_SEED_OWNER_SESSION_FILE=/run/secrets/seed-owner.session
DEMO_SEED_ACCOUNT_DIR=/run/secrets/demo-accounts
demo_compose_image_ref() { printf '%s\n' 'registry.tailaa4918.ts.net/teagram-server/teagram-server-demo@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'; }
demo_fail() { printf 'Lima seed override: %s\n' "$1" >&2; return 1; }
demo_lima_wipe_compose_with_override() {
  local override="$1"
  shift
  env -i PATH="$PATH" HOME="${HOME:-/root}" TEAGRAM_DEMO_SECRETS_DIR="$LIMA_WIPE_SEED_SECRETS_DIR" \
    docker compose --env-file "$LIMA_WIPE_SEED_ENV_FILE" \
      --project-directory "$LIMA_WIPE_SEED_PROJECT_DIR" --project-name teagram-demo \
      --file "$LIMA_WIPE_SEED_COMPOSE_FILE" --file "$override" "$@" </dev/null
}
source "$LIMA_WIPE_SEED_FUNCTION"
demo_lima_wipe_prepare_seed_override
[[ -f "$DEMO_LIMA_WIPE_SEED_OVERRIDE_FILE" && ! -L "$DEMO_LIMA_WIPE_SEED_OVERRIDE_FILE" ]]
rendered="$TMP_DIR/lima-wipe-seed-rendered.json"
demo_lima_wipe_compose_with_override "$DEMO_LIMA_WIPE_SEED_OVERRIDE_FILE" config --format json > "$rendered"
jq -e '
  .services.teagramd.environment.TG_CLIENT_ADDR_TRUST == "cf-connecting-ip"
  and .services.teagramd.environment.TG_CLIENT_ADDR_CF_PROXY_CIDRS == "198.18.130.2/32"
' "$rendered" >/dev/null
BASH
if env LIMA_WIPE_SEED_FUNCTION="$LIMA_WIPE_SEED_FUNCTION" \
  LIMA_WIPE_SEED_TMP_DIR="$TMP_DIR/lima-wipe-seed" \
  LIMA_WIPE_SEED_ENV_FILE="$LIMA_WIPE_SEED_ENV_FILE" \
  LIMA_WIPE_SEED_SECRETS_DIR="$LIMA_WIPE_SEED_SECRETS_DIR" \
  LIMA_WIPE_SEED_PROJECT_DIR="$REPO_ROOT" \
  LIMA_WIPE_SEED_COMPOSE_FILE="$SCRIPT_DIR/compose.yaml" \
  bash -c "mkdir -m 0700 \"\$LIMA_WIPE_SEED_TMP_DIR\"; exec bash \"\$1\"" \
  _ "$TMP_DIR/run-lima-wipe-seed-contract.sh"; then
  ok 'Lima weekly wipe merges its seed override with valid client trust settings'
else
  not_ok 'Lima weekly wipe merges its seed override with valid client trust settings'
fi

LIMA_WIPE_BLOB_FUNCTION="$TMP_DIR/lima-wipe-blob-function.sh"
sed -n '/^demo_lima_wipe_blob_source() {$/,/^}/p' "$SCRIPT_DIR/wipe-weekly.sh" \
  > "$LIMA_WIPE_BLOB_FUNCTION"
cat > "$TMP_DIR/lima-wipe-blob-valid.json" <<'JSON'
{"services":{"teagramd":{"volumes":[{"type":"bind","source":"/srv/teagram-demo-blobs/data","target":"/var/lib/teagramd-blobs","bind":{"create_host_path":false}}]}}}
JSON
jq '.services.teagramd.volumes[0].source = "/tmp/redirected-blobs"' \
  "$TMP_DIR/lima-wipe-blob-valid.json" > "$TMP_DIR/lima-wipe-blob-invalid.json"
cat > "$TMP_DIR/run-lima-wipe-blob-contract.sh" <<'BASH'
set -Eeuo pipefail
demo_fail() { printf 'Lima blob bind: %s\n' "$1" >&2; return 1; }
source "$LIMA_WIPE_BLOB_FUNCTION"
[[ "$(demo_lima_wipe_blob_source "$LIMA_WIPE_BLOB_VALID_JSON")" == /srv/teagram-demo-blobs/data ]]
if demo_lima_wipe_blob_source "$LIMA_WIPE_BLOB_INVALID_JSON" >/dev/null 2>&1; then
  exit 1
fi
BASH
if env LIMA_WIPE_BLOB_FUNCTION="$LIMA_WIPE_BLOB_FUNCTION" \
  LIMA_WIPE_BLOB_VALID_JSON="$TMP_DIR/lima-wipe-blob-valid.json" \
  LIMA_WIPE_BLOB_INVALID_JSON="$TMP_DIR/lima-wipe-blob-invalid.json" \
  bash "$TMP_DIR/run-lima-wipe-blob-contract.sh"; then
  ok 'Lima weekly wipe validates and uses its capped blob bind source'
else
  not_ok 'Lima weekly wipe validates and uses its capped blob bind source'
fi

# The root forced command accepts the exact server, web, and QA command forms
# used by charlie's forced command. Rejecting a command has no fallback.
# shellcheck source=deploy/teagram-demo/lima/command-contract.sh
source "$SCRIPT_DIR/command-contract.sh"
SHA=$(printf 'a%.0s' {1..40})
SHA2=$(printf 'b%.0s' {1..40})
DIGEST=$(printf 'c%.0s' {1..64})
IMAGE_DIGEST="sha256:$DIGEST"
valid_commands=(
  "$SHA $IMAGE_DIGEST"
  "qa-invite $SHA up $IMAGE_DIGEST"
  "qa-invite $SHA down"
  "qa-invite $SHA status"
  "qa-invite $SHA create-account test_operator"
  "web $SHA $SHA2 $IMAGE_DIGEST $DIGEST 0"
  "web $SHA $SHA2 $IMAGE_DIGEST $DIGEST 12345"
)
for command in "${valid_commands[@]}"; do
  if demo_deploy_command_valid "$command"; then
    ok "command accepted: ${command%% *}"
  else
    not_ok "command accepted: ${command%% *}"
  fi
done
invalid_commands=(
  "$SHA  $IMAGE_DIGEST"
  "${SHA:1} $IMAGE_DIGEST"
  "$SHA sha256:bad"
  "bash -c id"
  "qa-invite $SHA create-account 'test operator'"
  "web $SHA $SHA2 $IMAGE_DIGEST $DIGEST 0123"
)
for command in "${invalid_commands[@]}"; do
  if demo_deploy_command_valid "$command"; then
    not_ok "command rejected: ${command%% *}"
  else
    ok "command rejected: ${command%% *}"
  fi
done
if demo_deploy_command_valid "${valid_commands[0]}" extra; then
  not_ok 'extra root wrapper arguments rejected'
else
  ok 'extra root wrapper arguments rejected'
fi

if grep -Eq '^([[:space:]]*Include[[:space:]]+/etc/ssh/sshd_config\.d|.*>>?[[:space:]]*/etc/ssh/sshd_config)' \
  "$SCRIPT_DIR/install-deploy-entry.sh"; then
  not_ok 'installer leaves port 22 configuration paths untouched'
else
  ok 'installer leaves port 22 configuration paths untouched'
fi
for expected in \
  'ListenAddress 100.117.107.78:2223' \
  'AllowUsers root' \
  'AuthorizedKeysFile /etc/ssh/authorized_keys/teagram-demo-deploy-root' \
  'AuthenticationMethods publickey' \
  'PermitRootLogin forced-commands-only' \
  'PasswordAuthentication no' \
  'PermitEmptyPasswords no' \
  'DisableForwarding yes' \
  'PermitTTY no' \
  'PermitTunnel no' \
  'PermitUserEnvironment no' \
  'PermitUserRC no' \
  'ForceCommand /usr/local/sbin/teagram-demo-deploy'; do
  if grep -Fqx "$expected" "$SCRIPT_DIR/sshd_config"; then
    ok "listener config: $expected"
  else
    not_ok "listener config: $expected"
  fi
done
# shellcheck disable=SC2016 # Match installer source text literally.
if grep -Fq 'verify_checkout_ownership || fail' "$SCRIPT_DIR/install-deploy-entry.sh" &&
  grep -Fq 'remove_legacy_deploy_access' "$SCRIPT_DIR/install-deploy-entry.sh" &&
  grep -Fq 'KEY_LINE="restrict,command=\"$ROOT_WRAPPER\"' "$SCRIPT_DIR/install-deploy-entry.sh" &&
  ! grep -Eq 'apk add.*sudo|sudo -l|visudo|ensure_deploy_account|chpasswd' \
    "$SCRIPT_DIR/install-deploy-entry.sh"; then
  ok 'installer preserves the checkout scan, installs the root key and removes the legacy sudo account without installing sudo'
else
  not_ok 'installer preserves the checkout scan, installs the root key and removes the legacy sudo account without installing sudo'
fi
if awk '
  index($0, "migrate_legacy_runtime_paths || fail") { migration = NR }
  index($0, "verify_checkout_ownership || fail") { scan = NR }
  END { exit !(migration > 0 && scan > migration) }
' "$SCRIPT_DIR/install-deploy-entry.sh"; then
  ok 'installer migrates legacy runtime paths before scanning checkout ownership'
else
  not_ok 'installer migrates legacy runtime paths before scanning checkout ownership'
fi
# shellcheck disable=SC2016 # Match installer source text literally.
if [[ ! -e "$SCRIPT_DIR/deploy-entry.sh" && ! -e "$SCRIPT_DIR/teagram-deploy.sudoers" ]] &&
  grep -Fq 'rm -- "$LEGACY_SUDOERS_FILE"' "$SCRIPT_DIR/install-deploy-entry.sh" &&
  grep -Fq 'deluser "$LEGACY_DEPLOY_USER"' "$SCRIPT_DIR/install-deploy-entry.sh"; then
  ok 'legacy sudo entrypoint and account are removed and their source files are retired'
else
  not_ok 'legacy sudo entrypoint and account are removed and their source files are retired'
fi
# shellcheck disable=SC2016 # Match literal source text without expanding it.
if grep -Fq 'COMMAND=${SSH_ORIGINAL_COMMAND:-}' "$SCRIPT_DIR/deploy-root-wrapper.sh" &&
  grep -Fq 'COMMAND=$1' "$SCRIPT_DIR/deploy-root-wrapper.sh" &&
  grep -Fq 'if [[ $# -gt 1 ]]' "$SCRIPT_DIR/deploy-root-wrapper.sh" &&
  grep -Fq '"$COMMAND" != "$SSH_ORIGINAL_COMMAND"' "$SCRIPT_DIR/deploy-root-wrapper.sh"; then
  ok 'root wrapper validates SSH_ORIGINAL_COMMAND and accepts the legacy entrypoint argument during cutover'
else
  not_ok 'root wrapper validates SSH_ORIGINAL_COMMAND and accepts the legacy entrypoint argument during cutover'
fi
# shellcheck disable=SC2016 # Match literal source text without expanding it.
if grep -Fq 'demo_deploy_command_valid "$COMMAND"' "$SCRIPT_DIR/deploy-root-wrapper.sh"; then
  ok 'root wrapper revalidates the command'
else
  not_ok 'root wrapper revalidates the command'
fi
# shellcheck disable=SC2016 # Match literal source text without expanding it.
if grep -Fq 'cmp -s "$SSH_BASE_EFFECTIVE" "$TMP_DIR/sshd-main.after"' \
  "$SCRIPT_DIR/install-deploy-entry.sh"; then
  ok 'installer verifies sshd -T for port 22 is unchanged'
else
  not_ok 'installer verifies sshd -T for port 22 is unchanged'
fi

FORCED_CHECKOUT_FUNCTION="$TMP_DIR/forced-checkout-function.sh"
{
  printf '%s\n' 'REPO=/opt/teagram-demo' "SHA=$SHA"
  sed -n '/^restore_checkout_after_deploy() {$/,/^}/p' "$REPO_ROOT/deploy/teagram-demo/forced-command.sh"
} > "$FORCED_CHECKOUT_FUNCTION"
cat > "$TMP_DIR/forced-checkout-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$FORCED_CHECKOUT_FUNCTION"
GIT_LOG=$TMP_DIR/forced-git.log
git() { printf '%s\n' "$*" >> "$GIT_LOG"; }
: > "$GIT_LOG"
restore_checkout_after_deploy 75 previous-revision 2> "$TMP_DIR/post-cutover.err"
[[ ! -s "$GIT_LOG" ]]
grep -Fq 'checkout-preserving status' "$TMP_DIR/post-cutover.err"
restore_checkout_after_deploy 76 previous-revision 2> "$TMP_DIR/unrecognized-status.err"
grep -Fqx -- '-C /opt/teagram-demo reset --hard previous-revision' "$GIT_LOG"
restore_checkout_after_deploy 1 previous-revision
grep -Fqx -- '-C /opt/teagram-demo reset --hard previous-revision' "$GIT_LOG"
BASH
if env FORCED_CHECKOUT_FUNCTION="$FORCED_CHECKOUT_FUNCTION" TMP_DIR="$TMP_DIR" \
  bash "$TMP_DIR/forced-checkout-regression.sh"; then
  ok 'status 75 preserves the checkout while unrecognized failures restore it'
else
  not_ok 'status 75 preserves the checkout while unrecognized failures restore it'
fi

ALPINE_FUNCTIONS="$TMP_DIR/alpine-functions.sh"
{
  printf '%s\n' 'REPO=/opt/teagram-demo' 'DEPLOY_USER=root' \
    'ROOT_WRAPPER=/usr/local/sbin/teagram-demo-deploy' \
    'SSH_CONFIG=/etc/ssh/teagram-demo-deploy_sshd_config' \
    'SERVICE_FILE=/etc/init.d/teagram-demo-deploy-sshd' \
    'SERVICE_NAME=teagram-demo-deploy-sshd' \
    'ADDRESS=100.117.107.78' 'PORT=2223' \
    'AUTHORIZED_KEYS_DIR=/etc/ssh/authorized_keys' \
    'AUTHORIZED_KEYS=/etc/ssh/authorized_keys/teagram-demo-deploy-root' \
    'LEGACY_DEPLOY_USER=teagram-deploy' \
    'LEGACY_AUTHORIZED_KEYS=/etc/ssh/authorized_keys/teagram-deploy' \
    'LEGACY_ENTRY_PATH=/usr/local/libexec/teagram-demo-deploy-entry' \
    'LEGACY_SUDOERS_FILE=/etc/sudoers.d/teagram-deploy' \
    'RUNTIME_DIR=/var/lib/teagram-demo/lima/runtime'
  sed -n '/^fail() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^cleanup() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^require_root_owned() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^install_file() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^install_key_file() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^validate_deploy_key_file() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^snapshot_file() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^restore_file() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^dedicated_listener_ready() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^rollback_deploy_entry() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^stage_deploy_entry() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^activate_deploy_entry() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^directory_hash() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^reject_unmanaged_sudoers_rule() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^verify_checkout_ownership() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^migrate_legacy_runtime_path() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^migrate_legacy_runtime_paths() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^verify_legacy_deploy_access() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^remove_legacy_deploy_access() {$/,/^}/p' "$SCRIPT_DIR/install-deploy-entry.sh"
  sed -n '/^prepare_runtime_dirs() {$/,/^}/p' "$SCRIPT_DIR/prepare-blobs.sh"
} > "$ALPINE_FUNCTIONS"
cat > "$TMP_DIR/alpine-deploy-entry-regression.sh" <<'BASH'
set -Eeuo pipefail
source /tmp/alpine-functions.sh
TMP_DIR=$(mktemp -d /tmp/lima-installer-tests.XXXXXXXX)
chmod 0755 /

mkdir -p "$REPO/.git" "$REPO/deploy/teagram-demo"
printf 'root-owned checkout fixture\n' > "$REPO/deploy/teagram-demo/fixture"
chown -R root:root "$REPO"
chmod 0755 "$REPO" "$REPO/.git" "$REPO/deploy" "$REPO/deploy/teagram-demo"
chmod 0644 "$REPO/deploy/teagram-demo/fixture"

prepare_runtime_dirs
[[ "$RUNTIME_DIR" != "$REPO" && "$RUNTIME_DIR" != "$REPO/"* ]]
verify_checkout_ownership
legacy_state="$REPO/.state/teagram-demo"
legacy_tmp="$legacy_state/tmp"
mkdir -p "$legacy_tmp/turnstile-egress" "$legacy_tmp/edge"
chmod 0755 "$REPO/.state" "$legacy_state" "$legacy_tmp"
printf 'legacy-turnstile\n' > "$legacy_tmp/turnstile-egress/migration-marker"
printf 'legacy-edge-tmp\n' > "$legacy_tmp/edge/migration-marker"
chown 584792:584792 "$legacy_tmp/turnstile-egress" "$legacy_tmp/turnstile-egress/migration-marker"
chown 99:99 "$legacy_tmp/edge"
chmod 1777 "$legacy_tmp/turnstile-egress" "$legacy_tmp/edge"
if verify_checkout_ownership 2>/dev/null; then
  printf 'legacy container-owned runtime paths were accepted inside the checkout\n' >&2
  exit 1
fi
migrate_legacy_runtime_paths
[[ ! -e "$legacy_tmp/turnstile-egress" && ! -e "$legacy_tmp/edge" ]]
grep -Fqx 'legacy-turnstile' "$RUNTIME_DIR/tmp/turnstile-egress/migration-marker"
grep -Fqx 'legacy-edge-tmp' "$RUNTIME_DIR/tmp/edge/migration-marker"
[[ $(stat -c '%u:%g:%a' "$RUNTIME_DIR/tmp/turnstile-egress") == '584792:584792:1777' &&
  $(stat -c '%u:%g:%a' "$RUNTIME_DIR/tmp/edge") == '0:0:1777' ]]
verify_checkout_ownership
migrate_legacy_runtime_paths
verify_checkout_ownership
touch "$RUNTIME_DIR/tmp/edge/proxy-temp" "$RUNTIME_DIR/tmp/turnstile-egress/proxy-temp"
chown 99:99 "$RUNTIME_DIR/tmp/edge/proxy-temp"
chown 584792:584792 "$RUNTIME_DIR/tmp/turnstile-egress/proxy-temp"
verify_checkout_ownership

install -d -o root -g root -m 0755 /etc/ssh/authorized_keys /etc/sudoers.d \
  /usr/local/libexec /usr/local/sbin /var/empty
adduser -S -D -H -h /var/empty -s /bin/sh "$LEGACY_DEPLOY_USER"
printf '%s\n' 'teagram-deploy ALL=(root) NOPASSWD: /usr/local/sbin/teagram-demo-deploy' \
  > "$LEGACY_SUDOERS_FILE"
chmod 0440 "$LEGACY_SUDOERS_FILE"
printf 'legacy authorized key\n' > "$LEGACY_AUTHORIZED_KEYS"
chmod 0644 "$LEGACY_AUTHORIZED_KEYS"
printf '#!/bin/sh\nexit 1\n' > "$LEGACY_ENTRY_PATH"
chmod 0755 "$LEGACY_ENTRY_PATH"

cp /etc/passwd /tmp/legacy-passwd.valid
set_legacy_passwd_field() {
  local field=$1 value=$2
  awk -F: -v OFS=: -v name="$LEGACY_DEPLOY_USER" -v field="$field" -v value="$value" \
    '$1 == name { $field = value; changed = 1 } { print } END { if (!changed) exit 1 }' \
    /etc/passwd > /tmp/legacy-passwd.next
  cat /tmp/legacy-passwd.next > /etc/passwd
}
restore_legacy_passwd() { cat /tmp/legacy-passwd.valid > /etc/passwd; }

assert_legacy_files_survive() {
  [[ -f "$LEGACY_SUDOERS_FILE" && -f "$LEGACY_AUTHORIZED_KEYS" && -f "$LEGACY_ENTRY_PATH" ]]
  grep -Fqx 'teagram-deploy ALL=(root) NOPASSWD: /usr/local/sbin/teagram-demo-deploy' \
    "$LEGACY_SUDOERS_FILE"
  grep -Fqx 'legacy authorized key' "$LEGACY_AUTHORIZED_KEYS"
  grep -Fqx '#!/bin/sh' "$LEGACY_ENTRY_PATH"
  awk -F: -v name="$LEGACY_DEPLOY_USER" '$1 == name { found = 1 } END { exit !found }' /etc/passwd
}

expect_legacy_refusal() {
  local label=$1 expected=$2
  shift 2
  if ( "$@" ) > /tmp/legacy-refusal.out 2>&1; then
    printf 'legacy access cleanup accepted invalid %s\n' "$label" >&2
    exit 1
  fi
  grep -Fq "$expected" /tmp/legacy-refusal.out || {
    cat /tmp/legacy-refusal.out >&2
    printf 'legacy access cleanup rejected %s for the wrong reason\n' "$label" >&2
    exit 1
  }
  assert_legacy_files_survive
  printf 'ok - legacy access cleanup refuses %s and preserves legacy files\n' "$label"
}

set_legacy_passwd_field 3 0
expect_legacy_refusal 'uid 0' 'legacy deploy account has unexpected identity settings' \
  remove_legacy_deploy_access
restore_legacy_passwd
set_legacy_passwd_field 6 /root
expect_legacy_refusal 'unexpected home' 'legacy deploy account has unexpected identity settings' \
  remove_legacy_deploy_access
restore_legacy_passwd
set_legacy_passwd_field 7 /bin/false
expect_legacy_refusal 'unexpected shell' 'legacy deploy account has unexpected identity settings' \
  remove_legacy_deploy_access
restore_legacy_passwd

reject_with_privileged_group() {
  local fixture_group=$1
  id() {
    if [[ "${1:-}" == -nG && "${2:-}" == "$LEGACY_DEPLOY_USER" ]]; then
      printf '%s %s\n' "$LEGACY_DEPLOY_USER" "$fixture_group"
    else
      command id "$@"
    fi
  }
  remove_legacy_deploy_access
}
for group in docker wheel sudo; do
  expect_legacy_refusal "$group membership" \
    "legacy deploy account unexpectedly belongs to $group" \
    reject_with_privileged_group "$group"
done

printf '%s\n' 'teagram-deploy ALL=(root) NOPASSWD: /bin/sh' > /etc/sudoers
expect_legacy_refusal 'an unmanaged /etc/sudoers grant' \
  'an unmanaged sudoers rule still grants access to the legacy deploy account' \
  remove_legacy_deploy_access
rm -f /etc/sudoers
printf '%s\n' 'teagram-deploy ALL=(root) NOPASSWD: /bin/sh' > /etc/sudoers.d/unmanaged
chmod 0440 /etc/sudoers.d/unmanaged
expect_legacy_refusal 'an unmanaged sudoers.d grant' \
  'an unmanaged sudoers file still grants access to the legacy deploy account: /etc/sudoers.d/unmanaged' \
  remove_legacy_deploy_access
rm -f /etc/sudoers.d/unmanaged

printf '%s\n' '# force grep to report a read error' > /etc/sudoers.d/grep-read-error
chmod 0440 /etc/sudoers.d/grep-read-error
reject_with_sudoers_read_error() {
  grep() {
    local argument
    for argument in "$@"; do
      [[ "$argument" != /etc/sudoers.d/grep-read-error ]] || return 2
    done
    command grep "$@"
  }
  remove_legacy_deploy_access
}
expect_legacy_refusal 'a sudoers read error' \
  'could not inspect sudoers file: /etc/sudoers.d/grep-read-error' \
  reject_with_sudoers_read_error
rm -f /etc/sudoers.d/grep-read-error

reject_with_sudoers_scan_error() {
  find() {
    if [[ ${1:-} == /etc/sudoers.d ]]; then
      return 2
    fi
    command find "$@"
  }
  remove_legacy_deploy_access
}
expect_legacy_refusal 'a sudoers directory scan failure' \
  'could not enumerate sudoers files' \
  reject_with_sudoers_scan_error

remove_legacy_deploy_access
if id "$LEGACY_DEPLOY_USER" >/dev/null 2>&1; then
  printf 'legacy deploy account survived cleanup\n' >&2
  exit 1
fi
[[ ! -e "$LEGACY_SUDOERS_FILE" && ! -e "$LEGACY_AUTHORIZED_KEYS" && ! -e "$LEGACY_ENTRY_PATH" ]]

mkdir -p "$REPO/.git" "$REPO/deploy/teagram-demo/lima"
cp /tmp/deploy-root-wrapper.sh "$REPO/deploy/teagram-demo/lima/deploy-root-wrapper.sh"
cp /tmp/command-contract.sh "$REPO/deploy/teagram-demo/lima/command-contract.sh"
cat > "$REPO/deploy/teagram-demo/forced-command.sh" <<'COMMAND'
#!/bin/bash
set -Eeuo pipefail
printf 'executed:%s target:%s\n' "$SSH_ORIGINAL_COMMAND" "$DEMO_DEPLOY_TARGET"
COMMAND
chmod 0755 "$REPO/deploy/teagram-demo/forced-command.sh" \
  "$REPO/deploy/teagram-demo/lima/deploy-root-wrapper.sh" \
  "$REPO/deploy/teagram-demo/lima/command-contract.sh"
install -m 0755 "$REPO/deploy/teagram-demo/lima/deploy-root-wrapper.sh" \
  /usr/local/sbin/teagram-demo-deploy
ssh-keygen -q -t ed25519 -N '' -f /tmp/fixture-key
ssh-keygen -q -t ed25519 -N '' -f /tmp/other-key
KEY_LINE="restrict,command=\"$ROOT_WRAPPER\" $(cat /tmp/fixture-key.pub)"
SECOND_KEY_LINE="restrict,command=\"$ROOT_WRAPPER\" $(cat /tmp/other-key.pub)"
INSTALL_SOURCE=/tmp/lima-installer-source
mkdir -m 0700 "$INSTALL_SOURCE"
cp /tmp/lima-sshd_config "$INSTALL_SOURCE/sshd_config"
cp /tmp/deploy-sshd-initd "$INSTALL_SOURCE/teagram-demo-deploy-sshd.initd"
cp /tmp/deploy-root-wrapper.sh "$INSTALL_SOURCE/deploy-root-wrapper.sh"
cat > /tmp/installer-sshd-ok <<'SH'
#!/bin/sh
if [ "$1" = -t ]; then exit 0; fi
if [ "$1" = -T ]; then
  printf '%s\n' \
    'port 2223' 'addressfamily inet' 'listenaddress 100.117.107.78:2223' \
    'allowusers root' 'authorizedkeysfile /etc/ssh/authorized_keys/teagram-demo-deploy-root' \
    'authenticationmethods publickey' 'passwordauthentication no' \
    'kbdinteractiveauthentication no' 'permitrootlogin forced-commands-only' \
    'disableforwarding yes' 'permittty no' 'permittunnel no' \
    'permituserenvironment no' 'permituserrc no' \
    'forcecommand /usr/local/sbin/teagram-demo-deploy'
  exit 0
fi
exit 2
SH
cat > /tmp/installer-sshd-fail <<'SH'
#!/bin/sh
if [ "$1" = -t ]; then exit 1; fi
exec /tmp/installer-sshd-ok "$@"
SH
chmod 0755 /tmp/installer-sshd-ok /tmp/installer-sshd-fail

stage_failure_root=/tmp/lima-stage-failure
mkdir -p "$stage_failure_root/live"
printf 'old ssh config\n' > "$stage_failure_root/live/sshd_config"
printf 'old service\n' > "$stage_failure_root/live/service"
printf 'old wrapper\n' > "$stage_failure_root/live/wrapper"
if (
  TMP_DIR="$stage_failure_root/tmp"
  mkdir -m 0700 "$TMP_DIR"
  SCRIPT_DIR=$INSTALL_SOURCE
  SSH_CONFIG="$stage_failure_root/live/sshd_config"
  SERVICE_FILE="$stage_failure_root/live/service"
  ROOT_WRAPPER="$stage_failure_root/live/wrapper"
  AUTHORIZED_KEYS_DIR="$stage_failure_root/live/authorized_keys"
  AUTHORIZED_KEYS="$AUTHORIZED_KEYS_DIR/root"
  KEY_LINE=$KEY_LINE
  SSHD_BIN=/tmp/installer-sshd-fail
  stage_deploy_entry
) > /tmp/stage-config-refusal.out 2>&1; then
  printf 'installer accepted an invalid staged sshd config\n' >&2
  exit 1
fi
grep -Fq 'dedicated deploy sshd config failed validation' /tmp/stage-config-refusal.out
grep -Fqx 'old ssh config' "$stage_failure_root/live/sshd_config"
grep -Fqx 'old service' "$stage_failure_root/live/service"
grep -Fqx 'old wrapper' "$stage_failure_root/live/wrapper"
[[ ! -e "$stage_failure_root/live/authorized_keys/root" ]]
printf 'ok - invalid staged sshd config leaves live files and listener credentials untouched\n'

stage_key_root=/tmp/lima-stage-key-failure
mkdir -p "$stage_key_root/live/authorized_keys"
chmod 0755 "$stage_key_root/live/authorized_keys"
printf 'old ssh config\n' > "$stage_key_root/live/sshd_config"
printf 'old service\n' > "$stage_key_root/live/service"
printf 'old wrapper\n' > "$stage_key_root/live/wrapper"
printf '%s\n' "$SECOND_KEY_LINE" > "$stage_key_root/live/authorized_keys/root"
chmod 0600 "$stage_key_root/live/authorized_keys/root"
if (
  TMP_DIR="$stage_key_root/tmp"
  mkdir -m 0700 "$TMP_DIR"
  SCRIPT_DIR=$INSTALL_SOURCE
  SSH_CONFIG="$stage_key_root/live/sshd_config"
  SERVICE_FILE="$stage_key_root/live/service"
  ROOT_WRAPPER="$stage_key_root/live/wrapper"
  AUTHORIZED_KEYS_DIR="$stage_key_root/live/authorized_keys"
  AUTHORIZED_KEYS="$AUTHORIZED_KEYS_DIR/root"
  KEY_LINE=$KEY_LINE
  SSHD_BIN=/tmp/installer-sshd-ok
  stage_deploy_entry
) > /tmp/stage-key-refusal.out 2>&1; then
  printf 'installer accepted a mismatched staged deploy key\n' >&2
  exit 1
fi
grep -Fq 'deploy authorized keys file differs from the requested deploy key' /tmp/stage-key-refusal.out || {
  cat /tmp/stage-key-refusal.out >&2
  exit 1
}
grep -Fqx 'old ssh config' "$stage_key_root/live/sshd_config"
grep -Fqx 'old service' "$stage_key_root/live/service"
grep -Fqx 'old wrapper' "$stage_key_root/live/wrapper"
[[ "$(<"$stage_key_root/live/authorized_keys/root")" == "$SECOND_KEY_LINE" ]]
printf 'ok - mismatched staged deploy key leaves the live wrapper and listener files untouched\n'

activation_root=/tmp/lima-activation-failure
mkdir -p "$activation_root/live" "$activation_root/state" /etc/runlevels/default
printf 'old ssh config\n' > "$activation_root/live/sshd_config"
printf 'old service\n' > "$activation_root/live/service"
printf 'old wrapper\n' > "$activation_root/live/wrapper"
chmod 0600 "$activation_root/live/sshd_config"
chmod 0755 "$activation_root/live/service" "$activation_root/live/wrapper"
touch "$activation_root/state/active" "$activation_root/state/fail-restart"
rc-service() {
  local service=$1 action=$2
  [[ "$service" == "$SERVICE_NAME" ]] || return 2
  printf '%s\n' "$action" >> "$SERVICE_STATE_DIR/actions"
  case "$action" in
    status) [[ -f "$SERVICE_STATE_DIR/active" ]] ;;
    stop) rm -f "$SERVICE_STATE_DIR/active" ;;
    start) touch "$SERVICE_STATE_DIR/active" ;;
    restart)
      if [[ -f "$SERVICE_STATE_DIR/fail-restart" ]]; then
        rm -f "$SERVICE_STATE_DIR/fail-restart" "$SERVICE_STATE_DIR/active"
        return 1
      fi
      touch "$SERVICE_STATE_DIR/active"
      ;;
    *) return 2 ;;
  esac
}
netstat() {
  [[ "$1" == -ltn ]] || return 2
  printf 'active=%s address=%s port=%s\n' "$([[ -f "$SERVICE_STATE_DIR/active" ]] && printf yes || printf no)" \
    "$ADDRESS" "$PORT" >> "$SERVICE_STATE_DIR/netstat.log"
  if [[ -f "$SERVICE_STATE_DIR/active" ]]; then
    printf 'tcp 0 0 %s:%s 0.0.0.0:*\n' "$ADDRESS" "$PORT"
  fi
}
rc-update() {
  local action=$1 service=$2
  [[ "$service" == "$SERVICE_NAME" ]] || return 2
  if [[ "$action" == add ]]; then
    touch "/etc/runlevels/default/$service"
  elif [[ "$action" == del ]]; then
    rm -f "/etc/runlevels/default/$service"
  else
    return 2
  fi
}
if (
  TMP_DIR="$activation_root/tmp"
  mkdir -m 0700 "$TMP_DIR"
  SCRIPT_DIR=$INSTALL_SOURCE
  SSH_CONFIG="$activation_root/live/sshd_config"
  SERVICE_FILE="$activation_root/live/service"
  ROOT_WRAPPER="$activation_root/live/wrapper"
  AUTHORIZED_KEYS_DIR="$activation_root/live/authorized_keys"
  AUTHORIZED_KEYS="$AUTHORIZED_KEYS_DIR/root"
  SERVICE_NAME=teagram-activation-fixture
  SERVICE_STATE_DIR="$activation_root/state"
  KEY_LINE=$KEY_LINE
  SSHD_BIN=/tmp/installer-sshd-ok
  ACTIVATION_STARTED=0
  ACTIVATION_COMPLETE=0
  SERVICE_WAS_ACTIVE=0
  SERVICE_WAS_ENABLED=0
  trap cleanup EXIT
  stage_deploy_entry
  activate_deploy_entry
) > /tmp/activation-rollback.out 2>&1; then
  printf 'installer activation unexpectedly succeeded despite a failed listener restart\n' >&2
  exit 1
fi
grep -Fqx 'old ssh config' "$activation_root/live/sshd_config"
grep -Fqx 'old service' "$activation_root/live/service"
grep -Fqx 'old wrapper' "$activation_root/live/wrapper"
[[ ! -e "$activation_root/live/authorized_keys/root" ]]
[[ -f "$activation_root/state/active" ]]
[[ ! -e /etc/runlevels/default/teagram-activation-fixture ]]
if grep -Fq 'rollback of previous files or listener failed' /tmp/activation-rollback.out; then
  cat /tmp/activation-rollback.out "$activation_root/state/actions" "$activation_root/state/netstat.log" >&2
  exit 1
fi
grep -Fqx 'start' "$activation_root/state/actions" || {
  cat /tmp/activation-rollback.out "$activation_root/state/actions" >&2
  exit 1
}
printf 'ok - failed listener activation restores prior files, credentials, runlevel state, and listener\n'

install_key_file "$KEY_LINE"
install_key_file "$KEY_LINE"
[[ $(stat -c '%u:%a' "$AUTHORIZED_KEYS") == '0:600' ]]
if (install_key_file "$SECOND_KEY_LINE") > /tmp/key-rotation-refusal.out 2>&1; then
  printf 'installer accepted a different key over the existing deploy key\n' >&2
  exit 1
fi
grep -Fq 'deploy authorized keys file differs from the requested deploy key' \
  /tmp/key-rotation-refusal.out
[[ "$(<"$AUTHORIZED_KEYS")" == "$KEY_LINE" ]]
printf 'ok - installer refuses a different deploy key without changing the installed key\n'
ssh-keygen -A >/dev/null
sed -e 's#^ListenAddress .*#ListenAddress 127.0.0.1:2223#' \
  -e 's#^PidFile .*#PidFile /tmp/sshd.pid#' \
  /tmp/lima-sshd_config > /tmp/sshd_config
/usr/sbin/sshd -t -f /tmp/sshd_config
/usr/sbin/sshd -T -f /tmp/sshd_config > /tmp/sshd-effective
grep -Fqx 'allowusers root' /tmp/sshd-effective
grep -Fqx 'permitrootlogin forced-commands-only' /tmp/sshd-effective
grep -Fqx 'authorizedkeysfile /etc/ssh/authorized_keys/teagram-demo-deploy-root' /tmp/sshd-effective
grep -Fqx 'forcecommand /usr/local/sbin/teagram-demo-deploy' /tmp/sshd-effective
/usr/sbin/sshd -E /tmp/sshd.log -f /tmp/sshd_config
SHA=$(printf 'a%.0s' {1..40})
DIGEST=$(printf 'c%.0s' {1..64})
VALID_COMMAND="$SHA sha256:$DIGEST"
output=
for _ in {1..10}; do
  if output=$(ssh -F /dev/null -p 2223 -i /tmp/fixture-key -o IdentitiesOnly=yes \
    -o BatchMode=yes -o PreferredAuthentications=publickey \
    -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
    root@127.0.0.1 "$VALID_COMMAND" 2>/tmp/ssh.err); then
    break
  fi
  sleep 1
done
if [[ "$output" != "executed:$VALID_COMMAND target:lima" ]]; then
  cat /tmp/ssh.err /tmp/sshd.log >&2
fi
[[ "$output" == "executed:$VALID_COMMAND target:lima" ]]
legacy_output=$(env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
  "$ROOT_WRAPPER" "$VALID_COMMAND")
[[ "$legacy_output" == "executed:$VALID_COMMAND target:lima" ]]
if SSH_ORIGINAL_COMMAND='bash -c id' "$ROOT_WRAPPER" "$VALID_COMMAND" \
  >/tmp/ssh-wrapper-mismatch.out 2>&1; then
  printf 'root wrapper accepted a mismatched legacy command argument\n' >&2
  exit 1
fi
grep -Fq 'legacy deploy command does not match SSH_ORIGINAL_COMMAND' /tmp/ssh-wrapper-mismatch.out
if ssh -F /dev/null -p 2223 -i /tmp/fixture-key -o IdentitiesOnly=yes \
  -o BatchMode=yes -o PreferredAuthentications=publickey \
  -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
  root@127.0.0.1 'bash -c id' >/tmp/ssh-invalid.out 2>/tmp/ssh-invalid.err; then
  printf 'SSH accepted a command outside the reviewed contract\n' >&2
  exit 1
fi
grep -Fq 'lima deploy command is not in the reviewed command contract' /tmp/ssh-invalid.err
if ssh -F /dev/null -p 2223 -i /tmp/other-key -o IdentitiesOnly=yes \
  -o BatchMode=yes -o PreferredAuthentications=publickey \
  -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
  root@127.0.0.1 "$VALID_COMMAND" >/tmp/ssh-other-key.out 2>/tmp/ssh-other-key.err; then
  printf 'SSH accepted a key outside the deploy authorized-keys file\n' >&2
  exit 1
fi
[[ ! -s /tmp/ssh-other-key.out ]]
BASH

ALPINE_CONTAINER="teagram-lima-deploy-$RANDOM-$$"
alpine_test_status=0
alpine_test_stage=container
if ! docker run -d --name "$ALPINE_CONTAINER" alpine:3.22 sh -c 'sleep 300' >/dev/null; then
  alpine_test_status=1
else
  alpine_test_stage=package-install
  if ! docker exec "$ALPINE_CONTAINER" sh -c 'apk add --no-cache bash openssh' >/dev/null; then
    alpine_test_status=1
  else
    alpine_test_stage=copy-scripts
    if ! docker cp "$ALPINE_FUNCTIONS" "$ALPINE_CONTAINER:/tmp/alpine-functions.sh" ||
      ! docker cp "$SCRIPT_DIR/sshd_config" "$ALPINE_CONTAINER:/tmp/lima-sshd_config" ||
      ! docker cp "$SCRIPT_DIR/deploy-root-wrapper.sh" "$ALPINE_CONTAINER:/tmp/deploy-root-wrapper.sh" ||
      ! docker cp "$SCRIPT_DIR/teagram-demo-deploy-sshd.initd" "$ALPINE_CONTAINER:/tmp/deploy-sshd-initd" ||
      ! docker cp "$SCRIPT_DIR/command-contract.sh" "$ALPINE_CONTAINER:/tmp/command-contract.sh" ||
      ! docker cp "$TMP_DIR/alpine-deploy-entry-regression.sh" "$ALPINE_CONTAINER:/tmp/alpine-deploy-entry-regression.sh"; then
      alpine_test_status=1
    else
      alpine_test_stage=run-regression
      if ! docker exec "$ALPINE_CONTAINER" bash /tmp/alpine-deploy-entry-regression.sh \
        > "$TMP_DIR/alpine-deploy-entry.out" 2> "$TMP_DIR/alpine-deploy-entry.err"; then
        alpine_test_status=1
      fi
    fi
  fi
fi
if (( alpine_test_status == 0 )); then
  ok 'Alpine migration moves Stage 1 runtime paths, removes the legacy sudo account, and verifies root forced-command SSH'
else
  not_ok 'Alpine migration moves Stage 1 runtime paths, removes the legacy sudo account, and verifies root forced-command SSH'
  printf 'Alpine regression stage failed: %s\n' "$alpine_test_stage" >&2
  cat "$TMP_DIR/alpine-deploy-entry.out" "$TMP_DIR/alpine-deploy-entry.err" >&2 2>/dev/null || true
fi
docker rm -f "$ALPINE_CONTAINER" >/dev/null 2>&1 || true
ALPINE_CONTAINER=

# Exercise retention with a foreign repository and a shared image. Only
# unreferenced images owned exclusively by the demo repository may be removed.
# shellcheck source=deploy/teagram-demo/demo-common.sh
source "$REPO_ROOT/deploy/teagram-demo/demo-common.sh"
LEGACY_IMAGE_REF="$DEMO_LEGACY_IMAGE_REPOSITORY@sha256:$(printf 'a%.0s' {1..64})"
CURRENT_IMAGE_REF="$DEMO_IMAGE_REPOSITORY@sha256:$(printf 'b%.0s' {1..64})"
if demo_valid_image_ref "$CURRENT_IMAGE_REF" && ! demo_valid_image_ref "$LEGACY_IMAGE_REF" &&
  demo_valid_rollback_image_ref "$LEGACY_IMAGE_REF"; then
  ok 'legacy GHCR images remain valid rollback targets only'
else
  not_ok 'legacy GHCR images remain valid rollback targets only'
fi

cat > "$TMP_DIR/lima-first-cutover-regression.sh" <<'BASH'
set -Eeuo pipefail
DEMO_DEPLOY_TARGET=lima
source "$REPO_ROOT/deploy/teagram-demo/demo-common.sh"
source "$LIMA_PREVIOUS_IMAGE_REF_FUNCTION"
DEMO_ACTIVE_RELEASE_FILE="$TMP_DIR/active-release-missing"
RUNNING_IMAGE_ID=sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc
BOOTSTRAP_REF="$DEMO_IMAGE_REPOSITORY@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
LEGACY_REF="$DEMO_LEGACY_IMAGE_REPOSITORY@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
FOREIGN_REF=ghcr.io/other/demo@sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd
DOCKER_LOG="$TMP_DIR/lima-first-cutover-docker.log"
docker() {
  printf 'docker %s\n' "$*" >> "$DOCKER_LOG"
  case "$*" in
    *'RepoDigests'*"$RUNNING_IMAGE_ID") printf '%s\n' "$FOREIGN_REF" "$LEGACY_REF" ;;
    *'{{.Id}}'*"$LEGACY_REF") printf '%s\n' "$RUNNING_IMAGE_ID" ;;
    *) printf 'unexpected docker invocation: %s\n' "$*" >&2; return 2 ;;
  esac
}
resolved_ref=$(lima_resolve_previous_image_ref "$RUNNING_IMAGE_ID" "$BOOTSTRAP_REF")
[[ "$resolved_ref" == "$LEGACY_REF" && ! -e "$DEMO_ACTIVE_RELEASE_FILE" ]]
grep -Fqx "docker image inspect --format {{range .RepoDigests}}{{println .}}{{end}} $RUNNING_IMAGE_ID" "$DOCKER_LOG"
grep -Fqx "docker image inspect --format {{.Id}} $LEGACY_REF" "$DOCKER_LOG"
! grep -Fq "$BOOTSTRAP_REF" "$DOCKER_LOG"
BASH
if (
  export REPO_ROOT TMP_DIR LIMA_PREVIOUS_IMAGE_REF_FUNCTION
  bash "$TMP_DIR/lima-first-cutover-regression.sh"
); then
  ok 'first Lima cutover resolves its rollback ref from the running GHCR image'
else
  not_ok 'first Lima cutover resolves its rollback ref from the running GHCR image'
fi

# shellcheck source=deploy/teagram-demo/image-retention.sh
source "$REPO_ROOT/deploy/teagram-demo/image-retention.sh"
DEMO_STATE_DIR="$TMP_DIR/state"
DEMO_IMAGE_HISTORY_FILE="$DEMO_STATE_DIR/successful-images.json"
mkdir -m 0700 "$DEMO_STATE_DIR"
MOCK_BIN="$TMP_DIR/bin"
mkdir -m 0700 "$MOCK_BIN"
REAL_STAT=$(command -v stat)
export TEAGRAM_TEST_HISTORY_FILE="$DEMO_IMAGE_HISTORY_FILE"
export TEAGRAM_TEST_REAL_STAT="$REAL_STAT"
cat > "$MOCK_BIN/stat" <<'EOF'
#!/usr/bin/env bash
if [[ ${1:-} == -c && ${2:-} == '%u:%a' && ${3:-} == "$TEAGRAM_TEST_HISTORY_FILE" ]]; then
  printf '0:600\n'
  exit 0
fi
exec "$TEAGRAM_TEST_REAL_STAT" "$@"
EOF
chmod 0755 "$MOCK_BIN/stat"
cat > "$MOCK_BIN/docker" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
repo=registry.tailaa4918.ts.net/teagram-server/teagram-server-demo
legacy_repo=ghcr.io/teagramhq/teagram-server-demo
foreign=ghcr.io/other/stack
id1="sha256:$(printf '1%.0s' {1..64})"
id2="sha256:$(printf '2%.0s' {1..64})"
id3="sha256:$(printf '3%.0s' {1..64})"
id4="sha256:$(printf '4%.0s' {1..64})"
id5="sha256:$(printf '5%.0s' {1..64})"
id6="sha256:$(printf '6%.0s' {1..64})"
case "$*" in
  'image ls --digests --no-trunc --format {{.ID}} {{.Repository}}')
    printf '%s %s\n' "$id1" "$repo" "$id2" "$legacy_repo" "$id3" "$repo" \
      "$id4" "$repo" "$id5" "$repo" "$id5" "$foreign" "$id6" "$foreign"
    ;;
  'ps -a -q --no-trunc --filter ancestor='*) ;;
  'image inspect --format {{json .RepoDigests}} '*)
    image_id=${!#}
    if [[ $image_id == "$id2" ]]; then
      printf '["%s@sha256:%s"]\n' "$legacy_repo" "$(printf '2%.0s' {1..64})"
    elif [[ $image_id == "$id5" ]]; then
      printf '["%s@sha256:%s","%s@sha256:%s"]\n' "$repo" "$(printf '5%.0s' {1..64})" "$foreign" "$(printf '5%.0s' {1..64})"
    else
      printf '["%s@sha256:%s"]\n' "$repo" "${image_id#sha256:}"
    fi
    ;;
  'image inspect --format {{json .RepoTags}} '*) printf '[]\n' ;;
  'image rm '*)
    image_id=${!#}
    printf '%s\n' "$image_id" >> "$TEAGRAM_TEST_REMOVED_FILE"
    if [[ ${TEAGRAM_TEST_FAIL_RM:-} == "$image_id" ]]; then exit 1; fi
    ;;
  *) printf 'unexpected docker invocation: %s\n' "$*" >&2; exit 2 ;;
esac
EOF
chmod 0755 "$MOCK_BIN/docker"

ID1="sha256:$(printf '1%.0s' {1..64})"
ID2="sha256:$(printf '2%.0s' {1..64})"
ID3="sha256:$(printf '3%.0s' {1..64})"
ID4="sha256:$(printf '4%.0s' {1..64})"
ID5="sha256:$(printf '5%.0s' {1..64})"
printf '[{"revision":"%s","image_id":"%s","image_ref":"%s@sha256:%s"},{"revision":"%s","image_id":"%s","image_ref":"%s@sha256:%s"},{"revision":"%s","image_id":"%s","image_ref":"%s@sha256:%s"}]\n' \
  "$SHA" "$ID1" "$DEMO_IMAGE_REPOSITORY" "$(printf '1%.0s' {1..64})" \
  "$SHA2" "$ID2" "$DEMO_LEGACY_IMAGE_REPOSITORY" "$(printf '2%.0s' {1..64})" \
  "$SHA" "$ID3" "$DEMO_IMAGE_REPOSITORY" "$(printf '3%.0s' {1..64})" > "$DEMO_IMAGE_HISTORY_FILE"
chmod 0600 "$DEMO_IMAGE_HISTORY_FILE"
export PATH="$MOCK_BIN:$PATH"
export TEAGRAM_TEST_REMOVED_FILE="$TMP_DIR/removed"
: > "$TEAGRAM_TEST_REMOVED_FILE"
if demo_prune_images "$ID1" 2> "$TMP_DIR/retention-stderr"; then
  ok 'image retention completes when removals succeed'
else
  not_ok 'image retention completes when removals succeed'
fi
if [[ "$(<"$TEAGRAM_TEST_REMOVED_FILE")" == "$ID4" ]] &&
  grep -Fq "$ID5" "$TMP_DIR/retention-stderr" &&
  ! grep -Fq "sha256:$(printf '6%.0s' {1..64})" "$TEAGRAM_TEST_REMOVED_FILE"; then
  ok 'retention removes only excess demo images and protects shared/foreign images'
else
  not_ok 'retention removes only excess demo images and protects shared/foreign images'
fi

: > "$TEAGRAM_TEST_REMOVED_FILE"
if TEAGRAM_TEST_FAIL_RM="$ID4" demo_prune_images "$ID1" 2> "$TMP_DIR/removal-failure"; then
  not_ok 'failed image removal is returned as a failure'
else
  ok 'failed image removal is returned as a failure'
fi
if grep -Fq "could not remove demo image $ID4" "$TMP_DIR/removal-failure"; then
  ok 'failed image removal is reported with its ID'
else
  not_ok 'failed image removal is reported with its ID'
fi

ROTATION_FILE="$TMP_DIR/rotation.json"
cp -- "$DEMO_IMAGE_HISTORY_FILE" "$ROTATION_FILE"
chmod 0600 "$ROTATION_FILE"
DEMO_IMAGE_HISTORY_FILE="$ROTATION_FILE"
export TEAGRAM_TEST_HISTORY_FILE="$ROTATION_FILE"
demo_record_successful_image "$SHA2" "$ID4" \
  "$DEMO_IMAGE_REPOSITORY@sha256:$(printf '4%.0s' {1..64})" \
  "$SHA2" "$ID2" "$DEMO_LEGACY_IMAGE_REPOSITORY@sha256:$(printf '2%.0s' {1..64})"
if jq -e --arg current "$ID4" --arg previous "$ID2" --arg older "$ID1" \
  --arg legacy_ref "$DEMO_LEGACY_IMAGE_REPOSITORY@sha256:$(printf '2%.0s' {1..64})" \
  '[.[].image_id] == [$current, $previous, $older] and
    ([.[] | select(.image_id == $previous) | .image_ref] == [$legacy_ref])' \
  "$ROTATION_FILE" >/dev/null; then
  ok 'successful image history keeps the running release and two previous releases'
else
  not_ok 'successful image history keeps the running release and two previous releases'
fi

python3 - "$REPO_ROOT" <<'PY'
import pathlib
import sys

root = pathlib.Path(sys.argv[1])
compose = (root / "deploy/teagram-demo/lima/compose.yaml").read_text()
compose_header = compose.split("\nname:", 1)[0]
rollout = (root / "deploy/teagram-demo/lima/deploy-main.sh").read_text()
preflight = rollout.split("lima_preflight() {", 1)[1].split("\n}", 1)[0]
active_health = rollout.split("lima_check_active_health() {", 1)[1].split("\n}", 1)[0]
weekly_wipe = (root / "deploy/teagram-demo/wipe-weekly.sh").read_text()
lima_weekly_wipe = (root / "deploy/teagram-demo/lima/wipe-weekly.sh").read_text()
cleanup = rollout.split("lima_cleanup() {", 1)[1].split("\n}", 1)[0]
legacy_cleanup = (
    rollout.split("lima_cleanup_legacy_squid() {", 1)[1].split("\n}", 1)[0]
    if "lima_cleanup_legacy_squid() {" in rollout
    else ""
)
candidate_rollout = (
    rollout.split("lima_rollout_candidate() {", 1)[1].split("\n}", 1)[0]
    if "lima_rollout_candidate() {" in rollout
    else ""
)
egress_isolation_apply = (
    rollout.split("lima_apply_egress_isolation() {", 1)[1].split("\n}", 1)[0]
    if "lima_apply_egress_isolation() {" in rollout
    else ""
)
charlie = (root / "deploy/teagram-demo/deploy-main.sh").read_text()
charlie_cleanup = charlie.split("demo_cleanup() {", 1)[1].split("\n}", 1)[0]
forced = (root / "deploy/teagram-demo/forced-command.sh").read_text()
checks = {
    "lima Compose has no candidate server": "teagramd-next:" not in compose,
    "Lima Compose post-cutover start enables the tunnel profile": (
        "manual post-cutover start" in compose_header
        and "--profile tunnel up -d" in compose_header
    ),
    "lima rollout selects its deployment target": (
        rollout.index("DEMO_DEPLOY_TARGET=lima")
        < rollout.index('source "$SCRIPT_DIR/../demo-common.sh"')
    ),
    "lima preflight migrates existing env before check.sh": (
        'python3 "$SCRIPT_DIR/../update-fragment-link-host.py" "$ENV_FILE"' in preflight
        and preflight.index('python3 "$SCRIPT_DIR/../update-fragment-link-host.py" "$ENV_FILE"')
        < preflight.index('"$SCRIPT_DIR/check.sh" --image-ref "$1"')
        and "CANDIDATE_IMAGE_REF=\"$DEMO_IMAGE_REPOSITORY@$IMAGE_DIGEST\"" in rollout
        and 'lima_preflight "$CANDIDATE_IMAGE_REF"' in rollout
    ),
    "first cutover preflight leaves the GHCR bootstrap unchanged until release commit": (
        "check.sh" in preflight
        and "--image-ref \"$1\"" in preflight
        and "lima_persist_previous_release" in candidate_rollout
        and candidate_rollout.index("lima_persist_previous_release")
        < candidate_rollout.index('CANDIDATE_IMAGE_REF=$(demo_pull_image_by_sha')
        and 'demo_write_active_release teagramd "$PREV_IMAGE_REF"' in rollout
    ),
    "maintenance window stops before migration and start": (
        candidate_rollout.index('lima_compose "$PREV_IMAGE_REF" stop teagramd')
        < candidate_rollout.index('lima_compose "$CANDIDATE_IMAGE_REF" run --rm -T --no-deps migrate')
        < candidate_rollout.index('lima_compose "$CANDIDATE_IMAGE_REF" up -d --no-deps --force-recreate')
    ),
    "verified database backup precedes the candidate rollout": (
        rollout.index("lima_backup_database\n") < rollout.index("lima_rollout_candidate\n")
    ),
    "active Lima server preflight uses the bounded edge health probe": (
        "lima_wait_health 5" in active_health
        and "lima_check_active_health\n" in rollout
        and "State.Health.Status" not in active_health
    ),
    "first Lima cutover resolves rollback ref from the running image before checking the pinned ref": (
        "PREV_IMAGE_REF=$(lima_resolve_previous_image_ref \"$PREV_IMAGE_ID\" \"$PREV_IMAGE_REF\")" in rollout
        and rollout.index('PREV_IMAGE_ID=$(docker inspect --format \'{{.Image}}\' "$ACTIVE_SERVER_ID")')
        < rollout.index('lima_resolve_previous_image_ref "$PREV_IMAGE_ID" "$PREV_IMAGE_REF"')
        < rollout.index('docker image inspect --format \'{{.Id}}\' "$PREV_IMAGE_REF"')
    ),
    "weekly wipe selects and validates the Lima single-server stack": (
        'source "$SCRIPT_DIR/deploy-target.sh"' in weekly_wipe
        and "demo_select_deploy_target" in weekly_wipe
        and "demo_lima_wipe_render_config \"$TARGET_RENDER\"" in weekly_wipe
        and 'BLOB_PATH=$(demo_lima_wipe_blob_source "$TARGET_RENDER")' in weekly_wipe
        and 'check-blob-mount.py" "$BLOB_PATH"' in weekly_wipe
        and '["cloudflared", "edge", "migrate", "postgres", "teagramd"]' in lima_weekly_wipe
        and '.source == "/srv/teagram-demo-blobs/data"' in lima_weekly_wipe
        and '.services["teagramd-next"] == null' in lima_weekly_wipe
        and ".services.haproxy == null" in lima_weekly_wipe
    ),
    "weekly wipe reseeds and restores Lima through teagramd:2443": (
        "ACTIVE_ENDPOINT=teagramd:2443" in weekly_wipe
        and 'demo_seed_compose up -d --force-recreate --wait --wait-timeout 120 "$ACTIVE_SERVER"' in weekly_wipe
        and 'demo_lima_wipe_prepare_seed_override' in weekly_wipe
        and 'demo_lima_wipe_restore_server' in weekly_wipe
        and 'image_ref=$(demo_compose_image_ref)' in lima_weekly_wipe
        and 'image: $image_ref' in lima_weekly_wipe
        and 'source: $DEMO_SEED_PASSWORD_FILE' in lima_weekly_wipe
        and 'networks: [backend]' in lima_weekly_wipe
        and 'if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then' in weekly_wipe
        and 'python3 "$SCRIPT_DIR/smoke.py" --lima-compose-config "$TARGET_RENDER" "$CLIENT_CONFIG"' in weekly_wipe
        and 'defaultEndpointHost      = "teagramd"' in
        (root / "cmd/demo-seed/main.go").read_text()
    ),
    "Lima weekly-wipe contract test is included in the CI deploy workflow": (
        '"$SCRIPT_DIR/lima/test-deploy-contract.sh"' in
        (root / "deploy/teagram-demo/test-demo-compose.sh").read_text()
    ),
    "lima deploy uses the guarded isolation and legacy Squid cleanup mode": (
        '"$SCRIPT_DIR/install-egress-isolation.sh" cleanup-legacy-squid' in legacy_cleanup
    ),
    "lima candidate applies and verifies isolation before stopping the old server": (
        '"$SCRIPT_DIR/install-egress-isolation.sh" apply-rules' in egress_isolation_apply
        and '"$SCRIPT_DIR/install-egress-isolation.sh" check' in egress_isolation_apply
        and egress_isolation_apply.index('"$SCRIPT_DIR/install-egress-isolation.sh" apply-rules')
        < egress_isolation_apply.index('"$SCRIPT_DIR/install-egress-isolation.sh" check')
        and candidate_rollout.index("lima_apply_egress_isolation")
        < candidate_rollout.index("OLD_SERVER_STOPPED=1")
        < candidate_rollout.index('lima_compose "$PREV_IMAGE_REF" stop teagramd')
    ),
    "lima deploy reapplies isolation and removes legacy Squid after candidate health before commit": (
        candidate_rollout.index("lima_wait_health 60")
        < candidate_rollout.index("lima_cleanup_legacy_squid")
        < candidate_rollout.index("demo_write_active_release teagramd")
        if candidate_rollout
        else False
    ),
    "new release health is checked through loopback /healthz": 'HEALTH_URL=http://127.0.0.1:8080/healthz' in rollout
    and 'lima_wait_health 60 || demo_fail' in rollout,
    "each candidate health probe is bounded by the remaining deadline": 'timeout "$remaining" wget -q -O /dev/null -T "$remaining" \\\n      --header=\'CF-Connecting-IP: 127.0.0.1\' "$HEALTH_URL"' in rollout,
    "post-cutover image retention failure preserves the committed revision and succeeds": 'POST_COMMIT_RETENTION_FAILED=1' in rollout
    and 'POST_COMMIT_RETENTION_FAILED == 1' in cleanup and 'rc=0' in cleanup
    and 'image retention failed' in cleanup
    and 'rc == 75 && DEPLOY_COMMITTED == 0' in cleanup,
    "charlie reports post-cutover retention failures without rewinding the checkout": (
        'if ! demo_prune_images "$CANDIDATE_IMAGE_ID"; then POST_CUTOVER_RETENTION_FAILED=1; fi' in charlie
        and 'rc == 0 && CUTOVER_COMMITTED == 1 && POST_CUTOVER_RETENTION_FAILED == 1' in charlie_cleanup
        and 'demo deployment remains verified at revision=%s; image retention failed' in charlie_cleanup
        and 'elif (( rc != 0 && CUTOVER_COMMITTED == 1 ))' in charlie_cleanup
        and 'rc=75' in charlie_cleanup
    ),
    "forced command uses status 75 for checkout-preserving deployment states": (
        'deploy_rc == 75' in forced and 'deploy_rc == 76' not in forced
    )
    and 'restore_checkout_after_deploy "$deploy_rc" "$previous"' in forced,
    "all writable Lima runtime paths are outside the privileged checkout": all(
        f"/var/lib/teagram-demo/lima/runtime/{suffix}" in compose
        for suffix in ("tmp/edge",)
    ) and ".state/teagram-demo/tmp/" not in compose,
    "Lima deployment and preflight scripts contain no HAProxy or slot paths": all(
        "haproxy" not in (root / path).read_text().lower()
        and "teagramd-next" not in (root / path).read_text()
        for path in (
            "deploy/teagram-demo/lima/deploy-main.sh",
            "deploy/teagram-demo/lima/install-egress-isolation.sh",
            "deploy/teagram-demo/lima/install-deploy-entry.sh",
            "deploy/teagram-demo/lima/prepare-blobs.sh",
            "deploy/teagram-demo/lima/check.sh",
            "deploy/teagram-demo/lima/verify-runtime.sh",
        )
    ),
    "rollback removes the candidate and restarts the previous image": 'rm -f teagramd' in cleanup
    and 'lima_compose "$PREV_IMAGE_REF" up -d --pull never --no-deps --force-recreate' in cleanup,
    "rollback restarts the previous server before checking edge health": (
        cleanup.index('lima_compose "$PREV_IMAGE_REF" up -d --pull never --no-deps --force-recreate')
        < cleanup.index("lima_wait_health 60")
    ),
    "rollback failure names both revisions and does not restore the database": 'requested_revision=%s previous_revision=%s' in cleanup
    and 'database was not restored or changed during rollback' in cleanup
    and 'pg_restore' not in cleanup,
}
for description, passed in checks.items():
    print(f"ok - {description}" if passed else f"not ok - {description}")
if not all(checks.values()):
    raise SystemExit(1)
PY

HEALTH_FUNCTION="$TMP_DIR/lima-health-function.sh"
sed -n '/^lima_wait_health() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh" > "$HEALTH_FUNCTION"
SLOW_WGET_DIR="$TMP_DIR/slow-wget"
mkdir -p "$SLOW_WGET_DIR"
cat > "$SLOW_WGET_DIR/wget" <<'SH'
#!/bin/sh
printf '%s\n' "$*" > "$WGET_LOG"
exec sleep 10
SH
chmod 0755 "$SLOW_WGET_DIR/wget"
cat > "$TMP_DIR/lima-health-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$HEALTH_FUNCTION"
HEALTH_URL=http://127.0.0.1:8080/healthz
SECONDS=0
started=$(date +%s)
if lima_wait_health 1; then
  printf 'slow health response unexpectedly passed\n' >&2
  exit 1
fi
elapsed=$(( $(date +%s) - started ))
[[ $elapsed -le 2 ]]
[[ "$(<"$WGET_LOG")" == "-q -O /dev/null -T 1 --header=CF-Connecting-IP: 127.0.0.1 http://127.0.0.1:8080/healthz" ]]
BASH
if HEALTH_FUNCTION="$HEALTH_FUNCTION" WGET_LOG="$TMP_DIR/wget.log" \
  PATH="$SLOW_WGET_DIR:$PATH" bash "$TMP_DIR/lima-health-regression.sh"; then
  ok 'a slow health response receives the remaining timeout and cannot extend the rollout deadline'
else
  not_ok 'a slow health response receives the remaining timeout and cannot extend the rollout deadline'
fi

BACKUP_FUNCTIONS="$TMP_DIR/lima-backup-functions.sh"
{
  sed -n '/^lima_compose() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh"
  sed -n '/^lima_backup_database() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh"
} > "$BACKUP_FUNCTIONS"
BACKUP_BIN="$TMP_DIR/backup-bin"
mkdir -m 0700 "$BACKUP_BIN"
cat > "$BACKUP_BIN/docker" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
case "$*" in
  *' pg_dump -U postgres -Fc teagram')
    printf 'fake custom-format postgres dump\n'
    ;;
  *' pg_restore --list')
    input_bytes=$(wc -c)
    printf 'pg_restore stdin bytes=%s\n' "$input_bytes" >&2
    if (( input_bytes == 0 )); then
      printf 'pg_restore received empty stdin\n' >&2
      exit 1
    fi
    ;;
  *)
    printf 'unexpected docker invocation: %s\n' "$*" >&2
    exit 2
    ;;
esac
EOF
cat > "$BACKUP_BIN/chown" <<'EOF'
#!/usr/bin/env bash
exit 0
EOF
chmod 0755 "$BACKUP_BIN/docker" "$BACKUP_BIN/chown"
cat > "$TMP_DIR/lima-backup-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$LIMA_BACKUP_FUNCTIONS"
SCRIPT_DIR=$LIMA_SCRIPT_DIR
REPO_ROOT=$LIMA_REPO_ROOT
ENV_FILE=$LIMA_ENV_FILE
BACKUP_DIR=$LIMA_BACKUP_DIR
PREV_IMAGE_REF=previous-image
demo_fail() { printf '%s\n' "$1" >&2; return 1; }
lima_backup_database
[[ -s "$BACKUP_DIR/postgres.dump" && -s "$BACKUP_DIR/postgres.dump.sha256" ]]
[[ "$(stat -c '%a' "$BACKUP_DIR/postgres.dump")" == 600 ]]
BASH
BACKUP_DIR="$TMP_DIR/lima-backup"
mkdir -m 0700 "$BACKUP_DIR"
if LIMA_BACKUP_FUNCTIONS="$BACKUP_FUNCTIONS" LIMA_SCRIPT_DIR="$SCRIPT_DIR" \
  LIMA_REPO_ROOT="$REPO_ROOT" LIMA_ENV_FILE="$TMP_DIR/lima.env" \
  LIMA_BACKUP_DIR="$BACKUP_DIR" PATH="$BACKUP_BIN:$PATH" \
  bash "$TMP_DIR/lima-backup-regression.sh" > /dev/null 2> "$TMP_DIR/lima-backup.err"; then
  if grep -Eq '^pg_restore stdin bytes=[1-9][0-9]*$' "$TMP_DIR/lima-backup.err"; then
    ok 'database restore-list check receives the generated dump on stdin'
  else
    not_ok 'database restore-list check receives the generated dump on stdin'
  fi
else
  not_ok 'database restore-list check receives the generated dump on stdin'
fi

CLEANUP_FUNCTION="$TMP_DIR/lima-cleanup-function.sh"
sed -n '/^lima_cleanup() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh" > "$CLEANUP_FUNCTION"

ROLLOUT_FUNCTION="$TMP_DIR/lima-rollout-function.sh"
{
  sed -n '/^lima_persist_previous_release() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh"
  sed -n '/^lima_rollout_candidate() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh"
} > "$ROLLOUT_FUNCTION"
EGRESS_ISOLATION_FUNCTION="$TMP_DIR/lima-egress-isolation-function.sh"
sed -n '/^lima_apply_egress_isolation() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh" > "$EGRESS_ISOLATION_FUNCTION"
LIMA_FAKE_SCRIPT_DIR="$TMP_DIR/lima-fake-script"
mkdir -p "$LIMA_FAKE_SCRIPT_DIR"
cat > "$LIMA_FAKE_SCRIPT_DIR/install-egress-isolation.sh" <<'BASH'
#!/usr/bin/env bash
set -Eeuo pipefail
printf 'firewall-%s\n' "$1" >> "$LIMA_ROLLOUT_LOG"
if [[ "$1" == apply-rules && ${TEAGRAM_TEST_FAIL_EGRESS_APPLY:-0} == 1 ]]; then
  exit 1
fi
BASH
chmod 0755 "$LIMA_FAKE_SCRIPT_DIR/install-egress-isolation.sh"
cat > "$TMP_DIR/lima-success-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$EGRESS_ISOLATION_FUNCTION"
source "$ROLLOUT_FUNCTION"
source "$CLEANUP_FUNCTION"
DEMO_ACTIVE_RELEASE_FILE=$LIMA_ACTIVE_RELEASE_FILE
SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
IMAGE_DIGEST=sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc
PREV_SHA=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
PREV_IMAGE_REVISION=$PREV_SHA
PREV_IMAGE_REF=${LIMA_PREVIOUS_REF:-previous-image}
PREV_IMAGE_ID=${LIMA_PREVIOUS_ID:-sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb}
PREV_WEB_RELEASE=
BACKUP_DIR=verified-backup
CANDIDATE_IMAGE_REF=
CANDIDATE_IMAGE_ID=
OLD_SERVER_STOPPED=0
CANDIDATE_STARTED=0
ACTIVE_RELEASE_UPDATED=0
DEPLOY_COMMITTED=0
POST_COMMIT_RETENTION_FAILED=0
HISTORY_READY=1
LEGACY_SQUID_CLEANUP_ATTEMPTED=0
SCRIPT_DIR=$LIMA_FAKE_SCRIPT_DIR

demo_pull_image_by_sha() {
  printf 'candidate-pull %s %s\n' "$1" "$2" >> "$LIMA_ROLLOUT_LOG"
  [[ ${FAIL_CANDIDATE_PULL:-0} != 1 ]] || return 1
  printf '%s\n' "$LIMA_CANDIDATE_REF"
}
lima_compose() {
  printf 'compose %s %s\n' "$1" "${*:2}" >> "$LIMA_ROLLOUT_LOG"
  if [[ "${*:2}" == 'ps --status running -q teagramd' ]]; then
    printf 'candidate-container\n'
  fi
}
HEALTH_CHECK_COUNT=0
lima_wait_health() {
  HEALTH_CHECK_COUNT=$((HEALTH_CHECK_COUNT + 1))
  printf 'health-check\n' >> "$LIMA_ROLLOUT_LOG"
  if [[ ${FAIL_CANDIDATE_HEALTH:-0} == 1 && $HEALTH_CHECK_COUNT == 1 ]]; then
    return 1
  fi
  if [[ ${ROLLBACK_HEALTH_FAIL:-0} == 1 && $HEALTH_CHECK_COUNT -ge 2 ]]; then
    return 1
  fi
  return 0
}
docker() {
  printf 'docker %s\n' "$*" >> "$LIMA_ROLLOUT_LOG"
  case "$*" in
    "image inspect --format {{.Id}} $LIMA_CANDIDATE_REF"|"inspect --format {{.Image}} candidate-container")
      printf '%s\n' "$LIMA_CANDIDATE_ID"
      ;;
    *'org.opencontainers.image.revision'*) printf '%s\n' "$SHA" ;;
    *) printf 'unexpected docker invocation: %s\n' "$*" >&2; return 2 ;;
  esac
}
demo_write_active_release() {
  jq -n --arg server "$1" --arg image_ref "$2" \
    '{server: $server, image_ref: $image_ref}' > "$LIMA_ACTIVE_RELEASE_FILE"
  chmod 0600 "$LIMA_ACTIVE_RELEASE_FILE"
  printf 'active-release %s %s\n' "$1" "$2" >> "$LIMA_ROLLOUT_LOG"
}
demo_record_successful_image() {
  printf 'record-success\n' >> "$LIMA_ROLLOUT_LOG"
  [[ ${FAIL_RECORD:-0} != 1 ]]
}
demo_prune_images() {
  printf 'prune %s\n' "$*" >> "$LIMA_ROLLOUT_LOG"
  if [[ ${FAIL_PRUNE:-0} == 1 ]]; then
    printf 'could not remove demo image %s\n' "$LIMA_OLD_IMAGE_ID" >&2
    return 1
  fi
}
lima_cleanup_legacy_squid() {
  LEGACY_SQUID_CLEANUP_ATTEMPTED=1
  printf 'cleanup-legacy-squid\n' >> "$LIMA_ROLLOUT_LOG"
  if [[ ${FAIL_SQUID_CLEANUP:-0} == 1 ]]; then
    printf 'legacy-squid-partially-removed\n' >> "$LIMA_ROLLOUT_LOG"
    return 1
  fi
}
demo_fail() { printf '%s\n' "$1" >&2; return 1; }
trap lima_cleanup EXIT

lima_rollout_candidate
[[ $OLD_SERVER_STOPPED == 1 && $CANDIDATE_STARTED == 1 &&
  $ACTIVE_RELEASE_UPDATED == 1 && $DEPLOY_COMMITTED == 1 ]]
BASH
ROLLOUT_LOG="$TMP_DIR/lima-success.log"
ACTIVE_RELEASE_FILE="$TMP_DIR/active-release"
LIMA_CANDIDATE_REF=registry.tailaa4918.ts.net/teagram-server/teagram-server-demo@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc
LIMA_CANDIDATE_ID=sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc
if ROLLOUT_FUNCTION="$ROLLOUT_FUNCTION" EGRESS_ISOLATION_FUNCTION="$EGRESS_ISOLATION_FUNCTION" \
  LIMA_FAKE_SCRIPT_DIR="$LIMA_FAKE_SCRIPT_DIR" \
  CLEANUP_FUNCTION="$CLEANUP_FUNCTION" LIMA_ROLLOUT_LOG="$ROLLOUT_LOG" \
  LIMA_ACTIVE_RELEASE_FILE="$ACTIVE_RELEASE_FILE" LIMA_CANDIDATE_REF="$LIMA_CANDIDATE_REF" \
  LIMA_CANDIDATE_ID="$LIMA_CANDIDATE_ID" \
  bash "$TMP_DIR/lima-success-regression.sh" > "$TMP_DIR/lima-success.out" 2> "$TMP_DIR/lima-success.err"; then
  stop_line=$(grep -nF 'compose previous-image stop teagramd' "$ROLLOUT_LOG" | cut -d: -f1)
  firewall_apply_line=$(grep -nFx 'firewall-apply-rules' "$ROLLOUT_LOG" | cut -d: -f1)
  firewall_check_line=$(grep -nFx 'firewall-check' "$ROLLOUT_LOG" | cut -d: -f1)
  migrate_line=$(grep -nF 'compose '"$LIMA_CANDIDATE_REF"' run --rm -T --no-deps migrate' "$ROLLOUT_LOG" | cut -d: -f1)
  start_line=$(grep -nF 'compose '"$LIMA_CANDIDATE_REF"' up -d --no-deps --force-recreate --wait --wait-timeout 120 teagramd' \
    "$ROLLOUT_LOG" | cut -d: -f1)
  health_line=$(grep -nFx 'health-check' "$ROLLOUT_LOG" | cut -d: -f1)
  cleanup_line=$(grep -nFx 'cleanup-legacy-squid' "$ROLLOUT_LOG" | cut -d: -f1)
  release_line=$(grep -nF 'active-release teagramd '"$LIMA_CANDIDATE_REF" "$ROLLOUT_LOG" | cut -d: -f1)
  record_line=$(grep -nFx 'record-success' "$ROLLOUT_LOG" | cut -d: -f1)
  prune_line=$(grep -nF 'prune '"$LIMA_CANDIDATE_ID" "$ROLLOUT_LOG" | cut -d: -f1)
  if [[ -n "$firewall_apply_line" && -n "$firewall_check_line" && -n "$stop_line" &&
    -n "$migrate_line" && -n "$start_line" &&
    -n "$health_line" &&
    -n "$cleanup_line" && -n "$release_line" && -n "$record_line" && -n "$prune_line" ]] &&
    (( firewall_apply_line < firewall_check_line && firewall_check_line < stop_line &&
      stop_line < migrate_line && migrate_line < start_line && start_line < health_line &&
      health_line < cleanup_line && cleanup_line < release_line && release_line < record_line &&
      record_line < prune_line )) &&
    jq -e --arg ref "$LIMA_CANDIDATE_REF" \
      '.server == "teagramd" and .image_ref == $ref' "$ACTIVE_RELEASE_FILE" >/dev/null &&
    grep -Fq 'lima demo deployed revision=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' "$TMP_DIR/lima-success.out"; then
  ok 'healthy candidate rollout verifies firewall policy before stopping the old server'
  else
    not_ok 'healthy candidate rollout verifies firewall policy before stopping the old server'
  fi
else
  not_ok 'healthy candidate rollout verifies firewall policy before stopping the old server'
fi

FIREWALL_FAILURE_LOG="$TMP_DIR/lima-firewall-failure.log"
if ROLLOUT_FUNCTION="$ROLLOUT_FUNCTION" EGRESS_ISOLATION_FUNCTION="$EGRESS_ISOLATION_FUNCTION" \
  LIMA_FAKE_SCRIPT_DIR="$LIMA_FAKE_SCRIPT_DIR" \
  CLEANUP_FUNCTION="$CLEANUP_FUNCTION" LIMA_ROLLOUT_LOG="$FIREWALL_FAILURE_LOG" \
  LIMA_ACTIVE_RELEASE_FILE="$TMP_DIR/active-release-firewall-failure" \
  LIMA_CANDIDATE_REF="$LIMA_CANDIDATE_REF" LIMA_CANDIDATE_ID="$LIMA_CANDIDATE_ID" \
  TEAGRAM_TEST_FAIL_EGRESS_APPLY=1 bash "$TMP_DIR/lima-success-regression.sh" \
    > "$TMP_DIR/lima-firewall-failure.out" 2> "$TMP_DIR/lima-firewall-failure.err"; then
  not_ok 'firewall apply failure prevents the Lima cutover'
else
  if grep -Fqx 'firewall-apply-rules' "$FIREWALL_FAILURE_LOG" &&
    ! grep -Fq 'firewall-check' "$FIREWALL_FAILURE_LOG" &&
    ! grep -Fq 'compose previous-image stop teagramd' "$FIREWALL_FAILURE_LOG" &&
    ! grep -Fq ' run --rm -T --no-deps migrate' "$FIREWALL_FAILURE_LOG" &&
    ! grep -Fq ' up -d --no-deps --force-recreate' "$FIREWALL_FAILURE_LOG" &&
    jq -e '.image_ref == "previous-image"' "$TMP_DIR/active-release-firewall-failure" >/dev/null; then
    ok 'firewall apply failure prevents the Lima cutover'
  else
    not_ok 'firewall apply failure prevents the Lima cutover'
  fi
fi

RETENTION_LOG="$TMP_DIR/lima-retention-failure.log"
ACTIVE_RELEASE_FILE="$TMP_DIR/active-release-retention-failure"
OLD_IMAGE_ID=sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd
if ROLLOUT_FUNCTION="$ROLLOUT_FUNCTION" EGRESS_ISOLATION_FUNCTION="$EGRESS_ISOLATION_FUNCTION" \
  LIMA_FAKE_SCRIPT_DIR="$LIMA_FAKE_SCRIPT_DIR" \
  CLEANUP_FUNCTION="$CLEANUP_FUNCTION" LIMA_ROLLOUT_LOG="$RETENTION_LOG" \
  LIMA_ACTIVE_RELEASE_FILE="$ACTIVE_RELEASE_FILE" LIMA_CANDIDATE_REF="$LIMA_CANDIDATE_REF" \
  LIMA_CANDIDATE_ID="$LIMA_CANDIDATE_ID" LIMA_OLD_IMAGE_ID="$OLD_IMAGE_ID" FAIL_PRUNE=1 \
  bash "$TMP_DIR/lima-success-regression.sh" > "$TMP_DIR/lima-retention-failure.out" \
    2> "$TMP_DIR/lima-retention-failure.err"; then
  if grep -Fq "could not remove demo image $OLD_IMAGE_ID" "$TMP_DIR/lima-retention-failure.err" &&
    grep -Fq 'lima cutover remains committed at revision=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa; image retention failed, continuing with the verified release' \
      "$TMP_DIR/lima-retention-failure.err" &&
    jq -e --arg ref "$LIMA_CANDIDATE_REF" \
      '.server == "teagramd" and .image_ref == $ref' "$ACTIVE_RELEASE_FILE" >/dev/null &&
    grep -Fq 'lima demo deployed revision=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' "$TMP_DIR/lima-retention-failure.out" &&
    ! grep -Fq 'compose previous-image up' "$RETENTION_LOG"; then
    ok 'post-cutover retention failure reports the removal error and returns success for the committed deploy'
  else
    not_ok 'post-cutover retention failure reports the removal error and returns success for the committed deploy'
    cat "$TMP_DIR/lima-retention-failure.err" >&2
  fi
else
  not_ok 'post-cutover retention failure reports the removal error and returns success for the committed deploy'
  cat "$TMP_DIR/lima-retention-failure.err" >&2
fi

CANDIDATE_HEALTH_LOG="$TMP_DIR/candidate-health-rollback.log"
LEGACY_PREVIOUS_REF=ghcr.io/teagramhq/teagram-server-demo@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
LEGACY_PREVIOUS_ID=sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
LEGACY_ACTIVE_RELEASE="$TMP_DIR/active-release-candidate-health"
jq -n --arg ref "$LEGACY_PREVIOUS_REF" \
  '{server: "teagramd", image_ref: $ref}' > "$LEGACY_ACTIVE_RELEASE"
chmod 0600 "$LEGACY_ACTIVE_RELEASE"
if ROLLOUT_FUNCTION="$ROLLOUT_FUNCTION" EGRESS_ISOLATION_FUNCTION="$EGRESS_ISOLATION_FUNCTION" \
  LIMA_FAKE_SCRIPT_DIR="$LIMA_FAKE_SCRIPT_DIR" CLEANUP_FUNCTION="$CLEANUP_FUNCTION" \
  LIMA_ROLLOUT_LOG="$CANDIDATE_HEALTH_LOG" \
  LIMA_ACTIVE_RELEASE_FILE="$LEGACY_ACTIVE_RELEASE" \
  LIMA_CANDIDATE_REF="$LIMA_CANDIDATE_REF" LIMA_CANDIDATE_ID="$LIMA_CANDIDATE_ID" \
  LIMA_PREVIOUS_REF="$LEGACY_PREVIOUS_REF" LIMA_PREVIOUS_ID="$LEGACY_PREVIOUS_ID" \
  FAIL_CANDIDATE_HEALTH=1 bash "$TMP_DIR/lima-success-regression.sh" \
    > "$TMP_DIR/candidate-health-rollback.out" 2> "$TMP_DIR/candidate-health-rollback.err"; then
  not_ok 'candidate health failure remains a failed deploy after rollback'
else
  ok 'candidate health failure remains a failed deploy after rollback'
fi
candidate_start_line=$(grep -nF 'compose '"$LIMA_CANDIDATE_REF"' up -d --no-deps --force-recreate --wait --wait-timeout 120 teagramd' \
  "$CANDIDATE_HEALTH_LOG" | cut -d: -f1)
candidate_remove_line=$(grep -nF 'compose '"$LIMA_CANDIDATE_REF"' rm -f teagramd' \
  "$CANDIDATE_HEALTH_LOG" | cut -d: -f1)
previous_start_line=$(grep -nF "compose $LEGACY_PREVIOUS_REF up -d --pull never --no-deps --force-recreate --wait --wait-timeout 120 teagramd" \
  "$CANDIDATE_HEALTH_LOG" | cut -d: -f1)
mapfile -t health_lines < <(grep -nFx 'health-check' "$CANDIDATE_HEALTH_LOG" | cut -d: -f1)
if [[ -n "$candidate_start_line" && -n "$candidate_remove_line" && -n "$previous_start_line" && ${#health_lines[@]} == 2 ]] &&
  (( candidate_start_line < health_lines[0] && health_lines[0] < candidate_remove_line &&
    candidate_remove_line < previous_start_line && previous_start_line < health_lines[1] )) &&
  grep -Fq 'new lima server did not pass /healthz within 60 seconds' "$TMP_DIR/candidate-health-rollback.err" &&
  grep -Fq 'lima rollout rolled back to revision=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb' \
    "$TMP_DIR/candidate-health-rollback.err" &&
  jq -e --arg ref "$LEGACY_PREVIOUS_REF" \
    '.server == "teagramd" and .image_ref == $ref' "$LEGACY_ACTIVE_RELEASE" >/dev/null &&
  grep -Fq "prune $LEGACY_PREVIOUS_ID" "$CANDIDATE_HEALTH_LOG" &&
  ! grep -Fq 'docker pull' "$CANDIDATE_HEALTH_LOG" &&
  ! grep -Fq 'pg_restore' "$CANDIDATE_HEALTH_LOG"; then
  ok 'failed candidate health restores the cached GHCR image without pulling it and verifies edge health'
else
  not_ok 'failed candidate health restores the cached GHCR image without pulling it and verifies edge health'
fi

FIRST_CUTOVER_ROLLBACK_LOG="$TMP_DIR/first-cutover-rollback.log"
FIRST_CUTOVER_ACTIVE_RELEASE="$TMP_DIR/active-release-first-cutover-rollback"
FIRST_CUTOVER_BOOT_ENV="$TMP_DIR/lima-first-cutover.env"
printf 'TEAGRAM_DEMO_IMAGE_REF=%s\n' "$LIMA_CANDIDATE_REF" > "$FIRST_CUTOVER_BOOT_ENV"
chmod 0600 "$FIRST_CUTOVER_BOOT_ENV"
if ROLLOUT_FUNCTION="$ROLLOUT_FUNCTION" EGRESS_ISOLATION_FUNCTION="$EGRESS_ISOLATION_FUNCTION" \
  LIMA_FAKE_SCRIPT_DIR="$LIMA_FAKE_SCRIPT_DIR" CLEANUP_FUNCTION="$CLEANUP_FUNCTION" \
  LIMA_ROLLOUT_LOG="$FIRST_CUTOVER_ROLLBACK_LOG" \
  LIMA_ACTIVE_RELEASE_FILE="$FIRST_CUTOVER_ACTIVE_RELEASE" \
  LIMA_CANDIDATE_REF="$LIMA_CANDIDATE_REF" LIMA_CANDIDATE_ID="$LIMA_CANDIDATE_ID" \
  LIMA_PREVIOUS_REF="$LEGACY_PREVIOUS_REF" LIMA_PREVIOUS_ID="$LEGACY_PREVIOUS_ID" \
  FAIL_CANDIDATE_HEALTH=1 bash "$TMP_DIR/lima-success-regression.sh" \
    > "$TMP_DIR/first-cutover-rollback.out" 2> "$TMP_DIR/first-cutover-rollback.err"; then
  not_ok 'first-cutover rollback persists the GHCR ref for the next boot'
else
  if grep -Fq 'new lima server did not pass /healthz within 60 seconds' \
      "$TMP_DIR/first-cutover-rollback.err" &&
    jq -e --arg ref "$LEGACY_PREVIOUS_REF" \
      '.server == "teagramd" and .image_ref == $ref' "$FIRST_CUTOVER_ACTIVE_RELEASE" >/dev/null &&
    grep -Fq "compose $LEGACY_PREVIOUS_REF up -d --pull never --no-deps --force-recreate" \
      "$FIRST_CUTOVER_ROLLBACK_LOG" &&
    (
      export DEMO_DEPLOY_TARGET=lima
      export DEMO_ENV_FILE="$FIRST_CUTOVER_BOOT_ENV"
      export DEMO_ACTIVE_RELEASE_FILE="$TMP_DIR/missing-active-release"
      stat() {
        if [[ ${1:-} == -c && ${2:-} == '%u:%a' && ${3:-} == "$FIRST_CUTOVER_ACTIVE_RELEASE" ]]; then
          printf '0:600\n'
        else
          command stat "$@"
        fi
      }
      bootstrap_ref=$(demo_active_image_ref)
      export DEMO_ACTIVE_RELEASE_FILE="$FIRST_CUTOVER_ACTIVE_RELEASE"
      reboot_ref=$(demo_active_image_ref)
      [[ "$bootstrap_ref" == "$LIMA_CANDIDATE_REF" && "$reboot_ref" == "$LEGACY_PREVIOUS_REF" ]]
    ); then
    ok 'first-cutover rollback persists the GHCR ref for the next boot'
  else
    not_ok 'first-cutover rollback persists the GHCR ref for the next boot'
  fi
fi

CANDIDATE_PULL_FAILURE_LOG="$TMP_DIR/candidate-pull-failure.log"
PULL_FAILURE_ACTIVE_RELEASE="$TMP_DIR/active-release-candidate-pull-failure"
PULL_FAILURE_BOOT_ENV="$TMP_DIR/lima-candidate-pull-failure.env"
printf 'TEAGRAM_DEMO_IMAGE_REF=%s\n' "$LIMA_CANDIDATE_REF" > "$PULL_FAILURE_BOOT_ENV"
chmod 0600 "$PULL_FAILURE_BOOT_ENV"
if ROLLOUT_FUNCTION="$ROLLOUT_FUNCTION" EGRESS_ISOLATION_FUNCTION="$EGRESS_ISOLATION_FUNCTION" \
  LIMA_FAKE_SCRIPT_DIR="$LIMA_FAKE_SCRIPT_DIR" CLEANUP_FUNCTION="$CLEANUP_FUNCTION" \
  LIMA_ROLLOUT_LOG="$CANDIDATE_PULL_FAILURE_LOG" \
  LIMA_ACTIVE_RELEASE_FILE="$PULL_FAILURE_ACTIVE_RELEASE" \
  LIMA_CANDIDATE_REF="$LIMA_CANDIDATE_REF" LIMA_CANDIDATE_ID="$LIMA_CANDIDATE_ID" \
  LIMA_PREVIOUS_REF="$LEGACY_PREVIOUS_REF" LIMA_PREVIOUS_ID="$LEGACY_PREVIOUS_ID" \
  FAIL_CANDIDATE_PULL=1 bash "$TMP_DIR/lima-success-regression.sh" \
    > "$TMP_DIR/candidate-pull-failure.out" 2> "$TMP_DIR/candidate-pull-failure.err"; then
  not_ok 'failed candidate pull leaves the cached GHCR release active without pulling it'
else
  release_line=$(grep -nF "active-release teagramd $LEGACY_PREVIOUS_REF" \
    "$CANDIDATE_PULL_FAILURE_LOG" | cut -d: -f1)
  pull_line=$(grep -nF 'candidate-pull ' "$CANDIDATE_PULL_FAILURE_LOG" | cut -d: -f1)
  boot_ref=$(
    stat() {
      if [[ ${1:-} == -c && ${2:-} == '%u:%a' && ${3:-} == "$PULL_FAILURE_ACTIVE_RELEASE" ]]; then
        printf '0:600\n'
      else
        command stat "$@"
      fi
    }
    DEMO_DEPLOY_TARGET=lima \
      DEMO_ENV_FILE="$PULL_FAILURE_BOOT_ENV" \
      DEMO_ACTIVE_RELEASE_FILE="$PULL_FAILURE_ACTIVE_RELEASE" \
      demo_active_image_ref
  )
  if grep -Fqx 'candidate-pull aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc' \
      "$CANDIDATE_PULL_FAILURE_LOG" &&
    [[ -n "$release_line" && -n "$pull_line" ]] && (( release_line < pull_line )) &&
    jq -e --arg ref "$LEGACY_PREVIOUS_REF" \
      '.server == "teagramd" and .image_ref == $ref' "$PULL_FAILURE_ACTIVE_RELEASE" >/dev/null &&
    [[ "$boot_ref" == "$LEGACY_PREVIOUS_REF" ]] &&
    ! grep -Fq "compose $LEGACY_PREVIOUS_REF stop teagramd" "$CANDIDATE_PULL_FAILURE_LOG" &&
    ! grep -Fq "compose $LEGACY_PREVIOUS_REF up" "$CANDIDATE_PULL_FAILURE_LOG" &&
    ! grep -Fq 'docker pull' "$CANDIDATE_PULL_FAILURE_LOG"; then
    ok 'failed first-cutover pull persists and boots the cached GHCR release'
  else
    not_ok 'failed first-cutover pull persists and boots the cached GHCR release'
  fi
fi

ROLLBACK_FAILURE_LOG="$TMP_DIR/rollback-health-failure.log"
if ROLLOUT_FUNCTION="$ROLLOUT_FUNCTION" EGRESS_ISOLATION_FUNCTION="$EGRESS_ISOLATION_FUNCTION" \
  LIMA_FAKE_SCRIPT_DIR="$LIMA_FAKE_SCRIPT_DIR" CLEANUP_FUNCTION="$CLEANUP_FUNCTION" \
  LIMA_ROLLOUT_LOG="$ROLLBACK_FAILURE_LOG" \
  LIMA_ACTIVE_RELEASE_FILE="$TMP_DIR/active-release-rollback-health-failure" \
  LIMA_CANDIDATE_REF="$LIMA_CANDIDATE_REF" LIMA_CANDIDATE_ID="$LIMA_CANDIDATE_ID" \
  FAIL_CANDIDATE_HEALTH=1 ROLLBACK_HEALTH_FAIL=1 \
  bash "$TMP_DIR/lima-success-regression.sh" > "$TMP_DIR/rollback-health-failure.out" \
    2> "$TMP_DIR/rollback-health-failure.err"; then
  not_ok 'failed rollback health returns a nonzero deploy result'
else
  ok 'failed rollback health returns a nonzero deploy result'
fi
if grep -Fq 'requested_revision=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa previous_revision=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb' \
  "$TMP_DIR/rollback-health-failure.err" &&
  grep -Fq 'lima rollback health failed' "$TMP_DIR/rollback-health-failure.err" &&
  ! grep -Eq 'compose .*exec .*postgres|pg_restore' "$ROLLBACK_FAILURE_LOG"; then
  ok 'failed rollback names both revisions and does no database restore'
else
  not_ok 'failed rollback names both revisions and does no database restore'
fi

POST_CLEANUP_LOG="$TMP_DIR/post-cleanup-rollback.log"
POST_CLEANUP_ACTIVE_RELEASE="$TMP_DIR/post-cleanup-active-release"
if ROLLOUT_FUNCTION="$ROLLOUT_FUNCTION" EGRESS_ISOLATION_FUNCTION="$EGRESS_ISOLATION_FUNCTION" \
  LIMA_FAKE_SCRIPT_DIR="$LIMA_FAKE_SCRIPT_DIR" CLEANUP_FUNCTION="$CLEANUP_FUNCTION" \
  LIMA_ROLLOUT_LOG="$POST_CLEANUP_LOG" LIMA_ACTIVE_RELEASE_FILE="$POST_CLEANUP_ACTIVE_RELEASE" \
  LIMA_CANDIDATE_REF="$LIMA_CANDIDATE_REF" LIMA_CANDIDATE_ID="$LIMA_CANDIDATE_ID" \
  FAIL_RECORD=1 bash "$TMP_DIR/lima-success-regression.sh" \
    2> "$TMP_DIR/post-cleanup-rollback.err"; then
  not_ok 'post-cleanup commit failure remains a failed deploy'
else
  ok 'post-cleanup commit failure remains a failed deploy'
fi
post_cleanup_squid_line=$(grep -nFx 'cleanup-legacy-squid' "$POST_CLEANUP_LOG" | cut -d: -f1)
post_cleanup_record_line=$(grep -nFx 'record-success' "$POST_CLEANUP_LOG" | cut -d: -f1)
post_cleanup_server_line=$(grep -nF 'compose previous-image up -d --pull never --no-deps --force-recreate --wait --wait-timeout 120 teagramd' \
  "$POST_CLEANUP_LOG" | cut -d: -f1 | tail -n1)
post_cleanup_health_line=$(grep -nFx 'health-check' "$POST_CLEANUP_LOG" | cut -d: -f1 | tail -n1)
if [[ -n "$post_cleanup_squid_line" && -n "$post_cleanup_record_line" && -n "$post_cleanup_server_line" &&
  -n "$post_cleanup_health_line" ]] &&
  (( post_cleanup_squid_line < post_cleanup_record_line && post_cleanup_record_line < post_cleanup_server_line &&
    post_cleanup_server_line < post_cleanup_health_line )) &&
  jq -e '.server == "teagramd" and .image_ref == "previous-image"' \
    "$POST_CLEANUP_ACTIVE_RELEASE" >/dev/null &&
  grep -Fq 'lima rollout rolled back to revision=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb' \
    "$TMP_DIR/post-cleanup-rollback.err"; then
  ok 'failure after Squid cleanup restores the previous server and checks edge health'
else
  not_ok 'failure after Squid cleanup restores the previous server and checks edge health'
fi

PARTIAL_CLEANUP_LOG="$TMP_DIR/partial-cleanup-rollback.log"
if ROLLOUT_FUNCTION="$ROLLOUT_FUNCTION" EGRESS_ISOLATION_FUNCTION="$EGRESS_ISOLATION_FUNCTION" \
  LIMA_FAKE_SCRIPT_DIR="$LIMA_FAKE_SCRIPT_DIR" CLEANUP_FUNCTION="$CLEANUP_FUNCTION" \
  LIMA_ROLLOUT_LOG="$PARTIAL_CLEANUP_LOG" \
  LIMA_ACTIVE_RELEASE_FILE="$TMP_DIR/partial-cleanup-active-release" \
  LIMA_CANDIDATE_REF="$LIMA_CANDIDATE_REF" LIMA_CANDIDATE_ID="$LIMA_CANDIDATE_ID" \
  FAIL_SQUID_CLEANUP=1 bash "$TMP_DIR/lima-success-regression.sh" \
    2> "$TMP_DIR/partial-cleanup-rollback.err"; then
  not_ok 'partial Squid cleanup remains a failed deploy'
else
  ok 'partial Squid cleanup remains a failed deploy'
fi
partial_cleanup_attempt_line=$(grep -nFx 'cleanup-legacy-squid' "$PARTIAL_CLEANUP_LOG" | cut -d: -f1)
partial_squid_removed_line=$(grep -nFx 'legacy-squid-partially-removed' "$PARTIAL_CLEANUP_LOG" | cut -d: -f1)
partial_server_line=$(grep -nF 'compose previous-image up -d --pull never --no-deps --force-recreate --wait --wait-timeout 120 teagramd' \
  "$PARTIAL_CLEANUP_LOG" | cut -d: -f1 | tail -n1)
partial_health_line=$(grep -nFx 'health-check' "$PARTIAL_CLEANUP_LOG" | cut -d: -f1 | tail -n1)
if [[ -n "$partial_cleanup_attempt_line" && -n "$partial_squid_removed_line" && -n "$partial_server_line" &&
  -n "$partial_health_line" ]] &&
  (( partial_cleanup_attempt_line < partial_squid_removed_line && partial_squid_removed_line < partial_server_line &&
    partial_server_line < partial_health_line )) &&
  grep -Fq 'lima rollout rolled back to revision=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb' \
    "$TMP_DIR/partial-cleanup-rollback.err"; then
  ok 'rollback after partial Squid cleanup restarts the previous server and checks edge health'
else
  not_ok 'rollback after partial Squid cleanup restarts the previous server and checks edge health'
fi

if (( failures > 0 )); then
  exit 1
fi
