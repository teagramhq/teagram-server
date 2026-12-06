#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -P "$SCRIPT_DIR/../.." && pwd)
if [[ "${1:-}" == --print-compose-fallback-args ||
  "${1:-}" == --capture-demo-compose-with-file-args ]]; then
  # shellcheck source=deploy/teagram-demo/demo-common.sh
  source "$SCRIPT_DIR/demo-common.sh"
  if [[ "$1" == --print-compose-fallback-args ]]; then
    printf '%s\n' "${DEMO_COMPOSE_ARGS[@]: -2}"
  else
    demo_prepare_runtime_tmp_dirs_for_up() { :; }
    demo_compose_image_ref() { printf '%s\n' teagramd:fixture; }
    demo_compose_with_file "$DEMO_REPO_ROOT/docker-compose.yml" config --format json
  fi
  exit 0
fi
unset TG_UPLOADS_DISABLED
# shellcheck source=deploy/teagram-demo/demo-common.sh
source "$SCRIPT_DIR/demo-common.sh"
TMP_DIR=$(mktemp -d)
trap 'rm -rf -- "$TMP_DIR"' EXIT

fallback_compose=$TMP_DIR/compose-hub-fallback.yml
: > "$fallback_compose"
fallback_args=$(TEAGRAM_COMPOSE_HUB_FALLBACK_FILE="$fallback_compose" \
  bash "$SCRIPT_DIR/test-demo-compose.sh" --print-compose-fallback-args)
[[ "$fallback_args" == $'--file\n'"$fallback_compose" ]] || {
  echo "demo-compose: Compose args did not append the hub fallback file" >&2
  exit 1
}

compose_capture_dir="$TMP_DIR/compose-with-fallback"
mkdir -p "$compose_capture_dir/bin"
cat > "$compose_capture_dir/bin/docker" <<'BASH'
#!/usr/bin/env bash
printf '%s\n' "$@" > "$DEMO_TEST_COMPOSE_ARGS_CAPTURE"
if [[ "${COMPOSE_FILE+x}" == x ]]; then
  printf '%s\n' set > "$DEMO_TEST_COMPOSE_FILE_ENV_CAPTURE"
else
  printf '%s\n' unset > "$DEMO_TEST_COMPOSE_FILE_ENV_CAPTURE"
fi
BASH
chmod +x "$compose_capture_dir/bin/docker"
env TEAGRAM_COMPOSE_HUB_FALLBACK_FILE="$fallback_compose" \
  TEAGRAM_DEV_TAILNET_ENABLED=false COMPOSE_FILE=caller-compose.yml \
  DEMO_TEST_COMPOSE_ARGS_CAPTURE="$compose_capture_dir/args" \
  DEMO_TEST_COMPOSE_FILE_ENV_CAPTURE="$compose_capture_dir/compose-file-env" \
  PATH="$compose_capture_dir/bin:$PATH" \
  bash "$SCRIPT_DIR/test-demo-compose.sh" --capture-demo-compose-with-file-args
python3 - "$compose_capture_dir/args" "$compose_capture_dir/compose-file-env" \
  "$DEMO_REPO_ROOT/docker-compose.yml" "$fallback_compose" <<'PY'
import sys
from pathlib import Path

args = Path(sys.argv[1]).read_text(encoding="utf-8").splitlines()
compose_file_env = Path(sys.argv[2]).read_text(encoding="utf-8").strip()
expected_files = [sys.argv[3], sys.argv[4]]
actual_files = [args[index + 1] for index, value in enumerate(args[:-1]) if value == "--file"]
if args[0] != "compose" or actual_files != expected_files or compose_file_env != "unset":
    raise SystemExit("demo-compose: demo_compose_with_file omitted the hub fallback override")
PY

python3 - "$SCRIPT_DIR/test-general-moderation-compose.sh" <<'PY'
import sys
from pathlib import Path

smoke = Path(sys.argv[1]).read_text(encoding="utf-8")
normalized_smoke = " ".join(smoke.replace("\\\n", " ").split())
probe = '"$SEED_SCRIPT" --verify-turnstile --expect-signin-enabled "$PRODUCTION_TURNSTILE_SIGNIN_ENABLED" --endpoint haproxy:2443'
if " ".join(probe.split()) not in normalized_smoke:
    raise SystemExit("test-general-moderation-compose.sh: probe must verify the configured sign-in mode")
if 'if [[ "$PRODUCTION_TURNSTILE_SIGNIN_ENABLED" == true ]]' in smoke:
    raise SystemExit("test-general-moderation-compose.sh: signup Turnstile probe must not depend on sign-in state")
PY

python3 - "$SCRIPT_DIR/test-seed-compose.sh" "$SCRIPT_DIR/test-general-moderation-compose.sh" <<'PY'
from pathlib import Path
import sys

for path_arg in sys.argv[1:]:
    path = Path(path_arg)
    source = path.read_text(encoding="utf-8")
    for required in (
        'if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then',
        'TG_CLIENT_ADDR_TRUST=cf-connecting-ip',
        'TG_CLIENT_ADDR_CF_PROXY_CIDRS=198.18.130.2/32',
        'TG_CLIENT_ADDR_TRUST=socket',
    ):
        if required not in source:
            raise SystemExit(f"{path.name}: missing Lima and Charlie client-trust contract {required}")
PY

python3 - "$SCRIPT_DIR/seed-demo.sh" "$SCRIPT_DIR/README.md" \
  "$SCRIPT_DIR/test-seed-compose.sh" "$SCRIPT_DIR/test-general-moderation-isolated-compose.sh" <<'PY'
import sys
from pathlib import Path

wrapper = Path(sys.argv[1]).read_text(encoding="utf-8")
readme = Path(sys.argv[2]).read_text(encoding="utf-8")
seed_test = Path(sys.argv[3]).read_text(encoding="utf-8")
isolated = Path(sys.argv[4]).read_text(encoding="utf-8")

if "seed-demo.sh --verify-turnstile [--expect-signin-enabled true|false]" not in wrapper:
    raise SystemExit("seed-demo.sh: help must show the separate-token Turnstile override syntax")
if "--expect-signin-enabled=true|false" in wrapper:
    raise SystemExit("seed-demo.sh: help must not document an unsupported inline Turnstile override")
if "seed-demo.sh --verify-turnstile --endpoint haproxy:2443" not in readme:
    raise SystemExit("README.md: Turnstile probe must follow the configured sign-in mode")
if "--expect-signin-enabled=false" in readme:
    raise SystemExit("README.md: Turnstile probe must not pass an unsupported inline override")

if "assert_general_chat_owner" not in seed_test:
    raise SystemExit("test-seed-compose.sh: convergence must count persisted General channels and their seed owner")
if "c.deleted_at IS NULL" not in seed_test or "creator.username = 'demo_seed_owner'" not in seed_test:
    raise SystemExit("test-seed-compose.sh: both convergence counts must include only live seed-owned General groups")
if "assert_general_chat_owner" not in isolated or "general_chat_enabled=false" not in isolated:
    raise SystemExit("isolated Compose test must verify flag-off and seed-owned General state")
if '"$seed_dir/test-seed-compose.sh"' not in isolated:
    raise SystemExit("isolated Compose test must exercise init, reseed, and restart convergence")
if isolated.count("INSERT INTO channels") < 2 or "deleted_at" not in isolated or "demo_iona" not in isolated:
    raise SystemExit("isolated Compose test must add a deleted predecessor and guest-owned General lookalike")
if isolated.count("INSERT INTO channels (id, title, about, creator_id") != 2:
    raise SystemExit("isolated Compose decoys must provide channel ids explicitly")
if 'seed_general_count_decoys\n    "$seed_dir/test-seed-compose.sh"' not in isolated:
    raise SystemExit("isolated Compose test must add count decoys before checking seed convergence")
if "demo_compose down --volumes --remove-orphans" not in isolated:
    raise SystemExit("isolated Compose test must cover a fresh database reset")
down_helper = isolated.split("demo_test_compose_down() {", 1)[1].split("\n}", 1)[0]
if not (
    down_helper.index("demo_seed_compose down --remove-orphans")
    < down_helper.index("demo_compose down --volumes --remove-orphans")
):
    raise SystemExit("isolated Compose teardown must stop seed-profile services before removing shared volumes")
if isolated.count("demo_test_compose_down") != 3:
    raise SystemExit("isolated Compose cleanup and database reset must use the all-profile teardown")
PY

COMPOSE_DOWN_FUNCTION="$TMP_DIR/test-profile-compose-down-function.sh"
COMPOSE_DOWN_TEST="$TMP_DIR/test-profile-compose-down.sh"
sed -n '/^demo_test_compose_down() {$/,/^}/p' \
  "$SCRIPT_DIR/test-general-moderation-isolated-compose.sh" > "$COMPOSE_DOWN_FUNCTION"
cat > "$COMPOSE_DOWN_TEST" <<'BASH'
set -Eeuo pipefail
source "$COMPOSE_DOWN_HELPER"
calls=()
demo_seed_compose() {
  [[ "$*" == 'down --remove-orphans' ]] || return 2
  calls+=(seed)
  [[ "${FAIL_SEED_DOWN:-false}" != true ]]
}
demo_compose() {
  [[ "$*" == 'down --volumes --remove-orphans' ]] || return 2
  calls+=(demo)
}
demo_test_compose_down
[[ "${calls[*]}" == 'seed demo' ]]
calls=()
if FAIL_SEED_DOWN=true demo_test_compose_down; then
  printf 'seed-profile teardown failure was ignored\n' >&2
  exit 1
fi
[[ "${calls[*]}" == 'seed demo' ]]
BASH
env COMPOSE_DOWN_HELPER="$COMPOSE_DOWN_FUNCTION" \
  bash "$COMPOSE_DOWN_TEST"

go test ./cmd/demo-seed -run '^TestVerifyTurnstileProbePassesWithSigninGateDisabled$' -count=1

(
  DEMO_ENV_FILE="$TMP_DIR/signin-default.env"
  : > "$DEMO_ENV_FILE"
  [[ "$(demo_turnstile_signin_enabled)" == false ]]
  printf '%s\n' 'TG_TURNSTILE_SIGNIN_ENABLED=true' > "$DEMO_ENV_FILE"
  [[ "$(demo_turnstile_signin_enabled)" == true ]]
  printf '%s\n' 'TG_TURNSTILE_SIGNIN_ENABLED=maybe' > "$DEMO_ENV_FILE"
  if demo_turnstile_signin_enabled; then
    printf 'invalid sign-in Turnstile setting was accepted\n' >&2
    exit 1
  fi
)

(
  [[ "$(demo_resolve_seed_endpoint --moderate-delete-message 0 teagramd:2443)" == haproxy:2443 ]]
  [[ "$(demo_resolve_seed_endpoint --moderate-ban-user 0 teagramd:2443)" == haproxy:2443 ]]
  [[ "$(demo_resolve_seed_endpoint --moderate-delete-message 1 haproxy:2443)" == haproxy:2443 ]]
  if demo_resolve_seed_endpoint --moderate-ban-user 1 teagramd-next:2443; then
    printf 'moderation accepted a direct backend endpoint\n' >&2
    exit 1
  fi
)

(
  demo_seed_compose_input() {
    printf '%s\n' "$@"
  }
  mapfile -t actual < <(demo_seed_owner_admin_command teagramd create-user --username demo_seed_owner)
  expected=(exec -T --user 0:65532 teagramd /usr/local/bin/teagramd admin create-user --username demo_seed_owner)
  [[ "${actual[*]}" == "${expected[*]}" ]]
)

python3 - "$SCRIPT_DIR/demo-common.sh" <<'PY'
import sys
from pathlib import Path

source = Path(sys.argv[1]).read_text(encoding="utf-8")
for expected in (
    '--project-name teagram-demo',
    'install -d -o 584792 -g 584792 -m 1777 "$turnstile_tmp_dir"',
    'install -d -o root -g root -m 1777 "$haproxy_tmp_dir" "$edge_tmp_dir" "$edge_tailnet_tmp_dir"',
    '[[ "$(stat -c \'%u:%g:%a\' "$turnstile_tmp_dir")" == \'584792:584792:1777\'',
):
    if expected not in source:
        raise SystemExit(f"demo-common.sh: missing /tmp directory ownership guard: {expected}")

for name in (
    "demo_compose_with_file",
    "demo_validation_compose",
    "demo_compose_input",
    "demo_bootstrap_compose",
    "demo_seed_compose",
    "demo_seed_compose_input",
):
    start = source.index(f"{name}() {{")
    end = source.index("\n}", start)
    body = source[start:end]
    if "demo_prepare_runtime_tmp_dirs_for_up \"$@\" || return 1" not in body:
        raise SystemExit(f"demo-common.sh: {name} does not prepare /tmp directories before Compose up")
    if body.index("demo_prepare_runtime_tmp_dirs_for_up") > body.index("docker compose"):
        raise SystemExit(f"demo-common.sh: {name} prepares /tmp directories after Compose")
PY

cat > "$TMP_DIR/demo.env" <<'ENV'
POSTGRES_PASSWORD=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
TG_AUTHKEY_ENC_KEY=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
TG_PUBLIC_LINK_PREFIX=https://demo.teagram.io/
TG_FRAGMENT_LINK_HOST=demo.teagram.io
TG_ADVERTISE_ADDR=demo.teagram.io:443
TG_ADVERTISE_DEMO_GUEST_SIGN_UP=true
TG_DEMO_GENERAL_CHAT_ENABLED=true
TG_WEBSOCKET_LISTEN_ADDR=:2446
TG_WEBSOCKET_ALLOWED_ORIGINS=https://web.teagram.io,https://demo.teagram.io
TG_WEBSOCKET_BROWSER_ONLY=true
TG_LOG_LOGIN_CODES=false
TG_REGISTRATION=open
TG_MAX_FILE_BYTES=16777216
TG_MAX_USER_STORAGE_BYTES=268435456
TG_UPLOADS_DISABLED=false
TEAGRAM_DEMO_BLOB_PATH=/srv/teagram-demo-blobs/data
TEAGRAM_DEMO_TURNSTILE_SITE_KEY=fixture-site-key
ENV
secret_file=/var/lib/teagram-demo/secrets/turnstile-secret-key
printf 'TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE=%s\n' "$secret_file" >> "$TMP_DIR/demo.env"
chmod 0600 "$TMP_DIR/demo.env"

compose=(
  docker compose
  --env-file "$TMP_DIR/demo.env"
  --project-directory "$REPO_ROOT"
  --project-name teagram-demo
  --file "$REPO_ROOT/docker-compose.yml"
  --profile demo
)
TG_UPLOADS_DISABLED=false env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
  -u TG_UPLOAD_MAX_BYTES -u TG_RATE_LIMIT_UPLOAD_BYTES \
  -u TG_TURNSTILE_SIGNIN_ENABLED \
  -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE \
  "${compose[@]}" config --format json > "$TMP_DIR/target.json"
jq -e '.services.postgres.healthcheck.test == ["CMD-SHELL", "pg_isready -h 127.0.0.1 -U postgres -d teagram"]' \
  "$TMP_DIR/target.json" >/dev/null || {
  printf 'demo Postgres readiness must use TCP, not the temporary initdb Unix socket\n' >&2
  exit 1
}
env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
  -u TG_TURNSTILE_SIGNIN_ENABLED \
  -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE \
  "${compose[@]}" --profile local config --format json > "$TMP_DIR/local.json"
jq -e '.services["local-postgres"].healthcheck.test == ["CMD-SHELL", "pg_isready -h 127.0.0.1 -U postgres -d teagram"]' \
  "$TMP_DIR/local.json" >/dev/null || {
  printf 'local Postgres readiness must use TCP, not the temporary initdb Unix socket\n' >&2
  exit 1
}
jq -e '
  .services.teagramd.environment.TG_FRAGMENT_LINK_HOST == "demo.teagram.io"
  and .services["teagramd-next"].environment.TG_FRAGMENT_LINK_HOST == "demo.teagram.io"
