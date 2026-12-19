#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -P "$SCRIPT_DIR/../.." && pwd)
TMP_DIR=$(mktemp -d)
trap 'rm -rf -- "$TMP_DIR"' EXIT

command -v docker >/dev/null 2>&1 || {
  printf '%s\n' 'demo Compose contract requires Docker Compose' >&2
  exit 1
}
docker compose version >/dev/null
cat > "$TMP_DIR/demo.env" <<'ENV'
POSTGRES_PASSWORD=compose-contract-fixture
TG_PUBLIC_LINK_PREFIX=https://demo.teagram.io/
TEAGRAM_DEMO_TURNSTILE_SITE_KEY=compose-contract-site-key
TEAGRAM_DEMO_BLOB_PATH=/srv/teagram-demo-blobs/data
TEAGRAM_DEMO_IMAGE_REF=registry.tailaa4918.ts.net/teagram-server/teagram-server-demo@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
ENV

docker compose \
  --env-file "$TMP_DIR/demo.env" \
  --project-directory "$REPO_ROOT" \
  --project-name teagram-demo \
  --file "$REPO_ROOT/docker-compose.yml" \
  --profile demo --profile seed \
  config --format json > "$TMP_DIR/demo-compose.json"
docker compose \
  --env-file "$TMP_DIR/demo.env" \
  --project-directory "$REPO_ROOT" \
  --project-name teagram-demo \
  --file "$REPO_ROOT/docker-compose.yml" \
  --file "$REPO_ROOT/deploy/qa-invite/compose.hub-fallback.yml" \
  --profile demo --profile seed \
  config --format json > "$TMP_DIR/demo-compose-fallback.json"
docker compose \
  --env-file "$TMP_DIR/demo.env" \
  --project-directory "$REPO_ROOT" \
  --project-name teagram-demo \
  --file "$REPO_ROOT/docker-compose.yml" \
  --file "$SCRIPT_DIR/teagram-dev-tailnet.compose.yaml" \
  --profile demo --profile seed \
  config --format json > "$TMP_DIR/tailnet-compose.json"

test_edge_image=$(printenv TEAGRAM_TEST_NGINX_IMAGE 2>/dev/null || true)
[[ -n "$test_edge_image" ]] ||
  test_edge_image=$(jq -er '.services.edge.image' "$TMP_DIR/demo-compose.json")
docker_arch=$(docker info --format '{{.Architecture}}')
case "$docker_arch" in
  amd64|x86_64) test_edge_platform=linux/amd64 ;;
  arm64|aarch64) test_edge_platform=linux/arm64 ;;
  *) printf 'unsupported Docker architecture for edge contract: %s\n' "$docker_arch" >&2; exit 1 ;;
esac
jq --arg image "$test_edge_image" --arg platform "$test_edge_platform" \
  '.services.edge.image = $image | .services.edge.platform = $platform' \
  "$TMP_DIR/demo-compose.json" > "$TMP_DIR/demo-compose-test.json"

python3 - "$TMP_DIR/demo-compose.json" "$TMP_DIR/demo-compose-fallback.json" \
  "$TMP_DIR/tailnet-compose.json" "$SCRIPT_DIR" <<'PY'
import json
import pathlib
import subprocess
import sys


def load(path: str) -> dict:
    value = json.loads(pathlib.Path(path).read_text(encoding="utf-8"))
    if not isinstance(value, dict):
        raise SystemExit("Compose returned a non-object document")
    return value


def require(condition: bool, message: str) -> None:
    if not condition:
        raise SystemExit(message)


