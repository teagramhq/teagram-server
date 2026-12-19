#!/usr/bin/env bash
# shellcheck disable=SC2016 # Literal snippets intentionally match workflow source.
set -Eeuo pipefail

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -P "$SCRIPT_DIR/../.." && pwd)
COMPOSE=$REPO_ROOT/docker-compose.yml
WORKFLOW=$REPO_ROOT/.github/workflows/deploy-qa-invite.yml
BROWSER_WORKFLOW=$REPO_ROOT/.github/workflows/real-client-browser-flow.yml
CI_WORKFLOW=$REPO_ROOT/.github/workflows/ci.yml
FORCED_COMMAND=$REPO_ROOT/deploy/teagram-demo/forced-command.sh
WRITER=$SCRIPT_DIR/qa-account-writer.sh
REMOTE=$SCRIPT_DIR/remote.sh
INSTALLER=$REPO_ROOT/deploy/teagram-demo/ops/install-qa-invite-command.sh
ROLLBACK_TEST=$SCRIPT_DIR/test-qa-invite-rollback.sh
LEGACY_CLEANUP_TEST=$SCRIPT_DIR/test-qa-invite-legacy-cleanup.sh
ROOT_PROFILE_UPGRADE_TEST=$SCRIPT_DIR/test-qa-invite-root-profile-upgrade.sh
ROLLBACK=$SCRIPT_DIR/rollback.sh
TLS_HELPER=$SCRIPT_DIR/tls.sh
TLS_TEST=$SCRIPT_DIR/test-qa-invite-tls.sh
NGINX=$SCRIPT_DIR/nginx.conf
QA_BROWSER_FLOW=$SCRIPT_DIR/test-qa-invite-browser-flow.sh
QA_BROWSER_RUNNER=$SCRIPT_DIR/test-qa-invite-browser-flow.cjs
QA_HUB_FALLBACK_COMPOSE=$SCRIPT_DIR/compose.hub-fallback.yml
QA_SUPPORT_PULLER=$SCRIPT_DIR/pull-support-images.sh
QA_SUPPORT_PULL_TEST=$SCRIPT_DIR/test-pull-support-images.sh
COMPOSE_IMAGE_PULLER=$REPO_ROOT/.github/scripts/pull-compose-service-images.sh
QA_BUILD_IMAGE_HELPER=$SCRIPT_DIR/build-server-image.sh
QA_BUILD_IMAGE_TEST=$SCRIPT_DIR/test-build-server-image.sh
LIVE_SNAPSHOT=$SCRIPT_DIR/testdata/live-state.json
CONTRACT_TMP=$(mktemp -d)
trap 'rm -rf -- "$CONTRACT_TMP"' EXIT

fail() {
  printf 'qa-invite contract: %s\n' "$1" >&2
  exit 1
}

for path in "$COMPOSE" "$WORKFLOW" "$BROWSER_WORKFLOW" "$CI_WORKFLOW" "$FORCED_COMMAND" "$WRITER" "$REMOTE" "$INSTALLER" "$ROLLBACK" "$ROLLBACK_TEST" "$LEGACY_CLEANUP_TEST" "$ROOT_PROFILE_UPGRADE_TEST" "$TLS_HELPER" "$TLS_TEST" "$NGINX" "$QA_BROWSER_FLOW" "$QA_BROWSER_RUNNER" "$QA_HUB_FALLBACK_COMPOSE" "$QA_SUPPORT_PULLER" "$QA_SUPPORT_PULL_TEST" "$COMPOSE_IMAGE_PULLER" "$QA_BUILD_IMAGE_HELPER" "$QA_BUILD_IMAGE_TEST" "$LIVE_SNAPSHOT"; do
  [[ -f "$path" && ! -L "$path" ]] || fail "missing regular file: $path"
done

bash -n "$FORCED_COMMAND" "$WRITER" "$REMOTE" "$INSTALLER" "$ROLLBACK" "$ROLLBACK_TEST" "$LEGACY_CLEANUP_TEST" "$ROOT_PROFILE_UPGRADE_TEST" "$TLS_HELPER" "$TLS_TEST" "$QA_BROWSER_FLOW" "$QA_SUPPORT_PULLER" "$QA_SUPPORT_PULL_TEST" "$COMPOSE_IMAGE_PULLER" "$QA_BUILD_IMAGE_HELPER" "$QA_BUILD_IMAGE_TEST" || fail 'shell syntax failed'
node --check "$QA_BROWSER_RUNNER" || fail 'QA browser runner syntax failed'
python3 - "$REMOTE" <<'PY'
import sys
from pathlib import Path