' "$TMP_DIR/target.json" >/dev/null || {
  printf 'root demo servers must use the configured fragment-link host\n' >&2
  exit 1
}
jq -e \
  --arg secretFile "$secret_file" \
  --arg haproxyConfigHash "$TEAGRAM_DEMO_HAPROXY_CONFIG_SHA256" \
  --arg tmpRoot "$REPO_ROOT/.state/teagram-demo/tmp" '
  .name == "teagram-demo"
  and (.services | keys | sort) == ["edge", "haproxy", "migrate", "postgres", "teagramd", "teagramd-next", "turnstile-egress"]
  and ((.services.teagramd.ports // []) | length) == 0
  and ((.services.edge.ports | length) == 1)
  and .services.edge.ports[0].host_ip == "127.0.0.1"
  and (.services.edge.ports[0].published | tostring) == "8080"
  and (.services | to_entries | map(.value.ports // []) | add | map(.published | tostring) | index("2443")) == null
  and ((.services.haproxy.ports // []) | length) == 0
  and .services.haproxy.platform == "linux/amd64"
  and .services.haproxy.image == "mirror.gcr.io/library/haproxy:3.2-alpine@sha256:51f173c6825753d9e3a888b1004a1c2cb730936cc9178730a5c555246bd161a2"
  and .services.haproxy.labels["com.teagram.demo.haproxy-config-sha256"] == $haproxyConfigHash
  and any(.services.haproxy.volumes[]; .type == "bind" and .source == ($tmpRoot + "/haproxy") and .target == "/tmp" and (.read_only // false) == false and .bind.create_host_path == false)
  and any(.services.haproxy.volumes[]; (.source | endswith("/.state/teagram-demo/haproxy-config")) and .target == "/usr/local/etc/haproxy" and .read_only)
  and .services.haproxy.networks.backend.ipv4_address == "198.18.130.2"
  and .services.haproxy.healthcheck.test[-1] == "http://127.0.0.1:8404/healthz"
  and .services.edge.depends_on.haproxy.condition == "service_healthy"
  and .services.edge.entrypoint == ["nginx", "-c", "/etc/nginx/demo/nginx.conf", "-g", "daemon off;"]
  and (.services.edge.labels // {}) == {}
  and any(.services.edge.volumes[]; .type == "bind" and .source == ($tmpRoot + "/edge") and .target == "/tmp" and (.read_only // false) == false and .bind.create_host_path == false)
  and any(.services.edge.volumes[]; (.source | endswith("/deploy/teagram-demo/nginx-config")) and .target == "/etc/nginx/demo" and .read_only)
  and any(.services.edge.volumes[]; (.source | endswith("/.state/teagram-demo/public-client")) and .target == "/usr/share/nginx/html/.well-known/teagramd" and .read_only)
  and (.services.teagramd.networks | keys) == ["backend"]
  and .services.teagramd.networks.backend.ipv4_address == "198.18.130.253"
  and .services["teagramd-next"].networks.backend.ipv4_address == "198.18.130.251"
  and .services.teagramd.environment.HTTPS_PROXY == "http://turnstile-egress:3128"
  and .services.teagramd.environment.HTTP_PROXY == "http://turnstile-egress:3128"
  and .services.teagramd.environment.NO_PROXY == "localhost,127.0.0.1,postgres,teagramd,teagramd-next"
  and .services.teagramd.depends_on["turnstile-egress"].condition == "service_healthy"
  and .services["turnstile-egress"].platform == "linux/amd64"
  and .services["turnstile-egress"].image == "mirror.gcr.io/ubuntu/squid:7.2-26.04_edge@sha256:f6843088c0eab9e63ecb8a1c215d939cd97d0370611bb2bdb65c4a8e48b3c3eb"
  and any(.services["turnstile-egress"].volumes[]; .type == "bind" and .source == ($tmpRoot + "/turnstile-egress") and .target == "/tmp" and (.read_only // false) == false and .bind.create_host_path == false)
  and (.services["turnstile-egress"].ports // [] | length) == 0
  and .services["turnstile-egress"].networks.backend.ipv4_address == "198.18.130.252"
  and .services["turnstile-egress"].networks.egress.gw_priority == 1
  and (.services["turnstile-egress"].networks | keys | sort) == ["backend", "egress"]
  and .services["turnstile-egress"].healthcheck.test == ["CMD", "/usr/bin/pebble", "health"]
  and any(.services["turnstile-egress"].volumes[]; .target == "/var/lib/pebble/default/layers/002-demo-health.yaml" and .read_only)
  and ([.services[] | .tmpfs[]? | select(startswith("/tmp"))] | length == 0)
  and any(.services["turnstile-egress"].tmpfs[]; startswith("/run:"))
  and any(.services["turnstile-egress"].tmpfs[]; startswith("/var/log/squid:"))
  and any(.services["turnstile-egress"].tmpfs[]; startswith("/var/spool/squid:"))
  and .networks.egress.internal != true
  and .services["turnstile-egress"].logging.options["max-size"] == "10m"
  and .services["turnstile-egress"].logging.options["max-file"] == "3"
  and (.services.teagramd.networks | keys) == ["backend"]
  and .networks.backend.internal == true
  and .networks.backend.ipam.config[0].subnet == "198.18.130.0/24"
  and .networks.backend.ipam.config[0].ip_range == "198.18.130.128/26"
  and .services["edge-tailnet"] == null
  and .services.teagramd.environment.TG_WEBSOCKET_ALLOWED_ORIGINS == "https://web.teagram.io,https://demo.teagram.io"
  and .services["teagramd-next"].environment.TG_WEBSOCKET_ALLOWED_ORIGINS == "https://web.teagram.io,https://demo.teagram.io"
  and (.services.edge.networks | keys | sort) == ["backend", "edge"]
  and .services.teagramd.environment.TG_REGISTRATION == "open"
  and .services.teagramd.environment.TG_WELCOME_CHANNEL == "teagramdemowelcome"
  and .services["teagramd-next"].environment.TG_WELCOME_CHANNEL == "teagramdemowelcome"
  and .services.teagramd.environment.TG_RATE_LIMIT_KEY_EXCHANGE_IP_TAILNET == "20"
  and .services["teagramd-next"].environment.TG_RATE_LIMIT_KEY_EXCHANGE_IP_TAILNET == "20"
  and .services.teagramd.environment.TG_TURNSTILE_SIGNIN_ENABLED == "false"
  and .services["teagramd-next"].environment.TG_TURNSTILE_SIGNIN_ENABLED == "false"
  and .services.teagramd.environment.TG_STICKER_IMPORT == "off"
  and .services["teagramd-next"].environment.TG_STICKER_IMPORT == "off"
  and .services.teagramd.environment.TG_ADVERTISE_DEMO_GUEST_SIGN_UP == "true"
  and .services["teagramd-next"].environment.TG_ADVERTISE_DEMO_GUEST_SIGN_UP == "true"
  and .services.teagramd.environment.TG_DEMO_GENERAL_CHAT_ENABLED == "true"
  and .services["teagramd-next"].environment.TG_DEMO_GENERAL_CHAT_ENABLED == "true"
  and .services.teagramd.environment.GOMAXPROCS == "1"
  and .services.teagramd.environment.GOMEMLIMIT == "320MiB"
  and (.services.teagramd.mem_limit | tostring) == "469762048"
  and (.services["teagramd-next"].mem_limit | tostring) == "469762048"
  and .services.teagramd.environment.TG_LOG_LOGIN_CODES == "false"
  and .services.teagramd.environment.TG_LOG_AUTH_KEY_UNBINDS == "true"
  and .services["teagramd-next"].environment.TG_LOG_AUTH_KEY_UNBINDS == "true"
  and .services.teagramd.environment.TG_MAX_FILE_BYTES == "16777216"
  and .services.teagramd.environment.TG_MAX_USER_STORAGE_BYTES == "268435456"
  and .services.teagramd.environment.TG_UPLOAD_MAX_BYTES == "512000"
  and .services.teagramd.environment.TG_RATE_LIMIT_UPLOAD_BYTES == "20971520"
  and .services.teagramd.environment.TG_UPLOADS_DISABLED == "false"
  and .services["teagramd-next"].environment.TG_UPLOAD_MAX_BYTES == "512000"
  and .services["teagramd-next"].environment.TG_RATE_LIMIT_UPLOAD_BYTES == "20971520"
  and .services["teagramd-next"].environment.TG_UPLOADS_DISABLED == "false"
  and .services.teagramd.environment.TG_WEBSOCKET_LISTEN_ADDR == ":2446"
  and .services.teagramd.environment.TG_WEBSOCKET_ALLOWED_ORIGINS == "https://web.teagram.io,https://demo.teagram.io"
  and .services["teagramd-next"].environment.TG_WEBSOCKET_ALLOWED_ORIGINS == "https://web.teagram.io,https://demo.teagram.io"
  and .services.teagramd.environment.TG_WEBSOCKET_BROWSER_ONLY == "true"
  and .services["teagramd-next"].environment.TG_WEBSOCKET_BROWSER_ONLY == "true"
  and .services.teagramd.environment.TG_CLIENT_ADDR_TRUST == "proxy-v2"
  and .services.teagramd.environment.TG_CLIENT_ADDR_PROXY_CIDRS == "198.18.130.2/32"
  and .services.teagramd.environment.TG_TURNSTILE_SITE_KEY == "fixture-site-key"
  and .services.teagramd.environment.TG_TURNSTILE_SECRET_KEY_FILE == "/run/secrets/teagram_demo_turnstile"
  and .services.teagramd.environment.TG_TURNSTILE_TEST_MODE == "false"
  and .services.teagramd.environment.TG_TURNSTILE_HOSTNAMES == "web.teagram.io,demo.teagram.io"
  and .services.teagramd.environment.TG_TURNSTILE_QA_BYPASS_TOKEN_FILE == "/run/secrets/teagram_demo_turnstile_qa_bypass"
  and .services["teagramd-next"].environment.TG_TURNSTILE_TEST_MODE == "false"
  and .services["teagramd-next"].environment.TG_TURNSTILE_HOSTNAMES == "web.teagram.io,demo.teagram.io"
  and .services["teagramd-next"].environment.TG_TURNSTILE_QA_BYPASS_TOKEN_FILE == "/run/secrets/teagram_demo_turnstile_qa_bypass"
  and any(.services.teagramd.secrets[]; .source == "teagram_demo_turnstile_qa_bypass" and .target == "/run/secrets/teagram_demo_turnstile_qa_bypass")
  and any(.services["teagramd-next"].secrets[]; .source == "teagram_demo_turnstile_qa_bypass" and .target == "/run/secrets/teagram_demo_turnstile_qa_bypass")
  and .secrets.teagram_demo_turnstile.file == $secretFile
  and .secrets.teagram_demo_turnstile_qa_bypass.file == "/var/lib/teagram-demo/secrets/turnstile-qa-bypass-token"
  and .services.postgres.environment.PGDATA == "/var/lib/postgresql/18/docker"
  and .services.postgres.healthcheck.test == ["CMD-SHELL", "pg_isready -h 127.0.0.1 -U postgres -d teagram"]
  and .services.postgres.platform == "linux/amd64"
  and .services.postgres.networks.backend.ipv4_address == "198.18.130.3"
  and (.services.postgres.mem_limit | tostring) == "335544320"
  and any(.services.postgres.volumes[]; (.source | endswith("/deploy/teagram-demo/postgresql.conf")) and .target == "/etc/postgresql/postgresql.conf" and .read_only)
  and .services.teagramd.image == "teagramd:local"
  and .services["teagramd-next"].image == "teagramd:local"
  and .services.teagramd.build == null
  and .services["teagramd-next"].build == null
  and (.services.migrate.mem_limit | tostring) == "268435456"
  and (.services.postgres.image | endswith("@sha256:d8703cd7fba306b9fec9268ecedfa8a966846c053036a60e3635791957eb2f66"))
  and .services.migrate.platform == "linux/amd64"
  and (.services.migrate.image | endswith("@sha256:bb21d31eaf260e43513a35b87be575cecf8ab556795aa8c039e7bb3b43bdd3fe"))
  and any(.services.postgres.volumes[]; .target == "/var/lib/postgresql")
  and .volumes.tgblobs.driver == "local"
  and .volumes.tgblobs.driver_opts.type == "none"
  and .volumes.tgblobs.driver_opts.o == "bind"
  and .volumes.tgblobs.driver_opts.device == "/srv/teagram-demo-blobs/data"
' "$TMP_DIR/target.json" >/dev/null

enabled_compose=(
  docker compose
  --env-file "$TMP_DIR/demo.env"
  --project-directory "$REPO_ROOT"
  --project-name teagram-demo
  --file "$REPO_ROOT/docker-compose.yml"
  --file "$SCRIPT_DIR/teagram-dev-tailnet.compose.yaml"
  --profile demo
)
env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
  -u TG_TURNSTILE_SIGNIN_ENABLED \
  -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE \
  -u TEAGRAM_DEV_TAILNET_ENABLED \
  "${enabled_compose[@]}" config --format json > "$TMP_DIR/tailnet-enabled.json"
jq -e \
  --arg tmpRoot "$REPO_ROOT/.state/teagram-demo/tmp" '
  .services["edge-tailnet"] != null
  and (.services["edge-tailnet"].ports | length) == 1
  and .services["edge-tailnet"].ports[0].host_ip == "127.0.0.1"
  and (.services["edge-tailnet"].ports[0].published | tostring) == "8081"
  and (.services["edge-tailnet"].ports[0].target | tostring) == "8081"
  and (.services["edge-tailnet"].networks | keys | sort) == ["backend", "teagram-dev-tailnet"]
  and (.networks["teagram-dev-tailnet"].internal // false) == false
  and .networks["teagram-dev-tailnet"].ipam.config[0].gateway == "198.18.134.1"
  and .networks["teagram-dev-tailnet"].ipam.config[0].subnet == "198.18.134.0/24"
  and .networks["teagram-dev-tailnet"].driver_opts["com.docker.network.bridge.enable_ip_masquerade"] == "false"
  and .services["edge-tailnet"].networks.backend.ipv4_address == null
  and .services.teagramd.environment.TG_WEBSOCKET_ALLOWED_ORIGINS == "https://web.teagram.io,https://demo.teagram.io,https://teagram-dev.tailaa4918.ts.net"
  and .services["teagramd-next"].environment.TG_WEBSOCKET_ALLOWED_ORIGINS == "https://web.teagram.io,https://demo.teagram.io,https://teagram-dev.tailaa4918.ts.net"
  and any(.services["edge-tailnet"].volumes[]; .source == ($tmpRoot + "/edge-tailnet") and .target == "/tmp" and (.read_only // false) == false)
  and any(.services["edge-tailnet"].volumes[]; (.source | endswith("/deploy/teagram-demo/nginx-tailnet.conf")) and .target == "/etc/nginx/tailnet/nginx.conf" and .read_only)
  and any(.services["edge-tailnet"].volumes[]; (.source | endswith("/deploy/teagram-demo/nginx-config")) and .target == "/etc/nginx/demo" and .read_only)
  and any(.services["edge-tailnet"].volumes[]; (.source | endswith("/.state/teagram-demo/public-client")) and .target == "/usr/share/nginx/html/.well-known/teagramd" and .read_only)
  and (([.services | to_entries[] | .value.ports[]?.published | tostring] | sort) == ["8080", "8081"])
' "$TMP_DIR/tailnet-enabled.json" >/dev/null

(
  DEMO_CLIENT_CONFIG_DIR="$TMP_DIR/tailnet-client"
  DEMO_CLIENT_CONFIG="$DEMO_CLIENT_CONFIG_DIR/client"
  DEMO_TAILNET_CLIENT_CONFIG="$DEMO_CLIENT_CONFIG_DIR/client-tailnet"
  mkdir -p "$DEMO_CLIENT_CONFIG_DIR"
  printf '%s\n' '{"server":"demo.teagram.io","autoGuest":true}' > "$DEMO_CLIENT_CONFIG_DIR/teagram-config.json"
  cat > "$DEMO_CLIENT_CONFIG" <<'JSON'
{"version":1,"mtproto":{"endpoint":"demo.teagram.io:443"},"websocket":{"endpoint":"wss://demo.teagram.io/apiws"},"demo":{"guest_sign_up":true}}
JSON
  demo_prepare_tailnet_client_config
  jq -e '
    .version == 1
    and .mtproto.endpoint == "demo.teagram.io:443"
    and .websocket.endpoint == "wss://teagram-dev.tailaa4918.ts.net/apiws"
    and .demo.guest_sign_up == true
  ' "$DEMO_TAILNET_CLIENT_CONFIG" >/dev/null
  jq -e '.server == "teagram-dev.tailaa4918.ts.net" and .autoGuest == true' \
    "$DEMO_CLIENT_CONFIG_DIR/teagram-config-tailnet.json" >/dev/null
  jq -e '.websocket.endpoint == "wss://demo.teagram.io/apiws"' "$DEMO_CLIENT_CONFIG" >/dev/null

  original_tailnet_config=$(cat "$DEMO_TAILNET_CLIENT_CONFIG")
  original_tailnet_bootstrap=$(cat "$DEMO_CLIENT_CONFIG_DIR/teagram-config-tailnet.json")
  if (
    mktemp() { return 1; }
    demo_prepare_tailnet_client_config >/dev/null 2>&1
  ); then
    printf 'tailnet client config accepted a failed temporary-file creation\n' >&2
    exit 1
  fi
  [[ "$(cat "$DEMO_TAILNET_CLIENT_CONFIG")" == "$original_tailnet_config" ]]
  [[ "$(cat "$DEMO_CLIENT_CONFIG_DIR/teagram-config-tailnet.json")" == "$original_tailnet_bootstrap" ]]
  if (
    chmod() { return 1; }
    demo_prepare_tailnet_client_config >/dev/null 2>&1
  ); then
    printf 'tailnet client config accepted a failed chmod\n' >&2
    exit 1
  fi
  [[ "$(cat "$DEMO_TAILNET_CLIENT_CONFIG")" == "$original_tailnet_config" ]]
  [[ "$(cat "$DEMO_CLIENT_CONFIG_DIR/teagram-config-tailnet.json")" == "$original_tailnet_bootstrap" ]]
  [[ -z "$(find "$DEMO_CLIENT_CONFIG_DIR" -maxdepth 1 -name '.client-tailnet.*' -print -quit)" ]]
  [[ -z "$(find "$DEMO_CLIENT_CONFIG_DIR" -maxdepth 1 -name '.teagram-config-tailnet.*' -print -quit)" ]]
)

# shellcheck disable=SC2030,SC2031 # Tailnet enablement is isolated to the test subshells below.
(
  export TEAGRAM_DEV_TAILNET_ENABLED=true
  DEMO_CLIENT_CONFIG_DIR="$TMP_DIR/tailnet-reload-client"
  DEMO_CLIENT_CONFIG="$DEMO_CLIENT_CONFIG_DIR/client"
  DEMO_TAILNET_CLIENT_CONFIG="$DEMO_CLIENT_CONFIG_DIR/client-tailnet"
  DEMO_STATE_DIR="$TMP_DIR/tailnet-reload-state"
  DEMO_TAILNET_ENABLED_FILE="$DEMO_STATE_DIR/tailnet-enabled"
  TAILNET_DOCKER_LOG="$TMP_DIR/tailnet-reload-docker.log"
  TAILNET_DOCKER_STUB_DIR="$TMP_DIR/tailnet-reload-bin"
  mkdir -p "$DEMO_CLIENT_CONFIG_DIR" "$DEMO_STATE_DIR" "$TAILNET_DOCKER_STUB_DIR"
  printf '%s\n' '{"server":"demo.teagram.io","autoGuest":true}' > "$DEMO_CLIENT_CONFIG_DIR/teagram-config.json"
  cat > "$DEMO_CLIENT_CONFIG" <<'JSON'
{"version":1,"websocket":{"endpoint":"wss://demo.teagram.io/apiws"}}
JSON
  cat > "$TAILNET_DOCKER_STUB_DIR/docker" <<'DOCKER'
#!/usr/bin/env bash
set -Eeuo pipefail
printf '%s\n' "$*" >> "$TAILNET_DOCKER_LOG"
if [[ "$1" == compose ]]; then
  case "$*" in
    *' run --rm -T --no-deps --entrypoint nginx edge-tailnet -c /etc/nginx/tailnet/nginx.conf -t'|\
    *' up -d --no-deps edge-tailnet') exit 0 ;;
    *' ps --status running -q edge-tailnet') printf 'tailnet-edge\n' ;;
    *) printf 'unexpected tailnet docker compose invocation: %s\n' "$*" >&2; exit 1 ;;
  esac
elif [[ "$1" == exec && "$2" == tailnet-edge && "$3" == nginx &&
  "$4" == -c && "$5" == /etc/nginx/tailnet/nginx.conf ]]; then
  [[ "$6" == -t || ( "$6" == -s && "$7" == reload ) ]] || {
    printf 'unexpected tailnet nginx invocation: %s\n' "$*" >&2
    exit 1
  }
else
  printf 'unexpected tailnet docker invocation: %s\n' "$*" >&2
  exit 1
fi
DOCKER
  chmod 0755 "$TAILNET_DOCKER_STUB_DIR/docker"
  export TAILNET_DOCKER_LOG
  demo_prepare_runtime_tmp_dirs_for_up() { :; }
  demo_compose_image_ref() { printf 'teagram-demo:test\n'; }
  PATH="$TAILNET_DOCKER_STUB_DIR:$PATH" demo_reload_tailnet_edge
  mapfile -t tailnet_calls < "$TAILNET_DOCKER_LOG"
  [[ "${#tailnet_calls[@]}" == 5 ]]
  [[ "${tailnet_calls[0]}" == compose*"--file $DEMO_TAILNET_COMPOSE_FILE"*' run --rm -T --no-deps --entrypoint nginx edge-tailnet -c /etc/nginx/tailnet/nginx.conf -t' ]]
  [[ "${tailnet_calls[1]}" == compose*' up -d --no-deps edge-tailnet' ]]
  [[ "${tailnet_calls[2]}" == compose*' ps --status running -q edge-tailnet' ]]
  [[ "${tailnet_calls[3]}" == 'exec tailnet-edge nginx -c /etc/nginx/tailnet/nginx.conf -t' ]]
  [[ "${tailnet_calls[4]}" == 'exec tailnet-edge nginx -c /etc/nginx/tailnet/nginx.conf -s reload' ]]
  [[ "$(<"$DEMO_TAILNET_ENABLED_FILE")" == true ]]
  [[ "$(stat -c '%a' "$DEMO_TAILNET_ENABLED_FILE")" == 600 ]]
  unset TEAGRAM_DEV_TAILNET_ENABLED
  [[ "$(demo_tailnet_enabled)" == true ]]
)

# shellcheck disable=SC2030,SC2031 # Maintenance compose state is isolated to this test subshell.
(
  DEMO_STATE_DIR="$TMP_DIR/tailnet-maintenance-state"
  DEMO_TAILNET_ENABLED_FILE="$DEMO_STATE_DIR/tailnet-enabled"
  DEMO_ENV_FILE="$TMP_DIR/demo.env"
  DEMO_COMPOSE_ARGS=(--env-file "$DEMO_ENV_FILE" --project-directory "$REPO_ROOT" --project-name teagram-demo --file "$REPO_ROOT/docker-compose.yml" --profile demo)
  TEAGRAM_DEMO_IMAGE_REF=teagramd:local
  mkdir -p "$DEMO_STATE_DIR"
  demo_persist_tailnet_enabled true
  unset TEAGRAM_DEV_TAILNET_ENABLED
  demo_prepare_runtime_tmp_dirs_for_up() { :; }
  demo_compose config --format json > "$TMP_DIR/tailnet-maintenance-recreate.json"
  jq -e '
    .services["edge-tailnet"] != null
    and .services.teagramd.environment.TG_WEBSOCKET_ALLOWED_ORIGINS == "https://web.teagram.io,https://demo.teagram.io,https://teagram-dev.tailaa4918.ts.net"
    and .services.teagramd.environment.TG_TURNSTILE_HOSTNAMES == "web.teagram.io,demo.teagram.io,teagram-dev.tailaa4918.ts.net"
    and .services["teagramd-next"].environment.TG_TURNSTILE_HOSTNAMES == "web.teagram.io,demo.teagram.io,teagram-dev.tailaa4918.ts.net"
  ' "$TMP_DIR/tailnet-maintenance-recreate.json" >/dev/null
)

# shellcheck disable=SC2031 # Environment overrides are scoped to these test function calls.
(
  demo_tailnet_compose() {
    [[ "$*" == 'ps --status running -q edge-tailnet' ]] || return 1
    if [[ "$MOCK_TAILNET_RUNNING" == true ]]; then
      printf 'tailnet-edge\n'
    fi
  }
  demo_reload_tailnet_edge() {
    MOCK_TAILNET_RUNNING=${TEAGRAM_DEV_TAILNET_ENABLED:-false}
  }

  for previous_state in false true; do
    case "$previous_state" in
      false) requested_state=true ;;
      true) requested_state=false ;;
    esac
    MOCK_TAILNET_RUNNING=$previous_state
    captured_state=$(demo_capture_tailnet_listener_state)
    [[ "$captured_state" == "$previous_state" ]]
    TEAGRAM_DEV_TAILNET_ENABLED="$requested_state" demo_reload_tailnet_edge
    [[ "$MOCK_TAILNET_RUNNING" == "$requested_state" ]]
    demo_restore_tailnet_listener_state "$captured_state"
    [[ "$MOCK_TAILNET_RUNNING" == "$previous_state" ]] || {
      printf 'failed tailnet transition rollback: previous=%s requested=%s actual=%s\n' \
        "$previous_state" "$requested_state" "$MOCK_TAILNET_RUNNING" >&2
      exit 1
    }
  done
)

(
  TEAGRAM_DEV_TAILNET_ENABLED=true
  demo_prepare_client_config_dir() { :; }
  demo_prepare_haproxy_runtime() { :; }
  demo_compose() { cat "$TMP_DIR/tailnet-enabled.json"; }
  demo_render_config "$TMP_DIR/tailnet-production-validated.json"
)

"${compose[@]}" --profile maintenance config --format json > "$TMP_DIR/maintenance.json"
jq -e '
  .services["teagramd-maintenance"].profiles == ["maintenance"]
  and (.services["teagramd-maintenance"].ports // [] | length) == 0
  and (.services["teagramd-maintenance"].networks | keys) == ["backend"]
  and (.services["teagramd-maintenance"].networks.backend | has("ipv4_address") | not)
  and .services["teagramd-maintenance"].environment.TG_WEBSOCKET_BROWSER_ONLY == "true"
  and any(.services["teagramd-maintenance"].volumes[]; .target == "/var/lib/teagramd")
  and any(.services["teagramd-maintenance"].volumes[]; .target == "/run/teagramd/blob-mode" and .read_only)
' "$TMP_DIR/maintenance.json" >/dev/null

EDGE_CONFIG_FIXTURE="$TMP_DIR/restrictive-checkout/deploy/teagram-demo"
(
  umask 077
  mkdir -p "$EDGE_CONFIG_FIXTURE/nginx-config"
  printf '%s\n' 'server {}' > "$EDGE_CONFIG_FIXTURE/nginx-config/nginx.conf"
  printf '%s\n' 'location = /healthz { return 200; }' > "$EDGE_CONFIG_FIXTURE/nginx-config/common-locations.conf"
)
[[ "$(stat -c '%a' "$EDGE_CONFIG_FIXTURE/nginx-config")" == 700 ]]
[[ "$(stat -c '%a' "$EDGE_CONFIG_FIXTURE/nginx-config/nginx.conf")" == 600 ]]
[[ "$(stat -c '%a' "$EDGE_CONFIG_FIXTURE/nginx-config/common-locations.conf")" == 600 ]]
DEMO_SCRIPT_DIR="$EDGE_CONFIG_FIXTURE" demo_prepare_edge_config_permissions
[[ "$(stat -c '%a' "$EDGE_CONFIG_FIXTURE/nginx-config")" == 755 ]]
[[ "$(stat -c '%a' "$EDGE_CONFIG_FIXTURE/nginx-config/nginx.conf")" == 644 ]]
[[ "$(stat -c '%a' "$EDGE_CONFIG_FIXTURE/nginx-config/common-locations.conf")" == 644 ]]

cp -- "$TMP_DIR/demo.env" "$TMP_DIR/demo-signin.env"
printf '%s\n' 'TG_TURNSTILE_SIGNIN_ENABLED=true' >> "$TMP_DIR/demo-signin.env"
env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
  -u TG_TURNSTILE_SIGNIN_ENABLED \
  -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE \
  docker compose --env-file "$TMP_DIR/demo-signin.env" --profile seed \
    --project-directory "$REPO_ROOT" --project-name teagram-demo \
    --file "$REPO_ROOT/docker-compose.yml" --profile demo config --format json > "$TMP_DIR/signin.json"
jq -e '
  .services.haproxy.networks.backend.ipv4_address == "198.18.130.2"
  and ((.services.haproxy.ports // []) | length) == 0
  and .services.teagramd.environment.TG_CLIENT_ADDR_TRUST == "proxy-v2"
  and .services["teagramd-next"].environment.TG_CLIENT_ADDR_TRUST == "proxy-v2"
  and .services["demo-seed"].profiles == ["seed"]
  and (.services["demo-seed"].networks | keys) == ["backend"]
  and (.services["demo-seed"].ports // [] | length) == 0
  and (.services["demo-seed"].secrets // [] | length) == 0
  and any(.services["demo-seed"].volumes[]; .target == "/run/secrets/seed-owner.session" and (.read_only // false) == false)
  and any(.services.haproxy.volumes[]; .target == "/usr/local/etc/haproxy" and .read_only)
  and .services.teagramd.environment.TG_TURNSTILE_SIGNIN_ENABLED == "true"
  and .services["teagramd-next"].environment.TG_TURNSTILE_SIGNIN_ENABLED == "true"
  and .services.teagramd.environment.TG_ADVERTISE_DEMO_GUEST_SIGN_UP == "true"
  and .services["teagramd-next"].environment.TG_ADVERTISE_DEMO_GUEST_SIGN_UP == "true"
  and .services.teagramd.environment.TG_DEMO_GENERAL_CHAT_ENABLED == "true"
  and .services["teagramd-next"].environment.TG_DEMO_GENERAL_CHAT_ENABLED == "true"
' "$TMP_DIR/signin.json" >/dev/null

SEED_VALIDATION_DIR="$TMP_DIR/seed-validation"
mkdir -p "$SEED_VALIDATION_DIR"
cp -- "$SCRIPT_DIR/demo-common.sh" "$SEED_VALIDATION_DIR/demo-common.sh"
cp -- "$SCRIPT_DIR/haproxy.cfg" "$SCRIPT_DIR/render-haproxy-config.py" "$SEED_VALIDATION_DIR/"
cp -R -- "$SCRIPT_DIR/nginx-config" "$SEED_VALIDATION_DIR/nginx-config"
cp -- "$SCRIPT_DIR/seed-demo.sh" "$SEED_VALIDATION_DIR/seed-demo-validation.sh"
set +e
seed_validation_output=$(TG_DEMO_GENERAL_CHAT_ENABLED=true \
  "$SEED_VALIDATION_DIR/seed-demo-validation.sh" --moderate-ban-user --username ab 2>&1)
seed_validation_status=$?
set -e
if [[ "$seed_validation_status" -eq 0 || "$seed_validation_output" != *'deploy/teagram-demo/.env is missing'* ||
  "$seed_validation_output" == *'username must follow signup rules'* ]]; then
  printf 'seed-demo short-handle validation did not reach the production configuration check: %s\n' \
    "$seed_validation_output" >&2
  exit 1
fi

python3 - "$SCRIPT_DIR/test-general-moderation-compose.sh" "$SCRIPT_DIR/wipe-weekly.sh" \
  "$SCRIPT_DIR/test-general-moderation-isolated-compose.sh" "$REPO_ROOT/.github/workflows/ci.yml" <<'PY'
import sys
from pathlib import Path

smoke = Path(sys.argv[1]).read_text(encoding="utf-8")
wipe = Path(sys.argv[2]).read_text(encoding="utf-8")
isolated = Path(sys.argv[3]).read_text(encoding="utf-8")
workflow = Path(sys.argv[4]).read_text(encoding="utf-8")
for expected in (
    '"$SCRIPT_DIR/moderate-general.sh" delete-message "$MODERATION_SMOKE_MESSAGE_ID"',
    '"$SCRIPT_DIR/moderate-general.sh" ban-user ab',
    '--prepare-general-moderation-smoke',
    '--verify-general-moderation-smoke',
    '--cleanup-general-moderation-smoke',
    '--expect-signin-enabled "$PRODUCTION_TURNSTILE_SIGNIN_ENABLED"',
    'PRODUCTION_TURNSTILE_SIGNIN_ENABLED',
    'if length == 1 and (.[0] == "true" or .[0] == "false")',
    'TG_TURNSTILE_SIGNIN_ENABLED=false',
    'TG_CLIENT_ADDR_TRUST=proxy-v2',
    'if trust=$(docker inspect "$server_id" | jq -er',
):
    if expected not in smoke:
        raise SystemExit(f"test-general-moderation-compose.sh: missing production moderation smoke step: {expected}")
if 'TG_TURNSTILE_SIGNIN_ENABLED=true' in smoke:
    raise SystemExit("test-general-moderation-compose.sh: must preserve either configured sign-in Turnstile value")
if 'if [[ "$PRODUCTION_TURNSTILE_SIGNIN_ENABLED" == true ]]' in smoke:
    raise SystemExit("test-general-moderation-compose.sh: signup Turnstile probe must be unconditional")
for required_route in (
    '--verify-general-moderation-smoke',
    '--cleanup-general-moderation-smoke',
):
    if required_route not in smoke or '--endpoint haproxy:2443' not in smoke:
        raise SystemExit("test-general-moderation-compose.sh: moderation verification and cleanup must use HAProxy")
if 'MODERATION_ARGS_FILE' in smoke or 'moderate-general.sh" ban-user ab' not in smoke:
    raise SystemExit("test-general-moderation-compose.sh: must invoke the actual moderation wrapper")
wipe_call = '"$SCRIPT_DIR/test-general-moderation-compose.sh" "$ACTIVE_ENDPOINT" "$MODERATION_SMOKE_MARKER"'
if wipe_call not in wipe:
    raise SystemExit("wipe-weekly.sh: production moderation smoke test is not wired into the wipe flow")
if wipe.index("DELETE FROM rate_limits") > wipe.index(wipe_call) or wipe.index(wipe_call) > wipe.index('demo_compose up -d edge'):
    raise SystemExit("wipe-weekly.sh: moderation smoke must run after private seeding and before public edge startup")
for expected in (
    'run_signin_mode false',
    'run_signin_mode true',
    'TG_DEMO_GENERAL_CHAT_ENABLED=true',
    'export TG_DEMO_GENERAL_CHAT_ENABLED="$general_chat_enabled"',
    'seed_output=$(TG_DEMO_GENERAL_CHAT_ENABLED="$general_chat_enabled"',
    'export TG_DEMO_GENERAL_CHAT_ENABLED=true',
    'ACTIVE_STAGE="bootstrap server identity with sign-in mode $signin_enabled"',
    'bootstrap-identity >/dev/null',
    '--profile maintenance run --rm --no-deps teagramd-maintenance',
    'demo_compose_input --profile maintenance run --rm --no-deps --user 0:65532',
    'test-general-moderation-compose.sh',
    'general moderation smoke verified deleted post and refused banned guest rejoin',
    'general moderation smoke post removed and guest membership restored',
    'production moderation Compose smoke=verified message_deleted=true short_handle_ban=true',
    'moderation cleanup retained its guest session',
):
    if expected not in isolated:
        raise SystemExit(f"isolated moderation Compose test: missing behavior check: {expected}")
if isolated.index('bootstrap-identity') > isolated.index(
    'demo_seed_compose up -d --wait --wait-timeout 120 teagramd'
):
    raise SystemExit("isolated moderation Compose test: identity must be bootstrapped before server startup")
if not (
    isolated.index('TG_DEMO_GENERAL_CHAT_ENABLED=true')
    < isolated.index('demo_require_env\n')
    < isolated.index('export TG_DEMO_GENERAL_CHAT_ENABLED="$general_chat_enabled"')
    < isolated.index('demo_seed_compose up -d --wait --wait-timeout 120 teagramd')
):
    raise SystemExit("isolated moderation Compose test: flag-off mode must override the validated fixture environment")
if not (
    isolated.index('ACTIVE_STAGE="seed with General disabled"')
    < isolated.index('export TG_DEMO_GENERAL_CHAT_ENABLED=true')
    < isolated.index('ACTIVE_STAGE="enable General and restart the private server"')
):
    raise SystemExit("isolated moderation Compose test: flag-off mode must restore General before reseeding")
cleanup = isolated.split('cleanup() {', 1)[1].split('\n}\ntrap cleanup EXIT', 1)[0]
cleanup_guard = 'if [[ -e "$cleanup_path" || -L "$cleanup_path" ]]; then'
cleanup_rmdir = 'rmdir -- "$cleanup_path" 2>/dev/null || rc=1'
if cleanup_guard not in cleanup or cleanup_rmdir not in cleanup:
    raise SystemExit("isolated moderation Compose test: cleanup must tolerate paths already removed")
for cleanup_path in (
    "$SHARED_SECRET_ROOT/secrets/demo-accounts",
    "$SHARED_SECRET_ROOT/secrets",
    "$SHARED_SECRET_ROOT",
):
    if cleanup_path not in cleanup:
        raise SystemExit(f"isolated moderation Compose test: cleanup omits {cleanup_path}")
if 'test-general-moderation-isolated-compose.sh' not in workflow:
    raise SystemExit("CI Compose job does not run the isolated General moderation smoke")
PY
python3 "$SCRIPT_DIR/test-haproxy-config-renderer.py"

(
  demo_compose() {
    cat "$TMP_DIR/target.json"
  }
  demo_compose_with_file() {
    docker compose --project-directory "$REPO_ROOT" --project-name teagram-demo \
      --file "$1" --profile demo "${@:2}"
  }
  LEGACY_SOURCE_HASH=$(printf 'legacy nginx config fixture\n' | sha256sum | awk '{print $1}')
  LEGACY_HASH=$(demo_edge_legacy_compose_hash "$LEGACY_SOURCE_HASH")
  [[ "$LEGACY_HASH" =~ ^[0-9a-f]{64}$ ]] || {
    printf 'normalized legacy edge Compose file did not produce a valid hash\n' >&2
    exit 1
  }
)

(
  MOCK_TARGET_HASH=$(printf 'target config' | sha256sum | awk '{print $1}')
  MOCK_OTHER_HASH=$(printf 'changed config' | sha256sum | awk '{print $1}')
  MOCK_LIVE_HASH=$MOCK_TARGET_HASH
  MOCK_HAPROXY_SOURCE_HASH=$TEAGRAM_DEMO_HAPROXY_CONFIG_SHA256
  MOCK_PREVIOUS_SHA=1111111111111111111111111111111111111111
  MOCK_LEGACY_SOURCE_HASH=$(printf 'legacy nginx config fixture\n' | sha256sum | awk '{print $1}')
  MOCK_LIVE_EDGE_SOURCE_HASH=$MOCK_LEGACY_SOURCE_HASH
  MOCK_MOUNT_LAYOUT=directory
  MOCK_EDGE_DRIFT=none
  MOCK_CURRENT_RENDER="$TMP_DIR/current-edge-render.json"

  git() {
    if [[ "$1" == -C && "$2" == "$DEMO_REPO_ROOT" && "$3" == show &&
      "$4" == "$MOCK_PREVIOUS_SHA:deploy/teagram-demo/nginx.conf" ]]; then
      printf 'legacy nginx config fixture\n'
    else
      return 1
    fi
  }

  demo_compose() {
    if [[ "$1" == ps && "$2" == -q ]]; then
      printf 'proxy-container\n'
    elif [[ "$1" == config && "$2" == --hash && "$3" == "$MOCK_SERVICE" ]]; then
      printf '%s %s\n' "$3" "$MOCK_TARGET_HASH"
    elif [[ "$1" == config && "$2" == --format && "$3" == json ]]; then
      if [[ "$MOCK_EDGE_DRIFT" == none ]]; then
        tee "$MOCK_CURRENT_RENDER" < "$TMP_DIR/target.json"
      else
        jq --arg drift "$MOCK_EDGE_DRIFT" '
          if $drift == "image" then .services.edge.image += "-drift"
          elif $drift == "port" then .services.edge.ports[0].published = "18080"
          elif $drift == "network" then .services.edge.networks.edge.aliases = ["drift"]
          elif $drift == "resources" then .services.edge.mem_limit = ((.services.edge.mem_limit | tonumber) + 1048576)
          else error("unknown edge drift fixture") end
        ' "$TMP_DIR/target.json" | tee "$MOCK_CURRENT_RENDER"
      fi
    else
      return 1
    fi
  }
  demo_compose_with_file() {
    docker compose --file "$1" --profile demo "${@:2}"
  }
  docker() {
    if [[ "$1" == compose ]]; then
      local config_file=
      local -a args=("$@")
      local index
      for ((index = 1; index < ${#args[@]}; index++)); do
        if [[ "${args[index]}" == --file ]]; then
          config_file="${args[index + 1]}"
          break
        fi
      done
      [[ -f "$config_file" && "${args[-3]} ${args[-2]} ${args[-1]}" == 'config --hash edge' ]] || return 1
      # shellcheck disable=SC2031 # This stub is exercised with an isolated state-directory override.
      jq -e \
        --slurpfile current "$MOCK_CURRENT_RENDER" \
        --arg legacyFile "$DEMO_SCRIPT_DIR/nginx.conf" \
        --arg discoveryDir "$DEMO_STATE_DIR/public-client" \
        --arg legacySourceHash "$MOCK_LEGACY_SOURCE_HASH" '
          .services.edge as $normalized
          | $current[0].services.edge as $desired
          | $normalized.entrypoint == ["nginx", "-g", "daemon off;"]
            and ($normalized.labels == (($desired.labels // {}) + {
              "com.teagram.demo.edge-config-sha256": $legacySourceHash
            }))
            and $normalized.image == $desired.image
            and $normalized.ports == $desired.ports
            and $normalized.networks == $desired.networks
            and $normalized.mem_limit == $desired.mem_limit
            and $normalized.memswap_limit == $desired.memswap_limit
            and $normalized.cpus == $desired.cpus
            and $normalized.pids_limit == $desired.pids_limit
            and any($normalized.volumes[]; .type == "bind" and .source == $legacyFile and
              .target == "/etc/nginx/nginx.conf" and .read_only)
            and all($normalized.volumes[]; .target != "/etc/nginx/demo")
            and any($normalized.volumes[]; .source == $discoveryDir and
              .target == "/usr/share/nginx/html/.well-known/teagramd" and .read_only)
        ' "$config_file" >/dev/null || return 1
      jq -c '.services.edge' "$config_file" | sha256sum | awk '{print "edge", $1}'
      return
    fi
    [[ "$1" == inspect && "$2" == --format ]] || return 1
    case "$3" in
      *com.docker.compose.config-hash*) printf '%s\n' "$MOCK_LIVE_HASH" ;;
      *com.teagram.demo.haproxy-config-sha256*) printf '%s\n' "$MOCK_HAPROXY_SOURCE_HASH" ;;
      *com.teagram.demo.edge-config-sha256*) printf '%s\n' "$MOCK_LIVE_EDGE_SOURCE_HASH" ;;
      *'.Mounts'*)
        if [[ "$MOCK_MOUNT_LAYOUT" == directory ]]; then
          printf 'bind|%s/nginx-config|/etc/nginx/demo\n' "$DEMO_SCRIPT_DIR"
        elif [[ "$MOCK_MOUNT_LAYOUT" == legacy ]]; then
          printf 'bind|%s/nginx.conf|/etc/nginx/nginx.conf\n' "$DEMO_SCRIPT_DIR"
        else
          printf 'bind|/unexpected/path|/etc/nginx/other\n'
        fi
        ;;
      *) return 1 ;;
    esac
  }

  MOCK_SERVICE=haproxy
  demo_require_proxy_configuration_current haproxy "$TEAGRAM_DEMO_HAPROXY_CONFIG_SHA256"
  MOCK_LIVE_HASH=$MOCK_OTHER_HASH
  if demo_require_proxy_configuration_current haproxy "$TEAGRAM_DEMO_HAPROXY_CONFIG_SHA256" >/dev/null 2>&1; then
    printf '%s\n' 'haproxy accepted a stale Compose hash' >&2
    exit 1
  fi
  MOCK_LIVE_HASH=$MOCK_TARGET_HASH
  MOCK_HAPROXY_SOURCE_HASH=$MOCK_OTHER_HASH
  if demo_require_proxy_configuration_current haproxy "$TEAGRAM_DEMO_HAPROXY_CONFIG_SHA256" >/dev/null 2>&1; then
    printf '%s\n' 'haproxy accepted a stale source configuration hash' >&2
    exit 1
  fi

  MOCK_SERVICE=edge
  MOCK_HAPROXY_SOURCE_HASH=$TEAGRAM_DEMO_HAPROXY_CONFIG_SHA256
  demo_require_proxy_configuration_current edge
  MOCK_LIVE_HASH=$MOCK_OTHER_HASH
  if demo_require_proxy_configuration_current edge >/dev/null 2>&1; then
    printf '%s\n' 'edge accepted a stale Compose hash with the new mount layout' >&2
    exit 1
  fi
  MOCK_LIVE_HASH=$MOCK_OTHER_HASH
  MOCK_MOUNT_LAYOUT=legacy
  if demo_require_proxy_configuration_current edge >/dev/null 2>&1; then
    printf '%s\n' 'edge accepted a legacy mount without deployment migration permission' >&2
    exit 1
  fi
  MOCK_LEGACY_HASH=$(demo_edge_legacy_compose_hash "$MOCK_LEGACY_SOURCE_HASH")
  MOCK_LIVE_HASH=$MOCK_LEGACY_HASH
  demo_require_proxy_configuration_current edge "" 1 "$MOCK_PREVIOUS_SHA"
  MOCK_LIVE_EDGE_SOURCE_HASH=$MOCK_OTHER_HASH
  if demo_require_proxy_configuration_current edge "" 1 "$MOCK_PREVIOUS_SHA" >/dev/null 2>&1; then
    printf '%s\n' 'edge accepted a mismatched legacy source configuration hash' >&2
    exit 1
  fi
  MOCK_LIVE_EDGE_SOURCE_HASH=$MOCK_LEGACY_SOURCE_HASH
  MOCK_LIVE_HASH=$MOCK_OTHER_HASH
  if demo_require_proxy_configuration_current edge "" 1 "$MOCK_PREVIOUS_SHA" >/dev/null 2>&1; then
    printf '%s\n' 'edge accepted unrelated Compose drift through legacy migration' >&2
    exit 1
  fi
  MOCK_LIVE_HASH=$MOCK_LEGACY_HASH
  for MOCK_EDGE_DRIFT in image port network resources; do
    if demo_require_proxy_configuration_current edge "" 1 "$MOCK_PREVIOUS_SHA" >/dev/null 2>&1; then
      printf 'edge accepted %s drift through legacy migration\n' "$MOCK_EDGE_DRIFT" >&2
      exit 1
    fi
  done
)

(
  MIGRATION_TEST_DIR="$TMP_DIR/proxy-tmpfs-migration"
  mkdir -p "$MIGRATION_TEST_DIR/state"
  MIGRATION_CALLS="$MIGRATION_TEST_DIR/calls"
  MIGRATION_PREVIOUS_SHA=1111111111111111111111111111111111111111
  MIGRATION_PREVIOUS_COMPOSE="$SCRIPT_DIR/testdata/proxy-tmpfs.fixture"
  MIGRATION_FAIL_SERVICE=
  MIGRATION_BAD_BIND_SERVICE=
  MIGRATION_EGRESS_CHANGED=0
  MIGRATION_FAIL_HEALTH=0
  MIGRATION_EDGE_LAYOUT=directory
  MIGRATION_EDGE_SOURCE_HASH=$(printf 'legacy nginx config fixture\n' | sha256sum | awk '{print $1}')
  DEMO_PROXY_TMPFS_LEGACY_COMPOSE=
  DEMO_PROXY_TMPFS_ATTEMPTED=()

  migration_hash() {
    local -a files=(--file "$1")
    if [[ "$1" != "$MIGRATION_PREVIOUS_COMPOSE" ]]; then
      files+=(--profile demo)
    fi
    docker compose --env-file "$TMP_DIR/demo.env" --project-directory "$REPO_ROOT" \
      --project-name teagram-demo "${files[@]}" config --hash "$2" | awk '{print $2}'
  }
  for service in turnstile-egress haproxy edge; do
    migration_hash "$MIGRATION_PREVIOUS_COMPOSE" "$service" > "$MIGRATION_TEST_DIR/$service.old"
  migration_hash "$REPO_ROOT/docker-compose.yml" "$service" > "$MIGRATION_TEST_DIR/$service.current"
    printf 'old\n' > "$MIGRATION_TEST_DIR/state/$service"
  done
  : > "$MIGRATION_CALLS"

  demo_compose() {
    if [[ "$*" == 'config --format json' ]]; then
      cat "$TMP_DIR/target.json"
    elif [[ "$1 $2" == 'config --hash' ]]; then
      printf '%s %s\n' "$3" "$(<"$MIGRATION_TEST_DIR/$3.current")"
    elif [[ "$1 $2" == 'ps -q' ]]; then
      printf '%s\n' "$3"
    elif [[ "$1" == up ]]; then
      local service="${!#}"
      printf 'up %s\n' "$service" >> "$MIGRATION_CALLS"
      [[ "$service" != "$MIGRATION_FAIL_SERVICE" ]] || return 1
      printf 'current\n' > "$MIGRATION_TEST_DIR/state/$service"
      [[ "$service" != edge ]] || MIGRATION_EDGE_LAYOUT=directory
    elif [[ "$*" == 'run --rm -T --no-deps --entrypoint nginx edge -c /etc/nginx/demo/nginx.conf -t' ]]; then
      printf 'nginx preflight\n' >> "$MIGRATION_CALLS"
    else
      printf 'unexpected migration Compose call: %s\n' "$*" >&2
      return 1
    fi
  }
  demo_compose_with_file() {
    local file="$1"
    shift
    if [[ "$1 $2" == 'config --hash' ]]; then
      printf '%s %s\n' "$3" "$(migration_hash "$file" "$3")"
    elif [[ "$1" == up ]]; then
      local service="${!#}"
      printf 'rollback %s\n' "$service" >> "$MIGRATION_CALLS"
      printf 'old\n' > "$MIGRATION_TEST_DIR/state/$service"
      [[ "$service" != edge || "${MIGRATION_ORIGINAL_EDGE_LAYOUT:-directory}" != legacy ]] || MIGRATION_EDGE_LAYOUT=legacy
    else
      return 1
    fi
  }
  docker() {
    if [[ "$1" == compose ]]; then
      command docker "$@"
      return
    fi
    if [[ "$1" == exec && "$3" == nginx ]]; then
      printf 'nginx check\n' >> "$MIGRATION_CALLS"
      return
    fi
    if [[ "$*" == 'exec haproxy haproxy -c -f /usr/local/etc/haproxy/haproxy.cfg' ]]; then
      printf 'haproxy preflight\n' >> "$MIGRATION_CALLS"
      return
    fi
    [[ "$1 $2" == 'inspect --format' ]] || return 1
    local format="$3" service="$4" state
    state=$(<"$MIGRATION_TEST_DIR/state/$service")
    case "$format" in
      *com.docker.compose.config-hash*)
        if [[ "$state" == drift ]]; then
          printf '%064d\n' 1
        else
          cat "$MIGRATION_TEST_DIR/$service.$state"
        fi ;;
      *com.teagram.demo.haproxy-config-sha256*) printf '%s\n' "$TEAGRAM_DEMO_HAPROXY_CONFIG_SHA256" ;;
      *com.teagram.demo.edge-config-sha256*) printf '%s\n' "$MIGRATION_EDGE_SOURCE_HASH" ;;
      *HostConfig.Tmpfs*)
        if [[ "$state" == old ]]; then printf '{"/tmp":"fixture"}\n'; else printf 'null\n'; fi ;;
      *'.Mounts'*)
        if [[ "$format" == *'{{range'* ]]; then
          if [[ "$MIGRATION_EDGE_LAYOUT" == legacy ]]; then
            printf 'bind|%s/nginx.conf|/etc/nginx/nginx.conf\n' "$DEMO_SCRIPT_DIR"
          else
            printf 'bind|%s/nginx-config|/etc/nginx/demo\n' "$DEMO_SCRIPT_DIR"
          fi
        elif [[ "$state" == old ]]; then
          printf '[]\n'
        else
          # shellcheck disable=SC2031 # This stub reads the current test's isolated state directory.
          local source="$DEMO_STATE_DIR/tmp/$service"
          [[ "$service" != "$MIGRATION_BAD_BIND_SERVICE" ]] || source="$MIGRATION_TEST_DIR/unexpected"
          jq -n --arg source "$source" '[{Type:"bind",Source:$source,Destination:"/tmp",RW:true}]'
        fi ;;
      *) return 1 ;;
    esac
  }
  git() {
    [[ "$1 $2 $3" == "-C $DEMO_REPO_ROOT show" ]] || return 1
    case "$4" in
      "$MIGRATION_PREVIOUS_SHA:deploy/teagram-demo/turnstile-egress.conf")
        if (( MIGRATION_EGRESS_CHANGED )); then printf 'different configuration\n'; else cat "$SCRIPT_DIR/turnstile-egress.conf"; fi ;;
      "$MIGRATION_PREVIOUS_SHA:deploy/teagram-demo/pebble-health.yaml") cat "$SCRIPT_DIR/pebble-health.yaml" ;;
      "$MIGRATION_PREVIOUS_SHA:deploy/teagram-demo/nginx.conf") printf 'legacy nginx config fixture\n' ;;
      *) return 1 ;;
    esac
  }
  demo_prepare_runtime_tmp_dirs() { printf 'prepare tmp\n' >> "$MIGRATION_CALLS"; }
  demo_prepare_haproxy_runtime() { printf 'prepare haproxy\n' >> "$MIGRATION_CALLS"; }
  demo_haproxy_control() {
    printf 'haproxy %s\n' "$*" >> "$MIGRATION_CALLS"
    (( MIGRATION_FAIL_HEALTH == 0 ))
  }

  demo_migrate_proxy_tmpfs "$MIGRATION_PREVIOUS_SHA" teagramd-next
  for service in turnstile-egress haproxy edge; do
    [[ "$(<"$MIGRATION_TEST_DIR/state/$service")" == current ]]
    [[ "$(migration_hash "$DEMO_PROXY_TMPFS_LEGACY_COMPOSE" "$service")" == "$(<"$MIGRATION_TEST_DIR/$service.old")" ]]
  done
  [[ "$(<"$MIGRATION_CALLS")" == $'prepare tmp\nhaproxy wait-healthy teagramd-next --timeout 60\nprepare haproxy\nhaproxy preflight\nnginx preflight\nup turnstile-egress\nup haproxy\nhaproxy wait-healthy teagramd-next --timeout 60\nup edge\nnginx check' ]]
  demo_require_proxy_configuration_current haproxy "$TEAGRAM_DEMO_HAPROXY_CONFIG_SHA256"
  demo_require_proxy_configuration_current edge

  : > "$MIGRATION_CALLS"
  DEMO_PROXY_TMPFS_ATTEMPTED=()
  demo_migrate_proxy_tmpfs "$MIGRATION_PREVIOUS_SHA" teagramd-next
  [[ ! -s "$MIGRATION_CALLS" && ${#DEMO_PROXY_TMPFS_ATTEMPTED[@]} == 0 ]]

  printf 'old\n' > "$MIGRATION_TEST_DIR/state/haproxy"
  : > "$MIGRATION_CALLS"
  demo_migrate_proxy_tmpfs "$MIGRATION_PREVIOUS_SHA" teagramd-next
  [[ "$(<"$MIGRATION_CALLS")" == $'prepare tmp\nhaproxy wait-healthy teagramd-next --timeout 60\nprepare haproxy\nhaproxy preflight\nup haproxy\nhaproxy wait-healthy teagramd-next --timeout 60' ]]
  demo_restore_proxy_tmpfs
  [[ "$(<"$MIGRATION_TEST_DIR/state/turnstile-egress")" == current &&
    "$(<"$MIGRATION_TEST_DIR/state/haproxy")" == old && "$(<"$MIGRATION_TEST_DIR/state/edge")" == current ]]

  for service in turnstile-egress haproxy edge; do
    printf 'old\n' > "$MIGRATION_TEST_DIR/state/turnstile-egress"
    printf 'old\n' > "$MIGRATION_TEST_DIR/state/haproxy"
    printf 'old\n' > "$MIGRATION_TEST_DIR/state/edge"
    printf 'drift\n' > "$MIGRATION_TEST_DIR/state/$service"
    : > "$MIGRATION_CALLS"
    if demo_migrate_proxy_tmpfs "$MIGRATION_PREVIOUS_SHA" teagramd-next >/dev/null 2>&1; then
      printf 'migration accepted unrelated %s configuration drift\n' "$service" >&2
      exit 1
    fi
    [[ ! -s "$MIGRATION_CALLS" ]]
  done

  for service in turnstile-egress haproxy edge; do printf 'old\n' > "$MIGRATION_TEST_DIR/state/$service"; done
  : > "$MIGRATION_CALLS"
  MIGRATION_EGRESS_CHANGED=1
  if demo_migrate_proxy_tmpfs "$MIGRATION_PREVIOUS_SHA" teagramd-next >/dev/null 2>&1; then
    printf 'migration accepted a changed egress configuration\n' >&2
    exit 1
  fi
  MIGRATION_EGRESS_CHANGED=0
  [[ ! -s "$MIGRATION_CALLS" ]]

  MIGRATION_FAIL_HEALTH=1
  if demo_migrate_proxy_tmpfs "$MIGRATION_PREVIOUS_SHA" teagramd-next >/dev/null 2>&1; then
    printf 'migration accepted an unhealthy active server\n' >&2
    exit 1
  fi
  MIGRATION_FAIL_HEALTH=0
  if grep -q '^up ' "$MIGRATION_CALLS"; then
    printf 'migration recreated a proxy before confirming the active server\n' >&2
    exit 1
  fi

  DEMO_PROXY_TMPFS_ATTEMPTED=()
  MIGRATION_BAD_BIND_SERVICE=turnstile-egress
  if demo_migrate_proxy_tmpfs "$MIGRATION_PREVIOUS_SHA" teagramd-next >/dev/null 2>&1; then
    printf 'migration accepted an unexpected recreated bind mount\n' >&2
    exit 1
  fi
  MIGRATION_BAD_BIND_SERVICE=
  demo_restore_proxy_tmpfs
  [[ "$(<"$MIGRATION_TEST_DIR/state/turnstile-egress")" == old ]]

  for service in turnstile-egress haproxy edge; do printf 'old\n' > "$MIGRATION_TEST_DIR/state/$service"; done
  : > "$MIGRATION_CALLS"
  DEMO_PROXY_TMPFS_ATTEMPTED=()
  MIGRATION_FAIL_SERVICE=haproxy
  if demo_migrate_proxy_tmpfs "$MIGRATION_PREVIOUS_SHA" teagramd-next >/dev/null 2>&1; then
    printf 'migration accepted a failed HAProxy recreation\n' >&2
    exit 1
  fi
  MIGRATION_FAIL_SERVICE=
  demo_restore_proxy_tmpfs
  for service in turnstile-egress haproxy edge; do [[ "$(<"$MIGRATION_TEST_DIR/state/$service")" == old ]]; done
  [[ "$(tail -n 2 "$MIGRATION_CALLS")" == $'rollback turnstile-egress\nrollback haproxy' ]]

  docker compose --env-file "$TMP_DIR/demo.env" --project-directory "$REPO_ROOT" \
    --project-name teagram-demo --file "$MIGRATION_PREVIOUS_COMPOSE" config --format json |
    jq --arg config_dir "$DEMO_SCRIPT_DIR/nginx-config" --arg legacy_file "$DEMO_SCRIPT_DIR/nginx.conf" \
      --arg source_hash "$MIGRATION_EDGE_SOURCE_HASH" '
      .services.edge.entrypoint = ["nginx", "-g", "daemon off;"]
      | .services.edge.labels = {"com.teagram.demo.edge-config-sha256": $source_hash}
      | .services.edge.volumes |= map(if .source == $config_dir and .target == "/etc/nginx/demo"
          then .source = $legacy_file | .target = "/etc/nginx/nginx.conf" else . end)
    ' > "$MIGRATION_TEST_DIR/legacy-file-edge.json"
  migration_hash "$MIGRATION_TEST_DIR/legacy-file-edge.json" edge > "$MIGRATION_TEST_DIR/edge.old"
  for service in turnstile-egress haproxy edge; do printf 'old\n' > "$MIGRATION_TEST_DIR/state/$service"; done
  DEMO_PROXY_TMPFS_ATTEMPTED=()
  MIGRATION_EDGE_LAYOUT=legacy
  MIGRATION_ORIGINAL_EDGE_LAYOUT=legacy
  : > "$MIGRATION_CALLS"
  demo_migrate_proxy_tmpfs "$MIGRATION_PREVIOUS_SHA" teagramd-next
  [[ "$MIGRATION_EDGE_LAYOUT" == directory && "$(<"$MIGRATION_TEST_DIR/state/edge")" == current ]]
  [[ "$(migration_hash "$DEMO_PROXY_TMPFS_LEGACY_COMPOSE" edge)" == "$(<"$MIGRATION_TEST_DIR/edge.old")" ]]
  demo_restore_proxy_tmpfs
  [[ "$MIGRATION_EDGE_LAYOUT" == legacy && "$(<"$MIGRATION_TEST_DIR/state/edge")" == old ]]
)

(
  MOCK_MOUNT_LAYOUT=legacy
  MOCK_EDGE_RECREATE_COUNT=0
  MOCK_EDGE_PRECHECKED=0
  MOCK_EDGE_CONFIG_TESTED=0
  MOCK_EDGE_RELOADED=0
  MOCK_TAILNET_RELOAD=0

  demo_reload_tailnet_edge() {
    ((MOCK_TAILNET_RELOAD += 1))
  }

  demo_compose() {
    if [[ "$*" == 'ps -q edge' ]]; then
      if [[ "$MOCK_MOUNT_LAYOUT" == directory ]]; then
        printf 'refreshed-edge\n'
      else
        printf 'stale-edge\n'
      fi
    elif [[ "$*" == 'up -d --no-deps --force-recreate edge' ]]; then
      MOCK_MOUNT_LAYOUT=directory
      ((MOCK_EDGE_RECREATE_COUNT += 1))
    elif [[ "$*" == 'run --rm -T --no-deps --entrypoint nginx edge -c /etc/nginx/demo/nginx.conf -t' ]]; then
      MOCK_EDGE_PRECHECKED=1
    else
      printf 'unexpected demo_compose invocation: %s\n' "$*" >&2
      return 1
    fi
  }
  docker() {
    if [[ "$1" == inspect && "$2" == --format && "$3" == *'.Mounts'* ]]; then
      if [[ "$MOCK_MOUNT_LAYOUT" == directory ]]; then
        printf 'bind|%s/nginx-config|/etc/nginx/demo\n' "$DEMO_SCRIPT_DIR"
      elif [[ "$MOCK_MOUNT_LAYOUT" == legacy ]]; then
        printf 'bind|%s/nginx.conf|/etc/nginx/nginx.conf\n' "$DEMO_SCRIPT_DIR"
      else
        printf 'bind|/unexpected/path|/etc/nginx/other\n'
      fi
    elif [[ "$1" == exec && "$2" == refreshed-edge && "$3" == nginx && "$4" == -c &&
      "$5" == /etc/nginx/demo/nginx.conf && "$6" == -t ]]; then
      MOCK_EDGE_CONFIG_TESTED=1
    elif [[ "$1" == exec && "$2" == refreshed-edge && "$3" == nginx && "$4" == -c &&
      "$5" == /etc/nginx/demo/nginx.conf && "$6" == -s && "$7" == reload ]]; then
      MOCK_EDGE_RELOADED=1
    else
      printf 'unexpected docker invocation: %s\n' "$*" >&2
      return 1
    fi
  }

  EDGE_CONTAINER_ID=
  demo_reload_edge
  [[ "$EDGE_CONTAINER_ID" == refreshed-edge && "$MOCK_MOUNT_LAYOUT" == directory &&
    "$MOCK_EDGE_PRECHECKED" == 1 && "$MOCK_EDGE_RECREATE_COUNT" == 1 && "$MOCK_EDGE_CONFIG_TESTED" == 1 &&
    "$MOCK_EDGE_RELOADED" == 1 && "$MOCK_TAILNET_RELOAD" == 1 ]] || {
    printf 'edge reload did not migrate the legacy single-file mount before validating it\n' >&2
    exit 1
  }
  demo_reload_edge
  [[ "$MOCK_EDGE_RECREATE_COUNT" == 1 && "$MOCK_TAILNET_RELOAD" == 2 ]] || {
    printf 'edge reload recreated a directory-mounted edge instead of reloading it\n' >&2
    exit 1
  }
  MOCK_MOUNT_LAYOUT=unsupported
  if demo_reload_edge >/dev/null 2>&1; then
    printf 'edge reload recreated an unsupported mount layout\n' >&2
    exit 1
  fi
  [[ "$MOCK_EDGE_RECREATE_COUNT" == 1 && "$MOCK_TAILNET_RELOAD" == 2 ]] || {
    printf 'edge reload recreated a container for a non-migration config change\n' >&2
    exit 1
  }
)

python3 - "$SCRIPT_DIR/render-haproxy-config.py" "$SCRIPT_DIR/haproxy.cfg" "$TMP_DIR" <<'PY'
from pathlib import Path
import subprocess
import sys


renderer = Path(sys.argv[1])
template = Path(sys.argv[2])
output_dir = Path(sys.argv[3])
markers = ("@TEAGRAMD_DISABLED@", "@TEAGRAMD_NEXT_DISABLED@")

for active in ("teagramd", "teagramd-next"):
    destination = output_dir / f"haproxy-{active}.cfg"
    subprocess.run(
        [sys.executable, str(renderer), active, str(template), str(destination)],
        check=True,
    )
    rendered = destination.read_text(encoding="utf-8")
    if any(marker in rendered for marker in markers):
        raise SystemExit(f"HAProxy renderer left an unresolved marker for {active}")

    for slot in ("teagramd", "teagramd-next"):
        slot_lines = [
            line.strip()
            for line in rendered.splitlines()
            if line.strip().startswith(f"server {slot} ")
            or line.strip().startswith(f"server {slot}-mtproto ")
        ]
        if len(slot_lines) != 2:
            raise SystemExit(f"HAProxy renderer did not render both {slot} backends")
        should_be_disabled = slot != active
        if any(line.endswith(" disabled") != should_be_disabled for line in slot_lines):
            raise SystemExit(f"HAProxy renderer selected the wrong {slot} backends for {active}")
PY

(
  demo_prepare_client_config_dir() { :; }
  demo_prepare_haproxy_runtime() { :; }
  demo_compose() { cat "$TMP_DIR/target.json"; }
  demo_render_config "$TMP_DIR/production-validated.json"
)

env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
  -u TG_TURNSTILE_SIGNIN_ENABLED \
  -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE \
  TEAGRAM_DEMO_EDGE_BIND=127.0.0.1:18080 \
  "${compose[@]}" config --format json > "$TMP_DIR/validation.json"
jq -e '
  .services.edge.ports | length == 1
  and .[0].host_ip == "127.0.0.1"
  and (.[0].published | tostring) == "18080"
' "$TMP_DIR/validation.json" >/dev/null

env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
  -u TG_TURNSTILE_SIGNIN_ENABLED \
  -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE \
  "${compose[@]}" --profile maintenance --profile bootstrap config --format json > "$TMP_DIR/bootstrap.json"
jq -e '
  (.services["teagramd-bootstrap"].volumes | map(.target) | sort) == ["/var/lib/teagramd", "/var/lib/teagramd-blobs"]
  and .services["teagramd-bootstrap"].environment.TG_BLOB_DIR == "/var/lib/teagramd-blobs"
  and .services.teagramd.environment.TG_RSA_KEY_PATH == "/var/lib/teagramd/server_key.pem"
  and .services["teagramd-maintenance"].environment.TG_RSA_KEY_PATH == "/var/lib/teagramd/server_key.pem"
  and .services["teagramd-bootstrap"].environment.TG_RSA_KEY_PATH == "/var/lib/teagramd/server_key.pem"
  and .services["teagramd-maintenance"].image == .services.teagramd.image
  and .services["teagramd-bootstrap"].image == .services.teagramd.image
  and ([.services["teagramd-maintenance"].volumes[] | select(.type == "volume" and .source == "tgkey" and .target == "/var/lib/teagramd")] | length == 1)
  and ([.services["teagramd-bootstrap"].volumes[] | select(.type == "volume" and .source == "tgkey" and .target == "/var/lib/teagramd")] | length == 1)
  and (.services["teagramd-maintenance"].profiles | index("maintenance")) != null
  and (.services["teagramd-bootstrap"].profiles | index("bootstrap")) != null
  and .services["teagramd-bootstrap"].environment.HTTP_PROXY == ""
  and .services["teagramd-bootstrap"].environment.HTTPS_PROXY == ""
  and (.services["teagramd-bootstrap"].depends_on | keys) == ["migrate"]
  and .services["teagramd-bootstrap"].environment.TG_CLIENT_ADDR_TRUST == "socket"
  and .services["teagramd-bootstrap"].environment.TG_WELCOME_CHANNEL == "teagramdemowelcome"
  and .services["teagramd-next"].environment.TG_WELCOME_CHANNEL == "teagramdemowelcome"
  and .services["teagramd-bootstrap"].environment.TG_UPLOADS_DISABLED == "false"
  and .services["teagramd-next"].environment.TG_UPLOADS_DISABLED == "false"
  and .services["teagramd-bootstrap"].environment.TG_WEBSOCKET_BROWSER_ONLY == "true"
  and .services["teagramd-next"].environment.TG_WEBSOCKET_BROWSER_ONLY == "true"
  and .services["teagramd-bootstrap"].environment.TG_STICKER_IMPORT == "off"
  and .services["teagramd-next"].environment.TG_STICKER_IMPORT == "off"
  and .services["teagramd-bootstrap"].environment.TG_CLIENT_ADDR_PROXY_CIDRS == ""
  and ((.services["teagramd-bootstrap"].networks.backend.aliases // []) | index("teagramd")) != null
  and .services["teagramd-bootstrap"].environment.TG_TURNSTILE_SITE_KEY == ""
  and .services["teagramd-bootstrap"].environment.TG_TURNSTILE_SECRET_KEY_FILE == ""
  and .services["teagramd-bootstrap"].environment.TG_TURNSTILE_QA_BYPASS_TOKEN_FILE == ""
  and .services["teagramd-bootstrap"].environment.TG_TURNSTILE_SIGNIN_ENABLED == "false"
  and .services["teagramd-next"].environment.TG_TURNSTILE_SIGNIN_ENABLED == "false"
  and .services["teagramd-bootstrap"].environment.TG_RATE_LIMIT_SIGN_UP_IP == "32"
  and .services["teagramd-bootstrap"].environment.TG_RATE_LIMIT_KEY_EXCHANGE_IP == "256"
  and .services["teagramd-bootstrap"].environment.TG_RATE_LIMIT_KEY_EXCHANGE_IP_TAILNET == "256"
  and .services["teagramd-bootstrap"].environment.TG_RATE_LIMIT_KEY_EXCHANGE_IP_WINDOW == "1h"
  and .volumes.tgblobs.driver_opts.device == "/srv/teagram-demo-blobs/data"
' "$TMP_DIR/bootstrap.json" >/dev/null

env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
  -u TG_TURNSTILE_SIGNIN_ENABLED \
  -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE \
  "${compose[@]}" --profile seed config --format json > "$TMP_DIR/seed.json"
jq -e '
  .services["teagramd-seed"].environment.TG_CLIENT_ADDR_TRUST == "socket"
  and .services["teagramd-seed"].environment.TG_WELCOME_CHANNEL == "teagramdemowelcome"
  and .services["teagramd-next-seed"].environment.TG_WELCOME_CHANNEL == "teagramdemowelcome"
  and .services["teagramd-seed"].environment.TG_UPLOADS_DISABLED == "false"
  and .services["teagramd-next-seed"].environment.TG_UPLOADS_DISABLED == "false"
  and .services["teagramd-seed"].environment.TG_WEBSOCKET_BROWSER_ONLY == "true"
  and .services["teagramd-next-seed"].environment.TG_WEBSOCKET_BROWSER_ONLY == "true"
  and .services["teagramd-seed"].environment.TG_STICKER_IMPORT == "off"
  and .services["teagramd-next-seed"].environment.TG_STICKER_IMPORT == "off"
  and .services["teagramd-seed"].environment.TG_CLIENT_ADDR_PROXY_CIDRS == ""
  and .services["teagramd-seed"].environment.HTTP_PROXY == ""
  and .services["teagramd-seed"].environment.HTTPS_PROXY == ""
  and (.services["teagramd-seed"].depends_on | keys) == ["migrate"]
  and ((.services["teagramd-seed"].networks.backend.aliases // []) | index("teagramd")) != null
  and ((.services["teagramd-next-seed"].networks.backend.aliases // []) | index("teagramd-next")) != null
  and .services["teagramd-seed"].environment.TG_TURNSTILE_SITE_KEY == ""
  and .services["teagramd-seed"].environment.TG_TURNSTILE_SECRET_KEY_FILE == ""
  and .services["teagramd-seed"].environment.TG_TURNSTILE_QA_BYPASS_TOKEN_FILE == ""
  and .services["teagramd-next-seed"].environment.TG_TURNSTILE_QA_BYPASS_TOKEN_FILE == ""
  and .services["teagramd-seed"].environment.TG_TURNSTILE_SIGNIN_ENABLED == "false"
  and .services["teagramd-next-seed"].environment.TG_TURNSTILE_SIGNIN_ENABLED == "false"
  and .services["teagramd-seed"].environment.TG_RATE_LIMIT_SIGN_UP_IP == "32"
  and .services["teagramd-seed"].environment.TG_RATE_LIMIT_SIGN_UP_IP_WINDOW == "1h"
  and .services["teagramd-seed"].environment.TG_RATE_LIMIT_SEND_CODE_IP == "256"
  and .services["teagramd-seed"].environment.TG_RATE_LIMIT_SEND_CODE_IP_PHONES == "32"
  and .services["teagramd-seed"].environment.TG_RATE_LIMIT_GET_PASSWORD_IP == "256"
  and .services["teagramd-seed"].environment.TG_RATE_LIMIT_KEY_EXCHANGE_IP == "256"
  and .services["teagramd-seed"].environment.TG_RATE_LIMIT_KEY_EXCHANGE_IP_TAILNET == "256"
  and .services["teagramd-seed"].environment.TG_RATE_LIMIT_KEY_EXCHANGE_IP_WINDOW == "1h"
  and .services["teagramd-next-seed"].environment.TG_RATE_LIMIT_KEY_EXCHANGE_IP == "256"
  and .services["teagramd-next-seed"].environment.TG_RATE_LIMIT_KEY_EXCHANGE_IP_TAILNET == "256"
  and .services["teagramd-next-seed"].environment.TG_RATE_LIMIT_KEY_EXCHANGE_IP_WINDOW == "1h"
  and .services["teagramd-seed"].environment.TG_RATE_LIMIT_SEND == "0"
' "$TMP_DIR/seed.json" >/dev/null

env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
  -u TG_TURNSTILE_SIGNIN_ENABLED \
  -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE \
  "${compose[@]}" --profile seed config --format json > "$TMP_DIR/seed-profile.json"
jq -e '
  .services["demo-seed"].profiles == ["seed"]
  and .services["demo-seed"].image == "teagramd:local"
  and .services["demo-seed"].entrypoint == ["/usr/local/bin/demo-seed"]
  and .services["demo-seed"].user == "0:0"
  and .services["demo-seed"].read_only == true
  and .services["demo-seed"].cap_drop == ["ALL"]
  and .services["demo-seed"].security_opt == ["no-new-privileges:true"]
  and (.services["demo-seed"].networks | keys) == ["backend"]
  and (.services["demo-seed"].ports // [] | length) == 0
  and .services["demo-seed"].environment.GOMAXPROCS == "1"
  and .services["demo-seed"].environment.GOMEMLIMIT == "192MiB"
  and (.services["demo-seed"].secrets // [] | length) == 0
  and any(.services["demo-seed"].volumes[]; .target == "/run/teagram-demo/client.json" and .read_only)
  and any(.services["demo-seed"].volumes[]; .target == "/run/secrets/seed-owner-password" and .read_only)
  and any(.services["demo-seed"].volumes[]; .target == "/run/secrets/seed-owner.session" and (.read_only // false) == false)
  and any(.services["demo-seed"].volumes[]; .target == "/run/secrets/demo-accounts" and (.read_only // false) == false)
  and .services["demo-probe"].read_only == true
  and (.services["demo-probe"].volumes | length) == 1
  and .services["demo-probe"].volumes[0].target == "/run/teagram-demo/client.json"
  and (.services["demo-probe"].volumes[0].read_only == true)
  and (.services["demo-probe"].secrets | map(.source) | sort) == ["teagram_demo_turnstile_qa_bypass"]
  and .services["demo-probe"].secrets[0].target == "/run/secrets/teagram_demo_turnstile_qa_bypass"
  and .services["demo-probe"].environment.GOMAXPROCS == "1"
  and .services["demo-probe"].environment.GOMEMLIMIT == "192MiB"
  and (.services["demo-probe"].networks | keys) == ["backend"]
  and .services["demo-probe"].networks.backend.ipv4_address == "198.18.130.4"
  and .networks.backend.ipam.config[0].ip_range == "198.18.130.128/26"
' "$TMP_DIR/seed-profile.json" >/dev/null

env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
  -u TG_TURNSTILE_SIGNIN_ENABLED \
  -u TEAGRAM_DEMO_TURNSTILE_SITE_KEY -u TEAGRAM_DEMO_TURNSTILE_SECRET_KEY_FILE \
  "${compose[@]}" --profile activity config --format json > "$TMP_DIR/activity-profile.json"
jq -e '
  .services["demo-activity"].profiles == ["activity"]
  and .services["demo-activity"].image == "teagramd:local"
  and .services["demo-activity"].entrypoint == ["/usr/local/bin/demo-seed"]
  and .services["demo-activity"].user == "0:0"
  and .services["demo-activity"].read_only == true
  and .services["demo-activity"].cap_drop == ["ALL"]
  and .services["demo-activity"].security_opt == ["no-new-privileges:true"]
  and (.services["demo-activity"].networks | keys) == ["backend"]
  and (.services["demo-activity"].ports // [] | length) == 0
  and .services["demo-activity"].environment.GOMAXPROCS == "1"
  and .services["demo-activity"].environment.GOMEMLIMIT == "192MiB"
  and (.services["demo-activity"].secrets // [] | length) == 0
  and any(.services["demo-activity"].volumes[]; .target == "/run/teagram-demo/client.json" and .read_only)
  and any(.services["demo-activity"].volumes[]; .target == "/var/lib/teagram-demo-activity" and (.read_only // false) == false)
' "$TMP_DIR/activity-profile.json" >/dev/null

python3 - "$SCRIPT_DIR/install-activity.sh" "$SCRIPT_DIR/run-activity.sh" \
  "$SCRIPT_DIR/wipe-weekly.sh" "$SCRIPT_DIR/install-weekly-wipe.sh" \
  "$SCRIPT_DIR/demo-cron.sh" "$SCRIPT_DIR/activity-guards.sh" <<'PY'
from pathlib import Path
import sys


installer = Path(sys.argv[1]).read_text(encoding="utf-8")
runner = Path(sys.argv[2]).read_text(encoding="utf-8")
wipe = Path(sys.argv[3]).read_text(encoding="utf-8")
weekly_installer = Path(sys.argv[4]).read_text(encoding="utf-8")
cron = Path(sys.argv[5]).read_text(encoding="utf-8")
guards = Path(sys.argv[6]).read_text(encoding="utf-8")


def assert_text_order(text: str, name: str, fragments: list[str]) -> None:
    positions = [text.find(fragment) for fragment in fragments]
    if any(position < 0 for position in positions) or positions != sorted(positions):
        raise SystemExit(f"{name}: safety steps are missing or out of order")


for name, text, fragments in [
    ("activity installer", installer, [
        "demo_cron_require_daemon",
        "demo_cron_require_utc",
        "demo_cron_install_entry activity '*/10 * * * *'",
        'demo_wipe_lock_prepare "$WIPE_LOCK" 0',
        'demo_wipe_lock_prepare "$LEGACY_ACTIVITY_LOCK" 0',
    ]),
    ("weekly wipe installer", weekly_installer, [
        'source "$SCRIPT_DIR/deploy-target.sh"',
        "demo_select_deploy_target",
        'source "$SCRIPT_DIR/demo-common.sh"',
        "demo_cron_require_daemon",
        "demo_cron_require_utc",
        'demo_wipe_lock_prepare "$WIPE_LOCK" 0',
        'demo_wipe_lock_prepare "$LEGACY_ACTIVITY_LOCK" 0',
        'WIPE_CRON_ENV=("DEMO_DEPLOY_TARGET=$DEMO_DEPLOY_TARGET")',
        'LIMA_ENV_FILE=$(realpath -e -- "$DEMO_ENV_FILE")',
        'WIPE_CRON_ENV+=("TEAGRAM_DEMO_LIMA_ENV_FILE=$LIMA_ENV_FILE")',
        "demo_cron_install_entry weekly-wipe '0 3 * * 0'",
        '"${WIPE_CRON_ENV[@]}"',
    ]),
    ("activity runner", runner, [
        'ACTIVITY_SETTINGS=/etc/default/teagram-demo-activity',
        '--volume "$activity_inventory:/run/secrets/demo-activity-inventory.json:ro"',
        "--activity",
        '--target "$TARGET"',
        "skipped: wipe running",
    ]),
    ("cron helper", cron, ["# teagram-demo:", "crontab -", "pgrep -x crond", "flock -x 7"]),
    ("activity guards", guards, ["demo_wipe_lock_select", 'flock -s -n "$fd"', 'flock -x -w "$timeout" "$fd"']),
]:
    if any(fragment not in text for fragment in fragments):
        raise SystemExit(f"{name}: missing required cron or lock setting")
if "PASSWORD" in runner:
    raise SystemExit("activity runner: the account password must never be passed to the runner")
assert_text_order(runner, "activity runner inventory and lock gate", [
    'local compatibility_runtime_dir=${5:-/run/teagram-demo-activity-credential}',
    'local run_dir=${6:-/run}',
    'demo_activity_state_check "$state_dir" "$owner"',
    'demo_activity_inventory_check "$inventory" "$owner"',
    'demo_wipe_lock_prepare "$wipe_lock" "$owner"',
    'demo_wipe_lock_prepare "$legacy_lock" "$owner"',
    'demo_activity_try_shared_lock "$wipe_lock" 9',
    'demo_activity_try_shared_lock "$legacy_lock" 10',
    'case "$image_lock_protocol" in',
    'if [[ -e "$compatibility_runtime_dir" || -L "$compatibility_runtime_dir" ]]; then',
    'compatibility_template="$compatibility_runtime_dir/legacy.XXXXXXXX"',
    'compatibility_template="$run_dir/teagram-demo-activity.XXXXXXXX"',
    'compatibility_dir=$(mktemp -d "$compatibility_template")',
    'install -o "$owner" -m 0400 -- "$inventory"',
    'demo_wipe_lock_prepare "$container_lock" "$owner"',
    "demo_compose run --rm --no-deps --pull never",
])
for fragment in [
    'source "$SCRIPT_DIR/activity-guards.sh"',
    'demo_wipe_take_exclusive_lock "$WIPE_LOCK" 1200',
]:
    if fragment not in wipe:
        raise SystemExit("wipe-weekly.sh: the wipe must hold the shared wipe lock exclusively")
if 'DEMO_DEPLOY_LOCK_HELD' not in wipe or 'flock -n 9' not in wipe:
    raise SystemExit("wipe-weekly.sh: ops invocation must reuse and verify the inherited deployment lock")
wipe_recovery_preflight = wipe.split('demo_render_config "$TARGET_RENDER"', 1)[1].split(
    'ACTIVITY_STATE_DIR=', 1
)[0]
assert_text_order(wipe_recovery_preflight, "wipe-weekly.sh interrupted maintenance recovery", [
    'if [[ -e "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" || -L "$DEMO_POSTGRES_CONFIG_TRANSITION_FILE" ]]; then',
    'POSTGRES_TRANSITION_RECORD=$(demo_read_postgres_config_transition)',
    'CLIENT_CONFIG_SHA256=$(sha256sum -- "$CLIENT_CONFIG"',
    'if (( POSTGRES_TRANSITION_RESUMED == 0 )); then\n  mapfile -t CONTAINER_IDS < <(demo_compose ps -q)',
    'BLOB_MODE_CONTAINER_ARGS+=(--allow-empty)',
    'BLOB_MODE_VALIDATE_ARGS+=(--allow-empty-containers)',
    "printf '[]\\n' > \"$TMP_DIR/containers.raw.json\"",
    'BLOB_MODE_VALIDATION_RESULT=$(python3',
    'BLOB_MODE_VALIDATION_SHA256=$(printf',
    'if (( POSTGRES_TRANSITION_RESUMED == 0 )); then\n  curl --fail --silent --show-error --max-time 10',
    'demo_require_postgres_config_transition_evidence "$CLIENT_CONFIG_SHA256" "$BLOB_MODE_VALIDATION_SHA256"',
])
assert_text_order(wipe, "wipe-weekly.sh activity gate", [
    'WIPE_LOCK=$(demo_wipe_lock_select "$WIPE_LOCK" 0)',
    'demo_wipe_take_exclusive_lock "$WIPE_LOCK" 1200',
    'demo_wipe_lock_prepare "$LEGACY_ACTIVITY_LOCK" 0',
    'demo_wipe_take_exclusive_lock "$LEGACY_ACTIVITY_LOCK" 1200 7',
    'demo_recover_stopped_postgres_config_transition "$POSTGRES_TRANSITION_TARGET_HASH" "$TARGET_RENDER"',
    'mapfile -t POSTGRES_IDS < <(demo_compose ps --status running -q postgres)',
    'TARGET_POSTGRES_HASH=$(demo_compose config --hash postgres',
    'LIVE_POSTGRES_HASH=$(docker inspect',
    'demo_reconcile_postgres_config_transition "$LIVE_POSTGRES_HASH" "$RECONCILE_POSTGRES_HEALTH"',
    'demo_require_postgres_configuration_current "$TARGET_RENDER" "$TARGET_POSTGRES_HASH" "$LIVE_POSTGRES_HASH"',
    'POSTGRES_TRANSITION_FROM_SHA=$(demo_read_postgres_config_baseline)',
    'demo_write_postgres_config_transition',
    'if [[ "$POSTGRES_WIPE_MODE" == reset ]]; then',
    "demo_compose stop edge haproxy",
    'demo_compose up -d --wait --wait-timeout 120 postgres',
    'demo_write_postgres_config_baseline "$POSTGRES_TRANSITION_TARGET_SHA"',
    "dropdb -U postgres --if-exists teagram",
    '"$SCRIPT_DIR/test-general-moderation-compose.sh"',
    'POSTGRES_TRANSITION_PHASE=post-reset',
])
assert_text_order(wipe, "wipe-weekly.sh transition evidence before destructive steps", [
    'demo_require_postgres_config_transition_evidence "$CLIENT_CONFIG_SHA256" "$BLOB_MODE_VALIDATION_SHA256"',
    'if [[ "$POSTGRES_WIPE_MODE" == reset ]]; then',
    'dropdb -U postgres --if-exists teagram',
])
post_wipe_client_transition = wipe.split('AFTER_CLIENT_CONFIG_SHA256=$(sha256sum', 1)[1]
assert_text_order(post_wipe_client_transition, "wipe-weekly.sh resumable client config publication", [
    'demo_write_postgres_config_transition',
    '"$CLIENT_CONFIG_SHA256" "$AFTER_CLIENT_CONFIG_SHA256" "$BLOB_MODE_VALIDATION_SHA256"',
    'install -o root -g root -m 0644 "$TMP_DIR/client-after-wipe.json" "$DEMO_CLIENT_CONFIG.next"',
    'mv -f -- "$DEMO_CLIENT_CONFIG.next" "$DEMO_CLIENT_CONFIG"',
])
assert_text_order(wipe, "wipe-weekly.sh post-reset recovery", [
    'if [[ "$POSTGRES_WIPE_MODE" == reset ]]; then',
    'if [[ "$POSTGRES_TRANSITION_PHASE" == verifying ||',
    'AFTER_CLIENT_CONFIG_SHA256=$(sha256sum',
    'POSTGRES_TRANSITION_PHASE=verifying',
    'demo_compose up -d edge',
    'python3 "$SCRIPT_DIR/smoke.py" --lima-compose-config "$TARGET_RENDER" "$CLIENT_CONFIG"',
    'python3 "$SCRIPT_DIR/smoke.py" "$CLIENT_CONFIG"',
    'demo_clear_postgres_config_transition',
])
if 'POSTGRES_CONFIG_BASELINE_SHA=$(git -C "$DEMO_REPO_ROOT" rev-parse HEAD)' not in wipe:
    raise SystemExit("wipe-weekly.sh: applied PostgreSQL baseline must identify the checkout revision")
PY

for stale in \
  teagram-demo-activity.service teagram-demo-activity.timer \
  teagram-demo-weekly-wipe.service teagram-demo-weekly-wipe.timer \
  activity-credential.sh test-activity-credential-handoff.sh; do
  [[ ! -e "$SCRIPT_DIR/$stale" ]] || {
    printf '%s must be removed from the demo deploy tree\n' "$stale" >&2
    exit 1
  }
done

python3 "$SCRIPT_DIR/blob-mode/blob-mode-state.py" compose \
  --checkout "$REPO_ROOT" < "$TMP_DIR/seed.json" > "$TMP_DIR/seed-inventory.json"
python3 "$SCRIPT_DIR/blob-mode/blob-mode-state.py" compose \
  --checkout "$REPO_ROOT" < "$TMP_DIR/bootstrap.json" > "$TMP_DIR/bootstrap-inventory.json"
jq -e --slurpfile bootstrap "$TMP_DIR/bootstrap-inventory.json" '
  (.services | map(.name)) == ["teagramd", "teagramd-next"]
  and ($bootstrap[0].services | map(.name)) == ["teagramd"]
  and all(.services[]; .initial_local_guard_environment == {
    "TG_REPLICA_COUNT": "1",
    "TG_CLIENT_ADDR_TRUST": "socket"
  })
  and (.services[0] as $seed | any($bootstrap[0].services[];
    .name == $seed.name
    and .tg_environment_sha256 == $seed.tg_environment_sha256
    and .network == $seed.network
  ))
' "$TMP_DIR/seed-inventory.json" >/dev/null

grep -Fq 'location = /apiws {' "$SCRIPT_DIR/nginx-config/nginx.conf"
grep -Fq 'root /usr/share/nginx/html/.well-known/teagramd/web/current;' "$SCRIPT_DIR/nginx-config/nginx.conf"
grep -Fq 'location = /teagram-config.json {' "$SCRIPT_DIR/nginx-config/common-locations.conf"
grep -Fq 'connect-src '\''self'\'' wss://demo.teagram.io https://challenges.cloudflare.com;' "$SCRIPT_DIR/nginx-config/common-locations.conf"
# These patterns match literal Nginx variables.
# shellcheck disable=SC2016
grep -Fq 'set $teagramd http://haproxy:2446;' "$SCRIPT_DIR/nginx-config/nginx.conf"
# shellcheck disable=SC2016
grep -Fq 'proxy_set_header CF-Connecting-IP $http_cf_connecting_ip;' "$SCRIPT_DIR/nginx-config/nginx.conf"
grep -Fq 'include /etc/nginx/demo/common-locations.conf;' "$SCRIPT_DIR/nginx-config/nginx.conf"
# shellcheck disable=SC2016
grep -Fq 'if ($http_origin = "https://teagram-dev.tailaa4918.ts.net") { return 403; }' "$SCRIPT_DIR/nginx-config/nginx.conf"
grep -Fq 'include /etc/nginx/demo/common-locations.conf;' "$SCRIPT_DIR/nginx-tailnet.conf"
# shellcheck disable=SC2016 # Nginx variables are literal config text.
grep -Fq 'set $teagramd_bootstrap_config /usr/share/nginx/html/.well-known/teagramd/teagram-config.json;' "$SCRIPT_DIR/nginx-config/nginx.conf"
# shellcheck disable=SC2016 # Nginx variables are literal config text.
grep -Fq 'set $teagramd_bootstrap_config /usr/share/nginx/html/.well-known/teagramd/teagram-config-tailnet.json;' "$SCRIPT_DIR/nginx-tailnet.conf"
# shellcheck disable=SC2016 # Nginx variables are literal config text.
grep -Fq 'alias $teagramd_bootstrap_config;' "$SCRIPT_DIR/nginx-config/common-locations.conf"
# shellcheck disable=SC2016 # Nginx variables are literal config text.
grep -Fq 'set $teagramd_client_discovery /usr/share/nginx/html/.well-known/teagramd/client;' "$SCRIPT_DIR/nginx-config/nginx.conf"
# shellcheck disable=SC2016 # Nginx variables are literal config text.
grep -Fq 'set $teagramd_client_discovery /usr/share/nginx/html/.well-known/teagramd/client-tailnet;' "$SCRIPT_DIR/nginx-tailnet.conf"
# shellcheck disable=SC2016 # Nginx variables are literal config text.
grep -Fq 'alias $teagramd_client_discovery;' "$SCRIPT_DIR/nginx-config/common-locations.conf"
grep -Fq 'wss://teagram-dev.tailaa4918.ts.net https://challenges.cloudflare.com' "$SCRIPT_DIR/nginx-tailnet.conf"
grep -Fq 'set_real_ip_from 198.18.134.1/32;' "$SCRIPT_DIR/nginx-tailnet.conf"
grep -Fq 'real_ip_header X-Forwarded-For;' "$SCRIPT_DIR/nginx-tailnet.conf"
grep -Fq 'real_ip_recursive off;' "$SCRIPT_DIR/nginx-tailnet.conf"
# shellcheck disable=SC2016
grep -Fq 'if ($http_origin != "https://teagram-dev.tailaa4918.ts.net") { return 403; }' "$SCRIPT_DIR/nginx-tailnet.conf"
# shellcheck disable=SC2016
grep -Fq 'if ($realip_remote_addr != 198.18.134.1) { return 400; }' "$SCRIPT_DIR/nginx-tailnet.conf"
# shellcheck disable=SC2016
grep -Fq 'if ($remote_addr = 198.18.134.1) { return 400; }' "$SCRIPT_DIR/nginx-tailnet.conf"
# These patterns match literal Nginx variables.
# shellcheck disable=SC2016
grep -Fq 'proxy_set_header CF-Connecting-IP $remote_addr;' "$SCRIPT_DIR/nginx-tailnet.conf"
grep -Fq 'proxy_set_header X-Forwarded-For "";' "$SCRIPT_DIR/nginx-tailnet.conf"
grep -Fq 'proxy_set_header X-Real-IP "";' "$SCRIPT_DIR/nginx-tailnet.conf"
grep -Fq 'TEAGRAM_DEV_TAILNET_ENABLED' "$REPO_ROOT/.github/workflows/deploy-dev-target.yml"
# shellcheck disable=SC2016
grep -Fq 'TEAGRAM_DEV_TAILNET_ENABLED="$TAILNET_ENABLED"' "$SCRIPT_DIR/forced-command.sh"
python3 - "$SCRIPT_DIR/nginx-config/nginx.conf" "$SCRIPT_DIR/nginx-tailnet.conf" \
  "$SCRIPT_DIR/nginx-config/common-locations.conf" <<'PY'
import re
import sys
from pathlib import Path

public_config, tailnet_config, shared_locations = (
    Path(path).read_text(encoding="utf-8") for path in sys.argv[1:]
)
if re.search(r"^\s*(?:real_ip_header|set_real_ip_from)\b", public_config, flags=re.MULTILINE):
    raise SystemExit("the public edge must not trust forwarded client IP headers")
if public_config.count("proxy_set_header CF-Connecting-IP $http_cf_connecting_ip;") != 1:
    raise SystemExit("the public edge must forward Cloudflare's client IP exactly once")
if "proxy_set_header X-Forwarded-For" in public_config or "proxy_set_header X-Real-IP" in public_config:
    raise SystemExit("the public edge must not read or forward client X-Forwarded-For")
if "proxy_set_header CF-Connecting-IP $remote_addr;" not in tailnet_config:
    raise SystemExit("the tailnet edge must pass its validated client IP to HAProxy")
if 'proxy_set_header X-Forwarded-For "";' not in tailnet_config or 'proxy_set_header X-Real-IP "";' not in tailnet_config:
    raise SystemExit("the tailnet edge must clear client-supplied forwarding headers")
if 'if ($http_origin != "https://teagram-dev.tailaa4918.ts.net") { return 403; }' not in tailnet_config:
    raise SystemExit("the tailnet edge must reject public and unknown browser origins")
if 'if ($realip_remote_addr != 198.18.134.1) { return 400; }' not in tailnet_config:
    raise SystemExit("the tailnet edge must reject peers other than the trusted Docker gateway")
if public_config.count("include /etc/nginx/demo/common-locations.conf;") != 1 or tailnet_config.count(
    "include /etc/nginx/demo/common-locations.conf;"
) != 1:
    raise SystemExit("both edge servers must include the same route definitions")

def location_selectors(source: str) -> list[str]:
    return re.findall(r"^\s*location\s+([^\s{]+)", source, flags=re.MULTILINE)


public_locations = location_selectors(public_config) + location_selectors(shared_locations)
tailnet_locations = location_selectors(tailnet_config) + location_selectors(shared_locations)
if sorted(public_locations) != sorted(tailnet_locations):
    raise SystemExit("tailnet and public edge servers must expose the same locations")
PY
grep -Fq 'cf_connecting_ip: str | None = "192.0.2.1"' "$SCRIPT_DIR/smoke.py"
grep -Fq 'return 200 "Teagram demo server";' "$SCRIPT_DIR/nginx-config/common-locations.conf"
grep -Fq 'args.tailnet_port' "$SCRIPT_DIR/smoke.py"
grep -Fq 'tailnet_url + "/teagram-config.json"' "$SCRIPT_DIR/smoke.py"
grep -Fq 'tailnet_bootstrap["server"]' "$SCRIPT_DIR/smoke.py"
grep -Fq 'tailnet Web bootstrap does not lead to the advertised /apiws endpoint' "$SCRIPT_DIR/smoke.py"
grep -Fq 'tailnet_url + "/.well-known/teagramd/client"' "$SCRIPT_DIR/smoke.py"
grep -Fq 'TAILNET_WEBSOCKET_ENDPOINT = "wss://teagram-dev.tailaa4918.ts.net/apiws"' "$SCRIPT_DIR/smoke.py"
grep -Fq 'TAILNET_CSP = DEMO_CSP.replace(' "$SCRIPT_DIR/smoke.py"
grep -Fq 'check_security_headers(tailnet_headers, expected_csp=TAILNET_CSP)' "$SCRIPT_DIR/smoke.py"
grep -Fq 'args.bootstrap' "$SCRIPT_DIR/smoke.py"
grep -Fq 'args.lima_compose_config' "$SCRIPT_DIR/smoke.py"
grep -Fq 'health_headers = {"CF-Connecting-IP": "127.0.0.1"} if args.lima_compose_config else None' "$SCRIPT_DIR/smoke.py"
grep -Fq 'read_lima_websocket_policy(args.lima_compose_config)' "$SCRIPT_DIR/smoke.py"
grep -Fq 'websocket_handshake(port, None, 403, "browser-only")' "$SCRIPT_DIR/smoke.py"
grep -Fq 'websocket_handshake(port, "https://web.teagram.io", 101)' "$SCRIPT_DIR/smoke.py"
grep -Fq 'websocket_handshake(443, None, 403, "browser-only", public=True)' "$SCRIPT_DIR/smoke.py"
grep -Fq 'websocket_handshake(443, "https://demo.teagram.io", 101, public=True)' "$SCRIPT_DIR/smoke.py"
grep -Fq 'websocket_handshake(443, "https://web.teagram.io", 101, public=True)' "$SCRIPT_DIR/smoke.py"
grep -Fq 'https://foreign.example", 403' "$SCRIPT_DIR/smoke.py"
grep -Fq 'response.getheader("Teagram-Client-Policy")' "$SCRIPT_DIR/smoke.py"
grep -Fq 'args.web_source_commit' "$SCRIPT_DIR/smoke.py"
grep -Fq 'base_url + "/"' "$SCRIPT_DIR/smoke.py"
grep -Fq 'location = /admin { return 404; }' "$SCRIPT_DIR/nginx-config/common-locations.conf"
grep -Fq 'location ^~ /admin/ { return 404; }' "$SCRIPT_DIR/nginx-config/common-locations.conf"
grep -Fq 'fastcgi_temp_path /tmp/fastcgi_temp;' "$SCRIPT_DIR/nginx-config/nginx.conf"
grep -Fq 'uwsgi_temp_path /tmp/uwsgi_temp;' "$SCRIPT_DIR/nginx-config/nginx.conf"
grep -Fq 'scgi_temp_path /tmp/scgi_temp;' "$SCRIPT_DIR/nginx-config/nginx.conf"
grep -Fq 'image: mirror.gcr.io/library/nginx:1.28.0-alpine@sha256:' "$REPO_ROOT/docker-compose.yml"
grep -Fq 'http-request set-src req.hdr_ip(CF-Connecting-IP)' "$SCRIPT_DIR/haproxy.cfg"
grep -Fq 'req.hdr_cnt(CF-Connecting-IP) eq 1' "$SCRIPT_DIR/haproxy.cfg"
grep -Fq 'server teagramd teagramd:2446 check send-proxy-v2' "$SCRIPT_DIR/haproxy.cfg"
grep -Fq 'server teagramd-next teagramd-next:2446 check send-proxy-v2' "$SCRIPT_DIR/haproxy.cfg"
grep -Fq 'frontend mtproto' "$SCRIPT_DIR/haproxy.cfg"
grep -Fq 'bind :2443' "$SCRIPT_DIR/haproxy.cfg"
grep -Fq 'default_backend teagramd_mtproto' "$SCRIPT_DIR/haproxy.cfg"
grep -Fq 'backend teagramd_mtproto' "$SCRIPT_DIR/haproxy.cfg"
grep -Fq 'server teagramd-mtproto teagramd:2443 check send-proxy-v2' "$SCRIPT_DIR/haproxy.cfg"
grep -Fq 'stats socket /run/haproxy/admin.sock mode 600 level admin' "$SCRIPT_DIR/haproxy.cfg"
grep -Fq '@TEAGRAMD_DISABLED@' "$SCRIPT_DIR/haproxy.cfg"
grep -Fq '@TEAGRAMD_NEXT_DISABLED@' "$SCRIPT_DIR/haproxy.cfg"
grep -Fq 'http-check send meth CONNECT uri challenges.cloudflare.com:443' "$SCRIPT_DIR/haproxy.cfg"
grep -Fq 'monitor fail if { nbsrv(turnstile_egress) eq 0 }' "$SCRIPT_DIR/haproxy.cfg"
grep -Fq 'bind :8404' "$SCRIPT_DIR/haproxy.cfg"
grep -Fq 'http-reuse never' "$SCRIPT_DIR/haproxy.cfg"
grep -Fq 'acl allowed_client src 198.18.130.2/32 198.18.130.251/32 198.18.130.253/32' "$SCRIPT_DIR/turnstile-egress.conf"
grep -Fq 'acl siteverify_host dstdomain challenges.cloudflare.com' "$SCRIPT_DIR/turnstile-egress.conf"
grep -Fq 'http_access allow allowed_client CONNECT CONNECT_PORT siteverify_host' "$SCRIPT_DIR/turnstile-egress.conf"
grep -Fq 'http_access deny all' "$SCRIPT_DIR/turnstile-egress.conf"
grep -Fq 'cache deny all' "$SCRIPT_DIR/turnstile-egress.conf"
grep -Fq 'level: ready' "$SCRIPT_DIR/pebble-health.yaml"
grep -Fq 'host: 127.0.0.1' "$SCRIPT_DIR/pebble-health.yaml"
grep -Fq 'port: 3128' "$SCRIPT_DIR/pebble-health.yaml"
grep -Fq 'location = /healthz {' "$SCRIPT_DIR/nginx-config/common-locations.conf"
grep -Fq 'https://demo.teagram.io/healthz' "$SCRIPT_DIR/gatus.yaml"
grep -Fq 'Origin: https://web.teagram.io' "$SCRIPT_DIR/gatus.yaml"
grep -Fq '"[STATUS] == 400"' "$SCRIPT_DIR/gatus.yaml"
grep -Fq 'base_url + "/healthz"' "$SCRIPT_DIR/smoke.py"
cmp -s "$SCRIPT_DIR/nginx.conf" "$SCRIPT_DIR/nginx-config/nginx.conf" || {
  printf 'legacy ops fingerprint config copy does not match the mounted Nginx config\n' >&2
  exit 1
}

python3 - "$SCRIPT_DIR/wipe-weekly.sh" "$SCRIPT_DIR/init-demo.sh" \
  "$SCRIPT_DIR/deploy-main.sh" "$SCRIPT_DIR/demo-common.sh" \
  "$SCRIPT_DIR/forced-command.sh" "$SCRIPT_DIR/test-seed-compose.sh" \
  "$SCRIPT_DIR/ops/weekly-wipe.sh" "$TMP_DIR" \
  "$REPO_ROOT/cmd/demo-seed/main.go" "$SCRIPT_DIR/test-general-moderation-compose.sh" <<'PY'
from pathlib import Path
import sys


def assert_text_order(text: str, name: str, fragments: list[str], start: int = 0) -> None:
    positions = [text.find(fragment, start) for fragment in fragments]
    if any(position < 0 for position in positions) or positions != sorted(positions):
        raise SystemExit(f"{name}: safety steps are missing or out of order")


def assert_order(path: Path, fragments: list[str], start: int = 0) -> None:
    assert_text_order(path.read_text(encoding="utf-8"), path.name, fragments, start)


rate_limit_reset_command = "demo_compose exec -T postgres psql -v ON_ERROR_STOP=1 -U postgres -d teagram"
rate_limit_reset_sql = "-c 'DELETE FROM rate_limits; DELETE FROM send_code_ip_calls; DELETE FROM send_code_ip_phones; DELETE FROM public_send_code_ip_calls; DELETE FROM public_send_code_ip_phones;'"
rate_limit_reset = rate_limit_reset_command + " \\\n    " + rate_limit_reset_sql
assert_order(Path(sys.argv[1]), [
    'demo_compose stop edge haproxy "$ACTIVE_SERVER" turnstile-egress',
    'demo_compose up -d --wait --wait-timeout 120 postgres',
    "demo_prune_deploy_backups\n",
    "dropdb -U postgres --if-exists teagram",
    'demo_seed_compose up -d "$ACTIVE_SERVER"',
    "demo_prepare_seed_owner \"$TMP_DIR\"",
    '"$SEED_SCRIPT" --seed',
    '"$SEED_SCRIPT" --verify-seed --endpoint "$ACTIVE_ENDPOINT"',
    '"$SCRIPT_DIR/test-seed-compose.sh" "$BEFORE_GENERATION"',
    rate_limit_reset,
    '"$SCRIPT_DIR/test-general-moderation-compose.sh" "$ACTIVE_ENDPOINT" "$MODERATION_SMOKE_MARKER"',
    "demo_compose up -d edge",
])
moderation_smoke = Path(sys.argv[10])
if not moderation_smoke.stat().st_mode & 0o111:
    raise SystemExit("test-general-moderation-compose.sh: smoke test must be executable")
seed_test = Path(sys.argv[6])
assert_order(seed_test, [
    'before=$(capture_seed_report)',
    '"$SEED_SCRIPT" --seed --endpoint "$ACTIVE_ENDPOINT"',
    'after=$(capture_seed_report)',
    '[[ "$before" == "$after" ]]',
])
assert_order(seed_test, [
    'before_generation=$(capture_wipe_generation)',
    'after_generation=$(capture_wipe_generation)',
    '[[ "$after_generation" == "$before_generation" ]]',
    'demo_seed_compose up -d --force-recreate --wait --wait-timeout 120 "$ACTIVE_SERVER"',
    'after_restart_generation=$(capture_wipe_generation)',
    '[[ "$after_restart_generation" == "$before_generation" ]]',
])
seed_test_text = seed_test.read_text(encoding="utf-8")
if "markers=133" not in seed_test_text or "search_account=demo_searcher" not in seed_test_text:
    raise SystemExit("test-seed-compose.sh: API convergence check must assert stable marker counts and search account")
deploy_path = Path(sys.argv[3])
deploy = deploy_path.read_text(encoding="utf-8")
common = Path(sys.argv[4]).read_text(encoding="utf-8")
cleanup = deploy.split("demo_cleanup() {", 1)[1].split("\n}", 1)[0]
if 'demo_remove_candidate_services "$CANDIDATE_SERVER" || rc=1' not in cleanup:
    raise SystemExit("deploy-main.sh: rollback must stop, remove, and verify both candidate services")
retention = deploy.split('if ! demo_prune_images "$CANDIDATE_IMAGE_ID"; then\n', 1)[1].split("\nfi\n", 1)[0]
if 'POST_CUTOVER_RETENTION_FAILED=1' not in retention or 'demo_fail' in retention:
    raise SystemExit("deploy-main.sh: committed image-retention failure must not fail the deploy")
if 'POST_CUTOVER_RETENTION_FAILED == 1' not in cleanup or \
  'image retention failed, continuing with the verified release' not in cleanup:
    raise SystemExit("deploy-main.sh: cleanup must report committed retention failures separately")
seed_wrapper = common.split("demo_seed_compose() {", 1)[1].split("\n}", 1)[0]
for mapping in (
    'teagramd) mapped_args+=(teagramd-seed)',
    'teagramd-next) mapped_args+=(teagramd-next-seed)',
):
    if mapping not in seed_wrapper:
        raise SystemExit(f"demo-common.sh: seed profile is missing candidate mapping {mapping}")
candidate_image_helper = common.split("demo_seed_candidate_image_id() {", 1)[1].split("\n}", 1)[0]
for fragment in (
    'demo_seed_compose ps --status running -q "$server"',
    'docker image inspect --format',
    '[[ "$revision" == "$expected_sha" ]]',
):
    if fragment not in candidate_image_helper:
        raise SystemExit(f"demo-common.sh: seed candidate image check is missing {fragment}")
candidate_cleanup_helper = common.split("demo_remove_candidate_services() {", 1)[1].split("\n}", 1)[0]
for fragment in (
    'demo_seed_compose stop "$server"',
    'demo_seed_compose rm -f "$server"',
    'demo_compose ps --status running -q "$server"',
    'demo_seed_compose ps --status running -q "$server"',
):
    if fragment not in candidate_cleanup_helper:
        raise SystemExit(f"demo-common.sh: rollback candidate cleanup is missing {fragment}")
if 'cat-file -e \\\n      "$PREV_SHA:deploy/teagram-demo/nginx-config/nginx.conf"' not in cleanup:
    raise SystemExit("deploy-main.sh: rollback must distinguish old directory and file mounts")
if "demo_restore_legacy_edge_after_rollback || edge_rollback_rc=1" not in cleanup:
    raise SystemExit("deploy-main.sh: legacy edge restore must run before the wrapper returns")
if "demo_reload_edge" not in cleanup:
    raise SystemExit("deploy-main.sh: directory-mounted edge rollback must reload gracefully")
if 'demo_restore_tailnet_listener_state "$PREV_TAILNET_ENABLED" || tailnet_rollback_rc=1' not in cleanup:
    raise SystemExit("deploy-main.sh: failed rollout must restore the captured tailnet listener state")
forced_command = Path(sys.argv[5]).read_text(encoding="utf-8")
weekly_wipe_op = Path(sys.argv[7]).read_text(encoding="utf-8")
if "demo_restore_legacy_edge_after_rollback" in forced_command:
    raise SystemExit("forced-command.sh: first migration recovery must run before the old wrapper resets checkout")
if 'bash "$REPO/deploy/teagram-demo/deploy-main.sh"' not in forced_command:
    raise SystemExit("forced-command.sh: server deployment must invoke the checked deployment rollback")
init = Path(sys.argv[2]).read_text(encoding="utf-8")
assert_text_order(init, "init-demo.sh image release", [
    'IMAGE_REF=$(demo_pull_image_by_sha "$SHA" "$IMAGE_DIGEST")',
    'export TEAGRAM_DEMO_IMAGE_REF="$IMAGE_REF"',
    'demo_write_active_release "$ACTIVE_SERVER" "$IMAGE_REF"',
    'demo_compose run --rm --no-deps teagramd-maintenance bootstrap-identity',
])
assert_text_order(init, "init-demo.sh Charlie identity bootstrap path", [
    'demo_compose --profile maintenance --profile bootstrap config --format json',
    '.services["teagramd-maintenance"].image == .services.teagramd.image',
    '.services["teagramd-bootstrap"].image == .services.teagramd.image',
    'demo_compose run --rm --no-deps teagramd-maintenance bootstrap-identity',
])
if '[[ "$#" -eq 1 && "${1:-}" =~ ^sha256:[0-9a-f]{64}$ ]]' not in init:
    raise SystemExit("init-demo.sh: first install must require the digest copied from the selected main CI run")
if '[[ "$#" -eq 4 && "${1:-}" == --import-key' not in init:
    raise SystemExit("init-demo.sh: Lima identity import must require a copied key and explicit SPKI")
deploy_preflight = deploy.split('TARGET_RENDER="$TMP_DIR/target-render.json"', 1)[1].split(
    'docker inspect "${CONTAINER_IDS[@]}"', 1
)[0]
assert_text_order(deploy_preflight, "deploy-main.sh proxy preflight", [
    'mapfile -t CONTAINER_IDS < <(demo_compose ps -q)',
    'demo_migrate_proxy_tmpfs "$PREV_SHA" "$ACTIVE_SERVER"',
    'demo_require_proxy_configuration_current haproxy "$TEAGRAM_DEMO_HAPROXY_CONFIG_SHA256"',
    'demo_require_proxy_configuration_current edge "" 1',
    'PREV_TAILNET_ENABLED=$(demo_capture_tailnet_listener_state)',
    'TAILNET_STATE_CAPTURED=1',
    'demo_reload_edge',
    'demo_render_config "$TARGET_RENDER"',
])
deploy_guard = deploy.split('LOCK_PATH="$DEMO_REPO_ROOT/.state/deploy.lock"', 1)[1].split(
    'demo_require_env', 1
)[0]
assert_text_order(deploy_guard, "deploy-main.sh pending maintenance guard", [
    'if [[ "${DEMO_DEPLOY_LOCK_HELD:-0}" != 1 ]]; then',
    'flock -x 9',
    'fi',
    'demo_require_no_pending_postgres_config_transition',
    'demo_prepare_edge_config_permissions',
    'demo_capture_env_for_rollback',
])
deploy_flat = " ".join(deploy.replace("\\\n", " ").split())
if 'demo_require_postgres_configuration_current "$TARGET_RENDER" "$TARGET_POSTGRES_HASH" "$LIVE_POSTGRES_HASH" "$PREV_SHA"' not in deploy_flat:
    raise SystemExit("deploy-main.sh: deployment must validate PostgreSQL changes against the prior config")
postgres_guard = common.split('demo_require_postgres_configuration_current() {', 1)[1].split("\n}", 1)[0]
for fragment in (
    'demo_read_postgres_config_baseline',
    'baseline_sha="$fallback_sha"',
    'git -C "$DEMO_REPO_ROOT" show "$baseline_sha:docker-compose.yml"',
    '"$live_hash" == "$previous_hash"',
    'if [[ "$target_hash" != "$live_hash" ]]',
    'del(.healthcheck)',
    '((.volumes // {}).pgdata == ($previous[0].volumes // {}).pgdata)',
    '((.networks // {}).backend == ($previous[0].networks // {}).backend)',
    'git -C "$DEMO_REPO_ROOT" show "$baseline_sha:deploy/teagram-demo/postgresql.conf"',
    'cmp -s "$previous_postgresql_config" "$DEMO_REPO_ROOT/deploy/teagram-demo/postgresql.conf"',
    'demo_write_postgres_config_baseline "$baseline_sha"',
):
    if fragment not in postgres_guard:
        raise SystemExit(f"deploy-main.sh: PostgreSQL healthcheck allowance is missing {fragment}")
resume_match = deploy.split("demo_interrupted_install_matches() {", 1)[1].split("\n}", 1)[0]
assert_text_order(resume_match, "deploy-main.sh interrupted install state", [
    '[[ -f "$DEMO_AUTHORITY_DIR/mode.json" && ! -L "$DEMO_AUTHORITY_DIR/mode.json" ]]',
    '[[ -f "$DEMO_ACTIVE_RELEASE_FILE" && ! -L "$DEMO_ACTIVE_RELEASE_FILE" ]]',
    'demo_compose ps -q postgres',
    'demo_compose ps -q "$ACTIVE_SERVER"',
    'demo_compose ps -q "$CANDIDATE_SERVER"',
    'demo_compose ps -q haproxy',
    'demo_compose ps -q edge',
    'demo_compose ps -q turnstile-egress',
])
resume_deploy = deploy.split("demo_resume_interrupted_install() {", 1)[1].split("\n}", 1)[0]
assert_text_order(resume_deploy, "deploy-main.sh interrupted install recovery", [
    'demo_backup_database',
    'DEMO_DEPLOY_LOCK_HELD=1 "$SCRIPT_DIR/init-demo.sh" "$IMAGE_DIGEST"',
    'BACKUP_READY=0',
])
recovery_gate = deploy.split('if ((${#CONTAINER_IDS[@]} < 4)); then\n', 1)[1].split(
    '\nexit 0\nfi\n', 1
)[0] + '\nexit 0'
assert_text_order(recovery_gate, "deploy-main.sh incomplete service recovery gate", [
    'if ! demo_interrupted_install_matches; then',
    "demo_fail 'demo services are incomplete and do not match a resumable interrupted install'",
    'exit 1',
    'demo_resume_interrupted_install',
    'exit 0',
])
recovery_gate_start = deploy.index('if ((${#CONTAINER_IDS[@]} < 4)); then')
recovery_gate_end = deploy.index('\n(("${#CONTAINER_IDS[@]}" >= 4))', recovery_gate_start)
Path(sys.argv[8], 'demo-recovery-gate.sh').write_text(
    deploy[recovery_gate_start:recovery_gate_end] + '\n', encoding='utf-8'
)
deploy_edge_refresh = deploy.split('EDGE_CONFIG_RELOAD_ATTEMPTED=1\ndemo_reload_edge\n', 1)[1]
assert_text_order(deploy_edge_refresh, "deploy-main.sh reloaded edge inventory", [
    'mapfile -t CONTAINER_IDS < <(demo_compose ps -q)',
    'demo_prepare_client_config_dir',
    'docker inspect "${CONTAINER_IDS[@]}"',
])
deploy_steps = [
    'CANDIDATE_IMAGE_REF=$(demo_pull_image_by_sha "$SHA" "$IMAGE_DIGEST")',
    "demo_backup_database\n",
    'export TEAGRAM_DEMO_IMAGE_REF="$CANDIDATE_IMAGE_REF"',
    'demo_compose run --rm --no-deps -e TG_ADVERTISE_DEMO_GUEST_SIGN_UP=false teagramd-maintenance client-config > "$TMP_DIR/client-before-migration.json"',
    'CANDIDATE_SPKI=$(jq -er',
    '[[ "$CANDIDATE_SPKI" == "$OLD_SPKI" ]]',
    "demo_run_migrations_preserving_postgres 'deployment migrations'",
    'demo_compose run --rm --no-deps teagramd-maintenance client-config > "$TMP_DIR/client.json"',
    'demo_seed_compose up -d --no-deps "$CANDIDATE_SERVER"',
    'CANDIDATE_IMAGE_ID=$(demo_seed_candidate_image_id "$CANDIDATE_SERVER" "$SHA")',
    '"$SCRIPT_DIR/seed-demo.sh" --seed --endpoint "$CANDIDATE_ENDPOINT"',
    '"$SCRIPT_DIR/seed-demo.sh" --verify-seed --endpoint "$CANDIDATE_ENDPOINT"',
    'demo_compose up -d --no-deps --wait --wait-timeout 120 "$CANDIDATE_SERVER"',
    'demo_require_postgres_container_unchanged "$POSTGRES_ID_BEFORE_ROLLOUT" candidate',
    'demo_require_candidate_image_current "$CANDIDATE_SERVER" "$SHA" "$CANDIDATE_IMAGE_ID"',
    'demo_haproxy_control enable "$CANDIDATE_SERVER"',
    'demo_haproxy_control wait-healthy "$CANDIDATE_SERVER" --timeout 60',
    'demo_haproxy_control drain "$ACTIVE_SERVER"',
    'install -o root -g root -m 0644 "$TMP_DIR/client.json" "$DEMO_CLIENT_CONFIG.next"',
    'CLIENT_CONFIG_UPDATED=1',
    'demo_prepare_tailnet_client_config',
    '--web-artifact-digest "sha256:${PREV_WEB_RELEASE#* }"',
    '"$SCRIPT_DIR/seed-demo.sh" --verify-turnstile --endpoint haproxy:2443',
    'demo_write_active_release "$CANDIDATE_SERVER" "$CANDIDATE_IMAGE_REF"',
    'demo_compose stop "$ACTIVE_SERVER"',
]
deploy_start = deploy.find(deploy_steps[0])
deploy_positions = [deploy.find(step, deploy_start) for step in deploy_steps]
if any(position < 0 for position in deploy_positions) or deploy_positions != sorted(deploy_positions):
    raise SystemExit("deploy-main.sh: candidate health and traffic cutover must precede stopping the old server")
if "PUBLIC_ACTIVATION_STARTED=1" not in deploy or "migrated database preserved" not in deploy:
    raise SystemExit("deploy-main.sh: failed cutover must retain the migrated database and dump")
rollback_client_config = deploy.split('if (( CLIENT_CONFIG_UPDATED == 1 )); then', 1)[1].split("\n          fi", 1)[0]
assert_text_order(rollback_client_config, "deploy-main.sh client config rollback", [
    'mv -f -- "$DEMO_CLIENT_CONFIG.next" "$DEMO_CLIENT_CONFIG"',
    'demo_prepare_tailnet_client_config',
])
if 'demo_compose stop edge' in deploy or 'demo_compose stop haproxy' in deploy:
    raise SystemExit("deploy-main.sh: normal deploy must keep the public edge and HAProxy running")
if 'python3 "$SCRIPT_DIR/smoke.py" --bootstrap "${TAILNET_SMOKE_ARGS[@]}" "$DEMO_CLIENT_CONFIG"' not in deploy:
    raise SystemExit("deploy-main.sh: server-only handoff must smoke the bootstrap status only when no web artifact exists")
backup_function = deploy.split("demo_backup_database() {", 1)[1].split("\n}", 1)[0]
assert_text_order(backup_function, "deploy-main.sh backup function", [
    'DB_DUMP="$BACKUP_DIR/postgres.dump"',
    "demo_compose exec -T postgres pg_dump -U postgres -Fc teagram",
    "demo_compose_input exec -T postgres pg_restore --list",
    'BACKUP_READY=1',
])
normal_deploy_start = deploy.index('CANDIDATE_IMAGE_REF=$(demo_pull_image_by_sha "$SHA" "$IMAGE_DIGEST")')
assert_order(deploy_path, [
    'CANDIDATE_IMAGE_REF=$(demo_pull_image_by_sha "$SHA" "$IMAGE_DIGEST")',
    "demo_backup_database\n",
    'export TEAGRAM_DEMO_IMAGE_REF="$CANDIDATE_IMAGE_REF"',
    "demo_run_migrations_preserving_postgres 'deployment migrations'",
    'demo_seed_compose up -d --no-deps "$CANDIDATE_SERVER"',
    'CANDIDATE_IMAGE_ID=$(demo_seed_candidate_image_id "$CANDIDATE_SERVER" "$SHA")',
    '"$SCRIPT_DIR/seed-demo.sh" --seed --endpoint "$CANDIDATE_ENDPOINT"',
    '"$SCRIPT_DIR/seed-demo.sh" --verify-seed --endpoint "$CANDIDATE_ENDPOINT"',
    'demo_compose up -d --no-deps --wait --wait-timeout 120 "$CANDIDATE_SERVER"',
    'demo_require_postgres_container_unchanged "$POSTGRES_ID_BEFORE_ROLLOUT" candidate',
    'demo_require_candidate_image_current "$CANDIDATE_SERVER" "$SHA" "$CANDIDATE_IMAGE_ID"',
    'demo_compose stop "$ACTIVE_SERVER"',
], start=normal_deploy_start)
seed_demo = Path(sys.argv[3]).with_name("seed-demo.sh").read_text(encoding="utf-8")
if 'ENDPOINT=$(demo_resolve_seed_endpoint "$MODE" "$ENDPOINT_EXPLICIT" "$ENDPOINT")' not in seed_demo:
    raise SystemExit("seed-demo.sh: moderation modes must resolve the internal HAProxy endpoint")
if seed_demo.count('run_moderation_helper \\\n      --moderate-delete-message "$MESSAGE_ID" --endpoint "$ENDPOINT"') != 1:
    raise SystemExit("seed-demo.sh: message moderation must use the production Compose profile")
if seed_demo.count('run_moderation_helper \\\n      --moderate-ban-user "$TARGET_USERNAME" --endpoint "$ENDPOINT"') != 1:
    raise SystemExit("seed-demo.sh: user moderation must use the production Compose profile")
if 'demo_compose --profile seed run --rm --no-deps --pull never demo-seed "$@"' not in seed_demo:
    raise SystemExit("seed-demo.sh: moderation must run against the production Compose profile")
seed_main = Path(sys.argv[9]).read_text(encoding="utf-8")
owner_flow = seed_main.split("func withSeedOwnerUsingRunner(", 1)[1].split(
    "\nfunc seedOwnerSessionUsable", 1
)[0]
if '&session.FileStorage{Path: defaultOwnerSessionFile}' not in owner_flow:
    raise SystemExit("demo-seed: owner moderation must reuse the persistent root-only MTProto session")
if owner_flow.find("client.Auth().Status") < 0 or owner_flow.find("client.Auth().Status") > owner_flow.find("authenticate("):
    raise SystemExit("demo-seed: owner session must be checked before private sign-in")
if 'return false, errors.New("seed-owner session is not authorized;' not in seed_main:
    raise SystemExit("demo-seed: production moderation must fail closed without an authorized owner session")
send_auth = seed_main.split("func sendAuthCode(", 1)[1].split("\n}", 1)[0]
if "InvokeWithReCaptcha" in send_auth or "defaultTurnstileQAToken" in send_auth:
    raise SystemExit("demo-seed: owner sign-in must not reuse the signup-only QA token")
if 'docker image tag "$PREV_IMAGE_ID" teagramd:local' in deploy:
    raise SystemExit("deploy-main.sh: rollback must use the persisted previous image digest, not a mutable tag")
if 'demo_write_active_release "$ACTIVE_SERVER" "$PREV_IMAGE_REF"' not in deploy:
    raise SystemExit("deploy-main.sh: confirmed rollback must restore the previous slot and image digest")
if "MIGRATE_STATUS=$(docker inspect" in deploy:
    raise SystemExit("deploy-main.sh: detached migration status must be checked after waiting")
if "PREV_IMAGE_TAG" in deploy or "teagramd:rollback-" in deploy:
    raise SystemExit("deploy-main.sh: rollback image must not get a persistent unique tag")
if 'demo_pull_image_by_sha "$SHA" "$IMAGE_DIGEST"' not in deploy or 'previous-image-ref.txt' not in deploy:
    raise SystemExit("deploy-main.sh: deployment must pull the trusted candidate digest while recording the previous image reference")
if '[[ "$IMAGE_DIGEST" =~ ^sha256:[0-9a-f]{64}$ ]]' not in deploy:
    raise SystemExit("deploy-main.sh: deployment must validate the trusted CI image digest")
if "compose build" in deploy or "compose build" in init:
    raise SystemExit("demo install and deploy must never build the server image in the LXC")
waiter = Path(sys.argv[4]).read_text(encoding="utf-8")
if "demo_wait_migration()" not in waiter or 'docker wait "${migration_ids[0]}"' not in waiter:
    raise SystemExit("demo-common.sh: migration helper must wait for the container exit code")
runtime_prepare = waiter.split("demo_prepare_haproxy_runtime() {", 1)[1].split("\n}", 1)[0]
assert_text_order(runtime_prepare, "demo-common.sh HAProxy runtime directory isolation", [
    'if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then',
    '[[ ! -e "$DEMO_STATE_DIR/haproxy-run" && ! -L "$DEMO_STATE_DIR/haproxy-run" ]]',
    'install -d -o 99 -g 99 -m 0700 "$DEMO_STATE_DIR/haproxy-run"',
    '\n  fi\n',
    'python3 "$DEMO_SCRIPT_DIR/render-haproxy-config.py"',
])
renderer_call = runtime_prepare.split('python3 "$DEMO_SCRIPT_DIR/render-haproxy-config.py"', 1)[1]
if '"$DEMO_DEPLOY_TARGET"' not in renderer_call:
    raise SystemExit("demo-common.sh: HAProxy renderer must receive the deployment target")
forced_command = Path(sys.argv[5]).read_text(encoding="utf-8")
wipe = Path(sys.argv[1]).read_text(encoding="utf-8")
if 'LOCK_PATH="$DEMO_REPO_ROOT/.state/deploy.lock"' not in wipe:
    raise SystemExit("wipe-weekly.sh: deploy and wipe must share the deploy lock")
assert_text_order(wipe, "wipe-weekly.sh wipe generation reset", [
    'BEFORE_GENERATION=$(jq -er',
    'dropdb -U postgres --if-exists teagram',
    "demo_wait_migration demo_compose 'post-reset migrations'",
])
wipe_generation_publication = wipe.split(
    'demo_server_client_config "$ACTIVE_SERVER" > "$TMP_DIR/client-after-wipe.json"', 1
)[1]
assert_text_order(wipe_generation_publication, "wipe-weekly.sh wipe generation publication", [
    'AFTER_GENERATION=$(jq -er',
    '[[ "$AFTER_GENERATION" != "$BEFORE_GENERATION" ]]',
    'install -o root -g root -m 0644 "$TMP_DIR/client-after-wipe.json" "$DEMO_CLIENT_CONFIG.next"',
    'mv -f -- "$DEMO_CLIENT_CONFIG.next" "$DEMO_CLIENT_CONFIG"',
    'demo_prepare_tailnet_client_config',
    'demo_compose up -d edge',
])
assert_text_order(init, "init-demo.sh resume client config after migrations", [
    "demo_wait_migration demo_bootstrap_compose 'resume migrations'",
    'demo_write_postgres_config_baseline "$SHA"',
    'client-config > "$TMP_DIR/client.json"',
    'mv -f -- "$DEMO_CLIENT_CONFIG.next" "$DEMO_CLIENT_CONFIG"',
    'demo_prepare_tailnet_client_config',
])
bootstrap_wait = init.index("demo_wait_migration demo_bootstrap_compose 'bootstrap migrations'")
assert_text_order(init, "init-demo.sh fresh client config after migrations", [
    "demo_wait_migration demo_bootstrap_compose 'bootstrap migrations'",
    'demo_write_postgres_config_baseline "$SHA"',
    'client-config > "$TMP_DIR/client.json"',
    'mv -f -- "$DEMO_CLIENT_CONFIG.next" "$DEMO_CLIENT_CONFIG"',
    'demo_prepare_tailnet_client_config',
], start=bootstrap_wait)
assert_text_order(deploy, "deploy-main.sh client config after migrations", [
    "demo_run_migrations_preserving_postgres 'deployment migrations'",
    'client-config > "$TMP_DIR/client.json"',
    'and .demo.guest_sign_up == true',
    'NEW_GENERATION=$(jq -er',
    'OLD_GENERATION=$(jq -er',
])
if 'capture_wipe_generation()' not in seed_test.read_text(encoding="utf-8"):
    raise SystemExit("test-seed-compose.sh: must verify the stored wipe generation remains stable during seed convergence")
if 'output=$(demo_server_client_config "$ACTIVE_SERVER" seed)' not in seed_test.read_text(encoding="utf-8"):
    raise SystemExit("test-seed-compose.sh: must read wipe generation from the running seed-profile server")
for script_path in [Path(sys.argv[1]), Path(sys.argv[2]), deploy_path, Path(sys.argv[6])]:
    script = script_path.read_text(encoding="utf-8")
    if 'demo_compose run --rm --no-deps "$ACTIVE_SERVER" client-config' in script:
        raise SystemExit(f"{script_path.name}: client-config must not start a one-off container on a pinned server address")
for fragment in [
    'demo_compose run --rm --no-deps teagramd-maintenance bootstrap-identity',
    'demo_compose run --rm --no-deps teagramd-maintenance client-config',
]:
    if fragment not in init:
        raise SystemExit("init-demo.sh: one-off commands must use the dynamic-address maintenance service")
if 'demo_compose run --rm --no-deps teagramd-maintenance client-config' not in deploy:
    raise SystemExit("deploy-main.sh: candidate config must use the dynamic-address maintenance service")
for fragment in [
    'REPO=/opt/teagram-demo',
    'OPS_SHA=${OPS_SHA:-}',
    'flock -x 9',
    'head=$(git -C "$REPO" rev-parse HEAD)',
    'status=$(git --no-optional-locks -C "$REPO" status --porcelain --untracked-files=all)',
    'output=$(DEMO_DEPLOY_LOCK_HELD=1 OPS_SHA="$OPS_SHA" "$WIPE" 2>>"$WIPE_LOG") || status=$?',
    'weekly wipe=verified ',
    'print_wipe_log_tail',
]:
    if fragment not in weekly_wipe_op:
        raise SystemExit("weekly-wipe ops: must run the wipe in the foreground and verify its own output line")
assert_text_order(forced_command, "forced-command.sh deploy lock", [
    "unset DEMO_DEPLOY_LOCK_HELD",
    'readonly IMAGE_DIGEST=${BASH_REMATCH[2]}',
    'LOCK_PATH="$REPO/.state/deploy.lock"',
    'exec 9> "$LOCK_PATH"',
    "flock -x 9",
    'git -C "$REPO" diff --quiet HEAD --',
    'if [[ "$ACTION" == server ]]; then',
    'source "$REPO/deploy/teagram-demo/demo-common.sh"',
    'demo_require_no_pending_postgres_config_transition',
    '\nfi\ngit -C "$REPO" fetch',
    'git -C "$REPO" reset --hard "$SHA"',
])
charlie_deploy_start = forced_command.index(
    'else\n    DEMO_DEPLOY_LOCK_HELD=1 TEAGRAM_DEV_TAILNET_ENABLED="$TAILNET_ENABLED"'
)
assert_text_order(forced_command, "forced-command.sh charlie deploy", [
    'DEMO_DEPLOY_LOCK_HELD=1 TEAGRAM_DEV_TAILNET_ENABLED="$TAILNET_ENABLED"',
    'DEPLOY_SHA="$SHA" DEPLOY_IMAGE_DIGEST="$IMAGE_DIGEST" PREVIOUS_SHA="$previous"',
    'restore_checkout_after_deploy "$deploy_rc" "$previous"',
], start=charlie_deploy_start)
checkout_restore = forced_command.split("restore_checkout_after_deploy() {", 1)[1].split("\n}", 1)[0]
if 'git -C "$REPO" reset --hard "$previous"' not in checkout_restore:
    raise SystemExit("forced-command.sh: ordinary deploy failures must restore the previous checkout")
assert_order(deploy_path, [
    'LOCK_PATH="$DEMO_REPO_ROOT/.state/deploy.lock"',
    'if [[ "${DEMO_DEPLOY_LOCK_HELD:-0}" != 1 ]]; then',
    "flock -x 9",
    'git -C "$DEMO_REPO_ROOT" fetch',
])
init = Path(sys.argv[2]).read_text(encoding="utf-8")
cleanup = init.split("cleanup() {", 1)[1].split("\n}", 1)[0]
if "rc != 0" not in cleanup or "PUBLIC_SERVICES_MAY_BE_RUNNING == 1" not in cleanup:
    raise SystemExit("init-demo.sh: failed install must close a possibly public stack")
if "demo_compose stop edge haproxy" not in cleanup:
    raise SystemExit("init-demo.sh: failed install cleanup must stop edge and HAProxy")
assert_text_order(init, "init-demo.sh resume lock", [
    "demo_lock_init() {",
    'LOCK_PATH="$DEMO_REPO_ROOT/.state/deploy.lock"',
    "flock -x 9",
    "demo_lock_init\n",
    'MODE_FILE="$DEMO_AUTHORITY_DIR/mode.json"',
    'if [[ -e "$MODE_FILE" || -L "$MODE_FILE" ]]; then',
])
if 'DEMO_DEPLOY_LOCK_HELD' not in init or 'flock -n 9' not in init:
    raise SystemExit("init-demo.sh: deploy recovery must reuse and verify the inherited deploy lock")
if '  --lock-path "$LOCK_PATH"' not in init:
    raise SystemExit("init-demo.sh: fresh install must pass its acquired lock path to authority initialization")
# --prepare-lima-runtime has an earlier mode check; anchor the install-resume branch.
resume_mode_check = init.rindex('if [[ -e "$MODE_FILE" || -L "$MODE_FILE" ]]; then')
assert_order(Path(sys.argv[2]), [
    "PUBLIC_SERVICES_MAY_BE_RUNNING=1",
    'demo_compose up -d --wait --wait-timeout 120 "$ACTIVE_SERVER" haproxy',
    '"$SEED_SCRIPT" --verify-turnstile --endpoint haproxy:2443',
    "demo_compose up -d edge",
    "TAILNET_ENABLED=$(demo_tailnet_enabled)",
    'python3 "$SCRIPT_DIR/smoke.py" --bootstrap "${TAILNET_SMOKE_ARGS[@]}" "$DEMO_CLIENT_CONFIG"',
    "exit 0",
], start=resume_mode_check)
assert_order(Path(sys.argv[2]), [
    "PUBLIC_SERVICES_MAY_BE_RUNNING=1",
    'demo_compose up -d --wait --wait-timeout 120 "$ACTIVE_SERVER" haproxy',
    '"$SEED_SCRIPT" --verify-turnstile --endpoint haproxy:2443',
    "demo_compose up -d edge",
    "TAILNET_ENABLED=$(demo_tailnet_enabled)",
    'python3 "$SCRIPT_DIR/smoke.py" --bootstrap "${TAILNET_SMOKE_ARGS[@]}" "$DEMO_CLIENT_CONFIG"',
], start=init.index("exit 0") + len("exit 0"))
assert_order(Path(sys.argv[2]), [
    'demo_compose stop edge haproxy turnstile-egress',
    'python3 "$MODE_HELPER" validate',
    'IMAGE_REF=$(demo_pull_image_by_sha "$SHA" "$IMAGE_DIGEST")',
    'demo_compose down --remove-orphans',
    'demo_bootstrap_compose up -d migrate',
    "demo_wait_migration demo_bootstrap_compose 'resume migrations'",
    'demo_write_active_release "$ACTIVE_SERVER" "$IMAGE_REF"',
    'demo_seed_compose up -d "$ACTIVE_SERVER"',
    '"$SEED_SCRIPT" --seed',
    '"$SEED_SCRIPT" --verify-seed --endpoint "$ACTIVE_ENDPOINT"',
    '"$SCRIPT_DIR/test-seed-compose.sh"',
    'demo_compose up -d --wait --wait-timeout 120 "$ACTIVE_SERVER" haproxy',
    '"$SEED_SCRIPT" --verify-turnstile --endpoint haproxy:2443',
    "demo_compose up -d edge",
])
resume_path = init.split('if [[ -e "$MODE_FILE" || -L "$MODE_FILE" ]]; then\n', 1)[1].split(
    '\nfi\n[[ "$ACTIVE_SERVER"', 1
)[0]
assert_text_order(resume_path, "init-demo.sh resume rate limit reset", [
    '"$SCRIPT_DIR/test-seed-compose.sh"',
    rate_limit_reset_command,
    rate_limit_reset_sql,
    '"$SEED_SCRIPT" --verify-turnstile --endpoint haproxy:2443',
])
fresh_path = init.split('[[ "$ACTIVE_SERVER" == teagramd ]] || demo_fail', 1)[1]
assert_text_order(fresh_path, "init-demo.sh fresh rate limit reset", [
    '"$SCRIPT_DIR/test-seed-compose.sh"',
    rate_limit_reset_command,
    rate_limit_reset_sql,
    '"$SEED_SCRIPT" --verify-turnstile --endpoint haproxy:2443',
])
if 'demo_compose down --volumes' in resume_path or 'demo_compose down -v' in resume_path:
    raise SystemExit("init-demo.sh: resume network recreation must preserve named volumes")
if "demo_wait_migration demo_bootstrap_compose 'bootstrap migrations'" not in init:
    raise SystemExit("init-demo.sh: bootstrap must wait for migration completion")
if 'demo_write_postgres_config_baseline "$SHA"' not in init:
    raise SystemExit("init-demo.sh: applied PostgreSQL baseline must be persisted after bootstrap")
if "MIGRATE_STATUS=$(docker inspect" in init:
    raise SystemExit("init-demo.sh: detached bootstrap migration status must be checked after waiting")
if "demo_wait_migration demo_compose 'post-reset migrations'" not in Path(sys.argv[1]).read_text(encoding="utf-8"):
    raise SystemExit("wipe-weekly.sh: reset must wait for migration completion")
if "demo_prune_deploy_backups()" not in Path(sys.argv[1]).read_text(encoding="utf-8"):
    raise SystemExit("wipe-weekly.sh: weekly reset must remove old deploy snapshots")
assert_text_order(wipe, "wipe-weekly.sh persistent identity check", [
    'demo_compose up -d edge',
    'python3 "$SCRIPT_DIR/smoke.py" "$CLIENT_CONFIG"',
    'demo_compose exec -T "$ACTIVE_SERVER" /usr/local/bin/teagramd client-config > "$TMP_DIR/client-active-after-wipe.json"',
    "ACTIVE_SPKI=$(jq -er '.mtproto.rsa_spki' \"$TMP_DIR/client-active-after-wipe.json\")",
    '[[ "$ACTIVE_SPKI" == "$AFTER_SPKI" ]]',
    "ACTIVE_GENERATION=$(jq -er '.demo.wipe_generation' \"$TMP_DIR/client-active-after-wipe.json\")",
    '[[ "$ACTIVE_GENERATION" == "$AFTER_GENERATION" ]]',
    'demo_clear_postgres_config_transition',
])
PY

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
  demo_compose stop edge haproxy teagramd turnstile-egress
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
    grep -Fq 'stop edge haproxy' "$WIPE_COMPOSE_CALLS"; then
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
grep -Fq 'stop edge haproxy teagramd turnstile-egress' "$WIPE_COMPOSE_CALLS"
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
"$SCRIPT_DIR/test-wipe-weekly-resume.sh" "$TMP_DIR/wipe-weekly-resume"
"$SCRIPT_DIR/test-wipe-weekly-lima.sh" "$TMP_DIR/wipe-weekly-lima"

SEED_SLOT_BIN="$TMP_DIR/seed-slot-bin"
SEED_SLOT_STATE="$TMP_DIR/seed-slot-state"
SEED_SLOT_CALLS="$TMP_DIR/seed-slot-calls"
mkdir -p "$SEED_SLOT_BIN" "$SEED_SLOT_STATE"
cat > "$SEED_SLOT_BIN/docker" <<'BASH'
#!/usr/bin/env bash
set -Eeuo pipefail
printf '%s\n' "$*" >> "$SEED_SLOT_CALLS"
if [[ "$1" == compose ]]; then
  case "$*" in
    *'ps --status running -q teagramd-seed'*)
      [[ ! -f "$SEED_SLOT_STATE/teagramd-seed" ]] || printf '%s\n' container-teagramd-seed
      ;;
    *'ps --status running -q teagramd-next-seed'*)
      [[ ! -f "$SEED_SLOT_STATE/teagramd-next-seed" ]] || printf '%s\n' container-teagramd-next-seed
      ;;
    *'stop teagramd-seed'*) rm -f -- "$SEED_SLOT_STATE/teagramd-seed" ;;
    *'stop teagramd-next-seed'*) rm -f -- "$SEED_SLOT_STATE/teagramd-next-seed" ;;
    *'rm -f teagramd-seed'*) rm -f -- "$SEED_SLOT_STATE/teagramd-seed" ;;
    *'rm -f teagramd-next-seed'*) rm -f -- "$SEED_SLOT_STATE/teagramd-next-seed" ;;
    *) printf 'unexpected mock Compose call: %s\n' "$*" >&2; exit 2 ;;
  esac
elif [[ "$1" == inspect ]]; then
  case "$4" in
    container-teagramd-seed) printf '%s\n' sha256:image-teagramd-seed ;;
    container-teagramd-next-seed) printf '%s\n' sha256:image-teagramd-next-seed ;;
    *) printf 'unexpected candidate container: %s\n' "$4" >&2; exit 2 ;;
  esac
elif [[ "$1 $2" == 'image inspect' ]]; then
  printf '%s\n' "$SEED_TEST_SHA"
else
  printf 'unexpected mock docker call: %s\n' "$*" >&2
  exit 2
fi
BASH
chmod +x "$SEED_SLOT_BIN/docker"
cat > "$TMP_DIR/seed-slot-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$DEMO_COMMON"
DEMO_COMPOSE_ARGS=(--project-name teagram-demo --file "$REPO_ROOT/docker-compose.yml" --profile demo)
DEMO_ENV_FILE="$SEED_SLOT_STATE/fixture.env"
demo_compose_image_ref() { printf '%s\n' teagramd:fixture; }
demo_prepare_runtime_tmp_dirs_for_up() { return 0; }
demo_compose() {
  printf 'production %s\n' "$*" >> "$SEED_SLOT_CALLS"
  case "$*" in
    'stop teagramd'|'stop teagramd-next'|'ps --status running -q teagramd'|'ps --status running -q teagramd-next') return 0 ;;
    *) printf 'unexpected production Compose call: %s\n' "$*" >&2; return 2 ;;
  esac
}
for slot in teagramd teagramd-next; do
  case "$slot" in
    teagramd) seed_service=teagramd-seed; expected_image=sha256:image-teagramd-seed ;;
    teagramd-next) seed_service=teagramd-next-seed; expected_image=sha256:image-teagramd-next-seed ;;
  esac
  : > "$SEED_SLOT_STATE/$seed_service"
  image_id=$(demo_seed_candidate_image_id "$slot" "$SEED_TEST_SHA")
  [[ "$image_id" == "$expected_image" ]]
  if demo_seed_candidate_image_id "$slot" wrong-revision; then
    printf 'seed candidate image with the wrong revision was accepted for %s\n' "$slot" >&2
    exit 1
  fi
  demo_remove_candidate_services "$slot"
  [[ ! -f "$SEED_SLOT_STATE/$seed_service" ]]
  grep -Fq "ps --status running -q $seed_service" "$SEED_SLOT_CALLS"
  grep -Fq "stop $seed_service" "$SEED_SLOT_CALLS"
  grep -Fq "rm -f $seed_service" "$SEED_SLOT_CALLS"
  grep -Fq "production stop $slot" "$SEED_SLOT_CALLS"
done
BASH
env \
  PATH="$SEED_SLOT_BIN:$PATH" \
  SEED_SLOT_STATE="$SEED_SLOT_STATE" \
  SEED_SLOT_CALLS="$SEED_SLOT_CALLS" \
  SEED_TEST_SHA=0123456789abcdef0123456789abcdef01234567 \
  DEMO_COMMON="$SCRIPT_DIR/demo-common.sh" \
  REPO_ROOT="$REPO_ROOT" \
  bash "$TMP_DIR/seed-slot-regression.sh"

CLIENT_CONFIG_HELPER="$TMP_DIR/demo-server-client-config.sh"
sed -n '/^demo_server_client_config() {$/,/^}/p' "$SCRIPT_DIR/demo-common.sh" > "$CLIENT_CONFIG_HELPER"
cat > "$TMP_DIR/client-config-active-server-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$CLIENT_CONFIG_HELPER"
ACTIVE_SERVER=teagramd-next
demo_fail() {
  printf 'test failure: %s\n' "$1" >&2
  return 1
}
demo_compose() {
  if [[ "$1 $2 $3 $4" == 'ps --status running -q' && "$5" == "$ACTIVE_SERVER" ]]; then
    printf '%s\n' active-server-container
  elif [[ "$1 $2 $3 $4" == "exec -T $ACTIVE_SERVER /usr/local/bin/teagramd" &&
    "$5" == client-config ]]; then
    [[ "$ACTIVE_SERVER_UP" == true ]] || return 1
    printf '%s\n' '{"demo":{"wipe_generation":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}'
  elif [[ "$1" == run ]]; then
    printf '%s\n' 'failed to set up container networking: Address already in use' >&2
    return 1
  else
    printf 'unexpected Compose call: %s\n' "$*" >&2
    return 1
  fi
}
config=$(demo_server_client_config "$ACTIVE_SERVER")
jq -e '.demo.wipe_generation == "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"' <<< "$config" >/dev/null
: > "$SEED_COMPOSE_CALLS"
demo_seed_compose() {
  printf '%s\n' "$*" >> "$SEED_COMPOSE_CALLS"
  demo_compose "$@"
}
config=$(demo_server_client_config "$ACTIVE_SERVER" seed)
jq -e '.demo.wipe_generation == "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"' <<< "$config" >/dev/null
[[ "$(<"$SEED_COMPOSE_CALLS")" == $'ps --status running -q teagramd-next\nexec -T teagramd-next /usr/local/bin/teagramd client-config' ]]
BASH
env CLIENT_CONFIG_HELPER="$CLIENT_CONFIG_HELPER" ACTIVE_SERVER_UP=true SEED_COMPOSE_CALLS="$TMP_DIR/seed-compose-calls" \
  bash "$TMP_DIR/client-config-active-server-regression.sh"

OPS_TEST_DIR="$TMP_DIR/weekly-wipe-ops"
OPS_TEST_REPO="$OPS_TEST_DIR/repo"
mkdir -p "$OPS_TEST_REPO/.state" "$OPS_TEST_REPO/deploy/teagram-demo"
git -C "$OPS_TEST_REPO" init -q
git -C "$OPS_TEST_REPO" checkout -q -b main
git -C "$OPS_TEST_REPO" config user.name 'Weekly wipe ops test'
git -C "$OPS_TEST_REPO" config user.email 'weekly-wipe-ops-test@example.invalid'
printf '%s\n' '.state/' > "$OPS_TEST_REPO/.gitignore"
cat > "$OPS_TEST_REPO/deploy/teagram-demo/wipe-weekly.sh" <<'SH'
#!/bin/sh
set -eu
[ "${DEMO_DEPLOY_LOCK_HELD:-}" = 1 ] || { printf '%s\n' 'deploy lock was not passed' >&2; exit 1; }
[ "$(git -C "$OPS_TEST_REPO" rev-parse HEAD)" = "$OPS_SHA" ] || { printf '%s\n' 'reviewed SHA was not passed' >&2; exit 1; }
exec 8>> "$OPS_TEST_REPO/.state/deploy.lock"
if flock -n -x 8; then
  printf '%s\n' 'weekly wipe did not inherit the deploy lock' >&2
  exit 1
else
  lock_status=$?
  [ "$lock_status" -eq 1 ] || exit "$lock_status"
fi
printf '%s\n' ran > "$OPS_TEST_MARKER"
case "${OPS_TEST_WIPE_MODE:-verified}" in
  verified)
    printf '%s\n' 'verified wipe diagnostic' >&2
    printf '%s\n' 'wipe step complete'
    printf '%s\n' 'weekly wipe=verified rsa_identity=preserved blob_mount=/srv/teagram-demo-blobs/data'
    ;;
  failed)
    printf '%s\n' 'teagram-demo: seed check failed' >&2
    exit 1
    ;;
  unverified)
    printf '%s\n' 'wipe step complete'
    ;;
esac
SH
chmod 0755 "$OPS_TEST_REPO/deploy/teagram-demo/wipe-weekly.sh"
git -C "$OPS_TEST_REPO" add .gitignore deploy/teagram-demo/wipe-weekly.sh
git -C "$OPS_TEST_REPO" commit -qm 'weekly wipe ops fixture'
OPS_REVIEWED_SHA=$(git -C "$OPS_TEST_REPO" rev-parse HEAD)
OPS_TEST_MARKER="$OPS_TEST_DIR/wipe-ran"
: > "$OPS_TEST_MARKER"
sed \
  -e "s|^REPO=/opt/teagram-demo\$|REPO=$OPS_TEST_REPO|" \
  -e "s|^WIPE_LOG_DIR=/var/log/teagram-demo\$|WIPE_LOG_DIR=$OPS_TEST_DIR/log|" \
  "$SCRIPT_DIR/ops/weekly-wipe.sh" > "$OPS_TEST_DIR/ops-weekly-wipe.sh"
OPS_OUTPUT=$(OPS_SHA="$OPS_REVIEWED_SHA" OPS_TEST_REPO="$OPS_TEST_REPO" \
  OPS_TEST_MARKER="$OPS_TEST_MARKER" OPS_TEST_WIPE_MODE=verified \
  sh "$OPS_TEST_DIR/ops-weekly-wipe.sh")
[[ "$OPS_OUTPUT" == $'wipe step complete\nweekly wipe=verified rsa_identity=preserved blob_mount=/srv/teagram-demo-blobs/data' ]]
[[ "$(<"$OPS_TEST_DIR/log/weekly-wipe.log")" == 'verified wipe diagnostic' ]]
[[ "$(<"$OPS_TEST_MARKER")" == ran ]]
: > "$OPS_TEST_MARKER"
if OPS_FAILED_OUTPUT=$(OPS_SHA="$OPS_REVIEWED_SHA" OPS_TEST_REPO="$OPS_TEST_REPO" \
  OPS_TEST_MARKER="$OPS_TEST_MARKER" OPS_TEST_WIPE_MODE=failed \
  sh "$OPS_TEST_DIR/ops-weekly-wipe.sh" 2>&1); then
  printf '%s\n' 'weekly-wipe ops accepted a failed wipe' >&2
  exit 1
fi
[[ "$OPS_FAILED_OUTPUT" == *'failed with exit status 1'* ]]
[[ "$OPS_FAILED_OUTPUT" == *'teagram-demo: seed check failed'* ]]
[[ "$(<"$OPS_TEST_DIR/log/weekly-wipe.log")" == $'verified wipe diagnostic\nteagram-demo: seed check failed' ]]
: > "$OPS_TEST_MARKER"
if OPS_UNVERIFIED_OUTPUT=$(OPS_SHA="$OPS_REVIEWED_SHA" OPS_TEST_REPO="$OPS_TEST_REPO" \
  OPS_TEST_MARKER="$OPS_TEST_MARKER" OPS_TEST_WIPE_MODE=unverified \
  sh "$OPS_TEST_DIR/ops-weekly-wipe.sh" 2>&1); then
  printf '%s\n' 'weekly-wipe ops accepted a wipe without its verification line' >&2
  exit 1
fi
[[ "$OPS_UNVERIFIED_OUTPUT" == *'without its verification line'* ]]

: > "$OPS_TEST_MARKER"
if OPS_SHA=0000000000000000000000000000000000000000 OPS_TEST_REPO="$OPS_TEST_REPO" \
  OPS_TEST_MARKER="$OPS_TEST_MARKER" sh "$OPS_TEST_DIR/ops-weekly-wipe.sh" > "$OPS_TEST_DIR/ops-bad-sha.out" 2>&1; then
  printf '%s\n' 'weekly-wipe ops accepted a mismatched reviewed SHA' >&2
  exit 1
fi
[[ ! -s "$OPS_TEST_MARKER" ]] || { printf '%s\n' 'weekly-wipe ran after the reviewed SHA check failed' >&2; exit 1; }
[[ "$(<"$OPS_TEST_DIR/ops-bad-sha.out")" == *'differs from the reviewed SHA'* ]]

: > "$OPS_TEST_MARKER"
: > "$OPS_TEST_REPO/untracked-change"
if OPS_SHA="$OPS_REVIEWED_SHA" OPS_TEST_REPO="$OPS_TEST_REPO" \
  OPS_TEST_MARKER="$OPS_TEST_MARKER" sh "$OPS_TEST_DIR/ops-weekly-wipe.sh" > "$OPS_TEST_DIR/ops-dirty-tree.out" 2>&1; then
  printf '%s\n' 'weekly-wipe ops accepted a dirty checkout' >&2
  exit 1
fi
[[ ! -s "$OPS_TEST_MARKER" ]] || { printf '%s\n' 'weekly-wipe ran after the clean-checkout guard failed' >&2; exit 1; }
[[ "$(<"$OPS_TEST_DIR/ops-dirty-tree.out")" == *'tracked or untracked changes'* ]]

INIT_LOCK_FUNCTION="$TMP_DIR/init-lock-function.sh"
sed -n '/^demo_lock_init() {$/,/^}/p' "$SCRIPT_DIR/init-demo.sh" > "$INIT_LOCK_FUNCTION"
cat > "$TMP_DIR/init-resume-lock-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$INIT_LOCK_FUNCTION"
DEMO_REPO_ROOT="$TMP_DIR/resume-lock-repo"
LOCK_PATH="$DEMO_REPO_ROOT/.state/deploy.lock"
mkdir -p "$(dirname "$LOCK_PATH")"
exec 8> "$LOCK_PATH"
flock -x 8
(
  exec 8>&-
  : > "$TMP_DIR/resume-attempted"
  demo_lock_init
  : > "$TMP_DIR/resume-continued"
) &
resume_pid=$!
for attempt in {1..100}; do
  [[ -e "$TMP_DIR/resume-attempted" ]] && break
  sleep 0.01
done
[[ -e "$TMP_DIR/resume-attempted" ]] || {
  printf '%s\n' 'resume lock test did not start its child' >&2
  kill "$resume_pid" 2>/dev/null || true
  exit 1
}
sleep 0.1
[[ ! -e "$TMP_DIR/resume-continued" ]] || {
  printf '%s\n' 'resume continued while the wipe lock was held' >&2
  exit 1
}
flock -u 8
wait "$resume_pid"
[[ -e "$TMP_DIR/resume-continued" ]]
BASH
env \
  INIT_LOCK_FUNCTION="$INIT_LOCK_FUNCTION" \
  TMP_DIR="$TMP_DIR" \
  bash "$TMP_DIR/init-resume-lock-regression.sh"

AUTHORITY_INIT_BLOCK="$TMP_DIR/init-authority-publication.sh"
# The sed range intentionally matches literal shell variables.
# shellcheck disable=SC2016
sed -n '/^LOCK_PATH=$(realpath -m "$LOCK_PATH")$/,/^  --lock-path "$LOCK_PATH"$/p' \
  "$SCRIPT_DIR/init-demo.sh" > "$AUTHORITY_INIT_BLOCK"
cat > "$TMP_DIR/init-fresh-authority-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$INIT_LOCK_FUNCTION"
DEMO_REPO_ROOT="$TMP_DIR/fresh-install-repo"
unset LOCK_PATH
demo_lock_init

MODE_HELPER="$TMP_DIR/blob-mode-state.py"
DEMO_AUTHORITY_DIR="$TMP_DIR/fresh-authority"
DEMO_STATE_DIR="$TMP_DIR/fresh-state"
TMP_DIR="$TMP_DIR/fresh-install-tmp"
INITIAL_INVENTORY="$TMP_DIR/target-inventory.json"
TARGET_ARTIFACT_SHA=fixture-artifact-sha
SCRIPT_DIR="$TMP_DIR/teagram-demo"
SHA=0123456789abcdef0123456789abcdef01234567
AUTHORITY_CALLS="$TMP_DIR/authority-calls"
mkdir -p "$TMP_DIR"

python3() {
  printf '%s\n' "$*" >> "$AUTHORITY_CALLS"
}
source "$AUTHORITY_INIT_BLOCK"

EXPECTED_LOCK_PATH=$(realpath -m "$DEMO_REPO_ROOT/.state/deploy.lock")
grep -Fq 'initialize-local' "$AUTHORITY_CALLS"
grep -Fq -- "--lock-path $EXPECTED_LOCK_PATH" "$AUTHORITY_CALLS"
[[ "$LOCK_PATH" == "$EXPECTED_LOCK_PATH" ]]
BASH
env INIT_LOCK_FUNCTION="$INIT_LOCK_FUNCTION" AUTHORITY_INIT_BLOCK="$AUTHORITY_INIT_BLOCK" TMP_DIR="$TMP_DIR" \
  bash "$TMP_DIR/init-fresh-authority-regression.sh"

PRUNE_FUNCTION="$TMP_DIR/demo-prune-backups.sh"
sed -n '/^demo_prune_deploy_backups() {$/,/^}/p' "$SCRIPT_DIR/wipe-weekly.sh" > "$PRUNE_FUNCTION"
cat > "$TMP_DIR/backup-prune-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$PRUNE_FUNCTION"
BACKUP_ROOT="$DEMO_STATE_DIR/backups"
SENTINEL_DIR="$TMP_DIR/retention-outside"
mkdir -p "$BACKUP_ROOT/deploy-old" "$SENTINEL_DIR"
printf 'old user records\n' > "$BACKUP_ROOT/deploy-old/postgres.dump"
printf 'outside state\n' > "$SENTINEL_DIR/keep"
ln -s "$SENTINEL_DIR" "$BACKUP_ROOT/external-link"
demo_fail() { return 1; }
chown() { :; }
chmod() { :; }
demo_prune_deploy_backups
[[ -d "$BACKUP_ROOT" ]]
[[ -z "$(find "$BACKUP_ROOT" -mindepth 1 -maxdepth 1 -print -quit)" ]]
[[ -f "$SENTINEL_DIR/keep" ]]
rm -rf -- "$BACKUP_ROOT"
ln -s "$SENTINEL_DIR" "$BACKUP_ROOT"
if demo_prune_deploy_backups; then
  printf '%s\n' 'backup prune test followed a symlinked backup root' >&2
  exit 1
fi
[[ -f "$SENTINEL_DIR/keep" ]]
BASH
env \
  DEMO_STATE_DIR="$TMP_DIR/retention-state" \
  TMP_DIR="$TMP_DIR" \
  PRUNE_FUNCTION="$PRUNE_FUNCTION" \
  bash "$TMP_DIR/backup-prune-regression.sh"

IMAGE_CLEANUP_FUNCTION="$TMP_DIR/demo-image-retention-cleanup.sh"
printf '%s\n' 'DEMO_ENV_BACKUP=' > "$IMAGE_CLEANUP_FUNCTION"
sed -n \
  -e '/^demo_cleanup() {$/,/^}/p' \
  -e '/^demo_restore_env_after_rollback() {$/,/^}/p' \
  "$SCRIPT_DIR/deploy-main.sh" >> "$IMAGE_CLEANUP_FUNCTION"

LEGACY_EDGE_ROLLBACK_FUNCTION="$TMP_DIR/demo-restore-legacy-edge.sh"
sed -n '/^demo_restore_legacy_edge_after_rollback() {$/,/^}/p' \
  "$SCRIPT_DIR/deploy-main.sh" > "$LEGACY_EDGE_ROLLBACK_FUNCTION"
cat > "$TMP_DIR/demo-restore-legacy-edge-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$DEMO_COMMON"
REPO="$TEST_REPO"
SCRIPT_DIR="$REPO/deploy/teagram-demo"
DEMO_SCRIPT_DIR="$SCRIPT_DIR"
DEMO_REPO_ROOT="$REPO"
DEMO_ENV_FILE="$SCRIPT_DIR/.env"
TMP_DIR="$TEST_ROOT/tmp"
PREV_SHA=1111111111111111111111111111111111111111
MOCK_EDGE_STATE="$TEST_ROOT/edge-state"
MOCK_RECREATE_COUNT_FILE="$TEST_ROOT/recreate-count"
export MOCK_EDGE_STATE MOCK_RECREATE_COUNT_FILE
mkdir -p "$TMP_DIR" "$SCRIPT_DIR/nginx-config"
printf '%s\n' 'legacy nginx config fixture' > "$SCRIPT_DIR/nginx.conf"
printf '%s\n' 'global' > "$SCRIPT_DIR/haproxy.cfg"
printf '%s\n' 'print("fixture")' > "$SCRIPT_DIR/render-haproxy-config.py"
printf '%s\n' 'POSTGRES_PASSWORD=fixture' > "$DEMO_ENV_FILE"
printf '%s\n' directory > "$MOCK_EDGE_STATE"
printf '0\n' > "$MOCK_RECREATE_COUNT_FILE"

source "$LEGACY_EDGE_ROLLBACK_FUNCTION"
demo_active_image_ref() { printf '%s\n' 'teagramd:previous'; }
demo_compose() {
  [[ "$*" == 'ps -a -q edge' ]] || return 1
  printf 'old-edge\n'
}
demo_edge_uses_legacy_file_mount() {
  local mounts
  mounts=$(docker inspect --format ignored "$1") || return 1
  grep -Fqx -- "bind|$DEMO_SCRIPT_DIR/nginx.conf|/etc/nginx/nginx.conf" <<< "$mounts"
}
chown() { return 0; }
git() {
  if [[ "$1" == -C && "$2" == "$DEMO_REPO_ROOT" && "$3" == cat-file ]]; then
    return 1
  fi
  if [[ "$1" == -C && "$2" == "$DEMO_REPO_ROOT" && "$3" == show ]]; then
    case "$4" in
      "$PREV_SHA:deploy/teagram-demo/compose.yaml")
        printf '%s\n' 'source: ./deploy/teagram-demo/nginx.conf' \
          'target: /etc/nginx/nginx.conf'
        ;;
      "$PREV_SHA:deploy/teagram-demo/nginx.conf")
        printf '%s\n' 'legacy nginx config fixture'
        ;;
      "$PREV_SHA:deploy/teagram-demo/haproxy.cfg")
        cat "$SCRIPT_DIR/haproxy.cfg"
        ;;
      "$PREV_SHA:deploy/teagram-demo/render-haproxy-config.py")
        cat "$SCRIPT_DIR/render-haproxy-config.py"
        ;;
      *) return 1 ;;
    esac
    return
  fi
  return 1
}
docker() {
  if [[ "$1" == ps && "$2" == -q ]]; then
    printf 'restored-edge\n'
  elif [[ "$1" == inspect && "$2" == --format ]]; then
    if [[ "$(<"$MOCK_EDGE_STATE")" == directory ]]; then
      printf 'bind|%s/nginx-config|/etc/nginx/demo\n' "$DEMO_SCRIPT_DIR"
    else
      printf 'bind|%s/nginx.conf|/etc/nginx/nginx.conf\n' "$DEMO_SCRIPT_DIR"
    fi
  elif [[ "$1" == exec && ( "$2" == old-edge || "$2" == restored-edge ) &&
    "$3" == nginx && "$4" == -t ]]; then
    printf 'tested\n' >> "$TEST_ROOT/nginx-test"
  else
    printf 'unexpected docker invocation: %s\n' "$*" >&2
    return 1
  fi
}
demo_restore_legacy_edge_after_rollback
[[ "$(<"$MOCK_EDGE_STATE")" == legacy ]]
[[ "$(<"$MOCK_RECREATE_COUNT_FILE")" == 1 ]]
[[ "$(<"$TEST_ROOT/nginx-test")" == tested ]]
printf '%s\n' 'new checkout config' > "$SCRIPT_DIR/nginx.conf"
demo_restore_legacy_edge_after_rollback
[[ "$(<"$MOCK_RECREATE_COUNT_FILE")" == 2 ]]
demo_restore_legacy_edge_after_rollback
[[ "$(<"$MOCK_RECREATE_COUNT_FILE")" == 2 ]]
BASH
mkdir -p "$TMP_DIR/legacy-edge-bin"
cat > "$TMP_DIR/legacy-edge-bin/docker" <<'BASH'
#!/usr/bin/env bash
set -Eeuo pipefail
if [[ "$1" == compose && "$*" == *' up -d --no-deps --force-recreate edge' ]]; then
  [[ "$TEAGRAM_DEMO_EDGE_CONFIG_SHA256" =~ ^[0-9a-f]{64}$ ]]
  [[ "$TEAGRAM_DEMO_HAPROXY_CONFIG_SHA256" =~ ^[0-9a-f]{64}$ ]]
  [[ "$TEAGRAM_DEMO_IMAGE_REF" == 'teagramd:previous' ]]
  printf '%s\n' legacy > "$MOCK_EDGE_STATE"
  count=$(<"$MOCK_RECREATE_COUNT_FILE")
  printf '%s\n' "$((count + 1))" > "$MOCK_RECREATE_COUNT_FILE"
elif [[ "$1" == ps ]]; then
  printf 'restored-edge\n'
else
  printf 'unexpected docker executable invocation: %s\n' "$*" >&2
  exit 1
fi
BASH
chmod +x "$TMP_DIR/legacy-edge-bin/docker"
env \
  DEMO_COMMON="$SCRIPT_DIR/demo-common.sh" \
  LEGACY_EDGE_ROLLBACK_FUNCTION="$LEGACY_EDGE_ROLLBACK_FUNCTION" \
  TEST_REPO="$TMP_DIR/legacy-demo-checkout" \
  TEST_ROOT="$TMP_DIR/legacy-edge-test" \
  PATH="$TMP_DIR/legacy-edge-bin:$PATH" \
  bash "$TMP_DIR/demo-restore-legacy-edge-regression.sh"


cat > "$TMP_DIR/deploy-rollback-failure-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$CLEANUP_FUNCTION"
ACTIVE_SERVER=teagramd
CANDIDATE_SERVER=teagramd-next
BACKUP_READY=1
BACKUP_DIR="$TEST_ROOT/backup"
DEMO_PROXY_TMPFS_ATTEMPTED=(haproxy)
CANDIDATE_STARTED=1
CLIENT_CONFIG_UPDATED=0
CUTOVER_COMMITTED=0
POST_CUTOVER_RETENTION_FAILED=0
PUBLIC_ACTIVATION_STARTED=1
PREV_IMAGE_ID=sha256:previous
SHA=0123456789abcdef0123456789abcdef01234567
RESTORE_DB=
RESTORE_DB_CREATED=0
TMP_DIR="$TEST_ROOT/tmp"
mkdir -p "$TMP_DIR"
trap demo_cleanup EXIT

demo_haproxy_control() {
  printf 'haproxy %s\n' "$*" >> "$CALLS"
  case "$*" in
    'enable teagramd'|'drain teagramd-next') return 0 ;;
    'wait-healthy teagramd --timeout 60') return 1 ;;
    *) return 1 ;;
  esac
}
demo_compose() { printf 'compose %s\n' "$*" >> "$CALLS"; }
demo_write_active_release() { printf 'active %s %s\n' "$1" "$2" >> "$CALLS"; }
demo_prepare_haproxy_runtime() { printf 'prepare runtime\n' >> "$CALLS"; }
demo_restore_proxy_tmpfs() { printf 'restore proxy tmpfs\n' >> "$CALLS"; }
docker() { printf 'docker %s\n' "$*" >> "$CALLS"; }

false
BASH
if env \
  CLEANUP_FUNCTION="$IMAGE_CLEANUP_FUNCTION" \
  TEST_ROOT="$TMP_DIR/deploy-rollback-failure" \
  CALLS="$TMP_DIR/deploy-rollback-failure-calls" \
  bash "$TMP_DIR/deploy-rollback-failure-regression.sh"; then
  printf '%s\n' 'rollback-failure regression unexpectedly succeeded' >&2
  exit 1
fi
if ! grep -Fxq 'haproxy wait-healthy teagramd --timeout 60' "$TMP_DIR/deploy-rollback-failure-calls"; then
  printf '%s\n' 'rollback-failure regression did not exercise the old-slot health-check failure' >&2
  exit 1
fi
if grep -Fxq 'compose stop teagramd-next' "$TMP_DIR/deploy-rollback-failure-calls"; then
  printf '%s\n' 'deploy rollback stopped the candidate before the old slot was restored' >&2
  exit 1
fi
if grep -Fxq 'restore proxy tmpfs' "$TMP_DIR/deploy-rollback-failure-calls"; then
  printf '%s\n' 'deploy restarted HAProxy before the old slot was restored' >&2
  exit 1
fi

cat > "$TMP_DIR/deploy-proxy-rollback-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$CLEANUP_FUNCTION"
BACKUP_READY=0
CUTOVER_COMMITTED=0
POST_CUTOVER_RETENTION_FAILED=0
PUBLIC_ACTIVATION_STARTED=0
EDGE_CONFIG_RELOAD_ATTEMPTED=0
DEMO_PROXY_TMPFS_ATTEMPTED=(turnstile-egress haproxy)
RESTORE_DB=
RESTORE_DB_CREATED=0
TMP_DIR=
demo_restore_proxy_tmpfs() { printf '%s\n' "${DEMO_PROXY_TMPFS_ATTEMPTED[*]}" > "$CALLS"; }
trap demo_cleanup EXIT
false
BASH
if env \
  CLEANUP_FUNCTION="$IMAGE_CLEANUP_FUNCTION" \
  CALLS="$TMP_DIR/deploy-proxy-rollback-calls" \
  bash "$TMP_DIR/deploy-proxy-rollback-regression.sh"; then
  printf '%s\n' 'proxy rollback regression unexpectedly succeeded' >&2
  exit 1
fi
[[ "$(<"$TMP_DIR/deploy-proxy-rollback-calls")" == 'turnstile-egress haproxy' ]]

cat > "$TMP_DIR/deploy-image-cleanup-failure-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$IMAGE_CLEANUP_FUNCTION"
BACKUP_READY=0
CUTOVER_COMMITTED=0
POST_CUTOVER_RETENTION_FAILED=0
EDGE_CONFIG_RELOAD_ATTEMPTED=0
DEMO_PROXY_TMPFS_ATTEMPTED=()
PREV_IMAGE_ID=sha256:previous
CANDIDATE_IMAGE_ID=
DEMO_IMAGE_HISTORY_FILE="$TMP_DIR/successful-images.json"
printf '[]\n' > "$DEMO_IMAGE_HISTORY_FILE"
chmod 0600 "$DEMO_IMAGE_HISTORY_FILE"
RESTORE_DB=
RESTORE_DB_CREATED=0
TEST_TMP_DIR="$TMP_DIR"
TMP_DIR=
PRUNE_CALLS="$TEST_TMP_DIR/prune-failure-calls"
demo_prune_images() {
  printf '%s\n' "$*" >> "$PRUNE_CALLS"
  return 1
}
trap demo_cleanup EXIT
false
BASH
if env \
  IMAGE_CLEANUP_FUNCTION="$IMAGE_CLEANUP_FUNCTION" \
  TMP_DIR="$TMP_DIR" \
  bash "$TMP_DIR/deploy-image-cleanup-failure-regression.sh"; then
  printf '%s\n' 'cleanup accepted a failed image-retention prune' >&2
  exit 1
fi
[[ "$(<"$TMP_DIR/prune-failure-calls")" == 'sha256:previous' ]]

DEPLOY_RETENTION_BLOCK="$TMP_DIR/deploy-committed-retention-block.sh"
# The sed pattern is literal source text from the deployment script.
# shellcheck disable=SC2016
sed -n '/^if ! demo_prune_images "\$CANDIDATE_IMAGE_ID"; then$/,/^  "\$SHA" "\$PREV_SHA" "\$CANDIDATE_SERVER" "\$BACKUP_DIR"$/p' \
  "$SCRIPT_DIR/deploy-main.sh" > "$DEPLOY_RETENTION_BLOCK"
cat > "$TMP_DIR/deploy-committed-retention-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$IMAGE_CLEANUP_FUNCTION"
CUTOVER_COMMITTED=1
POST_CUTOVER_RETENTION_FAILED=0
BACKUP_READY=1
BACKUP_DIR="$TEST_ROOT/backup"
DEMO_ENV_BACKUP=
TMP_DIR=
SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
PREV_SHA=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
CANDIDATE_SERVER=teagramd-next
CANDIDATE_IMAGE_ID=sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc
RESTORE_DB=
RESTORE_DB_CREATED=0
DEMO_PROXY_TMPFS_ATTEMPTED=()
demo_prune_images() {
  [[ "$*" == "$CANDIDATE_IMAGE_ID" ]]
  printf 'could not remove demo image %s\n' "$CANDIDATE_IMAGE_ID" >&2
  return 1
}
demo_fail() { printf 'teagram-demo: %s\n' "$1" >&2; return 1; }
trap demo_cleanup EXIT
source "$DEPLOY_RETENTION_BLOCK"
BASH
if env \
  IMAGE_CLEANUP_FUNCTION="$IMAGE_CLEANUP_FUNCTION" \
  DEPLOY_RETENTION_BLOCK="$DEPLOY_RETENTION_BLOCK" \
  TEST_ROOT="$TMP_DIR/deploy-committed-retention" \
  bash "$TMP_DIR/deploy-committed-retention-regression.sh" \
    > "$TMP_DIR/deploy-committed-retention.out" 2> "$TMP_DIR/deploy-committed-retention.err"; then
  grep -Fq 'could not remove demo image sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc' \
    "$TMP_DIR/deploy-committed-retention.err" || {
      cat "$TMP_DIR/deploy-committed-retention.err" >&2
      printf '%s\n' 'committed charlie deploy did not report the image-removal error' >&2
      exit 1
    }
  grep -Fq 'demo cutover remains committed at revision=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa; image retention failed, continuing with the verified release' \
    "$TMP_DIR/deploy-committed-retention.err" || {
      cat "$TMP_DIR/deploy-committed-retention.err" >&2
      printf '%s\n' 'committed charlie deploy did not report the retention warning' >&2
      exit 1
    }
  grep -Fq 'demo deployed sha=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa previous_sha=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb active_server=teagramd-next' \
    "$TMP_DIR/deploy-committed-retention.out" || {
      cat "$TMP_DIR/deploy-committed-retention.out" >&2
      printf '%s\n' 'committed charlie deploy omitted its success line' >&2
      exit 1
    }
  printf '%s\n' 'committed charlie retention failure reports the removal error and exits zero'
else
  cat "$TMP_DIR/deploy-committed-retention.err" >&2
  printf '%s\n' 'committed charlie retention failure must not fail the deploy' >&2
  exit 1
fi

BACKUP_FUNCTIONS="$TMP_DIR/deploy-backup-functions.sh"
sed -n '/^demo_backup_database() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh" > "$BACKUP_FUNCTIONS"
cat > "$TMP_DIR/deploy-backup-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$BACKUP_FUNCTIONS"
mkdir -p "$BACKUP_DIR" "$TMP_DIR"
INGRESS_OPEN=1
SERVER_RUNNING=1
demo_fail() { return 1; }
chown() { :; }
chmod() { :; }
demo_compose() {
  if [[ "$*" == *'pg_dump -U postgres -Fc teagram'* ]]; then
    [[ "$INGRESS_OPEN" == 1 && "$SERVER_RUNNING" == 1 ]] || return 1
    printf 'live-database-snapshot\n'
  elif [[ "$*" == *"to_regclass('public.demo_wipe_generation')"* ]]; then
    printf 'f\n'
  elif [[ "$*" == *'psql -U postgres -Atqc'* ]]; then
    : # The isolated restore database does not exist yet.
  elif [[ "$*" == *'createdb -U postgres'* || "$*" == *'dropdb -U postgres'* ]]; then
    :
  else
    printf 'unexpected demo_compose call: %s\n' "$*" >&2
    return 1
  fi
}
demo_compose_input() {
  if [[ "$*" == *'pg_restore --list'* ]]; then
    printf 'TABLE DATA\n'
  elif [[ "$*" == *'-d teagram_restore_'* ]]; then
    cat >/dev/null
  else
    printf 'unexpected demo_compose_input call: %s\n' "$*" >&2
    return 1
  fi
}
demo_backup_database
[[ "$INGRESS_OPEN" == 1 && "$SERVER_RUNNING" == 1 ]]
grep -Fxq live-database-snapshot "$DB_DUMP"
[[ -s "$BACKUP_DIR/postgres.dump.sha256" ]]
[[ "$BACKUP_READY" == 1 ]]
BASH
env \
  BACKUP_DIR="$TMP_DIR/deploy-backup" \
  TMP_DIR="$TMP_DIR/deploy-backup-tmp" \
  DB_DUMP='' \
  RESTORE_DB='' \
  RESTORE_DB_CREATED=0 \
  BACKUP_READY=0 \
  SHA=0123456789abcdef0123456789abcdef01234567 \
  BACKUP_FUNCTIONS="$BACKUP_FUNCTIONS" \
  bash "$TMP_DIR/deploy-backup-regression.sh"

RESUME_FUNCTION="$TMP_DIR/deploy-resume-function.sh"
sed -n '/^demo_resume_interrupted_install() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh" > "$RESUME_FUNCTION"
RECOVERY_GATE="$TMP_DIR/demo-recovery-gate.sh"
cat > "$TMP_DIR/init-demo.sh" <<'BASH'
#!/usr/bin/env bash
set -Eeuo pipefail
[[ "${FAIL_AT:-}" != init ]]
BASH
chmod +x "$TMP_DIR/init-demo.sh"
cat > "$TMP_DIR/deploy-resume-failure-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$RESUME_FUNCTION"
demo_interrupted_install_matches() { return 0; }
demo_fail() { printf 'unexpected recovery preflight failure: %s\n' "$1" >&2; return 1; }
SCRIPT_DIR="$TMP_DIR"
IMAGE_DIGEST=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
SHA=0123456789abcdef0123456789abcdef01234567
BACKUP_DIR="$TMP_DIR/backup"
BACKUP_READY=1
CONTAINER_IDS=(postgres active-server)
demo_backup_database() { [[ "${FAIL_AT:-}" != backup ]]; }
source "$RECOVERY_GATE"
BASH
for failure in backup init; do
  if env \
    FAIL_AT="$failure" \
    RESUME_FUNCTION="$RESUME_FUNCTION" \
    RECOVERY_GATE="$RECOVERY_GATE" \
    TMP_DIR="$TMP_DIR" \
    bash "$TMP_DIR/deploy-resume-failure-regression.sh" > "$TMP_DIR/deploy-resume-$failure.log" 2>&1; then
    printf 'deploy resume accepted a failed %s step\n' "$failure" >&2
    exit 1
  fi
  if grep -Fq 'demo install resumed' "$TMP_DIR/deploy-resume-$failure.log"; then
    printf 'deploy resume reported success after a failed %s step\n' "$failure" >&2
    exit 1
  fi
done

MIGRATION_FUNCTION="$TMP_DIR/demo-wait-migration.sh"
sed -n '/^demo_wait_migration() {$/,/^}/p' "$SCRIPT_DIR/demo-common.sh" > "$MIGRATION_FUNCTION"
cat > "$TMP_DIR/migration-wait-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$MIGRATION_FUNCTION"
WAIT_COMPLETE="$TMP_DIR/migration-wait-complete"
MOCK_EXIT_CODE=0
demo_fail() { return 1; }
demo_compose() {
  [[ "$*" == 'ps -a -q migrate' ]]
  printf 'migration-container\n'
}
docker() {
  [[ "$1" == wait && "$2" == migration-container ]]
  sleep 0.1
  : > "$WAIT_COMPLETE"
  printf '%s\n' "$MOCK_EXIT_CODE"
}
demo_wait_migration demo_compose 'fixture migrations'
[[ -f "$WAIT_COMPLETE" ]]
MOCK_EXIT_CODE=17
if demo_wait_migration demo_compose 'fixture migrations'; then
  printf '%s\n' 'migration wait test accepted a failed migration' >&2
  exit 1
fi
BASH
env TMP_DIR="$TMP_DIR" MIGRATION_FUNCTION="$MIGRATION_FUNCTION" \
  bash "$TMP_DIR/migration-wait-regression.sh"

MIGRATION_ROLLOUT_FUNCTION="$TMP_DIR/demo-migrate-preserving-postgres.sh"
sed -n '/^demo_run_migrations_preserving_postgres() {$/,/^}/p' \
  "$SCRIPT_DIR/deploy-main.sh" > "$MIGRATION_ROLLOUT_FUNCTION"
sed -n '/^demo_require_postgres_container_unchanged() {$/,/^}/p' \
  "$SCRIPT_DIR/deploy-main.sh" >> "$MIGRATION_ROLLOUT_FUNCTION"
sed -n '/^demo_require_candidate_image_current() {$/,/^}/p' \
  "$SCRIPT_DIR/deploy-main.sh" >> "$MIGRATION_ROLLOUT_FUNCTION"
cat > "$TMP_DIR/migration-postgres-rollout-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$MIGRATION_FUNCTION"
source "$MIGRATION_ROLLOUT_FUNCTION"
POSTGRES_ID_FILE="$TMP_DIR/postgres-id"
POSTGRES_RUNNING_FILE="$TMP_DIR/postgres-running"
POSTGRES_ID_BEFORE_ROLLOUT=postgres-container-original
CANDIDATE_STATE_FILE="$TMP_DIR/candidate-state"
CANDIDATE_ID_FILE="$TMP_DIR/candidate-id"
CANDIDATE_IMAGE_FILE="$TMP_DIR/candidate-image"
COMPOSE_CALLS="$TMP_DIR/migration-postgres-compose-calls"
printf '%s\n' postgres-container-original > "$POSTGRES_ID_FILE"
printf '%s\n' true > "$POSTGRES_RUNNING_FILE"
printf '%s\n' stopped > "$CANDIDATE_STATE_FILE"
printf '%s\n' stale-candidate-container > "$CANDIDATE_ID_FILE"
printf '%s\n' sha256:stale-image > "$CANDIDATE_IMAGE_FILE"
FIXTURE_SHA=0123456789abcdef0123456789abcdef01234567
CURRENT_IMAGE_ID=sha256:current-image
STALE_IMAGE_ID=sha256:stale-image
demo_fail() { printf 'fixture failure: %s\n' "$1" >&2; return 1; }
demo_compose() {
  printf '%s\n' "$*" >> "$COMPOSE_CALLS"
  case "$*" in
    'ps --status running -q postgres')
      [[ "$(<"$POSTGRES_RUNNING_FILE")" == true ]] && cat "$POSTGRES_ID_FILE"
      ;;
    'ps --status running -q teagramd-next')
      [[ "$(<"$CANDIDATE_STATE_FILE")" == running ]] && cat "$CANDIDATE_ID_FILE"
      ;;
    'rm -sf migrate') ;;
    'up -d --no-deps migrate') ;;
    'up -d migrate')
      printf '%s\n' postgres-container-recreated > "$POSTGRES_ID_FILE"
      ;;
    'up -d --no-deps teagramd-next-seed') ;;
    'up -d --no-deps --wait --wait-timeout 120 teagramd-next')
      if [[ "$(<"$CANDIDATE_STATE_FILE")" != running ]]; then
        printf '%s\n' running > "$CANDIDATE_STATE_FILE"
        printf '%s\n' current-candidate-container > "$CANDIDATE_ID_FILE"
        printf '%s\n' "$CURRENT_IMAGE_ID" > "$CANDIDATE_IMAGE_FILE"
      fi
      ;;
    *'up '*teagramd-next*)
      if [[ "$*" != *--no-deps* ]]; then
        printf '%s\n' postgres-container-recreated > "$POSTGRES_ID_FILE"
      fi
      if [[ "$(<"$CANDIDATE_STATE_FILE")" != running ]]; then
        printf '%s\n' running > "$CANDIDATE_STATE_FILE"
        printf '%s\n' stale-candidate-container > "$CANDIDATE_ID_FILE"
      fi
      ;;
    'ps -a -q migrate') printf '%s\n' migration-container ;;
    *) printf 'unexpected fixture Compose call: %s\n' "$*" >&2; return 2 ;;
  esac
}
demo_seed_compose() {
  local arg
  local -a mapped_args=()
  for arg in "$@"; do
    case "$arg" in
      teagramd) mapped_args+=(teagramd-seed) ;;
      teagramd-next) mapped_args+=(teagramd-next-seed) ;;
      *) mapped_args+=("$arg") ;;
    esac
  done
  demo_compose "${mapped_args[@]}"
}
docker() {
  case "$*" in
    'inspect --format {{.State.Running}} postgres-container-original') printf '%s\n' true ;;
    'inspect --format {{.State.Running}} postgres-container-recreated') printf '%s\n' true ;;
    'inspect --format {{.State.Health.Status}} postgres-container-original') printf '%s\n' healthy ;;
    'inspect --format {{.Image}} current-candidate-container'|'inspect --format {{.Image}} stale-candidate-container')
      cat "$CANDIDATE_IMAGE_FILE"
      ;;
    "image inspect --format {{index .Config.Labels \"org.opencontainers.image.revision\"}} $CURRENT_IMAGE_ID") printf '%s\n' "$FIXTURE_SHA" ;;
    "image inspect --format {{index .Config.Labels \"org.opencontainers.image.revision\"}} $STALE_IMAGE_ID") printf '%s\n' stale-revision ;;
    'wait migration-container') printf '%s\n' 0 ;;
    *) printf 'unexpected fixture Docker call: %s\n' "$*" >&2; return 2 ;;
  esac
}
demo_run_migrations_preserving_postgres 'fixture migrations'
demo_seed_compose up -d --no-deps teagramd-next
demo_compose up -d --no-deps --wait --wait-timeout 120 teagramd-next
demo_require_postgres_container_unchanged "$POSTGRES_ID_BEFORE_ROLLOUT" candidate
demo_require_candidate_image_current teagramd-next "$FIXTURE_SHA" "$CURRENT_IMAGE_ID"
[[ "$(<"$POSTGRES_ID_FILE")" == postgres-container-original ]]
[[ "$(<"$POSTGRES_RUNNING_FILE")" == true ]]
grep -Fxq 'up -d --no-deps migrate' "$COMPOSE_CALLS"
grep -Fxq 'up -d --no-deps teagramd-next-seed' "$COMPOSE_CALLS"
grep -Fxq 'up -d --no-deps --wait --wait-timeout 120 teagramd-next' "$COMPOSE_CALLS"
printf '%s\n' stopped > "$CANDIDATE_STATE_FILE"
printf '%s\n' stale-candidate-container > "$CANDIDATE_ID_FILE"
printf '%s\n' "$STALE_IMAGE_ID" > "$CANDIDATE_IMAGE_FILE"
demo_compose up -d --no-recreate --wait --wait-timeout 120 teagramd-next
if demo_require_candidate_image_current teagramd-next "$FIXTURE_SHA" "$CURRENT_IMAGE_ID" >/dev/null 2>&1; then
  printf 'stopped stale candidate passed the rollout image guard\n' >&2
  exit 1