def demo_contract(compose: dict, tailnet: bool) -> None:
    services = compose["services"]
    networks = compose["networks"]
    expected_services = {
        "demo-probe", "demo-seed", "edge", "migrate", "postgres", "teagramd", "teagramd-seed"
    }
    if tailnet:
        expected_services.add("edge-tailnet")
    require(set(services) == expected_services, "demo profile service set changed")
    server = services["teagramd"]
    environment = server["environment"]
    server_networks = server["networks"]
    expected_demo_image = (
        "registry.tailaa4918.ts.net/teagram-server/teagram-server-demo@sha256:"
        + "a" * 64
    )
    for service_name in ("teagramd", "teagramd-seed", "demo-seed", "demo-probe"):
        require(
            services[service_name]["image"] == expected_demo_image,
            f"{service_name} does not use the digest-pinned tailnet demo image",
        )

    require(server.get("read_only") is True, "server root filesystem is writable")
    require(server.get("ports", []) == [], "server publishes a host port")
    require(server["mem_limit"] == "469762048", "server memory limit changed")
    require(server["memswap_limit"] == "469762048", "server memory plus swap limit changed")
    require(server["cpus"] == 1, "server CPU limit changed")
    require(server["pids_limit"] == 256, "server process limit changed")
    require(server["restart"] == "unless-stopped", "server restart policy changed")
    mounts = server["volumes"]
    require(
        any(mount.get("type") == "volume" and mount.get("source") == "tgkey" and
            mount.get("target") == "/var/lib/teagramd" for mount in mounts),
        "persistent server identity volume changed",
    )
    require(
        environment["TG_ERASURE_JOURNAL_DIR"] == "/var/lib/teagramd-erasure-journal",
        "server erasure journal directory changed",
    )
    require(
        any(mount.get("type") == "volume" and mount.get("source") == "erasure_journal" and
            mount.get("target") == "/var/lib/teagramd-erasure-journal" and
            not mount.get("read_only", False) for mount in mounts),
        "persistent writable erasure journal volume changed",
    )
    require(
        any(mount.get("type") == "volume" and mount.get("source") == "tgblobs" and
            mount.get("target") == "/var/lib/teagramd-blobs" and not mount.get("read_only", False)
            for mount in mounts),
        "persistent blob volume changed",
    )
    require(
        any(mount.get("type") == "bind" and mount.get("target") == "/run/teagramd/blob-mode" and
            mount.get("read_only") is True for mount in mounts),
        "blob authority is not mounted read-only",
    )
    require(compose["volumes"]["tgkey"]["name"] == "teagram-demo_tgkey", "identity volume name changed")
    require(
        compose["volumes"]["erasure_journal"]["name"] == "teagram-demo_erasure_journal",
        "erasure journal volume name changed",
    )
    require(compose["volumes"]["pgdata"]["name"] == "teagram-demo_pgdata", "database volume name changed")
    require(compose["volumes"]["tgblobs"]["name"] == "teagram-demo_tgblobs", "blob volume name changed")
    require(
        compose["volumes"]["tgblobs"]["driver_opts"]["device"] == "/srv/teagram-demo-blobs/data",
        "configured blob data path changed",
    )
    require(
        {secret["source"] for secret in server["secrets"]} == {
            "teagram_demo_turnstile", "teagram_demo_turnstile_qa_bypass"
        },
        "server secret mounts changed",
    )
    require(
        "TG_TURNSTILE_SECRET_KEY" not in environment and "TG_TURNSTILE_QA_BYPASS_TOKEN" not in environment,
        "Turnstile secret value is present in the server environment",
    )
    require(server["environment"]["TG_WEBSOCKET_LISTEN_ADDR"] == "", "legacy WebSocket listener remains public")
    require(environment["TG_PUBLIC_WEBSOCKET_LISTEN_ADDR"] == ":2446", "public WebSocket listener is unavailable")
    require(environment["TG_PUBLIC_REGISTRATION"] == "open", "public registration policy changed")
    require(environment["TG_PUBLIC_WEBSOCKET_BROWSER_ONLY"] == "true", "public browser-only policy changed")
    origins = environment["TG_PUBLIC_WEBSOCKET_ALLOWED_ORIGINS"].split(",")
    public_origins = ["https://web.teagram.io", "https://demo.teagram.io"]
    expected_origins = public_origins + (["https://teagram-dev.tailaa4918.ts.net"] if tailnet else [])
    require(origins == expected_origins, "public WebSocket origin policy changed")
    require(environment["TG_CLIENT_ADDR_TRUST"] == "cf-connecting-ip", "public listener trust mode changed")
    require(environment["TG_CLIENT_ADDR_PROXY_CIDRS"] == "", "generic forwarded-address trust is enabled")
    require(
        environment["TG_CLIENT_ADDR_CF_PROXY_CIDRS"] == "198.18.130.2/32,198.18.130.5/32",
        "Cloudflare source allowlist does not contain both pinned edge addresses",
    )
    require(all(environment.get(key) == "" for key in ("HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY")), "server environment selects an outbound proxy")
    require(sorted(server_networks) == ["backend", "demo_egress"], "server network attachments changed")
    require(server_networks["backend"]["ipv4_address"] == "198.18.130.253", "server backend address changed")
    require(server_networks["demo_egress"]["ipv4_address"] == "198.18.132.2", "server egress address changed")
    require(server_networks["demo_egress"]["gw_priority"] == 1, "direct egress bridge is not the server's default route")
    require(networks["backend"]["name"] == "teagram-demo_backend", "backend bridge name changed")
    require(networks["backend"]["internal"] is True, "backend bridge has external routing")
    require(networks["demo_egress"]["name"] == "teagram-demo_demo_egress", "egress bridge name changed")
    require(networks["demo_egress"].get("internal", False) is False, "direct egress bridge is internal")
    require(networks["demo_egress"]["enable_ipv6"] is False, "direct egress bridge enables IPv6")
    require(networks["demo_egress"]["ipam"]["config"][0]["subnet"] == "198.18.132.0/29", "direct egress subnet changed")
    egress_services = [name for name, service in services.items() if "demo_egress" in service.get("networks", {})]
    require(egress_services == ["teagramd"], "another service shares the direct egress bridge")

    for service_name in ("teagramd-seed", "teagramd-maintenance", "teagramd-bootstrap"):
        service = services.get(service_name)
        if service is None:
            continue
        require(
            service["environment"].get("TG_ERASURE_JOURNAL_DIR") == "/var/lib/teagramd-erasure-journal"
            and any(
                mount.get("type") == "volume"
                and mount.get("source") == "erasure_journal"
                and mount.get("target") == "/var/lib/teagramd-erasure-journal"
                for mount in service.get("volumes", [])
            ),
            f"{service_name} does not retain the database erasure journal",
        )
        require(sorted(service.get("networks", {})) == ["backend"], f"{service_name} is attached outside the private seed lane")
        if service_name == "teagramd-seed":
            seed_environment = service["environment"]
            require(seed_environment["TG_CLIENT_ADDR_TRUST"] == "socket", "seed server trusts a forwarded address")
            require(seed_environment["TG_CLIENT_ADDR_CF_PROXY_CIDRS"] == "", "seed server has a public edge allowlist")
            require(seed_environment["TG_PUBLIC_WEBSOCKET_LISTEN_ADDR"] == "", "seed server enables the public listener")
            require(seed_environment["TG_PUBLIC_WEBSOCKET_ADVERTISE_ADDR"] == "", "seed server advertises a public listener")
            require(seed_environment["TG_PUBLIC_WEBSOCKET_BROWSER_ONLY"] == "false", "seed server requires a public WebSocket listener")

    ingress = services["edge"]
    require(ingress["depends_on"]["teagramd"]["condition"] == "service_started", "public edge does not target the server")
    require(ingress["networks"]["backend"]["ipv4_address"] == "198.18.130.2", "public edge backend address changed")
    require(len(ingress["ports"]) == 1, "public edge listener count changed")
    require(ingress["ports"][0]["host_ip"] == "127.0.0.1", "public edge origin is not loopback-only")
    require(str(ingress["ports"][0]["target"]) == "8080", "public edge origin port changed")
    public_server_count = [
        name for name, service in services.items()
        if service.get("environment", {}).get("TG_PUBLIC_WEBSOCKET_LISTEN_ADDR") == ":2446"
    ]
    require(public_server_count == ["teagramd"], "Compose has more than one public server")
    require(
        all(str(port["target"]) not in {"2443", "2446"} for service in services.values() for port in service.get("ports", [])),
        "MTProto or WebSocket server port is published",
    )

    if tailnet:
        tailnet_edge = services["edge-tailnet"]
        require(tailnet_edge["networks"]["backend"]["ipv4_address"] == "198.18.130.5", "tailnet edge backend address changed")
        backend_addresses = []
        for service in services.values():
            if "demo" not in service.get("profiles", []):
                continue
            backend = service.get("networks", {}).get("backend")
            if isinstance(backend, dict) and backend.get("ipv4_address"):
                backend_addresses.append(backend["ipv4_address"])
        require(len(backend_addresses) == len(set(backend_addresses)), "backend services have duplicate static addresses")
        require(tailnet_edge["depends_on"]["teagramd"]["condition"] == "service_started", "tailnet edge does not target the server")
        require(tailnet_edge["networks"]["teagram-dev-tailnet"] is not None, "tailnet edge has no tailnet listener bridge")
        require(
            "https://teagram-dev.tailaa4918.ts.net" in origins,
            "tailnet origin is missing from the server policy",
        )
    else:
        require(sorted(ingress["networks"]) == ["backend", "edge"], "public edge network attachments changed")

    probe = services["demo-probe"]
    require(sorted(probe["networks"]) == ["backend"], "address-trust probe can reach direct egress")
    require(probe["networks"]["backend"]["ipv4_address"] == "198.18.130.4", "address-trust probe peer changed")