source = Path(sys.argv[1]).read_text(encoding="utf-8")
for expected in (
    'install -d -o root -g root -m 1777 "$tls_edge_tmp_dir"',
    '[[ "$(stat -c \'%u:%g:%a\' "$tls_edge_tmp_dir")" == \'0:0:1777\'',
):
    if expected not in source:
        raise SystemExit(f"remote.sh: missing /tmp directory ownership guard: {expected}")

start = source.index("do_up() {")
end = source.index("\n}", start)
body = source[start:end]
if body.index("prepare_runtime_tmp_dirs\n") > body.index("compose_up"):
    raise SystemExit("remote.sh: QA /tmp directories must be prepared before Compose up")
PY
python3 "$REPO_ROOT/.github/scripts/test_real_server_fixture_gate.py" \
  RealServerFixtureGateTests.test_qa_invite_verification_token_is_process_scoped \
  RealServerFixtureGateTests.test_qa_invite_uses_resolved_live_publication || fail 'QA browser release identity contract failed'
grep -Fq 'Exercise the QA invite TLS edge and Web artifact' "$BROWSER_WORKFLOW" || fail 'CI does not exercise the QA invite TLS edge and Web artifact'
grep -Fq 'bash deploy/qa-invite/test-qa-invite-browser-flow.sh' "$BROWSER_WORKFLOW" || fail 'CI does not run the QA invite browser regression'
grep -Fq 'id: sticker-bundle-cache' "$BROWSER_WORKFLOW" || fail 'QA browser job does not restore the validated sticker bundle'
grep -Fq 'node22-python3.12.15-${{' "$BROWSER_WORKFLOW" || fail 'QA sticker bundle cache key does not match the generated toolchain'
grep -Fq 'tools/stickerbundle/package-lock.json' "$BROWSER_WORKFLOW" || fail 'QA sticker bundle cache key omits its Node lockfile'
LICENSE_STICKER_CACHE_KEY=$(sed -n 's/^[[:space:]]*key: \(sticker-bundle-.*\)$/\1/p' "$CI_WORKFLOW")
BROWSER_STICKER_CACHE_KEY=$(sed -n 's/^[[:space:]]*key: \(sticker-bundle-.*\)$/\1/p' "$BROWSER_WORKFLOW")
[[ -n "$LICENSE_STICKER_CACHE_KEY" && "$LICENSE_STICKER_CACHE_KEY" == "$BROWSER_STICKER_CACHE_KEY" ]] || fail 'QA browser job does not reuse the license-checked sticker bundle cache key'
LICENSE_STICKER_CACHE_PATH=$(awk '/id: sticker-bundle-cache/{restore=1} restore && /^[[:space:]]*path:/{sub(/^[[:space:]]*path:[[:space:]]*/, ""); print; exit}' "$CI_WORKFLOW")
BROWSER_STICKER_CACHE_PATH=$(awk '/id: sticker-bundle-cache/{restore=1} restore && /^[[:space:]]*path:/{sub(/^[[:space:]]*path:[[:space:]]*/, ""); print; exit}' "$BROWSER_WORKFLOW")
[[ -n "$LICENSE_STICKER_CACHE_PATH" && "$LICENSE_STICKER_CACHE_PATH" == "$BROWSER_STICKER_CACHE_PATH" ]] || fail 'QA browser job does not reuse the license-checked sticker bundle cache path'
grep -Fq 'tools/stickerbundle/generate.sh --output "$RUNNER_TEMP/sticker-bundle"' "$BROWSER_WORKFLOW" || fail 'QA browser job does not generate the sticker bundle on a cache miss'
grep -Fq 'STICKER_BUNDLE_DIR: ${{ runner.temp }}/sticker-bundle' "$BROWSER_WORKFLOW" || fail 'QA browser flow does not use the cached sticker bundle path'
grep -Fq -- '--build-context sticker-bundle="$(dirname "$STICKER_BUNDLE_DIR")"' "$QA_BROWSER_FLOW" || fail 'QA server image does not use the validated sticker bundle'
grep -Fq -- '--build-arg STICKER_BUNDLE_SOURCE=sticker-bundle' "$QA_BROWSER_FLOW" || fail 'QA server image build does not select the validated sticker bundle'
grep -Fq 'cat "$log_file" >&2' "$QA_BUILD_IMAGE_HELPER" || fail 'QA server image build failure hides its diagnostic'
grep -Fq "certutil -d \"sql:\$TEST_HOME/.pki/nssdb\" -A -t 'C,,'" "$QA_BROWSER_FLOW" || fail 'QA browser smoke does not trust the test CA in Chromium'
! grep -Eq 'ignoreHTTPSErrors|ignore-certificate-errors|--insecure' "$QA_BROWSER_FLOW" "$QA_BROWSER_RUNNER" || fail 'QA browser smoke bypasses TLS verification'
grep -Fq 'attempt <= 3' "$QA_BROWSER_RUNNER" || fail 'QA Web browser smoke does not repeat sign-in three times'
if ! grep -Fq 'HTTP/[0-9.]+' "$QA_BROWSER_FLOW" || ! grep -Fq ' 101(' "$QA_BROWSER_FLOW"; then
  fail 'QA browser smoke does not assert accepted WebSocket upgrades'