fi
if demo_require_candidate_image_current teagramd-next "$FIXTURE_SHA" "$STALE_IMAGE_ID" >/dev/null 2>&1; then
  printf 'candidate image with a stale revision passed the rollout image guard\n' >&2
  exit 1
fi
demo_compose up -d teagramd-next
if demo_require_postgres_container_unchanged \
  "$POSTGRES_ID_BEFORE_ROLLOUT" candidate >/dev/null 2>&1; then
  printf 'candidate Compose up recreated PostgreSQL without failing the rollout guard\n' >&2
  exit 1
fi
BASH
env TMP_DIR="$TMP_DIR" MIGRATION_FUNCTION="$MIGRATION_FUNCTION" \
  MIGRATION_ROLLOUT_FUNCTION="$MIGRATION_ROLLOUT_FUNCTION" \
  bash "$TMP_DIR/migration-postgres-rollout-regression.sh"

CLEANUP_FUNCTION="$TMP_DIR/init-demo-cleanup.sh"
COMPOSE_CALLS="$TMP_DIR/init-demo-compose-calls"
TMP_WORK_DIR="$TMP_DIR/init-demo-work"
mkdir -p "$TMP_WORK_DIR"
sed -n '/^cleanup() {$/,/^}/p' "$SCRIPT_DIR/init-demo.sh" > "$CLEANUP_FUNCTION"
cat > "$TMP_DIR/init-demo-failure.sh" <<'BASH'
set -Eeuo pipefail
source "$CLEANUP_FUNCTION"
demo_compose() {
  printf '%s\n' "$*" >> "$COMPOSE_CALLS"
}
TMP_DIR="$TMP_WORK_DIR"
PUBLIC_SERVICES_MAY_BE_RUNNING=1
trap cleanup EXIT
false # simulate smoke failure after the public stack starts
BASH
if CLEANUP_FUNCTION="$CLEANUP_FUNCTION" COMPOSE_CALLS="$COMPOSE_CALLS" \
  TMP_WORK_DIR="$TMP_WORK_DIR" bash "$TMP_DIR/init-demo-failure.sh"; then
  printf '%s\n' 'init-demo.sh cleanup test accepted a simulated smoke failure' >&2
  exit 1