normal = load(sys.argv[1])
fallback = load(sys.argv[2])
tailnet = load(sys.argv[3])
script_dir = pathlib.Path(sys.argv[4])
demo_contract(normal, tailnet=False)
demo_contract(fallback, tailnet=False)
demo_contract(tailnet, tailnet=True)

demo_common = (script_dir / "demo-common.sh").read_text(encoding="utf-8")
removed_services_guard = '([.services | keys[] | select(. == "haproxy" or . == "turnstile-egress" or startswith("teagramd-next"))] | length) == 0'
require(
    f"and {removed_services_guard}" in demo_common,
    "demo render guard allows removed services",
)
for service_name in ("haproxy", "turnstile-egress", "teagramd-next", "teagramd-next-seed"):
    guard_result = subprocess.run(
        ["jq", "-e", removed_services_guard],
        input=json.dumps({"services": {service_name: {}}}),
        text=True,
        capture_output=True,
    )
    require(guard_result.returncode != 0, f"demo render guard permits removed service {service_name}")
allowed_services_result = subprocess.run(
    ["jq", "-e", removed_services_guard],
    input=json.dumps({"services": {"teagramd": {}, "edge": {}}}),
    text=True,
    capture_output=True,
)
require(allowed_services_result.returncode == 0, "demo render guard rejects the current service set")