fi

grep -Fq 'TEAGRAM_QA_INVITE_BIND_ADDRESS=10.96.46.70' "$SCRIPT_DIR/.env.example" || fail 'Compose bind is not private to the demo LXC address'
grep -Fq 'TEAGRAM_QA_INVITE_PROJECT_NAME=teagram-qa-invite' "$REMOTE" || fail 'Compose project name changed'
grep -Fq 'for suffix in postgres identity blobs erasure-journal;' "$REMOTE" || fail 'QA deployment does not preserve the erasure journal volume'
grep -Fq 'external: true' "$COMPOSE" || fail 'QA persistent volumes must be externally retained'
grep -Fq 'internal: true' "$COMPOSE" || fail 'QA backend network must be internal'
grep -Fq 'TG_REGISTRATION: invite' "$COMPOSE" || fail 'raw MTProto registration must use invite mode'
grep -Fq 'TG_USER_INVITE_QUOTA: "5"' "$COMPOSE" || fail 'invite quota must be five'
grep -Fq 'TG_USER_INVITE_MIN_ACCOUNT_AGE: 0' "$COMPOSE" || fail 'new operator accounts must be allowed to issue invites'
grep -Fq 'TG_PUBLIC_REGISTRATION: invite' "$COMPOSE" || fail 'WebSocket registration must use invite mode'
grep -Fq 'TG_PUBLIC_WEBSOCKET_ALLOWED_ORIGINS: https://web.teagram.io,https://teagram-demo.incus' "$COMPOSE" || fail 'QA Web origin is not allowed for API WebSockets'
grep -Fq 'map $ssl_preread_protocol $qa_invite_upstream {' "$NGINX" || fail 'QA TLS edge does not classify TLS and raw MTProto traffic'
grep -Fq '"" 127.0.0.1:2444;' "$NGINX" || fail 'raw MTProto traffic does not use the loopback relay'
grep -Fq 'default 127.0.0.1:8443;' "$NGINX" || fail 'TLS traffic does not use the loopback HTTPS listener'
grep -Fq 'listen 8444;' "$NGINX" || fail 'QA TLS edge stream listener is missing'
grep -Fq 'ssl_preread on;' "$NGINX" || fail 'QA TLS edge does not inspect the TLS ClientHello'
grep -Fq 'access_log /dev/stdout qa_stream;' "$NGINX" || fail 'QA stream connections are not recorded in container logs'
grep -Fq '$upstream_addr' "$NGINX" || fail 'QA stream connection logs omit the selected upstream'
stream_listener=$(sed -n '/listen 8444;/,/^  }/p' "$NGINX")
grep -Fq 'preread_timeout 5s;' <<< "$stream_listener" || fail 'QA TLS and raw MTProto classification timeout must be five seconds'
grep -Fq 'proxy_protocol on;' "$NGINX" || fail 'QA stream listener does not preserve the peer address to loopback'
grep -Fq 'listen 127.0.0.1:2444 proxy_protocol;' "$NGINX" || fail 'raw MTProto relay is not restricted to loopback'
grep -Fq 'proxy_pass teagramd:2443;' "$NGINX" || fail 'raw MTProto does not reach teagramd:2443'
[[ $(grep -Fc 'proxy_protocol on;' "$NGINX" || true) -eq 1 ]] || fail 'raw MTProto relay must strip PROXY protocol before teagramd'
grep -Fq 'listen 127.0.0.1:8443 ssl proxy_protocol;' "$NGINX" || fail 'QA HTTPS listener is not loopback-only'
[[ $(grep -Fc 'set_real_ip_from 127.0.0.1/32;' "$NGINX" || true) -eq 2 ]] || fail 'QA edge trusts a PROXY protocol sender other than its loopback hops'
[[ $(grep -Fc 'real_ip_header proxy_protocol;' "$NGINX" || true) -eq 1 ]] || fail 'QA HTTPS edge does not resolve the validated browser peer address only at the HTTP layer'
[[ $(grep -Fc 'proxy_set_header CF-Connecting-IP $remote_addr;' "$NGINX" || true) -eq 2 ]] || fail 'QA WebSocket and discovery do not forward the resolved client address'
! grep -Fq '$http_cf_connecting_ip' "$NGINX" || fail 'QA TLS edge trusts a client-supplied CF-Connecting-IP value'
grep -Fq 'listen 127.0.0.1:9443 ssl;' "$NGINX" || fail 'QA TLS health listener is missing'
grep -Fq 'https://127.0.0.1:9443/' "$COMPOSE" || fail 'QA TLS healthcheck does not use the local non-PROXY listener'
grep -Fq 'TG_TURNSTILE_SIGNIN_ENABLED: "false"' "$COMPOSE" || fail 'Turnstile must be disabled and reported absent'
grep -Fq 'TEAGRAM_QA_INVITE_IMAGE_REF' "$COMPOSE" || fail 'server image must be selected by immutable digest'
grep -Fq 'RELEASES_DIR=$STATE_DIR/releases' "$FORCED_COMMAND" || fail 'reviewed Compose snapshots must be retained under QA state'
grep -Fq 'QA_INVITE_REPO_ROOT="$RELEASE_DIR"' "$FORCED_COMMAND" || fail 'remote operations must use the persistent reviewed snapshot'
grep -Fq 'mktemp -d "$RELEASES_DIR/.${SHA}.XXXXXXXX"' "$FORCED_COMMAND" || fail 'release snapshots must be staged on the state filesystem'
grep -Fq 'mv -T -- "$WORK_DIR" "$RELEASE_DIR"' "$FORCED_COMMAND" || fail 'release snapshots must be published atomically'
! grep -Fq 'mktemp -d /tmp/teagram-qa-invite.' "$FORCED_COMMAND" || fail 'reviewed Compose snapshots must not be extracted under /tmp'
test_sha=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
test_state_dir=/opt/teagram-demo/.state/qa-invite
test_project_dir=$test_state_dir/releases/$test_sha
cat > "$CONTRACT_TMP/qa-invite.env" <<ENV
POSTGRES_PASSWORD=0000000000000000000000000000000000000000000000000000000000000000
TG_AUTHKEY_ENC_KEY=1111111111111111111111111111111111111111111111111111111111111111
TEAGRAM_QA_INVITE_IMAGE_REF=registry.tailaa4918.ts.net/teagram-server/teagram-server-demo@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
TEAGRAM_QA_INVITE_BIND_ADDRESS=10.96.46.70
TEAGRAM_QA_INVITE_STATE_DIR=$test_state_dir
ENV
TEAGRAM_QA_INVITE_PROJECT_NAME=teagram-qa-invite TG_PUBLIC_LINK_PREFIX=https://invalid.example/ \
  docker compose --project-name teagram-qa-invite --project-directory "$test_project_dir" \
  --env-file "$CONTRACT_TMP/qa-invite.env" --file "$COMPOSE" --profile qa-invite \
  config --format json > "$CONTRACT_TMP/compose.json" ||
  fail 'could not render QA Compose bind sources'