fi
grep -Fxq 'stop edge haproxy' "$COMPOSE_CALLS"
[[ ! -e "$TMP_WORK_DIR" ]]

EDGE_CONFIG_PERMISSION_DIR="$TMP_DIR/edge-config-permissions"
mkdir -p "$EDGE_CONFIG_PERMISSION_DIR"
EDGE_CONFIG_PERMISSION_FILE="$EDGE_CONFIG_PERMISSION_DIR/nginx.conf"
printf '%s\n' 'worker_processes 1;' > "$EDGE_CONFIG_PERMISSION_FILE"
printf '%s\n' 'location = /healthz { return 200; }' > "$EDGE_CONFIG_PERMISSION_DIR/common-locations.conf"
chmod 0700 "$EDGE_CONFIG_PERMISSION_DIR"
chmod 0600 "$EDGE_CONFIG_PERMISSION_FILE"
chmod 0600 "$EDGE_CONFIG_PERMISSION_DIR/common-locations.conf"
demo_prepare_edge_config_permissions "$EDGE_CONFIG_PERMISSION_DIR" "$EDGE_CONFIG_PERMISSION_FILE"
[[ "$(stat -c '%a' "$EDGE_CONFIG_PERMISSION_DIR")" == 755 ]]
[[ "$(stat -c '%a' "$EDGE_CONFIG_PERMISSION_FILE")" == 644 ]]
[[ "$(stat -c '%a' "$EDGE_CONFIG_PERMISSION_DIR/common-locations.conf")" == 644 ]]