for path, required in (
    ("nginx-config/nginx.conf", "proxy_set_header CF-Connecting-IP $http_cf_connecting_ip;"),
    ("nginx-tailnet.conf", "proxy_set_header CF-Connecting-IP $remote_addr;"),
):
    content = (script_dir / path).read_text(encoding="utf-8")
    require("set $teagramd http://teagramd:2446;" in content, f"{path} does not route to the public WebSocket listener")
    require(required in content, f"{path} does not forward the intended client address")

main = (script_dir / "deploy-main.sh").read_text(encoding="utf-8")
require("ops/install-demo-egress-input-firewall.sh\" apply" in main, "deploy does not install the host INPUT policy")
require("probe_untrusted_client_address.py" in main, "deploy omits the untrusted backend peer probe")
require('probe_tailnet_isolation.py" --charlie' in main, "deploy omits the charlie egress isolation probe")
preflight = main.split("demo_check_edge_config() {", 1)[1].split("\n}", 1)[0]
require("--network none" in preflight, "Nginx syntax preflight attaches to the live demo networks")
require("docker run --rm" in preflight, "Nginx syntax preflight does not use a disposable container")
require(main.index('"$SCRIPT_DIR/ops/install-demo-egress-input-firewall.sh" apply') < main.index("ROLLOUT_STARTED=1"), "host INPUT policy is not installed before server replacement")
require(main.index("\ndemo_backup_database\n") < main.index("ROLLOUT_STARTED=1"), "database backup is not completed before server replacement")
rollout = main.split("# The single public server is stopped before replacing its image.", 1)[1]
require("demo_remove_retired_runtime_containers \"$TARGET_RENDER\"" in rollout, "deploy does not remove retired server and orphan containers before reseeding")
require(rollout.index("demo_remove_retired_runtime_containers \"$TARGET_RENDER\"") < rollout.index("demo_seed_compose up -d --no-deps teagramd"), "retired containers can hold the direct server address during reseed")
require(rollout.index('"$SCRIPT_DIR/seed-demo.sh" --verify-turnstile --endpoint teagramd:2443') < rollout.index("demo_compose up -d --no-deps --remove-orphans --force-recreate --wait --wait-timeout 120 edge"), "edge starts before Siteverify validation")
require(rollout.index('probe_tailnet_isolation.py" --charlie') < rollout.index("demo_compose up -d --no-deps --remove-orphans --force-recreate --wait --wait-timeout 120 edge"), "edge starts before the charlie egress probe")