TEAGRAM_QA_INVITE_PROJECT_NAME=teagram-qa-invite TG_PUBLIC_LINK_PREFIX=https://invalid.example/ \
  docker compose --project-name teagram-qa-invite --project-directory "$test_project_dir" \
  --env-file "$CONTRACT_TMP/qa-invite.env" --file "$COMPOSE" --file "$QA_HUB_FALLBACK_COMPOSE" --profile qa-invite \
  config --format json > "$CONTRACT_TMP/compose-hub-fallback.json" ||
  fail 'could not render the pinned Docker Hub fallback Compose configuration'
jq -e '
  .services["qa-invite-postgres"].image == "docker.io/library/postgres@sha256:d8703cd7fba306b9fec9268ecedfa8a966846c053036a60e3635791957eb2f66"
  and .services["qa-invite-migrate"].image == "docker.io/arigaio/atlas@sha256:bb21d31eaf260e43513a35b87be575cecf8ab556795aa8c039e7bb3b43bdd3fe"
  and .services["qa-invite-tls-edge"].image == "docker.io/library/nginx@sha256:09ab424a8c788f8d0fe3a64429f6d19dfa526885c8609b748d0943a75dcb9f8c"
' "$CONTRACT_TMP/compose-hub-fallback.json" >/dev/null || fail 'Docker Hub fallback changed a pinned QA support image'
cat > "$CONTRACT_TMP/qa-support-images.jq" <<'JQ'
def image_identity:
  capture("^(?<name>.+)@(?<digest>sha256:[0-9a-f]{64})$") as $image
  | ($image.name | split("/")) as $parts
  | (if ($parts[0] | test("[.:]")) then $parts[1:] else $parts end) as $repo_parts
  | ($repo_parts[-1] | sub(":[^/]+$"; "")) as $last
  | {
      repository: (($repo_parts[0:-1] + [$last]) | join("/")),
      digest: $image.digest
    };