ENV_ROLLBACK_FUNCTIONS="$TMP_DIR/demo-env-rollback-functions.sh"
sed -n '/^demo_capture_env_for_rollback() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh" > "$ENV_ROLLBACK_FUNCTIONS"
sed -n '/^demo_restore_env_after_rollback() {$/,/^}/p' "$SCRIPT_DIR/deploy-main.sh" >> "$ENV_ROLLBACK_FUNCTIONS"
cat > "$TMP_DIR/demo-env-rollback-regression.sh" <<'BASH'
set -Eeuo pipefail
source "$ENV_ROLLBACK_FUNCTIONS"
demo_fail() { printf 'unexpected demo env failure: %s\n' "$1" >&2; return 1; }
# CI runs unprivileged: report files as root-owned and skip the chown.
stat() {
  local out
  out=$(command stat "$@") || return
  if [[ "$*" == *'%u:%a'* ]]; then out="0:${out#*:}"; fi
  printf '%s\n' "$out"
}
chown() { :; }
DEMO_ENV_FILE="$TMP_DIR/rollback-demo.env"
DEMO_ENV_BACKUP=
cat > "$DEMO_ENV_FILE" <<'ENV'
TG_WEBSOCKET_ALLOWED_ORIGINS=https://web.teagram.io
TG_UPLOADS_DISABLED=true
ENV
chmod 0600 "$DEMO_ENV_FILE"
legacy_preflight() {
  [[ "$(sed -n 's/^TG_UPLOADS_DISABLED=//p' "$DEMO_ENV_FILE")" == true ]]
}
legacy_preflight || { printf 'previous revision preflight failed before rollout\n' >&2; exit 1; }
demo_capture_env_for_rollback
python3 "$SCRIPT_DIR/update-websocket-origins.py" "$DEMO_ENV_FILE" >/dev/null
[[ "$(sed -n 's/^TG_UPLOADS_DISABLED=//p' "$DEMO_ENV_FILE")" == false ]]
demo_restore_env_after_rollback
legacy_preflight || { printf 'previous revision preflight failed after rollback\n' >&2; exit 1; }
[[ -z "$DEMO_ENV_BACKUP" && "$(stat -c '%u:%a' "$DEMO_ENV_FILE")" == '0:600' ]]
BASH
(
  export ENV_ROLLBACK_FUNCTIONS TMP_DIR SCRIPT_DIR
  bash "$TMP_DIR/demo-env-rollback-regression.sh"
)

python3 "$SCRIPT_DIR/test-validate-env.py"
python3 "$SCRIPT_DIR/test-fragment-link-host.py"
"$SCRIPT_DIR/test-forced-command.sh"
if [[ "$EUID" -eq 0 ]] || sudo -n true >/dev/null 2>&1; then
  "$SCRIPT_DIR/test-identity-import.sh"
else
  printf 'skip - identity import contract requires root or passwordless sudo\n'
fi
python3 "$SCRIPT_DIR/test_update_turnstile_signin.py"
bash "$SCRIPT_DIR/test-turnstile-signin-rollout.sh"
python3 "$SCRIPT_DIR/test-probe-tailnet-isolation.py"
python3 "$SCRIPT_DIR/test-smoke-handshake.py"
"$SCRIPT_DIR/test-tailnet-source-address.sh"
"$SCRIPT_DIR/test-demo-scheduling.sh"
"$SCRIPT_DIR/lima/test-lima-compose.sh"
"$SCRIPT_DIR/lima/test-deploy-contract.sh"
printf 'demo Compose contract holds\n'