firewall = (script_dir / "ops/install-demo-egress-input-firewall.sh").read_text(encoding="utf-8")
require(
    "EGRESS_SOURCE_CIDR=198.18.132.0/29" in firewall
    and "BACKEND_SOURCE_CIDR=198.18.130.253/32" in firewall,
    "host INPUT policy does not cover both teagramd bridge addresses",
)
require(
    "-I INPUT 1 -s 198.18.132.0/29 -j DROP" in firewall
    and "-I INPUT 1 -s 198.18.130.253/32 -j DROP" in firewall,
    "host INPUT policy does not block both teagramd bridge paths",
)
rule_selector = '$1 == "-A" { print; count++; if (count == 2) exit }'
require(
    'first_rules=$(awk \'$1 == "-A" { print; count++; if (count == 2) exit }\' <<< "$rules")' in firewall,
    "host INPUT policy check does not inspect both rules after the built-in policy",
)
expected_rules = [
    "-A INPUT -s 198.18.130.253/32 -j DROP",
    "-A INPUT -s 198.18.132.0/29 -j DROP",
]
rules = "-P INPUT ACCEPT\n" + "\n".join(expected_rules) + "\n-A INPUT -j ACCEPT\n"
first_rules = subprocess.run(
    ["awk", rule_selector], input=rules, text=True, capture_output=True, check=True
).stdout.rstrip("\n").splitlines()
require(first_rules == expected_rules, "host INPUT policy check misses a teagramd bridge path")
require("Before=docker.service" in firewall, "host INPUT policy is not restored before Docker starts")
init = (script_dir / "init-demo.sh").read_text(encoding="utf-8")
require('if [[ "$DEMO_DEPLOY_TARGET" != lima ]]; then' in init and "install-demo-egress-input-firewall.sh\" apply" in init, "initial install does not limit the host firewall to charlie")
cleanup = init.split("cleanup() {", 1)[1].split("\n}", 1)[0]
require("demo_tailnet_compose stop edge-tailnet" in cleanup, "failed initial install can leave the tailnet edge serving")
resume = init.split('if [[ -e "$MODE_FILE" || -L "$MODE_FILE" ]]; then', 1)[1].split("\nfi\n[[ \"$ACTIVE_SERVER\"", 1)[0]
require("demo_tailnet_compose stop edge-tailnet" in resume, "initial install resume can leave the tailnet edge serving during reseed")
PY

while IFS= read -r -d '' script; do
  bash -n "$script"
done < <(find "$SCRIPT_DIR" -maxdepth 2 -type f -name '*.sh' ! -path "$SCRIPT_DIR/lima/*" -print0)

bash "$SCRIPT_DIR/test-deploy-charlie-rollback.sh"
bash "$SCRIPT_DIR/test-client-address-log.sh"
bash "$SCRIPT_DIR/test-postgres-config-transition.sh"
"$SCRIPT_DIR/test-wipe-weekly-resume.sh" "$TMP_DIR/wipe-weekly-resume"
"$SCRIPT_DIR/test-wipe-weekly-lima.sh" "$TMP_DIR/wipe-weekly-lima"
python3 "$SCRIPT_DIR/blob-mode/test-blob-mode-state.py"
python3 "$SCRIPT_DIR/test-validate-env.py"
python3 "$SCRIPT_DIR/test-fragment-link-host.py"
bash "$SCRIPT_DIR/test-forced-command.sh" "$TMP_DIR/demo-compose-test.json"
bash "$SCRIPT_DIR/test-forced-command-rollback.sh" "$TMP_DIR/demo-compose-test.json"
if [[ "$EUID" == 0 ]] || sudo -n true >/dev/null 2>&1; then
  "$SCRIPT_DIR/test-identity-import.sh"
else
  printf 'skip - identity import contract requires root or passwordless sudo\n'
fi
python3 "$SCRIPT_DIR/test_update_turnstile_signin.py"
bash "$SCRIPT_DIR/test-turnstile-signin-rollout.sh"
python3 "$SCRIPT_DIR/test-probe-tailnet-isolation.py"
python3 "$SCRIPT_DIR/test-probe-untrusted-client-address.py"
python3 "$SCRIPT_DIR/test-smoke-handshake.py"
go test ./cmd/demo-seed
python3 "$SCRIPT_DIR/test-rotate-qa-bypass-token.py"
python3 "$SCRIPT_DIR/test-web-publication-rollout.py"
bash "$SCRIPT_DIR/test-image-release.sh"
bash "$SCRIPT_DIR/test-ops-menu.sh"
bash "$SCRIPT_DIR/test-demo-scheduling.sh"
bash "$SCRIPT_DIR/test-tailnet-source-address.sh"
bash "$SCRIPT_DIR/lima/test-lima-compose.sh"
bash "$SCRIPT_DIR/lima/test-deploy-contract.sh"
printf 'demo Compose and deployment contract holds\n'