def support_image_identities:
  [
    .["qa-invite-postgres"].image,
    .["qa-invite-migrate"].image,
    .["qa-invite-tls-edge"].image
  ] | map(image_identity);
.services as $fallback
| ($base[0].services | support_image_identities) == ($fallback | support_image_identities)
JQ
# Registry prefixes and optional tags may differ, but each outage fallback must
# resolve to the same repository and immutable digest as the mirror image.
jq -e --slurpfile base "$CONTRACT_TMP/compose.json" -f "$CONTRACT_TMP/qa-support-images.jq" \
  "$CONTRACT_TMP/compose-hub-fallback.json" >/dev/null || fail 'Docker Hub fallback images differ from the mirror repositories or digests'
jq '.services["qa-invite-postgres"].image |= sub("sha256:[0-9a-f]{64}$"; "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee")' \
  "$CONTRACT_TMP/compose.json" > "$CONTRACT_TMP/compose-mismatched-image.json"
if jq -e --slurpfile base "$CONTRACT_TMP/compose-mismatched-image.json" \
  -f "$CONTRACT_TMP/qa-support-images.jq" "$CONTRACT_TMP/compose-hub-fallback.json" >/dev/null; then
  fail 'QA support image contract accepted a mirror and fallback digest mismatch'
fi
jq -S '.services | map_values(del(.image))' "$CONTRACT_TMP/compose.json" > "$CONTRACT_TMP/base-services.json"
jq -S '.services | map_values(del(.image))' "$CONTRACT_TMP/compose-hub-fallback.json" > "$CONTRACT_TMP/fallback-services.json"
cmp -s "$CONTRACT_TMP/base-services.json" "$CONTRACT_TMP/fallback-services.json" || fail 'Docker Hub fallback changed QA service configuration beyond image registry names'
bash "$QA_SUPPORT_PULL_TEST" || fail 'digest-pinned Compose image pull did not retry after a mirror 429'
grep -Fq 'bash "$SCRIPT_DIR/pull-support-images.sh" "$REGISTRY_SOURCE_FILE" "$SCRIPT_DIR/compose.hub-fallback.yml"' "$QA_BROWSER_FLOW" || fail 'QA browser flow does not pull digest-pinned support services with the Docker Hub Compose override'
grep -Fq 'TG_PUBLIC_LINK_PREFIX=https://invalid.example/' "$QA_BROWSER_FLOW" || fail 'QA browser image pull does not supply the required Compose interpolation context'
grep -Fq 'COMPOSE_ARGS+=(--file "$SCRIPT_DIR/compose.hub-fallback.yml")' "$QA_BROWSER_FLOW" || fail 'QA browser flow does not run with the pinned Docker Hub images after fallback'
grep -Fq 'bash "$SCRIPT_DIR/build-server-image.sh" "$REPO_ROOT/Dockerfile"' "$QA_BROWSER_FLOW" || fail 'QA browser flow does not use the bounded Docker Hub fallback for its server image build'
bash "$QA_BUILD_IMAGE_TEST" || fail 'QA server image mirror fallback fixture failed'
jq -e '
  (.services | keys | sort) == ["qa-invite-migrate", "qa-invite-postgres", "qa-invite-teagramd", "qa-invite-tls-edge"]
  and ([.services[] | select((.ports // []) | length > 0)] | length == 1)
  and .volumes.qa_invite_pgdata.external == true
  and .volumes.qa_invite_tgkey.external == true
  and .volumes.qa_invite_tgblobs.external == true
  and .volumes.qa_invite_erasure_journal.external == true
  and .volumes.qa_invite_pgdata.name == "teagram-qa-invite-postgres"
  and .volumes.qa_invite_tgkey.name == "teagram-qa-invite-identity"
  and .volumes.qa_invite_tgblobs.name == "teagram-qa-invite-blobs"
  and .volumes.qa_invite_erasure_journal.name == "teagram-qa-invite-erasure-journal"
  and .services["qa-invite-postgres"].healthcheck.test == ["CMD-SHELL", "pg_isready -h 127.0.0.1 -U postgres -d teagram"]
  and .services["qa-invite-teagramd"].environment.TG_CLIENT_ADDR_TRUST == "cf-connecting-ip"
  and .services["qa-invite-teagramd"].environment.TG_CLIENT_ADDR_CF_PROXY_CIDRS == "198.18.131.3/32"
  and .services["qa-invite-teagramd"].environment.TG_LISTEN_ADDR == ":2443"
  and .services["qa-invite-teagramd"].environment.TG_ADVERTISE_ADDR == "teagram-demo.incus:443"
  and .services["qa-invite-teagramd"].environment.TG_PUBLIC_WEBSOCKET_ADVERTISE_ADDR == "teagram-demo.incus:443"
  and .services["qa-invite-teagramd"].environment.TG_ERASURE_JOURNAL_DIR == "/var/lib/teagramd-erasure-journal"
  and any(.services["qa-invite-teagramd"].volumes[]; .type == "volume" and .source == "qa_invite_erasure_journal" and .target == "/var/lib/teagramd-erasure-journal" and (.read_only // false) == false)
  and ((.services["qa-invite-teagramd"].networks.qa_invite_backend.aliases // []) | index("teagramd")) != null
  and ((.services["qa-invite-tls-edge"].networks.qa_invite_backend.aliases // []) | index("tls-edge")) != null
  and .services["qa-invite-tls-edge"].networks.qa_invite_backend.ipv4_address == "198.18.131.3"
  and .services["qa-invite-tls-edge"].ports[0].host_ip == "10.96.46.70"
  and (.services["qa-invite-tls-edge"].ports[0].published | tonumber) == 443
  and (.services["qa-invite-tls-edge"].ports[0].target | tonumber) == 8444
  and .services["qa-invite-tls-edge"].networks.qa_invite_publish != null
  and ((.services["qa-invite-teagramd"].networks | keys) == ["qa_invite_backend"])
  and all([.services[] | .networks | keys[]][]; . == "qa_invite_backend" or . == "qa_invite_publish")
  and .networks.qa_invite_backend.name == "teagram-qa-invite_backend"
  and .networks.qa_invite_publish.name == "teagram-qa-invite_publish"
  and .networks.qa_invite_backend.ipam.config[0].subnet == "198.18.131.0/24"
  and .networks.qa_invite_backend.ipam.config[0].ip_range == "198.18.131.128/26"
' "$CONTRACT_TMP/compose.json" >/dev/null || fail 'QA service aliases or fixed TLS-edge trust settings do not match proxy configuration'
jq -e --arg state "$test_state_dir" --arg web_source /opt/teagram-demo/.state/teagram-demo/public-client \
  --slurpfile live "$LIVE_SNAPSHOT" '
  . as $config
  | $live[0] as $snapshot
  | ($config.name == $snapshot.projectName)
    and ($snapshot.activeServices | length > 0)
    and (($snapshot.activeServices | index("haproxy")) == null)
    and $config.services["qa-invite-tls-edge"].ports[0].host_ip == $snapshot.bindAddress
    and ($config.services["qa-invite-tls-edge"].ports[0].published | tonumber) == $snapshot.bindPort
    and $config.services["qa-invite-teagramd"].environment.TG_REGISTRATION == $snapshot.registrationMode
    and ($config.services["qa-invite-teagramd"].environment.TG_USER_INVITE_QUOTA | tonumber) == $snapshot.inviteQuota
    and ($config.services["qa-invite-teagramd"].environment.TG_TURNSTILE_SIGNIN_ENABLED == ($snapshot.turnstileEnabled | tostring))
    and (
      ($config.volumes | [to_entries[].value.name]) as $current_volumes
      | all($snapshot.persistentVolumeNames[]; . as $name | ($current_volumes | index($name)) != null)
        and all($current_volumes[]; . as $name |
          ($snapshot.persistentVolumeNames | index($name)) != null or
            $name == "teagram-qa-invite-erasure-journal")
    )
    and ($snapshot.publicDemo == "separate-compose-project")
    and (
      [$config.services[] | .volumes[]? | select(.type == "bind")] as $binds
      | ($binds | length == 7)
        and all($binds[]; (.source | startswith($state + "/") or . == $web_source))
        and any($binds[]; .source == ($state + "/tmp/tls-edge") and .target == "/tmp" and (.read_only // false) == false and .bind.create_host_path == false)
        and any($binds[]; .source == $web_source and .target == "/usr/share/nginx/html/.well-known/teagramd" and .read_only == true)
        and any($binds[]; .source == ($state + "/tls/identity/public") and .target == "/run/qa-invite/tls" and .read_only == true)
        and any($binds[]; .source == ($state + "/client") and .target == "/run/qa-invite/client" and .read_only == true)
        and all($binds[]; .source != ($state + "/tls"))
    )
    and all(
      [$config.services[] | .volumes[]? | select(.type == "bind") | .source][];
      startswith($state + "/") or . == $web_source
    )
    and .services["qa-invite-tls-edge"].read_only == true
    and ([.services[] | .tmpfs[]? | select(startswith("/tmp"))] | length == 0)
    and any(.services["qa-invite-tls-edge"].tmpfs[]; startswith("/var/cache/nginx:"))
    and all(
      [$config.services[] | .volumes[]? | select(.type == "bind") | .source][];
      startswith("/tmp/") | not
    )
' "$CONTRACT_TMP/compose.json" >/dev/null || fail 'rendered QA Compose differs from the sanitized live target snapshot or escapes its isolated state'
jq -e --arg state "$test_state_dir" '
  [.services[] | .volumes[]? | select(.type == "bind") | .source] as $sources
  | ($sources | length == 7)
    and all($sources[]; (startswith($state + "/") or . == "/opt/teagram-demo/.state/teagram-demo/public-client") and (startswith("/tmp/") | not))
' "$CONTRACT_TMP/compose.json" >/dev/null || fail 'a QA bind source is missing, outside persistent state, or under /tmp'
jq -e '
  . as $config
  | (.networks.qa_invite_backend.internal == true)
    and ([ $config.services[]
      | select((.ports // []) | length > 0)
      | (.networks // {} | keys[]) as $network
      | select(($config.networks[$network].internal // false) == false)
    ] | length > 0)
' "$CONTRACT_TMP/compose.json" >/dev/null || fail 'published QA service must join a non-internal network while backend stays internal'
grep -Fq 'compose down --remove-orphans' "$REMOTE" || fail 'down must remove only QA project containers'
grep -Fq 'openssl verify -CAfile "$ca_cert" -purpose sslserver -verify_hostname "$HOST_NAME" "$cert"' "$TLS_HELPER" || fail 'QA server certificate chain and DNS name are not checked'
grep -Fq 'source "$REPO_ROOT/deploy/qa-invite/tls.sh"' "$REMOTE" || fail 'QA TLS identity helper is not loaded'
grep -Fq '|| ! reload_qa_tls || ! probe_endpoint' "$REMOTE" || fail 'TLS certificates are not reloaded and checked'
grep -Fq 'curl --fail --silent --show-error --cacert "$TLS_PUBLIC_DIR/ca.crt"' "$REMOTE" || fail 'QA endpoint probes do not validate the private CA chain'
! grep -Fq -- '--insecure' "$REMOTE" || fail 'QA endpoint probes must not skip TLS verification'
grep -Fq 'tls_ca_sha256=%s' "$REMOTE" || fail 'deployment summary does not report the QA root fingerprint'
grep -Fq 'TLS CA certificate for the one-time QA trust setup' "$REMOTE" || fail 'deployment summary does not publish the public QA root certificate'
grep -Fq 'root /usr/share/nginx/html/.well-known/teagramd/web/current;' "$NGINX" || fail 'QA Web root does not serve the verified web artifact'
grep -Fq 'alias /run/qa-invite/client/teagram-config.json;' "$NGINX" || fail 'QA Web client config is missing'
grep -Fq 'alias /run/qa-invite/tls/ca.crt;' "$NGINX" || fail 'QA root certificate endpoint is missing'
grep -Fq 'proxy_read_timeout 1h;' "$NGINX" || fail 'QA API WebSockets have a shorter idle timeout than the public edge'
grep -Fq 'proxy_buffering off;' "$NGINX" || fail 'QA API WebSocket proxy buffering is enabled'
! grep -Fq 'SSL_CERT_FILE=' "$SCRIPT_DIR/README.md" || fail 'smoke instructions must use normal system trust'
grep -Fq -- '--project-directory "$REPO_ROOT"' "$REMOTE" || fail 'Compose must resolve bind sources from the persistent release'
grep -Fq 'source "$REPO_ROOT/deploy/qa-invite/rollback.sh"' "$REMOTE" || fail 'up rollback helper is not loaded'
grep -Fq 'compose down --remove-orphans' "$ROLLBACK" || fail 'rollback must stop QA project containers'
! grep -Eq 'compose down .*--volumes|compose down .* -v' "$REMOTE" || fail 'down must preserve isolated state'
! grep -Fq 'compose down --remove-orphans || true' "$ROLLBACK" || fail 'up rollback must not ignore Compose shutdown errors'
bash "$ROLLBACK_TEST" || fail 'up rollback stop-before-restore fixtures failed'
bash "$LEGACY_CLEANUP_TEST" || fail 'legacy QA services are not stopped before the Compose rollout'
bash "$ROOT_PROFILE_UPGRADE_TEST" || fail 'root-profile QA upgrade does not remove its orphaned proxy before the edge starts'
grep -Fq 'verifySilentClientTimeout' "$QA_BROWSER_RUNNER" || fail 'QA browser flow does not exercise the silent-client timeout'
grep -Fq 'verifyRawBytesRoute' "$QA_BROWSER_RUNNER" || fail 'QA browser flow does not exercise prompt raw MTProto routing'
grep -Fq 'Buffer.from([0xef, 1, 0, 0, 0])' "$QA_BROWSER_RUNNER" || fail 'QA stream probe does not send an abridged MTProto frame prefix'
grep -Fq ':2443$' "$QA_BROWSER_FLOW" || fail 'QA browser flow does not assert routing to the raw MTProto service'
grep -Fq '$upstream_addr $msec' "$NGINX" || fail 'QA stream access logs cannot correlate probe sessions across the published-port proxy'
grep -Fq 'RAW_STARTED_AT' "$QA_BROWSER_FLOW" || fail 'QA browser flow does not correlate raw MTProto routing with its probe time'
grep -Fq 'SILENT_STARTED_AT' "$QA_BROWSER_FLOW" || fail 'QA browser flow does not correlate silent-client closure with its probe time'
grep -Fq '($8 * 1000) >= started_at && ($8 * 1000) <= closed_at + 500' "$QA_BROWSER_FLOW" || fail 'QA raw-route check accepts stream records outside the raw probe interval'
grep -Fq '/home/qa/.qa-accounts-invite' "$WRITER" || fail 'operator credentials are not stored on the QA user'
grep -Fq "chmod 0600 \"\$temp\"" "$WRITER" || fail 'QA credential file mode is not restricted'
grep -Fq 'qa-invite\ ([0-9a-f]{40})\ (up)' "$FORCED_COMMAND" || fail 'forced command does not accept only the reviewed up operation'
grep -Fq 'create-account' "$FORCED_COMMAND" || fail 'forced command does not accept account creation'
grep -Fq "qa-invite \$SOURCE_SHA create-account \$ACCOUNT_NAME" "$WORKFLOW" || fail 'workflow account creation does not use the pinned main SHA'
grep -Fq 'QA_ACCOUNTS_SSH_KEY' "$WORKFLOW" || fail 'workflow has no restricted QA credential transfer path'
grep -Fq '[[ "$GITHUB_REF" == refs/heads/main ]]' "$WORKFLOW" || fail 'deployment workflow must reject non-main dispatches'
operation_step=$(sed -n '/- name: Run the reviewed QA invite operation/,/- name: Remove deployment keys/p' "$WORKFLOW")
grep -Eq '^[[:space:]]+shell: bash$' <<< "$operation_step" ||
  fail 'QA operations must use Bash pipefail so failed SSH commands cannot be masked by tee'
input_validation=$(sed -n '/- name: Validate operation and deployment settings/,/- name: Resolve the tested main image digest/p' "$WORKFLOW")
! grep -Fq '${{ secrets.' <<< "$input_validation" || fail 'deployment secrets must not be injected before main-ref validation'
grep -Fq 'Operator account result is unknown; its QA credential was retained for reconciliation' "$WORKFLOW" ||
  fail 'ambiguous account creation must retain the QA credential for reconciliation'
! grep -Fq '"remove ${ACCOUNT_NAME,,}"' "$WORKFLOW" || fail 'ambiguous account creation must not discard the saved credential'
grep -Fq '[[ ! -e "$path" && ! -L "$path" ]]' "$WORKFLOW" || fail 'workflow must verify temporary account credential cleanup'
grep -Fq 'Report operator account creation' "$WORKFLOW" || fail 'account success summary must run after temporary key cleanup'
credential_cleanup_line=$(grep -nF 'rm -f -- "$password_file" "$record_file" "$store_result_file" "$result_file" "$error_file"' "$WORKFLOW" | head -n 1 | cut -d: -f1)
credential_verify_line=$(grep -nF '[[ ! -e "$path" && ! -L "$path" ]]' "$WORKFLOW" | head -n 1 | cut -d: -f1)
account_output_line=$(grep -nF "printf 'account_name=%s" "$WORKFLOW" | head -n 1 | cut -d: -f1)
key_cleanup_line=$(grep -nF 'name: Remove deployment keys' "$WORKFLOW" | head -n 1 | cut -d: -f1)
success_report_line=$(grep -nF 'name: Report operator account creation' "$WORKFLOW" | head -n 1 | cut -d: -f1)
((credential_cleanup_line < credential_verify_line && credential_verify_line < account_output_line && key_cleanup_line < success_report_line)) ||
  fail 'account success must follow verified password and SSH key cleanup'
grep -Fq 'workflow_dispatch:' "$WORKFLOW" || fail 'deployment workflow must be manually dispatchable'
grep -Fq 'default: MAIN-3023' "$WORKFLOW" || fail 'workflow must carry its issue key input'
for operation in up down status create-account; do
  grep -Eq "^[[:space:]]+- $operation$" "$WORKFLOW" || fail "missing workflow operation: $operation"
done

printf '%s\n' 'qa-invite isolated deployment contract holds'
